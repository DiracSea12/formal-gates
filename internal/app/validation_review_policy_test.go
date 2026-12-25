package app

import (
	"fmt"
	"formal-gates/internal/engine/qa"
	"formal-gates/internal/engine/workflow"
	"reflect"
	"testing"
)

// A confirmation that leaves the text of the acceptance points alone leaves the
// places awaiting a judgment as they are.
func TestFormattingRevisionKeepsDisputedCases(t *testing.T) {
	d := newValidationDriver(t, "blackbox", "quality")
	disputeSimpleCases(d, map[string]string{"normal": unprepared})
	before := d.run.Adjudication.Disputes[0]
	d.carryFormattingChange()
	d.reopen()
	d.drive()
	if after := d.run.Adjudication; after == nil || len(after.Disputes) != 1 || !reflect.DeepEqual(before.Position, after.Disputes[0].Position) || !reflect.DeepEqual(before.Exchange, after.Disputes[0].Exchange) {
		t.Fatal("a formatting revision changed the places awaiting a judgment", after)
	}
	mustRuleCases(d, workflow.FindingJudgment{Decision: workflow.FindingNew, Reason: "prepare the command first"})
	if _, design := d.action("engine.qa.design.v6"); design.RevisionInstruction.Review() == nil {
		t.Fatal("the judged finding did not reach design")
	}
}

func TestApprovedCaseReviewsLeaveTheLimitUnusedAcrossReopening(t *testing.T) {
	t.Parallel()
	d := newValidationDriver(t, "blackbox", "quality")
	for index := range 4 {
		id, in := d.action("engine.qa.design.v6")
		m := in.Manifest
		if len(m.Cases) == 0 {
			m = simpleManifest(in)
		}
		m.Cases[0].Preconditions += "; initialize current input fixture"
		d.business(id, workflow.ValidationResult{Binding: in.Binding, Status: "PASS", Manifest: &m})
		d.drive()
		if d.run.Adjudication != nil {
			t.Fatal("approving reviews used up the failure limit")
		}
		id, in = d.action("engine.qa.review.rationale.v2")
		approved := approvedReview(m)
		d.business(id, workflow.ValidationResult{Binding: in.Binding, Status: "PASS", Review: &approved})
		d.reopen()
		set := d.run.Validation.Sets[qa.ReviewBlackbox]
		if len(set.ReviewHistory) != index+1 || len(d.run.RejectedResults) != 0 {
			t.Fatal("current review was not accepted exactly once")
		}
		if set.Status != "FROZEN" {
			t.Fatalf("accepted review did not freeze: %s", set.Status)
		}
		if index < 3 {
			d.chooseValidation(workflow.ValidationRequest{Kind: "THAW", Mode: qa.ReviewBlackbox, Category: "CASE_EXECUTABILITY", AffectedCases: []string{"normal"}}, "")
			d.drive()
		}
	}
}

func TestCaseReviewFailureStreakIsJudgedAtTheLimit(t *testing.T) {
	t.Parallel()
	for _, diagnostic := range []bool{true, false} {
		t.Run(fmt.Sprintf("diagnostic=%t", diagnostic), func(t *testing.T) {
			d := newValidationDriver(t, "blackbox", "quality")
			preparation := [][]string{
				{"", "initialize the valid input fixture before invocation", "clear captured output before invocation"},
				{"restore the valid input fixture after prior execution", "resolve the app executable from the project root", "provide empty standard input"},
			}
			failureReasons := [][]string{
				{"Valid input fixture initialization is unspecified", "Captured output from earlier execution can contaminate the oracle"},
				{"Executable resolution is unspecified", "Standard input is unspecified"},
			}
			for sequence := 0; sequence < 2; sequence++ {
				for index := 0; index < 3; index++ {
					if index == 2 {
						mustRuleCases(d, workflow.FindingJudgment{Decision: workflow.FindingNew, Reason: "prepare everything the command reads"})
					}
					id, in := d.action("engine.qa.design.v6")
					m := in.Manifest
					if len(m.Cases) == 0 {
						m = simpleManifest(in)
					}
					previousPreconditions := m.Cases[0].Preconditions
					unaffected := m.Cases[1]
					if preparation[sequence][index] != "" {
						m.Cases[0].Preconditions += "; " + preparation[sequence][index]
					}
					d.business(id, workflow.ValidationResult{Binding: in.Binding, Status: "PASS", Manifest: &m})
					set := d.run.Validation.Sets[qa.ReviewBlackbox]
					if len(d.run.RejectedResults) != 0 || len(set.Manifest.Cases) != 2 || set.Manifest.Cases[0].CaseID != "normal" || set.Manifest.Cases[0].Preconditions != m.Cases[0].Preconditions || !reflect.DeepEqual(set.Manifest.Cases[1], unaffected) {
						t.Fatal("accepted revision changed case identity or untouched rejection case", d.run.RejectedResults, set.Manifest)
					}
					if preparation[sequence][index] != "" && set.Manifest.Cases[0].Preconditions == previousPreconditions {
						t.Fatal("reopened design did not correct its executable preparation")
					}
					d.drive()

					if d.run.Adjudication != nil {
						t.Fatalf("only %d consecutive failures", index)
					}
					id, in = d.action("engine.qa.review.rationale.v2")
					r := approvedReview(in.Manifest)
					if sequence == 0 && index == 2 {
						d.carryFormattingChange()
					}
					if index < 2 {
						r.SetStatus = qa.StatusFail
						r.CaseDecisions[0].Status = qa.StatusFail
						r.CaseDecisions[0].Reason = failureReasons[sequence][index]
					}
					status := r.SetStatus
					if !diagnostic {
						r.SetStatus = ""
					}
					d.business(id, workflow.ValidationResult{Binding: in.Binding, Status: string(status), Review: &r})
					d.reopen()
					d.drive()
					set = d.run.Validation.Sets[qa.ReviewBlackbox]
					if len(set.ReviewHistory) != sequence*3+index+1 || len(d.run.RejectedResults) != 0 {
						t.Fatal("review history differs from accepted results")
					}
					if !diagnostic && set.ReviewHistory[len(set.ReviewHistory)-1].Review.SetStatus != "" {
						t.Fatal("optional diagnostic was synthesized into raw evidence")
					}
				}
				set := d.run.Validation.Sets[qa.ReviewBlackbox]
				if set.Status != "FROZEN" || set.Review.Binding.RequirementRevision != d.revision {
					t.Fatal("successful authorized review did not freeze the current requirement")
				}
				if sequence == 0 {
					d.chooseValidation(workflow.ValidationRequest{Kind: "THAW", Mode: qa.ReviewBlackbox, Category: "CASE_EXECUTABILITY", AffectedCases: []string{"normal"}}, "")
					d.drive()
				}
			}

		})
	}
}
