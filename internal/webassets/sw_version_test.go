package webassets

import (
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"testing/fstest"
)

func TestServiceWorkerContainsBuildHashAndDiffersBetweenBuilds(t *testing.T) {
	// 1. Default handler injects BuildHash() into /sw.js and index.html with no-cache headers.
	hash := BuildHash()
	if len(hash) != 12 {
		t.Fatalf("BuildHash() = %q (len %d), want 12-char hex digest", hash, len(hash))
	}

	srv := httptest.NewServer(Handler())
	defer srv.Close()

	swResp, err := http.Get(srv.URL + "/sw.js")
	if err != nil {
		t.Fatal(err)
	}
	swBytes, _ := io.ReadAll(swResp.Body)
	swResp.Body.Close()
	if swResp.StatusCode != http.StatusOK {
		t.Fatalf("GET /sw.js = %d, want 200", swResp.StatusCode)
	}
	if got := swResp.Header.Get("Cache-Control"); got != "no-cache" {
		t.Fatalf("/sw.js Cache-Control = %q, want no-cache", got)
	}
	if got := swResp.Header.Get("Service-Worker-Allowed"); got != "/" {
		t.Fatalf("/sw.js Service-Worker-Allowed = %q, want /", got)
	}
	swBody := string(swBytes)
	wantCacheLine := `const CACHE_NAME = "wackyweb-shell-` + hash + `";`
	if !strings.Contains(swBody, wantCacheLine) {
		t.Fatalf("/sw.js missing %q", wantCacheLine)
	}
	if strings.Contains(swBody, swBuildHashPlaceholder) {
		t.Fatalf("/sw.js still contains unreplaced placeholder %q", swBuildHashPlaceholder)
	}
	if !strings.Contains(swBody, `cache: "reload"`) || !strings.Contains(swBody, `self.skipWaiting()`) {
		t.Fatalf("/sw.js must precache with cache:reload and call skipWaiting()")
	}
	if strings.Contains(swBody, "cached || networkFetch") {
		t.Fatalf("/sw.js must use network-first, not stale-while-revalidate")
	}

	// Served index.html appends ?v=<hash> to /style.css and /app.js and carries no-cache.
	idxResp, err := http.Get(srv.URL + "/")
	if err != nil {
		t.Fatal(err)
	}
	idxBytes, _ := io.ReadAll(idxResp.Body)
	idxResp.Body.Close()
	if idxResp.StatusCode != http.StatusOK {
		t.Fatalf("GET / = %d, want 200", idxResp.StatusCode)
	}
	if got := idxResp.Header.Get("Cache-Control"); got != "no-cache" {
		t.Fatalf("/ Cache-Control = %q, want no-cache", got)
	}
	idxBody := string(idxBytes)
	if !strings.Contains(idxBody, `href="/style.css?v=`+hash+`"`) {
		t.Fatalf("index.html missing versioned style.css URL for hash %q", hash)
	}
	if !strings.Contains(idxBody, `src="/app.js?v=`+hash+`"`) {
		t.Fatalf("index.html missing versioned app.js URL for hash %q", hash)
	}
	for _, assetPath := range []string{"/app.js?v=" + hash, "/style.css?v=" + hash} {
		ar, err := http.Get(srv.URL + assetPath)
		if err != nil {
			t.Fatal(err)
		}
		ar.Body.Close()
		if ar.StatusCode != http.StatusOK {
			t.Fatalf("GET %s = %d, want 200", assetPath, ar.StatusCode)
		}
		if got := ar.Header.Get("Cache-Control"); got != "no-cache" {
			t.Fatalf("GET %s Cache-Control = %q, want no-cache", assetPath, got)
		}
	}

	// 2. Two builds with different commit versions produce different hashes and sw.js bodies.
	h1 := ComputeBuildHash(static, "1111111111111111111111111111111111111111")
	h2 := ComputeBuildHash(static, "2222222222222222222222222222222222222222")
	if h1 == h2 {
		t.Fatalf("expected different hashes for different build versions, both = %q", h1)
	}
	body1 := fetchSW(t, HandlerWithHash(h1))
	body2 := fetchSW(t, HandlerWithHash(h2))
	if body1 == body2 {
		t.Fatalf("served sw.js did not differ between builds %q and %q", h1, h2)
	}
	if !strings.Contains(body1, "wackyweb-shell-"+h1) || !strings.Contains(body2, "wackyweb-shell-"+h2) {
		t.Fatalf("served sw.js missing expected build hashes %q / %q", h1, h2)
	}

	// 3. Two builds with modified frontend asset content (even with empty BuildVersion)
	// produce different hashes and sw.js bodies.
	fsA := fstest.MapFS{
		"sw.js":      {Data: []byte(`const CACHE_NAME = "wackyweb-shell-__BUILD_HASH__";`)},
		"index.html": {Data: []byte(`<link href="/style.css"><script src="/app.js"></script>`)},
		"app.js":     {Data: []byte(`console.log("v1");`)},
		"style.css":  {Data: []byte(`body{color:#fff}`)},
	}
	fsB := fstest.MapFS{
		"sw.js":      fsA["sw.js"],
		"index.html": fsA["index.html"],
		"app.js":     {Data: []byte(`console.log("v2");`)},
		"style.css":  fsA["style.css"],
	}
	chA := ComputeBuildHash(fsA, "")
	chB := ComputeBuildHash(fsB, "")
	if chA == chB {
		t.Fatalf("expected different content hashes when app.js changes, both = %q", chA)
	}
	swA := fetchSW(t, handlerForFS(fsA, chA))
	swB := fetchSW(t, handlerForFS(fsB, chB))
	if swA == swB {
		t.Fatalf("served sw.js did not differ when embedded app.js changed")
	}
	if !strings.Contains(swA, "wackyweb-shell-"+chA) || !strings.Contains(swB, "wackyweb-shell-"+chB) {
		t.Fatalf("served sw.js missing content hashes %q / %q", chA, chB)
	}
}

func fetchSW(t *testing.T, h http.Handler) string {
	t.Helper()
	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodGet, "/sw.js", nil)
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("GET /sw.js = %d, want 200", rec.Code)
	}
	if got := rec.Header().Get("Cache-Control"); got != "no-cache" {
		t.Fatalf("GET /sw.js Cache-Control = %q, want no-cache", got)
	}
	return rec.Body.String()
}
