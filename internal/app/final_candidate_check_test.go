package app

import (
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"formal-gates/internal/engine/definition"
	developmentplan "formal-gates/internal/engine/plan"
	"formal-gates/internal/engine/qa"
	commandfixture "formal-gates/internal/engine/testkit/command"
	"formal-gates/internal/engine/workflow"
)

// await drives the run until its projection satisfies ready. Only the program's
// own effects move a run on between two drives, so await fails once none is
// outstanding and a further drive changed nothing.
func await(d *validationDriver, reason string, ready func() bool) {
	d.t.Helper()
	for settled := uint64(0); ; time.Sleep(10 * time.Millisecond) {
		if d.drive(); ready() {
			return
		}
		if d.run.Next.Operator == nil && (programEffectOutstanding(d) || d.run.Revision != settled) {
			settled = d.run.Revision
			continue
		}
		var workers []string
		for _, input := range d.run.ValidationInputs {
			workers = append(workers, input.Handler)
		}
		d.t.Fatalf("%s cannot happen any more; next: %+v; workers with input: %v; asks: %+v; rejected: %+v", reason, d.run.Next, workers, d.run.PendingAsks, driverState(d.t, d).RejectedResults)
	}
}

// programEffectOutstanding reports whether the program still executes an effect.
// The mocked host settles every effect within a drive.
func programEffectOutstanding(d *validationDriver) bool {
	if d.mockNative {
		return false
	}
	for _, intent := range d.run.AdapterIntents {
		if intent.Adapter != nil {
			return true
		}
	}
	return false
}

func currentWave(d *validationDriver) workflow.ValidationWave {
	return d.run.Validation.Waves[len(d.run.Validation.Waves)-1]
}

func awaitWave(d *validationDriver, status string) {
	d.t.Helper()
	await(d, "wave status "+status, func() bool { return currentWave(d).Status == status })
}

func awaitJudgment(d *validationDriver) {
	d.t.Helper()
	await(d, "judgment", func() bool { return d.run.Adjudication != nil })
}

func awaitInput(d *validationDriver, handler string) (action string, input workflow.ValidationInput) {
	d.t.Helper()
	return awaitMatchingInput(d, handler, func(workflow.ValidationInput) bool { return true })
}

func awaitMatchingInput(d *validationDriver, handler string, matches func(workflow.ValidationInput) bool) (action string, input workflow.ValidationInput) {
	d.t.Helper()
	await(d, "the expected input of "+handler, func() bool {
		for id, pending := range d.run.ValidationInputs {
			if pending.Handler == handler && matches(pending) {
				action, input = id, pending
				return true
			}
		}
		return false
	})
	return action, input
}

// projectCheckRuns counts how often each approved command ran on a candidate as
// a duty of its wave.
func projectCheckRuns(d *validationDriver) map[string]int {
	d.t.Helper()
	state, runs := driverState(d.t, d), map[string]int{}
	for id := range state.HostActionReceipts {
		intent, issued := state.HostIntent(id)
		if !issued || intent.Adapter == nil || intent.Adapter.Operation != "op.check" {
			continue
		}
		if p := checkParametersOf(d.t, intent); p.SourceActionID == "" && p.QA == nil && !p.AtStart {
			runs[p.Check.Command]++
		}
	}
	return runs
}

var completeTestCommand = commandPlan().Batches[0].Checks[1].Command

func writeSource(t *testing.T, workspace, name, body string) {
	t.Helper()
	if err := os.WriteFile(filepath.Join(workspace, name), []byte(body), 0600); err != nil {
		t.Fatal(err)
	}
}

// casesAndHelperTest is a file with two passing cases and a test that no case covers.
func casesAndHelperTest(helper string) string {
	return "package main\n\nimport \"testing\"\n\nfunc TestNormal(t *testing.T) {}\n\nfunc TestEmpty(t *testing.T) {}\n\nfunc TestHelper(t *testing.T) { " + helper + " }\n"
}

