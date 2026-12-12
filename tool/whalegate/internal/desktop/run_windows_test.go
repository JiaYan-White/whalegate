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
