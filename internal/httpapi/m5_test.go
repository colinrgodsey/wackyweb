package httpapi

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/colinrgodsey/wackyweb/internal/config"
)

func TestExternalLinksAndCSP(t *testing.T) {
	links := []config.ExternalLink{
		{Label: "Offline Library", URL: "http://192.0.2.10:8080"},
		{Label: "Wiki", URL: "https://example.invalid/wiki"},
	}
	srv := httptest.NewServer(New(&fakeAgentClient{}, "/ws", "test-secret", links...))
	defer srv.Close()

	// Unauthenticated /api/links returns 401.
	unauth, err := http.Get(srv.URL + "/api/links")
	if err != nil {
		t.Fatal(err)
	}
	unauth.Body.Close()
	if unauth.StatusCode != http.StatusUnauthorized {
		t.Fatalf("unauth /api/links status = %d, want 401", unauth.StatusCode)
	}

	// Root page carries strict offline-enforcing CSP.
	rootResp, err := http.Get(srv.URL + "/")
	if err != nil {
		t.Fatal(err)
	}
	rootResp.Body.Close()
	csp := rootResp.Header.Get("Content-Security-Policy")
	if !strings.Contains(csp, "default-src 'self'") || !strings.Contains(csp, "connect-src 'self'") {
		t.Fatalf("unexpected CSP header: %q", csp)
	}

	// Authenticated /api/links returns configured links.
	client := newTestClient(t, srv, "test-secret")
	resp, err := client.Get(srv.URL + "/api/links")
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK || resp.Header.Get("Cache-Control") != "no-store" {
		t.Fatalf("/api/links status=%d cc=%q", resp.StatusCode, resp.Header.Get("Cache-Control"))
	}
	var got []config.ExternalLink
	if err := json.NewDecoder(resp.Body).Decode(&got); err != nil {
		t.Fatal(err)
	}
	if len(got) != 2 || got[0].Label != "Offline Library" || got[1].URL != "https://example.invalid/wiki" {
		t.Fatalf("unexpected links: %+v", got)
	}

	// Default server with no links returns empty JSON array [].
	emptySrv := httptest.NewServer(New(&fakeAgentClient{}, "/ws", "test-secret"))
	defer emptySrv.Close()
	emptyClient := newTestClient(t, emptySrv, "test-secret")
	emptyResp, err := emptyClient.Get(emptySrv.URL + "/api/links")
	if err != nil {
		t.Fatal(err)
	}
	defer emptyResp.Body.Close()
	var emptyGot []config.ExternalLink
	if err := json.NewDecoder(emptyResp.Body).Decode(&emptyGot); err != nil {
		t.Fatal(err)
	}
	if emptyGot == nil || len(emptyGot) != 0 {
		t.Fatalf("expected empty slice, got %#v", emptyGot)
	}
}
