package cli

import (
	"bytes"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"formal-gates/internal/app"
	"formal-gates/internal/engine/testkit"
	"formal-gates/internal/engine/workflow"
	"formal-gates/internal/host"
)

func TestUserControlCLIRejectsPipedAndHostPermissionBeforePrompt(t *testing.T) {
	if testkit.RunNativePackageTest(t) {
		return
	}
	root := t.TempDir()
	startAdmittedEngineRun(t, root)
	path := filepath.Join(t.TempDir(), "control.json")
	var out, stderr bytes.Buffer
	if code := Run("formal-gates", []string{"workflow", "next", "--root", root, "--request", "ABORT", "--save-candidate", path}, IO{Application: testDependencies(), Services: testExecutionServices(), Stdout: &out, Stderr: &stderr}); code != 0 {
		t.Fatal(stderr.String())
	}
	before := snapshotEngineRunTree(t, root, "writer-exclusive")
	for _, channel := range []host.ConfirmationChannel{"", host.ConfirmationHostPermission} {
		called := false
		out.Reset()
		stderr.Reset()
		streams := IO{Application: testDependencies(), Services: testExecutionServices(), Stdin: strings.NewReader("yes\n"), Stdout: &out, Stderr: &stderr, confirmationChannel: channel}
		if channel != "" {
			streams.confirmation = func(any) error { called = true; return nil }
		}
		code := Run("formal-gates", []string{"workflow", "submit", "--confirmation", path, "--single-step"}, streams)
		if code == 0 || called || !strings.Contains(stderr.String(), "USER_CONTROL_REQUIRED") || strings.Contains(stderr.String(), "输入 yes") {
			t.Fatalf("non-user channel reached confirmation: code=%d called=%t stderr=%s", code, called, stderr.String())
		}
		if !reflect.DeepEqual(before, snapshotEngineRunTree(t, root, "writer-exclusive")) {
			t.Fatal("rejected CLI control changed original workflow files")
		}
	}
}

func TestUserControlKeyboardCancellationReleasesOriginalResetBarrier(t *testing.T) {
	if testkit.RunNativePackageTest(t) {
		return
	}
	root := t.TempDir()
	f := startAdmittedEngineRun(t, root)
	before, err := f.Show()
	if err != nil {
		t.Fatal(err)
	}
	request, err := f.PrepareControl(app.ControlInput{Request: workflow.ControlReset})
	if err != nil {
		t.Fatal(err)
	}
	_, pending, err := f.SubmitUserControl(host.Call{}, request, func(any) error { return nil })
	if err != nil {
		t.Fatal(err)
	}
	if len(pending.PendingAsks) != 1 || pending.PendingAsks[0].Control != workflow.ControlReset {
		t.Fatal("original reset request is missing")
	}
	approve, err := f.PrepareControl(app.ControlInput{Ask: 1, Choice: "proceed", Reason: "show the exact reset before deciding"})
	if err != nil {
		t.Fatal(err)
	}
	if approve.Reset == nil || approve.Event.Decide.Reset == nil {
		t.Fatal("cancellation fixture did not reach the complete reset preview")
	}
	_, run, err := cancelUserControl(f, host.Call{}, approve, "")
	if err != nil || len(run.PendingAsks) != 0 || run.Status != "ACTIVE" || run.Review.RequirementRevision != before.Review.RequirementRevision {
		t.Fatal("cancelled reset left a barrier or changed the confirmed requirement", err)
	}
	var saved struct {
		Content workflow.State `json:"content"`
	}
	data, err := os.ReadFile(filepath.Join(root, app.EngineNamespace, run.RunID, "state.json"))
	if err != nil || json.Unmarshal(data, &saved) != nil {
		t.Fatal("read original state", err)
	}
	state := saved.Content
	if state.ResetPending() {
		t.Fatal("cancelled reset remained pending")
	}
	decision := state.Decisions[string(approve.Event.Decide.Request)]
	if decision.Choice != "decline" || decision.Reset != nil || decision.EventID == string(approve.Event.ID) {
		t.Fatal("cancellation applied or reused the reset approval", decision)
	}
	if _, exists := state.Events[string(approve.Event.ID)]; exists {
		t.Fatal("cancelled approval was recorded as executed")
	}
	fresh, err := f.PrepareControl(app.ControlInput{Request: workflow.ControlReset})
	if err != nil {
		t.Fatal("reset could not be proposed again", err)
	}
	if _, _, err := f.SubmitUserControl(host.Call{}, fresh, func(any) error { return nil }); err != nil {
		t.Fatal("a cancelled request permanently blocked a new request", err)
	}
}

