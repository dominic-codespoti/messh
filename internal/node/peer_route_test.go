package node

import (
	"bytes"
	"context"
	"crypto/tls"
	"crypto/x509"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"slices"
	"testing"
	"time"

	"messh/internal/discovery"
	"messh/internal/roster"
)

// routeNode is a node reduced to what routing needs (a roster and the peer
// set), so no background traffic from real peers interferes. Each peer is
// paired at addr.
func routeNode(t *testing.T, addr string, peers ...*Node) *Node {
	t.Helper()
	ro, err := roster.Load(filepath.Join(t.TempDir(), "roster.json"))
	if err != nil {
		t.Fatal(err)
	}
	n := &Node{roster: ro, sightings: map[string]discovery.Sighting{}}
	n.peers = newPeerSet(n)
	for _, p := range peers {
		if err := ro.Pair(p.ID(), p.name, addr, time.Now()); err != nil {
			t.Fatal(err)
		}
	}
	return n
}

// callAs runs a request through n's requirePeer as if the device owning cert
// had sent it from remote, advertising listenPort when it is not empty.
func callAs(n *Node, cert *x509.Certificate, remote, listenPort string) int {
	h := n.requirePeer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get(hdrListenPort) != "" {
			w.WriteHeader(http.StatusTeapot) // must not leak past the check
		}
	}))
	req, _ := http.NewRequestWithContext(context.Background(), http.MethodPost, "/mcp", bytes.NewReader(nil))
	req.RemoteAddr = remote
	if listenPort != "" {
		req.Header.Set(hdrListenPort, listenPort)
	}
	req.TLS = &tls.ConnectionState{PeerCertificates: []*x509.Certificate{cert}}
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	return rec.Code
}

func TestCallerAddressUsesSourceHostAndAdvertisedPort(t *testing.T) {
	raspi := startNode(t, "raspi")
	desktop := routeNode(t, "10.0.0.2:7600", raspi)
	knownPort := "7600"
	cert := raspi.id.Cert.Leaf

	for _, tc := range []struct {
		name, remote, port, want string // want "" = nothing recorded
	}{
		{"advertised port, not the ephemeral source port", "192.168.1.9:51515", "7519", "192.168.1.9:7519"},
		{"v4-mapped source", "[::ffff:192.168.1.9]:51515", "7519", "192.168.1.9:7519"},
		{"link-local source keeps its zone", "[fe80::1%eth0]:51515", "7519", "[fe80::1%eth0]:7519"},
		{"older peer: the roster's port", "192.168.1.9:51515", "", "192.168.1.9:" + knownPort},
		{"host injected through the header", "192.168.1.9:51515", "evil.example:80", ""},
		{"address list injected through the header", "192.168.1.9:51515", "7519,10.0.0.1:1", ""},
		{"port zero", "192.168.1.9:51515", "0", ""},
		{"port out of range", "192.168.1.9:51515", "70000", ""},
		{"no usable source", "pipe", "7519", ""},
		{"unspecified source", "0.0.0.0:51515", "7519", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			desktop.peers.forget(raspi.ID())
			if code := callAs(desktop, cert, tc.remote, tc.port); code != http.StatusOK {
				t.Fatalf("status %d: the advertised port header reached the handler, or the call was refused", code)
			}
			got := desktop.peers.observed[raspi.ID()].addr
			if got != tc.want {
				t.Fatalf("observed %q, want %q", got, tc.want)
			}
		})
	}
}

func TestUnpairedCallerIsNeverObserved(t *testing.T) {
	stranger := startNode(t, "stranger")
	raspi := startNode(t, "raspi")
	other := startNode(t, "other")
	desktop := routeNode(t, "10.0.0.2:7600", raspi, other)
	if code := callAs(desktop, stranger.id.Cert.Leaf, "192.168.1.9:51515", "7519"); code != http.StatusForbidden {
		t.Fatalf("status %d, want 403", code)
	}
	if len(desktop.peers.observed) != 0 {
		t.Fatalf("observed %v for an unpaired device", desktop.peers.observed)
	}
	// A paired peer cannot move another paired peer's route.
	callAs(desktop, raspi.id.Cert.Leaf, "192.168.1.9:51515", "7519")
	if _, ok := desktop.peers.observed[other.ID()]; ok {
		t.Fatal("a request from one peer recorded an address for another")
	}
}

