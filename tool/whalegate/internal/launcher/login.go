package launcher

import (
	"context"
	"fmt"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"

	"whalegate/internal/session"
)

// LoginRequest describes one interactive login.
type LoginRequest struct {
	// Platform is the config name; it names the vault entry.
	Platform string
	// Label is a human label, usually the account label.
	Label string
	// StartURL is where the login window opens.
	StartURL string
	// Domains are the cookie domains to capture (bare names, e.g. "doubao.com").
	Domains []string
	// Browser forces "chrome" or "edge"; empty picks the preferred install.
	Browser string
	// ProfileDir is the scratch --user-data-dir for this login.
	ProfileDir string
	// CheckURL, when set, is polled for a 2xx/3xx to decide "login finished".
	// Empty means "wait for the user to press Done".
	CheckURL string

	// Timeout bounds the whole flow.
	Timeout time.Duration

	// OnStatus reports progress to the console ("opening browser", ...).
	OnStatus func(string)
}

// LoginResult is the captured session.
type LoginResult struct {
	Session  *session.Session
	Browser  string
	Cookies  int
	Duration time.Duration
}

// freePort asks the OS for an unused loopback port.
func freePort() (int, error) {
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		return 0, err
	}
	defer l.Close()
	return l.Addr().(*net.TCPAddr).Port, nil
}

// launch starts the browser with a dedicated profile and a debugger port.
//
// The window is a normal browser window on purpose: the user recognises it, can
// use password managers, and can complete an SMS or QR-code challenge that a
// stripped-down embedded view would break.
func launch(b Browser, profileDir string, port int, startURL string) (*exec.Cmd, error) {
	if err := os.MkdirAll(profileDir, 0o700); err != nil {
		return nil, fmt.Errorf("launcher: create profile dir: %w", err)
	}
	args := []string{
		fmt.Sprintf("--remote-debugging-port=%d", port),
		"--user-data-dir=" + profileDir,
		"--no-first-run",
		"--no-default-browser-check",
		"--disable-features=Translate,MediaRouter",
		// A separate profile means a separate cookie jar, so the user's own
		// browsing is untouched — and this profile is deleted after capture.
		"--window-size=520,720",
		startURL,
	}
	cmd := exec.Command(b.Path, args...)
	// Detach: the browser must not die when the gateway restarts, and must not
	// inherit our console handles on Windows.
	detach(cmd)
	if err := cmd.Start(); err != nil {
		return nil, fmt.Errorf("launcher: start %s: %w", b.Path, err)
	}
	return cmd, nil
}

// Do runs a full login: open the browser, wait for the user to sign in, capture
// the cookie jar, seal it into the vault, then close the window and delete the
// scratch profile.
//
// The cleanup in the defer is the point of the whole design: the profile is a
// liability the moment the cookies are safe, so it never survives the call.
func Do(ctx context.Context, vault *session.Vault, req LoginRequest) (*LoginResult, error) {
	if req.Platform == "" {
		return nil, fmt.Errorf("launcher: platform is required")
	}
	if req.Timeout <= 0 {
		req.Timeout = 5 * time.Minute
	}
	status := req.OnStatus
	if status == nil {
		status = func(string) {}
	}

	b, err := Find(req.Browser)
	if err != nil {
		return nil, err
	}
	port, err := freePort()
	if err != nil {
		return nil, fmt.Errorf("launcher: allocate debugger port: %w", err)
	}
	profileDir := req.ProfileDir
	ownedProfile := false
	if profileDir == "" {
		base, err := os.UserCacheDir()
		if err != nil {
			return nil, err
		}
		profileDir = filepath.Join(base, "whalegate", "login", sanitizeDir(req.Platform))
		ownedProfile = true
	}

	status("正在打开 " + b.Name + " 登录窗口…")
	cmd, err := launch(b, profileDir, port, req.StartURL)
	if err != nil {
		return nil, err
	}
	started := time.Now()
	defer func() {
		// Close the browser first, then the profile: Chrome rewrites its
		// cookie database on shutdown and a deleted directory under a live
		// browser leaves locked files behind.
		closeBrowser(cmd)
		if ownedProfile {
			removeProfile(profileDir)
		}
	}()

	status("等待调试端口就绪…")
	target, err := waitForTarget(port, func(t cdpTarget) bool {
		return strings.HasPrefix(t.URL, "http") || strings.HasPrefix(t.URL, "about:")
	}, time.Now().Add(30*time.Second))
	if err != nil {
		return nil, err
	}

	client, err := dialCDP(target.WebSocketDebuggerURL, 10*time.Second)
	if err != nil {
		return nil, err
	}
	defer client.Close()

	status("请在弹出的浏览器里完成登录…")
	if req.CheckURL != "" {
		status("登录后会检测到并自动收尾")
	}

	// Wait for either the user's Done signal (via ctx) or a successful probe of
	// CheckURL. The console drives the former; a platform that exposes a cheap
	// authenticated endpoint uses the latter.
	ticker := time.NewTicker(2 * time.Second)
	defer ticker.Stop()
	deadline := time.Now().Add(req.Timeout)
	done := false
	for !done {
		select {
		case <-ctx.Done():
			// The user pressed "capture now": fall through and capture.
			done = true
		case <-ticker.C:
			if time.Now().After(deadline) {
				return nil, fmt.Errorf("launcher: login timed out after %s", req.Timeout)
			}
			if req.CheckURL != "" && probeLogin(client, req.CheckURL) {
				status("检测到已登录，正在保存…")
				done = true
			}
		}
	}

	status("正在读取登录状态…")
	cookies, err := getAllCookies(client, req.Domains, 15*time.Second)
	if err != nil {
		return nil, err
	}
	if len(cookies) == 0 {
		return nil, fmt.Errorf("launcher: no cookies found for %s — did the login finish?", strings.Join(req.Domains, ", "))
	}

	ua := userAgentOf(client)

	sess := &session.Session{
		Platform:  req.Platform,
		Label:     req.Label,
		UserAgent: ua,
		Browser:   b.Name,
	}
	for _, ck := range cookies {
		var expires int64
		if !ck.Session && ck.Expires > 0 {
			expires = int64(ck.Expires)
		}
		sess.Cookies = append(sess.Cookies, session.Cookie{
			Name: ck.Name, Value: ck.Value,
			Domain: ck.Domain, Path: ck.Path,
			Secure: ck.Secure, HTTPOnly: ck.HTTPOnly,
			Expires: expires,
		})
	}
	if err := vault.Save(sess); err != nil {
		return nil, err
	}
	status("已保存 " + fmt.Sprint(len(sess.Cookies)) + " 个 cookie（已加密）")
	return &LoginResult{Session: sess, Browser: b.Name, Cookies: len(sess.Cookies), Duration: time.Since(started)}, nil
}