// whiteboxCandidate delivers a command and a whitebox test file whose approved
// cases pass; helper is the body of another test in that file.
func whiteboxCandidate(t *testing.T, helper string, selections ...*workflow.FlowSelection) *validationDriver {
	t.Helper()
	root := t.TempDir()
	d := nativeMasterAt(t, root, snapshotRepoCommits(t, root)[0], nil, selections...)
	plan := commandPlan()
	plan.Batches[0].Checks[0].Command = commandfixture.Shell("printf checked", "[Console]::Write('checked')")
	d.reviewPass(plan)
	d.confirmRoute(routeDecisionForGates([]string{"whitebox"}))
	development, di := awaitInput(d, definition.HandlerDevelopmentBatch)
	writeSource(t, di.Workspace.Path, "app.go", "package main\n\nfunc main() {}\n\nfunc answer() int { return 1 }\n")
	d.business(development, workflow.ValidationResult{Binding: di.Binding, Status: "PASS", Development: batchEvidence(di)})
	design, qi := awaitInput(d, definition.HandlerQADesign)
	issued, _ := driverState(t, d).WorkerInput(design, d.f.definition)
	if !slices.ContainsFunc(issued.ApprovedChecks, func(check developmentplan.DevelopmentCheck) bool { return check.Command == completeTestCommand }) {
		t.Fatal("the whitebox designer does not see the complete checks", issued.ApprovedChecks)
	}
	writeSource(t, qi.Workspace.Path, "app_test.go", casesAndHelperTest(helper))
	manifest := qi.Manifest
	manifest.Cases = []qa.AcceptanceCase{
		{CaseID: "normal", Scenario: "SUCCESS", TestRef: "app_test.go::TestNormal", Files: []string{"app_test.go"}, Oracle: "the test passes"},
		{CaseID: "empty", Scenario: "BOUNDARY", TestRef: "app_test.go::TestEmpty", Files: []string{"app_test.go"}, Oracle: "the test passes"},
	}
	for _, item := range manifest.Cases {
		manifest.Edges = append(manifest.Edges, qa.CoverageEdge{ReviewKind: qa.ReviewWhitebox, SourceID: "REQ-001", PointID: "AC-001", CaseID: item.CaseID})
	}
	submitWhiteboxTests(d, design, qi, manifest)
	reviewer, ri := awaitInput(d, definition.HandlerQAReview)
	approved := approvedReview(manifest)
	d.business(reviewer, workflow.ValidationResult{Binding: ri.Binding, Status: "PASS", Review: &approved})
	return d
}

func submitWhiteboxTests(d *validationDriver, design string, input workflow.ValidationInput, manifest qa.AcceptanceManifest) {
	d.t.Helper()
	var answers []qa.CaseAnswer
	for _, finding := range input.RevisionInstruction.Review().Findings() {
		answers = append(answers, qa.CaseAnswer{Group: finding.Group, ID: finding.ID, Accept: true, Reason: "the test file was wrong"})
	}
	d.business(design, workflow.ValidationResult{Binding: input.Binding, Status: "PASS", Manifest: &manifest, Answers: answers, Development: &workflow.DevelopmentEvidence{Paths: []string{"app_test.go"}, Summary: "wrote the tests of the approved cases"}})
}

// passCases completes the whitebox execution; every approved case passes.
func passCases(d *validationDriver) {
	d.t.Helper()
	reportCases(d, "PASS", "")
}

// reportCases completes the whitebox execution, in which failed names the one
// case that does not meet its expectation.
func reportCases(d *validationDriver, status, failed string) {
	d.t.Helper()
	action, input := awaitInput(d, definition.HandlerQAExecution)
	report := executionFor(input)
	for i := range report.Records {
		if report.Records[i].CaseID == failed {
			report.Records[i].Result = qa.ExecutedFail
		}
	}
	d.business(action, nativeExecutionResult(input, workflow.ValidationResult{Binding: input.Binding, Status: status, Execution: &report}))
}

func passGate(d *validationDriver) {
	d.t.Helper()
	action, input := awaitInput(d, definition.HandlerGate)
	d.business(action, workflow.ValidationResult{Binding: input.Binding, Status: "PASS"})
}

