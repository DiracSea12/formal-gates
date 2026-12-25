package workflow

import (
	"fmt"
	"reflect"
	"slices"
	"testing"
)

func TestExactRegistrationAndResultConvergeAcrossArrivalOrders(t *testing.T) {
	t.Parallel()
	for _, registrationFirst := range []bool{false, true} {
		for _, resultFirst := range []bool{false, true} {
			t.Run(fmt.Sprintf("registration-first=%t/result-before-termination=%t", registrationFirst, resultFirst), func(t *testing.T) {
				engine, dir, action := refillEngine(t)
				pending := engine.LoadMustSucceed(t).State.PendingActions()[action]
				registration := executionStartedEvent(t, engine, "original-registration", action, "actual-worker")
				unknown := *registration.Execution
				unknown.Kind, unknown.Reference, unknown.EventID, unknown.Reason = ExecutionStartUncertain, NativeHandle{}, "original-unknown", "original start reply missing"
				unknownEvent, err := NewExecutionObservationEvent(unknown)
				if err != nil {
					t.Fatal(err)
				}
				if _, err := engine.Submit(unknownEvent, fixtureObservation{}); err != nil {
					t.Fatal(err)
				}
				result := workerResult(t, engine, "native-result", action, "sha256:actual-output")
				result.Result.Execution = registration.Execution.Ref
				if resultFirst {
					if accepted, err := engine.Submit(result, fixtureObservation{}); err != nil || accepted.Status != "STAGED" {
						t.Fatal("early semantic result was not staged", accepted, err)
					}
				}
				if registrationFirst {
					if _, err := engine.Submit(registration, fixtureObservation{}); err != nil {
						t.Fatal(err)
					}
				}
				engine, err = newFixtureEngine(mustStore(t, dir), engine.cfg)
				if err != nil {
					t.Fatal(err)
				}
				ended := *registration.Execution
				ended.Kind, ended.Cause, ended.EventID = ExecutionEnded, ExecutionCompleted, "native-ended"
				if !registrationFirst {
					ended.Reference = NativeHandle{}
				}
				if resultFirst {
					event, err := NewExecutionObservationEvent(ended)
					if err != nil {
						t.Fatal(err)
					}
					if _, err := engine.Submit(event, fixtureObservation{}); err != nil {
						t.Fatal(err)
					}
				}
				if !resultFirst {
					if _, err := engine.Submit(result, fixtureObservation{Executions: []ExecutionObservation{ended}}); err != nil {
						t.Fatal(err)
					}
				}
				if !registrationFirst {
					if _, err := engine.Submit(registration, fixtureObservation{}); err != nil {
						t.Fatal(err)
					}
				}
				settled := engine.LoadMustSucceed(t)
				attempt, execution, err := settled.State.Execution(registration.Execution.Ref)
				if err != nil || len(attempt.Executions) != 1 || execution.Reference.Provider != testProvider || execution.Termination() == nil {
					t.Fatal("exact original execution lost its registration or termination", attempt, execution, err)
				}
				if got := settled.State.Results[action]; got.Outcome != OutcomePass || got.PayloadDigest != "sha256:actual-output" || got.Execution != registration.Execution.Ref {
					t.Fatal("semantic result lost its exact writer", got)
				}
				if len(settled.State.StagedResults) != 0 || attempt.AwaitingResult || !attempt.Ended || !containsStep(settled.State.Completed, string(pending.Task.Step)) {
					t.Fatal("execution remains unsettled", attempt.ID, attempt.Ended, attempt.AwaitingResult)
				}
				beforeReplay := stateBytesOf(t, dir)
				if _, err := engine.Submit(registration, fixtureObservation{}); err != nil {
					t.Fatal(err)
				}
				if string(stateBytesOf(t, dir)) != string(beforeReplay) {
					t.Fatal("duplicate registration changed durable state")
				}
			})
		}
	}
}

func TestUnknownExecutionProjectionPreservesState(t *testing.T) {
	t.Parallel()
	cd, reg := reviewStepsFixture(t, "product.review")
	engine, _ := reviewEngine(t, cd, reg)
	action := issueReady(t, engine)[0]
	submitUncertainExecution(t, engine, "unknown-receipt", action, "transport-key")
	before := engine.LoadMustSucceed(t)
	plan, revision, err := engine.Plan(fixtureObservation{})
	if err != nil || plan.Next.Kind != KindOperator || revision != before.Revision {
		t.Fatalf("unresolved boundary = %+v at %d: %v", plan, revision, err)
	}
	execution := executionForAction(t, before.State, action)
	facts := plan.Next.Operator.Facts
	if len(facts) != 1 || facts[0].Source != SourceReceipt || facts[0].Key != execution.ID ||
		execution.Reference.Provider != "" || execution.Observed.Kind != ExecutionStartUncertain {
		t.Fatal("unexpected unresolved execution", facts, execution)
	}
	if after := engine.LoadMustSucceed(t); !reflect.DeepEqual(before, after) {
		t.Fatal("read-only operator projection mutated state")
	}
}

func TestUnknownReceiptOperatorProjectionPreservesOriginalFacts(t *testing.T) {
	t.Parallel()
	engine, _, action := refillEngine(t)
	submitUncertainExecution(t, engine, "unknown-original-facts", action, "transport-key")
	state := engine.LoadMustSucceed(t).State
	state.OperatorFacts = make([]Fact, 1, 4)
	state.OperatorFacts[0] = Fact{Source: SourceReceipt, Key: "original", Value: "original evidence"}
	original := slices.Clone(state.OperatorFacts[:cap(state.OperatorFacts)])
	view := state.decisionView(engine.cfg.Definition)
	if len(view.OperatorFacts) != 2 || !reflect.DeepEqual(original, state.OperatorFacts[:cap(state.OperatorFacts)]) {
		t.Fatal("operator projection mutated source facts or lost the original evidence")
	}
}
