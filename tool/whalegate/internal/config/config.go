// Package config loads whalegate's YAML configuration.
//
// YAML is the single source of truth. Nothing in the running process writes
// configuration back to disk except the console's explicit "save" action, and
// that path is not part of P0. Keeping one writer avoids the classic
// two-sources-of-truth drift between a file and a database.
//
// Topology: ONE process, MANY platforms. Every platform keeps its own key and
// its own URL namespace, so a client is configured per platform
// (base_url + key) exactly like codextools / one-api style gateways. Platforms
// are never merged into a single shared key space.
package config

import (
	"fmt"
	"net/url"
	"os"
	"regexp"
	"sort"
	"strings"
	"time"
	"unicode"

	"gopkg.in/yaml.v3"
)

// Config is the root document.
type Config struct {
	// Listen is the shared listener for every platform exposed under a path
	// prefix (/p/<name>/...). Default 127.0.0.1:8787.
	Listen string     `yaml:"listen"`
	Auth   AuthConfig `yaml:"auth"`
	// SessionDir is where encrypted web-session cookies live. Empty means the
	// per-user config directory (%AppData%\whalegate\sessions).
	SessionDir string `yaml:"session_dir"`
	// Platforms is the list of proxied platforms.
	Platforms []Platform `yaml:"platforms"`
	// ModelMap aliases client model names to upstream ones on every route that
	// does not declare its own (platform model_map wins). A target may be
	// "platform/model" to redirect /auto/v1 to a specific platform.
	ModelMap map[string]string `yaml:"model_map"`
	// Proxy is the default proxy for every platform that does not set its own
	// ("http://127.0.0.1:7890", "socks5://127.0.0.1:1080"). Empty means direct.
	Proxy string `yaml:"proxy"`
	// Auto is the optional aggregated route (/auto/v1/...). It picks a ready
	// platform that advertises the requested model and fails over between them.
	Auto   AutoConfig `yaml:"auto"`
	Limits Limits     `yaml:"limits"`
	// UnresolvedEnv lists ${VAR} references that expanded to an empty string.
	// Without it the only symptom of a forgotten export is "no api_key", which
	// does not say which variable to set.
	UnresolvedEnv []string `yaml:"-"`
}

// AuthConfig holds the gateway-wide fallback token. Each platform normally
// carries its own key, so this is only used when a platform does not set one.
type AuthConfig struct {
	Token       string   `yaml:"token"`
	TokenFile   string   `yaml:"token_file"`
	CORSOrigins []string `yaml:"cors_origins"`
}

// Proxy is the top-level default for every platform that does not set its own.
//	proxy: http://127.0.0.1:7890

