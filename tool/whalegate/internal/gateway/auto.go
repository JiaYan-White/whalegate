package gateway

import (
	"crypto/subtle"
	"fmt"
	"net/http"
	"strings"
	"sync/atomic"
	"time"

	"whalegate/internal/config"
	"whalegate/internal/ir"
	"whalegate/internal/upstream/web"
)

// autoRoute is the aggregated /auto/v1 end point.
//
// A request names a model; the route picks the platforms that advertise it,
// prefers healthy ones, and fails over between them before the first byte of a
// stream has been sent. It never shares keys with the per-platform routes.
type autoRoute struct {
	cfg    config.AutoConfig
	keys   [][]byte
	routes []*platformRoute
	rr     atomic.Uint64
}

// routeSelectError is a client-facing failure to choose a route (unknown model,
// no candidate available). It is produced before any upstream is contacted.
type routeSelectError struct {
	status  int
	code    string
	message string
}

func (e *routeSelectError) Error() string { return e.message }

// buildAuto constructs the auto route from the already-built platform routes.
// It returns nil when auto routing is disabled.
func (s *Server) buildAuto() *autoRoute {
	cfg := s.cfg.Auto
	if !cfg.Enabled {
		return nil
	}
	a := &autoRoute{cfg: cfg}
	keys := append([]string{}, cfg.Keys...)
	if cfg.Key != "" {
		keys = append(keys, cfg.Key)
	}
	if len(keys) == 0 && s.cfg.Auth.Token != "" {
		keys = append(keys, s.cfg.Auth.Token)
	}
	for _, k := range keys {
		if k != "" {
			a.keys = append(a.keys, []byte(k))
		}
	}
	if len(cfg.Platforms) > 0 {
		for _, name := range cfg.Platforms {
			if r, ok := s.byName[name]; ok {
				a.routes = append(a.routes, r)
			}
		}
	} else {
		a.routes = append(a.routes, s.routes...)
	}
	return a
}

// autoTarget is the dispatch target for /auto/v1. A nil route list (no
// auto section) still marks the request as auto, so targetRoutes answers it
// with a clear "auto is not enabled" instead of an empty candidate list.
func (s *Server) autoTarget() *routeTarget {
	tgt := &routeTarget{auto: true, label: "auto"}
	if s.auto != nil {
		tgt.routes = s.auto.routes
	}
	return tgt
}

// plainKeys returns the auto route's configured local keys for the console.
// They are local access tokens, not upstream credentials, so like platform
// client keys they may be shown to the local page.
func (a *autoRoute) plainKeys() []string {
	out := make([]string, 0, len(a.keys))
	for _, k := range a.keys {
		out = append(out, string(k))
	}
	return out
}

// routeSupportsModel reports whether a platform advertises model. An empty
// configured list falls back to the discovered upstream catalog once it is
// known; before the first discovery it stays permissive and forwards the name
// untouched, so auto is not unusable for a few seconds after startup.
func (s *Server) routeSupportsModel(r *platformRoute, model string) bool {
	p := r.cfg
	if len(p.Models) == 0 {
		if d := s.models.get(p.Name); d != nil && len(d.Models) > 0 {
			for _, m := range d.Models {
				if m == model {
					return true
				}
			}
			return false
		}
		return true
	}
	for _, m := range p.Models {
		if m == model {
			return true
		}
	}
	return false
}

// autoRouteEligible reports whether a platform can be used by auto right now
// for static reasons (disabled, unimplemented recipe, missing web login).
// Runtime cooldowns are handled separately so a cooling platform can still be
// tried as a last resort.
func (s *Server) autoRouteEligible(r *platformRoute) bool {
	if disabled, _ := s.routeState(r); disabled {
		return false
	}
	p := r.cfg
	if p.IsWebSession() {
		if rec, ok := web.Known(p.Type); ok && rec.Unimplemented != "" {
			return false
		}
		if s.vault == nil {
			return false
		}
		st := s.vault.Status(sessionKeyFor(p))
		if !st.Present || !st.Readable || st.CookieCount == 0 {
			return false
		}
		if st.Expired >= st.CookieCount {
			return false
		}
	}
	return true
}

