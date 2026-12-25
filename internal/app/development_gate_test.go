package app

import (
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"testing"

	"formal-gates/internal/engine/definition"
	developmentplan "formal-gates/internal/engine/plan"
	"formal-gates/internal/engine/review"
	"formal-gates/internal/engine/vcs"
	"formal-gates/internal/engine/workflow"
	"formal-gates/internal/settings"
)

func passDevelopmentBatchGates(d *validationDriver) {
	d.t.Helper()
	var inputs = map[string]workflow.ValidationInput{}
	for id, input := range d.run.ValidationInputs {
		if input.Gate != nil && input.Binding.BatchID != "" {
			inputs[id] = input
		}
	}
	if len(inputs) == 0 {
		d.t.Fatal("expected separately issued ordinary batch gates")
	}
	for id, input := range inputs {
		if len(input.Gate.Batches) != 1 || input.Gate.Batches[0].ID != input.Binding.BatchID {
			d.t.Fatal("batch gate lost its exact original contribution contract")
		}
		d.business(id, workflow.ValidationResult{Binding: input.Binding, Status: "PASS"})
	}
	d.drive()
}

// A delivery batch's ordinary gate must pass before its dependent batch starts.
func TestDevelopmentGatePrecedesDependentBatch(t *testing.T) {
	requireEndToEnd(t)
	t.Parallel()
	p := commandPlan()
	consumer := commandPlan().Batches[0]
	consumer.ID = "consumer"
	consumer.Subtasks = []developmentplan.DevelopmentSubtask{{ID: "consumer-body", Description: "Consume the predecessor command contract"}}
	consumer.DependsOn = []string{p.Batches[0].ID}
	consumer.Artifacts = []string{"consumer.go"}
	p.Batches = append(p.Batches, consumer)
	d := nativeMasterDriver(t)
	passPreDevelopmentReviews(t, d, p)

	d.confirmRoute(routeDecisionForGates([]string{"quality"}))
	d.drive()
	for _, work := range d.run.RequirementWork {
		if d.run.DutyNames[work.Task] == "" {
			t.Fatal("work that a revision can select has no name", work.Task)
		}
	}
	id, in := planBatchAction(d, p.Batches[0].ID)
	if err := os.WriteFile(filepath.Join(in.Workspace.Path, "app.go"), []byte("package main\nfunc main() { println(\"ready\") }\n"), 0600); err != nil {
		t.Fatal(err)
	}
	d.business(id, workflow.ValidationResult{Binding: in.Binding, Status: "PASS", Development: batchEvidence(in)})
	d.drive()
	for _, input := range d.run.ValidationInputs {
		if input.Development != nil && input.Development.Batch.ID == consumer.ID {
			t.Fatal("dependent batch started before its predecessor's selected ordinary gate passed")
		}
	}
	d.reopen()
	d.drive()
	gate, input := d.gateAction("quality")
	d.business(gate, workflow.ValidationResult{Binding: input.Binding, Status: "PASS"})
	d.drive()
	_, next := planBatchAction(d, consumer.ID)
	if next.Development == nil {
		t.Fatal("passing the predecessor gate did not release the dependent batch")
	}
}

