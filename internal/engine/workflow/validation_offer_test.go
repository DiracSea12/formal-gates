package workflow

import (
	"encoding/json"
	"reflect"
	"slices"
	"testing"

	"formal-gates/internal/engine/persistence"
	developmentplan "formal-gates/internal/engine/plan"
	"formal-gates/internal/engine/qa"
)

func TestQAReopenRetiresTheStoppedCarriedExecution(t *testing.T) {
	engine, state, task := guardPipelineFixture(t)
	set := state.Validation.Sets[qa.ReviewBlackbox]
	set.Manifest.Cases = []qa.AcceptanceCase{{CaseID: "normal"}}
	previous := &state.Validation.Waves[0]
	current := *previous
	current.ID = "current-wave"
	current.Targets = make(map[string]*ValidationTarget, len(previous.Targets))
	for id, target := range previous.Targets {
		copy := *target
		current.Targets[id] = &copy
	}
	current.target(task.String()).Status = OutcomeRuntimeError
	previous.Status = validationInvalidated
	state.Validation.Waves = append(state.Validation.Waves, current)
	attempt, _ := state.CurrentAttempt(task)
	attempt.Work.RequirementRevision = state.Validation.RequirementRevision
	attempt.BusinessFailures = attempt.MaxAttempts
	state.setAttemptFixture(task, attempt, true)
	state.DispatchBindings[attempt.ActionID] = *attempt.Work
	if err := engine.refreshGuardBudget(state); err != nil {
		t.Fatal(err)
	}

	const revision = 1
	const reopenID = "reopen-cases"
	if pendingStop(t, engine, state) == nil || attempt.Work.WaveID == current.ID {
		t.Fatal("the exhausted carried execution does not await a judgment")
	}
	request, err := engine.acceptValidationRequest(state, &ValidationRequest{Kind: validationRequestThaw, Mode: qa.ReviewBlackbox, Category: "CASE_EXECUTABILITY", AffectedCases: []string{"normal"}, Target: current.ID, Binding: WorkBinding{WaveID: current.ID}}, revision)
	if err != nil {
		t.Fatal(err)
	}
	if request.QAReopenImpact().WaveID != current.ID {
		t.Fatal("the open QA scope did not identify the wave it reopens")
	}
	_, options := state.validationOffer(*request)
	state.PendingAsks[reopenID] = PendingAsk{RequestID: reopenID, Control: ControlValidation, Validation: request, Options: options}
	state.PendingAsks["independent-abort"] = PendingAsk{RequestID: "independent-abort", Control: ControlAbort, Options: []AskOption{{ID: "abort", Label: "Abort"}, {ID: "decline", Label: "Continue"}}}

	dir := t.TempDir()
	store := mustStoreAt(t, dir)
	input := userConfirmation()
	fingerprint, _ := (Facts{}).Digest()
	if _, err := store.Save(persistence.Transaction{ExpectedFingerprint: fingerprint, CollectFingerprint: input.Fingerprint, Content: state}); err != nil {
		t.Fatal(err)
	}
	reopened, err := newFixtureEngine(mustStoreAt(t, dir), engine.cfg)
	if err != nil {
		t.Fatal(err)
	}
	thawToken, err := reopened.Freshness(reopenID)
	if err != nil {
		t.Fatal(err)
	}
	approve, err := NewDecideEvent("approve-reopen", reopenID, thawToken, "approve")
	if err != nil {
		t.Fatal(err)
	}
	approve.Decide.Validation = &ValidationDecision{StateRevision: revision, Digest: request.Digest}
	if _, err := reopened.Submit(approve, input); err != nil {
		t.Fatal("the standalone approval did not reopen the cases", err)
	}
	after := reopened.LoadMustSucceed(t).State
	if stop := after.PendingAdjudication(engine.cfg.Definition); stop != nil || after.Attempts[attempt.ID].MaxAttempts != attempt.MaxAttempts {
		t.Fatal("the reopened cases left their stopped execution to be judged", stop)
	}
	if _, err := reopened.Freshness("independent-abort"); err != nil {
		t.Fatal("reopening QA settled an independent pending decision", err)
	}
}

