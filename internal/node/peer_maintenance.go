package node

import (
	"context"
	"errors"
	"time"

	"github.com/modelcontextprotocol/go-sdk/jsonrpc"
	"github.com/modelcontextprotocol/go-sdk/mcp"

	"messh/internal/identity"
)

// Peer upkeep keeps two things current without bothering the peer or the
// disk: whether it is reachable, and what tools it offers.
//
// Reachability is checked with a ping (see pingSession), one tiny request. The
// tool list is fetched in full only when it can have changed: the first time
// this process reaches the peer, after the peer announced a change
// (/v1/tools-changed), after a failed probe (the peer may have restarted
// meanwhile), and at the latest every toolsMaxAge, which also catches a
// missed announcement.
//
// At most one upkeep operation runs per peer. A request that arrives while one
// is running is remembered and runs afterwards, so an announcement is never
// lost behind a ping or a refresh that began before it.
//
// Whether a background probe may run at all (a peer that is asleep, or whose
// recent probes failed) is decided by Node.probePeer in wake.go, which also
// keeps the backoff: this file only decides what a probe does, and an
// announcement from the peer or an explicit call or refresh never waits.

const probeTimeout = 10 * time.Second

type maintKind int

const (
	maintPing maintKind = iota + 1 // MCP ping: reachability only
	maintList                      // full tool enumeration
)

func (k maintKind) String() string {
	if k == maintPing {
		return "ping"
	}
	return "list"
}

// peerMaint is one peer's upkeep state, guarded by peerSet.mu except sem.
type peerMaint struct {
	sem     chan struct{} // held while an operation talks to the peer
	running bool          // a background worker owns the peer's upkeep
	rerun   bool          // a full refresh was requested while running
	cancel  context.CancelFunc

	owed   bool      // the tool list must be refetched at the next opportunity
	listed time.Time // when this process last fetched the full list; zero: never
}

func (ps *peerSet) now() time.Time {
	if f := ps.clock.Load(); f != nil {
		return (*f)()
	}
	return time.Now()
}

func (ps *peerSet) entryLocked(id string) *peerMaint {
	m := ps.maint[id]
	if m == nil {
		m = &peerMaint{sem: make(chan struct{}, 1)}
		ps.maint[id] = m
	}
	return m
}

// planLocked says what background upkeep the peer is owed at now, if anything.
// A peer never listed by this process is owed the full list even when the
// roster holds one from an earlier run: the peer may have changed meanwhile.
func (ps *peerSet) planLocked(id string, m *peerMaint, now time.Time) maintKind {
	if m.owed || m.listed.IsZero() || now.Sub(m.listed) >= toolsMaxAge {
		return maintList
	}
	if now.Sub(ps.contact[id]) > probeInterval {
		return maintPing
	}
	return 0
}

// owes reports what background upkeep the peer is owed now, if anything.
func (ps *peerSet) owes(id string) maintKind {
	now := ps.now()
	ps.mu.Lock()
	defer ps.mu.Unlock()
	return ps.planLocked(id, ps.entryLocked(id), now)
}

// probe is background upkeep: it starts whatever the peer is owed, or at
// least atLeast (0: nothing when nothing is owed), unless the peer's upkeep is
// already running. It reports whether it started an operation; done, if not
// nil, then receives how it ended (not when it was cancelled). The caller
// applies any sleep or backoff policy.
func (ps *peerSet) probe(id string, atLeast maintKind, done func(error)) bool {
	now := ps.now()
	ps.mu.Lock()
	defer ps.mu.Unlock()
	m := ps.entryLocked(id)
	if m.running {
		return false
	}
	kind := max(ps.planLocked(id, m, now), atLeast)
	if kind == 0 {
		return false
	}
	ps.startLocked(id, m, kind, done)
	return true
}

// invalidate is the peer announcing that its tool list changed. It is
// authenticated contact, so it needs no sleep or backoff check.
func (ps *peerSet) invalidate(id string) {
	ps.mu.Lock()
	defer ps.mu.Unlock()
	m := ps.entryLocked(id)
	m.owed = true
	if m.running {
		m.rerun = true
		return
	}
	ps.startLocked(id, m, maintList, nil)
}

func (ps *peerSet) startLocked(id string, m *peerMaint, kind maintKind, done func(error)) {
	ctx, cancel := context.WithCancel(ps.n.ctx)
	m.running, m.rerun, m.cancel = true, false, cancel
	ps.n.goRun(func() {
		defer cancel()
		ps.work(ctx, id, m, kind, done)
	})
}

