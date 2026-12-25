package workflow

import (
	"reflect"
	"strings"
	"testing"

	"formal-gates/internal/engine/definition"
	"formal-gates/internal/engine/persistence"
	"formal-gates/internal/engine/plan"
	"formal-gates/internal/engine/qa"
	"formal-gates/internal/engine/review"
	"formal-gates/internal/settings"
)

func TestQuarantinedResultsReturnEveryIssuedRefill(t *testing.T) {
	t.Parallel()
	for _, conflicting := range []bool{false, true} {
		t.Run(map[bool]string{false: "original", true: "conflicting-later-result"}[conflicting], func(t *testing.T) {
			engine, dir, action := refillEngine(t)
			started := executionStartedEvent(t, engine, "original-started", action, "original-worker")
			if _, err := engine.Submit(started, fixtureObservation{}); err != nil {
				t.Fatal(err)
			}
			originalAttempt, originalExecution, err := engine.LoadMustSucceed(t).State.Execution(started.Execution.Ref)
			if err != nil || originalExecution.ClaimRevision == 0 || originalExecution.Observed.Kind != ExecutionStarted {
				t.Fatal("result lacks its original claimed and started execution", err)
			}
			request := requestEvent("hold-requirement", ControlRequestRequirementChange, requirementOptions()...)
			if _, err := engine.Submit(request, userConfirmation()); err != nil {
				t.Fatal(err)
			}
			result := workerResult(t, engine, "a-original-result", action, "original-output")
			if result.Result.Execution != started.Execution.Ref {
				t.Fatal("result changed the original execution")
			}
			arrival, err := engine.Submit(result, completedResultObservation(t, engine, &result, fixtureObservation{}))
			if err != nil || arrival.Status != "QUARANTINED" || len(arrival.Refill) != 0 {
				t.Fatal("result was not held without advancing", arrival, err)
			}
			original := engine.LoadMustSucceed(t).State.QuarantinedResults[string(result.ID)]
			var conflict WorkerResult
			if conflicting {
				other := result
				payload := *result.Result
				payload.PayloadDigest = "conflicting-output"
				other.ID, other.Result = "z-conflicting-result", &payload
				if held, err := engine.Submit(other, fixtureObservation{}); err != nil || held.Status != "QUARANTINED" {
					t.Fatal("conflicting result was not held for common classification", held, err)
				}
				conflict = engine.LoadMustSucceed(t).State.QuarantinedResults[string(other.ID)]
			}
			token, err := engine.Freshness("hold-requirement")
			if err != nil {
				t.Fatal(err)
			}
			decide := requirementDecideEvent(t, "hold-requirement", token, "abort", nil)
			accepted, err := engine.Submit(decide, userConfirmation())
			if err != nil || !reflect.DeepEqual(accepted.Refill, []string{"act:n/beta.worker"}) {
				t.Fatal("decision omitted the refill issued by original result admission", accepted, err)
			}
			state := engine.LoadMustSucceed(t).State
			attempt, execution, err := state.Execution(started.Execution.Ref)
			if err != nil || !reflect.DeepEqual(state.Results[action], original) || execution.ID != originalExecution.ID || len(attempt.Executions) != len(originalAttempt.Executions) {
				t.Fatal("settlement changed original bytes or consumed another execution", err)
			}
			if len(state.QuarantinedResults) != 0 || state.DispatchIssueRevisions[accepted.Refill[0]] != accepted.Revision || !reflect.DeepEqual(state.Events[accepted.EventID].Acceptance, accepted) {
				t.Fatal("refill and original event were not saved together")
			}
			if conflicting && (len(state.ObsoleteResults[action]) != 1 || !reflect.DeepEqual(state.ObsoleteResults[action][0], conflict)) {
				t.Fatalf("a failed later replay did not preserve its exact original evidence: got %#v want %#v", state.ObsoleteResults[action], conflict)
			}
			engine = reopenEngineWith(t, dir)
			if !reflect.DeepEqual(state, engine.LoadMustSucceed(t).State) {
				t.Fatal("reopen changed the settlement")
			}
			before := stateBytesOf(t, dir)
			if replay, err := engine.Submit(decide, fixtureObservation{}); err != nil || !reflect.DeepEqual(replay, accepted) {
				t.Fatal("decision replay changed its original refill", replay, err)
			}
			if replay, err := engine.Submit(result, fixtureObservation{}); err != nil || !reflect.DeepEqual(replay, arrival) || !reflect.DeepEqual(before, stateBytesOf(t, dir)) {
				t.Fatal("original event replay changed its durable receipt", replay, err)
			}
			result.ID = "same-result-new-event"
			if duplicate, err := engine.Submit(result, fixtureObservation{}); err != nil || duplicate.Status != "DUPLICATE" || len(duplicate.Refill) != 0 {
				t.Fatal("same bytes repeated result effects", duplicate, err)
			}
			before = stateBytesOf(t, dir)
			if _, _, err := engine.Drive(fixtureObservation{}); err != nil || !reflect.DeepEqual(before, stateBytesOf(t, dir)) {
				t.Fatal("unchanged Drive repeated result settlement", err)
			}
		})
	}
}

