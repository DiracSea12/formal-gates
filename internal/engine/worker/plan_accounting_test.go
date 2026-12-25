package worker

import (
	"encoding/json"
	"reflect"
	"strings"
	"testing"

	"formal-gates/internal/engine/plan"
	"formal-gates/internal/engine/workflow"
)

func TestInitialPlanProposalRetainsTheDraftWithoutRewritingIt(t *testing.T) {
	for _, preparation := range []bool{false, true} {
		t.Run(map[bool]string{false: "technical-review", true: "preparation"}[preparation], func(t *testing.T) {
			draft := nativePlanForInheritance()
			draft.Batches[1].DependsOn = []string{draft.Batches[0].ID}
			input := readinessProposalInput(t, draft)
			input.ApprovedPlan = nil
			if preparation {
				input.Handler, input.Review, input.Validation = "engine.development.plan.v1", nil, &workflow.ValidationInput{}
			}
			batch := itemFields(publishedFields(t, input)["granularityReview"].(map[string]any)["properties"].(map[string]any)["batches"])
			if !strings.Contains(batch["reuse"].(map[string]any)["description"].(string), "没有时见 draft") {
				t.Fatal("submission format does not say where the draft selection comes from", batch["reuse"])
			}
			wrap := func(proposal string) []byte {
				if preparation {
					return []byte(`{"granularityReview":` + proposal + `}`)
				}
				return []byte(`{"findings":[],"granularityReview":` + proposal + `}`)
			}
			admitted := func(raw []byte) *plan.GranularityReview {
				t.Helper()
				decoded, err := DecodeResultWithFacts(input, "draft-adoption", raw, "native-source", nil, nil)
				if err != nil {
					t.Fatal(err)
				}
				if preparation {
					return decoded.Result.Validation.GranularityReview
				}
				return decoded.Result.Review.GranularityReview
			}
			ambiguous := wrap(`{"verificationTier":"FINAL","batches":[{"reuse":1,"draft":2}]}`)
			if err := submissionError(input, ambiguous, nil, nil); err == nil || !strings.Contains(err.Error(), "reuse 和 draft 只填一个") {
				t.Fatalf("first proposal should not account for two draft units with one reused batch: %v", err)
			}
			if _, err := DecodeResultWithFacts(input, "ambiguous-selection", ambiguous, "native-source", nil, nil); err == nil || !strings.Contains(err.Error(), "reuse 和 draft 只填一个") {
				t.Fatalf("result admission should reject the same ambiguous selection: %v", err)
			}
			for _, proposal := range []string{`{}`, `{"batches":[{"reuse":1},{"reuse":2}]}`} {
				raw := wrap(proposal)
				if err := submissionError(input, raw, nil, nil); err != nil {
					t.Fatal("an unchanged draft should need no duplicated material", err)
				}
				if decoded := admitted(raw); !reflect.DeepEqual(decoded, draft) {
					t.Fatalf("original draft contract changed during admission: %+v", decoded)
				}
			}
			raw := wrap(`{"batches":[{"reuse":1,"subtasks":[{"reuse":1,"description":"verify the alternate command"}]},{"reuse":2}]}`)
			differences, _ := plan.PlanDifferences(draft, admitted(raw))
			if len(differences) != 1 || differences[0].Unit != draft.Batches[0].ID || differences[0].Field != "subtasks" || !strings.Contains(string(differences[0].Proposal), "verify the alternate command") {
				t.Fatalf("an explicit change should retain exactly its original decision: %+v", differences)
			}
			shortened := wrap(`{"batches":[{"reuse":1}]}`)
			if err := submissionError(input, shortened, nil, nil); err == nil || !strings.Contains(err.Error(), "draft unit 2") {
				t.Fatalf("an omitted draft unit still requires an explicit removal: %v", err)
			}
			removed := wrap(`{"verificationTier":"FINAL","batches":[{"reuse":1}],"removed":[{"draft":2,"reason":"merged into the first unit"}]}`)
			differences, _ = plan.PlanDifferences(draft, admitted(removed))
			if len(differences) != 2 || differences[1].Proposal != nil || differences[1].Reason != "merged into the first unit" {
				t.Fatalf("an explicit removal should retain its explanation: %+v", differences)
			}
			reordered := wrap(`{"batches":[{"reuse":2},{"reuse":1}],"checkpointGroups":[[2],[1]]}`)
			differences, _ = plan.PlanDifferences(draft, admitted(reordered))
			if len(differences) != 1 || differences[0].Field != plan.PlanOrderField {
				t.Fatalf("checkpoint positions should follow the proposal order: %+v", differences)
			}
			split := wrap(`{"batches":[{"reuse":1},{` + relayProposalBatch + `,"draft":1},{"reuse":2}],"checkpointGroups":[[1,2],[3]]}`)
			differences, _ = plan.PlanDifferences(draft, admitted(split))
			if len(differences) != 2 || differences[0].Field != plan.PlanVerificationField || differences[1].Field != plan.PlanUnitField || differences[1].Current != nil {
				t.Fatalf("splitting an original unit should keep its identity and propose the addition: %+v", differences)
			}
		})
	}
}

func TestProposalSubmissionPreservesDraftAccountingAcrossFrozenRecovery(t *testing.T) {
	for _, preparation := range []bool{false, true} {
		t.Run(map[bool]string{false: "technical-review", true: "preparation"}[preparation], func(t *testing.T) {
			draft := nativePlanForInheritance()
			draft.VerificationTier, draft.CheckpointGroups, draft.CheckpointReason = "FINAL", nil, ""
			input := readinessProposalInput(t, draft)
			if preparation {
				input.Handler, input.Review, input.Validation = "engine.development.plan.v1", nil, &workflow.ValidationInput{}
			}
			frozen, err := json.Marshal(input)
			if err != nil {
				t.Fatal(err)
			}
			var restored workflow.WorkerInput
			if err := json.Unmarshal(frozen, &restored); err != nil {
				t.Fatal(err)
			}
			wrap := func(plan string) []byte {
				if preparation {
					return []byte(`{"granularityReview":` + plan + `}`)
				}
				return []byte(`{"findings":[],"granularityReview":` + plan + `}`)
			}
			bad := wrap(`{"verificationTier":"FINAL","batches":[{"reuse":1,"draft":1}],"removed":[{"reuse":2,"reason":"merged into batch 1"}]}`)
			for _, current := range []workflow.WorkerInput{input, restored} {
				if err := submissionError(current, bad, nil, nil); err == nil || !strings.Contains(err.Error(), "draft unit 2") {
					t.Fatalf("tool submission accepted unexplained reduction: %v", err)
				}
				if _, err := DecodeResultWithFacts(current, "invalid", bad, "native-source", nil, nil); err == nil || !strings.Contains(err.Error(), "draft unit 2") {
					t.Fatalf("result admission accepted unexplained reduction: %v", err)
				}
			}
			good := wrap(`{"verificationTier":"FINAL","batches":[{"reuse":1,"draft":1}],"removed":[{"reuse":2,"reason":"merged into batch 1"},{"draft":2,"reason":"merged into batch 1"}]}`)
			original, err := DecodeResultWithFacts(input, "valid", good, "native-source", nil, nil)
			if err != nil {
				t.Fatal(err)
			}
			replay, err := DecodeResultWithFacts(restored, "valid", good, "native-source", nil, nil)
			if err != nil || !reflect.DeepEqual(original, replay) {
				t.Fatalf("recovery changed the accounted proposal: %v", err)
			}
		})
	}
}
