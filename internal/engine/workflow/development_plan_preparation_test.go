package workflow

import (
	"bytes"
	"encoding/json"
	"reflect"
	"testing"

	"formal-gates/internal/engine/definition"
	developmentplan "formal-gates/internal/engine/plan"
	"formal-gates/internal/engine/review"
	"formal-gates/internal/requirement"
)

func developmentPreparationEngine(t *testing.T, draft ...*developmentplan.GranularityReview) (*fixtureEngine, string) {
	t.Helper()
	dir := t.TempDir()
	cd := compiledCanonicalWorkflow(t)
	e, err := newFixtureEngine(mustStore(t, dir), Config{Definition: cd, Registry: definition.WorkflowRegistry(), Capacity: 4, Settings: selectedNodes(&FlowSelection{Disabled: []string{"product-review", "start-readiness"}})})
	if err != nil {
		t.Fatal(err)
	}
	view, err := NewPlanningState(definition.Version, PhaseIntakeRegistered)
	if err != nil {
		t.Fatal(err)
	}
	if err := view.CompleteStep("entry.registered", cd); err != nil {
		t.Fatal(err)
	}
	document := "# Requirement\n\n## 需求点\n\n### REQ-001：运行\n\n#### 要求\n实现公开运行入口。\n\n#### 验收条件\n- AC-001：公开运行入口返回结果。\n\n#### 来源\n用户要求。\n"
	if len(draft) > 0 {
		raw, err := json.Marshal(draft[0])
		if err != nil {
			t.Fatal(err)
		}
		document += "\n```formal-gates-plan\n" + string(raw) + "\n```\n"
	}
	projection, err := requirement.ParseRequirementProjection("requirement.md", []byte(document))
	if err != nil {
		t.Fatal(err)
	}
	confirmation := reviewConfirmation()
	confirmation.RequirementRevision = "sha256:" + projection.ContentDigest
	confirmation.Artifacts = []IntakeArtifact{{Path: "requirement.md", Revision: confirmation.RequirementRevision}}
	if err := e.InitWithMetadata(view, testProvider, fixtureObservation{}, "selected-development", confirmation, "", "", nil); err != nil {
		t.Fatal(err)
	}
	if _, err := e.RecordIntakeReceipt(IntakeReceipt{Confirmation: *confirmation, IntakeDigest: digestOfCanonical(confirmation)}, fixtureObservation{}); err != nil {
		t.Fatal(err)
	}
	observation := Event{ID: "confirmed-document", Kind: KindOperatorObservation, Observation: &OperatorObservationPayload{Subject: confirmation.RequirementRevision, Validation: &ValidationObservation{Kind: "REQUIREMENT", RequirementRevision: confirmation.RequirementRevision, Document: document}}}
	if _, err := e.Submit(observation, fixtureObservation{}); err != nil {
		t.Fatal(err)
	}
	return e, dir
}

func TestDevelopmentPreparationAdoptsDescriptionsWithoutADecision(t *testing.T) {
	draft := routeDraftForTest()
	proposal := clonePlan(t, draft)
	proposal.Reason = "Keep the one development unit for the public command"
	proposal.Batches[0].Risk = "Revised input validation risk"
	e, action := proposePlan(t, draft, clonePlan(t, proposal))

	state := e.LoadMustSucceed(t).State
	projection, err := e.Project(fixtureObservation{})
	if err != nil {
		t.Fatal(err)
	}
	if _, confirmed, _ := state.confirmedDevelopmentPlan(); !state.RouteConfirmed || projection.PlanProposal != nil || !reflect.DeepEqual(confirmed, proposal) {
		t.Fatalf("changed descriptions should reach the unchanged work without a decision: %#v, %+v", confirmed, projection.PlanProposal)
	}
	if notice := projection.PlanNotice; notice == nil || notice.Action != action || notice.Revised || len(notice.Differences) != 0 || len(notice.Descriptions) != 2 || notice.Descriptions[0].Field != developmentplan.PlanReasonField || notice.Descriptions[1].Field != "risk" {
		t.Fatalf("the directly adopted descriptions are not listed: %+v", notice)
	}
}

