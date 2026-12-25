package app

import (
	"formal-gates/internal/host"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"

	"formal-gates/internal/engine/qa"
	"formal-gates/internal/engine/testkit"
	commandfixture "formal-gates/internal/engine/testkit/command"
	"formal-gates/internal/engine/workflow"
)

// Revised blackbox cases leave the checked content as it is, so the candidate,
// its complete checks and its settled gate stand, and only the cases that
// changed or were never judged run.
func TestBlackboxCaseRevisionKeepsTheCandidate(t *testing.T) {
	requireEndToEnd(t)
	t.Run("judged cases", func(t *testing.T) { testBlackboxCaseRevisionKeepsTheCandidate(t, true) })
	t.Run("cases not judged yet", func(t *testing.T) { testBlackboxCaseRevisionKeepsTheCandidate(t, false) })
}

func testBlackboxCaseRevisionKeepsTheCandidate(t *testing.T, judged bool) {
	t.Helper()
	root := testkit.ShortRoot(t)
	invalidCommand := commandfixture.Shell("printf initial-invalid; exit 19", "[Console]::Write('initial-invalid'); exit 19")
	d, _ := nativeQACheckDriverAt(t, root, func(manifest *qa.AcceptanceManifest) {
		manifest.Cases[0].Operations = []qa.Operation{{Kind: qa.OperationArgv, Argv: []string{"git", "rev-parse", "--is-inside-work-tree"}}}
		manifest.Cases[0].Oracle = "Git exits zero and prints true"
		manifest.Cases[1].Operations = []qa.Operation{{Kind: qa.OperationShell, Command: invalidCommand}}
		manifest.Cases[1].Oracle = "Invalid input prints rejected and exits seven"
	}, "quality")
	action, input := awaitQAInput(t, d, func(in workflow.ValidationInput) bool { return len(in.ExecutionFacts) == 2 })
	report := executionFor(input)
	for i := range report.Records {
		switch report.Records[i].CaseID {
		case "normal":
			fact := input.ExecutionFacts[slices.IndexFunc(input.ExecutionFacts, func(f workflow.ExecutionFact) bool { return f.CaseID == "normal" })].Operations[0]
			if fact.Evidence.ExitCode != 0 || strings.TrimSpace(fact.Evidence.StdoutText) != "true" {
				t.Fatal("initial unaffected test did not really pass", fact.Evidence)
			}
		case "invalid":
			report.Records[i].Result, report.Records[i].Comparison = qa.ExecutedFail, "The invocation prints initial-invalid and exits nineteen"
		}
	}
	if judged {
		d.business(action, nativeExecutionResult(input, workflow.ValidationResult{Binding: input.Binding, Status: "FAIL", Execution: &report}))
	}
	gate, gateInput := d.gateAction("quality")
	d.business(gate, workflow.ValidationResult{Binding: gateInput.Binding, Status: "PASS"})
	before := driverState(t, d)
	prior := before.Validation.Waves[len(before.Validation.Waves)-1]
	d.chooseValidation(workflow.ValidationRequest{Kind: "THAW", Mode: qa.ReviewBlackbox, Category: "CASE_EXECUTABILITY", AffectedCases: []string{"invalid"}}, "")
	decideDesign, design := d.action("engine.qa.design.v6")
	manifest := design.Manifest
	index := slices.IndexFunc(manifest.Cases, func(item qa.AcceptanceCase) bool { return item.CaseID == "invalid" })
	manifest.Cases[index].Operations = []qa.Operation{{Kind: qa.OperationShell, Command: commandfixture.Shell("printf rejected; exit 7", "[Console]::Write('rejected'); exit 7")}}
	d.business(decideDesign, workflow.ValidationResult{Binding: design.Binding, Status: "PASS", Manifest: &manifest})
	reviewAction, reviewInput := d.action("engine.qa.review.rationale.v2")
	approved := approvedReview(reviewInput.Manifest)
	d.business(reviewAction, workflow.ValidationResult{Binding: reviewInput.Binding, Status: "PASS", Review: &approved})
	d.reopen()
	expectedCases := []string{"invalid", "normal"}
	expectedScope := qa.ScopeFull
	if judged {
		expectedCases, expectedScope = []string{"invalid"}, qa.ScopeAffected
	}
	action, fresh := awaitQAInput(t, d, func(in workflow.ValidationInput) bool { return len(in.ExecutionFacts) != 0 })
	current := driverState(t, d)
	wave := current.Validation.Waves[len(current.Validation.Waves)-1]
	if wave.ID == prior.ID || wave.Candidate != prior.Candidate {
		t.Fatal("revised cases must be checked in a new wave of the same candidate", wave.Candidate, prior.Candidate)
	}
	priorGate := prior.Targets[gateInput.Binding.Task.String()]
	var currentGate *workflow.ValidationTarget
	for _, target := range wave.Targets {
		if target.Gate == "quality" {
			currentGate = target
			break
		}
	}
	if priorGate == nil || currentGate == nil {
		t.Fatal("the original and reopened gate duties must both exist")
	}
	if priorGate.Status != "PASS" || currentGate.Status != "PASS" || currentGate.ResultAction != gate ||
		!reflect.DeepEqual(before.Results[gate], current.Results[gate]) || before.DispatchBindings[gate] != current.DispatchBindings[gate] {
		t.Fatal("revised cases replaced the settled gate result", priorGate, currentGate)
	}
	for _, pending := range d.run.ValidationInputs {
		if pending.Gate != nil && pending.Gate.Gate == "quality" {
			t.Fatal("a settled gate became dispatchable again", pending.Binding)
		}
	}
	var actual []string
	for _, fact := range fresh.ExecutionFacts {
		actual = append(actual, fact.CaseID)
	}
	if fresh.Execution.Scope != expectedScope || !slices.Equal(fresh.RequiredCases, expectedCases) || !slices.Equal(actual, expectedCases) {
		t.Fatalf("one case changed, but scope=%s required=%v actual=%v inherited=%d", fresh.Execution.Scope, fresh.RequiredCases, actual, len(fresh.Inherited))
	}
	if judged {
		rows := prior.Targets[input.Binding.Task.String()].Execution.Records
		original := rows[slices.IndexFunc(rows, func(row qa.ExecutionRecord) bool { return row.CaseID == "normal" && row.Result == qa.ExecutedPass })]
		if len(fresh.Inherited) != 1 || fresh.Inherited[0] != original.Inherited(prior.Candidate.Identity, fresh.Inherited[0].ReuseEvidence) {
			t.Fatal("reopening did not retain the original native PASS", fresh.Inherited)
		}
	} else if len(fresh.Inherited) != 0 {
		t.Fatal("first QA execution gained inherited evidence", fresh.Inherited)
	}
	var caseChecks []string
	for id, receipt := range current.HostActionReceipts {
		if _, already := before.HostActionReceipts[id]; already {
			continue
		}
		if receipt.AdapterOperation == "op.candidate" {
			t.Fatal("revised cases formed another candidate", receipt)
		}
		if receipt.AdapterOperation != "op.check" {
			continue
		}
		intent, issued := current.HostIntent(id)
		if !issued {
			t.Fatal("an executed check has no issued intent", id)
		}
		if check := checkParametersOf(t, intent); check.QA == nil {
			t.Fatal("revised cases repeated a complete check of the same content", check.Check.Purpose)
		}
		caseChecks = append(caseChecks, id)
	}
	var expectedChecks []string
	for _, fact := range fresh.ExecutionFacts {
		expectedChecks = append(expectedChecks, fact.Operations[0].ActionID)
	}
	slices.Sort(caseChecks)
	slices.Sort(expectedChecks)
	if !slices.Equal(caseChecks, expectedChecks) {
		t.Fatal("reopening executed operations outside the revised case", caseChecks)
	}
	finished := executionFor(fresh)
	d.recordBusinessResult(action, nativeExecutionResult(fresh, workflow.ValidationResult{Binding: fresh.Binding, Status: "PASS", Execution: &finished}))
	assertDeliveryHoldsOnlyProjectFiles(t, d)
}

