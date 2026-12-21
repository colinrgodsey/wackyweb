package sessionview

import (
	"regexp"
	"strconv"
	"strings"
)

// SentinelSegment represents either plain prose text or a parsed scratchpad sentinel
// (<SCRATCHPAD_EXPAND> or <SCRATCHPAD_DATA>) extracted from an agent reply (D61).
type SentinelSegment struct {
	Kind     string `json:"kind"`               // "text" | "expand" | "data"
	Text     string `json:"text,omitempty"`     // for kind=="text"
	ID       string `json:"id,omitempty"`       // for kind=="expand" | "data"
	Size     int64  `json:"size,omitempty"`     // optional attr from <SCRATCHPAD_DATA>
	Lines    int    `json:"lines,omitempty"`    // optional attr from <SCRATCHPAD_DATA>
	MimeType string `json:"mimeType,omitempty"` // optional attr from <SCRATCHPAD_DATA>
	Raw      string `json:"raw,omitempty"`      // original tag text
}

var (
	// Matches D61 <SCRATCHPAD_EXPAND ...> and <SCRATCHPAD_DATA ...> tags with the same
	// leniency as wackydiscord (case-insensitive, optional self-closing slash).
	sentinelTagRe = regexp.MustCompile(`(?i)<(SCRATCHPAD_EXPAND|SCRATCHPAD_DATA)\s+([^>]+?)\s*/?>`)
	// Matches key="val", key='val', and escaped key=\"val\" / key=\'val\' attributes.
	sentinelAttrRe = regexp.MustCompile(`(?i)(?:^|\s)(id|size|lines|mime_type|mime)=\\?["']([^"'\\\s]+)\\?["']`)
	// Matches valid scratchpad entry IDs (rejects path separators or traversal).
	safeSentinelIDRe = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]{0,127}$`)
)

// ParseSentinels splits text into ordered text / expand / data segments. It respects
// Markdown fenced code blocks (```) and double-angle-bracket escapes (<<SCRATCHPAD_...)
// so code examples are left untouched. Returns nil when no valid sentinels are found.
func ParseSentinels(text string) []SentinelSegment {
	low := strings.ToLower(text)
	if !strings.Contains(low, "<scratchpad_expand") && !strings.Contains(low, "<scratchpad_data") {
		return nil
	}

	var (
		out      []SentinelSegment
		foundAny bool
	)

	appendText := func(s string) {
		if s == "" {
			return
		}
		if len(out) > 0 && out[len(out)-1].Kind == "text" {
			out[len(out)-1].Text += s
			return
		}
		out = append(out, SentinelSegment{Kind: "text", Text: s})
	}

	parseChunk := func(chunk string) {
		matches := sentinelTagRe.FindAllStringSubmatchIndex(chunk, -1)
		if len(matches) == 0 {
			appendText(chunk)
			return
		}
		cursor := 0
		for _, m := range matches {
			start, end := m[0], m[1]
			// Preserve escaped <<SCRATCHPAD_... documentation examples verbatim.
			if start > 0 && chunk[start-1] == '<' {
				appendText(chunk[cursor:end])
				cursor = end
				continue
			}
			tagName := strings.ToUpper(chunk[m[2]:m[3]])
			attrStr := chunk[m[4]:m[5]]
			seg, ok := parseSentinelTag(tagName, attrStr, chunk[start:end])
			if !ok {
				appendText(chunk[cursor:end])
				cursor = end
				continue
			}
			appendText(chunk[cursor:start])
			out = append(out, seg)
			foundAny = true
			cursor = end
		}
		appendText(chunk[cursor:])
	}

	// Walk line by line so fenced code blocks (```) stay literal text.
	lines := strings.SplitAfter(text, "\n")
	var buf strings.Builder
	inFence := false
	for _, line := range lines {
		trimmed := strings.TrimLeft(line, " \t")
		if strings.HasPrefix(trimmed, "```") {
			if !inFence {
				if buf.Len() > 0 {
					parseChunk(buf.String())
					buf.Reset()
				}
				inFence = true
				appendText(line)
			} else {
				inFence = false
				appendText(line)
			}
			continue
		}
		if inFence {
			appendText(line)
		} else {
			buf.WriteString(line)
		}
	}
	if buf.Len() > 0 {
		parseChunk(buf.String())
	}

	if !foundAny {
		return nil
	}
	return out
}

func parseSentinelTag(tagName, attrStr, raw string) (SentinelSegment, bool) {
	attrs := sentinelAttrRe.FindAllStringSubmatch(attrStr, -1)
	if len(attrs) == 0 {
		return SentinelSegment{}, false
	}
	seg := SentinelSegment{Raw: raw}
	if tagName == "SCRATCHPAD_EXPAND" {
		seg.Kind = "expand"
	} else {
		seg.Kind = "data"
	}
	for _, a := range attrs {
		key := strings.ToLower(a[1])
		val := strings.TrimSpace(a[2])
		switch key {
		case "id":
			if seg.ID == "" {
				seg.ID = val
			}
		case "size":
			if n, err := strconv.ParseInt(val, 10, 64); err == nil && n >= 0 {
				seg.Size = n
			}
		case "lines":
			if n, err := strconv.Atoi(val); err == nil && n >= 0 {
				seg.Lines = n
			}
		case "mime_type", "mime":
			if seg.MimeType == "" {
				seg.MimeType = val
			}
		}
	}
	if !IsValidSentinelID(seg.ID) {
		return SentinelSegment{}, false
	}
	return seg, true
}

// IsValidSentinelID checks that a scratchpad ID contains only safe filename characters
// with no path separators or parent-directory traversal.
func IsValidSentinelID(id string) bool {
	if !safeSentinelIDRe.MatchString(id) {
		return false
	}
	return !strings.Contains(id, "..")
}
