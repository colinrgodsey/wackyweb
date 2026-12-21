// Package webassets embeds the frontend (plain HTML, CSS, vanilla JS, service worker,
// and generated generic icons — no framework, no build step, no CDN) directly into the
// binary, so wacky-web serves it with no internet access and no files to ship alongside
// the executable.
package webassets

import (
	"embed"
	"io/fs"
	"net/http"
)

//go:embed static
var raw embed.FS

var static = mustSub(raw, "static")

func mustSub(f embed.FS, dir string) fs.FS {
	sub, err := fs.Sub(f, dir)
	if err != nil {
		panic(err) // unreachable: "static" is embedded above in this same package
	}
	return sub
}

// Handler serves the embedded static assets, including index.html at "/" and sw.js with
// no-cache semantics so updates propagate cleanly.
func Handler() http.Handler {
	fsHandler := http.FileServerFS(static)
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/sw.js" {
			w.Header().Set("Cache-Control", "no-cache")
			w.Header().Set("Service-Worker-Allowed", "/")
		}
		fsHandler.ServeHTTP(w, r)
	})
}
