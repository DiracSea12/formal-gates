package app

import (
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"

	"formal-gates/internal/engine/definition"
	"formal-gates/internal/engine/plan"
	"formal-gates/internal/engine/qa"
	"formal-gates/internal/engine/review"
	"formal-gates/internal/engine/testkit"
	"formal-gates/internal/engine/vcs"
	"formal-gates/internal/engine/workflow"
)

func validationWithGateFinding(t *testing.T, drivers ...*validationDriver) (*validationDriver, string, string) {
	t.Helper()
	var d *validationDriver
	if len(drivers) > 0 {
		d = drivers[0]
	} else {
		d = newValidationDriver(t, "blackbox", "quality")
	}
	d.reviewReady()
	id, in := d.action("engine.qa.execution.v4")
	r := executionFor(in)
	d.business(id, nativeExecutionResult(in, workflow.ValidationResult{Binding: in.Binding, Status: "PASS", Execution: &r}))
	id, in = d.gateAction("quality")
	d.business(id, workflow.ValidationResult{Binding: in.Binding, Status: "FAIL", Findings: []review.Finding{{Severity: "P2", Message: "valid output order differs from documented order"}}})
	d.drive()
	w := d.run.Validation.Waves[len(d.run.Validation.Waves)-1]
	if w.Status != "ADJUDICATING" {
		t.Fatalf("setup expected adjudication, got %s", w.Status)
	}
	for id, f := range d.run.Validation.Findings {
		if f.WaveID == w.ID {
			return d, id, w.ID
		}
	}
	t.Fatal("missing original finding")
	return nil, "", ""
}
func resolveGateFinding(d *validationDriver, finding, subject string) {
	resolveGateFindingWithoutAdvance(d, finding, subject)
	d.drive()
}
func resolveGateFindingWithoutAdvance(d *validationDriver, finding, subject string) {
	d.adjudicate(subject, gateFindingResolution(finding))
}
func gateFindingResolution(finding string) workflow.FindingResolution {
	return workflow.FindingResolution{FindingID: finding, Decision: "NEW", RootCause: "output order", Severity: "P2", Reason: "observed ordering mismatch"}
}
func gateRepairResult(in workflow.ValidationInput) workflow.ValidationResult {
	return workflow.ValidationResult{Binding: in.Binding, Status: "PASS", Development: &workflow.DevelopmentEvidence{Paths: []string{"app.go"}, Summary: "apply documented ordering", AffectedCases: []string{"normal"}, CaseRuns: []workflow.RepairCaseEvidence{{Mode: qa.ReviewBlackbox, CaseID: "normal", Result: qa.ExecutedPass, Procedure: "run app valid-input", Observation: "ordered output", Comparison: "matches documented order"}}}}
}
func TestRouteAdditionPreservesFindingOwnership(t *testing.T) {
	t.Parallel()
	d, finding, oldID := validationWithGateFinding(t)
	oldDigest := d.run.Validation.Waves[0].ExpectedDigest
	d.changeRoute(routeDecisionForGates([]string{"blackbox", "quality", "security"}))
	d.reopen()
	d.drive()
	id, in := d.gateAction("security")
	d.business(id, workflow.ValidationResult{Binding: in.Binding, Status: "PASS"})
	d.drive()
	w := d.run.Validation.Waves[len(d.run.Validation.Waves)-1]
	if w.Status != "ADJUDICATING" {
		t.Fatalf("original FAIL lost or unnecessary QA replay: %s", w.Status)
	}
	if len(d.run.Validation.Findings) != 1 || d.run.Validation.Findings[finding].WaveID != oldID || d.run.Validation.Waves[0].ExpectedDigest != oldDigest {
		t.Fatal("route update rewrote/duplicated original evidence")
	}
	resolveGateFinding(d, finding, w.ID)
	_, in = d.action("engine.repair.v7")
	if in.Binding.Candidate != w.Candidate.Identity {
		t.Fatal("repair candidate changed without a repair")
	}
	if len(d.run.Validation.Problems) != 1 {
		t.Fatal("original problem was lost or duplicated")
	}
}
func TestRouteAdditionPreservesIssuedRepair(t *testing.T) {
	t.Parallel()
	d, finding, oldID := validationWithGateFinding(t)
	resolveGateFinding(d, finding, oldID)
	repairID, repairInput := d.action("engine.repair.v7")
	d.receipt(repairID)
	d.changeRoute(routeDecisionForGates([]string{"blackbox", "quality", "security"}))
	d.reopen()
	d.drive()
	id, in := d.action("engine.repair.v7")
	if id != repairID || in.Binding != repairInput.Binding {
		t.Fatal("route addition replaced an already issued repair obligation")
	}
	result := gateRepairResult(repairInput)
	a := d.submit(workflow.Event{Kind: workflow.KindWorkerResult, Result: &workflow.WorkerResultPayload{ActionID: repairID, Provider: fixtureProvider, Outcome: workflow.OutcomePass, PayloadDigest: "repair-result", Validation: &result}})
	if a.Status != "ACCEPTED" {
		t.Fatalf("original repair was not accepted: %s", a.Status)
	}
	d.verifyRepair(result)
	d.materialize()
	d.materialize()
	d.reopen()
	d.drive()
	d.gateAction("security")
	w := d.run.Validation.Waves[len(d.run.Validation.Waves)-1]
	if w.Candidate.Identity == repairInput.Binding.Candidate || w.Status == "COMPLETE" {
		t.Fatal("new route was not pending against repaired candidate")
	}
	if len(d.run.Validation.Problems) != 1 {
		t.Fatal("existing repair problem was lost or duplicated")
	}
}

func TestThawDoesNotReviveRetiredRepair(t *testing.T) {
	t.Parallel()
	for _, replacement := range []bool{false, true} {
		t.Run(map[bool]string{false: "original", true: "replacement"}[replacement], func(t *testing.T) {
			d, finding, oldID := validationWithGateFinding(t)
			resolveGateFinding(d, finding, oldID)
			oldRepair, _ := d.action("engine.repair.v7")
			if replacement {
				priorPlan := driverState(t, d).ReadinessProposal()
				confirmValidationWork(d, oldRepair)
				refreshValidationPlan(d, priorPlan)
				d.materialize()
				current, _ := d.action("engine.repair.v7")
				if current == oldRepair {
					t.Fatal("REDO retained original dispatch")
				}
				oldRepair = current
			}
			d.chooseValidation(workflow.ValidationRequest{Kind: "THAW", Mode: qa.ReviewBlackbox, Category: "CASE_EXECUTABILITY", AffectedCases: []string{"normal"}}, "")
			d.reopen()
			d.drive()
			for action, input := range d.run.ValidationInputs {
				if input.Handler == "engine.repair.v7" {
					t.Errorf("THAW revived canceled repair %s as %s with task %s", oldRepair, action, input.Binding.Task.String())
				}
			}
			d.action("engine.qa.design.v6")
		})
	}
}