func TestDevelopmentGatesKeepQADesignParallelWithSerialWorkspaceUnits(t *testing.T) {
	requireEndToEnd(t)
	t.Parallel()
	p := commandPlan()
	independent := commandPlan().Batches[0]
	independent.ID = "independent"
	independent.Subtasks = []developmentplan.DevelopmentSubtask{{ID: "utility", Description: "Deliver the independent utility boundary"}}
	independent.Artifacts = []string{"independent.go"}
	consumer := independent
	consumer.ID, consumer.Artifacts = "consumer", []string{"consumer.go"}
	consumer.Subtasks = []developmentplan.DevelopmentSubtask{{ID: "consume", Description: "Consume the verified command boundary"}}
	consumer.DependsOn = []string{p.Batches[0].ID}
	p.Batches = append(p.Batches, independent, consumer)
	d := nativeMasterDriver(t)
	passPreDevelopmentReviews(t, d, p)

	d.confirmRoute(routeDecisionForGates([]string{"quality", "blackbox"}))
	d.drive()
	_, first := planBatchAction(d, "command")
	workspace := first.Workspace.ID
	completed := map[string]bool{}
	for step := range p.Batches {
		var action string
		var input workflow.ValidationInput
		for id, current := range d.run.ValidationInputs {
			if current.Development == nil {
				continue
			}
			if action != "" {
				t.Fatal("two developers can edit the shared workspace")
			}
			action, input = id, current
		}
		if action == "" || input.Workspace.ID != workspace {
			t.Fatal("serial delivery lost the shared workspace")
		}
		for _, dependency := range input.Development.Batch.DependsOn {
			if !completed[dependency] {
				t.Fatal("dependent delivery preceded its verified predecessor")
			}
		}
		d.action("engine.qa.design.v6")
		body := "package main\n"
		if input.Binding.BatchID == "command" {
			body += "func main() { println(\"ready\") }\n"
		}
		if err := os.WriteFile(filepath.Join(input.Workspace.Path, input.Development.Batch.Artifacts[0]), []byte(body), 0600); err != nil {
			t.Fatal(err)
		}
		d.business(action, workflow.ValidationResult{Binding: input.Binding, Status: "PASS", Development: batchEvidence(input)})
		d.drive()
		if step == len(p.Batches)-1 {
			completed[input.Binding.BatchID] = true
			if len(completed) != len(p.Batches) {
				t.Fatal("serial workspace omitted a delivery")
			}
			for _, pending := range d.run.ValidationInputs {
				if pending.Development != nil || pending.Handler == "engine.qa.execution.v4" {
					t.Fatal("unfinished QA design released a duplicate delivery or FINAL execution")
				}
			}
			d.action("engine.qa.design.v6")
			return
		}
		gateID, gate := d.gateAction("quality")
		if gate.Binding.BatchID != input.Binding.BatchID || gate.Binding.WorkspaceID == workspace || gate.Binding.Candidate == "" || len(gate.Gate.Batches) != 1 || gate.Gate.Batches[0].ID != input.Binding.BatchID {
			t.Fatal("ordinary gate lost its fixed candidate or exact unit contract")
		}
		for _, pending := range d.run.ValidationInputs {
			if pending.Development != nil {
				t.Fatal("shared workspace admitted another writer before the selected gate passed")
			}
			if pending.Handler == "engine.qa.execution.v4" {
				t.Fatal("FINAL QA execution was pulled into an intermediate delivery gate")
			}
		}
		d.action("engine.qa.design.v6")
		d.reopen()
		d.drive()
		_, restored := d.gateAction("quality")
		if restored.Binding != gate.Binding {
			t.Fatal("reopening changed the ordinary gate's fixed candidate")
		}
		if step < len(p.Batches)-1 {
			d.business(gateID, workflow.ValidationResult{Binding: gate.Binding, Status: "PASS"})
			d.drive()
			completed[input.Binding.BatchID] = true
		}
	}
}

func TestDevelopmentGateDeselectionReleasesTheDependencyAndReplays(t *testing.T) {
	requireEndToEnd(t)
	t.Parallel()
	p := commandPlan()
	consumer := commandPlan().Batches[0]
	consumer.ID = "consumer"
	consumer.Subtasks = []developmentplan.DevelopmentSubtask{{ID: "consume", Description: "Consume the command boundary"}}
	consumer.DependsOn, consumer.Artifacts = []string{"command"}, []string{"consumer.go"}
	p.Batches = append(p.Batches, consumer)
	d := nativeMasterDriver(t)
	passPreDevelopmentReviews(t, d, p)

	d.confirmRoute(routeDecisionForGates([]string{"quality"}))
	d.drive()
	id, input := planBatchAction(d, "command")
	if err := os.WriteFile(filepath.Join(input.Workspace.Path, "app.go"), []byte("package main\nfunc main() { println(\"ready\") }\n"), 0600); err != nil {
		t.Fatal(err)
	}
	d.business(id, workflow.ValidationResult{Binding: input.Binding, Status: "PASS", Development: batchEvidence(input)})
	d.drive()
	d.gateAction("quality")
	route := routeDecisionForGates([]string{})
	d.configureRoute(&route)
	d.drive()
	planBatchAction(d, "consumer")
	snapshot := driverState(t, d)
	history := len(snapshot.AppliedConfigurations)
	for _, batch := range d.run.FlowProgress.DevelopmentBatches {
		if batch.Gate == nil || batch.Gate.Status != "DISABLED" {
			t.Fatal("empty ordinary gate selection did not project a disabled batch gate")
		}
	}
	d.reopen()
	d.drive()
	d.drive()
	if got := len(driverState(t, d).AppliedConfigurations); got != history {
		t.Fatalf("repeat drive/reopen reapplied the same selected gates: %d -> %d", history, got)
	}
}

