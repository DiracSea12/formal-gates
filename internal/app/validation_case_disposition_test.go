package app

import (
	"encoding/json"
	"errors"
	"fmt"
	"formal-gates/internal/engine/definition"
	"formal-gates/internal/engine/persistence"
	"formal-gates/internal/engine/qa"
	"formal-gates/internal/engine/review"
	commandfixture "formal-gates/internal/engine/testkit/command"
	"formal-gates/internal/engine/workflow"
	"reflect"
	"slices"
	"strings"
	"testing"
)

// A faulty case is returned to its designer even when the user waives the product
// problem that another case of the same execution found.
func TestFaultyCaseIsReturnedWhenItsSiblingIsWaived(t *testing.T) {
	t.Parallel()
	for _, held := range []bool{false, true} {
		name := "normal"
		if held {
			name = "result-before-receipt"
		}
		t.Run(name, func(t *testing.T) {
			d := newValidationDriver(t, "blackbox")
			d.fixtureQAResults = map[string]workflow.CheckEvidence{
				"normal":  {ExitCode: 1, StdoutText: "unexpected valid-input error"},
				"invalid": {ExitCode: 0, StdoutText: "QA harness overwrote the rejecting exit"},
			}
			d.reviewReady()
			id, in := d.action("engine.qa.execution.v4")
			report := executionFor(in)
			for i := range report.Records {
				row := &report.Records[i]
				row.Result = qa.ExecutedFail
				if row.CaseID == "normal" {
					row.Comparison = "valid input must exit zero"
				} else {
					row.Comparison = "invalid input requires a rejecting exit status"
				}
			}
			result := nativeExecutionResult(in, workflow.ValidationResult{Binding: in.Binding, Status: "FAIL", Execution: &report})
			event := workflow.Event{ID: d.eventID(), Kind: workflow.KindWorkerResult, Result: &workflow.WorkerResultPayload{ActionID: id, Provider: fixtureProvider, Outcome: workflow.OutcomePass, PayloadDigest: "two-distinct-case-failures", Validation: &result}}
			if held {
				operation, err := fixtureExecution(t, d.f, id, d.session)
				if err != nil {
					t.Fatal(err)
				}
				event.Result.Execution = operation.Ref
				if got := d.submit(event); got.Status != "STAGED" {
					t.Fatal("result before receipt must wait for its execution", got)
				}
				d.reopen()
				d.submit(fixtureExecutionFact(t, d.f, operation, workflow.ExecutionStarted, "", string(d.eventID())))
				d.submit(fixtureExecutionFact(t, d.f, operation, workflow.ExecutionEnded, workflow.ExecutionCompleted, string(d.eventID())))
			} else {
				d.receipt(id)
				d.submit(event)
			}
			d.drive()
			wave := d.run.Validation.Waves[0]
			raw, _ := json.Marshal(wave.Targets[in.Binding.Task.String()].Execution)
			var normalFinding string
			var resolutions []workflow.FindingResolution
			for fid, f := range d.run.Validation.Findings {
				if f.ExecutionFailure == nil {
					t.Fatal("fixture produced a severity claim")
				}
				r := executionFailureResolution(fid)
				if f.ExecutionFailure.Cases[0] == "normal" {
					normalFinding = fid
					r.RootCause = "valid-input dispatch returns an error"
				} else {
					r.Decision = "DISMISSED"
					r.RootCause = ""
					r.Reason = "independent direct invocation confirms a harness defect, not a production defect"
				}
				resolutions = append(resolutions, r)
			}
			d.submit(workflow.Event{Kind: workflow.KindOperatorObservation, Observation: &workflow.OperatorObservationPayload{Subject: wave.ID, Validation: &workflow.ValidationObservation{Kind: "ADJUDICATE", Findings: resolutions}}})
			d.drive()
			problem := d.run.Validation.Findings[normalFinding].History[0].ProblemID
			if problem == "" {
				t.Fatal("valid-input defect lacks its canonical problem")
			}
			repairAction, repairInput := d.action("engine.repair.v7")
			repair, err := fixtureExecution(t, d.f, repairAction, d.session)
			if err != nil {
				t.Fatal(err)
			}
			d.submit(fixtureExecutionFact(t, d.f, repair, workflow.ExecutionStarted, "", string(d.eventID())))
			d.chooseValidation(workflow.ValidationRequest{Kind: "VALIDATION_DETAIL_DISPOSITION", Target: wave.ID, Obligations: []string{problem}, Remedies: []string{"REPAIR", "DISMISS"}}, "DISMISS")
			d.reopen()
			d.drive()
			if d.run.Validation.Waves[0].Status == "COMPLETE" {
				t.Fatal("waiving one implementation defect silently disposed a different failed QA case")
			}
			for _, pending := range d.run.PendingActions {
				if pending.Task == repairInput.Binding.Task {
					t.Fatal("waived implementation repair remains executable")
				}
			}
			late := workflow.Event{ID: d.eventID(), Kind: workflow.KindWorkerResult, Result: &workflow.WorkerResultPayload{ActionID: repairAction, Provider: fixtureProvider, Outcome: workflow.OutcomePass, PayloadDigest: "late completed waived repair", Validation: &workflow.ValidationResult{Binding: repairInput.Binding, Status: "PASS", Development: &workflow.DevelopmentEvidence{Paths: []string{"app.go"}, Summary: "late repair completion", AffectedCases: []string{"normal"}}}}}
			late.Result.Execution = repair.Ref
			if got := d.submit(late); got.Status != "OBSOLETE_RESULT" {
				t.Fatalf("late retired repair was not audited: %+v", got)
			}
			d.reopen()
			d.drive()
			before, err := d.f.engine.Load()
			if err != nil {
				t.Fatal(err)
			}
			archived := before.State.ObsoleteResults[repairAction]
			if len(archived) != 1 || !reflect.DeepEqual(archived[0].Validation, late.Result.Validation) || len(d.run.AdapterIntents) != 0 {
				t.Fatal("late repair altered validation or lost raw evidence", d.run.AdapterIntents)
			}
			d.submit(late)
			after, err := d.f.engine.Load()
			if err != nil {
				t.Fatal(err)
			}
			if !reflect.DeepEqual(before, after) {
				t.Fatal("late repair replay rewrote state")
			}
			current := d.run.Validation.Waves[0]
			_, design := d.action("engine.qa.design.v6")
			findings := design.RevisionInstruction.Review().Findings()
			if current.Status != "INVALIDATED" || len(d.run.PendingAsks) != 0 || len(findings) != 1 || findings[0].ID != "invalid" {
				t.Fatal("the faulty case was not returned alone and without a question", current.Status, d.run.PendingAsks, findings)
			}
			executionAfter, _ := json.Marshal(current.Targets[in.Binding.Task.String()].Execution)
			if string(raw) != string(executionAfter) {
				t.Fatal("returning a case rewrote actual execution evidence")
			}
			if d.run.Validation.Problems[problem].ResolvedWave != "" {
				t.Fatal("waiver pretended the implementation problem was repaired")
			}
		})
	}
}

