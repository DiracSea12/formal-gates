package workflow

import (
	"bytes"
	"encoding/json"
	"fmt"
	"reflect"
	"slices"
	"testing"

	"formal-gates/internal/engine/definition"
	"formal-gates/internal/engine/qa"
	"formal-gates/internal/engine/review"
	"formal-gates/internal/settings"
)

func TestWorkBindingsCarryRoundIdentityOnlyForRoundBasedResponsibilities(t *testing.T) {
	binding := WorkBinding{Task: TaskKey{Node: "development", Step: "implement"}, RequirementRevision: "req", Generation: 1}
	unsigned, err := json.Marshal(binding)
	if err != nil {
		t.Fatal(err)
	}
	if bytes.Contains(unsigned, []byte("round")) {
		t.Fatal("a non-round responsibility carried round fields", string(unsigned))
	}
	binding.RoundExecution = review.RoundExecution{Revision: 2, Completed: 1}
	signed, err := json.Marshal(binding)
	if err != nil {
		t.Fatal(err)
	}
	var restored WorkBinding
	if err := json.Unmarshal(signed, &restored); err != nil || restored != binding || !bytes.Contains(signed, []byte(`"roundRevision":2`)) || !bytes.Contains(signed, []byte(`"roundsCompleted":1`)) {
		t.Fatal("signed binding lost its value-level round identity", string(signed), err)
	}
}

func TestLibraryRoundLimitsExtendAutomaticReviewThenRequireAuthorization(t *testing.T) {
	e, dir := canonicalReviewEngine(t)
	library := bindLibrary(t, e, settings.DefaultConfiguration())
	issueReady(t, e)
	action := pendingActionByStep(t, e, "review.worker")
	for round := 1; round <= 3; round++ {
		snapshot := e.LoadMustSucceed(t)
		submitVerifiedReviewResult(t, e, fmt.Sprintf("limit-result-%d", round), action,
			reviewEvidenceAt(review.ProductReview, action, snapshot.State.RequirementRevision(), "FAIL", "requirement needs correction", []review.Finding{{Severity: "P1", Message: "normal acceptance requirement is incomplete"}}))
		if round == 3 {
			redoProductReview(t, e, "limits-fourth")
			exhausted := e.LoadMustSucceed(t)
			var offer string
			for id, ask := range exhausted.State.PendingAsks {
				if ask.RoundGrant != nil && !ask.Resolved {
					offer = id
				}
			}
			if offer == "" {
				t.Fatal("default capacity exhaustion did not offer an additional round")
			}
			token, err := e.Freshness(RequestID(offer))
			if err != nil {
				t.Fatal(err)
			}
			library.value.RoundLimits = map[string]int{"product-review": 5, "tech-review": 1}
			decision, err := NewReviewDecideEvent("obsolete-round-grant", RequestID(offer), token, "grant", ReviewDecisionPayload{RoundGrant: &RoundGrantDecision{Action: review.ProductReview, Reason: "review corrected requirement"}})
			if err != nil {
				t.Fatal(err)
			}
			if _, err := e.Submit(decision, fixtureObservation{}); err == nil {
				t.Fatal("approving an obsolete offer did not recompute the saved limit")
			}
			if _, _, err := e.Drive(fixtureObservation{}); err != nil {
				t.Fatal(err)
			}
			extended := e.LoadMustSucceed(t)
			if !extended.State.PendingAsks[offer].Resolved {
				t.Fatal("obsolete grant offer blocked the new automatic capacity")
			}
			for fourth := 4; fourth <= 5; fourth++ {
				action = pendingActionByStep(t, e, "review.worker")
				snapshot = e.LoadMustSucceed(t)
				series := snapshot.State.ReviewSeries.ProductReview
				if review.AuthorizationOfDispatch(series, action) != "" || series.DispatchRounds[action].Completed != fourth-1 {
					t.Fatal("extended automatic round borrowed a user authorization")
				}
				submitVerifiedReviewResult(t, e, fmt.Sprintf("limit-result-%d", fourth), action,
					reviewEvidenceAt(review.ProductReview, action, snapshot.State.RequirementRevision(), "FAIL", "requirement needs correction", []review.Finding{{Severity: "P1", Message: "normal acceptance requirement is incomplete"}}))
				if fourth == 4 {
					redoProductReview(t, e, "limits-fifth")
				}
			}
			break
		}
		redoProductReview(t, e, fmt.Sprintf("limits-%d", round+1))
		action = pendingActionByStep(t, e, "review.worker")
	}
	library.value.RoundLimits["product-review"] = 1
	if _, _, err := e.Drive(fixtureObservation{}); err != nil {
		t.Fatal(err)
	}
	redoProductReview(t, e, "limits-sixth")
	snapshot := e.LoadMustSucceed(t)
	series := snapshot.State.ReviewSeries.ProductReview
	if series.Completed() != 5 || series.AutomaticLimit != 1 || len(series.LimitHistory) != 3 || len(series.Authorizations) != 0 || len(snapshot.State.PendingActions()) != 0 {
		t.Fatalf("lowered limit changed history or allowed a sixth automatic round: %+v", series)
	}
	if snapshot.State.ReviewSeries.StartReadiness.AutomaticLimit != 1 {
		t.Fatal("technical review ignored its independent configured value")
	}
	reopened, err := e.reopen(mustStore(t, dir))
	if err != nil {
		t.Fatal(err)
	}
	if err := review.Validate(snapshot.State.RunID, reopened.LoadMustSucceed(t).State.ReviewSeries); err != nil {
		t.Fatal("reopening rejudged historical rounds under the reduced limit", err)
	}
}

