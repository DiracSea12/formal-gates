package app

import (
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"formal-gates/internal/app/runstate"
	"formal-gates/internal/engine/definition"
	developmentplan "formal-gates/internal/engine/plan"
	"formal-gates/internal/engine/qa"
	"formal-gates/internal/engine/review"
	"formal-gates/internal/engine/testkit"
	"formal-gates/internal/engine/workflow"
)

// confirmValidationWork submits the same semantic document with a formatting
// revision and the caller's explicit per-dispatch decisions.
func confirmValidationWork(d *validationDriver, redo string) {
	confirmValidationCoverage(d, redo, nil)
}
func confirmValidationCoverage(d *validationDriver, redo string, inventory *workflow.CoverageInventory) {
	d.t.Helper()
	confirmValidationDocument(d, redo, inventory, validationDocument+"\n", false)
}
func beginValidationRequirementChange(d *validationDriver) {
	d.t.Helper()
	if d.run.PendingRequirementAsk == nil {
		request := testkit.RequestEvent(d.eventID(), workflow.ControlRequestRequirementChange, workflow.AskOption{ID: "proceed", Label: "Confirm"}, workflow.AskOption{ID: "abort", Label: "Keep requirement"})
		d.submit(request)
	}
}

func confirmValidationDocument(d *validationDriver, redo string, inventory *workflow.CoverageInventory, document string, redoChildPlan bool) {
	d.t.Helper()
	state := driverState(d.t, d)
	hasPlan := state.ReadinessProposal() != nil
	split := state.Topology != nil && state.Topology.Decision == "split"
	redoStartReadiness := hasPlan && state.FlowNodeEnabled(string(review.StartReadiness))
	beginValidationRequirementChange(d)
	receipt := driverState(d.t, d).CurrentIntakeConfirmation()
	if err := os.WriteFile(filepath.Join(d.f.root, receipt.RequirementSource), []byte(document), 0600); err != nil {
		d.t.Fatal(err)
	}
	if err := d.f.RecordWorkspaceWrites(workflow.WorkspaceWriter{Session: "owner"}, []string{filepath.Join(d.f.root, receipt.RequirementSource)}); err != nil {
		d.t.Fatal(err)
	}
	run, err := d.f.project(nil)
	if err != nil {
		d.t.Fatal(err)
	}
	d.run = run
	intake, err := intakeFiles{}.prepareConfirmed(d.f.root, receipt, true)
	if err != nil {
		d.t.Fatal(err)
	}
	revision := fmt.Sprintf("sha256:%x", sha256.Sum256([]byte(document)))
	var choices []workflow.RequirementWorkDecision
	for _, item := range d.run.RequirementWork {
		disposition := workflow.RequirementWorkCarry
		if item.ActionID == redo {
			disposition = workflow.RequirementWorkRedo
		}
		choices = append(choices, workflow.RequirementWorkDecision{Work: item, Disposition: disposition, Reason: "confirmed unchanged inputs except the selected fresh review"})
	}
	children := d.run.RequirementChildren
	for i := range children {
		children[i].RouteDisposition = workflow.RequirementWorkCarry
		children[i].ReceiptDisposition = workflow.RequirementWorkCarry
		children[i].CandidateDisposition = workflow.RequirementWorkCarry
		children[i].Reason = "formatting preserves the exact child inputs"
		if redoChildPlan {
			children[i].RouteDisposition = workflow.RequirementWorkRedo
			children[i].Reason = "changed slice deliverable requires precise confirmation"
		}
		for j := range children[i].WorkDecisions {
			children[i].WorkDecisions[j].Disposition = workflow.RequirementWorkCarry
			children[i].WorkDecisions[j].Reason = "unchanged child inputs"
			if redoChildPlan {
				children[i].WorkDecisions[j].Disposition = workflow.RequirementWorkRedo
				children[i].WorkDecisions[j].Reason = "execute the changed slice contract"
			}
		}
	}
	impact := &workflow.RequirementImpact{ChangedItems: []string{"document formatting"}, TransitiveImpacts: []string{}, CarryReasons: []string{"all bound inputs preserve meaning"}}
	pkg := workflow.RequirementDecisionPackage{Intake: &intake.IntakeCandidate, Children: children, Impact: impact, Coverage: inventory, CandidateRevision: revision, DeltaDigest: "sha256:formatting", ImpactDigest: "sha256:work-selection", Source: workflow.RequirementSourceUserInitiated, Classification: workflow.RequirementClassificationPreserved, RedoStartReadiness: redoStartReadiness, RedoTopology: hasPlan && split, RedoRoute: hasPlan && !split, WorkDecisions: choices}
	pending := d.run.PendingRequirementAsk
	event, err := workflow.NewRequirementPackageEvent(d.eventID(), workflow.RequestID(pending.RequestID), pending.Token, pkg)
	if err != nil {
		d.t.Fatal(err)
	}
	d.submit(event)
	ask := d.run.PendingRequirementAsk
	d.submit(workflow.Event{Kind: workflow.KindDecide, Decide: &workflow.DecidePayload{Request: workflow.RequestID(ask.RequestID), Token: ask.Token, Choice: "proceed", Requirement: &workflow.RequirementDecisionPayload{RequirementDecisionPackage: workflow.RequirementDecisionPackage{Intake: pkg.Intake, Children: children, Impact: impact, Coverage: inventory, CandidateRevision: revision, DeltaDigest: pkg.DeltaDigest, ImpactDigest: pkg.ImpactDigest, Source: pkg.Source, Classification: pkg.Classification, RedoStartReadiness: pkg.RedoStartReadiness, RedoTopology: pkg.RedoTopology, RedoRoute: pkg.RedoRoute, WorkDecisions: choices}, BaseRevision: ask.BaseRevision, Reason: "confirmed each work decision"}}}.WithRequirementDocument(document))
}

