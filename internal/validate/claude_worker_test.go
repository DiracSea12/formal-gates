package validate

import (
	"os/exec"
	"path/filepath"
	"testing"
)

func TestClaudeWorkerKeepsOriginalNativeEventOwnership(t *testing.T) {
	node, err := exec.LookPath("node")
	if err != nil {
		t.Skip("node not installed")
	}
	if output, err := exec.Command(node, filepath.Join("testdata", "claude_worker.test.mjs")).CombinedOutput(); err != nil {
		t.Fatalf("Claude Mod ownership: %v\n%s", err, output)
	} else {
		t.Log(string(output))
	}
}
