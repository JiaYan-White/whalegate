//go:build windows

package main

import (
	"log/slog"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
)

// openInBrowser starts the platform's default handler for rawURL without
// flashing a console window.
func openInBrowser(rawURL string, log *slog.Logger) {
	cmd := exec.Command("rundll32", "url.dll,FileProtocolHandler", rawURL)
	cmd.SysProcAttr = &syscall.SysProcAttr{HideWindow: true}
	if err := cmd.Start(); err != nil {
		log.Warn("could not open a browser", "url", rawURL, "err", err)
	}
}

// fileURL renders a local path as a file:// URL usable by a browser.
func fileURL(path string) string {
	return "file:///" + strings.TrimPrefix(filepath.ToSlash(path), "/")
}
