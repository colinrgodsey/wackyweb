package httpapi

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/cookiejar"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	agentv1 "github.com/colinrgodsey/wackypub/pkg/agent/v1"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/status"
)

type fakeAgentClient struct {
	mu                  sync.Mutex
	historyTurns        []*agentv1.SessionTurn
	lastAfterSeq        int64
	inspectLocksFn      func(ctx context.Context, req *agentv1.InspectAgentLocksRequest) (*agentv1.InspectAgentLocksResponse, error)
	streamFn            func(ctx context.Context, req *agentv1.AddAndGenerateTurnStreamRequest) (agentv1.AgentService_AddAndGenerateTurnStreamClient, error)
	cancelFn            func(ctx context.Context, req *agentv1.CancelTurnRequest) (*agentv1.CancelTurnResponse, error)
	listScratchpadsFn   func(ctx context.Context, req *agentv1.ListScratchpadsRequest) (*agentv1.ListScratchpadsResponse, error)
	getScratchpadFn     func(ctx context.Context, req *agentv1.GetScratchpadRequest) (*agentv1.GetScratchpadResponse, error)
	getScratchpadDataFn func(ctx context.Context, req *agentv1.GetScratchpadDataRequest) (*agentv1.GetScratchpadDataResponse, error)
	searchScratchpadFn  func(ctx context.Context, req *agentv1.SearchScratchpadRequest) (*agentv1.SearchScratchpadResponse, error)
	addMediaFn          func(ctx context.Context, req *agentv1.AddMediaRequest) (*agentv1.AddMediaResponse, error)
	subscribeSessionFn  func(ctx context.Context, req *agentv1.SubscribeSessionRequest) (agentv1.AgentService_SubscribeSessionClient, error)
}

func (f *fakeAgentClient) ListAgents(ctx context.Context, in *agentv1.ListAgentsRequest, opts ...grpc.CallOption) (*agentv1.ListAgentsResponse, error) {
	return &agentv1.ListAgentsResponse{AgentIds: []string{"alpha"}}, nil
}

func (f *fakeAgentClient) InspectAgent(ctx context.Context, in *agentv1.InspectAgentRequest, opts ...grpc.CallOption) (*agentv1.InspectAgentResponse, error) {
	return &agentv1.InspectAgentResponse{RuntimeJsonValid: true, SessionTurnCount: int32(len(f.historyTurns))}, nil
}

func (f *fakeAgentClient) InspectAgentLocks(ctx context.Context, in *agentv1.InspectAgentLocksRequest, opts ...grpc.CallOption) (*agentv1.InspectAgentLocksResponse, error) {
	if f.inspectLocksFn != nil {
		return f.inspectLocksFn(ctx, in)
	}
	return &agentv1.InspectAgentLocksResponse{}, nil
}

func (f *fakeAgentClient) ReadSession(ctx context.Context, in *agentv1.ReadSessionRequest, opts ...grpc.CallOption) (*agentv1.ReadSessionResponse, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.lastAfterSeq = in.GetAfterSeq()
	var out []*agentv1.SessionTurn
	for _, t := range f.historyTurns {
		if in.GetAfterSeq() == 0 || t.GetSeq() > in.GetAfterSeq() {
			out = append(out, t)
		}
	}
	return &agentv1.ReadSessionResponse{Turns: out}, nil
}

func (f *fakeAgentClient) AddAndGenerateTurnStream(ctx context.Context, in *agentv1.AddAndGenerateTurnStreamRequest, opts ...grpc.CallOption) (agentv1.AgentService_AddAndGenerateTurnStreamClient, error) {
	return f.streamFn(ctx, in)
}

func (f *fakeAgentClient) CancelTurn(ctx context.Context, in *agentv1.CancelTurnRequest, opts ...grpc.CallOption) (*agentv1.CancelTurnResponse, error) {
	return f.cancelFn(ctx, in)
}

func (f *fakeAgentClient) ListScratchpads(ctx context.Context, in *agentv1.ListScratchpadsRequest, opts ...grpc.CallOption) (*agentv1.ListScratchpadsResponse, error) {
	return f.listScratchpadsFn(ctx, in)
}

func (f *fakeAgentClient) GetScratchpad(ctx context.Context, in *agentv1.GetScratchpadRequest, opts ...grpc.CallOption) (*agentv1.GetScratchpadResponse, error) {
	return f.getScratchpadFn(ctx, in)
}

func (f *fakeAgentClient) GetScratchpadData(ctx context.Context, in *agentv1.GetScratchpadDataRequest, opts ...grpc.CallOption) (*agentv1.GetScratchpadDataResponse, error) {
	if f.getScratchpadDataFn == nil {
		return nil, status.Error(codes.Unimplemented, "GetScratchpadData not configured in fake")
	}
	return f.getScratchpadDataFn(ctx, in)
}