func TestQAReopenOfferBindsAffectedWork(t *testing.T) {
	_, state, _ := guardPipelineFixture(t)
	request := ValidationRequest{Kind: validationRequestThaw, Mode: qa.ReviewBlackbox, AffectedCases: []string{"case"}}
	state.Guard = &GuardBudget{RequestAllowance: 20, RetryAllowance: 40, TotalAllowance: 60, BudgetBasisDigest: "budget", UsedRequests: 1}
	state.Validation.Sets[qa.ReviewWhitebox] = &CaseSet{Status: validationReview}
	state.Validation.Waves = append(state.Validation.Waves, ValidationWave{ID: "current", Status: validationCollecting})
	original := state.describeValidation(request).Digest
	state.Guard.UsedRequests++
	state.Validation.Sets[qa.ReviewWhitebox].Status = validationFrozen
	state.Validation.Waves[0].Status = validationInvalidated
	if next := state.describeValidation(request).Digest; next != original {
		t.Fatal("reopen offer changed with unrelated usage or QA results")
	}
	state.currentValidationWave().ID = "replacement"
	if next := state.describeValidation(request).Digest; next == original {
		t.Fatal("reopen offer stayed the same after the affected wave changed")
	}
}

// Every question that can end the run or leave its work stopped offers that
// choice under the same name.
func TestQuestionsShareTheNamesOfEndingAndStoppingWork(t *testing.T) {
	t.Parallel()
	state := &State{PendingAsks: map[string]PendingAsk{}, Validation: &Validation{Sets: map[qa.ReviewKind]*CaseSet{}}}
	state.recordExecutionRecovery(RecoveryRecord{ActionID: "interrupted", Action: RecoveryAsk, Revision: 1}, ExecutionRef{})
	recovery := state.PendingAsks[recoveryRequestID("interrupted", 1)].Options
	_, retry := state.validationOffer(ValidationRequest{Kind: validationRequestRetry, Target: "exhausted"})
	budget := state.dispatchBudgetOptions()
	for question, options := range map[string][]AskOption{"recovery": recovery, "retry": retry, "budget": budget} {
		if !slices.Contains(options, AskOption{ID: "abort", Label: "终止流程"}) {
			t.Errorf("%s offers %+v", question, options)
		}
	}
	if retry[len(retry)-1] != (AskOption{ID: "decline", Label: "保留当前阻塞"}) || !slices.Contains(budget, AskOption{ID: "skip", Label: "保留当前阻塞"}) {
		t.Errorf("stopped work is kept under different names: %+v, %+v", retry, budget)
	}
}

