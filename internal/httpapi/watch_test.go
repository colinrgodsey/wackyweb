package httpapi

import (
	"bufio"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	agentv1 "github.com/colinrgodsey/wackypub/pkg/agent/v1"
	"google.golang.org/grpc/metadata"
)

type fakeWatchStream struct {
	ctx    context.Context
	recvFn func() (*agentv1.SubscribeSessionResponse, error)
}

func (s *fakeWatchStream) Recv() (*agentv1.SubscribeSessionResponse, error) {
	return s.recvFn()
}
func (s *fakeWatchStream) Header() (metadata.MD, error) { return nil, nil }
func (s *fakeWatchStream) Trailer() metadata.MD         { return nil }
func (s *fakeWatchStream) CloseSend() error             { return nil }
func (s *fakeWatchStream) Context() context.Context     { return s.ctx }
func (s *fakeWatchStream) SendMsg(any) error            { return nil }
func (s *fakeWatchStream) RecvMsg(any) error            { return nil }

func readWatchEvents(t *testing.T, r io.Reader) ([]watchEvent, string) {
	t.Helper()
	var events []watchEvent
	var raw strings.Builder
	sc := bufio.NewScanner(r)
	sc.Buffer(make([]byte, 0, 64*1024), 1024*1024)
	for sc.Scan() {
		line := sc.Text()
		raw.WriteString(line)
		raw.WriteByte('\n')
		if !strings.HasPrefix(line, "data: ") {
			continue
		}
		var ev watchEvent
		if err := json.Unmarshal([]byte(strings.TrimPrefix(line, "data: ")), &ev); err != nil {
			t.Fatalf("unmarshal watch event %q: %v", line, err)
		}
		events = append(events, ev)
	}
	if err := sc.Err(); err != nil {
		t.Fatalf("scan watch sse: %v", err)
	}
	return events, raw.String()
}

func TestWatchSession_AuthAndValidation(t *testing.T) {
	srv := httptest.NewServer(New(&fakeAgentClient{}, "/ws", "test-secret"))
	defer srv.Close()

	// Unauthenticated request must return 401.
	resp, err := http.Get(srv.URL + "/api/agents/alpha/watch")
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("unauth watch status = %d, want 401", resp.StatusCode)
	}

	client := newTestClient(t, srv, "test-secret")
	for _, path := range []string{
		"/api/agents/bad..agent/watch",
		"/api/agents/-leading/watch",
		"/api/agents/alpha/watch?since_seq=-1",
		"/api/agents/alpha/watch?since_seq=notanumber",
		"/api/agents/alpha/watch?live_only=maybe",
	} {
		r, err := client.Get(srv.URL + path)
		if err != nil {
			t.Fatalf("GET %s: %v", path, err)
		}
		r.Body.Close()
		if r.StatusCode != http.StatusBadRequest {
			t.Fatalf("GET %s = %d, want 400", path, r.StatusCode)
		}
	}
}

