package main

import (
	"bytes"
	"context"
	"encoding/json"
	"strings"
	"testing"
	"time"

	"messh/internal/control"
	"messh/internal/netcheck"
	"messh/internal/node"
	"messh/internal/state"
)

// pairTestNodes pairs initiator with acceptor through the CLI.
func pairTestNodes(t *testing.T, acceptor *node.Node, pathsAcceptor, pathsInitiator state.Paths) {
	t.Helper()
	stateA := []string{"--state", pathsAcceptor.Root}
	stateB := []string{"--state", pathsInitiator.Root}
	if code, _, _ := runJSON(t, append([]string{"pair", "accept"}, stateA...)); code != 0 {
		t.Fatalf("pair accept: exit %d", code)
	}
	code, started, _ := runJSON(t, append([]string{"pair", acceptor.MeshAddr()}, stateB...))
	outID, _ := started["id"].(string)
	pairCode, _ := started["code"].(string)
	if code != 0 || outID == "" || pairCode == "" {
		t.Fatalf("pair target: exit %d, %v", code, started)
	}
	_, reqs := runJSONList(t, append([]string{"pair", "requests"}, stateA...))
	if len(reqs) != 1 {
		t.Fatalf("pair requests: got %d, want 1", len(reqs))
	}
	inID, _ := reqs[0]["id"].(string)
	if c, _, stderr := runJSON(t, append([]string{"pair", "approve", inID, "--code", pairCode}, stateA...)); c != 0 {
		t.Fatalf("pair approve: exit %d (%s)", c, stderr)
	}
	if c, v, stderr := runJSON(t, append([]string{"pair", "confirm", outID, "--code", pairCode, "--wait", "10s"}, stateB...)); c != 0 || v["state"] != "paired" {
		t.Fatalf("pair confirm: exit %d, %v (%s)", c, v, stderr)
	}
	// A roster entry can be visible before the CLI gateway has published its
	// tools. Wait for the exact surface the following peer check will call.
	deadline := time.Now().Add(10 * time.Second)
	for {
		_, tools := runJSONList(t, append([]string{"tools"}, stateB...))
		for _, tool := range tools {
			if tool["name"] == acceptor.Name()+"__node_info" {
				return
			}
		}
		if time.Now().After(deadline) {
			t.Fatalf("initiator never exposed %s__node_info", acceptor.Name())
		}
		time.Sleep(50 * time.Millisecond)
	}
}

type peerCheckJSON struct {
	Peer      string `json:"peer"`
	Direction string `json:"direction"`
	Reverse   string `json:"reverse"`
	Verified  bool   `json:"verified"`
	Local     struct {
		Name    string         `json:"name"`
		ID      string         `json:"id"`
		Version string         `json:"version"`
		Build   map[string]any `json:"build"`
	} `json:"local"`
	Remote struct {
		Name      string         `json:"name"`
		ID        string         `json:"id"`
		Version   string         `json:"version"`
		Build     map[string]any `json:"build"`
		Addresses []string       `json:"addresses"`
	} `json:"remote"`
	Checks []netcheck.Check `json:"checks"`
}

func (r peerCheckJSON) check(t *testing.T, id string) netcheck.Check {
	t.Helper()
	for _, c := range r.Checks {
		if c.ID == id {
			return c
		}
	}
	t.Fatalf("report has no %q check: %+v", id, r.Checks)
	return netcheck.Check{}
}

func runPeerCheckJSON(t *testing.T, args ...string) (code int, rep peerCheckJSON, raw, stderr string) {
	t.Helper()
	stdin, tty := blockingStdin()
	var out, errOut bytes.Buffer
	code = run(append(args, "--json"), stdin, tty, &out, &errOut)
	if strings.TrimSpace(out.String()) != "" {
		if err := json.Unmarshal(out.Bytes(), &rep); err != nil {
			t.Fatalf("stdout is not the peer report: %v\n%s", err, out.String())
		}
	}
	return code, rep, out.String(), errOut.String()
}

