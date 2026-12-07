package node

import (
	"context"
	"errors"
	"log/slog"
	"os"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"messh/internal/state"
)

// quietProbes keeps nodes' own upkeep pass from running during a test, so the
// probes a test starts by hand are the only ones.
func quietProbes(t *testing.T) {
	t.Helper()
	old := firstProbeDelay
	firstProbeDelay = time.Hour
	t.Cleanup(func() { firstProbeDelay = old })
}

func startNodeAt(t *testing.T, name, root, meshAddr string) *Node {
	t.Helper()
	n, err := Start(t.Context(), Options{
		Paths:     state.Paths{Root: root},
		Name:      name,
		MeshAddr:  meshAddr,
		LocalAddr: "127.0.0.1:0",
		Logger:    slog.New(slog.DiscardHandler),
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(n.Close)
	return n
}

// testClock is a peerSet clock that only moves when the test says so.
type testClock struct {
	base time.Time
	off  atomic.Int64
}

func newClock(n *Node, off time.Duration) *testClock {
	c := &testClock{base: time.Now()}
	c.set(off)
	f := c.now
	n.peers.clock.Store(&f)
	return c
}
func (c *testClock) now() time.Time      { return c.base.Add(time.Duration(c.off.Load())) }
func (c *testClock) set(d time.Duration) { c.off.Store(int64(d)) }

// requestCounts counts the MCP requests a node's peer server answers.
type requestCounts struct {
	pings, lists atomic.Int32

	mu   sync.Mutex
	hold map[string]chan struct{} // method → released by the test
	hit  map[string]chan struct{} // method → closed when the held request reached the hook
}

func countRequests(n *Node) *requestCounts {
	c := &requestCounts{hold: map[string]chan struct{}{}, hit: map[string]chan struct{}{}}
	n.peerSrv.AddReceivingMiddleware(func(next mcp.MethodHandler) mcp.MethodHandler {
		return func(ctx context.Context, method string, req mcp.Request) (mcp.Result, error) {
			res, err := next(ctx, method, req)
			if method == "prompts/list" {
				method = "ping" // what pingSession sends once ping is gone from the protocol
			}
			switch method {
			case "ping":
				c.pings.Add(1)
			case "tools/list":
				c.lists.Add(1)
			}
			c.mu.Lock()
			release, held := c.hold[method]
			if held {
				delete(c.hold, method)
				close(c.hit[method])
			}
			c.mu.Unlock()
			if held {
				<-release // the answer is already computed: the caller gets it late
			}
			return res, err
		}
	})
	return c
}

// holdNext makes the next answer to method wait: reached closes once it is
// computed, release lets it go.
func (c *requestCounts) holdNext(method string) (reached <-chan struct{}, release func()) {
	rel, hit := make(chan struct{}), make(chan struct{})
	c.mu.Lock()
	c.hold[method], c.hit[method] = rel, hit
	c.mu.Unlock()
	var once sync.Once
	return hit, func() { once.Do(func() { close(rel) }) }
}

func inspectMaint(n *Node, id string) peerMaint {
	n.peers.mu.Lock()
	defer n.peers.mu.Unlock()
	if m := n.peers.maint[id]; m != nil {
		return *m
	}
	return peerMaint{}
}

func waitListed(t *testing.T, n *Node, id string) {
	t.Helper()
	waitFor(t, n.name+" to have listed the peer's tools", func() bool { return !inspectMaint(n, id).listed.IsZero() })
}

func waitIdle(t *testing.T, n *Node, id string) {
	t.Helper()
	waitFor(t, n.name+"'s upkeep of the peer to finish", func() bool { return !inspectMaint(n, id).running })
}

// pairedPair returns two paired nodes that have both listed each other.
func pairedPair(t *testing.T) (a, b *Node) {
	t.Helper()
	quietProbes(t)
	a, b = startNode(t, "a"), startNode(t, "b")
	for _, n := range []*Node{a, b} {
		stubWake(t, n, desktopNICs)
	}
	pair(t, b, a)
	waitListed(t, a, b.ID())
	waitListed(t, b, a.ID())
	settleWake(t, a, b)
	return a, b
}

func TestProbePingsUntilFullListIsDue(t *testing.T) {
	a, b := pairedPair(t)
	counts := countRequests(b)
	var changes atomic.Int32
	a.roster.OnChange(func() { changes.Add(1) })
	rosterBefore, err := os.ReadFile(a.paths.RosterFile())
	if err != nil {
		t.Fatal(err)
	}
	clock := newClock(a, 0)

	if a.peers.probe(b.ID(), 0, nil) {
		t.Fatal("a peer just heard from and just listed needs no probe")
	}

	clock.set(probeInterval + time.Second)
	if !a.peers.probe(b.ID(), 0, nil) {
		t.Fatal("a quiet peer was not probed")
	}
	waitIdle(t, a, b.ID())
	if counts.pings.Load() != 1 || counts.lists.Load() != 0 {
		t.Fatalf("quiet probe sent %d pings and %d tool enumerations; want 1 and 0", counts.pings.Load(), counts.lists.Load())
	}

	clock.set(toolsMaxAge + time.Second)
	if !a.peers.probe(b.ID(), 0, nil) {
		t.Fatal("a stale tool list was not refreshed")
	}
	waitIdle(t, a, b.ID())
	if counts.pings.Load() != 1 || counts.lists.Load() != 1 {
		t.Fatalf("stale probe: %d pings and %d tool enumerations in total; want 1 and 1", counts.pings.Load(), counts.lists.Load())
	}

	if changes.Load() != 0 {
		t.Fatalf("unchanged tools notified roster listeners %d times", changes.Load())
	}
	rosterAfter, err := os.ReadFile(a.paths.RosterFile())
	if err != nil {
		t.Fatal(err)
	}
	if string(rosterAfter) != string(rosterBefore) {
		t.Fatal("pinging and refetching unchanged tools rewrote the roster file")
	}
	if !hasTool(a, "b", "node_info") {
		t.Fatal("peer's tools were lost")
	}
}

// With no announcement received, only the periodic full refresh can find out
// that the peer's tools changed.
func TestMissedAnnouncementIsFoundAtToolsMaxAge(t *testing.T) {
	a, b := pairedPair(t)
	counts := countRequests(b)
	var changes atomic.Int32
	a.roster.OnChange(func() { changes.Add(1) })
	clock := newClock(a, 0)

	// b has not heard from a lately, so it announces to nobody.
	b.peers.mu.Lock()
	delete(b.peers.contact, a.ID())
	b.peers.mu.Unlock()
	dp := &dynamicProvider{}
	b.register(dp)
	dp.add("voice__speak")
	if hasTool(a, "b", "voice__speak") {
		t.Fatal("a learned of the change without being told")
	}

	clock.set(probeInterval + time.Second)
	if !a.peers.probe(b.ID(), 0, nil) {
		t.Fatal("quiet peer was not probed")
	}
	waitIdle(t, a, b.ID())
	if hasTool(a, "b", "voice__speak") || counts.lists.Load() != 0 {
		t.Fatal("a ping must not fetch tools")
	}

	clock.set(toolsMaxAge + time.Second)
	if !a.peers.probe(b.ID(), 0, nil) {
		t.Fatal("stale list not refreshed")
	}
	waitFor(t, "a to see the new tool", func() bool { return hasTool(a, "b", "voice__speak") })
	waitIdle(t, a, b.ID())
	if changes.Load() != 1 {
		t.Fatalf("a changed tool list notified roster listeners %d times; want 1", changes.Load())
	}
}

// An announcement that arrives while a ping or a refresh is in flight must
// still produce a fresh fetch after it, because that operation may have
// answered before the change.
func TestAnnouncementDuringUpkeepIsNotLost(t *testing.T) {
	for _, tc := range []struct {
		name, method string
		age          time.Duration
		wantLists    int32
	}{
		{"ping", "ping", probeInterval + time.Second, 1},
		{"list", "tools/list", toolsMaxAge + time.Second, 2},
	} {
		t.Run(tc.name, func(t *testing.T) {
			a, b := pairedPair(t)
			counts := countRequests(b)
			dp := &dynamicProvider{}
			b.register(dp)
			newClock(a, tc.age)

			reached, release := counts.holdNext(tc.method)
			defer release()
			if !a.peers.probe(b.ID(), 0, nil) {
				t.Fatal("probe did not start")
			}
			<-reached
			dp.add("voice__speak") // b announces to a, whose operation is mid-flight
			waitFor(t, "a to record the announcement", func() bool { return inspectMaint(a, b.ID()).rerun })
			if hasTool(a, "b", "voice__speak") {
				t.Fatal("tool visible before any fetch could have seen it")
			}
			release()

			waitFor(t, "a to see the new tool", func() bool { return hasTool(a, "b", "voice__speak") })
			waitIdle(t, a, b.ID())
			if counts.lists.Load() != tc.wantLists {
				t.Fatalf("%d tool enumerations; want %d", counts.lists.Load(), tc.wantLists)
			}
			if st := inspectMaint(a, b.ID()); st.owed || st.rerun {
				t.Fatalf("upkeep left work pending: %+v", st)
			}
		})
	}
}

// offlinePeer pairs a with a b that is then stopped, and has a's first
// background probe of it fail. It returns b's directory and address for a
// restart, and a counter of the probes a starts.
func offlinePeer(t *testing.T) (a *Node, bID, root, addr string, probes *atomic.Int32) {
	t.Helper()
	quietProbes(t)
	root = t.TempDir()
	a = startNode(t, "a")
	b := startNodeAt(t, "b", root, "127.0.0.1:0")
	for _, n := range []*Node{a, b} {
		stubWake(t, n, desktopNICs)
	}
	pair(t, b, a)
	waitListed(t, a, b.ID())
	bID, addr = b.ID(), b.MeshAddr()
	b.Close()

	newClock(a, time.Hour)
	probes = countProbes(a)
	a.probeIfOwed(bID)
	waitIdle(t, a, bID)
	if probes.Load() != 1 {
		t.Fatalf("first probe of a quiet peer: %d probes started", probes.Load())
	}
	waitFor(t, "the failed probe to be recorded", func() bool { return failsOf(a, bID).count == 1 })
	if st := inspectMaint(a, bID); !st.owed {
		t.Fatalf("a failed probe did not owe a full refresh: %+v", st)
	}
	return a, bID, root, addr, probes
}

func failsOf(n *Node, id string) probeFail {
	n.wakes.mu.Lock()
	defer n.wakes.mu.Unlock()
	return n.wakes.fails[id]
}

// The released backoff (none after one failure, then growing) governs
// background probes; only the peer's own contact ends it early.
func TestOfflinePeerBacksOffUntilItCallsBack(t *testing.T) {
	a, bID, root, addr, probes := offlinePeer(t)

	// One failure does not back off yet: the next pass probes again.
	a.probeIfOwed(bID)
	waitIdle(t, a, bID)
	waitFor(t, "the second failure to be recorded", func() bool { return failsOf(a, bID).count == 2 })
	if f := failsOf(a, bID); f.next.Sub(f.at) != probeBackoff(2) {
		t.Fatalf("after two failed probes: %+v", f)
	}
	if probes.Load() != 2 {
		t.Fatalf("%d probes started, want 2", probes.Load())
	}

	a.probeIfOwed(bID)
	a.probePeer(bID)
	if probes.Load() != 2 {
		t.Fatal("probed again inside the backoff")
	}

	b := startNodeAt(t, "b", root, addr)
	counts := countRequests(b)
	a.probeIfOwed(bID)
	if probes.Load() != 2 {
		t.Fatal("the backoff applies until the peer makes contact")
	}

	// b's own authenticated request is the return: no waiting for the backoff.
	if err := b.peers.refresh(t.Context(), a.ID()); err != nil {
		t.Fatal(err)
	}
	a.probeIfOwed(bID)
	if probes.Load() != 3 {
		t.Fatal("probe still held back after the peer came back")
	}
	waitIdle(t, a, bID)
	if counts.lists.Load() != 1 || counts.pings.Load() != 0 {
		t.Fatalf("return probe: %d tool enumerations and %d pings; want the full list once", counts.lists.Load(), counts.pings.Load())
	}
	waitFor(t, "the failures to be forgotten", func() bool { return failsOf(a, bID).count == 0 })
	if st := inspectMaint(a, bID); st.owed {
		t.Fatalf("after return: %+v", st)
	}
}

func TestExplicitWorkIgnoresAndEndsBackoff(t *testing.T) {
	a, bID, root, addr, probes := offlinePeer(t)
	a.probeIfOwed(bID)
	waitIdle(t, a, bID)
	waitFor(t, "the second failure to be recorded", func() bool { return failsOf(a, bID).count == 2 })

	// An explicit refresh runs inside the backoff, and its failure extends nothing.
	before := failsOf(a, bID)
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	if err := a.peers.refresh(ctx, bID); err == nil {
		t.Fatal("refresh of a stopped peer succeeded")
	}
	if after := failsOf(a, bID); after != before {
		t.Fatalf("explicit refresh changed the backoff: %+v -> %+v", before, after)
	}

	startNodeAt(t, "b", root, addr)
	res, err := a.peers.call(ctx, bID, "node_info", nil, "test")
	if err != nil || res.IsError {
		t.Fatalf("call to the returned peer: %v %+v", err, res)
	}
	n := probes.Load()
	a.probeIfOwed(bID)
	if probes.Load() != n+1 {
		t.Fatal("a successful call did not end the backoff")
	}
}

// A peer that calls us while our probe of it is failing is not down.
func TestProbeFailureIsForgivenWhenThePeerCalledMeanwhile(t *testing.T) {
	a, b := pairedPair(t)
	failure := errors.New("timed out")
	began := time.Now()
	setContact(a, b.ID(), began.Add(-time.Minute))

	a.probed(b.ID(), began, failure)
	if f := failsOf(a, b.ID()); f.count != 1 {
		t.Fatalf("a failed probe was not counted: %+v", f)
	}
	setContact(a, b.ID(), began.Add(time.Second)) // b called a after the probe began
	a.probed(b.ID(), began, failure)
	if f := failsOf(a, b.ID()); f.count != 0 {
		t.Fatalf("a failure while the peer was calling us counted: %+v", f)
	}
}

func TestForgetEndsAndClearsUpkeep(t *testing.T) {
	a, b := pairedPair(t)
	counts := countRequests(b)
	newClock(a, probeInterval+time.Second)

	reached, release := counts.holdNext("ping")
	defer release()
	if !a.peers.probe(b.ID(), 0, nil) {
		t.Fatal("probe did not start")
	}
	<-reached
	a.peers.forget(b.ID())
	if st := inspectMaint(a, b.ID()); st.running || st.owed || !st.listed.IsZero() {
		t.Fatalf("state survived forget: %+v", st)
	}
	release()
	// The cancelled operation must not bring the entry back.
	time.Sleep(50 * time.Millisecond)
	a.peers.mu.Lock()
	left := len(a.peers.maint)
	a.peers.mu.Unlock()
	if left != 0 {
		t.Fatalf("%d upkeep entries after forget", left)
	}

	a.peers.mu.Lock()
	a.peers.entryLocked("gone")
	a.peers.entryLocked(b.ID())
	a.peers.mu.Unlock()
	a.peers.prune(map[string]bool{b.ID(): true})
	a.peers.mu.Lock()
	_, goneKept := a.peers.maint["gone"]
	_, pairedKept := a.peers.maint[b.ID()]
	a.peers.mu.Unlock()
	if goneKept || !pairedKept {
		t.Fatalf("prune kept unpaired=%v, kept paired=%v", goneKept, pairedKept)
	}
}

func TestUnchangedToolsAreNotReannounced(t *testing.T) {
	_, b := pairedPair(t)
	dp := &dynamicProvider{}
	b.register(dp)
	dp.add("voice__speak") // announces
	if b.announcer.changed(b.localDefs()) {
		t.Fatal("the rebuild that added the tool did not record it as announced")
	}
	b.rebuildTools()
	if b.announcer.changed(b.localDefs()) {
		t.Fatal("a rebuild that changed nothing was announced again")
	}
	if !b.announcer.changed([]*mcp.Tool{}) {
		t.Fatal("a different tool list was not announced")
	}
}
