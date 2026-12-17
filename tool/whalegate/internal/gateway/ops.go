package gateway

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"whalegate/internal/ir"
)

// P1-21: per-client-key rate limits and quotas.
//
// A client key is the only identity the gateway has: one issued to a script, one
// to Codex, one to a phone. Without limits a runaway agent using one key can burn
// the platform RPM for everything else. tokens.json therefore carries optional
// limits per key (rpm, tpm, daily_requests, daily_tokens); zero means "no limit".
// Counters live in memory and reset on restart, which is the right trade for a
// local gateway: a restart at worst hands a script a second daily budget.

// tokenLimits is the optional limit block on one token.
type tokenLimits struct {
	RPM           int `json:"rpm,omitempty"`
	TPM           int `json:"tpm,omitempty"`
	DailyRequests int `json:"daily_requests,omitempty"`
	DailyTokens   int `json:"daily_tokens,omitempty"`
}

// keyUsage is the live counter of one key's current budget windows.
type keyUsage struct {
	day      string
	requests int
	tokens   int

	minute      int64
	minRequests int
	minTokens   int

	lastUsed     time.Time
	rejectedRate int
	rejectedQuot int
}

// keyUsageStore keeps one counter per token id.
type keyUsageStore struct {
	mu   sync.Mutex
	byID map[string]*keyUsage
}

func newKeyUsageStore() *keyUsageStore {
	return &keyUsageStore{byID: map[string]*keyUsage{}}
}

func (u *keyUsageStore) slot(id string, now time.Time) *keyUsage {
	v := u.byID[id]
	if v == nil {
		v = &keyUsage{}
		u.byID[id] = v
	}
	day := now.Format("2006-01-02")
	if v.day != day {
		v.day = day
		v.requests = 0
		v.tokens = 0
	}
	minute := now.Unix() / 60
	if v.minute != minute {
		v.minute = minute
		v.minRequests = 0
		v.minTokens = 0
	}
	return v
}

// keyUsageView is the console view of one key's usage today.
type keyUsageView struct {
	ID           string `json:"id"`
	Day          string `json:"day"`
	Requests     int    `json:"requests"`
	Tokens       int    `json:"tokens"`
	MinuteUsed   int    `json:"minute_requests"`
	RejectedRate int    `json:"rejected_rate"`
	RejectedQuot int    `json:"rejected_quota"`
	LastUsed     string `json:"last_used,omitempty"`
}

func (u *keyUsageStore) get(id string, now time.Time) keyUsageView {
	u.mu.Lock()
	defer u.mu.Unlock()
	view := keyUsageView{ID: id, Day: now.Format("2006-01-02")}
	v := u.byID[id]
	if v == nil {
		return view
	}
	view.Requests = v.requests
	view.Tokens = v.tokens
	view.RejectedRate = v.rejectedRate
	view.RejectedQuot = v.rejectedQuot
	view.LastUsed = formatTokenTime(v.lastUsed)
	if v.minute == now.Unix()/60 {
		view.MinuteUsed = v.minRequests
	}
	return view
}

// quotaError is a client-key budget refusal, answered 429.
type quotaError struct {
	scope string
	limit int
}

func (e *quotaError) Error() string {
	return fmt.Sprintf("本地 key 的%s已达上限（%d），请稍后再试，或在控制台调整该 key 的额度", e.scope, e.limit)
}

// reserve checks and charges one request against a key's limits. A nil limit
// charges nothing.
func (u *keyUsageStore) reserve(id string, lim *tokenLimits, now time.Time) (time.Duration, error) {
	if lim == nil {
		return 0, nil
	}
	u.mu.Lock()
	defer u.mu.Unlock()
	v := u.slot(id, now)
	if lim.DailyRequests > 0 && v.requests >= lim.DailyRequests {
		v.rejectedQuot++
		return time.Hour, &quotaError{scope: "今天的请求数", limit: lim.DailyRequests}
	}
	if lim.DailyTokens > 0 && v.tokens >= lim.DailyTokens {
		v.rejectedQuot++
		return time.Hour, &quotaError{scope: "今天的 token 数", limit: lim.DailyTokens}
	}
	if lim.RPM > 0 && v.minRequests >= lim.RPM {
		v.rejectedRate++
		return time.Duration(60-now.Unix()%60) * time.Second, &quotaError{scope: "每分钟请求数", limit: lim.RPM}
	}
	if lim.TPM > 0 && v.minTokens >= lim.TPM {
		v.rejectedRate++
		return time.Duration(60-now.Unix()%60) * time.Second, &quotaError{scope: "每分钟 token 数", limit: lim.TPM}
	}
	v.requests++
	v.minRequests++
	v.lastUsed = now
	return 0, nil
}

