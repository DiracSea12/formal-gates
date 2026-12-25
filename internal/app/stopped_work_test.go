package app

import (
	"slices"
	"strings"
	"testing"

	"formal-gates/internal/engine/definition"
	"formal-gates/internal/engine/qa"
	"formal-gates/internal/engine/worker"
	"formal-gates/internal/engine/workflow"
	"formal-gates/internal/host"
)

// stoppedWorks lists the stopped work that waits for the main agent.
func stoppedWorks(d *validationDriver) []workflow.WorkDispute {
	if d.run.Adjudication == nil {
		return nil
	}
	return slices.DeleteFunc(slices.Clone(d.run.Adjudication.Work), func(work workflow.WorkDispute) bool { return work.Stopped == nil })
}

// awaitStoppedWork is the only stopped work, which nothing asks the user about.
func awaitStoppedWork(d *validationDriver) workflow.WorkDispute {
	d.t.Helper()
	works := stoppedWorks(d)
	if len(works) != 1 || len(d.run.PendingAsks) != 0 {
		d.t.Fatal("not exactly one stopped work awaits its judgment without a question", works, d.run.PendingAsks)
	}
	return works[0]
}

// sendBackStoppedWork judges that all stopped work goes on.
func sendBackStoppedWork(d *validationDriver) {
	d.t.Helper()
	works := stoppedWorks(d)
	if len(works) == 0 {
		d.t.Fatal("no stopped work awaits its judgment", d.run.Adjudication, d.run.PendingAsks)
	}
	mustRuleCases(d, slices.Repeat([]workflow.FindingJudgment{rule(workflow.FindingNew, "照原要求再做一次")}, len(works))...)
}

// reportObstacle has the current worker of a role report what keeps it from
// going on.
func reportObstacle(d *validationDriver, handler, fact, reason string) (string, workflow.ValidationInput) {
	d.t.Helper()
	action, input := d.action(handler)
	reportQAInvocationInterruption(d.t, d, action, interruptionReport{InterruptionReason: reason, BlockingFact: fact})
	d.reopen()
	d.drive()
	return action, input
}

func requireDispatches(d *validationDriver, task workflow.TaskKey, want int) {
	d.t.Helper()
	dispatched := 0
	for _, binding := range driverState(d.t, d).DispatchBindings {
		if binding.Task == task {
			dispatched++
		}
	}
	if dispatched != want {
		d.t.Fatalf("the work was dispatched %d times, want %d", dispatched, want)
	}
}

const (
	missingDecision = "两个来源对空输入的退出码说法不一。"
	foundAnswer     = "退出码是 2，见需求 AC-001 的来源说明。"
)

// A worker that reports what it lacks is not started again before the main
// agent judged the report. The judgment counts once, however often it is
// submitted, and its reason reaches the next worker of the same task.
func TestReportedObstacleIsJudgedBeforeAnotherDispatch(t *testing.T) {
	t.Parallel()
	for _, fact := range []string{"MISSING_CONFIRMED_DECISION", worker.BlockingMaterialContamination} {
		t.Run(fact, func(t *testing.T) {
			t.Parallel()
			d := newValidationDriver(t, "blackbox", "quality")
			action, input := reportObstacle(d, definition.HandlerQADesign, fact, missingDecision)
			task := input.Binding.Task
			stopped := awaitStoppedWork(d)
			if want := (workflow.StoppedWork{BlockingFact: fact, Reason: missingDecision}); stopped.ActionID != action || stopped.Stopped.BlockingFact != want.BlockingFact || stopped.Stopped.Failures != 0 ||
				!strings.Contains(stopped.Stopped.Reason, want.Reason) || !slices.Equal(stopped.Decisions, []string{workflow.FindingNew, workflow.FindingRequirement}) {
				t.Fatal("the report is not what awaits the judgment", stopped, stopped.Stopped)
			}
			requireDispatches(d, task, 1)

			judgment, err := d.f.PrepareControl(ControlInput{Adjudication: &AdjudicationControl{Findings: []workflow.FindingJudgment{rule(workflow.FindingNew, foundAnswer)}}})
			if err != nil {
				t.Fatal(err)
			}
			for range 2 {
				if _, _, _, err := d.f.submit(judgment.Event, "", false); err != nil {
					t.Fatal(err)
				}
				d.reopen()
				d.drive()
			}
			if rulings := driverState(t, d).WorkRulings; len(rulings) != 1 || rulings[0].Reason != foundAnswer {
				t.Fatal("the judgment was not recorded exactly once", rulings)
			}
			requireDispatches(d, task, 2)
			resumed, again := d.action(definition.HandlerQADesign)
			if again.Binding.Task != task || !strings.Contains(issuedContext(d, resumed), foundAnswer) {
				t.Fatal("the answer did not reach the same task", issuedContext(d, resumed))
			}
			if !toldRuling(d, "", workflow.FindingNew) {
				t.Fatal("the user is not told the judgment")
			}

			reportObstacle(d, definition.HandlerQADesign, fact, "来源说明没有写空输入。")
			if second := awaitStoppedWork(d); second.Stopped.ID == stopped.Stopped.ID {
				t.Fatal("the next report awaits no judgment of its own", second)
			}
			mustRuleCases(d, rule(workflow.FindingNew, "空输入按错误输入处理，见 AC-001。"))
			d.reviewReady()
			if d.run.Adjudication != nil || d.run.Validation.Sets[qa.ReviewBlackbox].Status != "FROZEN" {
				t.Fatal("the work sent back did not finish", d.run.Adjudication)
			}
		})
	}
}

