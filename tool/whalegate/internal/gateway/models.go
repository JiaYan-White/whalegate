package gateway

import (
	"context"
	"errors"
	"net/http"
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
}

// modelCache holds one discovery snapshot per platform. It is intentionally
// in memory only: refreshing is an explicit, cheap action and a stale cache
// must never outlive the process and mislead the next launch.
type modelCache struct {
	mu   sync.Mutex
	byID map[string]*modelDiscovery
}

func newModelCache() *modelCache {
	return &modelCache{byID: map[string]*modelDiscovery{}}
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
		}
		c.byID[platform] = nd
		return
	}
	c.byID[platform] = &modelDiscovery{
		Models:    append([]string(nil), models...),
		FetchedAt: formatTokenTime(time.Now()),
	}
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

// discoverModelsAtStartup fills the cache for platforms that do not declare a
// static model list, so the console and /auto show the account's real catalog
// without waiting for a manual refresh. It is best effort and deliberately does
// not touch route health: a catalog endpoint failing says nothing about whether
// chat itself works, and a startup probe must not cool a platform.
func (s *Server) discoverModelsAtStartup() {
	for _, route := range s.routes {
		if len(route.cfg.Models) > 0 {
			continue
		}
		if disabled, _ := s.routeState(route); disabled {
			continue
		}
		go func(r *platformRoute) {
			ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
			defer cancel()
			accts := r.pool.Acquire()
			if len(accts) == 0 {
				return
			}
			ids, err := r.adapter.Models(ctx, s.credentialFor(r, accts[0]))
			if err != nil {
				s.log.Debug("models: initial discovery failed", "platform", r.cfg.Name, "err", err)
				return
			}
			if len(ids) == 0 {
				return
			}
			s.models.set(r.cfg.Name, normalizeModelIDs(ids), nil)
			s.log.Info("models: discovered upstream catalog", "platform", r.cfg.Name, "count", len(ids))
		}(route)
	}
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
	writeJSON(w, http.StatusOK, map[string]any{
		"ok": true, "platform": name, "models": models,
		"fetched_at": formatTokenTime(time.Now()),
		"count":      len(models), "elapsed_ms": elapsed,
	})
}