// chargeTokens adds a completed turn's token count to the key's budgets.
func (u *keyUsageStore) chargeTokens(id string, tokens int, now time.Time) {
	if id == "" || tokens <= 0 {
		return
	}
	u.mu.Lock()
	defer u.mu.Unlock()
	v := u.slot(id, now)
	v.tokens += tokens
	v.minTokens += tokens
}

// reserveFor applies the limits of the token that authenticated a request. It
// writes the 429 itself and reports false when the key is over budget.
// Configuration keys carry no per-key budget; only console-issued tokens do.
func (s *Server) reserveFor(w http.ResponseWriter, r *http.Request, tokenID string) bool {
	if s.keyUsage == nil || s.tokens == nil || tokenID == "" {
		return true
	}
	lim := s.tokens.limitsOf(tokenID)
	wait, err := s.keyUsage.reserve(tokenID, lim, time.Now())
	if err == nil {
		return true
	}
	var qe *quotaError
	if !errors.As(err, &qe) {
		return true
	}
	secs := int(wait.Seconds())
	if secs < 1 {
		secs = 1
	}
	if secs > 3600 {
		secs = 3600
	}
	w.Header().Set("Retry-After", fmt.Sprint(secs))
	writeError(w, http.StatusTooManyRequests, "key_quota_exceeded", err.Error())
	return false
}

// tokenIDKey carries the authenticating token id through the request context so
// the usage charge after a turn can find it.
type tokenIDKeyType struct{}

var tokenIDKey tokenIDKeyType

func withTokenID(ctx context.Context, id string) context.Context {
	if id == "" {
		return ctx
	}
	return context.WithValue(ctx, tokenIDKey, id)
}

func tokenIDFrom(ctx context.Context) string {
	if ctx == nil {
		return ""
	}
	id, _ := ctx.Value(tokenIDKey).(string)
	return id
}

// chargeTurnUsage adds a completed turn's tokens to the client key's budget. It
// is a no-op when the request was not authenticated by a console token.
func (s *Server) chargeTurnUsage(ctx context.Context, usage *ir.Usage) {
	if s.keyUsage == nil || usage == nil {
		return
	}
	if id := tokenIDFrom(ctx); id != "" {
		s.keyUsage.chargeTokens(id, usage.InputTokens+usage.OutputTokens, time.Now())
	}
}

// ---------------------------------------------------------------------------
// P1-20: per-account statistics
// ---------------------------------------------------------------------------

// AccountStat is one account's live counters for the console.
type AccountStat struct {
	Label        string `json:"label"`
	Source       string `json:"source"` // config | vault | none
	Requests     int    `json:"requests"`
	Errors       int    `json:"errors"`
	InputTokens  int    `json:"input_tokens"`
	OutputTokens int    `json:"output_tokens"`
	LastUsed     string `json:"last_used,omitempty"`
	LastError    string `json:"last_error,omitempty"`
	Cooling      bool   `json:"cooling"`
	DailyQuota   int    `json:"daily_quota,omitempty"`
	DailyUsed    int    `json:"daily_used"`
}

// accountCounter is one account's runtime record, kept on its route.
type accountCounter struct {
	requests atomic.Int64
	errors   atomic.Int64
	input    atomic.Int64
	output   atomic.Int64

	mu        sync.Mutex
	lastUsed  time.Time
	lastError string
	day       string
	dailyUsed int
}

// accountCounterFor returns (creating) the counter for an account label.
func (r *platformRoute) accountCounterFor(label string) *accountCounter {
	r.acctMu.Lock()
	defer r.acctMu.Unlock()
	if r.accts == nil {
		r.accts = map[string]*accountCounter{}
	}
	c := r.accts[label]
	if c == nil {
		c = &accountCounter{}
		r.accts[label] = c
	}
	return c
}

