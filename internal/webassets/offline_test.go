package webassets

import (
	"io/fs"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
)

// TestOfflineAssetAudit verifies that every embedded frontend asset is strictly local:
// no CDN references, no external URLs, no inline scripts/styles/handlers (required by
// strict CSP), mobile viewport metadata is present, and all PWA assets are embedded.
func TestOfflineAssetAudit(t *testing.T) {
	forbiddenPatterns := []*regexp.Regexp{
		regexp.MustCompile(`(?i)https?://`),
		regexp.MustCompile(`(?i)src\s*=\s*["']\s*//`),
		regexp.MustCompile(`(?i)href\s*=\s*["']\s*//`),
		regexp.MustCompile(`(?i)@import\b`),
		regexp.MustCompile(`(?i)\burl\s*\(\s*["']?\s*(https?:|//)`),
		regexp.MustCompile(`(?i)(googleapis|gstatic|cdnjs|jsdelivr|unpkg|analytics|googletagmanager)`),
	}

	requiredFiles := map[string]bool{
		"index.html":                  false,
		"style.css":                   false,
		"app.js":                      false,
		"sw.js":                       false,
		"icons/icon-192.png":          false,
		"icons/icon-512.png":          false,
		"icons/icon-512-maskable.png": false,
		"icons/apple-touch-icon.png":  false,
	}

	err := fs.WalkDir(static, ".", func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() {
			return nil
		}
		if _, ok := requiredFiles[path]; ok {
			requiredFiles[path] = true
		}

		// Binary image assets do not get text-pattern scanned; verify non-empty PNG header.
		if strings.EqualFold(filepath.Ext(path), ".png") {
			b, err := fs.ReadFile(static, path)
			if err != nil {
				return err
			}
			if len(b) < 8 || string(b[:8]) != "\x89PNG\r\n\x1a\n" {
				t.Errorf("%s is not a valid embedded PNG", path)
			}
			return nil
		}

		b, err := fs.ReadFile(static, path)
		if err != nil {
			return err
		}
		text := string(b)
		for _, re := range forbiddenPatterns {
			// Permit the scheme-prefix check in app.js that validates operator-configured
			// external links before rendering <a href> (never fetched or loaded by the page).
			if path == "app.js" && re.String() == `(?i)https?://` {
				for _, line := range strings.Split(text, "\n") {
					if !re.MatchString(line) {
						continue
					}
					if strings.Contains(line, `startsWith("http://")`) || strings.Contains(line, `startsWith("https://")`) {
						continue
					}
					t.Errorf("%s contains external URL reference: %q", path, strings.TrimSpace(line))
				}
				continue
			}
			if loc := re.FindString(text); loc != "" {
				t.Errorf("%s matched forbidden external asset pattern %q: %q", path, re.String(), loc)
			}
		}

		if path == "index.html" {
			if !strings.Contains(text, `name="viewport"`) || !strings.Contains(text, `width=device-width, initial-scale=1`) {
				t.Errorf("index.html missing mobile viewport meta tag")
			}
			if regexp.MustCompile(`(?i)\bon[a-z]+\s*=`).MatchString(text) {
				t.Errorf("index.html contains inline event handler (violates CSP)")
			}
			if regexp.MustCompile(`(?i)\bstyle\s*=`).MatchString(text) {
				t.Errorf("index.html contains inline style attribute (violates CSP)")
			}
			// Every <script> must load a local /... path with an empty body.
			for _, m := range regexp.MustCompile(`(?is)<script([^>]*)>(.*?)</script>`).FindAllStringSubmatch(text, -1) {
				attrs, body := m[1], strings.TrimSpace(m[2])
				if body != "" {
					t.Errorf("index.html contains inline <script> body (violates CSP)")
				}
				if !regexp.MustCompile(`src\s*=\s*"/[^/"]+"`).MatchString(attrs) {
					t.Errorf("index.html <script> must reference a local asset, got %q", attrs)
				}
			}
			for _, m := range regexp.MustCompile(`(?i)<link\b[^>]*>`).FindAllString(text, -1) {
				if !regexp.MustCompile(`href\s*=\s*"/[^/][^"]*"`).MatchString(m) {
					t.Errorf("index.html <link> must reference a local asset, got %q", m)
				}
			}
		}
		return nil
	})
	if err != nil {
		t.Fatalf("walk embedded static assets: %v", err)
	}
	for name, seen := range requiredFiles {
		if !seen {
			t.Errorf("missing required embedded static asset %q", name)
		}
	}
}
