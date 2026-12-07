//go:build !windows

package downloads

import (
	"io"
	"os"
	"path/filepath"
	"strings"
)

// userDownloadsDir finds the Downloads folder the way the desktop does: the
// XDG_DOWNLOAD_DIR entry of $XDG_CONFIG_HOME/user-dirs.dirs (default
// ~/.config/user-dirs.dirs), else ~/Downloads. Like GLib it reads only that
// file, never an XDG_DOWNLOAD_DIR environment variable. An entry that points
// at the home directory or the root (how a desktop disables the folder) means
// there is no Downloads folder, even if ~/Downloads exists. The folder must
// already exist; it is never created.
func userDownloadsDir() (string, error) {
	home, err := os.UserHomeDir()
	if err != nil || !filepath.IsAbs(home) {
		return "", noDownloads()
	}
	home = filepath.Clean(home)
	cfg := os.Getenv("XDG_CONFIG_HOME")
	if !filepath.IsAbs(cfg) {
		cfg = filepath.Join(home, ".config")
	}
	dir, ok := userDirEntry(filepath.Join(cfg, "user-dirs.dirs"), home, "XDG_DOWNLOAD_DIR")
	switch {
	case !ok:
		dir = filepath.Join(home, "Downloads")
	case dir == home || dir == string(filepath.Separator):
		return "", noDownloads() // the owner switched the folder off
	}
	return checkDir(dir)
}

// userDirEntry returns the absolute path configured for key in a user-dirs
// file. The last valid assignment wins, as when the shell sources the file.
func userDirEntry(file, home, key string) (string, bool) {
	f, err := os.Open(file)
	if err != nil {
		return "", false
	}
	defer f.Close()
	data, err := io.ReadAll(io.LimitReader(f, 1<<20))
	if err != nil {
		return "", false
	}
	var found string
	for _, line := range strings.Split(string(data), "\n") {
		if v, ok := parseUserDirLine(line, home, key); ok {
			found = v
		}
	}
	return found, found != ""
}

// parseUserDirLine understands KEY="$HOME/Sub" and KEY="/abs/path". Other
// values (relative paths, unquoted text) are ignored.
func parseUserDirLine(line, home, key string) (string, bool) {
	line = strings.TrimSpace(line)
	rest, ok := strings.CutPrefix(line, key)
	if !ok {
		return "", false
	}
	rest, ok = strings.CutPrefix(strings.TrimLeft(rest, " \t"), "=")
	if !ok {
		return "", false
	}
	rest, ok = strings.CutPrefix(strings.TrimLeft(rest, " \t"), `"`)
	if !ok {
		return "", false
	}
	var b strings.Builder
	closed := false
	for i := 0; i < len(rest) && !closed; i++ {
		switch c := rest[i]; c {
		case '\\':
			if i+1 < len(rest) {
				i++
				b.WriteByte(rest[i])
			}
		case '"':
			closed = true
		default:
			b.WriteByte(c)
		}
	}
	if !closed {
		return "", false
	}
	v := b.String()
	switch {
	case v == "$HOME":
		return home, true
	case strings.HasPrefix(v, "$HOME/"):
		return filepath.Join(home, v[len("$HOME"):]), true
	case filepath.IsAbs(v):
		return filepath.Clean(v), true
	}
	return "", false
}
