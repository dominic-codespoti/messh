//go:build linux

package clipboard

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"strings"
	"syscall"
	"time"
)

// waitDelay bounds how long Run waits for the helper's I/O after the helper
// itself has exited or been killed.
const waitDelay = 2 * time.Second

// helperEnvKeys are the only variables a clipboard helper inherits. The
// session variables come from the node's own environment: nothing is guessed
// or synthesized, so a node started outside the desktop session reports that
// plainly instead of writing to some other display.
var helperEnvKeys = []string{
	"PATH", "HOME", "TMPDIR",
	"WAYLAND_DISPLAY", "XDG_RUNTIME_DIR",
	"DISPLAY", "XAUTHORITY",
}

type linuxBackend struct {
	getenv   func(string) string
	lookPath func(string) (string, error)
}

func newBackend() backend {
	return &linuxBackend{getenv: os.Getenv, lookPath: exec.LookPath}
}

// helper is a resolved clipboard program. Text goes in on stdin only, never
// in argv, and there is no shell.
type helper struct {
	path   string
	name   string
	target string
	args   []string
}

// resolve picks the clipboard helper for the node's session: wl-copy on
// Wayland, otherwise xclip or xsel on X11. A Wayland session whose wl-copy is
// missing may still use xclip/xsel through XWayland when DISPLAY is set.
func (b *linuxBackend) resolve() (helper, error) {
	wayland := b.getenv("WAYLAND_DISPLAY") != ""
	x11 := b.getenv("DISPLAY") != ""
	if !wayland && !x11 {
		return helper{}, errf(CodeNoSession, "this device has no graphical session for the messh node: neither WAYLAND_DISPLAY nor DISPLAY is set in its environment, so there is no desktop clipboard to write")
	}
	if wayland {
		if path, err := b.lookPath("wl-copy"); err == nil {
			return helper{
				path: path, name: "wl-copy", target: "Wayland clipboard (wl-copy)",
				args: []string{"--type", "text/plain;charset=utf-8"},
			}, nil
		}
	}
	if x11 {
		if path, err := b.lookPath("xclip"); err == nil {
			return helper{
				path: path, name: "xclip", target: "X11 clipboard (xclip)",
				args: []string{"-selection", "clipboard", "-in", "-target", "UTF8_STRING"},
			}, nil
		}
		if path, err := b.lookPath("xsel"); err == nil {
			return helper{
				path: path, name: "xsel", target: "X11 clipboard (xsel)",
				args: []string{"--clipboard", "--input"},
			}, nil
		}
	}
	if wayland && !x11 {
		return helper{}, errf(CodeToolMissing, "clipboard_set needs wl-copy (the wl-clipboard package) on a Wayland session, and it is not on the node's PATH")
	}
	return helper{}, errf(CodeToolMissing, "clipboard_set needs xclip or xsel on an X11 session, and neither is on the node's PATH")
}

func (b *linuxBackend) Check() (string, error) {
	h, err := b.resolve()
	if err != nil {
		return "", err
	}
	return h.target, nil
}

func (b *linuxBackend) helperEnv() []string {
	env := make([]string, 0, len(helperEnvKeys))
	for _, k := range helperEnvKeys {
		if v := b.getenv(k); v != "" {
			env = append(env, k+"="+v)
		}
	}
	return env
}

// Set runs the helper with the text on stdin and waits for the helper
// process itself to exit. wl-copy, xclip and xsel all read their input
// completely, then fork a background process that keeps serving the
// selection after the foreground process (and this call) is done, which is
// how the clipboard outlives the tool call.
//
// Those background processes inherit the helper's stdout and stderr, so
// neither may be a pipe we wait on: a pipe would only reach EOF when the
// clipboard is next replaced, and Run would hang until then. Both are
// /dev/null, which also means helper output is never read, so it cannot end
// up in an error. Stdin is a pipe, but the helper reads it to EOF before
// forking, and WaitDelay bounds the rest. Errors name the helper and its
// exit status only.
func (b *linuxBackend) Set(ctx context.Context, text string) (string, error) {
	h, err := b.resolve()
	if err != nil {
		return "", err
	}
	cmd := exec.CommandContext(ctx, h.path, h.args...)
	cmd.Env = b.helperEnv()
	cmd.Dir = "/"
	cmd.Stdin = strings.NewReader(text)
	cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
	cmd.WaitDelay = waitDelay

	err = cmd.Run()
	if err == nil || (errors.Is(err, exec.ErrWaitDelay) && cmd.ProcessState != nil && cmd.ProcessState.Success()) {
		return h.name, nil
	}
	if ctxErr := ctx.Err(); ctxErr != nil {
		if errors.Is(ctxErr, context.DeadlineExceeded) {
			return "", errf(CodeTimeout, "%s did not finish in time; the clipboard may be unchanged", h.name)
		}
		return "", errf(CodeFailed, "the clipboard write was cancelled")
	}
	var exit *exec.ExitError
	if errors.As(err, &exit) {
		if code := exit.ExitCode(); code >= 0 {
			return "", errf(CodeFailed, "%s failed (exit status %d)", h.name, code)
		}
		return "", errf(CodeFailed, "%s was terminated by a signal", h.name)
	}
	return "", errf(CodeFailed, "could not run %s", h.name)
}
