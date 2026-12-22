package httpapi

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"time"

	agentv1 "github.com/colinrgodsey/wackypub/pkg/agent/v1"

	"github.com/colinrgodsey/wackyweb/internal/auth"
	"github.com/colinrgodsey/wackyweb/internal/sessionview"
)

var (
	// maxWatchSubsPerSession bounds concurrent live watch streams per authenticated session
	// (enough for multiple open tabs per agent while preventing runaway stream exhaustion).
	maxWatchSubsPerSession = 8

	// maxWatchSubsTotal bounds total concurrent live watch streams across all sessions.
	maxWatchSubsTotal = 64
)

type watchUsage struct {
	PromptTokens     int64 `json:"promptTokens,omitempty"`
	CompletionTokens int64 `json:"completionTokens,omitempty"`
	TotalTokens      int64 `json:"totalTokens,omitempty"`
}

type watchCompaction struct {
	BaselineSeq    int64        `json:"baselineSeq,omitempty"`
	Summary        string       `json:"summary,omitempty"`
	CompactedTurns int32        `json:"compactedTurns,omitempty"`
	Turn           *historyTurn `json:"turn,omitempty"`
}

// watchEvent is one sanitized Server-Sent Event pushed from SubscribeSession (D118).
// Deliberately omits raw JSONL lines, agent_dir paths, holder PIDs, tokens, and backend names.
type watchEvent struct {
	Type          string           `json:"type"` // "turn" | "tool_call" | "tool_update" | "compaction" | "token_delta" | "progress" | "usage" | "resync" | "error"
	Seq           int64            `json:"seq,omitempty"`
	Turn          *historyTurn     `json:"turn,omitempty"`
	CallID        string           `json:"callId,omitempty"`
	Tool          string           `json:"tool,omitempty"`
	Summary       string           `json:"summary,omitempty"`
	Status        string           `json:"status,omitempty"`
	Text          string           `json:"text,omitempty"`
	Compaction    *watchCompaction `json:"compaction,omitempty"`
	Usage         *watchUsage      `json:"usage,omitempty"`
	Rewound       bool             `json:"rewound,omitempty"`
	RolledBack    bool             `json:"rolledBack,omitempty"`
	DroppedEvents int64            `json:"droppedEvents,omitempty"`
	Error         string           `json:"error,omitempty"`
}

type watchTracker struct {
	mu        sync.Mutex
	total     int
	bySession map[string]int
	byAgent   map[string]int
}

func (wt *watchTracker) acquire(sessionKey, agentID string) bool {
	wt.mu.Lock()
	defer wt.mu.Unlock()
	if wt.total >= maxWatchSubsTotal {
		return false
	}
	if wt.bySession == nil {
		wt.bySession = make(map[string]int)
		wt.byAgent = make(map[string]int)
	}
	if wt.bySession[sessionKey] >= maxWatchSubsPerSession {
		return false
	}
	wt.total++
	wt.bySession[sessionKey]++
	wt.byAgent[agentID]++
	return true
}

func (wt *watchTracker) release(sessionKey, agentID string) {
	wt.mu.Lock()
	defer wt.mu.Unlock()
	if wt.total > 0 {
		wt.total--
	}
	if n := wt.bySession[sessionKey]; n <= 1 {
		delete(wt.bySession, sessionKey)
	} else {
		wt.bySession[sessionKey] = n - 1
	}
	if n := wt.byAgent[agentID]; n <= 1 {
		delete(wt.byAgent, agentID)
	} else {
		wt.byAgent[agentID] = n - 1
	}
}

func (wt *watchTracker) count() int {
	wt.mu.Lock()
	defer wt.mu.Unlock()
	return wt.total
}

func (wt *watchTracker) countForAgent(agentID string) int {
	wt.mu.Lock()
	defer wt.mu.Unlock()
	return wt.byAgent[agentID]
}

// ActiveWatchCount returns the number of currently open live session watch streams.
func (s *Server) ActiveWatchCount() int {
	return s.watches.count()
}

// ActiveWatchCountForAgent returns the number of open watch streams for agentID.
func (s *Server) ActiveWatchCountForAgent(agentID string) int {
	return s.watches.countForAgent(agentID)
}

