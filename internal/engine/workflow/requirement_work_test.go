package workflow

import (
	"encoding/json"
	"slices"
	"testing"
	"time"

	"formal-gates/internal/engine/definition"
)

func workChange(t *testing.T, engine *fixtureEngine, candidate string, dispositions map[string]string) *RequirementDecisionPayload {
	t.Helper()
	work, err := engine.RequirementWork()
	if err != nil {
		t.Fatal(err)
	}
	payload := &RequirementDecisionPayload{RequirementDecisionPackage: RequirementDecisionPackage{CandidateRevision: candidate, DeltaDigest: "delta:" + candidate, ImpactDigest: "impact:" + candidate, Source: RequirementSourceUserInitiated, Classification: RequirementClassificationChanged}, BaseRevision: engine.LoadMustSucceed(t).State.RequirementRevision(), Reason: "confirm the changed requirement and each affected obligation"}
	for _, item := range work {
		disposition, ok := dispositions[string(item.Task.Step)]
		if !ok {
			t.Fatalf("no explicit disposition for %s", item.Task)
		}
		payload.WorkDecisions = append(payload.WorkDecisions, RequirementWorkDecision{Work: item, Disposition: disposition, Reason: "the selected disposition follows the revised acceptance criteria"})
	}
	return payload
}

func workEngine(t *testing.T, names ...string) (*fixtureEngine, string) {
	t.Helper()
	cd, reg := agentStepsDefinition(t, func(string) definition.AgentSpec {
		return definition.AgentSpec{Handler: "engine.test.reviewer", Reason: definition.ReasonSemanticJudgment, Timeout: time.Minute}
	}, names...)
	return reviewEngine(t, cd, reg)
}

// stopSupersededDispatch supplies the exact native termination of the original
// writer. An unclaimed obligation requires no native stop.
func stopSupersededDispatch(t *testing.T, engine *fixtureEngine, actionID string) uint64 {
	t.Helper()
	state := engine.LoadMustSucceed(t).State
	if _, obsolete := state.ObsoleteActions[actionID]; !obsolete {
		t.Fatal("stop fixture requires a superseded original dispatch")
	}
	_, attempt, active := state.workerActionTarget(actionID)
	if !active {
		return 0
	}
	execution, claimed := attempt.CurrentExecution()
	if !claimed || execution.ClaimRevision == 0 {
		t.Fatal("superseded unclaimed work retained native stop responsibility")
	}
	ref := ExecutionRef{RunID: state.RunID, Task: attempt.Task, Generation: attempt.Generation, AttemptID: attempt.ID, ExecutionID: execution.ID}
	fact := ExecutionObservation{Ref: ref, RequestDigest: execution.RequestDigest, EventID: "stop:" + execution.ID, Source: "native-source:" + execution.ID, Reference: execution.Reference, Kind: ExecutionEnded, Cause: ExecutionCancelled, Reason: "superseded original obligation"}
	event, err := NewExecutionObservationEvent(fact)
	if err != nil {
		t.Fatal(err)
	}
	accepted, err := engine.Submit(event, fixtureObservation{})
	if err != nil {
		t.Fatal(err)
	}
	if _, _, active := engine.LoadMustSucceed(t).State.workerActionTarget(actionID); active {
		t.Fatal("exact native termination did not retire superseded obligation")
	}
	return accepted.Revision
}

func TestRequirementWorkRequiresEveryDispositionBeforeOpeningBarrier(t *testing.T) {
	t.Parallel()
	engine, dir := workEngine(t, "develop", "verify")
	action := issueReady(t, engine)[0]
	submitPlainResult(t, engine, "develop-original", action)
	payload := workChange(t, engine, "rev-2", map[string]string{"develop": RequirementWorkCarry, "verify": RequirementWorkCarry})
	for _, decisions := range [][]RequirementWorkDecision{nil, payload.WorkDecisions[:1]} {
		payload.WorkDecisions = decisions
		request, err := NewRequirementRequestEvent("incomplete-change", payload.RequirementDecisionPackage, requirementOptions()...)
		if err != nil {
			t.Fatal(err)
		}
		before := stateBytesOf(t, dir)
		if _, err := engine.Submit(request, userConfirmation()); err == nil || rejectionCode(t, err) != CodeRequirementDecisionRejected {
			t.Fatalf("incomplete work accepted: %v", err)
		}
		if !slices.Equal(before, stateBytesOf(t, dir)) {
			t.Fatal("rejected inventory changed the durable state")
		}
	}
}

