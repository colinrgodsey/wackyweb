package webassets

import (
	"os"
	"strings"
	"testing"
)

// The Withdraw/Resend/Dismiss buttons must be at least 40px high for
// phone tapping (card: wackyweb-type-while-busy).
func TestWithdrawButtonsArePhoneSized(t *testing.T) {
	data, err := os.ReadFile("static/style.css")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(data), ".withdraw-button") || !strings.Contains(string(data), "min-height: 40px") {
		t.Fatal("withdraw-button rule must set min-height: 40px")
	}
}

// The waiting block must stay bounded with its own scrolling, and
// long rows cut to a few lines, so the composer stays on screen.
func TestWaitingBlockStaysOnScreen(t *testing.T) {
	data, err := os.ReadFile("static/style.css")
	if err != nil {
		t.Fatal(err)
	}
	css := string(data)
	if !strings.Contains(css, "max-height: 33vh") || !strings.Contains(css, "overflow-y: auto") {
		t.Fatal(".waiting-block must be height-bounded with its own scroll")
	}
	if !strings.Contains(css, "-webkit-line-clamp: 3") {
		t.Fatal("waiting rows must clamp to three lines")
	}
	if !strings.Contains(css, "padding-bottom: 0") {
		t.Fatal("waiting rows must drop bottom padding so the fourth line cannot peek out")
	}
}
