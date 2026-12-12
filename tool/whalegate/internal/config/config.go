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
	"os"
	"regexp"
	"strings"
	"time"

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
	Limits    Limits     `yaml:"limits"`
}

// AuthConfig holds the gateway-wide fallback token. Each platform normally
// carries its own key, so this is only used when a platform does not set one.
type AuthConfig struct {
	Token       string   `yaml:"token"`
	TokenFile   string   `yaml:"token_file"`
	CORSOrigins []string `yaml:"cors_origins"`
}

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

	// Disabled is set during normalization when an API-key platform has no
	// resolved credential. Keeping the platform in the config lets the console
	// explain what is missing without preventing other platforms from starting.
	Disabled       bool   `yaml:"-"`
	DisabledReason string `yaml:"-"`
}

// Account is one credential inside a platform's pool.
type Account struct {
	Label      string   `yaml:"label"`
	APIKey     string   `yaml:"api_key"`
	SessionRef string   `yaml:"session_ref"`
	Weight     int      `yaml:"weight"`
	Models     []string `yaml:"models"`
}

// Ref identifies the account for logging and vault lookup.
func (p *Platform) Ref(a *Account) string {
	if a.Label != "" {
		return p.Name + "/" + a.Label
	}
	return p.Name
}

// IsWebSession reports whether the platform authenticates with cookies rather
// than an API key.
func (p *Platform) IsWebSession() bool {
	return p.Type == "doubao_web" || p.Type == "workbuddy"
}

// Limits bounds concurrency. Zero means "use the built-in default".
type Limits struct {
	MaxConcurrentStreams int   `yaml:"max_concurrent_streams"`
	MaxBodyBytes         int64 `yaml:"max_body_bytes"`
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
	if err := cfg.normalize(); err != nil {
		return nil, err
	}
	return &cfg, nil
}

func (c *Config) normalize() error {
	if c.Listen == "" {
		c.Listen = "127.0.0.1:8787"
	}
	if len(c.Platforms) == 0 {
		return fmt.Errorf("config: at least one platform is required")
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
				p.DisabledReason = "no account configured"
				p.Accounts = []Account{{Label: "unconfigured"}}
			}
		}
		for j := range p.Accounts {
			a := &p.Accounts[j]
			if a.Label == "" {
				a.Label = fmt.Sprintf("acct%d", j+1)
			}
			// Web sessions may leave session_ref empty: the vault then falls
			// back to a per-platform entry, which is what a single login
			// produces. A missing login is reported at request time as "needs
			// login", not as a startup failure — otherwise the config could not
			// even be started before the first login.
			if !p.IsWebSession() && a.APIKey == "" && !p.Anonymous {
				p.Disabled = true
				if p.DisabledReason == "" {
					p.DisabledReason = fmt.Sprintf("account %q has no api_key", a.Label)
				}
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
	if len(c.Auth.CORSOrigins) == 0 {
		c.Auth.CORSOrigins = []string{"http://127.0.0.1", "http://localhost"}
	}
	if c.Limits.MaxConcurrentStreams == 0 {
		c.Limits.MaxConcurrentStreams = 64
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
