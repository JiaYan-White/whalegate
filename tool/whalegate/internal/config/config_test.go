package config

import (
	"os"
	"path/filepath"
	"testing"
)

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
	path := filepath.Join(t.TempDir(), "config.yaml")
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