// failedCheckShown reopens the run and returns once the failed complete tests
// are the only finding that awaits a judgment.
func failedCheckShown(d *validationDriver, output string) {
	d.t.Helper()
	d.reopen()
	awaitJudgment(d)
	findings := d.run.Adjudication.Findings
	if len(findings) != 1 || findings[0].Finding.ExecutionFailure == nil || !slices.Equal(findings[0].Finding.ExecutionFailure.Cases, []string{completeTestCommand}) || currentWave(d).Status == "COMPLETE" {
		d.t.Fatal("the failed complete tests are not the one finding", findings)
	}
	if name := d.run.DutyNames[findings[0].Target.Task]; name != "运行检查" {
		d.t.Fatal("the finding does not name its duty", name)
	}
	if run := findings[0].Run; !strings.Contains(run, output) || !strings.Contains(run, "完整输出：") {
		d.t.Fatal("the judge does not see where the complete output is", run)
	}
	record := d.run.Adjudication.Reports[findings[0].Target.ResultAction].Records[findings[0].FailedRecords[0]-1]
	if !strings.Contains(record.Observation, output) || !strings.Contains(record.Observation, "退出码：1") {
		d.t.Fatal("the judge does not see the failed run", record)
	}
}

// caseFaults names the cases that caused a failure themselves: the failed one,
// and the one that brought the test file which broke the complete checks. A
// rejected gate is one whose finding does not hold.
type caseFaults struct {
	execution, completeTests string
	gateRejected             bool
}

// judgeFailures has every failure repaired in the product, except those that a
// case caused itself and a rejected gate finding.
func judgeFailures(d *validationDriver, faults caseFaults) {
	d.t.Helper()
	input := d.run.Adjudication
	var judgments []workflow.FindingJudgment
	for _, finding := range input.Findings {
		failure := finding.Finding.ExecutionFailure
		if failure == nil {
			decision := workflow.FindingNew
			if faults.gateRejected {
				decision = workflow.FindingDismissed
			}
			judgments = append(judgments, gateJudgment(decision, "P1"))
			continue
		}
		judgment := workflow.FindingJudgment{Decision: workflow.FindingNew, RootCause: failure.Cases[0] + " fails", Reason: "核对过完整输出"}
		if finding.Target.Kind == "CHECK" {
			for index, item := range input.CheckCases {
				if item.CaseID == faults.completeTests {
					number := index + 1
					judgment.Decision, judgment.Case = workflow.FindingDismissed, &number
				}
			}
		} else if failure.Cases[0] == faults.execution {
			judgment.Decision = workflow.FindingDismissed
		}
		if judgment.Decision == workflow.FindingDismissed {
			judgment.RootCause, judgment.Reason = "", faultReason
		}
		judgments = append(judgments, judgment)
	}
	candidate, err := answerJudgments(d, judgments...)
	if err != nil {
		d.t.Fatal(err)
	}
	if accepted := d.submit(candidate.Event); accepted.Status != "ACCEPTED" {
		d.t.Fatalf("the judgment was not accepted: %+v", accepted)
	}
	if _, err := d.f.RequestWorkflowChoice(); err != nil {
		d.t.Fatal(err)
	}
	d.drive()
}

const faultReason = "需求没有这样要求，是用例写错了"

// returnedCases waits for the design that a judged failure returned and requires
// it to hold exactly the given cases, with their failed run and the judgment.
func returnedCases(d *validationDriver, failedRun string, cases ...string) (string, workflow.ValidationInput) {
	d.t.Helper()
	action, input := awaitInput(d, definition.HandlerQADesign)
	var returned []string
	for _, finding := range input.RevisionInstruction.Review().Findings() {
		returned = append(returned, finding.ID)
		rounds := input.Exchanges[qa.ReviewPlace(finding.Group, finding.ID)]
		if last := rounds[len(rounds)-1]; !last.Executed || last.Ruling == nil || last.Ruling.Decision != workflow.FindingReturned || last.Ruling.Reason != faultReason {
			d.t.Fatal("the return does not carry its judgment", last)
		}
	}
	if !slices.Equal(returned, cases) || len(d.run.PendingAsks) != 0 {
		d.t.Fatal("not exactly the faulty cases were returned without a question", returned, d.run.PendingAsks)
	}
	context := issuedContext(d, action)
	for _, shown := range []string{"执行时没有通过", failedRun, "完整输出：", faultReason} {
		if !strings.Contains(context, shown) {
			d.t.Fatal("the designer does not see the failure and its judgment", shown, context)
		}
	}
	told := slices.ContainsFunc(d.run.Review.RuledCases, func(ruled workflow.RuledCase) bool {
		return ruled.Ruling.Decision == workflow.FindingReturned && ruled.Ruling.Reason == faultReason
	})
	if !told {
		d.t.Fatal("the user is not told about the judgment", d.run.Review.RuledCases)
	}
	return action, input
}

