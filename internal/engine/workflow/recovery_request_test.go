package workflow

import (
	"bytes"
	"encoding/json"
	"reflect"
	"testing"

	"formal-gates/internal/engine/definition"
	"formal-gates/internal/engine/persistence"
	"formal-gates/internal/engine/plan"
	"formal-gates/internal/engine/review"
)

func TestRecoveryChoicesRequireCurrentExecution(t *testing.T) {
	for _, change := range []string{"controlled-retirement", "task-generation", "business-attempt", "physical-execution"} {
		t.Run(change, func(t *testing.T) {
			e, state, ref := executionState(t)
			acceptExecutionFact(t, e, state, executionFact(ref, ExecutionStarted, ""))
			acceptExecutionFact(t, e, state, executionFact(ref, ExecutionEnded, ExecutionFailed))
			ask := PendingAsk{RequestID: "original-recovery", Control: ControlRecovery, Execution: &ref, Options: []AskOption{{ID: "fresh", Label: "Replace execution"}, {ID: "abort", Label: "Abort run"}}}
			state.PendingAsks[ask.RequestID] = ask
			snapshot := Snapshot{Revision: 7, State: state}
			token, err := snapshot.Freshness(RequestID(ask.RequestID))
			if err != nil || !state.PendingAskCurrent(ask, e.cfg.Definition) {
				t.Fatal("current recovery was not available", err)
			}
			original, _, _ := state.Execution(ref)
			switch change {
			case "controlled-retirement":
				if changed, err := e.stopControlledWorkers(state, "continue-node", "Workflow continuation authorized by ", 8, true); err != nil || !changed {
					t.Fatal("normal continuation failed to retire the stopped worker", changed, err)
				}
				if state.TaskStatusOf(ref.Task) != TaskTerminal || state.ObsoleteActions[original.ActionID].Reason == "" {
					t.Fatal("normal retirement lost its terminal task or authorization")
				}
			case "task-generation", "business-attempt":
				if change == "task-generation" {
					state.replaceTaskObligation(ref.Task)
				} else {
					state.releaseAttempt(ref.Task, false)
				}
				pending := PendingAction{ActionID: original.ActionID, Task: original.Task, Step: string(original.Step), AttemptID: original.ID}
				if _, err := state.installReplacement(pending, 8, original.Bindings, original.Plan, original.BusinessFailures, original.MaxAttempts); err != nil {
					t.Fatal(err)
				}
				appendExecution(t, state, ref.Task, "replacement")
			case "physical-execution":
				appendExecution(t, state, ref.Task, "replacement")
			}
			before := digestOfCanonical(state)
			if state.PendingAskCurrent(ask, e.cfg.Definition) || state.hasPendingAsks(e.cfg.Definition) || state.pendingControl(e.cfg.Definition) || len(state.decisionView(e.cfg.Definition).ControlRequests) != 0 {
				t.Error("historical recovery retained a current public control")
			}
			if actual, err := snapshot.Freshness(RequestID(ask.RequestID)); actual != "" || err == nil || rejectionCode(t, err) != CodeEventNotCurrent {
				t.Errorf("historical recovery received a current token: %q %v", actual, err)
			}
			for _, choice := range []AskOptionID{"fresh", "abort"} {
				event, err := NewDecideEvent(EventID("decide-"+choice), RequestID(ask.RequestID), token, choice)
				if err != nil {
					t.Fatal(err)
				}
				if _, _, _, err := e.admitDecide(event, "original-decision", state, 7, 8, Observation{}); err == nil || rejectionCode(t, err) != CodeEventNotCurrent {
					t.Error("historical recovery decision was not rejected at its original owner", err)
				}
				state.PendingAsks["current-abort"] = PendingAsk{RequestID: "current-abort", Control: ControlAbort, Options: []AskOption{{ID: "cancel", Label: "Keep running"}}}
				group, err := NewDecideEvent("group-decision", "current-abort", freshnessToken(7, "current-abort"), "cancel")
				if err != nil {
					t.Fatal(err)
				}
				group.Decide.Additional = []DecidePayload{*event.Decide}
				response, err := cloneState(state)
				if err != nil {
					t.Fatal(err)
				}
				if _, admitted, wrote, err := e.admitDecide(group, "original-group", response, 7, 8, Observation{}); err == nil || rejectionCode(t, err) != CodeEventNotCurrent || admitted != nil || wrote {
					t.Fatal("group containing a historical recovery was admitted", wrote, err)
				}
				delete(state.PendingAsks, "current-abort")
			}
			if before != digestOfCanonical(state) || !reflect.DeepEqual(state.PendingAsks[ask.RequestID], ask) || len(state.Decisions) != 0 {
				t.Fatal("rejected recovery changed original history")
			}
			if current, exists := state.ExecutionRef(ref.Task); exists {
				ask.RequestID, ask.Execution = "replacement-recovery", &current
				state.PendingAsks[ask.RequestID] = ask
				if token, err := snapshot.Freshness(RequestID(ask.RequestID)); err != nil || token == "" || !state.PendingAskCurrent(ask, e.cfg.Definition) {
					t.Fatal("replacement could not own its own recovery", token, err)
				}
			}
		})
	}
}

