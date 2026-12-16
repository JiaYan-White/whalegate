package launcher

import (
	"fmt"
	"os/exec"
	"runtime"
)

// OpenURL asks the operating system to open raw in the user's default browser.
// It is used by the OAuth device flow, which needs a normal browser tab rather
// than the dedicated CDP profile launcher.Do controls.
//
// The URL is passed as a single argv element and never through a shell, so a
// query string cannot inject a command. The caller still validates the scheme.
func OpenURL(raw string) error {
	if raw == "" {
		return fmt.Errorf("launcher: empty URL")
	}
	var cmd *exec.Cmd
	switch runtime.GOOS {
	case "windows":
		cmd = exec.Command("rundll32", "url.dll,FileProtocolHandler", raw)
	case "darwin":
		cmd = exec.Command("open", raw)
	default:
		cmd = exec.Command("xdg-open", raw)
	}
	detach(cmd)
	if err := cmd.Start(); err != nil {
		return fmt.Errorf("launcher: open browser: %w", err)
	}
	// The helper exits immediately after handing the URL to the browser; do not
	// keep a zombie or a wait goroutine around for it.
	_ = cmd.Process.Release()
	return nil
}
