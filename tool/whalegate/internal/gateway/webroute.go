package gateway

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"whalegate/internal/config"
	"whalegate/internal/logbuf"
	"whalegate/internal/session"
	"whalegate/internal/upstream"
	"whalegate/internal/upstream/web"
	"whalegate/internal/upstream/workbuddy"
)

// Version is set at build time (-ldflags "-X whalegate/internal/gateway.Version=...").
// The console shows it so a user can tell which build they are running.
var Version = "0.4.2"

// buildWebAdapter builds an adapter for a recipe-driven web platform.
//
// The recipe is looked up by the platform's type name, so adding a platform is a
// config entry plus a recipe rather than a new adapter implementation.
func (s *Server) buildWebAdapter(p *config.Platform, doer upstream.HTTPDoer) (upstream.Adapter, error) {
	recipe, ok := web.Known(p.Type)
	if !ok {
		return nil, fmt.Errorf(
			"gateway: platform %q has unknown type %q (web recipes: %s)",
			p.Name, p.Type, strings.Join(web.KnownNames(), ", "))
	}
	if recipe.Dedicated != "" {
		return nil, fmt.Errorf(
			"gateway: platform %q type %q is handled by the dedicated %s adapter, not the recipe engine",
			p.Name, p.Type, recipe.Dedicated)
	}
	// A web platform's base URL is the origin for its recipe paths. Without one,
	// derive it from the recipe's login URL so the config stays terse.
	base := p.BaseURL
	if base == "" {
		base = originOf(recipe.LoginURL)
	}
	if base == "" {
		return nil, fmt.Errorf("gateway: platform %q needs a base_url", p.Name)
	}
	return web.NewAdapter(p.Name, base, doer, recipe, s.vault, p.Headers), nil
}

// buildWorkBuddyAdapter builds the native WorkBuddy adapter. OAuth/chat settings
// and the ACP fallback live here; login metadata stays in the web recipe registry
// so the console can fall back to browser cookie capture.
func (s *Server) buildWorkBuddyAdapter(p *config.Platform, doer upstream.HTTPDoer) (upstream.Adapter, error) {
	// BaseURL may be empty: the adapter resolves it from X-Whalegate-Realm so a
	// global account is not silently sent to the mainland host. The browser
	// fallback follows the same resolved origin through LoginStartURL.
	//
	// Optional workspace routing: a team account may need conversations filed
	// under a project. It is adapter configuration, never a header sent upstream.
	projectID := headerValue(p.Headers, "X-Whalegate-Project-Id")
	defaultModel := headerValue(p.Headers, "X-Whalegate-Model")
	return workbuddy.NewAdapter(p.Name, p.BaseURL, doer, s.vault, p.Headers, projectID, defaultModel), nil
}

// headerValue reads a config header case-insensitively.
func headerValue(headers map[string]string, name string) string {
	for k, v := range headers {
		if strings.EqualFold(k, name) {
			return strings.TrimSpace(v)
		}
	}
	return ""
}

// originOf reduces an absolute URL to scheme://host.
func originOf(raw string) string {
	i := strings.Index(raw, "://")
	if i < 0 {
		return raw
	}
	rest := raw[i+3:]
	if j := strings.IndexByte(rest, '/'); j >= 0 {
		return raw[:i+3] + rest[:j]
	}
	return raw
}

// sessionDirCandidates lists the directories the session store may live in,
// most preferred first. An explicit session_dir wins; otherwise the per-user
// locations are tried in order, ending beside the executable so a locked-down,
// roaming or sandboxed profile can still store a credential rather than failing
// outright. openVault and the local-token store share this list so both end up
// in the same directory (tokens.json beside secrets/).
func sessionDirCandidates(explicit string) []string {
	if explicit != "" {
		return []string{explicit}
	}
	var out []string
	if base, err := os.UserConfigDir(); err == nil {
		out = append(out, filepath.Join(base, "whalegate"))
	}
	if home, err := os.UserHomeDir(); err == nil {
		out = append(out, filepath.Join(home, ".whalegate"))
	}
	if exe, err := os.Executable(); err == nil {
		out = append(out, filepath.Join(filepath.Dir(exe), ".whalegate"))
	}
	return out
}

// prepareDir creates dir and proves a file can actually be written inside it.
//
// MkdirAll succeeding is not proof of writability: a sandboxed, roaming or
// ACL-restricted profile can allow creating a directory and still refuse every
// file inside it. Without this probe the gateway would settle on such a
// directory and then fail on the first credential or token save, which is the
// confusing failure this fallback chain exists to avoid.
func prepareDir(dir string) error {
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	f, err := os.CreateTemp(dir, ".whalegate-probe-*")
	if err != nil {
		return err
	}
	name := f.Name()
	if cerr := f.Close(); cerr != nil {
		os.Remove(name)
		return cerr
	}
	if err := os.Remove(name); err != nil {
		return err
	}
	return nil
}

// openVault prepares the encrypted cookie store.
//
// The default location is per-user application data, not the working directory:
// the store holds credentials, so it must not sit next to a config file the user
// might commit or share.
func (s *Server) openVault() error {
	needVault := false
	for _, p := range s.cfg.Platforms {
		// A web platform keeps its cookies here; an API-key platform may have
		// its key pasted into the console, which stores it in the same encrypted
		// vault. Only a purely credential-free config needs no vault at all.
		if p.IsWebSession() || !p.Anonymous {
			needVault = true
			break
		}
	}
	if !needVault {
		return nil
	}
	// An explicit session_dir wins; otherwise try the usual per-user locations
	// in order. A machine where %AppData% is read-only (locked-down or roaming
	// profile) must still be able to store a key, so the last candidate sits
	// beside the config file rather than failing outright.
	candidates := sessionDirCandidates(s.cfg.SessionDir)
	var lastErr error
	for _, dir := range candidates {
		if err := prepareDir(dir); err != nil {
			lastErr = err
			continue
		}
		vault, err := session.OpenVault(dir, session.NewSealer())
		if err != nil {
			lastErr = err
			continue
		}
		s.vault = vault
		s.cfg.SessionDir = dir
		s.log.Info("session store ready", "dir", dir, "sealer", vault.SealerName())
		return nil
	}
	return fmt.Errorf("gateway: no writable session store in %d locations: %w", len(candidates), lastErr)
}

// Vault exposes the cookie store (nil when no web platform is configured).
func (s *Server) Vault() *session.Vault { return s.vault }

// Config exposes the loaded config (read-only).
func (s *Server) Config() *config.Config { return s.cfg }

// Logs exposes the in-memory log ring for the console.
func (s *Server) Logs() *logbuf.Buffer { return s.logbuf }