// Keyboard interaction uses the public CLI and a real terminal. The opt-in
// prevents unattended test runners from waiting for a keyboard response.
func TestUserControlKeyboardConfirmation(t *testing.T) {
	if os.Getenv("FORMAL_GATES_INTERACTIVE_CONFIRMATION") != "1" {
		t.Skip("requires an interactive terminal")
	}
	if !userTerminal(os.Stdin) {
		t.Fatal("interactive confirmation requires a real terminal; pipes cannot exercise this path")
	}
	root := t.TempDir()
	f := startAdmittedEngineRun(t, root)
	path := filepath.Join(t.TempDir(), "control.json")
	var out, stderr bytes.Buffer
	if code := Run("formal-gates", []string{"workflow", "next", "--root", root, "--request", "RESET", "--save-candidate", path}, IO{Application: testDependencies(), Services: testExecutionServices(), Stdout: &out, Stderr: &stderr}); code != 0 {
		t.Fatal(stderr.String())
	}
	before := snapshotEngineRunTree(t, root, "writer-exclusive")
	fmt.Fprintln(os.Stdout, "键盘验证 1/2：输入 0 取消。")
	args := []string{"workflow", "submit", "--confirmation", path, "--single-step"}
	streams := IO{Application: testDependencies(), Services: testExecutionServices(), Stdin: os.Stdin, Stdout: os.Stdout, Stderr: os.Stdout}
	if code := Run("formal-gates", args, streams); code == 0 || !reflect.DeepEqual(before, snapshotEngineRunTree(t, root, "writer-exclusive")) {
		t.Fatal("keyboard cancellation changed workflow")
	}
	fmt.Fprintln(os.Stdout, "键盘验证 2/2：输入 1 发起同一个重置请求，再输入 2 拒绝重置，保留流程。")
	if code := Run("formal-gates", args, streams); code != 0 {
		t.Fatal("keyboard request was not accepted", code)
	}
	var candidate app.ControlCandidate
	if err := readJSONFileInto(path, &candidate); err != nil {
		t.Fatal(err)
	}
	run, state, err := readNativeConsumerState(f)
	if err != nil || len(run.PendingAsks) != 0 || run.Status != "ACTIVE" {
		t.Fatal("confirmed keep-flow decision was not applied", err, run.Status)
	}
	decision := state.Decisions[string(candidate.Event.ID)]
	if decision.Control != workflow.ControlReset || decision.Choice != "decline" || decision.Reset != nil || state.ResetPending() {
		t.Fatal("keyboard answer did not decline the original reset", decision)
	}
	before = snapshotEngineRunTree(t, root, "writer-exclusive")
	if code := Run("formal-gates", args, IO{Application: testDependencies(), Services: testExecutionServices(), Stdin: strings.NewReader(""), Stdout: &out, Stderr: &stderr}); code != 0 || !reflect.DeepEqual(before, snapshotEngineRunTree(t, root, "writer-exclusive")) {
		t.Fatal("exact keyboard-approved replay required a new confirmation or changed workflow", code, stderr.String())
	}
	fmt.Fprintf(os.Stdout, "键盘验证完成：取消零写入，请求与决定分别确认，原决定 %s 已应用，重放零写入。\n", decision.EventID)
}
