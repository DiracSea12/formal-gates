package app

import (
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"formal-gates/internal/engine/definition"
	developmentplan "formal-gates/internal/engine/plan"
	commandfixture "formal-gates/internal/engine/testkit/command"
	"formal-gates/internal/engine/worker"
	"formal-gates/internal/engine/workflow"
)

// The project's tests need what its first check installs into the copy, and one
// of them failed before the run. The word "broken" in app.go adds a failure, and
// "fixed" removes all of them.
var (
	installCommand = commandfixture.Shell("echo ready > installed", "Set-Content installed ready")
	suiteCommand   = commandfixture.Shell(
		"[ -f installed ] || { echo no dependencies; exit 3; }; grep -q fixed app.go && exit 0; echo old failure; grep -q broken app.go && echo new failure; exit 1",
		"if (-not (Test-Path installed)) { [Console]::WriteLine('no dependencies'); exit 3 }; $source = Get-Content -Raw app.go; if ($source.Contains('fixed')) { exit 0 }; [Console]::WriteLine('old failure'); if ($source.Contains('broken')) { [Console]::WriteLine('new failure') }; exit 1")
	regressionCommand = commandfixture.Shell(
		"if grep -q broken app.go; then echo new failure; exit 1; fi",
		"if ((Get-Content -Raw app.go).Contains('broken')) { [Console]::WriteLine('new failure'); exit 1 }")
)

// needsService is a test command that passes once the file at path exists.
func needsService(path string) string {
	return commandfixture.Shell("[ -f installed ] || exit 3; [ -f '"+path+"' ] && exit 0; echo service down; exit 1",
		"if (-not (Test-Path installed)) { exit 3 }; if (Test-Path '"+path+"') { exit 0 }; [Console]::WriteLine('service down'); exit 1")
}

// planWithChecks is the command plan with an installing build and the given
// complete tests.
func planWithChecks(tests string) *developmentplan.GranularityReview {
	plan := commandPlan()
	plan.Batches[0].Checks[0].Command, plan.Batches[0].Checks[1].Command = installCommand, tests
	return plan
}

func startDevelopmentOnly(t *testing.T, plan *developmentplan.GranularityReview) *validationDriver {
	t.Helper()
	root := t.TempDir()
	d := nativeMasterAt(t, root, snapshotRepoCommits(t, root)[0], nil, &workflow.FlowSelection{Disabled: []string{"qa", "gate"}})
	d.reviewPass(plan)
	d.confirmRoute(routeDecisionForGates(nil))
	return d
}

// handBack submits a result that continues the one its developer returned before.
func handBack(d *validationDriver, action string, result workflow.ValidationResult) {
	d.t.Helper()
	event := d.businessEvent(action, result)
	event.Result.SourceResult = driverState(d.t, d).Results[action].Digest
	d.submit(event)
}

// deliverUnit hands back the current unit as complete with this app.go comment.
func deliverUnit(d *validationDriver, comment string) string {
	d.t.Helper()
	action, input := awaitInput(d, definition.HandlerDevelopmentBatch)
	writeSource(d.t, input.Workspace.Path, "app.go", "package main\n\nfunc main() {}\n\n// "+comment+"\n")
	handBack(d, action, workflow.ValidationResult{Binding: input.Binding, Status: "PASS", Development: batchEvidence(input)})
	return action
}

func awaitDevelopmentJudgment(d *validationDriver) workflow.WorkDispute {
	d.t.Helper()
	await(d, "a judgment of the unfinished work", func() bool {
		return d.run.Adjudication != nil && len(d.run.Adjudication.Work) != 0
	})
	disputes := d.run.Adjudication.Work
	if len(disputes) != 1 || len(d.run.PendingAsks) != 0 {
		d.t.Fatal("not exactly one unit awaits its judgment without a question", disputes, d.run.PendingAsks)
	}
	return disputes[0]
}

func rule(decision, reason string) workflow.FindingJudgment {
	return workflow.FindingJudgment{Decision: decision, Reason: reason}
}

func developerExecutions(d *validationDriver, action string) int {
	d.t.Helper()
	attempt, _ := driverState(d.t, d).AttemptForAction(action)
	return len(attempt.Executions)
}

