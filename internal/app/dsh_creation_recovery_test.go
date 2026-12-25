package app

import (
	"context"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"testing"

	"formal-gates/internal/engine/workflow"
	"formal-gates/internal/harness"
	"formal-gates/internal/host"
)

func TestDSHCreationAcknowledgementRecovery(t *testing.T) {
	node, err := exec.LookPath("node")
	if err != nil {
		t.Skip("node not installed")
	}
	f, session := executionApplication(t, host.DeepSeek, host.DeepSeek)
	retainNativeEvidence(t, f)
	op := onlyExecution(t, executionAdvance(t, f, session))
	retainState := func(name string) {
		t.Helper()
		body, err := os.ReadFile(filepath.Join(f.stateDir, "state.json"))
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(op.Directory, name+"-state.json"), body, 0600); err != nil {
			t.Fatal(err)
		}
	}
	input, output := filepath.Join(op.Directory, "creation-operation.json"), filepath.Join(op.Directory, "creation-observations.json")
	body, err := json.Marshal(op)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(input, body, 0600); err != nil {
		t.Fatal(err)
	}
	command := exec.Command(node, "../validate/testdata/dsh_creation_recovery.test.mjs", "../validate/dsh_plugin.mjs", input, output)
	if out, err := command.CombinedOutput(); err != nil {
		t.Fatalf("native creation recovery failed: %v\n%s", err, out)
	} else {
		t.Log(string(out))
	}
	var facts struct {
		Started, Blocked, Unknown, Ended workflow.ExecutionObservation
		Concurrent                       []workflow.ExecutionObservation
		Starts                           int
	}
	body, err = os.ReadFile(output)
	if err == nil {
		err = json.Unmarshal(body, &facts)
	}
	if err != nil || facts.Starts != 1 {
		t.Fatal("original creation evidence unavailable", facts.Starts, err)
	}
	f.dependencies.VerifyExecutionObservation = func(operation workflow.ExecutionOperation, fact workflow.ExecutionObservation, caller host.Call) (workflow.ExecutionObservation, error) {
		return harness.VerifyExecutionObservation(operation, fact, caller, harness.ExecutionServices{})
	}
	caller := host.Call{Provider: host.DeepSeek, Session: op.Parent}
	if _, err := harness.VerifyExecutionObservation(op, facts.Ended, caller, harness.ExecutionServices{}); err != nil {
		t.Fatal("termination cannot recover an unregistered original creation", err)
	}
	f, err = f.dependencies.Open(f.root, f.runID)
	if err != nil {
		t.Fatal(err)
	}
	current := onlyExecution(t, executionAdvance(t, f, session))
	if current.Ref != op.Ref || current.Kind != workflow.ExecutionObserve || current.Reference.Provider != "" {
		t.Fatal("lost acknowledgement changed the original unregistered execution", current)
	}
	retainState("creation-unregistered")
	for _, fact := range []workflow.ExecutionObservation{facts.Blocked, facts.Unknown} {
		view, err := observeExecution(f, context.Background(), session, op.Ref, fact, caller)
		if err != nil {
			t.Fatal("recovered creation did not reach common admission", err)
		}
		observed := onlyExecution(t, view)
		if observed.Ref != op.Ref || observed.Kind != workflow.ExecutionObserve || !jsonValuesEqual(observed.Reference, facts.Started.Reference) {
			t.Fatal("unproved termination replaced its original writer", observed)
		}
	}
	retainState("writer-held")
	f, err = f.dependencies.Open(f.root, f.runID)
	if err != nil {
		t.Fatal(err)
	}
	type observationResult struct {
		view AdvanceResult
		err  error
	}
	results := make(chan observationResult, len(facts.Concurrent))
	for _, fact := range facts.Concurrent {
		go func() {
			view, err := observeExecution(f, context.Background(), session, op.Ref, fact, caller)
			results <- observationResult{view, err}
		}()
	}
	var next workflow.ExecutionOperation
	starts := 0
	for range facts.Concurrent {
		result := <-results
		if result.err != nil {
			t.Fatal("recovered creation failed common admission after reopen", result.err)
		}
		operation := onlyExecution(t, result.view)
		if operation.Kind == workflow.ExecutionStart {
			starts++
			next = operation
		}
	}
	if starts != 1 || next.Ref.ExecutionID == op.Ref.ExecutionID || next.Locator == op.Locator || next.Ref.AttemptID != op.Ref.AttemptID || next.Ref.Task != op.Ref.Task || next.Ref.Generation != op.Ref.Generation || next.Material != op.Material {
		t.Fatal("lost creation acknowledgement did not preserve its original duty and unique successor", starts, op, next)
	}
	for _, fact := range []workflow.ExecutionObservation{facts.Ended, facts.Blocked, facts.Ended} {
		view, err := observeExecution(f, context.Background(), session, op.Ref, fact, caller)
		if err != nil || len(view.Operations) != 1 || view.Operations[0].Ref != next.Ref || view.Operations[0].Kind != workflow.ExecutionObserve {
			t.Fatal("late original creation evidence duplicated recovery", view.Operations, err)
		}
	}
	snapshot, err := f.engine.Load()
	if err != nil {
		t.Fatal(err)
	}
	attempt, execution, err := snapshot.State.Execution(op.Ref)
	if err != nil || attempt.BusinessFailures != 0 || len(attempt.Executions) != 2 || execution.Termination() == nil || execution.Termination().Cause != workflow.ExecutionInterrupted || execution.RetiredReason == "" {
		t.Fatal("creation acknowledgement loss changed the business budget or revived the old execution", attempt, execution, err)
	}
	if _, err := os.Stat(filepath.Join(op.Directory, "source.json")); !os.IsNotExist(err) {
		t.Fatal("creation recovery invented a successful semantic result", err)
	}
	retainState("writer-replaced")
}
