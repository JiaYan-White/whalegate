// Package webui serves the console's user interface from the binary itself.
//
// The UI is embedded rather than shipped as loose files, so the product is one
// executable: there is no install step, no "assets folder missing" failure, and no
// version skew between the binary and the page it serves.
package webui

import (
	"embed"
	"io/fs"
	"net/http"
)

//go:embed assets
var assets embed.FS

// Handler serves the console page and its static assets under /console/.
func Handler() http.Handler {
	sub, err := fs.Sub(assets, "assets")
	if err != nil {
		// A missing embed is a build-time mistake, not a runtime condition; an
		// empty handler keeps the binary honest rather than panicking at startup.
		return http.NotFoundHandler()
	}
	files := http.FileServer(http.FS(sub))
	return http.StripPrefix("/console/", files)
}

// IndexURL is the address a console window opens.
func IndexURL(listen string) string { return "http://" + listen + "/console/" }
