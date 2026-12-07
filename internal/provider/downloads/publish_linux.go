//go:build linux

package downloads

import (
	"errors"
	"io/fs"
	"os"
	"syscall"

	"golang.org/x/sys/unix"
)

// publishNoReplace gives the staged file its final name only if nothing, not
// even a dangling symbolic link, has that name. renameat2(RENAME_NOREPLACE)
// is atomic; file systems without it (NFS, some FUSE) get a hard link, which
// is atomic and refuses an existing name just the same.
func publishNoReplace(from, to string) error {
	err := unix.Renameat2(unix.AT_FDCWD, from, unix.AT_FDCWD, to, unix.RENAME_NOREPLACE)
	if err == nil || errors.Is(err, fs.ErrExist) {
		return err
	}
	if !errors.Is(err, syscall.ENOSYS) && !errors.Is(err, syscall.EINVAL) && !errors.Is(err, syscall.ENOTSUP) {
		return err
	}
	return linkNoReplace(from, to)
}

func linkNoReplace(from, to string) error {
	if err := os.Link(from, to); err != nil {
		var le *os.LinkError
		if errors.As(err, &le) && !errors.Is(err, fs.ErrExist) {
			switch {
			case errors.Is(le.Err, syscall.EPERM), errors.Is(le.Err, syscall.ENOTSUP), errors.Is(le.Err, syscall.ENOSYS), errors.Is(le.Err, syscall.EMLINK):
				return errNoAtomicPublish
			}
		}
		return err
	}
	os.Remove(from)
	return nil
}
