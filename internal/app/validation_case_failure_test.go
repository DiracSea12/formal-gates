package app

import (
	"encoding/json"
	"formal-gates/internal/engine/qa"
	"formal-gates/internal/engine/review"
	"formal-gates/internal/engine/workflow"
	"reflect"
	"slices"
	"strings"
	"testing"
)

func executionFailureResolution(id string) workflow.FindingResolution {
	return workflow.FindingResolution{FindingID: id, Decision: "NEW", RootCause: "input processing returns a result different from the approved oracle", Reason: "confirmed execution evidence against the requirement and case oracle"}
}

func TestCaseFailuresUseOriginalEvidenceAndOneAdjudicatedRepair(t *testing.T) {
	t.Parallel()
	for _, delivery := range []string{"normal", "held", "checkpoint", "replacement"} {
		t.Run(delivery, func(t *testing.T) {
			t.Parallel()
			d := newValidationDriver(t, "blackbox", "quality")
			d.fixtureQAResults = map[string]workflow.CheckEvidence{
				"normal":  {ExitCode: 1, StdoutText: "unexpected valid-input error"},
				"invalid": {ExitCode: 0, StdoutText: "invalid input accepted"},
			}
			d.reviewReady()
			id, in := d.action("engine.qa.execution.v4")
			report := executionFor(in)
			for i := range report.Records {
				report.Records[i].Result = qa.ExecutedFail
				report.Records[i].Comparison = "expected outcome differs from the recorded observation"
			}
			result := nativeExecutionResult(in, workflow.ValidationResult{Binding: in.Binding, Status: "FAIL", Execution: &report})
			if delivery == "checkpoint" || delivery == "replacement" {
				d.receipt(id)
				partial := report
				partial.Records = report.Records[:1]
				partial.Binding.ActualCaseIDs = []string{partial.Records[0].CaseID}
				partResult := result
				partResult.Execution = &partial
				partResult.Checkpoint = true
				ev := workflow.Event{ID: d.eventID(), Kind: workflow.KindWorkerResult, Result: &workflow.WorkerResultPayload{ActionID: id, Provider: fixtureProvider, Outcome: workflow.OutcomePass, PayloadDigest: "partial-failure", Validation: &partResult}}
				d.submit(ev)
				d.submit(ev)
				d.reopen()
				d.drive()
				if len(d.run.Validation.Findings) != 0 {
					t.Fatal("checkpoint created premature repair findings")
				}
				if delivery == "replacement" {
					operation := replaceFixtureExecution(t, d, id)
					context, ok := driverState(t, d).WorkerExecutionContext(operation.Ref, d.f.definition)
					if !ok || context.Validation == nil || !reflect.DeepEqual(context.Validation.Completed, partial.Records) || context.Validation.Binding != in.Binding {
						t.Fatal("replacement lost the original failed-case checkpoint")
					}
				}

				remaining := report
				remaining.Records = report.Records[1:]
				remaining.Binding.ActualCaseIDs = []string{remaining.Records[0].CaseID}
				result.Execution = &remaining
			} else if delivery == "normal" {
				d.receipt(id)
			}
			ev := workflow.Event{ID: d.eventID(), Kind: workflow.KindWorkerResult, Result: &workflow.WorkerResultPayload{ActionID: id, Provider: fixtureProvider, Outcome: workflow.OutcomePass, PayloadDigest: "complete-failure", Validation: &result}}
			var heldOperation workflow.ExecutionOperation
			if delivery == "held" {
				var err error
				heldOperation, err = fixtureExecution(t, d.f, id)
				if err != nil {
					t.Fatal(err)
				}
				ev.Result.Execution = heldOperation.Ref
			}
			accepted := d.submit(ev)
			if delivery == "held" {
				if accepted.Status != "STAGED" {
					t.Fatal(accepted)
				}
				d.reopen()
				d.receipt(id)
				d.submit(fixtureExecutionFact(t, d.f, heldOperation, workflow.ExecutionEnded, workflow.ExecutionCompleted, string(d.eventID())))
			} else if accepted.Status != "ACCEPTED" {
				t.Fatal(accepted)
			}
			d.submit(ev)
			d.reopen()
			d.drive()
			gate, gi := d.gateAction("quality")
			d.business(gate, workflow.ValidationResult{Binding: gi.Binding, Status: "PASS"})
			wave := d.run.Validation.Waves[0]
			raw, _ := json.Marshal(d.run.Validation.Waves[0].Targets[in.Binding.Task.String()].Execution)
			var ids []string
			for fid, f := range d.run.Validation.Findings {
				if f.Raw != nil || f.ExecutionFailure == nil || f.ExecutionFailure.ResultAction != id {
					t.Fatalf("failure lost original domain: %+v", f)
				}
				ids = append(ids, fid)
			}
			slices.Sort(ids)
			if len(ids) != 2 || wave.Status != "ADJUDICATING" || wave.Repair != nil {
				t.Fatal("each failed case must independently await Operator verification")
			}
			graded := workflow.FindingJudgment{Decision: "NEW", RootCause: "the input is ignored", Severity: "P1", Reason: "checked"}
			if _, err := answerJudgments(d, graded, graded); err == nil || !strings.Contains(err.Error(), "findings 第 1 项.severity：这里没有这个字段") {
				t.Fatal("a case execution failure was given a severity", err)
			}
			resolution := executionFailureResolution(ids[0])
			d.rejectAdjudication(wave.ID, "must cover every finding awaiting judgment", resolution)
			second := executionFailureResolution(ids[1])
			second.Decision = "SAME_AS"
			second.ProblemID = workflow.FindingProblemID(*d.run.Validation.Findings[ids[0]])
			d.adjudicate(wave.ID, resolution, second)
			d.reopen()
			d.drive()
			repair, ri := d.action("engine.repair.v7")
			if len(ri.Repair.Problems) != 1 || len(ri.Repair.ExecutionFailures) != 2 || ri.Repair.Obligation.PureP2 {
				t.Fatalf("wrong repair diagnosis: %+v", ri.Repair)
			}
			for _, failure := range ri.Repair.ExecutionFailures {
				if failure.Binding != in.Binding || len(failure.Records) != 1 {
					t.Fatal("repair omitted original binding or failed edge")
				}
				row := failure.Records[0]
				index := slices.IndexFunc(report.Records, func(r qa.ExecutionRecord) bool { return r.CaseID == row.CaseID })
				if index < 0 || !reflect.DeepEqual(row, report.Records[index]) || row.CaseID != d.run.Validation.Findings[failure.FindingID].ExecutionFailure.Cases[0] {
					t.Fatal("repair changed original execution contents")
				}
			}
			frozen, _ := json.Marshal(ri)
			d.reopen()
			again, _ := json.Marshal(d.run.ValidationInputs[repair])
			if string(frozen) != string(again) {
				t.Fatal("reopen changed signed repair input")
			}
			repaired := gateRepairResult(ri)
			repaired.Development.AffectedCases = []string{"normal", "invalid"}
			repaired.Development.CaseRuns = append(repaired.Development.CaseRuns, workflow.RepairCaseEvidence{Mode: qa.ReviewBlackbox, CaseID: "invalid", Result: qa.ExecutedPass, Procedure: "run invalid input", Observation: "input rejected", Comparison: "matches input rejection oracle"})
			d.fixtureQAResults = nil
			d.business(repair, repaired)
			d.materialize()
			d.materialize()
			d.recordExecutionScope(qa.ReviewBlackbox, "normal", "invalid")
			for tries := 0; tries < 5; tries++ {
				d.drive()
				if d.run.Validation.Waves[len(d.run.Validation.Waves)-1].Status == "COMPLETE" && d.run.Validation.Waves[len(d.run.Validation.Waves)-1].Scope == qa.ScopeAffected {
					break
				}
				for action, input := range d.run.ValidationInputs {
					switch input.Handler {
					case "engine.qa.execution.v4":
						r := executionFor(input)
						d.business(action, nativeExecutionResult(input, workflow.ValidationResult{Binding: input.Binding, Status: "PASS", Execution: &r}))
					case "engine.gate.v3":
						d.business(action, workflow.ValidationResult{Binding: input.Binding, Status: "PASS"})
					}
				}
			}
			last := d.run.Validation.Waves[len(d.run.Validation.Waves)-1]
			if last.Status != "COMPLETE" || last.Scope != qa.ScopeAffected {
				t.Fatal("case repair failed to complete required affected validation")
			}
			retained, _ := json.Marshal(d.run.Validation.Waves[0].Targets[in.Binding.Task.String()].Execution)
			if string(raw) != string(retained) {
				t.Fatal("revalidation rewrote original failed report")
			}
		})
	}
}

