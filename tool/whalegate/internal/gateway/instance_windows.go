//go:build windows

package gateway

import (
	"os"
	"syscall"
	"unsafe"
)

var (
	modkernel32      = syscall.NewLazyDLL("kernel32.dll")
	procLockFileEx   = modkernel32.NewProc("LockFileEx")
	procUnlockFileEx = modkernel32.NewProc("UnlockFileEx")
)

// lockFileExclusive takes a non-blocking exclusive lock on f. LockFileEx locks
// a byte range, not the whole file, so one byte at offset 1 MiB is enough to
// make the file act as a mutex; the OS releases it when the handle closes
// (including on a crash), which is why no staleness check is needed.
func lockFileExclusive(f *os.File) (bool, error) {
	const lockfileExclusiveLock = 0x2
	const lockfileFailImmediately = 0x1
	var ol syscall.Overlapped
	// Range 0..1 is the lock. While it is held, a read of this file from any
	// process fails with ERROR_LOCK_VIOLATION, so the locked file is a pure
	// mutex: a second launch learns "someone is running" and finds the running
	// console by probing loopback, not from the file contents.
	r, _, err := procLockFileEx.Call(f.Fd(), lockfileExclusiveLock|lockfileFailImmediately,
		0, 1, 0, uintptr(unsafe.Pointer(&ol)))
	if r != 0 {
		return true, nil
	}
	// ERROR_LOCK_VIOLATION: another process holds the lock.
	if err == syscall.Errno(33) {
		return false, nil
	}
	return false, err
}

func unlockFile(f *os.File) {
	var ol syscall.Overlapped
	_, _, _ = procUnlockFileEx.Call(f.Fd(), 0, 1, 0, uintptr(unsafe.Pointer(&ol)))
}

// openShared opens path so that reading works even while another process holds
// a LockFileEx on part of it. The share modes are separate because Windows
// rejects a request for both read and write sharing at once (ERROR_INVALID_
// PARAMETER); the first attempt that succeeds wins.
func openShared(path string) (*os.File, error) {
	const (
		genericRead  = 0x80000000
		fileReadAttr = 0x80
		openExisting = 3
	)
	shareModes := []uint32{0x00000003 /* read|write */, 0x00000001 /* read */, 0x00000002 /* write */}
	var lastErr error
	for _, share := range shareModes {
		h, err := syscall.CreateFile(
			syscall.StringToUTF16Ptr(path), genericRead, share, nil, openExisting, fileReadAttr, 0)
		if err == nil {
			return os.NewFile(uintptr(h), path), nil
		}
		lastErr = err
	}
	return nil, lastErr
}