// noteAccount records one turn's outcome on its account.
func (r *platformRoute) noteAccount(label string, ok bool, usage *ir.Usage, err error) {
	c := r.accountCounterFor(label)
	c.requests.Add(1)
	now := time.Now()
	c.mu.Lock()
	c.lastUsed = now
	day := now.Format("2006-01-02")
	if c.day != day {
		c.day = day
		c.dailyUsed = 0
	}
	c.dailyUsed++
	if !ok {
		c.errors.Add(1)
		if err != nil {
			msg := err.Error()
			if len(msg) > 240 {
				msg = msg[:240]
			}
			c.lastError = msg
		}
	}
	c.mu.Unlock()
	if usage != nil {
		c.input.Add(int64(usage.InputTokens))
		c.output.Add(int64(usage.OutputTokens))
	}
}

// dailyQuotaReached reports whether an account has served its declared daily
// request quota. It only skips rotating the account; when every account is over
// budget the pool still hands them out (failing closed would take the platform
// down a few minutes early, which is worse than a handful of extra requests).
func (r *platformRoute) dailyQuotaReached(label string) bool {
	q := r.cfg.AccountQuota(label)
	if q <= 0 {
		return false
	}
	r.acctMu.Lock()
	c := r.accts[label]
	r.acctMu.Unlock()
	if c == nil {
		return false
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.day == time.Now().Format("2006-01-02") && c.dailyUsed >= q
}

// accountStats snapshots every account of the route, in pool order.
func (r *platformRoute) accountStats(source func(label string) string) []AccountStat {
	states := r.pool.States()
	out := make([]AccountStat, 0, len(states))
	for _, st := range states {
		row := AccountStat{Label: st.Label, Cooling: st.Cooling}
		if source != nil {
			row.Source = source(st.Label)
		}
		r.acctMu.Lock()
		c := r.accts[st.Label]
		r.acctMu.Unlock()
		if c != nil {
			row.Requests = int(c.requests.Load())
			row.Errors = int(c.errors.Load())
			row.InputTokens = int(c.input.Load())
			row.OutputTokens = int(c.output.Load())
			c.mu.Lock()
			row.LastUsed = formatTokenTime(c.lastUsed)
			row.LastError = c.lastError
			row.DailyUsed = c.dailyUsed
			c.mu.Unlock()
		}
		if q := r.cfg.AccountQuota(st.Label); q > 0 {
			row.DailyQuota = q
		}
		out = append(out, row)
	}
	return out
}

// ---------------------------------------------------------------------------
// P1-24: metrics endpoint (Prometheus text format)
// ---------------------------------------------------------------------------

// handleMetrics serves GET /metrics: a small Prometheus exposition built from
// the request ring and per-route counters. It is mounted on the console's
// loopback-only API and carries no secrets.
func (c *console) handleMetrics(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		writeError(w, http.StatusMethodNotAllowed, "method_not_allowed", "GET required")
		return
	}
	s := c.srv
	var b strings.Builder
	b.WriteString("# HELP whalegate_up 1 while the gateway is serving\n# TYPE whalegate_up gauge\nwhalegate_up 1\n")
	b.WriteString("# HELP whalegate_requests_recent Proxied requests in the recent ring, by platform and status\n")
	b.WriteString("# TYPE whalegate_requests_recent gauge\n")
	if s.reqlog != nil {
		counts := map[[2]string]int{}
		for _, rec := range s.reqlog.Recent(0) {
			platform := rec.RoutePlatform
			if platform == "" {
				platform = rec.Platform
			}
			counts[[2]string{platform, fmt.Sprint(rec.Status)}]++
		}
		for key, n := range counts {
			fmt.Fprintf(&b, "whalegate_requests_recent{platform=%q,status=%q} %d\n", escLabel(key[0]), key[1], n)
		}
	}
	b.WriteString("# HELP whalegate_route_active_streams Currently active streams per platform\n")
	b.WriteString("# TYPE whalegate_route_active_streams gauge\n")
	b.WriteString("# HELP whalegate_route_ttfb_ms EWMA time to first byte per platform\n")
	b.WriteString("# TYPE whalegate_route_ttfb_ms gauge\n")
	b.WriteString("# HELP whalegate_route_error_rate EWMA error rate per platform\n")
	b.WriteString("# TYPE whalegate_route_error_rate gauge\n")
	for _, route := range s.routes {
		st := route.statsSnapshot()
		fmt.Fprintf(&b, "whalegate_route_active_streams{platform=%q} %d\n", escLabel(route.cfg.Name), route.activeStreams.Load())
		fmt.Fprintf(&b, "whalegate_route_ttfb_ms{platform=%q} %.0f\n", escLabel(route.cfg.Name), st.ttfbMS)
		fmt.Fprintf(&b, "whalegate_route_error_rate{platform=%q} %.4f\n", escLabel(route.cfg.Name), st.errRate)
	}
	if s.stats != nil {
		sum := s.stats.Summary(1)
		b.WriteString("# HELP whalegate_today_input_tokens Input tokens proxied today\n# TYPE whalegate_today_input_tokens gauge\n")
		fmt.Fprintf(&b, "whalegate_today_input_tokens %d\n", sum.Totals.InputTokens)
		b.WriteString("# HELP whalegate_today_output_tokens Output tokens proxied today\n# TYPE whalegate_today_output_tokens gauge\n")
		fmt.Fprintf(&b, "whalegate_today_output_tokens %d\n", sum.Totals.OutputTokens)
	}
	w.Header().Set("Content-Type", "text/plain; version=0.0.4; charset=utf-8")
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write([]byte(b.String()))
}

