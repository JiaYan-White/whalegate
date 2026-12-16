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
	// CheckURL, when set, is polled for a 2xx to decide "login finished".
	CheckURL string

	// Capture, when closed, tells the flow to save the cookies immediately.
	// The console's "完成登录" button drives it; it is what makes a recipe
	// without CheckURL (workbuddy) usable at all. It is safe to close before
	// the browser is ready: a closed channel stays ready, so the signal cannot
	// be lost.
	Capture <-chan struct{}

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
	target, err := waitForTarget(ctx, port, func(t cdpTarget) bool {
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
		status("登录成功会自动检测；也可以随时回到控制台点「完成登录」")
	} else {
		status("登录完成后，回到控制台点「完成登录」")
	}

	check := func() bool {
		if req.CheckURL == "" || !probeLogin(client, req.CheckURL) {
			return false
		}
		status("检测到已登录，正在保存…")
		return true
	}
	if err := waitForLogin(ctx, req.Capture, check, req.Timeout, 2*time.Second); err != nil {
		return nil, err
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

// waitForLogin blocks until the user signals capture, check reports a finished
// login, the context is canceled, or timeout elapses.
//
// interval is a parameter so tests can exercise the probe branch without
// waiting two real seconds.
func waitForLogin(ctx context.Context, capture <-chan struct{}, check func() bool, timeout, interval time.Duration) error {
	if interval <= 0 {
		interval = 2 * time.Second
	}
	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	deadline := time.NewTimer(timeout)
	defer deadline.Stop()
	for {
		select {
		case <-ctx.Done():
			return fmt.Errorf("launcher: login canceled: %w", ctx.Err())
		case <-capture:
			return nil
		case <-deadline.C:
			return fmt.Errorf("launcher: login timed out after %s", timeout)
		case <-ticker.C:
			if check != nil && check() {
				return nil
			}
		}
	}
}

// probeLogin evaluates a HEAD-like probe from inside the page so it carries the
// browser's own cookies and TLS session.
//
// A redirect is treated as "not logged in": fetch follows it, and these APIs
// redirect unauthenticated callers to the login page, whose 200 must not be
// mistaken for a completed session.
func probeLogin(c *cdpClient, url string) bool {
	expr := fmt.Sprintf(`(async()=>{try{const r=await fetch(%q,{credentials:"include",method:"GET"});return r.ok&&!r.redirected;}catch(e){return false;}})()`, url)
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
