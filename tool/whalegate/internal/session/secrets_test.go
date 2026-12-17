package session

import (
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"whalegate/internal/testutil"
)

func openTestVault(t *testing.T) *Vault {
	t.Helper()
	v, err := OpenVault(testutil.TempDir(t), NewSealer())
	if err != nil {
		t.Fatalf("OpenVault: %v", err)
	}
	return v
}

func TestSecretRoundTrip(t *testing.T) {
	v := openTestVault(t)

	if v.HasSecret("openrouter", "main") {
		t.Fatal("HasSecret on an empty vault = true, want false")
	}
	if _, err := v.LoadSecret("openrouter", "main"); err != ErrNoSecret {
		t.Fatalf("LoadSecret before save: err = %v, want ErrNoSecret", err)
	}

	if err := v.SaveSecret("openrouter", "main", "sk-or-v1-abc"); err != nil {
		t.Fatalf("SaveSecret: %v", err)
	}
	got, err := v.LoadSecret("openrouter", "main")
	if err != nil || got != "sk-or-v1-abc" {
		t.Fatalf("LoadSecret = %q, %v; want the saved value", got, err)
	}
	if !v.HasSecret("openrouter", "main") {
		t.Fatal("HasSecret after save = false")
	}

	// Overwriting is how the console rotates a key.
	if err := v.SaveSecret("openrouter", "main", "sk-or-v1-new"); err != nil {
		t.Fatalf("SaveSecret (overwrite): %v", err)
	}
	if got, _ := v.LoadSecret("openrouter", "main"); got != "sk-or-v1-new" {
		t.Fatalf("after overwrite = %q, want sk-or-v1-new", got)
	}

	if err := v.DeleteSecret("openrouter", "main"); err != nil {
		t.Fatalf("DeleteSecret: %v", err)
	}
	if v.HasSecret("openrouter", "main") {
		t.Fatal("HasSecret after delete = true")
	}
	// Deleting what is not there is not an error: the console may retry.
	if err := v.DeleteSecret("openrouter", "main"); err != nil {
		t.Fatalf("second DeleteSecret: %v", err)
	}
}

func TestSecretSurvivesReopen(t *testing.T) {
	dir := testutil.TempDir(t)
	v, err := OpenVault(dir, NewSealer())
	if err != nil {
		t.Fatalf("OpenVault: %v", err)
	}
	if err := v.SaveSecret("nvidia", "main", "nvapi-123"); err != nil {
		t.Fatalf("SaveSecret: %v", err)
	}

	again, err := OpenVault(dir, NewSealer())
	if err != nil {
		t.Fatalf("reopen: %v", err)
	}
	if got, err := again.LoadSecret("nvidia", "main"); err != nil || got != "nvapi-123" {
		t.Fatalf("after reopen = %q, %v; want nvapi-123", got, err)
	}
}

func TestSecretFileIsNotPlaintext(t *testing.T) {
	if runtime.GOOS != "windows" {
		t.Skip("DPAPI is Windows-only; the non-Windows sealer is a documented plaintext fallback")
	}
	dir := testutil.TempDir(t)
	v, err := OpenVault(dir, NewSealer())
	if err != nil {
		t.Fatalf("OpenVault: %v", err)
	}
	const secret = "sk-super-secret-value"
	if err := v.SaveSecret("openrouter", "main", secret); err != nil {
		t.Fatalf("SaveSecret: %v", err)
	}

	raw, err := os.ReadFile(filepath.Join(dir, "secrets", "openrouter.json"))
	if err != nil {
		t.Fatalf("read secrets file: %v", err)
	}
	if strings.Contains(string(raw), secret) {
		t.Fatalf("secret appears in plaintext on disk: %s", raw)
	}
}

