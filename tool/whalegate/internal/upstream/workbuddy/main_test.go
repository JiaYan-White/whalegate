package workbuddy

import (
	"os"
	"testing"
	"time"
)

// TempDir cleanup is flaky on Windows: these tests write the vault
// (sessions/, secrets/, *.tmp) with write-then-rename, and Defender or the
// indexer occasionally still holds a handle on one of those files for a few
// milliseconds after the test returns. RemoveAll then reports "directory is
// not empty" and the package goes red on a test that passed.
//
// t.TempDir's removal cannot be hooked, so tests use newTempDir, which
// registers a retrying removal in a cleanup that runs before t.TempDir's own
// (cleanups run last registered first).

// newTempDir is t.TempDir with scanner-tolerant cleanup.
func newTempDir(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	t.Cleanup(func() { retryRemoveAll(dir, 3*time.Second) })
	return dir
}

// retryRemoveAll removes everything under dir, retrying while another process
// holds one of its files open (ERROR_SHARING_VIOLATION on Windows).
func retryRemoveAll(dir string, budget time.Duration) {
	deadline := time.Now().Add(budget)
	for {
		err := os.RemoveAll(dir)
		if err == nil || os.IsNotExist(err) || time.Now().After(deadline) {
			return
		}
		time.Sleep(20 * time.Millisecond)
	}
}
