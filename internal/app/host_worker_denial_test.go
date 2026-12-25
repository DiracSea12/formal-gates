package app

import (
	"bytes"
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"reflect"
	"sync"
	"testing"

	"formal-gates/internal/engine/workflow"
	"formal-gates/internal/harness"
	"formal-gates/internal/host"
)

func claudeCreationDenial(t *testing.T, operation workflow.ExecutionOperation) workflow.ExecutionObservation {
	t.Helper()
	var request struct{ Prompt string }
	if err := json.Unmarshal(operation.Request, &request); err != nil {
		t.Fatal(err)
	}
	fact := workflow.ExecutionObservation{Ref: operation.Ref, RequestDigest: operation.RequestDigest,
		Kind: workflow.ExecutionStartFailed, Operation: workflow.ExecutionStart, Reason: "original native creation denied",
		Source: filepath.Join(operation.Directory, "native-observation-start.json"), EventID: "original-native-event"}
	body, err := json.Marshal(struct {
		workflow.ExecutionObservation
		Native any `json:"native"`
	}{fact, map[string]any{
		"session": operation.Parent,
		"request": map[string]any{"subagentType": "formal-gates:" + operation.Locator, "prompt": request.Prompt, "description": operation.Material.ActionID, "cwd": operation.Workspace},
		"result":  map[string]any{"deny": fact.Reason},
	}})
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(fact.Source, body, 0600); err != nil {
		t.Fatal(err)
	}
	return fact
}

func TestClaudeCreationDenialSurvivesPublicAdmissionRecoveryAndAbort(t *testing.T) {
	requireEndToEnd(t)
	f, operation := nativeChildApplication(t, host.Claude, "opus", "max")
	fact := claudeCreationDenial(t, operation)
	originalRequest := readWorkerFile(t, filepath.Join(operation.Directory, "native-request.json"))
	originalSource := readWorkerFile(t, fact.Source)
	before, err := f.engine.Load()
	if err != nil {
		t.Fatal(err)
	}
	// A connection can disappear after the source is written and before admission.
	f, err = f.dependencies.Open(f.root, f.runID)
	if err != nil {
		t.Fatal(err)
	}
	var wg sync.WaitGroup
	for range 2 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if _, err := observeExecution(f, context.Background(), Session{ObserveOnly: true}, operation.Ref, fact, host.Call{Provider: host.Claude, Session: operation.Parent}); err != nil {
				t.Error("original refusal was not admitted", err)
			}
		}()
	}
	wg.Wait()
	admitted, err := f.engine.Load()
	if err != nil {
		t.Fatal(err)
	}
	attempt, execution, err := admitted.State.Execution(operation.Ref)
	if err != nil || !attempt.ExecutionStopped() || execution.Termination() != nil || execution.Reference.Provider != "" || execution.Observed.Kind != workflow.ExecutionStartFailed || execution.Observed.Reason != fact.Reason || len(attempt.Executions) != 1 || attempt.BusinessFailures != 0 || len(admitted.State.Results) != 0 || len(admitted.State.PendingAsks) != len(before.State.PendingAsks) {
		t.Fatal("refusal changed the business obligation or invented a child", attempt, execution, err)
	}
	if !reflect.DeepEqual(admitted.State.Cost, before.State.Cost) {
		t.Fatal("unstarted child added native usage", admitted.State.Cost, before.State.Cost)
	}
	delayedOperation := operation
	delayedOperation.Kind = workflow.ExecutionObserve
	delayed := harness.ExecutionOperationErrorFact(delayedOperation, context.Canceled)
	admitNativeChild(t, f, operation, delayed)
	admitted, err = f.engine.Load()
	if err != nil {
		t.Fatal(err)
	}
	_, retained, err := admitted.State.Execution(operation.Ref)
	if err != nil || !reflect.DeepEqual(retained.Observed, execution.Observed) {
		t.Fatal("delayed connection error erased the original refusal", retained, err)
	}
	for range 2 {
		f, err = f.dependencies.Open(f.root, f.runID)
		if err != nil {
			t.Fatal(err)
		}
		repeated, err := fixtureExecution(t, f, operation.Material.ActionID)
		if err != nil || repeated.Kind != workflow.ExecutionObserve || repeated.Ref != operation.Ref {
			t.Fatal("refusal silently authorized a new creation", repeated, err)
		}
		result := admitNativeChild(t, f, operation, *execution.Observed)
		if result.Run.RunID == "" {
			t.Fatal("replay lost the original run")
		}
		current, err := f.engine.Load()
		if err != nil || current.Revision != admitted.Revision {
			t.Fatal("replaying refusal changed durable authority", current.Revision, err)
		}
	}
	var observations int
	result, err := f.AdmitAndAdvance(context.Background(), controlledBy(t, f, Session{Provider: host.Claude, Parent: operation.Parent,
		Perform: func(_ context.Context, current workflow.ExecutionOperation) (workflow.ExecutionObservation, error) {
			if current.Ref != operation.Ref || current.Kind != workflow.ExecutionObserve {
				t.Errorf("unexpected operation after refusal: %+v", current)
			}
			observations++
			event, err := f.ExecutionObservation(current.Ref, fact, host.Call{Provider: host.Claude, Session: operation.Parent})
			if err != nil {
				return workflow.ExecutionObservation{}, err
			}
			return *event.Execution, nil
		}}))
	if observations != 1 || result.Blocked[operation.Ref.ExecutionID] != fact.Reason {
		t.Fatal("original refusal did not reach the controller", observations, result.Blocked, err)
	}
	if !bytes.Equal(originalSource, readWorkerFile(t, fact.Source)) || !bytes.Equal(originalRequest, readWorkerFile(t, filepath.Join(operation.Directory, "native-request.json"))) {
		t.Fatal("recovery changed original request or denial evidence")
	}
	run := abortHostWorker(t, f)
	for _, intent := range run.AdapterIntents {
		if intent.Terminate != nil {
			t.Fatal("cancellation requested termination for an unstarted child", intent)
		}
	}
	run, err = f.Drive()
	if err != nil || run.Status != "ABORTED" {
		t.Fatal("known unstarted child prevented cancellation", run.Status, err)
	}
	final, err := f.currentOrTerminalState()
	if err != nil {
		t.Fatal(err)
	}
	for _, intent := range final.State.PendingHostActions {
		if intent.Terminate != nil {
			t.Fatal("cancellation invented a child to terminate", intent)
		}
	}
}

