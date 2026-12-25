package cli

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"formal-gates/internal/app"
	"formal-gates/internal/engine/testkit"
	"formal-gates/internal/engine/workflow"
	"formal-gates/internal/lifecycle"
)

func TestLifecycleVerifyReportsRunsWithoutEngineEvidence(t *testing.T) {
	root := t.TempDir()
	verify := func(runID string) (int, string, string) {
		var stdout, stderr bytes.Buffer
		code := Run("formal-gates", []string{"lifecycle", "verify", "--root", root, "--run-id", runID, "--dispatch", "dispatch"}, IO{Stdout: &stdout, Stderr: &stderr})
		return code, stdout.String(), stderr.String()
	}
	code, stdout, stderr := verify("unknown-run")
	var result lifecycle.Verification
	if err := json.Unmarshal([]byte(stdout), &result); code != 0 || err != nil || result.Outcome != lifecycle.Rejected ||
		result.Diagnostic != "run has no engine state or terminal summary" || result.StartObserved || result.StopObserved {
		t.Fatalf("verification without a run = %d %+v %v %s", code, result, err, stderr)
	}
	if code, _, stderr := verify("../unknown-run"); code == 0 || !strings.Contains(stderr, "is invalid") {
		t.Fatalf("invalid run id was accepted: %d %s", code, stderr)
	}
}

func TestLifecycleVerifyReadsAcceptedExecution(t *testing.T) {
	if testkit.RunNativePackageTest(t) {
		return
	}
	root := t.TempDir()
	f := startAdmittedEngineRun(t, root)
	run, err := f.Drive()
	if err != nil {
		t.Fatal(err)
	}
	statePath := filepath.Join(root, app.EngineNamespace, run.RunID, "state.json")
	var action string
	for action = range run.WorkerMaterials {
		break
	}
	op := workflowExecutionFixture(t, f, action)
	verify := func(dispatch string) lifecycle.Verification {
		t.Helper()
		before, err := os.ReadFile(statePath)
		if err != nil {
			t.Fatal(err)
		}
		var stdout, stderr bytes.Buffer
		argv := []string{"lifecycle", "verify", "--root", root, "--run-id", run.RunID, "--dispatch", dispatch}
		if code := Run("formal-gates", argv, IO{Stdout: &stdout, Stderr: &stderr}); code != 0 {
			t.Fatalf("verify exit=%d stderr=%s", code, stderr.String())
		}
		var result lifecycle.Verification
		if err := json.Unmarshal(stdout.Bytes(), &result); err != nil {
			t.Fatal(err)
		}
		if after, err := os.ReadFile(statePath); err != nil || !bytes.Equal(before, after) {
			t.Fatal("verify changed the original state", err)
		}
		return result
	}
	started := workflowExecutionEvent(t, op, workflow.ExecutionStarted, "")
	if _, _, err := f.Submit(started); err != nil {
		t.Fatal(err)
	}
	if got := verify(action); got.Outcome != lifecycle.Rejected || !got.StartObserved || got.StopObserved || got.Provider != op.Provider ||
		got.ExecutionID != op.Ref.ExecutionID || got.Source != started.Execution.Source {
		t.Fatalf("unexpected active execution: %+v", got)
	}
	ended := workflowExecutionEvent(t, op, workflow.ExecutionEnded, workflow.ExecutionInterrupted)
	if _, _, err := f.Submit(ended); err != nil {
		t.Fatal(err)
	}
	for _, dispatch := range []string{action, op.Ref.ExecutionID} {
		if got := verify(dispatch); got.Outcome != lifecycle.Verified || !got.StartObserved || !got.StopObserved || got.Provider != op.Provider ||
			got.DispatchID != dispatch || got.ExecutionID != op.Ref.ExecutionID || got.Source != ended.Execution.Source {
			t.Fatalf("unexpected ended execution: %+v", got)
		}
	}
	if got := verify("unissued"); got.Outcome != lifecycle.Rejected || got.StartObserved || got.StopObserved || got.Identity != "" {
		t.Fatalf("unissued reference has observations: %+v", got)
	}
	replacement := workflowExecutionFixture(t, f, action)
	if replacement.Ref.ExecutionID == op.Ref.ExecutionID || replacement.Ref.AttemptID != op.Ref.AttemptID {
		t.Fatalf("original attempt has no new execution: %+v", replacement.Ref)
	}
	if got := verify(action); got.Outcome != lifecycle.Rejected || got.ExecutionID != "" || got.StartObserved || got.StopObserved {
		t.Fatalf("ambiguous action selected an execution: %+v", got)
	}
	if got := verify(replacement.Ref.ExecutionID); got.Outcome != lifecycle.Rejected || got.ExecutionID != replacement.Ref.ExecutionID || got.StartObserved || got.StopObserved {
		t.Fatalf("replacement borrowed a prior observation: %+v", got)
	}
	if got := verify(op.Ref.ExecutionID); got.Outcome != lifecycle.Verified || got.ExecutionID != op.Ref.ExecutionID || got.Source != ended.Execution.Source {
		t.Fatalf("prior exact execution was lost: %+v", got)
	}
}