func TestStatusCheckPeerVerifiesWithAuthenticatedCall(t *testing.T) {
	a, pathsA := startTestNode(t, "alpha")
	b, pathsB := startTestNode(t, "beta")
	pairTestNodes(t, a, pathsA, pathsB)
	stateB := []string{"--state", pathsB.Root}

	// From beta (which paired to alpha's address) toward alpha.
	code, rep, raw, stderr := runPeerCheckJSON(t, append([]string{"status", "--check", "--peer", "ALPHA", "--timeout", "20s"}, stateB...)...)
	if code != exitOK {
		t.Fatalf("exit %d, want 0: %s\n%s", code, stderr, raw)
	}
	if !rep.Verified || rep.Remote.ID != a.ID() || rep.Local.ID != b.ID() {
		t.Fatalf("report = %+v, want verified call to alpha from beta", rep)
	}
	if call := rep.check(t, "call node_info"); call.Status != netcheck.OK {
		t.Fatalf("call check = %+v, want ok", call)
	}
	if rep.Remote.Build == nil || rep.Remote.Version == "" || rep.Local.Build == nil {
		t.Fatalf("builds missing from a successful call: local %+v remote %+v", rep.Local, rep.Remote)
	}
	if rep.check(t, "pairing").Status != netcheck.OK || rep.check(t, "builds").Status != netcheck.OK {
		t.Fatalf("pairing/builds = %+v", rep.Checks)
	}
	if !strings.Contains(rep.Direction, "beta") || !strings.Contains(rep.Direction, "alpha") || !strings.Contains(rep.Reverse, "not tested") {
		t.Fatalf("direction %q reverse %q: want the tested path named and the reverse marked not tested", rep.Direction, rep.Reverse)
	}
	// Discovery was not running in this test: that is reported as not observed, not as a failure.
	if d := rep.check(t, "discovery"); d.Status != netcheck.Warn {
		t.Fatalf("discovery = %+v, want warn (nothing heard)", d)
	}
	if strings.Contains(raw, a.MeshAddr()) || len(rep.Remote.Addresses) != 0 {
		t.Fatalf("report leaks the peer address by default:\n%s", raw)
	}

	// Name, handle-free ID prefix and a human run all reach the same device.
	if code, rep, _, stderr := runPeerCheckJSON(t, append([]string{"status", "--check", "--peer", a.ID()[:8]}, stateB...)...); code != exitOK || !rep.Verified {
		t.Fatalf("ID prefix: exit %d verified %v (%s)", code, rep.Verified, stderr)
	}
	stdin, tty := blockingStdin()
	var out, errOut bytes.Buffer
	if c := run(append([]string{"status", "--check", "--peer", "alpha"}, stateB...), stdin, tty, &out, &errOut); c != exitOK {
		t.Fatalf("human exit %d: %s", c, errOut.String())
	}
	for _, want := range []string{"call node_info", "discovery", "pairing", "Tested path: beta -> alpha", "Reverse path"} {
		if !strings.Contains(out.String(), want) {
			t.Errorf("human report lacks %q:\n%s", want, out.String())
		}
	}
	if strings.Contains(out.String(), a.MeshAddr()) {
		t.Fatalf("human report leaks the peer address:\n%s", out.String())
	}

	// Opting in shows the addresses the node knows.
	_, rep, _, _ = runPeerCheckJSON(t, append([]string{"status", "--check", "--peer", "alpha", "--show-addresses"}, stateB...)...)
	if !strings.Contains(strings.Join(rep.Remote.Addresses, " "), a.MeshAddr()) {
		t.Fatalf("--show-addresses: remote addresses %v lack %s", rep.Remote.Addresses, a.MeshAddr())
	}
}

