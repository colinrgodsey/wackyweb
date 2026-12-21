package httpapi

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	agentv1 "github.com/colinrgodsey/wackypub/pkg/agent/v1"
	"google.golang.org/protobuf/types/known/timestamppb"
)

func TestAgentsBusy_RequiresAuth(t *testing.T) {
	srv := httptest.NewServer(New(&fakeAgentClient{}, "/ws", "test-secret"))
	defer srv.Close()

	resp, err := http.Get(srv.URL + "/api/agents/busy")
	if err != nil {
		t.Fatalf("GET /api/agents/busy: %v", err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("unauth GET /api/agents/busy = %d, want 401", resp.StatusCode)
	}
}

func TestAgentsBusy_FiltersStaleLocksAndSanitizesHostDetails(t *testing.T) {
	heldAt := time.Date(2026, 12, 21, 15, 0, 0, 0, time.UTC)
	fake := &fakeAgentClient{
		inspectLocksFn: func(_ context.Context, req *agentv1.InspectAgentLocksRequest) (*agentv1.InspectAgentLocksResponse, error) {
			if req.GetWorkspaceDir() != "/ws" {
				t.Errorf("WorkspaceDir = %q, want /ws", req.GetWorkspaceDir())
			}
			return &agentv1.InspectAgentLocksResponse{
				Observations: []*agentv1.AgentLockObservation{
					{
						// Alive holder -> BUSY
						AgentId:        "alpha",
						AgentDir:       "/srv/private/alpha",
						LockExists:     true,
						HolderPid:      4242,
						HolderPidValid: true,
						HolderAlive:    true,
						HolderCommand:  "wackypub --secret-flag=supersecret",
						LockHeldSince:  timestamppb.New(heldAt),
					},
					{
						// Stale lock file (dead holder PID) -> NOT busy
						AgentId:        "beta",
						AgentDir:       "/srv/private/beta",
						LockExists:     true,
						HolderPid:      9999,
						HolderPidValid: true,
						HolderAlive:    false,
						HolderCommand:  "old-process",
						LockHeldSince:  timestamppb.New(heldAt.Add(-time.Hour)),
					},
					{
						// Lock file with missing/unparseable PID -> NOT busy
						AgentId:        "gamma",
						LockExists:     true,
						HolderPid:      0,
						HolderPidValid: false,
						HolderAlive:    false,
						LockHeldSince:  timestamppb.New(heldAt),
					},
					{
						// No lock file on disk -> NOT busy
						AgentId:        "delta",
						LockExists:     false,
						HolderPid:      1234,
						HolderPidValid: true,
						HolderAlive:    true,
					},
					{
						// Alive holder without timestamp -> BUSY with omitted since
						AgentId:        "epsilon",
						LockExists:     true,
						HolderPid:      5151,
						HolderPidValid: true,
						HolderAlive:    true,
					},
				},
			}, nil
		},
	}

	srv := httptest.NewServer(New(fake, "/ws", "test-secret"))
	defer srv.Close()
	client := newTestClient(t, srv, "test-secret")

	resp, err := client.Get(srv.URL + "/api/agents/busy")
	if err != nil {
		t.Fatalf("GET /api/agents/busy: %v", err)
	}
	rawBytes, err := io.ReadAll(resp.Body)
	resp.Body.Close()
	if err != nil {
		t.Fatal(err)
	}
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("GET /api/agents/busy = %d, want 200 (%s)", resp.StatusCode, rawBytes)
	}
	if cc := resp.Header.Get("Cache-Control"); cc != "no-store" {
		t.Fatalf("Cache-Control = %q, want no-store", cc)
	}

	raw := string(rawBytes)
	for _, forbidden := range []string{"4242", "9999", "5151", "supersecret", "secret-flag", "holder_pid", "holder_command", "/srv/private", "old-process"} {
		if strings.Contains(raw, forbidden) {
			t.Fatalf("busy response leaked host detail %q: %s", forbidden, raw)
		}
	}

	var got busyResponse
	if err := json.Unmarshal(rawBytes, &got); err != nil {
		t.Fatalf("decode busy response: %v (%s)", err, raw)
	}
	if len(got.Busy) != 2 {
		t.Fatalf("busy map = %+v, want exactly alpha and epsilon", got.Busy)
	}
	if got.Busy["alpha"].Since != "2026-12-21T15:00:00Z" {
		t.Fatalf("alpha since = %q, want 2026-12-21T15:00:00Z", got.Busy["alpha"].Since)
	}
	if _, ok := got.Busy["epsilon"]; !ok || got.Busy["epsilon"].Since != "" {
		t.Fatalf("epsilon entry = %+v, want present with empty since", got.Busy["epsilon"])
	}
	for _, idle := range []string{"beta", "gamma", "delta"} {
		if _, ok := got.Busy[idle]; ok {
			t.Fatalf("agent %q should not be marked busy", idle)
		}
	}
}

