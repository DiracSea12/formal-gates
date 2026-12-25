package app

import (
	"formal-gates/internal/engine/qa"
	"formal-gates/internal/engine/workflow"
	"strings"
	"testing"
)

func TestSharedApprovalRetainsItsOwnContentAndRationale(t *testing.T) {
	t.Parallel()
	for _, variation := range []string{"unchanged", "changed-instructions", "changed-reason"} {
		t.Run(variation, func(t *testing.T) {
			d := newValidationDriver(t, "blackbox", "quality")
			id, in := d.action("engine.qa.design.v6")
			m := simpleManifest(in)
			// The shared ID deliberately overlaps a case ID; their approvals differ.
			m.SharedSteps = []qa.SharedStep{{ID: "normal", Procedure: "Create a clean project and install the documented fixture"}}
			for i := range m.Cases {
				m.Cases[i].SharedSteps = []string{"normal"}
			}
			d.business(id, workflow.ValidationResult{Binding: in.Binding, Status: "PASS", Manifest: &m})
			d.drive()
			id, in = d.action("engine.qa.review.rationale.v2")
			r := approvedReview(m)
			reason := "共同前置可用。\nThe fixture creates the required clean state.  "
			r.SharedStepDecisions = []qa.ReviewDecision{{ID: "normal", Status: qa.StatusPass, Reason: reason}}
			r.CaseDecisions[1].Status, r.CaseDecisions[1].Reason, r.SetStatus = qa.StatusFail, "The expected diagnostic is not stated", qa.StatusFail
			d.business(id, workflow.ValidationResult{Binding: in.Binding, Status: "FAIL", Review: &r})
			d.drive()
			id, in = d.action("engine.qa.design.v6")
			m = in.Manifest
			m.Cases[1].Oracle = "rejects invalid input with its documented diagnostic"
			if variation == "changed-instructions" {
				m.SharedSteps[0].Procedure = "Create a different clean project with the revised fixture"
			}
			d.business(id, workflow.ValidationResult{Binding: in.Binding, Status: "PASS", Manifest: &m})
			if variation == "changed-instructions" {
				// Approved shared preparation stays as it is while another place is
				// revised.
				if reason := driverState(t, d).RejectedResults[id].Reason; !strings.Contains(reason, "sharedSteps 原序号 1 没有审查意见，请保持原样") {
					t.Fatalf("a revision of another place changed approved shared preparation: %q", reason)
				}
				return
			}
			d.reopen()
			d.drive()
			id, in = d.action("engine.qa.review.rationale.v2")
			r = approvedReview(m)
			r.Scope = qa.ScopeAffected
			if len(in.CarriedReview.SharedStepDecisions) != 1 || in.CarriedReview.SharedStepDecisions[0].Reason != reason {
				t.Fatal("shared approval input lost its original rationale")
			}
			inherited := qa.ReviewDecision{ID: "normal", Status: qa.StatusPass, Reason: reason, Inherited: true}
			if variation == "changed-reason" {
				inherited.Reason = "A rewritten claim is not the original approval"
			}
			r.SharedStepDecisions = []qa.ReviewDecision{inherited}
			d.receipt(id)
			a := d.submit(workflow.Event{Kind: workflow.KindWorkerResult, Result: &workflow.WorkerResultPayload{ActionID: id, Provider: fixtureProvider, Outcome: workflow.OutcomePass, PayloadDigest: "shared-approval", Validation: &workflow.ValidationResult{Binding: in.Binding, Status: "PASS", Review: &r}}})
			if variation == "unchanged" {
				if a.Status != "ACCEPTED" {
					t.Fatalf("legal shared inheritance: %s", a.Status)
				}
				d.reopen()
				history := d.run.Validation.Sets[qa.ReviewBlackbox].ReviewHistory
				if history[len(history)-1].Review.SharedStepDecisions[0].Reason != reason {
					t.Fatal("accepted rationale text changed")
				}
			} else {
				if a.Status != "REJECTED_INVALID_RESULT" {
					t.Fatalf("unsupported inheritance: %s", a.Status)
				}
				d.drive()
				next, nextInput := d.action("engine.qa.review.rationale.v2")
				if next == id || nextInput.Binding.Task != in.Binding.Task {
					t.Fatal("invalid inheritance did not retain the finite logical review duty")
				}
				r.SharedStepDecisions[0].Inherited = false
				r.SharedStepDecisions[0].Reason = "Independently reviewed the actual current instructions"
				d.business(next, workflow.ValidationResult{Binding: nextInput.Binding, Status: "PASS", Review: &r})
				d.drive()
				if d.run.Validation.Sets[qa.ReviewBlackbox].Status != "FROZEN" {
					t.Fatal("fresh shared review failed to freeze")
				}
			}
		})
	}
}