func TestDevelopmentPreparationBindsOriginalResultAndConfirmationAfterReload(t *testing.T) {
	t.Parallel()
	e, dir := developmentPreparationEngine(t)
	if _, _, err := e.Drive(fixtureObservation{}); err != nil {
		t.Fatal(err)
	}
	s := e.LoadMustSucceed(t).State
	if len(s.PendingActions()) != 1 {
		plan, _, err := e.Plan(fixtureObservation{})
		t.Fatalf("development preparation frontier = %+v, phase=%s, validation=%+v, required=%+v, plan=%+v, error=%v", s.PendingActions(), s.Phase, s.Validation, s.decisionView(e.cfg.Definition).RequiredTasks, plan, err)
	}
	action := pendingActionByStep(t, e, "development.plan")
	input, current := s.WorkerInput(action, e.cfg.Definition)
	if !current || input.Handler != "engine.development.plan.v1" || input.Review != nil || input.Validation == nil || input.Validation.Binding != s.DispatchBindings[action] || len(input.RequirementPoints) == 0 {
		t.Fatalf("preparation lost its original selected duty: %+v", input)
	}
	if s.RouteConfirmationDue(e.cfg.Definition) || s.readinessPreparationReady() {
		t.Fatal("preparation bypassed user plan confirmation prerequisites")
	}
	before := stateBytesOf(t, dir)
	reopened, err := newFixtureEngine(mustStore(t, dir), Config{Definition: e.cfg.Definition, Registry: definition.WorkflowRegistry(), Capacity: 4})
	if err != nil {
		t.Fatal(err)
	}
	reloaded := reopened.LoadMustSucceed(t).State
	replayed, current := reloaded.WorkerInput(action, e.cfg.Definition)
	if !current || !reflect.DeepEqual(input, replayed) || !bytes.Equal(before, stateBytesOf(t, dir)) {
		t.Fatal("reload changed original preparation identity or input")
	}
	proposal := plannedReviewEvidence(review.StartReadiness, action, "", "PASS", "prepare", nil).GranularityReview
	proposal.Batches[0].RequirementPoints = requirement.PointIDs(input.RequirementPoints)
	for i := range proposal.Batches[0].Checks {
		check := &proposal.Batches[0].Checks[i]
		check.Command, check.Goal = "", "Prepare "+check.Purpose+" invocation"
	}
	if _, err := reopened.Submit(executionStartedEvent(t, reopened, "prepare-spawn", action, "original-worker"), fixtureObservation{}); err != nil {
		t.Fatal(err)
	}
	result := Event{ID: "prepare-result", Kind: KindWorkerResult, Result: &WorkerResultPayload{ActionID: action, Provider: testProvider, Outcome: OutcomePass, PayloadDigest: "sha256:original-proposal", Validation: &ValidationResult{Binding: input.Validation.Binding, Status: OutcomePass, GranularityReview: proposal}}}
	if acceptance, err := reopened.Submit(result, completedResultObservation(t, reopened, &result)); err != nil || acceptance.Status != "ACCEPTED" {
		t.Fatal("original preparation was not accepted", acceptance, err)
	}
	s = reopened.LoadMustSucceed(t).State
	if original := s.Results[action]; original.Review != nil || !reflect.DeepEqual(original.Validation.GranularityReview, proposal) || s.ReviewSeries.StartReadiness.Completed() != 0 || s.ReviewSeries.StartReadiness.Effective.Status == "PASS" {
		t.Fatal("preparation replaced the proposal or fabricated technical review")
	}
	if !s.readinessPreparationReady() || s.RouteConfirmationDue(e.cfg.Definition) || planProposalForTest(t, e) == nil || len(s.PendingActions()) != 0 || s.Topology != nil {
		t.Fatal("preparation bypassed its plan or did not offer it to the user")
	}
	route := developmentplan.RouteDecision{Selected: []string{"blackbox", "whitebox", "gate.quality"}, Gates: []string{"blackbox", "whitebox", "gate.quality"}}
	confirmPlannedRoute(t, reopened, "prepared-route", route)
	s = reopened.LoadMustSucceed(t).State
	request, confirmed, revision := s.confirmedDevelopmentPlan()
	if s.AcceptedPlan == nil || s.AcceptedPlan.SourceAction != action || request != developmentplan.ContractDigest(confirmed) || !reflect.DeepEqual(confirmed, proposal) || revision != input.Validation.Binding.RequirementRevision || !s.RouteConfirmed {
		t.Fatalf("adopted execution contract changed its original source or revision: %s %s %+v %+v", request, revision, confirmed, proposal)
	}
	equivalent := *proposal
	equivalent.VerificationTier = ""
	if proposal.VerificationTier == "" {
		equivalent.VerificationTier = "FINAL"
	}
	s.acceptDevelopmentPlan(&equivalent, "new-source")
	if original, bound, originalRevision := s.confirmedDevelopmentPlan(); original != request || originalRevision != revision || !reflect.DeepEqual(bound, proposal) || s.AcceptedPlan.SourceAction != "new-source" {
		t.Fatal("reconfirming the same contract replaced original authorization")
	}
	stored, err := json.Marshal(s)
	if err != nil {
		t.Fatal(err)
	}
	var recovered State
	if err := json.Unmarshal(stored, &recovered); err != nil {
		t.Fatal(err)
	}
	if original, plan, originalRevision := recovered.confirmedDevelopmentPlan(); original != request || originalRevision != revision || !reflect.DeepEqual(plan, proposal) || recovered.AcceptedPlan.SourceAction != "new-source" {
		t.Fatal("recovery changed confirmed proposal or original authorization")
	}
}

