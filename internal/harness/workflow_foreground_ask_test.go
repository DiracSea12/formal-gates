//go:build !windows

package harness

import (
	"bytes"
	"encoding/json"
	proofcodec "formal-gates/internal/harness/proof"
	"os"
	"path/filepath"
	"testing"
	"time"

	"formal-gates/internal/app"
	"formal-gates/internal/engine/vcs"
	"formal-gates/internal/engine/workflow"
)

// Foreground Ask delivery leaves the original native job available to the same
// consumer's subsequent receipt and result admission.
func TestWorkflowForegroundAskPreservesOriginalLiveJob(t *testing.T) {
	t.Parallel()
	f, _, s, binary := engineNativeFixture(t, true)
	ref, input := stageNativeDevelopment(t, f, s)
	operation := nativeFixtureOperation(t, f, ref)
	if !vcs.SamePath(operation.Workspace, input.Validation.Workspace.Path) {
		t.Fatal("foreground execution did not retain the original workspace", operation.Workspace)
	}
	s.useIssuedExecution(t, operation)
	s.workspace = operation.Workspace
	directory := operation.Directory
	s.peer.Mode, s.peer.WorkerAction, s.peer.WorkerAttempt, s.peer.Answer = "workflow-held", ref.ActionID, ref.AttemptID, nil
	s.peer.Configuration["sandbox"] = map[string]any{"type": "workspaceWrite"}
	s.save(t)
	cmd := s.command(binary, "workflow", "drive", "--root", fRoot(ref), "--run-id", s.runID, "--machine")
	var out bytes.Buffer
	cmd.Stdout, cmd.Stderr = &out, &out
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	go func() {
		done <- cmd.Wait()
	}()
	release := func() {
		if err := os.WriteFile(filepath.Join(s.config, "release-turn"), nil, 0600); err != nil {
			t.Error(err)
		}
	}
	defer release()
	for {
		select {
		case err := <-done:
			t.Fatalf("consumer ended before original acknowledgement: %v %s", err, out.Bytes())
		default:
		}
		_, heldErr := os.Stat(filepath.Join(s.config, "held-turn"))
		if heldErr != nil && !os.IsNotExist(heldErr) {
			t.Fatal(heldErr)
		}
		if _, err := NativeStartEvidence("codex", directory, ExecutionServices{}); err == nil && heldErr == nil {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	identity, err := NativeStartEvidence("codex", directory, ExecutionServices{})
	if err != nil {
		t.Fatal(err)
	}
	candidate, err := f.PrepareControl(app.ControlInput{Request: workflow.ControlAbort})
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err := confirmFacadeFixtureControl(t, f, candidate); err != nil {
		t.Fatal(err)
	}
	if err := <-done; err != nil {
		t.Fatalf("Ask foreground: %v %s", err, out.Bytes())
	}
	for _, path := range []string{filepath.Join(s.config, "release-turn"), filepath.Join(directory, "exit.json")} {
		if _, err := os.Stat(path); !os.IsNotExist(err) {
			t.Fatal("Ask returned after the original job was released or completed", path, err)
		}
	}
	var response struct {
		Boundary string            `json:"boundary"`
		Run      app.Run           `json:"run"`
		Blocked  map[string]string `json:"blocked"`
	}
	if err := json.Unmarshal(out.Bytes(), &response); err != nil {
		t.Fatal(err)
	}
	if response.Boundary != "ASK" || len(response.Run.PendingAsks) != 1 || len(response.Blocked) != 0 || !NativeJobAlive(directory) || nativePeerTurns(t, s) != 1 {
		t.Fatalf("Ask lost its independent original job: %s", out.Bytes())
	}
	if got, err := NativeStartEvidence("codex", directory, ExecutionServices{}); err != nil || got != identity {
		t.Fatal("foreground return changed original acknowledgement", got, err)
	}
	body, err := confirmInstalledFixtureControl(t, s.command(binary, "workflow", "serve"), fRoot(ref), s.runID, candidate)
	if err != nil || !NativeJobAlive(directory) || nativePeerTurns(t, s) != 1 {
		t.Fatalf("control consumer did not release its local lease at Ask: %v %s", err, body)
	}
	run, err := f.Show()
	if err != nil {
		t.Fatal(err)
	}
	if run.Next.Kind != workflow.KindAsk {
		t.Fatalf("control consumer returned before the run waits for its Ask: %+v %s", run.Next, body)
	}
	decline, err := f.PrepareControl(app.ControlInput{Ask: 1, Choice: "decline", Reason: "Continue the original live task"})
	if err != nil || len(run.PendingAsks) != 1 {
		t.Fatal("original Ask unavailable", err)
	}
	if _, _, err := confirmFacadeFixtureControl(t, f, decline); err != nil {
		t.Fatal(err)
	}
	release()
	var source map[string]any
	for {
		source, err = NativeJobSource("codex", directory, ExecutionServices{})
		if err == nil {
			if _, exitErr := os.Stat(filepath.Join(directory, "exit.json")); exitErr == nil {
				break
			}
		} else if _, exitErr := os.Stat(filepath.Join(directory, "exit.json")); exitErr == nil {
			t.Fatal("original completed job lacks its source", err)
		}
		time.Sleep(10 * time.Millisecond)
	}
	if source["identity"] != identity || nativePeerTurns(t, s) != 1 {
		t.Fatal("unconsumed original result changed identity or turn count")
	}
	for range 2 {
		body, err := s.command(binary, "workflow", "drive", "--root", fRoot(ref), "--run-id", s.runID, "--machine").CombinedOutput()
		if err != nil || json.Unmarshal(body, &response) != nil || response.Boundary != "ASK" || len(response.Blocked) != 0 {
			t.Fatalf("original source collection: %v %s", err, body)
		}
		recovered, err := NativeJobSource("codex", directory, ExecutionServices{})
		if err != nil {
			t.Fatal("collection or replay lost the original source", err)
		}
		if !proofcodec.ValuesEqual(recovered, source) {
			t.Fatalf("collection or replay changed the original source: before=%#v after=%#v", source, recovered)
		}
		if turns := nativePeerTurns(t, s); turns != 2 {
			t.Fatalf("collection or replay issued %d turns, want original developer and independent gate: %s", turns, body)
		}
	}
	var state struct {
		Content workflow.State `json:"content"`
	}
	body, err = os.ReadFile(filepath.Join(fRoot(ref), app.EngineNamespace, s.runID, "state.json"))
	if err != nil || json.Unmarshal(body, &state) != nil {
		t.Fatal("original accepted state unavailable", err)
	}
	_, execution, err := state.Content.Execution(operation.Ref)
	termination := execution.Termination()
	if err != nil || termination == nil || termination.Ref != operation.Ref || termination.RequestDigest != operation.RequestDigest ||
		termination.Cause != workflow.ExecutionCompleted || !vcs.SamePath(termination.SourceResult, filepath.Join(directory, "source.json")) ||
		state.Content.Results[ref.ActionID].Outcome != workflow.OutcomePass {
		t.Fatal("same source did not reach original result/receipt admission")
	}
	t.Logf("foreground=ASK live_original_identity=%s original_action=%s original_attempt=%s developer_turns=1 total_with_gate=2", identity, ref.ActionID, ref.AttemptID)
}