// probeLogin evaluates a HEAD-like probe from inside the page so it carries the
// browser's own cookies and TLS session.
func probeLogin(c *cdpClient, url string) bool {
	expr := fmt.Sprintf(`(async()=>{try{const r=await fetch(%q,{credentials:"include",method:"GET"});return r.status>=200&&r.status<400;}catch(e){return false;}})()`, url)
	raw, err := c.call("Runtime.evaluate", map[string]any{
		"expression":    expr,
		"awaitPromise":  true,
		"returnByValue": true,
	}, 10*time.Second)
	if err != nil {
		return false
	}
	var out struct {
		Result struct {
			Value bool `json:"value"`
		} `json:"result"`
	}
	if err := jsonUnmarshal(raw, &out); err != nil {
		return false
	}
	return out.Result.Value
}

// userAgentOf reads navigator.userAgent so the web adapter can replay the same
// client the login was made with.
func userAgentOf(c *cdpClient) string {
	raw, err := c.call("Runtime.evaluate", map[string]any{
		"expression":    "navigator.userAgent",
		"returnByValue": true,
	}, 10*time.Second)
	if err != nil {
		return ""
	}
	var out struct {
		Result struct {
			Value string `json:"value"`
		} `json:"result"`
	}
	if err := jsonUnmarshal(raw, &out); err != nil {
		return ""
	}
	return out.Result.Value
}

// Capture reads the current cookie jar of a still-open login browser without
// waiting: used by the console's "save now" button.
func Capture(ctx context.Context, vault *session.Vault, platform, label string, port int, domains []string, browser string) (*LoginResult, error) {
	start := time.Now()
	target, err := waitForTarget(port, func(t cdpTarget) bool { return t.Type == "page" }, time.Now().Add(10*time.Second))
	if err != nil {
		return nil, err
	}
	client, err := dialCDP(target.WebSocketDebuggerURL, 10*time.Second)
	if err != nil {
		return nil, err
	}
	defer client.Close()
	cookies, err := getAllCookies(client, domains, 15*time.Second)
	if err != nil {
		return nil, err
	}
	if len(cookies) == 0 {
		return nil, fmt.Errorf("launcher: no cookies captured")
	}
	sess := &session.Session{Platform: platform, Label: label, Browser: browser, UserAgent: userAgentOf(client)}
	for _, ck := range cookies {
		var expires int64
		if !ck.Session && ck.Expires > 0 {
			expires = int64(ck.Expires)
		}
		sess.Cookies = append(sess.Cookies, session.Cookie{
			Name: ck.Name, Value: ck.Value, Domain: ck.Domain, Path: ck.Path,
			Secure: ck.Secure, HTTPOnly: ck.HTTPOnly, Expires: expires,
		})
	}
	if err := vault.Save(sess); err != nil {
		return nil, err
	}
	return &LoginResult{Session: sess, Browser: browser, Cookies: len(sess.Cookies), Duration: time.Since(start)}, nil
}

func sanitizeDir(name string) string {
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
		return "unknown"
	}
	return b.String()
}