func TestConfiguredTechnicalReviewConsumesItsOwnAutomaticLimit(t *testing.T) {
	e, _ := canonicalReviewEngine(t)
	bindLibrary(t, e, settings.Configuration{RoundLimits: map[string]int{"product-review": 64, "tech-review": 1}})
	action := issueReady(t, e)[0]
	submitVerifiedReviewResult(t, e, "technical-product-pass", action, plannedReviewEvidence(review.ProductReview, action, "", "PASS", "clean", nil))
	action = pendingActionByStep(t, e, "review.readiness")
	submitVerifiedReviewResult(t, e, "technical-first", action, plannedReviewEvidence(review.StartReadiness, action, "", "FAIL", "technical acceptance needs correction", []review.Finding{{Severity: "P1", Category: "acceptance-entry", Message: "normal technical acceptance entry is missing"}}))
	finding, _, _ := latestReviewFinding(t, e, review.StartReadiness, "technical")
	snapshot := e.LoadMustSucceed(t)
	askAndDecideRequirement(t, e, "technical-redo", "proceed", &RequirementDecisionPayload{RequirementDecisionPackage: RequirementDecisionPackage{CandidateRevision: "technical-revised", DeltaDigest: "sha256:technical-delta", ImpactDigest: "sha256:technical-impact",
		Source: RequirementSourceReviewFindingP1, FindingDigests: []string{finding}, Classification: RequirementClassificationChanged, RedoStartReadiness: true},
		BaseRevision: snapshot.State.RequirementRevision(), Reason: "review corrected technical acceptance"})
	snapshot = e.LoadMustSucceed(t)
	if len(snapshot.State.PendingActions()) != 0 || snapshot.State.ReviewSeries.StartReadiness.RemainingAutomatic() != 0 || snapshot.State.ReviewSeries.ProductReview.RemainingAutomatic() != 63 {
		t.Fatal("technical review borrowed product review capacity")
	}
	found := false
	for _, ask := range snapshot.State.PendingAsks {
		found = found || !ask.Resolved && ask.RoundGrant != nil && ask.RoundGrant.Action == review.StartReadiness && ask.RoundGrant.AutomaticLimit == 1
	}
	if !found {
		t.Fatal("technical limit exhaustion did not produce its own grant offer")
	}
}