func refreshValidationPlan(d *validationDriver, plan *developmentplan.GranularityReview) {
	d.t.Helper()
	if plan == nil {
		d.t.Fatal("requirement fixture lacks the original plan to review")
	}
	d.revision = driverState(d.t, d).RequirementRevision()
	d.drive()
	if driverState(d.t, d).FlowNodeEnabled(string(review.StartReadiness)) {
		submitPreDevelopmentReview(d.t, d, plan, review.StartReadiness)
	} else {
		action, input := d.action("engine.development.plan.v1")
		d.business(action, workflow.ValidationResult{Binding: input.Binding, Status: "PASS", GranularityReview: plan})
	}
	if d.run.Termination != nil {
		return
	}
	// Project any remaining route obligation after the reviewed plan.
	if _, _, err := d.f.engine.Drive(runstate.Observation{}); err != nil {
		d.t.Fatal(err)
	}
	var err error
	if d.run, err = d.f.project(nil); err != nil {
		d.t.Fatal(err)
	}
	state := driverState(d.t, d)
	if state.Topology != nil && state.Topology.Decision == "split" {
		d.adoptPlan()
	} else if state.Topology != nil {
		d.confirmRoute(routeDecisionForGates(d.run.Review.SelectedGates))
	}
}

// A changed source waits for its fresh readiness proposal and exact plan confirmation.
func TestReadinessRedoOnBoundRouteConfirmsNewPlanByReselection(t *testing.T) {
	t.Parallel()
	d := newValidationDriver(t, "quality")
	old, oldInput := planBatchAction(d, "command")
	var choices []workflow.RequirementWorkDecision
	for _, item := range d.run.RequirementWork {
		disposition := workflow.RequirementWorkCarry
		if item.ActionID == old {
			disposition = workflow.RequirementWorkRedo
		}
		choices = append(choices, workflow.RequirementWorkDecision{Work: item, Disposition: disposition, Reason: "the changed command contract replaces its dispatch; other duties carry"})
	}
	d.routeRedos++
	document := validationDocument + strings.Repeat("\n", d.routeRedos+1)
	revision := fmt.Sprintf("sha256:%x", sha256.Sum256([]byte(document)))
	receipt := driverState(t, d).CurrentIntakeConfirmation()
	if err := os.WriteFile(filepath.Join(d.f.root, receipt.RequirementSource), []byte(document), 0600); err != nil {
		t.Fatal(err)
	}
	intake, err := intakeFiles{}.prepareConfirmed(d.f.root, receipt, true)
	if err != nil {
		t.Fatal(err)
	}
	pkg := workflow.RequirementDecisionPackage{Intake: &intake.IntakeCandidate, CandidateRevision: revision, DeltaDigest: "sha256:readiness-only", ImpactDigest: "sha256:command-contract", Source: workflow.RequirementSourceUserInitiated, Classification: workflow.RequirementClassificationPreserved, RedoStartReadiness: true, RedoRoute: true, Impact: &workflow.RequirementImpact{ChangedItems: []string{"command contract"}}, WorkDecisions: choices}
	request, err := workflow.NewRequirementRequestEvent(d.eventID(), pkg, workflow.AskOption{ID: "proceed", Label: "Confirm"})
	if err != nil {
		t.Fatal(err)
	}
	d.submit(request)
	ask := d.run.PendingRequirementAsk
	d.submit(workflow.Event{Kind: workflow.KindDecide, Decide: &workflow.DecidePayload{Request: workflow.RequestID(ask.RequestID), Token: ask.Token, Choice: "proceed", Requirement: &workflow.RequirementDecisionPayload{RequirementDecisionPackage: workflow.RequirementDecisionPackage{Intake: pkg.Intake, CandidateRevision: revision, DeltaDigest: pkg.DeltaDigest, ImpactDigest: pkg.ImpactDigest, Source: pkg.Source, Classification: workflow.RequirementClassificationPreserved, RedoStartReadiness: pkg.RedoStartReadiness, RedoRoute: pkg.RedoRoute, Impact: pkg.Impact, WorkDecisions: choices}, BaseRevision: ask.BaseRevision, Reason: "review the changed contract and confirm its current plan"}}}.WithRequirementDocument(document))
	d.drive()
	if d.run.Review.RouteConfirmed {
		t.Fatal("changed source retained its obsolete plan confirmation")
	}
	// The fresh proposal adds the changed diagnostic obligation.
	nextPlan := *commandPlan()
	nextPlan.Notes = []developmentplan.PlanNote{{Batch: "command", Reason: "The changed command contract adds the diagnostic obligation while retaining the original command boundary."}}
	nextPlan.Batches[0].DoD = append(nextPlan.Batches[0].DoD, developmentplan.DevelopmentCriterion{ID: "diagnostic", Description: "Invalid input reports its specific diagnostic"})
	var ready string
	for id, pending := range d.run.PendingActions {
		if pending.ReviewSeries == review.StartReadiness {
			ready = id
		}
	}
	if ready == "" {
		t.Fatal("readiness redo omitted the fresh round")
	}
	worker, issued := driverState(t, d).WorkerInput(ready, d.f.definition)
	if !issued {
		t.Fatal("new readiness has no original signed requirement points")
	}
	fixturePlanRequirements(&nextPlan, worker.RequirementPoints)
	d.receipt(ready)
	ev, err := workflow.NewReviewWorkerResultEvent(d.eventID(), ready, fixtureProvider, "new plan", workflow.ReviewResultEvidence{Action: review.StartReadiness, DispatchID: ready, RequirementRevision: revision, Status: "PASS", GranularityReview: &nextPlan, Findings: []review.Finding{}})
	if err != nil {
		t.Fatal(err)
	}
	d.submit(ev)
	verifyReviewFixture(t, d, ev)
	for _, input := range d.run.ValidationInputs {
		if input.Handler == "engine.development.batch.v6" {
			t.Fatal("new contract executed before plan confirmation")
		}
	}
	// The original route confirmation binds the fresh plan.
	d.confirmRoute(routeDecisionForGates([]string{"quality"}))
	d.drive()
	id, in := planBatchAction(d, "command")
	if id == old || in.Binding.Task == oldInput.Binding.Task || len(in.Development.Batch.DoD) != 2 {
		t.Fatal("direct reselection did not bind the new plan")
	}
}

