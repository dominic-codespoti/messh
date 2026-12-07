package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/netip"
	"os"
	"regexp"
	"runtime"
	"slices"
	"strings"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"messh/internal/buildinfo"
	"messh/internal/control"
	"messh/internal/gateway"
	"messh/internal/identity"
	"messh/internal/netcheck"
)

// heardWindow is how recent an announcement must be to count as "heard now";
// nodes announce every 30 s.
const heardWindow = 2 * time.Minute

// peerEnd is one end of the tested path. Build and version are filled only
// from what that device itself reported.
type peerEnd struct {
	Name      string          `json:"name"`
	ID        string          `json:"id"`
	Version   string          `json:"version,omitempty"`
	Build     *buildinfo.Info `json:"build,omitempty"`
	Addresses []string        `json:"addresses,omitempty"` // only with --show-addresses
}

// peerReport is what `messh status --check --peer NAME --json` prints.
type peerReport struct {
	Host string `json:"host"`
	OS   string `json:"os"`
	Peer string `json:"peer"` // as typed
	// Direction is the one path tested: this device calling the peer. The
	// reverse is a separate path and is never inferred from this one.
	Direction string  `json:"direction"`
	Reverse   string  `json:"reverse"`
	Local     peerEnd `json:"local"`
	Remote    peerEnd `json:"remote"`
	// Verified is true only when an authenticated node_info call to the peer
	// returned the peer's own identity.
	Verified bool             `json:"verified"`
	Checks   []netcheck.Check `json:"checks"`
}

func (r peerReport) fails() int { return netcheck.Report{Checks: r.Checks}.Count(netcheck.Fail) }

// runPeerCheck is `messh status --check --peer NAME`, run on the sender: it
// separates what this node has observed (discovery), what it has recorded
// (pairing, reachability) from a live, read-only authenticated node_info call
// to the peer. A step the evidence does not cover is reported as such, never
// guessed.
func runPeerCheck(c *Context) error {
	ref := strings.TrimSpace(c.String("peer"))
	if ref == "" {
		return usageErrorf("--peer needs a device name, handle or ID")
	}
	paths, err := c.Paths()
	if err != nil {
		return err
	}
	timeout := c.Duration("timeout")
	if timeout <= 0 {
		return usageErrorf("--timeout must be positive")
	}
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()

	host, _ := os.Hostname()
	rep := peerReport{Host: host, OS: runtime.GOOS, Peer: ref}
	show := c.Bool("show-addresses")

	n := netcheck.LoadNode(ctx, paths)
	if !n.Running {
		rep.Remote.Name = ref
		rep.Direction = "this device -> " + ref
		rep.Checks = []netcheck.Check{
			{ID: "node", Status: netcheck.Fail, Finding: "messh node " + n.Problem, Fix: []string{"messh node"}},
			notVerified("discovery", "the local node is not running"),
			notVerified("pairing", "the local node is not running"),
			notVerified("reachability", "the local node is not running"),
			notVerified("call node_info", "the local node is not running"),
		}
		return emitPeerReport(c, rep)
	}
	if n.PeersErr != nil {
		return fmt.Errorf("cannot list paired devices: %w", n.PeersErr)
	}
	st := n.Status
	rep.Local = peerEnd{Name: st.Name, ID: st.ID, Version: st.Version, Build: &st.Build}

	dev, paired, err := findPeer(n, ref)
	if err != nil {
		return err
	}
	rep.Remote = peerEnd{Name: dev.Name, ID: dev.ID}
	rep.Direction = st.Name + " -> " + dev.Name
	rep.Reverse = dev.Name + " -> " + st.Name + ": not tested; run on " + dev.Name + ": " +
		"messh status --check --peer " + quoteName(st.Name)

	var known []string // addresses of the peer, withheld from output unless asked
	var sighting *control.Sighting
	if n.SeenErr == nil {
		for i := range n.Seen {
			if n.Seen[i].ID == dev.ID {
				sighting = &n.Seen[i]
				known = append(known, n.Seen[i].Addr)
			}
		}
	}
	var peer control.PeerStatus
	if paired {
		for _, p := range n.Peers {
			if p.ID == dev.ID {
				peer = p
				known = append(known, p.Addrs...)
			}
		}
	}
	if show {
		rep.Remote.Addresses = slices.Compact(slices.Sorted(slices.Values(known)))
	}
	redact := func(s string) string { return redactAddresses(s, known, show) }

	now := time.Now()
	rep.Checks = append(rep.Checks,
		netcheck.Check{ID: "node", Status: netcheck.OK, Finding: fmt.Sprintf("this device's node %s (%s) is running, %s",
			st.Name, identity.Short(st.ID), describeBuild(st.Version, &st.Build))},
		discoveryPeerCheck(n, dev, sighting, now, show),
	)
	pair := pairingPeerCheck(dev, paired, peer, sighting)
	rep.Checks = append(rep.Checks, pair, reachabilityPeerCheck(dev, paired, peer, now, show))

	if !paired {
		rep.Checks = append(rep.Checks, notVerified("call node_info", dev.Name+" is not paired, so no call was attempted"))
		return emitPeerReport(c, rep)
	}

	call, remote := callNodeInfo(ctx, c, n, dev, timeout, redact)
	rep.Checks = append(rep.Checks, call)
	if call.Status == netcheck.OK {
		rep.Verified = true
		rep.Remote.Name = firstNonEmpty(remote.Name, rep.Remote.Name)
		rep.Remote.Version = remote.MesshVersion
		if remote.MesshVersion != "" || remote.MesshBuild != (buildinfo.Info{}) {
			b := remote.MesshBuild
			rep.Remote.Build = &b
		}
	}
	rep.Checks = append(rep.Checks, buildsCheck(rep))
	return emitPeerReport(c, rep)
}

