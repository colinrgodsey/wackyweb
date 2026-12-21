package httpapi

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	agentv1 "github.com/colinrgodsey/wackypub/pkg/agent/v1"
)

func TestIsInlineImageMIME(t *testing.T) {
	for _, allowed := range []string{"image/png", "image/jpeg", "image/gif", "image/webp", "IMAGE/PNG", "image/png; charset=binary"} {
		if !IsInlineImageMIME(allowed) {
			t.Errorf("IsInlineImageMIME(%q) = false, want true", allowed)
		}
	}
	for _, disallowed := range []string{"image/svg+xml", "image/svg+xml; charset=utf-8", "text/html", "application/pdf", "application/octet-stream", "", "not-a-mime"} {
		if IsInlineImageMIME(disallowed) {
			t.Errorf("IsInlineImageMIME(%q) = true, want false (must never inline SVG or non-raster types)", disallowed)
		}
	}
}

func TestGetScratchpadTextCacheAndValidation(t *testing.T) {
	var clockMu sync.Mutex
	now := time.Date(2026, 12, 21, 16, 0, 0, 0, time.UTC)
	prevNow := scratchpadNow
	scratchpadNow = func() time.Time {
		clockMu.Lock()
		defer clockMu.Unlock()
		return now
	}
	t.Cleanup(func() { scratchpadNow = prevNow })

	var calls atomic.Int32
	fake := &fakeAgentClient{
		getScratchpadFn: func(_ context.Context, req *agentv1.GetScratchpadRequest) (*agentv1.GetScratchpadResponse, error) {
			calls.Add(1)
			if req.GetEntryId() == "missing" {
				return nil, errors.New("entry not found")
			}
			return &agentv1.GetScratchpadResponse{Text: "hello scratchpad"}, nil
		},
	}

	srv := httptest.NewServer(New(fake, "/ws", "test-secret"))
	defer srv.Close()
	client := newTestClient(t, srv, "test-secret")

	// 1. Two full-entry reads within TTL hit cache (1 RPC).
	for i := 0; i < 2; i++ {
		resp, err := client.Get(srv.URL + "/api/agents/alpha/scratchpads/p2q7")
		if err != nil {
			t.Fatal(err)
		}
		var got scratchpadContentResponse
		_ = json.NewDecoder(resp.Body).Decode(&got)
		resp.Body.Close()
		if resp.StatusCode != http.StatusOK || got.Text != "hello scratchpad" {
			t.Fatalf("read %d: status=%d got=%+v", i, resp.StatusCode, got)
		}
	}
	if calls.Load() != 1 {
		t.Fatalf("expected 1 RPC for cached full-entry reads, got %d", calls.Load())
	}

	// 2. Paginated reads bypass cache.
	resp, err := client.Get(srv.URL + "/api/agents/alpha/scratchpads/p2q7?skip_lines=0&num_lines=5")
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if calls.Load() != 2 {
		t.Fatalf("paginated read should bypass cache: calls=%d, want 2", calls.Load())
	}

	// 3. Expired cache re-fetches.
	clockMu.Lock()
	now = now.Add(scratchpadTextCacheTTL + time.Second)
	clockMu.Unlock()
	resp, err = client.Get(srv.URL + "/api/agents/alpha/scratchpads/p2q7")
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if calls.Load() != 3 {
		t.Fatalf("expired read should refresh cache: calls=%d, want 3", calls.Load())
	}

	// 4. 404 errors are never cached.
	for i := 0; i < 2; i++ {
		r, err := client.Get(srv.URL + "/api/agents/alpha/scratchpads/missing")
		if err != nil {
			t.Fatal(err)
		}
		r.Body.Close()
		if r.StatusCode != http.StatusNotFound {
			t.Fatalf("missing status=%d, want 404", r.StatusCode)
		}
	}
	if calls.Load() != 5 {
		t.Fatalf("404 should not be cached: calls=%d, want 5", calls.Load())
	}

	// 5. Invalid entry ID rejected with 400 before hitting RPC.
	badResp, err := client.Get(srv.URL + "/api/agents/alpha/scratchpads/bad..id")
	if err != nil {
		t.Fatal(err)
	}
	badResp.Body.Close()
	if badResp.StatusCode != http.StatusBadRequest || calls.Load() != 5 {
		t.Fatalf("invalid id: status=%d calls=%d, want 400 and 5", badResp.StatusCode, calls.Load())
	}
}