func TestRefusedParentStartRequiresAnExplicitRecovery(t *testing.T) {
	for _, choice := range []AskOptionID{"fresh", "abort"} {
		t.Run(string(choice), func(t *testing.T) {
			e, directory, action, material := executionEngine(t)
			op := claimExecution(t, e, action, directory, material)
			original, issued, err := e.LoadMustSucceed(t).State.Execution(op.Ref)
			if err != nil {
				t.Fatal(err)
			}
			report := func(fact ExecutionObservation) error {
				event, err := NewExecutionObservationEvent(fact)
				if err == nil {
					_, err = e.Submit(event, fixtureObservation{})
				}
				return err
			}
			unknown := executionFact(op.Ref, ExecutionStartUncertain, "")
			unknown.RequestDigest, unknown.Reference = op.RequestDigest, NativeHandle{}
			if err := report(unknown); err != nil {
				t.Fatal(err)
			}
			refusal := executionFact(op.Ref, ExecutionStartFailed, "")
			refusal.RequestDigest, refusal.Reference, refusal.Operation = op.RequestDigest, NativeHandle{}, ExecutionStart
			refusal.FailureClass, refusal.StartDelivery = definition.FailureUserActionRequired, issued.StartDelivery
			stale := refusal
			stale.StartDelivery++
			if err := report(stale); err == nil {
				t.Fatal("a different delivery was accepted")
			}
			for range 2 {
				if err := report(refusal); err != nil {
					t.Fatal(err)
				}
			}
			snapshot := e.LoadMustSucceed(t)
			state := snapshot.State
			ask, active := state.pendingAttemptRecovery(action, op.Ref.AttemptID)
			if !active || ask.Action != RecoveryAsk || len(state.PendingAsks) != 1 || state.RunnerStartPending(op.Ref) {
				t.Fatal("the refusal must await exactly one real user decision", ask)
			}
			if claimed, _, err := e.ClaimExecution(op, fixtureObservation{}); err != nil || claimed {
				t.Fatal("a repeated claim bypassed the pending recovery", err)
			}
			token, err := snapshot.Freshness(RequestID(ask.RequestID))
			if err != nil {
				t.Fatal(err)
			}
			decision, err := NewDecideEvent("recover-refused-start", RequestID(ask.RequestID), token, choice)
			if err != nil {
				t.Fatal(err)
			}
			if _, err := e.Submit(decision, userConfirmation()); err != nil {
				t.Fatal(err)
			}
			state = e.LoadMustSucceed(t).State
			attempt, stopped, err := state.Execution(op.Ref)
			if err != nil || !stopped.Stopped() || attempt.BusinessFailures != original.BusinessFailures || attempt.Material == nil || *attempt.Material != material ||
				state.Decisions[ask.RequestID].Choice != choice || len(state.RecoverableResults[action]) != 0 {
				t.Fatal("recovery changed the signed duty or recorded a business failure", err)
			}
			if choice == "fresh" {
				next := claimExecution(t, e, action, directory, material)
				if next.Parent != op.Parent || next.Ref.AttemptID != op.Ref.AttemptID || next.Ref == op.Ref || next.SourceResult != op.SourceResult {
					t.Fatal("replacement lost its original parent, attempt or checkpoint")
				}
			} else if state.Phase != PhaseTerminal {
				t.Fatal("the rejected start still owns a live writer after abort")
			}
		})
	}
}