func TestAgentsBusy_ServerCacheCoalescesAndExpires(t *testing.T) {
	var clockMu sync.Mutex
	curTime := time.Date(2026, 12, 21, 15, 10, 0, 0, time.UTC)
	prevNow := busyNow
	busyNow = func() time.Time {
		clockMu.Lock()
		defer clockMu.Unlock()
		return curTime
	}
	t.Cleanup(func() { busyNow = prevNow })

	var (
		calls    atomic.Int32
		phase    atomic.Int32
		gateOnce sync.Once
		release  = make(chan struct{})
	)
	fake := &fakeAgentClient{
		inspectLocksFn: func(_ context.Context, _ *agentv1.InspectAgentLocksRequest) (*agentv1.InspectAgentLocksResponse, error) {
			n := calls.Add(1)
			if n == 1 {
				<-release
			}
			switch phase.Load() {
			case 0:
				return &agentv1.InspectAgentLocksResponse{
					Observations: []*agentv1.AgentLockObservation{
						{AgentId: "alpha", LockExists: true, HolderPid: 100, HolderPidValid: true, HolderAlive: true},
					},
				}, nil
			case 1:
				return nil, errors.New("backend unavailable")
			default:
				return &agentv1.InspectAgentLocksResponse{}, nil
			}
		},
	}

	srv := httptest.NewServer(New(fake, "/ws", "test-secret"))
	defer srv.Close()
	client := newTestClient(t, srv, "test-secret")

	// 1. 8 concurrent requests coalesce onto 1 InspectAgentLocks call.
	const workers = 8
	var wg sync.WaitGroup
	errs := make(chan error, workers)
	for i := 0; i < workers; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			resp, err := client.Get(srv.URL + "/api/agents/busy")
			if err != nil {
				errs <- err
				return
			}
			defer resp.Body.Close()
			if resp.StatusCode != http.StatusOK {
				errs <- errors.New("expected 200")
				return
			}
			var got busyResponse
			if err := json.NewDecoder(resp.Body).Decode(&got); err != nil {
				errs <- err
				return
			}
			if _, ok := got.Busy["alpha"]; !ok {
				errs <- errors.New("expected alpha busy")
			}
		}()
	}
	// Let goroutines queue behind the single in-flight call, then release.
	time.Sleep(40 * time.Millisecond)
	gateOnce.Do(func() { close(release) })
	wg.Wait()
	close(errs)
	for err := range errs {
		t.Fatal(err)
	}
	if calls.Load() != 1 {
		t.Fatalf("concurrent calls triggered %d InspectAgentLocks RPCs, want 1", calls.Load())
	}

	// 2. Subsequent call within TTL (1.5s) hits cache (still 1 RPC).
	clockMu.Lock()
	curTime = curTime.Add(1000 * time.Millisecond)
	clockMu.Unlock()
	r2, err := client.Get(srv.URL + "/api/agents/busy")
	if err != nil {
		t.Fatal(err)
	}
	r2.Body.Close()
	if r2.StatusCode != http.StatusOK || calls.Load() != 1 {
		t.Fatalf("within-TTL call: status=%d calls=%d, want 200 and 1", r2.StatusCode, calls.Load())
	}

	// 3. Advance past TTL while backend returns error -> 502 and NOT cached.
	phase.Store(1)
	clockMu.Lock()
	curTime = curTime.Add(busyCacheTTL)
	clockMu.Unlock()
	r3, err := client.Get(srv.URL + "/api/agents/busy")
	if err != nil {
		t.Fatal(err)
	}
	r3.Body.Close()
	if r3.StatusCode != http.StatusBadGateway || calls.Load() != 2 {
		t.Fatalf("error call: status=%d calls=%d, want 502 and 2", r3.StatusCode, calls.Load())
	}

	// 4. Recovery immediately succeeds (error was not cached) and returns empty busy map.
	phase.Store(2)
	r4, err := client.Get(srv.URL + "/api/agents/busy")
	if err != nil {
		t.Fatal(err)
	}
	var got4 busyResponse
	_ = json.NewDecoder(r4.Body).Decode(&got4)
	r4.Body.Close()
	if r4.StatusCode != http.StatusOK || calls.Load() != 3 || got4.Busy == nil || len(got4.Busy) != 0 {
		t.Fatalf("recovery call: status=%d calls=%d busy=%#v, want 200, 3, empty map", r4.StatusCode, calls.Load(), got4.Busy)
	}
}
