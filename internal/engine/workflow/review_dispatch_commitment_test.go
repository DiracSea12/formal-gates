// review_dispatch_commitment_test.go verifies that issued review work stays
// recordable across exact native observations, receipt reconciliation, staging and
// requirement barriers. Each series has at most one unsettled dispatch.
package workflow

import (
	"fmt"
	"slices"
	"strings"
	"testing"

	"formal-gates/internal/engine/definition"
	"formal-gates/internal/engine/review"
)

func unsettledDispatchIDs(st *State) []string {
	ids := make([]string, 0, len(st.Attempts))
	for id := range st.PendingActions() {
		ids = append(ids, id)
	}
	for _, attempt := range st.Attempts {
		id := attempt.ActionID
		if _, pending := st.PendingActions()[id]; pending {
			continue
		}
		if current, exists := st.CurrentAttempt(attempt.Task); !exists || current.ID != attempt.ID || !attempt.AwaitingResult {
			continue
		}
		if _, recorded := st.Results[id]; recorded {
			continue
		}
		if _, retired := st.ObsoleteActions[id]; retired {
			continue
		}
		ids = append(ids, id)
	}
	slices.Sort(ids)
	return ids
}

func seriesOfDispatch(st *State, engine *fixtureEngine, dispatchID string) review.Action {
	if pending, ok := st.PendingActions()[dispatchID]; ok && pending.ReviewSeries != "" {
		return pending.ReviewSeries
	}
	for _, action := range []review.Action{review.ProductReview, review.StartReadiness} {
		series, _ := st.ReviewSeries.Series(action)
		if review.AuthorizationOfDispatch(series, dispatchID) != "" {
			return action
		}
	}
	attempt, _ := st.AttemptForAction(dispatchID)
	return attempt.ReviewSeries
}

func seriesCommitmentViolations(t *testing.T, engine *fixtureEngine) []string {
	t.Helper()
	state := engine.LoadMustSucceed(t).State
	live := unsettledDispatchIDs(state)
	var violations []string
	for _, action := range []review.Action{review.ProductReview, review.StartReadiness} {
		series, _ := state.ReviewSeries.Series(action)
		authorizationOf := map[string]string{}
		for _, authorization := range series.Authorizations {
			for _, dispatchID := range authorization.DispatchIDs {
				if other, duplicate := authorizationOf[dispatchID]; duplicate {
					violations = append(violations, fmt.Sprintf("dispatch %s is bound more than once: %s and %s", dispatchID, other, authorization.ID))
				}
				authorizationOf[dispatchID] = authorization.ID
			}
		}
		occupied := review.OccupiedAuthorizationIDs(series)
		liveInSeries := 0
		for _, dispatchID := range live {
			if seriesOfDispatch(state, engine, dispatchID) != action {
				continue
			}
			liveInSeries++
			authorizationID := authorizationOf[dispatchID]
			if series.Completed() >= series.AutomaticLimit && authorizationID == "" {
				violations = append(violations, fmt.Sprintf("over-limit dispatch %s has no authorization", dispatchID))
			}
			if authorizationID != "" && occupied[authorizationID] {
				violations = append(violations, fmt.Sprintf("live dispatch %s holds consumed authorization %s", dispatchID, authorizationID))
			}
		}
		if liveInSeries > 1 {
			violations = append(violations, fmt.Sprintf("series %s has %d live dispatches for one review obligation", action, liveInSeries))
		}
	}
	return violations
}

func assertSeriesCommitmentHeld(t *testing.T, engine *fixtureEngine) {
	t.Helper()
	if violations := seriesCommitmentViolations(t, engine); len(violations) != 0 {
		t.Fatalf("the series commitment invariant is torn:\n%s", strings.Join(violations, "\n"))
	}
}

func submitExecutionRegistration(t *testing.T, engine *fixtureEngine, event, actionID string) {
	t.Helper()
	started := executionStartedEvent(t, engine, EventID(event), actionID, "agent-"+event)
	if _, err := engine.Submit(started, fixtureObservation{}); err != nil {
		t.Fatalf("native registration %s: %v", event, err)
	}
	state := engine.LoadMustSucceed(t).State
	if _, execution, err := state.Execution(started.Execution.Ref); err != nil ||
		digestOfCanonical(execution.Reference) != digestOfCanonical(started.Execution.Reference) {
		t.Fatal("registration lost the original native handle", execution, err)
	}
}

