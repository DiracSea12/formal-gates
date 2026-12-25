package workflow

import (
	"fmt"
	"testing"

	"formal-gates/internal/engine/definition"
)

func TestNativeStartFailurePreservesOriginalErrorAndBusinessBudget(t *testing.T) {
	e, directory, action, material := executionEngine(t)
	operation := claimExecution(t, e, action, directory, material)
	fact := executionFact(operation.Ref, ExecutionStartFailed, "")
	fact.RequestDigest = operation.RequestDigest
	fact.Reference = NativeHandle{}
	fact.Reason = "NATIVE_START: session/new timed out before native creation\nhost.stderr: remote config request timed out"
	event, err := NewExecutionObservationEvent(fact)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := e.Submit(event, fixtureObservation{}); err != nil {
		t.Fatal(err)
	}
	snapshot, err := e.Load()
	if err != nil {
		t.Fatal(err)
	}
	attempt, execution, err := snapshot.State.Execution(operation.Ref)
	if err != nil || execution.Observed == nil || execution.Observed.Reason != fact.Reason || attempt.BusinessFailures != 0 || attempt.BudgetExhausted() {
		t.Fatal("native creation failure lost its original evidence or consumed business budget", attempt, execution, err)
	}
	if next, _, err := e.ReserveExecution(action, operation.Parent, fixtureObservation{}); err != nil || next != operation.Ref {
		t.Fatal("a known failed start silently authorized another native create", next, err)
	}
}

func TestModelOutputFailureConsumesOneBusinessAttempt(t *testing.T) {
	e, directory, action, material := executionEngine(t)
	for failures := 1; failures <= definition.BusinessAttemptLimit; failures++ {
		operation := claimExecution(t, e, action, directory, material)
		submitExecution(t, e, operation, ExecutionStarted, "")
		result, err := NewWorkerResultEvent(EventID(fmt.Sprintf("model-error-%d", failures)), action, operation.Provider, OutcomeRuntimeError, fmt.Sprintf("sha256:model-error-%d", failures), definition.FailureAgentRecoverable)
		if err != nil {
			t.Fatal(err)
		}
		result.Result.InterruptionReason = "ModelOutput: tool input is invalid JSON"
		observed := completedResultObservation(t, e, &result)
		if _, err := e.Submit(result, observed); err != nil {
			t.Fatal(err)
		}
		accepted, err := e.Load()
		if err != nil {
			t.Fatal(err)
		}
		if _, err := e.Submit(result, observed); err != nil {
			t.Fatal(err)
		}
		replayed, err := e.Load()
		if err != nil || replayed.Revision != accepted.Revision {
			t.Fatal("replayed failure changed the committed state", err)
		}
		ended := replayed.State.Attempts[operation.Ref.AttemptID]
		if !ended.Ended || ended.BusinessFailures != failures {
			t.Fatal("one completed invalid model result did not consume exactly one business attempt", ended)
		}
		current, _ := replayed.State.CurrentAttempt(operation.Ref.Task)
		if failures == definition.BusinessAttemptLimit {
			disputes := replayed.State.stoppedDisputes(e.cfg.Definition)
			if !current.BudgetExhausted() || len(disputes) != 1 || disputes[0].ActionID != action || len(replayed.State.PendingAsks) != 0 || len(replayed.State.PendingActions()) != 0 {
				t.Fatal("the exhausted business budget does not await its judgment", current, disputes, replayed.State.PendingAsks)
			}
			continue
		}
		if current.Ended || current.ID == ended.ID || current.Generation != ended.Generation || current.BusinessFailures != failures || current.PreviousAction != action {
			t.Fatal("business retry lost its task identity or failed result", current)
		}
		action = current.ActionID
		material.ActionID, material.AttemptID = action, current.ID
	}
}

func TestNativeLossAfterWorkerInterruptionKeepsBusinessAttempt(t *testing.T) {
	e, directory, action, material := executionEngine(t)
	operation := claimExecution(t, e, action, directory, material)
	submitExecution(t, e, operation, ExecutionStarted, "")
	result, err := NewWorkerResultEvent("worker-interruption", action, operation.Provider, OutcomeRuntimeError, "original-worker-output", definition.FailureAgentRecoverable)
	if err != nil {
		t.Fatal(err)
	}
	result.Result.Execution = operation.Ref
	result.Result.InterruptionReason = "Worker reports that its assigned source is unavailable"
	if accepted, err := e.Submit(result, fixtureObservation{}); err != nil || accepted.Status != "STAGED" {
		t.Fatal("unconfirmed worker termination was not staged", accepted, err)
	}
	fact := executionFact(operation.Ref, ExecutionEnded, ExecutionInterrupted)
	fact.RequestDigest = operation.RequestDigest
	fact.Reason = "Host confirmed the original session was lost"
	ended, err := NewExecutionObservationEvent(fact)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := e.Submit(ended, fixtureObservation{}); err != nil {
		t.Fatal(err)
	}
	state := e.LoadMustSucceed(t).State
	attempt, stopped, err := state.Execution(operation.Ref)
	if err != nil || attempt.Ended || attempt.BusinessFailures != 0 || stopped.Termination().Reason != fact.Reason || len(state.PendingAsks) != 0 {
		t.Fatal("the verified external cause did not take precedence", err)
	}
	original, found := state.WorkerSubmission(operation.Ref, result.Result.PayloadDigest, result.Result.SourceResult)
	if !found || original.InterruptionReason != result.Result.InterruptionReason {
		t.Fatal("original semantic interruption was lost during external recovery")
	}
	if replacement, _, err := e.ReserveExecution(action, operation.Parent, fixtureObservation{}); err != nil || replacement == operation.Ref || replacement.AttemptID != operation.Ref.AttemptID {
		t.Fatal("native loss did not replace only the physical execution", replacement, err)
	}
}

func TestUnlimitedAttemptPolicySurvivesInvalidResult(t *testing.T) {
	e, state, ref := executionState(t)
	attempt := state.Attempts[ref.AttemptID]
	attempt.MaxAttempts, attempt.BusinessFailures = 0, 5
	state.Attempts[attempt.ID] = attempt
	acceptExecutionFact(t, e, state, executionFact(ref, ExecutionEnded, ExecutionCompleted))
	if _, err := state.endInvalidAttempt(attempt.ActionID, "REJECTED", &RejectedError{Code: CodeUnknownAction, Detail: "invalid model evidence"}, WorkerResult{WorkerResultPayload: WorkerResultPayload{Execution: ref}}, 2); err != nil {
		t.Fatal(err)
	}
	ended := state.Attempts[attempt.ID]
	if ended.BusinessFailures != 6 || ended.BudgetExhausted() {
		t.Fatalf("unlimited policy exhausted after invalid output: %+v", ended)
	}
}