// orderAutoCandidates puts healthy platforms first, preserving configured order
// inside each group. With strategy round_robin the healthy group is rotated so
// repeated calls spread across platforms.
func (s *Server) orderAutoCandidates(cands []*platformRoute) []*platformRoute {
	if len(cands) <= 1 {
		return cands
	}
	now := time.Now()
	healthy := make([]*platformRoute, 0, len(cands))
	cooling := make([]*platformRoute, 0)
	for _, r := range cands {
		if r.healthyNow(now) {
			healthy = append(healthy, r)
		} else {
			cooling = append(cooling, r)
		}
	}
	strategy := ""
	if s.auto != nil {
		strategy = s.auto.cfg.Strategy
	}
	// Latency/error-aware ordering: the default once there is something to
	// measure, and opt-out via auto.weighted: false with strategy failover.
	if s.weighted() && len(cands) > 1 {
		healthy = orderByQuality(now, healthy)
		cooling = orderByQuality(now, cooling)
	}
	if strategy == "round_robin" {
		if len(healthy) > 1 {
			n := int(s.auto.rr.Add(1)-1) % len(healthy)
			healthy = append(healthy[n:], healthy[:n]...)
		} else if len(healthy) == 0 && len(cooling) > 1 {
			n := int(s.auto.rr.Add(1)-1) % len(cooling)
			cooling = append(cooling[n:], cooling[:n]...)
		}
	}
	return append(healthy, cooling...)
}

// weighted reports whether auto sorts by measured quality. Unset follows the
// strategy: failover gets quality ordering, round_robin keeps pure rotation.
func (s *Server) weighted() bool {
	if s.auto == nil {
		return false
	}
	if s.auto.cfg.Weighted != nil {
		return *s.auto.cfg.Weighted
	}
	return s.auto.cfg.Strategy != "round_robin"
}

// autoOrderedEligible returns every eligible candidate in preference order.
func (s *Server) autoOrderedEligible() []*platformRoute {
	if s.auto == nil {
		return nil
	}
	eligible := make([]*platformRoute, 0, len(s.auto.routes))
	for _, r := range s.auto.routes {
		if s.autoRouteEligible(r) {
			eligible = append(eligible, r)
		}
	}
	return s.orderAutoCandidates(eligible)
}

// autoAvailableModels is the deduplicated union of configured models across all
// auto candidates (configured order first), used in the /v1/models response and
// in model_not_found hints.
func (s *Server) autoAvailableModels() []string {
	if s.auto == nil {
		return nil
	}
	seen := map[string]bool{}
	var out []string
	add := func(m string) {
		if m != "" && !seen[m] {
			seen[m] = true
			out = append(out, m)
		}
	}
	for _, r := range s.auto.routes {
		if !s.autoRouteEligible(r) {
			continue
		}
		if len(r.cfg.Models) > 0 {
			for _, m := range r.cfg.Models {
				add(m)
			}
			continue
		}
		if d := s.models.get(r.cfg.Name); d != nil {
			for _, m := range d.Models {
				add(m)
			}
		}
	}
	return out
}

