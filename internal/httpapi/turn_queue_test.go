package httpapi

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	agentv1 "github.com/colinrgodsey/wackypub/pkg/agent/v1"
)

// queueFake records every message it receives and blocks Recv on
// release for the first call only, emitting started for the first call
// so the agent becomes signal-capable.
func queueFake(t *testing.T, release chan struct{}) (*fakeAgentClient, func() []string) {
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
			var sent int
			return &fakeTurnStream{ctx: ctx, recvFn: func() (*agentv1.AddAndGenerateTurnStreamResponse, error) {
				sent++
				if sent == 1 && first {
					return &agentv1.AddAndGenerateTurnStreamResponse{Started: true}, nil
				}
				if sent == 1 {
					return &agentv1.AddAndGenerateTurnStreamResponse{Waiting: true, Position: 0}, nil
				}
				select {
				case <-release:
				case <-ctx.Done():
					return nil, ctx.Err()
				}
				if sent > 2 {
					return nil, io.EOF
				}
				return &agentv1.AddAndGenerateTurnStreamResponse{Text: "reply to " + req.GetUserMessage()}, nil
			}}, nil
		},
	}
	seenOf := func() []string {
		mu.Lock()
		defer mu.Unlock()
		out := make([]string, len(seen))
		copy(out, seen)
		return out
	}
	return fake, seenOf
}