func TestParentDeclineKeepsOriginalResultsBehindTheLocalReset(t *testing.T) {
	t.Parallel()
	confirmation := reviewConfirmation()
	child := ChildPreparation{SliceID: "core", RunID: "child", ResourceID: "workspace"}
	parent := &State{RunID: "master", FlowSelection: &FlowSelection{Disabled: []string{"product-review", "start-readiness"}}, Settings: settings.Effective{ConfigurationName: settings.DefaultConfigurationName}, IntakeConfirmationReceipt: confirmation,
		NativeResources: map[string]NativeResource{"workspace": {Path: "project"}}, SliceChildren: map[string]string{"core": "child"},
		ChildCreation: &ChildCreation{RequirementRevision: confirmation.RequirementRevision, Intake: confirmation, Topology: TopologyBinding{Decision: plan.TopologySplit, SplitCount: 2, Slices: []string{"core", "tools"}, Parallel: "two slices"}, Children: []ChildPreparation{child}}}
	start, err := parent.ChildStart(child)
	if err != nil {
		t.Fatal(err)
	}
	cd, registry := twoAgentFixture(t)
	engine, err := newFixtureEngine(mustStore(t, t.TempDir()), Config{Definition: cd, Registry: registry, Capacity: 1, InternalSteps: fixtureInternalSteps()})
	if err != nil {
		t.Fatal(err)
	}
	view, err := NewPlanningState(cd.Version, PhaseTopologyAndRoute)
	if err != nil {
		t.Fatal(err)
	}
	if err := view.CompleteStep("prep.parse", cd); err != nil {
		t.Fatal(err)
	}
	if err := engine.InitWithMetadata(view, testProvider, fixtureObservation{}, child.RunID, confirmation, "", "", start); err != nil {
		t.Fatal(err)
	}
	if _, err := engine.RecordIntakeReceipt(IntakeReceipt{Confirmation: *confirmation, IntakeDigest: "original-intake"}, fixtureObservation{}); err != nil {
		t.Fatal(err)
	}
	initialized := engine.LoadMustSucceed(t)
	initialized.State.Validation = &Validation{RequirementRevision: confirmation.RequirementRevision, Generation: initialized.State.requirementGeneration()}
	if _, err := engine.seedState(initialized.State, initialized.Revision, fixtureObservation{}); err != nil {
		t.Fatal(err)
	}
	action := issueReady(t, engine)[0]
	started := executionStartedEvent(t, engine, "child-original-started", action, "child-original-worker")
	if _, err := engine.Submit(started, fixtureObservation{}); err != nil {
		t.Fatal(err)
	}
	request := requestEvent("parent-requirement", ControlRequestRequirementChange, requirementOptions()...)
	digest, err := request.Digest()
	if err != nil {
		t.Fatal(err)
	}
	parent.PendingAsks = map[string]PendingAsk{string(request.ID): {RequestID: string(request.ID), Control: ControlRequestRequirementChange, Options: request.Request.Options}}
	parent.Events = map[string]EventRecord{string(request.ID): {Digest: digest}}
	if err := engine.SyncParentRequirement(parent, fixtureObservation{}); err != nil {
		t.Fatal(err)
	}
	result := workerResult(t, engine, "child-original-result", action, "child-original-output")
	if result.Result.Execution != started.Execution.Ref {
		t.Fatal("child result changed its original execution")
	}
	if accepted, err := engine.Submit(result, fixtureObservation{}); err != nil || accepted.Status != "QUARANTINED" {
		t.Fatal("child original result was not held by its parent", accepted, err)
	}
	original := engine.LoadMustSucceed(t).State.QuarantinedResults[string(result.ID)]
	reset := requestEvent("local-reset", ControlReset, AskOption{ID: "proceed", Label: "Reset"})
	if _, err := engine.Submit(reset, userConfirmation()); err != nil {
		t.Fatal(err)
	}
	snapshot := engine.LoadMustSucceed(t)
	token, err := snapshot.Freshness("local-reset")
	if err != nil {
		t.Fatal(err)
	}
	decide, err := NewDecideEvent("confirm-local-reset", "local-reset", token, "proceed")
	if err != nil {
		t.Fatal(err)
	}
	decide.Decide.Reset = &ResetDecision{PreviewDigest: snapshot.State.PendingAsks["local-reset"].Reset.Digest, Reason: "retain the accepted local reset boundary"}
	if _, err := engine.Submit(decide, userConfirmation()); err != nil {
		t.Fatal(err)
	}
	beforeDecline := engine.LoadMustSucceed(t).State
	if !beforeDecline.resetPending() || len(beforeDecline.QuarantinedResults) != 1 || !reflect.DeepEqual(beforeDecline.QuarantinedResults[string(result.ID)], original) {
		t.Fatal("parent-decline precondition lacks an original result behind the active local reset")
	}
	ask := parent.PendingAsks[string(request.ID)]
	ask.Resolved = true
	parent.PendingAsks[string(request.ID)] = ask
	if err := engine.SyncParentRequirement(parent, fixtureObservation{}); err != nil {
		t.Fatal(err)
	}
	state := engine.LoadMustSucceed(t).State
	if state.SliceChild.ParentChange != nil || !state.resetPending() || len(state.QuarantinedResults) != 1 || !reflect.DeepEqual(state.QuarantinedResults[string(result.ID)], original) {
		t.Fatalf("parent decline bypassed the local reset or changed its original result: parent=%+v reset=%v quarantine=%+v original=%+v decisions=%+v", state.SliceChild.ParentChange, state.resetPending(), state.QuarantinedResults, original, state.Decisions)
	}
	if _, accepted := state.Results[action]; accepted {
		t.Fatal("parent decline admitted a result through the local reset barrier")
	}
}