func TestScratchpadTextCache_TotalByteBudgetAndLRUEviction(t *testing.T) {
	var clockMu sync.Mutex
	now := time.Date(2026, 12, 21, 17, 0, 0, 0, time.UTC)
	prevNow := scratchpadNow
	scratchpadNow = func() time.Time {
		clockMu.Lock()
		defer clockMu.Unlock()
		return now
	}
	t.Cleanup(func() { scratchpadNow = prevNow })

	prevBudget := scratchpadTextCacheMaxTotalBytes
	scratchpadTextCacheMaxTotalBytes = 2500
	t.Cleanup(func() { scratchpadTextCacheMaxTotalBytes = prevBudget })

	var c scratchpadTextCache
	bodyA := strings.Repeat("a", 1000)
	bodyB := strings.Repeat("b", 1000)
	bodyC := strings.Repeat("c", 1000)

	c.set("alpha", "e1", bodyA)
	c.set("alpha", "e2", bodyB)
	if c.totalBytes != 2000 || len(c.entries) != 2 {
		t.Fatalf("after e1+e2: totalBytes=%d entries=%d, want 2000 and 2", c.totalBytes, len(c.entries))
	}

	// Touch e1 so e2 becomes least recently used.
	if got, ok := c.get("alpha", "e1"); !ok || got != bodyA {
		t.Fatalf("expected e1 hit")
	}

	// Adding e3 (1000 bytes) would exceed 2500 bytes, so LRU e2 must be evicted.
	c.set("alpha", "e3", bodyC)
	if c.totalBytes > scratchpadTextCacheMaxTotalBytes || c.totalBytes != 2000 || len(c.entries) != 2 {
		t.Fatalf("after e3: totalBytes=%d entries=%d, want 2000 and 2", c.totalBytes, len(c.entries))
	}
	if _, ok := c.get("alpha", "e2"); ok {
		t.Fatal("expected LRU entry e2 to be evicted")
	}
	if _, ok := c.get("alpha", "e1"); !ok {
		t.Fatal("expected recently touched e1 to remain cached")
	}
	if _, ok := c.get("alpha", "e3"); !ok {
		t.Fatal("expected newly inserted e3 to be cached")
	}

	// Entry larger than aggregate budget is skipped without evicting live entries.
	c.set("alpha", "huge", strings.Repeat("x", 3000))
	if c.totalBytes != 2000 || len(c.entries) != 2 {
		t.Fatalf("oversized entry mutated cache: totalBytes=%d entries=%d", c.totalBytes, len(c.entries))
	}

	// Overwriting an existing key updates totalBytes accurately.
	c.set("alpha", "e1", strings.Repeat("a", 400))
	if c.totalBytes != 1400 || len(c.entries) != 2 {
		t.Fatalf("after overwrite e1: totalBytes=%d entries=%d, want 1400 and 2", c.totalBytes, len(c.entries))
	}

	// Expired entries release their bytes on access or subsequent set.
	clockMu.Lock()
	now = now.Add(scratchpadTextCacheTTL + time.Second)
	clockMu.Unlock()
	if _, ok := c.get("alpha", "e1"); ok {
		t.Fatal("expected expired e1 to miss")
	}
	if c.totalBytes != 1000 || len(c.entries) != 1 {
		t.Fatalf("after expiring e1: totalBytes=%d entries=%d, want 1000 and 1", c.totalBytes, len(c.entries))
	}

	// End-to-end HTTP check: aggregate budget evicts older entries and triggers a fresh RPC.
	var rpcCalls atomic.Int32
	payloads := map[string]string{
		"p1": strings.Repeat("1", 1000),
		"p2": strings.Repeat("2", 1000),
		"p3": strings.Repeat("3", 1000),
	}
	fake := &fakeAgentClient{
		getScratchpadFn: func(_ context.Context, req *agentv1.GetScratchpadRequest) (*agentv1.GetScratchpadResponse, error) {
			rpcCalls.Add(1)
			return &agentv1.GetScratchpadResponse{Text: payloads[req.GetEntryId()]}, nil
		},
	}
	srv := httptest.NewServer(New(fake, "/ws", "test-secret"))
	defer srv.Close()
	client := newTestClient(t, srv, "test-secret")

	for _, id := range []string{"p1", "p2", "p3"} {
		r, err := client.Get(srv.URL + "/api/agents/alpha/scratchpads/" + id)
		if err != nil {
			t.Fatal(err)
		}
		r.Body.Close()
		if r.StatusCode != http.StatusOK {
			t.Fatalf("GET %s = %d", id, r.StatusCode)
		}
	}
	if rpcCalls.Load() != 3 {
		t.Fatalf("after p1,p2,p3 rpcCalls=%d, want 3", rpcCalls.Load())
	}
	// p2 and p3 are cached (2000 <= 2500); p1 was evicted so fetching p1 triggers RPC #4.
	r3, _ := client.Get(srv.URL + "/api/agents/alpha/scratchpads/p3")
	r3.Body.Close()
	if rpcCalls.Load() != 3 {
		t.Fatalf("p3 should still be cached: rpcCalls=%d, want 3", rpcCalls.Load())
	}
	r1, _ := client.Get(srv.URL + "/api/agents/alpha/scratchpads/p1")
	r1.Body.Close()
	if rpcCalls.Load() != 4 {
		t.Fatalf("evicted p1 should trigger a new RPC: rpcCalls=%d, want 4", rpcCalls.Load())
	}
}
