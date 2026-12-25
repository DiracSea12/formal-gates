package workflow

import (
	"encoding/json"
	"reflect"
	"testing"

	"formal-gates/internal/engine/qa"
)

func TestStoppedWorkIsNotJudgedForAnObsoleteDuty(t *testing.T) {
	e, state, task := guardPipelineFixture(t)
	attempt, _ := state.CurrentAttempt(task)
	attempt.BusinessFailures = attempt.MaxAttempts
	attempt.Work.RequirementRevision = state.Validation.RequirementRevision
	state.setAttemptFixture(task, attempt, true)
	if pendingStop(t, e, state) == nil {
		t.Fatal("the exhausted QA execution does not await a judgment")
	}

	// A confirmed requirement and its QA inventory supersede the prior
	// generation.
	state.RequirementRevisions = append(state.RequirementRevisions, ConfirmedRevision{Revision: "rev-2", Source: RequirementSourceUserInitiated, StateRevision: 8})
	state.Validation.RequirementRevision = "rev-2"
	state.Validation.Generation = 8
	if stop := pendingStop(t, e, state); stop != nil {
		t.Fatal("an expired duty still asks for a judgment", stop)
	}
	if current, _ := state.CurrentAttempt(task); current.BusinessFailures != attempt.BusinessFailures {
		t.Fatal("the new requirement changed the earlier business failures")
	}
}

func TestStoppedQAExecutionIsNotJudgedOnceItsCasesChanged(t *testing.T) {
	e, state, task := guardPipelineFixture(t)
	compiled := e.cfg.Definition
	set := state.Validation.Sets[qa.ReviewBlackbox]
	wave := state.currentValidationWave()
	set.Manifest.Binding.ReviewKind = qa.ReviewBlackbox
	set.Manifest.Cases = []qa.AcceptanceCase{{CaseID: "case", Oracle: "exit 0"}}
	set.Version = set.Manifest.Version()
	wave.Coverage.Manifests = []qa.AcceptanceManifest{set.Manifest}
	wave.Versions[qa.ReviewBlackbox] = set.Version
	failed := wave.Targets[task.String()]
	failed.Status = OutcomeRuntimeError
	attempt, _ := state.CurrentAttempt(task)
	attempt.BusinessFailures = attempt.MaxAttempts
	attempt.Work.RequirementRevision = wave.RequirementRevision
	attempt.Work.CaseVersion = wave.Versions[qa.ReviewBlackbox]
	state.setAttemptFixture(task, attempt, true)
	state.DispatchBindings[attempt.ActionID] = *attempt.Work
	if pendingStop(t, e, state) == nil {
		t.Fatal("the exhausted, approved QA obligation does not await a judgment")
	}

	// Keep the issued work and its failure evidence when a confirmed revision
	// changes what the same mode must approve before execution.
	state.RequirementRevisions = append(state.RequirementRevisions, ConfirmedRevision{
		Revision: "rev-2", Source: RequirementSourceUserInitiated, StateRevision: 8,
		WorkDecisions: []RequirementWorkDecision{{Work: RequirementWork{Task: task}, Disposition: RequirementWorkCarry}},
	})
	state.Validation.RequirementRevision, state.Validation.Generation = "rev-2", 8
	set.Manifest.Binding.RequirementRevision = "rev-2"
	set.Version = set.Manifest.Version()
	if pendingStop(t, e, state) == nil {
		t.Fatal("a requirement rebinding alone lost the same approved case contents")
	}
	set.reopen(nil)
	set.Manifest.Cases = []qa.AcceptanceCase{{CaseID: "case", Oracle: "exit 7"}}
	set.Version = set.Manifest.Version()
	body, err := json.Marshal(state)
	if err != nil {
		t.Fatal(err)
	}
	for _, status := range []string{validationDraft, validationReview, validationFrozen} {
		t.Run(status, func(t *testing.T) {
			var reopened State
			if err := json.Unmarshal(body, &reopened); err != nil {
				t.Fatal(err)
			}
			reopened.Validation.Sets[qa.ReviewBlackbox].Status = status
			if stop := pendingStop(t, e, &reopened); stop != nil {
				t.Error("the exhausted execution of the previous case set still asks for a judgment", stop)
			}
			if current, _ := reopened.CurrentAttempt(task); current.BusinessFailures != attempt.BusinessFailures {
				t.Error("the renewed cases changed the earlier business failures")
			}
			if !reflect.DeepEqual(reopened.currentValidationWave(), wave) {
				t.Error("the renewed cases changed earlier validation evidence")
			}
		})
	}

	// An already issued writer's eventual outcome retains the original execution
	// and receipt instead of satisfying the newly approved case set.
	var reopened State
	if err := json.Unmarshal(body, &reopened); err != nil {
		t.Fatal(err)
	}
	reopened.setTaskStatus(task, TaskIssued)
	reopened.setAttemptFixture(task, attempt, false)
	native := nativeHandleFixture(testProvider, "original-qa")
	reopened.setExecutionFixture(attempt.ActionID, ExecutionObservation{Kind: ExecutionRunning, Reference: native})
	execution := executionForAction(t, &reopened, attempt.ActionID)
	runningAttempt, _ := reopened.CurrentAttempt(task)
	execution.TurnRetry = &ExecutionTurnRetry{Failure: ExecutionObservation{Ref: execution.Observed.Ref, Kind: ExecutionTurnFailed, TurnID: "original-turn"}}
	reopened.updateExecution(runningAttempt, execution)
	if _, stop := reopened.stoppedAttempt(task, compiled); stop != nil {
		t.Fatal("the previous case set still asks to resume a failed live turn")
	}
	if _, ok := reopened.issuedValidationInput(attempt.ActionID, reopened.PendingActions()[attempt.ActionID], compiled); ok {
		t.Fatal("a superseded writer still receives current QA input")
	}
	reopened.setExecutionFixture(attempt.ActionID, ExecutionObservation{Kind: ExecutionEnded, Cause: ExecutionCompleted, Reference: native})
	execution = executionForAction(t, &reopened, attempt.ActionID)
	record := WorkerResult{WorkerResultPayload: WorkerResultPayload{ActionID: attempt.ActionID, Execution: execution.Observed.Ref, Outcome: OutcomePass}, Digest: "original-result"}
	if _, err := e.completeResult(&reopened, record, 9, Observation{}); err != nil {
		t.Fatal(err)
	}
	if _, accepted := reopened.Results[attempt.ActionID]; accepted || !reflect.DeepEqual(reopened.ObsoleteResults[attempt.ActionID], WorkerResultHistory{record}) {
		t.Fatalf("superseded result admission=%t, original evidence=%+v", accepted, reopened.ObsoleteResults[attempt.ActionID])
	}
	_, retired, err := reopened.Execution(record.Execution)
	if err != nil || !reflect.DeepEqual(retired.Observed, execution.Observed) {
		t.Fatalf("the original native termination was not preserved: %v", err)
	}
}