func blockingReviewEvidence(action review.Action, dispatchID, message string) ReviewResultEvidence {
	return reviewEvidence(action, dispatchID, "", "FAIL", message, []review.Finding{
		{Severity: "P1", Message: "unconfirmed blocker keeps the series open"},
	})
}

func submitLateDispatchResult(t *testing.T, engine *fixtureEngine, event, actionID string, evidence ReviewResultEvidence) error {
	t.Helper()
	evidence.DispatchID = actionID
	ev, err := NewReviewWorkerResultEvent(EventID(event), actionID, testProvider, "sha256:payload-"+event, evidence)
	claimResultExecutionFixture(t, engine, &ev)
	if err != nil {
		t.Fatalf("late result event: %v", err)
	}
	_, err = engine.Submit(ev, completedResultObservation(t, engine, &ev))
	return err
}

func submitUncertainExecution(t *testing.T, engine *fixtureEngine, event, actionID, correlation string) {
	t.Helper()
	if _, err := engine.Submit(executionUnknownEvent(t, engine, EventID(event), actionID, correlation), fixtureObservation{}); err != nil {
		t.Fatalf("unknown receipt %s: %v", event, err)
	}
}

func submitFailureResult(t *testing.T, engine *fixtureEngine, event, actionID string) (Acceptance, error) {
	t.Helper()
	ev, err := NewWorkerResultEvent(EventID(event), actionID, testProvider, OutcomeFail, "sha256:payload-"+event, definition.FailureBusinessReject)
	claimResultExecutionFixture(t, engine, &ev)
	if err != nil {
		t.Fatalf("failure event: %v", err)
	}
	acceptance, err := engine.Submit(ev, completedResultObservation(t, engine, &ev))
	return acceptance, err
}

func TestDispatchPromiseTracksExactExecutionFacts(t *testing.T) {
	t.Parallel()
	for _, observation := range []string{"unregistered", "registered", "reconciled", "uncertain", "not-created"} {
		t.Run(observation, func(t *testing.T) {
			cd, reg := productReviewDAGFixture(t, dagStep{name: "lane.a", deps: []string{"prep.parse"}})
			engine, _ := reviewEngine(t, cd, reg)
			lanes := issueReady(t, engine)
			if len(lanes) != 1 {
				t.Fatalf("single-lane fixture issued %d dispatches: %v", len(lanes), lanes)
			}
			lane := lanes[0]
			switch observation {
			case "registered":
				submitExecutionRegistration(t, engine, "started", lane)
			case "reconciled", "uncertain":
				submitUncertainExecution(t, engine, "start-unknown", lane, "original-start")
				if observation == "reconciled" {
					submitExecutionRegistration(t, engine, "original-worker", lane)
				}
			case "not-created":
				if _, err := engine.Submit(executionFailedEvent(t, engine, "not-created", lane, ""), fixtureObservation{}); err != nil {
					t.Fatal(err)
				}
			}
			if !slices.Contains(unsettledDispatchIDs(engine.LoadMustSucceed(t).State), lane) {
				t.Fatal("native execution evidence discharged the business obligation")
			}
			if observation == "not-created" {
				state := engine.LoadMustSucceed(t).State
				attempt, _ := state.AttemptForAction(lane)
				execution := executionForAction(t, state, lane)
				if len(attempt.Executions) != 1 || attempt.BusinessFailures != 0 || execution.Observed.Kind != ExecutionStartFailed || execution.Observed.Reason == "" || len(state.Results) != 0 {
					t.Fatal("definite creation failure lost its error or invented a business result/retry")
				}
			} else {
				accepted, err := submitFailureResult(t, engine, "failure-result", lane)
				if err != nil {
					t.Fatal(err)
				}
				state := engine.LoadMustSucceed(t).State
				registered := observation == "registered" || observation == "reconciled"
				if registered {
					if _, recorded := state.Results[lane]; !recorded || slices.Contains(unsettledDispatchIDs(state), lane) {
						t.Fatal("source-bound final result did not settle its original dispatch")
					}
				} else if accepted.Status != "STAGED" || !slices.Contains(unsettledDispatchIDs(state), lane) {
					t.Fatal("unregistered result escaped staging or lost its original obligation")
				}
			}
			assertSeriesCommitmentHeld(t, engine)
		})
	}
}