// changeRoute revises the confirmed requirement and saves the gates for the
// regenerated route while carrying the original duties.
func (d *validationDriver) changeRoute(route developmentplan.RouteDecision) {
	d.t.Helper()
	d.configureRoute(&route)
	d.drive()
}

// unlockRouteByRequirementRedo confirms the current source's formatting change
// and carries every duty while reopening the route selection boundary.
func unlockRouteByRequirementRedo(d *validationDriver) {
	d.t.Helper()
	source := d.run.IntakeConfirmationReceipt.RequirementSource
	path := filepath.Join(d.f.root, source)
	document, err := os.ReadFile(path)
	if err != nil {
		d.t.Fatal(err)
	}
	document = append(document, '\n')
	if err := os.WriteFile(path, document, 0600); err != nil {
		d.t.Fatal(err)
	}
	choices := make([]WorkChoice, len(d.run.RequirementWork))
	for i := range choices {
		choices[i] = WorkChoice{Disposition: workflow.RequirementWorkCarry, Reason: "route redo carries every confirmed duty"}
	}
	request, err := d.f.PrepareControl(ControlInput{Request: workflow.ControlRequestRequirementChange, Requirement: &RequirementChangeInput{Classification: workflow.RequirementClassificationPreserved, Redo: []string{"start-readiness", "route"}, Work: choices, Impact: workflow.RequirementImpact{ChangedItems: []string{"document formatting"}, CarryReasons: []string{"all bound inputs preserve meaning"}}}})
	if err != nil {
		d.t.Fatal(err)
	}
	confirmation := request
	intake := confirmation.Intake
	if intake.Content != string(document) || intake.IntakeCandidate.RequirementSource != source || intake.RequirementDocument.Path != source || intake.Revision != intake.RequirementDocument.ContentDigest || intake.IntakeCandidate.RequirementRevision != intake.Revision {
		d.t.Fatal("route redo confirmation differs from its actual requirement source")
	}
	before := d.run.Revision
	_, d.run, err = submitControlWithHost(d.t, d.f, confirmation)
	if err != nil {
		d.t.Fatal(err)
	}
	state := driverState(d.t, d)
	if d.run.Revision != before+1 || d.run.Review.RequirementRevision != confirmation.Event.Request.Package.CandidateRevision || !reflect.DeepEqual(state.CurrentIntakeConfirmation(), &intake.IntakeCandidate) || !reflect.DeepEqual(state.Validation.Document, *intake.RequirementDocument) {
		d.t.Fatal("route redo did not bind its complete source and projection in one confirmation")
	}
	d.revision = state.RequirementRevision()
	d.drive()
	passPreDevelopmentReviews(d.t, d, commandPlan(), review.StartReadiness)
}

func materializeUnchangedCandidate(d *validationDriver, candidate qa.ValidationCandidate) {
	d.t.Helper()
	d.drive()
	if len(d.run.AdapterIntents) != 1 {
		d.t.Fatalf("expected one final candidate intent: %+v", d.run.AdapterIntents)
	}
	for id, intent := range d.run.AdapterIntents {
		if intent.Adapter.Operation != "op.candidate" {
			d.t.Fatal("unexpected adapter method")
		}
		var params workflow.CandidateParameters
		data, _ := json.Marshal(intent.Adapter.Params)
		if err := json.Unmarshal(data, &params); err != nil {
			d.t.Fatal(err)
		}
		if params.Stage != "REVIEW_READY" || params.Base != driverState(d.t, d).DevelopmentSnapshot() || !params.Finalize {
			d.t.Fatalf("unexpected materialization inputs: %+v", params)
		}
		// The development tree and approved artifacts were not edited. A native
		// immutable candidate therefore retains its exact identity and digest.
		evidence := workflow.CandidateEvidence{ParametersDigest: intent.PayloadDigest, WorkspaceID: params.WorkspaceID, Identity: candidate.Identity, Digest: candidate.Digest, Paths: params.Paths, TestOnly: true, ProductionViewEqual: true}
		evidence.GateView = gateReviewView(params)
		data, _ = json.Marshal(evidence)
		var values map[string]any
		_ = json.Unmarshal(data, &values)
		event, err := workflow.NewAdapterHostActionReceiptEvent(d.eventID(), id, "op.candidate", d.host(), intent.Correlation, intent.PayloadDigest, "EXECUTED", "", "", values)
		if err != nil {
			d.t.Fatal(err)
		}
		d.submit(event)
	}
}

