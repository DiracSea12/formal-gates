package app

import (
	"encoding/json"
	"strings"
	"testing"

	"formal-gates/internal/engine/definition"
	"formal-gates/internal/engine/review"
	"formal-gates/internal/engine/workflow"
)

// gateFindingDriver raises one gate finding of severity on a fresh run, after
// a passing QA execution. The gate's status is the one a worker reports for a
// report holding only that finding: FAIL for P0 and P1, PASS otherwise.
func gateFindingDriver(t *testing.T, severity, status string) *validationDriver {
	d := newValidationDriver(t, "blackbox", "quality")
	d.reviewReady()
	id, in := d.action("engine.qa.execution.v4")
	report := executionFor(in)
	d.business(id, nativeExecutionResult(in, workflow.ValidationResult{Binding: in.Binding, Status: "PASS", Execution: &report}))
	id, in = d.gateAction("quality")
	d.business(id, workflow.ValidationResult{Binding: in.Binding, Status: status, Findings: []review.Finding{gateFinding(severity)}})
	d.drive()
	return d
}

func gateFinding(severity string) review.Finding {
	return review.Finding{Severity: severity, Message: "valid input is rejected", Requirement: "AC-001", NormalPath: "app run valid", ActualError: "valid input rejected", DeferralImpact: "success path unavailable", SeverityRationale: "core path unavailable", Locations: []string{"app.go:1"}}
}

func gateJudgment(decision, severity string) workflow.FindingJudgment {
	judgment := workflow.FindingJudgment{Decision: decision, Reason: "the owner accepts shipping with it this time"}
	if decision != workflow.FindingDismissed {
		judgment.RootCause, judgment.Severity = "input guard", severity
	}
	return judgment
}

// answerJudgments prepares the main agent's answer to the places shown for judgment.
func answerJudgments(d *validationDriver, judgments ...workflow.FindingJudgment) (ControlCandidate, error) {
	d.t.Helper()
	item := d.run.workItem(WorkJudge, d.run.Adjudication.Digest).Item
	answer, err := json.Marshal(map[string]any{"item": item, "findings": judgments})
	if err != nil {
		d.t.Fatal(err)
	}
	return d.f.PrepareWorkAnswer(item, answer)
}

// adjudicateShown submits judgments of the shown findings through the
// verification entry.
func adjudicateShown(t *testing.T, d *validationDriver, judgments ...workflow.FindingJudgment) {
	t.Helper()
	candidate, err := answerJudgments(d, judgments...)
	if err != nil {
		t.Fatal(err)
	}
	if accepted := d.submit(candidate.Event); accepted.Status != "ACCEPTED" {
		t.Fatalf("the judgment was not accepted: %+v", accepted)
	}
}

// requireEffectivePass checks, before and after a reload, that the current
// wave completed with no repair duty: no repair work and no question about one.
func requireEffectivePass(t *testing.T, d *validationDriver) {
	t.Helper()
	for _, reopen := range []bool{false, true} {
		if reopen {
			d.reopen()
		}
		d.drive()
		wave := d.run.Validation.Waves[len(d.run.Validation.Waves)-1]
		if wave.Status != "COMPLETE" || wave.Repair != nil || d.run.Adjudication != nil {
			t.Fatalf("reload=%v: the wave did not pass effectively: status=%s repair=%+v", reopen, wave.Status, wave.Repair)
		}
		for _, input := range d.run.ValidationInputs {
			if input.Handler == "engine.repair.v7" {
				t.Fatalf("reload=%v: an effective pass issued repair work", reopen)
			}
		}
		for _, ask := range d.run.PendingAsks {
			if ask.Validation != nil {
				t.Fatalf("reload=%v: an effective pass still asks for disposition: %+v", reopen, ask)
			}
		}
	}
}

func TestMainAgentDefersGateFindingThroughTheVerificationEntry(t *testing.T) {
	t.Parallel()
	d := gateFindingDriver(t, "P1", "FAIL")
	if d.run.Adjudication == nil || len(d.run.Adjudication.Findings) != 1 {
		t.Fatalf("the run does not present its finding for adjudication: %+v", d.run.Adjudication)
	}
	if _, err := answerJudgments(d); err == nil {
		t.Fatal("a judgment that does not cover the displayed finding was prepared")
	}
	judgment := gateJudgment(workflow.FindingDeferred, "P1")
	unexplained := judgment
	unexplained.Reason, unexplained.RootCause = "", ""
	if _, err := answerJudgments(d, unexplained); err == nil || !strings.Contains(err.Error(), "findings 第 1 项.reason") || !strings.Contains(err.Error(), "findings 第 1 项.rootCause") {
		t.Fatal("a deferral without its reason and root cause was not returned with both fields named", err)
	}
	adjudicateShown(t, d, judgment)
	requireEffectivePass(t, d)
	if len(d.run.DeferredProblems) != 1 || d.run.DeferredProblems[0].Reason != judgment.Reason || len(d.run.NotGuaranteed) == 0 {
		t.Fatalf("the deferral is not listed separately: %+v not guaranteed=%q", d.run.DeferredProblems, d.run.NotGuaranteed)
	}
}

// The developer who repairs a problem reads the original finding with the reason
// and the root cause of its judgment.
func TestRepairMaterialKeepsTheFindingItsReasonAndRootCause(t *testing.T) {
	t.Parallel()
	d := gateFindingDriver(t, "P1", "FAIL")
	judgment := workflow.FindingJudgment{Decision: workflow.FindingNew, RootCause: "the guard compares the raw input", Severity: "P1", Reason: "reproduced with the documented command"}
	adjudicateShown(t, d, judgment)
	d.drive()
	repair, _ := d.action(definition.HandlerRepair)
	context := issuedContext(d, repair)
	original := gateFinding("P1")
	for _, needed := range []string{original.Message, original.Requirement, original.NormalPath, original.ActualError, judgment.Reason, judgment.RootCause} {
		if !strings.Contains(context, needed) {
			t.Errorf("the developer is not given %q", needed)
		}
	}
}

// A gate finding's judgment decides the wave: deferring a P2 the passing gate
// still reports passes it effectively, as deferring a failing P1 does, while a
// P1 or a gate P2 judged a new problem owes its repair, also after a reload.
func TestGateFindingJudgmentDecidesEffectivePassOrRepair(t *testing.T) {
	t.Parallel()
	for _, check := range []struct {
		name, severity, status, decision string
		repair                           bool
	}{
		{"passing P2 deferred", "P2", "PASS", workflow.FindingDeferred, false},
		{"failing P1 new", "P1", "FAIL", workflow.FindingNew, true},
		{"passing P2 new", "P2", "PASS", workflow.FindingNew, true},
	} {
		t.Run(check.name, func(t *testing.T) {
			t.Parallel()
			d := gateFindingDriver(t, check.severity, check.status)
			if d.run.Adjudication == nil || len(d.run.Adjudication.Findings) != 1 {
				t.Fatalf("the run does not present its finding for adjudication: %+v", d.run.Adjudication)
			}
			adjudicateShown(t, d, gateJudgment(check.decision, check.severity))
			if !check.repair {
				requireEffectivePass(t, d)
				return
			}
			for _, reopen := range []bool{false, true} {
				if reopen {
					d.reopen()
				}
				d.drive()
				wave := d.run.Validation.Waves[len(d.run.Validation.Waves)-1]
				if wave.Status != "REPAIR" || wave.Repair == nil || len(wave.Repair.Problems) != 1 {
					t.Fatalf("reload=%v: the new problem owes no repair: status=%s repair=%+v", reopen, wave.Status, wave.Repair)
				}
			}
		})
	}
}