// autoPick chooses the ordered candidate list for req and resolves the virtual
// model name "auto" (or an empty model) to the first model of the first usable
// platform, rewriting req.Model in place.
func (s *Server) autoPick(req *ir.Request) ([]*platformRoute, error) {
	if s.auto == nil {
		return nil, &routeSelectError{http.StatusNotFound, "auto_disabled",
			"auto route is not enabled; set auto.enabled: true and auto.keys in config.yaml"}
	}
	// Aliases first: a client name may map to the upstream's, and a
	// "platform/model" target pins the candidates to that platform.
	_, pin := s.resolveAutoModel(req)
	model := strings.TrimSpace(req.Model)
	if model == "" || strings.EqualFold(model, "auto") {
		for _, r := range s.autoOrderedEligible() {
			if len(r.cfg.Models) > 0 {
				req.Model = r.cfg.Models[0]
				model = req.Model
				break
			}
			if d := s.models.get(r.cfg.Name); d != nil && len(d.Models) > 0 {
				req.Model = d.Models[0]
				model = req.Model
				break
			}
		}
		if model == "" || strings.EqualFold(model, "auto") {
			return nil, &routeSelectError{http.StatusBadRequest, "model_not_found",
				"模型名不能是 auto：没有候选平台配置了 models，请直接指定具体模型"}
		}
	}

	need := requestedCaps(req)
	var supporting []*platformRoute
	for _, r := range s.auto.routes {
		if pin != nil && r != pin {
			continue
		}
		if s.routeSupportsModel(r, model) && r.supportsModelCaps(model, need) {
			supporting = append(supporting, r)
		}
	}
	if len(supporting) == 0 && pin == nil {
		// Nothing can honour the declared capabilities; retry without the
		// filter rather than refusing a request the upstream may still serve
		// (capability metadata is advisory).
		for _, r := range s.auto.routes {
			if s.routeSupportsModel(r, model) {
				supporting = append(supporting, r)
			}
		}
	}
	if len(supporting) == 0 {
		avail := s.autoAvailableModels()
		msg := fmt.Sprintf("没有平台提供模型 %q", model)
		if len(avail) > 0 {
			if len(avail) > 20 {
				avail = avail[:20]
			}
			msg += "；可用模型：" + strings.Join(avail, ", ")
		} else {
			msg += "；请在 config.yaml 的平台 models 中配置模型"
		}
		return nil, &routeSelectError{http.StatusBadRequest, "model_not_found", msg}
	}
	eligible := make([]*platformRoute, 0, len(supporting))
	for _, r := range supporting {
		if s.autoRouteEligible(r) {
			eligible = append(eligible, r)
		}
	}
	if len(eligible) == 0 {
		return nil, &routeSelectError{http.StatusServiceUnavailable, "no_available_platform",
			fmt.Sprintf("模型 %q 所在的平台当前都不可用（未配置、未登录或已停用）", model)}
	}
	return s.orderAutoCandidates(eligible), nil
}

// handleAutoRoot routes /auto/v1/... on the shared listener.
func (s *Server) handleAutoRoot(w http.ResponseWriter, r *http.Request) {
	if s.auto == nil {
		writeError(w, http.StatusNotFound, "auto_disabled",
			"auto route is not enabled; set auto.enabled: true and auto.keys in config.yaml")
		return
	}
	p := strings.TrimPrefix(r.URL.Path, "/auto")
	if !strings.HasPrefix(p, "/v1/") {
		writeError(w, http.StatusNotFound, "unknown_path", "expected /auto/v1/...")
		return
	}
	s.dispatchAuto(w, r, p)
}

// authenticateAuto accepts the auto route's own config keys plus console-issued
// tokens scoped to "auto" or global. Platform keys deliberately do not work.
func (s *Server) authenticateAuto(r *http.Request) bool {
	if s.auto == nil {
		return false
	}
	token := bearerToken(r)
	if token == "" {
		return false
	}
	b := []byte(token)
	for _, k := range s.auto.keys {
		if subtle.ConstantTimeCompare(b, k) == 1 {
			return true
		}
	}
	if s.tokens != nil {
		if id, ok := s.tokens.match("auto", b); ok {
			s.tokens.touch(id)
			return true
		}
	}
	return false
}