func (f *fakeAgentClient) SearchScratchpad(ctx context.Context, in *agentv1.SearchScratchpadRequest, opts ...grpc.CallOption) (*agentv1.SearchScratchpadResponse, error) {
	return f.searchScratchpadFn(ctx, in)
}

func (f *fakeAgentClient) AddMedia(ctx context.Context, in *agentv1.AddMediaRequest, opts ...grpc.CallOption) (*agentv1.AddMediaResponse, error) {
	return f.addMediaFn(ctx, in)
}

func (f *fakeAgentClient) SubscribeSession(ctx context.Context, in *agentv1.SubscribeSessionRequest, opts ...grpc.CallOption) (agentv1.AgentService_SubscribeSessionClient, error) {
	if f.subscribeSessionFn != nil {
		return f.subscribeSessionFn(ctx, in)
	}
	return nil, errors.New("not configured in fake")
}

type fakeTurnStream struct {
	ctx    context.Context
	recvFn func() (*agentv1.AddAndGenerateTurnStreamResponse, error)
}

func (s *fakeTurnStream) Recv() (*agentv1.AddAndGenerateTurnStreamResponse, error) {
	return s.recvFn()
}
func (s *fakeTurnStream) Header() (metadata.MD, error) { return nil, nil }
func (s *fakeTurnStream) Trailer() metadata.MD         { return nil }
func (s *fakeTurnStream) CloseSend() error             { return nil }
func (s *fakeTurnStream) Context() context.Context     { return s.ctx }
func (s *fakeTurnStream) SendMsg(any) error            { return nil }
func (s *fakeTurnStream) RecvMsg(any) error            { return nil }

func newTestClient(t *testing.T, srv *httptest.Server, token string) *http.Client {
	t.Helper()
	jar, err := cookiejar.New(nil)
	if err != nil {
		t.Fatal(err)
	}
	client := &http.Client{Jar: jar}
	resp, err := client.Post(srv.URL+"/login", "application/json", strings.NewReader(`{"token":"`+token+`"}`))
	if err != nil {
		t.Fatalf("login request: %v", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusNoContent {
		t.Fatalf("login status = %d, want 204", resp.StatusCode)
	}
	if got := resp.Header.Get("X-Content-Type-Options"); got != "nosniff" {
		t.Fatalf("X-Content-Type-Options = %q, want nosniff", got)
	}
	if got := resp.Header.Get("X-Frame-Options"); got != "DENY" {
		t.Fatalf("X-Frame-Options = %q, want DENY", got)
	}
	if got := resp.Header.Get("Referrer-Policy"); got != "no-referrer" {
		t.Fatalf("Referrer-Policy = %q, want no-referrer", got)
	}
	cookies := resp.Cookies()
	if len(cookies) != 1 || !cookies[0].HttpOnly || cookies[0].SameSite != http.SameSiteStrictMode || cookies[0].Secure || cookies[0].MaxAge <= 0 {
		t.Fatalf("unexpected login cookie: %+v", cookies)
	}
	return client
}

func readSSE(t *testing.T, r io.Reader) []turnEvent {
	t.Helper()
	var events []turnEvent
	sc := bufio.NewScanner(r)
	for sc.Scan() {
		line := sc.Text()
		if !strings.HasPrefix(line, "data: ") {
			continue
		}
		var ev turnEvent
		if err := json.Unmarshal([]byte(strings.TrimPrefix(line, "data: ")), &ev); err != nil {
			t.Fatalf("unmarshal sse %q: %v", line, err)
		}
		events = append(events, ev)
	}
	if err := sc.Err(); err != nil {
		t.Fatalf("scan sse: %v", err)
	}
	return events
}

func TestM2RoutesRequireAuth(t *testing.T) {
	srv := httptest.NewServer(New(&fakeAgentClient{}, "/ws", "test-secret"))
	defer srv.Close()

	reqs := []struct {
		method string
		path   string
		body   string
	}{
		{"GET", "/api/agents/alpha/history", ""},
		{"POST", "/api/agents/alpha/turns", `{"message":"hi"}`},
		{"POST", "/api/agents/alpha/cancel", ""},
	}
	for _, tc := range reqs {
		req, _ := http.NewRequest(tc.method, srv.URL+tc.path, strings.NewReader(tc.body))
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatalf("%s %s: %v", tc.method, tc.path, err)
		}
		resp.Body.Close()
		if resp.StatusCode != http.StatusUnauthorized {
			t.Fatalf("%s %s unauth status = %d, want 401", tc.method, tc.path, resp.StatusCode)
		}
	}
}

func TestHistoryAndAfterSeq(t *testing.T) {
	fake := &fakeAgentClient{
		historyTurns: []*agentv1.SessionTurn{
			{Seq: 1, Role: "user", ContentJson: `{"parts":[{"text":"first"}]}`},
			{Seq: 2, Role: "model", ContentJson: `{"parts":[{"text":"reply"}]}`},
			{Seq: 3, Role: "user", ContentJson: `{"parts":[{"text":"second"}]}`},
		},
	}
	srv := httptest.NewServer(New(fake, "/ws", "test-secret"))
	defer srv.Close()
	client := newTestClient(t, srv, "test-secret")

	// Full history.
	resp, err := client.Get(srv.URL + "/api/agents/alpha/history")
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("history status = %d, want 200", resp.StatusCode)
	}
	if cc := resp.Header.Get("Cache-Control"); cc != "no-store" {
		t.Fatalf("Cache-Control = %q, want no-store", cc)
	}
	var all []historyTurn
	if err := json.NewDecoder(resp.Body).Decode(&all); err != nil {
		t.Fatal(err)
	}
	if len(all) != 3 || all[0].Text != "first" || all[2].Seq != 3 {
		t.Fatalf("unexpected history: %+v", all)
	}

	// Incremental history with after_seq.
	resp2, err := client.Get(srv.URL + "/api/agents/alpha/history?after_seq=2")
	if err != nil {
		t.Fatal(err)
	}
	defer resp2.Body.Close()
	var delta []historyTurn
	if err := json.NewDecoder(resp2.Body).Decode(&delta); err != nil {
		t.Fatal(err)
	}
	if len(delta) != 1 || delta[0].Seq != 3 || delta[0].Text != "second" {
		t.Fatalf("unexpected delta: %+v", delta)
	}
	if fake.lastAfterSeq != 2 {
		t.Fatalf("ReadSession after_seq = %d, want 2", fake.lastAfterSeq)
	}

	// Invalid after_seq values rejected.
	for _, bad := range []string{"-1", "abc"} {
		r, err := client.Get(srv.URL + "/api/agents/alpha/history?after_seq=" + bad)
		if err != nil {
			t.Fatal(err)
		}
		r.Body.Close()
		if r.StatusCode != http.StatusBadRequest {
			t.Fatalf("after_seq=%s status = %d, want 400", bad, r.StatusCode)
		}
	}
}