func TestRequirementWorkRedoFailureKeepsDependentBlockedAcrossRestart(t *testing.T) {
	t.Parallel()
	engine, dir := workEngine(t, "develop", "verify", "publish")
	original := issueReady(t, engine)[0]
	submitPlainResult(t, engine, "develop-initial", original)
	carried := pendingActionOfStep(t, engine, "verify")
	payload := workChange(t, engine, "rev-2", map[string]string{"develop": RequirementWorkRedo, "verify": RequirementWorkCarry})
	askAndDecideRequirement(t, engine, "redo-develop", "proceed", payload)
	replacement := pendingActionOfStep(t, engine, "develop")
	if replacement == "" || replacement == original {
		t.Fatal("redo did not issue a new obligation")
	}
	submitPlainResult(t, engine, "verify-carried", carried)
	if pendingActionOfStep(t, engine, "publish") != "" {
		t.Fatal("carried descendant concealed unfinished upstream redo")
	}
	if _, err := engine.Submit(executionStartedEvent(t, engine, "redo-failed-spawn", replacement, "redo-worker"), fixtureObservation{}); err != nil {
		t.Fatal(err)
	}
	failed, err := NewWorkerResultEvent("redo-failed", replacement, testProvider, OutcomeFail, "failed-payload", definition.FailureBusinessReject)
	claimResultExecutionFixture(t, engine, &failed)
	if err != nil {
		t.Fatal(err)
	}
	if _, err = engine.Submit(failed, completedResultObservation(t, engine, &failed, fixtureObservation{})); err != nil {
		t.Fatal(err)
	}
	restarted, err := newFixtureEngine(mustStore(t, dir), engine.cfg)
	if err != nil {
		t.Fatal(err)
	}
	plan, _, err := restarted.Plan(fixtureObservation{})
	if err != nil {
		t.Fatal(err)
	}
	if plan.Next.Kind != KindWait || pendingActionOfStep(t, restarted, "publish") != "" {
		t.Fatalf("terminal FAIL discharged redo: %+v", plan.Next)
	}
	state := restarted.LoadMustSucceed(t).State
	if !state.stepCompleted("develop") || len(state.requiredWorkTasks()) != 1 {
		t.Fatal("historical completion or current obligation was lost")
	}
	next := workChange(t, restarted, "rev-3", map[string]string{"develop": RequirementWorkRedo, "verify": RequirementWorkCarry})
	askAndDecideRequirement(t, restarted, "redo-failed-work", "proceed", next)
	final := pendingActionOfStep(t, restarted, "develop")
	submitPlainResult(t, restarted, "develop-revised", final)
	if pendingActionOfStep(t, restarted, "publish") == "" {
		t.Fatal("accepted fresh PASS did not release the dependent")
	}
	state = restarted.LoadMustSucceed(t).State
	if len(state.ObsoleteResults[original]) != 1 || len(state.ObsoleteResults[replacement]) != 1 || state.ObsoleteResults[original][0].Digest == "" || state.ObsoleteResults[replacement][0].Digest == "" {
		t.Fatal("redo lost previous result evidence")
	}
	if len(state.RequirementRevisions[1].WorkDecisions) != 2 || len(state.RequirementRevisions[2].WorkDecisions) != 2 {
		t.Fatal("exact user decisions not retained")
	}
}