func TestCurrentRecoveryChoicesPreserveFailureAndDecisionAcrossReopen(t *testing.T) {
	for _, choice := range []AskOptionID{"fresh", "abort"} {
		t.Run(string(choice), func(t *testing.T) {
			e, directory, action, material := executionEngine(t)
			operation := claimExecution(t, e, action, directory, material)
			submitExecution(t, e, operation, ExecutionStarted, "")
			submitExecution(t, e, operation, ExecutionEnded, ExecutionFailed)
			snapshot := e.LoadMustSucceed(t)
			var ask PendingAsk
			for _, candidate := range snapshot.State.PendingAsks {
				if snapshot.State.PendingAskCurrent(candidate, e.cfg.Definition) {
					ask = candidate
				}
			}
			if ask.Execution == nil || *ask.Execution != operation.Ref || ask.Control != ControlRecovery {
				t.Fatal("native failure did not publish its exact current recovery", ask)
			}
			original := snapshot.State.RecoverableResults[action]
			token, err := snapshot.Freshness(RequestID(ask.RequestID))
			if err != nil {
				t.Fatal(err)
			}
			if current, err := e.Freshness(RequestID(ask.RequestID)); err != nil || current != token {
				t.Fatal("engine and snapshot disagree about the current recovery", current, err)
			}
			event, err := NewDecideEvent("recovery-choice", RequestID(ask.RequestID), token, choice)
			if err != nil {
				t.Fatal(err)
			}
			accepted, err := e.Submit(event, userConfirmation())
			if err != nil {
				t.Fatal(err)
			}
			before := stateBytesOf(t, directory)
			store, err := persistence.NewStore(directory, persistence.Config{PackageDigest: "sha256:execution-package"})
			if err != nil {
				t.Fatal(err)
			}
			e, err = newFixtureEngine(store, e.cfg)
			if err != nil {
				t.Fatal(err)
			}
			state := e.LoadMustSucceed(t).State
			persisted := state.PendingAsks[ask.RequestID]
			if !persisted.Resolved || persisted.Execution == nil || *persisted.Execution != operation.Ref || !reflect.DeepEqual(persisted.Options, ask.Options) || state.Decisions[ask.RequestID].Choice != choice || !reflect.DeepEqual(state.RecoverableResults[action], original) {
				t.Fatal("reopen lost the original failure, request, or actual choice")
			}
			if replay, err := e.Submit(event, fixtureObservation{}); err != nil || !reflect.DeepEqual(replay, accepted) || !bytes.Equal(before, stateBytesOf(t, directory)) {
				t.Fatal("decision replay changed the original persisted evidence", err)
			}
			if choice == "fresh" {
				replacement := claimExecution(t, e, action, directory, material)
				if replacement.Ref.ExecutionID == operation.Ref.ExecutionID || replacement.Ref.AttemptID != operation.Ref.AttemptID || replacement.Ref.Generation != operation.Ref.Generation {
					t.Fatal("fresh recovery changed the obligation or reused its predecessor", replacement.Ref)
				}
			}
		})
	}
}

func TestRecoveryPlanHoldPreservesCurrentToken(t *testing.T) {
	for _, kind := range []ExecutionObservationKind{ExecutionRunning, ExecutionUnobservable, ExecutionEnded} {
		t.Run(string(kind), func(t *testing.T) {
			e, state, pending := unfinishedDevelopmentState(t, definition.HandlerDevelopmentBatch)
			state.ReviewSeries.ProductReview.Action, state.ReviewSeries.StartReadiness.Action = review.ProductReview, review.StartReadiness
			state.PendingAsks = map[string]PendingAsk{}
			ref, _ := state.ExecutionRef(pending.Task)
			attempt, execution, _ := state.Execution(ref)
			fact := *execution.Observed
			fact.Kind, fact.EventID, fact.Reason = kind, "current-observation", "original native observation"
			if kind == ExecutionEnded {
				fact.Cause = ExecutionFailed
			}
			acceptExecutionFact(t, e, state, fact)
			ask := PendingAsk{RequestID: "current-recovery", Control: ControlRecovery, Execution: &ref, Options: []AskOption{{ID: "fresh", Label: "Replace execution"}, {ID: "abort", Label: "Abort run"}}}
			state.PendingAsks[ask.RequestID] = ask
			snapshot := Snapshot{Revision: 7, State: state}
			token, err := snapshot.Freshness(RequestID(ask.RequestID))
			if err != nil || token == "" || !state.recoveryHeld(pending.Task) || state.PendingAskCurrent(ask, e.cfg.Definition) {
				t.Fatal("plan hold changed the current token contract or published held work", token, err)
			}
			state.Topology, state.RouteConfirmed = &TopologyBinding{Decision: plan.TopologyNoSplit}, true
			if state.recoveryHeld(pending.Task) || !state.PendingAskCurrent(ask, e.cfg.Definition) {
				t.Fatal("confirmed plan did not release its exact current recovery")
			}
			if actual, err := snapshot.Freshness(RequestID(ask.RequestID)); err != nil || actual != token {
				t.Fatal("plan confirmation changed the token without a revision", actual, err)
			}
			body, err := json.Marshal(state)
			if err != nil {
				t.Fatal(err)
			}
			var reopened State
			if err := json.Unmarshal(body, &reopened); err != nil || !reopened.PendingAskCurrent(ask, e.cfg.Definition) {
				t.Fatal("recovery lost current ownership on reopen", err)
			}
			if current, _, err := reopened.Execution(ref); err != nil || current.ID != attempt.ID || current.BusinessFailures != attempt.BusinessFailures {
				t.Fatal("plan hold changed its attempt or business allowance", current, err)
			}
		})
	}
}

