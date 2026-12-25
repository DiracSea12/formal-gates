package plan

import (
	"testing"
)

func TestIncrementalPlanLocksUndeclaredUnitsAndOrder(t *testing.T) {
	previous := &GranularityReview{Reason: "original", Batches: []DevelopmentBatch{{ID: "input", Risk: "local", DependsOn: []string{"prepare"}}, {ID: "prepare", ContextCost: "one duty"}}}
	for _, field := range []string{"risk", "dependencies", "owner", "checks", "subtasks", "order", "remove", "checkpoints"} {
		t.Run(field, func(t *testing.T) {
			next := clonePlan(t, previous)
			switch field {
			case "risk":
				next.Batches[0].Risk = "changed"
			case "dependencies":
				next.Batches[0].DependsOn = nil
			case "owner":
				next.Batches[0].Owner = "slice-1"
			case "checks":
				next.Batches[0].Checks = []DevelopmentCheck{{ID: "build", Goal: "build"}}
			case "subtasks":
				next.Batches[0].Subtasks = []DevelopmentSubtask{{ID: "task", Description: "changed"}}
			case "order":
				next.Batches[0], next.Batches[1] = next.Batches[1], next.Batches[0]
			case "remove":
				next.Batches = next.Batches[1:]
			case "checkpoints":
				next.VerificationTier = "CHECKPOINT"
				next.CheckpointGroups = [][]string{{"prepare"}, {"input"}}
			}
			if err := ValidateIncrementalPlan(previous, next); err == nil {
				t.Fatal("undeclared change accepted")
			}
		})
	}
	next := clonePlan(t, previous)
	next.Batches[0].Risk = "changed"
	next.Notes = []PlanNote{{Batch: "input", Reason: "changed public entry affects input risk"}}
	if err := ValidateIncrementalPlan(previous, next); err != nil {
		t.Fatal(err)
	}
	next.Batches = next.Batches[:1]
	next.Notes = append(next.Notes, PlanNote{Batch: "prepare", Removed: true, Reason: "preparation merged into input"})
	if err := ValidateIncrementalPlan(previous, next); err != nil {
		t.Fatal(err)
	}
	next = clonePlan(t, previous)
	next.Batches = append(next.Batches, DevelopmentBatch{ID: "delivery"})
	next.VerificationTier = "CHECKPOINT"
	next.CheckpointGroups = [][]string{{"prepare"}, {"input"}, {"delivery"}}
	next.Reason = "delivery requires an independent checkpoint"
	if err := ValidateIncrementalPlan(previous, next); err != nil {
		t.Fatal(err)
	}
}

func TestProposalRetainsRemovalOutsideRetryBatches(t *testing.T) {
	previous := &GranularityReview{Batches: []DevelopmentBatch{{ID: "kept"}}, Notes: []PlanNote{{Batch: "removed", Removed: true, Reason: "merged into kept"}}}
	candidate := &GranularityReview{Batches: []DevelopmentBatch{{ID: "kept"}}}
	if err := ValidateIncrementalPlan(previous, candidate); err == nil {
		t.Fatal("accepted proposal erased prior removal rationale")
	}
	candidate.Notes = append(candidate.Notes, previous.Notes...)
	if err := ValidateIncrementalPlan(previous, candidate); err != nil {
		t.Fatal(err)
	}
	candidate.Notes = nil
	candidate.Batches = append(candidate.Batches, DevelopmentBatch{ID: "removed"})
	if err := ValidateIncrementalPlan(previous, candidate); err != nil {
		t.Fatal("restored batch still required removal", err)
	}
}