func TestRouteAdditionPreservesIssuedReview(t *testing.T) {
	t.Parallel()
	d := newValidationDriver(t, "blackbox", "quality")
	id, in := d.action("engine.qa.design.v6")
	m := simpleManifest(in)
	d.business(id, workflow.ValidationResult{Binding: in.Binding, Status: "PASS", Manifest: &m})
	d.drive()
	reviewID, reviewInput := d.action("engine.qa.review.rationale.v2")
	r := approvedReview(m)
	d.changeRoute(routeDecisionForGates([]string{"blackbox", "quality", "security"}))
	d.reopen()
	d.drive()
	d.receipt(reviewID)
	a := d.submit(workflow.Event{Kind: workflow.KindWorkerResult, Result: &workflow.WorkerResultPayload{ActionID: reviewID, Provider: fixtureProvider, Outcome: workflow.OutcomePass, PayloadDigest: "same-approved-cases", Validation: &workflow.ValidationResult{Binding: reviewInput.Binding, Status: "PASS", Review: &r}}})
	if a.Status != "ACCEPTED" {
		t.Fatalf("ordinary gate addition rejected unchanged in-flight QA review: %s", a.Status)
	}
	id, in = d.action("engine.development.batch.v6")
	d.business(id, workflow.ValidationResult{Binding: in.Binding, Status: "PASS", Development: &workflow.DevelopmentEvidence{Completion: commandCompletion(), Paths: []string{"app.go"}, Summary: "validate inputs"}})
	d.materialize()
	d.materialize()
	d.drive()
	d.gateAction("security")
}

func TestRepeatedRouteKeepsFrozenObligation(t *testing.T) {
	t.Parallel()
	d := newValidationDriver(t, "blackbox", "quality")
	d.reviewReady()
	before := driverState(t, d)
	original := d.run.Validation.Waves[len(d.run.Validation.Waves)-1]
	for i := 0; i < 2; i++ {
		d.changeRoute(routeDecisionForGates([]string{"blackbox", "quality"}))
		d.reopen()
		d.drive()
	}
	current := d.run.Validation.Waves[len(d.run.Validation.Waves)-1]
	after := driverState(t, d)
	if d.run.Validation.Waves[0].ID != original.ID || d.run.Validation.Waves[0].ExpectedDigest != original.ExpectedDigest || current.Candidate != original.Candidate || current.Scope != original.Scope || current.Generation != after.Validation.Generation || current.RequirementRevision != after.RequirementRevision() {
		t.Fatal("confirmed revision changed original evidence or failed to bind current qualification")
	}
	for key, target := range original.Targets {
		if current.Targets[key] == nil || current.Targets[key].Task != target.Task || !reflect.DeepEqual(before.ActiveAttempts()[target.Task], after.ActiveAttempts()[target.Task]) {
			t.Fatal("unchanged responsibility replaced its original task or attempt")
		}
	}
	for action, result := range before.Results {
		if !reflect.DeepEqual(result, after.Results[action]) {
			t.Fatal("revision carry rewrote original result evidence")
		}
	}
	for id, event := range before.Events {
		if !reflect.DeepEqual(event, after.Events[id]) {
			t.Fatal("new requirement facts rewrote an accepted event")
		}
	}
	id, in := d.action("engine.qa.execution.v4")
	report := executionFor(in)
	d.business(id, nativeExecutionResult(in, workflow.ValidationResult{Binding: in.Binding, Status: "PASS", Execution: &report}))
	id, in = d.gateAction("quality")
	d.business(id, workflow.ValidationResult{Binding: in.Binding, Status: "PASS"})
	d.drive()
	if d.run.Validation.Waves[len(d.run.Validation.Waves)-1].Status != "COMPLETE" {
		t.Fatal("identical decision prevented normal completion")
	}
}

func TestAddedGateRebuildsCollectingValidation(t *testing.T) {
	t.Parallel()
	d := newValidationDriver(t, "blackbox", "quality")
	d.reviewReady()
	d.changeRoute(routeDecisionForGates([]string{"blackbox", "quality", "security"}))
	d.reopen()
	d.drive()
	id, in := d.action("engine.qa.execution.v4")
	r := executionFor(in)
	d.business(id, nativeExecutionResult(in, workflow.ValidationResult{Binding: in.Binding, Status: "PASS", Execution: &r}))
	id, in = d.gateAction("quality")
	d.business(id, workflow.ValidationResult{Binding: in.Binding, Status: "PASS"})
	d.drive()
	w := d.run.Validation.Waves[len(d.run.Validation.Waves)-1]
	gates := []string{}
	for _, target := range w.Targets {
		if target.Gate != "" {
			gates = append(gates, target.Gate)
		}
	}
	t.Logf("confirmed selected gates=%v; frozen targets=%v; wave=%s next=%s", d.run.Review.SelectedGates, gates, w.Status, d.run.Next.Kind)
	if w.Status == "COMPLETE" {
		t.Fatal("validation completed without running newly confirmed security gate")
	}
}

