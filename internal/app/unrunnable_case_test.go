package app

import (
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"formal-gates/internal/engine/definition"
	"formal-gates/internal/engine/qa"
	commandfixture "formal-gates/internal/engine/testkit/command"
	"formal-gates/internal/engine/workflow"
)

// Cases that cannot run return to their designer with the failed run. Nobody is
// asked, what the wave settled stays settled, and only the failed place reopens.
func TestCasesThatCannotRunReturnToTheirDesigner(t *testing.T) {
	requireEndToEnd(t)
	t.Parallel()
	const missing, moved = "a description of the output", "another description"
	prepare := qa.Operation{Kind: qa.OperationShell, Command: commandfixture.Shell("printf prepared; printf actual > actual-output.txt", "[Console]::Write('prepared'); [IO.File]::WriteAllText('actual-output.txt','actual')")}
	read := qa.Operation{Kind: qa.OperationShell, Command: commandfixture.Shell("cat actual-output.txt", "[Console]::Write([IO.File]::ReadAllText('actual-output.txt'))")}
	reject := qa.Operation{Kind: qa.OperationShell, Command: commandfixture.Shell("printf rejected", "[Console]::Write('rejected')")}
	started := func(t *testing.T, everyCase bool) *validationDriver {
		d, _ := nativeQACheckDriverAt(t, t.TempDir(), func(m *qa.AcceptanceManifest) {
			m.SharedSteps = []qa.SharedStep{{ID: "prepare-input", Procedure: "Write the documented public input", Artifacts: []string{missing}, Operations: []qa.Operation{prepare}}}
			m.Cases[0].SharedSteps, m.Cases[0].Operations = []string{"prepare-input"}, []qa.Operation{read}
			m.Cases[1].Operations = []qa.Operation{reject}
			if everyCase {
				m.Cases[1].SharedSteps, m.Cases[1].Operations = m.Cases[0].SharedSteps, m.Cases[0].Operations
			}
		}, "quality")
		d.drive()
		gate, in := d.gateAction("quality")
		d.business(gate, workflow.ValidationResult{Binding: in.Binding, Status: "PASS"})
		return d
	}
	returned := func(d *validationDriver, artifact string) workflow.ValidationInput {
		d.t.Helper()
		d.reopen()
		d.drive()
		action, input := d.action(definition.HandlerQADesign)
		findings := input.RevisionInstruction.Review().Findings()
		if len(findings) != 1 || findings[0].Group != qa.ReviewSharedStep || findings[0].ID != "prepare-input" || len(d.run.PendingAsks) != 0 {
			d.t.Fatal("not exactly the failed preparation returned without a question", findings, d.run.PendingAsks)
		}
		context := issuedContext(d, action)
		for _, shown := range []string{"执行时跑不起来", artifact, "prepared"} {
			if !strings.Contains(context, shown) {
				d.t.Fatal("the designer does not see the failed run", shown, context)
			}
		}
		return input
	}
	declare := func(d *validationDriver, artifact string, owed ...string) {
		d.t.Helper()
		reviseCases(d, func(manifest *qa.AcceptanceManifest) {
			manifest.SharedSteps = slices.Clone(manifest.SharedSteps)
			manifest.SharedSteps[0].Artifacts = []string{artifact}
		})
		requireOwed(d, judgeCases(d, nil), append(owed, "REQ-001", "AC-001", "normal", "prepare-input")...)
	}
	completed := func(d *validationDriver) {
		d.t.Helper()
		d.reopen()
		d.drive()
		if waves := d.run.Validation.Waves; waves[len(waves)-1].Status != "COMPLETE" {
			d.t.Fatal("validation did not complete", waves[len(waves)-1].Status)
		}
	}
	complete := func(d *validationDriver, cases int) {
		d.t.Helper()
		action, input := awaitQAInput(d.t, d, func(input workflow.ValidationInput) bool { return len(input.ExecutionFacts) == cases })
		wave := d.run.Validation.Waves[len(d.run.Validation.Waves)-1]
		for _, target := range wave.Targets {
			if target.Gate == "quality" && target.Status != "PASS" {
				d.t.Fatal("the passed gate was ordered again", target.Status)
			}
		}
		report := executionFor(input)
		d.business(action, nativeExecutionResult(input, workflow.ValidationResult{Binding: input.Binding, Status: "PASS", Execution: &report}))
		completed(d)
	}
	t.Run("corrected", func(t *testing.T) {
		t.Parallel()
		d := started(t, false)
		returned(d, missing)
		declare(d, "actual-output.txt")
		complete(d, 2)
		if len(d.run.WaivedProblems) != 0 || len(d.run.NotGuaranteed) != 0 {
			t.Fatal("corrected cases are reported as a gap", d.run.WaivedProblems, d.run.NotGuaranteed)
		}
	})
	t.Run("up to the limit", func(t *testing.T) {
		t.Parallel()
		d := started(t, false)
		returned(d, missing)
		declare(d, moved)
		d.drive()
		if d.run.Adjudication == nil || len(d.run.Adjudication.Disputes) != 1 || len(d.run.PendingAsks) != 0 {
			t.Fatal("cases that keep failing to run do not await a judgment", d.run.Adjudication, d.run.PendingAsks)
		}
		dispute := d.run.Adjudication.Disputes[0]
		if slices.Contains(dispute.Decisions, workflow.FindingDismissed) || !slices.Contains(dispute.Decisions, workflow.FindingDeferred) || len(dispute.Exchange) != 2 {
			t.Fatal("a run that cannot happen may be passed over", dispute.Decisions, dispute.Exchange)
		}
		mustRuleCases(d, workflow.FindingJudgment{Decision: workflow.FindingDeferred, Reason: "准备产出的文件名不固定"})
		complete(d, 1)
		if waived := d.run.WaivedProblems; len(waived) != 1 || !strings.Contains(waived[0].Message, "执行时跑不起来") {
			t.Fatal("the final result does not state what was left unverified", waived)
		}
	})
	t.Run("no case left to execute", func(t *testing.T) {
		t.Parallel()
		d := started(t, true)
		returned(d, missing)
		declare(d, moved, "invalid")
		d.drive()
		mustRuleCases(d, workflow.FindingJudgment{Decision: workflow.FindingDeferred, Reason: "准备产出的文件名不固定"})
		completed(d)
		if waived := d.run.WaivedProblems; len(waived) != 1 || !strings.Contains(waived[0].Message, "执行时跑不起来") {
			t.Fatal("the final result does not state what was left unverified", waived)
		}
	})
}