func TestUndefinedNativeObservationCannotAcquireCommitment(t *testing.T) {
	t.Parallel()
	_, _, ref := executionState(t)
	fact := executionFact(ref, "undefined-native-observation", "")
	if _, err := NewExecutionObservationEvent(fact); err == nil {
		t.Fatal("undefined native observation acquired execution authority")
	}
}

func TestReviewDispatchRemainsRecordableAcrossRegistrationOrders(t *testing.T) {
	t.Parallel()
	for _, receipt := range []string{"SPAWNED", "ATTACHED", "UNKNOWN"} {
		for _, failure := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/failure=%t", receipt, failure), func(t *testing.T) {
				cd, reg := productReviewDAGFixture(t,
					dagStep{name: "review.primary", deps: []string{"prep.parse"}},
					dagStep{name: "review.spare", deps: []string{"prep.parse"}},
				)
				engine, _ := reviewEngine(t, cd, reg)
				issued := issueReady(t, engine)
				if len(issued) != 1 {
					t.Fatalf("one owed review must issue exactly once: %v", issued)
				}
				action := issued[0]
				if slot := review.AuthorizationOfDispatch(engine.LoadMustSucceed(t).State.ReviewSeries.ProductReview, action); slot != "" {
					t.Fatalf("initial automatic review must not consume extra authorization: %s", slot)
				}
				if receipt == "SPAWNED" {
					submitExecutionRegistration(t, engine, "spawn-review", action)
				} else {
					submitUncertainExecution(t, engine, "spawn-review", action, "correlation-review")
				}
				if receipt == "ATTACHED" {
					submitExecutionRegistration(t, engine, "worker-review", action)
				}
				assertSeriesCommitmentHeld(t, engine)
				assertReviewIssuanceHeld(t, engine)
				if !slices.Contains(unsettledDispatchIDs(engine.LoadMustSucceed(t).State), action) {
					t.Fatal("the dispatch must retain its result obligation")
				}
				if failure {
					accepted, err := submitFailureResult(t, engine, "failed-review", action)
					if err != nil {
						t.Fatalf("terminal failure result: %v", err)
					}
					if receipt == "UNKNOWN" {
						if accepted.Status != "STAGED" {
							t.Fatal("unregistered failure result escaped staging")
						}
						submitExecutionRegistration(t, engine, "worker-review", action)
					}
					snap := engine.LoadMustSucceed(t)
					result, ok := snap.State.Results[action]
					if !ok || result.Outcome != OutcomeFail || result.Review != nil || result.PayloadDigest != "sha256:payload-failed-review" {
						t.Fatalf("failure evidence was not preserved: %+v", result)
					}
					if series := snap.State.ReviewSeries.ProductReview; series.Completed() != 0 || len(series.RawCandidates) != 0 || containsStep(snap.State.Completed, "review.primary") {
						t.Fatalf("execution failure must not complete a semantic review: %+v", series)
					}
					replacement := pendingActionID(t, engine)
					if replacement == action || len(snap.State.PendingActions()) != 1 {
						t.Fatalf("only the unsettled review obligation may be retried: %+v", snap.State.PendingActions())
					}
					if slot := review.AuthorizationOfDispatch(snap.State.ReviewSeries.ProductReview, replacement); slot != "" {
						t.Fatalf("retry under automatic capacity must not consume a slot: %s", slot)
					}
					submitVerifiedReviewResult(t, engine, "replacement-review", replacement, reviewEvidence(review.ProductReview, replacement, "", "PASS", "the owed review completed", nil))
					if _, err := submitFailureResult(t, engine, "different-failure", action); err == nil || rejectionCode(t, err) != CodeReceiptConflict {
						t.Fatalf("a distinct second result must conflict with the settled evidence: %v", err)
					}
				} else {

					if err := submitLateDispatchResult(t, engine, "late-review", action, blockingReviewEvidence(review.ProductReview, action, "late review findings")); err != nil {
						t.Fatalf("late review: %v", err)
					}
					if receipt == "UNKNOWN" {
						state := engine.LoadMustSucceed(t).State
						if result := state.StagedResults[executionForAction(t, state, action).ID]; result.PayloadDigest != "sha256:payload-late-review" || state.Results[action].ActionID != "" {
							t.Fatal("unregistered review result escaped staging or lost its original evidence")
						}
						assertSeriesCommitmentHeld(t, engine)
						assertReviewIssuanceHeld(t, engine)
						submitExecutionRegistration(t, engine, "worker-review", action)
					}
					if result := engine.LoadMustSucceed(t).State.Results[action]; result.Review == nil || result.PayloadDigest != "sha256:payload-late-review" {
						t.Fatalf("late evidence was not retained: %+v", result)
					}
					verifyCompleteFixtureReview(t, engine, action)
					assertReviewIssuanceHeld(t, engine)
				}
				snap := engine.LoadMustSucceed(t)
				if series := snap.State.ReviewSeries.ProductReview; series.Completed() != 1 || len(series.RawCandidates) != 1 {
					t.Fatalf("exactly one semantic result must count: %+v", series)
				}
				if slices.Contains(unsettledDispatchIDs(snap.State), action) {
					t.Fatal("recorded result did not settle its dispatch")
				}
				assertSeriesCommitmentHeld(t, engine)
			})
		}
	}
}

