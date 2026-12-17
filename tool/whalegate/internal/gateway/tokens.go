package gateway

import (
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"runtime"
)

// 本地接入令牌（客户端连网关时出示的 key）的管理。
//
// config.yaml 里的 platform.keys / auth.token 是在**构建路由时**快照进内存的，
// 运行期改不了：用户想给一个新客户端发一个 key，只能改配置文件再重启。这里补上
// 另一半——控制台可以即时增删本地 key，`authenticate` 每个请求都实时合并
// 「config 快照 + 动态存储」，新增/删除立刻生效，无需重启。
//
// 存储位置：<session_dir>/tokens.json，和加密的 secrets/ 同级。
//
// 为什么是明文而不是 DPAPI 加密：这里的 key 是**本机网关的接入凭证**，不是上游
// 账号的钱。上游 key 必须加密，因为泄漏 = 别人花你的钱、丢你的号；本地 key 泄漏
// = 别人能用你自己的网关（同一台机器上，能读到这个文件的人本来就能直接改
// config.yaml 或读你的进程内存）。而且 /api/state 一直把 config 里的本地 key 以
// 明文 client_key 返回给控制台页面——本地 key 从来就不是按机密处理的。明文还带来
// 两个实际好处：用户能直接看/改/备份这个文件，且换成 DPAPI 后文件绑定当前 Windows
// 用户，拷到别的机器就失效。文件以 0600 写入，明文只出现在 POST 响应里一次，
// GET /api/state / 日志只出现 hint。
//
// 文件布局：
//
//	{"version":1,"tokens":[{"id","platform","key","label","created","last_used"}]}
//
// platform 为空字符串表示全局令牌：所有平台都接受。

// tokenFileVersion is the schema version of tokens.json.
const tokenFileVersion = 1

// touchFlushDelay coalesces last_used writes. A timestamp is not worth one disk
// write per proxied request.
const touchFlushDelay = 2 * time.Second

// touchFlushMinGap is the least time between two timer-driven rewriting of the
// file. Each rewrite serialises every token, so under a steady trickle of
// requests the timer would otherwise fire every 2s forever; usage timestamps
// tolerate a minute of staleness.
const touchFlushMinGap = 30 * time.Second

// errTokenNotFound reports a delete of an id the store does not hold.
var errTokenNotFound = errors.New("gateway: token not found")

// tokenEntry is one locally issued access token.
//
// Key is the plaintext the client presents. It lives on disk (see the file
// comment for the tradeoff) and is never sent to the console page again after
// the POST that created it.
type tokenEntry struct {
	ID       string    `json:"id"`
	Platform string    `json:"platform"`
	Key      string    `json:"key"`
	Label    string    `json:"label,omitempty"`
	Created  time.Time `json:"created"`
	// omitzero, not omitempty: omitempty has no effect on a struct, so an unused
	// token would otherwise persist as "0001-01-01T00:00:00Z".
	LastUsed time.Time `json:"last_used,omitzero"`
	// ExpiresAt is when the key stops working. Zero means "never".
	ExpiresAt time.Time `json:"expires_at,omitzero"`
	// Disabled revokes the key without deleting its row, so the console keeps
	// its history and a mistakenly revoked key can be re-enabled.
	Disabled bool `json:"disabled,omitempty"`
	// Limits caps what this key may spend (P1-21). Nil means unlimited.
	Limits *tokenLimits `json:"limits,omitempty"`
}

// active reports whether the entry may authenticate at t.
func (e tokenEntry) active(t time.Time) bool {
	if e.Disabled || e.Key == "" {
		return false
	}
	if !e.ExpiresAt.IsZero() && t.After(e.ExpiresAt) {
		return false
	}
	return true
}

// tokenFile is the on-disk document.
type tokenFile struct {
	Version int          `json:"version"`
	Tokens  []tokenEntry `json:"tokens"`
}

// indexedKey is one key compiled for the request path.
type indexedKey struct {
	key []byte
	id  string
}

// tokenIndex is an immutable snapshot of the store for the auth hot path. It is
// rebuilt on every mutation and published atomically, so authenticate never
// takes a lock and never sees a half-updated key set.
type tokenIndex struct {
	global []indexedKey
	byPlat map[string][]indexedKey
}