func TestRouteAdditionPreservesIssuedDesign(t *testing.T) {
	t.Parallel()
	d := newValidationDriver(t, "blackbox", "quality")
	id, in := d.action("engine.qa.design.v6")
	manifest := simpleManifest(in)
	d.changeRoute(routeDecisionForGates([]string{"blackbox", "quality", "security"}))
	d.reopen()
	currentID, current := d.action("engine.qa.design.v6")
	if currentID != id || current.Binding != in.Binding || current.Manifest.Binding != in.Manifest.Binding {
		t.Fatal("route addition replaced the issued design context")
	}
	d.business(id, workflow.ValidationResult{Binding: in.Binding, Status: "PASS", Manifest: &manifest})
	d.drive()
	id, in = d.action("engine.qa.review.rationale.v2")
	state := driverState(t, d)
	confirmed := state.CurrentIntakeConfirmation()
	if in.Binding.RequirementRevision != state.RequirementRevision() || in.Binding.Generation != state.Validation.Generation || in.Binding.CaseVersion != state.Validation.Sets[qa.ReviewBlackbox].Version || in.Manifest.Binding.RequirementRevision != confirmed.RequirementRevision || in.Manifest.Binding.SolutionRevision != confirmed.SolutionRevision {
		t.Fatal("new review did not bind its current confirmed sources and case-set")
	}
	if in.Manifest.Binding.RouteScope == manifest.Binding.RouteScope {
		t.Fatal("accepted design was not projected to the new route")
	}
	r := approvedReview(in.Manifest)
	d.business(id, workflow.ValidationResult{Binding: in.Binding, Status: "PASS", Review: &r})
	if d.run.Validation.Sets[qa.ReviewBlackbox].Status != "FROZEN" {
		t.Fatal("unchanged cases failed to freeze")
	}
}

func TestRouteAdditionReopensCompletedValidation(t *testing.T) {
	t.Parallel()
	d := newValidationDriver(t, "blackbox", "quality")
	d.reviewReady()
	id, in := d.action("engine.qa.execution.v4")
	report := executionFor(in)
	d.business(id, nativeExecutionResult(in, workflow.ValidationResult{Binding: in.Binding, Status: "PASS", Execution: &report}))
	id, in = d.gateAction("quality")
	d.business(id, workflow.ValidationResult{Binding: in.Binding, Status: "PASS"})
	d.drive()
	original := d.run.Validation.Waves[0]
	if original.Status != "COMPLETE" || !original.Counted {
		t.Fatal("setup did not complete")
	}
	d.changeRoute(routeDecisionForGates([]string{"blackbox", "quality", "security"}))
	d.reopen()
	d.drive()
	current := d.run.Validation.Waves[len(d.run.Validation.Waves)-1]
	if current.Status != "COLLECTING" || current.ID == original.ID || d.run.Validation.Waves[0].ExpectedDigest != original.ExpectedDigest || !d.run.Validation.Waves[0].Counted {
		t.Fatal("completed wave was mutated or extra gate was omitted")
	}
	id, in = d.gateAction("security")
	d.business(id, workflow.ValidationResult{Binding: in.Binding, Status: "PASS"})
	d.drive()
	current = d.run.Validation.Waves[len(d.run.Validation.Waves)-1]
	if current.Status != "COMPLETE" || current.Counted {
		t.Fatal("route completion lost prior evidence or counted same candidate twice")
	}
}

func TestRouteChangeRetiresStagedAndLateValidationResults(t *testing.T) {
	t.Parallel()
	for _, delivery := range []string{"staged", "receipted", "terminal"} {
		t.Run(delivery, func(t *testing.T) {
			d := newValidationDriver(t, "blackbox", "quality")
			d.reviewReady()
			id, in := d.action("engine.qa.execution.v4")
			operation, err := fixtureExecution(t, d.f, id)
			if err != nil {
				t.Fatal(err)
			}
			report := executionFor(in)
			qaEvidenceResult := nativeExecutionResult(in, workflow.ValidationResult{Binding: in.Binding, Status: "PASS", Execution: &report})
			result := workflow.Event{Kind: workflow.KindWorkerResult, Result: &workflow.WorkerResultPayload{Execution: operation.Ref, ActionID: id, Provider: fixtureProvider, Outcome: workflow.OutcomePass, PayloadDigest: "qa-evidence", Validation: &qaEvidenceResult}}
			if delivery == "staged" {
				d.submit(result)
			} else {
				d.receipt(id)
				if delivery == "terminal" {
					d.submit(fixtureExecutionFact(t, d.f, operation, workflow.ExecutionEnded, workflow.ExecutionCompleted, string(d.eventID())))
				}
			}
			// A route redo adopts the plan again with the saved gates and
			// replaces the validation work of the earlier route.
			route := routeDecisionForGates([]string{"blackbox", "quality", "security"})
			d.configureRoute(&route)
			d.drive()
			unlockRouteByRequirementRedo(d)
			d.confirmRoute(route)
			d.reopen()
			d.drive()
			newID, newInput := d.action("engine.qa.execution.v4")
			if newID == id || newInput.Binding.WaveID == in.Binding.WaveID || newInput.Binding.Task == in.Binding.Task {
				t.Fatal("replacement reused old wave dispatch")
			}
			if delivery == "staged" {
				if accepted := d.submit(fixtureExecutionFact(t, d.f, operation, workflow.ExecutionStarted, "", string(d.eventID()))); accepted.Status != "HISTORICAL_EXECUTION" {
					t.Fatal("late original creation was not retained as historical fact", accepted)
				}
			} else {
				d.submit(result)
			}
			_, original, err := driverState(t, d).Execution(operation.Ref)
			if err != nil {
				t.Fatal(err)
			}
			if original.Termination() == nil {
				d.submit(fixtureExecutionFact(t, d.f, operation, workflow.ExecutionEnded, workflow.ExecutionInterrupted, string(d.eventID())))
			}
			snapshot, err := d.f.engine.Load()
			if err != nil {
				t.Fatal(err)
			}
			if len(snapshot.State.ObsoleteResults[id]) != 1 || snapshot.State.ObsoleteResults[id][0].Validation.Binding != in.Binding {
				t.Fatal("old result was not retained solely as obsolete evidence")
			}
			if _, exists := snapshot.State.Results[id]; exists {
				t.Fatal("old result remained current")
			}
			current := d.run.Validation.Waves[len(d.run.Validation.Waves)-1]
			target := current.Targets[newInput.Binding.Task.String()]
			if target.Status != "PENDING" || target.Execution != nil || current.Status != "COLLECTING" {
				t.Fatal("obsolete evidence settled current wave")
			}
			d.gateAction("security")
		})
	}
}

