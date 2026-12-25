package app

import (
	"encoding/json"
	"os"
	"path/filepath"
	"slices"
	"testing"

	"formal-gates/internal/engine/definition"
	developmentplan "formal-gates/internal/engine/plan"
	"formal-gates/internal/engine/worker"
	"formal-gates/internal/engine/workflow"
)

// repairChecksRun lists the approved commands that ran on repaired sources.
func repairChecksRun(t *testing.T, d *validationDriver) []string {
	t.Helper()
	state := driverState(t, d)
	var commands []string
	for id := range state.HostActionReceipts {
		intent, issued := state.HostIntent(id)
		if !issued || intent.Adapter == nil || intent.Adapter.Operation != "op.check" {
			continue
		}
		raw, err := json.Marshal(intent.Adapter.Params)
		if err != nil {
			t.Fatal(err)
		}
		var check workflow.CheckParameters
		if err := json.Unmarshal(raw, &check); err != nil {
			t.Fatal(err)
		}
		if check.Binding.Task.Step == definition.DevelopmentRepairStep && check.QA == nil {
			commands = append(commands, check.Check.Command)
		}
	}
	slices.Sort(commands)
	return commands
}

// requireRepairEdits compares the checks that run after each edit of the issued
// repair and of a unit it splits off.
func requireRepairEdits(t *testing.T, d *validationDriver, want ...string) {
	t.Helper()
	action, _ := d.action(definition.HandlerRepair)
	issued, ok := driverState(t, d).WorkerInput(action, d.f.definition)
	if !ok {
		t.Fatal("the repair has no issued input")
	}
	unit := worker.Batch{Subtasks: []worker.Subtask{{Description: "Correct the output"}}, Deliverable: "Corrected command", PublicEntry: "app run", NewArtifacts: []string{"app.go"}, Interfaces: "Command output", StateBoundary: "Command source", Risk: "Preserve valid input", DoD: []worker.Criterion{{Description: "The output is correct"}}, Requirements: []int{1}, ExecutionRequirements: []string{"WORKSPACE"}, Rollback: "Restore the source", Recovery: "Continue the repair", Handoff: "The repair is ready", ContextCost: "One command"}
	raw, err := json.Marshal(worker.Repair{GranularityReview: &worker.Granularity{Reason: "One correction", VerificationTier: "FINAL", Batches: []worker.Batch{unit}}})
	if err != nil {
		t.Fatal(err)
	}
	split, err := worker.DecodeResultWithFacts(issued, "split", raw, "split-plan", nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	for owner, checks := range map[string][]developmentplan.DevelopmentCheck{
		"repair": worker.EditCheckDefinitions(issued),
		"unit":   split.Result.Validation.GranularityReview.Batches[0].Checks,
	} {
		var commands []string
		for _, check := range checks {
			if check.Purpose == developmentplan.CheckEdit {
				commands = append(commands, check.Command)
			}
		}
		if !slices.Equal(commands, want) {
			t.Fatalf("each edit of the %s runs %q, want %q", owner, commands, want)
		}
	}
}

// The repair of a delivered batch runs that batch's checks. A later batch keeps
// its checks to itself, before and after its own delivery.
func TestBatchRepairRunsOnlyTheChecksOfItsBatch(t *testing.T) {
	requireEndToEnd(t)
	t.Parallel()
	const consumerBuild = "gofmt -l consumer.go"
	for name, planned := range map[string]developmentplan.DevelopmentCheck{
		"goal":    {ID: "consumer-build", Purpose: developmentplan.CheckFullBuild, Goal: "Check consumer.go"},
		"command": {ID: "consumer-build", Purpose: developmentplan.CheckFullBuild, Command: consumerBuild},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			var want []string
			d := failedDevelopmentGateDriver(t, []string{"quality", "blackbox"}, func(p *developmentplan.GranularityReview) {
				for _, check := range p.Batches[0].Checks {
					want = append(want, check.Command)
				}
				slices.Sort(want)
				p.Batches[0].Checks = append(p.Batches[0].Checks, developmentplan.DevelopmentCheck{ID: "command-edit", Purpose: developmentplan.CheckEdit, Command: "gofmt -l app.go"})
				p.Batches[1].Checks = []developmentplan.DevelopmentCheck{planned, {ID: "consumer-edit", Purpose: developmentplan.CheckEdit, Command: "gofmt -d consumer.go"}}
			})
			requireRepairEdits(t, d, "gofmt -l app.go")
			repairDevelopmentGate(d, correctedCommand)
			if ran := repairChecksRun(t, d); !slices.Equal(ran, want) {
				t.Fatalf("the repair ran %q, want its batch's %q", ran, want)
			}
			passDevelopmentBatchGates(d)
			id, input := planBatchAction(d, "consumer")
			if err := os.WriteFile(filepath.Join(input.Workspace.Path, "consumer.go"), []byte("package main\n\nvar consumerReady = true\n"), 0600); err != nil {
				t.Fatal(err)
			}
			evidence := batchEvidence(input)
			if planned.Command == "" {
				evidence.Commands = []string{consumerBuild}
			}
			d.business(id, workflow.ValidationResult{Binding: input.Binding, Status: "PASS", Development: evidence})
			d.drive()
			if ran := repairChecksRun(t, d); !slices.Equal(ran, want) {
				t.Fatalf("a later delivery made the repair run %q, want %q", ran, want)
			}
			if _, final := d.gateAction("quality"); final.Binding.BatchID != "" {
				t.Fatal("the later delivery did not reach the final gate")
			}
		})
	}
}