func TestReviewAuthorizationRemainsExclusiveUntilSettlement(t *testing.T) {
	t.Parallel()
	for _, attached := range []bool{false, true} {
		t.Run(fmt.Sprintf("attached=%t", attached), func(t *testing.T) {
			cd, reg := singleCarrierFixture(t)
			engine, dir := reviewEngine(t, cd, reg)
			exhaustProductReviewCapacity(t, engine)
			redoProductReview(t, engine, "authorized-review")
			askAndDecide(t, engine, ControlReviewRoundGrant, "grant-review", grantOptions(), "grant", &ReviewDecisionPayload{RoundGrant: &RoundGrantDecision{
				Action: review.ProductReview, Reason: "review the explicitly changed requirement",
			}})
			action := pendingActionID(t, engine)
			series := engine.LoadMustSucceed(t).State.ReviewSeries.ProductReview
			authorization := review.AuthorizationOfDispatch(series, action)
			if authorization == "" {
				t.Fatal("over-limit review has no authorization")
			}
			if attached {
				submitUncertainExecution(t, engine, "spawn-authorized", action, "correlation-authorized")
			} else {
				submitExecutionRegistration(t, engine, "spawn-authorized", action)
			}
			if attached {
				submitExecutionRegistration(t, engine, "worker-authorized", action)
			}
			assertSeriesCommitmentHeld(t, engine)
			assertReviewIssuanceHeld(t, engine)
			if err := askAndDecideRejecting(t, engine, dir, ControlReviewRoundGrant, "grant-occupied", grantOptions(), "grant", &ReviewDecisionPayload{RoundGrant: &RoundGrantDecision{
				Action: review.ProductReview, Reason: "another grant while the first is unsettled",
			}}); err == nil {
				t.Fatal("unconsumed authorization must prevent another grant")
			}
			revision := engine.LoadMustSucceed(t).State.RequirementRevision()
			evidence := reviewEvidenceAt(review.ProductReview, action, revision, "PASS", "late authorized review", advisoryFinding())
			evidence.AuthorizationID = authorization
			if err := submitLateDispatchResult(t, engine, "late-authorized", action, evidence); err != nil {
				t.Fatalf("late authorized result: %v", err)
			}
			verifyCompleteFixtureReview(t, engine, action)
			series = engine.LoadMustSucceed(t).State.ReviewSeries.ProductReview
			if series.Completed() != 4 || len(review.OccupiedAuthorizationIDs(series)) != 1 || !review.OccupiedAuthorizationIDs(series)[authorization] {
				t.Fatalf("recorded result must consume its original authorization: %+v", series)
			}
			redoProductReview(t, engine, "next-authorized-review")
			assertReviewIssuanceHeld(t, engine)
			askAndDecide(t, engine, ControlReviewRoundGrant, "grant-next-review", grantOptions(), "grant", &ReviewDecisionPayload{RoundGrant: &RoundGrantDecision{
				Action: review.ProductReview, Reason: "review the next explicitly changed requirement",
			}})
			next := pendingActionID(t, engine)
			series = engine.LoadMustSucceed(t).State.ReviewSeries.ProductReview
			nextAuthorization := review.AuthorizationOfDispatch(series, next)
			if nextAuthorization == "" || nextAuthorization == authorization {
				t.Fatalf("the next obligation must have its own authorization: %q", nextAuthorization)
			}
			revision = engine.LoadMustSucceed(t).State.RequirementRevision()
			evidence = reviewEvidenceAt(review.ProductReview, next, revision, "PASS", "next authorized result", nil)
			evidence.AuthorizationID = nextAuthorization
			submitVerifiedReviewResult(t, engine, "next-authorized-result", next, evidence)
			if series := engine.LoadMustSucceed(t).State.ReviewSeries.ProductReview; series.Completed() != 5 || len(review.OccupiedAuthorizationIDs(series)) != 2 {
				t.Fatalf("both distinct authorizations must be consumed: %+v", series)
			}
			assertSeriesCommitmentHeld(t, engine)
		})
	}
}

