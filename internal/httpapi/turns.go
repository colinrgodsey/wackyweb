package httpapi

import (
	"encoding/json"
	"fmt"
	"net/http"
	"time"

	agentv1 "github.com/colinrgodsey/wackypub/pkg/agent/v1"
)

// maxTurnBody bounds the user message body; 1MB of text is already a very long chat
// message.
const maxTurnBody = 1 << 20

// sseHeartbeatInterval sends an SSE comment keepalive well below Cloudflare's 100s
// idle proxy timeout so quiet LLM/tool stretches never drop the stream.
var sseHeartbeatInterval = 25 * time.Second

// turnEvent is one Server-Sent Event relayed to the browser while a turn streams.
type turnEvent struct {
	Type    string `json:"type"` // "text" | "tool_call" | "tool_update" | "warning" | "done" | "cancelled" | "error"
	CallID  string `json:"callId,omitempty"`
	Text    string `json:"text,omitempty"`
	Tool    string `json:"tool,omitempty"`
	Summary string `json:"summary,omitempty"`
	Status  string `json:"status,omitempty"`
	Error   string `json:"error,omitempty"`
	Ahead   int    `json:"ahead,omitempty"`
}

// handleSendTurn appends a user message (AddAndGenerateTurnStream) and relays the
// assistant's reply to the browser as Server-Sent Events. The native EventSource API
// cannot carry a POST body, so the browser consumes this with fetch() and a streamed
// reader instead, parsing the same "data: <json>\n\n" framing by hand.
func eventFromChunk(resp *agentv1.AddAndGenerateTurnStreamResponse) (turnEvent, bool) {
	if waiting, started, position := chunkSignal(resp); waiting || started {
		if started {
			return turnEvent{Type: "started"}, true
		}
		return turnEvent{Type: "waiting", Ahead: position}, true
	}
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
func writeEvent(w http.ResponseWriter, flusher http.Flusher, canFlush bool, ev turnEvent) bool {
	b, err := json.Marshal(ev)
	if err != nil {
		return false
	}
	if _, err := fmt.Fprintf(w, "data: %s\n\n", b); err != nil {
		return false
	}
	if canFlush {
		flusher.Flush()
	}
	return true
}
