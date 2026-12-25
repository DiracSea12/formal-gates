package worker

import (
	"bytes"
	"encoding/json"
	"formal-gates/internal/engine/plan"
	"formal-gates/internal/engine/review"
	"formal-gates/internal/engine/workflow"
	"formal-gates/internal/prompts"
	"formal-gates/internal/requirement"
	"reflect"
	"strings"
	"testing"
)

func TestGranularityReusesConfirmedBatchAndNestedValues(t *testing.T) {
	original := plan.DevelopmentBatch{ID: "original-batch", Owner: "slice-1", Artifacts: []string{"original.go"}, Subtasks: []plan.DevelopmentSubtask{{ID: "original-first", Description: "first duty"}, {ID: "original-second", Description: "second duty"}}, Deliverable: "original delivery", PublicEntry: "./app", Interfaces: "original interface", StateBoundary: "original state boundary", Risk: "original risk", DoD: []plan.DevelopmentCriterion{{ID: "original-check", Description: "original criterion"}, {ID: "original-other", Description: "another criterion"}}, Checks: []plan.DevelopmentCheck{{ID: "original-build", Purpose: plan.CheckFullBuild, Command: "go build ./..."}, {ID: "original-tests", Purpose: plan.CheckFullTests, Command: "go test -timeout=0 ./..."}}, Rollback: "original rollback", Recovery: "original recovery", Handoff: "original handoff", ContextCost: "original context", Route: &plan.RouteDecision{Gates: []string{"quality"}, Selected: []string{"quality"}}}
	source := &plan.GranularityReview{Reason: "approved", VerificationTier: "FINAL", Batches: []plan.DevelopmentBatch{original}}
	input := workflow.WorkerInput{Handler: "engine.readiness.plan.v6", ApprovedPlan: source}
	decode := func(raw string) *plan.GranularityReview {
		t.Helper()
		var value Granularity
		if err := json.Unmarshal([]byte(raw), &value); err != nil {
			t.Fatal(err)
		}
		result, err := decodeGranularity(input, &value, nil, nil, false, &plan.ProposalReferences{})
		if err != nil {
			t.Fatal(err)
		}
		return result
	}
	before, _ := json.Marshal(source)
	result := decode(`{"reason":"same responsibilities with new risk","verificationTier":"FINAL","batches":[{"reuse":1,"risk":"new risk"}]}`)
	expected := original
	expected.Risk = "new risk"
	expected.Route = nil
	if !reflect.DeepEqual(result.Batches[0], expected) {
		t.Fatalf("omitted confirmed values changed: %#v", result.Batches[0])
	}
	result = decode(`{"reason":"changed one original duty","verificationTier":"FINAL","batches":[{"reuse":1,"subtasks":[{"reuse":1},{"reuse":2,"description":"changed second duty"}],"dod":[{"reuse":1,"description":"changed criterion"},{"reuse":2}]}]}`)
	expected = original
	expected.Route = nil
	expected.Subtasks = append([]plan.DevelopmentSubtask{}, original.Subtasks...)
	expected.DoD = append([]plan.DevelopmentCriterion{}, original.DoD...)
	expected.Subtasks[1].Description = "changed second duty"
	expected.DoD[0].Description = "changed criterion"
	if !reflect.DeepEqual(result.Batches[0], expected) {
		t.Fatalf("nested change lost original identities/content: %#v", result.Batches[0])
	}
	after, _ := json.Marshal(source)
	if string(before) != string(after) {
		t.Fatal("proposal mutated its confirmed source")
	}
	var invalid Granularity
	if err := json.Unmarshal([]byte(`{"reason":"unknown","verificationTier":"FINAL","batches":[{"reuse":2}]}`), &invalid); err != nil {
		t.Fatal(err)
	}
	if _, err := decodeGranularity(input, &invalid, nil, nil, false, &plan.ProposalReferences{}); err == nil {
		t.Fatal("unknown batch reference accepted")
	}
}