// A failure that returns after its problem was settled is a new problem. The
// settled one cannot take it over.
func TestResolvedProblemDoesNotDisposeCurrentCaseFailure(t *testing.T) {
	t.Parallel()
	for _, rawOpen := range []bool{false, true} {
		t.Run(fmt.Sprintf("independent-raw=%t", rawOpen), func(t *testing.T) {
			t.Parallel()
			d := newValidationDriver(t, "blackbox", "quality")
			d.reviewReady()
			qaDispatch, qi := d.action("engine.qa.execution.v4")
			initial := executionFor(qi)
			d.business(qaDispatch, nativeExecutionResult(qi, workflow.ValidationResult{Binding: qi.Binding, Status: "PASS", Execution: &initial}))
			gate, gi := d.gateAction("quality")
			d.business(gate, workflow.ValidationResult{Binding: gi.Binding, Status: "FAIL", Findings: []review.Finding{{Severity: "P2", Message: "a valid input variant is rejected by the optional whitespace parser"}}})
			d.drive()
			initialWave := d.run.Validation.Waves[0]
			for fid := range d.run.Validation.Findings {
				r := workflow.FindingResolution{FindingID: fid, Decision: "NEW", RootCause: "the optional whitespace parser rejects a documented valid input variant", Severity: "P2", Reason: "confirmed the specific valid input rejection"}
				d.submit(workflow.Event{Kind: workflow.KindOperatorObservation, Observation: &workflow.OperatorObservationPayload{Subject: initialWave.ID, Validation: &workflow.ValidationObservation{Kind: "ADJUDICATE", Findings: []workflow.FindingResolution{r}}}})
			}
			d.drive()
			repair, ri := d.action("engine.repair.v7")
			completion := workflow.ValidationResult{Binding: ri.Binding, Status: "PASS", Development: &workflow.DevelopmentEvidence{Paths: []string{"app.go"}, Summary: "correct whitespace validation", AffectedCases: []string{"normal"}, CaseRuns: []workflow.RepairCaseEvidence{{Mode: qa.ReviewBlackbox, CaseID: "normal", Result: qa.ExecutedPass, Procedure: "run app with the representative valid input", Observation: "exit zero", Comparison: "normal input succeeds as required"}}}}
			d.business(repair, completion)
			d.verifyRepair(completion)
			d.materialize()
			d.materialize()
			var original string
			for id, p := range d.run.Validation.Problems {
				original = id
				t.Logf("prior problem=%s resolved=%s", id, p.ResolvedWave)
			}

			priorProblem, _ := json.Marshal(d.run.Validation.Problems[original])
			d.recordExecutionScope(qa.ReviewBlackbox, "normal", "invalid")
			affected, ai := d.action("engine.qa.execution.v4")
			affectedReport := executionFor(ai)
			d.business(affected, nativeExecutionResult(ai, workflow.ValidationResult{Binding: ai.Binding, Status: "PASS", Execution: &affectedReport}))
			d.assertRequiredValidationComplete(qa.ScopeAffected)
			d.submit(workflow.Event{Kind: workflow.KindRequestControl, Request: &workflow.RequestPayload{Control: workflow.ControlValidation, Options: []workflow.AskOption{{ID: "approve", Label: "Repeat selected QA"}}, Validation: &workflow.ValidationRequest{Kind: "QA_RETRY"}}})
			decideValidation(d, d.validationAsk("QA_RETRY"), "approve", ai.Binding.Task.String())
			d.fixtureQAResults = map[string]workflow.CheckEvidence{"normal": {ExitCode: 1, StdoutText: "unexpected whitespace validation error"}}
			d.recordExecutionScope(qa.ReviewBlackbox, "normal", "invalid")
			d.drive()
			id, in := d.action("engine.qa.execution.v4")
			if in.Execution.Scope != qa.ScopeAffected || len(in.RequiredCases) != 2 {
				t.Fatal("explicit QA retry lost its complete approved scope")
			}
			report := executionFor(in)
			for i := range report.Records {
				if report.Records[i].CaseID == "normal" {
					report.Records[i].Result = qa.ExecutedFail
					report.Records[i].Comparison = "documented valid input must exit zero"
				}
			}
			result := nativeExecutionResult(in, workflow.ValidationResult{Binding: in.Binding, Status: "FAIL", Execution: &report})
			if rawOpen {
				result.Findings = []review.Finding{{Severity: "P1", Message: "normal commands corrupt the active configuration", SeverityRationale: "Normal invocation corrupts required persistent state", Requirement: "AC-001", NormalPath: "app run valid input", ActualError: "configuration becomes empty", DeferralImpact: "subsequent normal invocations cannot run", Locations: []string{"app.go:1"}}}
			}
			d.business(id, result)
			d.drive()
			wave := d.run.Validation.Waves[len(d.run.Validation.Waves)-1]
			var failedFinding, extraFinding string
			var resolutions []workflow.FindingResolution
			for fid, f := range d.run.Validation.Findings {
				if f.WaveID != wave.ID {
					continue
				}
				r := executionFailureResolution(fid)
				if f.ExecutionFailure != nil {
					failedFinding = fid
					r.RootCause = "the optional whitespace parser rejects a documented valid input variant"
					r.Reason = "the newly executed failure has the same confirmed five dimensions"
				} else {
					extraFinding = fid
					r.Severity = "P1"
					r.RootCause = "configuration writer truncates the active file"
				}
				resolutions = append(resolutions, r)
			}
			settled := slices.Clone(resolutions)
			for i := range settled {
				if settled[i].FindingID == failedFinding {
					settled[i].Decision, settled[i].ProblemID = "SAME_AS", original
				}
			}
			refused := d.bindAdjudication(workflow.Event{ID: d.eventID(), Kind: workflow.KindOperatorObservation, Observation: &workflow.OperatorObservationPayload{Subject: wave.ID, Validation: &workflow.ValidationObservation{Kind: "ADJUDICATE", Findings: settled}}})
			if _, _, err := d.f.Submit(refused); err == nil || !strings.Contains(err.Error(), "已经了结") {
				t.Fatal("a settled problem took over a new failure", err)
			}
			d.adjudicate(wave.ID, resolutions...)
			d.reopen()
			d.drive()
			_, repairInput := d.action("engine.repair.v7")
			current := d.run.Validation.Waves[len(d.run.Validation.Waves)-1]
			expected := []string{d.run.Validation.Findings[failedFinding].History[0].ProblemID}
			if rawOpen {
				expected = append(expected, d.run.Validation.Findings[extraFinding].History[0].ProblemID)
			}
			slices.Sort(expected)
			if repairInput.Binding.WaveID != wave.ID || !reflect.DeepEqual(current.Repair.Problems, expected) || slices.Contains(expected, original) {
				t.Fatal("the failure was not repaired as its own problem", current.Repair.Problems, expected)
			}
			if !reflect.DeepEqual(current.Targets[in.Binding.Task.String()].Execution, &report) {
				t.Fatal("the judgment rewrote original actual failure")
			}
			afterProblem := *d.run.Validation.Problems[original]
			var beforeProblem workflow.ValidationProblem
			if err := json.Unmarshal(priorProblem, &beforeProblem); err != nil {
				t.Fatal(err)
			}
			if afterProblem.ResolvedWave != beforeProblem.ResolvedWave || afterProblem.ResolvedWave == "" {
				t.Fatal("the new failure altered the completed problem")
			}
			before, err := d.f.engine.Load()
			if err != nil {
				t.Fatal(err)
			}
			d.drive()
			after, err := d.f.engine.Load()
			if err != nil {
				t.Fatal(err)
			}
			if !reflect.DeepEqual(before, after) {
				t.Fatal("repeated settled drive changed facts")
			}
		})
	}
}