func TestQuarantinedReviewKeepsItsObligationThroughReplay(t *testing.T) {
	t.Parallel()
	for _, rejected := range []bool{false, true} {
		t.Run(fmt.Sprintf("rejected=%t", rejected), func(t *testing.T) {
			cd, reg := productReviewDAGFixture(t,
				dagStep{name: "review.primary", deps: []string{"prep.parse"}},
				dagStep{name: "review.spare", deps: []string{"prep.parse"}},
			)
			engine, _ := reviewEngine(t, cd, reg)
			action := issueReady(t, engine)[0]
			submitExecutionRegistration(t, engine, "spawn-quarantined", action)
			request, err := NewRequirementRequestEvent("request-quarantine", requirementPackageOf(nil), requirementOptions()...)
			if err != nil {
				t.Fatalf("request: %v", err)
			}
			if _, err := engine.Submit(request, userConfirmation()); err != nil {
				t.Fatalf("request submit: %v", err)
			}
			evidence := blockingReviewEvidence(review.ProductReview, action, "quarantined review")
			if rejected {
				evidence.Status = "INCOMPLETE"
			}
			event, err := NewReviewWorkerResultEvent("quarantined-review", action, testProvider, "sha256:quarantined-review", evidence)
			claimResultExecutionFixture(t, engine, &event)
			if err != nil {
				t.Fatalf("event: %v", err)
			}
			if acceptance, err := engine.Submit(event, userConfirmation()); err != nil || acceptance.Status != "QUARANTINED" {
				t.Fatalf("quarantine: %+v %v", acceptance, err)
			}
			observeCompletedExecution(t, engine, action)
			assertSeriesCommitmentHeld(t, engine)
			abortExistingAsk(t, engine, "request-quarantine")
			snap := engine.LoadMustSucceed(t)
			if len(snap.State.QuarantinedResults) != 0 {
				t.Fatal("replay did not consume quarantine")
			}
			if rejected {
				if record := snap.State.RejectedResults[action]; record.Status != "REJECTED_INVALID_RESULT" || record.Payload.PayloadDigest != "sha256:quarantined-review" || record.Payload.Review == nil {
					t.Fatalf("rejected replay did not retain evidence: %+v", record)
				}
				if _, recorded := snap.State.Results[action]; recorded {
					t.Fatal("rejected evidence must not settle the dispatch")
				}
				trail := false
				for _, record := range snap.State.RecoveryRecords {
					trail = trail || record.ActionID == action && strings.Contains(record.Detail, "REJECTED_INVALID_RESULT")
				}
				if !trail {
					t.Fatal("rejected replay has no recovery trail")
				}
				assertSeriesCommitmentHeld(t, engine)
				assertReviewIssuanceHeld(t, engine)
				action = pendingActionID(t, engine)
				submitExecutionRegistration(t, engine, "retry-review-spawn", action)
				if err := submitLateDispatchResult(t, engine, "admissible-review", action, blockingReviewEvidence(review.ProductReview, action, "verified replacement review")); err != nil {
					t.Fatalf("admissible late evidence: %v", err)
				}
			}
			verifyCompleteFixtureReview(t, engine, action)
			snap = engine.LoadMustSucceed(t)
			if result := snap.State.Results[action]; result.Review == nil || result.ActionID != action {
				t.Fatalf("accepted evidence did not settle the bound dispatch: %+v", result)
			}
			if series := snap.State.ReviewSeries.ProductReview; series.Completed() != 1 || len(series.RawCandidates) != 1 {
				t.Fatalf("replay must count exactly one valid review: %+v", series)
			}
			assertSeriesCommitmentHeld(t, engine)
			assertReviewIssuanceHeld(t, engine)
		})
	}
}

