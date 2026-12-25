package app

import (
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"

	developmentplan "formal-gates/internal/engine/plan"
	"formal-gates/internal/engine/review"
	"formal-gates/internal/engine/workflow"
	"formal-gates/internal/host"
)

// reviseRequirement adopts the edited document in the user's window, with the
// dispositions the program derives.
func reviseRequirement(t *testing.T, d *validationDriver, document, classification string) *workflow.RequirementDecisionPackage {
	t.Helper()
	writeDocument(t, d, document)
	candidate, err := d.f.PrepareControl(revisionInput(classification))
	if err != nil {
		t.Fatal(err)
	}
	if _, d.run, err = d.f.SubmitUserControl(host.Call{}, candidate, func(any) error { return nil }); err != nil {
		t.Fatal(err)
	}
	d.revision = driverState(t, d).RequirementRevision()
	return candidate.Event.Request.Package
}

// finishedWork signs the completed result of an execution, so the scenario
// chooses when it is delivered.
func finishedWork(t *testing.T, d *validationDriver, action string, result workflow.ValidationResult) func() string {
	t.Helper()
	event := d.businessEvent(action, result)
	event.ID = d.eventID()
	operation, err := fixtureExecution(t, d.f, action)
	if err != nil {
		t.Fatal(err)
	}
	event.Result.Execution = operation.Ref
	ended := fixtureExecutionFact(t, d.f, operation, workflow.ExecutionEnded, workflow.ExecutionCompleted, string(d.eventID()))
	return func() string {
		t.Helper()
		accepted, run, _, err := d.f.submit(event, "", false, *ended.Execution)
		if err != nil {
			t.Fatal(err)
		}
		d.run = run
		return accepted.Status
	}
}

// checkNoFailure requires that a requirement change left no failure behind and
// asked the user nothing about retries.
func checkNoFailure(t *testing.T, d *validationDriver) {
	t.Helper()
	state := driverState(t, d)
	if len(state.RejectedResults) != 0 {
		t.Fatal("a requirement change rejected a result", state.RejectedResults)
	}
	for _, attempt := range state.Attempts {
		if attempt.BusinessFailures != 0 {
			t.Fatal("a requirement change counted a failure", attempt.ActionID, attempt.BusinessFailures)
		}
	}
	for _, ask := range d.run.PendingAsks {
		if ask.Control == workflow.ControlValidation || ask.Control == workflow.ControlRecovery {
			t.Fatal("a requirement change asked the user to settle a failure", ask)
		}
	}
}

// A requirement change that alters the points a case design covers replaces
// the design that has no accepted result yet, whether it is still running or
// already returned. One that only rewords them carries the design.
func TestRequirementChangeSettlesFirstCaseDesign(t *testing.T) {
	t.Parallel()
	for _, returned := range []bool{false, true} {
		for _, classification := range []string{workflow.RequirementClassificationChanged, workflow.RequirementClassificationPreserved} {
			t.Run(map[bool]string{false: "running", true: "returned"}[returned]+"/"+classification, func(t *testing.T) {
				t.Parallel()
				d := newValidationDriver(t, "blackbox", "quality")
				design, input := d.action("engine.qa.design.v6")
				manifest := simpleManifest(input)
				deliver := finishedWork(t, d, design, workflow.ValidationResult{Binding: input.Binding, Status: "PASS", Manifest: &manifest})
				if returned {
					openRevision(t, displayedDecision{validationDriver: d})
					if status := deliver(); status != "QUARANTINED" {
						t.Fatal("the returned design was not held for the revision", status)
					}
				}
				reviseRequirement(t, d, changedDocument(), classification)
				if !returned {
					deliver()
				}
				state := driverState(t, d)
				set := state.Validation.Sets["BLACKBOX"]
				if classification == workflow.RequirementClassificationPreserved {
					if set == nil || set.DesignTask != input.Binding.Task || set.Manifest.Points[0].ObservableBehavior != "正常输入成功，错误输入退出码非零。" {
						t.Fatal("a reworded requirement did not carry the returned design", set)
					}
					checkNoFailure(t, d)
					return
				}
				if _, retired := state.ObsoleteActions[design]; !retired || set != nil {
					t.Fatal("a design of the previous requirement stands for the changed one", retired, set)
				}
				refreshValidationPlan(d, commandPlan())
				d.drive()
				fresh, current := d.action("engine.qa.design.v6")
				if fresh == design || current.Manifest.Points[0].ObservableBehavior != "正常输入成功，错误输入退出码非零。" {
					t.Fatal("the design was not issued again for the changed requirement", fresh, current.Manifest.Points)
				}
				checkNoFailure(t, d)
			})
		}
	}
}

