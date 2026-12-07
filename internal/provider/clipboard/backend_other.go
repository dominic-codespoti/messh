//go:build !linux && !windows

package clipboard

import (
	"context"
	"runtime"
)

type unsupportedBackend struct{}

func newBackend() backend { return unsupportedBackend{} }

func (unsupportedBackend) Check() (string, error) {
	return "", errf(CodeUnsupported, "clipboard_set is not supported on %s; it supports Linux (Wayland, X11) and Windows", runtime.GOOS)
}

func (b unsupportedBackend) Set(context.Context, string) (string, error) {
	_, err := b.Check()
	return "", err
}