// An unchanged obligation retains one offer while its current revision advances.
// Changed decision content supersedes the offer without consuming authorization.
func TestValidationOffersRemainAvailableUntilUserDecision(t *testing.T) {
	t.Parallel()
	for _, kind := range []string{"RETRY", "REPAIR", "QA_RETRY", "VALIDATION_DETAIL_DISPOSITION", "THAW", "QA_ARTIFACT_REPAIR", "DISPOSE", KindDispatchBudgetDisposition} {
		t.Run(kind, func(t *testing.T) {
			s := &State{PendingAsks: map[string]PendingAsk{}, Decisions: map[string]RecordedDecision{}, Validation: &Validation{Sets: map[qa.ReviewKind]*CaseSet{}}}
			request := ValidationRequest{Kind: kind, Target: "obligation", Mode: qa.ReviewBlackbox}
			if kind == validationRequestRetry {
				cleanup := HostActionIntent{ActionID: request.Target, Correlation: "cleanup", Adapter: &AdapterHostAction{Operation: "op.cleanup"}}
				s.PendingHostActions = map[string]HostActionIntent{request.Target: cleanup}
				s.HostActionFailures = map[string][]HostActionReceipt{request.Target: {{ActionID: request.Target, AdapterOperation: "op.cleanup", Correlation: "cleanup", Reason: "worktree is in use"}}}
			}
			if kind == "REPAIR" || kind == "QA_RETRY" || kind == validationRequestValidationDetailDisposition {
				_, s = guardRepairFixture(t)
				exhaustRepairRounds(s)
				request.Target = s.Validation.Waves[0].ID
				request.Binding.WaveID = request.Target
			}
			if kind == validationRequestValidationDetailDisposition {
				request.Remedies = []string{validationRepair, "DISMISS"}
				request.Obligations = s.validationObligations(s.currentValidationWave())
			}
			decisions := digestOfCanonical(s.Decisions)
			if !s.ensureValidationAsk(request, 1) {
				t.Fatal("initial offer not created")
			}
			var original string
			for id := range s.PendingAsks {
				original = id
			}
			for _, revision := range []uint64{3, 5} {
				if s.ensureValidationAsk(request, revision) {
					t.Fatal("revision alone replaced the obligation's offer")
				}
				rebindValidationAsks(s, revision, nil)
				ask := s.PendingAsks[original]
				if len(s.PendingAsks) != 1 || ask.Resolved || ask.Validation.StateRevision != revision {
					t.Fatalf("current offer lost identity or revision: %+v", ask)
				}
				if digestOfCanonical(s.Decisions) != decisions {
					t.Fatal("revision advance changed user authorization")
				}
				if s.describeValidation(*ask.Validation).Digest != ask.Validation.Digest {
					t.Fatal("current revision retained a different decision basis")
				}
			}
			request.Category = "CASE_EXECUTABILITY"
			if !s.ensureValidationAsk(request, 6) {
				t.Fatal("changed decision content did not create a fresh offer")
			}
			if !s.PendingAsks[original].Resolved {
				t.Fatal("changed content left the replaced offer pending")
			}
			pending := 0
			for id, ask := range s.PendingAsks {
				if ask.Resolved {
					continue
				}
				pending++
				wantRequestDigest := digestOfCanonical(ask)
				ask.Resolved = true
				s.PendingAsks[id] = ask
				decision := RecordedDecision{RequestID: id, Control: ControlValidation, Choice: "decline", Revision: 7}
				if kind == validationRequestValidationDetailDisposition {
					if len(ask.Options) != 1 || ask.Options[0].ID != "approve" {
						t.Fatal("a disposition accepts only a remedy", ask.Options)
					}
					decision.Choice = "approve"
					decision.Validation = &ValidationDecision{Remedy: "DISMISS"}
				}
				s.Decisions[id] = decision
				if s.requestDigest(id) != wantRequestDigest {
					t.Fatal("settlement changed the generated offer evidence")
				}
				beforeAsk, beforeDecision := digestOfCanonical(s.PendingAsks[id]), digestOfCanonical(s.Decisions[id])
				rebindValidationAsks(s, 8, nil)
				if beforeAsk != digestOfCanonical(s.PendingAsks[id]) || beforeDecision != digestOfCanonical(s.Decisions[id]) || s.requestDigest(id) != wantRequestDigest {
					t.Fatal("commit binding rewrote resolved evidence")
				}
			}
			if pending != 1 {
				t.Fatalf("pending offers=%d, want one", pending)
			}
			if kind == validationRequestValidationDetailDisposition {
				if s.PendingValidationDisposition(nil) != nil || len(s.validationObligations(s.currentValidationWave())) != 0 {
					t.Fatal("dismissed obligation still needs disposition")
				}
			} else if s.ensureValidationAsk(request, 9) {
				t.Fatal("real user decision was treated as display supersession")
			}
		})
	}
}