func TestStagedResultPairsAfterOriginalExecutionRegistration(t *testing.T) {
	t.Parallel()
	cd, reg := productReviewDAGFixture(t,
		dagStep{name: "review.primary", deps: []string{"prep.parse"}},
		dagStep{name: "review.spare", deps: []string{"prep.parse"}},
	)
	engine, _ := reviewEngine(t, cd, reg)
	action := issueReady(t, engine)[0]
	evidence := blockingReviewEvidence(review.ProductReview, action, "staged before the receipt")
	event, err := NewReviewWorkerResultEvent("staged-review", action, testProvider, "sha256:staged-review", evidence)
	claimResultExecutionFixture(t, engine, &event)
	if err != nil {
		t.Fatalf("staged event: %v", err)
	}
	if acceptance, err := engine.Submit(event, completedResultObservation(t, engine, &event, fixtureObservation{})); err != nil || acceptance.Status != "STAGED" {
		t.Fatalf("staging: %+v %v", acceptance, err)
	}
	submitUncertainExecution(t, engine, "spawn-staged", action, "correlation-staged")
	assertSeriesCommitmentHeld(t, engine)
	assertReviewIssuanceHeld(t, engine)
	submitExecutionRegistration(t, engine, "worker-staged", action)
	snap := engine.LoadMustSucceed(t)
	if _, staged := snap.State.StagedResults[executionForAction(t, snap.State, action).ID]; staged {
		t.Fatal("paired evidence must leave staging")
	}
	result := snap.State.Results[action]
	if result.PayloadDigest != "sha256:staged-review" || result.Review == nil || result.Review.DispatchID != action {
		t.Fatalf("attaching transaction did not preserve the paired evidence: %+v", result)
	}
	verifyCompleteFixtureReview(t, engine, action)
	snap = engine.LoadMustSucceed(t)
	if series := snap.State.ReviewSeries.ProductReview; series.Completed() != 1 || len(series.RawCandidates) != 1 {
		t.Fatalf("pairing must count one review: %+v", series)
	}
	assertSeriesCommitmentHeld(t, engine)
	assertReviewIssuanceHeld(t, engine)
}

