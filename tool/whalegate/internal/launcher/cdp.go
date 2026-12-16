package launcher

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/gorilla/websocket"
)

// cdpClient is a minimal Chrome DevTools Protocol client: enough to read cookies
// and evaluate one expression, and nothing more. A full protocol implementation
// (cdproto) would be a large dependency for two commands.
type cdpClient struct {
	conn *websocket.Conn

	mu      sync.Mutex
	nextID  int
	pending map[int]chan cdpMessage
	closed  bool

	// events collects unsolicited messages so LoadFinished-style waits can see
	// them without racing the reply channel.
	events []cdpMessage
	evMu   sync.Mutex
}

type cdpMessage struct {
	ID     int             `json:"id,omitempty"`
	Method string          `json:"method,omitempty"`
	Params json.RawMessage `json:"params,omitempty"`
	Result json.RawMessage `json:"result,omitempty"`
	Error  *cdpError       `json:"error,omitempty"`
}

type cdpError struct {
	Code    int    `json:"code"`
	Message string `json:"message"`
}

func (e *cdpError) Error() string { return fmt.Sprintf("cdp: %d %s", e.Code, e.Message) }

// dialCDP connects to a target's websocket debugger URL.
func dialCDP(wsURL string, timeout time.Duration) (*cdpClient, error) {
	dialer := websocket.Dialer{HandshakeTimeout: timeout}
	conn, resp, err := dialer.Dial(wsURL, http.Header{})
	if err != nil {
		if resp != nil {
			return nil, fmt.Errorf("cdp: dial %s: %w (HTTP %d)", wsURL, err, resp.StatusCode)
		}
		return nil, fmt.Errorf("cdp: dial %s: %w", wsURL, err)
	}
	c := &cdpClient{conn: conn, pending: map[int]chan cdpMessage{}}
	go c.readLoop()
	return c, nil
}

// readLoop dispatches replies to their waiting callers and stashes events.
func (c *cdpClient) readLoop() {
	for {
		_, data, err := c.conn.ReadMessage()
		if err != nil {
			c.mu.Lock()
			c.closed = true
			for id, ch := range c.pending {
				close(ch)
				delete(c.pending, id)
			}
			c.mu.Unlock()
			return
		}
		var msg cdpMessage
		if err := json.Unmarshal(data, &msg); err != nil {
			continue
		}
		if msg.ID != 0 {
			c.mu.Lock()
			ch, ok := c.pending[msg.ID]
			delete(c.pending, msg.ID)
			c.mu.Unlock()
			if ok {
				ch <- msg
			}
			continue
		}
		c.evMu.Lock()
		// Cap the buffer: only the recent events matter and an unbounded slice
		// would grow for as long as the login window stays open.
		if len(c.events) > 256 {
			c.events = c.events[len(c.events)-128:]
		}
		c.events = append(c.events, msg)
		c.evMu.Unlock()
	}
}

// call sends one command and waits for its reply.
func (c *cdpClient) call(method string, params any, timeout time.Duration) (json.RawMessage, error) {
	c.mu.Lock()
	if c.closed {
		c.mu.Unlock()
		return nil, fmt.Errorf("cdp: connection closed")
	}
	c.nextID++
	id := c.nextID
	ch := make(chan cdpMessage, 1)
	c.pending[id] = ch
	c.mu.Unlock()

	var raw json.RawMessage
	if params != nil {
		b, err := json.Marshal(params)
		if err != nil {
			return nil, err
		}
		raw = b
	}
	payload := map[string]any{"id": id, "method": method}
	if raw != nil {
		payload["params"] = raw
	}
	if err := c.conn.WriteJSON(payload); err != nil {
		return nil, fmt.Errorf("cdp: write %s: %w", method, err)
	}

	select {
	case msg, ok := <-ch:
		if !ok {
			return nil, fmt.Errorf("cdp: connection lost during %s", method)
		}
		if msg.Error != nil {
			return nil, msg.Error
		}
		return msg.Result, nil
	case <-time.After(timeout):
		return nil, fmt.Errorf("cdp: timeout on %s after %s", method, timeout)
	}
}

// Close tears the connection down.
func (c *cdpClient) Close() error {
	c.mu.Lock()
	c.closed = true
	c.mu.Unlock()
	return c.conn.Close()
}

// takeEvents returns and clears the buffered events.
func (c *cdpClient) takeEvents() []cdpMessage {
	c.evMu.Lock()
	defer c.evMu.Unlock()
	out := c.events
	c.events = nil
	return out
}

