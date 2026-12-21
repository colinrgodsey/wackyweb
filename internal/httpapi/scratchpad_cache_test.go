package httpapi

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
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
