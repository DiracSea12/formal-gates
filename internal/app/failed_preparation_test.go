package app

import (
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"formal-gates/internal/engine/definition"
	"formal-gates/internal/engine/qa"
	commandfixture "formal-gates/internal/engine/testkit/command"
	"formal-gates/internal/engine/workflow"
)

// A preparation that ran and failed may show a product problem. The cases it
// ended are judged once, repaired without a question and run again unchanged.
func TestProductProblemInSharedPreparationIsJudgedOnceAndRepaired(t *testing.T) {
	requireEndToEnd(t)
	t.Parallel()
	d, approved := nativeQACheckDriverAt(t, t.TempDir(), func(m *qa.AcceptanceManifest) {
		m.SharedSteps = []qa.SharedStep{{ID: "prepare-input", Procedure: "Let the product write its initial data", Artifacts: []string{"initial-data"}, Operations: []qa.Operation{{Kind: qa.OperationShell, Command: commandfixture.Shell(
			"grep -q ready app.go || { echo product is not ready >&2; exit 3; }; echo written > initial-data",
			"if (-not (Select-String -Quiet ready app.go)) { [Console]::Error.Write('product is not ready'); exit 3 }; Set-Content initial-data written")}}}}
		for i := range m.Cases {
			m.Cases[i].SharedSteps = []string{"prepare-input"}
			m.Cases[i].Operations = []qa.Operation{{Kind: qa.OperationShell, Command: commandfixture.Shell("cat initial-data", "[Console]::Write([IO.File]::ReadAllText('initial-data'))")}}
		}
	}, "quality")
	d.drive()
	gate, gi := d.gateAction("quality")
	d.business(gate, workflow.ValidationResult{Binding: gi.Binding, Status: "PASS"})
	execute := func(result qa.ExecutionStatus) {
		t.Helper()
		action, input := awaitQAInput(t, d, func(input workflow.ValidationInput) bool { return len(input.ExecutionFacts) == 2 })
		report := executionFor(input)
		status := "PASS"
		for i, fact := range input.ExecutionFacts {
			if fact.AllowsResult(qa.ExecutedPass) != (result == qa.ExecutedPass) {
				t.Fatal("the preparation did not decide whether the case can pass", fact)
			}
			if report.Records[i].Result = result; result == qa.ExecutedFail {
				status, report.Records[i].Comparison = "FAIL", "the preparation failed before the case ran"
			}
		}
		d.business(action, nativeExecutionResult(input, workflow.ValidationResult{Binding: input.Binding, Status: status, Execution: &report}))
		d.reopen()
		d.drive()
	}
	execute(qa.ExecutedFail)
	if d.run.Adjudication == nil || len(d.run.Adjudication.Findings) != 1 || !slices.Equal(d.run.Adjudication.Findings[0].Finding.ExecutionFailure.Cases, []string{"invalid", "normal"}) {
		t.Fatal("the shared failure is not judged exactly once", d.run.Adjudication)
	}
	adjudicateShown(t, d, workflow.FindingJudgment{Decision: workflow.FindingNew, RootCause: "the product never becomes ready", Reason: "the product fails"})
	d.drive()
	action, input := d.action(definition.HandlerRepair)
	if len(d.run.PendingAsks) != 0 || len(input.Repair.Problems) != 1 || !strings.Contains(input.Repair.ExecutionFailures[0].Records[0].Observation, "product is not ready") {
		t.Fatal("the product problem was not sent to repair with its evidence", d.run.PendingAsks, input.Repair)
	}
	if err := os.WriteFile(filepath.Join(input.Workspace.Path, "app.go"), []byte("package main // ready\n"), 0600); err != nil {
		t.Fatal(err)
	}
	d.business(action, workflow.ValidationResult{Binding: input.Binding, Status: "PASS", Development: &workflow.DevelopmentEvidence{Paths: []string{"app.go"}, Summary: "The product becomes ready", AffectedCases: []string{"normal", "invalid"}}})
	d.drive()
	d.recordExecutionScope(qa.ReviewBlackbox, "normal", "invalid")
	gate, gi = d.gateAction("quality")
	d.business(gate, workflow.ValidationResult{Binding: gi.Binding, Status: "PASS"})
	execute(qa.ExecutedPass)
	if waves := d.run.Validation.Waves; waves[len(waves)-1].Status != "COMPLETE" || d.run.Validation.Sets[qa.ReviewBlackbox].Version != approved.Version() {
		t.Fatal("the repaired product did not pass the unchanged cases", waves[len(waves)-1].Status)
	}
}