func TestRequirementWorkRedoPreservesEvidenceAtEveryArrivalBoundary(t *testing.T) {
	t.Parallel()
	for _, boundary := range []string{"pending", "staged", "quarantined", "terminal", "completed"} {
		t.Run(boundary, func(t *testing.T) {
			engine, _ := workEngine(t, "develop", "verify")
			old := issueReady(t, engine)[0]
			result, err := NewWorkerResultEvent("old-result", old, testProvider, OutcomePass, "old-payload", "")
			claimResultExecutionFixture(t, engine, &result)
			if err != nil {
				t.Fatal(err)
			}
			if boundary == "staged" {
				if _, err := engine.Submit(result, userConfirmation()); err != nil {
					t.Fatal(err)
				}
			}
			if boundary == "terminal" || boundary == "completed" {
				if _, err := engine.Submit(executionStartedEvent(t, engine, "old-spawn", old, "old-worker"), userConfirmation()); err != nil {
					t.Fatal(err)
				}
			}
			if boundary == "terminal" {
				observeCompletedExecution(t, engine, old)
			}
			if boundary == "completed" {
				if _, err := engine.Submit(result, completedResultObservation(t, engine, &result, userConfirmation())); err != nil {
					t.Fatal(err)
				}
			}
			payload := workChange(t, engine, "rev-2", map[string]string{"develop": RequirementWorkRedo, "verify": RequirementWorkCarry})
			request, err := NewRequirementRequestEvent("change-work", payload.RequirementDecisionPackage, requirementOptions()...)
			if err != nil {
				t.Fatal(err)
			}
			if _, err := engine.Submit(request, userConfirmation()); err != nil {
				t.Fatal(err)
			}
			if boundary == "quarantined" {
				if _, err := engine.Submit(result, userConfirmation()); err != nil {
					t.Fatal(err)
				}
			}
			token, err := engine.Freshness("change-work")
			if err != nil {
				t.Fatal(err)
			}
			if _, err := engine.Submit(requirementDecideEvent(t, "change-work", token, "proceed", payload), userConfirmation()); err != nil {
				t.Fatal(err)
			}
			state := engine.LoadMustSucceed(t).State
			if _, ok := state.ObsoleteActions[old]; !ok {
				t.Fatal("old execution still current")
			}
			if boundary == "staged" || boundary == "quarantined" || boundary == "completed" {
				if len(state.ObsoleteResults[old]) != 1 || state.ObsoleteResults[old][0].PayloadDigest != "old-payload" {
					t.Fatal("received raw evidence was discarded")
				}
			}
			if boundary != "terminal" && boundary != "completed" {
				for id, pending := range state.PendingActions() {
					if id != old && pending.Task.Step == "develop" {
						t.Fatal("replacement issued before the original execution stopped")
					}
				}
				stopSupersededDispatch(t, engine, old)
			}
			if replacement := pendingActionOfStep(t, engine, "develop"); replacement == "" || replacement == old {
				t.Fatal("exact stop did not issue the distinct replacement obligation")
			}
			if boundary == "terminal" {
				acceptance, err := engine.Submit(result, userConfirmation())
				if err != nil || acceptance.Status != "OBSOLETE_RESULT" {
					t.Fatalf("late terminal result: %+v %v", acceptance, err)
				}
			}
		})
	}
}

