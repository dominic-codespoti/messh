//go:build linux

package downloads

import (
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"testing"
)

// File systems without renameat2 flags (NFS, some FUSE mounts) take the hard
// link path; it must refuse existing names just as strictly.
func TestLinkFallbackNeverReplaces(t *testing.T) {
	dir := t.TempDir()
	from, to := filepath.Join(dir, "staged"), filepath.Join(dir, "final")
	if err := os.WriteFile(from, []byte("new"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(to, []byte("old"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := linkNoReplace(from, to); !errors.Is(err, fs.ErrExist) {
		t.Fatalf("err = %v, want fs.ErrExist", err)
	}
	if b, _ := os.ReadFile(to); string(b) != "old" {
		t.Fatalf("existing file replaced by %q", b)
	}

	dangling := filepath.Join(dir, "dangling")
	if err := os.Symlink(filepath.Join(dir, "nowhere"), dangling); err != nil {
		t.Fatal(err)
	}
	if err := linkNoReplace(from, dangling); !errors.Is(err, fs.ErrExist) {
		t.Fatalf("dangling link: err = %v, want fs.ErrExist", err)
	}

	fresh := filepath.Join(dir, "fresh")
	if err := linkNoReplace(from, fresh); err != nil {
		t.Fatal(err)
	}
	if b, _ := os.ReadFile(fresh); string(b) != "new" {
		t.Fatalf("content %q", b)
	}
	if _, err := os.Stat(from); err == nil {
		t.Fatal("staged name must be removed after linking")
	}
}
