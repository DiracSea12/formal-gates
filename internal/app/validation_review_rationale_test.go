package app

import (
	"formal-gates/internal/engine/qa"
	"formal-gates/internal/engine/workflow"
	"testing"
)

func TestReviewRationaleIsCarriedFromOriginalApproval(t *testing.T) {
	t.Parallel()
	for _, reopen := range []bool{false, true} {
		t.Run(map[bool]string{false: "normal", true: "reopen"}[reopen], func(t *testing.T) {
			d := newValidationDriver(t, "blackbox", "quality")
			id, in := d.action("engine.qa.design.v6")
			m := simpleManifest(in)
			m.SharedSteps = []qa.SharedStep{{ID: "setup", Procedure: "Create a clean command workspace"}}
			m.Cases[0].SharedSteps = []string{"setup"}
			m.Cases[1].SharedSteps = []string{"setup"}
			d.business(id, workflow.ValidationResult{Binding: in.Binding, Status: "PASS", Manifest: &m})
			id, in = d.action("engine.qa.review.rationale.v2")
			r := approvedReview(m)
			r.SetStatus = qa.StatusFail
			r.CaseDecisions[0].Status = qa.StatusFail
			r.PointDecisions[0].Status = qa.StatusFail
			r.SourceDecisions[0].Status = qa.StatusFail
			reason := "公共入口与参数已核实\n前置和环境足够；步骤顺序可执行；证据支持oracle；边界只验当前命令。  "
			shared := "Create workspace before either case; both reference this exact setup.\n  "
			r.CaseDecisions[1].Reason = reason
			r.SharedStepDecisions = []qa.ReviewDecision{{ID: "setup", Status: qa.StatusPass, Reason: shared}}
			first := id
			d.business(id, workflow.ValidationResult{Binding: in.Binding, Status: "FAIL", Review: &r})
			if reopen {
				d.reopen()
			}
			id, in = d.action("engine.qa.design.v6")
			m.Cases[0].Oracle = "exits zero and reports accepted input"
			d.business(id, workflow.ValidationResult{Binding: in.Binding, Status: "PASS", Manifest: &m})
			id, in = d.action("engine.qa.review.rationale.v2")
			if len(in.CarriedReview.CaseDecisions) != 1 || in.CarriedReview.CaseDecisions[0].Reason != reason || in.CarriedReview.CaseDecisions[0].ID != "invalid" {
				t.Fatalf("input lost exact original approval: %+v", in.CarriedReview.CaseDecisions)
			}
			next := approvedReview(m)
			next.Scope = qa.ScopeAffected
			next.CaseDecisions[1] = in.CarriedReview.CaseDecisions[0]
			next.CaseDecisions[1].Inherited = true
			next.SharedStepDecisions = []qa.ReviewDecision{{ID: "setup", Status: qa.StatusPass, Reason: shared}}
			next.CaseDecisions[1].Reason += " changed"
			d.receipt(id)
			a := d.submit(workflow.Event{Kind: workflow.KindWorkerResult, Result: &workflow.WorkerResultPayload{ActionID: id, Provider: fixtureProvider, Outcome: workflow.OutcomePass, PayloadDigest: "changed inherited reason", Validation: &workflow.ValidationResult{Binding: in.Binding, Status: "PASS", Review: &next}}})
			if a.Status != "REJECTED_INVALID_RESULT" {
				t.Fatal("rewritten inherited rationale was admitted")
			}
			retry, ri := d.action("engine.qa.review.rationale.v2")
			if ri.Binding.Task != in.Binding.Task {
				t.Fatal("invalid rationale escaped original retry budget")
			}
			next.CaseDecisions[1] = ri.CarriedReview.CaseDecisions[0]
			next.CaseDecisions[1].Inherited = true
			d.business(retry, workflow.ValidationResult{Binding: ri.Binding, Status: "PASS", Review: &next})
			d.reopen()
			s, err := d.f.engine.Load()
			if err != nil {
				t.Fatal(err)
			}
			raw := s.State.Results[first].Validation.Review
			if raw.CaseDecisions[1].Reason != reason || raw.SharedStepDecisions[0].Reason != shared || len(s.State.Validation.Sets[qa.ReviewBlackbox].ReviewHistory) != 2 {
				t.Fatal("raw rationale changed across retry/reopen")
			}
		})
	}
}