func TestDispositionRecoversLostCommitResponse(t *testing.T) {
	t.Parallel()
	d := postwaveRepairOffer(t)
	ask := d.validationAsk("REPAIR")
	d.submit(workflow.Event{Kind: workflow.KindDecide, Decide: &workflow.DecidePayload{
		Request: workflow.RequestID(ask.RequestID), Token: ask.Token, Choice: "decline",
	}})
	d.reopen()
	installGateClaimFault(t, d, func(point persistence.FaultPoint) error {
		if point == persistence.FaultCommitResponseLost {
			return &persistence.InjectedCrashError{Point: point}
		}
		return nil
	})
	if _, err := d.f.RequestWorkflowChoice(); !errors.Is(err, persistence.ErrInjectedCrash) {
		t.Fatal("expected to lose the disposition commit response", err)
	}
	d.reopen()
	original := d.validationAsk("VALIDATION_DETAIL_DISPOSITION")
	revision := d.run.Revision
	if created, err := d.f.RequestWorkflowChoice(); err != nil || created {
		t.Fatal("recovery published another disposition", err)
	}
	d.drive()
	if d.run.Revision != revision || len(d.run.PendingAsks) != 1 || !reflect.DeepEqual(d.run.PendingAsks[0], original) {
		t.Fatal("recovery changed the committed disposition", d.run.PendingAsks)
	}
}

