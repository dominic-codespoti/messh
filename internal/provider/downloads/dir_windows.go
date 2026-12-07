//go:build windows

package downloads

import "golang.org/x/sys/windows"

// userDownloadsDir asks the shell for the Downloads known folder of the
// account running the node, which follows any redirection (OneDrive, a moved
// folder). The folder must already exist; it is never created.
func userDownloadsDir() (string, error) {
	dir, err := windows.KnownFolderPath(windows.FOLDERID_Downloads, windows.KF_FLAG_DEFAULT)
	if err != nil {
		return "", noDownloads()
	}
	return checkDir(dir)
}