func TestCompletedCandidateAcceptsNewCorrectedProblem(t *testing.T) {
	t.Parallel()
	d, finding, origin := validationWithGateFinding(t)
	resolveGateFinding(d, finding, origin)
	action, input := d.action("engine.repair.v7")
	originalTask := input.Binding.Task
	repairResult := gateRepairResult(input)
	d.business(action, repairResult)
	d.verifyRepair(repairResult)
	d.materialize()
	d.materialize()
	d.recordExecutionScope(qa.ReviewBlackbox, "normal", "invalid")
	action, input = d.action("engine.qa.execution.v4")
	execution := executionFor(input)
	d.business(action, nativeExecutionResult(input, workflow.ValidationResult{Binding: input.Binding, Status: "PASS", Execution: &execution}))
	d.drive()
	snapshot, err := d.f.engine.Load()
	if err != nil {
		t.Fatal(err)
	}
	completed := d.run.Validation.Waves[len(d.run.Validation.Waves)-1]
	if !snapshot.State.FinalValidationComplete(d.f.definition) || completed.Status != "COMPLETE" || completed.Counted {
		t.Fatal("setup requires a completed pure P2 candidate")
	}
	correction := d.run.Validation.Findings[finding].History[0]
	correction.Decision = "NEW"
	correction.ProblemID = ""
	correction.Supersedes = 1
	correction.RootCause = "Independent reproduction confirms required output content is missing, separate from ordering"
	correction.Severity = "P1"
	correction.Reason = "Reproduced a distinct missing-content defect after the ordering repair was verified"
	d.submit(workflow.Event{Kind: workflow.KindOperatorObservation, Observation: &workflow.OperatorObservationPayload{Subject: origin, Validation: &workflow.ValidationObservation{Kind: "ADJUDICATE", Findings: []workflow.FindingResolution{correction}}}})
	d.reopen()
	d.drive()
	_, repair := d.action("engine.repair.v7")
	if repair.Binding.Task == originalTask || repair.Binding.Candidate != completed.Candidate.Identity || repair.Repair == nil {
		t.Fatal("new problem did not follow the repaired candidate's unique duty")
	}
	current := d.run.Validation.Waves[len(d.run.Validation.Waves)-1]
	if !current.Counted {
		t.Fatal("actual new non-P2 obligation was silently treated as pure P2")
	}
	id := d.run.Validation.Findings[finding].History[1].ProblemID
	found := false
	for _, p := range repair.Repair.Problems {
		if p.ID == id {
			found = true
		}
	}
	if !found {
		t.Fatal("new corrected problem omitted from repair evidence")
	}
}