func TestRequirementGateRedoPreservesCarriedQAExecution(t *testing.T) {
	if testkit.RunNativePackageTest(t) {
		return
	}
	for _, delivery := range []string{"completed", "in-flight", "staged", "retry", "terminal-first"} {
		t.Run(delivery, func(t *testing.T) {
			d := newValidationDriver(t, "blackbox", "quality")
			d.reviewReady()
			qa, qi := d.action("engine.qa.execution.v4")
			gate, gi := d.gateAction("quality")
			report := executionFor(qi)
			result := nativeExecutionResult(qi, workflow.ValidationResult{Binding: qi.Binding, Status: "PASS", Execution: &report})
			event := workflow.Event{ID: d.eventID(), Kind: workflow.KindWorkerResult, Result: &workflow.WorkerResultPayload{ActionID: qa, Provider: fixtureProvider, Outcome: workflow.OutcomePass, PayloadDigest: "executed-input-contract", Validation: &result}}
			operation, err := fixtureExecution(t, d.f, qa)
			if err != nil {
				t.Fatal(err)
			}
			if delivery == "completed" {
				d.receipt(qa)
				d.submit(event)
			}
			if delivery == "staged" {
				event.Result.Execution = operation.Ref
				d.submit(event)
			}
			if delivery == "terminal-first" {
				d.receipt(qa)
			}
			d.business(gate, workflow.ValidationResult{Binding: gi.Binding, Status: "PASS"})
			candidate := *d.run.Validation.Candidate
			priorPlan := driverState(t, d).ReadinessProposal()
			confirmValidationWork(d, gate)
			refreshValidationPlan(d, priorPlan)
			materializeUnchangedCandidate(d, candidate)
			d.reopen()
			d.drive()
			if delivery != "completed" {
				if delivery != "terminal-first" {
					d.receipt(qa)
				}
				if delivery == "retry" {
					d.submit(workflow.Event{Kind: workflow.KindWorkerResult, Result: &workflow.WorkerResultPayload{ActionID: qa, Provider: fixtureProvider, Outcome: workflow.OutcomeRuntimeError, FailureClass: "TRANSIENT_ENGINE_ERROR", PayloadDigest: "environment-interrupted"}})
					d.drive()
					qa, qi = d.action("engine.qa.execution.v4")
					report = executionFor(qi)
					result = nativeExecutionResult(qi, workflow.ValidationResult{Binding: qi.Binding, Status: "PASS", Execution: &report})
					event = workflow.Event{ID: d.eventID(), Kind: workflow.KindWorkerResult, Result: &workflow.WorkerResultPayload{ActionID: qa, Provider: fixtureProvider, Outcome: workflow.OutcomePass, PayloadDigest: "executed-input-contract", Validation: &result}}
					d.receipt(qa)
				}
				if delivery == "staged" {
					d.submit(fixtureExecutionFact(t, d.f, operation, workflow.ExecutionEnded, workflow.ExecutionCompleted, string(d.eventID())))
				}
				if delivery != "staged" {
					var accepted workflow.Acceptance
					if delivery == "terminal-first" {
						event.Result.Execution = operation.Ref
						ended := fixtureExecutionFact(t, d.f, operation, workflow.ExecutionEnded, workflow.ExecutionCompleted, string(d.eventID()))
						accepted, d.run, _, err = d.f.submit(event, "", false, *ended.Execution)
						if err != nil {
							t.Fatal(err)
						}
					} else {
						accepted = d.submit(event)
					}
					if accepted.Status != "ACCEPTED" {
						t.Fatalf("carried evidence rejected: %+v %+v", accepted, d.run.RejectedResults)
					}
				}
			}
			d.reopen()
			d.drive()
			wave := d.run.Validation.Waves[len(d.run.Validation.Waves)-1]
			for _, target := range wave.Targets {
				if target.Kind == "QA" && (target.Status != "PASS" || target.ResultAction != qa || target.Execution == nil || len(target.Execution.Records) != len(report.Records) || target.Execution.Records[0].Observation != report.Records[0].Observation) {
					t.Fatalf("carried QA lost evidence: %+v", target)
				}
				if target.Kind == "GATE" && (target.Status != "PENDING" || target.ResultAction != "" || target.Task == gi.Binding.Task) {
					t.Fatalf("redo inherited old gate: %+v", target)
				}
			}
			if wave.Status == "COMPLETE" {
				t.Fatal("fresh gate requirement was bypassed")
			}
			fresh, input := d.gateAction("quality")
			d.business(fresh, workflow.ValidationResult{Binding: input.Binding, Status: "PASS"})
			d.reopen()
			d.drive()
			if d.run.Validation.Waves[len(d.run.Validation.Waves)-1].Status != "COMPLETE" {
				t.Fatal("carried QA and fresh gate failed to join")
			}
			if delivery != "completed" && d.run.Validation.Waves[0].Status != "INVALIDATED" {
				t.Fatal("old wave revived")
			}
		})
	}
}