func TestQARetryReprojectsPendingAskWithoutObligations(t *testing.T) {
	t.Parallel()
	for _, seam := range []string{"advance", "rebind"} {
		t.Run(seam, func(t *testing.T) {
			_, state, qa := guardPipelineFixture(t)
			wave := state.currentValidationWave()
			request := ValidationRequest{
				Kind: validationRequestQARetry, Target: wave.ID, StateRevision: 7,
				Binding: WorkBinding{WaveID: wave.ID, Candidate: wave.Candidate.Identity, RequirementRevision: wave.RequirementRevision, Generation: wave.Generation, RouteScope: wave.RouteDigest},
			}
			request = state.describeValidation(request)
			original := PendingAsk{RequestID: "qa-retry-request", Control: ControlValidation, Validation: &request, Options: []AskOption{
				{ID: "approve", Label: "重试所选质量检查"}, {ID: "decline", Label: "保留当前阻塞"},
			}}
			state.PendingAsks[original.RequestID] = original
			before := digestOfCanonical(state.Decisions)
			body, err := json.Marshal(state)
			if err != nil {
				t.Fatal(err)
			}
			var reopened State
			if err := json.Unmarshal(body, &reopened); err != nil {
				t.Fatal(err)
			}
			if seam == "advance" {
				if !reopened.reconcileValidationRemedyAsks(8, nil) {
					t.Fatal("eligible QA was not projected when resuming the pending request")
				}
			} else {
				rebindValidationAsks(&reopened, 8, nil)
			}
			retired := reopened.PendingAsks[original.RequestID]
			if !retired.Resolved || before != digestOfCanonical(reopened.Decisions) {
				t.Fatal("refresh did not retire the empty request without making a decision")
			}
			retired.Resolved = false
			if !reflect.DeepEqual(retired, original) {
				t.Fatal("refresh rewrote original request evidence")
			}
			pending := 0
			for _, ask := range reopened.PendingAsks {
				if ask.Resolved {
					continue
				}
				pending++
				if !reflect.DeepEqual(ask.Options, original.Options) || !reflect.DeepEqual(ask.Validation.Obligations, []string{qa.String()}) || ask.Validation.Binding != request.Binding || ask.Validation.StateRevision != 8 || ask.Validation.Digest == request.Digest || ask.Validation.Digest != reopened.describeValidation(*ask.Validation).Digest {
					t.Fatal("replacement did not bind the original candidate and numbered QA to the new authorized basis")
				}
			}
			if pending != 1 || reopened.reconcileValidationRemedyAsks(9, nil) {
				t.Fatal("the same obligations did not retain exactly one pending request")
			}
		})
	}
}

func TestRepairChoicesRefreshAtBothCommitSeams(t *testing.T) {
	t.Parallel()
	for _, seam := range []string{"advance", "rebind"} {
		t.Run(seam, func(t *testing.T) {
			_, state := guardRepairFixture(t)
			exhaustRepairRounds(state)
			source := state.Validation.Waves[0]
			state.ensureValidationAsk(ValidationRequest{Kind: "REPAIR", Target: source.ID}, 7)
			var prior PendingAsk
			for _, ask := range state.PendingAsks {
				if ask.Validation != nil && !ask.Resolved {
					prior = ask
				}
			}
			if !prior.hasOption("retry_qa") || !prior.hasOption("waive") {
				t.Fatal("real repair fixture lacks legal original choices")
			}
			projection := source
			projection.ID = "wave-full-validation"
			projection.Scope = qa.ScopeFull
			if source.Scope == projection.Scope {
				projection.Scope = qa.ScopeAffected
			}
			projection.Status, projection.Repair = "COLLECTING", nil
			state.Validation.Waves = append(state.Validation.Waves, projection)
			decisions := digestOfCanonical(state.Decisions)
			if seam == "advance" {
				if !state.reconcileValidationRemedyAsks(8, nil) {
					t.Fatal("eligibility change did not count as business advancement")
				}
			} else {
				rebindValidationAsks(state, 8, nil)
			}
			retired := state.PendingAsks[prior.RequestID]
			if !retired.Resolved {
				t.Fatal("ineligible source QA choice received another fresh binding")
			}
			retired.Resolved = false
			if !reflect.DeepEqual(retired, prior) || digestOfCanonical(state.Decisions) != decisions {
				t.Fatal("choice replacement rewrote request or decision evidence")
			}
			pending := 0
			for _, ask := range state.PendingAsks {
				if ask.Resolved {
					continue
				}
				pending++
				if ask.hasOption("retry_qa") || !ask.hasOption("approve") || !ask.hasOption("waive") {
					t.Fatal("replacement choices disagree with actual source eligibility")
				}
				if state.describeValidation(*ask.Validation).Digest != ask.Validation.Digest {
					t.Fatal("replacement has a different complete decision basis")
				}
			}
			if pending != 1 {
				t.Fatal("choice replacement did not keep exactly one owner")
			}
		})
	}
}

