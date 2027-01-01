package httpapi

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"

	"context"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	agentv1 "github.com/colinrgodsey/wackypub/pkg/agent/v1"
)

// blockingFake streams "first" then blocks on release, recording the order
// messages reach it.
func blockingFake(t *testing.T, release chan struct{}) (*fakeAgentClient, *[]string) {
	t.Helper()
	var mu sync.Mutex
	seen := []string{}
	var calls int
	fake := &fakeAgentClient{
		streamFn: func(ctx context.Context, req *agentv1.AddAndGenerateTurnStreamRequest) (agentv1.AgentService_AddAndGenerateTurnStreamClient, error) {
			mu.Lock()
			seen = append(seen, req.GetUserMessage())
			calls++
			first := calls == 1
			mu.Unlock()
			var sent bool
			return &fakeTurnStream{ctx: ctx, recvFn: func() (*agentv1.AddAndGenerateTurnStreamResponse, error) {
				if sent {
					return nil, io.EOF
				}
				sent = true
				if first {
					select {
					case <-release:
					case <-ctx.Done():
						return nil, ctx.Err()
					}
				}
				return &agentv1.AddAndGenerateTurnStreamResponse{Text: "reply to " + req.GetUserMessage()}, nil
			}}, nil
		},
	}
	return fake, &seen
}

func enqueueRaw(t *testing.T, client *http.Client, srv *httptest.Server, agentID, message string) (string, bool, int) {
	t.Helper()
	resp, err := client.Post(srv.URL+"/api/agents/"+agentID+"/turns", "application/json", strings.NewReader(`{"message":"`+message+`"}`))
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusAccepted {
		t.Fatalf("enqueue status = %d, want 202", resp.StatusCode)
	}
	var ack struct {
		JobID  string `json:"job_id"`
		Queued bool   `json:"queued"`
		Ahead  int    `json:"ahead"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&ack); err != nil {
		t.Fatal(err)
	}
	return ack.JobID, ack.Queued, ack.Ahead
}

func TestTurnQueue_OrderAndQueuedState(t *testing.T) {
	release := make(chan struct{})
	fake, seen := blockingFake(t, release)
	srv := httptest.NewServer(New(fake, "/ws", "test-secret"))
	defer srv.Close()
	client := newTestClient(t, srv, "test-secret")
	_, queued, _ := enqueueRaw(t, client, srv, "alpha", "first")
	if queued {
		t.Fatal("first message on an idle agent must not be queued")
	}
	job2, queued2, ahead2 := enqueueRaw(t, client, srv, "alpha", "second")
	// The first message is running, not waiting: ahead counts only
	// waiting messages, so it is 0 while queued is true.
	if !queued2 || ahead2 != 0 {
		t.Fatalf("second message: queued=%v ahead=%d, want queued with 0 waiting ahead", queued2, ahead2)
	}
	_, queued3, ahead3 := enqueueRaw(t, client, srv, "alpha", "third")
	if !queued3 || ahead3 != 1 {
		t.Fatalf("third message: queued=%v ahead=%d, want queued with 1 waiting ahead", queued3, ahead3)
	}
	close(release)
	evResp, err := client.Get(srv.URL + "/api/agents/alpha/turns/" + job2 + "/events")
	if err != nil {
		t.Fatal(err)
	}
	defer evResp.Body.Close()
	events := readSSE(t, evResp.Body)
	if len(events) == 0 || events[len(events)-1].Type != "done" {
		t.Fatalf("second job events = %+v, want done at end", events)
	}
	if len(*seen) != 3 || (*seen)[0] != "first" || (*seen)[1] != "second" || (*seen)[2] != "third" {
		t.Fatalf("delivery order = %v, want [first second third]", *seen)
	}
}

func TestTurnQueue_WithdrawWaiting(t *testing.T) {
	release := make(chan struct{})
	fake, seen := blockingFake(t, release)
	srv := httptest.NewServer(New(fake, "/ws", "test-secret"))
	defer srv.Close()
	client := newTestClient(t, srv, "test-secret")
	_, _, _ = enqueueRaw(t, client, srv, "alpha", "first")
	job2, _, _ := enqueueRaw(t, client, srv, "alpha", "second")
	req, _ := http.NewRequest(http.MethodDelete, srv.URL+"/api/agents/alpha/turns/"+job2, nil)
	resp, err := client.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusNoContent {
		t.Fatalf("withdraw status = %d, want 204", resp.StatusCode)
	}
	close(release)
	time.Sleep(200 * time.Millisecond)
	if len(*seen) != 1 || (*seen)[0] != "first" {
		t.Fatalf("withdrawn message ran: seen=%v", *seen)
	}
}

func TestTurnQueue_RestartLossVisible(t *testing.T) {
	path := filepath.Join(t.TempDir(), "journal.jsonl")
	// First server: enqueue, never complete.
	fake, _ := blockingFake(t, make(chan struct{}))
	s1 := NewWithOptions(fake, "/ws", Options{Token: "test-secret", QueueJournalPath: path})
	srv1 := httptest.NewServer(s1)
	client := newTestClient(t, srv1, "test-secret")
	_, _, _ = enqueueRaw(t, client, srv1, "alpha", "lost one")
	srv1.Close()
	// Second server on the same journal: the waiting job is reported lost.
	srv2 := httptest.NewServer(NewWithOptions(fake, "/ws", Options{Token: "test-secret", QueueJournalPath: path}))
	defer srv2.Close()
	client2 := newTestClient(t, srv2, "test-secret")
	resp, err := client2.Get(srv2.URL + "/api/agents/alpha/turns/lost")
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	var body struct {
		Lost []journalEntry `json:"lost"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&body); err != nil {
		t.Fatal(err)
	}
	if len(body.Lost) != 1 || body.Lost[0].Message != "lost one" {
		t.Fatalf("lost = %+v, want the waiting message reported", body.Lost)
	}
}