func TestDriveCompletesTheHeldDecisionBeforePlanning(t *testing.T) {
	t.Parallel()
	engine, dir, action := refillEngine(t)
	started := executionStartedEvent(t, engine, "original-started", action, "original-worker")
	if _, err := engine.Submit(started, fixtureObservation{}); err != nil {
		t.Fatal(err)
	}
	request := requestEvent("hold-requirement", ControlRequestRequirementChange, requirementOptions()...)
	if _, err := engine.Submit(request, userConfirmation()); err != nil {
		t.Fatal(err)
	}
	result := workerResult(t, engine, "original-result", action, "original-output")
	if accepted, err := engine.Submit(result, completedResultObservation(t, engine, &result, fixtureObservation{})); err != nil || accepted.Status != "QUARANTINED" {
		t.Fatal("original result was not held", accepted, err)
	}
	snapshot := engine.LoadMustSucceed(t)
	original := snapshot.State.QuarantinedResults[string(result.ID)]
	token, err := snapshot.Freshness("hold-requirement")
	if err != nil {
		t.Fatal(err)
	}
	decide := requirementDecideEvent(t, "hold-requirement", token, "abort", nil)
	digest, err := decide.Digest()
	if err != nil {
		t.Fatal(err)
	}
	accepted, state, wrote, err := engine.admitDecide(decide, digest, snapshot.State, snapshot.Revision, snapshot.Revision+1, userConfirmation().values())
	if err != nil || !wrote || !state.FrontierSettleHeld || state.requirementChangePending() || len(state.Results) != 0 {
		t.Fatal("decision domain image is not held before settlement", accepted, err)
	}
	state.Events[accepted.EventID] = EventRecord{Digest: digest, Acceptance: accepted}
	// The durable domain-only image exercises the existing held-settlement recovery boundary.
	fingerprint, err := (Facts{}).Digest()
	if err != nil {
		t.Fatal(err)
	}
	if _, err := engine.store.Save(persistence.Transaction{ExpectedRevision: snapshot.Revision, ExpectedFingerprint: fingerprint, CollectFingerprint: (Facts{}).Digest, Content: state}); err != nil {
		t.Fatal(err)
	}
	engine = reopenEngineWith(t, dir)
	if _, _, err := engine.Drive(fixtureObservation{}); err != nil {
		t.Fatal(err)
	}
	settled := engine.LoadMustSucceed(t).State
	if settled.FrontierSettleHeld || len(settled.QuarantinedResults) != 0 || !reflect.DeepEqual(settled.Results[action], original) || settled.PendingActions()["act:n/beta.worker"].ActionID == "" {
		t.Fatal("Drive planned before completing the original held settlement")
	}
	before := stateBytesOf(t, dir)
	if _, _, err := engine.Drive(fixtureObservation{}); err != nil || !reflect.DeepEqual(before, stateBytesOf(t, dir)) {
		t.Fatal("repeated Drive changed the completed held settlement", err)
	}
}