// work runs kind, then whatever was requested meanwhile, then stops.
func (ps *peerSet) work(ctx context.Context, id string, m *peerMaint, kind maintKind, done func(error)) {
	for {
		octx, cancel := context.WithTimeout(ctx, probeTimeout)
		var err error
		if kind == maintPing {
			err = ps.exclusive(octx, id, m, ps.pingPeer)
		} else {
			err = ps.exclusive(octx, id, m, ps.listPeer)
		}
		cancel()

		ps.mu.Lock()
		if ps.maint[id] != m {
			ps.mu.Unlock() // unpaired meanwhile
			return
		}
		if err != nil && ctx.Err() == nil {
			m.owed = true // reachable again later: take the full list then
			ps.n.log.Debug("peer probe failed", "peer", identity.Short(id), "kind", kind, "error", err)
		}
		cb := done
		done = nil // only the probe that was asked for reports, not the rerun after an announcement
		again := m.rerun && ctx.Err() == nil
		if again {
			m.rerun, kind = false, maintList
		} else {
			m.running, m.rerun, m.cancel = false, false, nil
		}
		ps.mu.Unlock()
		if cb != nil && ctx.Err() == nil {
			cb(err)
		}
		if !again {
			return
		}
	}
}

// exclusive runs fn while holding the peer's operation slot, so a background
// operation and an explicit refresh never talk to the same peer at once. A nil
// m means the peer's current entry.
func (ps *peerSet) exclusive(ctx context.Context, id string, m *peerMaint, fn func(context.Context, string, *peerMaint) error) error {
	if m == nil {
		ps.mu.Lock()
		m = ps.entryLocked(id)
		ps.mu.Unlock()
	}
	select {
	case m.sem <- struct{}{}:
		defer func() { <-m.sem }()
	case <-ctx.Done():
		return ctx.Err()
	}
	return fn(ctx, id, m)
}

// pingPeer checks that the peer answers, which verifies it is reachable
// without transferring its tool list.
func (ps *peerSet) pingPeer(ctx context.Context, id string, _ *peerMaint) error {
	_, _, err := ps.withPeer(ctx, id, func(s *mcp.ClientSession) error { return pingSession(ctx, s) })
	return err
}

// pingSession is the cheapest authenticated MCP request the session allows.
// Protocol versions before 2026-07-28 have ping. Later ones removed it, so the
// peer is asked for its prompts, which this node never has: the answer is an
// empty list that is never cached. Any JSON-RPC answer, even an error saying
// the method is unknown, shows that the peer is there and accepted us.
func pingSession(ctx context.Context, s *mcp.ClientSession) error {
	var err error
	if res := s.InitializeResult(); res != nil && res.ProtocolVersion >= "2026-07-28" {
		_, err = s.ListPrompts(ctx, nil)
	} else {
		err = s.Ping(ctx, nil)
	}
	var rpcErr *jsonrpc.Error
	if errors.As(err, &rpcErr) && rpcErr.Code == jsonrpc.CodeMethodNotFound {
		return nil
	}
	return err
}

// refresh fetches the peer's full tool list, which also verifies it is
// reachable. It is explicit: no backoff applies, and it does not extend one.
func (ps *peerSet) refresh(ctx context.Context, id string) error {
	return ps.exclusive(ctx, id, nil, ps.listPeer)
}

func (ps *peerSet) listPeer(ctx context.Context, id string, m *peerMaint) error {
	ps.mu.Lock()
	m.owed = false // an announcement during the fetch sets it again
	ps.mu.Unlock()
	var tools []*mcp.Tool
	_, _, err := ps.withPeer(ctx, id, func(s *mcp.ClientSession) error {
		tools = tools[:0]
		for t, err := range s.Tools(ctx, nil) {
			if err != nil {
				return err
			}
			tools = append(tools, t)
		}
		return nil
	})
	if err == nil {
		err = ps.n.roster.SetTools(id, tools, ps.now())
	}
	ps.mu.Lock()
	if err != nil {
		m.owed = true
	} else {
		m.listed = ps.now()
	}
	ps.mu.Unlock()
	if err != nil {
		return err
	}
	// A refresh that changed nothing does not notify the roster's listeners,
	// and the wake-info fetch runs from there: run it here (it is gated by its
	// own age and retry limits) so a peer whose tools never change still has
	// its wake info renewed.
	ps.n.fetchWakeInfoAll()
	return nil
}

// prune drops upkeep state of peers that are no longer paired.
func (ps *peerSet) prune(paired map[string]bool) {
	ps.mu.Lock()
	defer ps.mu.Unlock()
	for id, m := range ps.maint {
		if !m.running && !paired[id] {
			delete(ps.maint, id)
		}
	}
}