func TestRequirementWorkQueuedRedoCanBeSupersededWhileBarrierIsHeld(t *testing.T) {
	t.Parallel()
	engine, dir := workEngine(t, "develop")
	old := issueReady(t, engine)[0]
	if _, err := engine.Submit(executionStartedEvent(t, engine, "original-spawn", old, "original-worker"), userConfirmation()); err != nil {
		t.Fatal(err)
	}
	first := workChange(t, engine, "rev-2", map[string]string{"develop": RequirementWorkRedo})
	for _, requestID := range []string{"change-first", "change-held"} {
		if requestID == "change-held" {
			restorePendingRequirementAsk(t, engine, "change-first", requestID, first.RequirementDecisionPackage)
			continue
		}
		request, err := NewRequirementRequestEvent(EventID(requestID), first.RequirementDecisionPackage, requirementOptions()...)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := engine.Submit(request, userConfirmation()); err != nil {
			t.Fatal(err)
		}
	}
	token, err := engine.Freshness("change-first")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := engine.Submit(requirementDecideEvent(t, "change-first", token, "proceed", first), userConfirmation()); err != nil {
		t.Fatal(err)
	}
	for id, pending := range engine.LoadMustSucceed(t).State.PendingActions() {
		if id != old && pending.Task.Step == "develop" {
			t.Fatal("replacement issued through a remaining change barrier")
		}
	}
	restarted, err := newFixtureEngine(mustStore(t, dir), engine.cfg)
	if err != nil {
		t.Fatal(err)
	}
	inventory, err := restarted.RequirementWork()
	if err != nil {
		t.Fatal(err)
	}
	if len(inventory) != 1 || inventory[0].IssuedRevision != 0 || inventory[0].RequirementRevision != "rev-2" || inventory[0].ActionID == old {
		t.Fatalf("queued redo inventory: %+v", inventory)
	}
	queued := inventory[0]
	next := workChange(t, restarted, "rev-3", map[string]string{"develop": RequirementWorkRedo})
	restorePendingRequirementAsk(t, restarted, "change-held", "change-queued", next.RequirementDecisionPackage)
	queuedToken, err := restarted.Freshness("change-queued")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := restarted.Submit(requirementDecideEvent(t, "change-queued", queuedToken, "proceed", next), userConfirmation()); err != nil {
		t.Fatal(err)
	}
	for id, pending := range restarted.LoadMustSucceed(t).State.PendingActions() {
		if id != old && pending.Task.Step == "develop" {
			t.Fatal("second redo issued while held Ask remained")
		}
	}
	abortExistingAsk(t, restarted, "change-held")
	if _, _, active := restarted.LoadMustSucceed(t).State.workerActionTarget(old); !active {
		t.Fatal("original execution retired before its exact stop")
	}
	stopSupersededDispatch(t, restarted, old)
	replacement := pendingActionOfStep(t, restarted, "develop")
	if replacement == "" || replacement == old || replacement == queued.ActionID {
		t.Fatalf("wrong final obligation issued: %s", replacement)
	}
	state := restarted.LoadMustSucceed(t).State
	if state.TaskStatusOf(queued.Task) != TaskTerminal {
		t.Fatal("superseded queued task remains schedulable")
	}
	if len(state.requiredWorkTasks()) != 1 {
		t.Fatal("superseding redo duplicated work obligations")
	}
	submitPlainResult(t, restarted, "final-queued-work", replacement)
	plan, _, err := restarted.Plan(fixtureObservation{})
	if err != nil {
		t.Fatal(err)
	}
	if plan.Next.Kind != KindComplete {
		t.Fatalf("fresh PASS failed to discharge work: %+v", plan.Next)
	}
}

func TestRequirementWorkIncludesIndependentGateReview(t *testing.T) {
	t.Parallel()
	cd, reg := agentStepsDefinition(t, func(string) definition.AgentSpec {
		return definition.AgentSpec{Handler: "engine.test.reviewer", Reason: definition.ReasonIndependentReview, ReviewSeries: definition.ReviewSeriesUnaffiliated, Timeout: time.Minute}
	}, "gate.check")
	engine, _ := reviewEngine(t, cd, reg)
	old := issueReady(t, engine)[0]
	payload := workChange(t, engine, "rev-2", map[string]string{"gate.check": RequirementWorkRedo})
	if len(payload.WorkDecisions) != 1 {
		t.Fatal("independent gate missing from impact decisions")
	}
	askAndDecideRequirement(t, engine, "redo-gate", "proceed", payload)
	stopSupersededDispatch(t, engine, old)
	replacement := pendingActionOfStep(t, engine, "gate.check")
	if replacement == "" || replacement == old {
		t.Fatal("independent review gate was not replaced")
	}
	submitPlainResult(t, engine, "gate-result", replacement)
	if len(engine.LoadMustSucceed(t).State.requiredWorkTasks()) != 0 {
		t.Fatal("gate result did not fulfill revised obligation")
	}
}