func TestResetRebuildsReviewSeriesWithAppliedLimits(t *testing.T) {
	e, _ := canonicalReviewEngine(t)
	bindLibrary(t, e, settings.Configuration{RoundLimits: map[string]int{"product-review": 1, "tech-review": 64}})
	request := requestEvent("round-limit-reset", ControlReset, AskOption{ID: "proceed", Label: "Reset run"})
	request = request.WithResetPreview(e.LoadMustSucceed(t).State.ResetPreview())
	if _, err := e.Submit(request, userConfirmation()); err != nil {
		t.Fatal(err)
	}
	token, err := e.Freshness(RequestID(request.ID))
	if err != nil {
		t.Fatal(err)
	}
	decision, err := NewDecideEvent("round-limit-reset-decision", RequestID(request.ID), token, "proceed")
	if err != nil {
		t.Fatal(err)
	}
	state := e.LoadMustSucceed(t).State
	decision.Decide.Reset = &ResetDecision{PreviewDigest: state.PendingAsks[string(request.ID)].Reset.Digest, Reason: "rebuild review obligations"}
	accepted, err := e.Submit(decision, userConfirmation())
	if err != nil {
		t.Fatal(err)
	}
	state = e.LoadMustSucceed(t).State
	if state.ReviewSeries.ProductReview.AutomaticLimit != 1 || state.ReviewSeries.StartReadiness.AutomaticLimit != 64 || !reflect.DeepEqual(state.ReviewSeries.ProductReview.LimitHistory, []review.LimitInterval{{Value: 1, Revision: accepted.Revision}}) || state.ReviewSeries.ProductReview.Completed() != 0 {
		t.Fatal("reset restored default limits instead of the applied configuration")
	}
}

func TestReviewRetryRetainsLimitAdmissionAfterDecrease(t *testing.T) {
	cd, reg := singleCarrierFixture(t)
	e, _ := reviewEngine(t, cd, reg)
	library := bindLibrary(t, e, settings.DefaultConfiguration())
	exhaustProductReviewCapacity(t, e)
	redoProductReview(t, e, "retry-fourth")
	library.value.RoundLimits = map[string]int{"product-review": 5}
	if _, _, err := e.Drive(fixtureObservation{}); err != nil {
		t.Fatal(err)
	}
	action := pendingActionID(t, e)
	snapshot := e.LoadMustSucceed(t)
	admission := snapshot.State.ReviewSeries.ProductReview.DispatchRounds[action]
	pending := snapshot.State.PendingActions()[action]
	library.value.RoundLimits["product-review"] = 1
	if _, _, err := e.Drive(fixtureObservation{}); err != nil {
		t.Fatal(err)
	}
	submitExecutionRegistration(t, e, "retry-source", action)
	event, err := NewWorkerResultEvent("retry-transient", action, testProvider, OutcomeRuntimeError, "sha256:transient", definition.FailureTransientEngine)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := e.Submit(event, completedResultObservation(t, e, &event)); err != nil {
		t.Fatal(err)
	}
	retry := pendingActionID(t, e)
	snapshot = e.LoadMustSucceed(t)
	if retry == action || snapshot.State.PendingActions()[retry].Task != pending.Task || snapshot.State.ReviewSeries.ProductReview.DispatchRounds[retry] != admission || snapshot.State.ReviewSeries.ProductReview.Issued != 4 {
		t.Fatal("transient retry acquired a new semantic round or a new limit")
	}
	submitVerifiedReviewResult(t, e, "retry-final-result", retry, reviewEvidenceAt(review.ProductReview, retry, snapshot.State.RequirementRevision(), "PASS", "corrected", nil))
	if got := e.LoadMustSucceed(t).State.ReviewSeries.ProductReview; got.Completed() != 4 || len(got.Authorizations) != 0 {
		t.Fatal("retry failed to consume its originally admitted automatic round")
	}
}

