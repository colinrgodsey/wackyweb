package sessionview

import (
	"testing"

	agentv1 "github.com/colinrgodsey/wackypub/pkg/agent/v1"
)

func TestText_ContentJSON(t *testing.T) {
	turn := &agentv1.SessionTurn{
		Role: "model",
		ContentJson: `{"parts":[` +
			`{"text":"internal reasoning","thought":true},` +
			`{"text":"Checking status."},` +
			`{"functionCall":{"name":"list_items"}},` +
			`{"functionResponse":{"name":"list_items"}},` +
			`{"inlineData":{"mimeType":"image/png"}},` +
			`{"text":"All clear."}` +
			`]}`,
	}
	want := "Checking status.\n[tool call: list_items]\n[tool result: list_items]\n[attachment: image/png]\nAll clear."
	if got := Text(turn); got != want {
		t.Fatalf("Text() = %q, want %q", got, want)
	}
}

func TestText_LegacyFallbackOnMalformedJSON(t *testing.T) {
	turn := &agentv1.SessionTurn{
		Role:        "user",
		ContentJson: "{not valid json",
		//lint:ignore SA1019 testing legacy fallback when content_json is malformed
		Parts: []*agentv1.SessionPart{
			{Text: "hello"},
			{InlineData: []byte{1, 2, 3}, MimeType: "image/jpeg"},
		},
	}
	want := "hello\n[attachment: image/jpeg]"
	if got := Text(turn); got != want {
		t.Fatalf("Text() = %q, want %q", got, want)
	}
}

func TestText_EmptyTurn(t *testing.T) {
	if got := Text(&agentv1.SessionTurn{}); got != "" {
		t.Fatalf("Text() = %q, want empty", got)
	}
}

func TestParts_StructuredExtraction(t *testing.T) {
	turn := &agentv1.SessionTurn{
		Role: "model",
		ContentJson: `{"parts":[` +
			`{"text":"let me check","thought":true},` +
			`{"functionCall":{"id":"c1","name":"read_doc","args":{"id":"abc"}}},` +
			`{"functionResponse":{"id":"c1","name":"read_doc","response":{"ok":true}}},` +
			`{"inlineData":{"mimeType":"image/jpeg"}},` +
			`{"text":"Here is the answer."}` +
			`]}`,
	}
	parts := Parts(turn)
	if len(parts) != 5 {
		t.Fatalf("len(Parts) = %d (%+v), want 5", len(parts), parts)
	}
	if parts[0].Type != "thinking" || parts[0].Text != "let me check" {
		t.Fatalf("parts[0] = %+v", parts[0])
	}
	if parts[1].Type != "tool_call" || parts[1].ID != "c1" || parts[1].Name != "read_doc" || parts[1].Detail != `{"id":"abc"}` {
		t.Fatalf("parts[1] = %+v", parts[1])
	}
	if parts[2].Type != "tool_result" || parts[2].ID != "c1" || parts[2].Name != "read_doc" || parts[2].Detail != `{"ok":true}` {
		t.Fatalf("parts[2] = %+v", parts[2])
	}
	if parts[3].Type != "attachment" || parts[3].MimeType != "image/jpeg" {
		t.Fatalf("parts[3] = %+v", parts[3])
	}
	if parts[4].Type != "text" || parts[4].Text != "Here is the answer." {
		t.Fatalf("parts[4] = %+v", parts[4])
	}
}
