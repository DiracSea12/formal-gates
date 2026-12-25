package cli

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"testing"

	"formal-gates/internal/app"
	"formal-gates/internal/engine/testkit"
	"formal-gates/internal/engine/worker"
	"formal-gates/internal/engine/workflow"
	"formal-gates/internal/harness"
	"formal-gates/internal/host"
)

func testDependencies() app.Dependencies {
	return app.Dependencies{
		NativeVCSRunner:     testkit.VCSRunner,
		ResolveInstallation: testkit.FixtureInstallation[app.Admission], NativeExecutionBinding: harness.NativeBinding,
		NativeConfigRoot:    harness.NativeConfigRoot,
		VerifyController:    harness.VerifyController,
		NativeUsageSource:   harness.NativeUsageSource,
		WorkerTools:         harness.WorkerToolDeclarations,
		NativeStartVerifier: harness.VerifyNativeStart,
		NativeJobAlive:      harness.NativeJobAlive,
		WorkerResultEvidence: func(provider, directory string, source map[string]any) (worker.ResultSource, error) {
			return harness.NativeWorkerResultEvidence(provider, directory, source, testExecutionServices())
		},
		VerifyExecutionObservation: func(op workflow.ExecutionOperation, fact workflow.ExecutionObservation, caller host.Call) (workflow.ExecutionObservation, error) {
			return harness.VerifyExecutionObservation(op, fact, caller, testExecutionServices())
		},
	}
}
func testExecutionServices() harness.ExecutionServices {
	dependencies := testDependencies()
	return harness.ExecutionServices{
		Reference: dependencies.ExecutionReference, Context: dependencies.ExecutionContext, Observed: dependencies.ExecutionObserved,
		WorkspacePaths: dependencies.WorkerWorkspacePaths, RecordWrites: dependencies.RecordWorkerWrites, AdmitWorkspace: dependencies.AdmitWorkspaceExecution,
		RecordToolWrite: dependencies.RecordWorkerToolWrite,
		ClaimMessage:    dependencies.PendingNativeMessage, Messages: dependencies.NativeTaskMessages, ReadMessage: dependencies.ReadNativeMessage,
		ReceiptMessage: dependencies.RecordNativeMessage, EvidenceWindow: dependencies.WorkerEvidenceWindow, Payload: dependencies.NativeMessagePayload,
	}
}
func testIO() IO { return IO{Application: testDependencies(), Services: testExecutionServices()} }

// workflowExecutionFixture claims an issued operation through the application.
// Scenarios supply its independent native and semantic facts explicitly.
func workflowExecutionFixture(t *testing.T, f *app.Application, action string) workflow.ExecutionOperation {
	t.Helper()
	run, state, err := readNativeConsumerState(f)
	if err != nil {
		t.Fatal(err)
	}
	attempt, _ := state.AttemptForAction(action)
	if execution, ok := attempt.CurrentExecution(); ok && app.IssuedExecutionPending(execution) {
		ref := workflow.ExecutionRef{RunID: run.RunID, Task: attempt.Task, Generation: attempt.Generation, AttemptID: attempt.ID, ExecutionID: execution.ID}
		operation, err := f.ExecutionOperation(ref)
		if err != nil {
			t.Fatal(err)
		}
		return operation
	}
	material, ok := run.WorkerMaterials[action]
	if !ok {
		t.Fatal("fixture action has no issued material", action)
	}
	var value worker.Material
	if err := readJSONFileInto(material.Path, &value); err != nil {
		t.Fatal(err)
	}
	result := claimIssuedOperations(t, f, state, value.Input.Provider)
	var selected workflow.ExecutionOperation
	for _, operation := range result.Operations {
		if operation.Ref.RunID == run.RunID && operation.Material.ActionID == action {
			selected = operation
			continue
		}
		if operation.Kind == workflow.ExecutionStart {
			t.Fatal("fixture has no consumer for another issued native operation", operation.Ref)
		}
	}
	if selected.Ref.ExecutionID != "" {
		return selected
	}
	t.Fatal("fixture did not claim its issued action", action, result.Blocked)
	return workflow.ExecutionOperation{}
}

// claimIssuedOperations claims everything issued for the provider's workers.
func claimIssuedOperations(t *testing.T, f *app.Application, state *workflow.State, provider string) app.AdvanceResult {
	t.Helper()
	caller := controllerCall(t, state)
	parent := state.OwnerSession
	if state.ControllerParent() != "" {
		parent = caller.Session
	}
	if parent == "" {
		parent = "fixture-controller"
	}
	result, err := f.AdmitAndAdvance(context.Background(), app.Session{ClaimOnly: true, Provider: provider, Parent: parent, Caller: caller,
		ReceiveOperations: func() bool { return true }, NativeStart: func() bool { return true }})
	if err != nil {
		t.Fatal(err)
	}
	return result
}

func workflowExecutionEvent(t *testing.T, operation workflow.ExecutionOperation, kind workflow.ExecutionObservationKind, cause workflow.ExecutionEndCause) workflow.Event {
	t.Helper()
	payload, err := json.Marshal(map[string]string{"session": operation.Ref.ExecutionID})
	if err != nil {
		t.Fatal(err)
	}
	fact := workflow.ExecutionObservation{Ref: operation.Ref, RequestDigest: operation.RequestDigest, EventID: operation.Ref.ExecutionID + ":" + string(kind), Source: filepath.Join(operation.Directory, "fixture-"+string(kind)+".json"), Kind: kind, Cause: cause, Reference: workflow.NativeHandle{Provider: operation.Provider, Payload: payload}}
	if operation.Reference.Provider != "" {
		fact.Reference = operation.Reference
	}
	body, err := json.Marshal(fact)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(fact.Source, body, 0600); err != nil {
		t.Fatal(err)
	}
	event, err := workflow.NewExecutionObservationEvent(fact)
	if err != nil {
		t.Fatal(err)
	}
	return event
}

// controllerBinding names the conversation that owns a run; DSH identifies it
// by the transcript its permission record belongs to.
func controllerBinding(root, provider, session string) app.OwnerBinding {
	if provider != host.DeepSeek {
		return app.OwnerBinding{Session: session}
	}
	return app.OwnerBinding{Provider: provider, Session: session, Transcript: filepath.Join(filepath.Dir(root), session+".jsonl")}
}

// runController is the conversation that owns the run, with the permission
// record its host keeps for the turn in progress: full access.
func runController(t *testing.T, f *app.Application) host.Call {
	t.Helper()
	_, state, err := readNativeConsumerState(f)
	if err != nil {
		t.Fatal(err)
	}
	return controllerCall(t, state)
}

// controllerCall is runController for a run state the caller has already read.
func controllerCall(t *testing.T, state *workflow.State) host.Call {
	t.Helper()
	// A child run is controlled by the conversation of the run that owns it.
	session := state.OwnerSession
	if state.ControllerParent() != "" {
		source, err := host.Lookup(state.RunProvider)
		if err != nil {
			t.Fatal(err)
		}
		session = source.CurrentSession()
	}
	return testkit.ControllerCall(t, state, session)
}
