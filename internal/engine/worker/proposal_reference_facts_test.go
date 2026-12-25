package worker

import (
	"encoding/json"
	"reflect"
	"strings"
	"testing"

	developmentplan "formal-gates/internal/engine/plan"
	"formal-gates/internal/engine/workflow"
)

func TestRejectedReferenceFactsSurviveRepeatedCorrections(t *testing.T) {
	for _, preparation := range []bool{false, true} {
		t.Run(map[bool]string{false: "technical-review", true: "preparation"}[preparation], func(t *testing.T) {
			input := readinessProposalInput(t, nil)
			if preparation {
				input.Handler, input.Review, input.Validation = "engine.development.plan.v1", nil, &workflow.ValidationInput{}
			}
			wrap := func(plan string) []byte {
				if preparation {
					return []byte(`{"granularityReview":` + plan + `}`)
				}
				return []byte(`{"findings":[],"granularityReview":` + plan + `}`)
			}
			original := wrap(`{"batches":[{"reuse":1,"dependsOn":[3]},{"reuse":2}],"checkpointGroups":[[1],[3]]}`)
			rejected, err := DecodeResultWithFacts(input, "rejected", original, "native", nil, nil)
			expected := &developmentplan.ProposalReferences{Batches: []string{"first"}, CheckpointGroups: true}
			if err == nil || rejected.Result == nil || !reflect.DeepEqual(rejected.Result.UnresolvedReferences, expected) {
				t.Fatal("rejection lost structured reference facts", err, rejected.Result)
			}
			raw, _ := json.Marshal(rejected)
			if strings.Contains(string(raw), "proposalSource") || !strings.Contains(string(raw), "unresolvedReferences") {
				t.Fatal("reference transport contains raw worker answer", string(raw))
			}
			if preparation {
				input.ApprovedPlan = rejected.Result.Validation.GranularityReview
			} else {
				input.ApprovedPlan = rejected.Result.Review.GranularityReview
			}
			input.PlanRedo = &workflow.PlanRedo{UnresolvedReferences: rejected.Result.UnresolvedReferences}
			noteOnly := wrap(`{"reason":"correct references","batches":[{"reuse":1,"reason":"correct dependency"},{"reuse":2}]}`)
			for i := 0; i < 2; i++ {
				raw, _ := json.Marshal(input)
				var restored workflow.WorkerInput
				if err := json.Unmarshal(raw, &restored); err != nil {
					t.Fatal(err)
				}
				input = restored
				result, err := DecodeResultWithFacts(input, "retry", noteOnly, "retry-native", nil, nil)
				if err == nil || result.Result == nil || !reflect.DeepEqual(result.Result.UnresolvedReferences, expected) {
					t.Fatal("note-only retry erased unresolved facts", err, result.Result)
				}
				if preparation {
					input.ApprovedPlan = result.Result.Validation.GranularityReview
				} else {
					input.ApprovedPlan = result.Result.Review.GranularityReview
				}
				input.PlanRedo = &workflow.PlanRedo{UnresolvedReferences: result.Result.UnresolvedReferences}
			}
			corrected := wrap(`{"reason":"use final validation for corrected references","verificationTier":"FINAL","batches":[{"reuse":1,"dependsOn":[],"reason":"correct dependency"},{"reuse":2}]}`)
			if result, err := DecodeResultWithFacts(input, "corrected", corrected, "corrected-native", nil, nil); err != nil || result.Result.UnresolvedReferences != nil {
				t.Fatal("explicit reference correction rejected", err)
			}
		})
	}
}
