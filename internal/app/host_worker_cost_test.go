package app

import (
	"os"
	"path/filepath"
	"testing"

	"formal-gates/internal/app/runstate"
	"formal-gates/internal/engine/workflow"
	"formal-gates/internal/host"
)

func TestCrossConversationUserInputMarksOwnerCostUnavailable(t *testing.T) {
	requireEndToEnd(t)
	const original = "11111111-1111-4111-8111-111111111111"
	const current = "22222222-2222-4222-8222-222222222222"
	const child = "33333333-3333-4333-8333-333333333333"
	f, _, material := hostWorkerFacade(t, original)
	operation, err := fixtureExecution(t, f, material.ActionID)
	if err != nil {
		t.Fatal(err)
	}
	reference := codexWorkerSource(t, operation, child, "original-turn")
	recordedHostWorker(t, f, operation, reference)
	if additional, err := f.unmeteredController(); err != nil || additional {
		t.Fatal("original parent was treated as another conversation", err)
	}
	request, err := f.PrepareControl(ControlInput{Request: workflow.ControlAbort})
	if err != nil {
		t.Fatal(err)
	}
	request.Event.Request.Adoption = nil
	_, run, err := f.SubmitUserControl(host.Call{}, request, func(any) error { return nil })
	if err != nil {
		t.Fatal(err)
	}
	candidate, err := f.PrepareControl(ControlInput{Ask: askPosition(t, run, workflow.ControlAbort), Choice: "abort", UserInput: &workflow.ControlUserInput{Session: current, Choice: "abort"}})
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err := f.SubmitUserControl(host.Call{}, candidate, func(any) error { return nil }); err != nil {
		t.Fatal(err)
	}
	if additional, err := f.unmeteredController(); err != nil || !additional {
		t.Fatal("accepted user input from another conversation was not retained for cost", err)
	}
	if _, err := f.finishOwnerCost(); err != nil {
		t.Fatal(err)
	}
	snapshot, err := f.engine.Load()
	if err != nil || snapshot.State.OwnerSession != original || snapshot.State.OwnerTranscript != "" || snapshot.State.Cost == nil || snapshot.State.Cost.Owner == nil || snapshot.State.Cost.Owner.Source != workflow.CostUnavailable {
		t.Fatal("unmeasured response was attributed to the original conversation", err)
	}
}

func TestSliceCheckpointRetainsUnavailableControllerCost(t *testing.T) {
	requireEndToEnd(t)
	t.Parallel()
	child := promotedSlice(t, "selected", OwnerBinding{})
	state := driverState(t, child)
	entry := workflow.OwnerCost{Source: workflow.CostUnavailable, Reason: "additional controlling conversation has no bound usage interval"}
	if err := child.f.engine.CheckpointSlice(state.PromotedSnapshot(), state.PromotedDigest(), &entry, "", runstate.Observation{}); err != nil {
		t.Fatal("checkpoint dropped the unavailable controller cost", err)
	}
	snapshot, err := child.f.engine.Load()
	if err != nil || snapshot.State.SliceReceipt == nil || snapshot.State.SliceReceipt.Receipt.Cost == nil || snapshot.State.SliceReceipt.Receipt.Cost.Owner == nil || *snapshot.State.SliceReceipt.Receipt.Cost.Owner != entry || snapshot.State.SliceReceipt.Receipt.OwnerTranscript != "" {
		t.Fatal("checkpoint changed the cost source or original owner binding", err)
	}
}

func TestOwnerCostRetainsUncommittedNativeAttempt(t *testing.T) {
	requireEndToEnd(t)
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	path := filepath.Join(t.TempDir(), "owner.jsonl")
	initial := `{"sessionId":"session","event":{"seq":1,"type":"assistant/message","data":{"usage":{"inputTokens":100,"cacheReadTokens":20,"outputTokens":10}}}}` + "\n"
	if err := os.WriteFile(path, []byte(initial), 0600); err != nil {
		t.Fatal(err)
	}
	f, root := workerMaterialHostFacade(t, "deepseek-harness", OwnerBinding{Session: "session", Transcript: path, Provider: "deepseek-harness"})
	attempt := `{"sessionId":"session","event":{"seq":2,"type":"assistant/attempt","data":{}}}` + "\n"
	file, err := os.OpenFile(path, os.O_WRONLY|os.O_APPEND, 0)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := file.WriteString(attempt); err != nil {
		file.Close()
		t.Fatal(err)
	}
	if err := file.Close(); err != nil {
		t.Fatal(err)
	}
	_, observed, err := f.observeOwnerCost()
	if err != nil || observed == nil || observed.Source != workflow.CostUnavailable || observed.Reason != "DSH interrupted model attempt has no committed usage" || observed.RecheckTranscript {
		t.Fatal("uncommitted native usage was classified as a transient transcript read", observed, err)
	}
	if _, err := f.finishOwnerCost(); err != nil {
		t.Fatal(err)
	}
	reopened, err := f.dependencies.Open(root, f.runID)
	if err != nil {
		t.Fatal(err)
	}
	snapshot, err := reopened.engine.Load()
	if err != nil || snapshot.State.OwnerSession != "session" || snapshot.State.OwnerTranscript != path || snapshot.State.Cost == nil || snapshot.State.Cost.Owner == nil || *snapshot.State.Cost.Owner != *observed {
		t.Fatal("reopening lost the original native source and unavailable cost", err)
	}
}
