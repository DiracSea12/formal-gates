package app

import (
	"reflect"
	"strings"
	"testing"

	"formal-gates/internal/engine/definition"
	"formal-gates/internal/engine/qa"
	"formal-gates/internal/engine/workflow"
)

func TestQADesignRejectsUnavailableExecutableInOriginalRound(t *testing.T) {
	requireEndToEnd(t)
	root := t.TempDir()
	base := snapshotRepoCommits(t, root)[0]
	d := nativeMasterAt(t, root, base, nil)
	d.reviewPass(commandPlan())

	d.confirmRoute(routeDecisionForGates([]string{"blackbox"}))
	design, qi := d.action("engine.qa.design.v6")
	manifest := simpleManifest(qi)
	for index := range manifest.Cases {
		manifest.Cases[index].Operations = []qa.Operation{{Kind: qa.OperationArgv, Argv: []string{"go", "version"}}}
	}
	manifest.Cases[0].Operations[0].Argv = []string{"formal-gates-unavailable-design-tool"}
	d.receipt(design)
	before := driverState(t, d)
	submit := func() workflow.Acceptance {
		return d.submit(workflow.Event{Kind: workflow.KindWorkerResult, Result: &workflow.WorkerResultPayload{ActionID: design, Provider: d.host(), Outcome: workflow.OutcomePass, PayloadDigest: string(d.eventID()), Validation: &workflow.ValidationResult{Binding: qi.Binding, Status: "PASS", Manifest: &manifest}}})
	}
	accepted := submit()
	after := driverState(t, d)
	if accepted.Status != "REJECTED_INVALID_RESULT" || !strings.Contains(after.RejectedResults[design].Reason, "PATH") {
		t.Fatalf("design did not return the executable cause to its author: %+v %+v", accepted, after.RejectedResults[design])
	}
	if !reflect.DeepEqual(before.Validation, after.Validation) {
		t.Fatal("rejected design published semantic content or advanced the design round")
	}
	d.reopen()
	d.drive()
	original, current := d.action("engine.qa.design.v6")
	if current.Binding != qi.Binding || current.Interruption == nil || !strings.Contains(current.Interruption.Detail, "PATH") {
		t.Fatal("rejected design did not return to its original author and round", current)
	}
	design, qi = original, current
	d.receipt(design)
	manifest.Cases[0].Operations[0].Argv = []string{"go", "version"}
	if accepted := submit(); accepted.Status != "ACCEPTED" {
		t.Fatalf("corrected design was not accepted in its original attempt: %+v", accepted)
	}
	d.drive()
	_, reviewed := d.action("engine.qa.review.rationale.v2")
	if !reflect.DeepEqual(reviewed.Manifest.Cases, manifest.Cases) {
		t.Fatal("corrected operations did not reach QA review")
	}
}

func TestQAPathExecutableStartupFailureKeepsNativeReceipt(t *testing.T) {
	requireEndToEnd(t)
	t.Parallel()
	d, _ := nativeQACheckDriver(t, func(manifest *qa.AcceptanceManifest) {
		manifest.Cases[0].Operations = []qa.Operation{{Kind: qa.OperationArgv, Argv: []string{"./missing-relative-qa-program"}}}
		manifest.Cases[1].Operations = []qa.Operation{{Kind: qa.OperationArgv, Argv: []string{"go", "version"}}}
	})
	returned, input := awaitInput(d, definition.HandlerQADesign)
	findings := input.RevisionInstruction.Review().Findings()
	if len(findings) != 1 || findings[0].Group != qa.ReviewCase || findings[0].ID != "normal" {
		t.Fatal("not exactly the case that could not start returned to its designer", findings)
	}
	receipts := func() (failed, completed map[string]workflow.CheckEvidence) {
		t.Helper()
		failed, completed = map[string]workflow.CheckEvidence{}, map[string]workflow.CheckEvidence{}
		state := driverState(t, d)
		for id, receipt := range state.HostActionReceipts {
			if receipt.AdapterOperation != "op.check" {
				continue
			}
			var p workflow.CheckParameters
			if err := decodeNativeParams(*state.ReconciledEffects[id].Intent, &p); err != nil {
				t.Fatal(err)
			}
			if p.QA == nil {
				continue
			}
			var evidence workflow.CheckEvidence
			if err := decodeReceiptEvidence(receipt, &evidence); err != nil {
				t.Fatal(err)
			}
			if !strings.Contains(evidence.Invocation, "missing-relative-qa-program") {
				completed[p.QA.CaseID] = evidence
				continue
			}
			if evidence.Error == "" || evidence.WorkingDirectory == "" || evidence.RequestDigest == "" || evidence.Stdout.SHA256 == "" || evidence.Stderr.SHA256 == "" {
				t.Fatalf("startup failure lacks its original native execution facts: %+v", evidence)
			}
			if (workflow.ExecutionFact{CaseID: p.QA.CaseID, Operations: []workflow.ExecutionOperationFact{{ActionID: id, Parameters: p, Evidence: evidence}}}).Comparable() {
				t.Fatal("startup failure was presented as a completed QA operation", evidence)
			}
			failed[id] = evidence
		}
		return failed, completed
	}
	before, completed := receipts()
	if len(before) != 1 {
		t.Fatalf("path executable did not produce exactly one startup failure receipt: %+v", before)
	}
	if ran, ok := completed["invalid"]; len(completed) != 1 || !ok || ran.Error != "" {
		t.Fatal("startup failure was presented as a completed QA operation", completed)
	}
	d.reopen()
	d.drive()
	if after, _ := receipts(); !reflect.DeepEqual(before, after) {
		t.Fatal("recovery repeated or changed a settled startup failure", before, after)
	}
	if action, _ := d.action(definition.HandlerQADesign); action != returned {
		t.Fatal("recovery returned the case again", returned, action)
	}
}