// failingCaseDriver delivers a candidate whose gate passes and whose two cases
// run. Their results are up to the test.
func failingCaseDriver(t *testing.T) *validationDriver {
	t.Helper()
	d := twoCaseDriver(t)
	passGate(d)
	return d
}

// twoCaseDriver delivers a candidate whose gate and two cases are still to be
// judged.
func twoCaseDriver(t *testing.T) *validationDriver {
	t.Helper()
	d, _ := nativeQACheckDriverAt(t, t.TempDir(), func(m *qa.AcceptanceManifest) {
		m.Cases[0].Operations = []qa.Operation{{Kind: qa.OperationShell, Command: commandfixture.Shell("printf accepted", "[Console]::Write('accepted')")}}
		m.Cases[1].Operations = []qa.Operation{{Kind: qa.OperationShell, Command: commandfixture.Shell("printf refused", "[Console]::Write('refused')")}}
	}, "quality")
	return d
}

// failGate reports one defect that the current gate review found.
func failGate(d *validationDriver) {
	d.t.Helper()
	action, input := awaitInput(d, definition.HandlerGate)
	d.business(action, workflow.ValidationResult{Binding: input.Binding, Status: "FAIL", Findings: []review.Finding{gateFinding("P1")}})
}

// executeCases reports the results of exactly the expected cases. Only failed
// does not meet its oracle.
func executeCases(d *validationDriver, failed string, expected ...string) {
	d.t.Helper()
	action, input := awaitQAInput(d.t, d, func(input workflow.ValidationInput) bool { return len(input.ExecutionFacts) == len(expected) })
	var executed []string
	for _, fact := range input.ExecutionFacts {
		executed = append(executed, fact.CaseID)
	}
	if !slices.Equal(executed, expected) {
		d.t.Fatalf("executed %v, want %v", executed, expected)
	}
	report, status := executionFor(input), "PASS"
	for i := range report.Records {
		if report.Records[i].CaseID == failed {
			report.Records[i].Result, status = qa.ExecutedFail, "FAIL"
		}
	}
	d.business(action, nativeExecutionResult(input, workflow.ValidationResult{Binding: input.Binding, Status: status, Execution: &report}))
}