// hasEvent reports whether a method appeared in the buffered events.
func (c *cdpClient) hasEvent(method string) bool {
	c.evMu.Lock()
	defer c.evMu.Unlock()
	for _, e := range c.events {
		if e.Method == method {
			return true
		}
	}
	return false
}

// cdpTarget is one entry of /json/list.
type cdpTarget struct {
	ID                   string `json:"id"`
	Type                 string `json:"type"`
	Title                string `json:"title"`
	URL                  string `json:"url"`
	WebSocketDebuggerURL string `json:"webSocketDebuggerUrl"`
}

// listTargets reads http://127.0.0.1:<port>/json/list.
func listTargets(port int, timeout time.Duration) ([]cdpTarget, error) {
	url := fmt.Sprintf("http://127.0.0.1:%d/json/list", port)
	client := &http.Client{Timeout: timeout}
	resp, err := client.Get(url)
	if err != nil {
		return nil, fmt.Errorf("launcher: debugger not reachable on %d: %w", port, err)
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(resp.Body)
	if err != nil {
		return nil, err
	}
	var targets []cdpTarget
	if err := json.Unmarshal(body, &targets); err != nil {
		return nil, fmt.Errorf("launcher: parse target list: %w", err)
	}
	return targets, nil
}

// waitForTarget polls until a page target matching want appears.
func waitForTarget(ctx context.Context, port int, want func(cdpTarget) bool, deadline time.Time) (cdpTarget, error) {
	var lastErr error
	for time.Now().Before(deadline) {
		if err := ctx.Err(); err != nil {
			return cdpTarget{}, err
		}
		targets, err := listTargets(port, 2*time.Second)
		if err != nil {
			lastErr = err
		} else {
			for _, t := range targets {
				if t.Type == "page" && want(t) && t.WebSocketDebuggerURL != "" {
					return t, nil
				}
			}
		}
		select {
		case <-ctx.Done():
			return cdpTarget{}, ctx.Err()
		case <-time.After(200 * time.Millisecond):
		}
	}
	if lastErr != nil {
		return cdpTarget{}, fmt.Errorf("launcher: no matching page target: %w", lastErr)
	}
	return cdpTarget{}, fmt.Errorf("launcher: no matching page target appeared")
}

// cdpCookie mirrors Network.Cookie.
type cdpCookie struct {
	Name     string  `json:"name"`
	Value    string  `json:"value"`
	Domain   string  `json:"domain"`
	Path     string  `json:"path"`
	Expires  float64 `json:"expires"`
	HTTPOnly bool    `json:"httpOnly"`
	Secure   bool    `json:"secure"`
	Session  bool    `json:"session"`
}

// getAllCookies reads the whole browser cookie jar for this profile.
//
// Storage.getCookies is browser-scoped and returns cookies for every domain the
// profile touched, including HttpOnly ones, which is exactly what a page script
// cannot do.
func getAllCookies(c *cdpClient, domains []string, timeout time.Duration) ([]cdpCookie, error) {
	// Storage.getCookies lives on the browser target in newer builds, but every
	// Chromium that supports --remote-debugging-port also honours it on a page
	// target, which is where we are attached.
	raw, err := c.call("Storage.getCookies", map[string]any{}, timeout)
	if err != nil {
		// Fall back to the deprecated network API for older builds.
		raw2, err2 := c.call("Network.getAllCookies", map[string]any{}, timeout)
		if err2 != nil {
			return nil, fmt.Errorf("cdp: read cookies: %w", err)
		}
		raw = raw2
	}
	var out struct {
		Cookies []cdpCookie `json:"cookies"`
	}
	if err := json.Unmarshal(raw, &out); err != nil {
		return nil, fmt.Errorf("cdp: parse cookies: %w", err)
	}
	if len(domains) == 0 {
		return out.Cookies, nil
	}
	var kept []cdpCookie
	for _, ck := range out.Cookies {
		if domainMatches(ck.Domain, domains) {
			kept = append(kept, ck)
		}
	}
	return kept, nil
}

// domainMatches reports whether cookieDomain belongs to one of the wanted
// registrable domains. A cookie domain may be ".doubao.com" or "doubao.com", and
// the wanted list holds bare names like "doubao.com", so both directions are
// checked.
func domainMatches(cookieDomain string, want []string) bool {
	cd := strings.TrimPrefix(strings.ToLower(cookieDomain), ".")
	for _, w := range want {
		w = strings.TrimPrefix(strings.ToLower(w), ".")
		if cd == w || strings.HasSuffix(cd, "."+w) {
			return true
		}
	}
	return false
}