// Platform is one upstream provider with its own identity, key and URL space.
type Platform struct {
	// Name is the URL segment: /p/<name>/v1/... It must be unique.
	Name string `yaml:"name"`

	// Type selects the adapter: openai_responses | anthropic | doubao_web |
	// workbuddy | openai_chat.
	Type string `yaml:"type"`

	// BaseURL is the upstream origin used by the adapter (empty for web
	// session platforms, which know their own endpoints).
	BaseURL string `yaml:"base_url"`

	// Models is the list advertised on this platform's /v1/models. Empty means
	// "pass through whatever the upstream reports".
	Models []string `yaml:"models"`

	Timeout Duration          `yaml:"timeout"`
	Headers map[string]string `yaml:"headers"`

	// Profile selects a TLS fingerprint for web-session platforms
	// (chrome_133, chrome_150, safari_18_5, ...).
	Profile string `yaml:"profile"`

	// Proxy routes this platform's upstream traffic through a proxy
	// ("http://127.0.0.1:7890", "socks5://..."). Empty inherits proxy from the
	// top level. The TLS fingerprint is kept through the tunnel.
	Proxy string `yaml:"proxy"`

	// Path overrides the adapter's request path. Empty means the adapter's
	// default ("/v1/chat/completions" for openai_chat, "/v1/responses" for
	// openai_responses). Use it when a provider mounts the API elsewhere
	// (Kilo: base https://api.kilo.ai/api/gateway + path /v1/chat/completions).
	Path string `yaml:"path"`

	// ModelsPath overrides the model-list path.
	ModelsPath string `yaml:"models_path"`

	// Auth selects the credential header: "bearer" (default),
	// "x-api-key", or "none" for anonymous upstreams.
	Auth string `yaml:"auth"`

	// Listen, when set, gives this platform a dedicated listener instead of a
	// path prefix (e.g. 127.0.0.1:8788). Both can coexist.
	Listen string `yaml:"listen"`

	// Keys is the set of local tokens accepted for THIS platform only. Any one
	// of them authenticates. Never shared with other platforms.
	Keys []string `yaml:"keys"`

	// Key is shorthand for a single-element Keys.
	Key string `yaml:"key"`

	// Accounts is the credential pool: several paid API keys, or several
	// logged-in web sessions, for this platform only.
	Accounts []Account `yaml:"accounts"`

	// Strategy is "round_robin" (default) or "failover".
	Strategy string `yaml:"strategy"`

	// APIKey / SessionRef are shorthand for a single-account platform and are
	// folded into Accounts during normalize.
	APIKey     string `yaml:"api_key"`
	SessionRef string `yaml:"session_ref"`

	// Anonymous marks an upstream that needs no credential at all (the Kilo
	// gateway meters by client IP). Such a platform may declare no accounts,
	// and its accounts may leave api_key empty.
	Anonymous bool `yaml:"anonymous"`

	// MaxConcurrentStreams / MaxConcurrentRequests cap concurrent turns on this
	// platform only. Zero means "no per-platform cap" (the global limits still
	// apply). Free tiers often allow one or a few concurrent requests per
	// account, so this keeps one platform from eating the global pool.
	MaxConcurrentStreams  int `yaml:"max_concurrent_streams"`
	MaxConcurrentRequests int `yaml:"max_concurrent_requests"`
	// RPM caps requests per minute sent to this platform. Zero disables the
	// per-platform rate limit. A token bucket with a small burst is used.
	RPM int `yaml:"rpm"`
	// FirstByteTimeout bounds how long a streaming turn waits for the first
	// upstream event (including response headers) before failing over. Zero
	// means the 60s default.
	FirstByteTimeout Duration `yaml:"first_byte_timeout"`

	// ModelMap aliases client model names to this platform's upstream names.
	// It wins over the top-level model_map. A "platform/model" target is
	// reduced to "model" on this route (the platform is already fixed).
	ModelMap map[string]string `yaml:"model_map"`
	// ModelCaps declares what each model accepts, so auto can skip a candidate
	// that cannot honour the request (images, tools, ...) instead of failing.
	ModelCaps map[string]ModelCapability `yaml:"model_capabilities"`

	// Disabled is set during normalization when an API-key platform has no
	// resolved credential. Keeping the platform in the config lets the console
	// explain what is missing without preventing other platforms from starting.
	Disabled       bool   `yaml:"-"`
	DisabledReason string `yaml:"-"`

	// MissingEnv names the ${VAR} references inside *this* platform's block that
	// expanded to nothing. It is what turns "account has no api_key" into
	// "export NVIDIA_API_KEY".
	MissingEnv []string `yaml:"-"`
}

// Account is one credential inside a platform's pool.
type Account struct {
	Label      string   `yaml:"label"`
	APIKey     string   `yaml:"api_key"`
	SessionRef string   `yaml:"session_ref"`
	Weight     int      `yaml:"weight"`
	Models     []string `yaml:"models"`

	// DailyQuota caps how many requests this account may serve per local day.
	// Zero means unlimited. The gateway does not know how the upstream meters
	// the account, so this is the user's own "don't burn one key" guard; when it
	// is reached the account is skipped and the platform fails over to the next.
	DailyQuota int `yaml:"daily_quota"`
}