func TestReusedBatchItemListsAreComplete(t *testing.T) {
	for _, test := range []struct {
		name, items string
		want        []plan.DevelopmentSubtask
	}{
		{"replace", `[{"description":"insert both lines"}]`, []plan.DevelopmentSubtask{{Description: "insert both lines"}}},
		{"carry and delete", `[{"reuse":2}]`, []plan.DevelopmentSubtask{{ID: "second-item", Description: "print the result"}}},
		{"rewrite", `[{"reuse":1,"description":"insert both lines"},{"reuse":2}]`, []plan.DevelopmentSubtask{{ID: "first-item", Description: "insert both lines"}, {ID: "second-item", Description: "print the result"}}},
		{"add", `[{"reuse":1},{"description":"close the file"},{"reuse":2}]`, []plan.DevelopmentSubtask{{ID: "first-item", Description: "insert one line"}, {Description: "close the file"}, {ID: "second-item", Description: "print the result"}}},
		{"reorder", `[{"reuse":2},{"reuse":1}]`, []plan.DevelopmentSubtask{{ID: "second-item", Description: "print the result"}, {ID: "first-item", Description: "insert one line"}}},
	} {
		t.Run(test.name, func(t *testing.T) {
			input := readinessProposalInput(t, nil)
			source := &input.ApprovedPlan.Batches[0]
			source.Subtasks = []plan.DevelopmentSubtask{{ID: "first-item", Description: "insert one line"}, {ID: "second-item", Description: "print the result"}}
			source.DoD = []plan.DevelopmentCriterion{{ID: "first-item", Description: "insert one line"}, {ID: "second-item", Description: "print the result"}}
			result, err := decodeProposal(t, input, `{"batches":[{"reuse":1,"subtasks":`+test.items+`,"dod":`+test.items+`},{"reuse":2}]}`)
			if err != nil {
				t.Fatal(err)
			}
			batch := result.Batches[0]
			if len(batch.Subtasks) != len(test.want) || len(batch.DoD) != len(test.want) {
				t.Fatalf("explicit lists are not the final lists: %+v %+v", batch.Subtasks, batch.DoD)
			}
			for i, want := range test.want {
				for _, item := range []plan.DevelopmentSubtask{batch.Subtasks[i], plan.DevelopmentSubtask(batch.DoD[i])} {
					created := want.ID == "" && item.ID != "" && item.ID != "first-item" && item.ID != "second-item"
					if item.Description != want.Description || item.ID != want.ID && !created {
						t.Fatalf("item %d differs from the submitted list: %+v", i+1, item)
					}
				}
			}
		})
	}
}

func TestNewBatchItemsKeepDistinctStableIdentities(t *testing.T) {
	input := readinessProposalInput(t, nil)
	propose := func(items string) *plan.GranularityReview {
		t.Helper()
		result, err := decodeProposal(t, input, `{"batches":[{"reuse":1,"subtasks":`+items+`,"dod":`+items+`},{"reuse":2}]}`)
		if err != nil {
			t.Fatal(err)
		}
		return result
	}
	first := propose(`[{"reuse":1},{"description":"close the file"}]`)
	input.ApprovedPlan = first
	if restated := propose(`[{"reuse":1},{"description":"close the file"}]`); !reflect.DeepEqual(restated, first) {
		t.Fatal("restating an added item changed its identity", restated.Batches[0])
	}
	revised := propose(`[{"reuse":1},{"description":"close the file"},{"reuse":2,"description":"report the result"}]`)
	if revised.Batches[0].Subtasks[2].ID != first.Batches[0].Subtasks[1].ID || revised.Batches[0].DoD[2].ID != first.Batches[0].DoD[1].ID {
		t.Fatal("rewriting a carried item changed its identity", revised.Batches[0])
	}
	if err := plan.ValidateGranularity(revised); err != nil {
		t.Fatal("a new item shares a carried item's identity", err)
	}
}

