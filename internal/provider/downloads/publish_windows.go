//go:build windows

package downloads

import "golang.org/x/sys/windows"

// publishNoReplace renames the staged file to its final name. MoveFileEx
// without MOVEFILE_REPLACE_EXISTING (which os.Rename sets) fails when the
// name is taken, so nothing is ever replaced.
func publishNoReplace(from, to string) error {
	f, err := windows.UTF16PtrFromString(from)
	if err != nil {
		return err
	}
	t, err := windows.UTF16PtrFromString(to)
	if err != nil {
		return err
	}
	return windows.MoveFileEx(f, t, windows.MOVEFILE_WRITE_THROUGH)
}