// tokenStore holds the locally issued tokens and their on-disk file.
type tokenStore struct {
	path string
	log  *slog.Logger

	mu      sync.Mutex
	entries []tokenEntry
	dirty   bool
	timer   *time.Timer
	// lastTouchFlush is when the timer last persisted touch updates.
	lastTouchFlush time.Time

	index atomic.Pointer[tokenIndex]
}

// newTokenStore loads path, or starts empty when it does not exist yet. A
// malformed file is an error rather than a silent reset: the caller decides
// whether to carry on without the store, and a broken file is never overwritten.
func newTokenStore(path string, log *slog.Logger) (*tokenStore, error) {
	if log == nil {
		log = slog.Default()
	}
	ts := &tokenStore{path: path, log: log}
	raw, err := os.ReadFile(path)
	switch {
	case err == nil:
		var doc tokenFile
		if err := json.Unmarshal(raw, &doc); err != nil {
			return nil, fmt.Errorf("gateway: parse %s: %w", path, err)
		}
		ts.entries = doc.Tokens
	case errors.Is(err, os.ErrNotExist):
		// First run: no file yet.
	default:
		return nil, fmt.Errorf("gateway: read %s: %w", path, err)
	}
	ts.rebuild()
	return ts, nil
}

// rebuild recompiles the lookup index from entries. Callers must hold ts.mu, or
// own the store exclusively during construction.
func (ts *tokenStore) rebuild() {
	idx := &tokenIndex{byPlat: map[string][]indexedKey{}}
	now := time.Now()
	for _, e := range ts.entries {
		if !e.active(now) {
			continue
		}
		ik := indexedKey{key: []byte(e.Key), id: e.ID}
		if e.Platform == "" {
			idx.global = append(idx.global, ik)
			continue
		}
		idx.byPlat[e.Platform] = append(idx.byPlat[e.Platform], ik)
	}
	ts.index.Store(idx)
}

// hasAny reports whether any stored token applies to platform (its own keys, or
// a global one). It is what keeps a platform with no config keys from falling
// back to "anonymous" once the user has issued a token for it.
func (ts *tokenStore) hasAny(platform string) bool {
	idx := ts.index.Load()
	if idx == nil {
		return false
	}
	return len(idx.global) > 0 || len(idx.byPlat[platform]) > 0
}

// match returns the id of the token that equals key for platform, if any. The
// comparison is constant time, like the config key check.
func (ts *tokenStore) match(platform string, key []byte) (string, bool) {
	idx := ts.index.Load()
	if idx == nil {
		return "", false
	}
	for _, ik := range idx.global {
		if subtle.ConstantTimeCompare(key, ik.key) == 1 {
			return ik.id, true
		}
	}
	for _, ik := range idx.byPlat[platform] {
		if subtle.ConstantTimeCompare(key, ik.key) == 1 {
			return ik.id, true
		}
	}
	return "", false
}

// limitsOf returns the limits attached to a token id, nil when the token is
// unknown or unlimited.
func (ts *tokenStore) limitsOf(id string) *tokenLimits {
	ts.mu.Lock()
	defer ts.mu.Unlock()
	for i := range ts.entries {
		if ts.entries[i].ID == id {
			return ts.entries[i].Limits
		}
	}
	return nil
}

// get returns one entry by id.
func (ts *tokenStore) get(id string) (tokenEntry, bool) {
	ts.mu.Lock()
	defer ts.mu.Unlock()
	for i := range ts.entries {
		if ts.entries[i].ID == id {
			return ts.entries[i], true
		}
	}
	return tokenEntry{}, false
}

// update applies fn to the entry with id and persists. A write failure restores
// the previous entry, so a failed edit never survives only in memory.
func (ts *tokenStore) update(id string, fn func(*tokenEntry)) (tokenEntry, error) {
	ts.mu.Lock()
	defer ts.mu.Unlock()
	idx := -1
	for i := range ts.entries {
		if ts.entries[i].ID == id {
			idx = i
			break
		}
	}
	if idx < 0 {
		return tokenEntry{}, errTokenNotFound
	}
	old := ts.entries[idx]
	next := old
	fn(&next)
	ts.entries[idx] = next
	ts.rebuild()
	if err := ts.writeLocked(); err != nil {
		ts.entries[idx] = old
		ts.rebuild()
		return tokenEntry{}, err
	}
	return next, nil
}

