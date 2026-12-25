package workflow

import (
	"reflect"
	"strings"
	"testing"

	"formal-gates/internal/engine/definition"
	"formal-gates/internal/engine/qa"
)

// pendingStop is the one stopped work awaiting its judgment, asked of nobody
// but the main agent.
func pendingStop(t *testing.T, e *fixtureEngine, state *State) *StoppedWork {
	t.Helper()
	for _, ask := range state.PendingAsks {
		if !ask.Resolved {
			t.Fatal("stopped work raised a question to the user", ask.RequestID)
		}
	}
	input := state.PendingAdjudication(e.cfg.Definition)
	if input == nil {
		return nil
	}
	if len(input.Work) != 1 || input.Work[0].Stopped == nil {
		t.Fatal("expected only the original stopped work", input.Work)
	}
	return input.Work[0].Stopped
}

func TestExhaustedTurnIsJudgedAcrossExecutionLoss(t *testing.T) {
	e, directory, action, material := executionEngine(t)
	for failures := 1; failures <= definition.BusinessAttemptLimit+1; failures++ {
		op := claimExecutionUnder(t, e, action, "", directory, material)
		submitExecution(t, e, op, ExecutionStarted, "")
		failure := executionFact(op.Ref, ExecutionTurnFailed, "")
		failure.RequestDigest, failure.TurnID = op.RequestDigest, "unfinished-turn"
		failure.FailureClass, failure.Reason = definition.FailureAgentRecoverable, "no valid submission"
		event, err := NewExecutionObservationEvent(failure)
		if err != nil {
			t.Fatal(err)
		}
		// Test both admission paths: an incomplete staged result and loss
		// without any submission after the work was sent back.
		if failures == definition.BusinessAttemptLimit {
			result, err := NewWorkerResultEvent("incomplete-review", action, op.Provider, OutcomePass, "missing-review", "")
			if err != nil {
				t.Fatal(err)
			}
			result.Result.Execution, result.Result.TurnID = op.Ref, failure.TurnID
			if accepted, err := e.Submit(result, fixtureObservation{}); err != nil || accepted.Status != "STAGED" {
				t.Fatal("expected the original incomplete submission to await termination", accepted, err)
			}
		}
		if _, err := e.Submit(event, fixtureObservation{}); err != nil {
			t.Fatal(err)
		}
		before := e.LoadMustSucceed(t)
		stopped := pendingStop(t, e, before.State)
		exhausted := failures >= definition.BusinessAttemptLimit
		if (stopped != nil) != exhausted {
			t.Fatal("unexpected judgment boundary at failure", failures)
		}
		stop := submitExecution(t, e, op, ExecutionEnded, ExecutionInterrupted)
		e, err = e.reopen(e.store)
		if err != nil {
			t.Fatal(err)
		}
		after := e.LoadMustSucceed(t)
		for _, replay := range []Event{event, stop} {
			if _, err := e.Submit(replay, fixtureObservation{}); err != nil {
				t.Fatal(err)
			}
		}
		current := e.LoadMustSucceed(t)
		attempt, execution, err := current.State.Execution(op.Ref)
		if err != nil || current.Revision != after.Revision || attempt.Ended || attempt.BusinessFailures != failures ||
			attempt.ID != material.AttemptID || len(attempt.Executions) != failures ||
			!reflect.DeepEqual(execution.Termination(), stop.Execution) || execution.TurnRetry == nil ||
			!reflect.DeepEqual(execution.TurnRetry.Failure, *event.Execution) || current.State.turnDeliveryClaimed(execution.TurnRetry) {
			t.Fatal("replay changed the attempt, original turn, termination or retry count", err)
		}
		if !exhausted {
			continue
		}
		stored := pendingStop(t, e, current.State)
		if stored == nil || !reflect.DeepEqual(stored, stopped) || stored.Reason != failure.Reason || len(current.State.WorkRulings) != failures-definition.BusinessAttemptLimit {
			t.Error("physical interruption settled or replaced the stop awaiting its judgment")
		}
		if failures == definition.BusinessAttemptLimit {
			archived := current.State.ObsoleteResults[action]
			if len(current.State.StagedResults) != 0 || len(archived) != 1 || archived[0].Execution != op.Ref || archived[0].TurnID != failure.TurnID {
				t.Fatal("the stopped writer lost its incomplete submission")
			}
		}
		if _, issued := current.State.WorkerInput(action, e.cfg.Definition); issued {
			t.Error("a stopped writer with exhausted business budget received replacement work")
		}
		if ref, _, err := e.ReserveExecution(action, op.Parent, fixtureObservation{}); err == nil || e.LoadMustSucceed(t).Revision != current.Revision {
			t.Fatal("reserved another execution before the judgment", ref)
		}
		decided := judgeStoppedTurn(t, e, current)
		resumed := decided.State.Attempts[attempt.ID]
		if resumed.MaxAttempts != failures+1 || resumed.BusinessFailures != failures || len(resumed.Executions) != failures {
			t.Fatal("the judgment changed the original obligation or did not grant one attempt")
		}
		if input, issued := decided.State.WorkerInput(action, e.cfg.Definition); !issued || len(input.SentBack) != failures-definition.BusinessAttemptLimit+1 {
			t.Fatal("worker replacement did not receive the judgment", issued, input.SentBack)
		}
	}
}

