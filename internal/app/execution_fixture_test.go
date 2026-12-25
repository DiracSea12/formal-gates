package app

import (
	"encoding/json"
	"fmt"
	"testing"

	"formal-gates/internal/engine/worker"
	"formal-gates/internal/engine/workflow"
	"formal-gates/internal/harness"
	"formal-gates/internal/host"
)

// fixtureExecution signs the real request for one issued action. Native facts
// are supplied separately by the calling scenario.
func fixtureExecution(t *testing.T, f *Application, action string, session ...Session) (workflow.ExecutionOperation, error) {
	t.Helper()
	snapshot, err := f.engine.Load()
	if err != nil {
		return workflow.ExecutionOperation{}, err
	}
	input, ok := snapshot.State.WorkerInput(action, f.definition)
	if !ok {
		return workflow.ExecutionOperation{}, fmt.Errorf("fixture action %s has no issued input", action)
	}
	// A native execution under a host that reads its controller's grant is
	// signed through the native binding production assembles.
	if source, err := host.Lookup(snapshot.State.RunProvider); err == nil && source.ReadControllerGrant != nil && f.dependencies.NativeExecutionBinding == nil {
		if choice, err := host.Lookup(input.Execution.Provider); err == nil && choice.InstallName != "" {
			f.dependencies.NativeExecutionBinding = harness.NativeBinding
		}
	}
	parent := snapshot.State.OwnerSession
	if parent == "" {
		parent = "fixture-controller"
	}
	var current Session
	if len(session) != 0 && session[0].Provider != "" {
		current = session[0]
	} else {
		current = controlledByState(t, snapshot.State, Session{Provider: input.Provider, Parent: parent, ReceiveOperations: func() bool { return true }})
	}
	operation, err := f.prepareExecution(t.Context(), action, current)
	if err != nil {
		return workflow.ExecutionOperation{}, err
	}
	if operation == nil {
		return workflow.ExecutionOperation{}, fmt.Errorf("fixture action %s has no current execution", action)
	}
	return *operation, nil
}

func fixtureNativeRequest(t *testing.T, operation workflow.ExecutionOperation) map[string]any {
	t.Helper()
	var request map[string]any
	if err := json.Unmarshal(operation.Request, &request); err != nil {
		t.Fatal(err)
	}
	return request
}

// fixturePrompt renders the first prompt of a child that received an operation.
func fixturePrompt(t *testing.T, operation workflow.ExecutionOperation, material worker.Material) string {
	t.Helper()
	tools, err := harness.WorkerToolDeclarations(operation.Request, material)
	if err != nil {
		t.Fatal(err)
	}
	return material.ExecutionPrompt(tools)
}

func fixtureExecutionFact(t *testing.T, f *Application, operation workflow.ExecutionOperation, kind workflow.ExecutionObservationKind, cause workflow.ExecutionEndCause, id string) workflow.Event {
	t.Helper()
	fact := executionStarted(t, operation)
	snapshot, err := f.engine.Load()
	if err != nil {
		t.Fatal(err)
	}
	_, execution, err := snapshot.State.Execution(operation.Ref)
	if err != nil {
		t.Fatal(err)
	}
	if execution.Reference.Provider != "" {
		fact.Reference = execution.Reference
	}
	fact.Kind, fact.Cause, fact.EventID = kind, cause, id
	return executionEvent(t, fact)
}

func replaceFixtureExecution(t *testing.T, d *validationDriver, action string) workflow.ExecutionOperation {
	t.Helper()
	old, err := fixtureExecution(t, d.f, action, d.session)
	if err != nil {
		t.Fatal(err)
	}
	state := driverState(t, d)
	attempt, _, err := state.Execution(old.Ref)
	if err != nil {
		t.Fatal(err)
	}
	original := readWorkerFile(t, old.Material.Path)
	d.submit(fixtureExecutionFact(t, d.f, old, workflow.ExecutionEnded, workflow.ExecutionInterrupted, string(d.eventID())))
	d.reopen()
	d.receipt(action)
	next, err := fixtureExecution(t, d.f, action, d.session)
	if err != nil {
		t.Fatal(err)
	}
	current, _, err := driverState(t, d).Execution(next.Ref)
	if err != nil || next.Ref.ExecutionID == old.Ref.ExecutionID || next.Ref.AttemptID != old.Ref.AttemptID || current.BusinessFailures != attempt.BusinessFailures || next.Material != old.Material || string(readWorkerFile(t, next.Material.Path)) != string(original) {
		t.Fatal("physical replacement changed the original attempt, budget or material", err)
	}
	return next
}