func checkTarget(d *validationDriver) string {
	d.t.Helper()
	for id, target := range currentWave(d).Targets {
		if target.Kind == "CHECK" {
			return id
		}
	}
	d.t.Fatal("the wave runs no complete checks")
	return ""
}

// checkProblem finds the problem that the failed complete checks showed.
func checkProblem(d *validationDriver) string {
	d.t.Helper()
	for id, problem := range d.run.Validation.Problems {
		for _, finding := range problem.FindingIDs {
			if d.run.Validation.Findings[finding].Target == checkTarget(d) {
				return id
			}
		}
	}
	d.t.Fatal("the complete checks showed no problem")
	return ""
}

// restarts runs a scenario as it is and again with the run reopened before every
// step, which must lead to the same result.
func restarts(t *testing.T, scenario func(t *testing.T, step func(*validationDriver))) {
	t.Helper()
	t.Run("continuous", func(t *testing.T) {
		t.Parallel()
		scenario(t, func(*validationDriver) {})
	})
	t.Run("restarted", func(t *testing.T) {
		t.Parallel()
		scenario(t, func(d *validationDriver) { d.reopen() })
	})
}

// A test that the whitebox designer added breaks the complete tests although
// the cases pass. Only the case that brought it is returned and reviewed again.
func TestWhiteboxFileThatFailsTheCompleteTestsReturnsToItsDesigner(t *testing.T) {
	requireEndToEnd(t)
	t.Parallel()
	restarts(t, func(t *testing.T, step func(*validationDriver)) {
		d := whiteboxCandidate(t, `t.Fatal("unsupported test helper")`)
		passCases(d)
		step(d)
		failedCheckShown(d, "unsupported test helper")
		judgeFailures(d, caseFaults{completeTests: "empty"})
		step(d)
		design, input := returnedCases(d, "unsupported test helper", "empty")
		writeSource(t, input.Workspace.Path, "app_test.go", casesAndHelperTest("t.Log(answer())"))
		submitWhiteboxTests(d, design, input, input.Manifest)
		step(d)
		awaitInput(d, definition.HandlerQAReview)
		judgeCases(d, nil)
		step(d)
		passCases(d)
		awaitWave(d, "COMPLETE")
		if runs := projectCheckRuns(d); runs[completeTestCommand] != 2 || len(d.run.NotGuaranteed) != 0 {
			t.Fatal("the corrected candidate did not run the complete tests once", runs, d.run.NotGuaranteed)
		}
	})
}

// A test file that keeps breaking the complete tests is judged like any case
// that keeps failing: it cannot be passed over, and a deferral is reported.
func TestWhiteboxFileThatKeepsFailingIsJudged(t *testing.T) {
	requireEndToEnd(t)
	t.Parallel()
	d := whiteboxCandidate(t, `t.Fatal("unsupported test helper")`)
	passCases(d)
	failedCheckShown(d, "unsupported test helper")
	judgeFailures(d, caseFaults{completeTests: "empty"})
	design, input := returnedCases(d, "unsupported test helper", "empty")
	writeSource(t, input.Workspace.Path, "app_test.go", casesAndHelperTest(`t.Fatal("another unsupported helper")`))
	submitWhiteboxTests(d, design, input, input.Manifest)
	awaitInput(d, definition.HandlerQAReview)
	judgeCases(d, nil)
	passCases(d)
	failedCheckShown(d, "another unsupported helper")
	judgeFailures(d, caseFaults{completeTests: "empty"})
	requireLimitJudgment(d, "empty")
	mustRuleCases(d, workflow.FindingJudgment{Decision: workflow.FindingDeferred, Reason: "测试框架缺少这个辅助"})
	passCases(d)
	awaitWave(d, "COMPLETE")
	if len(d.run.WaivedProblems) != 1 || !strings.Contains(d.run.WaivedProblems[0].Message, "执行时没有通过") {
		t.Fatal("the delivery does not state what it leaves unverified", d.run.WaivedProblems)
	}
}