func TestRetiredRecoveryDecisionLeavesStoreUnchanged(t *testing.T) {
	e, directory, action, material := executionEngine(t)
	operation := claimExecution(t, e, action, directory, material)
	submitExecution(t, e, operation, ExecutionStarted, "")
	submitExecution(t, e, operation, ExecutionEnded, ExecutionFailed)
	snapshot := e.LoadMustSucceed(t)
	var ask PendingAsk
	for _, pending := range snapshot.State.PendingAsks {
		ask = pending
	}
	token, err := snapshot.Freshness(RequestID(ask.RequestID))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := e.stopControlledWorkers(snapshot.State, "continue-node", "Workflow continuation authorized by ", snapshot.Revision+1, true); err != nil {
		t.Fatal(err)
	}
	if _, err := e.seedState(snapshot.State, snapshot.Revision, fixtureObservation{}); err != nil {
		t.Fatal(err)
	}
	before := stateBytesOf(t, directory)
	if token, err := e.Freshness(RequestID(ask.RequestID)); token != "" || err == nil || rejectionCode(t, err) != CodeEventNotCurrent {
		t.Error("engine gave retired recovery a fresh token", token, err)
	}
	event, err := NewDecideEvent("retired-choice", RequestID(ask.RequestID), token, "fresh")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := e.Submit(event, userConfirmation()); err == nil || rejectionCode(t, err) != CodeEventNotCurrent || !bytes.Equal(before, stateBytesOf(t, directory)) {
		t.Fatal("retired decision changed persisted authority", err)
	}
	accepted, err := e.Submit(cancelAbortRequest(t, "current-abort"), userConfirmation())
	if err != nil {
		t.Fatal(err)
	}
	group, err := NewDecideEvent("group-with-retired-choice", "current-abort", accepted.FreshnessToken, "cancel")
	if err != nil {
		t.Fatal(err)
	}
	group.Decide.Additional = []DecidePayload{*event.Decide}
	before = stateBytesOf(t, directory)
	if _, err := e.Submit(group, userConfirmation()); err == nil || !bytes.Equal(before, stateBytesOf(t, directory)) {
		t.Fatal("group with retired recovery changed persisted authority", err)
	}
	store, err := persistence.NewStore(directory, persistence.Config{PackageDigest: "sha256:execution-package"})
	if err != nil {
		t.Fatal(err)
	}
	e, err = newFixtureEngine(store, e.cfg)
	if err != nil {
		t.Fatal(err)
	}
	state := e.LoadMustSucceed(t).State
	if !reflect.DeepEqual(state.PendingAsks[ask.RequestID], ask) || state.PendingAskCurrent(ask, e.cfg.Definition) || state.Decisions[ask.RequestID].EventID != "" || len(state.RecoverableResults[action]) != 1 {
		t.Fatal("rejected decisions changed retained request or failure evidence")
	}
}

func TestUnobservableWorkerRetainsOriginalDutyAcrossStoreReopen(t *testing.T) {
	e, directory, action, material := executionEngine(t)
	operation := claimExecution(t, e, action, directory, material)
	fact := executionFact(operation.Ref, ExecutionStartUncertain, "")
	fact.RequestDigest, fact.Reference = operation.RequestDigest, NativeHandle{}
	event, err := NewExecutionObservationEvent(fact)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := e.Submit(event, fixtureObservation{}); err != nil {
		t.Fatal(err)
	}
	before := e.LoadMustSucceed(t)
	for range 3 {
		store, err := persistence.NewStore(directory, persistence.Config{PackageDigest: "sha256:execution-package"})
		if err != nil {
			t.Fatal(err)
		}
		e, err = newFixtureEngine(store, e.cfg)
		if err != nil {
			t.Fatal(err)
		}
		if _, _, err := e.Drive(fixtureObservation{}); err != nil {
			t.Fatal(err)
		}
		ref, _, err := e.ReserveExecution(action, "native-parent", fixtureObservation{})
		if err != nil || ref != operation.Ref {
			t.Fatal("unknown creation started another writer", ref, err)
		}
		state := e.LoadMustSucceed(t).State
		attempt, execution, err := state.Execution(ref)
		if err != nil || attempt.BusinessFailures != 0 || len(attempt.Executions) != 1 || execution.Reference.Provider != "" || digestOfCanonical(execution.Observed) != digestOfCanonical(fact) || !reflect.DeepEqual(state.PendingActions(), before.State.PendingActions()) || len(state.PendingHostActions) != 0 || len(state.PendingAsks) != 0 {
			t.Fatal("unknown creation changed its original obligation", attempt, execution, err)
		}
	}
}

