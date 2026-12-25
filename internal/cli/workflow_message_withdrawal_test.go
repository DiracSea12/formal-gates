package cli

import (
	"bytes"
	"reflect"
	"sort"
	"testing"

	"formal-gates/internal/engine/workflow"
)

func TestWorkflowMessageWithdrawsOnlySelectedPendingText(t *testing.T) {
	root := t.TempDir()
	f := startAdmittedEngineRun(t, root)
	run, err := f.Drive()
	if err != nil {
		t.Fatal(err)
	}
	var ids []string
	for id := range run.WorkerMaterials {
		ids = append(ids, id)
	}
	sort.Strings(ids)
	if len(ids) == 0 {
		t.Fatal("fixture has no original worker")
	}
	material := run.WorkerMaterials[ids[0]]
	op := workflowExecutionFixture(t, f, material.ActionID)
	if _, _, err := f.Submit(workflowExecutionEvent(t, op, workflow.ExecutionStarted, "")); err != nil {
		t.Fatal(err)
	}
	old, err := f.QueueWorkerMessage(1, "Earlier source")
	if err != nil {
		t.Fatal(err)
	}
	current, err := f.QueueWorkerMessage(1, "Current source")
	if err != nil {
		t.Fatal(err)
	}
	var output, diagnostics bytes.Buffer
	args := []string{"workflow", "message", "--root", root, "--run-id", run.RunID, "--worker", "1", "--withdraw", "1", "--reason", "User selected the current source"}
	if code := Run("formal-gates", args, IO{Application: testDependencies(), Services: testExecutionServices(), Stdout: &output, Stderr: &diagnostics}); code != 0 {
		t.Fatal(diagnostics.String())
	}
	updated, err := f.Show()
	if err != nil || updated.TaskMessages[old.ID].Status != "WITHDRAWN" || updated.TaskMessages[old.ID].Text != old.Text || !reflect.DeepEqual(updated.TaskMessages[current.ID], current) {
		t.Fatal("CLI withdrawal lost source identity or changed another message", err)
	}
	for _, bad := range [][]string{{"--withdraw", "2", "--reason", ""}, {"--withdraw", "0", "--reason", "user reason"}, {"--withdraw", "2", "--reason", "user reason", "--text", "unrelated"}} {
		var badOut, badErr bytes.Buffer
		base := []string{"workflow", "message", "--root", root, "--run-id", run.RunID, "--worker", "1"}
		if code := Run("formal-gates", append(base, bad...), IO{Application: testDependencies(), Services: testExecutionServices(), Stdout: &badOut, Stderr: &badErr}); code == 0 {
			t.Fatal("invalid withdrawal succeeded", bad)
		}
		after, err := f.Show()
		if err != nil || !reflect.DeepEqual(after.TaskMessages[current.ID], current) {
			t.Fatal("rejected withdrawal changed current text", err)
		}
	}
}