func TestRequirementCarryPreservesRequiredAffectedExecution(t *testing.T) {
	t.Parallel()
	d, finding, wave := validationWithGateFinding(t)
	original := d.run.Validation.Waves[0].Candidate.Identity
	resolveGateFinding(d, finding, wave)
	id, in := d.action("engine.repair.v7")
	repair := gateRepairResult(in)
	repair.Development.AffectedCases = []string{"invalid"}
	repair.Development.CaseRuns[0].CaseID = "invalid"
	d.business(id, repair)
	d.verifyRepair(repair)
	d.materialize()
	d.materialize()
	d.recordExecutionScope(qa.ReviewBlackbox, "invalid")
	d.drive()
	d.changeRoute(routeDecisionForGates([]string{"blackbox", "quality", "security"}))
	d.reopen()
	d.drive()
	id, in = d.action("engine.qa.execution.v4")
	if in.Execution.Scope != qa.ScopeAffected {
		t.Fatal("setup needs AFFECTED")
	}
	report := executionFor(in)
	for i := range report.Records {
		if report.Records[i].CaseID == "normal" {
			report.Records[i].Provenance = qa.ProvenanceInherited
			report.Records[i].InheritedFromCandidate = original
			report.Records[i].ReuseEvidence = "unchanged normal input verified against original candidate"
			report.Records[i].Procedure = ""
			report.Records[i].Observation = ""
			report.Records[i].Comparison = ""
		}
	}
	carriedAction := id
	interruptedWave := d.run.Validation.Waves[len(d.run.Validation.Waves)-1].ID
	d.business(id, nativeExecutionResult(in, workflow.ValidationResult{Binding: in.Binding, Status: "PASS", Execution: &report}))
	gate, _ := d.gateAction("security")
	candidate := *d.run.Validation.Candidate
	priorPlan := driverState(t, d).ReadinessProposal()
	confirmValidationWork(d, gate)
	refreshValidationPlan(d, priorPlan)
	materializeUnchangedCandidate(d, candidate)
	d.reopen()
	d.drive()
	carriedWave := d.run.Validation.Waves[len(d.run.Validation.Waves)-1]
	if carriedWave.Scope != qa.ScopeAffected {
		t.Fatal("requirement carry changed execution scope")
	}
	for _, target := range carriedWave.Targets {
		if target.Kind == "QA" && (target.ResultAction != carriedAction || target.Execution == nil || target.Execution.Binding.Scope != qa.ScopeAffected || !reflect.DeepEqual(target.Execution.Records, report.Records)) {
			t.Fatal("current projection lost original affected evidence")
		}
	}
	snapshot, err := d.f.engine.Load()
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(snapshot.State.Results[carriedAction].Validation.Execution, &report) {
		t.Fatal("raw carried execution was rewritten")
	}
	for _, prior := range d.run.Validation.Waves {
		if prior.ID == interruptedWave && (prior.Status != "INVALIDATED" || prior.Counted) {
			t.Fatal("interrupted wave was revived or counted")
		}
	}
	id, in = d.gateAction("security")
	d.business(id, workflow.ValidationResult{Binding: in.Binding, Status: "PASS"})
	d.drive()
	current := d.run.Validation.Waves[len(d.run.Validation.Waves)-1]
	d.reopen()
	d.assertRequiredValidationComplete(qa.ScopeAffected)
	current = d.run.Validation.Waves[len(d.run.Validation.Waves)-1]
	if current.Candidate != candidate {
		t.Fatal("required validation changed the carried candidate")
	}
	for _, target := range current.Targets {
		if target.Kind == "QA" && (target.ResultAction != carriedAction || target.Execution == nil || !reflect.DeepEqual(target.Execution.Records, report.Records)) {
			t.Fatal("completion did not retain original approved affected execution")
		}
	}
	counted := 0
	for _, completed := range d.run.Validation.Waves {
		if completed.Counted {
			counted++
		}
	}
	if counted != 1 {
		t.Fatalf("pure P2 repair consumed extra business waves: %d", counted)
	}
}

// Explicit carry retains original delivery facts while the confirmed document
// is assembled into its own candidate through the native receipt owner.
func TestDeliveredCandidateRequalifiesAfterExplicitCarry(t *testing.T) {
	requireEndToEnd(t)
	t.Parallel()
	root := t.TempDir()
	identities := snapshotRepoCommits(t, root, "implementation", "review input")
	d := completePromotionPipeline(t, nil, root, identities[0])
	final, err := d.f.PrepareCandidate("confirmed delivery")
	if err != nil {
		t.Fatal(err)
	}
	d.run, err = d.f.Show()
	if err != nil {
		t.Fatal(err)
	}
	old, err := d.f.engine.Load()
	if err != nil {
		t.Fatal(err)
	}
	original := old.State.CandidatePromotion
	priorPlan := driverState(t, d).ReadinessProposal()
	confirmValidationWork(d, "")
	refreshValidationPlan(d, priorPlan)
	d.reopen()
	d.drive()
	current, err := d.f.currentOrTerminalState()
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(current.State.Validation.Waves[0], old.State.Validation.Waves[0]) || !reflect.DeepEqual(current.State.DispatchBindings, old.State.DispatchBindings) {
		t.Fatal("original wave or raw worker identity changed")
	}
	for action, result := range old.State.Results {
		if !reflect.DeepEqual(current.State.Results[action], result) {
			t.Fatal("carried raw result changed", action)
		}
	}
	for action, result := range current.State.Results {
		if _, carried := old.State.Results[action]; !carried && (result.Review == nil || result.Review.Action != review.StartReadiness || result.Review.RequirementRevision != current.State.RequirementRevision()) {
			t.Fatal("delivery requalification introduced a result beyond its fresh technical review", action)
		}
	}
	for action, receipt := range old.State.HostActionReceipts {
		if !reflect.DeepEqual(current.State.HostActionReceipts[action], receipt) {
			t.Fatal("original native receipt changed")
		}
	}
	originalReceipt := current.State.HostActionReceipts[original.OperationID]
	var originalEvidence workflow.CandidateEvidence
	body, err := json.Marshal(originalReceipt.AdapterEvidence.Values)
	if err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(body, &originalEvidence); err != nil || !reflect.DeepEqual(originalEvidence.Promotion, original) {
		t.Fatal("assembly changed an executed native delivery fact", err)
	}
	if count, err := d.f.vcs.CommitCount(identities[0], final); err != nil || count != 1 {
		t.Fatalf("original delivery interval = %d %v", count, err)
	}
	wave := current.State.Validation.Waves[len(current.State.Validation.Waves)-1]
	if !current.State.FinalValidationComplete(d.f.definition) || wave.Candidate == old.State.Validation.Waves[0].Candidate || wave.Scope != qa.ScopeAffected || wave.Generation == old.State.Validation.Waves[0].Generation || current.State.RequirementAssemblyReceipt(&current.State.Validation.Waves[0], &wave) == "" {
		t.Fatal("new confirmed document lacks exact authorized candidate inheritance")
	}
	for _, target := range wave.Targets {
		// The complete checks run again because the delivered document differs.
		if target.Kind == "QA" && target.Execution != nil {
			for _, row := range target.Execution.Records {
				if row.Provenance != qa.ProvenanceInherited {
					t.Fatal("assembly claims a new execution of a case")
				}
			}
		}
	}
	delivered := current.State.PromotedSnapshot
	if d.run.Termination == nil {
		delivered, err = d.f.PrepareCandidate("confirmed requirement delivery")
		if err != nil {
			t.Fatal(err)
		}
	}
	if delivered == final {
		t.Fatal("confirmed document did not produce a new delivery")
	}
	if count, err := d.f.vcs.CommitCount(identities[0], delivered); err != nil || count != 1 {
		t.Fatalf("new delivery interval = %d %v", count, err)
	}
	current, err = d.f.currentOrTerminalState()
	if err != nil {
		t.Fatal(err)
	}
	for action, receipt := range old.State.HostActionReceipts {
		if !reflect.DeepEqual(current.State.HostActionReceipts[action], receipt) {
			t.Fatal("new promotion rewrote old receipt")
		}
	}
	body, err = os.ReadFile(filepath.Join(root, "requirements.md"))
	if err != nil || string(body) != validationDocument+"\n" {
		t.Fatalf("confirmed document was not delivered: %v", err)
	}
}

