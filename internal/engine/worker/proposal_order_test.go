package worker

import (
	"encoding/json"
	"reflect"
	"strings"
	"testing"

	developmentplan "formal-gates/internal/engine/plan"
	"formal-gates/internal/engine/review"
	"formal-gates/internal/engine/workflow"
	"formal-gates/internal/requirement"
)

const relayProposalBatch = `"executionRequirements":["WORKSPACE"],"subtasks":[{"description":"close relay gaps"}],"dod":[{"description":"relay gaps closed"}],"deliverable":"relay gaps","publicEntry":"./app","newArtifacts":["relay.go"],"interfaces":"relay","stateBoundary":"run state","risk":"local","rollback":"revert","recovery":"resume","handoff":"ready","contextCost":"one duty","checks":[{"goal":"complete build","purpose":"FULL_BUILD"}]`

func readinessProposalInput(t *testing.T, draft *developmentplan.GranularityReview) workflow.WorkerInput {
	t.Helper()
	return workflow.WorkerInput{InputCodec: workflow.WorkerInputCodec, OutputCodec: OutputCodec, RunID: "run", Provider: "codex", Pending: workflow.PendingAction{ActionID: "issued", AttemptID: "attempt"}, Handler: "engine.readiness.plan.v6", ApprovedPlan: nativePlanForInheritance(), RequirementDocument: requirement.FrozenRequirementProjection{Content: "# Requirement\n"}, RouteDraft: draft, Review: &workflow.WorkerReviewInput{Action: review.StartReadiness}}
}

func decodeProposal(t *testing.T, input workflow.WorkerInput, raw string) (*developmentplan.GranularityReview, error) {
	t.Helper()
	var value Granularity
	if err := json.Unmarshal([]byte(raw), &value); err != nil {
		t.Fatal(err)
	}
	plan, _, err := proposedPlan(input, decodedResult{Review: &Review{GranularityReview: &value}}, nil, nil)
	return plan, err
}

// The reviewer's own entry order is the only coordinate system: a new entry
// between reused ones keeps its position and every reference follows it.
func TestProposalReferencesFollowTheProposalsOwnOrder(t *testing.T) {
	input := readinessProposalInput(t, nil)
	plan, err := decodeProposal(t, input, `{"batches":[{"reuse":1},{`+relayProposalBatch+`,"dependsOn":[1]},{"reuse":2,"dependsOn":[2]}],"checkpointGroups":[[1],[2],[3]]}`)
	if err != nil {
		t.Fatal(err)
	}
	ids := []string{plan.Batches[0].ID, plan.Batches[1].ID, plan.Batches[2].ID}
	if ids[0] != "first" || ids[2] != "second" || plan.Batches[1].Deliverable != "relay gaps" {
		t.Fatalf("proposal entries were reordered: %v", ids)
	}
	if !reflect.DeepEqual(plan.Batches[1].DependsOn, []string{"first"}) || !reflect.DeepEqual(plan.Batches[2].DependsOn, []string{ids[1]}) {
		t.Fatalf("dependencies left the proposal's coordinates: %+v", plan.Batches)
	}
	if !reflect.DeepEqual(plan.CheckpointGroups, [][]string{{"first"}, {ids[1]}, {"second"}}) {
		t.Fatalf("checkpoint groups left the proposal's coordinates: %v", plan.CheckpointGroups)
	}
	for raw, message := range map[string]string{
		`{"batches":[{"reuse":1},{` + relayProposalBatch + `},{"reuse":2,"dependsOn":[3]}]}`:                                                  "second → second",
		`{"batches":[{"reuse":1,"dependsOn":[2]},{"reuse":2,"dependsOn":[1]}]}`:                                                               "first → second → first",
		`{"batches":[{"reuse":1},{` + relayProposalBatch + `,"dependsOn":[1]},{"reuse":2,"dependsOn":[2]}],"checkpointGroups":[[1],[3],[2]]}`: "batch 3 in checkpoint group 2 depends on batch 2 in later group 3",
		`{"batches":[{"reuse":1},{` + relayProposalBatch + `}],"removed":[{"reuse":2,"reason":"merged"}],"checkpointGroups":[[1]]}`:           "checkpoint groups omit batch 2",
	} {
		if _, err := decodeProposal(t, input, raw); err == nil || !strings.Contains(err.Error(), message) {
			t.Errorf("incomplete graph accepted or unlocated (%s): %v", message, err)
		}
	}
	body := `{"findings":[],"granularityReview":{"batches":[{"reuse":1},{"reuse":2,"dependsOn":[2]}]}}`
	if err := submissionError(input, []byte(body), nil, nil); err == nil || !strings.Contains(err.Error(), "second → second") {
		t.Fatal("submission accepted a self-dependency", err)
	}
}