// list returns a copy of every stored entry, oldest first.
func (ts *tokenStore) list() []tokenEntry {
	ts.mu.Lock()
	defer ts.mu.Unlock()
	out := make([]tokenEntry, len(ts.entries))
	copy(out, ts.entries)
	return out
}

// findByKey reports the entry already holding this platform+key pair.
func (ts *tokenStore) findByKey(platform, key string) (tokenEntry, bool) {
	ts.mu.Lock()
	defer ts.mu.Unlock()
	for _, e := range ts.entries {
		if e.Platform == platform && e.Key == key {
			return e, true
		}
	}
	return tokenEntry{}, false
}

// add appends an entry and persists it. On a write failure the in-memory state
// is rolled back, so memory never claims a token the disk does not have.
func (ts *tokenStore) add(e tokenEntry) error {
	ts.mu.Lock()
	defer ts.mu.Unlock()
	next := make([]tokenEntry, len(ts.entries), len(ts.entries)+1)
	copy(next, ts.entries)
	next = append(next, e)
	ts.entries = next
	ts.rebuild()
	if err := ts.writeLocked(); err != nil {
		ts.entries = ts.entries[:len(ts.entries)-1]
		ts.rebuild()
		return err
	}
	return nil
}

// remove deletes the entry with id and persists. A write failure restores the
// previous state, so a failed delete cannot take effect only until restart.
func (ts *tokenStore) remove(id string) error {
	ts.mu.Lock()
	defer ts.mu.Unlock()
	idx := -1
	for i := range ts.entries {
		if ts.entries[i].ID == id {
			idx = i
			break
		}
	}
	if idx < 0 {
		return errTokenNotFound
	}
	next := make([]tokenEntry, 0, len(ts.entries)-1)
	next = append(next, ts.entries[:idx]...)
	next = append(next, ts.entries[idx+1:]...)
	old := ts.entries
	ts.entries = next
	ts.rebuild()
	if err := ts.writeLocked(); err != nil {
		ts.entries = old
		ts.rebuild()
		return err
	}
	return nil
}

// touch records that a token was used. It updates memory synchronously (so the
// console sees it at once) and lets a timer persist it, because writing the file
// on every authenticated request would be one disk write per proxied call.
// Failures are logged, never returned: a lost timestamp must not fail a request.
func (ts *tokenStore) touch(id string) {
	if id == "" {
		return
	}
	ts.mu.Lock()
	defer ts.mu.Unlock()
	for i := range ts.entries {
		if ts.entries[i].ID != id {
			continue
		}
		ts.entries[i].LastUsed = time.Now().UTC()
		ts.dirty = true
		if ts.timer != nil {
			return
		}
		// Re-arming on every request would keep pushing the write forever. Hold
		// the first timer until it fires, then wait out the minimum gap.
		wait := touchFlushDelay
		if gap := touchFlushMinGap - time.Since(ts.lastTouchFlush); gap > wait {
			wait = gap
		}
		ts.timer = time.AfterFunc(wait, ts.flushQuiet)
		return
	}
}

// flushQuiet is the timer callback: it takes the lock itself, so it must not run
// under the caller's lock (defer runs at return, but a Timer callback can fire
// concurrently with any store method).
func (ts *tokenStore) flushQuiet() { ts.flush() }

// flush persists pending last_used updates.
func (ts *tokenStore) flush() {
	ts.mu.Lock()
	defer ts.mu.Unlock()
	ts.timer = nil
	if !ts.dirty {
		return
	}
	ts.dirty = false
	ts.lastTouchFlush = time.Now()
	if err := ts.writeLocked(); err != nil {
		ts.log.Warn("token store flush failed", "err", err)
	}
}