// assertDeliveryHoldsOnlyProjectFiles delivers the validated candidate and
// requires the commit to change nothing the program keeps for itself.
func assertDeliveryHoldsOnlyProjectFiles(t *testing.T, d *validationDriver) {
	t.Helper()
	state := driverState(t, d)
	final, err := d.f.PrepareCandidate("verified delivery")
	if err != nil {
		t.Fatal(err)
	}
	d.drive()
	if d.run.Status != "COMPLETE" {
		t.Fatal("the delivered run did not complete", d.run.Status)
	}
	changes, err := d.f.vcs.Changes(state.BaseSnapshot, final)
	if err != nil || len(changes) == 0 {
		t.Fatal("the delivery changed nothing", changes, err)
	}
	for _, change := range changes {
		if strings.HasPrefix(change.Path, ".gates/") {
			t.Fatal("the delivery contains the program's own file", change.Path)
		}
	}
}

func TestScopedQARetryRunsOnlySelectedCase(t *testing.T) {
	requireEndToEnd(t)
	ready := filepath.ToSlash(filepath.Join(t.TempDir(), "service-ready"))
	command := commandfixture.Shell(
		"if test -f '"+strings.ReplaceAll(ready, "'", "'\\''")+"'; then printf ready; else printf unavailable; exit 1; fi",
		"if (Test-Path -LiteralPath '"+strings.ReplaceAll(ready, "'", "''")+"') { [Console]::Write('ready') } else { [Console]::Write('unavailable'); exit 1 }",
	)
	d, _ := nativeQACheckDriverAt(t, testkit.ShortRoot(t), func(manifest *qa.AcceptanceManifest) {
		manifest.Cases[0].Operations = nil
		manifest.Cases[0].Oracle = "The ready service prints ready and exits zero"
		manifest.Cases[1].Operations = []qa.Operation{{Kind: qa.OperationShell, Command: commandfixture.Shell("printf rejected; exit 7", "[Console]::Write('rejected'); exit 7")}}
		manifest.Cases[1].Oracle = "Invalid input prints rejected and exits 7"
	}, "quality")
	prepare := func(caseNumber int) (ControlCandidate, error) {
		return d.f.PrepareCurrentControl(ControlInput{
			Request: workflow.ControlValidation,
			Validation: &ValidationControlInput{
				Kind: "QA_RETRY", Mode: qa.ReviewBlackbox, Cases: []int{caseNumber},
			},
		})
	}
	awaitQAInput(t, d, func(in workflow.ValidationInput) bool { return len(in.ExecutionFacts) == 1 })
	if _, err := prepare(1); err == nil {
		t.Fatal("published a retry candidate before any accepted comparison")
	}
	compareQACase(t, d, "invalid", 7, "rejected")
	action, input := awaitQAInput(t, d, func(in workflow.ValidationInput) bool { return len(in.CommandCases) != 0 })
	if !slices.Equal(input.CommandCases, []string{"normal"}) {
		t.Fatal("the fixture must bind only the original normal invocation", input.CommandCases)
	}
	recipe := []qa.Operation{{Kind: qa.OperationShell, Command: command}}
	d.business(action, workflow.ValidationResult{Binding: input.Binding, Status: "PASS", Checkpoint: true,
		QACommands: []workflow.QACaseOperations{{CaseID: "normal", Operations: recipe}},
	})
	action, original := awaitQAInput(t, d, func(in workflow.ValidationInput) bool { return len(in.ExecutionFacts) == 2 })
	failed := []string{"normal"}
	report := executionFor(original)
	report.Records = slices.DeleteFunc(report.Records, func(row qa.ExecutionRecord) bool { return !slices.Contains(original.PendingCases, row.CaseID) })
	report.Binding.ActualCaseIDs = original.PendingCases
	for i := range report.Records {
		if slices.Contains(failed, report.Records[i].CaseID) {
			report.Records[i].Result = qa.ExecutedFail
			report.Records[i].Comparison = "The service printed unavailable and exited one"
		}
	}
	for _, fact := range original.ExecutionFacts {
		evidence := fact.Operations[0].Evidence
		if fact.CaseID == "normal" && (evidence.ExitCode != 1 || evidence.StdoutText != "unavailable") ||
			fact.CaseID == "invalid" && (evidence.ExitCode != 7 || evidence.StdoutText != "rejected") {
			t.Fatalf("unexpected original native evidence for %s: %+v", fact.CaseID, evidence)
		}
	}
	d.business(action, nativeExecutionResult(original, workflow.ValidationResult{Binding: original.Binding, Status: "FAIL", Execution: &report}))
	gateAction, gate := d.gateAction("quality")
	d.business(gateAction, workflow.ValidationResult{Binding: gate.Binding, Status: "PASS"})
	before := driverState(t, d)
	prior := before.Validation.Waves[len(before.Validation.Waves)-1]
	originalTarget := prior.Targets[original.Binding.Task.String()]
	if _, err := prepare(2); err == nil {
		t.Fatal("published a retry candidate that would discard a failing case")
	}
	if _, err := prepare(3); err == nil {
		t.Fatal("published a retry candidate for a nonexistent case number")
	}
	if !reflect.DeepEqual(before, driverState(t, d)) {
		t.Fatal("invalid previews changed original state")
	}
	request, err := prepare(1)
	if err != nil || !slices.Equal(request.Event.Request.Validation.AffectedCases, failed) {
		t.Fatalf("the preview did not bind the original manifest case: %v", err)
	}
	_, d.run, err = d.f.SubmitConversationControl(host.Call{}, request)
	if err != nil {
		t.Fatal(err)
	}
	ask := d.validationAsk("QA_RETRY")
	askNumber := slices.IndexFunc(d.run.PendingAsks, func(p PendingAskFace) bool { return p.RequestID == ask.RequestID }) + 1
	decision, err := d.f.PrepareCurrentControl(ControlInput{Ask: askNumber, Choice: "approve", Validation: &ValidationControlInput{Obligations: []string{original.Binding.Task.String()}}})
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(ready, []byte("ready"), 0600); err != nil {
		t.Fatal(err)
	}
	_, d.run, err = d.f.SubmitConversationControl(host.Call{}, decision)
	if err != nil {
		t.Fatal(err)
	}
	d.reopen()
	freshAction, fresh := awaitQAInput(t, d, func(in workflow.ValidationInput) bool {
		return len(in.ExecutionFacts) != 0 || len(in.CommandCases) != 0
	})
	if freshAction == action || fresh.Binding.Candidate != original.Binding.Candidate || fresh.Execution.Scope != original.Execution.Scope ||
		len(fresh.CommandCases) != 0 || !slices.Equal(fresh.PendingCases, failed) || len(fresh.Completed) != 1 || len(fresh.ExecutionFacts) != 1 || fresh.ExecutionFacts[0].CaseID != "normal" {
		t.Fatalf("retry did not keep original evidence and issue only the failing case: %+v", fresh)
	}
	operation := fresh.ExecutionFacts[0].Operations[0]
	if operation.Evidence.ExitCode != 0 || operation.Evidence.StdoutText != "ready" || !reflect.DeepEqual(operation.Parameters.QA.Recipe, recipe) {
		t.Fatalf("the selected case did not run its original recipe: %+v", operation)
	}
	report = executionFor(fresh)
	report.Records = slices.DeleteFunc(report.Records, func(row qa.ExecutionRecord) bool { return row.CaseID != "normal" })
	report.Binding.ActualCaseIDs = failed
	d.business(freshAction, nativeExecutionResult(fresh, workflow.ValidationResult{Binding: fresh.Binding, Status: "PASS", Execution: &report}))
	d.drive()
	after := driverState(t, d)
	current := after.Validation.Waves[len(after.Validation.Waves)-1]
	final := current.Targets[fresh.Binding.Task.String()]
	var newChecks []string
	for id, receipt := range after.HostActionReceipts {
		if _, previous := before.HostActionReceipts[id]; !previous && receipt.AdapterOperation == "op.check" {
			newChecks = append(newChecks, id)
		}
	}
	if final.Status != "PASS" || len(final.Execution.Records) != 2 || !slices.Contains(final.Execution.Records, fresh.Completed[0]) ||
		!slices.Contains(originalTarget.Execution.Records, fresh.Completed[0]) || !slices.Equal(newChecks, []string{operation.ActionID}) ||
		current.Candidate != prior.Candidate || !reflect.DeepEqual(current.Targets[gate.Binding.Task.String()], prior.Targets[gate.Binding.Task.String()]) ||
		!reflect.DeepEqual(after.Results[action], before.Results[action]) || !reflect.DeepEqual(after.Results[gateAction], before.Results[gateAction]) {
		t.Fatalf("retry changed candidate, gate or original evidence, or issued extra native checks: %v", newChecks)
	}
}

