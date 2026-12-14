package launcher

import (
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"time"
)

// jsonUnmarshal is a thin wrapper so login.go does not import encoding/json
// twice under a different alias than cdp.go.
func jsonUnmarshal(b []byte, v any) error { return json.Unmarshal(b, v) }

// closeBrowser asks the browser to exit, then forces it if it lingers.
//
// A graceful close matters: Chrome flushes its cookie database on shutdown, and
// killing it outright can leave the profile locked for the deletion step.
func closeBrowser(cmd *exec.Cmd) {
	if cmd == nil || cmd.Process == nil {
		return
	}
	if runtime.GOOS == "windows" {
		// /T kills the whole process tree: Chrome spawns a browser process plus
		// one renderer per tab, and only the tree holds the profile.
		kill := exec.Command("taskkill", "/F", "/T", "/PID", itoa(cmd.Process.Pid))
		detach(kill)
		_ = kill.Run()
	} else {
		_ = cmd.Process.Kill()
	}
	_, _ = cmd.Process.Wait()
}

// removeProfile deletes the scratch browser profile, retrying briefly because
// Windows keeps handles open for a moment after the process exits.
func removeProfile(dir string) {
	for i := 0; i < 10; i++ {
		if err := os.RemoveAll(dir); err == nil {
			return
		}
		time.Sleep(200 * time.Millisecond)
	}
	// Leaving one stale directory behind is harmless; the cookies it may hold
	// are scoped to a profile that is never launched again.
	_ = filepath.Clean(dir)
}

func itoa(n int) string {
	if n == 0 {
		return "0"
	}
	neg := n < 0
	if neg {
		n = -n
	}
	var buf [20]byte
	i := len(buf)
	for n > 0 {
		i--
		buf[i] = byte('0' + n%10)
		n /= 10
	}
	if neg {
		i--
		buf[i] = '-'
	}
	return string(buf[i:])
}