// escLabel escapes a Prometheus label value.
func escLabel(v string) string {
	v = strings.ReplaceAll(v, "\\", "\\\\")
	v = strings.ReplaceAll(v, "\"", "\\\"")
	v = strings.ReplaceAll(v, "\n", "\\n")
	return v
}

// ---------------------------------------------------------------------------
// P1-27: diagnostic bundle
// ---------------------------------------------------------------------------

// diagBundle gathers the non-secret state a bug report needs: version, config
// shape (credentials redacted), health, and the last log lines.
func (c *console) diagBundle() []byte {
	s := c.srv
	type platformDiag struct {
		Name    string `json:"name"`
		Type    string `json:"type"`
		BaseURL string `json:"base_url"`
		Models  int    `json:"models"`
		Enabled bool   `json:"enabled"`
		Status  string `json:"status"`
	}
	diag := struct {
		Version   string         `json:"version"`
		OS        string         `json:"os"`
		Listen    string         `json:"listen"`
		Platforms []platformDiag `json:"platforms"`
		Auto      any            `json:"auto"`
		Limits    any            `json:"limits"`
		Logs      []string       `json:"logs"`
	}{Version: s.version, OS: runtime.GOOS, Listen: s.Addr()}
	for _, r := range s.routes {
		st := "ready"
		if disabled, reason := s.routeState(r); disabled {
			st = "unconfigured: " + reason
		}
		diag.Platforms = append(diag.Platforms, platformDiag{
			Name: r.cfg.Name, Type: r.cfg.Type, BaseURL: redactURL(r.cfg.BaseURL),
			Models: len(s.modelsForRoute(r)), Enabled: st == "ready", Status: st,
		})
	}
	diag.Auto = c.autoState()
	diag.Limits = s.cfg.Limits
	for _, rec := range s.logbuf.Recent(200) {
		diag.Logs = append(diag.Logs, redactSecrets(rec.Time.Format(time.RFC3339)+" "+rec.Level+" "+rec.Msg))
	}
	data, err := json.MarshalIndent(diag, "", "  ")
	if err != nil {
		return []byte(`{"error":"bundle marshal failed"}`)
	}
	return data
}

// redactURL removes userinfo and query values that sometimes carry keys.
func redactURL(raw string) string {
	if i := strings.IndexByte(raw, '?'); i >= 0 {
		raw = raw[:i] + "?<redacted>"
	}
	if at := strings.Index(raw, "://"); at >= 0 {
		rest := raw[at+3:]
		if u := strings.IndexByte(rest, '@'); u >= 0 {
			raw = raw[:at+3] + "<redacted>@" + rest[u+1:]
		}
	}
	return raw
}

