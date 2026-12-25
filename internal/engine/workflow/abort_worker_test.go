package workflow

import (
	"reflect"
	"testing"

	"formal-gates/internal/engine/definition"
	"formal-gates/internal/engine/persistence"
)

func TestAbortReportsPendingNativeCheckStep(t *testing.T) {
	state := State{
		PlanningState: PlanningState{Phase: PhaseIntakeRegistered},
		Decisions: map[string]RecordedDecision{
			"abort": {Control: ControlAbort, Choice: "abort", Revision: 3},
		},
		PendingHostActions: map[string]HostActionIntent{
			"a": {ActionID: "a", Step: "check.execute", Adapter: &AdapterHostAction{Operation: "op.check"}, Correlation: "check:a", Revision: 1},
			"b": {ActionID: "b", Step: "check.execute", Adapter: &AdapterHostAction{Operation: "op.check"}, Correlation: "check:b", Revision: 2},
		},
	}
	var plan Plan
	state.abortPlan(&plan, nil)
	if plan.Next.Kind != KindHostAction || plan.Next.HostAction == nil || !reflect.DeepEqual(plan.Next.HostAction.Steps, []definition.StepID{"check.execute"}) {
		t.Fatalf("abort did not report the original check step once: %+v", plan.Next)
	}
}

// Abort consumes exact sampled native facts and retains its stop responsibility
// across Store reopen until that writer actually ends.
func TestAbortUsesOriginalWorkerExecutionObservation(t *testing.T) {
	for _, test := range []struct {
		name  string
		kind  ExecutionObservationKind
		cause ExecutionEndCause
	}{
		{"unclaimed", "unclaimed", ""},
		{"unknown-interrupted", ExecutionUnobservable, ExecutionInterrupted},
		{"unknown-cancelled", ExecutionUnobservable, ExecutionCancelled},
		{"registered-interrupted", ExecutionStarted, ExecutionInterrupted},
		{"registered-cancelled", ExecutionStarted, ExecutionCancelled},
	} {
		t.Run(test.name, func(t *testing.T) {
			kind := test.kind
			e, directory, action, material := executionEngine(t)
			var operation ExecutionOperation
			if kind != "unclaimed" {
				operation = claimExecution(t, e, action, directory, material)
				fact := executionFact(operation.Ref, kind, "")
				fact.RequestDigest = operation.RequestDigest
				if kind == ExecutionUnobservable {
					fact.Reference = NativeHandle{}
				}
				event, err := NewExecutionObservationEvent(fact)
				if err != nil {
					t.Fatal(err)
				}
				if _, err := e.Submit(event, fixtureObservation{}); err != nil {
					t.Fatal(err)
				}
			}
			request := requestEvent("abort", ControlAbort, AskOption{ID: "abort", Label: "Abort original work"})
			confirmation := fixtureObservation{Confirmation: "native", UserConfirmed: true}
			if _, err := e.Submit(request, confirmation); err != nil {
				t.Fatal(err)
			}
			token, err := e.Freshness(RequestID(request.ID))
			if err != nil {
				t.Fatal(err)
			}
			decision, err := NewDecideEvent("abort-decision", RequestID(request.ID), token, "abort")
			if err != nil {
				t.Fatal(err)
			}
			accepted, err := e.Submit(decision, confirmation)
			if err != nil {
				t.Fatal(err)
			}
			snapshot, err := e.Load()
			if err != nil {
				t.Fatal(err)
			}
			state := snapshot.State
			if kind == "unclaimed" {
				if state.Phase != PhaseTerminal || len(state.PendingActions()) != 0 || len(state.PendingHostActions) != 0 {
					t.Fatal("unclaimed work retained native obligations", state)
				}
			} else {
				if state.Phase == PhaseTerminal || len(state.PendingHostActions) != 1 {
					t.Fatal("abort did not retain exact writer stop responsibility", state.PendingHostActions)
				}
				for _, intent := range state.PendingHostActions {
					if intent.Terminate == nil || intent.Terminate.Execution != operation.Ref || intent.Terminate.Reason == "" {
						t.Fatal("stop changed original execution or lost reason", intent)
					}
				}
				if _, err := state.WorkerExecutionIdentity(operation.Ref, e.cfg.Definition); err == nil {
					t.Fatal("aborted writer retained editing qualification")
				}
			}
			store, err := persistence.NewStore(directory, persistence.Config{PackageDigest: "sha256:execution-package"})
			if err != nil {
				t.Fatal(err)
			}
			reopened, err := newFixtureEngine(store, e.cfg)
			if err != nil {
				t.Fatal(err)
			}
			if replay, err := reopened.Submit(decision, confirmation); err != nil || !reflect.DeepEqual(replay, accepted) {
				t.Fatal("reopen changed original abort decision", replay, err)
			}
			if _, _, err := reopened.Drive(fixtureObservation{}); err != nil {
				t.Fatal(err)
			}
			recovered, err := reopened.Load()
			if err != nil {
				t.Fatal(err)
			}
			if !reflect.DeepEqual(recovered.State.PendingHostActions, state.PendingHostActions) || !reflect.DeepEqual(recovered.State.Decisions, state.Decisions) {
				t.Fatal("reopen repeated stop or changed authority")
			}
			if kind != "unclaimed" {
				ended := submitExecution(t, reopened, operation, ExecutionEnded, test.cause)
				final, err := reopened.Load()
				if err != nil || final.State.Phase != PhaseTerminal || len(final.State.PendingHostActions) != 0 {
					t.Fatal("real native stop did not settle abort", final, err)
				}
				if _, _, err := reopened.ReserveExecution(action, operation.Parent, fixtureObservation{}); err == nil {
					t.Fatal("authorized abort allowed replacement of its stopped writer")
				}
				if _, err := reopened.Submit(ended, fixtureObservation{}); err != nil {
					t.Fatal(err)
				}
				if _, _, err := reopened.Drive(fixtureObservation{}); err != nil {
					t.Fatal(err)
				}
				attempt, execution, err := reopened.LoadMustSucceed(t).State.Execution(operation.Ref)
				if err != nil || len(attempt.Executions) != 1 || attempt.BusinessFailures != 0 || execution.Termination() == nil || execution.Termination().Cause != test.cause {
					t.Fatal("abort changed the native cause, retried work, or spent business allowance", attempt, execution, err)
				}
			}
		})
	}
}