func TestWatchSession_StreamsSanitizedEventsAndKeepalive(t *testing.T) {
	prevHB := sseHeartbeatInterval
	sseHeartbeatInterval = 25 * time.Millisecond
	t.Cleanup(func() { sseHeartbeatInterval = prevHB })

	var gotSinceSeq int64
	frames := []*agentv1.SubscribeSessionResponse{
		{
			Event: &agentv1.SessionEvent{
				Seq: 11,
				Raw: `{"secret_raw_marker":"MUST_NOT_LEAK"}`,
				Event: &agentv1.SessionEvent_Turn{
					Turn: &agentv1.SessionTurn{
						Seq:         11,
						Role:        "user",
						ContentJson: `{"parts":[{"text":"Check <SCRATCHPAD_EXPAND id=\"abcd\" />"}]}`,
					},
				},
			},
		},
		{
			Event: &agentv1.SessionEvent{
				Seq: 12,
				Event: &agentv1.SessionEvent_ToolCall{
					ToolCall: &agentv1.ToolCall{
						CallId:      "c1",
						ToolName:    "run_command",
						ArgsSummary: `{"command":"sleep","args":["10"]}`,
					},
				},
			},
		},
		{
			Event: &agentv1.SessionEvent{
				Seq: 13,
				Event: &agentv1.SessionEvent_ToolCallUpdate{
					ToolCallUpdate: &agentv1.ToolCallUpdate{
						CallId:     "c1",
						ToolName:   "run_command",
						Status:     "completed",
						ResultHead: "ok",
					},
				},
			},
		},
		{
			Event: &agentv1.SessionEvent{
				Event: &agentv1.SessionEvent_TokenDelta{TokenDelta: "Hello "},
			},
		},
		{
			Event: &agentv1.SessionEvent{
				Event: &agentv1.SessionEvent_Progress{Progress: "working"},
			},
		},
		{
			Event: &agentv1.SessionEvent{
				Event: &agentv1.SessionEvent_Usage{
					Usage: &agentv1.TurnUsage{
						PromptTokens:     100,
						CompletionTokens: 20,
						TotalTokens:      120,
						Backend:          "SECRET_HOST_BACKEND",
					},
				},
			},
		},
		{
			Event: &agentv1.SessionEvent{
				Seq: 14,
				Event: &agentv1.SessionEvent_Compaction{
					Compaction: &agentv1.CompactionEvent{
						BaselineSeq:    14,
						Summary:        "Compacted earlier context.",
						CompactedTurns: 10,
					},
				},
			},
		},
	}

	fake := &fakeAgentClient{
		subscribeSessionFn: func(ctx context.Context, req *agentv1.SubscribeSessionRequest) (agentv1.AgentService_SubscribeSessionClient, error) {
			gotSinceSeq = req.GetSinceSeq()
			idx := 0
			return &fakeWatchStream{
				ctx: ctx,
				recvFn: func() (*agentv1.SubscribeSessionResponse, error) {
					if idx == 1 {
						// Brief pause so at least one SSE keepalive comment fires.
						select {
						case <-time.After(70 * time.Millisecond):
						case <-ctx.Done():
							return nil, ctx.Err()
						}
					}
					if idx >= len(frames) {
						return nil, io.EOF
					}
					f := frames[idx]
					idx++
					return f, nil
				},
			}, nil
		},
	}

	srv := httptest.NewServer(New(fake, "/ws", "test-secret"))
	defer srv.Close()
	client := newTestClient(t, srv, "test-secret")

	resp, err := client.Get(srv.URL + "/api/agents/alpha/watch?since_seq=10")
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status = %d, want 200", resp.StatusCode)
	}
	if ct := resp.Header.Get("Content-Type"); ct != "text/event-stream" {
		t.Fatalf("Content-Type = %q, want text/event-stream", ct)
	}
	if cc := resp.Header.Get("Cache-Control"); cc != "no-store" {
		t.Fatalf("Cache-Control = %q, want no-store", cc)
	}
	if gotSinceSeq != 10 {
		t.Fatalf("SubscribeSession since_seq = %d, want 10", gotSinceSeq)
	}

	events, raw := readWatchEvents(t, resp.Body)
	if !strings.Contains(raw, ": keepalive\n") {
		t.Fatalf("expected SSE keepalive comment in stream, got:\n%s", raw)
	}
	if strings.Contains(raw, "MUST_NOT_LEAK") || strings.Contains(raw, "SECRET_HOST_BACKEND") || strings.Contains(raw, "test-secret") {
		t.Fatalf("watch stream leaked unsanitized fields:\n%s", raw)
	}
	wantTypes := []string{"turn", "tool_call", "tool_update", "token_delta", "progress", "usage", "compaction"}
	if len(events) != len(wantTypes) {
		t.Fatalf("got %d events (%+v), want %d", len(events), events, len(wantTypes))
	}
	for i, wt := range wantTypes {
		if events[i].Type != wt {
			t.Errorf("event[%d].Type = %q, want %q", i, events[i].Type, wt)
		}
	}
	// Verify sentinel segments are parsed on watched turns just like /history.
	if events[0].Turn == nil || len(events[0].Turn.Parts) != 1 || len(events[0].Turn.Parts[0].Segments) != 2 {
		t.Fatalf("expected sentinel segments on watched turn, got %+v", events[0].Turn)
	}
	if events[5].Usage == nil || events[5].Usage.TotalTokens != 120 {
		t.Fatalf("unexpected usage payload: %+v", events[5].Usage)
	}
	if events[6].Compaction == nil || events[6].Compaction.CompactedTurns != 10 {
		t.Fatalf("unexpected compaction payload: %+v", events[6].Compaction)
	}
}

func TestWatchSession_ResyncNotices(t *testing.T) {
	frames := []*agentv1.SubscribeSessionResponse{
		{Rewound: true, RolledBack: true},
		{DroppedEvents: 5},
	}
	fake := &fakeAgentClient{
		subscribeSessionFn: func(ctx context.Context, _ *agentv1.SubscribeSessionRequest) (agentv1.AgentService_SubscribeSessionClient, error) {
			idx := 0
			return &fakeWatchStream{
				ctx: ctx,
				recvFn: func() (*agentv1.SubscribeSessionResponse, error) {
					if idx >= len(frames) {
						return nil, io.EOF
					}
					f := frames[idx]
					idx++
					return f, nil
				},
			}, nil
		},
	}
	srv := httptest.NewServer(New(fake, "/ws", "test-secret"))
	defer srv.Close()
	client := newTestClient(t, srv, "test-secret")

	resp, err := client.Get(srv.URL + "/api/agents/alpha/watch?since_seq=99")
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()

	events, _ := readWatchEvents(t, resp.Body)
	if len(events) != 2 {
		t.Fatalf("got %d events, want 2: %+v", len(events), events)
	}
	if events[0].Type != "resync" || !events[0].Rewound || !events[0].RolledBack {
		t.Fatalf("event[0] = %+v, want resync rewound+rolledBack", events[0])
	}
	if events[1].Type != "resync" || events[1].DroppedEvents != 5 {
		t.Fatalf("event[1] = %+v, want resync droppedEvents=5", events[1])
	}
}