func TestValidationDecisionCreatesRequirementRequestEvidence(t *testing.T) {
	t.Parallel()
	engine, state := guardRepairFixture(t)
	exhaustRepairRounds(state)
	wave := state.currentValidationWave()
	if !state.ensureValidationAsk(ValidationRequest{Kind: validationRepair, Target: wave.ID, Binding: WorkBinding{WaveID: wave.ID}}, 7) {
		t.Fatal("the exhausted repair was not offered")
	}
	var ask PendingAsk
	for _, current := range state.PendingAsks {
		if current.Validation != nil && !current.Resolved {
			ask = current
		}
	}
	if !ask.hasOption("requirement") {
		t.Fatal("validation offer does not permit requirement revision")
	}
	decision := &DecidePayload{Request: RequestID(ask.RequestID), Choice: "requirement", Validation: &ValidationDecision{Digest: ask.Validation.Digest, StateRevision: 7, Reason: "Clarify the requirement before another review"}}
	if err := engine.acceptValidationDecision(state, ask, decision, 8); err != nil {
		t.Fatal(err)
	}
	requestID := "requirement:" + ask.Validation.Target + ":8"
	offer := state.PendingAsks[requestID]
	if offer.RequestID != requestID || offer.Control != ControlRequestRequirementChange || offer.BaseRevision != state.RequirementRevision() || offer.BaseGeneration != state.requirementGeneration() || !offer.hasOption("proceed") || !offer.hasOption("abort") {
		t.Fatalf("generated requirement offer = %+v", offer)
	}
	if _, external := state.Events[requestID]; external || state.requestDigest(requestID) != digestOfCanonical(offer) {
		t.Fatal("generated requirement request lost its complete offer evidence")
	}
}

func TestRepairAskHistoryRetainsOriginalEvidence(t *testing.T) {
	t.Parallel()
	s, _, task := developmentCheckState(t)
	result := s.Results["edit-action"]
	result.Validation.Binding.WaveID = "historical-wave"
	s.Results[result.ActionID] = result
	s.DispatchBindings[result.ActionID] = result.Validation.Binding
	addDevelopmentSource(t, s)
	parameters, ready := s.nextCheckParameters(result.ActionID)
	if !ready {
		t.Fatal("original check is not ready")
	}
	addCheckReceipt(t, s, parameters, 7)
	qaWork := TaskKey{Node: "validation", Step: "qa", Scope: "carried"}
	gate := TaskKey{Node: "validation", Step: "gate", Scope: "repair"}
	carried := WorkerResult{WorkerResultPayload: WorkerResultPayload{ActionID: "qa-original", Outcome: OutcomePass, Validation: &ValidationResult{Binding: WorkBinding{Task: qaWork, WaveID: "physical-source", Generation: 0}, Status: "PASS"}}, Digest: "original-qa-digest"}
	gateResult := WorkerResult{WorkerResultPayload: WorkerResultPayload{ActionID: "gate-original", Outcome: OutcomeRuntimeError, Validation: &ValidationResult{Binding: WorkBinding{Task: gate, WaveID: "historical-wave", Generation: 1}, Status: "RUNTIME_ERROR"}}}
	s.Results[carried.ActionID], s.Results[gateResult.ActionID] = carried, gateResult
	wave := ValidationWave{
		ID: "historical-wave", RequirementRevision: "req", Generation: 1, Status: "INVALIDATED", Scope: qa.ScopeAffected,
		Candidate: qa.ValidationCandidate{Identity: "original-candidate", Digest: "original-content"},
		Targets:   map[string]*ValidationTarget{qaWork.String(): {Task: qaWork, Kind: "QA", Mode: qa.ReviewBlackbox, Status: "PASS", ResultAction: carried.ActionID, RequiredCases: []string{"normal"}}},
		Repair:    &ValidationRepair{Task: task, Problems: []string{"original-problem"}, Targets: map[string]*ValidationTarget{gate.String(): {Task: gate, Kind: "GATE", Gate: "quality", Status: "AUTHORIZED_SKIP", ResultAction: gateResult.ActionID}}},
	}
	s.Validation.Generation = 9
	s.Validation.RequirementRevision = "current-requirement"
	s.Validation.Waves = []ValidationWave{wave}
	before, err := json.Marshal(s)
	if err != nil {
		t.Fatal(err)
	}
	history := s.repairHistory(&s.Validation.Waves[0])
	if history.Wave != wave.ID || history.Candidate != wave.Candidate || history.RequirementRevision != "req" || history.Generation != 1 || history.Status != "INVALIDATED" || history.Counted || history.WaveScope != "AFFECTED" {
		t.Fatalf("historical metadata changed: %+v", history)
	}
	if len(history.Targets) != 2 || history.Targets[0].Task != gate.String() || history.Targets[0].Status != "AUTHORIZED_SKIP" || !reflect.DeepEqual(history.Targets[1].RequiredCases, []string{"normal"}) {
		t.Fatalf("original targets or repair gate lost: %+v", history.Targets)
	}
	if !reflect.DeepEqual(history.Results, []WorkerResult{result, gateResult, carried}) {
		t.Fatalf("original result identities, bindings, or outcomes changed: %+v", history.Results)
	}
	fact, exists := s.checkReceipt(result.ActionID, parameters.Check.ID, nil)
	if !exists || len(history.Checks) != 1 || !reflect.DeepEqual(history.Checks[0], fact.Evidence) || history.Checks[0].ExitCode != 7 || history.Checks[0].SourceIdentity != parameters.SourceIdentity || history.Checks[0].Stdout.SHA256 != "out" || history.Checks[0].Stderr.SHA256 != "err" {
		t.Fatalf("actual failed check source/exit/streams changed: %+v", history.Checks)
	}
	if !reflect.DeepEqual(history, s.repairHistory(&s.Validation.Waves[0])) {
		t.Fatal("historical map iteration changed presentation order")
	}
	after, err := json.Marshal(s)
	if err != nil || !reflect.DeepEqual(before, after) {
		t.Fatal("history projection changed its original state")
	}
}