func TestReviewRoundAdmissionSurvivesLimitReductionAndRecovery(t *testing.T) {
	for _, authorized := range []bool{false, true} {
		t.Run(fmt.Sprintf("authorized=%t", authorized), func(t *testing.T) {
			cd, reg := singleCarrierFixture(t)
			e, dir := reviewEngine(t, cd, reg)
			library := bindLibrary(t, e, settings.DefaultConfiguration())
			exhaustProductReviewCapacity(t, e)
			redoProductReview(t, e, "inflight-fourth")
			if authorized {
				askAndDecide(t, e, ControlReviewRoundGrant, "inflight-grant", grantOptions(), "grant", &ReviewDecisionPayload{RoundGrant: &RoundGrantDecision{Action: review.ProductReview, Reason: "review corrected requirement"}})
			} else {
				library.value.RoundLimits = map[string]int{"product-review": 5}
				if _, _, err := e.Drive(fixtureObservation{}); err != nil {
					t.Fatal(err)
				}
			}
			action := pendingActionID(t, e)
			before := e.LoadMustSucceed(t)
			admission := before.State.ReviewSeries.ProductReview.DispatchRounds[action]
			authorization := review.AuthorizationOfDispatch(before.State.ReviewSeries.ProductReview, action)
			library.value.RoundLimits = map[string]int{"product-review": 1}
			if _, _, err := e.Drive(fixtureObservation{}); err != nil {
				t.Fatal(err)
			}
			observedStoppedWorker(t, e, action)
			replacementRef, _, err := e.ReserveExecution(action, "original-parent", fixtureObservation{})
			if err != nil {
				t.Fatal("could not reserve the replacement execution", err)
			}
			if replacementRef.AttemptID == "" {
				t.Fatal("replacement lost original attempt")
			}
			reopened, err := e.reopen(mustStore(t, dir))
			if err != nil {
				t.Fatal(err)
			}
			snapshot := reopened.LoadMustSucceed(t)
			replacement := action
			if snapshot.State.ReviewSeries.ProductReview.DispatchRounds[replacement] != admission || review.AuthorizationOfDispatch(snapshot.State.ReviewSeries.ProductReview, replacement) != authorization {
				t.Fatal("recovery or reopen changed the logical round's limit or authorization")
			}
			evidence := reviewEvidenceAt(review.ProductReview, replacement, snapshot.State.RequirementRevision(), "PASS", "corrected", nil)
			evidence.AuthorizationID = authorization
			submitVerifiedReviewResult(t, reopened, "recovered-limit-result", replacement, evidence)
			after := reopened.LoadMustSucceed(t).State.ReviewSeries.ProductReview
			if after.Completed() != 4 || after.AutomaticLimit != 1 || len(review.OccupiedAuthorizationIDs(after)) != map[bool]int{false: 0, true: 1}[authorized] {
				t.Fatal("reduced limit rejected or reassigned the recovered result")
			}
		})
	}
}

func TestCaseReviewLimitAppliesAtItsBoundaries(t *testing.T) {
	for _, limit := range []int{1, 2, 64} {
		t.Run(fmt.Sprint(limit), func(t *testing.T) {
			for _, test := range []struct{ rejections, disputes int }{{limit - 1, 0}, {limit, 1}} {
				s, set := caseReviewState(t, test.rejections)
				set.LimitHistory = []review.LimitInterval{{Value: limit, Revision: 1}}
				if disputes := s.caseDisputes(qa.ReviewBlackbox); len(disputes) != test.disputes {
					t.Fatalf("%d rejections under a limit of %d wait for %d judgments", test.rejections, limit, len(disputes))
				}
			}
			s, set := caseReviewState(t, limit)
			set.LimitHistory = []review.LimitInterval{{Value: limit, Revision: 1}}
			set.ReviewHistory = append(set.ReviewHistory, qa.CaseReviewEvidence{Manifest: set.Manifest, Review: s.Validation.Waves[0].Reviews[0]})
			if len(s.caseDisputes(qa.ReviewBlackbox)) != 0 {
				t.Fatal("an approval did not end the consecutive rejections")
			}
		})
	}
}

