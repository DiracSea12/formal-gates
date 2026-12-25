package app

import (
	"formal-gates/internal/engine/qa"
	"formal-gates/internal/engine/review"
	"formal-gates/internal/engine/workflow"
	"testing"
)

func TestExecutionInheritanceChecksEveryRepair(t *testing.T) {
	t.Parallel()
	for _, example := range []struct {
		name     string
		affected []string
		addGate  bool
		accepted bool
	}{
		{"unaffected", []string{"invalid", "invalid"}, false, true},
		{"first repair affected", []string{"normal", "invalid"}, false, false},
		{"last repair affected", []string{"invalid", "normal"}, false, false},
		{"route addition preserves evidence", []string{"invalid", "invalid"}, true, true},
	} {
		t.Run(example.name, func(t *testing.T) {
			t.Parallel()
			d := newValidationDriver(t, "blackbox", "quality")
			d.reviewReady()
			original := d.run.Validation.Waves[0].Candidate.Identity
			for round, affected := range example.affected {
				id, in := d.action("engine.qa.execution.v4")
				report := executionFor(in)
				if round == 1 {
					for i := range report.Records {
						if report.Records[i].CaseID == affected {
							report.Records[i].Result = qa.ExecutedFail
						}
					}
				}
				result := nativeExecutionResult(in, workflow.ValidationResult{Binding: in.Binding, Status: "PASS", Execution: &report})
				if round == 1 {
					result.Status = "FAIL"
					result.Findings = []review.Finding{{Severity: "P2", Message: affected + " input output mismatch"}}
				}
				d.business(id, result)
				if round == 0 || example.addGate && round == 1 {
					if round == 0 {
						id, in = d.gateAction("quality")
					} else {
						id, in = d.gateAction("security")
					}
					if round == 0 {
						d.business(id, workflow.ValidationResult{Binding: in.Binding, Status: "FAIL", Findings: []review.Finding{{Severity: "P2", Message: affected + " input output mismatch"}}})
					} else {
						d.business(id, workflow.ValidationResult{Binding: in.Binding, Status: "PASS"})
					}
				}
				wave := d.run.Validation.Waves[len(d.run.Validation.Waves)-1]
				var finding string
				for id, f := range d.run.Validation.Findings {
					if f.WaveID == wave.ID && f.Raw != nil {
						finding = id
					}
				}
				resolution := workflow.FindingResolution{FindingID: finding, Decision: "NEW", RootCause: "output formatting", Severity: "P2", Reason: "observed wrong output"}
				resolutions := []workflow.FindingResolution{resolution}
				if round == 1 {
					for id, f := range d.run.Validation.Findings {
						if f.WaveID == wave.ID && f.ExecutionFailure != nil {
							caseResolution := resolution
							caseResolution.FindingID, caseResolution.Decision = id, "SAME_AS"
							caseResolution.ProblemID = workflow.FindingProblemID(*d.run.Validation.Findings[finding])
							caseResolution.RootCause, caseResolution.Severity = "", ""
							resolutions = append(resolutions, caseResolution)
						}
					}
				}
				d.adjudicate(wave.ID, resolutions...)
				d.drive()
				id, in = d.action("engine.repair.v7")
				edit := workflow.ValidationResult{Binding: in.Binding, Status: "PASS", Development: &workflow.DevelopmentEvidence{Paths: []string{"app.go"}, Summary: "correct affected case output", AffectedCases: []string{affected}, CaseRuns: []workflow.RepairCaseEvidence{{Mode: qa.ReviewBlackbox, CaseID: affected, Result: qa.ExecutedPass, Procedure: "run app with the affected input", Observation: "specified output returned", Comparison: "exact output matches requirement"}}}}
				d.business(id, edit)
				if edit.Binding.PureP2 {
					d.verifyRepair(edit)
				}
				d.materialize()
				d.materialize()
				if round == 0 {
					d.recordExecutionScope(qa.ReviewBlackbox, "normal", "invalid")
				} else {
					d.recordExecutionScope(qa.ReviewBlackbox, affected)
				}
				if example.addGate && round == 0 {
					d.changeRoute(routeDecisionForGates([]string{"blackbox", "quality", "security"}))
					d.reopen()
					d.drive()
				}
			}
			id, in := d.action("engine.qa.execution.v4")
			report := executionFor(in)
			for i := range report.Records {
				if report.Records[i].CaseID == "normal" {
					report.Records[i].Provenance = qa.ProvenanceInherited
					report.Records[i].InheritedFromCandidate = original
					report.Records[i].ReuseEvidence = "use original recorded normal-input execution"
					report.Records[i].Procedure = ""
					report.Records[i].Observation = ""
					report.Records[i].Comparison = ""
				}
			}
			d.receipt(id)
			inheritanceEvidenceResult := nativeExecutionResult(in, workflow.ValidationResult{Binding: in.Binding, Status: "PASS", Execution: &report})
			a := d.submit(workflow.Event{Kind: workflow.KindWorkerResult, Result: &workflow.WorkerResultPayload{ActionID: id, Provider: fixtureProvider, Outcome: workflow.OutcomePass, PayloadDigest: "inheritance-evidence", Validation: &inheritanceEvidenceResult}})
			t.Logf("source=%s current=%s preceding repair affected=%v acceptance=%s", original, in.Binding.Candidate, example.affected, a.Status)
			if (a.Status == "ACCEPTED") != example.accepted {
				t.Errorf("inheritance acceptance=%s, want accepted=%v", a.Status, example.accepted)
			}
		})
	}
}