// A review that is still reading the previous requirement cannot conclude on
// the changed one.
func TestRequirementChangeReplacesRunningReview(t *testing.T) {
	t.Parallel()
	for _, action := range []review.Action{review.ProductReview, review.StartReadiness} {
		t.Run(string(action), func(t *testing.T) {
			t.Parallel()
			d := startValidationDriver(t, nil)
			if action == review.StartReadiness {
				submitPreDevelopmentReview(t, d, nil, review.ProductReview)
				d.drive()
			}
			running := func() string {
				for id, pending := range d.run.PendingActions {
					if pending.ReviewSeries == action {
						return id
					}
				}
				return ""
			}
			original := running()
			d.receipt(original)
			reviseRequirement(t, d, changedDocument(), workflow.RequirementClassificationChanged)
			if _, retired := driverState(t, d).ObsoleteActions[original]; !retired {
				t.Fatal("the review of the previous requirement still stands")
			}
			d.completeWorkerTerminations()
			d.drive()
			if fresh := running(); fresh == "" || fresh == original {
				t.Fatal("the changed requirement was not reviewed again", fresh)
			}
			checkNoFailure(t, d)
		})
	}
}

// Adding an acceptance point changes what a running gate has to judge, so the
// gate is issued again instead of failing on the new list.
func TestRequirementChangeReplacesRunningGateOfAddedPoint(t *testing.T) {
	t.Parallel()
	for _, returned := range []bool{false, true} {
		t.Run(map[bool]string{false: "running", true: "returned"}[returned], func(t *testing.T) {
			t.Parallel()
			d := newValidationDriver(t, "blackbox", "quality")
			d.reviewReady()
			gate, input := d.gateAction("quality")
			deliver := finishedWork(t, d, gate, workflow.ValidationResult{Binding: input.Binding, Status: "PASS"})
			if returned {
				openRevision(t, displayedDecision{validationDriver: d})
				deliver()
			}
			reviseRequirement(t, d, strings.Replace(validationDocument, "错误输入拒绝。\n", "错误输入拒绝。\n- AC-002：空输入退出码为 2。\n", 1), workflow.RequirementClassificationChanged)
			if !returned {
				deliver()
			}
			checkNoFailure(t, d)
			if _, accepted := driverState(t, d).Results[gate]; accepted {
				t.Fatal("a gate of the previous requirement stands for the changed one")
			}
		})
	}
}

// A requirement that is only reworded keeps every passed case set and the gate
// that is judging it. Both read the reworded points from then on.
func TestRewordedRequirementKeepsPassedCasesAndRunningGate(t *testing.T) {
	t.Parallel()
	d := newValidationDriver(t, "blackbox", "quality")
	d.reviewReady()
	gate, input := d.gateAction("quality")
	deliver := finishedWork(t, d, gate, workflow.ValidationResult{Binding: input.Binding, Status: "PASS"})
	passed := driverState(t, d).Validation.Sets["BLACKBOX"]
	reviseRequirement(t, d, changedDocument(), workflow.RequirementClassificationPreserved)
	if status := deliver(); status != "ACCEPTED" {
		t.Fatal("the gate of a reworded requirement was not admitted", status)
	}
	set := driverState(t, d).Validation.Sets["BLACKBOX"]
	if passed.Status != "FROZEN" || set.Status != "FROZEN" || set.DesignTask != passed.DesignTask || !reflect.DeepEqual(set.Manifest.Cases, passed.Manifest.Cases) {
		t.Fatal("a reworded requirement reopened passed cases", set.Status, set.DesignTask)
	}
	if set.Manifest.Points[0].ObservableBehavior != "正常输入成功，错误输入退出码非零。" {
		t.Fatal("the passed cases kept the previous wording", set.Manifest.Points)
	}
	checkNoFailure(t, d)
}

// A changed point redoes the batch that delivers it and the final gate, which
// judges every point. A completed batch of other points keeps its delivery and
// its passed gate.
func TestRequirementChangeKeepsBatchesOfOtherPoints(t *testing.T) {
	requireEndToEnd(t)
	t.Parallel()
	root := t.TempDir()
	d := startValidationDriverAtVCS(t, root, fixtureProvider, nil, snapshotRepoCommits(t, root)[0], nil)
	separate := strings.Replace(validationDocument, "- AC-001：正常输入成功，错误输入拒绝。", "- AC-001：正常输入成功。\n- AC-002：错误输入拒绝。", 1)
	reviseRequirement(t, d, separate, workflow.RequirementClassificationChanged)
	d.completeWorkerTerminations()
	d.drive()
	plan := commandPlan()
	accept, reject := plan.Batches[0], plan.Batches[0]
	accept.ID, accept.RequirementPoints, accept.Artifacts = "accept", []string{"AC-001"}, []string{"accept.go"}
	accept.Subtasks = []developmentplan.DevelopmentSubtask{{ID: "accept-input", Description: "Accept valid input"}}
	reject.ID, reject.RequirementPoints, reject.Artifacts = "reject", []string{"AC-002"}, []string{"reject.go"}
	reject.Subtasks = []developmentplan.DevelopmentSubtask{{ID: "reject-input", Description: "Reject invalid input"}}
	plan.Batches = []developmentplan.DevelopmentBatch{accept, reject}
	passPreDevelopmentReviews(t, d, plan)
	d.confirmRoute(routeDecisionForGates([]string{"quality"}))
	d.drive()
	developed, gates := map[string]string{}, map[string]string{}
	for range plan.Batches {
		action, input := d.action("engine.development.batch.v6")
		batch := input.Development.Batch
		if err := os.WriteFile(filepath.Join(input.Workspace.Path, batch.Artifacts[0]), []byte("package main\n// "+batch.ID+"\n"), 0600); err != nil {
			t.Fatal(err)
		}
		d.business(action, workflow.ValidationResult{Binding: input.Binding, Status: "PASS", Development: batchEvidence(input)})
		developed[batch.ID] = action
		d.drive()
		gates[batch.ID], _ = d.action("engine.gate.v3")
		if batch.ID == "accept" {
			passDevelopmentBatchGates(d)
		}
	}

	reviseRequirement(t, d, strings.Replace(separate, "错误输入拒绝。", "错误输入退出码为 2。", 1), workflow.RequirementClassificationChanged)
	state := driverState(t, d)
	for batch, redone := range map[string]bool{"accept": false, "reject": true} {
		for name, action := range map[string]string{"delivery": developed[batch], "gate": gates[batch]} {
			if _, retired := state.ObsoleteActions[action]; action == "" || retired != redone {
				t.Fatalf("%s of batch %s: retired=%t, want %t", name, batch, retired, redone)
			}
		}
	}
	checkNoFailure(t, d)
}