// startCheckRuns counts how often each command ran on the content the run
// started from.
func startCheckRuns(d *validationDriver) map[string]int {
	d.t.Helper()
	state, runs := driverState(d.t, d), map[string]int{}
	for id := range state.HostActionReceipts {
		intent, issued := state.HostIntent(id)
		if !issued || intent.Adapter == nil || intent.Adapter.Operation != "op.check" {
			continue
		}
		if p := checkParametersOf(d.t, intent); p.AtStart {
			runs[p.Check.Command]++
		}
	}
	return runs
}

// deferFinalChecks judges the failed complete checks of the final candidate as
// there before the delivery.
func deferFinalChecks(d *validationDriver, reason string) {
	d.t.Helper()
	await(d, "a judgment of the final candidate", func() bool { return d.run.Adjudication != nil && len(d.run.Adjudication.Findings) != 0 })
	judgment := workflow.FindingJudgment{Decision: workflow.FindingDeferred, RootCause: "the old test", Reason: reason}
	mustRuleCases(d, slices.Repeat([]workflow.FindingJudgment{judgment}, len(d.run.Adjudication.Findings))...)
}

// printed is the output that the text of a run shows, without its command.
func printed(run string) string {
	_, output, _ := strings.Cut(run, "stdout：")
	return output
}

func toldRuling(d *validationDriver, name, decision string) bool {
	return slices.ContainsFunc(driverState(d.t, d).RuledCases(), func(ruled workflow.RuledCase) bool {
		return ruled.Work && strings.Contains(ruled.Name, name) && ruled.Ruling.Decision == decision
	})
}

// A developer who keeps reporting work left gets it back once. After that the
// main agent decides each time, and its reason reaches the developer.
func TestWorkLeftTwiceIsJudged(t *testing.T) {
	requireEndToEnd(t)
	t.Parallel()
	d := startDevelopmentOnly(t, planWithChecks(suiteCommand))
	action, _ := awaitInput(d, definition.HandlerDevelopmentBatch)
	leave := func(remaining string) {
		t.Helper()
		awaitInput(d, definition.HandlerDevelopmentBatch)
		submitDevelopmentSemanticFixture(t, d, d.run.WorkerMaterials[action], worker.DevelopmentContinuation{Summary: "the command is written", RemainingWork: remaining})
	}
	leave("the owner decides about the old failure")
	leave("the owner still decides about the old failure")
	for round := 2; round < 4; round++ {
		dispute := awaitDevelopmentJudgment(d)
		if dispute.Returns != round || dispute.Check != "" || !strings.Contains(dispute.RemainingWork, "the owner still decides") || !slices.Equal(dispute.Decisions, []string{workflow.FindingNew, workflow.FindingRequirement}) {
			t.Fatal("the judgment does not show the work left", dispute)
		}
		d.reopen()
		d.drive()
		if _, issued := d.run.WorkerMaterials[action]; issued || developerExecutions(d, action) != round {
			t.Fatal("the work went back to its developer without a judgment", developerExecutions(d, action))
		}
		mustRuleCases(d, rule(workflow.FindingNew, "照常提交完成"))
		awaitInput(d, definition.HandlerDevelopmentBatch)
		if context := issuedContext(d, action); !strings.Contains(context, "照常提交完成") {
			t.Fatal("the developer does not see why the work came back", context)
		}
		leave("the owner still decides about the old failure")
	}
}

// A check that keeps failing is judged with what the same commands returned
// before the delivery. A restart changes neither the judgment nor its evidence.
func TestFailedCheckIsJudgedAgainstTheStartOfTheRun(t *testing.T) {
	requireEndToEnd(t)
	t.Parallel()
	for _, sample := range []struct {
		name, tests string
		passed      bool
		decisions   []string
	}{
		{"failed before", suiteCommand, false, []string{workflow.FindingNew, workflow.FindingDeferred, workflow.FindingRequirement}},
		{"passed before", regressionCommand, true, []string{workflow.FindingNew, workflow.FindingRequirement}},
	} {
		t.Run(sample.name, func(t *testing.T) {
			t.Parallel()
			d := startDevelopmentOnly(t, planWithChecks(sample.tests))
			action := deliverUnit(d, "broken")
			if len(startCheckRuns(d)) != 0 {
				t.Fatal("the first failure already ran the start of the run")
			}
			deliverUnit(d, "broken again")
			dispute := awaitDevelopmentJudgment(d)
			if dispute.Returns != 2 || dispute.Check != sample.tests || !strings.Contains(printed(dispute.Failure), "new failure") || dispute.AtStart.Passed != sample.passed || !slices.Equal(dispute.Decisions, sample.decisions) {
				t.Fatal("the judgment does not compare the failure with the start of the run", dispute, dispute.AtStart)
			}
			if !sample.passed && (!strings.Contains(printed(dispute.AtStart.Run), "old failure") || strings.Contains(printed(dispute.AtStart.Run), "new failure")) {
				t.Fatal("the start of the run did not run its own content after the first check", dispute.AtStart.Run)
			}
			digest := d.run.Adjudication.Digest
			d.reopen()
			awaitDevelopmentJudgment(d)
			if runs := startCheckRuns(d); d.run.Adjudication.Digest != digest || runs[installCommand] != 1 || runs[sample.tests] != 1 || developerExecutions(d, action) != 2 {
				t.Fatal("the restart changed the judgment or its evidence", runs)
			}
		})
	}
}