func TestCaseFailuresRemainModeBound(t *testing.T) {
	t.Parallel()
	d := newValidationDriver(t, "blackbox", "whitebox", "quality")
	id, in := d.action("engine.qa.design.v6")
	m := simpleManifest(in)
	d.business(id, workflow.ValidationResult{Binding: in.Binding, Status: "PASS", Manifest: &m})
	d.drive()
	id, in = d.action("engine.qa.review.rationale.v2")
	r := approvedReview(m)
	d.business(id, workflow.ValidationResult{Binding: in.Binding, Status: "PASS", Review: &r})
	id, in = d.action("engine.development.batch.v6")
	d.business(id, workflow.ValidationResult{Binding: in.Binding, Status: "PASS", Development: &workflow.DevelopmentEvidence{Completion: commandCompletion(), Paths: []string{"app.go"}, Summary: "input validation"}})
	d.materialize()
	d.materialize()
	id, in = d.action("engine.qa.design.v6")
	m = in.Manifest
	for _, item := range []struct{ id, scenario string }{{"normal", "SUCCESS"}, {"invalid", "MISUSE"}} {
		m.Cases = append(m.Cases, qa.AcceptanceCase{CaseID: "white-" + item.id, Scenario: item.scenario, TestRef: "app_test.go::Test" + map[string]string{"normal": "Normal", "invalid": "Invalid"}[item.id], Oracle: "specified input outcome"})
		m.Edges = append(m.Edges, qa.CoverageEdge{SourceID: "REQ-001", PointID: "AC-001", CaseID: "white-" + item.id})
	}
	d.business(id, workflow.ValidationResult{Binding: in.Binding, Status: "PASS", Manifest: &m, Development: &workflow.DevelopmentEvidence{Paths: []string{"app_test.go"}}})
	d.materialize()
	id, in = d.action("engine.qa.review.rationale.v2")
	r = approvedReview(m)
	d.business(id, workflow.ValidationResult{Binding: in.Binding, Status: "PASS", Review: &r})
	d.drive()
	d.fixtureQAResults = map[string]workflow.CheckEvidence{
		"normal":       {ExitCode: 1, StdoutText: "unexpected valid-input error"},
		"white-normal": {ExitCode: 1, StdoutText: "{\"Action\":\"run\",\"Test\":\"TestNormal\"}\n{\"Action\":\"fail\",\"Test\":\"TestNormal\"}\n"},
	}
	d.materialize()
	actions := map[qa.ReviewKind]string{}
	for action, input := range d.run.ValidationInputs {
		if input.Handler != "engine.qa.execution.v4" {
			continue
		}
		report := executionFor(input)
		for i := range report.Records {
			if report.Records[i].CaseID == "normal" || report.Records[i].CaseID == "white-normal" {
				report.Records[i].Result = qa.ExecutedFail
				report.Records[i].Comparison = "expected success"
			}
		}
		actions[input.Manifest.Binding.ReviewKind] = action
		d.business(action, nativeExecutionResult(input, workflow.ValidationResult{Binding: input.Binding, Status: "FAIL", Execution: &report}))
	}
	gate, gi := d.gateAction("quality")
	d.business(gate, workflow.ValidationResult{Binding: gi.Binding, Status: "PASS"})
	d.reopen()
	d.drive()
	if len(d.run.Validation.Findings) != 2 {
		t.Fatal("failed cases were collapsed across modes")
	}
	wave := d.run.Validation.Waves[0]
	var resolutions []workflow.FindingResolution
	for fid, f := range d.run.Validation.Findings {
		if f.ExecutionFailure == nil || (f.ExecutionFailure.Cases[0] != "normal" && f.ExecutionFailure.Cases[0] != "white-normal") {
			t.Fatal("wrong case failure")
		}
		resolution := executionFailureResolution(fid)
		resolutions = append(resolutions, resolution)
	}
	d.adjudicate(wave.ID, resolutions...)
	d.drive()
	_, repair := d.action("engine.repair.v7")
	if len(repair.Repair.Problems) != 2 || len(repair.Repair.ExecutionFailures) != 2 {
		t.Fatal("independent mode diagnoses lost their responsibilities")
	}
	for _, failure := range repair.Repair.ExecutionFailures {
		f := d.run.Validation.Findings[failure.FindingID]
		if actions[failure.Records[0].ReviewKind] != f.ExecutionFailure.ResultAction || len(failure.Records) != 1 || failure.Binding != d.run.DispatchBindings[f.ExecutionFailure.ResultAction] {
			t.Fatal("failure evidence crossed mode or dispatch identity")
		}
	}
}

