//go:build !windows

package downloads

import (
	"bytes"
	"context"
	"os"
	"path/filepath"
	"testing"

	"messh/internal/files"
	"messh/internal/provider"
	"messh/internal/state"
)

func TestParseUserDirLine(t *testing.T) {
	const home = "/home/u"
	for _, c := range []struct {
		line string
		want string // empty: ignored
	}{
		{`XDG_DOWNLOAD_DIR="$HOME/Downloads"`, "/home/u/Downloads"},
		{`  XDG_DOWNLOAD_DIR = "$HOME/My Files/dl"  `, "/home/u/My Files/dl"},
		{`XDG_DOWNLOAD_DIR="/mnt/data/dl/"`, "/mnt/data/dl"},
		{`XDG_DOWNLOAD_DIR="$HOME"`, home},
		{`XDG_DOWNLOAD_DIR="$HOME/"`, home},
		{`XDG_DOWNLOAD_DIR="$HOME/a\"b"`, `/home/u/a"b`},
		{`XDG_DOWNLOAD_DIR="$HOME/a\\b"`, `/home/u/a\b`},
		{`XDG_DOWNLOAD_DIR="Downloads"`, ""},        // relative
		{`XDG_DOWNLOAD_DIR="$HOMEWORK/dl"`, ""},     // not the home variable
		{`XDG_DOWNLOAD_DIR=$HOME/Downloads`, ""},    // unquoted
		{`XDG_DOWNLOAD_DIR="$HOME/Downloads`, ""},   // unterminated
		{`# XDG_DOWNLOAD_DIR="$HOME/x"`, ""},        // comment
		{`XDG_DOWNLOAD_DIRS="$HOME/x"`, ""},         // other key
		{`XDG_DOCUMENTS_DIR="$HOME/Documents"`, ""}, // other key
		{``, ""},
	} {
		got, ok := parseUserDirLine(c.line, home, "XDG_DOWNLOAD_DIR")
		if c.want == "" && ok || c.want != "" && (!ok || got != c.want) {
			t.Errorf("%q = %q, %v; want %q", c.line, got, ok, c.want)
		}
	}
}

