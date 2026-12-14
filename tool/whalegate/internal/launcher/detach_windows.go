//go:build windows

package launcher

import (
	"os/exec"
	"syscall"
)

// detach starts the child in its own process group with no console window, so
// the browser is independent of the gateway process and does not flash a console.
//
// CREATE_NEW_PROCESS_GROUP (0x200) plus HideWindow covers the two Windows
// failure modes: a browser killed when the parent's job object closes, and a
// console window popping up behind the app window.
func detach(cmd *exec.Cmd) {
	if cmd.SysProcAttr == nil {
		cmd.SysProcAttr = &syscall.SysProcAttr{}
	}
	cmd.SysProcAttr.CreationFlags |= 0x00000200 // CREATE_NEW_PROCESS_GROUP
	cmd.SysProcAttr.HideWindow = true
}