func TestApprovedPlanRetainsOmittedTopLevelContract(t *testing.T) {
	original := nativePlanForInheritance()
	input := workflow.WorkerInput{InputCodec: workflow.WorkerInputCodec, OutputCodec: OutputCodec, RunID: "run", Provider: "codex", Handler: "engine.readiness.plan.v6", Pending: workflow.PendingAction{ActionID: "issued", AttemptID: "attempt"}, RequirementDocument: requirement.FrozenRequirementProjection{Content: "confirmed requirement"}, ApprovedPlan: original, Review: &workflow.WorkerReviewInput{Action: review.StartReadiness}}
	before, _ := json.Marshal(original)
	material, err := renderFixture(input, prompts.PromptCatalog{Actions: []prompts.PromptDefinition{{ID: "start-readiness"}, {ID: "development-plan"}}})
	if err != nil {
		t.Fatal(err)
	}
	context, _ := contextBytes(t, input)
	if !strings.Contains(string(context), "original first delivery") || !strings.Contains(string(context), "original checkpoint reason") || strings.Contains(material.Prompt, "original first delivery") {
		t.Fatal("plan role lacks original contract and positional source")
	}
	decode := func(raw string) *plan.GranularityReview {
		t.Helper()
		var value Granularity
		if err := json.Unmarshal([]byte(raw), &value); err != nil {
			t.Fatal(err)
		}
		result, err := decodeGranularity(input, &value, nil, nil, false, &plan.ProposalReferences{})
		if err != nil {
			t.Fatal(err)
		}
		return result
	}
	result := decode(`{"batches":[{"reuse":1,"risk":"new risk"},{"reuse":2}]}`)
	expected := *original
	expected.Batches = append([]plan.DevelopmentBatch{}, original.Batches...)
	expected.Batches[0].Risk = "new risk"
	if !reflect.DeepEqual(result, &expected) {
		t.Fatalf("omitted plan/other batch changed: %#v", result)
	}
	if err := plan.ValidateGranularity(result); err != nil {
		t.Fatal(err)
	}
	result = decode(`{"verificationTier":"FINAL"}`)
	if result.VerificationTier != "FINAL" || len(result.CheckpointGroups) != 0 || result.CheckpointReason != "" || !reflect.DeepEqual(result.Batches, original.Batches) {
		t.Fatal("tier change lost batches or retained incompatible checkpoint fields")
	}
	if err := plan.ValidateGranularity(result); err != nil {
		t.Fatal(err)
	}
	result = decode(`{"checkpointGroups":[],"checkpointReason":""}`)
	if len(result.CheckpointGroups) != 0 || result.CheckpointReason != "" {
		t.Fatal("explicit clear was not applied")
	}
	if err := plan.ValidateGranularity(result); err == nil {
		t.Fatal("checkpoint proposal without its groups accepted")
	}
	result = decode(`{"reason":""}`)
	if err := plan.ValidateGranularity(result); err == nil {
		t.Fatal("explicit empty reason was filled from old source")
	}
	after, _ := json.Marshal(original)
	if !bytes.Equal(before, after) {
		t.Fatal("proposal mutated its approved source")
	}
	input.ApprovedPlan = nil
	var first Granularity
	if err := json.Unmarshal([]byte(`{"batches":[]}`), &first); err != nil {
		t.Fatal(err)
	}
	result, err = decodeGranularity(input, &first, nil, nil, false, &plan.ProposalReferences{})
	if err != nil {
		t.Fatal(err)
	}
	if err := plan.ValidateGranularity(result); err == nil {
		t.Fatal("initial proposal missing new semantic contract accepted")
	}
}

func nativePlanForInheritance() *plan.GranularityReview {
	batch := func(id, description string) plan.DevelopmentBatch {
		return plan.DevelopmentBatch{ID: id, Subtasks: []plan.DevelopmentSubtask{{ID: id + "-task", Description: "original duty"}}, Deliverable: description, PublicEntry: "./app", Artifacts: []string{id + ".go"}, Interfaces: "original interface", StateBoundary: "original state", Risk: "original risk", DoD: []plan.DevelopmentCriterion{{ID: id + "-condition", Description: "original criterion"}}, Checks: []plan.DevelopmentCheck{{ID: id + "-build", Purpose: plan.CheckFullBuild, Command: "go build ./..."}, {ID: id + "-tests", Purpose: plan.CheckFullTests, Command: "go test -timeout=0 ./..."}}, Rollback: "original rollback", Recovery: "original recovery", Handoff: "original handoff", ContextCost: "original context"}
	}
	return &plan.GranularityReview{Reason: "original reason", VerificationTier: "CHECKPOINT", Batches: []plan.DevelopmentBatch{batch("first", "original first delivery"), batch("second", "original second delivery")}, CheckpointGroups: [][]string{{"first"}, {"second"}}, CheckpointReason: "original checkpoint reason"}
}