func TestDisabledDevelopmentUsesCurrentNativeInputAndExistingGuard(t *testing.T) {
	t.Parallel()
	e, s, _ := guardPipelineFixture(t)
	s.FlowSelection = &FlowSelection{Disabled: []string{"development"}}
	s.InitialSnapshot = "verified-initial-native-head"
	sources, paths, base, complete := s.developmentSources(e.cfg.Definition)
	if !complete || len(sources) != 0 || len(paths) != 0 || base != s.InitialSnapshot || len(s.planTasks(e.cfg.Definition)) != 0 || len(s.projectChecks(&ValidationWave{})) != 0 {
		t.Fatal("disabled development projected batches or lost the verified native input")
	}
	delete(s.Results, "act:readiness-plan")
	s.AcceptedPlan = nil
	budget, err := e.deriveGuardBudget(s)
	if err != nil || budget == nil || budget.RequestAllowance != 2 {
		t.Fatal("selected QA and gate lost their existing dispatch guard", budget, err)
	}
	params, ready, err := s.currentCandidateParameters(e.cfg.Definition)
	if err != nil || !ready || params.Base != s.InitialSnapshot || params.WorkspaceID == "" || len(params.SourceTasks) != 0 {
		t.Fatal("candidate preparation invented development or lost the native base", params, ready, err)
	}
	resource := s.candidateResource(params, e.cfg.Definition)
	if resource.Role != "candidate" || resource.Source != s.InitialSnapshot {
		t.Fatal("current project validation selected a development workspace", resource)
	}
	s.InitialSnapshot = ""
	if _, _, _, complete := s.developmentSources(e.cfg.Definition); complete {
		t.Fatal("missing verified native input was treated as a complete source")
	}
}