func TestStatusCheckPeerFailureNamesWhatWasNotEstablished(t *testing.T) {
	a, pathsA := startTestNode(t, "alpha")
	b, pathsB := startTestNode(t, "beta")
	pairTestNodes(t, a, pathsA, pathsB)
	stateB := []string{"--state", pathsB.Root}
	addr := a.MeshAddr()
	a.Close()

	start := time.Now()
	code, rep, raw, _ := runPeerCheckJSON(t, append([]string{"status", "--check", "--peer", "alpha", "--timeout", "10s"}, stateB...)...)
	if code != exitFailure {
		t.Fatalf("exit %d, want %d for a failed call:\n%s", code, exitFailure, raw)
	}
	if time.Since(start) > 15*time.Second {
		t.Fatalf("check took %s, want it bounded by --timeout", time.Since(start))
	}
	call := rep.check(t, "call node_info")
	if rep.Verified || call.Status != netcheck.Fail ||
		!(strings.Contains(call.Finding, "no connection") || strings.Contains(call.Finding, "does not show that alpha answered")) {
		t.Fatalf("verified %v call %+v, want a failed call that does not claim the peer answered", rep.Verified, call)
	}
	if rep.check(t, "pairing").Status != netcheck.OK {
		t.Fatalf("pairing = %+v: this device's own record is still true", rep.check(t, "pairing"))
	}
	if bc := rep.check(t, "builds"); bc.Status != netcheck.Unknown || !strings.Contains(bc.Finding, "not verified") {
		t.Fatalf("builds = %+v, want not verified without a call", bc)
	}
	if rep.Remote.Build != nil || rep.Remote.Version != "" || rep.Local.ID != b.ID() {
		t.Fatalf("remote build %+v version %q reported without an answer", rep.Remote.Build, rep.Remote.Version)
	}
	if strings.Contains(raw, addr) {
		t.Fatalf("failure text leaks the peer address:\n%s", raw)
	}
}

// The peer can have dropped this device while this device still lists it: the
// pairing check holds only this side's record, and the call shows the refusal.
func TestStatusCheckPeerOneSidedPairing(t *testing.T) {
	a, pathsA := startTestNode(t, "alpha")
	_, pathsB := startTestNode(t, "beta")
	pairTestNodes(t, a, pathsA, pathsB)
	if c, _, stderr := runJSON(t, []string{"unpair", "beta", "--state", pathsA.Root}); c != 0 {
		t.Fatalf("unpair: exit %d (%s)", c, stderr)
	}
	// beta still lists alpha, alpha no longer lists beta.
	code, rep, raw, _ := runPeerCheckJSON(t, "status", "--check", "--peer", "alpha", "--timeout", "20s", "--state", pathsB.Root)
	if code != exitFailure || rep.Verified {
		t.Fatalf("exit %d verified %v, want a failed call:\n%s", code, rep.Verified, raw)
	}
	if p := rep.check(t, "pairing"); p.Status != netcheck.OK || !strings.Contains(p.Finding, "this device's record only") {
		t.Fatalf("pairing = %+v, want this side's record, flagged as not verifying the other side", p)
	}
	if call := rep.check(t, "call node_info"); call.Status != netcheck.Fail || !strings.Contains(call.Finding, "refused") || len(call.Fix) == 0 {
		t.Fatalf("call = %+v, want the peer's refusal and a pairing check", call)
	}
}

func TestStatusCheckPeerWithoutNodeReportsNotVerified(t *testing.T) {
	code, rep, raw, _ := runPeerCheckJSON(t, "status", "--check", "--peer", "alpha", "--state", t.TempDir())
	if code != exitFailure {
		t.Fatalf("exit %d, want %d:\n%s", code, exitFailure, raw)
	}
	if n := rep.check(t, "node"); n.Status != netcheck.Fail {
		t.Fatalf("node = %+v, want fail", n)
	}
	for _, id := range []string{"discovery", "pairing", "reachability", "call node_info"} {
		if c := rep.check(t, id); c.Status != netcheck.Unknown || !strings.HasPrefix(c.Finding, "not verified") {
			t.Errorf("%s = %+v, want unknown, not verified", id, c)
		}
	}
}

func TestStatusCheckPeerUnknownDeviceIsAUsageError(t *testing.T) {
	_, pathsA := startTestNode(t, "alpha")
	var stdout, stderr bytes.Buffer
	stdin, tty := blockingStdin()
	code := run([]string{"status", "--check", "--peer", "nobody", "--state", pathsA.Root, "--json"}, stdin, tty, &stdout, &stderr)
	if code != exitUsage || !strings.Contains(stderr.String(), "nobody") || !strings.Contains(stderr.String(), "no paired devices") {
		t.Fatalf("exit %d stderr %s, want a usage error naming the device and what is paired", code, stderr.String())
	}
	stdout.Reset()
	stderr.Reset()
	code = run([]string{"status", "--check", "--peer", "alpha", "--state", pathsA.Root, "--json"}, stdin, tty, &stdout, &stderr)
	if code != exitUsage || !strings.Contains(stderr.String(), "this device") {
		t.Fatalf("self: exit %d stderr %s, want a usage error that --peer is this device", code, stderr.String())
	}
}