func TestSliceDevelopmentGatePrecedesItsDependentBatch(t *testing.T) {
	requireEndToEnd(t)
	t.Parallel()
	p := splitCommandPlan()
	consumer := p.Batches[0]
	consumer.ID, consumer.Artifacts = "consumer", []string{"consumer.go"}
	consumer.Subtasks = []developmentplan.DevelopmentSubtask{{ID: "consume", Description: "Consume the original slice command"}}
	consumer.DependsOn = []string{p.Batches[0].ID}
	p.Batches = append(p.Batches, consumer)
	master := nativeMasterDriver(t)
	passPreDevelopmentReviews(t, master, p)
	master.adoptPlan()
	master.drive()
	parent := driverState(t, master)
	f, err := testDependencies().Open(master.f.root, parent.SliceChildren["lane-core"])
	if err != nil {
		t.Fatal(err)
	}
	run, err := f.Show()
	if err != nil {
		t.Fatal(err)
	}
	child := &validationDriver{t: t, f: f, run: run, revision: master.revision, git: f.vcs}
	plan, err := parent.SliceDevelopmentPlan("lane-core")
	if err != nil {
		t.Fatal(err)
	}
	child.confirmSliceRoute(developmentplan.RouteDecision{Gates: []string{"quality"}, Selected: []string{"quality"}}, plan)
	child.drive()
	id, input := planBatchAction(child, "command")
	if err := os.WriteFile(filepath.Join(input.Workspace.Path, "app.go"), []byte("package main\nfunc main() { println(\"ready\") }\n"), 0600); err != nil {
		t.Fatal(err)
	}
	child.business(id, workflow.ValidationResult{Binding: input.Binding, Status: "PASS", Development: batchEvidence(input)})
	child.drive()
	for _, input := range child.run.ValidationInputs {
		if input.Development != nil && input.Binding.BatchID == "consumer" {
			t.Fatal("slice dependent batch bypassed its ordinary gate")
		}
	}
	child.reopen()
	child.drive()
	passDevelopmentBatchGates(child)
	planBatchAction(child, "consumer")
}