func correctOracle(d *validationDriver, oracle string) {
	d.t.Helper()
	reviseCases(d, func(manifest *qa.AcceptanceManifest) { manifest.Cases[1].Oracle = oracle })
	judgeCases(d, nil)
}

// A case that failed because its own oracle is wrong returns to its designer
// with the failure and the judgment. Nobody is asked, and nothing that passed
// is repeated.
func TestCaseWithAWrongOracleReturnsToItsDesigner(t *testing.T) {
	requireEndToEnd(t)
	t.Parallel()
	restarts(t, func(t *testing.T, step func(*validationDriver)) {
		d := failingCaseDriver(t)
		executeCases(d, "invalid", "invalid", "normal")
		awaitJudgment(d)
		step(d)
		judgeFailures(d, caseFaults{execution: "invalid"})
		step(d)
		returnedCases(d, "refused", "invalid")
		correctOracle(d, "prints that the input is refused")
		step(d)
		await(d, "wave of the corrected case", func() bool { return len(d.run.Validation.Waves) == 2 })
		for _, target := range currentWave(d).Targets {
			if target.Gate == "quality" && target.Status != "PASS" {
				t.Fatal("the passed gate was ordered again", target.Status)
			}
		}
		executeCases(d, "", "invalid")
		awaitWave(d, "COMPLETE")
		if len(d.run.WaivedProblems) != 0 || len(d.run.NotGuaranteed) != 0 {
			t.Fatal("a corrected case is reported as a gap", d.run.WaivedProblems, d.run.NotGuaranteed)
		}
	})
}