// requireLimitJudgment requires one place to await a judgment that cannot pass
// it over, without a question to the user.
func requireLimitJudgment(d *validationDriver, id string) {
	d.t.Helper()
	awaitJudgment(d)
	disputes := d.run.Adjudication.Disputes
	if len(disputes) != 1 || disputes[0].Position.ID != id || len(disputes[0].Exchange) != 2 || len(d.run.PendingAsks) != 0 {
		d.t.Fatal("the place does not await its judgment alone", disputes, d.run.PendingAsks)
	}
	if decisions := disputes[0].Decisions; slices.Contains(decisions, workflow.FindingDismissed) || !slices.Contains(decisions, workflow.FindingDeferred) {
		d.t.Fatal("a failed execution may be passed over", decisions)
	}
}

// One judgment settles the problems of the product and of the cases together.
// The product is repaired first, the case is revised on the repaired content,
// and a single candidate follows.
func TestProductAndCaseProblemsOfOneWaveAreSettledTogether(t *testing.T) {
	requireEndToEnd(t)
	t.Parallel()
	restarts(t, func(t *testing.T, step func(*validationDriver)) {
		d := whiteboxCandidate(t, `if answer() != 2 { t.Fatal("wrong answer") }`)
		reportCases(d, "FAIL", "empty")
		awaitJudgment(d)
		if findings := d.run.Adjudication.Findings; len(findings) != 2 {
			t.Fatal("the failed case and the failed check are not judged together", findings)
		}
		judgeFailures(d, caseFaults{execution: "empty"})
		step(d)
		if len(d.run.Validation.Waves) != 1 || currentWave(d).Repair == nil || len(currentWave(d).Repair.Problems) != 1 {
			t.Fatal("the product problem is not the one to repair", currentWave(d).Repair)
		}
		repair, input := awaitInput(d, definition.HandlerRepair)
		for _, pending := range d.run.ValidationInputs {
			if pending.Handler == definition.HandlerQADesign {
				t.Fatal("the case is revised while the product still changes")
			}
		}
		writeSource(t, input.Workspace.Path, "app.go", "package main\n\nfunc main() {}\n\nfunc answer() int { return 2 }\n")
		d.business(repair, workflow.ValidationResult{Binding: input.Binding, Status: "PASS", Development: &workflow.DevelopmentEvidence{Paths: []string{"app.go"}, Summary: "the answer is correct"}})
		step(d)
		design, input := returnedCases(d, "TestEmpty", "empty")
		if source, err := os.ReadFile(filepath.Join(input.Workspace.Path, "app.go")); err != nil || !strings.Contains(string(source), "return 2") {
			t.Fatal("the case is not revised on the repaired content", string(source), err)
		}
		manifest := input.Manifest
		manifest.Cases = slices.Clone(manifest.Cases)
		manifest.Cases[1].Oracle = "the test of an empty input passes"
		writeSource(t, input.Workspace.Path, "app_test.go", casesAndHelperTest(`if answer() != 2 { t.Fatal("wrong answer") }`)+"\n// empty input\n")
		submitWhiteboxTests(d, design, input, manifest)
		step(d)
		awaitInput(d, definition.HandlerQAReview)
		judgeCases(d, nil)
		step(d)
		await(d, "wave of the final candidate", func() bool { return len(d.run.Validation.Waves) == 2 })
		finishWave(d)
		if runs := projectCheckRuns(d); len(d.run.Validation.Waves) != 2 || runs[completeTestCommand] != 2 || len(d.run.NotGuaranteed) != 0 {
			t.Fatal("both problems did not settle on one new candidate", len(d.run.Validation.Waves), runs, d.run.NotGuaranteed)
		}
	})
}

// finishWave executes the cases the current wave owes. When a repair preceded
// it, the main agent selects them all.
func finishWave(d *validationDriver) {
	d.t.Helper()
	for _, target := range currentWave(d).Targets {
		if target.Mode == qa.ReviewWhitebox && currentWave(d).Scope == qa.ScopeAffected && len(target.RequiredCases) == 0 {
			d.recordExecutionScope(qa.ReviewWhitebox, "normal", "empty")
			break
		}
	}
	passCases(d)
	awaitWave(d, "COMPLETE")
}

