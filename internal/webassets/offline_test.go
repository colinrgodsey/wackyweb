package webassets

import (
	"io/fs"
	"regexp"
	"strings"
	"testing"
)

// TestOfflineAssetAudit verifies that every embedded frontend asset is strictly local:
// no CDN references, no external URLs, no inline scripts/styles/handlers (required by
// strict CSP), and mobile viewport metadata is present.
func TestOfflineAssetAudit(t *testing.T) {
	forbiddenPatterns := []*regexp.Regexp{
		regexp.MustCompile(`(?i)https?://`),
		regexp.MustCompile(`(?i)src\s*=\s*["']\s*//`),
		regexp.MustCompile(`(?i)href\s*=\s*["']\s*//`),
		regexp.MustCompile(`(?i)@import\b`),
		regexp.MustCompile(`(?i)\burl\s*\(\s*["']?\s*(https?:|//)`),
		regexp.MustCompile(`(?i)(googleapis|gstatic|cdnjs|jsdelivr|unpkg|analytics|googletagmanager)`),
	}

	var count int
	err := fs.WalkDir(static, ".", func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() {
			return nil
		}
		count++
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
			if !strings.Contains(text, `<meta name="viewport" content="width=device-width, initial-scale=1">`) {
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
				if !regexp.MustCompile(`href\s*=\s*"/[^/"]+"`).MatchString(m) {
					t.Errorf("index.html <link> must reference a local asset, got %q", m)
				}
			}
		}
		return nil
	})
	if err != nil {
		t.Fatalf("walk embedded static assets: %v", err)
	}
	if count < 3 {
		t.Fatalf("expected at least 3 embedded assets (html/css/js), found %d", count)
	}
}