func TestDevelopmentGatesPreserveUnequalDiamondSourcesThroughFinalQA(t *testing.T) {
	requireEndToEnd(t)
	t.Parallel()
	p := commandPlan()
	p.Batches = nil
	for _, id := range []string{"a", "b", "c", "d", "e"} {
		batch := commandPlan().Batches[0]
		batch.ID = id
		batch.Subtasks = []developmentplan.DevelopmentSubtask{{ID: id + "-body", Description: "Implement the " + id + " command contribution"}}
		batch.Artifacts = []string{id + ".go"}
		switch id {
		case "b", "c":
			batch.DependsOn = []string{"a"}
		case "d":
			batch.DependsOn = []string{"c"}
		case "e":
			batch.DependsOn = []string{"b", "d"}
		}
		p.Batches = append(p.Batches, batch)
	}
	d := nativeMasterDriver(t)
	passPreDevelopmentReviews(t, d, p)

	d.confirmRoute(routeDecisionForGates([]string{"quality", "blackbox"}))
	d.drive()
	design, input := d.action("engine.qa.design.v6")
	manifest := simpleManifest(input)
	d.business(design, workflow.ValidationResult{Binding: input.Binding, Status: "PASS", Manifest: &manifest})
	d.drive()
	reviewer, input := d.action("engine.qa.review.rationale.v2")
	review := approvedReview(manifest)
	d.business(reviewer, workflow.ValidationResult{Binding: input.Binding, Status: "PASS", Review: &review})
	d.drive()
	results := map[string]string{}
	contents := map[string]string{}
	complete := func(batch string) workflow.ValidationInput {
		t.Helper()
		id, input := planBatchAction(d, batch)
		body := fmt.Sprintf("package main\nvar %sReady = true\n", batch)
		path := input.Development.Batch.Artifacts[0]
		if err := os.WriteFile(filepath.Join(input.Workspace.Path, path), []byte(body), 0600); err != nil {
			t.Fatal(err)
		}
		contents[path] = body
		d.business(id, workflow.ValidationResult{Binding: input.Binding, Status: "PASS", Development: batchEvidence(input)})
		d.drive()
		results[id] = driverState(t, d).Results[id].Digest
		return input
	}
	gate := func(batch string) (string, workflow.ValidationInput) {
		t.Helper()
		for id, input := range d.run.ValidationInputs {
			if input.Gate != nil && input.Binding.BatchID == batch {
				if len(input.Gate.Batches) != 1 || input.Gate.Batches[0].ID != batch || input.Gate.Candidate.Identity != input.Binding.Candidate {
					t.Fatal("batch gate lost its exact contribution or immutable candidate")
				}
				return id, input
			}
		}
		t.Fatalf("missing gate for completed batch %s", batch)
		return "", workflow.ValidationInput{}
	}
	pass := func(batch string) {
		t.Helper()
		id, input := gate(batch)
		d.business(id, workflow.ValidationResult{Binding: input.Binding, Status: "PASS"})
		d.drive()
	}
	joinPending := func() {
		t.Helper()
		for _, binding := range driverState(t, d).DispatchBindings {
			if binding.Task.Step == "development.worker" && binding.BatchID == "e" {
				t.Fatal("the join started before both predecessor batch gates passed")
			}
		}
		for _, input := range d.run.ValidationInputs {
			if input.Handler == "engine.qa.execution.v4" {
				t.Fatal("FINAL QA execution started before the full diamond delivery")
			}
		}
	}
	complete("a")
	pass("a")
	// The run's one development workspace admits one writer until its gate
	// passed, so the short and long branches are delivered serially (dogfood 27).
	branches := map[string]workflow.ValidationInput{}
	previous := ""
	for range 3 {
		batch := ""
		for _, input := range d.run.ValidationInputs {
			if input.Development != nil {
				if batch != "" {
					t.Fatal("two branches edit the shared development workspace")
				}
				batch = input.Development.Batch.ID
			}
		}
		if batch == "" || batch == "e" || branches[batch].Development != nil {
			t.Fatalf("no outstanding branch was released before the join: %q", batch)
		}
		branches[batch] = complete(batch)
		joinPending()
		id, before := gate(batch)
		if before.Binding.Candidate == previous {
			t.Fatal("a branch gate reused a candidate frozen before its edit")
		}
		previous = before.Binding.Candidate
		d.reopen()
		d.drive()
		joinPending()
		current, issued := driverState(t, d).WorkerInput(id, d.f.definition)
		if !issued || current.Validation == nil || current.Validation.Binding != before.Binding {
			t.Fatal("an unfinished branch gate lost its original candidate across reopen")
		}
		pass(batch)
	}
	_, joined := planBatchAction(d, "e")
	if len(joined.Development.Dependencies) != 2 || joined.Development.Dependencies["b"].Validation.Binding != branches["b"].Binding || joined.Development.Dependencies["d"].Validation.Binding != branches["d"].Binding {
		t.Fatal("the two-input join did not receive both original predecessor results")
	}
	complete("e")
	qa, qaInput := d.action("engine.qa.execution.v4")
	finalGate, finalInput := d.gateAction("quality")
	if finalInput.Binding.BatchID != "" || len(finalInput.Gate.Batches) != 0 || len(d.run.Validation.Waves[len(d.run.Validation.Waves)-1].SourceTasks) != len(p.Batches) {
		t.Fatal("final whole-project validation lost its full responsibility or original diamond sources")
	}
	if len(qaInput.ExecutionFacts) < 2 {
		t.Fatal("final QA did not execute the native approved valid/invalid input operations")
	}
	d.business(qa, mainlineResult(qaInput))
	d.business(finalGate, workflow.ValidationResult{Binding: finalInput.Binding, Status: "PASS"})
	d.drive()
	d.reopen()
	d.drive()
	state := driverState(t, d)
	if !state.FinalValidationComplete(d.f.definition) {
		t.Fatal("the fully gated diamond did not reach complete final QA and whole-project validation")
	}
	for action, digest := range results {
		if state.Results[action].Digest != digest {
			t.Fatal("a later branch, gate or reopening rewrote an original developer result")
		}
	}
	for path, want := range contents {
		actual, err := (vcs.ExecRunner{}).RunRaw(d.f.root, "git", nil, "show", state.Validation.Candidate.Identity+":"+path)
		if err != nil || string(actual) != want {
			t.Fatalf("final immutable candidate lost %s: %q, %v", path, actual, err)
		}
	}
	if !slices.Contains(state.SelectedGates, "quality") || !slices.Contains(state.SelectedGates, "blackbox") {
		t.Fatal("a branch gate changed the shared configuration selection")
	}
}

