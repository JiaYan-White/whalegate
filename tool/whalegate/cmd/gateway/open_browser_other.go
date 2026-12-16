//go:build !windows

package main

import (
	"log/slog"
	"net/url"
	"os/exec"
	"runtime"
)

// openInBrowser starts the platform's default handler for rawURL.
func openInBrowser(rawURL string, log *slog.Logger) {
	opener := "xdg-open"
	if runtime.GOOS == "darwin" {
		opener = "open"
	}
	if err := exec.Command(opener, rawURL).Start(); err != nil {
		log.Warn("could not open a browser", "url", rawURL, "err", err)
	}
}

// fileURL renders a local path as a file:// URL usable by a browser.
func fileURL(path string) string {
	return (&url.URL{Scheme: "file", Path: path}).String()
}