// ModelCapability declares what one model accepts. Pointers distinguish "not
// declared" from "declared false": an undeclared capability never removes a
// model from routing, a declared false does.
type ModelCapability struct {
	Vision    *bool `yaml:"vision"`
	Reasoning *bool `yaml:"reasoning"`
	Tools     *bool `yaml:"tools"`
	JSON      *bool `yaml:"json"`
	// Context is the context window in tokens, zero when unknown.
	Context int `yaml:"context"`
}

// Ref identifies the account for logging and vault lookup.
func (p *Platform) Ref(a *Account) string {
	if a.Label != "" {
		return p.Name + "/" + a.Label
	}
	return p.Name
}

// webSessionTypes is the set of platform types that authenticate with a cookie
// jar instead of an API key.
//
// It is seeded with the recipes compiled into this build and filled further by
// the web package's init through RegisterWebSessionType. The indirection exists
// because config cannot import the web adapter (the adapter transitively imports
// config, so a direct import would be a cycle), yet getting this set wrong is
// not a soft failure: a web platform missing from it has a base_url demanded, is
// denied a vault, and is refused by the login handler — all for a platform that
// would have worked. Registering from the recipe registry keeps the two lists
// from drifting apart.
var webSessionTypes = map[string]bool{
	"doubao_web": true,
	"workbuddy":  true,
}

// RegisterWebSessionType marks a platform type as cookie-authenticated. It is
// called from the web recipe registry's init, before any config is loaded.
func RegisterWebSessionType(name string) {
	if name != "" {
		webSessionTypes[name] = true
	}
}

// IsWebSession reports whether the platform authenticates with cookies rather
// than an API key.
func (p *Platform) IsWebSession() bool {
	return webSessionTypes[p.Type]
}

// AutoConfig configures the aggregated /auto/v1 route.
//
// The route never reuses a platform's own key: it has its own keys (plus the
// global auth.token and console-issued global/auto tokens), so enabling auto
// routing does not silently widen which local keys can reach which upstreams.
type AutoConfig struct {
	Enabled bool `yaml:"enabled"`
	// Keys is the set of local tokens accepted on /auto/v1/... — not upstream
	// credentials.
	Keys []string `yaml:"keys"`
	// Key is shorthand for a single-element Keys.
	Key string `yaml:"key"`
	// Platforms is the candidate order. Empty means every ready platform in
	// config.yaml order.
	Platforms []string `yaml:"platforms"`
	// Strategy is "failover" (default: priority order) or "round_robin".
	Strategy string `yaml:"strategy"`
	// Weighted enables latency- and error-aware ordering on top of the
	// strategy: a candidate's recent success rate and time-to-first-byte decide
	// its position. Unset means on for failover (free providers vary wildly) and
	// off for round_robin (whose whole point is equal rotation); set it
	// explicitly to override.
	Weighted *bool `yaml:"weighted"`
}

// Limits bounds concurrency. Zero means "use the built-in default".
type Limits struct {
	// MaxConcurrentStreams caps simultaneous SSE turns.
	MaxConcurrentStreams int `yaml:"max_concurrent_streams"`
	// MaxConcurrentRequests caps simultaneous non-streaming turns. They are
	// counted separately because a stream holds its slot for the whole response
	// while a non-stream request returns once; sharing one pool would let a slow
	// stream starve every short call.
	MaxConcurrentRequests int   `yaml:"max_concurrent_requests"`
	MaxBodyBytes          int64 `yaml:"max_body_bytes"`
}

// Duration is a time.Duration that unmarshals from "300s" / "2m".
type Duration time.Duration

func (d *Duration) UnmarshalYAML(node *yaml.Node) error {
	var s string
	if err := node.Decode(&s); err != nil {
		return err
	}
	if s == "" {
		*d = 0
		return nil
	}
	parsed, err := time.ParseDuration(s)
	if err != nil {
		return fmt.Errorf("config: invalid duration %q: %w", s, err)
	}
	*d = Duration(parsed)
	return nil
}

// D returns the duration or a fallback when unset.
func (d Duration) D(fallback time.Duration) time.Duration {
	if d == 0 {
		return fallback
	}
	return time.Duration(d)
}