// handleWatchSession serves GET /api/agents/{id}/watch?since_seq=N behind session auth,
// proxying AgentService.SubscribeSession as sanitized Server-Sent Events with periodic
// keepalives and bounded per-session concurrency.
func (s *Server) handleWatchSession(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	if !sessionview.IsValidSentinelID(id) {
		http.Error(w, "invalid agent id", http.StatusBadRequest)
		return
	}

	liveOnly := false
	if raw := strings.TrimSpace(r.URL.Query().Get("live_only")); raw != "" {
		v, berr := strconv.ParseBool(raw)
		if berr != nil {
			http.Error(w, "bad live_only", http.StatusBadRequest)
			return
		}
		liveOnly = v
	}

	sinceSeq, err := parseSinceSeq(r)
	if err != nil {
		http.Error(w, "bad since_seq", http.StatusBadRequest)
		return
	}

	sessionKey := ""
	if c, err := r.Cookie(auth.SessionCookieName); err == nil {
		sessionKey = c.Value
	}
	if !s.watches.acquire(sessionKey, id) {
		http.Error(w, "too many active watch subscriptions", http.StatusTooManyRequests)
		return
	}
	defer s.watches.release(sessionKey, id)

	streamCtx, streamCancel := context.WithCancel(r.Context())
	defer streamCancel()

	subReq := &agentv1.SubscribeSessionRequest{
		AgentId:      id,
		WorkspaceDir: s.wsDir,
	}
	if liveOnly {
		subReq.Cursor = &agentv1.SubscribeSessionRequest_LiveOnly{LiveOnly: true}
	} else {
		subReq.Cursor = &agentv1.SubscribeSessionRequest_SinceSeq{SinceSeq: sinceSeq}
	}
	stream, err := s.agents.SubscribeSession(streamCtx, subReq)
	if err != nil {
		http.Error(w, "subscribing to session failed", http.StatusBadGateway)
		return
	}

	w.Header().Set("Content-Type", "text/event-stream")
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("X-Accel-Buffering", "no")
	w.WriteHeader(http.StatusOK)
	flusher, canFlush := w.(http.Flusher)
	if canFlush {
		flusher.Flush()
	}

	type recvResult struct {
		resp *agentv1.SubscribeSessionResponse
		err  error
	}
	recvCh := make(chan recvResult, 1)
	go func() {
		defer close(recvCh)
		for {
			resp, rerr := stream.Recv()
			select {
			case recvCh <- recvResult{resp: resp, err: rerr}:
			case <-streamCtx.Done():
				return
			}
			if rerr != nil {
				return
			}
		}
	}()

	heartbeat := time.NewTicker(sseHeartbeatInterval)
	defer heartbeat.Stop()

	for {
		select {
		case <-r.Context().Done():
			return
		case <-heartbeat.C:
			if _, err := io.WriteString(w, ": keepalive\n\n"); err != nil {
				return
			}
			if canFlush {
				flusher.Flush()
			}
		case item, ok := <-recvCh:
			if !ok {
				return
			}
			if item.err == io.EOF {
				return
			}
			if item.err != nil {
				if r.Context().Err() != nil {
					return
				}
				_ = writeWatchEvent(w, flusher, canFlush, watchEvent{
					Type:  "error",
					Error: "watch stream interrupted",
				})
				return
			}
			resp := item.resp
			if resp == nil {
				continue
			}
			if resp.GetRewound() || resp.GetRolledBack() || resp.GetDroppedEvents() > 0 {
				if err := writeWatchEvent(w, flusher, canFlush, watchEvent{
					Type:          "resync",
					Rewound:       resp.GetRewound(),
					RolledBack:    resp.GetRolledBack(),
					DroppedEvents: resp.GetDroppedEvents(),
				}); err != nil {
					return
				}
			}
			if ev := resp.GetEvent(); ev != nil {
				if out, ok := watchEventFromProto(ev); ok {
					if err := writeWatchEvent(w, flusher, canFlush, out); err != nil {
						return
					}
				}
			}
		}
	}
}

