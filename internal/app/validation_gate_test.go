package app

import (
	"reflect"
	"testing"

	"formal-gates/internal/engine/qa"
	"formal-gates/internal/engine/review"
	"formal-gates/internal/engine/testkit"
	"formal-gates/internal/engine/workflow"
)

func (d *validationDriver) gateAction(gate string) (string, workflow.ValidationInput) {
	d.t.Helper()
	if len(d.run.Validation.Waves) == 0 {
		d.t.Fatalf("no gate runs yet: next=%+v asks=%+v recoveries=%+v", d.run.Next, d.run.PendingAsks, d.run.RecoveryRecords)
	}
	wave := d.run.Validation.Waves[len(d.run.Validation.Waves)-1]
	for _, target := range wave.Targets {
		if target.Gate != gate {
			continue
		}
		for id, input := range d.run.ValidationInputs {
			if input.Binding.Task == target.Task {
				return id, input
			}
		}
	}
	d.t.Fatalf("missing gate %s dispatch", gate)
	return "", workflow.ValidationInput{}
}

func (d *validationDriver) disposeGate(gate string) {
	d.t.Helper()
	var target string
	for i := 0; i < 2; i++ {
		id, input := d.gateAction(gate)
		target = input.Binding.Task.String()
		d.business(id, workflow.ValidationResult{Binding: input.Binding, Status: "INVALID"})
		d.drive()
	}
	d.chooseValidation(workflow.ValidationRequest{Kind: "DISPOSE", Target: target}, "")
}

func TestGateCarryPreservesEvidenceAndCandidateScopedDisposition(t *testing.T) {
	if testkit.RunNativePackageTest(t) {
		return
	}
	for _, verdict := range []string{"PASS", "FAIL"} {
		for _, original := range []string{"PASS", "DISPOSED"} {
			t.Run(verdict+"/"+original, func(t *testing.T) {
				if testkit.RunLimitedNativePackageTest(t, validationCaseSlots) {
					return
				}
				d := newValidationDriver(t, "blackbox", "quality", "security")
				d.reviewReady()
				id, input := d.action("engine.qa.execution.v4")
				executed := executionFor(input)
				d.business(id, nativeExecutionResult(input, workflow.ValidationResult{Binding: input.Binding, Status: "PASS", Execution: &executed}))
				id, input = d.gateAction("quality")
				d.business(id, workflow.ValidationResult{Binding: input.Binding, Status: verdict, Findings: []review.Finding{{Severity: "P2", Message: "Output ordering differs from required ordering"}}})
				if original == "PASS" {
					id, input = d.gateAction("security")
					d.business(id, workflow.ValidationResult{Binding: input.Binding, Status: "PASS"})
				} else {
					d.disposeGate("security")
				}
				var previous workflow.ValidationTarget
				for _, target := range d.run.Validation.Waves[0].Targets {
					if target.Gate == "security" {
						previous = *target
					}
				}
				var findingID string
				for id := range d.run.Validation.Findings {
					findingID = id
				}
				resolution := workflow.FindingResolution{FindingID: findingID, Decision: "NEW", RootCause: "ordering", Severity: "P2", Reason: "Verified the specific ordering defect"}
				d.submit(workflow.Event{Kind: workflow.KindOperatorObservation, Observation: &workflow.OperatorObservationPayload{Subject: d.run.Validation.Waves[0].ID, Validation: &workflow.ValidationObservation{Kind: "ADJUDICATE", Findings: []workflow.FindingResolution{resolution}}}})
				d.drive()
				id, input = d.action("engine.repair.v7")
				repairAction := id
				repairResult := workflow.ValidationResult{Binding: input.Binding, Status: "PASS", Development: &workflow.DevelopmentEvidence{Paths: []string{"app.go"}, Summary: "corrected ordering", AffectedCases: []string{"normal"}, CaseRuns: []workflow.RepairCaseEvidence{{Mode: qa.ReviewBlackbox, CaseID: "normal", Result: qa.ExecutedPass, Procedure: "ran valid input", Observation: "ordered output returned", Comparison: "all output lines match specified ordering"}}}}
				d.business(id, repairResult)
				d.verifyRepair(repairResult)
				d.materialize()
				d.materialize()
				if original == "PASS" {
					wave := d.run.Validation.Waves[len(d.run.Validation.Waves)-1]
					d.submit(workflow.Event{Kind: workflow.KindOperatorObservation, Observation: &workflow.OperatorObservationPayload{Subject: wave.ID, Validation: &workflow.ValidationObservation{Kind: "GATE_IMPACT", Gate: "security", Decision: "INHERIT", Reason: "The output ordering repair leaves the independently checked security boundaries unchanged"}}})
				}
				d.recordExecutionScope(qa.ReviewBlackbox, "normal")
				d.reopen()
				d.drive()
				wave := d.run.Validation.Waves[len(d.run.Validation.Waves)-1]
				if wave.Scope != qa.ScopeAffected || wave.Candidate == d.run.Validation.Waves[0].Candidate {
					t.Fatal("fixture did not create the repaired candidate")
				}
				for _, target := range wave.Targets {
					if target.Gate == "quality" && (target.Status != "PASS" || target.ResultAction != repairAction) {
						t.Fatal("verified repaired P2 lost its completion evidence")
					}
					if target.Gate == "security" {
						if original == "PASS" && (target.Status != "PASS" || target.ResultAction != previous.ResultAction) {
							t.Fatal("genuine PASS did not retain its result identity")
						}
						if original == "DISPOSED" && target.Status != "PENDING" {
							t.Fatal("old disposition authorized the new candidate")
						}
					}
				}
				if original == "DISPOSED" {
					d.disposeGate("security")
				}
				id, input = d.action("engine.qa.execution.v4")
				executed = executionFor(input)
				d.business(id, nativeExecutionResult(input, workflow.ValidationResult{Binding: input.Binding, Status: "PASS", Execution: &executed}))
				d.drive()
				concluded := d.run.Validation.Waves[len(d.run.Validation.Waves)-1]
				if concluded.Scope != qa.ScopeAffected || concluded.Candidate != wave.Candidate {
					t.Fatal("completed validation did not retain the affected candidate")
				}
				for _, target := range concluded.Targets {
					if target.Gate == "security" {
						if target.Status != original {
							t.Fatalf("completion changed %s to %s", original, target.Status)
						}
						if original == "DISPOSED" && target.DispositionReason == "" {
							t.Fatal("same-candidate disposition lost its reason")
						}
					}
				}
				d.assertRequiredValidationComplete(qa.ScopeAffected)
				d.reopen()
				d.drive()
				completed := d.run.Validation.Waves[len(d.run.Validation.Waves)-1]
				if completed.Status != "COMPLETE" || completed.Repair != nil || len(d.run.Validation.Problems) != 1 {
					t.Fatal("completed repair did not close final validation")
				}
				for _, pending := range d.run.ValidationInputs {
					if pending.Handler == "engine.repair.v7" || pending.Handler == "engine.gate.v3" {
						t.Fatal("completed gate obligation was issued again")
					}
				}
				for _, target := range d.run.Validation.Waves[0].Targets {
					if target.Gate == "security" && !reflect.DeepEqual(*target, previous) {
						t.Fatal("carry rewrote original gate evidence")
					}
				}
			})
		}
	}
}
