package gateway

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	"whalegate/internal/config"
	"whalegate/internal/upstream/workbuddy"
)

// consolePost builds a request the console accepts: loopback Host and peer,
// plus the CSRF header every state-changing route requires.
func consolePost(target string) *http.Request {
	r := httptest.NewRequest(http.MethodPost, target, nil)
	r.Host = "127.0.0.1:8787"
	r.RemoteAddr = "127.0.0.1:55555"
	r.Header.Set("X-Whalegate", "1")
	return r
}

func TestLoginCaptureSignalsRunningFlow(t *testing.T) {
	s := newTestServer(t, baseConfig())
	prog := &loginProgress{Platform: "p", State: "running", capture: make(chan struct{})}
	s.console.mu.Lock()
	s.console.login = prog
	s.console.mu.Unlock()

	rec := httptest.NewRecorder()
	s.Handler().ServeHTTP(rec, consolePost("/api/login/capture"))
	if rec.Code != http.StatusAccepted {
		t.Fatalf("capture = %d body=%s, want 202", rec.Code, rec.Body.String())
	}
	select {
	case <-prog.capture:
	default:
		t.Fatal("capture signal was not sent")
	}

	// A second click must not close the same channel twice.
	rec = httptest.NewRecorder()
	s.Handler().ServeHTTP(rec, consolePost("/api/login/capture"))
	if rec.Code != http.StatusAccepted {
		t.Fatalf("second capture = %d, want 202", rec.Code)
	}
}

func TestLoginCaptureWithoutRunningLogin(t *testing.T) {
	s := newTestServer(t, baseConfig())
	rec := httptest.NewRecorder()
	s.Handler().ServeHTTP(rec, consolePost("/api/login/capture"))
	if rec.Code != http.StatusConflict {
		t.Fatalf("capture with no login = %d, want 409", rec.Code)
	}
}

func TestLoginCaptureRejectsOAuthFlow(t *testing.T) {
	s := newTestServer(t, baseConfig())
	prog := &loginProgress{Platform: "p", State: "running", Mode: "oauth", capture: make(chan struct{})}
	s.console.mu.Lock()
	s.console.login = prog
	s.console.mu.Unlock()

	rec := httptest.NewRecorder()
	s.Handler().ServeHTTP(rec, consolePost("/api/login/capture"))
	if rec.Code != http.StatusConflict {
		t.Fatalf("oauth capture = %d body=%s, want 409", rec.Code, rec.Body.String())
	}
	select {
	case <-prog.capture:
		t.Fatal("capture channel should not be closed for OAuth")
	default:
	}
}

// TestOAuthLoginShowsInStateAndLogoutDeletesIt covers the console's view of the
// token-only WorkBuddy login.
func TestOAuthLoginShowsInStateAndLogoutDeletesIt(t *testing.T) {
	cfg := baseConfig(config.Platform{
		Name: "workbuddy", Type: "workbuddy", Keys: []string{"LOCAL"},
		Accounts: []config.Account{{Label: "login-required"}},
	})
	s := newTestServer(t, cfg)
	if err := s.vault.SaveSecret("workbuddy", workbuddy.SecretOAuth,
		`{"access_token":"at_1","refresh_token":"rt_1"}`); err != nil {
		t.Fatalf("save oauth token: %v", err)
	}

	state := httptest.NewRecorder()
	stateReq := httptest.NewRequest(http.MethodGet, "/api/state", nil)
	stateReq.Host = "127.0.0.1:8787"
	stateReq.RemoteAddr = "127.0.0.1:55555"
	s.Handler().ServeHTTP(state, stateReq)
	if state.Code != http.StatusOK {
		t.Fatalf("state = %d body=%s", state.Code, state.Body.String())
	}
	var doc struct {
		Platforms []struct {
			Name    string `json:"name"`
			Session *struct {
				Present bool `json:"present"`
				OAuth   bool `json:"oauth"`
			} `json:"session"`
		} `json:"platforms"`
	}
	if err := json.Unmarshal(state.Body.Bytes(), &doc); err != nil {
		t.Fatalf("parse state: %v", err)
	}
	if len(doc.Platforms) != 1 || doc.Platforms[0].Session == nil ||
		!doc.Platforms[0].Session.Present || !doc.Platforms[0].Session.OAuth {
		t.Fatalf("session state = %s", state.Body.String())
	}

	rec := httptest.NewRecorder()
	s.Handler().ServeHTTP(rec, consolePost("/api/logout?platform=workbuddy"))
	if rec.Code != http.StatusOK {
		t.Fatalf("logout = %d body=%s", rec.Code, rec.Body.String())
	}
	if s.vault.HasSecret("workbuddy", workbuddy.SecretOAuth) {
		t.Fatal("oauth secret survived logout")
	}
}

func TestLoginCancelCancelsContext(t *testing.T) {
	s := newTestServer(t, baseConfig())
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	s.console.mu.Lock()
	s.console.login = &loginProgress{Platform: "p", State: "running", cancel: cancel}
	s.console.mu.Unlock()

	rec := httptest.NewRecorder()
	s.Handler().ServeHTTP(rec, consolePost("/api/login/cancel"))
	if rec.Code != http.StatusAccepted {
		t.Fatalf("cancel = %d body=%s, want 202", rec.Code, rec.Body.String())
	}
	select {
	case <-ctx.Done():
	default:
		t.Fatal("login context was not canceled")
	}
}

func TestLoginDismissClearsFinishedLogin(t *testing.T) {
	s := newTestServer(t, baseConfig())
	s.console.mu.Lock()
	s.console.login = &loginProgress{Platform: "p", State: "done"}
	s.console.mu.Unlock()

	rec := httptest.NewRecorder()
	s.Handler().ServeHTTP(rec, consolePost("/api/login/dismiss"))
	if rec.Code != http.StatusOK {
		t.Fatalf("dismiss = %d body=%s, want 200", rec.Code, rec.Body.String())
	}
	s.console.mu.Lock()
	defer s.console.mu.Unlock()
	if s.console.login != nil {
		t.Fatalf("login card not cleared: %+v", s.console.login)
	}
}
