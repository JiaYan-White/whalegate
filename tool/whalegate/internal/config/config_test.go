package config

import (
	"os"
	"path/filepath"
	"testing"

	"whalegate/internal/testutil"
)

func TestLoadNormalizesAndValidatesAccountLabels(t *testing.T) {
	base := `platforms:
  - name: p
    type: openai_chat
    base_url: https://example.invalid/v1
    keys: [local]
`
	write := func(t *testing.T, accounts string) (*Config, error) {
		t.Helper()
		path := filepath.Join(testutil.TempDir(t), "config.yaml")
		if err := os.WriteFile(path, []byte(base+accounts), 0o600); err != nil {
			t.Fatal(err)
		}
		return Load(path)
	}
	_, err := write(t, `    accounts:
      - label: "  main  "
        api_key: k
`)
	if err != nil {
		t.Fatalf("surrounding blanks should be trimmed, got %v", err)
	}
	for name, accounts := range map[string]string{
		"slash": `    accounts:
      - label: ../escape
        api_key: k
`,
		"inner space": `    accounts:
      - label: "my account"
        api_key: k
`,
		"duplicate": `    accounts:
      - label: a
        api_key: k
      - label: a
        api_key: k2
`,
	} {
		if _, err := write(t, accounts); err == nil {
			t.Errorf("%s: Load() accepted an invalid account label", name)
		}
	}
}

func TestLoadRejectsNegativeLimits(t *testing.T) {
	base := `listen: 127.0.0.1:0
platforms:
  - name: p
    type: openai_chat
    base_url: https://example.invalid/v1
    keys: [local]
    api_key: test-key
`
	for name, extra := range map[string]string{
		"max_concurrent_streams":  "limits:\n  max_concurrent_streams: -1\n",
		"max_concurrent_requests": "limits:\n  max_concurrent_requests: -1\n",
		"max_body_bytes":          "limits:\n  max_body_bytes: -1\n",
		"platform timeout":        "platforms:\n  - name: p\n    type: openai_chat\n    base_url: https://example.invalid/v1\n    keys: [local]\n    api_key: k\n    timeout: -5s\n",
		"account weight":          "platforms:\n  - name: p\n    type: openai_chat\n    base_url: https://example.invalid/v1\n    keys: [local]\n    accounts:\n      - label: a\n        api_key: k\n        weight: -2\n",
	} {
		path := filepath.Join(testutil.TempDir(t), "config.yaml")
		data := base
		if name == "platform timeout" {
			// The timeout case replaces the whole platforms block.
			data = "listen: 127.0.0.1:0\n" + extra
		} else {
			data += extra
		}
		if err := os.WriteFile(path, []byte(data), 0o600); err != nil {
			t.Fatal(err)
		}
		if _, err := Load(path); err == nil {
			t.Errorf("%s: Load() accepted a negative value", name)
		}
	}
}

func TestLoadAppliesLimitDefaults(t *testing.T) {
	path := filepath.Join(testutil.TempDir(t), "config.yaml")
	data := `platforms:
  - name: p
    type: openai_chat
    base_url: https://example.invalid/v1
    keys: [local]
    api_key: test-key
`
	if err := os.WriteFile(path, []byte(data), 0o600); err != nil {
		t.Fatal(err)
	}
	cfg, err := Load(path)
	if err != nil {
		t.Fatalf("Load() error = %v", err)
	}
	if cfg.Limits.MaxConcurrentStreams != 64 {
		t.Errorf("MaxConcurrentStreams = %d, want 64", cfg.Limits.MaxConcurrentStreams)
	}
	if cfg.Limits.MaxBodyBytes != 32<<20 {
		t.Errorf("MaxBodyBytes = %d, want %d", cfg.Limits.MaxBodyBytes, 32<<20)
	}
	if cfg.Limits.MaxConcurrentRequests != 128 {
		t.Errorf("MaxConcurrentRequests = %d, want 128", cfg.Limits.MaxConcurrentRequests)
	}
	if got := cfg.Platforms[0].Accounts[0].Weight; got != 1 {
		t.Errorf("default account weight = %d, want 1", got)
	}
}

func TestLoadMarksMissingAPIKeyPlatformsDisabled(t *testing.T) {
	for _, name := range []string{"NVIDIA_API_KEY", "ARK_API_KEY"} {
		old, had := os.LookupEnv(name)
		if err := os.Unsetenv(name); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() {
			if had {
				_ = os.Setenv(name, old)
			} else {
				_ = os.Unsetenv(name)
			}
		})
	}
	path := filepath.Join(testutil.TempDir(t), "config.yaml")
	data := `listen: 127.0.0.1:0
platforms:
  - name: ready
    type: openai_chat
    base_url: https://example.invalid/v1
    keys: [local]
    api_key: test-key
  - name: missing
    type: openai_chat
    base_url: https://example.invalid/v1
    keys: [local]
    api_key: ${NVIDIA_API_KEY}
  - name: no-account
    type: openai_chat
    base_url: https://example.invalid/v1
    keys: [local]
`
	if err := os.WriteFile(path, []byte(data), 0o600); err != nil {
		t.Fatal(err)
	}
	cfg, err := Load(path)
	if err != nil {
		t.Fatalf("Load() error = %v", err)
	}
	if got := cfg.PlatformByName("ready"); got.Disabled {
		t.Fatalf("configured platform unexpectedly disabled: %+v", got)
	}
	for _, name := range []string{"missing", "no-account"} {
		got := cfg.PlatformByName(name)
		if !got.Disabled || got.DisabledReason == "" {
			t.Errorf("platform %q should be disabled with a reason, got %+v", name, got)
		}
	}
}
