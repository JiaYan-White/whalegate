package gateway

import (
	"fmt"
	"net/http"
	"sort"
	"strings"

	"whalegate/internal/config"
	"whalegate/internal/ir"
)

// P1-16: model aliases and per-platform model maps.
//
// A client often names a model differently from the upstream. Codex's default
// is "gpt-5-codex", Claude Code asks for "claude-sonnet-4-5", and a free
// provider may call the same thing "deepseek-v4". Rather than editing every
// client, config.yaml maps the client's name to the upstream's:
//
//	auto.model_map:                 # global: applied on /auto/v1 and on every
//	  claude-sonnet-4-5: glm-4.6    # /p/<platform> route without its own alias
//	  gpt-5-codex: deepseek-v4
//
//	platforms:
//	  - name: kilo
//	    model_map:                  # platform-level: wins over auto.model_map
//	      gpt-5-codex: deepseek-v4
//
// An alias target is a model id, or "platform/model" to also redirect the
// request to another platform (only honoured on /auto/v1, where choosing a
// platform is that route's job).

// modelMap is a compiled, immutable alias table. Model ids are case-sensitive,
// so both sides are kept verbatim apart from surrounding whitespace.
type modelMap map[string]string

// compileModelMap validates a raw map from config.
func compileModelMap(raw map[string]string, where string) (modelMap, error) {
	if len(raw) == 0 {
		return nil, nil
	}
	out := make(modelMap, len(raw))
	for from, to := range raw {
		f := strings.TrimSpace(from)
		t := strings.TrimSpace(to)
		if f == "" || t == "" {
			return nil, fmt.Errorf("config: %s has an empty model alias", where)
		}
		if strings.Count(t, "/") > 1 || strings.HasSuffix(t, "/") {
			return nil, fmt.Errorf("config: %s alias %q -> %q names no model", where, f, t)
		}
		out[f] = t
	}
	return out, nil
}

// lookup resolves name through at most maxAliasHops entries. A cycle stops at
// the hop limit instead of looping forever.
func (m modelMap) lookup(name string) (string, bool) {
	const maxAliasHops = 8
	cur := name
	changed := false
	seen := make(map[string]bool, maxAliasHops)
	for i := 0; i < maxAliasHops; i++ {
		if seen[cur] {
			break
		}
		seen[cur] = true
		next, ok := m[cur]
		if !ok {
			break
		}
		cur = next
		changed = true
	}
	// A cycle ("a" -> "b" -> "a") must not rewrite the request: leaving the
	// client's original name in place lets the upstream answer normally.
	if !changed {
		return name, false
	}
	if seen[cur] {
		return cur, true
	}
	return cur, changed
}

// splitTarget separates an alias target "platform/model" from a plain model.
func splitTarget(target string) (platform, model string) {
	if i := strings.IndexByte(target, '/'); i > 0 {
		return target[:i], target[i+1:]
	}
	return "", target
}

// resolveModel rewrites req.Model for one platform route (non-auto traffic) and
// returns the name the client originally asked for, for the request log.
func (r *platformRoute) resolveModel(req *ir.Request) (requested string) {
	requested = req.Model
	if req.Model == "" || r.modelMap == nil {
		return requested
	}
	if next, changed := r.modelMap.lookup(req.Model); changed {
		if _, model := splitTarget(next); model != "" {
			req.Model = model
		}
	}
	return requested
}

// resolveAutoModel rewrites req.Model on the auto route and returns the name
// the client asked for plus, when an alias redirects to "platform/model", the
// platform the request must be pinned to.
func (s *Server) resolveAutoModel(req *ir.Request) (requested string, pin *platformRoute) {
	requested = req.Model
	if req.Model == "" {
		return requested, nil
	}
	return s.applyAliases(req, "")
}