func TestCaseReviewLimitsAreIndependentAndMergeFollowsWhitebox(t *testing.T) {
	s, set := caseReviewState(t, 1)
	s.ReviewSeries = review.NewSetWithLimits(settings.DefaultRoundLimit, settings.DefaultRoundLimit, 0)
	configuration := settings.Configuration{RoundLimits: map[string]int{"qa-blackbox": 1, "qa-whitebox": 64}}
	s.AppliedConfigurations = []AppliedConfiguration{appliedAt(1, settings.CloneConfiguration(configuration))}
	set.LimitHistory = nil
	for _, mode := range []qa.ReviewKind{qa.ReviewWhitebox, qa.ReviewMerge} {
		other := *set
		s.Validation.Sets[mode] = &other
	}
	disputed := func(want ...qa.ReviewKind) {
		t.Helper()
		for _, mode := range []qa.ReviewKind{qa.ReviewBlackbox, qa.ReviewWhitebox, qa.ReviewMerge} {
			if got := len(s.caseDisputes(mode)) != 0; got != slices.Contains(want, mode) {
				t.Fatal("the round limit of a case set is not its own", mode, got)
			}
		}
	}
	s.applyRoundLimits(configuration, 1)
	disputed(qa.ReviewBlackbox)
	configuration.RoundLimits["qa-blackbox"] = 5
	s.applyRoundLimits(configuration, 3)
	disputed()
	configuration.RoundLimits["qa-whitebox"] = 1
	s.applyRoundLimits(configuration, 4)
	disputed(qa.ReviewWhitebox, qa.ReviewMerge)
}

func TestRepairLimitChangesRetireOnlyUnneededOffersAndRetainGrantedWork(t *testing.T) {
	e, s := guardRepairFixture(t)
	s.ReviewSeries = review.NewSetWithLimits(settings.DefaultRoundLimit, settings.DefaultRoundLimit, 0)
	wave := &s.Validation.Waves[0]
	wave.Counted = true
	configuration := settings.Configuration{RoundLimits: map[string]int{"repair": 1}}
	s.AppliedConfigurations = []AppliedConfiguration{appliedAt(1, settings.CloneConfiguration(configuration))}
	s.applyRoundLimits(configuration, 1)
	work := s.nextRepairWork()
	if work == nil || !s.repairRoundBlocked(work) {
		t.Fatal("one counted wave did not exhaust limit 1")
	}
	s.ensureValidationAsk(ValidationRequest{Kind: "REPAIR", Target: wave.ID}, 2)
	var askID string
	for id, ask := range s.PendingAsks {
		if ask.Validation != nil && ask.Validation.Kind == "REPAIR" {
			askID = id
		}
	}
	face := s.repairAskDetail(*s.PendingAsks[askID].Validation)
	if face.AutomaticLimit != 1 || face.WavesUsed != 1 || face.RemainingAutomatic != 0 {
		t.Fatal("repair authorization summary ignored the configured limit", face)
	}
	configuration.RoundLimits["repair"] = 5
	s.AppliedConfigurations = append(s.AppliedConfigurations, appliedAt(3, settings.CloneConfiguration(configuration)))
	s.applyRoundLimits(configuration, 3)
	s.reconcileValidationRemedyAsks(3, nil)
	if !s.PendingAsks[askID].Resolved || s.repairRoundBlocked(work) || s.repairAskDetail(ValidationRequest{Target: wave.ID}).RemainingAutomatic != 4 {
		t.Fatal("raised repair limit retained a blocking authorization request")
	}
	configuration.RoundLimits["repair"] = 1
	s.AppliedConfigurations = append(s.AppliedConfigurations, appliedAt(4, settings.CloneConfiguration(configuration)))
	s.applyRoundLimits(configuration, 4)
	s.Decisions[askID] = RecordedDecision{Choice: "approve"}
	if s.repairRoundBlocked(work) {
		t.Fatal("decreased repair limit revoked an exact existing grant")
	}
	binding := WorkBinding{Task: work.task, WaveID: wave.ID, RoundExecution: review.RoundExecution{Revision: 3, Completed: 1}}
	s.DispatchBindings["issued-repair"] = binding
	if err := s.verifyValidationRoundLimits(e.cfg.Definition); err != nil {
		t.Fatal("historical repair admission was checked against the latest limit", err)
	}
	delete(s.Decisions, askID)
	s.setPendingFixture("issued-repair", PendingAction{ActionID: "issued-repair", Task: work.task})
	if s.repairRoundBlocked(work) || s.DispatchBindings["issued-repair"] != binding {
		t.Fatal("limit reduction withdrew or rebound an admitted automatic repair")
	}
	s.removePendingFixture("issued-repair")
	binding.RoundExecution = review.RoundExecution{Revision: 4, Completed: 1}
	s.DispatchBindings["issued-repair"] = binding
	if err := s.verifyValidationRoundLimits(e.cfg.Definition); err == nil {
		t.Fatal("repair interval integrity discarded the missing-authorization check")
	}
}

