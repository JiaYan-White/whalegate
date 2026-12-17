package testutil

import (
	"os"
	"testing"
	"time"
)

// TempDir is t.TempDir with scanner-tolerant cleanup.
//
// t.TempDir's removal fails on Windows when Defender, the indexer or a backup
// agent still holds a handle on a file the test just wrote (typically a
// write-then-rename residue), and it fails the test even though the test
// passed. Every package that writes files under a temp dir hit this at one
// time or another.
//
// Cleanups run last registered first, so the removal registered here runs
// before t.TempDir's own and retries while the scanner lets go of the file.
func TempDir(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	t.Cleanup(func() { removeAllRetry(dir, 3*time.Second) })
	return dir
}

// removeAllRetry removes dir, retrying while another process holds one of its
// files open (ERROR_SHARING_VIOLATION on Windows, EBUSY on Unix).
func removeAllRetry(dir string, budget time.Duration) {
	deadline := time.Now().Add(budget)
	for {
		err := os.RemoveAll(dir)
		if err == nil || os.IsNotExist(err) || time.Now().After(deadline) {
			return
		}
		time.Sleep(20 * time.Millisecond)
	}
}