func TestDecisionRefillErrorRejectsWhileBackgroundCapacityDefers(t *testing.T) {
	t.Parallel()
	for _, deciding := range []bool{true, false} {
		t.Run(map[bool]string{true: "decision", false: "background"}[deciding], func(t *testing.T) {
			engine, dir, _ := refillEngine(t)
			snapshot := engine.LoadMustSucceed(t)
			state := snapshot.State
			state.FrontierSettleHeld = true
			// A temporary definition mismatch injects a planning error without altering the stored run.
			definition := *engine.cfg.Definition
			definition.Version = "unavailable-definition"
			engine.cfg.Definition = &definition
			var event *EventRecord
			if deciding {
				event = &EventRecord{Acceptance: Acceptance{EventID: "accepted-decision", Kind: string(KindDecide), Status: "ACCEPTED"}}
			}
			before := stateBytesOf(t, dir)
			_, err := engine.transactionEpilogue(state, snapshot.Revision+1, Observation{}, event, nil)
			deferred := false
			for _, record := range state.RecoveryRecords {
				deferred = deferred || strings.Contains(record.Detail, "capacity refill deferred after an internal error")
			}
			if deciding && (err == nil || deferred) || !deciding && (err != nil || !deferred) {
				t.Fatal("refill error lost its original decision/background disposition", err, state.RecoveryRecords)
			}
			if !reflect.DeepEqual(before, stateBytesOf(t, dir)) {
				t.Fatal("uncommitted failure changed stored state")
			}
		})
	}
}

func TestHeldCarryUsesTheOriginalConfirmationAfterAnotherAskAborts(t *testing.T) {
	t.Parallel()
	cd, reg := reviewStepsFixture(t, "product.review", "start.readiness", "readiness.again")
	engine, _ := reviewEngine(t, cd, reg)
	product := issueReady(t, engine)[0]
	submitVerifiedReviewResult(t, engine, "product-result", product, reviewEvidence(review.ProductReview, product, "", "PASS", "clean", nil))
	readiness := pendingActionID(t, engine)
	started := executionStartedEvent(t, engine, "readiness-started", readiness, "original-readiness-worker")
	if _, err := engine.Submit(started, fixtureObservation{}); err != nil {
		t.Fatal(err)
	}
	payload := &RequirementDecisionPayload{RequirementDecisionPackage: RequirementDecisionPackage{
		CandidateRevision: "rev-2", DeltaDigest: "preserved-delta", ImpactDigest: "preserved-impact",
		Source: RequirementSourceUserInitiated, Classification: RequirementClassificationPreserved,
	}, BaseRevision: "rev-1", Reason: "original confirmed carry reason"}
	request, err := NewRequirementRequestEvent("preserved-confirmation", payload.RequirementDecisionPackage, requirementOptions()...)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := engine.Submit(request, userConfirmation()); err != nil {
		t.Fatal(err)
	}
	restorePendingRequirementAsk(t, engine, string(request.ID), "keep-another-requirement", requirementPackageOf(nil))
	result, err := NewReviewWorkerResultEvent("original-readiness-result", readiness, testProvider, "original-readiness-output", reviewEvidence(review.StartReadiness, readiness, "", "PASS", "original judgment", nil))
	if err != nil {
		t.Fatal(err)
	}
	result.Result.Execution = started.Execution.Ref
	if accepted, err := engine.Submit(result, completedResultObservation(t, engine, &result, fixtureObservation{})); err != nil || accepted.Status != "QUARANTINED" {
		t.Fatal("original result was not quarantined", accepted, err)
	}
	original := engine.LoadMustSucceed(t).State.QuarantinedResults[string(result.ID)]
	askAndDecideRequirement(t, engine, string(request.ID), "proceed", payload)
	held := engine.LoadMustSucceed(t).State
	if len(held.QuarantinedResults) != 1 || !reflect.DeepEqual(held.QuarantinedResults[string(result.ID)], original) || !held.requirementChangePending() {
		t.Fatal("an earlier confirmation replayed the result through another pending Ask")
	}
	abortExistingAsk(t, engine, "keep-another-requirement")
	state := engine.LoadMustSucceed(t).State
	if len(state.QuarantinedResults) != 0 || !reflect.DeepEqual(state.Results[readiness], original) {
		t.Fatal("the last Ask did not readmit the unchanged original result")
	}
	found := false
	for _, record := range state.RecoveryRecords {
		if strings.Contains(record.Detail, "carried by requirement decision") {
			if record.ActionID != readiness || !strings.Contains(record.Detail, "preserved-confirmation (original confirmed carry reason)") || strings.Contains(record.Detail, "keep-another-requirement") {
				t.Fatal("carry invented authority from the abort instead of the original confirmation", record)
			}
			found = true
		}
	}
	if !found {
		t.Fatal("original carry authority has no recovery trail")
	}
}