func TestRequirementRedoStopsOriginalExecutionBeforeReplacement(t *testing.T) {
	requireEndToEnd(t)
	t.Parallel()
	for _, status := range []string{"spawned", "awaiting-result", "unknown", "attached", "not-started", "failed"} {
		t.Run(status, func(t *testing.T) {
			root := t.TempDir()
			base := snapshotRepoCommits(t, root)[0]
			d := plannedValidationDriverAtVCS(t, root, fixtureProvider, nil, base, nil, commandPlan(), "blackbox")
			action, _ := d.action("engine.development.batch.v6")
			before, err := d.f.engine.Load()
			if err != nil {
				t.Fatal(err)
			}
			original := before.State.PendingActions()[action]
			attempt := before.State.ActiveAttempts()[original.Task]
			operation, err := fixtureExecution(t, d.f, action)
			if err != nil {
				t.Fatal(err)
			}
			if status == "spawned" || status == "awaiting-result" {
				d.submit(fixtureExecutionFact(t, d.f, operation, workflow.ExecutionStarted, "", string(d.eventID())))
			}
			if status == "awaiting-result" {
				d.submit(fixtureExecutionFact(t, d.f, operation, workflow.ExecutionEnded, workflow.ExecutionCompleted, string(d.eventID())))
			}
			if status == "unknown" || status == "attached" {
				fact := executionStarted(t, operation)
				fact.Kind, fact.Reference = workflow.ExecutionStartUncertain, workflow.NativeHandle{}
				fact.Reason = "original creation reply unavailable"
				d.submit(executionEvent(t, fact))
				if status == "attached" {
					d.submit(fixtureExecutionFact(t, d.f, operation, workflow.ExecutionStarted, "", string(d.eventID())))
					d.submit(fixtureExecutionFact(t, d.f, operation, workflow.ExecutionEnded, workflow.ExecutionInterrupted, string(d.eventID())))
				}
			}
			if status == "not-started" {
				fact := executionStarted(t, operation)
				fact.Kind, fact.Reference = workflow.ExecutionNotStarted, workflow.NativeHandle{}
				fact.Reason = "original creation lookup confirms no activation"
				d.submit(executionEvent(t, fact))
			}
			path := filepath.Join(root, "requirements.md")
			raw, err := os.ReadFile(path)
			if err != nil {
				t.Fatal(err)
			}
			if err = os.WriteFile(path, append(raw, '\n'), 0600); err != nil {
				t.Fatal(err)
			}
			choices := make([]WorkChoice, len(d.run.RequirementWork))
			for i, w := range d.run.RequirementWork {
				choice := workflow.RequirementWorkCarry
				if w.ActionID == action {
					choice = workflow.RequirementWorkRedo
				}
				choices[i] = WorkChoice{Disposition: choice, Reason: "Explicitly replace unfinished implementation and carry independent duty"}
			}
			candidate, err := d.f.PrepareControl(ControlInput{Request: workflow.ControlRequestRequirementChange, Requirement: &RequirementChangeInput{Classification: workflow.RequirementClassificationPreserved, Redo: []string{"start-readiness", "route"}, Work: choices, Impact: workflow.RequirementImpact{ChangedItems: []string{"requirement formatting and implementation replay"}, CarryReasons: []string{"independent QA design remains applicable"}}}})
			if err != nil {
				t.Fatal(err)
			}
			if status == "failed" {
				barrier, err := d.f.PrepareControl(ControlInput{Request: workflow.ControlRequestRequirementChange})
				if err != nil {
					t.Fatal(err)
				}
				_, d.run, err = submitControlWithHost(d.t, d.f, barrier)
				if err != nil {
					t.Fatal(err)
				}
				fact := executionStarted(t, operation)
				fact.Kind, fact.Reference = workflow.ExecutionStartFailed, workflow.NativeHandle{}
				fact.Reason = "original native creation rejected before creating a child"
				d.submit(executionEvent(t, fact))
				candidate, err = d.f.PrepareControl(candidate.Input)
				if err != nil {
					t.Fatal(err)
				}
			}
			_, d.run, err = submitControlWithHost(d.t, d.f, candidate)
			if err != nil {
				t.Fatal(err)
			}
			d.reopen()
			after, err := d.f.engine.Load()
			if err != nil {
				t.Fatal(err)
			}
			obsolete := after.State.ObsoleteActions[action]
			if obsolete.AttemptID != attempt.ID || !reflect.DeepEqual(after.State.Attempts[obsolete.AttemptID].Bindings, attempt.Bindings) || !reflect.DeepEqual(after.State.Attempts[obsolete.AttemptID].Plan, attempt.Plan) {
				t.Fatal("lost original complete carrier", obsolete, attempt)
			}
			if _, material := d.run.WorkerMaterials[action]; material {
				t.Fatal("obsolete execution still has launch material")
			}
			if _, worker := after.State.WorkerInput(action, d.f.definition); worker {
				t.Fatal("obsolete execution still admitted")
			}
			if _, replacement := after.State.PendingActions()[obsolete.ReplacedBy]; replacement && status != "failed" && status != "attached" && status != "not-started" && status != "awaiting-result" {
				t.Fatal("replacement issued before stop", obsolete)
			}
			assertStopped := func(withLate bool) {
				d.drive()
				refreshValidationPlan(d, commandPlan())
				d.drive()
				d.reopen()
				final, err := d.f.engine.Load()
				if err != nil {
					t.Fatal(err)
				}
				if _, pending := final.State.PendingActions()[action]; pending {
					t.Fatal("stopped original remains pending")
				}
				if _, ended := final.State.EndedAttempts()[original.Task]; ended {
					t.Fatal("stopped original remains awaiting result")
				}
				if _, replacement := final.State.PendingActions()[obsolete.ReplacedBy]; !replacement {
					t.Fatal("exact stop did not release replacement", d.run.Next, final.State.Tasks)
				}
				if !reflect.DeepEqual(final.State.ObsoleteActions[action], obsolete) {
					t.Fatal("stop replaced original identity evidence", final.State.ObsoleteActions[action], obsolete)
				}
				if withLate && (len(final.State.ObsoleteResults[action]) != 1 || final.State.ObsoleteResults[action][0].PayloadDigest != "original-late-result") {
					t.Fatal("late original raw evidence lost")
				}
			}
			if status == "failed" || status == "attached" || status == "not-started" {
				assertStopped(false)
				return
			}
			late, err := workflow.NewWorkerResultEvent(d.eventID(), action, d.host(), workflow.OutcomeRuntimeError, "original-late-result", definition.FailureTransientEngine)
			if err != nil {
				t.Fatal(err)
			}
			late.Result.Execution = operation.Ref
			if acceptance := d.submit(late); acceptance.Status != "OBSOLETE_RESULT" {
				t.Fatal("late result advanced original duty", acceptance)
			}
			if status == "awaiting-result" {
				_, execution, err := driverState(t, d).Execution(operation.Ref)
				if err != nil || execution.Termination() == nil || execution.Termination().Cause != workflow.ExecutionCompleted {
					t.Fatal("redo replaced the original completion observation", execution, err)
				}
				assertStopped(true)
				return
			}
			if status == "unknown" {
				_, unknown, err := driverState(t, d).Execution(operation.Ref)
				if err != nil || unknown.Observed == nil || unknown.Observed.Kind != workflow.ExecutionStartUncertain || unknown.Reference.Provider != "" {
					t.Fatal("unknown original lost", unknown, err)
				}
				d.submit(fixtureExecutionFact(t, d.f, operation, workflow.ExecutionStarted, "", string(d.eventID())))
				d.submit(fixtureExecutionFact(t, d.f, operation, workflow.ExecutionEnded, workflow.ExecutionInterrupted, string(d.eventID())))
				assertStopped(true)
				return
			}
			after, err = d.f.engine.Load()
			if err != nil {
				t.Fatal(err)
			}
			var terminate workflow.HostActionIntent
			for _, intent := range after.State.PendingHostActions {
				if intent.Terminate != nil && intent.Terminate.Execution == operation.Ref {
					terminate = intent
				}
			}
			if terminate.ActionID == "" || terminate.Terminate.Execution != operation.Ref {
				t.Fatal("missing exact termination", terminate, operation.Ref)
			}
			after, err = d.f.engine.Load()
			if err != nil {
				t.Fatal(err)
			}
			if _, replacement := after.State.PendingActions()[obsolete.ReplacedBy]; replacement {
				t.Fatal("late result released replacement without stop")
			}
			wrong := fixtureExecutionFact(t, d.f, operation, workflow.ExecutionEnded, workflow.ExecutionInterrupted, string(d.eventID()))
			var handle map[string]any
			if err := json.Unmarshal(wrong.Execution.Reference.Payload, &handle); err != nil {
				t.Fatal(err)
			}
			handle["session"] = "another-native-child"
			wrong.Execution.Reference.Payload, err = json.Marshal(handle)
			if err != nil {
				t.Fatal(err)
			}
			if _, _, err = d.f.Submit(wrong); err == nil {
				t.Fatal("wrong stop identity admitted")
			}
			unchanged, err := d.f.engine.Load()
			if err != nil || !reflect.DeepEqual(after, unchanged) {
				t.Fatal("wrong stop changed state", err)
			}
			stop := fixtureExecutionFact(t, d.f, operation, workflow.ExecutionEnded, workflow.ExecutionInterrupted, string(d.eventID()))
			d.submit(stop)
			d.submit(stop)
			assertStopped(true)
		})
	}
}