// judgeStoppedTurn sends the stopped work back.
func judgeStoppedTurn(t *testing.T, e *fixtureEngine, current Snapshot) Snapshot {
	t.Helper()
	input := current.State.PendingAdjudication(e.cfg.Definition)
	if _, err := current.State.acceptWorkRulings(input.Work, []FindingJudgment{{Decision: FindingNew, Reason: "submit the finished review"}}, current.Revision+1); err != nil {
		t.Fatal(err)
	}
	if _, err := e.seedState(current.State, current.Revision, fixtureObservation{}); err != nil {
		t.Fatal(err)
	}
	return e.LoadMustSucceed(t)
}

func TestStoppedQATurnKeepsItsJudgmentAcrossTransportLoss(t *testing.T) {
	e, state, task := guardPipelineFixture(t)
	wave := state.currentValidationWave()
	target := wave.target(task.String())
	attempt, _ := state.CurrentAttempt(task)
	attempt.Work.RequirementRevision = wave.RequirementRevision
	attempt.Work.CaseVersion = wave.Versions[target.Mode]
	attempt.BusinessFailures = attempt.MaxAttempts - 1
	attempt.Choice = &ExecutionChoice{Provider: testProvider}
	state.DispatchBindings[attempt.ActionID] = *attempt.Work
	state.storeAttempt(attempt, false)
	state.setExecutionFixture(attempt.ActionID, ExecutionObservation{Kind: ExecutionRunning, Reference: nativeHandleFixture(testProvider, "qa-writer")})
	original := executionForAction(t, state, attempt.ActionID)
	failure := *original.Observed
	failure.Kind, failure.TurnID = ExecutionTurnFailed, "unsubmitted"
	failure.FailureClass, failure.Reason = definition.FailureAgentRecoverable, "missing invocation"
	acceptExecutionFact(t, e, state, failure)
	issued := pendingStop(t, e, state)
	if issued == nil || issued.Reason != "missing invocation" {
		t.Fatal("the original QA execution does not await a judgment", issued)
	}
	stop := *original.Observed
	stop.Kind, stop.Cause, stop.EventID = ExecutionEnded, ExecutionFailed, "connection-lost"
	stop.FailureClass, stop.Reason = definition.FailureTransientEngine, "native transport closed"
	acceptExecutionFact(t, e, state, stop)
	if err := e.advanceExecutions(state, 4, Observation{}); err != nil {
		t.Fatal(err)
	}
	if current := pendingStop(t, e, state); !reflect.DeepEqual(current, issued) {
		t.Fatal("a transport failure displaced the stop awaiting its judgment", current)
	}
	request := ValidationRequest{Kind: validationRequestDispose, Target: task.String()}
	offer, _ := state.validationOffer(request)
	if err := e.waiveValidation(state, PendingAsk{Validation: &offer}, &ValidationDecision{Obligations: []string{task.String()}, Reason: "skip this unavailable QA target"}, wave); err != nil {
		t.Fatal("the user cannot skip work that awaits a judgment", err)
	}
	if target.Status != validationDisposed || pendingStop(t, e, state) != nil ||
		state.ObsoleteActions[attempt.ActionID].AttemptID != attempt.ID || state.Attempts[attempt.ID].BusinessFailures != attempt.MaxAttempts {
		t.Fatal("the skip did not retire the exact exhausted obligation", target.Status)
	}
}

func TestQAExecutionContinuationRequiresTheImmediatelyAcceptedCheckpoint(t *testing.T) {
	testQAWriterContinuation(t, definition.HandlerQAExecution)
}

func TestDesignContinuationUsesTheCompletedWritersManifest(t *testing.T) {
	testQAWriterContinuation(t, definition.HandlerQADesign)
}