// enqueueAndStream posts a turn, asserts a 202 with a job id, and
// streams that job's events.
func enqueueAndStream(t *testing.T, client *http.Client, srv *httptest.Server, agentID, message string) ([]turnEvent, int) {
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
		Ahead int    `json:"ahead"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&ack); err != nil {
		t.Fatal(err)
	}
	evResp, err := client.Get(srv.URL + "/api/agents/" + agentID + "/turns/" + ack.JobID + "/events")
	if err != nil {
		t.Fatal(err)
	}
	defer evResp.Body.Close()
	if evResp.StatusCode != http.StatusOK {
		t.Fatalf("events status = %d, want 200", evResp.StatusCode)
	}
	return readSSE(t, evResp.Body), ack.Ahead
}

func TestSendTurnStreamAndSkipUsageChunk(t *testing.T) {
	chunks := []*agentv1.AddAndGenerateTurnStreamResponse{
		{Text: "hello "},
		{ToolCall: &agentv1.ToolCall{ToolName: "lookup", ArgsSummary: "k=v"}},
		{ToolCallUpdate: &agentv1.ToolCallUpdate{ToolName: "lookup", Status: "ok", ResultHead: "found"}},
		{Warning: "slow hook"},
		{Text: "world"},
		{Usage: &agentv1.TurnUsage{PromptTokens: 10, CompletionTokens: 5}}, // should be skipped (no empty text frame)
	}
	idx := 0
	fake := &fakeAgentClient{
		streamFn: func(ctx context.Context, req *agentv1.AddAndGenerateTurnStreamRequest) (agentv1.AgentService_AddAndGenerateTurnStreamClient, error) {
			if req.GetAgentId() != "alpha" || req.GetUserMessage() != "ping" || req.GetWorkspaceDir() != "/ws" {
				return nil, errors.New("unexpected request fields")
			}
			return &fakeTurnStream{
				ctx: ctx,
				recvFn: func() (*agentv1.AddAndGenerateTurnStreamResponse, error) {
					if idx >= len(chunks) {
						return nil, io.EOF
					}
					c := chunks[idx]
					idx++
					return c, nil
				},
			}, nil
		},
	}
	srv := httptest.NewServer(New(fake, "/ws", "test-secret"))
	defer srv.Close()
	client := newTestClient(t, srv, "test-secret")

	// Reject whitespace-only message.
	badResp, err := client.Post(srv.URL+"/api/agents/alpha/turns", "application/json", strings.NewReader(`{"message":"   "}`))
	if err != nil {
		t.Fatal(err)
	}
	badResp.Body.Close()
	if badResp.StatusCode != http.StatusBadRequest {
		t.Fatalf("blank message status = %d, want 400", badResp.StatusCode)
	}

	events, ahead := enqueueAndStream(t, client, srv, "alpha", "ping")
	if ahead != 0 {
		t.Fatalf("first enqueue ahead = %d, want 0", ahead)
	}
	if len(events) != 6 {
		t.Fatalf("got %d events (%+v), want 6", len(events), events)
	}
	if events[0].Type != "text" || events[0].Text != "hello " {
		t.Fatalf("event[0] = %+v", events[0])
	}
	if events[1].Type != "tool_call" || events[1].Tool != "lookup" {
		t.Fatalf("event[1] = %+v", events[1])
	}
	if events[2].Type != "tool_update" || events[2].Status != "ok" {
		t.Fatalf("event[2] = %+v", events[2])
	}
	if events[3].Type != "warning" || events[3].Text != "slow hook" {
		t.Fatalf("event[3] = %+v", events[3])
	}
	if events[4].Type != "text" || events[4].Text != "world" {
		t.Fatalf("event[4] = %+v", events[4])
	}
	if events[5].Type != "done" {
		t.Fatalf("event[5] = %+v, want done", events[5])
	}
}

func TestCancelInFlightTurnAndNoInFlightConflict(t *testing.T) {
	started := make(chan struct{})
	cancelled := make(chan struct{})
	var closeOnce sync.Once

	fake := &fakeAgentClient{
		streamFn: func(ctx context.Context, req *agentv1.AddAndGenerateTurnStreamRequest) (agentv1.AgentService_AddAndGenerateTurnStreamClient, error) {
			sentFirst := false
			return &fakeTurnStream{
				ctx: ctx,
				recvFn: func() (*agentv1.AddAndGenerateTurnStreamResponse, error) {
					if !sentFirst {
						sentFirst = true
						close(started)
						return &agentv1.AddAndGenerateTurnStreamResponse{Text: "partial "}, nil
					}
					select {
					case <-cancelled:
						return nil, status.Error(codes.Canceled, "turn cancelled")
					case <-ctx.Done():
						return nil, ctx.Err()
					}
				},
			}, nil
		},
		cancelFn: func(ctx context.Context, req *agentv1.CancelTurnRequest) (*agentv1.CancelTurnResponse, error) {
			select {
			case <-cancelled:
				return nil, errors.New(`no in-flight turn for agent "alpha"`)
			default:
				closeOnce.Do(func() { close(cancelled) })
				return &agentv1.CancelTurnResponse{}, nil
			}
		},
	}

	srv := httptest.NewServer(New(fake, "/ws", "test-secret"))
	defer srv.Close()
	client := newTestClient(t, srv, "test-secret")

	type streamResult struct {
		events []turnEvent
		err    error
	}
	resCh := make(chan streamResult, 1)
	go func() {
		resp, err := client.Post(srv.URL+"/api/agents/alpha/turns", "application/json", strings.NewReader(`{"message":"long task"}`))
		if err != nil {
			resCh <- streamResult{err: err}
			return
		}
		var ack struct {
			JobID string `json:"job_id"`
		}
		if err := json.NewDecoder(resp.Body).Decode(&ack); err != nil {
			_ = resp.Body.Close()
			resCh <- streamResult{err: err}
			return
		}
		_ = resp.Body.Close()
		evResp, err := client.Get(srv.URL + "/api/agents/alpha/turns/" + ack.JobID + "/events")
		if err != nil {
			resCh <- streamResult{err: err}
			return
		}
		defer evResp.Body.Close()
		resCh <- streamResult{events: readSSE(t, evResp.Body)}
	}()

	select {
	case <-started:
	case <-time.After(3 * time.Second):
		t.Fatal("stream did not start")
	}

	// Cancel in-flight turn -> 204.
	cResp, err := client.Post(srv.URL+"/api/agents/alpha/cancel", "", nil)
	if err != nil {
		t.Fatal(err)
	}
	cResp.Body.Close()
	if cResp.StatusCode != http.StatusNoContent {
		t.Fatalf("cancel status = %d, want 204", cResp.StatusCode)
	}

	select {
	case res := <-resCh:
		if res.err != nil {
			t.Fatalf("stream request error: %v", res.err)
		}
		if len(res.events) != 2 || res.events[0].Type != "text" || res.events[1].Type != "cancelled" {
			t.Fatalf("events after cancel = %+v, want [text, cancelled]", res.events)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("stream did not finish after cancel")
	}

	// Second cancel when nothing is in flight -> 409 Conflict.
	cResp2, err := client.Post(srv.URL+"/api/agents/alpha/cancel", "", nil)
	if err != nil {
		t.Fatal(err)
	}
	cResp2.Body.Close()
	if cResp2.StatusCode != http.StatusConflict {
		t.Fatalf("second cancel status = %d, want 409", cResp2.StatusCode)
	}
}