// Revised cases leave the candidate that the gate reviewed as it is, so the gate
// keeps its findings together with what was decided about them.
func TestRevisedCasesKeepTheJudgedGate(t *testing.T) {
	requireEndToEnd(t)
	t.Parallel()
	revised := func(d *validationDriver) {
		d.t.Helper()
		correctOracle(d, "prints that the input is refused")
		await(d, "wave of the revised cases", func() bool { return len(d.run.Validation.Waves) == 2 })
		waves := d.run.Validation.Waves
		if waves[0].Candidate != waves[1].Candidate {
			d.t.Fatal("the revised cases changed the candidate", waves[0].Candidate, waves[1].Candidate)
		}
		status := ""
		for _, target := range waves[1].Targets {
			if target.Gate == "quality" {
				status = target.Status
			}
		}
		if status != "FAIL" {
			d.t.Fatal("the judged gate was ordered again", status)
		}
	}
	t.Run("rejected finding", func(t *testing.T) {
		t.Parallel()
		restarts(t, func(t *testing.T, step func(*validationDriver)) {
			d := twoCaseDriver(t)
			failGate(d)
			executeCases(d, "invalid", "invalid", "normal")
			awaitJudgment(d)
			judgeFailures(d, caseFaults{execution: "invalid", gateRejected: true})
			step(d)
			revised(d)
			step(d)
			executeCases(d, "", "invalid")
			awaitWave(d, "COMPLETE")
			if len(d.run.Validation.Findings) != 2 || len(d.run.WaivedProblems) != 0 {
				t.Fatal("the rejected finding came back", d.run.Validation.Findings, d.run.WaivedProblems)
			}
		})
	})
	t.Run("unrepaired finding", func(t *testing.T) {
		t.Parallel()
		d := twoCaseDriver(t)
		failGate(d)
		executeCases(d, "", "invalid", "normal")
		awaitJudgment(d)
		judgeFailures(d, caseFaults{})
		d.chooseValidation(workflow.ValidationRequest{Kind: "THAW", Mode: qa.ReviewBlackbox, Category: "CASE_EXECUTABILITY", AffectedCases: []string{"invalid"}}, "")
		d.drive()
		revised(d)
		executeCases(d, "", "invalid")
		_, input := awaitInput(d, definition.HandlerRepair)
		if len(input.Repair.Findings) != 1 || input.Repair.Findings[0].Disposition != "repair" {
			t.Fatal("the unrepaired finding does not reach its repair", input.Repair.Findings)
		}
	})
}

// A case that keeps failing for its own fault is judged like a case that keeps
// failing its review, except that nobody can pass it over.
func TestCaseThatKeepsFailingForItsOwnFaultIsJudged(t *testing.T) {
	requireEndToEnd(t)
	t.Parallel()
	restarts(t, func(t *testing.T, step func(*validationDriver)) {
		d := failingCaseDriver(t)
		executeCases(d, "invalid", "invalid", "normal")
		awaitJudgment(d)
		judgeFailures(d, caseFaults{execution: "invalid"})
		step(d)
		returnedCases(d, "refused", "invalid")
		correctOracle(d, "prints that the input is refused twice")
		executeCases(d, "invalid", "invalid")
		awaitJudgment(d)
		judgeFailures(d, caseFaults{execution: "invalid"})
		step(d)
		requireLimitJudgment(d, "invalid")
		mustRuleCases(d, workflow.FindingJudgment{Decision: workflow.FindingDeferred, Reason: "输出还没有定下来"})
		step(d)
		awaitWave(d, "COMPLETE")
		if waived := d.run.WaivedProblems; len(waived) != 1 || !strings.Contains(waived[0].Message, "执行时没有通过") {
			t.Fatal("the delivery does not state what it leaves unverified", waived)
		}
	})
}
