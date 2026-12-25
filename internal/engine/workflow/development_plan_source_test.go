package workflow

import (
	"encoding/json"
	"reflect"
	"testing"

	"formal-gates/internal/engine/plan"
)

func TestCurrentPlanTaskRetainsAuthorizedBatchSource(t *testing.T) {
	t.Parallel()
	for _, disposition := range []string{RequirementWorkCarry, RequirementWorkRedo} {
		for _, changed := range []bool{false, true} {
			name := disposition + "/same-contract"
			if changed {
				name = disposition + "/changed-contract"
			}
			t.Run(name, func(t *testing.T) {
				t.Parallel()
				batchID := "command:parse"
				original := &plan.GranularityReview{Batches: []plan.DevelopmentBatch{{ID: batchID, Deliverable: "supported command"}}}
				current := &plan.GranularityReview{VerificationTier: "FINAL", Batches: append([]plan.DevelopmentBatch(nil), original.Batches...)}
				if changed {
					current.Batches[0].Deliverable = "revised command"
				}
				task := TaskKey{Node: "development", Step: "development.worker", Scope: planTaskScope(original, batchID)}
				entry := ConfirmedRevision{StateRevision: 2, WorkDecisions: []RequirementWorkDecision{
					{Work: RequirementWork{Task: TaskKey{Node: "validation", Step: "validation.gate", Scope: "candidate:quality"}}, Disposition: RequirementWorkCarry},
					{Work: RequirementWork{Task: task}, Disposition: disposition},
				}}
				s := State{RequirementRevisions: []ConfirmedRevision{entry}}
				s.acceptDevelopmentPlan(original, "")
				s.acceptDevelopmentPlan(current, "")
				want := task
				if disposition == RequirementWorkRedo {
					want = replacementWorkTask(entry, 1)
					redo := ConfirmedRevision{StateRevision: 3, WorkDecisions: []RequirementWorkDecision{{Work: RequirementWork{Task: want}, Disposition: RequirementWorkRedo}}}
					s.RequirementRevisions = append(s.RequirementRevisions, redo)
					want = replacementWorkTask(redo, 0)
				} else if changed {
					want.Scope = planTaskScope(current, batchID)
				}
				for _, recover := range []bool{false, true} {
					if recover {
						body, err := json.Marshal(s)
						if err != nil {
							t.Fatal(err)
						}
						var restored State
						if err := json.Unmarshal(body, &restored); err != nil {
							t.Fatal(err)
						}
						s = restored
					}
					for range 2 {
						if got := s.currentPlanTaskFrom(task, current, batchID); got != want {
							t.Fatalf("recovered=%t task=%+v, want %+v", recover, got, want)
						}
					}
					if disposition == RequirementWorkRedo {
						if source, ok := s.plannedBatchSource(want); !ok || !reflect.DeepEqual(source, original.Batches[0]) {
							t.Fatalf("redo chain lost its original batch: %+v %t", source, ok)
						}
					}
				}
			})
		}
	}
}
