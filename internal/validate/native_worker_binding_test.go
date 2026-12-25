package validate

import (
	"os/exec"
	"path/filepath"
	"testing"
)

func TestClaudeWorkerForwardsSemanticCallsWithoutCopiedBinding(t *testing.T) {
	node, err := exec.LookPath("node")
	if err != nil {
		t.Skip("node not installed")
	}
	if output, err := exec.Command(node, filepath.Join("testdata", "claude_worker_binding.test.mjs")).CombinedOutput(); err != nil {
		t.Fatalf("registered worker binding: %v\n%s", err, output)
	}
}
