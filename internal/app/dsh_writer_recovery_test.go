package app

import (
	"bytes"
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

func TestDSHWriterRecoveryPreservesOriginalDuty(t *testing.T) {
	node, err := exec.LookPath("node")
	if err != nil {
		t.Skip("node not installed")
	}
	f, session := executionApplication(t, host.DeepSeek, host.DeepSeek)
	retainNativeEvidence(t, f)
	op := onlyExecution(t, executionAdvance(t, f, session))
	if op.Parent != session.Parent || op.Provider != host.DeepSeek {
		t.Fatal("original operation is not a same-host native child", op)
	}
	material, err := os.ReadFile(op.Material.Path)
	if err != nil {
		t.Fatal(err)
	}
	home := filepath.Join(f.root, ".gates", "tmp", "writer-recovery")
	if err := os.MkdirAll(home, 0700); err != nil {
		t.Fatal(err)
	}
	retainState := func(name string) {
		t.Helper()
		body, err := os.ReadFile(filepath.Join(f.stateDir, "state.json"))
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(home, name+"-state.json"), body, 0600); err != nil {
			t.Fatal(err)
		}
	}
	input := filepath.Join(home, "operation.json")
	body, err := json.Marshal(op)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(input, body, 0600); err != nil {
		t.Fatal(err)
	}
	command := exec.Command(node, "../validate/testdata/dsh_writer_recovery.test.mjs", "../validate/dsh_plugin.mjs", home, input)
	if out, err := command.CombinedOutput(); err != nil {
		t.Fatalf("original writer recovery fixture failed: %v\n%s", err, out)
	} else {
		t.Log(string(out))
	}
	var facts struct {
		Started, Blocked, Ended workflow.ExecutionObservation
		Concurrent              []workflow.ExecutionObservation
	}
	body, err = os.ReadFile(filepath.Join(home, "writer-recovery-results.json"))
	if err == nil {
		err = json.Unmarshal(body, &facts)
	}
	if err != nil {
		t.Fatal("original fixture evidence unavailable", err)
	}
	f.dependencies.VerifyExecutionObservation = func(operation workflow.ExecutionOperation, fact workflow.ExecutionObservation, caller host.Call) (workflow.ExecutionObservation, error) {
		return harness.VerifyExecutionObservation(operation, fact, caller, harness.ExecutionServices{})
	}
	caller := host.Call{Provider: host.DeepSeek, Session: op.Parent}
	for _, fact := range []workflow.ExecutionObservation{facts.Started, facts.Blocked} {
		view, err := observeExecution(f, context.Background(), session, op.Ref, fact, caller)
		if err != nil || len(view.Operations) != 1 || view.Operations[0].Ref != op.Ref || view.Operations[0].Kind != workflow.ExecutionObserve {
			t.Fatal("unproved writer was replaced", view.Operations, err)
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
			t.Fatal("concurrent writer evidence did not reach common admission after restart", result.err)
		}
		operation := onlyExecution(t, result.view)
		if operation.Kind == workflow.ExecutionStart {
			starts++
			next = operation
		}
	}
	if starts != 1 {
		t.Fatal("concurrent original observations did not issue exactly one successor", starts)
	}
	if next.Kind != workflow.ExecutionStart || next.Ref.ExecutionID == op.Ref.ExecutionID || next.Locator == op.Locator || next.Ref.AttemptID != op.Ref.AttemptID || next.Ref.Task != op.Ref.Task || next.Ref.Generation != op.Ref.Generation || next.Material != op.Material {
		t.Fatal("writer recovery changed the original duty or reused its writer", op, next)
	}
	for _, late := range []workflow.ExecutionObservation{facts.Ended, facts.Blocked, facts.Ended} {
		view, err := observeExecution(f, context.Background(), session, op.Ref, late, caller)
		if err != nil || len(view.Operations) != 1 || view.Operations[0].Ref != next.Ref || view.Operations[0].Kind != workflow.ExecutionObserve {
			t.Fatal("replayed or late evidence duplicated a successor", view.Operations, err)
		}
	}
	snapshot, err := f.engine.Load()
	if err != nil {
		t.Fatal(err)
	}
	attempt, execution, err := snapshot.State.Execution(op.Ref)
	if err != nil || attempt.BusinessFailures != 0 || len(attempt.Executions) != 2 || execution.Termination() == nil || execution.Termination().Cause != workflow.ExecutionInterrupted || execution.RetiredReason == "" {
		t.Fatal("writer recovery changed the business budget or revived its original execution", attempt, execution, err)
	}
	if after, err := os.ReadFile(op.Material.Path); err != nil || !bytes.Equal(after, material) {
		t.Fatal("writer recovery changed the original task material", err)
	}
	if _, err := os.Stat(filepath.Join(op.Directory, "source.json")); !os.IsNotExist(err) {
		t.Fatal("writer recovery invented a successful semantic result", err)
	}
	retainState("writer-replaced")
	t.Logf("original %s interrupted, unique successor %s retained attempt %s with zero business failures", op.Ref.ExecutionID, next.Ref.ExecutionID, op.Ref.AttemptID)
}