func TestConfirmedInterruptionReplacesOnlyPhysicalExecution(t *testing.T) {
	e, directory, action, material := executionEngine(t)
	original := claimExecution(t, e, action, directory, material)
	unknown := executionFact(original.Ref, ExecutionStartUncertain, "")
	unknown.RequestDigest, unknown.Reference = original.RequestDigest, NativeHandle{}
	event, err := NewExecutionObservationEvent(unknown)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := e.Submit(event, fixtureObservation{}); err != nil {
		t.Fatal(err)
	}
	ended := unknown
	ended.Kind, ended.Cause, ended.EventID = ExecutionEnded, ExecutionInterrupted, "confirmed-external-stop"
	event, err = NewExecutionObservationEvent(ended)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := e.Submit(event, fixtureObservation{}); err != nil {
		t.Fatal(err)
	}
	current := claimExecution(t, e, action, directory, material)
	state := e.LoadMustSucceed(t).State
	attempt, previous, err := state.Execution(original.Ref)
	if err != nil || current.Ref.AttemptID != original.Ref.AttemptID || current.Ref.ExecutionID == original.Ref.ExecutionID || attempt.BusinessFailures != 0 || previous.RetiredReason == "" || previous.Reference.Provider != "" || len(state.PendingAsks) != 0 {
		t.Fatal("confirmed stop changed business allowance or invented a native identity", current, attempt, previous, err)
	}
}

func TestUnknownWorkerResetWaitsForConfirmedOriginalStop(t *testing.T) {
	e, directory, action, material := executionEngine(t)
	operation := claimExecution(t, e, action, directory, material)
	unknown := executionFact(operation.Ref, ExecutionStartUncertain, "")
	unknown.RequestDigest, unknown.Reference = operation.RequestDigest, NativeHandle{}
	event, err := NewExecutionObservationEvent(unknown)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := e.Submit(event, fixtureObservation{}); err != nil {
		t.Fatal(err)
	}
	request := requestEvent("reset-unknown", ControlReset, AskOption{ID: "proceed", Label: "Reset run"})
	request = request.WithResetPreview(e.LoadMustSucceed(t).State.ResetPreview())
	if _, err := e.Submit(request, userConfirmation()); err != nil {
		t.Fatal(err)
	}
	token, err := e.Freshness(RequestID(request.ID))
	if err != nil {
		t.Fatal(err)
	}
	decision, err := NewDecideEvent("reset-original", RequestID(request.ID), token, "proceed")
	if err != nil {
		t.Fatal(err)
	}
	state := e.LoadMustSucceed(t).State
	decision.Decide.Reset = &ResetDecision{PreviewDigest: state.PendingAsks[string(request.ID)].Reset.Digest, Reason: "Reset original interrupted worker"}
	if _, err := e.Submit(decision, userConfirmation()); err != nil {
		t.Fatal(err)
	}
	state = e.LoadMustSucceed(t).State
	if _, ok := state.PendingActions()[action]; !ok || len(state.PendingHostActions) != 1 {
		t.Fatal("unproven stop released original reset duty")
	}
	for _, intent := range state.PendingHostActions {
		if intent.Terminate == nil || intent.Terminate.Execution != operation.Ref {
			t.Fatal("reset stop lost exact execution", intent)
		}
	}
	ended := unknown
	ended.Kind, ended.Cause, ended.EventID = ExecutionEnded, ExecutionInterrupted, "confirmed-reset-stop"
	event, err = NewExecutionObservationEvent(ended)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := e.Submit(event, fixtureObservation{}); err != nil {
		t.Fatal(err)
	}
	state = e.LoadMustSucceed(t).State
	if _, ok := state.PendingActions()[action]; ok || len(state.PendingHostActions) != 0 {
		t.Fatal("confirmed original stop failed to settle reset")
	}
}
