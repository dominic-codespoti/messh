//go:build unix && !linux

package downloads

import (
	"errors"
	"io/fs"
	"os"
	"syscall"
)

// publishNoReplace gives the staged file its final name with a hard link,
// which is atomic and fails if the name is taken (a dangling symbolic link
// included). A file system without hard links cannot be written safely.
func publishNoReplace(from, to string) error {
	if err := os.Link(from, to); err != nil {
		if !errors.Is(err, fs.ErrExist) && (errors.Is(err, syscall.EPERM) || errors.Is(err, syscall.ENOTSUP) || errors.Is(err, syscall.ENOSYS)) {
			return errNoAtomicPublish
		}
		return err
	}
	os.Remove(from)
	return nil
}