// Asking to change the requirement opens its revision. When the user keeps the
// requirement, the unit is judged again without that choice and can go on.
func TestKeptRequirementHasTheUnitJudgedAgain(t *testing.T) {
	requireEndToEnd(t)
	t.Parallel()
	d := startDevelopmentOnly(t, planWithChecks(suiteCommand))
	action := deliverUnit(d, "done")
	deliverUnit(d, "done again")
	awaitDevelopmentJudgment(d)
	mustRuleCases(d, rule(workflow.FindingRequirement, "完成条件要求旧失败也通过"))
	ask := d.run.PendingRequirementAsk
	if ask == nil || !toldRuling(d, suiteCommand, workflow.FindingRequirement) {
		t.Fatal("the user is not asked to change the requirement", d.run.PendingAsks)
	}
	d.submit(workflow.Event{Kind: workflow.KindDecide, Decide: &workflow.DecidePayload{Request: workflow.RequestID(ask.RequestID), Choice: "abort", Token: ask.Token}})
	d.reopen()
	if dispute := awaitDevelopmentJudgment(d); !slices.Equal(dispute.Decisions, []string{workflow.FindingNew, workflow.FindingDeferred}) || developerExecutions(d, action) != 2 {
		t.Fatal("the unit is not judged again without that choice", dispute)
	}
	mustRuleCases(d, rule(workflow.FindingDeferred, "两次都只有 old failure"))
	deferFinalChecks(d, "最终候选仍只有 old failure")
	awaitWave(d, "COMPLETE")
}

// A failure judged to be there before no longer holds up its unit. The next
// unit, which runs the same commands, is compared with the same start results,
// and so is the final candidate, whose judgment the delivery reports.
func TestDeferredFailureLetsTheRunFinish(t *testing.T) {
	requireEndToEnd(t)
	t.Parallel()
	plan := planWithChecks(suiteCommand)
	local := developmentplan.DevelopmentCheck{ID: "local-suite", Command: commandfixture.Shell("cat app.go; echo local failure; exit 1", "Get-Content app.go; [Console]::WriteLine('local failure'); exit 1")}
	second := planWithChecks(suiteCommand).Batches[0]
	second.ID, second.DependsOn = "follow-up", []string{"command"}
	second.Subtasks = []developmentplan.DevelopmentSubtask{{ID: "follow-up", Description: "Extend the command"}}
	second.Checks = append(slices.Clone(second.Checks), local)
	plan.Batches = append(plan.Batches, second)
	d := startDevelopmentOnly(t, plan)
	for _, unit := range []string{"first", "second"} {
		deliverUnit(d, unit)
		deliverUnit(d, unit+" again")
		if dispute := awaitDevelopmentJudgment(d); dispute.Check != suiteCommand {
			t.Fatal("not the complete tests are judged first", dispute)
		}
		if runs := startCheckRuns(d); runs[suiteCommand] != 1 {
			t.Fatal("the unit ran the same commands at the start of the run again", runs)
		}
		mustRuleCases(d, rule(workflow.FindingDeferred, "两次都只有 old failure"))
		if !toldRuling(d, suiteCommand, workflow.FindingDeferred) || len(d.run.Review.UntoldRulings) == 0 {
			t.Fatal("the user is not told about the judgment", d.run.Review.RuledCases)
		}
	}
	if dispute := awaitDevelopmentJudgment(d); dispute.Check != local.Command || !slices.Contains(dispute.Decisions, workflow.FindingRequirement) {
		t.Fatal("the check after the deferred one is not judged on its own", dispute)
	}
	mustRuleCases(d, rule(workflow.FindingDeferred, "这个局部检查本来就不通过"))
	deferFinalChecks(d, "最终候选仍只有 old failure")
	awaitWave(d, "COMPLETE")
	listed := strings.Join(d.run.NotGuaranteed, "\n")
	if strings.Count(listed, "本来就不通过") != 1 || strings.Count(listed, "最终候选仍只有") != 1 || strings.Contains(listed, "两次都只有") {
		t.Fatal("the delivery does not list each remaining failure once", listed)
	}
	if !toldRuling(d, "最终候选", workflow.FindingDeferred) {
		t.Fatal("the user is not told about the judgment of the final candidate", driverState(t, d).RuledCases())
	}
}