func TestRepairAutomaticLimitsUseCountedWavesAtRangeBoundaries(t *testing.T) {
	for _, limit := range []int{1, 3, 64} {
		t.Run(fmt.Sprint(limit), func(t *testing.T) {
			_, s := guardRepairFixture(t)
			s.Validation.Waves[0].Counted = false
			for n := 0; n < limit-1; n++ {
				s.Validation.Waves = append(s.Validation.Waves, ValidationWave{ID: fmt.Sprintf("prior-%d", n), Counted: true})
			}
			s.applyRoundLimits(settings.Configuration{RoundLimits: map[string]int{"repair": limit}}, 1)
			work := s.nextRepairWork()
			if work == nil || s.repairRoundBlocked(work) || s.completedValidationWaves() != limit-1 {
				t.Fatal("repair stopped before the configured automatic limit")
			}
			s.Validation.Waves[0].Counted = true
			if !s.repairRoundBlocked(work) || s.completedValidationWaves() != limit {
				t.Fatal("repair ignored the configured counted-wave limit")
			}
			work.pureP2 = true
			if s.repairRoundBlocked(work) {
				t.Fatal("round configuration changed the existing pure-P2 authority")
			}
		})
	}
}
func TestRepairWaveGrantCoversInitialMembersAcrossLimitAndNodeChanges(t *testing.T) {
	e, s := guardRepairFixture(t)
	wave := &s.Validation.Waves[0]
	wave.LimitHistory = []review.LimitInterval{{Value: 3}, {Value: 1, Revision: 5}}
	wave.ExtraAuthorized = true
	plan := plannedReviewEvidence(review.StartReadiness, "plan", "", "PASS", "independent members", nil).GranularityReview
	second := plan.Batches[0]
	second.ID = "other-member"
	plan.Batches = append(plan.Batches, second)
	s.Results["repair-plan"] = WorkerResult{WorkerResultPayload: WorkerResultPayload{ActionID: "repair-plan", Outcome: OutcomePass, Validation: &ValidationResult{Binding: WorkBinding{Task: wave.Repair.Task, WaveID: wave.ID}, GranularityReview: plan}}}
	members := s.repairExecutions(wave)
	if len(members) != 2 {
		t.Fatal("fixture did not establish two independent repair members")
	}
	for n, member := range members {
		s.DispatchBindings[fmt.Sprintf("member-%d", n)] = WorkBinding{Task: member.task, WaveID: wave.ID, BatchID: member.batch.ID, PlanRequest: "repair-plan", RoundExecution: review.RoundExecution{Revision: 2, Completed: 3}}
	}
	s.FlowSelection = &FlowSelection{Disabled: []string{"repair"}}
	s.Validation.Sets[qa.ReviewBlackbox].LimitHistory = []review.LimitInterval{{Value: 3}}
	if err := s.verifyValidationRoundLimits(e.cfg.Definition); err != nil {
		t.Fatal("a historical wave grant was revoked for its initial batch members", err)
	}
	wave.ExtraAuthorized = false
	if err := s.verifyValidationRoundLimits(e.cfg.Definition); err == nil {
		t.Fatal("initial member integrity no longer requires the original wave grant")
	}
}