func TestTurnQueue_PageCloseKeepsMessage(t *testing.T) {
	release := make(chan struct{})
	fake, seen := blockingFake(t, release)
	srv := httptest.NewServer(New(fake, "/ws", "test-secret"))
	defer srv.Close()
	client := newTestClient(t, srv, "test-secret")
	_, _, _ = enqueueRaw(t, client, srv, "alpha", "first")
	job2, _, _ := enqueueRaw(t, client, srv, "alpha", "second")
	// Open the events stream, then close it (page close) before job 2 runs.
	ctx, cancel := context.WithCancel(context.Background())
	req, _ := http.NewRequestWithContext(ctx, http.MethodGet, srv.URL+"/api/agents/alpha/turns/"+job2+"/events", nil)
	resp, err := client.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	_ = resp.Body.Close()
	cancel()
	close(release)
	// Re-attach: the job must still complete, with its reply.
	evResp, err := client.Get(srv.URL + "/api/agents/alpha/turns/" + job2 + "/events")
	if err != nil {
		t.Fatal(err)
	}
	defer evResp.Body.Close()
	events := readSSE(t, evResp.Body)
	if len(events) == 0 || events[len(events)-1].Type != "done" {
		t.Fatalf("re-attached events = %+v, want done at end", events)
	}
	if len(*seen) != 2 || (*seen)[1] != "second" {
		t.Fatalf("second message lost on page close: seen=%v", *seen)
	}
}

// signalChunk builds a chunk carrying a waiting/started signal when the
// linked wackypub version has those fields; against an older one it is
// just a plain chunk and the test asserts only that the queue works.
func signalChunk(waiting, started bool, position int) *agentv1.AddAndGenerateTurnStreamResponse {
	r := &agentv1.AddAndGenerateTurnStreamResponse{}
	v := reflect.ValueOf(r).Elem()
	if f := v.FieldByName("Waiting"); f.IsValid() && f.Kind() == reflect.Bool {
		f.SetBool(waiting)
	}
	if f := v.FieldByName("Started"); f.IsValid() && f.Kind() == reflect.Bool {
		f.SetBool(started)
	}
	if f := v.FieldByName("Position"); f.IsValid() && f.Kind() == reflect.Int32 {
		f.SetInt(int64(position))
	}
	return r
}

