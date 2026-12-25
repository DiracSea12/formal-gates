package plan

import (
	"fmt"
	"slices"
	"testing"
)

func differenceNames(differences []PlanDifference) []string {
	var names []string
	for _, difference := range differences {
		names = append(names, difference.Unit+"."+difference.Field)
	}
	return names
}

func TestPlanOrderChangeIsAWorkChange(t *testing.T) {
	current := &GranularityReview{Reason: "Independent units", Batches: []DevelopmentBatch{{ID: "command"}, {ID: "docs"}, {ID: "release"}}}
	for _, proposed := range [][]DevelopmentBatch{
		{{ID: "release"}, {ID: "docs"}, {ID: "command"}},
		{{ID: "release"}, {ID: "command"}},
		{{ID: "release"}, {ID: "example"}, {ID: "command"}},
	} {
		proposal := *current
		proposal.Batches = proposed
		if work, _ := PlanDifferences(current, &proposal); work[0].Field != PlanOrderField || SameWork(current, &proposal) {
			t.Fatal("order change was not listed", work)
		}
	}
}

func TestPlanDifferencesListEachChangeToTheWork(t *testing.T) {
	t.Parallel()
	current := implementationPlan()
	current.Batches[0].DoD = []DevelopmentCriterion{{ID: "outcome", Description: "Current completion wording"}}
	second := current.Batches[0]
	second.ID, second.Deliverable, second.DependsOn = "docs", "Documented command", []string{"implementation"}
	current.Batches = append(current.Batches, second)

	proposal := clonePlan(t, current)
	proposal.Batches[0].Deliverable = "Working public command with validation"
	proposal.Batches[0].DoD = []DevelopmentCriterion{{ID: "outcome", Description: "Revised completion wording"}}
	added := proposal.Batches[0]
	added.ID, added.Deliverable, added.DependsOn = "release", "Released command", []string{"implementation"}
	proposal.Batches = []DevelopmentBatch{proposal.Batches[0], added}
	proposal.Notes = []PlanNote{{Draft: "docs", Removed: true, Reason: "Documentation belongs to the command delivery"}}

	work, _ := PlanDifferences(current, proposal)
	if got, want := differenceNames(work), []string{"implementation.deliverable", "implementation.dod", "docs." + PlanUnitField, "release." + PlanUnitField}; !slices.Equal(got, want) {
		t.Fatalf("differences = %v, want each change listed once: %v", got, want)
	}
	if removal := work[2]; removal.Proposal != nil || removal.Current == nil || removal.Reason != "Documentation belongs to the command delivery" {
		t.Fatal("removed unit lost its own reason or content", removal)
	}
	if work[3].Position != 2 {
		t.Fatal("added unit lost its position", work[3])
	}
}

func TestProposalWithoutACurrentPlanAddsEachUnit(t *testing.T) {
	t.Parallel()
	work, _ := PlanDifferences(nil, implementationPlan())
	if !slices.Equal(differenceNames(work), []string{"implementation." + PlanUnitField}) {
		t.Fatal("a proposal without a current plan must add each unit", work)
	}
}

func TestDescriptionChangesLeaveTheWorkUnchanged(t *testing.T) {
	current := planWithOwnedBatches()
	current.VerificationTier = "CHECKPOINT"
	current.CheckpointGroups = [][]string{{"core"}, {"tooling", MasterMergeOwner}}
	current.CheckpointReason = "Validate the core group first"
	proposal := clonePlan(t, current)
	proposal.Reason = "Keep the three workspace assignments"
	proposal.CheckpointReason = "Validate the core group before the others"
	proposal.Batches[0].Interfaces = "Revised interface description"
	proposal.Batches[0].StateBoundary = "Revised state boundary"
	proposal.Batches[0].Risk = "Revised risk"
	proposal.Batches[0].ContextCost = "Revised workspace rationale"
	proposal.Batches[0].Subtasks[0].Description += " "
	proposal.Batches[0].DoD[0].Description = "  " + current.Batches[0].DoD[0].Description

	work, descriptions := PlanDifferences(current, proposal)
	if want := []string{".reason", ".verification", "core.interfaces", "core.stateBoundary", "core.risk", "core.contextCost"}; len(work) != 0 || !slices.Equal(differenceNames(descriptions), want) || !SameWork(current, proposal) {
		t.Fatalf("description changes = work %+v, descriptions %v", work, differenceNames(descriptions))
	}

	proposal.CheckpointGroups = [][]string{{"core", "tooling"}, {MasterMergeOwner}}
	if work, _ = PlanDifferences(current, proposal); !slices.Equal(differenceNames(work), []string{"." + PlanVerificationField}) {
		t.Fatalf("a new verification arrangement is not listed as work: %+v", work)
	}
}

func TestPlanDifferencesKeepChangesToWorkAndAcceptanceText(t *testing.T) {
	current := implementationPlan()
	current.Batches[0].Subtasks[0].Description = "Reject empty input"
	current.Batches[0].DoD[0].Description = "Exit with status 2 on empty input"
	proposal := clonePlan(t, current)
	proposal.Batches[0].Subtasks[0].Description = "Accept empty input"
	proposal.Batches[0].DoD[0].Description = "Exit with status 0 on empty input"

	if work, _ := PlanDifferences(current, proposal); !slices.Equal(differenceNames(work), []string{"implementation.subtasks", "implementation.dod"}) {
		t.Fatalf("work and acceptance changes were hidden: %+v", work)
	}
}

func TestPlanDifferencesIgnoreGeneratedIdentityAndInherentCapabilities(t *testing.T) {
	current := planWithOwnedBatches()
	proposal := clonePlan(t, current)
	for i := range proposal.Batches {
		batch := &proposal.Batches[i]
		if batch.Owner != MasterMergeOwner {
			batch.Owner = fmt.Sprintf("slice-%d", i+1)
		}
		batch.ExecutionRequirements = []string{"WORKSPACE", "NATIVE_COMMAND"}
		batch.Subtasks[0].ID = batch.ID + "-task-1"
		batch.DoD[0].ID = batch.ID + "-criterion-1"
		for j := range batch.Checks {
			batch.Checks[j].ID = fmt.Sprintf("%s-check-%d", batch.ID, j+1)
		}
	}
	if changes, _ := PlanDifferences(current, proposal); len(changes) != 0 {
		t.Fatalf("generated identities are not technical review changes: %+v", changes)
	}
	proposal.Batches[0].Checks = append(proposal.Batches[0].Checks, DevelopmentCheck{ID: "extra", Purpose: CheckFullBuild, Goal: "Build the public executable"})
	changes, _ := PlanDifferences(current, proposal)
	if len(changes) != 1 || changes[0].Field != "checks" {
		t.Fatalf("only the authored check should differ: %+v", changes)
	}
	proposal.Batches[1].Owner = proposal.Batches[0].Owner
	if changes, _ = PlanDifferences(current, proposal); len(changes) < 2 {
		t.Fatal("a real workspace regrouping was hidden", changes)
	}
	proposal = clonePlan(t, current)
	proposal.Batches[0].ExecutionRequirements = []string{"USER_INTERACTION"}
	if changes, _ := PlanDifferences(current, proposal); len(changes) != 1 || changes[0].Field != "executionRequirements" {
		t.Fatal("an authored execution duty was hidden", changes)
	}
}