func TestDevelopmentPreparationRetryPreservesOriginalContract(t *testing.T) {
	for _, checkpoint := range []bool{false, true} {
		t.Run(map[bool]string{false: "dependency", true: "checkpoint"}[checkpoint], func(t *testing.T) {
			e, dir := developmentPreparationEngine(t)
			if _, _, err := e.Drive(fixtureObservation{}); err != nil {
				t.Fatal(err)
			}
			action := pendingActionByStep(t, e, "development.plan")
			input := e.LoadMustSucceed(t).State.WorkerInputs(e.cfg.Definition)[action]
			proposal := plannedReviewEvidence(review.StartReadiness, action, "", "PASS", "prepare", nil).GranularityReview
			proposal.Batches[0].RequirementPoints = requirement.PointIDs(input.RequirementPoints)
			for i := range proposal.Batches[0].Checks {
				check := &proposal.Batches[0].Checks[i]
				check.Command, check.Goal = "", "Prepare "+check.Purpose+" invocation"
			}
			if checkpoint {
				proposal.VerificationTier = "CHECKPOINT"
				proposal.CheckpointGroups = [][]string{{proposal.Batches[0].ID}, {"missing"}}
				proposal.CheckpointReason = "verify independent delivery"
			} else {
				proposal.Batches[0].DependsOn = []string{proposal.Batches[0].ID}
			}
			submitExecutionRegistration(t, e, "original-spawn", action)
			event := Event{ID: "original-plan", Kind: KindWorkerResult, Result: &WorkerResultPayload{ActionID: action, Provider: testProvider, Outcome: OutcomePass, PayloadDigest: "original-proposal", Validation: &ValidationResult{Binding: input.Validation.Binding, Status: OutcomePass, GranularityReview: proposal}}}
			accepted, err := e.Submit(event, completedResultObservation(t, e, &event))
			if err != nil || accepted.Status != "REJECTED_INVALID_RESULT" {
				t.Fatal("invalid original plan accepted", accepted, err)
			}
			before := stateBytesOf(t, dir)
			repeated, err := e.Submit(event, fixtureObservation{})
			if err != nil || !reflect.DeepEqual(accepted, repeated) || !bytes.Equal(before, stateBytesOf(t, dir)) {
				t.Fatal("repeated result changed original rejection", err)
			}
			if _, _, err := e.Drive(fixtureObservation{}); err != nil {
				t.Fatal(err)
			}
			reopened, err := newFixtureEngine(mustStore(t, dir), e.cfg)
			if err != nil {
				t.Fatal(err)
			}
			e = reopened
			retry := pendingActionByStep(t, e, "development.plan")
			current := e.LoadMustSucceed(t).State.WorkerInputs(e.cfg.Definition)[retry]
			if current.Review != nil || current.PlanRedo == nil || !reflect.DeepEqual(current.ApprovedPlan, proposal) {
				t.Fatal("preparation retry lost original contract or acquired review authority", current.PlanRedo, current.ApprovedPlan)
			}
			raw, _ := json.Marshal(proposal)
			var replacement developmentplan.GranularityReview
			if err := json.Unmarshal(raw, &replacement); err != nil {
				t.Fatal(err)
			}
			replacement.Batches[0].DependsOn = nil
			replacement.Batches[0].Risk = "unrelated risk rewritten without a reason"
			if checkpoint {
				replacement.VerificationTier = "FINAL"
				replacement.CheckpointGroups = nil
				replacement.CheckpointReason = ""
				replacement.Reason = "Final validation corrects the invalid grouping"
			}
			submitExecutionRegistration(t, e, "unrelated-spawn", retry)
			invalid := Event{ID: "unrelated-change", Kind: KindWorkerResult, Result: &WorkerResultPayload{ActionID: retry, Provider: testProvider, Outcome: OutcomePass, PayloadDigest: "unrelated-proposal", Validation: &ValidationResult{Binding: current.Validation.Binding, Status: OutcomePass, GranularityReview: &replacement}}}
			if result, err := e.Submit(invalid, completedResultObservation(t, e, &invalid)); err != nil || result.Status != "REJECTED_INVALID_RESULT" {
				t.Fatal("preparation accepted an unrelated rewrite without a reason", result, err)
			}
			if _, _, err := e.Drive(fixtureObservation{}); err != nil {
				t.Fatal(err)
			}
			retry = pendingActionByStep(t, e, "development.plan")
			current = e.LoadMustSucceed(t).State.WorkerInputs(e.cfg.Definition)[retry]
			if !reflect.DeepEqual(current.ApprovedPlan, proposal) {
				t.Fatal("rejected rewrite replaced original preparation baseline")
			}
			replacement.Batches[0].Risk = proposal.Batches[0].Risk
			replacement.Notes = []developmentplan.PlanNote{{Batch: proposal.Batches[0].ID, Reason: "Correct the rejected reference while retaining all other unit fields"}}
			submitExecutionRegistration(t, e, "corrected-spawn", retry)
			corrected := Event{ID: "corrected-plan", Kind: KindWorkerResult, Result: &WorkerResultPayload{ActionID: retry, Provider: testProvider, Outcome: OutcomePass, PayloadDigest: "corrected-proposal", Validation: &ValidationResult{Binding: current.Validation.Binding, Status: OutcomePass, GranularityReview: &replacement}}}
			if result, err := e.Submit(corrected, completedResultObservation(t, e, &corrected)); err != nil || result.Status != "ACCEPTED" {
				t.Fatal("localized preparation correction rejected", result, err)
			}
		})
	}
}
