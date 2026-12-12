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
)

// Version is set at build time (-ldflags "-X whalegate/internal/gateway.Version=...").
// The console shows it so a user can tell which build they are running.
var Version = "dev"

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
	candidates := []string{}
	if s.cfg.SessionDir != "" {
		candidates = append(candidates, s.cfg.SessionDir)
	} else {
		if base, err := os.UserConfigDir(); err == nil {
			candidates = append(candidates, filepath.Join(base, "whalegate"))
		}
		if home, err := os.UserHomeDir(); err == nil {
			candidates = append(candidates, filepath.Join(home, ".whalegate"))
		}
		// Last resort: beside the executable, which is also where the config
		// usually lives. A locked-down, roaming or sandboxed profile can deny
		// every per-user location above, and the process must still be able to
		// store a key rather than failing outright.
		if exe, err := os.Executable(); err == nil {
			candidates = append(candidates, filepath.Join(filepath.Dir(exe), ".whalegate"))
		}
	}
	var lastErr error
	for _, dir := range candidates {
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
