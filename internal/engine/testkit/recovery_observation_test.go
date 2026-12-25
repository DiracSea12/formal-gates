package testkit

import (
	"formal-gates/internal/engine/workflow"
	"testing"
)

func TestInterruptedExecutionRetainsAttemptAcrossWorkspaceChanges(t *testing.T) {
	fixture, action := fixtureWithAction(t)
	if _, err := fixture.Host.SpawnEvent("source-spawn", action, "source-agent", "spawned"); err != nil {
		t.Fatal(err)
	}
	before, err := fixture.VCS.Observe()
	if err != nil {
		t.Fatal(err)
	}
	original, err := ReserveExecution(fixture.Engine, action, before)
	if err != nil {
		t.Fatal(err)
	}
	if err := fixture.VCS.Write("input.txt", []byte("changed workspace source\n")); err != nil {
		t.Fatal(err)
	}
	if _, err := fixture.Host.Finish("source-end", action, workflow.ExecutionInterrupted); err != nil {
		t.Fatal(err)
	}
	after, err := fixture.VCS.Observe()
	if err != nil {
		t.Fatal(err)
	}
	next, err := ReserveExecution(fixture.Engine, action, after)
	if err != nil {
		t.Fatal(err)
	}
	if next.Ref.AttemptID != original.Ref.AttemptID || next.Ref.ExecutionID == original.Ref.ExecutionID || next.Material != original.Material {
		t.Fatalf("interruption changed immutable business obligation: original=%+v next=%+v", original, next)
	}
	snapshot, err := fixture.Engine.Load()
	if err != nil {
		t.Fatal(err)
	}
	attempt, execution, err := snapshot.State.Execution(original.Ref)
	if err != nil || attempt.BusinessFailures != 0 || execution.Termination() == nil || execution.Termination().Cause != workflow.ExecutionInterrupted {
		t.Fatalf("original termination lost: %+v %+v %v", attempt, execution, err)
	}
}
