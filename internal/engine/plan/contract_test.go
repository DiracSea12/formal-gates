package plan

import (
	"encoding/json"
	"strings"
	"testing"
)

func implementationPlan() *GranularityReview {
	return &GranularityReview{
		Reason:           "One cohesive implementation",
		VerificationTier: "FINAL",
		Batches: []DevelopmentBatch{{
			ID:            "implementation",
			Subtasks:      []DevelopmentSubtask{{ID: "body", Description: "Implement the confirmed requirement"}},
			Deliverable:   "Working public command",
			PublicEntry:   "app run",
			Artifacts:     []string{"app.go"},
			Interfaces:    "Existing command",
			StateBoundary: "No persistent state",
			Risk:          "Input validation",
			DoD:           []DevelopmentCriterion{{ID: "outcome", Description: "Expected command outcome"}},
			Checks: []DevelopmentCheck{
				{ID: "build", Purpose: CheckFullBuild, Command: "go build ./..."},
				{ID: "test", Purpose: CheckFullTests, Command: "go test ./..."},
			},
			Rollback:    "Revert implementation",
			Recovery:    "Repeat from clean state",
			Handoff:     "Build and test outcomes",
			ContextCost: "One command fits context",
		}},
	}
}

func planWithOwnedBatches() *GranularityReview {
	proposal := implementationPlan()
	template := proposal.Batches[0]
	proposal.Batches = nil
	for _, owner := range []string{"core", "tooling", MasterMergeOwner} {
		batch := template
		batch.ID, batch.Owner = owner, owner
		batch.Subtasks = []DevelopmentSubtask{{ID: owner, Description: "Deliver the confirmed responsibility of " + owner}}
		batch.Checks = []DevelopmentCheck{
			{ID: "build", Purpose: CheckFullBuild, Command: "build " + owner},
			{ID: "test", Purpose: CheckFullTests, Command: "test " + owner},
		}
		proposal.Batches = append(proposal.Batches, batch)
	}
	return proposal
}

func clonePlan(t *testing.T, source *GranularityReview) *GranularityReview {
	t.Helper()
	body, err := json.Marshal(source)
	if err != nil {
		t.Fatal(err)
	}
	var clone GranularityReview
	if err := json.Unmarshal(body, &clone); err != nil {
		t.Fatal(err)
	}
	return &clone
}

func TestDevelopmentExecutionRequirementsRejectUnsupportedDuties(t *testing.T) {
	for _, need := range []string{"UNAVAILABLE_EXECUTOR", "INSTALL_CURRENT_CANDIDATE"} {
		t.Run(need, func(t *testing.T) {
			plan := implementationPlan()
			plan.Batches[0].ExecutionRequirements = []string{need}
			err := ValidateGranularity(plan)
			if err == nil || !strings.Contains(err.Error(), plan.Batches[0].ID) {
				t.Fatalf("unsupported duty reached development: %v", err)
			}
			if need == "INSTALL_CURRENT_CANDIDATE" && !strings.Contains(err.Error(), "前置") && !strings.Contains(err.Error(), "依赖") {
				t.Fatalf("installation cycle has no actionable explanation: %v", err)
			}
		})
	}
	plan := implementationPlan()
	plan.Batches[0].ExecutionRequirements = DevelopmentExecutionCapabilities()
	if err := ValidateGranularity(plan); err != nil {
		t.Fatal(err)
	}
}
