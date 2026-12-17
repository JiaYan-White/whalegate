//go:build windows

package launcher

import (
	"context"
	"net/http"
	"net/http/httptest"
	"slices"
	"sync"
	"testing"
	"time"

	"whalegate/internal/session"
	"whalegate/internal/testutil"
)

// TestCookieCaptureFromRealBrowser is the proof that the whole login design
// works: a real Chromium is started with a scratch profile, a page sets an
// HttpOnly cookie, and the cookie comes back sealed in the vault.
//
// It is skipped when no browser is installed, because it is an integration test
// against the host, not a unit test.
func TestCookieCaptureFromRealBrowser(t *testing.T) {
	if _, err := Pick(); err != nil {
		t.Skip("no Chromium-based browser installed:", err)
	}

	// A local page that plants the cookies a real login would plant, including
	// one the page JavaScript itself cannot read afterwards (HttpOnly).
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.SetCookie(w, &http.Cookie{
			Name: "sessionid", Value: "integration-secret",
			Path: "/", HttpOnly: true, Secure: false,
			Expires: time.Now().Add(24 * time.Hour),
		})
		http.SetCookie(w, &http.Cookie{
			Name: "ttwid", Value: "plain-value", Path: "/",
		})
		w.Header().Set("Content-Type", "text/html")
		_, _ = w.Write([]byte(`<html><body>login done<script>document.title="READY"</script></body></html>`))
	}))
	defer srv.Close()

	host := srv.URL[len("http://"):]
	i := 0
	for ; i < len(host); i++ {
		if host[i] == ':' {
			break
		}
	}
	domain := host[:i]

	vault, err := session.OpenVault(testutil.TempDir(t), session.NewSealer())
	if err != nil {
		t.Fatalf("vault: %v", err)
	}

	ctx, cancel := context.WithTimeout(context.Background(), 90*time.Second)
	defer cancel()

	res, err := Do(ctx, vault, LoginRequest{
		Platform: "probe",
		Label:    "test",
		StartURL: srv.URL,
		Domains:  []string{domain},
		// The probe decides "login finished" on its own, which is exactly the
		// headless behaviour a real platform's cheap endpoint would drive.
		CheckURL: srv.URL,
		Timeout:  60 * time.Second,
		OnStatus: func(s string) { t.Log("status:", s) },
	})
	if err != nil {
		t.Fatalf("login flow: %v", err)
	}
	if res.Cookies < 2 {
		t.Fatalf("cookies = %d, want >= 2", res.Cookies)
	}

	header, _, err := vault.CookieHeader("probe")
	if err != nil {
		t.Fatalf("cookie header: %v", err)
	}
	if !contains(header, "sessionid=integration-secret") {
		t.Fatalf("HttpOnly cookie missing from jar: %q", header)
	}
	if !contains(header, "ttwid=plain-value") {
		t.Fatalf("plain cookie missing from jar: %q", header)
	}

	// The user agent must be recorded so the web adapter can replay it.
	st := vault.Status("probe")
	if !st.Present || !st.Readable {
		t.Fatalf("status = %+v", st)
	}
	if !slices.Contains([]string{"chrome", "edge", "google-chrome", "chromium", "chromium-browser", "microsoft-edge"}, st.Browser) {
		t.Fatalf("browser = %q", st.Browser)
	}
}

func contains(haystack, needle string) bool {
	return len(needle) == 0 || (len(haystack) >= len(needle) && indexOf(haystack, needle) >= 0)
}

func indexOf(h, n string) int {
	for i := 0; i+len(n) <= len(h); i++ {
		if h[i:i+len(n)] == n {
			return i
		}
	}
	return -1
}

// TestDomainFiltering checks the cookie domain matcher used before capture.
func TestDomainFiltering(t *testing.T) {
	cases := []struct {
		cookieDomain string
		want         []string
		ok           bool
	}{
		{".doubao.com", []string{"doubao.com"}, true},
		{"doubao.com", []string{"doubao.com"}, true},
		{"www.doubao.com", []string{"doubao.com"}, true},
		{"evil-doubao.com", []string{"doubao.com"}, false},
		{".qq.com", []string{"workbuddy.qq.com"}, false},
		{".workbuddy.qq.com", []string{"qq.com"}, true},
	}
	for _, c := range cases {
		if got := domainMatches(c.cookieDomain, c.want); got != c.ok {
			t.Errorf("domainMatches(%q,%v) = %v, want %v", c.cookieDomain, c.want, got, c.ok)
		}
	}
}

// TestManualCaptureSignal is the workbuddy-shaped case: the recipe has no
// CheckURL, so the console's "完成登录" button is the only completion signal.
// The browser must be captured and closed without waiting for the timeout.
func TestManualCaptureSignal(t *testing.T) {
	if _, err := Pick(); err != nil {
		t.Skip("no Chromium-based browser installed:", err)
	}

	var once sync.Once
	pageHit := make(chan struct{})
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.SetCookie(w, &http.Cookie{
			Name: "sessionid", Value: "manual-capture", Path: "/", HttpOnly: true,
		})
		once.Do(func() { close(pageHit) })
		w.Header().Set("Content-Type", "text/html")
		_, _ = w.Write([]byte(`<html><body>signed in</body></html>`))
	}))
	defer srv.Close()

	host := srv.URL[len("http://"):]
	i := 0
	for ; i < len(host); i++ {
		if host[i] == ':' {
			break
		}
	}
	domain := host[:i]

	vault, err := session.OpenVault(testutil.TempDir(t), session.NewSealer())
	if err != nil {
		t.Fatalf("vault: %v", err)
	}

	// Close the capture signal only after the page has actually been served, so
	// the browser has received Set-Cookie before the launcher reads the jar.
	capture := make(chan struct{})
	go func() {
		<-pageHit
		time.Sleep(300 * time.Millisecond)
		close(capture)
	}()

	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	res, err := Do(ctx, vault, LoginRequest{
		Platform: "manual",
		Label:    "test",
		StartURL: srv.URL,
		Domains:  []string{domain},
		Capture:  capture,
		Timeout:  30 * time.Second,
		OnStatus: func(s string) { t.Log("status:", s) },
	})
	if err != nil {
		t.Fatalf("manual capture flow: %v", err)
	}
	if res.Cookies < 1 {
		t.Fatalf("cookies = %d, want >= 1", res.Cookies)
	}
	header, _, err := vault.CookieHeader("manual")
	if err != nil {
		t.Fatalf("cookie header: %v", err)
	}
	if !contains(header, "sessionid=manual-capture") {
		t.Fatalf("captured jar missing the cookie: %q", header)
	}
}