func TestTurnQueue_WaitingAndStartedSignal(t *testing.T) {
	hasSignal := func() bool {
		_, ok := reflect.TypeOf(agentv1.AddAndGenerateTurnStreamResponse{}).FieldByName("Waiting")
		return ok
	}()
	fake := &fakeAgentClient{
		streamFn: func(ctx context.Context, req *agentv1.AddAndGenerateTurnStreamRequest) (agentv1.AgentService_AddAndGenerateTurnStreamClient, error) {
			f := reflect.ValueOf(req).Elem().FieldByName("ReportWaiting")
			if f.IsValid() && f.Kind() == reflect.Bool && !f.Bool() {
				t.Errorf("worker must opt in with ReportWaiting when the field exists")
			}
			chunks := []*agentv1.AddAndGenerateTurnStreamResponse{
				signalChunk(true, false, 1),
				signalChunk(false, true, 0),
				{Text: "done"},
			}
			idx := 0
			return &fakeTurnStream{ctx: ctx, recvFn: func() (*agentv1.AddAndGenerateTurnStreamResponse, error) {
				if idx >= len(chunks) {
					return nil, io.EOF
				}
				c := chunks[idx]
				idx++
				return c, nil
			}}, nil
		},
	}
	srv := httptest.NewServer(New(fake, "/ws", "test-secret"))
	defer srv.Close()
	client := newTestClient(t, srv, "test-secret")
	events, _ := enqueueAndStream(t, client, srv, "alpha", "ping")
	if !hasSignal {
		// Old wackypub: no signal frames at all, but the queue still works.
		if len(events) != 2 || events[0].Type != "text" || events[1].Type != "done" {
			t.Fatalf("old-version events = %+v, want text/done", events)
		}
		return
	}
	if len(events) != 4 || events[0].Type != "waiting" || events[0].Ahead != 1 || events[1].Type != "started" || events[2].Type != "text" || events[3].Type != "done" {
		t.Fatalf("events = %+v, want waiting/started/text/done", events)
	}
}

func TestTurnQueue_OldWackypubNoSignals(t *testing.T) {
	// An old wackypub never sends waiting/started; the queue still works.
	fake := &fakeAgentClient{
		streamFn: func(ctx context.Context, req *agentv1.AddAndGenerateTurnStreamRequest) (agentv1.AgentService_AddAndGenerateTurnStreamClient, error) {
			sent := false
			return &fakeTurnStream{ctx: ctx, recvFn: func() (*agentv1.AddAndGenerateTurnStreamResponse, error) {
				if sent {
					return nil, io.EOF
				}
				sent = true
				return &agentv1.AddAndGenerateTurnStreamResponse{Text: "plain reply"}, nil
			}}, nil
		},
	}
	srv := httptest.NewServer(New(fake, "/ws", "test-secret"))
	defer srv.Close()
	client := newTestClient(t, srv, "test-secret")
	events, _ := enqueueAndStream(t, client, srv, "alpha", "ping")
	if len(events) != 2 || events[0].Type != "text" || events[1].Type != "done" {
		t.Fatalf("events = %+v, want text/done", events)
	}
}

func TestTurnQueue_StopWithOthersWaiting(t *testing.T) {
	cancelled := make(chan struct{})
	var closeOnce sync.Once
	var calls int
	var mu sync.Mutex
	fake := &fakeAgentClient{
		streamFn: func(ctx context.Context, req *agentv1.AddAndGenerateTurnStreamRequest) (agentv1.AgentService_AddAndGenerateTurnStreamClient, error) {
			mu.Lock()
			calls++
			first := calls == 1
			mu.Unlock()
			var sent bool
			return &fakeTurnStream{ctx: ctx, recvFn: func() (*agentv1.AddAndGenerateTurnStreamResponse, error) {
				if first {
					select {
					case <-cancelled:
						return nil, status.Error(codes.Canceled, "turn cancelled")
					case <-ctx.Done():
						return nil, ctx.Err()
					}
				}
				if sent {
					return nil, io.EOF
				}
				sent = true
				return &agentv1.AddAndGenerateTurnStreamResponse{Text: "reply to " + req.GetUserMessage()}, nil
			}}, nil
		},
		cancelFn: func(ctx context.Context, req *agentv1.CancelTurnRequest) (*agentv1.CancelTurnResponse, error) {
			closeOnce.Do(func() { close(cancelled) })
			return &agentv1.CancelTurnResponse{}, nil
		},
	}
	srv := httptest.NewServer(New(fake, "/ws", "test-secret"))
	defer srv.Close()
	client := newTestClient(t, srv, "test-secret")
	_, _, _ = enqueueRaw(t, client, srv, "alpha", "first")
	job2, _, _ := enqueueRaw(t, client, srv, "alpha", "second")
	// Stop: ends only the running turn.
	resp, err := client.Post(srv.URL+"/api/agents/alpha/cancel", "", nil)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusNoContent {
		t.Fatalf("cancel status = %d, want 204", resp.StatusCode)
	}
	evResp, err := client.Get(srv.URL + "/api/agents/alpha/turns/" + job2 + "/events")
	if err != nil {
		t.Fatal(err)
	}
	defer evResp.Body.Close()
	events := readSSE(t, evResp.Body)
	if len(events) < 2 || events[len(events)-1].Type != "done" {
		t.Fatalf("second job after Stop = %+v, want done at end", events)
	}
}