func TestRepairAskHistoryIdentifiesTheQuestion(t *testing.T) {
	t.Parallel()
	_, s := guardRepairFixture(t)
	exhaustRepairRounds(s)
	current := s.Validation.Waves[0]
	prior := ValidationWave{ID: "older-wave", RequirementRevision: "older-requirement", Generation: 0, Status: "INVALIDATED", Candidate: qa.ValidationCandidate{Identity: "older-candidate", Digest: "older-content"}}
	later := prior
	later.ID = "second-wave"
	later.Candidate.Identity = "second-candidate"
	s.Validation.Waves = []ValidationWave{prior, later, current}
	if !s.ensureValidationAsk(ValidationRequest{Kind: "REPAIR", Target: current.ID}, 7) {
		t.Fatal("current repair offer not created")
	}
	var ask PendingAsk
	for _, offer := range s.PendingAsks {
		if offer.Validation != nil && offer.Validation.Kind == "REPAIR" && !offer.Resolved {
			ask = offer
		}
	}
	var summary struct{ Detail repairAskFace }
	if err := json.Unmarshal(ask.Validation.Summary, &summary); err != nil {
		t.Fatal(err)
	}
	if len(summary.Detail.History) != 2 || summary.Detail.History[0].Wave != prior.ID || summary.Detail.History[1].Wave != later.ID || summary.Detail.Wave != current.ID {
		t.Fatal("history does not retain creation order before the source wave")
	}
	originalDigest := ask.Validation.Digest
	s.Validation.Waves[0].Candidate.Digest = "changed-original-evidence"
	rebindValidationAsks(s, 8, nil)
	rebound := s.PendingAsks[ask.RequestID]
	if rebound.Validation.Digest == originalDigest || rebound.Validation.StateRevision != 8 || rebound.Resolved {
		t.Fatal("changed historical evidence left the question as the user saw it", rebound)
	}
}