func emitPeerReport(c *Context, rep peerReport) error {
	if err := c.Emit(rep, func(w io.Writer) {
		fmt.Fprintf(w, "messh status --check --peer %s on %s (%s)\n", quoteName(rep.Peer), rep.Host, rep.OS)
		fmt.Fprintf(w, "Tested path: %s (this device calling the peer)\n", rep.Direction)
		fmt.Fprintf(w, "This device: %s\n", describeEnd(rep.Local, "not known"))
		remoteWhat := "build not reported (needs a successful call)"
		if rep.Remote.Build != nil || rep.Remote.Version != "" {
			remoteWhat = ""
		}
		fmt.Fprintf(w, "Peer:        %s\n\n", describeEnd(rep.Remote, remoteWhat))
		netcheck.Report{Checks: rep.Checks}.Render(w)
		if rep.Reverse != "" {
			fmt.Fprintf(w, "\nReverse path %s\n", rep.Reverse)
		}
		if len(rep.Remote.Addresses) > 0 {
			fmt.Fprintf(w, "\nPeer addresses known to this device: %s\n", strings.Join(rep.Remote.Addresses, ", "))
		}
	}); err != nil {
		return err
	}
	if n := rep.fails(); n > 0 {
		return fmt.Errorf("%d check(s) failed", n)
	}
	return nil
}

func describeEnd(e peerEnd, noBuild string) string {
	if e.Name == "" && e.ID == "" {
		return "unknown"
	}
	s := e.Name
	if e.ID != "" {
		s += " (" + identity.Short(e.ID) + ")"
	}
	if e.Build != nil || e.Version != "" {
		return s + ", " + describeBuild(e.Version, e.Build)
	}
	if noBuild != "" {
		s += ", " + noBuild
	}
	return s
}

// describeBuild is "VERSION (build N, channel C)", from whatever was reported.
func describeBuild(version string, b *buildinfo.Info) string {
	if b != nil && version == "" {
		version = b.Version
	}
	if b == nil {
		return "version " + version
	}
	out := "version " + version + " (build " + fmt.Sprint(b.Build)
	if b.Channel != "" {
		out += ", channel " + b.Channel
	}
	if b.Commit != "" && !strings.Contains(version, b.Commit[:min(len(b.Commit), 7)]) {
		out += ", commit " + b.Commit[:min(len(b.Commit), 12)]
	}
	return out + ")"
}

func notVerified(id, why string) netcheck.Check {
	return netcheck.Check{ID: id, Status: netcheck.Unknown, Finding: "not verified: " + why}
}

func firstNonEmpty(a, b string) string {
	if a != "" {
		return a
	}
	return b
}

