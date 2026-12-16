package upstream

import (
	"net/http"
	"testing"
	"time"
)

func TestParseRetryAfter(t *testing.T) {
	now := time.Date(2026, 12, 16, 12, 0, 0, 0, time.UTC)
	cases := []struct {
		name  string
		value string
		want  time.Duration
	}{
		{"seconds", "7", 7 * time.Second},
		{"zero", "0", 0},
		{"negative", "-5", 0},
		{"garbage", "soon", 0},
		{"empty", "", 0},
		{"capped", "999999", 30 * time.Minute},
		{"http date", now.Add(42 * time.Second).Format(http.TimeFormat), 42 * time.Second},
		{"http date past", now.Add(-time.Minute).Format(http.TimeFormat), 0},
	}
	for _, tc := range cases {
		if got := ParseRetryAfter(tc.value, now); got != tc.want {
			t.Errorf("%s: ParseRetryAfter(%q) = %v, want %v", tc.name, tc.value, got, tc.want)
		}
	}
}

func TestNewStatusErrorCarriesRetryAfter(t *testing.T) {
	err := NewStatusError(http.StatusTooManyRequests, "13", []byte(`{"error":"slow"}`))
	if err.Status != http.StatusTooManyRequests {
		t.Fatalf("status = %d, want 429", err.Status)
	}
	if err.RetryAfter < 11*time.Second || err.RetryAfter > 14*time.Second {
		t.Fatalf("RetryAfter = %v, want about 13s", err.RetryAfter)
	}
	if err.Body != `{"error":"slow"}` {
		t.Fatalf("body = %q", err.Body)
	}
	if err := NewStatusError(http.StatusBadGateway, "", nil); err.RetryAfter != 0 {
		t.Fatalf("missing header RetryAfter = %v, want 0", err.RetryAfter)
	}
}