func TestScopedQARetryKeepsAffectedEvidence(t *testing.T) {
	for _, selected := range []string{"normal", "invalid"} {
		t.Run(selected, func(t *testing.T) {
			d := repairedExecutionDriver(t)
			d.recordExecutionScope(qa.ReviewBlackbox, "normal")
			action, original := d.action("engine.qa.execution.v4")
			report := executionFor(original)
			d.business(action, nativeExecutionResult(original, workflow.ValidationResult{Binding: original.Binding, Status: "PASS", Execution: &report}))
			d.drive()
			before := driverState(t, d).Validation.Waves
			prior := before[len(before)-1]
			if prior.Scope != qa.ScopeAffected || len(original.Inherited) != 1 || original.Inherited[0].CaseID != "invalid" {
				t.Fatal("fixture must have one original execution and a distinct inherited case")
			}
			d.submit(workflow.Event{Kind: workflow.KindRequestControl, Request: &workflow.RequestPayload{
				Control:    workflow.ControlValidation,
				Options:    []workflow.AskOption{{ID: "approve", Label: "Repeat selected QA"}},
				Validation: &workflow.ValidationRequest{Kind: "QA_RETRY", Mode: qa.ReviewBlackbox, AffectedCases: []string{selected}},
			}})
			decideValidation(d, d.validationAsk("QA_RETRY"), "approve", original.Binding.Task.String())
			d.reopen()
			fresh, input := d.action("engine.qa.execution.v4")
			if input.Binding.Candidate != original.Binding.Candidate || input.Execution.Scope != qa.ScopeAffected ||
				!slices.Equal(input.PendingCases, []string{selected}) || len(input.Completed) != 1 || len(input.ExecutionFacts) != 1 ||
				input.Completed[0].CaseID == selected || input.ExecutionFacts[0].CaseID != selected {
				t.Fatalf("affected retry lost the expected execution partition: %+v", input)
			}
			repeated := executionFor(input)
			repeated.Records = slices.DeleteFunc(repeated.Records, func(row qa.ExecutionRecord) bool { return row.CaseID != selected })
			repeated.Binding.ActualCaseIDs = []string{selected}
			d.business(fresh, nativeExecutionResult(input, workflow.ValidationResult{Binding: input.Binding, Status: "PASS", Execution: &repeated}))
			d.drive()
			waves := driverState(t, d).Validation.Waves
			target := waves[len(waves)-1].Targets[input.Binding.Task.String()]
			if target.Status != "PASS" || !slices.Contains(target.Execution.Records, input.Completed[0]) || !slices.Contains(target.Execution.Records, repeated.Records[0]) {
				t.Fatalf("affected retry did not settle with original and new records: %+v", target)
			}
		})
	}
}

