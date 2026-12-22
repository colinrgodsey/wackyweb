// Package webassets embeds the frontend (plain HTML, CSS, vanilla JS, service worker,
// and generated generic icons — no framework, no build step, no CDN) directly into the
// binary, so wacky-web serves it with no internet access and no files to ship alongside
// the executable.
package webassets

import (
	"bytes"
	"crypto/sha256"
	"embed"
	"encoding/hex"
	"io/fs"
	"net/http"
	"runtime/debug"
	"strings"
	"time"
)

// BuildVersion may be set at link time via:
//
//	-ldflags "-X github.com/colinrgodsey/wackyweb/internal/webassets.BuildVersion=<sha>"
//
// When empty, BuildHash falls back to VCS revision metadata from debug.ReadBuildInfo
// (if present) combined with a content hash of every embedded static asset.
var BuildVersion = ""

const swBuildHashPlaceholder = "__BUILD_HASH__"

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

func effectiveBuildVersion() string {
	if v := strings.TrimSpace(BuildVersion); v != "" {
		return v
	}
	info, ok := debug.ReadBuildInfo()
	if !ok {
		return ""
	}
	var rev, modified string
	for _, s := range info.Settings {
		switch s.Key {
		case "vcs.revision":
			rev = s.Value
		case "vcs.modified":
			modified = s.Value
		}
	}
	if rev == "" {
		return ""
	}
	if modified == "true" {
		return rev + "-dirty"
	}
	return rev
}

// ComputeBuildHash returns a deterministic 12-character lowercase hex digest over
// version and every regular file in fsys, so any deploy with a new commit or changed
// frontend asset produces a distinct service-worker cache key.
func ComputeBuildHash(fsys fs.FS, version string) string {
	h := sha256.New()
	_, _ = h.Write([]byte("version:" + strings.TrimSpace(version) + "\x00"))
	err := fs.WalkDir(fsys, ".", func(path string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return err
		}
		data, err := fs.ReadFile(fsys, path)
		if err != nil {
			return err
		}
		_, _ = h.Write([]byte(path))
		_, _ = h.Write([]byte{0})
		_, _ = h.Write(data)
		_, _ = h.Write([]byte{0})
		return nil
	})
	if err != nil {
		panic(err)
	}
	sum := h.Sum(nil)
	return hex.EncodeToString(sum[:6])
}

// BuildHash returns the current build's 12-character hex asset/commit digest.
func BuildHash() string {
	return ComputeBuildHash(static, effectiveBuildVersion())
}

func sanitizeBuildHash(raw string) string {
	var b strings.Builder
	for _, r := range raw {
		if (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') || (r >= '0' && r <= '9') || r == '-' || r == '_' || r == '.' {
			b.WriteRune(r)
			if b.Len() >= 40 {
				break
			}
		}
	}
	if b.Len() == 0 {
		return ComputeBuildHash(static, "")
	}
	return b.String()
}

// Handler serves the embedded static assets with the current build hash injected into
// /sw.js (as CACHE_NAME = "wackyweb-shell-<hash>") and index.html asset URLs (?v=<hash>),
// with Cache-Control: no-cache on the shell entrypoints so deploys propagate immediately.
func Handler() http.Handler {
	return HandlerWithHash(BuildHash())
}

// HandlerWithHash serves the embedded static assets using an explicit build hash.
func HandlerWithHash(buildHash string) http.Handler {
	return handlerForFS(static, buildHash)
}

func handlerForFS(fsys fs.FS, buildHash string) http.Handler {
	hash := sanitizeBuildHash(buildHash)

	swRaw, err := fs.ReadFile(fsys, "sw.js")
	if err != nil {
		panic("webassets: missing embedded sw.js: " + err.Error())
	}
	if !bytes.Contains(swRaw, []byte(swBuildHashPlaceholder)) {
		panic("webassets: sw.js missing " + swBuildHashPlaceholder + " placeholder")
	}
	swBody := bytes.ReplaceAll(swRaw, []byte(swBuildHashPlaceholder), []byte(hash))

	indexRaw, err := fs.ReadFile(fsys, "index.html")
	if err != nil {
		panic("webassets: missing embedded index.html: " + err.Error())
	}
	indexBody := bytes.ReplaceAll(indexRaw, []byte(`href="/style.css"`), []byte(`href="/style.css?v=`+hash+`"`))
	indexBody = bytes.ReplaceAll(indexBody, []byte(`src="/app.js"`), []byte(`src="/app.js?v=`+hash+`"`))

	fsHandler := http.FileServerFS(fsys)
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/sw.js":
			if r.Method == http.MethodGet || r.Method == http.MethodHead {
				w.Header().Set("Content-Type", "text/javascript; charset=utf-8")
				w.Header().Set("Cache-Control", "no-cache")
				w.Header().Set("Service-Worker-Allowed", "/")
				http.ServeContent(w, r, "sw.js", time.Time{}, bytes.NewReader(swBody))
				return
			}
		case "/":
			if r.Method == http.MethodGet || r.Method == http.MethodHead {
				w.Header().Set("Content-Type", "text/html; charset=utf-8")
				w.Header().Set("Cache-Control", "no-cache")
				http.ServeContent(w, r, "index.html", time.Time{}, bytes.NewReader(indexBody))
				return
			}
		case "/app.js", "/style.css":
			w.Header().Set("Cache-Control", "no-cache")
		}
		fsHandler.ServeHTTP(w, r)
	})
}
