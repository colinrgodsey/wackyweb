// Package sessionview turns a SessionTurn into plain display text for the browser. It
// deliberately does not depend on google.golang.org/genai: a generic JSON walk of
// content_json is enough to render history, and skipping that dependency keeps this
// binary's build graph smaller for no loss of fidelity this UI needs.
package sessionview

import (
	"encoding/json"
	"fmt"
	"strings"

	agentv1 "github.com/colinrgodsey/wackypub/pkg/agent/v1"
)

// Part is one structured display item extracted from a SessionTurn so the UI can render
// agent prose separately from collapsed thinking and tool-call disclosures.
type Part struct {
	Type     string            `json:"type"` // "text" | "thinking" | "tool_call" | "tool_result" | "attachment"
	ID       string            `json:"id,omitempty"`
	Text     string            `json:"text,omitempty"`
	Segments []SentinelSegment `json:"segments,omitempty"`
	Name     string            `json:"name,omitempty"`
	Detail   string            `json:"detail,omitempty"`
	MimeType string            `json:"mimeType,omitempty"`
}

// genaiPart is the subset of google.golang.org/genai's Part JSON shape this package
// reads. Field names match genai's own json tags (camelCase).
type genaiPart struct {
	Text         string `json:"text"`
	Thought      bool   `json:"thought"`
	FunctionCall *struct {
		ID   string          `json:"id,omitempty"`
		Name string          `json:"name"`
		Args json.RawMessage `json:"args,omitempty"`
	} `json:"functionCall"`
	FunctionResponse *struct {
		ID       string          `json:"id,omitempty"`
		Name     string          `json:"name"`
		Response json.RawMessage `json:"response,omitempty"`
	} `json:"functionResponse"`
	InlineData *struct {
		MimeType string `json:"mimeType"`
	} `json:"inlineData"`
}

type genaiContent struct {
	Parts []genaiPart `json:"parts"`
}

// maxDetailLen caps tool argument/response previews embedded in history responses so a
// single giant tool payload cannot bloat the transcript JSON.
const maxDetailLen = 2000

// Parts extracts structured display items (prose text, thinking, tool calls, tool results,
// and attachments) from a SessionTurn. Falls back to legacy SessionPart items when
// content_json is absent or malformed.
func Parts(t *agentv1.SessionTurn) []Part {
	if cj := t.GetContentJson(); cj != "" {
		var c genaiContent
		if err := json.Unmarshal([]byte(cj), &c); err == nil {
			out := make([]Part, 0, len(c.Parts))
			for _, p := range c.Parts {
				switch {
				case p.Thought:
					if strings.TrimSpace(p.Text) != "" {
						out = append(out, Part{Type: "thinking", Text: p.Text})
					}
				case p.Text != "":
					out = append(out, Part{Type: "text", Text: p.Text, Segments: ParseSentinels(p.Text)})
				case p.FunctionCall != nil:
					out = append(out, Part{
						Type:   "tool_call",
						ID:     p.FunctionCall.ID,
						Name:   p.FunctionCall.Name,
						Detail: compactJSON(p.FunctionCall.Args),
					})
				case p.FunctionResponse != nil:
					out = append(out, Part{
						Type:   "tool_result",
						ID:     p.FunctionResponse.ID,
						Name:   p.FunctionResponse.Name,
						Detail: compactJSON(p.FunctionResponse.Response),
					})
				case p.InlineData != nil:
					out = append(out, Part{
						Type:     "attachment",
						MimeType: p.InlineData.MimeType,
					})
				}
			}
			return out
		}
	}

	var out []Part
	//lint:ignore SA1019 intentional fallback for legacy turns without content_json
	for _, p := range t.GetParts() {
		switch {
		case p.GetText() != "":
			out = append(out, Part{Type: "text", Text: p.GetText(), Segments: ParseSentinels(p.GetText())})
		case len(p.GetInlineData()) > 0 || p.GetMimeType() != "":
			out = append(out, Part{Type: "attachment", MimeType: p.GetMimeType()})
		}
	}
	return out
}

func compactJSON(raw json.RawMessage) string {
	s := strings.TrimSpace(string(raw))
	if s == "" || s == "null" || s == "{}" {
		return ""
	}
	if len(s) > maxDetailLen {
		return s[:maxDetailLen] + "…"
	}
	return s
}

// Text renders a SessionTurn's content as plain text for display. In v1.1+, turns carry
// content_json (the faithful genai.Content serialization); older turns carry only the
// legacy SessionPart list. Either way, only text and a short bracketed placeholder for
// tool calls/results/attachments are shown - full tool argument/result fidelity belongs
// to a dedicated activity view, not the chat transcript (future milestone, not M2).
func Text(t *agentv1.SessionTurn) string {
	if cj := t.GetContentJson(); cj != "" {
		var c genaiContent
		if err := json.Unmarshal([]byte(cj), &c); err == nil {
			return renderParts(c.Parts)
		}
		// Malformed content_json is a server-side anomaly, not a reason to show nothing:
		// fall through to the legacy parts, which are still populated for compatibility.
	}

	var sb strings.Builder
	//lint:ignore SA1019 intentional fallback for legacy turns without content_json
	for _, p := range t.GetParts() {
		switch {
		case p.GetText() != "":
			sb.WriteString(p.GetText())
		case len(p.GetInlineData()) > 0 || p.GetMimeType() != "":
			appendTag(&sb, fmt.Sprintf("[attachment: %s]", p.GetMimeType()))
		}
	}
	return sb.String()
}

func renderParts(parts []genaiPart) string {
	var sb strings.Builder
	for _, p := range parts {
		switch {
		case p.Thought:
			// Thinking content is not shown in the transcript for M2.
		case p.Text != "":
			if sb.Len() > 0 && sb.String()[sb.Len()-1] != '\n' {
				sb.WriteByte('\n')
			}
			sb.WriteString(p.Text)
		case p.FunctionCall != nil:
			appendTag(&sb, fmt.Sprintf("[tool call: %s]", p.FunctionCall.Name))
		case p.FunctionResponse != nil:
			appendTag(&sb, fmt.Sprintf("[tool result: %s]", p.FunctionResponse.Name))
		case p.InlineData != nil:
			appendTag(&sb, fmt.Sprintf("[attachment: %s]", p.InlineData.MimeType))
		}
	}
	return sb.String()
}

func appendTag(sb *strings.Builder, tag string) {
	if sb.Len() > 0 && sb.String()[sb.Len()-1] != '\n' {
		sb.WriteByte('\n')
	}
	sb.WriteString(tag)
}
