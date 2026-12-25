package contracttests

import (
	"encoding/json"
	"testing"

	"formal-gates/internal/engine/testkit"
	"formal-gates/internal/engine/workflow"
)

func reserveFixtureExecution(t *testing.T, fixture *testkit.ProtocolFixture, action string) workflow.ExecutionOperation {
	t.Helper()
	input, err := fixture.VCS.Observe()
	if err != nil {
		t.Fatal(err)
	}
	operation, err := testkit.ReserveExecution(fixture.Engine, action, input)
	if err != nil {
		t.Fatal(err)
	}
	return operation
}

func fixtureExecutionReference(t *testing.T, state *workflow.State, action string) workflow.ExecutionRef {
	t.Helper()
	attempt, ok := state.AttemptForAction(action)
	if !ok {
		t.Fatal("execution fixture requires the original issued action")
	}
	execution, ok := attempt.CurrentExecution()
	if !ok {
		t.Fatal("execution fixture requires a claimed native request")
	}
	return workflow.ExecutionRef{RunID: state.RunID, Task: attempt.Task, Generation: attempt.Generation, AttemptID: attempt.ID, ExecutionID: execution.ID}
}

func nativeFixtureEvent(t *testing.T, operation workflow.ExecutionOperation, id workflow.EventID, kind workflow.ExecutionObservationKind, identity string, cause workflow.ExecutionEndCause) workflow.Event {
	t.Helper()
	fact := workflow.ExecutionObservation{Ref: operation.Ref, RequestDigest: operation.RequestDigest, EventID: string(id), Source: "fixture-native:" + operation.Ref.ExecutionID, Kind: kind, Cause: cause}
	if identity != "" {
		payload, err := json.Marshal(map[string]string{"session": identity})
		if err != nil {
			t.Fatal(err)
		}
		fact.Reference = workflow.NativeHandle{Provider: operation.Provider, Payload: payload}
	}
	if kind == workflow.ExecutionStartUncertain || kind == workflow.ExecutionUnobservable {
		fact.Reason = "original native observation unavailable"
	}
	event, err := workflow.NewExecutionObservationEvent(fact)
	if err != nil {
		t.Fatal(err)
	}
	return event
}
