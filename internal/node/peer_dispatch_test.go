package node

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net"
	"net/netip"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"messh/internal/discovery"
	"messh/internal/provider"
)

// A non-idempotent action: a second delivery is visible to the receiver.
type counterTool struct {
	dynamicProvider
	value atomic.Int32
}

func (p *counterTool) Call(context.Context, string, json.RawMessage, provider.Caller) (*mcp.CallToolResult, error) {
	return provider.JSONResult(map[string]int32{"count": p.value.Add(1)})
}

func TestPeerRouteLostReplyDoesNotRepeatAction(t *testing.T) {
	sender := startNode(t, "sender")
	receiver := startNode(t, "receiver")
	counter := new(counterTool)
	receiver.register(counter)
	counter.add("increment")
	pair(t, receiver, sender)

	// Both the proxy and the direct address reach the same pinned peer.
	proxy := newLossyProxy(t, receiver.MeshAddr())
	if err := sender.roster.Seen(receiver.ID(), proxy.addr(), time.Now()); err != nil {
		t.Fatal(err)
	}
	// A stale discovery address now belongs to a different device. Failing
	// its pinned handshake must still allow failover *before* dispatch.
	stale := startNode(t, "other").MeshAddr()
	sender.sightMu.Lock()
	sender.sightings[receiver.ID()] = discovery.Sighting{
		Announcement: discovery.Announcement{ID: receiver.ID()},
		Addr:         netip.MustParseAddrPort(stale),
		Seen:         time.Now(),
	}
	sender.sightMu.Unlock()
	addr, tried, err := sender.peers.withPeer(t.Context(), receiver.ID(), func(s *mcp.ClientSession) error {
		res, err := s.CallTool(t.Context(), &mcp.CallToolParams{Name: "increment", Meta: mcp.Meta{metaAgent: "test"}})
		if err != nil {
			return err
		}
		if res.IsError {
			t.Fatalf("increment refused: %s", resultText(res))
		}
		// Inject a lost reply at the dispatch boundary *after* the real
		// receiver processed it, independently of the SDK's error wrapping.
		return io.ErrUnexpectedEOF
	})
	if !errors.Is(err, io.ErrUnexpectedEOF) || addr == "" || len(tried) != 2 || tried[0] != stale || counter.value.Load() != 1 {
		t.Fatalf("after lost reply: addr=%q tried=%v err=%v remote counter=%d", addr, tried, err, counter.value.Load())
	}
}

// ---- response-loss proxy -----------------------------------------------------------

// lossyProxy relays TCP between a node and a peer. While dropping replies it
// swallows the peer's bytes, so a call the peer has already processed
// never gets its answer.
type lossyProxy struct {
	ln     net.Listener
	target string
	drop   atomic.Bool
	mu     sync.Mutex
	conns  []net.Conn
}

func newLossyProxy(t *testing.T, target string) *lossyProxy {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	p := &lossyProxy{ln: ln, target: target}
	go p.serve()
	t.Cleanup(func() {
		ln.Close()
		p.sever()
	})
	return p
}

func (p *lossyProxy) addr() string { return p.ln.Addr().String() }

func (p *lossyProxy) dropReplies(on bool) { p.drop.Store(on) }

func (p *lossyProxy) serve() {
	for {
		client, err := p.ln.Accept()
		if err != nil {
			return
		}
		server, err := net.Dial("tcp", p.target)
		if err != nil {
			client.Close()
			continue
		}
		p.mu.Lock()
		p.conns = append(p.conns, client, server)
		p.mu.Unlock()
		go p.pipe(server, client, false)
		go p.pipe(client, server, true)
	}
}

func (p *lossyProxy) pipe(dst, src net.Conn, replies bool) {
	defer dst.Close()
	defer src.Close()
	buf := make([]byte, 32<<10)
	for {
		n, err := src.Read(buf)
		if n > 0 && !(replies && p.drop.Load()) {
			if _, werr := dst.Write(buf[:n]); werr != nil {
				return
			}
		}
		if err != nil {
			return
		}
	}
}

// sever closes every relayed connection.
func (p *lossyProxy) sever() {
	p.mu.Lock()
	conns := p.conns
	p.conns = nil
	p.mu.Unlock()
	for _, c := range conns {
		c.Close()
	}
}

// A failed call must not discard a replacement session opened since: dropping
// the session that failed is not dropping the peer's current one.
func TestDropSessionKeepsReplacement(t *testing.T) {
	a := startNode(t, "a")
	b := startNode(t, "b")
	pair(t, b, a)
	old, err := a.peers.session(t.Context(), b.ID(), b.MeshAddr())
	if err != nil {
		t.Fatal(err)
	}
	a.peers.drop(b.ID())
	fresh, err := a.peers.session(t.Context(), b.ID(), b.MeshAddr())
	if err != nil {
		t.Fatal(err)
	}
	if fresh == old {
		t.Fatal("setup: no replacement session")
	}
	a.peers.dropSession(b.ID(), old)
	a.peers.mu.Lock()
	c := a.peers.conns[b.ID()]
	a.peers.mu.Unlock()
	if c == nil || c.session != fresh {
		t.Fatal("dropping the failed session discarded the replacement")
	}
	a.peers.dropSession(b.ID(), fresh)
	a.peers.mu.Lock()
	_, kept := a.peers.conns[b.ID()]
	a.peers.mu.Unlock()
	if kept {
		t.Fatal("the current session was not dropped")
	}
}