// writeLocked writes the whole document. Callers must hold ts.mu. It writes a
// temp file and renames it, so a crash mid-write cannot truncate a working
// store. The content is plaintext by design (see the file comment).
func (ts *tokenStore) writeLocked() error {
	doc := tokenFile{Version: tokenFileVersion, Tokens: ts.entries}
	if doc.Tokens == nil {
		doc.Tokens = []tokenEntry{}
	}
	data, err := json.MarshalIndent(&doc, "", "  ")
	if err != nil {
		return fmt.Errorf("gateway: marshal token store: %w", err)
	}
	dir := filepath.Dir(ts.path)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return fmt.Errorf("gateway: create token dir: %w", err)
	}
	// A unique temp name, not a fixed "<path>.tmp". Two instances sharing one
	// session dir would otherwise fight over the same temp file, and a single
	// stale leftover (read-only, or a directory left by a crashed run) would
	// fail every later write with a confusing "access denied".
	f, err := os.CreateTemp(dir, filepath.Base(ts.path)+".*.tmp")
	if err != nil {
		return fmt.Errorf("gateway: create token temp: %w", err)
	}
	tmp := f.Name()
	defer func() {
		if tmp != "" {
			os.Remove(tmp)
		}
	}()
	if _, err := f.Write(data); err != nil {
		f.Close()
		return fmt.Errorf("gateway: write token store: %w", err)
	}
	if err := f.Close(); err != nil {
		return fmt.Errorf("gateway: close token store: %w", err)
	}
	if err := os.Chmod(tmp, 0o600); err != nil {
		return fmt.Errorf("gateway: chmod token store: %w", err)
	}
	if err := os.Rename(tmp, ts.path); err != nil {
		return fmt.Errorf("gateway: replace token store: %w", err)
	}
	tmp = "" // renamed into place; nothing left to clean up
	return nil
}

// sessionDir resolves the directory the session store lives in, creating the
// first writable candidate when config.yaml does not name one. It is the same
// directory openVault picks, so tokens.json ends up beside secrets/.
func (s *Server) sessionDir() (string, error) {
	if s.cfg.SessionDir != "" {
		return s.cfg.SessionDir, nil
	}
	var lastErr error
	for _, dir := range sessionDirCandidates("") {
		if err := prepareDir(dir); err != nil {
			lastErr = err
			continue
		}
		s.cfg.SessionDir = dir
		return dir, nil
	}
	return "", fmt.Errorf("gateway: no writable session dir for the token store: %w", lastErr)
}

// openTokenStore loads <session_dir>/tokens.json.
func (s *Server) openTokenStore() error {
	dir, err := s.sessionDir()
	if err != nil {
		return err
	}
	st, err := newTokenStore(filepath.Join(dir, "tokens.json"), s.log)
	if err != nil {
		return err
	}
	s.tokens = st
	// A server that is never Shutdown'd (tests, a failed Start) must still stop
	// its deferred last_used flush, or it would write into a directory its owner
	// has already cleaned up.
	runtime.SetFinalizer(s, (*Server).closeStores)
	s.log.Info("token store ready", "path", st.path)
	return nil
}

// Close cancels the pending last_used flush and writes any pending change.
func (ts *tokenStore) Close() {
	if ts == nil {
		return
	}
	ts.mu.Lock()
	if ts.timer != nil {
		ts.timer.Stop()
		ts.timer = nil
	}
	dirty := ts.dirty
	ts.mu.Unlock()
	if dirty {
		ts.flush()
	}
}

// closeStores releases every background ticker a server may have started.
func (s *Server) closeStores() {
	if s == nil {
		return
	}
	if s.tokens != nil {
		s.tokens.Close()
	}
	if s.stats != nil {
		s.stats.Close()
	}
}

// newTokenID mints a stable, non-secret identifier used by DELETE.
func newTokenID() (string, error) {
	var b [8]byte
	if _, err := io.ReadFull(rand.Reader, b[:]); err != nil {
		return "", err
	}
	return "tok_" + hex.EncodeToString(b[:]), nil
}