func TestRouteAdditionPreservesCandidateMaterialization(t *testing.T) {
	t.Parallel()
	for _, stage := range []string{"QA_ARTIFACT", "REVIEW_READY"} {
		t.Run(stage, func(t *testing.T) {
			d := newValidationDriver(t, "whitebox", "quality")
			id, in := d.action("engine.development.batch.v6")
			d.business(id, workflow.ValidationResult{Binding: in.Binding, Status: "PASS", Development: &workflow.DevelopmentEvidence{Completion: commandCompletion(), Paths: []string{"app.go"}, Summary: "validate input"}})
			d.materialize()
			d.materialize()
			id, in = d.action("engine.qa.design.v6")
			manifest := in.Manifest
			manifest.Cases = []qa.AcceptanceCase{{CaseID: "normal", Scenario: "SUCCESS", TestRef: "app_test.go::TestValid", Oracle: "valid input accepted"}, {CaseID: "invalid", Scenario: "FAILURE", TestRef: "app_test.go::TestInvalid", Oracle: "invalid input rejected"}}
			for _, c := range manifest.Cases {
				manifest.Edges = append(manifest.Edges, qa.CoverageEdge{SourceID: "REQ-001", PointID: "AC-001", CaseID: c.CaseID})
			}
			d.business(id, workflow.ValidationResult{Binding: in.Binding, Status: "PASS", Manifest: &manifest, Development: &workflow.DevelopmentEvidence{Paths: []string{"app_test.go"}}})
			if stage == "REVIEW_READY" {
				d.materialize()
				id, in = d.action("engine.qa.review.rationale.v2")
				approved := approvedReview(in.Manifest)
				d.business(id, workflow.ValidationResult{Binding: in.Binding, Status: "PASS", Review: &approved})
			}
			d.drive()
			var original workflow.HostActionIntent
			for _, intent := range d.run.AdapterIntents {
				original = intent
			}
			if original.Adapter == nil || original.Adapter.Operation != "op.candidate" || original.Adapter.Params["stage"] != stage {
				t.Fatal("fixture did not issue exact candidate stage")
			}
			// 重走解除绑定后重新选择加入 security：重走确认了新需求
			// revision，在途旧 intent 不被改写（下方断言），结清后候选按
			// 当前路线重新登账，逐个回执直至当前阶段完成。
			d.changeRoute(routeDecisionForGates([]string{"whitebox", "quality", "security"}))
			d.reopen()
			if d.run.AdapterIntents[original.ActionID].PayloadDigest != original.PayloadDigest {
				t.Fatal("route redo rewrote the in-flight candidate intent")
			}
			for len(d.run.AdapterIntents) > 0 {
				d.materialize()
			}
			if stage == "QA_ARTIFACT" {
				id, in = d.action("engine.qa.review.rationale.v2")
				approved := approvedReview(in.Manifest)
				d.business(id, workflow.ValidationResult{Binding: in.Binding, Status: "PASS", Review: &approved})
				d.materialize()
			}
			d.gateAction("security")
			if d.run.Validation.Candidate == nil || d.run.Validation.Sets[qa.ReviewWhitebox].Status != "FROZEN" {
				t.Fatal("unchanged candidate failed to finalize")
			}
		})
	}
}

func TestRouteAdditionPreservesRepairRetryBudget(t *testing.T) {
	t.Parallel()
	d, finding, waveID := validationWithGateFinding(t)
	resolveGateFinding(d, finding, waveID)
	id, in := d.action("engine.repair.v7")
	task := in.Binding.Task
	d.receipt(id)
	d.submit(workflow.Event{Kind: workflow.KindWorkerResult, Result: &workflow.WorkerResultPayload{ActionID: id, Provider: fixtureProvider, Outcome: workflow.OutcomeRuntimeError, FailureClass: definition.FailureAgentRecoverable, PayloadDigest: "worker-failed"}})
	d.drive()
	id, retry := d.action("engine.repair.v7")
	before := d.run.Attempts[task]
	if before.BusinessFailures != 1 || before.MaxAttempts != attemptLimit || retry.Binding.Task != task {
		t.Fatal("setup did not retain first failure")
	}
	d.changeRoute(routeDecisionForGates([]string{"blackbox", "quality", "security"}))
	d.reopen()
	d.drive()
	after := d.run.Attempts[task]
	if after.ID != before.ID || after.BusinessFailures != before.BusinessFailures || after.MaxAttempts != before.MaxAttempts {
		t.Fatal("ordinary gate addition reset repair budget")
	}
	edit := gateRepairResult(retry)
	d.business(id, edit)
	d.verifyRepair(edit)
	d.materialize()
	d.materialize()
	d.gateAction("security")
}

func TestRouteAdditionPreservesExplicitDisposition(t *testing.T) {
	t.Parallel()
	d := newValidationDriver(t, "blackbox", "quality")
	d.reviewReady()
	id, in := d.gateAction("quality")
	d.receipt(id)
	d.submit(workflow.Event{Kind: workflow.KindWorkerResult, Result: &workflow.WorkerResultPayload{ActionID: id, Provider: fixtureProvider, Outcome: workflow.OutcomeRuntimeError, FailureClass: definition.FailureTransientEngine, PayloadDigest: "gate-environment-unavailable"}})
	d.chooseValidation(workflow.ValidationRequest{Kind: "DISPOSE", Target: in.Binding.Task.String()}, "")
	old := d.run.Validation.Waves[0].Targets[in.Binding.Task.String()]
	if old.Status != "DISPOSED" || old.DispositionReason == "" {
		t.Fatal("setup did not explicitly dispose gate")
	}
	unlockRouteByRequirementRedo(d)
	d.confirmRoute(routeDecisionForGates([]string{"blackbox", "quality", "security"}))
	d.reopen()
	d.drive()
	// 需求重走跨 generation 重建波次：显式处置不自动过账（处置本身 retire
	// 了其义务的工作项，无 CARRY 授权可依），新波对该门重新裁定；原波的
	// 处置与理由作为证据原样保留。
	retired := d.run.Validation.Waves[0].Targets[in.Binding.Task.String()]
	if retired == nil || retired.Status != "DISPOSED" || retired.DispositionReason != old.DispositionReason {
		t.Fatal("route redo rewrote the original disposition evidence")
	}
	qid, quality := d.gateAction("quality")
	d.receipt(qid)
	d.submit(workflow.Event{Kind: workflow.KindWorkerResult, Result: &workflow.WorkerResultPayload{ActionID: qid, Provider: fixtureProvider, Outcome: workflow.OutcomeRuntimeError, FailureClass: definition.FailureTransientEngine, PayloadDigest: "gate-environment-unavailable"}})
	d.chooseValidation(workflow.ValidationRequest{Kind: "DISPOSE", Target: quality.Binding.Task.String()}, "")
	current := d.run.Validation.Waves[len(d.run.Validation.Waves)-1]
	if target := current.Targets[quality.Binding.Task.String()]; target == nil || target.Status != "DISPOSED" || target.DispositionReason == "" {
		t.Fatal("route redo blocked re-disposing the rebuilt gate target")
	}
	d.gateAction("security")
}