// Cases with one that cannot run wait for the other work of their wave and then
// return. Nobody is issued to execute them meanwhile, whichever ends first.
func TestCasesAwaitingTheirReturnIssueNoExecution(t *testing.T) {
	requireEndToEnd(t)
	t.Parallel()
	missing := []qa.Operation{{Kind: qa.OperationArgv, Argv: []string{"./missing-relative-qa-program"}}}
	version := []qa.Operation{{Kind: qa.OperationArgv, Argv: []string{"go", "version"}}}
	checksEnded := func(d *validationDriver) {
		d.t.Helper()
		await(d, "the end of every check", func() bool { return !programEffectOutstanding(d) })
		d.reopen()
		d.drive()
	}
	executionInputs := func(d *validationDriver) (inputs []workflow.ValidationInput) {
		for _, input := range d.run.ValidationInputs {
			if input.Handler == definition.HandlerQAExecution {
				inputs = append(inputs, input)
			}
		}
		return inputs
	}
	passGate := func(d *validationDriver) {
		d.t.Helper()
		gate, in := d.gateAction("quality")
		d.business(gate, workflow.ValidationResult{Binding: in.Binding, Status: "PASS"})
	}
	requireReturned := func(d *validationDriver, group qa.ReviewGroup, id string) {
		d.t.Helper()
		_, input := awaitInput(d, definition.HandlerQADesign)
		findings := input.RevisionInstruction.Review().Findings()
		if len(findings) != 1 || findings[0].Group != group || findings[0].ID != id {
			d.t.Fatal("not exactly the place that could not run returned", findings)
		}
	}
	t.Run("a comparable case", func(t *testing.T) {
		t.Parallel()
		release := filepath.Join(t.TempDir(), "release")
		d, _ := nativeQACheckDriverAt(t, t.TempDir(), func(m *qa.AcceptanceManifest) {
			m.Cases[0].Operations = missing
			m.Cases[1].Operations = []qa.Operation{{Kind: qa.OperationShell, Command: heldCommand(release, "printf rejected", "[Console]::Write('rejected')")}}
		}, "quality")
		endChecks(t, d.f, release, startedChecks(t, d, 1, waitsFor(release)))
		checksEnded(d)
		for _, target := range currentWave(d).Targets {
			if target.Mode != qa.ReviewBlackbox {
				continue
			}
			if attempt, issued := driverState(t, d).CurrentAttempt(target.Task); issued {
				t.Fatal("an execution was issued for cases that return to their designer", attempt.ActionID)
			}
		}
		passGate(d)
		requireReturned(d, qa.ReviewCase, "normal")
	})
	t.Run("cases without their invocation", func(t *testing.T) {
		t.Parallel()
		d, _ := nativeQACheckDriverAt(t, t.TempDir(), func(m *qa.AcceptanceManifest) {
			m.SharedSteps = []qa.SharedStep{{ID: "prepare-input", Procedure: "Prepare the documented public input", Operations: version}}
			m.Cases[0].Operations = missing
			m.Cases[1].SharedSteps, m.Cases[1].Operations = []string{"prepare-input"}, nil
			following := m.Cases[1]
			following.CaseID, following.Operations = "later", version
			m.Cases = append(m.Cases, following)
			m.Edges = append(m.Edges, qa.CoverageEdge{SourceID: "REQ-001", PointID: "AC-001", CaseID: following.CaseID})
		}, "quality")
		checksEnded(d)
		if inputs := executionInputs(d); len(inputs) != 0 {
			t.Fatal("an invocation is still asked of an execution worker", inputs[0].CommandCases)
		}
		passGate(d)
		requireReturned(d, qa.ReviewCase, "normal")
	})
	t.Run("a worker that began before the failure", func(t *testing.T) {
		t.Parallel()
		release := filepath.Join(t.TempDir(), "release")
		d, _ := nativeQACheckDriverAt(t, t.TempDir(), func(m *qa.AcceptanceManifest) {
			m.SharedSteps = []qa.SharedStep{{ID: "prepare-input", Procedure: "Write the documented public input", Artifacts: []string{"never-written.txt"},
				Operations: []qa.Operation{{Kind: qa.OperationShell, Command: heldCommand(release, "printf prepared", "[Console]::Write('prepared')")}}}}
			m.Cases[0].SharedSteps, m.Cases[0].Operations = []string{"prepare-input"}, version
			m.Cases[1].Operations = nil
		}, "quality")
		held := startedChecks(t, d, 1, waitsFor(release))
		run, err := d.f.Drive()
		if err != nil {
			t.Fatal(err)
		}
		d.run = run
		var action string
		for id, input := range d.run.ValidationInputs {
			if input.Handler == definition.HandlerQAExecution {
				action = id
			}
		}
		d.receipt(action)
		endChecks(t, d.f, release, held)
		checksEnded(d)
		passGate(d)
		d.drive()
		inputs := executionInputs(d)
		if len(inputs) != 1 || !slices.Equal(inputs[0].CommandCases, []string{"invalid"}) {
			t.Fatal("the running worker lost the input it had claimed", inputs)
		}
		d.business(action, workflow.ValidationResult{Binding: inputs[0].Binding, Status: "PASS", Checkpoint: true, QACommands: []workflow.QACaseOperations{{CaseID: "invalid", Operations: version}}})
		if rejected := d.run.RejectedResults[action]; rejected.Reason != "" {
			t.Fatal("the invocation of the running worker was not admitted", rejected.Reason)
		}
		requireReturned(d, qa.ReviewSharedStep, "prepare-input")
	})
}