// dispatchAuto handles a /auto/v1 request. path begins with "/v1/".
func (s *Server) dispatchAuto(w http.ResponseWriter, r *http.Request, path string) {
	start := time.Now()
	rr := &reqRec{rec: RequestRecord{
		Method:    r.Method,
		Path:      r.URL.Path,
		Platform:  "auto",
		ClientKey: clientKeyHint(r),
	}}
	r = r.WithContext(withReqRec(r.Context(), rr))
	sw := &statusWriter{ResponseWriter: w, status: http.StatusOK, rec: rr, dialect: dialectForPath(path)}
	w = sw
	defer s.finishDispatch(rr, sw, start)

	if !s.authenticateAuto(r) {
		if s.throttleAuthFailure(w, r) {
			return
		}
		w.Header().Set("WWW-Authenticate", "Bearer")
		writeError(w, http.StatusUnauthorized, "invalid_api_key", "missing or invalid API key for the auto route")
		return
	}
	if s.tokens != nil {
		if id := s.tokens.idFor("auto", bearerToken(r)); id != "" {
			r = r.WithContext(withTokenID(r.Context(), id))
		}
	}
	tgt := s.autoTarget()
	switch {
	case path == "/v1/models" && r.Method == http.MethodGet:
		s.handleAutoModels(w, r)
	case path == "/v1/responses" && r.Method == http.MethodPost:
		s.serveResponses(w, r, tgt)
	case strings.HasPrefix(path, "/v1/responses/") && r.Method == http.MethodGet:
		s.handleResponseGet(w, r, strings.TrimPrefix(path, "/v1/responses/"))
	case strings.HasPrefix(path, "/v1/responses/") && r.Method == http.MethodPost:
		s.handleResponseAction(w, r, strings.TrimPrefix(path, "/v1/responses/"))
	case path == "/v1/messages" && r.Method == http.MethodPost:
		s.serveMessages(w, r, tgt)
	case path == "/v1/messages/count_tokens" && r.Method == http.MethodPost:
		s.handleCountTokens(w, r, tgt)
	case path == "/v1/chat/completions" && r.Method == http.MethodPost:
		s.serveChatCompletions(w, r, tgt)
	case strings.HasPrefix(path, "/v1/models/") && r.Method == http.MethodGet:
		s.handleAutoModelGet(w, r, strings.TrimPrefix(path, "/v1/models/"))
	default:
		writeError(w, http.StatusNotFound, "unknown_path", "not found")
	}
}

// handleAutoModelGet is the auto route's GET /v1/models/{id}: look up a model
// across the aggregated catalog and name the platforms that can serve it.
func (s *Server) handleAutoModelGet(w http.ResponseWriter, r *http.Request, id string) {
	id = strings.TrimSpace(strings.TrimSuffix(id, "/"))
	if id == "" || strings.Contains(id, "/") {
		writeError(w, http.StatusNotFound, "unknown_path", "not found")
		return
	}
	var on []string
	for _, route := range s.auto.routes {
		if s.autoRouteEligible(route) && s.routeSupportsModel(route, id) {
			on = append(on, route.cfg.Name)
		}
	}
	if len(on) == 0 {
		writeError(w, http.StatusNotFound, "model_not_found", "no model named "+id)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"id": id, "object": "model", "type": "model",
		"created": time.Now().Unix(), "owned_by": "auto", "platforms": on,
	})
}

// handleAutoModels lists the union of models the auto candidates advertise.
func (s *Server) handleAutoModels(w http.ResponseWriter, r *http.Request) {
	models := s.autoAvailableModels()
	now := time.Now().Unix()
	type item struct {
		ID        string   `json:"id"`
		Object    string   `json:"object"`
		Type      string   `json:"type"`
		Created   int64    `json:"created"`
		OwnedBy   string   `json:"owned_by"`
		Platforms []string `json:"platforms,omitempty"`
	}
	out := make([]item, 0, len(models))
	for _, m := range models {
		var on []string
		for _, r := range s.auto.routes {
			if s.autoRouteEligible(r) && s.routeSupportsModel(r, m) {
				on = append(on, r.cfg.Name)
			}
		}
		out = append(out, item{
			ID: m, Object: "model", Type: "model", Created: now,
			OwnedBy: "auto", Platforms: on,
		})
	}
	writeJSON(w, http.StatusOK, map[string]any{"object": "list", "data": out})
}
