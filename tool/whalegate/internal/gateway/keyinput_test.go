package gateway

import (
	"encoding/json"
	"net/http"
	"strings"
	"testing"
)

// A key pasted from an editor usually ends in a newline (and sometimes a tab).
// Trimming the edges keeps it usable; silently trimming inside would store a
// value the client never sends, so that is refused instead.
func TestPasteKeyTrimsEdgesAndRefusesInnerSpace(t *testing.T) {
	cases := []struct {
		in, want string
		wantErr  bool
	}{
		{"sk-abc\n", "sk-abc", false},
		{"  sk-abc \t\r\n", "sk-abc", false},
		{" sk-abc　", "sk-abc", false},
		{"sk-abc def", "", true},
		{"sk-abc\nxyz", "", true},
		{"sk-密钥", "", true},
		{"   \n\t", "", false},
	}
	for _, c := range cases {
		got, err := pasteKey(c.in)
		if c.wantErr {
			if err == nil {
				t.Errorf("pasteKey(%q) = %q, want an error", c.in, got)
			}
			continue
		}
		if err != nil || got != c.want {
			t.Errorf("pasteKey(%q) = %q, %v; want %q", c.in, got, err, c.want)
		}
	}
}

// Saving a key with a pasted newline must store exactly the trimmed value, and
// the console must accept a key whose inner whitespace means a mis-paste.
func TestSaveKeyFromPaste(t *testing.T) {
	up := keyedUpstream(t, "SECRET")
	defer up.Close()
	s := newTestServer(t, keylessConfig(up.URL))

	rec := consoleRequest(t, s, http.MethodPost, "/api/keys",
		`{"platform":"openrouter","api_key":"  SECRET\n"}`)
	if rec.Code != http.StatusOK {
		t.Fatalf("pasted key save = %d body=%s", rec.Code, rec.Body.String())
	}
	proxy := consoleRequest(t, s, http.MethodPost, "/p/openrouter/v1/chat/completions",
		`{"model":"m","messages":[{"role":"user","content":"hi"}]}`)
	if proxy.Code != http.StatusOK {
		t.Fatalf("proxy with trimmed key = %d body=%s", proxy.Code, proxy.Body.String())
	}

	rec = consoleRequest(t, s, http.MethodPost, "/api/keys",
		`{"platform":"openrouter","api_key":"SEC RET"}`)
	if rec.Code != http.StatusBadRequest || !strings.Contains(rec.Body.String(), "空格") {
		t.Fatalf("inner-space key = %d body=%s, want 400 mentioning the space", rec.Code, rec.Body.String())
	}
}

// A token created with a trailing newline is stored trimmed, so the client's
// trimmed bearer value matches it.
func TestCreateTokenTrimsPastedKey(t *testing.T) {
	s := newTestServer(t, tokenTestConfig())
	rec := consoleRequest(t, s, http.MethodPost, "/api/tokens", `{"platform":"alpha","key":"wg-pasted-key\n"}`)
	if rec.Code != http.StatusOK {
		t.Fatalf("create = %d body=%s", rec.Code, rec.Body.String())
	}
	var created tokenCreatedResponse
	if err := json.Unmarshal(rec.Body.Bytes(), &created); err != nil {
		t.Fatal(err)
	}
	if created.Key != "wg-pasted-key" {
		t.Fatalf("stored key = %q, want the trimmed form", created.Key)
	}
	if got := proxyStatus(t, s, "alpha", created.Key); got != http.StatusOK {
		t.Fatalf("proxy with trimmed token = %d", got)
	}
}