func TestSecretFileMode(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("POSIX mode bits are not meaningful on Windows")
	}
	dir := testutil.TempDir(t)
	v, err := OpenVault(dir, NewSealer())
	if err != nil {
		t.Fatalf("OpenVault: %v", err)
	}
	if err := v.SaveSecret("nvidia", "main", "x"); err != nil {
		t.Fatalf("SaveSecret: %v", err)
	}
	info, err := os.Stat(filepath.Join(dir, "secrets", "nvidia.json"))
	if err != nil {
		t.Fatalf("stat: %v", err)
	}
	if perm := info.Mode().Perm(); perm != 0o600 {
		t.Fatalf("mode = %o, want 600", perm)
	}
}

func TestListSecrets(t *testing.T) {
	v := openTestVault(t)

	refs, err := v.ListSecrets()
	if err != nil {
		t.Fatalf("ListSecrets (empty): %v", err)
	}
	if len(refs) != 0 {
		t.Fatalf("ListSecrets on empty vault = %d refs, want 0", len(refs))
	}

	if err := v.SaveSecret("openrouter", "main", "a"); err != nil {
		t.Fatal(err)
	}
	if err := v.SaveSecret("nvidia", "work", "b"); err != nil {
		t.Fatal(err)
	}
	refs, err = v.ListSecrets()
	if err != nil {
		t.Fatalf("ListSecrets: %v", err)
	}
	if len(refs) != 2 {
		t.Fatalf("ListSecrets = %d refs, want 2", len(refs))
	}
	seen := map[string]string{}
	for _, r := range refs {
		seen[r.Platform] = r.Name
		if r.UpdatedAt.IsZero() {
			t.Errorf("ref %s/%s has zero UpdatedAt", r.Platform, r.Name)
		}
	}
	if seen["openrouter"] != "main" || seen["nvidia"] != "work" {
		t.Fatalf("ListSecrets names = %+v", seen)
	}
}

func TestListSecretsMissingFileIsEmpty(t *testing.T) {
	v := openTestVault(t)
	// No secrets file has ever been written; this must not be an error.
	if _, err := v.ListSecrets(); err != nil {
		t.Fatalf("ListSecrets with no file: %v", err)
	}
}

func TestSecretPlatformNameIsSanitized(t *testing.T) {
	dir := testutil.TempDir(t)
	v, err := OpenVault(dir, NewSealer())
	if err != nil {
		t.Fatalf("OpenVault: %v", err)
	}
	// A platform name from a config file must not escape the secrets directory.
	if err := v.SaveSecret("../escape", "main", "x"); err != nil {
		t.Fatalf("SaveSecret: %v", err)
	}
	entries, err := os.ReadDir(filepath.Join(dir, "secrets"))
	if err != nil {
		t.Fatalf("read secrets dir: %v", err)
	}
	if len(entries) != 1 {
		t.Fatalf("secrets dir holds %d files, want 1", len(entries))
	}
	// The two dots and the slash each became "_", so the entry is
	// "___escape.json" and the round trip still finds it under the same name.
	if got := entries[0].Name(); got != "___escape.json" {
		t.Fatalf("sanitized name = %q, want ___escape.json", got)
	}
	if got, err := v.LoadSecret("../escape", "main"); err != nil || got != "x" {
		t.Fatalf("LoadSecret = %q, %v; want the saved value", got, err)
	}
	if _, err := os.Stat(filepath.Join(dir, "escape.json")); err == nil {
		t.Fatal("secret written outside the secrets directory")
	}
}

// SaveSecret writes through a temp file and renames, so a crash cannot truncate
// every key for a platform. The temp file must not survive the call.
func TestSecretWriteLeavesNoTempFile(t *testing.T) {
	v := openTestVault(t)
	if err := v.SaveSecret("openrouter", "main", "sk-or-v1-abc"); err != nil {
		t.Fatalf("SaveSecret: %v", err)
	}
	matches, err := filepath.Glob(filepath.Join(v.dir, "secrets", "*.tmp"))
	if err != nil {
		t.Fatalf("glob: %v", err)
	}
	if len(matches) != 0 {
		t.Fatalf("temp files left behind: %v", matches)
	}
}
