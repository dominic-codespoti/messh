package node

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/netip"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/modelcontextprotocol/go-sdk/jsonrpc"
	"github.com/modelcontextprotocol/go-sdk/mcp"

	"messh/internal/identity"
	"messh/internal/provider"
)

// peerSet manages MCP client sessions to paired peers and tracks verified contact.
type peerSet struct {
	n      *Node
	client *mcp.Client

	connecting sync.Map // peer ID → *sync.Mutex; one session creation per peer at a time
	mu         sync.Mutex
	conns      map[string]*peerConn
	contact    map[string]time.Time  // last verified contact per peer
	maint      map[string]*peerMaint // upkeep state per peer; see peer_maintenance.go
	observed   map[string]observedAddr
	clock      atomic.Pointer[func() time.Time] // replaced by tests; nil means time.Now
}

// observedAddr is where a paired peer's authenticated request last came from,
// with the peer's advertised listening port. It lives in memory only: it
// becomes part of the roster when a connection to it succeeds (see withPeer).
type observedAddr struct {
	addr string
	bad  bool // a connection attempt failed; try it last until the address changes
}

type peerConn struct {
	addr      string
	session   *mcp.ClientSession
	transport *meshTransport
}

// peerCallError distinguishes a definitive JSON-RPC rejection from transport failure.
type peerCallError struct {
	err      error
	response bool
}

func (e *peerCallError) Error() string { return e.err.Error() }
func (e *peerCallError) Unwrap() error { return e.err }

func (c *peerConn) close() {
	c.session.Close()
	c.transport.CloseIdleConnections()
}

func newPeerSet(n *Node) *peerSet {
	return &peerSet{
		n:       n,
		client:  mcp.NewClient(&mcp.Implementation{Name: "messh", Version: n.build.Version}, nil),
		conns:   map[string]*peerConn{},
		contact: map[string]time.Time{},
		maint:   map[string]*peerMaint{},

		observed: map[string]observedAddr{},
	}
}

// markContact records verified contact. Probe backoff (see probePeer) ends
// when the contact is newer than the last failed probe.
func (ps *peerSet) markContact(id string, at time.Time) {
	ps.mu.Lock()
	defer ps.mu.Unlock()
	if at.After(ps.contact[id]) {
		ps.contact[id] = at
	}
}

func (ps *peerSet) lastContact(id string) time.Time {
	ps.mu.Lock()
	defer ps.mu.Unlock()
	return ps.contact[id]
}

// candidates lists addresses to try: a fresh discovery sighting first, then
// the address the peer's own authenticated requests came from when that is
// news (a DHCP move discovery has not reported), then addresses that worked
// before. An observed address the roster already knows goes right behind the
// roster's first one, so a deliberately preferred address stays first. One
// that failed to connect goes last.
func (ps *peerSet) candidates(id string) []string {
	var out []string
	add := func(a string) {
		if a != "" && !slices.Contains(out, a) {
			out = append(out, a)
		}
	}
	if s, ok := ps.n.sighting(id); ok && time.Since(s.Seen) < onlineWindow {
		add(s.Addr.String())
	}
	var known []string
	if p, ok := ps.n.roster.Get(id); ok {
		known = p.Addrs
	}
	ps.mu.Lock()
	obs, seen := ps.observed[id]
	ps.mu.Unlock()
	if seen && !obs.bad && !slices.Contains(known, obs.addr) {
		add(obs.addr)
	}
	for i, a := range known {
		add(a)
		if i == 0 && seen && !obs.bad {
			add(obs.addr)
		}
	}
	if seen {
		add(obs.addr)
	}
	return out
}