func TestResetArchivedRepairSignaturesDoNotBecomeCurrentWaveObligations(t *testing.T) {
	e, s := guardRepairFixture(t)
	wave := s.Validation.Waves[0]
	s.DispatchBindings["archived-repair"] = WorkBinding{Task: wave.Repair.Task, WaveID: wave.ID, RoundExecution: review.RoundExecution{Revision: 1}}
	s.DispatchIssueRevisions["archived-repair"] = 1
	s.Decisions["reset"] = RecordedDecision{Control: ControlReset, Choice: "proceed", Revision: 2, Reset: &ResetDecision{Applied: true}}
	s.Validation.Waves = nil
	s.Validation.Sets[qa.ReviewBlackbox].LimitHistory = []review.LimitInterval{{Value: 3}}
	if err := s.verifyValidationRoundLimits(e.cfg.Definition); err != nil {
		t.Fatal("retained reset evidence was mistaken for a live repair obligation", err)
	}
	delete(s.Decisions, "reset")
	if err := s.verifyValidationRoundLimits(e.cfg.Definition); err == nil {
		t.Fatal("a missing current wave was accepted without a reset archive boundary")
	}
}

// A user-initiated requirement change starts the redone review's rounds anew;
// only revisions made for review findings consume the automatic limit.
func TestUserInitiatedChangeRestartsTheReviewRoundLimit(t *testing.T) {
	t.Parallel()
	engine, _ := canonicalReviewEngine(t)
	action := issueReady(t, engine)[0]
	for round := 1; round <= 3; round++ {
		name := fmt.Sprintf("restart-%d", round)
		submitVerifiedReviewResult(t, engine, name, action, reviewEvidenceAt(review.ProductReview, action, engine.LoadMustSucceed(t).State.RequirementRevision(), "FAIL", "blocked", []review.Finding{{Severity: "P1", Message: "acceptance needs a requirement correction"}}))
		if round < 3 {
			redoProductReview(t, engine, name)
			action = pendingActionByStep(t, engine, "review.worker")
		}
	}
	if series := engine.LoadMustSucceed(t).State.ReviewSeries.ProductReview; series.RemainingAutomatic() != 0 {
		t.Fatalf("finding-driven revisions did not consume the automatic limit: %+v", series)
	}
	askAndDecideRequirement(t, engine, "restart-user-change", "proceed", &RequirementDecisionPayload{RequirementDecisionPackage: RequirementDecisionPackage{CandidateRevision: "rev-user-change",
		DeltaDigest: "sha256:delta-user-change", ImpactDigest: "sha256:impact-user-change",
		Source: RequirementSourceUserInitiated, Classification: RequirementClassificationChanged, RedoProductReview: true},
		BaseRevision: engine.LoadMustSucceed(t).State.RequirementRevision()})
	snapshot := engine.LoadMustSucceed(t)
	series := snapshot.State.ReviewSeries.ProductReview
	if series.Completed() != 3 || series.LimitedRounds() != 0 || series.RemainingAutomatic() != 3 || len(series.Authorizations) != 0 {
		t.Fatalf("the user's own change kept consuming the original rounds: %+v", series)
	}
	for _, ask := range snapshot.State.PendingAsks {
		if ask.RoundGrant != nil && !ask.Resolved {
			t.Fatal("the user's own change required an extra round grant")
		}
	}
	fresh := pendingActionByStep(t, engine, "review.worker")
	submitVerifiedReviewResult(t, engine, "restart-fresh", fresh, reviewEvidenceAt(review.ProductReview, fresh, snapshot.State.RequirementRevision(), "PASS", "changed requirement is complete", nil))
	if series := engine.LoadMustSucceed(t).State.ReviewSeries.ProductReview; series.Completed() != 4 || series.LimitedRounds() != 1 || len(review.OccupiedAuthorizationIDs(series)) != 0 {
		t.Fatalf("the fresh round after the user's change = %+v", series)
	}
}

