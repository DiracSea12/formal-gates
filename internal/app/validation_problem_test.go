package app

import (
	"formal-gates/internal/engine/qa"
	"formal-gates/internal/engine/review"
	"formal-gates/internal/engine/workflow"
	"testing"
)

// The setup helper submits normal app events; the oracle is G AC-017.
func TestAcceptedAdjudicationRemainsCorrectable(t *testing.T) {
	t.Parallel()
	d, finding, wave := validationWithGateFinding(t)
	resolveGateFinding(d, finding, wave)
	old := d.run.Validation.Findings[finding].History[0]
	old.Decision = "DISMISSED"
	old.ProblemID = ""
	old.Supersedes = 1
	old.Reason = "Independent reproduction confirms the documented output permits either order"
	old.RootCause, old.Severity = "", ""
	t.Logf("before correction wave=%s history=%d repair=%+v", d.run.Validation.Waves[0].Status, len(d.run.Validation.Findings[finding].History), d.run.Validation.Waves[0].Repair)
	_, _, err := d.f.Submit(workflow.Event{ID: d.eventID(), Kind: workflow.KindOperatorObservation, Observation: &workflow.OperatorObservationPayload{Subject: wave, Validation: &workflow.ValidationObservation{Kind: "ADJUDICATE", Findings: []workflow.FindingResolution{old}}}})
	if err != nil {
		t.Fatalf("G AC-017 requires an audit-preserving correction after accepted adjudication; normal app rejected it: %v", err)
	}
}

// C REQ-001 allows unchanged shared instructions to retain their approval.
func TestUnchangedSharedApprovalInheritance(t *testing.T) {
	t.Parallel()
	d := newValidationDriver(t, "blackbox", "quality")
	id, in := d.action("engine.qa.design.v6")
	m := simpleManifest(in)
	m.SharedSteps = []qa.SharedStep{{ID: "setup", Procedure: "initialize a clean project once"}}
	for i := range m.Cases {
		m.Cases[i].SharedSteps = []string{"setup"}
	}
	d.business(id, workflow.ValidationResult{Binding: in.Binding, Status: "PASS", Manifest: &m})
	d.drive()
	id, in = d.action("engine.qa.review.rationale.v2")
	r := approvedReview(m)
	r.SharedStepDecisions = []qa.ReviewDecision{{ID: "setup", Status: qa.StatusPass, Reason: "Shared initialization is available and produces the required clean project"}}
	r.CaseDecisions[1].Status, r.CaseDecisions[1].Reason, r.SetStatus = qa.StatusFail, "The expected diagnostic is not stated", qa.StatusFail
	d.business(id, workflow.ValidationResult{Binding: in.Binding, Status: "FAIL", Review: &r})
	d.drive()
	id, in = d.action("engine.qa.design.v6")
	m = in.Manifest
	m.Cases[1].Oracle = "rejects invalid input with the documented diagnostic"
	d.business(id, workflow.ValidationResult{Binding: in.Binding, Status: "PASS", Manifest: &m})
	d.drive()
	id, in = d.action("engine.qa.review.rationale.v2")
	r = approvedReview(m)
	r.Scope = qa.ScopeAffected
	r.SharedStepDecisions = []qa.ReviewDecision{{ID: "setup", Status: qa.StatusPass, Reason: "Shared initialization is available and produces the required clean project", Inherited: true}}
	d.receipt(id)
	a := d.submit(workflow.Event{Kind: workflow.KindWorkerResult, Result: &workflow.WorkerResultPayload{ActionID: id, Provider: fixtureProvider, Outcome: workflow.OutcomePass, PayloadDigest: "unchanged-shared-inheritance", Validation: &workflow.ValidationResult{Binding: in.Binding, Status: "PASS", Review: &r}}})
	t.Logf("acceptance=%s rejected=%+v", a.Status, d.run.RejectedResults)
	if a.Status != "ACCEPTED" {
		t.Fatalf("C REQ-001 unchanged shared approval cannot inherit; status=%s", a.Status)
	}
	if len(in.CarriedReview.SharedStepDecisions) != 1 || in.CarriedReview.SharedStepDecisions[0].ID != "setup" || in.CarriedReview.SharedStepDecisions[0].Reason != r.SharedStepDecisions[0].Reason {
		t.Fatal("input lost original shared approval and rationale")
	}
	d.reopen()
	if d.run.Validation.Sets[qa.ReviewBlackbox].Status != "FROZEN" {
		t.Fatal("inherited shared approval did not freeze the reviewed set")
	}
}

