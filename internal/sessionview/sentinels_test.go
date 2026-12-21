package sessionview

import (
	"testing"

	agentv1 "github.com/colinrgodsey/wackypub/pkg/agent/v1"
)

func TestParseSentinels_ExpandAndDataVariants(t *testing.T) {
	tests := []struct {
		name string
		in   string
		want []SentinelSegment
	}{
		{
			name: "plain text returns nil",
			in:   "No sentinels here, just <b>normal</b> text.",
			want: nil,
		},
		{
			name: "standard expand",
			in:   `Before <SCRATCHPAD_EXPAND id="k4m9" /> after.`,
			want: []SentinelSegment{
				{Kind: "text", Text: "Before "},
				{Kind: "expand", ID: "k4m9", Raw: `<SCRATCHPAD_EXPAND id="k4m9" />`},
				{Kind: "text", Text: " after."},
			},
		},
		{
			name: "case insensitive and escaped quotes and non-self-closing",
			in:   `One <scratchpad_expand ID=\"abc1\" > two <ScRaTcHpAd_ExPaNd id=\'def2\'/> three`,
			want: []SentinelSegment{
				{Kind: "text", Text: "One "},
				{Kind: "expand", ID: "abc1", Raw: `<scratchpad_expand ID=\"abc1\" >`},
				{Kind: "text", Text: " two "},
				{Kind: "expand", ID: "def2", Raw: `<ScRaTcHpAd_ExPaNd id=\'def2\'/>`},
				{Kind: "text", Text: " three"},
			},
		},
		{
			name: "several per message mixing expand and data with attrs",
			in:   "Summary:\n<SCRATCHPAD_EXPAND id=\"p2q7\" />\nRaw log:\n<SCRATCHPAD_DATA id=\"k4m9\" size=\"189\" lines=\"8\" />\nChart:\n<scratchpad_data id='img1' size='2048' mime_type='image/png' />",
			want: []SentinelSegment{
				{Kind: "text", Text: "Summary:\n"},
				{Kind: "expand", ID: "p2q7", Raw: `<SCRATCHPAD_EXPAND id="p2q7" />`},
				{Kind: "text", Text: "\nRaw log:\n"},
				{Kind: "data", ID: "k4m9", Size: 189, Lines: 8, Raw: `<SCRATCHPAD_DATA id="k4m9" size="189" lines="8" />`},
				{Kind: "text", Text: "\nChart:\n"},
				{Kind: "data", ID: "img1", Size: 2048, MimeType: "image/png", Raw: `<scratchpad_data id='img1' size='2048' mime_type='image/png' />`},
			},
		},
		{
			name: "malformed tags and traversal ids stay plain text",
			in:   `Bad: <SCRATCHPAD_EXPAND /> <SCRATCHPAD_EXPAND foo="bar" /> <SCRATCHPAD_EXPAND id="" /> <SCRATCHPAD_EXPAND id="../secret" /> <SCRATCHPAD_DATA id="a/b" />`,
			want: nil,
		},
		{
			name: "double-angle-bracket doc escape stays plain text",
			in:   `Example: <<SCRATCHPAD_EXPAND id="k4m9" /> and real <SCRATCHPAD_EXPAND id="p2q7" />`,
			want: []SentinelSegment{
				{Kind: "text", Text: `Example: <<SCRATCHPAD_EXPAND id="k4m9" /> and real `},
				{Kind: "expand", ID: "p2q7", Raw: `<SCRATCHPAD_EXPAND id="p2q7" />`},
			},
		},
		{
			name: "fenced code block stays literal",
			in:   "Code:\n```\n<SCRATCHPAD_EXPAND id=\"in-fence\" />\n```\nReal: <SCRATCHPAD_EXPAND id=\"real1\" />",
			want: []SentinelSegment{
				{Kind: "text", Text: "Code:\n```\n<SCRATCHPAD_EXPAND id=\"in-fence\" />\n```\nReal: "},
				{Kind: "expand", ID: "real1", Raw: `<SCRATCHPAD_EXPAND id="real1" />`},
			},
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got := ParseSentinels(tc.in)
			if len(got) != len(tc.want) {
				t.Fatalf("len(got)=%d want=%d\ngot:  %#v\nwant: %#v", len(got), len(tc.want), got, tc.want)
			}
			for i := range got {
				if got[i] != tc.want[i] {
					t.Fatalf("seg[%d] = %#v, want %#v", i, got[i], tc.want[i])
				}
			}
		})
	}
}

func TestPartsAttachesSegmentsOnlyWhenSentinelsPresent(t *testing.T) {
	turnWith := &agentv1.SessionTurn{
		Role:        "model",
		ContentJson: `{"parts":[{"text":"Here:\n<SCRATCHPAD_EXPAND id=\"p2q7\" />"}]}`,
	}
	parts := Parts(turnWith)
	if len(parts) != 1 || len(parts[0].Segments) != 2 || parts[0].Segments[1].Kind != "expand" || parts[0].Segments[1].ID != "p2q7" {
		t.Fatalf("unexpected parts with sentinel: %#v", parts)
	}

	turnWithout := &agentv1.SessionTurn{
		Role:        "model",
		ContentJson: `{"parts":[{"text":"Plain reply."}]}`,
	}
	parts2 := Parts(turnWithout)
	if len(parts2) != 1 || len(parts2[0].Segments) != 0 {
		t.Fatalf("expected nil/empty segments for plain turn: %#v", parts2)
	}
}