// applyAliasScope resolves aliases for a request on a known platform: the
// platform's own model_map wins, then the global one. The result is the
// upstream model name and which platform it pins, if any.
func (s *Server) applyAliases(req *ir.Request, platform string) (requested string, pin *platformRoute) {
	requested = req.Model
	if req.Model == "" {
		return requested, nil
	}
	if platform != "" {
		if r := s.byName[platform]; r != nil && r.modelMap != nil {
			if next, changed := r.modelMap.lookup(req.Model); changed {
				if p, model := splitTarget(next); model != "" {
					req.Model = model
					return requested, s.byName[p]
				}
			}
		}
	}
	// Otherwise a platform whose own map declares the alias wins: the client
	// named a model, and exactly one platform says what it means there.
	if platform == "" {
		if r := s.byName[req.Model]; r != nil && r.modelMap != nil {
			if next, changed := r.modelMap.lookup(req.Model); changed {
				if p, model := splitTarget(next); model != "" {
					req.Model = model
					return requested, s.byName[p]
				}
			}
		}
	}
	if s.modelAliases == nil {
		return requested, nil
	}
	next, changed := s.modelAliases.lookup(req.Model)
	if !changed {
		return requested, nil
	}
	platform, model := splitTarget(next)
	if model != "" {
		req.Model = model
	}
	if platform != "" {
		pin = s.byName[platform]
	}
	return requested, pin
}

// noteModel records the model name the client asked for (before any alias
// rewrite) for the request table and the per-key quota, and returns it.
func (s *Server) noteModel(r *http.Request, tgt *routeTarget, req *ir.Request) string {
	requested := req.Model
	if !tgt.auto && len(tgt.routes) == 1 && tgt.routes[0] != nil {
		requested = tgt.routes[0].resolveModel(req)
	}
	if rec := reqRecFrom(r.Context()); rec != nil {
		rec.setModel(requested)
		if requested != req.Model {
			rec.setUpstreamModel(req.Model)
		}
	}
	return requested
}

// modelAliasView is one alias as the console shows it.
type modelAliasView struct {
	From   string `json:"from"`
	To     string `json:"to"`
	Scope  string `json:"scope"` // global | <platform name>
	Active bool   `json:"active"`
}

// consoleModelAliases lists every alias with whether its target is reachable.
func (c *console) consoleModelAliases() []modelAliasView {
	s := c.srv
	out := make([]modelAliasView, 0)
	add := func(scope string, m modelMap) {
		for from, to := range m {
			platform, model := splitTarget(to)
			active := false
			if platform != "" {
				active = s.byName[platform] != nil
			} else if scope == "global" {
				for _, r := range s.routes {
					if s.routeSupportsModel(r, model) {
						active = true
						break
					}
				}
			} else if r := s.byName[scope]; r != nil {
				active = s.routeSupportsModel(r, model)
			}
			out = append(out, modelAliasView{From: from, To: to, Scope: scope, Active: active})
		}
	}
	for _, r := range s.routes {
		add(r.cfg.Name, r.cfg.ModelMap)
	}
	// Only the user's own top-level map here: every route's table already holds
	// a copy of it, so adding both would list each global alias N+1 times.
	add("global", s.ownModelAliases)
	sort.Slice(out, func(i, j int) bool {
		if out[i].Scope != out[j].Scope {
			return out[i].Scope < out[j].Scope
		}
		return out[i].From < out[j].From
	})
	return out
}

// P1-17: model capability metadata.
//
// Capabilities are a declaration, not a probe: config says which models accept
// images or reasoning, and auto uses it to prefer a candidate that can honour
// the request instead of failing over after a 400.

// modelCaps is the normalized capability set of one model.
type modelCaps struct {
	Vision        bool `json:"vision"`
	Reasoning     bool `json:"reasoning"`
	Tools         bool `json:"tools"`
	JSON          bool `json:"json"`
	ContextTokens int  `json:"context_tokens,omitempty"`
}

// requestedCaps derives the capabilities a decoded request needs. Vision, tools,
// reasoning and JSON mode are the ones a provider can actually refuse; the
// context window is not checked here because providers count differently.
func requestedCaps(req *ir.Request) modelCaps {
	var caps modelCaps
	for _, it := range req.Input {
		if it.Kind != ir.KindMessage {
			continue
		}
		for _, p := range it.Content {
			if p.Type == ir.PartImage {
				caps.Vision = true
			}
		}
	}
	if len(req.Tools) > 0 {
		caps.Tools = true
	}
	if req.Reasoning != nil && (req.Reasoning.Effort != "" || req.Reasoning.BudgetTokens != nil || req.Reasoning.Adaptive) {
		caps.Reasoning = true
	}
	if req.Text != nil && req.Text.Format != nil && req.Text.Format.Type == "json_schema" {
		caps.JSON = true
	}
	return caps
}

