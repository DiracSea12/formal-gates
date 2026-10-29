package facade

import (
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"formal-gates/internal/engine/coverage"
	"formal-gates/internal/engine/protocol"
	"formal-gates/internal/engine/runtime"
)

func TestRequirementConversationUsesCompletedBusinessFacts(t *testing.T) {
	task := runtime.TaskKey{Node: "development", Step: "batch"}
	choice := protocol.RequirementWorkDecision{Disposition: protocol.RequirementWorkRedo, Work: protocol.RequirementWork{Task: task, ActionID: "worker", ResultDigest: "quarantined-result"}}
	change := protocol.RequirementDecisionPackage{Source: protocol.RequirementSourceUserInitiated, WorkDecisions: []protocol.RequirementWorkDecision{choice}}
	state := &protocol.State{Results: map[string]protocol.WorkerResult{}}
	state.Tasks = map[runtime.TaskKey]runtime.TaskStatus{task: runtime.TaskRunning}
	f := &Facade{}
	check := func(want bool) {
		t.Helper()
		got, err := f.requirementNeedsUserWindow(state, &change)
		if err != nil || got != want {
			t.Fatalf("completed impact = %t, want %t: %v", got, want, err)
		}
	}
	check(false)
	// Terminal transport without an accepted result can still await its result.
	state.Tasks[task] = runtime.TaskTerminal
	check(false)
	state.Results["worker"] = protocol.WorkerResult{Outcome: protocol.OutcomePass, Validation: &protocol.ValidationResult{Status: "CONTINUE"}}
	check(false)
	state.Results["worker"] = protocol.WorkerResult{Outcome: protocol.OutcomePass, Validation: &protocol.ValidationResult{Status: "PASS", Checkpoint: true}}
	check(false)
	state.Results["worker"] = protocol.WorkerResult{Outcome: protocol.OutcomePass, Validation: &protocol.ValidationResult{Status: "PASS"}}
	check(true)
	change.WorkDecisions[0].Disposition = protocol.RequirementWorkCarry
	check(false)
	change.RedoProductReview = true
	check(false)
	state.ReviewSeries.ProductReview.FirstPass = true
	check(true)
	change.RedoProductReview = false
	change.RedoRoute = true
	check(false)
	state.RouteConfirmed = true
	check(true)
	change.RedoRoute = false
	change.Source, change.FindingDigest = protocol.RequirementSourceReviewFindingP2, "unresolved"
	check(true)
}

func TestRequirementConversationUsesCompletedDevelopmentChecks(t *testing.T) {
	requireEndToEnd(t)
	build := protocol.DevelopmentCheck{ID: "source-build", Purpose: protocol.CheckFullBuild, Command: nativeFixtureCommand("printf build", "[Console]::Write('build')")}
	f, state, base := developmentCheckFixture(t, build)
	var work protocol.RequirementWork
	for _, candidate := range state.RequirementWork(f.definition) {
		if result, ok := state.Results[candidate.ActionID]; ok && result.Validation != nil && result.Validation.Development != nil {
			work = candidate
			break
		}
	}
	if work.ActionID == "" {
		t.Fatal("the original accepted development work was not retained")
	}
	change := protocol.RequirementDecisionPackage{Source: protocol.RequirementSourceUserInitiated, WorkDecisions: []protocol.RequirementWorkDecision{{Work: work, Disposition: protocol.RequirementWorkRedo}}}
	if required, err := f.requirementNeedsUserWindow(state, &change); err != nil || required {
		t.Fatal("unfinished development checks were treated as a completed node", err)
	}
	intent := developmentCheckIntent(t, f, state, base, build.ID, build.Command)
	if evidence := observeDevelopmentCheck(t, f, state, intent, true); evidence.ExitCode != 0 {
		t.Fatal(evidence)
	}
	if _, err := f.Drive(); err != nil {
		t.Fatal(err)
	}
	current, err := f.engine.Load()
	if err != nil {
		t.Fatal(err)
	}
	if required, err := f.requirementNeedsUserWindow(current.State, &change); err != nil || !required {
		t.Fatal("completed development was reopened without a user window", err)
	}
}

func TestRequirementConversationProtectsFrozenChildCandidate(t *testing.T) {
	requireEndToEnd(t)
	master, child := controlChildren(t)
	child.confirmSliceRoute(protocol.RouteDecision{Gates: []string{"quality"}, Selected: []string{"quality"}}, sliceLanePlan())
	child.drive()
	id, input := planBatchAction(child, "command")
	if err := os.WriteFile(filepath.Join(input.Workspace.Path, "app_test.go"), []byte("package main\n"), 0600); err != nil {
		t.Fatal(err)
	}
	evidence := batchEvidence(input)
	evidence.Paths = append(evidence.Paths, "app_test.go")
	child.business(id, protocol.ValidationResult{Binding: input.Binding, Status: "PASS", Development: evidence})
	child.drive()
	actual := driverState(t, child)
	if actual.Validation == nil || actual.Validation.Candidate == nil {
		t.Fatal("the real child did not freeze its candidate")
	}
	for _, wave := range actual.Validation.Waves {
		if wave.Status == "COMPLETE" {
			t.Fatal("the validation wave completed before the candidate boundary")
		}
	}
	choices := requirementChildChoices(t, master)
	for i := range choices {
		if choices[i].ChildRunID == child.f.runID {
			choices[i].CandidateDisposition = protocol.RequirementWorkRedo
		}
	}
	state, err := master.f.engine.Load()
	if err != nil {
		t.Fatal(err)
	}
	change := protocol.RequirementDecisionPackage{Source: protocol.RequirementSourceUserInitiated, Children: choices}
	if required, err := master.f.requirementNeedsUserWindow(state.State, &change); err != nil || !required {
		t.Fatal("frozen child candidate was reopened without a user window", err)
	}
}