// Units of the plan under review and of the route draft are never silently
// dropped: each removal or merge states its reason, which the plan retains.
func TestProposalAccountsForEveryReviewedUnit(t *testing.T) {
	draft := nativePlanForInheritance()
	relay := draft.Batches[1]
	relay.ID, relay.Deliverable = "relay-gaps", "relay gaps"
	relay.Subtasks = []developmentplan.DevelopmentSubtask{{ID: "relay-task", Description: "close relay gaps"}}
	draft.Batches = []developmentplan.DevelopmentBatch{draft.Batches[0], relay, draft.Batches[1]}
	draft.VerificationTier, draft.CheckpointGroups, draft.CheckpointReason = "FINAL", nil, ""
	input := readinessProposalInput(t, draft)
	for raw, message := range map[string]string{
		`{"batches":[{"reuse":1,"draft":1}]}`:                                                                                               "plan batch 2 is neither reused",
		`{"batches":[{"reuse":1,"draft":1},{"reuse":2,"draft":3}]}`:                                                                         "draft unit 2 (relay-gaps)",
		`{"batches":[{"reuse":1,"draft":1},{"reuse":2,"draft":2}],"removed":[{"draft":2,"reason":"merged"}]}`:                               "须选择没有单元承接的草案单元",
		`{"batches":[{"reuse":1,"draft":1},{"reuse":1,"draft":2}],"removed":[{"reuse":2,"reason":"merged"},{"draft":3,"reason":"merged"}]}`: "原单元 1 已被前面的单元沿用",
	} {
		if _, err := decodeProposal(t, input, raw); err == nil || !strings.Contains(err.Error(), message) {
			t.Errorf("unaccounted unit accepted or unlocated (%s): %v", message, err)
		}
	}
	plan, err := decodeProposal(t, input, `{"batches":[{"reuse":1,"draft":1},{"reuse":2,"draft":3}],"removed":[{"draft":2,"reason":"merged into batch 2"}]}`)
	if err != nil || !reflect.DeepEqual(plan.Notes, []developmentplan.PlanNote{{Draft: "relay-gaps", Removed: true, Reason: "merged into batch 2"}}) {
		t.Fatalf("merged draft unit lost its reason: %+v %v", plan, err)
	}
	plan, err = decodeProposal(t, input, `{"batches":[{"reuse":1,"draft":1},{`+relayProposalBatch+`,"draft":2}],"removed":[{"reuse":2,"reason":"replaced by the relay unit"},{"draft":3,"reason":"acceptance moves to the relay unit"}],"verificationTier":"FINAL"}`)
	if err != nil || len(plan.Batches) != 2 || !reflect.DeepEqual(plan.Notes, []developmentplan.PlanNote{{Draft: "relay-gaps", Batch: plan.Batches[1].ID}, {Batch: "second", Removed: true, Reason: "replaced by the relay unit"}, {Draft: "second", Removed: true, Reason: "acceptance moves to the relay unit"}}) {
		t.Fatalf("removed plan batch lost its reason: %+v %v", plan, err)
	}
	context, err := ContextSections(input)
	if err != nil || len(context["draft"]) != 3 || context["draft"][1].(map[string]any)["unit"] != "relay-gaps" || len(context["batches"]) != 2 || len(context["draftChanges"]) == 0 {
		t.Fatalf("reviewer cannot see the draft beside the reused plan: %v", err)
	}
}

// An incremental redo carries unaffected previous batches unchanged; each
// revised previous batch states why.
func TestIncrementalRedoExplainsEachRevisedBatch(t *testing.T) {
	input := readinessProposalInput(t, nil)
	input.PlanRedo = &workflow.PlanRedo{Revision: "previous", Reason: "program rejected the unresolved checks", Changes: []workflow.RedoChange{{Source: workflow.RequirementSourceUserInitiated, Classification: workflow.RequirementClassificationPreserved}}}
	if err := json.Unmarshal([]byte(`{"changes":[{"source":"USER_INITIATED","classification":"PRESERVED","reason":"old control note"}]}`), input.PlanRedo); err != nil {
		t.Fatal(err)
	}
	if _, err := decodeProposal(t, input, `{"batches":[{"reuse":1,"risk":"changed"},{"reuse":2}]}`); err == nil || !strings.Contains(err.Error(), "batch 1 revises previous batch 1 without a reason") {
		t.Fatal("unexplained revision of an unaffected batch accepted", err)
	}
	plan, err := decodeProposal(t, input, `{"batches":[{"reuse":1},{"reuse":2,"risk":"changed","reason":"relay gaps precede acceptance"}]}`)
	if err != nil || plan.Batches[0].Risk != "original risk" || !reflect.DeepEqual(plan.Notes, []developmentplan.PlanNote{{Batch: "second", Reason: "relay gaps precede acceptance"}}) {
		t.Fatalf("incremental revision lost its reason or changed an unaffected batch: %+v %v", plan, err)
	}
	material, err := renderFixture(input, materialCatalog(t))
	if err != nil || !strings.Contains(material.Prompt, "增量重做") {
		t.Fatal("incremental redo is not announced to the reviewer", err)
	}
	raw, _ := contextBytes(t, input)
	if !strings.Contains(string(raw), "program rejected the unresolved checks") || !strings.Contains(string(raw), "PRESERVED") || strings.Contains(string(raw), "old control note") {
		t.Fatal("incremental redo lost its structured change or program diagnostic, or exposed a control note")
	}
}

func TestInitialProposalRetainsDraftUnitIdentity(t *testing.T) {
	draft := nativePlanForInheritance()
	draft.VerificationTier, draft.CheckpointGroups, draft.CheckpointReason = "FINAL", nil, ""
	input := readinessProposalInput(t, draft)
	input.ApprovedPlan = nil
	plan, err := decodeProposal(t, input, `{"reason":"Keep the draft units","verificationTier":"FINAL","batches":[{`+relayProposalBatch+`,"draft":1},{`+relayProposalBatch+`,"draft":2,"dependsOn":[1]}]}`)
	if err != nil {
		t.Fatal(err)
	}
	for index, unit := range plan.Batches {
		if unit.ID != draft.Batches[index].ID {
			t.Fatal("a retained unit became a deletion and addition", unit.ID)
		}
	}
	if !reflect.DeepEqual(plan.Batches[1].DependsOn, []string{draft.Batches[0].ID}) {
		t.Fatal("dependency lost draft identity")
	}
	differences, _ := developmentplan.PlanDifferences(draft, plan)
	for _, difference := range differences {
		if difference.Field == developmentplan.PlanUnitField {
			t.Fatal("retained unit was offered as a whole replacement", difference)
		}
	}
}