// newLocalToken mints a client-facing key. The "wg-" prefix makes it obvious in
// a client's config where the value came from.
func newLocalToken() (string, error) {
	var b [16]byte
	if _, err := io.ReadFull(rand.Reader, b[:]); err != nil {
		return "", err
	}
	return "wg-" + hex.EncodeToString(b[:]), nil
}

// configTokenID derives a stable, non-reversible id for a key declared in
// config.yaml. It is what DELETE compares against to answer config_managed
// instead of not_found, and it never reveals the key.
func configTokenID(platform, key string) string {
	sum := sha256.Sum256([]byte(platform + "\x00" + key))
	return "cfg_" + hex.EncodeToString(sum[:6])
}

// isConfigTokenID reports whether id names a key declared in config.yaml, which
// the console must not delete.
func (s *Server) isConfigTokenID(id string) bool {
	for _, route := range s.routes {
		for _, k := range route.cfg.Keys {
			if configTokenID(route.cfg.Name, k) == id {
				return true
			}
		}
	}
	if s.auto != nil {
		for _, k := range s.auto.plainKeys() {
			if configTokenID("auto", k) == id {
				return true
			}
		}
	}
	return s.cfg.Auth.Token != "" && configTokenID("", s.cfg.Auth.Token) == id
}

// formatTokenTime renders a timestamp as RFC3339, or "" when unset so the field
// is omitted from the JSON.
func formatTokenTime(t time.Time) string {
	if t.IsZero() {
		return ""
	}
	return t.UTC().Format(time.RFC3339)
}

// idFor returns the id of the stored token that equals key, or "" when the key
// is one of the config keys (or present in no store). It lets dispatch attach
// the token id to the request context without a second comparison pass.
func (ts *tokenStore) idFor(platform, key string) string {
	if ts == nil || key == "" {
		return ""
	}
	e, ok := ts.findByKey(platform, key)
	if !ok || !e.active(time.Now()) {
		return ""
	}
	return e.ID
}

// tokenView is one row of GET /api/tokens. It carries a hint, never a plaintext
// key.
type tokenView struct {
	ID        string        `json:"id"`
	Platform  string        `json:"platform"`
	Hint      string        `json:"hint"`
	Source    string        `json:"source"`
	Label     string        `json:"label,omitempty"`
	Created   string        `json:"created,omitempty"`
	LastUsed  string        `json:"last_used,omitempty"`
	ExpiresAt string        `json:"expires_at,omitempty"`
	Expired   bool          `json:"expired,omitempty"`
	Disabled  bool          `json:"disabled,omitempty"`
	Limits    *tokenLimits  `json:"limits,omitempty"`
	Usage     *keyUsageView `json:"usage,omitempty"`
}

// tokensResponse is the GET /api/tokens body.
type tokensResponse struct {
	Tokens []tokenView `json:"tokens"`
}

// tokenCreateRequest is the POST /api/tokens body. An empty key means "generate
// one"; an empty platform means a global token.
type tokenCreateRequest struct {
	Platform string `json:"platform"`
	Key      string `json:"key"`
	Label    string `json:"label"`
	// ExpiresInDays sets an expiry; zero means "never".
	ExpiresInDays int `json:"expires_in_days"`
	// Limits caps this key's usage; omitted fields mean unlimited.
	Limits *tokenLimits `json:"limits"`
}

// tokenPatchRequest is the PATCH /api/tokens?id= body. Every field is optional;
// a pointer tells "set to this" apart from "leave alone".
type tokenPatchRequest struct {
	Label         *string      `json:"label"`
	Disabled      *bool        `json:"disabled"`
	ExpiresInDays *int         `json:"expires_in_days"`
	ClearExpiry   bool         `json:"clear_expiry"`
	Limits        *tokenLimits `json:"limits"`
}

// tokenCreatedResponse is the POST /api/tokens body. Key is the plaintext, and
// this response is the only place it ever appears.
type tokenCreatedResponse struct {
	OK       bool   `json:"ok"`
	ID       string `json:"id"`
	Platform string `json:"platform"`
	Hint     string `json:"hint"`
	Key      string `json:"key"`
	Created  string `json:"created"`
}