func TestClaudeCreationDenialAllowsConfirmedResetSuccessor(t *testing.T) {
	requireEndToEnd(t)
	f, operation := nativeChildApplication(t, host.Claude, "opus", "max")
	admitNativeChild(t, f, operation, claudeCreationDenial(t, operation))
	request, err := f.PrepareControl(ControlInput{Request: workflow.ControlReset})
	if err != nil {
		t.Fatal(err)
	}
	_, run, err := submitControlWithHost(t, f, request)
	if err != nil {
		t.Fatal(err)
	}
	decision, err := f.PrepareControl(ControlInput{Ask: askPosition(t, run, workflow.ControlReset), Choice: "proceed", Reason: "Reconsider the original workflow after native rejection"})
	if err != nil {
		t.Fatal(err)
	}
	_, run, err = submitControlWithHost(t, f, decision)
	if err != nil {
		t.Fatal(err)
	}
	if run.PendingRequirementAsk == nil {
		t.Fatal("known unstarted child prevented reset from reaching confirmation")
	}
	for _, intent := range run.AdapterIntents {
		if intent.Terminate != nil {
			t.Fatal("reset invented a child to terminate", intent)
		}
	}
	confirm, err := f.PrepareControl(ControlInput{Ask: askPosition(t, run, workflow.ControlRequestRequirementChange), Choice: "proceed", Reason: "Confirm the preserved materials and restart the selected duties"})
	if err != nil {
		t.Fatal(err)
	}
	_, run, err = submitControlWithHost(t, f, confirm)
	if err != nil {
		t.Fatal(err)
	}
	for action := range run.WorkerMaterials {
		successor, err := f.prepareExecution(t.Context(), action, controlledBy(t, f, Session{Provider: host.Claude, Parent: operation.Parent, ReceiveOperations: func() bool { return true }}))
		if err != nil || successor == nil || successor.Kind != workflow.ExecutionStart || successor.Ref == operation.Ref || successor.Locator == operation.Locator {
			t.Fatal("confirmed reset failed to issue its legitimate successor", successor, err)
		}
		repeated, err := f.prepareExecution(t.Context(), action, controlledBy(t, f, Session{Provider: host.Claude, Parent: operation.Parent, ReceiveOperations: func() bool { return true }}))
		if err != nil || repeated.Kind != workflow.ExecutionObserve || repeated.Ref != successor.Ref {
			t.Fatal("successor acquired another Start grant", repeated, err)
		}
		return
	}
	t.Fatal("confirmed reset did not restore the original review duty")
}
