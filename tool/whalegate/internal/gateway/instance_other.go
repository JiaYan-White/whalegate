//go:build !windows

package gateway

import "os"

// lockFileExclusive degrades to a best-effort no-op outside Windows: the
// product ships for Windows, and failing startup on a platform without
// LockFileEx would be worse than losing the single-instance guard.
func lockFileExclusive(f *os.File) (bool, error) { return true, nil }

func unlockFile(f *os.File) {}

func openShared(path string) (*os.File, error) { return os.Open(path) }