func TestConversationAbortKeepsTheOriginalDecision(t *testing.T) {
	d := startValidationDriver(t, nil)
	request, err := d.f.PrepareControl(ControlInput{Request: protocol.ControlAbort})
	if err != nil {
		t.Fatal(err)
	}
	_, pending, err := d.f.SubmitConversationControl(request)
	if err != nil {
		t.Fatal(err)
	}
	decision, err := d.f.PrepareControl(ControlInput{Ask: askPosition(t, pending, protocol.ControlAbort), Choice: "abort", Reason: "The user cancelled this run in chat."})
	if err != nil {
		t.Fatal(err)
	}
	accepted, run, err := d.f.SubmitConversationControl(decision)
	if err != nil || accepted.Confirmation != "conversation" {
		t.Fatal("chat cancellation was not accepted", accepted, err)
	}
	state, err := d.f.engine.Load()
	if err != nil {
		t.Fatal(err)
	}
	decisionFact, aborted := state.State.AbortDecision()
	if !aborted || decisionFact.EventID != string(decision.Event.ID) || run.RunID != d.run.RunID {
		t.Fatal("original cancellation did not become the run's terminal authority", decisionFact)
	}
	before, _ := d.f.engine.Load()
	reopened, err := Open(d.f.root, run.RunID)
	if err != nil {
		t.Fatal(err)
	}
	replay, _, err := reopened.SubmitConversationControl(decision)
	after, _ := reopened.engine.Load()
	if err != nil || !reflect.DeepEqual(accepted, replay) || !reflect.DeepEqual(before, after) {
		t.Fatal("cancellation replay changed the accepted decision", err)
	}
}

func TestConversationThawRequiresWindowAfterDesignCompletes(t *testing.T) {
	d := newValidationDriver(t, "blackbox", "quality")
	id, input := qaModeAction(d, "engine.qa.design.v6", coverage.ReviewBlackbox)
	manifest := simpleManifest(input)
	d.business(id, protocol.ValidationResult{Binding: input.Binding, Status: "PASS", Manifest: &manifest})
	current, err := d.f.Show()
	if err != nil || current.Validation.Sets[coverage.ReviewBlackbox].Status != "REVIEW" {
		t.Fatal("completed design did not reach its review", err)
	}
	request, err := d.f.PrepareControl(ControlInput{Request: protocol.ControlValidation, Validation: &ValidationControlInput{Kind: "THAW", Mode: coverage.ReviewBlackbox, Category: "CASE_EXECUTABILITY", Cases: []int{1}}})
	if err != nil {
		t.Fatal(err)
	}
	_, pending, err := d.f.SubmitConversationControl(request)
	if err != nil {
		t.Fatal("the thaw request itself should not reopen the design", err)
	}
	decision, err := d.f.PrepareControl(ControlInput{Ask: askPosition(t, pending, protocol.ControlValidation), Choice: "approve", Reason: "Reopen the accepted design."})
	if err != nil {
		t.Fatal(err)
	}
	before, _ := d.f.engine.Load()
	if _, _, err := d.f.SubmitConversationControl(decision); err == nil || !strings.Contains(err.Error(), "确认窗口") {
		t.Fatal("completed design reopened without its original user window", err)
	}
	after, _ := d.f.engine.Load()
	if !reflect.DeepEqual(before, after) {
		t.Fatal("refused thaw changed the accepted design")
	}
}

// Waiving QA or quality-gate obligations is a user decision made in the
// conversation; ordinary host permission still cannot make it.
func TestConversationWaiverIsAcceptedAsUserDecision(t *testing.T) {
	d := newValidationDriver(t, "blackbox", "quality")
	dev, di := d.action("engine.development.batch.v6")
	failCaseReviews(d, 3)
	d.business(dev, protocol.ValidationResult{Binding: di.Binding, Status: "PASS", Development: &protocol.DevelopmentEvidence{Completion: commandCompletion(), Paths: []string{"app.go"}, Summary: "implemented command"}})
	d.materialize()
	current, err := d.f.Show()
	if err != nil {
		t.Fatal(err)
	}
	decision, err := d.f.PrepareControl(ControlInput{Ask: askPosition(t, current, protocol.ControlValidation), Choice: "waive", Reason: "The user waives this case-set in chat."})
	if err != nil {
		t.Fatal(err)
	}
	before, _ := d.f.engine.Load()
	if _, _, err := d.f.SubmitControl(decision, func(any) error { return nil }); err == nil {
		t.Fatal("host permission waived QA obligations")
	}
	if after, _ := d.f.engine.Load(); !reflect.DeepEqual(before, after) {
		t.Fatal("refused host waiver changed the run")
	}
	accepted, _, err := d.f.SubmitConversationControl(decision)
	if err != nil || accepted.Status != "ACCEPTED" || accepted.Confirmation != "conversation" {
		t.Fatal("the user's conversation waiver was not accepted", accepted, err)
	}
}