func TestStatusPeerFlagsNeedCheckAndPeer(t *testing.T) {
	for _, args := range [][]string{
		{"status", "--peer", "alpha"},
		{"status", "--show-addresses"},
		{"status", "--timeout", "5s"},
		{"status", "--check", "--show-addresses"},
		{"status", "--check", "--timeout", "5s"},
	} {
		var stdout, stderr bytes.Buffer
		code := run(append(args, "--state", t.TempDir()), strings.NewReader(""), false, &stdout, &stderr)
		if code != exitUsage {
			t.Errorf("%v: exit %d, want %d (%s)", args, code, exitUsage, stderr.String())
		}
	}
}

func TestFindPeerSeparatesPairedFromHeard(t *testing.T) {
	const selfID, aID, bID, cID = "selfid0000", "aaaa111111", "aaaa222222", "cccc333333"
	n := netcheck.Node{
		Running: true,
		Status:  control.Status{ID: selfID, Name: "Pi"},
		Peers: []control.PeerStatus{
			{ID: aID, Name: "Dom"},
			{ID: bID, Name: "dom-two"},
		},
		Seen: []control.Sighting{{ID: cID, Name: "Garage", Addr: "10.0.0.9:7519"}, {ID: selfID, Name: "Pi"}},
	}
	for _, tc := range []struct {
		ref        string
		wantID     string
		wantPaired bool
		wantErr    string
	}{
		{"dom", aID, true, ""},                   // name, case-insensitive
		{"dom-two", bID, true, ""},               // handle
		{bID, bID, true, ""},                     // exact ID
		{"aaaa1", aID, true, ""},                 // unique ID prefix
		{"aaaa", "", false, "matches 2 devices"}, // ambiguous prefix
		{"garage", cID, false, ""},               // heard, not paired
		{"cccc", cID, false, ""},                 // heard, by prefix
		{"pi", "", false, "this device"},
		{"nobody", "", false, "no paired or LAN-heard device"},
	} {
		dev, paired, err := findPeer(n, tc.ref)
		if tc.wantErr != "" {
			if err == nil || !strings.Contains(err.Error(), tc.wantErr) {
				t.Errorf("%q: err = %v, want containing %q", tc.ref, err, tc.wantErr)
			}
			continue
		}
		if err != nil || dev.ID != tc.wantID || paired != tc.wantPaired {
			t.Errorf("%q: got %s paired=%v err=%v, want %s paired=%v", tc.ref, dev.ID, paired, err, tc.wantID, tc.wantPaired)
		}
	}
}

func TestPairingCheckForHeardDeviceDoesNotClaimPairing(t *testing.T) {
	dev, paired, err := findPeer(netcheck.Node{
		Running: true,
		Status:  control.Status{ID: "self", Name: "Pi"},
		Seen:    []control.Sighting{{ID: "cccc333333", Name: "Garage", Addr: "10.0.0.9:7519", Seen: time.Now()}},
	}, "garage")
	if err != nil || paired {
		t.Fatalf("findPeer = %v paired=%v, want an unpaired heard device", err, paired)
	}
	c := pairingPeerCheck(dev, false, control.PeerStatus{}, &control.Sighting{})
	if c.Status != netcheck.Fail || !strings.Contains(c.Finding, "does not list") || !strings.Contains(c.Finding, "heard on the LAN") || len(c.Fix) == 0 {
		t.Fatalf("pairing = %+v, want fail naming that it was only heard, with a pair fix", c)
	}
}

func TestCallFailureWordingClaimsOnlyWhatTheTextShows(t *testing.T) {
	ctx := context.Background()
	for _, tc := range []struct {
		text      string
		want      string
		mustNotBe string
	}{
		{"Garage is unreachable (tried <address withheld>, <address withheld>): dial tcp: connection refused", "no connection to Garage was established", ""},
		{"no confirmed response from Garage for node_info: rejected by transport", "does not show that Garage answered", "answered but"},
		{"Garage rejected node_info: rejected by transport", "does not show that Garage answered", "answered but"},
		{"Garage rejected node_info: server is closing", "does not show that Garage answered", "answered but"},
		{"Garage rejected node_info: method not found", "Garage answered but rejected node_info", ""},
		{"Dom refused the call: it no longer lists Pi as paired (pair them again)", "refused this device", ""},
		{"mesh_call: device garage has no tool \"node_info\"; call mesh_tools", "no call was sent", ""},
		{"node_info on garage: context deadline exceeded", "no answer within 5s", ""},
		{"approval denied", "the call returned an error: approval denied", ""},
	} {
		chk, info := classifyCallFailure("Garage", tc.text, 5*time.Second, ctx)
		if chk.Status != netcheck.Fail || !strings.Contains(chk.Finding, tc.want) || info.ID != "" {
			t.Errorf("%q: got %+v, want a fail containing %q", tc.text, chk, tc.want)
		}
		if tc.mustNotBe != "" && strings.Contains(chk.Finding, tc.mustNotBe) {
			t.Errorf("%q: finding claims %q: %s", tc.text, tc.mustNotBe, chk.Finding)
		}
	}
}

