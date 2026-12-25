package cli

import (
	"bytes"
	"strings"
	"testing"

	"formal-gates/internal/engine/testkit"
)

func TestWorkflowSubmitMissingCandidateExplainsDecisionCategory(t *testing.T) {
	if testkit.RunNativePackageTest(t) {
		return
	}
	nativeReviewHome(t)
	root, f, _ := reviewRequirementCandidate(t)
	before, err := f.Show()
	if err != nil {
		t.Fatal(err)
	}
	var output bytes.Buffer
	args := []string{"--root", root, "--single-step", "--ask", "1", "--choice", "approve"}
	code, err := runWorkflowSubmit(args, IO{Application: testDependencies(), Services: testExecutionServices(), Stdout: &output, Stderr: &output})
	if code != 1 || err == nil || !strings.Contains(err.Error(), "an Ask answer is a user decision") || strings.Contains(err.Error(), "operator review verification") || !strings.Contains(err.Error(), "--confirmation-candidate") {
		t.Fatalf("wrong submission category: %d %v", code, err)
	}
	after, err := f.Show()
	if err != nil || after.Revision != before.Revision {
		t.Fatal("missing candidate changed workflow", err)
	}
}
