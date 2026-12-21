package auth

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestLoadTokenPermissionsAndStrength(t *testing.T) {
	dir := t.TempDir()
	strongTok := strings.Repeat("a", MinTokenLength)

	// Modes 0600, 0400, and 0440 (Kubernetes fsGroup Secret mount) succeed with >= 32 chars.
	for _, mode := range []os.FileMode{0o600, 0o400, 0o440} {
		p := filepath.Join(dir, fmt.Sprintf("good-%04o.token", mode))
		if err := os.WriteFile(p, []byte("  "+strongTok+" \n"), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.Chmod(p, mode); err != nil {
			t.Fatal(err)
		}
		got, err := LoadToken(p)
		if err != nil {
			t.Fatalf("LoadToken(0%o): %v", mode, err)
		}
		if got != strongTok {
			t.Fatalf("LoadToken(0%o) = %q, want %q", mode, got, strongTok)
		}
	}

	// World-accessible files are refused.
	for _, mode := range []os.FileMode{0o644, 0o604, 0o602, 0o601} {
		p := filepath.Join(dir, "bad.token")
		if err := os.WriteFile(p, []byte(strongTok), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.Chmod(p, mode); err != nil {
			t.Fatal(err)
		}
		if _, err := LoadToken(p); err == nil {
			t.Fatalf("LoadToken(0%o) succeeded, want error", mode)
		}
	}

	// Short login tokens (< 32 chars) are refused.
	short := filepath.Join(dir, "short.token")
	if err := os.WriteFile(short, []byte(strings.Repeat("x", MinTokenLength-1)+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := LoadToken(short); err == nil {
		t.Fatalf("LoadToken(%d chars) succeeded, want error", MinTokenLength-1)
	}

	// LoadSecretFile allows shorter remote bearer tokens while still enforcing 0o007.
	if got, err := LoadSecretFile(short); err != nil || len(got) != MinTokenLength-1 {
		t.Fatalf("LoadSecretFile(short) = (%q, %v), want len %d", got, err, MinTokenLength-1)
	}

	// Directory is refused.
	if _, err := LoadToken(dir); err == nil {
		t.Fatal("LoadToken(dir) succeeded, want error")
	}

	// Empty token file is refused.
	empty := filepath.Join(dir, "empty.token")
	if err := os.WriteFile(empty, []byte("  \n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := LoadToken(empty); err == nil {
		t.Fatal("LoadToken(empty) succeeded, want error")
	}
}

func TestEqualAndRateLimiter(t *testing.T) {
	if !Equal("abc", "abc") {
		t.Fatal("Equal(abc, abc) = false")
	}
	if Equal("abc", "abd") || Equal("", "") {
		t.Fatal("Equal matched mismatched or empty tokens")
	}

	lim := NewLoginLimiter()
	addr := "192.0.2.25"
	for i := 0; i < 4; i++ {
		lim.Fail(addr)
		if !lim.Allowed(addr) {
			t.Fatalf("locked out too early after %d failures", i+1)
		}
	}
	lim.Fail(addr)
	if lim.Allowed(addr) {
		t.Fatal("expected lockout after 5 failures")
	}
	// A different address is not locked out below the global cap.
	if !lim.Allowed("192.0.2.26") {
		t.Fatal("other client address unexpectedly locked out")
	}
	lim.Succeed(addr)
	if !lim.Allowed(addr) {
		t.Fatal("expected Allowed after Succeed")
	}
}

func TestGlobalRateLimitAcrossAddresses(t *testing.T) {
	lim := NewLoginLimiter()
	// Spread failures across distinct IPs (1 each, well under per-IP threshold of 5).
	for i := 0; i < globalMaxFailuresPerMin-1; i++ {
		ip := fmt.Sprintf("198.51.100.%d", i+1)
		lim.Fail(ip)
		if !lim.Allowed("203.0.113.1") {
			t.Fatalf("global lockout tripped too early at %d failures", i+1)
		}
	}
	lim.Fail("198.51.100.250")
	if lim.Allowed("203.0.113.1") {
		t.Fatalf("expected global slowdown after %d failures across addresses", globalMaxFailuresPerMin)
	}
	if rem := lim.RetryAfter("203.0.113.1"); rem <= 0 {
		t.Fatalf("expected positive global RetryAfter, got %v", rem)
	}
}

func TestTokenRotationRevokesAllSessions(t *testing.T) {
	dir := t.TempDir()
	tokPath := filepath.Join(dir, "token")
	tok1 := strings.Repeat("a", MinTokenLength)
	tok2 := strings.Repeat("b", MinTokenLength+8)
	if err := os.WriteFile(tokPath, []byte(tok1+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	sessions := NewSessions()
	ts, err := NewFileTokenStore(tokPath, sessions.RevokeAll)
	if err != nil {
		t.Fatalf("NewFileTokenStore: %v", err)
	}
	if !ts.Equal(tok1) {
		t.Fatal("expected initial token match")
	}

	s1, err := sessions.Create()
	if err != nil {
		t.Fatal(err)
	}
	s2, err := sessions.Create()
	if err != nil {
		t.Fatal(err)
	}
	if !sessions.Valid(s1) || !sessions.Valid(s2) {
		t.Fatal("expected sessions valid before rotation")
	}

	if err := os.WriteFile(tokPath, []byte(tok2+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if !ts.CheckRotation() {
		t.Fatal("expected CheckRotation to report change")
	}
	if sessions.Valid(s1) || sessions.Valid(s2) {
		t.Fatal("expected all sessions revoked after token rotation")
	}
	if ts.Equal(tok1) {
		t.Fatal("old token must no longer match")
	}
	if !ts.Equal(tok2) {
		t.Fatal("new token must match")
	}
}