func TestBlackboxThawRetainsSettledWhiteboxWhenBlackboxUnjudged(t *testing.T) {
	requireEndToEnd(t)
	root := testkit.ShortRoot(t)
	d := nativeMasterAt(t, root, snapshotRepoCommits(t, root)[0], nil)
	plan := commandPlan()
	plan.Batches[0].Checks[0].Command = commandfixture.Shell("printf checked", "[Console]::Write('checked')")
	d.reviewPass(plan)
	d.confirmRoute(routeDecisionForGates([]string{"blackbox", "whitebox", "quality"}))
	d.drive()
	development, di := d.action("engine.development.batch.v6")
	design, qi := qaModeAction(d, "engine.qa.design.v6", qa.ReviewBlackbox)
	black := simpleManifest(qi)
	for i := range black.Cases {
		black.Cases[i].Operations = []qa.Operation{{Kind: qa.OperationArgv, Argv: []string{"git", "rev-parse", "--is-inside-work-tree"}}}
		black.Cases[i].Oracle = "Git exits zero and prints true"
	}
	d.business(design, workflow.ValidationResult{Binding: qi.Binding, Status: "PASS", Manifest: &black})
	review, ri := qaModeAction(d, "engine.qa.review.rationale.v2", qa.ReviewBlackbox)
	approved := approvedReview(black)
	d.business(review, workflow.ValidationResult{Binding: ri.Binding, Status: "PASS", Review: &approved})
	if err := os.WriteFile(filepath.Join(di.Workspace.Path, "app.go"), []byte("package command\nfunc Valid(s string) bool { return len(s) > 1 }\n"), 0600); err != nil {
		t.Fatal(err)
	}
	d.business(development, workflow.ValidationResult{Binding: di.Binding, Status: "PASS", Development: batchEvidence(di)})
	design, qi = qaModeAction(d, "engine.qa.design.v6", qa.ReviewWhitebox)
	white := qi.Manifest
	white.Cases = []qa.AcceptanceCase{{CaseID: "white-good", Scenario: "SUCCESS", TestRef: "app_test.go::TestValid", Oracle: "valid input succeeds"}, {CaseID: "white-bad", Scenario: "MISUSE", TestRef: "app_test.go::TestInvalid", Oracle: "invalid input is rejected"}}
	for _, c := range white.Cases {
		white.Edges = append(white.Edges, qa.CoverageEdge{SourceID: "REQ-001", PointID: "AC-001", CaseID: c.CaseID})
	}
	if err := os.WriteFile(filepath.Join(qi.Workspace.Path, "app_test.go"), []byte("package command\nimport \"testing\"\nfunc TestValid(t *testing.T){if !Valid(\"ok\"){t.Fatal(\"valid input\")}}\nfunc TestInvalid(t *testing.T){if Valid(\"\"){t.Fatal(\"invalid input\")}}\n"), 0600); err != nil {
		t.Fatal(err)
	}
	d.business(design, workflow.ValidationResult{Binding: qi.Binding, Status: "PASS", Manifest: &white, Development: &workflow.DevelopmentEvidence{Paths: []string{"app_test.go"}}})
	review, ri = qaModeAction(d, "engine.qa.review.rationale.v2", qa.ReviewWhitebox)
	approved = approvedReview(white)
	d.business(review, workflow.ValidationResult{Binding: ri.Binding, Status: "PASS", Review: &approved})
	whiteAction, execution := awaitQAInput(t, d, func(in workflow.ValidationInput) bool {
		return in.Manifest.Binding.ReviewKind == qa.ReviewWhitebox && len(in.ExecutionFacts) == 2
	})
	for _, fact := range execution.ExecutionFacts {
		if !fact.Comparable() || fact.Operations[0].Evidence.ExitCode != 0 || fact.Operations[0].Evidence.GoResult != "pass" {
			t.Fatal("original whitebox did not execute successfully", fact)
		}
	}
	report := executionFor(execution)
	d.business(whiteAction, nativeExecutionResult(execution, workflow.ValidationResult{Binding: execution.Binding, Status: "PASS", Execution: &report}))
	before := driverState(t, d)
	prior := before.Validation.Waves[len(before.Validation.Waves)-1]
	if prior.Targets[execution.Binding.Task.String()].Status != "PASS" {
		t.Fatal("original whitebox result did not settle", prior.Targets)
	}
	d.chooseValidation(workflow.ValidationRequest{Kind: "THAW", Mode: qa.ReviewBlackbox, Category: "CASE_EXECUTABILITY", AffectedCases: []string{"invalid"}}, "")
	design, qi = qaModeAction(d, "engine.qa.design.v6", qa.ReviewBlackbox)
	black = qi.Manifest
	for i, c := range black.Cases {
		if c.CaseID == "invalid" {
			black.Cases[i].Operations = []qa.Operation{{Kind: qa.OperationArgv, Argv: []string{"git", "rev-parse", "--is-inside-work-tree", "--is-bare-repository"}}}
		}
	}
	d.business(design, workflow.ValidationResult{Binding: qi.Binding, Status: "PASS", Manifest: &black})
	review, ri = qaModeAction(d, "engine.qa.review.rationale.v2", qa.ReviewBlackbox)
	approved = approvedReview(black)
	d.business(review, workflow.ValidationResult{Binding: ri.Binding, Status: "PASS", Review: &approved})
	d.reopen()
	_, revised := awaitQAInput(t, d, func(in workflow.ValidationInput) bool {
		return in.Manifest.Binding.ReviewKind == qa.ReviewBlackbox && len(in.ExecutionFacts) > 0
	})
	after := driverState(t, d)
	current := after.Validation.Waves[len(after.Validation.Waves)-1]
	if current.ID == prior.ID || current.Candidate != prior.Candidate {
		t.Fatal("revised blackbox cases must be checked in a new wave of the same candidate", current.Candidate, prior.Candidate)
	}
	if _, gate := d.gateAction("quality"); gate.Binding.WaveID != current.ID {
		t.Fatal("the gate that had not reported is not issued for the current wave", gate.Binding)
	}
	if current.Scope != qa.ScopeAffected || !slices.Equal(revised.RequiredCases, []string{"invalid", "normal"}) || len(revised.Inherited) != 0 {
		t.Fatal("unjudged blackbox must execute every approved case", revised.RequiredCases, revised.Inherited)
	}
	var whiteTarget *workflow.ValidationTarget
	for _, target := range current.Targets {
		if target.Mode == qa.ReviewWhitebox {
			whiteTarget = target
			break
		}
	}
	if whiteTarget == nil || whiteTarget.Status != "PASS" || whiteTarget.ResultAction != whiteAction ||
		!reflect.DeepEqual(after.Results[whiteAction], before.Results[whiteAction]) || after.DispatchBindings[whiteAction] != before.DispatchBindings[whiteAction] {
		t.Fatal("unchanged whitebox lost its original result", whiteTarget)
	}
	if len(whiteTarget.RequiredCases) != 0 || whiteTarget.Execution == nil || len(whiteTarget.Execution.Records) != len(report.Records) {
		t.Fatal("unchanged whitebox was assigned to execute again", whiteTarget)
	}
	original := prior.Targets[execution.Binding.Task.String()].Execution.Records
	for _, row := range whiteTarget.Execution.Records {
		edge := qa.WhitelistEntry{ReviewKind: row.ReviewKind, SourceID: row.SourceID, PointID: row.PointID, CaseID: row.CaseID}
		if !slices.ContainsFunc(original, func(previous qa.ExecutionRecord) bool {
			return previous.Matches(edge) && previous.Inherited(prior.Candidate.Identity, row.ReuseEvidence) == row
		}) {
			t.Fatal("whitebox inheritance changed an original execution record", row)
		}
	}
	var checks []string
	for _, fact := range revised.ExecutionFacts {
		operation := fact.Operations[0]
		checks = append(checks, operation.ActionID)
		if operation.Evidence.ExitCode != 0 || !fact.Comparable() {
			t.Fatal("reopened blackbox did not execute", operation)
		}
		if fact.CaseID == "invalid" && !slices.Equal(strings.Fields(operation.Evidence.StdoutText), []string{"true", "false"}) {
			t.Fatal("reopened blackbox did not execute the revised arguments", operation.Evidence)
		}
	}
	var newChecks []string
	for id, receipt := range after.HostActionReceipts {
		if _, executed := before.HostActionReceipts[id]; executed || receipt.AdapterOperation != "op.check" {
			continue
		}
		if intent, issued := after.HostIntent(id); !issued || checkParametersOf(t, intent).QA != nil {
			newChecks = append(newChecks, id)
		}
	}
	slices.Sort(checks)
	slices.Sort(newChecks)
	if len(checks) != len(revised.RequiredCases) || !slices.Equal(checks, newChecks) {
		t.Fatal("reopen executed outside the unjudged blackbox duties", newChecks)
	}
	reviseWhiteboxTests(t, d)
}

