//go:build windows

package main

import (
	"os"
	"syscall"
)

var (
	kernel32          = syscall.NewLazyDLL("kernel32.dll")
	procAttachConsole = kernel32.NewProc("AttachConsole")
)

const attachParentProcess = ^uintptr(0)

// attachConsole reconnects a GUI-subsystem release binary to the console that
// launched it. A normal double-click has no parent console, in which case this
// is intentionally a no-op.
func attachConsole() {
	if r, _, _ := procAttachConsole.Call(attachParentProcess); r == 0 {
		return
	}
	// The inherited standard handles become available after AttachConsole. Keep
	// the os.File objects aligned with them so slog/fmt write to the terminal.
	os.Stdin = os.NewFile(uintptr(syscall.Stdin), "/dev/stdin")
	os.Stdout = os.NewFile(uintptr(syscall.Stdout), "/dev/stdout")
	os.Stderr = os.NewFile(uintptr(syscall.Stderr), "/dev/stderr")
}