func TestRedactAddresses(t *testing.T) {
	text := "Garage is unreachable (tried 192.168.1.5:7519, [fe80::1]:7519, 100.64.0.2:7519): dial tcp 192.168.1.5:7519: connect: refused; host 192.168.1.5"
	got := redactAddresses(text, []string{"192.168.1.5:7519", "100.64.0.2:7519"}, false)
	for _, leak := range []string{"192.168", "fe80", "100.64", "7519"} {
		if strings.Contains(got, leak) {
			t.Errorf("redacted text still has %q: %s", leak, got)
		}
	}
	if !strings.Contains(got, "Garage is unreachable") || !strings.Contains(got, "connect: refused") {
		t.Errorf("redaction removed the explanation: %s", got)
	}
	if redactAddresses(text, nil, true) != text {
		t.Error("with show=true the text must be unchanged")
	}
}

// Plain `status --json` keeps its released shape, `status --check` is the same
// read-only report `doctor` prints, and neither needs the node.
func TestStatusCheckAloneMatchesDoctorAndPlainStatusIsUnchanged(t *testing.T) {
	_, paths := startTestNode(t, "alpha")
	state := []string{"--state", paths.Root}

	code, st, stderr := runJSON(t, append([]string{"status"}, state...))
	if code != exitOK {
		t.Fatalf("status: exit %d (%s)", code, stderr)
	}
	for _, key := range []string{"id", "name", "version", "build", "mesh", "local", "started"} {
		if _, ok := st[key]; !ok {
			t.Errorf("plain status JSON lost %q: %v", key, st)
		}
	}
	for _, key := range []string{"checks", "peers", "direction"} {
		if _, ok := st[key]; ok {
			t.Errorf("plain status JSON gained %q: %v", key, st)
		}
	}

	// A node-less state directory: the OS checks still run and the report names the stopped node.
	empty := []string{"--state", t.TempDir()}
	var reports [2]netcheck.Report
	for i, cmd := range [][]string{{"status", "--check"}, {"doctor"}} {
		stdin, tty := blockingStdin()
		var out, errOut bytes.Buffer
		run(append(append([]string{}, cmd...), append(empty, "--json")...), stdin, tty, &out, &errOut)
		if err := json.Unmarshal(out.Bytes(), &reports[i]); err != nil {
			t.Fatalf("%v: stdout is not the netcheck report: %v\n%s", cmd, err, out.String())
		}
	}
	for i, rep := range reports {
		if rep.Host == "" || len(rep.Checks) == 0 || rep.Checks[0].ID != "node" || rep.Checks[0].Status != netcheck.Fail {
			t.Errorf("report %d = %+v, want the netcheck report starting with a failed node check", i, rep.Checks)
		}
	}
	if len(reports[0].Checks) != len(reports[1].Checks) {
		t.Errorf("status --check has %d checks, doctor %d", len(reports[0].Checks), len(reports[1].Checks))
	}

	// Human headings name the command that was run.
	for cmd, want := range map[string]string{"status": "messh status --check on ", "doctor": "messh doctor on "} {
		args := []string{cmd}
		if cmd == "status" {
			args = append(args, "--check")
		}
		stdin, tty := blockingStdin()
		var out, errOut bytes.Buffer
		run(append(args, empty...), stdin, tty, &out, &errOut)
		if !strings.HasPrefix(out.String(), want) {
			t.Errorf("%v heading = %q, want prefix %q", args, strings.SplitN(out.String(), "\n", 2)[0], want)
		}
	}
}