var envRef = regexp.MustCompile(`\$\{([A-Za-z_][A-Za-z0-9_]*)\}`)

// Load reads and validates a config file.
func Load(path string) (*Config, error) {
	raw, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("config: read %s: %w", path, err)
	}
	expanded := envRef.ReplaceAllStringFunc(string(raw), func(m string) string {
		name := m[2 : len(m)-1]
		return os.Getenv(name)
	})
	var cfg Config
	dec := yaml.NewDecoder(strings.NewReader(expanded))
	dec.KnownFields(true)
	if err := dec.Decode(&cfg); err != nil {
		return nil, fmt.Errorf("config: parse %s: %w", path, err)
	}
	// Note which ${VAR} references were empty before normalize() decides what
	// to disable, so the disabled reason can name the missing variable.
	cfg.UnresolvedEnv = emptyEnvRefs(string(raw))
	assignMissingEnv(&cfg, string(raw))
	if err := cfg.normalize(); err != nil {
		return nil, err
	}
	return &cfg, nil
}

// assignMissingEnv walks the raw YAML and attributes each unresolved ${VAR} to
// the platform block it appears in. Reporting every variable on every platform
// would be noise: what a user needs is the one their platform is waiting for.
func assignMissingEnv(cfg *Config, raw string) {
	if len(cfg.UnresolvedEnv) == 0 {
		return
	}
	var doc yaml.Node
	if err := yaml.Unmarshal([]byte(raw), &doc); err != nil {
		return // unparsable YAML fails later with a better message
	}
	root := &doc
	if len(doc.Content) > 0 {
		root = doc.Content[0]
	}
	if root.Kind != yaml.MappingNode {
		return
	}
	var seq *yaml.Node
	for i := 0; i+1 < len(root.Content); i += 2 {
		if root.Content[i].Value == "platforms" {
			seq = root.Content[i+1]
			break
		}
	}
	if seq == nil || seq.Kind != yaml.SequenceNode {
		return
	}
	for _, item := range seq.Content {
		if item.Kind != yaml.MappingNode {
			continue
		}
		name := ""
		for i := 0; i+1 < len(item.Content); i += 2 {
			if item.Content[i].Value == "name" {
				name = item.Content[i+1].Value
				break
			}
		}
		if name == "" {
			continue
		}
		refs := missingRefsIn(item)
		if len(refs) == 0 {
			continue
		}
		if p := cfg.PlatformByName(name); p != nil {
			p.MissingEnv = refs
		}
	}
}

// missingRefsIn collects the unresolved ${VAR} names inside one YAML subtree.
func missingRefsIn(n *yaml.Node) []string {
	seen := map[string]bool{}
	var walk func(*yaml.Node)
	walk = func(node *yaml.Node) {
		switch node.Kind {
		case yaml.ScalarNode:
			for _, m := range envRef.FindAllStringSubmatch(node.Value, -1) {
				if os.Getenv(m[1]) == "" {
					seen[m[1]] = true
				}
			}
		default:
			for _, c := range node.Content {
				walk(c)
			}
		}
	}
	walk(n)
	out := make([]string, 0, len(seen))
	for name := range seen {
		out = append(out, name)
	}
	sort.Strings(out)
	return out
}

// emptyEnvRefs returns the sorted ${VAR} names that are referenced and empty.
func emptyEnvRefs(raw string) []string {
	seen := map[string]bool{}
	for _, m := range envRef.FindAllStringSubmatch(raw, -1) {
		name := m[1]
		if os.Getenv(name) == "" && !seen[name] {
			seen[name] = true
		}
	}
	out := make([]string, 0, len(seen))
	for name := range seen {
		out = append(out, name)
	}
	sort.Strings(out)
	return out
}

// envHint names the variables this platform is waiting for, or "" if none.
func (p *Platform) envHint() string {
	if len(p.MissingEnv) == 0 {
		return ""
	}
	return "；还没设置环境变量：" + strings.Join(p.MissingEnv, ", ")
}