// tokenDeletedResponse is the DELETE /api/tokens body.
type tokenDeletedResponse struct {
	OK bool   `json:"ok"`
	ID string `json:"id"`
}

// handleTokens serves the console's local-token API:
//
//	GET    /api/tokens              list config + stored tokens (hints only)
//	POST   /api/tokens              add {"platform","key","label","expires_in_days","limits"}
//	PATCH  /api/tokens?id=<id>      edit label, disabled, expiry and limits
//	DELETE /api/tokens?id=<id>      remove one stored token
//	POST   /api/tokens/revoke-all   remove every stored token
func (c *console) handleTokens(w http.ResponseWriter, r *http.Request) {
	if r.URL.Path == "/api/tokens/revoke-all" {
		c.revokeAllTokens(w, r)
		return
	}
	switch r.Method {
	case http.MethodGet:
		c.listTokens(w)
	case http.MethodPost:
		c.createToken(w, r)
	case http.MethodPatch:
		c.patchToken(w, r)
	case http.MethodDelete:
		c.deleteToken(w, r)
	default:
		w.Header().Set("Allow", "GET, POST, PATCH, DELETE")
		writeError(w, http.StatusMethodNotAllowed, "method_not_allowed", "use GET, POST, PATCH or DELETE")
	}
}

func (c *console) listTokens(w http.ResponseWriter) {
	s := c.srv
	out := make([]tokenView, 0)
	if s.tokens != nil {
		now := time.Now()
		for _, e := range s.tokens.list() {
			row := tokenView{
				ID:        e.ID,
				Platform:  e.Platform,
				Hint:      keyHint([]string{e.Key}),
				Source:    "store",
				Label:     e.Label,
				Created:   formatTokenTime(e.Created),
				LastUsed:  formatTokenTime(e.LastUsed),
				ExpiresAt: formatTokenTime(e.ExpiresAt),
				Expired:   !e.ExpiresAt.IsZero() && now.After(e.ExpiresAt),
				Disabled:  e.Disabled,
				Limits:    e.Limits,
			}
			if s.keyUsage != nil {
				u := s.keyUsage.get(e.ID, now)
				row.Usage = &u
			}
			out = append(out, row)
		}
	}
	// Config-declared keys come last: they are read-only here, and DELETE
	// answers config_managed for them.
	for _, route := range s.routes {
		for _, k := range route.cfg.Keys {
			out = append(out, tokenView{
				ID:       configTokenID(route.cfg.Name, k),
				Platform: route.cfg.Name,
				Hint:     keyHint([]string{k}),
				Source:   "config",
			})
		}
	}
	if s.auto != nil {
		for _, k := range s.auto.plainKeys() {
			out = append(out, tokenView{
				ID:       configTokenID("auto", k),
				Platform: "auto",
				Hint:     keyHint([]string{k}),
				Source:   "config",
			})
		}
	}
	if s.cfg.Auth.Token != "" {
		out = append(out, tokenView{
			ID:       configTokenID("", s.cfg.Auth.Token),
			Platform: "",
			Hint:     keyHint([]string{s.cfg.Auth.Token}),
			Source:   "config",
		})
	}
	writeJSON(w, http.StatusOK, tokensResponse{Tokens: out})
}

// minTokenKeyLen is the shortest hand-typed key we accept. Generated keys are
// always 35 chars (newLocalToken), so this only guards the paste-your-own path.
const minTokenKeyLen = 8

