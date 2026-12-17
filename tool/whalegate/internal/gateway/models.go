package gateway

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"
)

// modelDiscovery is the cached result of asking a platform's upstream for its
// model list. It lets the console show what the provider actually offers next
// to what config.yaml declares, without hitting the network on every render.
type modelDiscovery struct {
	Models    []string `json:"models"`
	FetchedAt string   `json:"fetched_at,omitempty"`
	Error     string   `json:"error,omitempty"`
	// Stale marks a snapshot loaded from the last-known catalog on disk, or one
	// being revalidated in the background. Console state and /v1/models can show
	// it, but auto routing still treats it as a usable catalog so an upstream
	// model endpoint being down never makes the gateway unusable.
	Stale bool `json:"stale,omitempty"`
}

func (d *modelDiscovery) fresh(at time.Time, ttl time.Duration) bool {
	if d == nil || len(d.Models) == 0 || d.FetchedAt == "" || d.Stale {
		return false
	}
	t, err := time.Parse(time.RFC3339, d.FetchedAt)
	if err != nil {
		return false
	}
	return at.Sub(t) < ttl
}

// modelCache holds one discovery snapshot per platform. The in-memory copy is
// authoritative for requests; load/save mirror it into <session_dir>/models.json
// so a restart can serve the last known catalog while discovery retries.
type modelCache struct {
	mu      sync.Mutex
	byID    map[string]*modelDiscovery
	refresh map[string]bool
}

const (
	modelCacheTTL      = 30 * time.Minute
	modelStartupRetry  = 3
	modelRetryInterval = 20 * time.Second
)

func newModelCache() *modelCache {
	return &modelCache{
		byID:    map[string]*modelDiscovery{},
		refresh: map[string]bool{},
	}
}