func (c *Config) normalize() error {
	if c.Listen == "" {
		c.Listen = "127.0.0.1:8787"
	}
	if len(c.Platforms) == 0 {
		return fmt.Errorf("config: at least one platform is required")
	}
	if c.Proxy != "" {
		c.Proxy = strings.TrimSpace(c.Proxy)
		if err := validateProxyURL(c.Proxy, "top-level"); err != nil {
			return err
		}
	}
	names := map[string]bool{}
	paths := map[string]bool{}
	listens := map[string]bool{c.Listen: true}
	for i := range c.Platforms {
		p := &c.Platforms[i]
		p.Disabled = false
		p.DisabledReason = ""
		if p.Name == "" {
			return fmt.Errorf("config: platform[%d] has no name", i)
		}
		if names[p.Name] {
			return fmt.Errorf("config: duplicate platform name %q", p.Name)
		}
		names[p.Name] = true
		if strings.ContainsAny(p.Name, "/ ") {
			return fmt.Errorf("config: platform name %q must not contain spaces or slashes", p.Name)
		}
		if p.Type == "" {
			return fmt.Errorf("config: platform %q has no type", p.Name)
		}
		if p.BaseURL == "" && !p.IsWebSession() {
			return fmt.Errorf("config: platform %q has no base_url", p.Name)
		}
		if p.Timeout < 0 {
			return fmt.Errorf("config: platform %q has a negative timeout", p.Name)
		}
		if p.FirstByteTimeout < 0 {
			return fmt.Errorf("config: platform %q has a negative first_byte_timeout", p.Name)
		}
		if p.MaxConcurrentStreams < 0 || p.MaxConcurrentRequests < 0 {
			return fmt.Errorf("config: platform %q concurrency limits must be >= 0", p.Name)
		}
		if p.RPM < 0 {
			return fmt.Errorf("config: platform %q rpm must be >= 0", p.Name)
		}
		if p.Proxy != "" {
			if err := validateProxyURL(p.Proxy, "platform "+p.Name); err != nil {
				return err
			}
		}
		seenAlias := map[string]bool{}
		for from, to := range p.ModelMap {
			f, t := strings.TrimSpace(from), strings.TrimSpace(to)
			if f == "" || t == "" {
				return fmt.Errorf("config: platform %q has an empty model_map entry", p.Name)
			}
			if strings.Count(t, "/") > 1 || strings.HasSuffix(t, "/") {
				return fmt.Errorf("config: platform %q model_map %q -> %q must be a model id or platform/model", p.Name, f, t)
			}
			if seenAlias[f] {
				return fmt.Errorf("config: platform %q model_map names %q twice", p.Name, f)
			}
			seenAlias[f] = true
		}
		for model, c := range p.ModelCaps {
			if strings.TrimSpace(model) == "" {
				return fmt.Errorf("config: platform %q has a model_capabilities entry with no model", p.Name)
			}
			if c.Context < 0 {
				return fmt.Errorf("config: platform %q model %q has a negative context size", p.Name, model)
			}
		}
		if p.Listen != "" {
			if listens[p.Listen] {
				return fmt.Errorf("config: listen address %q is used twice", p.Listen)
			}
			listens[p.Listen] = true
		}
		// Keys: fold the shorthand and require at least one local key.
		if p.Key != "" {
			p.Keys = append(p.Keys, p.Key)
			p.Key = ""
		}
		p.Keys = dedupeStrings(p.Keys)
		if len(p.Keys) == 0 && c.Auth.Token == "" {
			return fmt.Errorf("config: platform %q has no keys and no global auth.token (clients would be unauthenticated)", p.Name)
		}
		// Accounts: fold shorthand.
		if len(p.Accounts) == 0 && (p.APIKey != "" || p.SessionRef != "") {
			p.Accounts = []Account{{Label: "default", APIKey: p.APIKey, SessionRef: p.SessionRef}}
		}
		if len(p.Accounts) == 0 && p.Anonymous {
			// Credential-free upstream: one placeholder slot keeps the pool and
			// the failover logic uniform.
			p.Accounts = []Account{{Label: "anonymous"}}
		}
		if len(p.Accounts) == 0 {
			if p.IsWebSession() {
				// A web platform can be configured before its browser login.
				p.Accounts = []Account{{Label: "login-required"}}
			} else {
				p.Disabled = true
				p.DisabledReason = "no account configured" + p.envHint()
				p.Accounts = []Account{{Label: "unconfigured"}}
			}
		}
		labels := map[string]bool{}
		for j := range p.Accounts {
			a := &p.Accounts[j]
			// The label is the vault key, and the vault sanitises names (path
			// separators, punctuation) before it touches the filesystem. A label
			// like " main" would then look saved to one lookup and missing to
			// another, so it is trimmed here and constrained below: what the
			// config reader sees is exactly what the vault stores.
			a.Label = strings.TrimSpace(a.Label)
			if a.Label == "" {
				a.Label = fmt.Sprintf("acct%d", j+1)
			}
			if strings.ContainsAny(a.Label, "/\\:*?\"<>|") || strings.ContainsFunc(a.Label, unicode.IsSpace) || strings.ContainsFunc(a.Label, unicode.IsControl) {
				return fmt.Errorf("config: platform %q account label %q must not contain spaces, slashes or other special characters", p.Name, a.Label)
			}
			if labels[a.Label] {
				return fmt.Errorf("config: platform %q has two accounts labelled %q; labels identify the vault entry, so they must be unique", p.Name, a.Label)
			}
			labels[a.Label] = true
			// Web sessions may leave session_ref empty: the vault then falls
			// back to a per-platform entry, which is what a single login
			// produces. A missing login is reported at request time as "needs
			// login", not as a startup failure — otherwise the config could not
			// even be started before the first login.
			if !p.IsWebSession() && a.APIKey == "" && !p.Anonymous {
				p.Disabled = true
				if p.DisabledReason == "" {
					p.DisabledReason = fmt.Sprintf("account %q has no api_key%s", a.Label, p.envHint())
				}
			}
			// Weight is the share of round-robin starts this account gets; it is
			// meaningless for failover, where list order is the priority. Zero
			// means unset; a negative or absurd value is a typo, and multiplying
			// it into the rotation would only skew traffic silently.
			if a.Weight < 0 || a.Weight > 100 {
				return fmt.Errorf("config: platform %q account %q weight must be between 0 and 100, got %d",
					p.Name, a.Label, a.Weight)
			}
			if a.Weight == 0 {
				a.Weight = 1
			}
		}
		switch p.Strategy {
		case "":
			p.Strategy = "round_robin"
		case "round_robin", "failover":
		default:
			return fmt.Errorf("config: platform %q has unknown strategy %q", p.Name, p.Strategy)
		}
		if paths[p.Name] {
			return fmt.Errorf("config: duplicate path namespace %q", p.Name)
		}
		paths[p.Name] = true
	}
	if c.Auto.Key != "" {
		c.Auto.Keys = append(c.Auto.Keys, c.Auto.Key)
		c.Auto.Key = ""
	}
	c.Auto.Keys = dedupeStrings(c.Auto.Keys)
	c.Auto.Platforms = dedupeStrings(c.Auto.Platforms)
	switch c.Auto.Strategy {
	case "":
		c.Auto.Strategy = "failover"
	case "failover", "round_robin":
	default:
		return fmt.Errorf("config: auto.strategy has unknown value %q", c.Auto.Strategy)
	}
	for from, to := range c.ModelMap {
		f, t := strings.TrimSpace(from), strings.TrimSpace(to)
		if f == "" || t == "" {
			return fmt.Errorf("config: model_map has an empty entry")
		}
		if strings.Count(t, "/") > 1 || strings.HasSuffix(t, "/") {
			return fmt.Errorf("config: model_map %q -> %q must be a model id or platform/model", f, t)
		}
		if platform, _ := splitModelTarget(t); platform != "" && c.PlatformByName(platform) == nil {
			return fmt.Errorf("config: model_map %q -> %q names unknown platform %q", f, t, platform)
		}
	}
	if len(c.Auto.Keys) == 0 && c.Auth.Token != "" {
		c.Auto.Keys = []string{c.Auth.Token}
	}
	if c.Auto.Enabled {
		if len(c.Auto.Keys) == 0 {
			return fmt.Errorf("config: auto is enabled but has no keys (set auto.keys or auth.token)")
		}
		for _, name := range c.Auto.Platforms {
			if c.PlatformByName(name) == nil {
				return fmt.Errorf("config: auto.platforms names unknown platform %q", name)
			}
		}
	}
	if len(c.Auth.CORSOrigins) == 0 {
		c.Auth.CORSOrigins = []string{"http://127.0.0.1", "http://localhost"}
	}
	// Zero means "use the default", but a negative value is a typo, not a
	// request: make(chan struct{}, -1) panics and http.MaxBytesReader with a
	// negative limit rejects everything, so fail at load instead.
	if c.Limits.MaxConcurrentStreams < 0 {
		return fmt.Errorf("config: limits.max_concurrent_streams must be >= 0, got %d", c.Limits.MaxConcurrentStreams)
	}
	if c.Limits.MaxConcurrentRequests < 0 {
		return fmt.Errorf("config: limits.max_concurrent_requests must be >= 0, got %d", c.Limits.MaxConcurrentRequests)
	}
	if c.Limits.MaxBodyBytes < 0 {
		return fmt.Errorf("config: limits.max_body_bytes must be >= 0, got %d", c.Limits.MaxBodyBytes)
	}
	if c.Limits.MaxConcurrentStreams == 0 {
		c.Limits.MaxConcurrentStreams = 64
	}
	if c.Limits.MaxConcurrentRequests == 0 {
		c.Limits.MaxConcurrentRequests = 128
	}
	if c.Limits.MaxBodyBytes == 0 {
		c.Limits.MaxBodyBytes = 32 << 20
	}
	return nil
}