// A route redo adopts the plan again from its decided differences and binds
// the gates of the current configuration without another route question.
func TestRouteRedoRebindsTheCurrentSelection(t *testing.T) {
	t.Parallel()
	d := newValidationDriver(t, "quality")
	if !d.run.Review.RouteConfirmed || len(d.run.Review.SelectedGates) != 1 {
		t.Fatalf("fixture route = %t %v", d.run.Review.RouteConfirmed, d.run.Review.SelectedGates)
	}
	d.changeRoute(routeDecisionForGates([]string{"quality", "security"}))
	if !d.run.Review.RouteConfirmed || len(d.run.PendingAsks) != 0 || len(d.run.Review.SelectedGates) != 2 ||
		d.run.Review.SelectedGates[0] != "quality" || d.run.Review.SelectedGates[1] != "security" {
		t.Fatalf("re-adopted route = %t %v %v", d.run.Review.RouteConfirmed, d.run.Review.SelectedGates, d.run.PendingAsks)
	}
	d.drive()
	d.action("engine.development.batch.v6")
}

// Gate and QA changes retain the confirmed requirement and rebuild the selected obligations.
func TestDevelopedRouteAcceptsConfirmedGateAndQAChanges(t *testing.T) {
	t.Parallel()
	for _, selected := range [][]string{{"quality"}, {"blackbox", "whitebox", "quality"}, {"blackbox", "security"}, {"blackbox"}, {}} {
		t.Run(fmt.Sprint(selected), func(t *testing.T) {
			d := newValidationDriver(t, "blackbox", "quality")
			d.reviewReady()
			before := driverState(t, d)
			route := plan.RouteDecision{Gates: []string{"blackbox", "whitebox", "quality", "security"}, Selected: selected}
			d.configureRoute(&route)
			d.reopen()
			after := driverState(t, d)
			if len(selected) == 0 {
				if !after.RouteConfirmed || !slices.Equal(after.SelectedGates, before.SelectedGates) ||
					!reflect.DeepEqual(after.RequirementRevisions, before.RequirementRevisions) ||
					d.run.Next.Kind != workflow.KindWait || d.run.Next.Wait.Reason != workflow.WaitConfigurationUnavailable ||
					d.run.Next.Ready != nil {
					t.Fatal("empty saved obligations must stop dispatch without discarding the confirmed requirement or route")
				}
				restored := routeDecisionForGates(before.SelectedGates)
				d.configureRoute(&restored)
				d.reopen()
				if !slices.Equal(d.run.Review.SelectedGates, before.SelectedGates) || d.run.Next.Kind == workflow.KindWait && d.run.Next.Wait.Reason == workflow.WaitConfigurationUnavailable {
					t.Fatal("restoring a dispatchable configuration did not recover the route")
				}
				return
			}
			if !after.RouteConfirmed || !slices.Equal(after.SelectedGates, selected) || !reflect.DeepEqual(after.RequirementRevisions, before.RequirementRevisions) {
				t.Fatal("confirmed selection did not preserve the requirement or exact selected obligations", after.SelectedGates)
			}
			if after.Validation.Waves[0].Status != "INVALIDATED" {
				t.Fatal("changed obligations retained the collecting wave", after.Validation.Waves[0])
			}
		})
	}
}

func TestGateReselectionCanAddQAAfterDevelopment(t *testing.T) {
	t.Parallel()
	d := startValidationDriver(t, nil)
	passPreDevelopmentReviews(t, d, commandPlan())

	route := plan.RouteDecision{Gates: []string{"blackbox", "whitebox", "quality"}, Selected: []string{"quality"}}
	d.confirmRoute(route)
	d.confirmRoute(route)
	d.drive()
	id, in := d.action("engine.development.batch.v6")
	d.business(id, workflow.ValidationResult{Binding: in.Binding, Status: "PASS", Development: batchEvidence(in)})
	d.materialize()
	d.materialize()
	d.drive()
	d.confirmRoute(plan.RouteDecision{Gates: []string{"blackbox", "quality", "whitebox", "security"}, Selected: []string{"quality", "security"}})
	d.reopen()
	if !d.run.Review.RouteConfirmed || !slices.Equal(d.run.Review.SelectedGates, []string{"quality", "security"}) {
		t.Fatalf("developed gate addition = %t %v", d.run.Review.RouteConfirmed, d.run.Review.SelectedGates)
	}
	d.drive()
	d.gateAction("security")
	withQA := plan.RouteDecision{Gates: []string{"blackbox", "whitebox", "quality", "security"}, Selected: []string{"blackbox", "whitebox", "quality", "security"}}
	d.configureRoute(&withQA)
	if err := controlError(t, d, workflow.ControlSelectRoute, "approve", workflow.ReviewDecisionPayload{Route: &withQA}); err == nil || !strings.Contains(err.Error(), "route confirmation is not due") {
		t.Fatalf("runtime route confirmation was not rejected: %v", err)
	}
	d.reopen()
	if !d.run.Review.RouteConfirmed || !slices.Equal(d.run.Review.SelectedGates, withQA.Selected) {
		t.Fatal("QA addition did not persist its exact obligations")
	}
}