// Configuration changes preserve a repaired batch duty independently of the
// frozen FINAL QA design and the later dependent delivery.
func TestRepairedDevelopmentGateKeepsItsResponsibilityAcrossConfiguration(t *testing.T) {
	requireEndToEnd(t)
	t.Parallel()
	for _, change := range []string{"unchanged", "add", "remove", "empty", "disabled", "restore"} {
		t.Run(change, func(t *testing.T) {
			t.Parallel()
			selected := []string{"quality", "blackbox"}
			if change == "remove" {
				selected = append(selected, "security")
			}
			d := repairedDevelopmentGateDriver(t, selected)
			before := d.run.Validation.Waves[len(d.run.Validation.Waves)-1]
			candidate := *d.run.Validation.Candidate
			if len(before.CheckpointTasks) != 1 || before.Status != "COLLECTING" {
				t.Fatal("fixture did not reach the repaired original batch gate")
			}
			switch change {
			case "add":
				selected = append(selected, "security")
			case "remove":
				selected = []string{"quality", "blackbox"}
			case "empty":
				selected = []string{"blackbox"}
			case "disabled":
				home, err := os.UserHomeDir()
				if err != nil {
					t.Fatal(err)
				}
				if _, err := settings.EditConfiguration(d.f.root, home, "project", driverState(t, d).ConfigurationName(), nil, func(value *settings.Configuration) error {
					value.FlowSelection = &settings.FlowSelection{Disabled: []string{"gate"}}
					return nil
				}); err != nil {
					t.Fatal(err)
				}
			}
			if change == "restore" {
				for _, selection := range [][]string{{"quality", "security", "blackbox"}, {"quality", "blackbox"}, {"quality", "security", "blackbox"}, {"quality", "blackbox"}} {
					t.Logf("restore batch route %v", selection)
					route := routeDecisionForGates(selection)
					d.configureRoute(&route)
					d.drive()
					d.reopen()
					d.drive()
				}
				t.Log("restored batch routes")
			} else if change != "unchanged" {
				route := routeDecisionForGates(selected)
				d.configureRoute(&route)
			}
			d.drive()
			d.reopen()
			d.drive()
			wave := d.run.Validation.Waves[len(d.run.Validation.Waves)-1]
			waveIDs := map[string]bool{}
			for _, original := range d.run.Validation.Waves {
				if waveIDs[original.ID] {
					t.Errorf("new validation responsibility reused a retired wave identity: %s", original.ID)
				}
				waveIDs[original.ID] = true
			}
			for _, target := range wave.Targets {
				if target.Kind == "QA" {
					t.Error("configuration promoted a repaired batch obligation to FINAL QA before consumer development")
				}
			}
			if change != "empty" && change != "disabled" {
				if !slices.Equal(wave.CheckpointTasks, before.CheckpointTasks) || wave.Candidate != candidate {
					t.Error("configuration lost the original batch tasks or repaired native candidate")
				}
				gates := 0
				for _, input := range d.run.ValidationInputs {
					if input.Gate == nil {
						continue
					}
					gates++
					if input.Binding.BatchID != "command" || len(input.Gate.Batches) != 1 || input.Gate.Batches[0].ID != "command" || input.Gate.Candidate != candidate {
						t.Error("rebound ordinary gate lost its original command contribution contract")
					}
				}
				want := 1
				if change == "add" {
					want = 2
				}
				if gates != want {
					t.Errorf("ordinary gate selection = %d, want %d", gates, want)
				}
				if t.Failed() {
					return
				}
				passDevelopmentBatchGates(d)
			}
			_, consumer := planBatchAction(d, "consumer")
			body, err := os.ReadFile(filepath.Join(consumer.Workspace.Path, "app.go"))
			if err != nil || string(body) != "package main\nfunc main() { println(\"corrected\") }\n" {
				t.Fatalf("dependent development did not receive the repaired command: %q, %v", body, err)
			}
			history := len(driverState(t, d).AppliedConfigurations)
			d.reopen()
			d.drive()
			d.drive()
			if len(driverState(t, d).AppliedConfigurations) != history {
				t.Fatal("reopening a stable configuration reapplied its history")
			}
			if change == "restore" {
				t.Log("complete consumer after restored batch gates")
				id, input := planBatchAction(d, "consumer")
				if err := os.WriteFile(filepath.Join(input.Workspace.Path, "consumer.go"), []byte("package main\nvar consumerReady = true\n"), 0600); err != nil {
					t.Fatal(err)
				}
				d.business(id, workflow.ValidationResult{Binding: input.Binding, Status: "PASS", Development: batchEvidence(input)})
				d.drive()
				t.Log("consumer complete; restore final route")
				for _, selection := range [][]string{{"quality", "security", "blackbox"}, {"quality", "blackbox"}} {
					t.Logf("restore final route %v", selection)
					route := routeDecisionForGates(selection)
					d.configureRoute(&route)
					d.drive()
					d.reopen()
					d.drive()
				}
				t.Log("restored final routes")
				gate, gateInput := d.gateAction("quality")
				if gateInput.Binding.BatchID != "" || len(gateInput.Gate.Batches) != 0 {
					t.Fatal("restoring the final route changed its whole-project gate into a batch gate")
				}
				final := d.run.Validation.Waves[len(d.run.Validation.Waves)-1]
				for _, target := range final.Targets {
					if target.Kind == "QA" && len(target.RequiredCases) == 0 && final.Scope == "AFFECTED" {
						d.recordExecutionScope(target.Mode, "normal", "invalid")
						d.drive()
					}
				}
				qa, qaInput := d.action("engine.qa.execution.v4")
				d.business(gate, workflow.ValidationResult{Binding: gateInput.Binding, Status: "PASS"})
				d.business(qa, mainlineResult(qaInput))
				d.drive()
				d.reopen()
				d.drive()
				if !driverState(t, d).FinalValidationComplete(d.f.definition) {
					t.Fatal("restored batch and final routes did not complete their original QA and gate duties")
				}
			}
		})
	}
}

