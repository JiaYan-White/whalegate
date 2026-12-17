package config

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"whalegate/internal/testutil"
)

func loadTestConfig(t *testing.T, data string) (*Config, error) {
	t.Helper()
	path := filepath.Join(testutil.TempDir(t), "config.yaml")
	if err := os.WriteFile(path, []byte(data), 0o600); err != nil {
		t.Fatal(err)
	}
	return Load(path)
}

func TestLoadAutoConfigDefaultsAndValidation(t *testing.T) {
	base := `platforms:
  - name: p
    type: openai_chat
    base_url: https://example.invalid/v1
    keys: [local]
    api_key: test-key
`
	cfg, err := loadTestConfig(t, base+`auto:
  enabled: true
  key: AUTO-LOCAL
  platforms: [p, p]
`)
	if err != nil {
		t.Fatalf("Load() error = %v", err)
	}
	if !cfg.Auto.Enabled || cfg.Auto.Strategy != "failover" {
		t.Fatalf("auto = %+v, want enabled with default failover strategy", cfg.Auto)
	}
	if len(cfg.Auto.Keys) != 1 || cfg.Auto.Keys[0] != "AUTO-LOCAL" {
		t.Fatalf("auto keys = %v, want folded key shorthand", cfg.Auto.Keys)
	}
	if len(cfg.Auto.Platforms) != 1 || cfg.Auto.Platforms[0] != "p" {
		t.Fatalf("auto platforms = %v, want deduped [p]", cfg.Auto.Platforms)
	}

	// auth.token is used as fallback when auto has no keys of its own.
	cfg, err = loadTestConfig(t, base+"auth:\n  token: GLOBAL\nauto:\n  enabled: true\n")
	if err != nil {
		t.Fatalf("Load() with auth.token fallback error = %v", err)
	}
	if len(cfg.Auto.Keys) != 1 || cfg.Auto.Keys[0] != "GLOBAL" {
		t.Fatalf("auto keys = %v, want [GLOBAL]", cfg.Auto.Keys)
	}

	// Enabled without any key is a configuration error, not silently open.
	if _, err := loadTestConfig(t, base+"auto:\n  enabled: true\n"); err == nil || !strings.Contains(err.Error(), "no keys") {
		t.Fatalf("Load() enabled without keys error = %v, want no keys error", err)
	}
	// Unknown platform names and strategies are rejected.
	if _, err := loadTestConfig(t, base+"auto:\n  enabled: true\n  keys: [A]\n  platforms: [nope]\n"); err == nil {
		t.Fatal("Load() accepted unknown auto platform")
	}
	if _, err := loadTestConfig(t, base+"auto:\n  enabled: true\n  keys: [A]\n  strategy: random\n"); err == nil {
		t.Fatal("Load() accepted unknown auto strategy")
	}
	// Disabled auto may omit keys entirely.
	if _, err := loadTestConfig(t, base+"auto:\n  enabled: false\n"); err != nil {
		t.Fatalf("Load() disabled auto error = %v", err)
	}
}

func TestLoadPlatformLimitValidation(t *testing.T) {
	base := `platforms:
  - name: p
    type: openai_chat
    base_url: https://example.invalid/v1
    keys: [local]
    api_key: test-key
`
	cfg, err := loadTestConfig(t, base+`    max_concurrent_streams: 2
    max_concurrent_requests: 8
    rpm: 40
    first_byte_timeout: 45s
`)
	if err != nil {
		t.Fatalf("Load() error = %v", err)
	}
	p := cfg.Platforms[0]
	if p.MaxConcurrentStreams != 2 || p.MaxConcurrentRequests != 8 || p.RPM != 40 {
		t.Fatalf("limits = %d/%d/%d, want 2/8/40", p.MaxConcurrentStreams, p.MaxConcurrentRequests, p.RPM)
	}
	if got := p.FirstByteTimeout.D(0); got.String() != "45s" {
		t.Fatalf("first_byte_timeout = %v, want 45s", got)
	}
	for _, extra := range []string{
		"    max_concurrent_streams: -1\n",
		"    max_concurrent_requests: -1\n",
		"    rpm: -5\n",
		"    first_byte_timeout: -1s\n",
	} {
		data := `platforms:
  - name: p
    type: openai_chat
    base_url: https://example.invalid/v1
    keys: [local]
    api_key: test-key
` + extra
		if _, err := loadTestConfig(t, data); err == nil {
			t.Errorf("Load() accepted invalid platform limit %q", extra)
		}
	}
}