// get returns a copy of the cached snapshot, or nil when none exists.
func (c *modelCache) get(platform string) *modelDiscovery {
	if c == nil {
		return nil
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	d := c.byID[platform]
	if d == nil {
		return nil
	}
	cp := *d
	cp.Models = append([]string(nil), d.Models...)
	return &cp
}

func (c *modelCache) set(platform string, models []string, err error) {
	if c == nil {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	prev := c.byID[platform]
	if err != nil {
		nd := &modelDiscovery{Error: err.Error()}
		if prev != nil {
			nd.Models = prev.Models
			nd.FetchedAt = prev.FetchedAt
			nd.Stale = prev.Stale
		}
		c.byID[platform] = nd
		return
	}
	c.byID[platform] = &modelDiscovery{
		Models:    append([]string(nil), models...),
		FetchedAt: formatTokenTime(time.Now()),
	}
}

// beginRefresh claims the single in-flight background refresh for a platform.
func (c *modelCache) beginRefresh(platform string) bool {
	if c == nil {
		return false
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.refresh[platform] {
		return false
	}
	c.refresh[platform] = true
	return true
}

func (c *modelCache) endRefresh(platform string) {
	if c == nil {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	delete(c.refresh, platform)
}

// normalizeModelIDs trims, dedupes and sorts upstream model ids.
func normalizeModelIDs(ids []string) []string {
	seen := map[string]bool{}
	out := make([]string, 0, len(ids))
	for _, id := range ids {
		id = strings.TrimSpace(id)
		if id == "" || seen[id] {
			continue
		}
		seen[id] = true
		out = append(out, id)
	}
	sort.Strings(out)
	if out == nil {
		out = []string{}
	}
	return out
}

// catalogPath is <session_dir>/models.json: a last-known-good catalog, never a
// credential store. Model ids are not secrets, and saving them lets /v1/models
// and auto answer before (or without) a working upstream model endpoint.
func (s *Server) catalogPath() (string, error) {
	dir, err := s.sessionDir()
	if err != nil {
		return "", err
	}
	return filepath.Join(dir, "models.json"), nil
}

// loadModelCatalog restores the last-known catalogs. Loaded snapshots are marked
// stale: they may be served, but discovery still runs on startup.
func (s *Server) loadModelCatalog() {
	path, err := s.catalogPath()
	if err != nil {
		return
	}
	data, err := os.ReadFile(path)
	if err != nil {
		return
	}
	var saved map[string]*modelDiscovery
	if err := json.Unmarshal(data, &saved); err != nil {
		s.log.Warn("models: ignoring unreadable catalog", "err", err)
		return
	}
	for name, d := range saved {
		if d == nil || len(d.Models) == 0 {
			continue
		}
		cp := *d
		cp.Models = normalizeModelIDs(d.Models)
		cp.Stale = true
		s.models.byID[name] = &cp
	}
	s.log.Info("models: restored last-known catalog", "platforms", len(saved))
}

// saveModelCatalog atomically persists every successful snapshot, 0600 like the
// other local state files. A failure is logged, never fatal.
func (s *Server) saveModelCatalog() {
	if s.models == nil {
		return
	}
	path, err := s.catalogPath()
	if err != nil {
		return
	}
	s.models.mu.Lock()
	out := make(map[string]*modelDiscovery, len(s.models.byID))
	for name, d := range s.models.byID {
		if d == nil || len(d.Models) == 0 || d.FetchedAt == "" {
			continue
		}
		cp := *d
		cp.Models = append([]string(nil), d.Models...)
		cp.Error = ""
		cp.Stale = false
		out[name] = &cp
	}
	s.models.mu.Unlock()
	data, err := json.MarshalIndent(out, "", "  ")
	if err != nil {
		return
	}
	tmp := path + ".tmp"
	if err := os.WriteFile(tmp, data, 0o600); err != nil {
		s.log.Warn("models: catalog write failed", "err", err)
		return
	}
	if err := os.Rename(tmp, path); err != nil {
		_ = os.Remove(tmp)
		s.log.Warn("models: catalog replace failed", "err", err)
	}
}

// discoverModelsAtStartup fills the cache for platforms that do not declare a
// static model list, so the console and /auto show the account's real catalog
// without waiting for a manual refresh. It is best effort and deliberately does
// not touch route health: a catalog endpoint failing says nothing about whether
// chat itself works, and a startup probe must not cool a platform. A short
// retry loop covers an upstream that is still starting at launch; a stale
// on-disk catalog remains available throughout.
func (s *Server) discoverModelsAtStartup() {
	for _, route := range s.routes {
		if len(route.cfg.Models) > 0 {
			continue
		}
		if disabled, _ := s.routeState(route); disabled {
			continue
		}
		go func(r *platformRoute) {
			for attempt := 0; attempt < modelStartupRetry; attempt++ {
				ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
				accts := r.pool.Acquire()
				var ids []string
				var err error
				if len(accts) > 0 {
					ids, err = r.adapter.Models(ctx, s.credentialFor(r, accts[0]))
				} else {
					err = errors.New("no account is configured for this platform")
				}
				cancel()
				if err == nil && len(ids) > 0 {
					ids = normalizeModelIDs(ids)
					s.models.set(r.cfg.Name, ids, nil)
					s.saveModelCatalog()
					s.log.Info("models: discovered upstream catalog", "platform", r.cfg.Name, "count", len(ids))
					return
				}
				if err != nil {
					s.log.Debug("models: initial discovery failed", "platform", r.cfg.Name, "err", err)
				}
				if attempt+1 < modelStartupRetry {
					time.Sleep(modelRetryInterval)
				}
			}
		}(route)
	}
}

// modelsForRoute returns the catalog a /v1/models caller should see, applying a
// 30-minute TTL with stale-while-revalidate: a fresh snapshot is returned as is,
// an older one is returned while a single background refresh upgrades it. A
// static configured list is always authoritative.
func (s *Server) modelsForRoute(route *platformRoute) []string {
	if len(route.cfg.Models) > 0 {
		return route.cfg.Models
	}
	d := s.models.get(route.cfg.Name)
	if d == nil {
		return []string{}
	}
	if d.fresh(time.Now(), modelCacheTTL) {
		return d.Models
	}
	if len(d.Models) > 0 && s.models.beginRefresh(route.cfg.Name) {
		name := route.cfg.Name
		go func() {
			defer s.models.endRefresh(name)
			ctx, cancel := context.WithTimeout(context.Background(), 25*time.Second)
			defer cancel()
			if _, err := s.refreshRouteModels(ctx, route); err != nil {
				s.log.Debug("models: background refresh failed", "platform", name, "err", err)
				return
			}
			s.saveModelCatalog()
		}()
	}
	return d.Models
}

// refreshRouteModels asks the upstream for its model list, failing over across
// the platform's accounts like a normal request, and updates the cache.
func (s *Server) refreshRouteModels(ctx context.Context, route *platformRoute) ([]string, error) {
	release, lerr := route.acquireRequest(ctx)
	if lerr != nil {
		s.models.set(route.cfg.Name, nil, lerr)
		return nil, lerr
	}
	defer release()

	accts := route.pool.Acquire()
	if len(accts) == 0 {
		err := errors.New("no account is configured for this platform")
		s.models.set(route.cfg.Name, nil, err)
		return nil, err
	}
	var lastErr error
	for _, acct := range accts {
		ids, err := route.adapter.Models(ctx, s.credentialFor(route, acct))
		if err == nil {
			route.pool.Warm(acct.Label)
			route.recordSuccess()
			ids = normalizeModelIDs(ids)
			s.models.set(route.cfg.Name, ids, nil)
			return ids, nil
		}
		lastErr = err
		if ctx.Err() != nil {
			break
		}
		if retryable(err) {
			route.pool.Cool(acct.Label, cooldownFor(err))
			continue
		}
		break
	}
	if lastErr == nil {
		lastErr = errors.New("models: upstream list failed")
	}
	route.recordFailure(lastErr)
	s.models.set(route.cfg.Name, nil, lastErr)
	return nil, lastErr
}

// handleModelsRefresh serves POST /api/models/refresh?platform=<name>.
func (c *console) handleModelsRefresh(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeError(w, http.StatusMethodNotAllowed, "method_not_allowed", "POST required")
		return
	}
	name := strings.TrimSpace(r.URL.Query().Get("platform"))
	if name == "" {
		writeError(w, http.StatusBadRequest, "invalid_request", "缺少 platform 参数")
		return
	}
	route := c.srv.byName[name]
	if route == nil {
		writeError(w, http.StatusNotFound, "unknown_platform", "no platform named "+name)
		return
	}
	if disabled, reason := c.srv.routeState(route); disabled {
		writeJSON(w, http.StatusOK, map[string]any{
			"ok": false, "platform": name, "error": reason, "models": []string{},
		})
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), 25*time.Second)
	defer cancel()
	started := time.Now()
	models, err := c.srv.refreshRouteModels(ctx, route)
	elapsed := time.Since(started).Milliseconds()
	if err != nil {
		writeJSON(w, http.StatusOK, map[string]any{
			"ok": false, "platform": name, "error": err.Error(), "models": []string{},
			"elapsed_ms": elapsed,
		})
		return
	}
	c.srv.saveModelCatalog()
	writeJSON(w, http.StatusOK, map[string]any{
		"ok": true, "platform": name, "models": models,
		"fetched_at": formatTokenTime(time.Now()),
		"count":      len(models), "elapsed_ms": elapsed,
	})
}