func TestObservedAddressOrdering(t *testing.T) {
	raspi := startNode(t, "raspi")
	desktop := routeNode(t, "127.0.0.1:1", raspi)
	id := raspi.ID()
	for _, a := range []string{"127.0.0.1:2", "127.0.0.1:3", "127.0.0.1:4"} {
		if err := desktop.roster.Seen(id, a, time.Now()); err != nil {
			t.Fatal(err)
		}
	}
	rostered := func() []string { p, _ := desktop.roster.Get(id); return p.Addrs }
	if got := rostered(); !slices.Equal(got, []string{"127.0.0.1:4", "127.0.0.1:3", "127.0.0.1:2", "127.0.0.1:1"}) {
		t.Fatalf("roster = %v", got)
	}

	// News goes first and nothing is saved for hearing it.
	callAs(desktop, raspi.id.Cert.Leaf, "192.168.1.9:1", "7519")
	want := []string{"192.168.1.9:7519", "127.0.0.1:4", "127.0.0.1:3", "127.0.0.1:2", "127.0.0.1:1"}
	if got := desktop.peers.candidates(id); !slices.Equal(got, want) {
		t.Fatalf("candidates = %v, want %v", got, want)
	}
	if got := rostered(); got[0] != "127.0.0.1:4" || len(got) != 4 {
		t.Fatalf("hearing the caller changed the roster: %v", got)
	}

	// An address that failed to connect is tried last, until it works.
	desktop.peers.connected(id, "192.168.1.9:7519", false)
	if got := desktop.peers.candidates(id); got[len(got)-1] != "192.168.1.9:7519" || got[0] != "127.0.0.1:4" {
		t.Fatalf("candidates after a failure = %v", got)
	}
	callAs(desktop, raspi.id.Cert.Leaf, "192.168.1.9:2", "7519") // same address again
	if got := desktop.peers.candidates(id); got[len(got)-1] != "192.168.1.9:7519" {
		t.Fatalf("a repeated sighting forgave the failure: %v", got)
	}
	callAs(desktop, raspi.id.Cert.Leaf, "192.168.1.10:2", "7519") // moved again
	if got := desktop.peers.candidates(id); got[0] != "192.168.1.10:7519" {
		t.Fatalf("a new address was not preferred: %v", got)
	}
	desktop.peers.connected(id, "192.168.1.10:7519", false)
	desktop.peers.connected(id, "192.168.1.10:7519", true)
	if got := desktop.peers.candidates(id); got[0] != "192.168.1.10:7519" {
		t.Fatalf("a connection that worked did not restore the address: %v", got)
	}

	// An address the roster already holds never outranks the roster's first.
	callAs(desktop, raspi.id.Cert.Leaf, "127.0.0.1:9", "2")
	want = []string{"127.0.0.1:4", "127.0.0.1:2", "127.0.0.1:3", "127.0.0.1:1"}
	if got := desktop.peers.candidates(id); !slices.Equal(got, want) {
		t.Fatalf("candidates = %v, want %v", got, want)
	}
}

// After a DHCP move the peer's own heartbeat reveals its new address and the
// next connection finds it and remembers it.
func TestMovedPeerIsFoundThroughItsOwnHeartbeat(t *testing.T) {
	desktop := startNode(t, "desktop")
	raspi := startNode(t, "raspi")
	// Start with persisted pairings, as after a restart. A live pairing
	// handshake would start probes for the good route during this setup.
	now := time.Now()
	if err := desktop.roster.Pair(raspi.ID(), raspi.name, "127.0.0.1:1", now); err != nil {
		t.Fatal(err)
	}
	if err := raspi.roster.Pair(desktop.ID(), desktop.name, desktop.MeshAddr(), now); err != nil {
		t.Fatal(err)
	}
	if err := raspi.peers.refresh(t.Context(), desktop.ID()); err != nil {
		t.Fatalf("raspi's heartbeat: %v", err)
	}
	if got := desktop.peers.candidates(raspi.ID()); got[0] != raspi.MeshAddr() {
		t.Fatalf("candidates = %v, want %s first", got, raspi.MeshAddr())
	}
	if err := desktop.peers.refresh(t.Context(), raspi.ID()); err != nil {
		t.Fatalf("desktop could not reach the moved peer: %v", err)
	}
	if p, _ := desktop.roster.Get(raspi.ID()); p.Addrs[0] != raspi.MeshAddr() {
		t.Fatalf("roster = %v, want %s remembered first", p.Addrs, raspi.MeshAddr())
	}
}