func TestSuspendedReadinessPairingRetainsEvidenceAndResumesAfterCorrection(t *testing.T) {
	t.Parallel()
	cd, reg := reviewStepsFixture(t, "product.review", "start.readiness")
	engine, _ := reviewEngine(t, cd, reg)
	product := issueReady(t, engine)[0]
	submitVerifiedReviewResult(t, engine, "product-advisory", product, reviewEvidence(review.ProductReview, product, "", "FAIL", "advisory finding", []review.Finding{{Severity: "P2", Message: "a documented path needs correction"}}))
	settleFixtureFinding(t, engine, review.ProductReview, "initial-advisory-disposition", "DISMISS")
	readiness := pendingActionID(t, engine)
	event, err := NewReviewWorkerResultEvent("staged-readiness", readiness, testProvider, "sha256:staged-readiness", reviewEvidence(review.StartReadiness, readiness, "", "PASS", "readiness evidence", nil))
	claimResultExecutionFixture(t, engine, &event)
	if err != nil {
		t.Fatalf("staged event: %v", err)
	}
	if acceptance, err := engine.Submit(event, completedResultObservation(t, engine, &event, fixtureObservation{})); err != nil || acceptance.Status != "STAGED" {
		t.Fatalf("staging: %+v %v", acceptance, err)
	}
	series := engine.LoadMustSucceed(t).State.ReviewSeries.ProductReview
	candidate := series.RawCandidates[0]
	finding := candidate.Findings[0]
	upgrade := AskOption{ID: AskOptionID("RESEVERITIZE:" + finding.ID), Label: "reseverity"}
	askAndDecide(t, engine, ControlReviewFindingDecision, "upgrade-product", []AskOption{upgrade}, upgrade.ID, &ReviewDecisionPayload{Correction: &review.CorrectionInput{
		Action: review.ProductReview, DispatchID: candidate.DispatchID, RequirementRevision: candidate.RequirementRevision,
		ResultDigest: candidate.ResultDigest, FindingID: finding.ID, Decision: "RESEVERITIZE", Severity: "P1",
		Supersedes:        review.LatestDecisionID(series, candidate.ResultDigest, finding.ID),
		SeverityRationale: "the defect blocks the documented acceptance path", Reason: "user verified the wider impact", ExpectedEffectiveRevision: series.Effective.Revision,
	}})
	submitUncertainExecution(t, engine, "spawn-suspended", readiness, "correlation-suspended")
	submitExecutionRegistration(t, engine, "worker-suspended", readiness)
	snap := engine.LoadMustSucceed(t)
	if _, recorded := snap.State.Results[readiness]; recorded {
		t.Fatal("readiness must wait for the product conclusion")
	}
	if staged := snap.State.StagedResults[executionForAction(t, snap.State, readiness).ID]; staged.PayloadDigest != "sha256:staged-readiness" || staged.Review == nil {
		t.Fatalf("suspension lost the original evidence: %+v", staged)
	}
	trail := false
	for _, record := range snap.State.RecoveryRecords {
		trail = trail || record.ActionID == readiness && strings.Contains(record.Detail, "stays pending until the product-review conclusion re-passes")
	}
	if !trail {
		t.Fatal("suspended pairing has no recovery trail")
	}
	assertSeriesCommitmentHeld(t, engine)
	series = snap.State.ReviewSeries.ProductReview
	dismiss := AskOption{ID: AskOptionID("dismiss:" + finding.ID), Label: "dismiss"}
	askAndDecide(t, engine, ControlReviewFindingDecision, "dismiss-product", []AskOption{dismiss}, dismiss.ID, &ReviewDecisionPayload{Correction: &review.CorrectionInput{
		Action: review.ProductReview, DispatchID: candidate.DispatchID, RequirementRevision: candidate.RequirementRevision,
		ResultDigest: candidate.ResultDigest, FindingID: finding.ID, Decision: "DISMISS",
		Supersedes: review.LatestDecisionID(series, candidate.ResultDigest, finding.ID),
		Reason:     "the reported blocking impact was disproved", ExpectedEffectiveRevision: series.Effective.Revision,
	}})
	snap = engine.LoadMustSucceed(t)
	if _, staged := snap.State.StagedResults[executionForAction(t, snap.State, readiness).ID]; staged {
		t.Fatal("restored product conclusion must resume pairing")
	}
	if result := snap.State.Results[readiness]; result.PayloadDigest != "sha256:staged-readiness" || result.Review == nil {
		t.Fatalf("resumed pairing lost the original evidence: %+v", result)
	}
	verifyCompleteFixtureReview(t, engine, readiness)
	snap = engine.LoadMustSucceed(t)
	if series := snap.State.ReviewSeries.StartReadiness; series.Completed() != 1 || series.Effective.Status != "PASS" {
		t.Fatalf("readiness must finish once after product recovery: %+v", series)
	}
	assertSeriesCommitmentHeld(t, engine)
}
