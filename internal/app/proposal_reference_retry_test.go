package app

import (
	"encoding/json"
	"os"
	"reflect"
	"strings"
	"testing"

	developmentplan "formal-gates/internal/engine/plan"
	"formal-gates/internal/engine/review"
	"formal-gates/internal/engine/worker"
	"formal-gates/internal/engine/workflow"
)

func TestUnresolvedProposalRetryPreservesOriginalContracts(t *testing.T) {
	t.Parallel()
	for _, scenario := range []struct {
		name                                              string
		previous, format, checkpoint, declared, preparing bool
	}{
		{name: "first-dependency"},
		{name: "preparation-dependency-format", preparing: true, format: true},
		{name: "preparation-previous-dependency", preparing: true, previous: true, declared: true},
		{name: "preparation-checkpoint-note-only", preparing: true, checkpoint: true},
		{name: "dependency-uncorrected"},
		{name: "dependency-note-only"},
		{name: "checkpoint-note-only", checkpoint: true},
		{name: "dependency-unannounced"},
		{name: "previous-dependency-format", previous: true, format: true},
		{name: "first-checkpoint-format", format: true, checkpoint: true},
		{name: "previous-checkpoint", previous: true, checkpoint: true},
		{name: "declared-dependency-format", previous: true, format: true, declared: true},
		{name: "declared-checkpoint", previous: true, checkpoint: true, declared: true},
	} {
		t.Run(scenario.name, func(t *testing.T) {
			var d *validationDriver
			if scenario.preparing {
				root := t.TempDir()
				configureFlowNodes(t, root, "product-review", "start-readiness")
				d = startValidationDriverAt(t, root, fixtureProvider, nil)
				d.drive()
			} else {
				d = startValidationDriver(t, nil)
			}
			if scenario.previous {
				if scenario.preparing {
					run, err := d.f.Drive()
					if err != nil {
						t.Fatal(err)
					}
					d.run = run
					action, input := d.action("engine.development.plan.v1")
					d.business(action, workflow.ValidationResult{Binding: input.Binding, Status: "PASS", GranularityReview: commandPlan()})
				} else {
					passPreDevelopmentReviews(t, d, commandPlan())
				}
				confirmValidationDocument(d, "", nil, validationDocument+"\n", true)
				d.drive()
			} else if !scenario.preparing {
				passPreDevelopmentReviews(t, d, commandPlan(), review.ProductReview)
			}
			current := func() (string, workflow.WorkerInput) {
				state := driverState(t, d)
				for id, pending := range state.PendingActions() {
					if pending.ReviewSeries == review.StartReadiness || scenario.preparing && pending.Task.Step == "development.plan" {
						input, ok := state.WorkerInput(id, d.f.definition)
						if !ok {
							t.Fatal("missing signed input")
						}
						return id, input
					}
				}
				t.Fatal("missing plan duty", state.FlowSelection, state.PendingActions(), state.RouteConfirmationDue(d.f.definition), d.run.Next)
				return "", workflow.WorkerInput{}
			}
			rawBody := func(value string) []byte {
				if scenario.preparing {
					value = strings.Replace(value, `"findings":[],`, "", 1)
				}
				return []byte(value)
			}

			id, _ := current()
			initialAction := id
			batch := `{"subtasks":[{"description":"implement public entry"}],"dod":[{"description":"public entry works"}],"deliverable":"original rejected proposal","publicEntry":"./app","newArtifacts":["app.go"],"interfaces":"public","stateBoundary":"run","risk":"local","rollback":"revert","recovery":"resume","handoff":"complete","contextCost":"one duty","executionRequirements":["NATIVE_COMMAND"],"checks":[{"goal":"build","purpose":"FULL_BUILD"}]}`
			cause := "batches 第 1 项.dependsOn：2 超出可选范围 1–1"
			if scenario.previous {
				cause = "batches 第 1 项（原编号 1）.dependsOn：2 超出可选范围 1–1"
				batch = `{"reuse":1}`
				if scenario.declared {
					batch = `{"reuse":1,"risk":"changed public entry risk","reason":"The current material changes this unit public entry"}`
				}
			}
			proposal := `{ "reason": "original proposal", "batches": [` + batch + `], "verificationTier":"FINAL" }`
			if scenario.checkpoint {
				proposal = strings.Replace(proposal, `"verificationTier":"FINAL"`, `"verificationTier":"CHECKPOINT","checkpointGroups":[[1],[2]],"checkpointReason":"verify delivery"`, 1)
				cause = "checkpointGroups 第 2 项：2 超出可选范围 1–1"
			} else {
				proposal = strings.Replace(proposal, `"batches": [`+batch, `"batches": [`+strings.TrimSuffix(batch, "}")+`,"dependsOn":[2]}`, 1)
			}
			raw := rawBody(`{"findings":[],"granularityReview":` + proposal + `}`)
			submit := func(id string, raw []byte) (workflow.Acceptance, error) {
				if scenario.preparing {
					run, err := d.f.Drive()
					if err != nil {
						t.Fatal(err)
					}
					d.run = run
				}
				material := d.issuedMaterial(id)
				if scenario.preparing && scenario.previous && id == initialAction {
					frozen, err := readWorkerMaterial(material)
					if err != nil || frozen.Input.PlanRedo == nil || len(frozen.Input.PlanRedo.Material) == 0 {
						t.Fatal("preparation revision lost original material difference", err)
					}
				}
				ref := claimGateWorker(t, d, material)
				operation, err := fixtureExecution(t, d.f, ref.ActionID)
				if err != nil {
					t.Fatal(err)
				}
				directory := operation.Directory
				invocation, err := d.f.readNativeWorkerInvocation(directory)
				if err != nil {
					t.Fatal(err)
				}
				source := map[string]any{"session": id}
				verify := func(provider, path string, actual map[string]any) (worker.ResultSource, error) {
					if provider != invocation.provider || path != directory || actual["session"] != id {
						t.Fatal("native source identity changed")
					}
					return worker.ResultSource{Answer: raw, Digest: "sha256:" + digestOf(string(raw)), Identity: id}, nil
				}
				eventID := d.eventID()
				ended := fixtureExecutionFact(t, d.f, operation, workflow.ExecutionEnded, workflow.ExecutionCompleted, string(d.eventID()))
				acceptance, run, _, err := d.f.submitWorkerResult(eventID, ref, directory, source, verify, *ended.Execution)
				if err != nil {
					return acceptance, err
				}
				d.run = run
				before := driverState(t, d)
				repeat, _, err := d.f.SubmitWorkerResult(eventID, ref, directory, source, verify)
				if err != nil || !reflect.DeepEqual(repeat, acceptance) || !reflect.DeepEqual(before, driverState(t, d)) {
					t.Fatal("repeat changed rejection", err)
				}
				d.drive()
				d.reopen()
				return acceptance, nil
			}
			acceptance, err := submit(id, raw)
			if err != nil || acceptance.Status != "REJECTED_INVALID_RESULT" {
				t.Fatal("unresolved reference was accepted", acceptance, err)
			}
			_, input := current()
			if input.ApprovedPlan == nil || len(input.ApprovedPlan.Batches) == 0 || input.PlanRedo == nil {
				t.Fatal("retry lacks original plan context", input.PlanRedo)
			}
			expectedReferences := &developmentplan.ProposalReferences{Batches: []string{input.ApprovedPlan.Batches[0].ID}}
			if scenario.checkpoint {
				expectedReferences = &developmentplan.ProposalReferences{CheckpointGroups: true}
			}
			if input.ApprovedPlan == nil || input.PlanRedo == nil || !strings.Contains(input.PlanRedo.Reason, cause) || !reflect.DeepEqual(input.PlanRedo.UnresolvedReferences, expectedReferences) {
				t.Fatal("original contract, reference facts or cause lost", input.PlanRedo)
			}
			if scenario.declared && (input.ApprovedPlan.Batches[0].Risk != "changed public entry risk" || len(input.ApprovedPlan.Notes) != 1 || input.ApprovedPlan.Notes[0].Reason != "The current material changes this unit public entry") {
				t.Fatal("reference rejection lost the declared contract change", input.ApprovedPlan)
			}

			if scenario.format {
				id, _ = current()
				if acceptance, err = submit(id, rawBody("{")); err != nil || acceptance.Status != "REJECTED_INVALID_RESULT" {
					t.Fatal("format result was accepted", err)
				}
				_, input = current()
				if input.ApprovedPlan == nil || !reflect.DeepEqual(input.PlanRedo.UnresolvedReferences, expectedReferences) || strings.Contains(input.PlanRedo.Reason, cause) {
					t.Fatal("format retry lost nearest parsed proposal or current cause", input.PlanRedo)
				}
			}
			if strings.Contains(scenario.name, "uncorrected") || strings.Contains(scenario.name, "note-only") || strings.Contains(scenario.name, "unannounced") {
				nextBody := rawBody(`{"findings":[],"granularityReview":{"batches":[{"reuse":1}]}}`)
				if strings.Contains(scenario.name, "note-only") {
					nextBody = rawBody(`{"findings":[],"granularityReview":{"reason":"Correct original reference","batches":[{"reuse":1,"reason":"correct original reference"}]}}`)
				}
				if strings.Contains(scenario.name, "unannounced") {
					nextBody = rawBody(`{"findings":[],"granularityReview":{"batches":[{"reuse":1,"dependsOn":[],"risk":"unrelated rewrite"}]}}`)
				}
				id, _ = current()
				if acceptance, err = submit(id, nextBody); err != nil || acceptance.Status != "REJECTED_INVALID_RESULT" {
					t.Fatal("second invalid revision was accepted", err)
				}
				_, input = current()
				if !reflect.DeepEqual(input.PlanRedo.UnresolvedReferences, expectedReferences) || input.ApprovedPlan.Batches[0].Risk != "local" {
					t.Fatal("rejected revision replaced the comparison baseline", input.PlanRedo)
				}
			}

			id, input = current()
			var frozen worker.Material
			bytes, err := os.ReadFile(d.issuedMaterial(id).Path)
			if err != nil || json.Unmarshal(bytes, &frozen) != nil || !reflect.DeepEqual(frozen.Input.PlanRedo.UnresolvedReferences, expectedReferences) || !reflect.DeepEqual(frozen.Input.ApprovedPlan, input.ApprovedPlan) {
				t.Fatal("frozen retry changed original facts", err)
			}
			_, err = worker.DecodeResultWithFacts(input, d.eventID(), rawBody(`{"findings":[],"granularityReview":{"batches":[{"reuse":1,"risk":"unrelated rewrite"}]}}`), "unrelated", nil, nil)
			if err == nil {
				t.Fatal("unrelated unannounced rewrite was accepted")
			}
			_, err = worker.DecodeResultWithFacts(input, d.eventID(), rawBody(`{"findings":[],"granularityReview":{"batches":[{"reuse":1,"reason":"correct original reference"}]}}`), "unfixed", nil, nil)
			if err == nil {
				t.Fatal("unresolved original reference silently disappeared")
			}
			if strings.Contains(scenario.name, "uncorrected") || strings.Contains(scenario.name, "note-only") || strings.Contains(scenario.name, "unannounced") {
				acceptance, err = submit(id, rawBody(`{"findings":[],"granularityReview":{"batches":[{"reuse":1}]}}`))
				if err != nil || acceptance.Status != "REJECTED_INVALID_RESULT" {
					t.Fatal("third public submission erased the unresolved reference", acceptance, err)
				}
			}

			corrected, err := worker.DecodeResultWithFacts(input, d.eventID(), rawBody(`{"findings":[],"granularityReview":{"reason":"Use final validation after correcting the unresolved references","verificationTier":"FINAL","checkpointGroups":[],"checkpointReason":"","batches":[{"reuse":1,"dependsOn":[],"reason":"Correct the unresolved original reference while retaining all other unit fields"}]}}`), "corrected", nil, nil)
			if err != nil || corrected.Result.InvalidReason != "" {
				t.Fatal("explicit localized correction rejected", err)
			}
			var correctedPlan *developmentplan.GranularityReview
			if corrected.Result.Review != nil {
				correctedPlan = corrected.Result.Review.GranularityReview
			} else {
				correctedPlan = corrected.Result.Validation.GranularityReview
			}
			original := input.ApprovedPlan.Batches[0]
			original.DependsOn = []string{}
			if !reflect.DeepEqual(original, correctedPlan.Batches[0]) {
				t.Fatal("correction rewrote unrelated unit fields")
			}
		})
	}
}