// quoteName quotes a device name for a command line when it needs it.
func quoteName(s string) string {
	if s == "" || strings.ContainsAny(s, " \t\"'$`\\") {
		return `"` + strings.NewReplacer(`\`, `\\`, `"`, `\"`).Replace(s) + `"`
	}
	return s
}

func pairedNodes(n netcheck.Node) []gateway.Node {
	nodes := []gateway.Node{{ID: n.Status.ID, Name: n.Status.Name, Self: true}}
	for _, p := range n.Peers {
		nodes = append(nodes, gateway.Node{ID: p.ID, Name: p.Name})
	}
	return nodes
}

// findPeer resolves ref the way the gateway resolves a device for mesh_call:
// handle, then name (case-insensitive), then ID or unique ID prefix of at
// least 4 characters, among this device and its paired devices. A device that
// is only heard on the LAN is matched by name or ID and reported as unpaired.
func findPeer(n netcheck.Node, ref string) (dev gateway.Node, paired bool, err error) {
	found := matchDevices(pairedNodes(n), ref)
	switch {
	case len(found) == 1 && found[0].Self:
		return dev, false, usageErrorf("%q is this device; --peer names another device (messh status lists the paired ones)", ref)
	case len(found) == 1:
		return found[0], true, nil
	case len(found) > 1:
		return dev, false, ambiguousDevices(ref, found)
	}
	var heard []gateway.Node
	if n.SeenErr == nil {
		seen := map[string]bool{}
		for _, s := range n.Seen {
			if s.ID != n.Status.ID && !seen[s.ID] {
				seen[s.ID] = true
				heard = append(heard, gateway.Node{ID: s.ID, Name: s.Name})
			}
		}
	}
	found = matchDevices(heard, ref)
	switch len(found) {
	case 1:
		return found[0], false, nil
	case 0:
		var names []string
		for _, p := range n.Peers {
			names = append(names, p.Name)
		}
		have := "no paired devices"
		if len(names) > 0 {
			have = "paired: " + strings.Join(names, ", ")
		}
		return dev, false, withHint(usageErrorf("no paired or LAN-heard device matches %q (%s)", ref, have), "messh status --discover")
	}
	return dev, false, ambiguousDevices(ref, found)
}

func ambiguousDevices(ref string, found []gateway.Node) error {
	parts := make([]string, 0, len(found))
	for _, d := range found {
		parts = append(parts, fmt.Sprintf("%s (%s)", d.Name, identity.Short(d.ID)))
	}
	return usageErrorf("%q matches %d devices: %s; use the device ID", ref, len(found), strings.Join(parts, ", "))
}

// matchDevices returns the devices of the first matching tier: handle, name,
// then ID or ID prefix (4+ characters), as the gateway's mesh_call does.
func matchDevices(nodes []gateway.Node, ref string) []gateway.Node {
	lower := strings.ToLower(strings.TrimSpace(ref))
	handles := gateway.Handles(nodes)
	tiers := []func(gateway.Node) bool{
		func(d gateway.Node) bool { return handles[d.ID] == lower },
		func(d gateway.Node) bool { return strings.EqualFold(d.Name, strings.TrimSpace(ref)) },
		func(d gateway.Node) bool {
			id := strings.ToLower(d.ID)
			return id == lower || (len(lower) >= 4 && strings.HasPrefix(id, lower))
		},
	}
	for _, match := range tiers {
		var found []gateway.Node
		for _, d := range nodes {
			if match(d) {
				found = append(found, d)
			}
		}
		if len(found) > 0 {
			return found
		}
	}
	return nil
}

func discoveryPeerCheck(n netcheck.Node, dev gateway.Node, s *control.Sighting, now time.Time, show bool) netcheck.Check {
	c := netcheck.Check{ID: "discovery"}
	const caveat = "an observation of multicast reaching this device only; it does not show whether the peer's mesh port is reachable"
	switch {
	case n.SeenErr != nil:
		c.Status, c.Finding = netcheck.Unknown, "not verified: cannot list LAN sightings: "+n.SeenErr.Error()
	case s == nil:
		c.Status, c.Finding = netcheck.Warn, fmt.Sprintf("no announcement from %s is in this node's record; %s", dev.Name, caveat)
	default:
		age := now.Sub(s.Seen).Round(time.Second)
		where := ""
		if show {
			where = " from " + s.Addr
		}
		if age <= heardWindow {
			c.Status, c.Finding = netcheck.OK, fmt.Sprintf("announcement from %s heard %s ago%s; %s", dev.Name, age, where, caveat)
		} else {
			c.Status, c.Finding = netcheck.Warn, fmt.Sprintf("last announcement from %s was %s ago%s, none in the last %s; %s", dev.Name, age, where, heardWindow, caveat)
		}
	}
	return c
}

func pairingPeerCheck(dev gateway.Node, paired bool, p control.PeerStatus, s *control.Sighting) netcheck.Check {
	c := netcheck.Check{ID: "pairing"}
	if !paired {
		c.Status = netcheck.Fail
		c.Finding = fmt.Sprintf("this device does not list %s (%s) as paired", dev.Name, identity.Short(dev.ID))
		if s != nil {
			c.Finding += "; it was heard on the LAN"
		}
		c.Fix = []string{"messh pair " + quoteName(dev.Name) + "   (the other device runs: messh pair accept)"}
		return c
	}
	since := ""
	if !p.PairedAt.IsZero() {
		since = " since " + p.PairedAt.Format(time.DateOnly)
	}
	c.Status = netcheck.OK
	c.Finding = fmt.Sprintf("this device lists %s (%s) as paired%s; this is this device's record only, whether %s still lists this device is shown by the call", dev.Name, identity.Short(dev.ID), since, dev.Name)
	return c
}

func reachabilityPeerCheck(dev gateway.Node, paired bool, p control.PeerStatus, now time.Time, show bool) netcheck.Check {
	c := netcheck.Check{ID: "reachability"}
	if !paired {
		return notVerified(c.ID, dev.Name+" is not paired")
	}
	last := "never"
	if !p.LastSeen.IsZero() {
		last = now.Sub(p.LastSeen).Round(time.Second).String() + " ago"
	}
	addrs := fmt.Sprintf("%d known address(es)", len(p.Addrs))
	if show && len(p.Addrs) > 0 {
		addrs += ": " + strings.Join(p.Addrs, ", ")
	}
	const caveat = "from this node's records, not a probe made now"
	switch {
	case len(p.Addrs) == 0:
		c.Status = netcheck.Warn
		c.Finding = "no known address for " + dev.Name + "; one appears when discovery hears it or it connects"
	case p.Online:
		c.Status, c.Finding = netcheck.OK, fmt.Sprintf("contact with %s recorded recently (last %s), %s; %s", dev.Name, last, addrs, caveat)
	default:
		c.Status, c.Finding = netcheck.Warn, fmt.Sprintf("no recent contact with %s recorded (last %s), %s; %s", dev.Name, last, addrs, caveat)
	}
	return c
}

// nodeInfoResult is the part of the peer's node_info answer this check reads.
type nodeInfoResult struct {
	ID           string         `json:"id"`
	Name         string         `json:"name"`
	MesshVersion string         `json:"messh_version"`
	MesshBuild   buildinfo.Info `json:"messh_build"`
}

// callNodeInfo makes one authenticated, read-only node_info call to the peer
// through this device's own node (the same path `messh call NAME__node_info`
// takes), addressed by the peer's exact ID.
func callNodeInfo(ctx context.Context, c *Context, n netcheck.Node, dev gateway.Node, timeout time.Duration, redact func(string) string) (netcheck.Check, nodeInfoResult) {
	chk := netcheck.Check{ID: "call node_info"}
	var info nodeInfoResult
	fail := func(finding string, fix ...string) (netcheck.Check, nodeInfoResult) {
		chk.Status, chk.Finding, chk.Fix = netcheck.Fail, finding, fix
		return chk, info
	}
	paths, err := c.Paths()
	if err != nil {
		return fail(err.Error())
	}
	start := time.Now()
	s, err := localSession(ctx, paths)
	if err != nil {
		return fail("could not open this device's agent endpoint: " + redact(oneLineText(err.Error())))
	}
	defer s.Close()
	// A released daemon may expose per-device tools to its CLI rather than the
	// compact dispatcher. Discover the local surface; send only one peer call.
	var params *mcp.CallToolParams
	direct := gateway.Handles(pairedNodes(n))[dev.ID] + "__node_info"
	for tool, err := range s.Tools(ctx, nil) {
		if err != nil {
			return fail("could not list this device's agent tools: " + redact(oneLineText(err.Error())))
		}
		if tool.Name == "mesh_call" {
			params = &mcp.CallToolParams{Name: "mesh_call", Arguments: map[string]any{"device": dev.ID, "tool": "node_info"}}
			break
		}
		if tool.Name == direct {
			params = &mcp.CallToolParams{Name: direct, Arguments: map[string]any{}}
			break
		}
	}
	if params == nil {
		return fail("no call was sent: this device's agent endpoint does not expose node_info for " + dev.Name)
	}
	res, err := s.CallTool(ctx, params)
	if err != nil {
		if ctx.Err() != nil {
			return fail(fmt.Sprintf("no answer within %s; not verified", timeout))
		}
		return fail("the call to this device's node failed: " + redact(oneLineText(err.Error())))
	}
	if res.IsError {
		return classifyCallFailure(dev.Name, redact(oneLineText(toolErrorText(res))), timeout, ctx)
	}
	raw, _ := json.Marshal(res.StructuredContent)
	if res.StructuredContent == nil || json.Unmarshal(raw, &info) != nil {
		info = nodeInfoResult{}
		for _, t := range callTexts(res) {
			if json.Unmarshal([]byte(t), &info) == nil {
				break
			}
		}
	}
	if info.ID == "" {
		return fail(dev.Name + " answered node_info without a device ID, so its identity is not verified")
	}
	if info.ID != dev.ID {
		return fail(fmt.Sprintf("the answer to node_info came from device %s (%s), not the expected %s (%s)",
			info.Name, identity.Short(info.ID), dev.Name, identity.Short(dev.ID)))
	}
	chk.Status = netcheck.OK
	chk.Finding = fmt.Sprintf("authenticated read-only node_info answered by %s (%s) in %s",
		info.Name, identity.Short(info.ID), time.Since(start).Round(time.Millisecond))
	return chk, info
}

// classifyCallFailure words a mesh_call error by what its text establishes.
// The text is the node's own; no cause beyond it is claimed.
func classifyCallFailure(name, text string, timeout time.Duration, ctx context.Context) (netcheck.Check, nodeInfoResult) {
	chk := netcheck.Check{ID: "call node_info", Status: netcheck.Fail}
	switch {
	case errors.Is(ctx.Err(), context.DeadlineExceeded) || strings.Contains(text, "deadline exceeded"):
		chk.Finding = fmt.Sprintf("no answer within %s; not verified (%s)", timeout, text)
	case containsAny(text, "no confirmed response from ", "server is closing", "client is closing", "rejected by transport"):
		// Older nodes describe SDK transport closure as a peer rejection.
		chk.Finding = "the connection to " + name + " failed during the call, which does not show that " + name + " answered: " + text
	case strings.Contains(text, " is unreachable (tried "):
		chk.Finding = "no connection to " + name + " was established, so nothing past connecting is verified: " + text
	case strings.Contains(text, "refused the call: it no longer lists"):
		chk.Finding = "connected, but " + name + " refused this device: " + text
		chk.Fix = []string{"on " + name + ": messh status   (check which devices are paired)"}
	case strings.Contains(text, " rejected node_info: "):
		chk.Finding = name + " answered but rejected node_info: " + text
	case strings.Contains(text, `has no tool "node_info"`):
		chk.Finding = "no call was sent: this device's tool list for " + name + " has no node_info: " + text
	default:
		chk.Finding = "the call returned an error: " + text
	}
	return chk, nodeInfoResult{}
}

func containsAny(s string, subs ...string) bool {
	return slices.ContainsFunc(subs, func(sub string) bool { return strings.Contains(s, sub) })
}

// buildsCheck compares the two builds; a difference is reported as a fact,
// never as the cause of anything.
func buildsCheck(rep peerReport) netcheck.Check {
	c := netcheck.Check{ID: "builds"}
	if rep.Remote.Build == nil && rep.Remote.Version == "" {
		return notVerified(c.ID, rep.Remote.Name+"'s build is known only from a successful node_info call")
	}
	local, remote := describeBuild(rep.Local.Version, rep.Local.Build), describeBuild(rep.Remote.Version, rep.Remote.Build)
	if rep.Local.Version == rep.Remote.Version && (rep.Local.Build == nil || rep.Remote.Build == nil || *rep.Local.Build == *rep.Remote.Build) {
		c.Status, c.Finding = netcheck.OK, "same build on both devices: "+local
		return c
	}
	c.Status = netcheck.Warn
	c.Finding = fmt.Sprintf("builds differ: %s %s; %s %s. A difference alone does not show it causes a failure", rep.Local.Name, local, rep.Remote.Name, remote)
	return c
}

var (
	ipv4Addr = regexp.MustCompile(`\b\d{1,3}(?:\.\d{1,3}){3}(?::\d{1,5})?\b`)
	ipv6Addr = regexp.MustCompile(`\[[0-9A-Fa-f:.]*:[0-9A-Fa-f:.]*\](?::\d{1,5})?`)
)

const withheld = "<address withheld>"

// redactAddresses hides the peer's known addresses and any other IP literal
// from an error text unless the user asked to see addresses.
func redactAddresses(s string, known []string, show bool) string {
	if show {
		return s
	}
	for _, a := range known {
		if a == "" {
			continue
		}
		s = strings.ReplaceAll(s, a, withheld)
		if ap, err := netip.ParseAddrPort(a); err == nil {
			s = strings.ReplaceAll(s, ap.Addr().String(), withheld)
		}
	}
	s = ipv6Addr.ReplaceAllString(s, withheld)
	return ipv4Addr.ReplaceAllString(s, withheld)
}

// oneLineText keeps a multi-line error on one table row.
func oneLineText(s string) string { return strings.Join(strings.Fields(s), " ") }
