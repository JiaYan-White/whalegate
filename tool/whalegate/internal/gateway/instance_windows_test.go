//go:build windows

package gateway

import (
	"testing"
	"time"

	"whalegate/internal/testutil"
)

// The instance lock must exclude a second holder and be released when the
// holder releases it, which is the whole point of the desktop guard.
func TestInstanceLockExcludesSecondHolder(t *testing.T) {
	dir := testutil.TempDir(t)
	first, err := acquireInstanceLock(dir)
	if err != nil {
		t.Fatalf("first lock: %v", err)
	}
	started := time.Now()
	_, err = acquireInstanceLock(dir)
	if _, running := AsInstanceConflict(err); !running {
		t.Fatalf("second lock: err = %v, want an instance conflict", err)
	}
	if time.Since(started) > 5*time.Second {
		t.Fatalf("contention took %s; the retry window is too long", time.Since(started))
	}
	if err := first.Release(); err != nil {
		t.Fatalf("release: %v", err)
	}
	again, err := acquireInstanceLock(dir)
	if err != nil {
		t.Fatalf("lock after release: %v", err)
	}
	if err := again.Release(); err != nil {
		t.Fatal(err)
	}
}

// A stale file (no live owner) never blocks a launch.
func TestInstanceLockIgnoresStaleFile(t *testing.T) {
	dir := testutil.TempDir(t)
	lock, err := acquireInstanceLock(dir)
	if err != nil {
		t.Fatal(err)
	}
	_ = lock.Release()
	lock2, err := acquireInstanceLock(dir)
	if err != nil {
		t.Fatalf("stale lock blocked startup: %v", err)
	}
	_ = lock2.Release()
}