func repairedDevelopmentGateDriver(t *testing.T, selected []string) *validationDriver {
	t.Helper()
	d := failedDevelopmentGateDriver(t, selected)
	repairDevelopmentGate(d, correctedCommand)
	return d
}

// failedDevelopmentGateDriver stops at the repair of the first batch.
func failedDevelopmentGateDriver(t *testing.T, selected []string, configure ...func(*developmentplan.GranularityReview)) *validationDriver {
	t.Helper()
	p := commandPlan()
	consumer := commandPlan().Batches[0]
	consumer.ID, consumer.Artifacts = "consumer", []string{"consumer.go"}
	consumer.Subtasks = []developmentplan.DevelopmentSubtask{{ID: "consume", Description: "Consume the corrected command contract"}}
	consumer.DependsOn = []string{"command"}
	p.Batches = append(p.Batches, consumer)
	for _, change := range configure {
		change(p)
	}
	d := nativeMasterDriver(t)
	passPreDevelopmentReviews(t, d, p)

	d.confirmRoute(routeDecisionForGates(selected))
	d.drive()
	design, input := d.action("engine.qa.design.v6")
	manifest := simpleManifest(input)
	d.business(design, workflow.ValidationResult{Binding: input.Binding, Status: "PASS", Manifest: &manifest})
	d.drive()
	reviewer, input := d.action("engine.qa.review.rationale.v2")
	reviewResult := approvedReview(manifest)
	d.business(reviewer, workflow.ValidationResult{Binding: input.Binding, Status: "PASS", Review: &reviewResult})
	d.drive()
	id, input := planBatchAction(d, "command")
	if err := os.WriteFile(filepath.Join(input.Workspace.Path, "app.go"), []byte("package main\nfunc main() { println(\"incorrect\") }\n"), 0600); err != nil {
		t.Fatal(err)
	}
	d.business(id, workflow.ValidationResult{Binding: input.Binding, Status: "PASS", Development: batchEvidence(input)})
	d.drive()
	for id, input := range d.run.ValidationInputs {
		if input.Gate != nil && input.Gate.Gate != "quality" {
			d.business(id, workflow.ValidationResult{Binding: input.Binding, Status: "PASS"})
		}
	}
	failDevelopmentGate(d, "quality", "P1")
	return d
}

// failDevelopmentGate has a gate report the incorrect output of the first
// batch, which starts its repair.
func failDevelopmentGate(d *validationDriver, gate, severity string) {
	d.t.Helper()
	confirmDevelopmentGateFailure(d, gate, severity)
	d.drive()
}

