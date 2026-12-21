// Package webassets embeds the frontend (plain HTML, CSS, and vanilla JS — no framework,
// no build step, no CDN) directly into the binary, so wacky-web serves it with no
// internet access and no files to ship alongside the executable.
package webassets

import (
	"embed"
	"io/fs"
	"net/http"
)

//go:embed static/*
var raw embed.FS

var static = mustSub(raw, "static")

func mustSub(f embed.FS, dir string) fs.FS {
	sub, err := fs.Sub(f, dir)
	if err != nil {
		panic(err) // unreachable: "static" is embedded above in this same package
	}
	return sub
}

// Handler serves the embedded static assets, including index.html at "/".
func Handler() http.Handler {
	return http.FileServerFS(static)
}