func (c *console) createToken(w http.ResponseWriter, r *http.Request) {
	s := c.srv
	if s.tokens == nil {
		writeError(w, http.StatusServiceUnavailable, "store_unavailable", "本机令牌存储不可用")
		return
	}
	var req tokenCreateRequest
	if err := json.NewDecoder(io.LimitReader(r.Body, 64<<10)).Decode(&req); err != nil {
		writeError(w, http.StatusBadRequest, "invalid_request", "请求体不是合法 JSON: "+err.Error())
		return
	}
	platform := strings.TrimSpace(req.Platform)
	if platform == "auto" {
		if s.auto == nil {
			writeError(w, http.StatusBadRequest, "invalid_request",
				"auto 路由未启用（需在 config.yaml 中设置 auto.enabled: true）")
			return
		}
	} else if platform != "" {
		if _, ok := s.byName[platform]; !ok {
			writeError(w, http.StatusBadRequest, "invalid_request",
				"没有名为 "+platform+" 的平台；全局令牌请把 platform 留空")
			return
		}
	}
	key, kerr := pasteKey(req.Key)
	if kerr != nil {
		writeError(w, http.StatusBadRequest, "invalid_request", "key 无效："+kerr.Error())
		return
	}
	generated := false
	if key == "" {
		k, err := newLocalToken()
		if err != nil {
			writeError(w, http.StatusInternalServerError, "internal_error", "生成随机 key 失败: "+err.Error())
			return
		}
		key = k
		generated = true
	} else if len(key) < minTokenKeyLen {
		writeError(w, http.StatusBadRequest, "invalid_request",
			fmt.Sprintf("key 太短，至少 %d 个字符", minTokenKeyLen))
		return
	}
	if err := validateTokenLimits(req.Limits); err != nil {
		writeError(w, http.StatusBadRequest, "invalid_request", err.Error())
		return
	}
	if req.ExpiresInDays < 0 || req.ExpiresInDays > 3650 {
		writeError(w, http.StatusBadRequest, "invalid_request", "expires_in_days 必须在 0~3650 之间")
		return
	}
	// The same key for the same platform is one token, not two rows in the UI.
	if existing, ok := s.tokens.findByKey(platform, key); ok {
		writeJSON(w, http.StatusOK, tokenCreatedResponse{
			OK: true, ID: existing.ID, Platform: existing.Platform,
			Hint: keyHint([]string{existing.Key}), Key: key,
			Created: formatTokenTime(existing.Created),
		})
		return
	}
	id, err := newTokenID()
	if err != nil {
		writeError(w, http.StatusInternalServerError, "internal_error", "生成令牌 id 失败: "+err.Error())
		return
	}
	now := time.Now().UTC()
	entry := tokenEntry{
		ID: id, Platform: platform, Key: key,
		Label: strings.TrimSpace(req.Label), Created: now,
		Limits: req.Limits,
	}
	if req.ExpiresInDays > 0 {
		entry.ExpiresAt = now.AddDate(0, 0, req.ExpiresInDays)
	}
	if err := s.tokens.add(entry); err != nil {
		writeError(w, http.StatusInternalServerError, "store_error", "保存令牌失败: "+err.Error())
		return
	}
	// The log records the id and platform, never the key.
	s.log.Info("local token created", "id", entry.ID, "platform", platform, "generated", generated)
	writeJSON(w, http.StatusOK, tokenCreatedResponse{
		OK: true, ID: entry.ID, Platform: platform,
		Hint: keyHint([]string{key}), Key: key,
		Created: formatTokenTime(now),
	})
}

func (c *console) deleteToken(w http.ResponseWriter, r *http.Request) {
	s := c.srv
	id := strings.TrimSpace(r.URL.Query().Get("id"))
	if id == "" {
		writeError(w, http.StatusBadRequest, "invalid_request", "缺少 id 参数")
		return
	}
	if s.isConfigTokenID(id) {
		writeError(w, http.StatusBadRequest, "config_managed", "该令牌来自 config.yaml，请在配置文件中删除")
		return
	}
	if s.tokens == nil {
		writeError(w, http.StatusServiceUnavailable, "store_unavailable", "本机令牌存储不可用")
		return
	}
	if err := s.tokens.remove(id); err != nil {
		if errors.Is(err, errTokenNotFound) {
			writeError(w, http.StatusNotFound, "not_found", "没有 id 为 "+id+" 的令牌")
			return
		}
		writeError(w, http.StatusInternalServerError, "store_error", "删除令牌失败: "+err.Error())
		return
	}
	s.log.Info("local token removed", "id", id)
	writeJSON(w, http.StatusOK, tokenDeletedResponse{OK: true, ID: id})
}

// validateTokenLimits rejects negative budgets; every field is optional.
func validateTokenLimits(l *tokenLimits) error {
	if l == nil {
		return nil
	}
	if l.RPM < 0 || l.TPM < 0 || l.DailyRequests < 0 || l.DailyTokens < 0 {
		return errors.New("limits 里的数值不能为负；0 表示不限制")
	}
	return nil
}