func TestResolvedProblemDoesNotReopenRepair(t *testing.T) {
	t.Parallel()
	d, finding, wave := validationWithGateFinding(t)
	resolveGateFinding(d, finding, wave)
	original := d.run.Validation.Findings[finding].History[0]
	id, in := d.action("engine.repair.v7")
	repair := gateRepairResult(in)
	d.business(id, repair)
	d.verifyRepair(repair)
	d.materialize()
	d.materialize()
	d.recordExecutionScope(qa.ReviewBlackbox, "normal", "invalid")
	id, in = d.action("engine.qa.execution.v4")
	r := executionFor(in)
	d.business(id, nativeExecutionResult(in, workflow.ValidationResult{Binding: in.Binding, Status: "PASS", Execution: &r}))
	d.drive()
	snapshot, err := d.f.engine.Load()
	if err != nil {
		t.Fatal(err)
	}
	current := d.run.Validation.Waves[len(d.run.Validation.Waves)-1]
	if !snapshot.State.FinalValidationComplete(d.f.definition) || current.Status != "COMPLETE" || current.Counted {
		t.Fatalf("resolved baseline not complete: %s", current.Status)
	}
	d.changeRoute(routeDecisionForGates([]string{"blackbox", "quality", "security"}))
	d.drive()
	id, in = d.gateAction("security")
	d.business(id, workflow.ValidationResult{Binding: in.Binding, Status: "FAIL", Findings: []review.Finding{{Severity: "P2", Message: "duplicate report of the ordering defect already fixed in this candidate"}}})
	d.drive()
	current = d.run.Validation.Waves[len(d.run.Validation.Waves)-1]
	var fid string
	for key, f := range d.run.Validation.Findings {
		if f.WaveID == current.ID {
			fid = key
		}
	}
	if fid == "" {
		t.Fatal("missing duplicate finding")
	}
	original.FindingID = fid
	original.Decision = "SAME_AS"
	original.Supersedes = 0
	original.Reason = "independent reproduction confirms existing repair has resolved this exact problem; duplicate report"
	d.submit(workflow.Event{Kind: workflow.KindOperatorObservation, Observation: &workflow.OperatorObservationPayload{Subject: current.ID, Validation: &workflow.ValidationObservation{Kind: "ADJUDICATE", Findings: []workflow.FindingResolution{original}}}})
	d.drive()
	current = d.run.Validation.Waves[len(d.run.Validation.Waves)-1]
	t.Logf("after SAME_AS resolved problem status=%s repair=%+v", current.Status, current.Repair)
	if current.Status == "REPAIR" {
		t.Fatal("G AC-014: SAME_AS resolved problem created another repair obligation")
	}
}

func TestAdjudicationRevisionConflict(t *testing.T) {
	t.Parallel()
	d, finding, wave := validationWithGateFinding(t)
	r := workflow.FindingResolution{FindingID: finding, Decision: "DISMISSED", Supersedes: 1, Reason: "observed requirement permits output order"}
	_, _, err := d.f.Submit(workflow.Event{ID: d.eventID(), Kind: workflow.KindOperatorObservation, Observation: &workflow.OperatorObservationPayload{Subject: wave, Validation: &workflow.ValidationObservation{Kind: "ADJUDICATE", Findings: []workflow.FindingResolution{r}}}})
	if err == nil {
		t.Fatal("incorrect history revision accepted")
	}
	t.Logf("negative control: wrong Supersedes rejected: %v", err)
	r.Supersedes = 0
	d.submit(workflow.Event{Kind: workflow.KindOperatorObservation, Observation: &workflow.OperatorObservationPayload{Subject: wave, Validation: &workflow.ValidationObservation{Kind: "ADJUDICATE", Findings: []workflow.FindingResolution{r}}}})
	d.drive()
	if d.run.Validation.Waves[0].Status != "COMPLETE" || len(d.run.Validation.Problems) != 0 {
		t.Fatal("valid initial dismissal created repair")
	}
	t.Log("control: initial valid DISMISSED completes without problem/repair")
}

func gateImpactBoundary(t *testing.T) *validationDriver {
	d := newValidationDriver(t, "blackbox", "quality", "security")
	reachGateImpacts(d)
	return d
}

