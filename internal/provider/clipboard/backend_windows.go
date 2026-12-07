//go:build windows

package clipboard

import (
	"context"
	"runtime"
	"time"
	"unsafe"

	"golang.org/x/sys/windows"
)

const (
	cfUnicodeText = 13          // CF_UNICODETEXT
	gmemMoveable  = 0x02        // GMEM_MOVEABLE
	hwndMessage   = ^uintptr(2) // HWND_MESSAGE, (HWND)-3: parent of a message-only window
	uoiFlags      = 1           // UOI_FLAGS
	wsfVisible    = 1           // WSF_VISIBLE

	// The clipboard is open by one program at a time; another program may
	// hold it for a moment, so opening is retried for a bounded time.
	openAttempts = 25
	openInterval = 20 * time.Millisecond
)

var (
	user32   = windows.NewLazySystemDLL("user32.dll")
	kernel32 = windows.NewLazySystemDLL("kernel32.dll")

	procOpenClipboard      = user32.NewProc("OpenClipboard")
	procCloseClipboard     = user32.NewProc("CloseClipboard")
	procEmptyClipboard     = user32.NewProc("EmptyClipboard")
	procSetClipboardData   = user32.NewProc("SetClipboardData")
	procCreateWindowExW    = user32.NewProc("CreateWindowExW")
	procDestroyWindow      = user32.NewProc("DestroyWindow")
	procGetWindowStation   = user32.NewProc("GetProcessWindowStation")
	procGetUserObjectInfoW = user32.NewProc("GetUserObjectInformationW")

	procGlobalAlloc  = kernel32.NewProc("GlobalAlloc")
	procGlobalFree   = kernel32.NewProc("GlobalFree")
	procGlobalLock   = kernel32.NewProc("GlobalLock")
	procGlobalUnlock = kernel32.NewProc("GlobalUnlock")
)

type windowsBackend struct{}

func newBackend() backend { return windowsBackend{} }

// Check refuses a process on a window station that is not visible: a Windows
// service runs in session 0 on a non-interactive station and has no user
// clipboard. A failed probe is not a refusal; Set then reports what Windows
// says.
func (windowsBackend) Check() (string, error) {
	const target = "Windows clipboard"
	station, _, _ := procGetWindowStation.Call()
	if station == 0 {
		return target, nil
	}
	var flags struct {
		Inherit  int32
		Reserved int32
		Flags    uint32
	}
	var needed uint32
	ok, _, _ := procGetUserObjectInfoW.Call(station, uoiFlags,
		uintptr(unsafe.Pointer(&flags)), unsafe.Sizeof(flags), uintptr(unsafe.Pointer(&needed)))
	if ok != 0 && flags.Flags&wsfVisible == 0 {
		return "", errf(CodeNoSession, "the messh node is not running in an interactive Windows desktop session (for example it is a service), so there is no user clipboard to write")
	}
	return target, nil
}

// Set puts the text on the clipboard as CF_UNICODETEXT. The memory is handed
// to Windows, which owns the data afterwards, so it stays on the clipboard
// after Set returns (and after the node exits) until something replaces it.
func (w windowsBackend) Set(ctx context.Context, text string) (string, error) {
	if _, err := w.Check(); err != nil {
		return "", err
	}
	units := windowsUnits(text)
	size := uintptr(len(units)) * unsafe.Sizeof(units[0])

	// Build the global block before touching the clipboard, so a failed
	// allocation leaves the user's clipboard as it was.
	mem, _, _ := procGlobalAlloc.Call(gmemMoveable, size)
	if mem == 0 {
		return "", errf(CodeFailed, "Windows could not allocate memory for the clipboard text")
	}
	owned := false // true once Windows owns mem
	defer func() {
		if !owned {
			procGlobalFree.Call(mem)
		}
	}()
	addr, _, _ := procGlobalLock.Call(mem)
	if addr == 0 {
		return "", errf(CodeFailed, "Windows could not lock the clipboard text memory")
	}
	copy(unsafe.Slice((*uint16)(*(*unsafe.Pointer)(unsafe.Pointer(&addr))), len(units)), units)
	procGlobalUnlock.Call(mem)

	// OpenClipboard binds to the calling thread until CloseClipboard.
	runtime.LockOSThread()
	defer runtime.UnlockOSThread()
	// The clipboard owner must be a real window: opening with a NULL window
	// and then calling EmptyClipboard makes the owner NULL, and
	// SetClipboardData then fails. A message-only window of the predefined
	// STATIC class owns it. It needs no message loop (the data is rendered
	// now, not on demand) and is destroyed on this same thread afterwards;
	// the clipboard data stays with Windows.
	class, _ := windows.UTF16PtrFromString("STATIC")
	hwnd, _, _ := procCreateWindowExW.Call(0, uintptr(unsafe.Pointer(class)), 0, 0, 0, 0, 0, 0, hwndMessage, 0, 0, 0)
	if hwnd == 0 {
		return "", errf(CodeFailed, "Windows could not create the window that owns the clipboard")
	}
	defer procDestroyWindow.Call(hwnd)

	for attempt := 1; ; attempt++ {
		if ok, _, _ := procOpenClipboard.Call(hwnd); ok != 0 {
			break
		}
		if attempt >= openAttempts {
			return "", errf(CodeBusy, "another program is holding the Windows clipboard open; try again")
		}
		select {
		case <-ctx.Done():
			return "", errf(CodeTimeout, "the Windows clipboard stayed busy; the clipboard is unchanged")
		case <-time.After(openInterval):
		}
	}
	defer procCloseClipboard.Call()

	if ok, _, _ := procEmptyClipboard.Call(); ok == 0 {
		return "", errf(CodeFailed, "Windows refused to empty the clipboard before writing")
	}
	if h, _, _ := procSetClipboardData.Call(cfUnicodeText, mem); h == 0 {
		return "", errf(CodeFailed, "Windows refused the clipboard text")
	}
	owned = true
	return "windows-clipboard", nil
}