// desktopEnv points HOME and XDG_CONFIG_HOME at a scratch home with the given
// user-dirs.dirs (none when empty) in the XDG config home.
func desktopEnv(t *testing.T, userDirs string) (home, cfg string) {
	t.Helper()
	home = t.TempDir()
	cfg = filepath.Join(t.TempDir(), "cfg")
	if err := os.MkdirAll(cfg, 0o700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("HOME", home)
	t.Setenv("XDG_CONFIG_HOME", cfg)
	t.Setenv("XDG_DOWNLOAD_DIR", filepath.Join(t.TempDir(), "env-must-be-ignored"))
	if userDirs != "" {
		if err := os.WriteFile(filepath.Join(cfg, "user-dirs.dirs"), []byte(userDirs), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	return home, cfg
}

func mkdir(t *testing.T, elem ...string) string {
	t.Helper()
	p := filepath.Join(elem...)
	if err := os.MkdirAll(p, 0o755); err != nil {
		t.Fatal(err)
	}
	return p
}

func TestUserDownloadsDirFollowsXDGConfiguration(t *testing.T) {
	t.Run("default folder without configuration", func(t *testing.T) {
		home, _ := desktopEnv(t, "")
		want := mkdir(t, home, "Downloads")
		if got, err := userDownloadsDir(); err != nil || got != want {
			t.Fatalf("got %q, %v; want %q", got, err, want)
		}
	})
	t.Run("custom folder below home", func(t *testing.T) {
		home, _ := desktopEnv(t, "XDG_DOCUMENTS_DIR=\"$HOME/Docs\"\nXDG_DOWNLOAD_DIR=\"$HOME/Incoming Files\"\n")
		mkdir(t, home, "Downloads") // the default must not win
		want := mkdir(t, home, "Incoming Files")
		if got, err := userDownloadsDir(); err != nil || got != want {
			t.Fatalf("got %q, %v; want %q", got, err, want)
		}
	})
	t.Run("absolute folder elsewhere", func(t *testing.T) {
		other := mkdir(t, t.TempDir(), "elsewhere")
		home, _ := desktopEnv(t, "XDG_DOWNLOAD_DIR=\""+other+"\"\n")
		mkdir(t, home, "Downloads")
		if got, err := userDownloadsDir(); err != nil || got != other {
			t.Fatalf("got %q, %v; want %q", got, err, other)
		}
	})
	t.Run("last assignment wins", func(t *testing.T) {
		home, _ := desktopEnv(t, "XDG_DOWNLOAD_DIR=\"$HOME/first\"\nXDG_DOWNLOAD_DIR=\"$HOME/second\"\n")
		mkdir(t, home, "first")
		want := mkdir(t, home, "second")
		if got, err := userDownloadsDir(); err != nil || got != want {
			t.Fatalf("got %q, %v; want %q", got, err, want)
		}
	})
	t.Run("default config location under home", func(t *testing.T) {
		home, _ := desktopEnv(t, "")
		t.Setenv("XDG_CONFIG_HOME", "relative/is/ignored")
		mkdir(t, home, ".config")
		if err := os.WriteFile(filepath.Join(home, ".config", "user-dirs.dirs"), []byte("XDG_DOWNLOAD_DIR=\"$HOME/Pulled\"\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		want := mkdir(t, home, "Pulled")
		if got, err := userDownloadsDir(); err != nil || got != want {
			t.Fatalf("got %q, %v; want %q", got, err, want)
		}
	})
	t.Run("disabled entry is honoured even when ~/Downloads exists", func(t *testing.T) {
		for _, entry := range []string{"$HOME/", "$HOME", "/"} {
			home, _ := desktopEnv(t, "XDG_DOWNLOAD_DIR=\""+entry+"\"\n")
			mkdir(t, home, "Downloads")
			_, err := userDownloadsDir()
			coded, ok := err.(*opError)
			if !ok || coded.code != CodeDownloadsMissing {
				t.Errorf("%q: err = %v, want %s", entry, err, CodeDownloadsMissing)
			}
		}
	})
	t.Run("unusable entry means unconfigured", func(t *testing.T) {
		home, _ := desktopEnv(t, "XDG_DOWNLOAD_DIR=\"relative/dir\"\n")
		want := mkdir(t, home, "Downloads")
		if got, err := userDownloadsDir(); err != nil || got != want {
			t.Fatalf("got %q, %v; want %q", got, err, want)
		}
	})
	t.Run("missing folder is reported, not created", func(t *testing.T) {
		home, _ := desktopEnv(t, "XDG_DOWNLOAD_DIR=\"$HOME/Nowhere\"\n")
		mkdir(t, home, "Downloads")
		_, err := userDownloadsDir()
		coded, ok := err.(*opError)
		if !ok || coded.code != CodeDownloadsMissing {
			t.Fatalf("err = %v", err)
		}
		if _, err := os.Stat(filepath.Join(home, "Nowhere")); err == nil {
			t.Fatal("folder was created")
		}
	})
	t.Run("a file is not a folder", func(t *testing.T) {
		home, _ := desktopEnv(t, "")
		if err := os.WriteFile(filepath.Join(home, "Downloads"), []byte("x"), 0o600); err != nil {
			t.Fatal(err)
		}
		if _, err := userDownloadsDir(); err == nil {
			t.Fatal("a regular file accepted as Downloads")
		}
	})
	t.Run("no home", func(t *testing.T) {
		desktopEnv(t, "")
		t.Setenv("HOME", "")
		if _, err := userDownloadsDir(); err == nil {
			t.Fatal("no home, no Downloads")
		}
	})
	t.Run("Downloads may itself be a link to another disk", func(t *testing.T) {
		home, _ := desktopEnv(t, "")
		target := mkdir(t, t.TempDir(), "bigdisk")
		if err := os.Symlink(target, filepath.Join(home, "Downloads")); err != nil {
			t.Skipf("symlinks unavailable: %v", err)
		}
		if _, err := userDownloadsDir(); err != nil {
			t.Fatal(err)
		}
	})
}

// A full call, resolving Downloads from the (redirected) desktop
// configuration as the node does.
func TestSavesIntoRedirectedDownloads(t *testing.T) {
	home, _ := desktopEnv(t, "XDG_DOWNLOAD_DIR=\"$HOME/Transfers/Inbox\"\n")
	genuine := mkdir(t, home, "Transfers", "Inbox")
	decoy := mkdir(t, home, "Downloads")

	root := t.TempDir()
	store, err := files.NewStore(state.Paths{Root: root})
	if err != nil {
		t.Fatal(err)
	}
	store.FreeSpace = func(string) (uint64, uint64, error) { return 1 << 40, 1 << 41, nil }
	p := New(store, func(provider.Caller, string, string) (bool, string) { return true, "trusted_device" })

	data := []byte("héllo \x00\xff\xfe binary and 日本語")
	ws := filepath.Join(root, "ws", "job")
	if err := os.MkdirAll(ws, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(ws, "payload.bin"), data, 0o600); err != nil {
		t.Fatal(err)
	}
	args := argsOf("ws/job/payload.bin", sum(data))

	ap, err := p.Approval(context.Background(), ToolName, args, caller)
	if err != nil {
		t.Fatal(err)
	}
	var shown string
	for _, d := range ap.Details {
		if d.Label == "Save as" {
			shown = d.Value
		}
	}
	if want := filepath.Join(genuine, "payload.bin"); shown != want {
		t.Fatalf("prompt shows %q, want %q", shown, want)
	}

	res, err := p.Call(context.Background(), ToolName, args, caller)
	if err != nil || res.IsError {
		t.Fatalf("call: %v %v", err, res)
	}
	got, err := os.ReadFile(filepath.Join(genuine, "payload.bin"))
	if err != nil || !bytes.Equal(got, data) {
		t.Fatalf("redirected Downloads has %q, %v", got, err)
	}
	for _, dir := range []string{genuine, decoy} {
		des, _ := os.ReadDir(dir)
		if dir == decoy && len(des) != 0 || dir == genuine && len(des) != 1 {
			t.Fatalf("%s holds %d entries", dir, len(des))
		}
	}
}
