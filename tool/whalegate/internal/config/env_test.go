package config

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"whalegate/internal/testutil"
)

// A forgotten `export NVIDIA_API_KEY` used to show up only as "account needs
// api_key", which never said which variable to set. The reason now names it.
func TestLoadReportsMissingEnvVar(t *testing.T) {
	os.Unsetenv("WHALEGATE_TEST_MISSING_KEY")
	os.Unsetenv("WHALEGATE_TEST_OTHER_KEY")
	dir := testutil.TempDir(t)
	path := filepath.Join(dir, "config.yaml")
	body := `
listen: 127.0.0.1:0
platforms:
  - name: nvidia
    type: openai_chat
    base_url: https://example.invalid/v1
    api_key: ${WHALEGATE_TEST_MISSING_KEY}
    keys: [local]
  - name: other
    type: openai_chat
    base_url: https://example.invalid/v1
    api_key: ${WHALEGATE_TEST_OTHER_KEY}
    keys: [local]
`
	if err := os.WriteFile(path, []byte(body), 0o644); err != nil {
		t.Fatal(err)
	}
	cfg, err := Load(path)
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	p := cfg.PlatformByName("nvidia")
	if p == nil {
		t.Fatal("platform missing")
	}
	if !p.Disabled {
		t.Fatal("platform with an empty key should be disabled")
	}
	if !strings.Contains(p.DisabledReason, "WHALEGATE_TEST_MISSING_KEY") {
		t.Fatalf("reason does not name the variable: %q", p.DisabledReason)
	}
	// The hint must be scoped: naming another platform's variable sends the
	// user off to set the wrong thing.
	if strings.Contains(p.DisabledReason, "WHALEGATE_TEST_OTHER_KEY") {
		t.Fatalf("reason leaks another platform's variable: %q", p.DisabledReason)
	}
}

// When the variable is present the reason must stay clean.
func TestLoadNoEnvHintWhenSet(t *testing.T) {
	t.Setenv("WHALEGATE_TEST_PRESENT_KEY", "sk-x")
	dir := testutil.TempDir(t)
	path := filepath.Join(dir, "config.yaml")
	body := `
platforms:
  - name: p
    type: openai_chat
    base_url: https://example.invalid/v1
    api_key: ${WHALEGATE_TEST_PRESENT_KEY}
    keys: [local]
`
	if err := os.WriteFile(path, []byte(body), 0o644); err != nil {
		t.Fatal(err)
	}
	cfg, err := Load(path)
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	p := cfg.PlatformByName("p")
	if p.Disabled {
		t.Fatalf("platform should be usable, reason=%q", p.DisabledReason)
	}
	if len(cfg.UnresolvedEnv) != 0 {
		t.Fatalf("UnresolvedEnv = %v, want empty", cfg.UnresolvedEnv)
	}
}

func TestEmptyEnvRefsIsSortedAndDeduped(t *testing.T) {
	os.Unsetenv("WG_T_A")
	os.Unsetenv("WG_T_B")
	got := emptyEnvRefs("${WG_T_B} ${WG_T_A} ${WG_T_B}")
	want := []string{"WG_T_A", "WG_T_B"}
	if len(got) != len(want) {
		t.Fatalf("got %v, want %v", got, want)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("got %v, want %v", got, want)
		}
	}
}