// A judgment that sends the work back has the failed check run again, even when
// the developer changes nothing. A check that fails again returns to the main
// agent at once.
func TestCheckRunsAgainAfterItWasSentBack(t *testing.T) {
	requireEndToEnd(t)
	t.Parallel()
	service := filepath.ToSlash(filepath.Join(t.TempDir(), "service"))
	d := startDevelopmentOnly(t, planWithChecks(needsService(service)))
	action := deliverUnit(d, "done")
	deliverUnit(d, "done")
	awaitDevelopmentJudgment(d)
	mustRuleCases(d, rule(workflow.FindingNew, "服务没起来，再跑一次"))
	awaitInput(d, definition.HandlerDevelopmentBatch)
	if context := issuedContext(d, action); !strings.Contains(context, "服务没起来，再跑一次") || strings.Count(context, "service down") < 2 {
		t.Fatal("the developer does not see the judgment with both results", context)
	}
	deliverUnit(d, "done")
	if dispute := awaitDevelopmentJudgment(d); dispute.Returns != 3 || developerExecutions(d, action) != 3 {
		t.Fatal("a check that failed again did not return to its judgment", dispute, developerExecutions(d, action))
	}
	mustRuleCases(d, rule(workflow.FindingNew, "服务已经恢复"))
	if err := os.WriteFile(service, nil, 0600); err != nil {
		t.Fatal(err)
	}
	deliverUnit(d, "done")
	awaitWave(d, "COMPLETE")
	if len(d.run.NotGuaranteed) != 1 {
		t.Fatal("the passed check left something open", d.run.NotGuaranteed)
	}
}

// A judgment sends the work back as a whole. A check that failed before it runs
// again, also when the judged result only reported work left.
func TestCheckRunsAgainAfterUnfinishedWorkWasSentBack(t *testing.T) {
	requireEndToEnd(t)
	t.Parallel()
	service := filepath.ToSlash(filepath.Join(t.TempDir(), "service"))
	d := startDevelopmentOnly(t, planWithChecks(needsService(service)))
	action := deliverUnit(d, "done")
	awaitInput(d, definition.HandlerDevelopmentBatch)
	submitDevelopmentSemanticFixture(t, d, d.run.WorkerMaterials[action], worker.DevelopmentContinuation{Summary: "the command is written", RemainingWork: "the service is down"})
	if dispute := awaitDevelopmentJudgment(d); dispute.Check != "" {
		t.Fatal("the work left is not what is judged", dispute)
	}
	mustRuleCases(d, rule(workflow.FindingNew, "服务已经恢复，照常提交完成"))
	if err := os.WriteFile(service, nil, 0600); err != nil {
		t.Fatal(err)
	}
	deliverUnit(d, "done")
	await(d, "the completion or another judgment", func() bool {
		return d.run.Adjudication != nil || currentWaveStatus(d) == "COMPLETE"
	})
	if d.run.Adjudication != nil {
		t.Fatal("the earlier failure was used without running the check again", d.run.Adjudication.Work)
	}
}