// confirmDevelopmentGateFailure records the failure and its confirmed finding,
// which calls for the repair that the next drive prepares.
func confirmDevelopmentGateFailure(d *validationDriver, gate, severity string) {
	d.t.Helper()
	action, input := d.gateAction(gate)
	d.business(action, workflow.ValidationResult{Binding: input.Binding, Status: "FAIL", Findings: []review.Finding{{Severity: severity, SeverityRationale: "The supported command emits the wrong required output", Requirement: "AC-001", NormalPath: "app run valid", ActualError: "incorrect output", DeferralImpact: "command contract unusable", Locations: []string{"app.go:2"}, Message: "The public command emits incorrect output"}}})
	d.drive()
	wave := d.run.Validation.Waves[len(d.run.Validation.Waves)-1]
	var finding string
	for id, item := range d.run.Validation.Findings {
		if item.WaveID == wave.ID {
			finding = id
		}
	}
	resolution := workflow.FindingResolution{FindingID: finding, Decision: "NEW", RootCause: "wrong output literal", Severity: severity, Reason: "Observed the command's incorrect output"}
	adjudicate := workflow.Event{ID: d.eventID(), Kind: workflow.KindOperatorObservation, Observation: &workflow.OperatorObservationPayload{Subject: wave.ID, Validation: &workflow.ValidationObservation{Kind: "ADJUDICATE", Findings: []workflow.FindingResolution{resolution}}}}
	accepted, run, _, err := d.f.submit(d.bindAdjudication(adjudicate), "", false)
	if err != nil || accepted.Status != "ACCEPTED" {
		d.t.Fatal("finding adjudication was not accepted", accepted, err)
	}
	d.run = run
}

func repairDevelopmentGate(d *validationDriver, body string) {
	d.t.Helper()
	repair, input := d.action("engine.repair.v7")
	if err := os.WriteFile(filepath.Join(input.Workspace.Path, "app.go"), []byte(body), 0600); err != nil {
		d.t.Fatal(err)
	}
	d.business(repair, workflow.ValidationResult{Binding: input.Binding, Status: "PASS", Development: &workflow.DevelopmentEvidence{Paths: []string{"app.go"}, Summary: "Correct the supported command output"}})
	d.drive()
}

// A completed repair keeps its source when its node is disabled or restored;
// the original delivery gate still owns whether its consumer may proceed.
func TestRepairedDevelopmentWorkspaceFollowsCurrentRepairNode(t *testing.T) {
	requireEndToEnd(t)
	t.Parallel()
	d := repairedDevelopmentGateDriver(t, []string{"quality", "blackbox"})
	assertConsumerPending := func() {
		t.Helper()
		for _, input := range d.run.ValidationInputs {
			if input.Development != nil && input.Development.Batch.ID == "consumer" {
				t.Fatal("consumer bypassed the repaired delivery's unfinished gate")
			}
		}
	}
	setRepair := func(enabled bool) {
		t.Helper()
		home, err := os.UserHomeDir()
		if err != nil {
			t.Fatal(err)
		}
		_, err = settings.EditConfiguration(d.f.root, home, "project", driverState(t, d).ConfigurationName(), nil, func(value *settings.Configuration) error {
			if value.FlowSelection == nil {
				value.FlowSelection = &settings.FlowSelection{}
			}
			value.FlowSelection.Disabled = slices.DeleteFunc(value.FlowSelection.Disabled, func(id string) bool { return id == "repair" })
			if !enabled {
				value.FlowSelection.Disabled = append(value.FlowSelection.Disabled, "repair")
			}
			return nil
		})
		if err != nil {
			t.Fatal(err)
		}
		d.reopen()
		d.drive()
	}
	assertConsumerPending()
	setRepair(false)
	assertConsumerPending()
	passDevelopmentBatchGates(d)
	first, input := planBatchAction(d, "consumer")
	body, err := os.ReadFile(filepath.Join(input.Workspace.Path, "app.go"))
	if err != nil || string(body) != "package main\nfunc main() { println(\"corrected\") }\n" {
		t.Fatal("disabled repair node lost the completed repair source", err)
	}
	setRepair(true)
	d.reopen()
	d.drive()
	d.drive()
	current, restored := planBatchAction(d, "consumer")
	if current != first || restored.Binding != input.Binding {
		t.Fatal("restoring the repair node changed the already issued consumer")
	}
	for _, pending := range d.run.ValidationInputs {
		if pending.Handler == definition.HandlerRepair {
			t.Fatal("restoring the repair node recreated its completed obligation")
		}
	}
}