func TestCaseFailureDoesNotPromoteIndependentAdvisories(t *testing.T) {
	t.Parallel()
	d := newValidationDriver(t, "blackbox")
	d.fixtureQAResults = map[string]workflow.CheckEvidence{"invalid": {ExitCode: 0, StdoutText: "invalid input accepted"}}
	d.reviewReady()
	id, in := d.action("engine.qa.execution.v4")
	report := executionFor(in)
	report.Records[0].Result = qa.ExecutedFail
	report.Records[0].Comparison = "actual input outcome violates requirement"
	raw := []review.Finding{{Severity: "P2", Message: "optional output formatting improvement"}, {Severity: "P3", Message: "optional internal naming cleanup"}}
	d.business(id, nativeExecutionResult(in, workflow.ValidationResult{Binding: in.Binding, Status: "FAIL", Execution: &report, Findings: raw}))
	d.drive()
	wave := d.run.Validation.Waves[0]
	var caseID string
	var resolutions []workflow.FindingResolution
	for fid, f := range d.run.Validation.Findings {
		r := executionFailureResolution(fid)
		if f.Raw != nil {
			r.Severity = f.Raw.Severity
			r.RootCause = f.Raw.Message
		} else {
			caseID = fid
		}
		resolutions = append(resolutions, r)
	}
	d.adjudicate(wave.ID, resolutions...)
	d.reopen()
	d.drive()
	_, repair := d.action("engine.repair.v7")
	problem := d.run.Validation.Findings[caseID].History[0].ProblemID
	if len(repair.Repair.Obligation.Problems) != 1 || repair.Repair.Obligation.Problems[0] != problem {
		t.Fatal("independent advisory was promoted into mandatory repair")
	}
	for _, f := range d.run.Validation.Findings {
		if f.Raw != nil && !slices.ContainsFunc(raw, func(r review.Finding) bool { return reflect.DeepEqual(r, *f.Raw) }) {
			t.Fatal("raw advisory evidence was rewritten")
		}
	}
}
