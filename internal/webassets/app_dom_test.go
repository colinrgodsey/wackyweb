package webassets

import (
	"os/exec"
	"testing"
)

// TestAppDOMRegression runs the embedded app.js in a small DOM shim under node
// and replays a recorded watch + local-stream event sequence for a page-sent
// turn that stops for compaction, checking the transcript draws every stored
// turn once while the turn runs and again after a reload.
func TestAppDOMRegression(t *testing.T) {
	node, err := exec.LookPath("node")
	if err != nil {
		t.Skip("node not found; skipping app.js DOM regression test")
	}
	cmd := exec.Command(node, "--test", "app_dom_test.mjs")
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("app.js DOM regression test failed: %v\n%s", err, out)
	}
}