func testQAWriterContinuation(t *testing.T, role definition.HandlerID) {
	scenarios := []string{"accepted", "stale-checkpoint", "different-writer", "unrelated-work", "interrupted", "transport-failure", "different-provider", "cancelled", "managed-child"}
	if role == definition.HandlerQAExecution {
		scenarios = append(scenarios, "design")
	} else {
		scenarios = append(scenarios, "independent-review")
	}
	for _, scenario := range scenarios {
		t.Run(scenario, func(t *testing.T) {
			e, state, original := executionState(t)
			handler := role
			switch scenario {
			case "design":
				handler = definition.HandlerQADesign
			case "independent-review":
				handler = definition.HandlerQAReview
			}
			cd := &definition.CompiledDefinition{Steps: []definition.CompiledStep{{Header: definition.CompiledHeader{ID: original.Task.Step}, Payload: definition.CompiledAgentStep{Handler: handler}}}}
			attempt := state.Attempts[original.AttemptID]
			binding := WorkBinding{Task: original.Task, RequirementRevision: "confirmed", WaveID: "frozen-wave"}
			validation := &ValidationResult{Status: OutcomePass, Checkpoint: true}
			if role == definition.HandlerQADesign {
				binding.WaveID = ""
				validation.Manifest = &qa.AcceptanceManifest{
					Binding: qa.ManifestBinding{SourceBinding: qa.SourceBinding{RequirementRevision: binding.RequirementRevision}, ReviewKind: qa.ReviewBlackbox},
					Cases:   []qa.AcceptanceCase{{CaseID: "input", Operations: []qa.Operation{{Kind: qa.OperationArgv, Argv: []string{"app"}, Stdin: "sample"}}}},
				}
			}
			validation.Binding = binding
			attempt.Work = &binding
			state.Attempts[attempt.ID] = attempt
			state.DispatchBindings[attempt.ActionID] = binding
			result := workerResultRecord(&WorkerResultPayload{ActionID: attempt.ActionID, Execution: original, Provider: attempt.Choice.Provider, Outcome: OutcomePass, Validation: validation})
			state.RecoverableResults[attempt.ActionID] = []WorkerResult{result}
			acceptExecutionFact(t, e, state, executionFact(original, ExecutionStarted, ""))
			end := executionFact(original, ExecutionEnded, ExecutionCompleted)
			switch scenario {
			case "interrupted":
				end.Cause = ExecutionInterrupted
			case "transport-failure":
				end.FailureClass = definition.FailureTransientEngine
			}
			acceptExecutionFact(t, e, state, end)
			if err := e.advanceExecutions(state, 3, Observation{}); err != nil {
				t.Fatal(err)
			}
			next := appendExecution(t, state, original.Task, "following")
			attempt, current, err := state.Execution(next)
			if err != nil {
				t.Fatal(err)
			}
			current.SourceResult = result.Digest
			switch scenario {
			case "stale-checkpoint":
				stale := result
				stale.Execution.ExecutionID = "older-writer"
				stale.Digest = "older-checkpoint"
				state.RecoverableResults[attempt.ActionID] = []WorkerResult{stale, result}
				current.SourceResult = stale.Digest
			case "different-writer":
				result.Execution.ExecutionID = "older-writer"
				result.Digest = resultPayloadDigest(&result.WorkerResultPayload)
				state.RecoverableResults[attempt.ActionID] = []WorkerResult{result}
				current.SourceResult = result.Digest
			case "unrelated-work":
				state.DispatchBindings[attempt.ActionID] = WorkBinding{Task: original.Task, RequirementRevision: "new"}
			case "different-provider":
				attempt.Choice = &ExecutionChoice{Provider: "another-provider"}
			case "cancelled":
				attempt.Executions[0].StopRequestID = "original-stop"
			case "managed-child":
				current.Parent = "original-parent"
			}
			state.updateExecution(attempt, current)
			previous, progress, ok := state.ExecutionContinuation(next, cd)
			if ok != (scenario == "accepted") || ok && (previous.ID != original.ExecutionID || !reflect.DeepEqual(progress, result)) {
				t.Fatal("continuation did not use the immediately accepted original result", previous.ID, progress.Digest, ok)
			}
		})
	}
}

func TestStoppedTurnDoesNotHoldAnotherExecution(t *testing.T) {
	engine := &fixtureEngine{Engine: &Engine{cfg: Config{Definition: compiledCanonicalWorkflow(t)}}}
	state := &State{RunID: "independent-executions", PendingAsks: map[string]PendingAsk{}, Validation: &Validation{}, Tasks: map[TaskKey]Task{}}
	state.Phase = PhaseProductReview
	start := func(scope string, maxAttempts int) ExecutionObservation {
		t.Helper()
		task := TaskKey{Node: "review", Step: "review.worker", Scope: scope}
		state.setAttemptFixture(task, Attempt{
			IssuedAction: IssuedAction{ActionID: scope, Task: task}, ID: "attempt:" + scope,
			Business: true, MaxAttempts: maxAttempts, Choice: &ExecutionChoice{Provider: "native"},
		}, false)
		ref := appendExecution(t, state, task, "execution:"+scope)
		fact := executionFact(ref, ExecutionStarted, "")
		acceptExecutionFact(t, engine, state, fact)
		return fact
	}
	first := start("awaiting-retry", 1)
	second := start("independent-review", 3)
	failure := first
	failure.Kind, failure.TurnID = ExecutionTurnFailed, "failed-turn"
	failure.FailureClass, failure.Reason = definition.FailureAgentRecoverable, "original invalid model submission"
	acceptExecutionFact(t, engine, state, failure)
	if stop := pendingStop(t, engine, state); stop == nil || !strings.HasPrefix(stop.ID, first.Ref.Task.Scope) {
		t.Fatal("not the exhausted original turn awaits a judgment", stop)
	}

	second.Kind, second.EventID = ExecutionRunning, "independent-original-turn-running"
	acceptExecutionFact(t, engine, state, second)
	attempt, execution, err := state.Execution(second.Ref)
	if err != nil || attempt.BusinessFailures != 0 || !state.executionCurrent(second.Ref) ||
		execution.Observed == nil || execution.Observed.EventID != second.EventID || execution.StopRequestID != "" {
		t.Fatalf("retry held the independent writer: %+v, %v", execution, err)
	}
}