func reachGateImpacts(d *validationDriver) {
	d.t.Helper()
	d.reviewReady()
	id, in := d.action("engine.qa.execution.v4")
	r := executionFor(in)
	d.business(id, nativeExecutionResult(in, workflow.ValidationResult{Binding: in.Binding, Status: "PASS", Execution: &r}))
	id, in = d.gateAction("security")
	d.business(id, workflow.ValidationResult{Binding: in.Binding, Status: "PASS"})
	id, in = d.gateAction("quality")
	d.business(id, workflow.ValidationResult{Binding: in.Binding, Status: "FAIL", Findings: []review.Finding{{Severity: "P2", Message: "authorization rejection diagnostic differs from requirement"}}})
	d.drive()
	wave := d.run.Validation.Waves[0]
	var fid string
	for key := range d.run.Validation.Findings {
		fid = key
	}
	resolution := workflow.FindingResolution{FindingID: fid, Decision: "NEW", RootCause: "authorization rejection diagnostic formatting", Severity: "P2", Reason: "observed documented rejection but wrong diagnostic"}
	d.submit(workflow.Event{Kind: workflow.KindOperatorObservation, Observation: &workflow.OperatorObservationPayload{Subject: wave.ID, Validation: &workflow.ValidationObservation{Kind: "ADJUDICATE", Findings: []workflow.FindingResolution{resolution}}}})
	d.drive()
	id, in = d.action("engine.repair.v7")
	repair := gateRepairResult(in)
	repair.Development.Paths = []string{"authorization.go"}
	repair.Development.Summary = "correct authorization rejection logic and diagnostic"
	repair.Development.AffectedCases = []string{"invalid"}
	repair.Development.CaseRuns = []workflow.RepairCaseEvidence{{Mode: qa.ReviewBlackbox, CaseID: "invalid", Result: qa.ExecutedPass, Procedure: "app run invalid authorization input", Observation: "request rejected with documented diagnostic", Comparison: "exact diagnostic matches requirement"}}
	d.business(id, repair)
	d.verifyRepair(repair)
	d.materialize()
	d.materialize()
	wave = d.run.Validation.Waves[len(d.run.Validation.Waves)-1]
	for _, target := range wave.Targets {
		if target.Gate == "security" {
			d.t.Logf("changed authorization.go without any gate impact/carry receipt: security status=%s action=%s", target.Status, target.ResultAction)
			if target.Status == "PASS" {
				d.t.Fatal("G REQ-005: unrelated gate carried unconditionally across production change without impact evidence")
			}
		}
	}
}

func TestOtherGateCarryRequiresImpact(t *testing.T) {
	t.Parallel()
	gateImpactBoundary(t)
}

func TestCorrectionBeforeDispatchUsesOnlyCurrentObligation(t *testing.T) {
	t.Parallel()
	for _, reopen := range []bool{false, true} {
		t.Run(map[bool]string{false: "normal", true: "reopen"}[reopen], func(t *testing.T) {
			d, finding, wave := validationWithGateFinding(t)
			resolveGateFindingWithoutAdvance(d, finding, wave)
			request := holdRequirement(t, d)
			original := d.run.Validation.Findings[finding]
			if reopen {
				d.reopen()
			}
			correction := original.History[0]
			correction.Supersedes = 1
			correction.Decision = "DISMISSED"
			correction.ProblemID = ""
			correction.Reason = "The documented ordering permits the observed sequence"
			d.submit(workflow.Event{Kind: workflow.KindOperatorObservation, Observation: &workflow.OperatorObservationPayload{Subject: wave, Validation: &workflow.ValidationObservation{Kind: "ADJUDICATE", Findings: []workflow.FindingResolution{correction}}}})
			releaseRequirement(t, d, request)
			d.drive()
			current := d.run.Validation.Waves[len(d.run.Validation.Waves)-1]
			if current.Status != "COMPLETE" {
				t.Fatal("superseded diagnosis left the wave open")
			}
			for key := range d.run.Attempts {
				if key.Step == "development.repair" {
					t.Fatal("superseded diagnosis dispatched a repair", key)
				}
			}
			f := d.run.Validation.Findings[finding]
			if len(f.History) != 2 || f.History[0].ProblemID != original.History[0].ProblemID || f.History[1].AcceptedRevision <= f.History[0].AcceptedRevision {
				t.Fatal("correction lost original history or transaction order")
			}
			if p := d.run.Validation.Problems[original.History[0].ProblemID]; p.ResolvedWave != "" {
				t.Fatal("dismissal fabricated a repair completion")
			}
		})
	}
}