func TestNativeCheckpointRetryInheritsOmittedBatches(t *testing.T) {
	d := startValidationDriver(t, nil)
	plan := commandPlan()
	second := plan.Batches[0]
	second.ID = "second"
	second.Subtasks = []developmentplan.DevelopmentSubtask{{ID: "second-task", Description: "Implement the second public contract"}}
	plan.Batches = append(plan.Batches, second)
	passPreDevelopmentReviews(t, d, plan)
	confirmValidationDocument(d, "", nil, validationDocument+"\n", true)
	d.drive()
	current := func() (string, workflow.WorkerInput) {
		state := driverState(t, d)
		for id, pending := range state.PendingActions() {
			if pending.ReviewSeries == review.StartReadiness {
				input, ok := state.WorkerInput(id, d.f.definition)
				if !ok {
					t.Fatal("missing original input")
				}
				return id, input
			}
		}
		t.Fatal("missing readiness duty")
		return "", workflow.WorkerInput{}
	}
	submit := func(id string, raw []byte) string {
		ref := claimGateWorker(t, d, d.issuedMaterial(id))
		operation, err := fixtureExecution(t, d.f, ref.ActionID)
		if err != nil {
			t.Fatal(err)
		}
		directory := operation.Directory
		invocation, err := d.f.readNativeWorkerInvocation(directory)
		if err != nil {
			t.Fatal(err)
		}
		source := map[string]any{"session": id}
		verify := func(provider, path string, actual map[string]any) (worker.ResultSource, error) {
			if provider != invocation.provider || path != directory || actual["session"] != id {
				t.Fatal("native identity changed")
			}
			return worker.ResultSource{Answer: raw, Digest: "sha256:" + digestOf(string(raw)), Identity: id}, nil
		}
		event := d.eventID()
		ended := fixtureExecutionFact(t, d.f, operation, workflow.ExecutionEnded, workflow.ExecutionCompleted, string(d.eventID()))
		accepted, run, _, err := d.f.submitWorkerResult(event, ref, directory, source, verify, *ended.Execution)
		if err != nil {
			t.Fatal(err)
		}
		d.run = run
		before := driverState(t, d)
		repeated, _, err := d.f.SubmitWorkerResult(event, ref, directory, source, verify)
		if err != nil || !reflect.DeepEqual(repeated, accepted) || !reflect.DeepEqual(before, driverState(t, d)) {
			t.Fatal("repeat changed result", err)
		}
		return accepted.Status
	}
	id, _ := current()
	proposal := `{"reason":"verify inherited units","verificationTier":"CHECKPOINT","checkpointGroups":[[1],[2]],"checkpointReason":"verify delivery","removed":[{"reuse":1,"reason":"merged"}]}`
	if status := submit(id, []byte(`{"findings":[],"granularityReview":`+proposal+`}`)); status != "REJECTED_INVALID_RESULT" {
		t.Fatal("conflicting removal accepted", status)
	}
	d.drive()
	d.reopen()
	id, input := current()
	if input.PlanRedo == nil || input.PlanRedo.UnresolvedReferences != nil || !strings.Contains(input.PlanRedo.Reason, "removed 第 1 项（原编号 1）：须选择 batches 没有沿用的原单元") || len(input.ApprovedPlan.Batches) != 2 {
		t.Fatal("original rejection not preserved", input.PlanRedo)
	}
	t.Log("original rejection:", input.PlanRedo.Reason)
	if status := submit(id, []byte(`{"findings":[],"granularityReview":{}}`)); status != "ACCEPTED" {
		t.Fatal("legal inherited checkpoint retry rejected", status)
	}
}