// A product problem found by the complete tests goes to repair without a
// question. The repair passes them on the content of the new candidate, which
// does not run them again.
func TestCompleteTestsShowingAProductProblemAreRepaired(t *testing.T) {
	requireEndToEnd(t)
	t.Parallel()
	d := whiteboxCandidate(t, `if answer() != 2 { t.Fatal("wrong answer") }`)
	passCases(d)
	failedCheckShown(d, "wrong answer")
	judgeFailures(d, caseFaults{})
	repair, input := awaitInput(d, definition.HandlerRepair)
	if len(d.run.PendingAsks) != 0 || !strings.Contains(issuedContext(d, repair), "wrong answer") {
		t.Fatal("the product problem was not sent to repair with its evidence", d.run.PendingAsks)
	}
	writeSource(t, input.Workspace.Path, "app.go", "package main\n\nfunc main() {}\n\nfunc answer() int { return 2 }\n")
	d.business(repair, workflow.ValidationResult{Binding: input.Binding, Status: "PASS", Development: &workflow.DevelopmentEvidence{Paths: []string{"app.go"}, Summary: "the answer is correct"}})
	await(d, "wave of the repaired candidate", func() bool { return len(d.run.Validation.Waves) == 2 })
	d.recordExecutionScope(qa.ReviewWhitebox, "normal", "empty")
	passCases(d)
	awaitWave(d, "COMPLETE")
	if runs := projectCheckRuns(d); runs[completeTestCommand] != 1 || len(d.run.NotGuaranteed) != 0 {
		t.Fatal("the repaired candidate ran the complete tests that its repair had passed", runs, d.run.NotGuaranteed)
	}
}

// A failure that nobody repairs is the user's to accept. It stays accepted for
// its candidate and does not return when the user repeats a failed case.
func TestAcceptedCompleteTestFailureStaysAccepted(t *testing.T) {
	requireEndToEnd(t)
	t.Parallel()
	d := whiteboxCandidate(t, `if answer() != 2 { t.Fatal("wrong answer") }`, &workflow.FlowSelection{Disabled: []string{"repair"}})
	reportCases(d, "FAIL", "empty")
	awaitJudgment(d)
	judgeFailures(d, caseFaults{})
	d.chooseValidation(workflow.ValidationRequest{Kind: "VALIDATION_DETAIL_DISPOSITION", Target: currentWave(d).ID, Obligations: []string{checkProblem(d)}, Remedies: []string{"REQUEST_REQUIREMENT_CHANGE", "DISMISS"}}, "DISMISS")
	var cases string
	for id, target := range currentWave(d).Targets {
		if target.Mode == qa.ReviewWhitebox {
			cases = id
		}
	}
	d.submit(workflow.Event{Kind: workflow.KindRequestControl, Request: &workflow.RequestPayload{Control: workflow.ControlValidation, Options: []workflow.AskOption{{ID: "approve", Label: "Repeat selected QA"}}, Validation: &workflow.ValidationRequest{Kind: "QA_RETRY"}}})
	decideValidation(d, d.validationAsk("QA_RETRY"), "approve", cases)
	d.reopen()
	passCases(d)
	awaitWave(d, "COMPLETE")
	if runs := projectCheckRuns(d); runs[completeTestCommand] != 1 || len(d.run.PendingAsks) != 0 {
		t.Fatal("repeating QA ran or asked about the accepted failure again", runs, d.run.PendingAsks)
	}
	if len(d.run.NotGuaranteed) == 0 {
		t.Fatal("the delivery does not state what it leaves unverified")
	}
}

