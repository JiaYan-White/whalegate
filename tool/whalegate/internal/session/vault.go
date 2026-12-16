// Package session stores web-platform login state on disk.
//
// A browser session is a cookie jar. The jar is never written in plaintext:
// every value is sealed with Windows DPAPI under the current user account, so a
// stolen vault file is useless on another machine or to another user. This
// matters because these cookies ARE the account — a leaked jar is a leaked
// login, not a leaked password that can be rotated.
package session

import (
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"
)

// Cookie is one stored cookie. Value is the SEALED blob, never the raw value.
type Cookie struct {
	Name     string `json:"name"`
	Value    string `json:"value"` // DPAPI-sealed, base64
	Domain   string `json:"domain"`
	Path     string `json:"path,omitempty"`
	Secure   bool   `json:"secure,omitempty"`
	HTTPOnly bool   `json:"http_only,omitempty"`
	Expires  int64  `json:"expires,omitempty"` // unix seconds; 0 = session cookie
}

// Expired reports whether the cookie has a past expiry.
func (c *Cookie) Expired(now time.Time) bool {
	if c.Expires <= 0 {
		return false // session cookie: valid while the login lives
	}
	return now.Unix() > c.Expires
}

// Session is one saved login for one platform.
type Session struct {
	Platform  string    `json:"platform"`
	Label     string    `json:"label"`
	SavedAt   time.Time `json:"saved_at"`
	UpdatedAt time.Time `json:"updated_at"`
	Cookies   []Cookie  `json:"cookies"`
	// Fingerprint is a hash over the cookie NAMES (not values) so the console
	// can show "same login" without exposing anything.
	Fingerprint string `json:"fingerprint"`
	// UserAgent recorded at capture time; web adapters replay it so the
	// upstream sees the same client the login was made with.
	UserAgent string `json:"user_agent,omitempty"`
	// Browser says which browser made the login (chrome / edge).
	Browser string `json:"browser,omitempty"`
}

// Vault is the on-disk cookie store.
type Vault struct {
	dir  string
	mu   sync.RWMutex
	key  []byte
	seal Sealer
}

// Sealer encrypts and decrypts one secret. Windows uses DPAPI; other platforms
// get a clearly-labelled fallback so the code still builds and tests elsewhere.
type Sealer interface {
	SealString(plain string) (string, error)
	OpenString(sealed string) (string, error)
	Name() string
}

// OpenVault prepares the vault directory under dir and attaches the sealer.
func OpenVault(dir string, sealer Sealer) (*Vault, error) {
	if err := os.MkdirAll(filepath.Join(dir, "sessions"), 0o700); err != nil {
		return nil, fmt.Errorf("session: create vault dir: %w", err)
	}
	return &Vault{dir: dir, seal: sealer}, nil
}

// SealerName reports which encryption backs the vault.
func (v *Vault) SealerName() string {
	if v.seal == nil {
		return "none"
	}
	return v.seal.Name()
}

func (v *Vault) path(platform string) string {
	return filepath.Join(v.dir, "sessions", sanitize(platform)+".json")
}

// Save writes a session. Cookie values are sealed before they touch disk, so the
// caller may pass raw values.
func (v *Vault) Save(s *Session) error {
	if s.Platform == "" {
		return fmt.Errorf("session: platform is required")
	}
	if v.seal == nil {
		return fmt.Errorf("session: no sealer configured")
	}
	now := time.Now()
	if s.SavedAt.IsZero() {
		s.SavedAt = now
	}
	s.UpdatedAt = now

	out := *s
	out.Cookies = make([]Cookie, 0, len(s.Cookies))
	for _, c := range s.Cookies {
		sealed, err := v.seal.SealString(c.Value)
		if err != nil {
			return fmt.Errorf("session: seal cookie %q: %w", c.Name, err)
		}
		c.Value = sealed
		out.Cookies = append(out.Cookies, c)
	}
	out.Fingerprint = fingerprint(s.Cookies)

	data, err := json.MarshalIndent(&out, "", "  ")
	if err != nil {
		return fmt.Errorf("session: marshal: %w", err)
	}
	v.mu.Lock()
	defer v.mu.Unlock()
	// Write-then-rename so a crash mid-write cannot truncate a working login.
	tmp := v.path(s.Platform) + ".tmp"
	if err := os.WriteFile(tmp, data, 0o600); err != nil {
		return fmt.Errorf("session: write temp: %w", err)
	}
	return os.Rename(tmp, v.path(s.Platform))
}

// Load reads a session WITHOUT decrypting cookie values.
func (v *Vault) Load(platform string) (*Session, error) {
	v.mu.RLock()
	defer v.mu.RUnlock()
	data, err := os.ReadFile(v.path(platform))
	if err != nil {
		if os.IsNotExist(err) {
			return nil, ErrNoSession
		}
		return nil, err
	}
	var s Session
	if err := json.Unmarshal(data, &s); err != nil {
		return nil, fmt.Errorf("session: parse %s: %w", platform, err)
	}
	return &s, nil
}