func TestRepairAskHistoryRetainsChecksAfterPlanChange(t *testing.T) {
	t.Parallel()
	_, s := guardRepairFixture(t)
	wave := &s.Validation.Waves[0]
	plan := s.Results["act:readiness-plan"].Review.GranularityReview
	plan.Batches[0].Checks = []developmentplan.DevelopmentCheck{
		{ID: "build", Purpose: developmentplan.CheckFullBuild, Command: "go build ./..."},
		{ID: "tests", Purpose: developmentplan.CheckFullTests, Command: "go test -timeout=0 ./..."},
	}
	s.acceptDevelopmentPlan(plan, "act:readiness-plan")
	wave.SourceTasks = deliveredWave(t, s, plan).SourceTasks
	batch := developmentplan.DevelopmentBatch{ID: "command", Checks: []developmentplan.DevelopmentCheck{{ID: "local", Command: "check command"}}}
	result := WorkerResult{WorkerResultPayload: WorkerResultPayload{ActionID: "repair-completion", Outcome: OutcomePass, Validation: &ValidationResult{
		Binding: WorkBinding{Task: wave.Repair.Task, WaveID: wave.ID, RequirementRevision: wave.RequirementRevision, Generation: wave.Generation, WorkspaceID: "repair-workspace"},
		Status:  "PASS", GranularityReview: &developmentplan.GranularityReview{Batches: []developmentplan.DevelopmentBatch{batch}},
		Development: &DevelopmentEvidence{Paths: []string{"app.go"}, Summary: "repaired normal command"},
	}}}
	s.Results[result.ActionID] = result
	s.DispatchBindings[result.ActionID] = result.Validation.Binding
	checks := s.editChecks(result)
	if len(checks) != 3 {
		t.Fatal("original repair does not bind local, full build and full test checks")
	}
	recordDevelopmentChecksFixture(t, s, result.ActionID, developmentplan.DevelopmentBatch{Checks: checks})
	original := s.repairHistory(wave)
	if len(original.Checks) != len(checks) {
		t.Fatal("original executed checks were not projected")
	}
	revised := *plan
	revised.Batches = []developmentplan.DevelopmentBatch{{ID: "changed", Checks: []developmentplan.DevelopmentCheck{{ID: "new-build", Purpose: developmentplan.CheckFullBuild, Command: "build changed project"}}}}
	readiness := s.Results["act:readiness-plan"]
	readiness.ActionID = "changed-readiness"
	review := *readiness.Review
	review.GranularityReview = &revised
	readiness.Review = &review
	s.Results[readiness.ActionID] = readiness
	s.acceptDevelopmentPlan(&revised, readiness.ActionID)
	if approved := s.approvedDevelopmentChecks(); len(approved) != 1 || approved[0].Command != "build changed project" {
		t.Fatal("current confirmed plan did not change its checks", approved)
	}
	if kept := s.editChecks(result); !reflect.DeepEqual(kept, checks) {
		t.Fatalf("a later plan changed the checks of an earlier repair: %+v", kept)
	}
	before := digestOfCanonical(s)
	if changed := s.repairHistory(wave); !reflect.DeepEqual(original, changed) {
		t.Fatalf("new plan changed original historical evidence: %+v", changed)
	}
	if before != digestOfCanonical(s) {
		t.Fatal("historical check projection rewrote the original receipts")
	}
}

func TestRepairOffersSeparateRetryAndWaiverTargets(t *testing.T) {
	engine, state := guardRepairFixture(t)
	wave := state.currentValidationWave()
	other := pipelineTask(engine.cfg.Definition, "engine.qa.execution.v4", wave.ID+":WHITEBOX")
	wave.Versions[qa.ReviewWhitebox] = "white-v1"
	wave.Targets[other.String()] = &ValidationTarget{Task: other, Kind: validationTargetQA, Mode: qa.ReviewWhitebox, Status: OutcomePass}
	request, options := state.validationOffer(ValidationRequest{Kind: validationRepair, Target: wave.ID})
	ask := PendingAsk{Validation: &request, Options: options}
	original := digestOfCanonical(ask)
	targets := state.ValidationTargets(ask.Validation, ask.DecisionOptions())
	if !slices.Equal(targets["waive"], []string{"problem-1"}) {
		t.Fatal("waiver lost its gate problem", targets)
	}
	black := pipelineTask(engine.cfg.Definition, "engine.qa.execution.v4", wave.ID+":BLACKBOX")
	if !slices.Equal(targets["retry_qa"], []string{black.String(), other.String()}) || len(targets) != 2 {
		t.Fatal("the retry did not select between both QA tasks", targets)
	}
	wave.Targets[other.String()].Status = validationAuthorizedSkip
	if current := state.ValidationTargets(ask.Validation, ask.DecisionOptions()); !slices.Equal(current["retry_qa"], []string{black.String()}) || !slices.Equal(current["waive"], targets["waive"]) {
		t.Fatal("retry retained a skipped target or displaced the gate problem", current)
	}
	if digestOfCanonical(ask) != original {
		t.Fatal("target projection changed the original request")
	}
}
