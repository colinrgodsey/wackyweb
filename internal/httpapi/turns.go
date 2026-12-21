package httpapi

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"

	agentv1 "github.com/colinrgodsey/wackypub/pkg/agent/v1"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

// maxTurnBody bounds the user message body; 1MB of text is already a very long chat
// message.
const maxTurnBody = 1 << 20

// turnEvent is one Server-Sent Event relayed to the browser while a turn streams.
type turnEvent struct {
	Type    string `json:"type"` // "text" | "tool_call" | "tool_update" | "warning" | "done" | "cancelled" | "error"
	CallID  string `json:"callId,omitempty"`
	Text    string `json:"text,omitempty"`
	Tool    string `json:"tool,omitempty"`
	Summary string `json:"summary,omitempty"`
	Status  string `json:"status,omitempty"`
	Error   string `json:"error,omitempty"`
}

// handleSendTurn appends a user message (AddAndGenerateTurnStream) and relays the
// assistant's reply to the browser as Server-Sent Events. The native EventSource API
// cannot carry a POST body, so the browser consumes this with fetch() and a streamed
// reader instead, parsing the same "data: <json>\n\n" framing by hand.
func (s *Server) handleSendTurn(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")

	var body struct {
		Message string `json:"message"`
	}
	if err := json.NewDecoder(io.LimitReader(r.Body, maxTurnBody)).Decode(&body); err != nil || strings.TrimSpace(body.Message) == "" {
		http.Error(w, "bad request: message is required", http.StatusBadRequest)
		return
	}

	stream, err := s.agents.AddAndGenerateTurnStream(r.Context(), &agentv1.AddAndGenerateTurnStreamRequest{
		AgentId:      id,
		UserMessage:  body.Message,
		WorkspaceDir: s.wsDir,
	})
	if err != nil {
		http.Error(w, "starting turn: "+err.Error(), http.StatusBadGateway)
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

	for {
		resp, err := stream.Recv()
		switch {
		case err == io.EOF:
			writeEvent(w, flusher, canFlush, turnEvent{Type: "done"})
			return
		case err != nil:
			if r.Context().Err() != nil {
				return
			}
			if status.Code(err) == codes.Canceled || errors.Is(err, context.Canceled) {
				writeEvent(w, flusher, canFlush, turnEvent{Type: "cancelled"})
				return
			}
			writeEvent(w, flusher, canFlush, turnEvent{Type: "error", Error: err.Error()})
			return
		default:
			if ev, ok := eventFromChunk(resp); ok {
				writeEvent(w, flusher, canFlush, ev)
			}
		}
	}
}

func eventFromChunk(resp *agentv1.AddAndGenerateTurnStreamResponse) (turnEvent, bool) {
	switch {
	case resp.GetWarning() != "":
		return turnEvent{Type: "warning", Text: resp.GetWarning()}, true
	case resp.GetToolCall() != nil:
		tc := resp.GetToolCall()
		return turnEvent{Type: "tool_call", CallID: tc.GetCallId(), Tool: tc.GetToolName(), Summary: tc.GetArgsSummary()}, true
	case resp.GetToolCallUpdate() != nil:
		tu := resp.GetToolCallUpdate()
		return turnEvent{Type: "tool_update", CallID: tu.GetCallId(), Tool: tu.GetToolName(), Status: tu.GetStatus(), Summary: tu.GetResultHead()}, true
	case resp.GetText() != "":
		return turnEvent{Type: "text", Text: resp.GetText()}, true
	default:
		// Skip empty/metadata-only chunks (for example, the trailing usage-only frame).
		return turnEvent{}, false
	}
}

// writeEvent writes one SSE frame and flushes immediately: buffering would turn a live
// stream back into a long wait for the whole response.
func writeEvent(w http.ResponseWriter, flusher http.Flusher, canFlush bool, ev turnEvent) {
	b, err := json.Marshal(ev)
	if err != nil {
		return
	}
	fmt.Fprintf(w, "data: %s\n\n", b)
	if canFlush {
		flusher.Flush()
	}
}