// CookieHeader returns a ready "k=v; k2=v2" header for a platform, decrypting
// values on the way out and dropping expired ones.
//
// The result lives only in memory: it is the one moment the plaintext exists.
func (v *Vault) CookieHeader(platform string) (string, *Session, error) {
	s, err := v.Load(platform)
	if err != nil {
		return "", nil, err
	}
	if v.seal == nil {
		return "", s, fmt.Errorf("session: no sealer configured")
	}
	now := time.Now()
	var parts []string
	for _, c := range s.Cookies {
		if c.Expired(now) {
			continue
		}
		plain, err := v.seal.OpenString(c.Value)
		if err != nil {
			// One unreadable cookie (profile moved between users, DPAPI reset)
			// invalidates the whole login: a partial jar authenticates as a
			// stranger and the failure looks like a platform change.
			return "", s, fmt.Errorf("session: unseal cookie %q: %w", c.Name, err)
		}
		parts = append(parts, c.Name+"="+plain)
	}
	if len(parts) == 0 {
		return "", s, ErrEmptySession
	}
	return strings.Join(parts, "; "), s, nil
}

// Delete removes a platform's login.
func (v *Vault) Delete(platform string) error {
	v.mu.Lock()
	defer v.mu.Unlock()
	err := os.Remove(v.path(platform))
	if os.IsNotExist(err) {
		return nil
	}
	return err
}

// List reports every platform that has a saved login, without decrypting.
func (v *Vault) List() ([]*Session, error) {
	entries, err := os.ReadDir(filepath.Join(v.dir, "sessions"))
	if err != nil {
		if os.IsNotExist(err) {
			return nil, nil
		}
		return nil, err
	}
	var out []*Session
	for _, e := range entries {
		if e.IsDir() || !strings.HasSuffix(e.Name(), ".json") {
			continue
		}
		data, err := os.ReadFile(filepath.Join(v.dir, "sessions", e.Name()))
		if err != nil {
			continue
		}
		var s Session
		if err := json.Unmarshal(data, &s); err != nil {
			continue
		}
		out = append(out, &s)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Platform < out[j].Platform })
	return out, nil
}

// Status is the console-facing view of a login: no cookie values at all.
type Status struct {
	Platform    string    `json:"platform"`
	Present     bool      `json:"present"`
	SavedAt     time.Time `json:"saved_at,omitempty"`
	UpdatedAt   time.Time `json:"updated_at,omitempty"`
	CookieCount int       `json:"cookie_count"`
	Fingerprint string    `json:"fingerprint,omitempty"`
	Browser     string    `json:"browser,omitempty"`
	Readable    bool      `json:"readable"`
	Expired     int       `json:"expired"`
	// OAuth is set by the console when a sealed OAuth token exists alongside (or
	// instead of) cookie storage. Status itself only knows about cookies.
	OAuth bool `json:"oauth,omitempty"`
}

// Status reports whether a platform has a usable login.
func (v *Vault) Status(platform string) Status {
	s, err := v.Load(platform)
	if err != nil {
		return Status{Platform: platform}
	}
	st := Status{
		Platform: platform, Present: true,
		SavedAt: s.SavedAt, UpdatedAt: s.UpdatedAt,
		CookieCount: len(s.Cookies), Fingerprint: s.Fingerprint,
		Browser: s.Browser, Readable: true,
	}
	now := time.Now()
	for i := range s.Cookies {
		if s.Cookies[i].Expired(now) {
			st.Expired++
		}
	}
	// Readable means every cookie decrypts; a single failure means the vault was
	// moved or the DPAPI master key changed.
	for _, c := range s.Cookies {
		if _, err := v.seal.OpenString(c.Value); err != nil {
			st.Readable = false
			break
		}
	}
	return st
}

// fingerprint hashes cookie NAMES only, so it can be displayed safely.
func fingerprint(cookies []Cookie) string {
	names := make([]string, 0, len(cookies))
	for _, c := range cookies {
		names = append(names, c.Domain+"|"+c.Name)
	}
	sort.Strings(names)
	h := sha256.Sum256([]byte(strings.Join(names, "\n")))
	return base64.RawURLEncoding.EncodeToString(h[:8])
}

// sanitize keeps a platform name usable as a filename.
func sanitize(name string) string {
	var b strings.Builder
	for _, r := range name {
		switch {
		case r >= 'a' && r <= 'z', r >= 'A' && r <= 'Z', r >= '0' && r <= '9', r == '-', r == '_':
			b.WriteRune(r)
		default:
			b.WriteByte('_')
		}
	}
	if b.Len() == 0 {
		return "unnamed"
	}
	return b.String()
}