func TestQADesignRevisionRejectsUnavailableCaseAndSharedExecutables(t *testing.T) {
	requireEndToEnd(t)
	t.Parallel()
	root := t.TempDir()
	base := snapshotRepoCommits(t, root)[0]
	d := nativeMasterAt(t, root, base, nil)
	d.reviewPass(commandPlan())

	d.confirmRoute(routeDecisionForGates([]string{"blackbox"}))
	design, qi := d.action("engine.qa.design.v6")
	manifest := simpleManifest(qi)
	for index := range manifest.Cases {
		manifest.Cases[index].Operations = []qa.Operation{{Kind: qa.OperationArgv, Argv: []string{"go", "version"}}}
	}
	d.business(design, workflow.ValidationResult{Binding: qi.Binding, Status: "PASS", Manifest: &manifest})
	review, ri := d.action("engine.qa.review.rationale.v2")
	judgment := approvedReview(manifest)
	judgment.CaseDecisions[0].Status, judgment.PointDecisions[0].Status, judgment.SourceDecisions[0].Status, judgment.SetStatus = qa.StatusFail, qa.StatusFail, qa.StatusFail, qa.StatusFail
	d.business(review, workflow.ValidationResult{Binding: ri.Binding, Status: "FAIL", Review: &judgment})
	design, qi = d.action("engine.qa.design.v6")
	originalBinding := qi.Binding
	for _, source := range []string{"case", "shared"} {
		manifest = qi.Manifest
		missing := qa.Operation{Kind: qa.OperationArgv, Argv: []string{"formal-gates-unavailable-revised-tool"}}
		if source == "case" {
			manifest.Cases[0].Operations = []qa.Operation{missing}
		} else {
			manifest.SharedSteps = []qa.SharedStep{{ID: "prepare", Procedure: "Prepare the documented input", Operations: []qa.Operation{missing}}}
			manifest.Cases[0].SharedSteps = []string{"prepare"}
		}
		d.receipt(design)
		before := driverState(t, d)
		accepted := d.submit(workflow.Event{Kind: workflow.KindWorkerResult, Result: &workflow.WorkerResultPayload{ActionID: design, Provider: d.host(), Outcome: workflow.OutcomePass, PayloadDigest: string(d.eventID()), Validation: &workflow.ValidationResult{Binding: qi.Binding, Status: "PASS", Manifest: &manifest}}})
		after := driverState(t, d)
		if accepted.Status != "REJECTED_INVALID_RESULT" || !strings.Contains(after.RejectedResults[design].Reason, "PATH") || !reflect.DeepEqual(before.Validation, after.Validation) {
			t.Fatalf("%s revision did not reject unavailable tool before publishing: %+v %+v", source, accepted, after.RejectedResults[design])
		}
		d.reopen()
		d.drive()
		design, qi = d.action("engine.qa.design.v6")
		if qi.Binding != originalBinding || qi.Interruption == nil || !strings.Contains(qi.Interruption.Detail, "PATH") {
			t.Fatalf("%s revision left the original author/round: %+v", source, qi)
		}
	}
	manifest.SharedSteps[0].Operations[0].Argv = []string{"go", "version"}
	d.receipt(design)
	accepted := d.submit(workflow.Event{Kind: workflow.KindWorkerResult, Result: &workflow.WorkerResultPayload{ActionID: design, Provider: d.host(), Outcome: workflow.OutcomePass, PayloadDigest: string(d.eventID()), Validation: &workflow.ValidationResult{Binding: qi.Binding, Status: "PASS", Manifest: &manifest}}})
	if accepted.Status != "ACCEPTED" {
		t.Fatal("corrected shared operation could not continue its design round", accepted)
	}
	_, revised := d.action("engine.qa.review.rationale.v2")
	if !reflect.DeepEqual(revised.Manifest.SharedSteps, manifest.SharedSteps) {
		t.Fatal("corrected shared operation did not reach review")
	}
}