func TestRequirementRedoReviewSeriesWaitForOriginalStop(t *testing.T) {
	requireEndToEnd(t)
	t.Parallel()
	for _, kind := range []review.Action{review.ProductReview, review.StartReadiness} {
		for _, terminal := range []bool{false, true} {
			name := string(kind)
			if terminal {
				name += "/awaiting-result"
			}
			t.Run(name, func(t *testing.T) {
				root := t.TempDir()
				base := snapshotRepoCommits(t, root)[0]
				d := startValidationDriverAtVCS(t, root, fixtureProvider, nil, base, nil)
				if kind == review.StartReadiness {
					passPreDevelopmentReviews(t, d, commandPlan(), review.ProductReview)
				}
				var action string
				for id, pending := range d.run.PendingActions {
					if pending.ReviewSeries == kind {
						action = id
					}
				}
				if action == "" {
					t.Fatal("missing original series")
				}
				d.receipt(action)
				initial, err := d.f.engine.Load()
				if err != nil {
					t.Fatal(err)
				}
				original := initial.State.PendingActions()[action]
				attempt := initial.State.ActiveAttempts()[original.Task]
				operation, err := fixtureExecution(t, d.f, action)
				if err != nil {
					t.Fatal(err)
				}
				if terminal {
					d.submit(fixtureExecutionFact(t, d.f, operation, workflow.ExecutionEnded, workflow.ExecutionCompleted, string(d.eventID())))
				}
				path := filepath.Join(root, "requirements.md")
				raw, err := os.ReadFile(path)
				if err != nil {
					t.Fatal(err)
				}
				if err = os.WriteFile(path, append(raw, '\n'), 0600); err != nil {
					t.Fatal(err)
				}
				candidate, err := d.f.PrepareControl(ControlInput{Request: workflow.ControlRequestRequirementChange, Requirement: &RequirementChangeInput{Classification: workflow.RequirementClassificationPreserved, Redo: []string{string(kind)}, Impact: workflow.RequirementImpact{ChangedItems: []string{"formatting with explicit fresh review"}, CarryReasons: []string{"unchanged other series"}}}})
				if err != nil {
					t.Fatal(err)
				}
				_, d.run, err = submitControlWithHost(d.t, d.f, candidate)
				if err != nil {
					t.Fatal(err)
				}
				d.reopen()
				after, err := d.f.engine.Load()
				if err != nil {
					t.Fatal(err)
				}
				obsolete := after.State.ObsoleteActions[action]
				if obsolete.AttemptID != attempt.ID || !after.State.Attempts[obsolete.AttemptID].Bindings.Equal(attempt.Bindings) || after.State.Attempts[obsolete.AttemptID].Plan != attempt.Plan {
					t.Fatal("review carrier lost", obsolete, attempt)
				}
				for id, pending := range after.State.PendingActions() {
					if !terminal && id != action && pending.ReviewSeries == kind {
						t.Fatal("fresh review issued before original stop")
					}
				}
				var termination workflow.HostActionIntent
				for _, intent := range after.State.PendingHostActions {
					if intent.Terminate != nil && intent.Terminate.Execution == operation.Ref {
						termination = intent
					}
				}
				if terminal && termination.Terminate != nil || !terminal && termination.Terminate == nil {
					t.Fatal("missing review termination", termination)
				}
				d.completeWorkerTerminations()
				d.reopen()
				d.drive()
				after, err = d.f.engine.Load()
				if err != nil {
					t.Fatal(err)
				}
				fresh := false
				for id, pending := range after.State.PendingActions() {
					if id != action && pending.ReviewSeries == kind {
						fresh = true
					}
				}
				if !fresh {
					t.Fatal("stopped review did not unlock original fresh obligation", d.run.Next)
				}
				if !reflect.DeepEqual(after.State.ObsoleteActions[action], obsolete) {
					t.Fatal("review stop lost carrier")
				}
			})
		}
	}
}
func TestRequirementRedoTracksLatestReplacementAndPreservesIndependentWorker(t *testing.T) {
	requireEndToEnd(t)
	t.Parallel()
	root := t.TempDir()
	base := snapshotRepoCommits(t, root)[0]
	d := plannedValidationDriverAtVCS(t, root, fixtureProvider, nil, base, nil, commandPlan(), "blackbox")
	action, _ := d.action("engine.development.batch.v6")
	qa, _ := d.action("engine.qa.design.v6")
	d.receipt(action)
	initial, err := d.f.engine.Load()
	if err != nil {
		t.Fatal(err)
	}
	original := initial.State.PendingActions()[action]
	independent := initial.State.PendingActions()[qa]
	independentAttempt := initial.State.ActiveAttempts()[independent.Task]

	var latest string
	for iteration := 0; iteration < 2; iteration++ {
		path := filepath.Join(root, "requirements.md")
		raw, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		if err = os.WriteFile(path, append(raw, '\n'), 0600); err != nil {
			t.Fatal(err)
		}
		choices := make([]WorkChoice, len(d.run.RequirementWork))
		for i, w := range d.run.RequirementWork {
			choice := workflow.RequirementWorkCarry
			if w.Task.Step == original.Task.Step {
				choice = workflow.RequirementWorkRedo
			}
			choices[i] = WorkChoice{Disposition: choice, Reason: "Replace the current implementation obligation only"}
		}
		candidate, err := d.f.PrepareControl(ControlInput{Request: workflow.ControlRequestRequirementChange, Requirement: &RequirementChangeInput{Classification: workflow.RequirementClassificationPreserved, Redo: []string{"start-readiness", "route"}, Work: choices, Impact: workflow.RequirementImpact{ChangedItems: []string{"implementation replay"}, CarryReasons: []string{"independent QA design unchanged"}}}})
		if err != nil {
			t.Fatal(err)
		}
		_, d.run, err = submitControlWithHost(d.t, d.f, candidate)
		if err != nil {
			t.Fatal(err)
		}
		d.reopen()
		current, err := d.f.engine.Load()
		if err != nil {
			t.Fatal(err)
		}
		if current.State.PendingActions()[qa] != independent || !reflect.DeepEqual(current.State.ActiveAttempts()[independent.Task], independentAttempt) {
			t.Fatal("redo changed independent original execution")
		}
		for id, pending := range current.State.PendingActions() {
			if id != action && pending.Task.Step == original.Task.Step {
				t.Fatal("replacement issued before original stopped")
			}
		}
		for _, w := range d.run.RequirementWork {
			if w.Task.Step == original.Task.Step {
				latest = w.ActionID
			}
		}
		if latest == "" || latest == action {
			t.Fatal("missing current queued replacement")
		}
	}
	d.completeWorkerTerminations()
	d.drive()
	refreshValidationPlan(d, commandPlan())
	d.drive()
	d.reopen()
	final, err := d.f.engine.Load()
	if err != nil {
		t.Fatal(err)
	}
	if _, issued := final.State.PendingActions()[latest]; !issued {
		t.Fatal("stopping original failed to release latest confirmed replacement", latest, d.run.Next)
	}
	if final.State.PendingActions()[qa] != independent || !reflect.DeepEqual(final.State.ActiveAttempts()[independent.Task], independentAttempt) {
		t.Fatal("stop changed independent carried work")
	}
}