func TestRouteAdditionPreservesRequiredAffectedExecution(t *testing.T) {
	t.Parallel()
	d, finding, waveID := validationWithGateFinding(t)
	source := d.run.Validation.Waves[0].Candidate.Identity
	resolveGateFinding(d, finding, waveID)
	id, in := d.action("engine.repair.v7")
	edit := gateRepairResult(in)
	d.business(id, edit)
	d.verifyRepair(edit)
	d.materialize()
	d.materialize()
	d.recordExecutionScope(qa.ReviewBlackbox, "normal")
	unlockRouteByRequirementRedo(d)
	d.confirmRoute(routeDecisionForGates([]string{"blackbox", "quality", "security"}))
	d.reopen()
	d.drive()
	id, in = d.action("engine.qa.execution.v4")
	if in.Execution.Scope != qa.ScopeAffected {
		t.Fatal("ordinary gate addition changed AFFECTED into FULL")
	}
	report := executionFor(in)
	for i := range report.Records {
		row := &report.Records[i]
		if row.CaseID == "invalid" {
			row.Provenance = qa.ProvenanceInherited
			row.InheritedFromCandidate = source
			row.ReuseEvidence = "unchanged invalid-input execution from source candidate"
			row.Procedure, row.Observation, row.Comparison = "", "", ""
		}
	}
	d.business(id, nativeExecutionResult(in, workflow.ValidationResult{Binding: in.Binding, Status: "PASS", Execution: &report}))
	id, in = d.gateAction("security")
	d.business(id, workflow.ValidationResult{Binding: in.Binding, Status: "PASS"})
	d.drive()
	assembleConfirmedRequirement(d)
	d.assertRequiredValidationComplete(qa.ScopeAffected)
}

func TestRouteAdditionCompletesWithApprovedAffectedEvidence(t *testing.T) {
	t.Parallel()
	d := newValidationDriver(t, "blackbox", "quality")
	d.reviewReady()
	id, in := d.action("engine.qa.execution.v4")
	original := in.Binding.Candidate
	report := executionFor(in)
	d.business(id, nativeExecutionResult(in, workflow.ValidationResult{Binding: in.Binding, Status: "PASS", Execution: &report}))
	id, in = d.gateAction("quality")
	d.business(id, workflow.ValidationResult{Binding: in.Binding, Status: "FAIL", Findings: []review.Finding{{Severity: "P1", Message: "valid input crashes", SeverityRationale: "core command fails without workaround", Requirement: "AC-001", NormalPath: "app run valid-input", ActualError: "panic instead of successful output", DeferralImpact: "normal valid input stays unavailable", Locations: []string{"app.go:1"}}}})
	d.drive()
	wave := d.run.Validation.Waves[len(d.run.Validation.Waves)-1]
	var finding string
	for key, f := range d.run.Validation.Findings {
		if f.WaveID == wave.ID {
			finding = key
		}
	}
	resolution := workflow.FindingResolution{FindingID: finding, Decision: "NEW", RootCause: "valid input panic", Severity: "P1", Reason: "observed valid input panic"}
	d.submit(workflow.Event{Kind: workflow.KindOperatorObservation, Observation: &workflow.OperatorObservationPayload{Subject: wave.ID, Validation: &workflow.ValidationObservation{Kind: "ADJUDICATE", Findings: []workflow.FindingResolution{resolution}}}})
	d.drive()
	id, in = d.action("engine.repair.v7")
	edit := gateRepairResult(in)
	d.business(id, edit)
	if edit.Binding.PureP2 {
		d.verifyRepair(edit)
	}
	d.materialize()
	d.materialize()
	d.recordExecutionScope(qa.ReviewBlackbox, "normal")
	id, in = d.action("engine.qa.execution.v4")
	if in.Execution.Scope != qa.ScopeAffected {
		t.Fatal("expected affected repair validation")
	}
	report = executionFor(in)
	for i := range report.Records {
		if report.Records[i].CaseID == "invalid" {
			report.Records[i].Provenance = qa.ProvenanceInherited
			report.Records[i].InheritedFromCandidate = original
			report.Records[i].ReuseEvidence = "original invalid-input execution unaffected by valid-input fix"
			report.Records[i].Procedure = ""
			report.Records[i].Observation = ""
			report.Records[i].Comparison = ""
		}
	}
	d.business(id, nativeExecutionResult(in, workflow.ValidationResult{Binding: in.Binding, Status: "PASS", Execution: &report}))
	wave = d.run.Validation.Waves[len(d.run.Validation.Waves)-1]
	if wave.Status != "COLLECTING" {
		t.Fatalf("expected pending quality gate, got %s", wave.Status)
	}
	unlockRouteByRequirementRedo(d)
	d.confirmRoute(routeDecisionForGates([]string{"blackbox", "quality", "security"}))
	d.reopen()
	d.drive()
	for _, gate := range []string{"quality", "security"} {
		id, in = d.gateAction(gate)
		d.business(id, workflow.ValidationResult{Binding: in.Binding, Status: "PASS"})
	}
	d.drive()
	wave = d.run.Validation.Waves[len(d.run.Validation.Waves)-1]
	t.Logf("final wave scope=%s status=%s candidate=%s", wave.Scope, wave.Status, wave.Candidate.Identity)
	for _, target := range wave.Targets {
		if target.Kind == "QA" && target.Execution != nil {
			for _, r := range target.Execution.Records {
				t.Logf("case=%s provenance=%s origin=%s", r.CaseID, r.Provenance, r.InheritedFromCandidate)
			}
		}
	}
	assembleConfirmedRequirement(d)
	d.assertRequiredValidationComplete(qa.ScopeAffected)
}

// Reapplying a saved configuration preserves the confirmed plan and records no
// additional user decision.
func TestConfigurationReapplicationBeforeDevelopmentPreservesPlan(t *testing.T) {
	t.Parallel()
	d := startValidationDriver(t, nil)
	passPreDevelopmentReviews(t, d, commandPlan())

	d.confirmRoute(routeDecisionForGates([]string{"quality"}))
	acceptedPlan := driverState(t, d).AcceptedPlan
	d.confirmRoute(routeDecisionForGates([]string{"quality"}))
	if !d.run.Review.RouteConfirmed || len(d.run.Review.SelectedGates) != 1 || d.run.Review.SelectedGates[0] != "quality" {
		t.Fatalf("re-selected route = %t %v", d.run.Review.RouteConfirmed, d.run.Review.SelectedGates)
	}
	state := driverState(t, d)
	if len(state.AppliedConfigurations) != 2 || state.ReadinessProposal() == nil {
		t.Fatal("configuration reapplication changed the applied-value history or confirmed plan")
	}
	if acceptedPlan == nil || !reflect.DeepEqual(state.AcceptedPlan, acceptedPlan) {
		t.Fatalf("configuration reapplication did not retain the sole adopted plan: %v", state.AcceptedPlan)
	}
	d.drive()
	id, in := planBatchAction(d, "command")
	if in.Development == nil || in.Development.Batch.ID != "command" {
		t.Fatalf("reselection broke development dispatch: %s %+v", id, in)
	}
}

