package httpapi

import (
	"bytes"
	"io"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"strings"
	"testing"
)

func TestHealthzUnauthenticatedAndOpaque(t *testing.T) {
	srv := httptest.NewServer(New(&fakeAgentClient{}, "/ws", "secret-token"))
	defer srv.Close()

	resp, err := http.Get(srv.URL + "/healthz")
	if err != nil {
		t.Fatal(err)
	}
	body, _ := io.ReadAll(resp.Body)
	resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		t.Fatalf("GET /healthz = %d, want 200", resp.StatusCode)
	}
	if string(body) != "ok\n" {
		t.Fatalf("GET /healthz body = %q, want %q", string(body), "ok\n")
	}
	if resp.Header.Get("Cache-Control") != "no-store" {
		t.Fatalf("GET /healthz Cache-Control = %q, want no-store", resp.Header.Get("Cache-Control"))
	}
}

func TestTrustedProxyOriginAndRateLimitLogging(t *testing.T) {
	var logBuf bytes.Buffer
	handler := NewWithOptions(&fakeAgentClient{}, "", Options{
		Token:          "real-secret",
		PublicOrigin:   "https://chat.example.test",
		TrustedProxies: []netip.Prefix{netip.MustParsePrefix("127.0.0.1/32")},
		LogWriter:      &logBuf,
	})

	// Trusted proxy with HTTPS sets Secure cookie.
	req := httptest.NewRequest(http.MethodPost, "http://chat.example.test/login", strings.NewReader(`{"token":"real-secret"}`))
	req.RemoteAddr = "127.0.0.1:40000"
	req.Header.Set("X-Forwarded-Proto", "https")
	req.Header.Set("CF-Connecting-IP", "203.0.113.10")
	req.Header.Set("Origin", "https://chat.example.test")
	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, req)
	if rec.Code != http.StatusNoContent {
		t.Fatalf("trusted login status = %d, want 204", rec.Code)
	}
	cookies := rec.Result().Cookies()
	if len(cookies) != 1 || !cookies[0].Secure || !cookies[0].HttpOnly || cookies[0].SameSite != http.SameSiteStrictMode {
		t.Fatalf("unexpected cookie: %+v", cookies)
	}

	// Untrusted peer spoofing X-Forwarded-Proto: https is ignored (Secure=false).
	untrusted := httptest.NewRequest(http.MethodPost, "http://10.0.0.5:8787/login", strings.NewReader(`{"token":"real-secret"}`))
	untrusted.RemoteAddr = "198.51.100.5:41000"
	untrusted.Header.Set("X-Forwarded-Proto", "https")
	rec2 := httptest.NewRecorder()
	handler.ServeHTTP(rec2, untrusted)
	if rec2.Code != http.StatusNoContent || rec2.Result().Cookies()[0].Secure {
		t.Fatalf("untrusted peer unexpectedly got Secure cookie: status=%d cookie=%+v", rec2.Code, rec2.Result().Cookies())
	}

	// Cross-origin POST is rejected.
	badOrigin := httptest.NewRequest(http.MethodPost, "http://127.0.0.1:8787/login", strings.NewReader(`{"token":"real-secret"}`))
	badOrigin.Header.Set("Origin", "https://evil.example")
	rec3 := httptest.NewRecorder()
	handler.ServeHTTP(rec3, badOrigin)
	if rec3.Code != http.StatusForbidden {
		t.Fatalf("evil origin status = %d, want 403", rec3.Code)
	}

	// Failed login logs client IP without the submitted token.
	wrongToken := "DO_NOT_LOG_SUBMITTED_SECRET_12345"
	failReq := httptest.NewRequest(http.MethodPost, "http://chat.example.test/login", strings.NewReader(`{"token":"`+wrongToken+`"}`))
	failReq.RemoteAddr = "127.0.0.1:40001"
	failReq.Header.Set("CF-Connecting-IP", "203.0.113.55")
	rec4 := httptest.NewRecorder()
	handler.ServeHTTP(rec4, failReq)
	if rec4.Code != http.StatusUnauthorized {
		t.Fatalf("wrong token status = %d, want 401", rec4.Code)
	}
	logs := logBuf.String()
	if !strings.Contains(logs, "203.0.113.55") || strings.Contains(logs, wrongToken) {
		t.Fatalf("unexpected login failure log: %q", logs)
	}
}