// observe records where an authenticated request from paired peer id came
// from. The host is the connection's source IP, which a peer cannot choose
// without also holding the connection; the port is the listening port it
// advertises, or, from a version that does not advertise one, the port of the
// address the roster already holds. The source port of the connection is
// never used. Nothing is written to disk: the address only suggests where to
// connect, and a pinned TLS connection decides whether it is the peer.
func (ps *peerSet) observe(id string, r *http.Request) {
	host, _, err := net.SplitHostPort(r.RemoteAddr)
	if err != nil {
		return
	}
	ip, err := netip.ParseAddr(host)
	if err != nil || ip.IsUnspecified() || ip.IsMulticast() {
		return
	}
	var port int
	if v := r.Header.Get(hdrListenPort); v != "" {
		if port, err = strconv.Atoi(v); err != nil || port < 1 || port > 65535 {
			return
		}
	} else if p, ok := ps.n.roster.Get(id); ok && len(p.Addrs) > 0 {
		_, v, _ := net.SplitHostPort(p.Addrs[0])
		if port, err = strconv.Atoi(v); err != nil {
			return
		}
	} else {
		return
	}
	addr := net.JoinHostPort(ip.Unmap().String(), strconv.Itoa(port))
	ps.mu.Lock()
	if ps.observed[id].addr != addr {
		ps.observed[id] = observedAddr{addr: addr}
	}
	ps.mu.Unlock()
}

// connected records the outcome of connecting to addr, so an observed address
// that does not work stops being tried first.
func (ps *peerSet) connected(id, addr string, ok bool) {
	ps.mu.Lock()
	if o, found := ps.observed[id]; found && o.addr == addr && o.bad == ok {
		o.bad = !ok
		ps.observed[id] = o
	}
	ps.mu.Unlock()
}

func (ps *peerSet) session(ctx context.Context, id, addr string) (*mcp.ClientSession, error) {
	lock, _ := ps.connecting.LoadOrStore(id, new(sync.Mutex))
	lock.(*sync.Mutex).Lock()
	defer lock.(*sync.Mutex).Unlock()
	ps.mu.Lock()
	if c, ok := ps.conns[id]; ok && c.addr == addr {
		ps.mu.Unlock()
		return c.session, nil
	}
	ps.mu.Unlock()

	tr := ps.n.pinnedTransport(id)
	cs, err := ps.client.Connect(ctx, &mcp.StreamableClientTransport{
		Endpoint:             "https://" + addr + "/mcp",
		HTTPClient:           &http.Client{Transport: tr},
		MaxRetries:           -1,
		DisableStandaloneSSE: true,
	}, nil)
	if err != nil {
		tr.CloseIdleConnections()
		return nil, err
	}
	ps.mu.Lock()
	if old, ok := ps.conns[id]; ok {
		old.close()
	}
	ps.conns[id] = &peerConn{addr: addr, session: cs, transport: tr}
	ps.mu.Unlock()
	return cs, nil
}

func (ps *peerSet) drop(id string) { ps.dropSession(id, nil) }

// A failed call must not discard a replacement session opened concurrently.
func (ps *peerSet) dropSession(id string, failed *mcp.ClientSession) {
	ps.mu.Lock()
	c := ps.conns[id]
	if c == nil || (failed != nil && failed != c.session) {
		ps.mu.Unlock()
		return
	}
	delete(ps.conns, id)
	ps.mu.Unlock()
	c.close()
}

func (ps *peerSet) forget(id string) {
	ps.mu.Lock()
	delete(ps.contact, id)
	delete(ps.observed, id)
	var cancel context.CancelFunc
	if m := ps.maint[id]; m != nil {
		cancel = m.cancel
	}
	delete(ps.maint, id)
	ps.mu.Unlock()
	if cancel != nil {
		cancel() // before drop: closing a session waits for its requests in flight
	}
	ps.drop(id)
	ps.connecting.Delete(id)
}

func (ps *peerSet) closeAll() {
	ps.mu.Lock()
	conns := ps.conns
	ps.conns = map[string]*peerConn{}
	ps.mu.Unlock()
	for _, c := range conns {
		c.close()
	}
}

// The SDK also uses JSON-RPC errors to signal local session/transport
// closure. Those do not establish that the peer rejected or ran a tool.
func transportRPCError(e *jsonrpc.Error) bool {
	return e.Code == -32003 || e.Code == -32004 || e.Code == -32005
}