func TestUserInitiatedTechnicalChangeRestartsOnlyAffectedReviewRounds(t *testing.T) {
	t.Parallel()
	for _, classification := range []string{RequirementClassificationChanged, RequirementClassificationPreserved} {
		t.Run(classification, func(t *testing.T) {
			engine, dir := canonicalReviewEngine(t)
			bindLibrary(t, engine, settings.Configuration{RoundLimits: map[string]int{"product-review": 3, "tech-review": 1}})
			product := issueReady(t, engine)[0]
			submitVerifiedReviewResult(t, engine, "technical-product", product, plannedReviewEvidence(review.ProductReview, product, "", "PASS", "complete", nil))
			technical := pendingActionByStep(t, engine, "review.readiness")
			submitVerifiedReviewResult(t, engine, "technical-blocked", technical, plannedReviewEvidence(review.StartReadiness, technical, "", "FAIL", "acceptance entry needs correction", []review.Finding{{Severity: "P1", Category: "acceptance-entry", Message: "normal technical acceptance entry is missing"}}))
			finding, _, _ := latestReviewFinding(t, engine, review.StartReadiness, "technical-finding")
			askAndDecideRequirement(t, engine, "technical-finding-change", "proceed", &RequirementDecisionPayload{RequirementDecisionPackage: RequirementDecisionPackage{CandidateRevision: "technical-corrected",
				DeltaDigest: "sha256:technical-correction", ImpactDigest: "sha256:technical-correction-impact",
				Source: RequirementSourceReviewFindingP1, FindingDigests: []string{finding}, Classification: RequirementClassificationChanged, RedoStartReadiness: true},
				BaseRevision: engine.LoadMustSucceed(t).State.RequirementRevision()})
			before := engine.LoadMustSucceed(t).State
			if before.ReviewSeries.StartReadiness.LimitedRounds() != 1 || before.ReviewSeries.StartReadiness.RemainingAutomatic() != 0 {
				t.Fatal("a finding-driven correction restarted technical review capacity")
			}
			askAndDecideRequirement(t, engine, "technical-user-change", "proceed", &RequirementDecisionPayload{RequirementDecisionPackage: RequirementDecisionPackage{CandidateRevision: "technical-expanded",
				DeltaDigest: "sha256:technical-expansion", ImpactDigest: "sha256:technical-expansion-impact",
				Source: RequirementSourceUserInitiated, Classification: classification, RedoStartReadiness: true},
				BaseRevision: before.RequirementRevision()})
			after := engine.LoadMustSucceed(t).State
			series := after.ReviewSeries.StartReadiness
			if series.Completed() != 1 || series.LimitedRounds() != 0 || series.RemainingAutomatic() != 1 || series.RoundEpoch == 0 || len(series.Authorizations) != 0 {
				t.Fatalf("user change did not restart only the technical review budget: %+v", series)
			}
			if !reflect.DeepEqual(before.ReviewSeries.ProductReview, after.ReviewSeries.ProductReview) || before.DispatchBindings[technical] != after.DispatchBindings[technical] {
				t.Fatal("technical budget restart changed the product review or original task binding")
			}
			for _, ask := range after.PendingAsks {
				if ask.RoundGrant != nil && !ask.Resolved {
					t.Fatal("user change left an extra round authorization pending")
				}
			}
			fresh := pendingActionByStep(t, engine, "review.readiness")
			reopened, err := engine.reopen(mustStore(t, dir))
			if err != nil {
				t.Fatal(err)
			}
			if restored := reopened.LoadMustSucceed(t).State; !reflect.DeepEqual(after.ReviewSeries, restored.ReviewSeries) || after.DispatchBindings[fresh] != restored.DispatchBindings[fresh] {
				t.Fatal("reopening changed the review budget or current task identity")
			}
			submitVerifiedReviewResult(t, reopened, "technical-expanded-pass", fresh, plannedReviewEvidenceAt(review.StartReadiness, fresh, after.RequirementRevision(), "PASS", "expanded scope is ready", nil))
			series = reopened.LoadMustSucceed(t).State.ReviewSeries.StartReadiness
			if series.Completed() != 2 || series.LimitedRounds() != 1 || len(review.OccupiedAuthorizationIDs(series)) != 0 {
				t.Fatalf("fresh technical review did not consume its own automatic round: %+v", series)
			}
		})
	}
}