// PlatformByName returns the platform or nil.
func (c *Config) PlatformByName(name string) *Platform {
	for i := range c.Platforms {
		if c.Platforms[i].Name == name {
			return &c.Platforms[i]
		}
	}
	return nil
}

// splitModelTarget separates "platform/model" into its parts; a plain model id
// returns an empty platform.
// ProxyFor returns the proxy a platform's upstream traffic uses: its own, else
// the top-level default.
func (c *Config) ProxyFor(p *Platform) string {
	if p != nil && p.Proxy != "" {
		return p.Proxy
	}
	return c.Proxy
}

// validateProxyURL accepts http, https and socks5 proxies with a host:port.
func validateProxyURL(raw, where string) error {
	u, err := url.Parse(raw)
	if err != nil {
		return fmt.Errorf("config: %s proxy %q: %v", where, raw, err)
	}
	switch u.Scheme {
	case "http", "https", "socks5", "socks5h":
	default:
		return fmt.Errorf("config: %s proxy %q must use http://, https:// or socks5://", where, raw)
	}
	if u.Host == "" {
		return fmt.Errorf("config: %s proxy %q has no host", where, raw)
	}
	return nil
}

// AccountQuota returns the declared daily request quota of an account, 0 when
// unlimited or unknown.
func (p *Platform) AccountQuota(label string) int {
	for _, a := range p.Accounts {
		if a.Label == label {
			return a.DailyQuota
		}
	}
	return 0
}

func splitModelTarget(target string) (platform, model string) {
	if i := strings.IndexByte(target, '/'); i > 0 {
		return target[:i], target[i+1:]
	}
	return "", target
}

func dedupeStrings(in []string) []string {
	seen := map[string]bool{}
	out := in[:0]
	for _, s := range in {
		s = strings.TrimSpace(s)
		if s == "" || seen[s] {
			continue
		}
		seen[s] = true
		out = append(out, s)
	}
	return out
}