func parseSinceSeq(r *http.Request) (int64, error) {
	v := strings.TrimSpace(r.URL.Query().Get("since_seq"))
	if v == "" {
		v = strings.TrimSpace(r.Header.Get("Last-Event-ID"))
	}
	if v == "" {
		return 0, nil
	}
	n, err := strconv.ParseInt(v, 10, 64)
	if err != nil || n < 0 {
		return 0, strconv.ErrSyntax
	}
	return n, nil
}

func sanitizeTurn(t *agentv1.SessionTurn) *historyTurn {
	if t == nil {
		return nil
	}
	return &historyTurn{
		Seq:   t.GetSeq(),
		Role:  t.GetRole(),
		Text:  sessionview.Text(t),
		Parts: sessionview.Parts(t),
	}
}

func watchEventFromProto(ev *agentv1.SessionEvent) (watchEvent, bool) {
	if ev == nil {
		return watchEvent{}, false
	}
	seq := ev.GetSeq()
	switch payload := ev.GetEvent().(type) {
	case *agentv1.SessionEvent_Turn:
		if payload.Turn == nil {
			return watchEvent{}, false
		}
		ht := sanitizeTurn(payload.Turn)
		if ht.Seq == 0 && seq > 0 {
			ht.Seq = seq
		}
		return watchEvent{
			Type: "turn",
			Seq:  seq,
			Turn: ht,
		}, true
	case *agentv1.SessionEvent_ToolCall:
		if payload.ToolCall == nil {
			return watchEvent{}, false
		}
		return watchEvent{
			Type:    "tool_call",
			Seq:     seq,
			CallID:  payload.ToolCall.GetCallId(),
			Tool:    payload.ToolCall.GetToolName(),
			Summary: payload.ToolCall.GetArgsSummary(),
		}, true
	case *agentv1.SessionEvent_ToolCallUpdate:
		if payload.ToolCallUpdate == nil {
			return watchEvent{}, false
		}
		return watchEvent{
			Type:    "tool_update",
			Seq:     seq,
			CallID:  payload.ToolCallUpdate.GetCallId(),
			Tool:    payload.ToolCallUpdate.GetToolName(),
			Status:  payload.ToolCallUpdate.GetStatus(),
			Summary: payload.ToolCallUpdate.GetResultHead(),
		}, true
	case *agentv1.SessionEvent_Compaction:
		if payload.Compaction == nil {
			return watchEvent{}, false
		}
		return watchEvent{
			Type: "compaction",
			Seq:  seq,
			Compaction: &watchCompaction{
				BaselineSeq:    payload.Compaction.GetBaselineSeq(),
				Summary:        payload.Compaction.GetSummary(),
				CompactedTurns: payload.Compaction.GetCompactedTurns(),
				Turn:           sanitizeTurn(payload.Compaction.GetTurn()),
			},
		}, true
	case *agentv1.SessionEvent_TokenDelta:
		if payload.TokenDelta == "" {
			return watchEvent{}, false
		}
		return watchEvent{
			Type: "token_delta",
			Seq:  seq,
			Text: payload.TokenDelta,
		}, true
	case *agentv1.SessionEvent_Progress:
		if payload.Progress == "" {
			return watchEvent{}, false
		}
		return watchEvent{
			Type: "progress",
			Seq:  seq,
			Text: payload.Progress,
		}, true
	case *agentv1.SessionEvent_Usage:
		if payload.Usage == nil {
			return watchEvent{}, false
		}
		return watchEvent{
			Type: "usage",
			Seq:  seq,
			Usage: &watchUsage{
				PromptTokens:     payload.Usage.GetPromptTokens(),
				CompletionTokens: payload.Usage.GetCompletionTokens(),
				TotalTokens:      payload.Usage.GetTotalTokens(),
			},
		}, true
	default:
		return watchEvent{}, false
	}
}

func writeWatchEvent(w http.ResponseWriter, flusher http.Flusher, canFlush bool, ev watchEvent) error {
	b, err := json.Marshal(ev)
	if err != nil {
		return nil
	}
	if ev.Seq > 0 {
		if _, err := fmt.Fprintf(w, "id: %d\ndata: %s\n\n", ev.Seq, b); err != nil {
			return err
		}
	} else {
		if _, err := fmt.Fprintf(w, "data: %s\n\n", b); err != nil {
			return err
		}
	}
	if canFlush {
		flusher.Flush()
	}
	return nil
}