// redactSecrets masks common credential shapes in a log line.
func redactSecrets(line string) string {
	for _, prefix := range []string{"sk-", "wg-", "AIza", "ghp_", "xoxb-"} {
		for {
			i := strings.Index(line, prefix)
			if i < 0 {
				break
			}
			j := i + len(prefix)
			for j < len(line) && (isAlnum(line[j]) || line[j] == '-' || line[j] == '_') {
				j++
			}
			if j-i <= len(prefix)+4 {
				break
			}
			line = line[:i] + prefix + "…<redacted>" + line[j:]
		}
	}
	return line
}

func isAlnum(c byte) bool {
	return (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || (c >= '0' && c <= '9')
}

// handleDiag serves GET /api/diag: the redacted bundle as a downloadable JSON.
func (c *console) handleDiag(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		writeError(w, http.StatusMethodNotAllowed, "method_not_allowed", "GET required")
		return
	}
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Content-Disposition", `attachment; filename="whalegate-diag.json"`)
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write(c.diagBundle())
}

// handleLogDownload streams the recent log lines as a .log file (P1-25).
func (c *console) handleLogDownload(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		writeError(w, http.StatusMethodNotAllowed, "method_not_allowed", "GET required")
		return
	}
	recs := c.srv.logbuf.Recent(0)
	w.Header().Set("Content-Type", "text/plain; charset=utf-8")
	w.Header().Set("Content-Disposition", `attachment; filename="whalegate.log"`)
	w.WriteHeader(http.StatusOK)
	for _, rec := range recs {
		fmt.Fprintf(w, "%s %s %s\n", rec.Time.Format(time.RFC3339), strings.ToUpper(rec.Level), redactSecrets(rec.Msg))
	}
}

// P1-26: persisted request log.
//
// The in-memory ring answers "what just happened"; a user debugging a flaky
// provider wants yesterday too. Every finished request is appended to
// <session_dir>/requests.jsonl (one JSON record per line, 0600) and the file is
// trimmed to reqLogKeepLines once it outgrows reqLogMaxBytes. Records carry only
// a key hint, never a key.

const (
	reqLogFileName  = "requests.jsonl"
	reqLogMaxBytes  = 8 << 20
	reqLogKeepLines = 20000
)

// reqLogFile returns the persisted request-log path, "" when the data dir is
// not known yet.
func (s *Server) reqLogFile() string {
	dir := s.cfg.SessionDir
	if dir == "" {
		return ""
	}
	return filepath.Join(dir, reqLogFileName)
}

// appendRequestRecord appends one finished request to the persisted log.
func (s *Server) appendRequestRecord(rec RequestRecord) {
	path := s.reqLogFile()
	if path == "" {
		return
	}
	data, err := json.Marshal(rec)
	if err != nil {
		return
	}
	data = append(data, '\n')
	f, err := os.OpenFile(path, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o600)
	if err != nil {
		return
	}
	_, _ = f.Write(data)
	_ = f.Close()
}

// trimRequestLog rewrites the file keeping the newest records once it is too
// large. It runs after an append, so a crash leaves either the old or the new
// file, never a half-written one (temp + rename).
func (s *Server) trimRequestLog() {
	path := s.reqLogFile()
	if path == "" {
		return
	}
	info, err := os.Stat(path)
	if err != nil || info.Size() < reqLogMaxBytes {
		return
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		return
	}
	lines := strings.Split(strings.TrimRight(string(raw), "\n"), "\n")
	if len(lines) <= reqLogKeepLines {
		return
	}
	lines = lines[len(lines)-reqLogKeepLines:]
	tmp := path + ".tmp"
	if err := os.WriteFile(tmp, []byte(strings.Join(lines, "\n")+"\n"), 0o600); err != nil {
		return
	}
	_ = os.Rename(tmp, path)
}

// readRequestLog returns the last n persisted records, oldest first.
func (s *Server) readRequestLog(n int) []RequestRecord {
	path := s.reqLogFile()
	if path == "" {
		return nil
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		return nil
	}
	lines := strings.Split(strings.TrimRight(string(raw), "\n"), "\n")
	if n <= 0 || n > len(lines) {
		n = len(lines)
	}
	lines = lines[len(lines)-n:]
	out := make([]RequestRecord, 0, len(lines))
	for _, line := range lines {
		if line == "" {
			continue
		}
		var rec RequestRecord
		if json.Unmarshal([]byte(line), &rec) != nil {
			continue
		}
		out = append(out, rec)
	}
	return out
}
