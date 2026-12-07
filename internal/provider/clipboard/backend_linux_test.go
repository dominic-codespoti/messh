//go:build linux

package clipboard

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"messh/internal/provider"
)

// session builds a linuxBackend whose environment and PATH are fully
// controlled: only the named helper scripts exist.
func session(t *testing.T, env map[string]string, helpers map[string]string) (*linuxBackend, string) {
	t.Helper()
	dir := t.TempDir()
	for name, body := range helpers {
		script := "#!/bin/sh\n" + strings.ReplaceAll(body, "$D", dir) + "\n"
		if err := os.WriteFile(filepath.Join(dir, name), []byte(script), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	env = cloneEnv(env)
	env["PATH"] = "/usr/bin:/bin"
	return &linuxBackend{
		getenv: func(k string) string { return env[k] },
		lookPath: func(name string) (string, error) {
			p := filepath.Join(dir, name)
			if _, err := os.Stat(p); err != nil {
				return "", errors.New("not found")
			}
			return p, nil
		},
	}, dir
}

func cloneEnv(m map[string]string) map[string]string {
	c := map[string]string{}
	for k, v := range m {
		c[k] = v
	}
	return c
}

// killBackground stops the stand-in "selection owner" a fake helper left
// running, as a real helper's background process would be.
func killBackground(t *testing.T, dir string) {
	t.Helper()
	t.Cleanup(func() {
		if b, err := os.ReadFile(filepath.Join(dir, "pid")); err == nil {
			if pid, err := strconv.Atoi(strings.TrimSpace(string(b))); err == nil {
				syscall.Kill(pid, syscall.SIGKILL)
			}
		}
	})
}

func TestResolve(t *testing.T) {
	all := map[string]string{"wl-copy": "", "xclip": "", "xsel": ""}
	for _, tc := range []struct {
		name    string
		env     map[string]string
		helpers map[string]string
		want    string // helper name, or error code
	}{
		{"headless", nil, all, CodeNoSession},
		{"headless even with tools", map[string]string{"XDG_SESSION_TYPE": "wayland"}, all, CodeNoSession},
		{"wayland", map[string]string{"WAYLAND_DISPLAY": "wayland-1"}, all, "wl-copy"},
		{"wayland with xwayland prefers wl-copy", map[string]string{"WAYLAND_DISPLAY": "wayland-1", "DISPLAY": ":0"}, all, "wl-copy"},
		{"wayland without wl-copy", map[string]string{"WAYLAND_DISPLAY": "wayland-1"}, map[string]string{"xclip": ""}, CodeToolMissing},
		{"xwayland falls back to xclip", map[string]string{"WAYLAND_DISPLAY": "wayland-1", "DISPLAY": ":0"}, map[string]string{"xclip": ""}, "xclip"},
		{"x11 prefers xclip", map[string]string{"DISPLAY": ":0"}, all, "xclip"},
		{"x11 xsel", map[string]string{"DISPLAY": ":0"}, map[string]string{"xsel": ""}, "xsel"},
		{"x11 without tools", map[string]string{"DISPLAY": ":0"}, map[string]string{"wl-copy": ""}, CodeToolMissing},
	} {
		t.Run(tc.name, func(t *testing.T) {
			b, _ := session(t, tc.env, tc.helpers)
			h, err := b.resolve()
			if err != nil {
				if codeOf(err) != tc.want {
					t.Fatalf("resolve err = %v (code %q), want %s", err, codeOf(err), tc.want)
				}
				return
			}
			if h.name != tc.want {
				t.Fatalf("resolved %s, want %s", h.name, tc.want)
			}
		})
	}
}

// daemonizing mimics wl-copy/xclip/xsel: read all of stdin, record argv,
// fork a background owner that keeps the inherited stdout/stderr open, exit 0.
const daemonizing = `printf '%s\n' "$@" > $D/args
cat > $D/stdin
echo "background owner noise" >&2
sleep 60 &
echo $! > $D/pid
exit 0`

func TestSetDeliversTextOnStdinAndDoesNotWaitForBackgroundOwner(t *testing.T) {
	text := "line one\r\nline two\n\t日本語 😀 e\u0301 $(touch /tmp/pwn) `x` 'q' \"d\"\n" + strings.Repeat("0123456789", 20000)[:60000]
	for _, tc := range []struct {
		name string
		env  map[string]string
		argv string
	}{
		{"wl-copy", map[string]string{"WAYLAND_DISPLAY": "wayland-1"}, "--type\ntext/plain;charset=utf-8\n"},
		{"xclip", map[string]string{"DISPLAY": ":0"}, "-selection\nclipboard\n-in\n-target\nUTF8_STRING\n"},
		{"xsel", map[string]string{"DISPLAY": ":0"}, "--clipboard\n--input\n"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			b, dir := session(t, tc.env, map[string]string{tc.name: daemonizing})
			killBackground(t, dir)
			start := time.Now()
			method, err := b.Set(context.Background(), text)
			if err != nil || method != tc.name {
				t.Fatalf("Set = %q, %v", method, err)
			}
			if took := time.Since(start); took > waitDelay-500*time.Millisecond {
				t.Fatalf("Set waited %v for the background owner", took)
			}
			got, _ := os.ReadFile(filepath.Join(dir, "stdin"))
			if string(got) != text {
				t.Fatalf("helper stdin = %d bytes, want exactly the %d byte text", len(got), len(text))
			}
			args, _ := os.ReadFile(filepath.Join(dir, "args"))
			if string(args) != tc.argv {
				t.Fatalf("argv = %q, want %q", args, tc.argv)
			}
			if _, err := os.Stat("/tmp/pwn"); err == nil {
				t.Fatal("text was interpreted by a shell")
			}
			// The background owner outlives Set: that is what keeps the clipboard.
			pid, _ := os.ReadFile(filepath.Join(dir, "pid"))
			n, _ := strconv.Atoi(strings.TrimSpace(string(pid)))
			if syscall.Kill(n, 0) != nil {
				t.Fatal("background owner is gone")
			}
		})
	}
}

func TestSetFailureNeverReportsHelperOutput(t *testing.T) {
	text := "hunter2-secret-text and a second line"
	// The helper echoes the text, whole and in part, on both stdout and
	// stderr, then fails; none of it may reach the error.
	b, _ := session(t, map[string]string{"WAYLAND_DISPLAY": "wayland-1"}, map[string]string{
		"wl-copy": "cat > /dev/null\n" +
			"echo \"Failed to connect: " + text + "\" >&2\n" +
			"echo \"partial: hunter2-secre\" >&2\n" +
			"echo \"partial: ond line\"\n" +
			"exit 1",
	})
	_, err := b.Set(context.Background(), text)
	if codeOf(err) != CodeFailed || err.Error() != "wl-copy failed (exit status 1)" {
		t.Fatalf("err = %v", err)
	}
	for _, f := range append(fragments(text), "Failed to connect", "partial") {
		if strings.Contains(err.Error(), f) {
			t.Fatalf("error contains helper output %q: %v", f, err)
		}
	}
	// And through the provider, as the caller sees it.
	res, callErr := (&Provider{be: b}).Call(context.Background(), ToolSet, argsJSON(t, text), provider.Caller{})
	if callErr != nil || !res.IsError {
		t.Fatalf("call = %v, %v", res, callErr)
	}
	serialized, _ := json.Marshal(res)
	assertNoFragments(t, "serialized error result", string(serialized), text)
	if strings.Contains(string(serialized), "Failed to connect") {
		t.Fatalf("helper output reached the result: %s", serialized)
	}
}

func TestSetStartupIsBounded(t *testing.T) {
	// A helper that never finishes: the call returns on the deadline, with
	// no pipe left for Run to wait on.
	b, _ := session(t, map[string]string{"DISPLAY": ":0"}, map[string]string{"xclip": "exec sleep 60"})
	ctx, cancel := context.WithTimeout(context.Background(), 300*time.Millisecond)
	defer cancel()
	start := time.Now()
	_, err := b.Set(ctx, "text")
	if codeOf(err) != CodeTimeout {
		t.Fatalf("err = %v", err)
	}
	if took := time.Since(start); took > 3*time.Second {
		t.Fatalf("took %v", took)
	}
}

func TestSetCancelledIsNotATimeout(t *testing.T) {
	b, _ := session(t, map[string]string{"DISPLAY": ":0"}, map[string]string{"xclip": "exec sleep 60"})
	ctx, cancel := context.WithCancel(context.Background())
	time.AfterFunc(100*time.Millisecond, cancel)
	if _, err := b.Set(ctx, "text"); codeOf(err) != CodeFailed {
		t.Fatalf("err = %v", err)
	}
}

func TestSetHeadlessNeverRunsAHelper(t *testing.T) {
	b, dir := session(t, nil, map[string]string{"wl-copy": "touch $D/ran", "xclip": "touch $D/ran"})
	if _, err := b.Set(context.Background(), "text"); codeOf(err) != CodeNoSession {
		t.Fatalf("err = %v", err)
	}
	if _, err := os.Stat(filepath.Join(dir, "ran")); err == nil {
		t.Fatal("a helper ran without a session")
	}
}

func TestHelperGetsOnlySessionEnvironmentAndNothingSynthesized(t *testing.T) {
	b, dir := session(t, map[string]string{
		"WAYLAND_DISPLAY": "wayland-1", "XDG_RUNTIME_DIR": "/run/user/1000",
		"AWS_SECRET_ACCESS_KEY": "nope", "MESH_TOKEN": "nope",
	}, map[string]string{"wl-copy": "cat > /dev/null\nenv > $D/env"})
	if _, err := b.Set(context.Background(), "text"); err != nil {
		t.Fatal(err)
	}
	raw, _ := os.ReadFile(filepath.Join(dir, "env"))
	env := string(raw)
	for _, want := range []string{"WAYLAND_DISPLAY=wayland-1", "XDG_RUNTIME_DIR=/run/user/1000", "PATH=/usr/bin:/bin"} {
		if !strings.Contains(env, want) {
			t.Errorf("helper env lacks %s:\n%s", want, env)
		}
	}
	for _, bad := range []string{"AWS_SECRET", "MESH_TOKEN", "DISPLAY=:"} {
		if strings.Contains(env, bad) {
			t.Errorf("helper env has %s:\n%s", bad, env)
		}
	}
}