// A final candidate that whitebox tests joined runs each complete check once, on
// every version control system and across a restart at any moment. Without them
// it is the content that the unit already passed the checks on, and they do not
// run again.
func TestFinalCandidateRunsItsCompleteChecks(t *testing.T) {
	requireEndToEnd(t)
	t.Parallel()
	for _, name := range []string{"git without QA and gates", "svn", "p4"} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			var d *validationDriver
			if name == "svn" || name == "p4" {
				d, _ = startNativeProviderDriver(t, name)
				passPreDevelopmentReviews(t, d, commandPlan())
				recordNativeRoute(d, routeDecisionForGates([]string{"blackbox", "whitebox", "quality"}))
				d.drive()
				nativeWhiteboxReady(t, d)
			} else {
				root := t.TempDir()
				d = nativeMasterAt(t, root, snapshotRepoCommits(t, root)[0], nil, &workflow.FlowSelection{Disabled: []string{"qa", "gate"}})
				d.reviewPass(commandPlan())
				d.confirmRoute(routeDecisionForGates(nil))
				development, input := awaitInput(d, definition.HandlerDevelopmentBatch)
				writeSource(t, input.Workspace.Path, "app.go", "package main\n\nfunc main() { println() }\n")
				d.business(development, workflow.ValidationResult{Binding: input.Binding, Status: "PASS", Development: batchEvidence(input)})
			}
			await(d, "completion", func() bool {
				d.reopen()
				return len(d.run.Validation.Waves) == 1 && currentWave(d).Status == "COMPLETE"
			})
			runs, expected := projectCheckRuns(d), 2
			if name == "git without QA and gates" {
				expected = 0
			}
			if len(runs) != expected || runs[completeTestCommand] > 1 || currentWave(d).Targets[checkTarget(d)].Status != "PASS" {
				t.Fatal("the final candidate did not have each complete check pass once", runs)
			}
		})
	}
}

// Slices that pass on their own can fail together. The merged candidate runs
// their checks. No whitebox case brought the failing test, so the failure can
// only be repaired.
func TestMergedSlicesRunTheirCompleteChecksTogether(t *testing.T) {
	requireEndToEnd(t)
	t.Parallel()
	plan := splitCommandPlan("parser", "command", "tooling")
	alone := commandfixture.Shell("if [ -f tooling.go ] && [ ! -f agreed.txt ]; then echo slices disagree; exit 1; fi", "if ((Test-Path tooling.go) -and -not (Test-Path agreed.txt)) { [Console]::Write('slices disagree'); exit 1 }")
	plan.Batches[0].Checks[1].Command = alone
	master, _ := mainlineReady(t, "", false, plan)
	for currentWaveStatus(master) != "ADJUDICATING" {
		master.drive()
		passMainlineTargets(t, master)
	}
	findings := master.run.Adjudication.Findings
	if len(findings) != 1 || !slices.Equal(findings[0].Finding.ExecutionFailure.Cases, []string{alone}) || projectCheckRuns(master)[completeTestCommand] != 1 {
		t.Fatal("the merged candidate did not run the checks of its slices", findings, projectCheckRuns(master))
	}
	judgment := workflow.FindingJudgment{Decision: workflow.FindingDismissed, Reason: "测试写错了"}
	if _, err := answerJudgments(master, judgment); err == nil || !strings.Contains(err.Error(), "没有独立白盒用例") {
		t.Fatal("a failure of the developers' own tests was judged a fault of the cases", err)
	}
	judgeFailures(master, caseFaults{})
	repair, input := awaitInput(master, definition.HandlerRepair)
	if len(master.run.PendingAsks) != 0 {
		t.Fatal("the repair asked the user", master.run.PendingAsks)
	}
	writeSource(t, input.Workspace.Path, "agreed.txt", "the slices agree\n")
	master.business(repair, workflow.ValidationResult{Binding: input.Binding, Status: "PASS", Development: &workflow.DevelopmentEvidence{Paths: []string{"agreed.txt"}, Summary: "the slices agree"}})
	await(master, "the checks of the repaired candidate", func() bool {
		return len(master.run.Validation.Waves) == 2 && currentWave(master).Targets[checkTarget(master)].Status == "PASS"
	})
	if runs := projectCheckRuns(master); runs[alone] != 1 || len(master.run.PendingAsks) != 0 {
		t.Fatal("the repaired candidate ran the checks that its repair had passed", runs, master.run.PendingAsks)
	}
}

func currentWaveStatus(d *validationDriver) string {
	if d.run.Validation == nil || len(d.run.Validation.Waves) == 0 {
		return ""
	}
	return currentWave(d).Status
}