func TestConversationFullTestAuthorizationBindsTheActualInvocation(t *testing.T) {
	requireEndToEnd(t)
	build := protocol.DevelopmentCheck{ID: "source-build", Purpose: protocol.CheckFullBuild, Command: nativeFixtureCommand("printf build", "[Console]::Write('build')")}
	suite := protocol.DevelopmentCheck{ID: "suite", Purpose: protocol.CheckFullTests, Command: nativeFixtureCommand("printf never-run >> suite-executions", "[IO.File]::WriteAllText('suite-executions','never-run')")}
	f, state, base := developmentCheckFixture(t, build, suite)
	first := developmentCheckIntent(t, f, state, base, build.ID, build.Command)
	if result := observeDevelopmentCheck(t, f, state, first, true); result.ExitCode != 0 {
		t.Fatal(result)
	}
	waiting, err := f.Drive()
	if err != nil || len(waiting.FullTestApprovalRequired) != 1 {
		t.Fatal("the fake suite did not reach the original authorization boundary", err)
	}
	checks := FullTestChecks(waiting)
	request, err := f.PrepareControl(ControlInput{Request: protocol.ControlValidation, Validation: &ValidationControlInput{Kind: protocol.CheckFullTests, Target: 1}})
	if err != nil || request.FullTestInvocation == nil || request.FullTestInvocation.Command != suite.Command {
		t.Fatal("exact invocation was unavailable", err)
	}
	changed := request
	altered := *request.FullTestInvocation
	altered.Command = "another command"
	changed.FullTestInvocation = &altered
	before, _ := f.engine.Load()
	if _, _, err := f.SubmitConversationControl(changed); err == nil {
		t.Fatal("a different invocation was authorized")
	}
	after, _ := f.engine.Load()
	if !reflect.DeepEqual(before, after) {
		t.Fatal("rejected invocation changed the run")
	}
	_, run, err := f.SubmitConversationControl(request)
	if err != nil {
		t.Fatal(err)
	}
	approve, err := f.PrepareControl(ControlInput{Ask: askPosition(t, run, protocol.ControlValidation), Choice: "approve", Reason: "The user separately approved this exact invocation."})
	if err != nil || !reflect.DeepEqual(approve.FullTestInvocation, request.FullTestInvocation) {
		t.Fatal("the approval changed the exact invocation", err)
	}
	other, err := f.PrepareControl(ControlInput{Request: protocol.ControlAbort})
	if err != nil {
		t.Fatal(err)
	}
	_, advanced, err := f.SubmitConversationControl(other)
	if err != nil {
		t.Fatal(err)
	}
	before, _ = f.engine.Load()
	if _, _, err := f.SubmitConversationControl(approve); err == nil {
		t.Fatal("a stale full-test approval was accepted")
	}
	after, _ = f.engine.Load()
	if !reflect.DeepEqual(before, after) || after.State.FullTestsApproved(checks[0], f.definition) {
		t.Fatal("stale approval changed the run or authorized the invocation")
	}
	approve, err = f.PrepareControl(ControlInput{Ask: askPosition(t, advanced, protocol.ControlValidation), Choice: "approve", Reason: "The user separately approved this exact invocation."})
	if err != nil || !reflect.DeepEqual(approve.FullTestInvocation, request.FullTestInvocation) {
		t.Fatal("current approval lost the exact invocation", err)
	}
	accepted, _, err := f.SubmitConversationControl(approve)
	if err != nil || accepted.Confirmation != "conversation" {
		t.Fatal("conversation approval did not reach the original decision", accepted, err)
	}
	current, err := f.engine.Load()
	if err != nil || !current.State.FullTestsApproved(checks[0], f.definition) {
		t.Fatal("the exact invocation did not receive its own authorization", err)
	}
	directory := filepath.Join(f.stateDir, "checks", strings.ReplaceAll(checks[0].ActionID, ":", "-"))
	for _, name := range []string{"owner", "process.json", "exit.json"} {
		if _, err := os.Stat(filepath.Join(directory, name)); !os.IsNotExist(err) {
			t.Fatal("authorization itself executed the suite", name, err)
		}
	}
	before, _ = f.engine.Load()
	replay, _, err := f.SubmitConversationControl(approve)
	after, _ = f.engine.Load()
	if err != nil || !reflect.DeepEqual(accepted, replay) || !reflect.DeepEqual(before, after) {
		t.Fatal("full-test approval replay changed the run", err)
	}
}