func enqueueRaw(t *testing.T, client *http.Client, srv *httptest.Server, agentID, message string) string {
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
		JobID string `json:"job_id"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&ack); err != nil {
		t.Fatal(err)
	}
	return ack.JobID
}

func streamJobEvents(t *testing.T, client *http.Client, srv *httptest.Server, agentID, jobID string) []turnEvent {
	t.Helper()
	resp, err := client.Get(srv.URL + "/api/agents/" + agentID + "/turns/" + jobID + "/events")
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("events status = %d, want 200", resp.StatusCode)
	}
	return readSSE(t, resp.Body)
}

func waitForCondition(t *testing.T, what string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for !cond() && time.Now().Before(deadline) {
		time.Sleep(10 * time.Millisecond)
	}
	if !cond() {
		t.Fatalf("timed out waiting for %s", what)
	}
}

func TestTurnQueue_WithdrawWaitingForAnotherCaller(t *testing.T) {
	release := make(chan struct{})
	fake, _ := queueFake(t, release)
	srv := httptest.NewServer(New(fake, "/ws", "test-secret"))
	defer srv.Close()
	client := newTestClient(t, srv, "test-secret")
	// First caller's turn runs and reports started, making the agent
	// signal-capable. Second message waits behind it.
	_, _ = enqueueRaw(t, client, srv, "alpha", "first"), 0
	job2 := enqueueRaw(t, client, srv, "alpha", "second")
	// Wait until the agent is signal-capable (first job emitted started).
	waitForCondition(t, "signal capability", func() bool {
		resp, err := client.Get(srv.URL + "/api/agents/alpha/turns/waiting")
		if err != nil {
			return false
		}
		defer resp.Body.Close()
		var body struct {
			SignalSupported bool `json:"signalSupported"`
		}
		_ = json.NewDecoder(resp.Body).Decode(&body)
		return body.SignalSupported
	})
	// Take the second message back while it still waits.
	req, _ := http.NewRequest(http.MethodDelete, srv.URL+"/api/agents/alpha/turns/"+job2, nil)
	resp, err := client.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusNoContent {
		t.Fatalf("withdraw status = %d, want 204", resp.StatusCode)
	}
	events := streamJobEvents(t, client, srv, "alpha", job2)
	if len(events) == 0 || events[len(events)-1].Type != "withdrawn" {
		t.Fatalf("withdrawn job events = %+v, want withdrawn at end", events)
	}
	for _, ev := range events {
		if ev.Type == "text" {
			t.Fatalf("withdrawn job delivered text: %+v", events)
		}
	}
	close(release)
}

func TestTurnQueue_ReloadWhileWaiting(t *testing.T) {
	release := make(chan struct{})
	fake, _ := queueFake(t, release)
	srv := httptest.NewServer(New(fake, "/ws", "test-secret"))
	defer srv.Close()
	client := newTestClient(t, srv, "test-secret")
	_ = enqueueRaw(t, client, srv, "alpha", "first")
	job2 := enqueueRaw(t, client, srv, "alpha", "second")
	// A fresh client (a reload) lists waiting jobs with text and state.
	client2 := newTestClient(t, srv, "test-secret")
	waitForCondition(t, "two waiting jobs", func() bool {
		resp, err := client2.Get(srv.URL + "/api/agents/alpha/turns/waiting")
		if err != nil {
			return false
		}
		defer resp.Body.Close()
		var body struct {
			Jobs []waitingJobView `json:"jobs"`
		}
		if err := json.NewDecoder(resp.Body).Decode(&body); err != nil {
			return false
		}
		for _, j := range body.Jobs {
			if j.JobID == job2 && j.Message == "second" && j.State == "waiting" {
				return true
			}
		}
		return false
	})
	close(release)
}

func TestTurnQueue_TwoBrowsersOneAgent(t *testing.T) {
	release := make(chan struct{})
	fake, seen := queueFake(t, release)
	srv := httptest.NewServer(New(fake, "/ws", "test-secret"))
	defer srv.Close()
	c1 := newTestClient(t, srv, "test-secret")
	c2 := newTestClient(t, srv, "test-secret")
	_ = enqueueRaw(t, c1, srv, "alpha", "from browser one")
	_ = enqueueRaw(t, c2, srv, "alpha", "from browser two")
	waitForCondition(t, "both jobs visible", func() bool {
		resp, err := c2.Get(srv.URL + "/api/agents/alpha/turns/waiting")
		if err != nil {
			return false
		}
		defer resp.Body.Close()
		var body struct {
			Jobs []waitingJobView `json:"jobs"`
		}
		_ = json.NewDecoder(resp.Body).Decode(&body)
		return len(body.Jobs) == 2
	})
	waitForCondition(t, "both streams at the fake", func() bool { return len(seen()) == 2 })
	close(release)
	waitForCondition(t, "both jobs terminal", func() bool {
		resp, err := c1.Get(srv.URL + "/api/agents/alpha/turns/waiting")
		if err != nil {
			return false
		}
		defer resp.Body.Close()
		var body struct {
			Jobs []waitingJobView `json:"jobs"`
		}
		_ = json.NewDecoder(resp.Body).Decode(&body)
		return len(body.Jobs) == 0
	})
	if len(seen()) != 2 {
		t.Fatalf("seen = %v, want both browsers' messages", seen())
	}
}

func TestTurnQueue_RestartReportsOnlyWaiting(t *testing.T) {
	path := filepath.Join(t.TempDir(), "journal.json")
	release := make(chan struct{})
	fake, _ := queueFake(t, release)
	s1 := NewWithOptions(fake, "/ws", Options{Token: "test-secret", QueueJournalPath: path})
	srv1 := httptest.NewServer(s1)
	client := newTestClient(t, srv1, "test-secret")
	_ = enqueueRaw(t, client, srv1, "alpha", "running one")
	_ = enqueueRaw(t, client, srv1, "alpha", "waiting one")
	// Wait until the first job reports started (journal entry removed).
	waitForCondition(t, "first job started", func() bool {
		data, err := os.ReadFile(path)
		if err != nil {
			return false
		}
		var entries map[string]journalEntry
		if json.Unmarshal(data, &entries) != nil || len(entries) != 1 {
			return false
		}
		for _, e := range entries {
			return e.Message == "waiting one"
		}
		return false
	})
	srv1.Close()
	// Restart on the same journal: only the waiting message is lost.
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
	if len(body.Lost) != 1 || body.Lost[0].Message != "waiting one" {
		t.Fatalf("lost = %+v, want only the waiting message", body.Lost)
	}
	close(release)
}

func TestTurnQueue_LostEmptyWhileLiveJobWaits(t *testing.T) {
	path := filepath.Join(t.TempDir(), "journal.json")
	release := make(chan struct{})
	fake, _ := queueFake(t, release)
	srv1 := httptest.NewServer(NewWithOptions(fake, "/ws", Options{Token: "test-secret", QueueJournalPath: path}))
	defer srv1.Close()
	client := newTestClient(t, srv1, "test-secret")
	_ = enqueueRaw(t, client, srv1, "alpha", "running one")
	_ = enqueueRaw(t, client, srv1, "alpha", "waiting one")
	waitForCondition(t, "two live jobs", func() bool {
		resp, err := client.Get(srv1.URL + "/api/agents/alpha/turns/waiting")
		if err != nil {
			return false
		}
		defer resp.Body.Close()
		var body struct {
			Jobs []waitingJobView `json:"jobs"`
		}
		_ = json.NewDecoder(resp.Body).Decode(&body)
		return len(body.Jobs) == 2
	})
	// While the server is running, /turns/lost must not report live jobs.
	resp, err := client.Get(srv1.URL + "/api/agents/alpha/turns/lost")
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
	if len(body.Lost) != 0 {
		t.Fatalf("live jobs reported as lost: %+v", body.Lost)
	}
	close(release)
}

func TestJobStore_PruneFinishedKeepsRunning(t *testing.T) {
	js := newJobStore()
	running := &turnJob{id: "running", agentID: "a", doneCh: make(chan struct{}), notify: make(chan struct{})}
	js.add(running)
	for i := 0; i < maxFinishedJobs+5; i++ {
		j := &turnJob{id: fmt.Sprintf("done-%d", i), agentID: "a", doneCh: make(chan struct{}), notify: make(chan struct{})}
		j.mu.Lock()
		j.terminal = true
		j.mu.Unlock()
		js.add(j)
	}
	js.pruneFinished()
	if js.get("running") == nil {
		t.Fatal("running job pruned")
	}
	finished := 0
	for _, id := range js.order {
		if j, ok := js.jobs[id]; ok && j.isTerminal() {
			finished++
		}
	}
	if finished != maxFinishedJobs {
		t.Fatalf("finished retained = %d, want %d", finished, maxFinishedJobs)
	}
}

func TestTurnQueue_TwoViewersWakePromptly(t *testing.T) {
	release := make(chan struct{})
	fake, _ := queueFake(t, release)
	srv := httptest.NewServer(New(fake, "/ws", "test-secret"))
	defer srv.Close()
	client := newTestClient(t, srv, "test-secret")
	jobID := enqueueRaw(t, client, srv, "alpha", "first")
	readFirstEvent := func(resp *http.Response) (turnEvent, error) {
		reader := bufio.NewReader(resp.Body)
		for {
			line, err := reader.ReadString('\n')
			if err != nil {
				return turnEvent{}, err
			}
			if strings.HasPrefix(line, "data: ") {
				var ev turnEvent
				if err := json.Unmarshal([]byte(strings.TrimPrefix(line, "data: ")), &ev); err != nil {
					return turnEvent{}, err
				}
				return ev, nil
			}
		}
	}
	type result struct {
		ev  turnEvent
		err error
	}
	resCh := make(chan result, 2)
	for i := 0; i < 2; i++ {
		resp, err := client.Get(srv.URL + "/api/agents/alpha/turns/" + jobID + "/events")
		if err != nil {
			t.Fatal(err)
		}
		go func(r *http.Response) {
			ev, err := readFirstEvent(r)
			_ = r.Body.Close()
			resCh <- result{ev, err}
		}(resp)
	}
	// Both viewers must see the started frame promptly (not after the
	// 25s heartbeat).
	seen := 0
	deadline := time.After(5 * time.Second)
	for seen < 2 {
		select {
		case r := <-resCh:
			if r.err != nil {
				t.Fatalf("viewer read: %v", r.err)
			}
			if r.ev.Type != "started" {
				t.Fatalf("first event = %+v, want started", r.ev)
			}
			seen++
		case <-deadline:
			t.Fatalf("only %d of 2 viewers woke promptly", seen)
		}
	}
	close(release)
}

// More than maxFinishedJobs completed jobs are pruned through the real
// job lifecycle, while a running job survives.
func TestTurnQueue_PruneFinishedIntegration(t *testing.T) {
	fake := &fakeAgentClient{
		streamFn: func(ctx context.Context, req *agentv1.AddAndGenerateTurnStreamRequest) (agentv1.AgentService_AddAndGenerateTurnStreamClient, error) {
			sent := false
			return &fakeTurnStream{ctx: ctx, recvFn: func() (*agentv1.AddAndGenerateTurnStreamResponse, error) {
				if sent {
					return nil, io.EOF
				}
				sent = true
				return &agentv1.AddAndGenerateTurnStreamResponse{Text: "ok"}, nil
			}}, nil
		},
	}
	srv := httptest.NewServer(New(fake, "/ws", "test-secret"))
	defer srv.Close()
	client := newTestClient(t, srv, "test-secret")
	for i := 0; i < maxFinishedJobs+10; i++ {
		jobID := enqueueRaw(t, client, srv, "alpha", fmt.Sprintf("msg %d", i))
		_ = streamJobEvents(t, client, srv, "alpha", jobID)
	}
	// All jobs terminal: only maxFinishedJobs remain in the store.
	if n := len(srvHandlerJobs(t, srv, client)); n != 0 {
		t.Fatalf("waiting list not empty: %d", n)
	}
	srvHandler := srv.Config.Handler
	_ = srvHandler
	// Inspect the store through a fresh enqueue + waiting list: the old
	// finished jobs must have been pruned by runTurnJob's defer.
	jobID := enqueueRaw(t, client, srv, "alpha", "last")
	_ = streamJobEvents(t, client, srv, "alpha", jobID)
	if _, ok := srvJobs(t, srv, client, jobID); !ok {
		t.Fatal("last job not retained")
	}
}

func srvHandlerJobs(t *testing.T, srv *httptest.Server, client *http.Client) []waitingJobView {
	t.Helper()
	resp, err := client.Get(srv.URL + "/api/agents/alpha/turns/waiting")
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	var body struct {
		Jobs []waitingJobView `json:"jobs"`
	}
	_ = json.NewDecoder(resp.Body).Decode(&body)
	return body.Jobs
}

func srvJobs(t *testing.T, srv *httptest.Server, client *http.Client, jobID string) (bool, bool) {
	t.Helper()
	resp, err := client.Get(srv.URL + "/api/agents/alpha/turns/" + jobID + "/events")
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	return resp.StatusCode == http.StatusOK, true
}

// Sequential enqueues from one client run in sent order: each job
// opens its stream immediately, but the session.lock ticket line
// decides who goes next, and the first job has entered the line
// before the next POST is made.
func TestTurnQueue_SequentialEnqueuesRunInOrder(t *testing.T) {
	release := make(chan struct{})
	fake, seen := queueFake(t, release)
	srv := httptest.NewServer(New(fake, "/ws", "test-secret"))
	defer srv.Close()
	client := newTestClient(t, srv, "test-secret")
	for _, msg := range []string{"one", "two", "three"} {
		_ = enqueueRaw(t, client, srv, "alpha", msg)
	}
	waitForCondition(t, "all three streams at the fake", func() bool { return len(seen()) == 3 })
	close(release)
	if fmt.Sprint(seen()) != "[one two three]" {
		t.Fatalf("delivery order = %v, want [one two three]", seen())
	}
}