func TestCarriedPrewaveWorkRetainsConfirmedSources(t *testing.T) {
	t.Parallel()
	for _, source := range []string{"requirement", "solution", "changed-solution"} {
		for _, role := range []string{"design", "review"} {
			t.Run(source+"/"+role, func(t *testing.T) {
				root := t.TempDir()
				solution := ""
				if source != "requirement" {
					solution = "solution.md"
					if err := os.WriteFile(filepath.Join(root, solution), []byte("# Confirmed solution\nUse documented input validation.\n"), 0600); err != nil {
						t.Fatal(err)
					}
				}
				repo := testkit.NewFrozenGitRepo()
				d := startValidationDriverAtVCS(t, root, fixtureProvider, repo, testkit.FrozenSnapshot, nil, solution)
				d.frozen = repo
				passPreDevelopmentReviews(t, d, commandPlan())

				d.confirmRoute(routeDecisionForGates([]string{"blackbox", "quality"}))
				d.drive()
				action, original := d.action("engine.qa.design.v6")
				manifest := simpleManifest(original)
				result := workflow.ValidationResult{Binding: original.Binding, Status: "PASS", Manifest: &manifest}
				if role == "review" {
					d.business(action, result)
					d.drive()
					action, original = d.action("engine.qa.review.rationale.v2")
					review := approvedReview(manifest)
					result = workflow.ValidationResult{Binding: original.Binding, Status: "PASS", Review: &review}
				}
				attempt := d.run.PendingActions[action].AttemptID
				if source == "changed-solution" {
					if err := os.WriteFile(filepath.Join(root, solution), []byte("# Confirmed solution\nUse documented input validation.\n\n"), 0600); err != nil {
						t.Fatal(err)
					}
				}
				unlockRouteByRequirementRedo(d)
				d.confirmRoute(routeDecisionForGates([]string{"blackbox", "quality", "security"}))
				d.reopen()
				d.drive()
				current, visible := d.run.ValidationInputs[action]
				if !visible || current.Binding != original.Binding || current.Manifest.Binding != original.Manifest.Binding || !reflect.DeepEqual(current.Contract, original.Contract) || d.run.PendingActions[action].AttemptID != attempt {
					t.Fatal("carried work lost its signed source, contract, action, task or attempt")
				}
				state := driverState(t, d)
				confirmed := state.CurrentIntakeConfirmation()
				if current.RequirementDocument.ContentDigest != confirmed.RequirementRevision || confirmed.RequirementRevision == original.Binding.RequirementRevision {
					t.Fatal("carried work did not receive current confirmed requirement context")
				}
				if (confirmed.SolutionRevision != original.Manifest.Binding.SolutionRevision) != (source != "solution") {
					t.Fatal("current solution revision does not match the actual selected source")
				}
				d.business(action, result)
				state = driverState(t, d)
				if !reflect.DeepEqual(state.Results[action].Validation, &result) {
					t.Fatal("acceptance rewrote the original signed result evidence")
				}
				set := state.Validation.Sets[qa.ReviewBlackbox]
				if role == "review" && (len(set.ReviewHistory) != 1 || !reflect.DeepEqual(set.ReviewHistory[0].Manifest, original.Manifest) || !reflect.DeepEqual(set.ReviewHistory[0].Review, *result.Review)) {
					t.Fatal("review history did not preserve the original manifest and review evidence")
				}
				if set.Manifest.Binding.RequirementRevision != confirmed.RequirementRevision || set.Manifest.Binding.SolutionRevision != confirmed.SolutionRevision {
					t.Fatal("acceptance did not project the carried evidence to current sources")
				}
				if role == "design" {
					d.drive()
					id, in := d.action("engine.qa.review.rationale.v2")
					review := approvedReview(in.Manifest)
					d.business(id, workflow.ValidationResult{Binding: in.Binding, Status: "PASS", Review: &review})
				}
				if d.run.Validation.Sets[qa.ReviewBlackbox].Status != "FROZEN" {
					t.Fatal("carried sources did not reach frozen approval")
				}
			})
		}
	}
}

