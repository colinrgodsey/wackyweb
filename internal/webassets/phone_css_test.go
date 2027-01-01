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