// A commit settles before the transaction that records it signs further work.
// Here a repair ordered again starts from the content assembled after that
// order, so its workspace step names the identity which the assembly left.
func TestNextWorkspaceStepFollowsTheSettledCommit(t *testing.T) {
	t.Parallel()
	cd := compiledCanonicalWorkflow(t)
	proposal := plannedReviewEvidence(review.StartReadiness, "ready", "", "PASS", "complete", nil).GranularityReview
	proposal.Batches = proposal.Batches[:1]
	batch := proposal.Batches[0]
	repair := pipelineTask(cd, definition.HandlerRepair, "original")
	gate := pipelineTask(cd, definition.HandlerGate, "original:quality")
	view, err := NewPlanningState(cd.Version, PhaseIntakeRegistered)
	if err != nil {
		t.Fatal(err)
	}
	s := &State{
		PlanningState: *view,
		RunID:         "delivery", RunProvider: testProvider, NativeRoot: t.TempDir(), InitialSnapshot: "admitted", BaseSnapshot: "admitted",
		IntakeConfirmationReceipt: &IntakeConfirmationReceipt{RequirementRevision: "confirmed"},
		AppliedConfigurations:     []AppliedConfiguration{appliedAt(1, settings.DefaultConfiguration())},
		ReviewSeries: review.Set{StartReadiness: review.Series{
			Action:        review.StartReadiness,
			RawCandidates: []review.RawCandidate{{DispatchID: "readiness", ResultDigest: "ready", RawStatus: OutcomePass}},
			Effective:     review.EffectiveStatus{Status: reviewStatusPass, ResultDigest: "ready", RequirementRevision: "confirmed"},
		}},
		RouteConfirmed: true, Topology: &TopologyBinding{Decision: plan.TopologyNoSplit},
		SelectedGates:        []string{"gate.quality"},
		RequirementRevisions: []ConfirmedRevision{{Revision: "confirmed", StateRevision: 1}},
		Validation:           &Validation{RequirementRevision: "confirmed", Generation: 1},
		NativeResources:      map[string]NativeResource{}, DispatchBindings: map[string]WorkBinding{}, DispatchIssueRevisions: map[string]uint64{},
		ReconciledEffects: map[string]ReconciledEffect{},
		Results: map[string]WorkerResult{"readiness": {WorkerResultPayload: WorkerResultPayload{ActionID: "readiness", Outcome: OutcomePass,
			Review: &ReviewResultEvidence{Action: review.StartReadiness, RequirementRevision: "confirmed", GranularityReview: proposal}}}},
	}
	s.acceptDevelopmentPlan(proposal, "readiness")
	workspace := s.developmentResource("admitted")
	workspace.Status, workspace.Identity = resourceReady, "admitted"
	s.NativeResources[workspace.ID] = workspace
	developed := WorkBinding{Task: pipelineTask(cd, definition.HandlerDevelopmentBatch, planTaskScope(proposal, batch.ID)), WorkspaceID: workspace.ID, RequirementRevision: "confirmed", Generation: 1, PlanRequest: plan.ContractDigest(proposal), BatchID: batch.ID}
	s.DispatchBindings["developer"], s.DispatchIssueRevisions["developer"] = developed, 2
	completion := &plan.DevelopmentCompletion{DoD: map[string]string{}, Handoff: "ready"}
	for _, criterion := range batch.DoD {
		completion.DoD[criterion.ID] = "verified"
	}
	s.Results["developer"] = WorkerResult{WorkerResultPayload: WorkerResultPayload{ActionID: "developer", Outcome: OutcomePass, Validation: &ValidationResult{Binding: developed, Status: OutcomePass, Development: &DevelopmentEvidence{Paths: batch.Artifacts, Summary: "implemented", Completion: completion}}}}
	recordDevelopmentChecksFixture(t, s, "developer", batch)
	for _, intent := range s.PendingHostActions {
		s.retireNative(intent, "FULFILLED", s.HostActionReceipts[intent.ActionID].Digest, nil, 3)
	}
	s.Validation.Waves = []ValidationWave{{
		ID: "original", Status: validationRepair, Generation: 1, RequirementRevision: "confirmed", RouteDigest: s.validationRouteDigest(true),
		SourceTasks: []TaskKey{developed.Task}, Candidate: qa.ValidationCandidate{Identity: "first assembly", Digest: "first-tree"},
		Targets: map[string]*ValidationTarget{gate.String(): {Task: gate, Kind: validationTargetGate, Status: OutcomeFail}},
		Repair:  &ValidationRepair{Task: repair, Problems: []string{"problem"}},
	}}
	s.Validation.Problems = map[string]*ValidationProblem{"problem": {ID: "problem", FindingIDs: []string{"finding"}}}
	s.Validation.Findings = map[string]*ValidationFinding{"finding": {ID: "finding", WaveID: "original", Target: gate.String(), History: []FindingResolution{{Decision: "NEW", ProblemID: "problem", Severity: "P1", AcceptedRevision: 4}}}}
	s.RequirementRevisions = append(s.RequirementRevisions, ConfirmedRevision{Revision: "confirmed", StateRevision: 5, WorkDecisions: []RequirementWorkDecision{
		{Work: RequirementWork{ActionID: "developer", Task: developed.Task, RequirementRevision: "confirmed"}, Disposition: RequirementWorkCarry},
		{Work: RequirementWork{Task: repair, RequirementRevision: "confirmed"}, Disposition: RequirementWorkRedo},
	}})
	s.Validation.Generation = 5
	engine, _, _ := refillEngine(t)
	engine.cfg.Definition, engine.cfg.Registry = cd, definition.WorkflowRegistry()
	next := func(revision uint64, operation definition.OperationID) HostActionIntent {
		t.Helper()
		if _, err := engine.transactionEpilogue(s, revision, Observation{}, nil, nil); err != nil {
			t.Fatal(err)
		}
		for _, intent := range s.PendingHostActions {
			if len(s.PendingHostActions) == 1 && intent.Adapter.Operation == operation {
				return intent
			}
		}
		t.Fatalf("revision %d signed %+v instead of one %s", revision, s.PendingHostActions, operation)
		return HostActionIntent{}
	}
	assembly := next(6, "op.candidate")
	assembled := CandidateEvidence{ParametersDigest: assembly.PayloadDigest, WorkspaceID: workspace.ID, Identity: "second assembly", Digest: "second-tree", Paths: batch.Artifacts}
	values, err := normalizeHostActionParams(assembled)
	if err != nil {
		t.Fatal(err)
	}
	receipt, err := NewAdapterHostActionReceiptEvent("assembled", assembly.ActionID, assembly.Adapter.Operation, testProvider, assembly.Correlation, assembly.PayloadDigest, HostActionStatusExecuted, "", "", values)
	if err != nil {
		t.Fatal(err)
	}
	if _, _, _, err := engine.admitHostActionReceipt(receipt, "", s, 6, 7); err != nil {
		t.Fatal(err)
	}
	start := next(7, "op.workspace")
	p, err := adapterParams[WorkspaceParameters](start, "op.workspace")
	if err != nil {
		t.Fatal(err)
	}
	if p.Start != assembled.Identity || p.Resource.Identity != assembled.Identity {
		t.Fatalf("workspace step starts at %q on a workspace registered at %q, want both at %q", p.Start, p.Resource.Identity, assembled.Identity)
	}
}
