package launcher

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"
)

func TestWaitForLoginHonoursCaptureSignal(t *testing.T) {
	capture := make(chan struct{})
	close(capture)
	if err := waitForLogin(context.Background(), capture, nil, time.Hour, time.Hour); err != nil {
		t.Fatalf("capture signal returned %v, want nil", err)
	}
}

func TestWaitForLoginProbesCheckURL(t *testing.T) {
	calls := 0
	check := func() bool {
		calls++
		return calls >= 2
	}
	if err := waitForLogin(context.Background(), nil, check, time.Second, time.Millisecond); err != nil {
		t.Fatalf("probe returned %v, want nil", err)
	}
	if calls < 2 {
		t.Fatalf("check called %d times, want >= 2", calls)
	}
}

func TestWaitForLoginTimesOut(t *testing.T) {
	err := waitForLogin(context.Background(), nil, func() bool { return false }, 20*time.Millisecond, time.Hour)
	if err == nil || !strings.Contains(err.Error(), "timed out") {
		t.Fatalf("timeout = %v, want 'timed out'", err)
	}
}

func TestWaitForLoginReportsCancellation(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	err := waitForLogin(ctx, nil, nil, time.Hour, time.Hour)
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("cancel = %v, want context.Canceled", err)
	}
}