// A repair whose check keeps failing is judged like any unit, and does not go
// back and forth over a failure that was there before.
func TestRepairWithAnOldFailureIsJudged(t *testing.T) {
	requireEndToEnd(t)
	t.Parallel()
	d := startDevelopmentOnly(t, planWithChecks(suiteCommand))
	deliverUnit(d, "first")
	deliverUnit(d, "first again")
	awaitDevelopmentJudgment(d)
	mustRuleCases(d, rule(workflow.FindingDeferred, "两次都只有 old failure"))
	awaitJudgment(d)
	if finding := d.run.Adjudication.Findings[0]; finding.AtStart == nil || finding.AtStart.Passed || !strings.Contains(printed(finding.AtStart.Run), "old failure") {
		t.Fatal("the final candidate is not compared with the start of the run", finding.AtStart)
	}
	judgeFailures(d, caseFaults{})
	for _, comment := range []string{"tried", "tried again"} {
		repair, input := awaitInput(d, definition.HandlerRepair)
		writeSource(t, input.Workspace.Path, "app.go", "package main\n\nfunc main() {}\n\n// "+comment+"\n")
		handBack(d, repair, workflow.ValidationResult{Binding: input.Binding, Status: "PASS", Development: &workflow.DevelopmentEvidence{Paths: []string{"app.go"}, Summary: "the old failure is not in this command"}})
	}
	if dispute := awaitDevelopmentJudgment(d); dispute.Unit != "返修" || dispute.Check != suiteCommand {
		t.Fatal("the repair is not judged", dispute)
	}
	mustRuleCases(d, rule(workflow.FindingDeferred, "确实不在这个命令里"))
	deferFinalChecks(d, "返修后仍只有 old failure")
	awaitWave(d, "COMPLETE")
	if runs := startCheckRuns(d); runs[suiteCommand] != 1 || len(d.run.NotGuaranteed) != 2 || !strings.Contains(d.run.NotGuaranteed[1], "返修后仍只有") {
		t.Fatal("the failure was compared or listed more than once", runs, d.run.NotGuaranteed)
	}
}

// deferOldFailure hands a unit back unchanged when one of its checks failed, and
// judges that failure as there before the delivery.
func deferOldFailure(d *validationDriver, unchanged workflow.ValidationResult) {
	d.t.Helper()
	for action, input := range d.run.ValidationInputs {
		if input.Handler == definition.HandlerDevelopmentBatch {
			handBack(d, action, unchanged)
			awaitDevelopmentJudgment(d)
			mustRuleCases(d, rule(workflow.FindingDeferred, "分片开始前就不通过"))
			return
		}
	}
}

// A failure that a slice left as it was travels with its delivery, and the
// master names it when the run completes.
func TestMasterReportsTheFailuresItsSlicesLeft(t *testing.T) {
	requireEndToEnd(t)
	t.Parallel()
	plan := splitCommandPlan("parser", "command", "tooling")
	plan.Batches[0].Checks = append(plan.Batches[0].Checks, developmentplan.DevelopmentCheck{ID: "local", Command: commandfixture.Shell("echo old local failure; exit 1", "[Console]::WriteLine('old local failure'); exit 1")})
	master, _ := mainlineReady(t, "", false, plan)
	await(master, "completion", func() bool {
		passMainlineTargets(t, master)
		return currentWaveStatus(master) == "COMPLETE"
	})
	if listed := strings.Join(master.run.NotGuaranteed, "\n"); strings.Count(listed, "分片开始前就不通过") != 1 {
		t.Fatal("the master does not list the failure that its slice left", listed)
	}
}

// The start of the run is compared on every version control system.
func TestStartOfTheRunIsComparedOnEveryVCS(t *testing.T) {
	requireEndToEnd(t)
	t.Parallel()
	for _, name := range []string{"git", "svn", "p4"} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			var d *validationDriver
			if name == "git" {
				d = nativeMasterDriver(t)
			} else {
				d, _ = startNativeProviderDriver(t, name)
			}
			d.reviewPass(planWithChecks(suiteCommand))
			d.confirmRoute(routeDecisionForGates([]string{"quality"}))
			deliverUnit(d, "broken")
			deliverUnit(d, "broken again")
			dispute := awaitDevelopmentJudgment(d)
			if dispute.AtStart.Passed || !strings.Contains(printed(dispute.AtStart.Run), "old failure") || strings.Contains(printed(dispute.AtStart.Run), "new failure") || !strings.Contains(printed(dispute.Failure), "new failure") {
				t.Fatal("the two results do not come from their own content", dispute.Failure, dispute.AtStart.Run)
			}
		})
	}
}