// A decision that is missing goes into the requirement, where every role reads it.
func TestDecisionAddedForStoppedWorkReachesEveryRole(t *testing.T) {
	t.Parallel()
	d := newValidationDriver(t, "blackbox", "quality")
	reportObstacle(d, definition.HandlerQADesign, "MISSING_CONFIRMED_DECISION", missingDecision)
	awaitStoppedWork(d)
	mustRuleCases(d, rule(workflow.FindingRequirement, "需求没有写错误输入的退出码"))
	if d.run.PendingRequirementAsk == nil {
		t.Fatal("the judgment did not open the requirement for its revision", d.run.PendingAsks)
	}
	plan := driverState(t, d).ReadinessProposal()
	writeDocument(t, d, changedDocument())
	revision, err := d.f.PrepareControl(revisionInput(workflow.RequirementClassificationChanged))
	if err != nil {
		t.Fatal(err)
	}
	if _, d.run, err = d.f.SubmitUserControl(host.Call{}, revision, func(any) error { return nil }); err != nil {
		t.Fatal(err)
	}
	d.completeWorkerTerminations()
	refreshValidationPlan(d, plan)
	d.reopen()
	d.drive()
	const added = "退出码非零"
	read := map[string]bool{}
	reads := func(handler string) (string, workflow.ValidationInput) {
		t.Helper()
		action, input := d.action(handler)
		read[handler] = strings.Contains(issuedContext(d, action), added)
		return action, input
	}
	developer, development := reads(definition.HandlerDevelopmentBatch)
	design, designing := reads(definition.HandlerQADesign)
	manifest := simpleManifest(designing)
	d.business(design, workflow.ValidationResult{Binding: designing.Binding, Status: "PASS", Manifest: &manifest})
	d.drive()
	reviewer, reviewing := reads(definition.HandlerQAReview)
	approved := approvedReview(reviewing.Manifest)
	d.business(reviewer, workflow.ValidationResult{Binding: reviewing.Binding, Status: "PASS", Review: &approved})
	d.business(developer, workflow.ValidationResult{Binding: development.Binding, Status: "PASS", Development: &workflow.DevelopmentEvidence{Completion: commandCompletion(), Paths: []string{"app.go"}, Summary: "implemented input checks"}})
	d.drive()
	d.materialize()
	d.materialize()
	reads(definition.HandlerQAExecution)
	for handler, added := range read {
		if !added {
			t.Error("the role did not read the added decision", handler)
		}
	}
	if len(stoppedWorks(d)) != 0 {
		t.Fatal("the superseded report still awaits a judgment", d.run.Adjudication)
	}
}

func TestKeptRequirementHasTheStoppedWorkJudgedAgain(t *testing.T) {
	t.Parallel()
	d := newValidationDriver(t, "blackbox", "quality")
	_, input := reportObstacle(d, definition.HandlerQADesign, "MISSING_CONFIRMED_DECISION", missingDecision)
	stopped := awaitStoppedWork(d)
	mustRuleCases(d, rule(workflow.FindingRequirement, "需求没有写空输入的退出码"))
	ask := d.run.PendingRequirementAsk
	if ask == nil || len(stoppedWorks(d)) != 0 {
		t.Fatal("the judgment did not open the requirement for its revision", d.run.PendingAsks, d.run.Adjudication)
	}
	d.submit(workflow.Event{Kind: workflow.KindDecide, Decide: &workflow.DecidePayload{Request: workflow.RequestID(ask.RequestID), Choice: "abort", Token: ask.Token}})
	d.reopen()
	d.drive()
	if again := awaitStoppedWork(d); again.Stopped.ID != stopped.Stopped.ID || !slices.Equal(again.Decisions, []string{workflow.FindingNew}) {
		t.Fatal("the work is not judged again without that choice", again)
	}
	requireDispatches(d, input.Binding.Task, 1)
	sendBackStoppedWork(d)
	requireDispatches(d, input.Binding.Task, 2)
}

