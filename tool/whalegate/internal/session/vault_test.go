package session

import (
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"whalegate/internal/testutil"
)

func testVault(t *testing.T) *Vault {
	t.Helper()
	dir := testutil.TempDir(t)
	v, err := OpenVault(dir, NewSealer())
	if err != nil {
		t.Fatalf("open vault: %v", err)
	}
	return v
}

func TestSaveLoadRoundTrip(t *testing.T) {
	v := testVault(t)
	s := &Session{
		Platform: "doubao",
		Label:    "main",
		Cookies: []Cookie{
			{Name: "sessionid", Value: "secret-value-1", Domain: ".doubao.com"},
			{Name: "ttwid", Value: "secret-value-2", Domain: ".doubao.com"},
		},
	}
	if err := v.Save(s); err != nil {
		t.Fatalf("save: %v", err)
	}
	header, got, err := v.CookieHeader("doubao")
	if err != nil {
		t.Fatalf("cookie header: %v", err)
	}
	if !strings.Contains(header, "sessionid=secret-value-1") {
		t.Fatalf("header = %q", header)
	}
	if got.Fingerprint == "" {
		t.Fatalf("fingerprint empty")
	}
}

// TestValuesSealedOnDisk is the security regression: the raw cookie value must
// never appear in the vault file.
func TestValuesSealedOnDisk(t *testing.T) {
	if runtime.GOOS != "windows" {
		t.Skip("DPAPI is Windows-only; the non-Windows sealer is a documented plaintext fallback")
	}
	v := testVault(t)
	s := &Session{
		Platform: "workbuddy",
		Cookies:  []Cookie{{Name: "sid", Value: "TOPSECRET", Domain: ".qq.com"}},
	}
	if err := v.Save(s); err != nil {
		t.Fatalf("save: %v", err)
	}
	data, err := os.ReadFile(filepath.Join(v.dir, "sessions", "workbuddy.json"))
	if err != nil {
		t.Fatalf("read: %v", err)
	}
	if strings.Contains(string(data), "TOPSECRET") {
		t.Fatalf("raw cookie value found in vault file:\n%s", data)
	}
}

func TestStatusReportsReadability(t *testing.T) {
	v := testVault(t)
	if st := v.Status("nope"); st.Present {
		t.Fatalf("absent platform reported present")
	}
	s := &Session{Platform: "p", Cookies: []Cookie{{Name: "a", Value: "1", Domain: ".x"}}}
	if err := v.Save(s); err != nil {
		t.Fatalf("save: %v", err)
	}
	st := v.Status("p")
	if !st.Present || !st.Readable || st.CookieCount != 1 {
		t.Fatalf("status = %+v", st)
	}
	if st.Fingerprint == "" {
		t.Fatalf("no fingerprint")
	}
}

func TestExpiredCookiesDropped(t *testing.T) {
	v := testVault(t)
	s := &Session{Platform: "p", Cookies: []Cookie{
		{Name: "old", Value: "1", Domain: ".x", Expires: time.Now().Add(-time.Hour).Unix()},
		{Name: "live", Value: "2", Domain: ".x", Expires: time.Now().Add(time.Hour).Unix()},
	}}
	if err := v.Save(s); err != nil {
		t.Fatalf("save: %v", err)
	}
	header, _, err := v.CookieHeader("p")
	if err != nil {
		t.Fatalf("header: %v", err)
	}
	if strings.Contains(header, "old=") {
		t.Fatalf("expired cookie leaked into header: %q", header)
	}
	if !strings.Contains(header, "live=2") {
		t.Fatalf("live cookie missing: %q", header)
	}
}

func TestAllCookiesExpiredIsEmptySession(t *testing.T) {
	v := testVault(t)
	s := &Session{Platform: "p", Cookies: []Cookie{
		{Name: "old", Value: "1", Domain: ".x", Expires: time.Now().Add(-time.Hour).Unix()},
	}}
	if err := v.Save(s); err != nil {
		t.Fatalf("save: %v", err)
	}
	if _, _, err := v.CookieHeader("p"); err != ErrEmptySession {
		t.Fatalf("err = %v, want ErrEmptySession", err)
	}
}

func TestMissingSession(t *testing.T) {
	v := testVault(t)
	if _, err := v.Load("absent"); err != ErrNoSession {
		t.Fatalf("err = %v, want ErrNoSession", err)
	}
}

func TestSanitizeKeepsFilenamesSafe(t *testing.T) {
	v := testVault(t)
	s := &Session{Platform: "../../etc/passwd", Cookies: []Cookie{{Name: "a", Value: "1", Domain: ".x"}}}
	if err := v.Save(s); err != nil {
		t.Fatalf("save: %v", err)
	}
	entries, err := os.ReadDir(filepath.Join(v.dir, "sessions"))
	if err != nil {
		t.Fatalf("readdir: %v", err)
	}
	if len(entries) != 1 {
		t.Fatalf("entries = %d", len(entries))
	}
	if strings.Contains(entries[0].Name(), "/") || strings.Contains(entries[0].Name(), "..") {
		t.Fatalf("unsafe filename %q", entries[0].Name())
	}
}

func TestSealerRoundTrip(t *testing.T) {
	if !Available() {
		t.Skip("sealer not available on this host")
	}
	s := NewSealer()
	sealed, err := s.SealString("hello whale")
	if err != nil {
		t.Fatalf("seal: %v", err)
	}
	if sealed == "hello whale" {
		t.Fatalf("sealer did not encrypt")
	}
	plain, err := s.OpenString(sealed)
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	if plain != "hello whale" {
		t.Fatalf("plain = %q", plain)
	}
}