func TestRequirementWorkArchivesAllQuarantinedResultsDeterministically(t *testing.T) {
	t.Parallel()
	var archived []string
	for _, reverse := range []bool{false, true} {
		engine, dir := workEngine(t, "develop")
		action := issueReady(t, engine)[0]
		payload := workChange(t, engine, "rev-2", map[string]string{"develop": RequirementWorkRedo})
		request, err := NewRequirementRequestEvent("change-work", payload.RequirementDecisionPackage, requirementOptions()...)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := engine.Submit(request, userConfirmation()); err != nil {
			t.Fatal(err)
		}
		transient, err := NewWorkerResultEvent("transient-result", action, testProvider, OutcomeRuntimeError, "transient-payload", definition.FailureTransientEngine)
		claimResultExecutionFixture(t, engine, &transient)
		if err != nil {
			t.Fatal(err)
		}
		final, err := NewWorkerResultEvent("final-result", action, testProvider, OutcomePass, "final-payload", "")
		claimResultExecutionFixture(t, engine, &final)
		if err != nil {
			t.Fatal(err)
		}
		results := []Event{transient, final}
		if reverse {
			slices.Reverse(results)
		}
		for _, event := range results {
			if _, err := engine.Submit(event, userConfirmation()); err != nil {
				t.Fatal(err)
			}
		}
		token, err := engine.Freshness("change-work")
		if err != nil {
			t.Fatal(err)
		}
		if _, err := engine.Submit(requirementDecideEvent(t, "change-work", token, "proceed", payload), userConfirmation()); err != nil {
			t.Fatal(err)
		}
		history := engine.LoadMustSucceed(t).State.ObsoleteResults[action]
		if len(history) != 2 {
			t.Fatalf("archive lost observed results: %+v", history)
		}
		digests := []string{history[0].Digest, history[1].Digest}
		want := []string{resultPayloadDigest(transient.Result), resultPayloadDigest(final.Result)}
		slices.Sort(want)
		if !slices.Equal(digests, want) {
			t.Fatalf("archived content differs: %v want %v", digests, want)
		}
		if reverse && !slices.Equal(archived, digests) {
			t.Fatal("archive order depends on arrival order")
		}
		archived = digests
		replay := transient
		replay.ID = "late-same-result"
		if acceptance, err := engine.Submit(replay, userConfirmation()); err != nil || acceptance.Status != "OBSOLETE_RESULT" {
			t.Fatalf("known obsolete evidence replay: %+v %v", acceptance, err)
		}
		if len(engine.LoadMustSucceed(t).State.ObsoleteResults[action]) != 2 {
			t.Fatal("duplicate payload was archived again")
		}
		before := stateBytesOf(t, dir)
		if _, err := engine.Submit(replay, userConfirmation()); err != nil {
			t.Fatal(err)
		}
		if !slices.Equal(before, stateBytesOf(t, dir)) {
			t.Fatal("same-event obsolete replay changed state")
		}

		conflict, err := NewWorkerResultEvent("late-conflict", action, testProvider, OutcomePass, "different-final-payload", "")
		claimResultExecutionFixture(t, engine, &conflict)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := engine.Submit(conflict, completedResultObservation(t, engine, &conflict, userConfirmation())); err == nil || rejectionCode(t, err) != CodeReceiptConflict {
			t.Fatalf("conflicting late evidence accepted: %v", err)
		}
	}
}

func TestObsoleteResultHistoryUsesCurrentArrayEncoding(t *testing.T) {
	t.Parallel()
	record := WorkerResult{WorkerResultPayload: WorkerResultPayload{ActionID: "dispatch", Provider: testProvider, Outcome: OutcomePass, PayloadDigest: "payload"}, Digest: "result-digest"}
	encoded, err := json.Marshal([]WorkerResult{record})
	if err != nil {
		t.Fatal(err)
	}
	var history WorkerResultHistory
	if err := json.Unmarshal(encoded, &history); err != nil {
		t.Fatal(err)
	}
	if len(history) != 1 || history[0].Digest != record.Digest || history[0].PayloadDigest != record.PayloadDigest {
		t.Fatal("current array evidence changed on load")
	}
	legacy, err := json.Marshal(record)
	if err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(legacy, &history); err == nil {
		t.Fatal("single-object result history was accepted by current decoder")
	}
}