// Work that stopped at the same time is judged at once, whether its worker
// reported an obstacle or its attempts are spent.
func TestParallelStopsAreJudgedTogether(t *testing.T) {
	t.Parallel()
	d := newValidationDriver(t, "blackbox", "quality")
	_, design := d.action(definition.HandlerQADesign)
	manifest := simpleManifest(design)
	manifest.Cases[0].Operations = nil
	d.reviewReadyWithManifest(manifest)
	compareQACase(t, d, "invalid", 2, "rejected invalid input")
	execution, executing := reportObstacle(d, definition.HandlerQAExecution, "TOOL_UNAVAILABLE", "本机没有转换器。")
	var gate string
	var gateInput workflow.ValidationInput
	for range attemptLimit {
		gate, gateInput = d.gateAction("quality")
		d.business(gate, workflow.ValidationResult{Binding: gateInput.Binding, Status: "INVALID"})
		d.drive()
	}
	works := stoppedWorks(d)
	if len(works) != 2 || len(d.run.PendingAsks) != 0 {
		t.Fatal("the stopped work does not await one judgment", works, d.run.PendingAsks)
	}
	judgments := make([]workflow.FindingJudgment, 2)
	for i, work := range works {
		switch work.ActionID {
		case execution:
			judgments[i] = rule(workflow.FindingNew, "转换器已装好")
		case gate:
			if work.Stopped.Failures != attemptLimit || work.Stopped.BlockingFact != "" {
				t.Fatal("the spent attempts are not what stopped the gate", work.Stopped)
			}
			judgments[i] = rule(workflow.FindingNew, "按格式要求重新提交")
		}
	}
	if err := ruleCases(d, judgments[0]); err == nil || len(driverState(t, d).WorkRulings) != 0 {
		t.Fatal("a judgment that leaves out stopped work was accepted")
	}
	mustRuleCases(d, judgments...)
	if len(stoppedWorks(d)) != 0 || len(driverState(t, d).WorkRulings) != 2 {
		t.Fatal("one judgment did not settle all stopped work", d.run.Adjudication)
	}
	resumed, _ := d.action(definition.HandlerQAExecution)
	regated, _ := d.gateAction("quality")
	if first, second := issuedContext(d, resumed), issuedContext(d, regated); !strings.Contains(first, "转换器已装好") || strings.Contains(first, "按格式要求重新提交") || !strings.Contains(second, "按格式要求重新提交") {
		t.Fatal("a worker read the judgment of other work", first, second)
	}
	requireDispatches(d, executing.Binding.Task, 2)
	requireDispatches(d, gateInput.Binding.Task, attemptLimit+1)
}

// A call the executor cannot write goes back to the designer of its case or
// shared step.
func TestCallsThatCannotBeWrittenReturnToTheCaseDesigner(t *testing.T) {
	t.Parallel()
	for _, test := range []struct {
		name   string
		design func(*qa.AcceptanceManifest)
		want   []string
	}{
		{"own steps", func(manifest *qa.AcceptanceManifest) {
			for i := range manifest.Cases {
				manifest.Cases[i].Operations = nil
			}
		}, []string{"normal", "invalid"}},
		{"shared step", func(manifest *qa.AcceptanceManifest) {
			manifest.SharedSteps = []qa.SharedStep{{ID: "setup", Procedure: "Prepare the two inputs."}}
			for i := range manifest.Cases {
				manifest.Cases[i].SharedSteps = []string{"setup"}
			}
		}, []string{"setup"}},
	} {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()
			d := newValidationDriver(t, "blackbox")
			_, design := d.action(definition.HandlerQADesign)
			manifest := simpleManifest(design)
			test.design(&manifest)
			d.reviewReadyWithManifest(manifest)
			const reason, refuted = "公开入口不接受这里要的参数。", "用例写的参数在公开文档里不存在"
			reportObstacle(d, definition.HandlerQAExecution, "TOOL_UNAVAILABLE", reason)
			if stopped := awaitStoppedWork(d); !slices.Contains(stopped.Decisions, workflow.FindingReturned) {
				t.Fatal("the open calls cannot be returned", stopped)
			}
			mustRuleCases(d, rule(workflow.FindingReturned, refuted))
			d.completeWorkerTerminations()
			d.drive()
			_, revising := d.action(definition.HandlerQADesign)
			var returned []string
			for _, finding := range revising.RevisionInstruction.Review().Findings() {
				if returned = append(returned, finding.ID); !strings.Contains(finding.Reason, reason) || !strings.Contains(finding.Reason, refuted) {
					t.Error("the designer does not read why the case came back", finding)
				}
			}
			if !slices.Equal(returned, test.want) {
				t.Fatal("not the places with open calls went back", returned)
			}
			if len(d.run.PendingAsks) != 0 || len(stoppedWorks(d)) != 0 {
				t.Fatal("the returned cases still await a decision", d.run.PendingAsks, d.run.Adjudication)
			}
		})
	}
}

func TestStoppedWorkCanRestartFromItsNode(t *testing.T) {
	t.Parallel()
	d := newValidationDriver(t, "blackbox", "quality")
	action, _ := reportObstacle(d, definition.HandlerQADesign, "MISSING_CONFIRMED_DECISION", missingDecision)
	awaitStoppedWork(d)
	continueBusinessNode(d, "qa-design:BLACKBOX")
	d.completeWorkerTerminations()
	d.drive()
	if restarted, _ := d.action(definition.HandlerQADesign); restarted == action || len(stoppedWorks(d)) != 0 {
		t.Fatal("the restarted work still awaits a judgment", restarted, d.run.Adjudication)
	}
}