// withPeer may try several addresses to establish a session, but invokes fn
// at most once. After dispatch even an EOF can mean a write already ran.
func (ps *peerSet) withPeer(ctx context.Context, id string, fn func(*mcp.ClientSession) error) (addr string, tried []string, err error) {
	tried = ps.candidates(id)
	if len(tried) == 0 {
		return "", nil, errors.New("no known address yet; it appears once discovery hears the device or after pairing")
	}
	for i, a := range tried {
		var s *mcp.ClientSession
		s, err = ps.session(ctx, id, a)
		if err != nil {
			if ctx.Err() != nil {
				return "", tried[:i+1], ctx.Err()
			}
			ps.connected(id, a, false)
			ps.n.log.Debug("peer address failed", "peer", identity.Short(id), "addr", a, "error", err)
			continue
		}

		err = fn(s)
		if err == nil {
			now := time.Now()
			ps.markContact(id, now)
			ps.connected(id, a, true)
			if serr := ps.n.roster.Seen(id, a, now); serr != nil {
				ps.n.log.Warn("save peer address", "error", serr)
			}
		} else if ctx.Err() == nil {
			var rpcErr *jsonrpc.Error
			if !errors.As(err, &rpcErr) || transportRPCError(rpcErr) {
				ps.connected(id, a, false)
				ps.dropSession(id, s)
			}
		}
		return a, tried[:i+1], err
	}
	return "", tried, err
}

func (ps *peerSet) call(ctx context.Context, id, tool string, args json.RawMessage, agent string) (*mcp.CallToolResult, error) {
	p, ok := ps.n.roster.Get(id)
	if !ok {
		return provider.ErrorResult("device %s is not paired", identity.Short(id)), nil
	}
	params := &mcp.CallToolParams{Name: tool, Meta: mcp.Meta{metaAgent: agent}}
	if len(args) > 0 {
		params.Arguments = args
	}
	var res *mcp.CallToolResult
	addr, tried, err := ps.withPeer(ctx, id, func(s *mcp.ClientSession) error {
		var err error
		res, err = s.CallTool(ctx, params)
		return err
	})
	if err != nil {
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		var rpcErr *jsonrpc.Error
		if errors.As(err, &rpcErr) {
			if transportRPCError(rpcErr) {
				return provider.ErrorResult("no confirmed response from %s for %s: %s", p.Name, tool, rpcErr.Message), nil
			}
			return provider.ErrorResult("%s rejected %s: %s", p.Name, tool, rpcErr.Message), nil
		}
		// The SDK reports non-2xx statuses by their status text.
		if strings.Contains(err.Error(), http.StatusText(http.StatusForbidden)) {
			return provider.ErrorResult("%s refused the call: it no longer lists %s as paired (pair them again)", p.Name, ps.n.name), nil
		}
		if addr != "" {
			return provider.ErrorResult("no confirmed response from %s for %s: %v", p.Name, tool, err), nil
		}
		return provider.ErrorResult("%s is unreachable (tried %s): %v", p.Name, strings.Join(tried, ", "), err), nil
	}
	return res, nil
}

// refreshSoon retries a refresh a few times after pairing, while the other
// side may still be waiting for its user to confirm.
func (ps *peerSet) refreshSoon(id string) {
	ps.n.goRun(func() {
		for _, d := range []time.Duration{0, 2 * time.Second, 5 * time.Second, 15 * time.Second, 30 * time.Second} {
			select {
			case <-ps.n.ctx.Done():
				return
			case <-time.After(d):
			}
			ctx, cancel := context.WithTimeout(ps.n.ctx, 10*time.Second)
			err := ps.refresh(ctx, id)
			cancel()
			if err == nil {
				return
			}
		}
	})
}

// callRaw preserves transport failures so durable operations can distinguish an unanswered peer from a peer response.
func (ps *peerSet) callRaw(ctx context.Context, id, tool string, args json.RawMessage, agent string) (*mcp.CallToolResult, error) {
	if _, ok := ps.n.roster.Get(id); !ok {
		return nil, fmt.Errorf("paired peer %s was removed", identity.Short(id))
	}
	params := &mcp.CallToolParams{Name: tool, Meta: mcp.Meta{metaAgent: agent}}
	if len(args) > 0 {
		params.Arguments = args
	}
	var res *mcp.CallToolResult
	_, _, err := ps.withPeer(ctx, id, func(s *mcp.ClientSession) error {
		var callErr error
		res, callErr = s.CallTool(ctx, params)
		var rpcErr *jsonrpc.Error
		if errors.As(callErr, &rpcErr) && !transportRPCError(rpcErr) {
			return &peerCallError{err: callErr, response: true}
		}
		return callErr
	})
	if err != nil {
		var callErr *peerCallError
		if errors.As(err, &callErr) {
			return res, err
		}
		return res, &peerCallError{err: err}
	}
	return res, nil
}
