//go:build !windows

package desktop

import (
	"errors"
	"log/slog"
)

// ErrRuntimeMissing reports that this platform has no native window available.
//
// On non-Windows systems the caller falls back to opening the console in the
// default browser. Keeping the same symbol means main.go has one code path.
var ErrRuntimeMissing = errors.New("desktop: native window not available on this platform")

// Run reports that a native window cannot be opened here.
func Run(opts Options, log *slog.Logger) error { return ErrRuntimeMissing }