// The requirement names the files development writes. They are development's
// outputs: a revision keeps the version confirmed before development started,
// shows none of the unfinished work, and stays the same decision while the
// developer keeps writing.
func TestRequirementRevisionLeavesDevelopmentOutputsOut(t *testing.T) {
	t.Parallel()
	for _, opened := range []bool{false, true} {
		t.Run(map[bool]string{false: "complete revision", true: "open revision"}[opened], func(t *testing.T) {
			t.Parallel()
			d := startValidationDriver(t, nil)
			write := func(name, content string) {
				t.Helper()
				if err := os.WriteFile(filepath.Join(d.f.root, name), []byte(content), 0600); err != nil {
					t.Fatal(err)
				}
			}
			named := func(document string) string {
				return document + "\n## 方案\n修改 `app.go`，新增 `helper.go`，遵守 `policy.md`。\n"
			}
			write("app.go", "package command\n")
			write("policy.md", "原约定\n")
			reviseRequirement(t, d, named(validationDocument), workflow.RequirementClassificationPreserved)
			plan := commandPlan()
			plan.Batches[0].Artifacts = []string{"app.go", "helper.go"}
			passPreDevelopmentReviews(t, d, plan)
			d.confirmRoute(routeDecisionForGates([]string{"quality"}))
			d.drive()
			developer, _ := d.action("engine.development.batch.v6")
			confirmed := driverState(t, d).CurrentIntakeConfirmation()

			write("app.go", "package command\n// 半成品\n")
			write("helper.go", "package command\n// 半成品\n")
			if opened {
				openRevision(t, displayedDecision{validationDriver: d})
			}
			write("policy.md", "新约定\n")
			writeDocument(t, d, strings.Replace(named(validationDocument), "修改 `app.go`", "只修改 `app.go`", 1))
			shown := showDecision(t, displayedDecision{validationDriver: d}, revisionInput(workflow.RequirementClassificationPreserved))
			var changed []string
			for _, change := range shown.candidate.ReviewDelta {
				changed = append(changed, change.Path)
			}
			if !slices.Equal(changed, []string{"policy.md", "requirements.md"}) {
				t.Fatal("the revision shows unfinished development", changed)
			}
			if err := inUserWindow(shown, func() {
				write("app.go", "package command\n// 继续开发\n")
				write("helper.go", "package command\n// 继续开发\n")
			}); err != nil {
				t.Fatal("the developer's own writing sent the same revision back to the user", err)
			}
			state := driverState(t, d)
			receipt := state.CurrentIntakeConfirmation()
			revision := func(receipt *IntakeConfirmationReceipt, path string) string {
				for _, artifact := range receipt.Artifacts {
					if artifact.Path == path {
						return artifact.Revision
					}
				}
				return ""
			}
			if receipt.Digest == confirmed.Digest || revision(receipt, "app.go") != revision(confirmed, "app.go") || revision(receipt, "app.go") == "" || revision(receipt, "helper.go") != "" || revision(receipt, "policy.md") == revision(confirmed, "policy.md") {
				t.Fatal("the revision confirmed something else than its business materials", receipt.Artifacts)
			}
			input, _ := state.WorkerInput(developer, d.f.definition)
			materials, err := d.f.confirmedWorkerMaterials(state, input)
			if err != nil || !slices.ContainsFunc(materials, func(material workflow.IntakeMaterial) bool {
				return material.Path == "app.go" && material.Content == "package command\n"
			}) {
				t.Fatal("the running developer lost its confirmed materials", materials, err)
			}
		})
	}
}