func TestCarriedPrewaveResultSurvivesDeliveryOrder(t *testing.T) {
	t.Parallel()
	for _, role := range []string{"design", "review"} {
		for _, delivery := range []string{"staged", "quarantine", "retry"} {
			t.Run(role+"/"+delivery, func(t *testing.T) {
				d := newValidationDriver(t, "blackbox", "quality")
				action, original := d.action("engine.qa.design.v6")
				manifest := simpleManifest(original)
				result := workflow.ValidationResult{Binding: original.Binding, Status: "PASS", Manifest: &manifest}
				if role == "review" {
					d.business(action, result)
					d.drive()
					action, original = d.action("engine.qa.review.rationale.v2")
					review := approvedReview(manifest)
					result = workflow.ValidationResult{Binding: original.Binding, Status: "PASS", Review: &review}
				}
				operation, err := fixtureExecution(t, d.f, action)
				if err != nil {
					t.Fatal(err)
				}
				event := workflow.Event{ID: d.eventID(), Kind: workflow.KindWorkerResult, Result: &workflow.WorkerResultPayload{Execution: operation.Ref, ActionID: action, Provider: fixtureProvider, Outcome: workflow.OutcomePass, PayloadDigest: "signed-original-evidence", Validation: &result}}
				if delivery == "staged" {
					d.submit(event)
				}
				route := routeDecisionForGates([]string{"blackbox", "quality", "security"})
				d.configureRoute(&route)
				if delivery == "quarantine" {
					d.receipt(action)
					path := filepath.Join(d.f.root, d.run.IntakeConfirmationReceipt.RequirementSource)
					document, err := os.ReadFile(path)
					if err != nil {
						t.Fatal(err)
					}
					if err := os.WriteFile(path, append(document, '\n'), 0600); err != nil {
						t.Fatal(err)
					}
					choices := make([]WorkChoice, len(d.run.RequirementWork))
					for i := range choices {
						choices[i] = WorkChoice{Disposition: workflow.RequirementWorkCarry, Reason: "confirm original signed duties"}
					}
					request, err := d.f.PrepareControl(ControlInput{Request: workflow.ControlRequestRequirementChange, Requirement: &RequirementChangeInput{Classification: workflow.RequirementClassificationPreserved, Redo: []string{"start-readiness", "route"}, Work: choices, Impact: workflow.RequirementImpact{ChangedItems: []string{"document formatting"}, CarryReasons: []string{"same signed cases and candidate"}}}})
					if err != nil {
						t.Fatal(err)
					}
					request.Event.Request.Adoption = nil
					_, d.run, err = submitControlWithHost(t, d.f, request)
					if err != nil {
						t.Fatal(err)
					}
					if d.run.PendingRequirementAsk == nil || d.run.Review.RequirementRevision != original.Binding.RequirementRevision {
						t.Fatal("retained package did not preserve the undecided original requirement")
					}
					d.submit(fixtureExecutionFact(t, d.f, operation, workflow.ExecutionEnded, workflow.ExecutionCompleted, string(d.eventID())))
					d.submit(event)
					state := driverState(t, d)
					if !reflect.DeepEqual(state.QuarantinedResults[string(event.ID)].Validation, &result) {
						t.Fatal("barrier did not retain exact worker evidence")
					}
					confirmation, err := d.f.PrepareControl(ControlInput{Ask: askPosition(t, d.run, workflow.ControlRequestRequirementChange), Choice: "proceed", Reason: "carry original evidence and reopen route"})
					if err != nil {
						t.Fatal(err)
					}
					priorPlan := driverState(t, d).ReadinessProposal()
					_, d.run, err = submitControlWithHost(t, d.f, confirmation)
					if err != nil {
						t.Fatal(err)
					}
					d.revision = driverState(t, d).RequirementRevision()
					d.drive()
					passPreDevelopmentReviews(t, d, priorPlan, review.StartReadiness)
				} else {
					unlockRouteByRequirementRedo(d)
				}
				d.confirmRoute(route)
				d.reopen()
				d.drive()
				if delivery == "retry" {
					d.receipt(action)
					d.submit(workflow.Event{Kind: workflow.KindWorkerResult, Result: &workflow.WorkerResultPayload{ActionID: action, Provider: fixtureProvider, Outcome: workflow.OutcomeRuntimeError, FailureClass: definition.FailureTransientEngine, PayloadDigest: "interrupted-original-work"}})
					d.drive()
					var input workflow.ValidationInput
					action, input = d.action(original.Handler)
					if input.Binding != original.Binding || input.Manifest.Binding != original.Manifest.Binding || !reflect.DeepEqual(input.Contract, original.Contract) {
						t.Fatal("retry selected new confirmation instead of the signed source epoch")
					}
					d.business(action, result)
				} else if delivery == "staged" {
					current, visible := d.run.ValidationInputs[action]
					if !visible || current.Binding != original.Binding || current.Manifest.Binding != original.Manifest.Binding {
						t.Fatal("staged carry lost original issued input")
					}
					d.receipt(action)
					d.submit(fixtureExecutionFact(t, d.f, operation, workflow.ExecutionEnded, workflow.ExecutionCompleted, string(d.eventID())))
				}
				state := driverState(t, d)
				if !reflect.DeepEqual(state.Results[action].Validation, &result) || len(state.ObsoleteResults[action]) != 0 {
					t.Fatal("delivery order changed or obsoleted carried evidence")
				}
				set := state.Validation.Sets[qa.ReviewBlackbox]
				if role == "review" && (len(set.ReviewHistory) != 1 || !reflect.DeepEqual(set.ReviewHistory[0].Manifest, original.Manifest) || !reflect.DeepEqual(set.ReviewHistory[0].Review, *result.Review)) {
					t.Fatal("review history did not preserve the original manifest and review evidence")
				}
				if set.Manifest.Binding.RequirementRevision != state.RequirementRevision() || set.Manifest.Binding.SolutionRevision != state.CurrentIntakeConfirmation().SolutionRevision {
					t.Fatal("carried result did not settle current source projection")
				}
				if role == "review" && set.Status != "FROZEN" {
					t.Fatal("carried review failed to freeze")
				}
			})
		}
	}
}

func assembleConfirmedRequirement(d *validationDriver) {
	d.t.Helper()
	d.drive()
	calls := map[string]workflow.HostActionIntent{}
	for id, intent := range d.run.AdapterIntents {
		if driverState(d.t, d).NativeActionWritable(intent, d.f.definition) {
			calls[id] = intent
		}
	}
	if len(calls) != 1 {
		d.t.Fatalf("expected the confirmed requirement assembly call: %+v", calls)
	}
	for id, intent := range calls {
		var params workflow.CandidateParameters
		if err := decodeNativeParams(intent, &params); err != nil {
			d.t.Fatal(err)
		}
		before := driverState(d.t, d)
		prior := d.run.Validation.Waves[len(d.run.Validation.Waves)-1]
		source := before.RequirementArtifactPath()
		if prior.Status != "COMPLETE" || params.RequirementRevision != before.RequirementRevision() || params.Generation != before.Validation.Generation || intent.Adapter.Operation != "op.candidate" || params.Stage != "REVIEW_READY" || !params.Finalize || params.Base != prior.Candidate.Identity || !slices.Contains(params.Paths, source) {
			d.t.Fatalf("wrong assembly input: %+v", params)
		}
		// The approved tests already stand in the base, so they show no change.
		var tests []string
		for _, artifact := range params.QAArtifacts {
			tests = append(tests, artifact.Paths...)
		}
		changes := []vcs.Change{}
		for _, path := range params.Paths {
			if slices.Contains(tests, path) {
				continue
			}
			if path != source {
				d.t.Fatal("unexpected assembly change", path)
			}
			changes = append(changes, vcs.Change{Path: path, Kind: "M"})
		}
		event := d.candidateReceipt(id, intent, params)
		event.HostAction.AdapterEvidence.Values["changes"] = changes
		d.submit(event)
		d.drive()
		current := driverState(d.t, d)
		wave := &current.Validation.Waves[len(current.Validation.Waves)-1]
		if current.RequirementAssemblyReceipt(&prior, wave) != id {
			d.t.Fatal("assembled document was not bound to the original candidate call")
		}
		if !reflect.DeepEqual(before.Results, current.Results) || !reflect.DeepEqual(before.DispatchBindings, current.DispatchBindings) {
			d.t.Fatal("document assembly changed raw execution or gate identities")
		}
	}
}