// missingCaps reports the first capability the candidate is *declared* to lack.
// An undeclared model is never filtered: missing metadata must not silently
// remove a platform from routing.
func (r *platformRoute) missingCaps(model string, need modelCaps) (string, bool) {
	d, ok := r.caps[model]
	if !ok {
		return "", false
	}
	switch {
	case need.Vision && d.Vision != nil && !*d.Vision:
		return "vision", true
	case need.Tools && d.Tools != nil && !*d.Tools:
		return "tools", true
	case need.Reasoning && d.Reasoning != nil && !*d.Reasoning:
		return "reasoning", true
	case need.JSON && d.JSON != nil && !*d.JSON:
		return "json_schema", true
	}
	return "", false
}

// supportsModelCaps is the auto router's per-candidate check.
func (r *platformRoute) supportsModelCaps(model string, need modelCaps) bool {
	_, missing := r.missingCaps(model, need)
	return !missing
}

// capsView renders a model's declared capabilities for /v1/models and the
// console, or nil when the config declares none.
func (r *platformRoute) capsView(model string) *modelCaps {
	d, ok := r.caps[model]
	if !ok {
		return nil
	}
	out := modelCaps{ContextTokens: d.Context}
	if d.Vision != nil {
		out.Vision = *d.Vision
	}
	if d.Reasoning != nil {
		out.Reasoning = *d.Reasoning
	}
	if d.Tools != nil {
		out.Tools = *d.Tools
	}
	if d.JSON != nil {
		out.JSON = *d.JSON
	}
	return &out
}

// modelItem builds one /v1/models entry, with capabilities when declared.
func (r *platformRoute) modelItem(m string, created int64) map[string]any {
	item := map[string]any{
		"id": m, "object": "model", "type": "model",
		"created": created, "owned_by": r.cfg.Name,
	}
	if caps := r.capsView(m); caps != nil {
		item["capabilities"] = caps
	}
	return item
}

// validateCapabilities checks a declared capability entry at load time.
func validateCapabilities(p *config.Platform) error {
	for model, c := range p.ModelCaps {
		if strings.TrimSpace(model) == "" {
			return fmt.Errorf("config: platform %q has a capability entry with no model", p.Name)
		}
		if c.Context < 0 {
			return fmt.Errorf("config: platform %q model %q has a negative context size", p.Name, model)
		}
	}
	return nil
}

// compileRouteModels builds one route's alias and capability tables from
// config, with the global alias map as the fallback layer.
func compileRouteModels(p *config.Platform, global modelMap) (modelMap, map[string]*capView, error) {
	own, err := compileModelMap(p.ModelMap, "platform "+p.Name+" model_map")
	if err != nil {
		return nil, nil, err
	}
	merged := make(modelMap, len(own)+len(global))
	for k, v := range global {
		merged[k] = v
	}
	for k, v := range own {
		merged[k] = v
	}
	if len(merged) == 0 {
		merged = nil
	}
	caps := make(map[string]*capView, len(p.ModelCaps))
	for model, c := range p.ModelCaps {
		cv := &capView{Context: c.Context}
		if c.Vision != nil {
			v := *c.Vision
			cv.Vision = &v
		}
		if c.Reasoning != nil {
			v := *c.Reasoning
			cv.Reasoning = &v
		}
		if c.Tools != nil {
			v := *c.Tools
			cv.Tools = &v
		}
		if c.JSON != nil {
			v := *c.JSON
			cv.JSON = &v
		}
		caps[model] = cv
	}
	return merged, caps, nil
}

// capView is one platform's declared capability record for a model.
type capView struct {
	Vision    *bool
	Reasoning *bool
	Tools     *bool
	JSON      *bool
	Context   int
}
