//go:build windows

package desktop

import (
	"testing"

	webview2 "github.com/jchv/go-webview2"
)

func TestNewWebViewRecoversLibraryPanic(t *testing.T) {
	got, err := createWebView(func() webview2.WebView {
		panic("simulated WebView2 failure")
	})
	if got != nil {
		t.Fatalf("view = %v, want nil", got)
	}
	if err == nil || err.Error() != "WebView2 initialization panicked: simulated WebView2 failure" {
		t.Fatalf("error = %v", err)
	}
}

func TestLowIntegrityRID(t *testing.T) {
	tests := []struct {
		name string
		rid  uint32
		ok   bool
		want bool
	}{
		{name: "low", rid: 0x1000, ok: true, want: true},
		{name: "medium", rid: 0x2000, ok: true, want: false},
		{name: "high", rid: 0x3000, ok: true, want: false},
		{name: "unavailable", rid: 0x1000, ok: false, want: false},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			if got := lowIntegrityRID(tc.rid, tc.ok); got != tc.want {
				t.Fatalf("lowIntegrityRID(%#x, %t)=%t, want %t", tc.rid, tc.ok, got, tc.want)
			}
		})
	}
}

func TestScaleDIP(t *testing.T) {
	tests := []struct {
		dip, dpi, want int
	}{
		{1180, 96, 1180},
		{1180, 120, 1475},
		{1180, 144, 1770},
		{1180, 192, 2360},
		{0, 144, 0},
		{30, 0, 30}, // missing DPI falls back to 96
	}
	for _, tc := range tests {
		if got := scaleDIP(tc.dip, tc.dpi); got != tc.want {
			t.Errorf("scaleDIP(%d, %d) = %d, want %d", tc.dip, tc.dpi, got, tc.want)
		}
	}
}

func TestFitWindowSize(t *testing.T) {
	tests := []struct {
		name            string
		dipW, dipH, dpi int
		workW, workH    int
		wantW, wantH    int
	}{
		{"100 percent fits", 1180, 760, 96, 1920, 1040, 1180, 760},
		{"150 percent fits on 1440p", 1180, 760, 144, 2560, 1400, 1770, 1140},
		{"150 percent clamped on 1080p", 1180, 760, 144, 1920, 1040, 1770, 992},
		{"100 percent clamped on laptop", 1180, 760, 96, 1366, 728, 1180, 696},
		{"unknown work area skipped", 1180, 760, 120, 0, 0, 1475, 950},
		{"tiny work area protected", 900, 600, 96, 320, 240, 320, 240},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			w, h := fitWindowSize(tc.dipW, tc.dipH, tc.dpi, tc.workW, tc.workH)
			if w != tc.wantW || h != tc.wantH {
				t.Fatalf("fitWindowSize = %dx%d, want %dx%d", w, h, tc.wantW, tc.wantH)
			}
		})
	}
}
