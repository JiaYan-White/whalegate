// Package launcher opens the user's own browser for login and reads the session
// back out of it over the Chrome DevTools Protocol.
//
// Why borrow the real browser instead of embedding one:
//
//   - The login survives a gateway restart for free, because the cookies live in
//     a dedicated --user-data-dir that Chrome keeps on disk.
//   - CDP hands back HttpOnly cookies, which page JavaScript cannot read.
//   - Chrome 127+ App-Bound Encryption does not apply, because we read through
//     the browser's own process rather than decrypting its cookie database.
//   - A platform that changes its login flow needs no code change: it is just a
//     web page in a real browser.
//
// We never store the browser profile; it is a scratch directory under the app
// data dir, deleted once the cookies have been sealed into the vault.
package launcher

import (
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
)

// Browser is one installed Chromium-based browser.
type Browser struct {
	// Name is "chrome" or "edge".
	Name string
	// Path is the absolute executable path.
	Path string
}

// ErrNoBrowser means neither Chrome nor Edge was found.
var ErrNoBrowser = errors.New("launcher: neither Chrome nor Edge was found; install one of them")

// candidates lists the standard Chromium install locations, in preference order:
// Chrome first (the user's own login profile is usually there), then Edge, which
// every Windows install ships.
func candidates() []Browser {
	switch runtime.GOOS {
	case "windows":
		local := os.Getenv("LOCALAPPDATA")
		prog := os.Getenv("ProgramFiles")
		prog86 := os.Getenv("ProgramFiles(x86)")
		var out []Browser
		add := func(name, path string) {
			if path == "" {
				return
			}
			if st, err := os.Stat(path); err == nil && !st.IsDir() {
				out = append(out, Browser{Name: name, Path: path})
			}
		}
		add("chrome", filepath.Join(prog, `Google\Chrome\Application\chrome.exe`))
		add("chrome", filepath.Join(prog86, `Google\Chrome\Application\chrome.exe`))
		add("chrome", filepath.Join(local, `Google\Chrome\Application\chrome.exe`))
		add("edge", filepath.Join(prog86, `Microsoft\Edge\Application\msedge.exe`))
		add("edge", filepath.Join(prog, `Microsoft\Edge\Application\msedge.exe`))
		return out
	default:
		var out []Browser
		for _, name := range []string{"google-chrome", "chromium", "chromium-browser", "microsoft-edge"} {
			if p, err := exec.LookPath(name); err == nil {
				out = append(out, Browser{Name: name, Path: p})
			}
		}
		return out
	}
}

// Detect returns the installed browsers, best first.
func Detect() []Browser { return candidates() }

// Pick returns the preferred browser, or ErrNoBrowser.
func Pick() (Browser, error) {
	list := candidates()
	if len(list) == 0 {
		return Browser{}, ErrNoBrowser
	}
	return list[0], nil
}

// Find returns the browser with the given name, falling back to the preferred
// one when name is empty or not installed.
func Find(name string) (Browser, error) {
	list := candidates()
	if len(list) == 0 {
		return Browser{}, ErrNoBrowser
	}
	if name != "" {
		for _, b := range list {
			if strings.EqualFold(b.Name, name) {
				return b, nil
			}
		}
	}
	return list[0], nil
}
