package node

import (
	"bytes"
	"context"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"messh/internal/approval"
	"messh/internal/grants"
)

func TestPeerDownloadsWithCopyReceipt(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("XDG_CONFIG_HOME", filepath.Join(home, ".config"))
	dir := filepath.Join(home, "Downloads")
	if err := os.Mkdir(dir, 0700); err != nil {
		t.Fatal(err)
	}
	pi, laptop := startFileNode(t, "pi"), startFileNode(t, "laptop")
	pair(t, laptop, pi)
	for sender, source := range map[*Node]string{pi: "ws/out", laptop: "ws/inbox"} {
		_, err := sender.grants.Create(grants.Grant{Subject: grants.Subject{DeviceID: sender.ID(), Agent: "sender"}, Kind: "file", Path: source, Actions: []string{"read"}, ExpiresAt: time.Now().Add(time.Hour)})
		if err != nil {
			t.Fatal(err)
		}
	}
	s := trustAgentSession(t, pi, registerTrustTestAgent(t, pi, "sender"))
	waitForTool(t, s, "laptop__file_download")
	if _, err := laptop.trust.Add(pi.ID(), "pi"); err != nil {
		t.Fatal(err)
	}
	payload := []byte{0, '\n', 0xff}
	writeWS(t, pi, "ws/out/samples.bin", payload)
	receipt := mustCopy(t, s, "ws/out/samples.bin", "laptop:ws/inbox/")
	args := map[string]string{"ref": receipt.DestRef, "sha256": receipt.SHA256}
	if res := callTool(t, s, "laptop__file_download", args); res.IsError {
		t.Fatal(resultText(res))
	}
	out := filepath.Join(dir, "samples.bin")
	if got, err := os.ReadFile(out); err != nil || !bytes.Equal(got, payload) {
		t.Fatalf("downloaded bytes = %x, err = %v", got, err)
	}
	if err := os.Remove(out); err != nil {
		t.Fatal(err)
	}
	if err := laptop.trust.Remove(pi.ID()); err != nil {
		t.Fatal(err)
	}
	res := callTool(t, s, "laptop__file_download", args)
	if !res.IsError || !strings.Contains(resultText(res), "no_matching_grant") {
		t.Fatalf("download after revocation: %s", resultText(res))
	}
	if _, err := os.Lstat(out); !os.IsNotExist(err) {
		t.Fatalf("revoked download touched destination: %v", err)
	}

	rev := trustAgentSession(t, laptop, registerTrustTestAgent(t, laptop, "sender"))
	waitForTool(t, rev, "pi__file_download")
	if _, err := pi.trust.Add(laptop.ID(), "laptop"); err != nil {
		t.Fatal(err)
	}
	receipt = mustCopy(t, rev, "ws/inbox/samples.bin", "pi:ws/inbox/returned.bin")
	if res := callTool(t, rev, "pi__file_download", map[string]string{"ref": receipt.DestRef, "sha256": receipt.SHA256}); res.IsError {
		t.Fatal(resultText(res))
	}
	if got, err := os.ReadFile(filepath.Join(dir, "returned.bin")); err != nil || !bytes.Equal(got, payload) {
		t.Fatalf("reverse download = %x, err = %v", got, err)
	}
}

// Run explicitly with MESSH_TEST_WAYLAND=1. Always create a private compositor;
// never observe or replace the developer's clipboard, even if the test fails.
func TestPeerClipboardInPrivateWaylandSession(t *testing.T) {
	if os.Getenv("MESSH_TEST_WAYLAND") != "1" {
		t.Skip("set MESSH_TEST_WAYLAND=1 to run with weston and wl-clipboard")
	}
	rt, err := os.MkdirTemp("", "messh-wl-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(rt) })
	t.Setenv("XDG_RUNTIME_DIR", rt)
	t.Setenv("XDG_CONFIG_HOME", rt)
	t.Setenv("HOME", rt)
	t.Setenv("DISPLAY", "")
	t.Setenv("XDG_SESSION_TYPE", "wayland")
	t.Setenv("WAYLAND_DISPLAY", "test-wayland")
	t.Setenv("WAYLAND_SOCKET", "")
	if err := os.Unsetenv("WAYLAND_SOCKET"); err != nil {
		t.Fatal(err)
	}
	weston := exec.Command("weston", "--backend=headless", "--fake-seat", "--renderer=pixman", "--shell=kiosk", "--no-config", "--socket=test-wayland", "--idle-time=0")
	weston.Stderr = os.Stderr
	if err := weston.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = weston.Process.Kill(); _ = weston.Wait() })
	waitFor(t, "private compositor", func() bool {
		_, err := os.Stat(filepath.Join(rt, "test-wayland"))
		return err == nil
	})
	surface := &scriptSurface{}
	pi := startTrustIntegrationNode(t, "pi", &scriptSurface{})
	laptop := startTrustIntegrationNode(t, "laptop", surface)
	pair(t, laptop, pi)
	s := trustAgentSession(t, pi, registerTrustTestAgent(t, pi, "sender"))
	waitForTool(t, s, "laptop__clipboard_set")
	const value = "pi → laptop\nsecond line\n"
	args := map[string]string{"text": value}
	surface.answer(approval.Answer{Allow: true})
	if res := callTool(t, s, "laptop__clipboard_set", args); res.IsError {
		t.Fatal(resultText(res))
	}
	const denied = "do not copy this"
	surface.answer(approval.Answer{Allow: false})
	if res := callTool(t, s, "laptop__clipboard_set", map[string]string{"text": denied}); !res.IsError || !strings.Contains(resultText(res), "denied") {
		t.Fatalf("denied call: %s", resultText(res))
	}
	prompts := surface.shown()
	b, err := json.Marshal(prompts)
	if err != nil || len(prompts) != 2 || strings.Contains(string(b), "second line") || strings.Contains(string(b), denied) {
		t.Fatal("clipboard approvals missing or disclosed submitted text")
	}
	ctx, cancel := context.WithTimeout(t.Context(), 4*time.Second)
	defer cancel()
	if got, err := exec.CommandContext(ctx, "wl-paste", "--no-newline").Output(); err != nil || string(got) != value {
		t.Fatalf("clipboard after denial = %q, err = %v", got, err)
	}

	rev := trustAgentSession(t, laptop, registerTrustTestAgent(t, laptop, "sender"))
	waitForTool(t, rev, "pi__clipboard_set")
	if _, err := pi.trust.Add(laptop.ID(), "laptop"); err != nil {
		t.Fatal(err)
	}
	const reply = "laptop → pi"
	if res := callTool(t, rev, "pi__clipboard_set", map[string]string{"text": reply}); res.IsError {
		t.Fatal(resultText(res))
	}
	reverseCtx, stop := context.WithTimeout(t.Context(), 4*time.Second)
	defer stop()
	if got, err := exec.CommandContext(reverseCtx, "wl-paste", "--no-newline").Output(); err != nil || string(got) != reply {
		t.Fatalf("reverse clipboard = %q, err = %v", got, err)
	}
}