// reviseWhiteboxTests has the user reopen the whitebox cases and changes the
// test file. The file is project content, so it forms another candidate, on
// which the gate and every whitebox case are owed again.
func reviseWhiteboxTests(t *testing.T, d *validationDriver) {
	t.Helper()
	prior := *d.run.Validation.Candidate
	d.chooseValidation(workflow.ValidationRequest{Kind: "THAW", Mode: qa.ReviewWhitebox, Category: "CASE_EXECUTABILITY"}, "")
	design, input := qaModeAction(d, "engine.qa.design.v6", qa.ReviewWhitebox)
	manifest := input.Manifest
	for i := range manifest.Cases {
		manifest.Cases[i].Files = []string{"app_test.go"}
	}
	path := filepath.Join(input.Workspace.Path, "app_test.go")
	body, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, append(body, "func TestShort(t *testing.T){if Valid(\"a\"){t.Fatal(\"short input\")}}\n"...), 0600); err != nil {
		t.Fatal(err)
	}
	d.business(design, workflow.ValidationResult{Binding: input.Binding, Status: "PASS", Manifest: &manifest, Development: &workflow.DevelopmentEvidence{Paths: []string{"app_test.go"}}})
	review, reviewed := qaModeAction(d, "engine.qa.review.rationale.v2", qa.ReviewWhitebox)
	approved := approvedReview(reviewed.Manifest)
	d.business(review, workflow.ValidationResult{Binding: reviewed.Binding, Status: "PASS", Review: &approved})
	_, execution := awaitQAInput(t, d, func(in workflow.ValidationInput) bool {
		return in.Manifest.Binding.ReviewKind == qa.ReviewWhitebox && len(in.ExecutionFacts) != 0
	})
	candidate := *d.run.Validation.Candidate
	if candidate.Identity == prior.Identity || candidate.Digest == prior.Digest {
		t.Fatal("changed project tests did not form another candidate", candidate)
	}
	if len(execution.Inherited) != 0 || len(execution.RequiredCases) != len(reviewed.Manifest.Cases) || execution.Binding.Candidate != candidate.Identity {
		t.Fatal("changed project tests kept the results of the earlier ones", execution.RequiredCases, execution.Inherited)
	}
	if _, gate := d.gateAction("quality"); gate.Gate.Candidate != candidate {
		t.Fatal("the gate does not review the changed project tests", gate.Gate.Candidate)
	}
}