func TestWatchSession_TwoTabsStayLiveCleanupAndPerSessionCap(t *testing.T) {
	prevCap := maxWatchSubsPerSession
	maxWatchSubsPerSession = 2
	t.Cleanup(func() { maxWatchSubsPerSession = prevCap })

	var (
		mu      sync.Mutex
		streams []chan *agentv1.SubscribeSessionResponse
	)
	fake := &fakeAgentClient{
		subscribeSessionFn: func(ctx context.Context, _ *agentv1.SubscribeSessionRequest) (agentv1.AgentService_SubscribeSessionClient, error) {
			ch := make(chan *agentv1.SubscribeSessionResponse, 4)
			mu.Lock()
			streams = append(streams, ch)
			mu.Unlock()
			return &fakeWatchStream{
				ctx: ctx,
				recvFn: func() (*agentv1.SubscribeSessionResponse, error) {
					select {
					case <-ctx.Done():
						return nil, ctx.Err()
					case msg, ok := <-ch:
						if !ok {
							return nil, io.EOF
						}
						return msg, nil
					}
				},
			}, nil
		},
	}

	gw := New(fake, "/ws", "test-secret")
	srv := httptest.NewServer(gw)
	defer srv.Close()
	client := newTestClient(t, srv, "test-secret")

	openTab := func() (*http.Response, context.CancelFunc, *bufio.Scanner) {
		ctx, cancel := context.WithCancel(context.Background())
		req, _ := http.NewRequestWithContext(ctx, http.MethodGet, srv.URL+"/api/agents/alpha/watch?since_seq=0", nil)
		resp, err := client.Do(req)
		if err != nil {
			cancel()
			t.Fatalf("open watch tab: %v", err)
		}
		if resp.StatusCode != http.StatusOK {
			resp.Body.Close()
			cancel()
			t.Fatalf("open watch tab status = %d, want 200", resp.StatusCode)
		}
		return resp, cancel, bufio.NewScanner(resp.Body)
	}

	waitForCount := func(want int) {
		deadline := time.Now().Add(2 * time.Second)
		for time.Now().Before(deadline) {
			if gw.ActiveWatchCount() == want && gw.ActiveWatchCountForAgent("alpha") == want {
				return
			}
			time.Sleep(15 * time.Millisecond)
		}
		t.Fatalf("ActiveWatchCount=%d forAgent=%d, want %d", gw.ActiveWatchCount(), gw.ActiveWatchCountForAgent("alpha"), want)
	}

	r1, c1, sc1 := openTab()
	r2, c2, sc2 := openTab()
	waitForCount(2)

	// 3rd tab on same session exceeds maxWatchSubsPerSession=2 -> 429.
	r3, err := client.Get(srv.URL + "/api/agents/alpha/watch?since_seq=0")
	if err != nil {
		t.Fatal(err)
	}
	r3.Body.Close()
	if r3.StatusCode != http.StatusTooManyRequests {
		t.Fatalf("3rd watch tab status = %d, want 429", r3.StatusCode)
	}

	// Both open tabs receive live events simultaneously.
	ev1 := &agentv1.SubscribeSessionResponse{
		Event: &agentv1.SessionEvent{Event: &agentv1.SessionEvent_TokenDelta{TokenDelta: "ping-both"}},
	}
	mu.Lock()
	for _, ch := range streams {
		ch <- ev1
	}
	mu.Unlock()

	readOneData := func(sc *bufio.Scanner) string {
		for sc.Scan() {
			line := sc.Text()
			if strings.HasPrefix(line, "data: ") {
				return line
			}
		}
		t.Fatalf("stream ended before data line: err=%v", sc.Err())
		return ""
	}
	if line := readOneData(sc1); !strings.Contains(line, "ping-both") {
		t.Fatalf("tab 1 got %q, want ping-both", line)
	}
	if line := readOneData(sc2); !strings.Contains(line, "ping-both") {
		t.Fatalf("tab 2 got %q, want ping-both", line)
	}

	// Closing tab 1 releases its server-side subscription while tab 2 remains live.
	c1()
	r1.Body.Close()
	waitForCount(1)

	mu.Lock()
	streams[1] <- &agentv1.SubscribeSessionResponse{
		Event: &agentv1.SessionEvent{Event: &agentv1.SessionEvent_TokenDelta{TokenDelta: "still-alive"}},
	}
	mu.Unlock()
	if line := readOneData(sc2); !strings.Contains(line, "still-alive") {
		t.Fatalf("tab 2 got %q, want still-alive", line)
	}

	// Closing tab 2 drops active subscription count to 0.
	c2()
	r2.Body.Close()
	waitForCount(0)
}