// patchToken edits one stored token: label, disabled, expiry and limits. The
// key itself is never editable (changing it would silently break a client's
// config; issue a new token instead).
func (c *console) patchToken(w http.ResponseWriter, r *http.Request) {
	s := c.srv
	id := strings.TrimSpace(r.URL.Query().Get("id"))
	if id == "" {
		writeError(w, http.StatusBadRequest, "invalid_request", "缺少 id 参数")
		return
	}
	if s.isConfigTokenID(id) {
		writeError(w, http.StatusBadRequest, "config_managed", "该令牌来自 config.yaml，请在配置文件中修改")
		return
	}
	if s.tokens == nil {
		writeError(w, http.StatusServiceUnavailable, "store_unavailable", "本机令牌存储不可用")
		return
	}
	var req tokenPatchRequest
	if err := json.NewDecoder(io.LimitReader(r.Body, 64<<10)).Decode(&req); err != nil {
		writeError(w, http.StatusBadRequest, "invalid_request", "请求体不是合法 JSON: "+err.Error())
		return
	}
	if err := validateTokenLimits(req.Limits); err != nil {
		writeError(w, http.StatusBadRequest, "invalid_request", err.Error())
		return
	}
	if req.ExpiresInDays != nil && (*req.ExpiresInDays < 0 || *req.ExpiresInDays > 3650) {
		writeError(w, http.StatusBadRequest, "invalid_request", "expires_in_days 必须在 0~3650 之间")
		return
	}
	updated, err := s.tokens.update(id, func(e *tokenEntry) {
		if req.Label != nil {
			e.Label = strings.TrimSpace(*req.Label)
		}
		if req.Disabled != nil {
			e.Disabled = *req.Disabled
		}
		if req.ClearExpiry {
			e.ExpiresAt = time.Time{}
		} else if req.ExpiresInDays != nil && *req.ExpiresInDays > 0 {
			e.ExpiresAt = time.Now().UTC().AddDate(0, 0, *req.ExpiresInDays)
		}
		if req.Limits != nil {
			if *req.Limits == (tokenLimits{}) {
				e.Limits = nil
			} else {
				l := *req.Limits
				e.Limits = &l
			}
		}
	})
	if err != nil {
		if errors.Is(err, errTokenNotFound) {
			writeError(w, http.StatusNotFound, "not_found", "没有 id 为 "+id+" 的令牌")
			return
		}
		writeError(w, http.StatusInternalServerError, "store_error", "更新令牌失败: "+err.Error())
		return
	}
	s.log.Info("local token updated", "id", id, "disabled", updated.Disabled)
	writeJSON(w, http.StatusOK, tokenView{
		ID: updated.ID, Platform: updated.Platform, Hint: keyHint([]string{updated.Key}),
		Source: "store", Label: updated.Label, Created: formatTokenTime(updated.Created),
		LastUsed: formatTokenTime(updated.LastUsed), ExpiresAt: formatTokenTime(updated.ExpiresAt),
		Disabled: updated.Disabled, Limits: updated.Limits,
	})
}

// revokeAllTokens removes every console-issued token. Config keys are untouched
// (they live in config.yaml and would just come back on restart).
func (c *console) revokeAllTokens(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeError(w, http.StatusMethodNotAllowed, "method_not_allowed", "POST required")
		return
	}
	s := c.srv
	if s.tokens == nil {
		writeError(w, http.StatusServiceUnavailable, "store_unavailable", "本机令牌存储不可用")
		return
	}
	// Every row is disabled, not deleted: the console keeps its history and a
	// mistakenly revoked key can be re-enabled from the same table.
	removed := 0
	for _, e := range s.tokens.list() {
		if e.Disabled {
			continue
		}
		if _, err := s.tokens.update(e.ID, func(t *tokenEntry) { t.Disabled = true }); err == nil {
			removed++
		}
	}
	s.log.Warn("all local tokens revoked", "count", removed)
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "removed": removed})
}
