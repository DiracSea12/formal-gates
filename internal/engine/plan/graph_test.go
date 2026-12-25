package plan

import (
	"encoding/json"
	"fmt"
	"strings"
	"testing"

	"formal-gates/internal/requirement"
)

func TestSplitWorkspaceOwnershipRejectsInvalidBindings(t *testing.T) {
	points := []requirement.Point{{ID: "AC-001"}}
	for _, test := range []struct {
		name, detail string
		owners       []ACOwner
		slices       []string
	}{
		{name: "missing", detail: "missing its one primary responsibility"},
		{name: "duplicate responsibility", detail: "duplicate primary responsibility", owners: []ACOwner{{AC: "AC-001", Owner: "core"}, {AC: "AC-001", Owner: "tooling"}}},
		{name: "unknown owner", detail: "unknown owner", owners: []ACOwner{{AC: "AC-001", Owner: "unlisted"}}},
		{name: "unknown point", detail: "unknown acceptance condition", owners: []ACOwner{{AC: "AC-999", Owner: "core"}}},
		{name: "duplicate slice", detail: "listed twice", slices: []string{"core", "core"}},
	} {
		t.Run(test.name, func(t *testing.T) {
			topology := TopologyDecision{Slices: []string{"core", "tooling"}, ACOwners: test.owners}
			if test.slices != nil {
				topology.Slices = test.slices
			}
			if owners, err := SplitACOwners(&topology, points); owners != nil || err == nil || !strings.Contains(err.Error(), test.detail) {
				t.Fatalf("invalid split returned owners %v and error %v", owners, err)
			}
		})
	}
}

func TestWorkspaceCycleDiagnosticNamesSortedOwner(t *testing.T) {
	plan := &GranularityReview{Batches: []DevelopmentBatch{{ID: "b", Owner: "b", DependsOn: []string{"a"}}, {ID: "a", Owner: "a", DependsOn: []string{"b"}}}}
	for range 100 {
		_, err := WorkspaceDependencies(plan)
		if err == nil || !strings.Contains(err.Error(), "工作区依赖形成循环：a → b → a") || !strings.Contains(err.Error(), "互相等待") || !strings.Contains(err.Error(), "请删除或调整") {
			t.Fatal("unstable cycle diagnostic", err)
		}
	}
}

func TestPlanCycleDiagnosticNamesCompleteCycle(t *testing.T) {
	t.Parallel()
	plan := &GranularityReview{Batches: []DevelopmentBatch{
		{ID: "entry", DependsOn: []string{"batch-1"}},
		{ID: "batch-1", DependsOn: []string{"batch-3"}},
		{ID: "batch-3", DependsOn: []string{"batch-1"}},
	}}
	err := ValidatePlanGraph(plan)
	if err == nil || !strings.Contains(err.Error(), "开发单元依赖形成循环：batch-1 → batch-3 → batch-1") || !strings.Contains(err.Error(), "互相等待") || !strings.Contains(err.Error(), "请删除或调整") || strings.Contains(err.Error(), "entry →") {
		t.Fatal("cycle did not identify its actual closed path, impact and remedy", err)
	}
	plan.Batches[2].DependsOn = nil
	if err := ValidatePlanGraph(plan); err != nil {
		t.Fatal("removing the circular edge did not make the plan executable", err)
	}
	plan.Batches[2].DependsOn = []string{"batch-3"}
	if err := ValidatePlanGraph(plan); err == nil || !strings.Contains(err.Error(), "开发单元依赖形成循环：batch-3 → batch-3") || !strings.Contains(err.Error(), "互相等待") || !strings.Contains(err.Error(), "请删除或调整") {
		t.Fatal("self-dependency did not use the complete cycle diagnostic", err)
	}
}

func TestBatchDependenciesIncludeSelfAndTransitivePredecessors(t *testing.T) {
	plan := planWithOwnedBatches()
	plan.Batches[1].DependsOn = []string{plan.Batches[0].ID}
	plan.Batches[2].DependsOn = []string{plan.Batches[1].ID}
	if err := ValidateGranularity(plan); err != nil {
		t.Fatal(err)
	}
	for _, sample := range []struct {
		from, to int
		want     bool
	}{
		{0, 0, true}, {2, 0, true}, {2, 1, true}, {0, 2, false},
	} {
		if got := BatchDependsOn(plan, plan.Batches[sample.from].ID, plan.Batches[sample.to].ID); got != sample.want {
			t.Fatal("dependency query changed the declared predecessor relation", sample, got)
		}
	}
}

func TestBatchDependenciesPreserveSharedPredecessorsAndIndependentUnits(t *testing.T) {
	plan := &GranularityReview{Reason: "Shared predecessors and one independent delivery", VerificationTier: "FINAL"}
	template := planWithOwnedBatches().Batches[0]
	for i := range 26 {
		batch := template
		batch.ID, batch.Owner = fmt.Sprintf("unit-%d", i), ""
		batch.Artifacts = []string{batch.ID + ".go"}
		batch.Subtasks = []DevelopmentSubtask{{ID: batch.ID, Description: "Deliver the assigned behavior"}}
		batch.DependsOn = nil
		for _, prior := range plan.Batches {
			batch.DependsOn = append(batch.DependsOn, prior.ID)
		}
		plan.Batches = append(plan.Batches, batch)
	}
	independent := template
	independent.ID, independent.Owner = "independent", ""
	independent.Artifacts = []string{"independent.go"}
	independent.Subtasks = []DevelopmentSubtask{{ID: "independent", Description: "Deliver the independent behavior"}}
	plan.Batches = append(plan.Batches, independent)
	if err := ValidateGranularity(plan); err != nil {
		t.Fatal(err)
	}
	before, err := json.Marshal(plan)
	if err != nil {
		t.Fatal(err)
	}
	for i, batch := range plan.Batches {
		if !BatchDependsOn(plan, batch.ID, batch.ID) {
			t.Fatal("a unit no longer includes itself", batch.ID)
		}
		for j, other := range plan.Batches {
			if i == j {
				continue
			}
			parallel := !BatchDependsOn(plan, batch.ID, other.ID) && !BatchDependsOn(plan, other.ID, batch.ID)
			if want := batch.ID == independent.ID || other.ID == independent.ID; parallel != want {
				t.Fatal("shared predecessors changed an independent pair", batch.ID, other.ID, parallel)
			}
		}
	}
	after, err := json.Marshal(plan)
	if err != nil || string(after) != string(before) {
		t.Fatal("dependency queries mutated the confirmed plan", err)
	}
}
