package workflow

import (
	"reflect"
	"strings"
	"testing"

	developmentplan "formal-gates/internal/engine/plan"
	"formal-gates/internal/settings"
)

func TestSplitWorkspaceDependenciesPreserveLocalPlanAndRejectWorkspaceCycle(t *testing.T) {
	t.Parallel()
	plan := ownedDevelopmentPlan()
	plan.Batches[1].DependsOn = []string{plan.Batches[0].ID}
	state := State{Topology: &TopologyBinding{Decision: developmentplan.TopologySplit, Slices: []string{"core", "tooling"}}}
	if err := state.validateSplitPlan(plan); err != nil {
		t.Fatal("cross-workspace dependency rejected", err)
	}
	local, err := state.sliceDevelopmentPlan(plan, "tooling")
	if err != nil || len(local.Batches) != 1 || len(local.Batches[0].DependsOn) != 0 || len(plan.Batches[1].DependsOn) != 1 {
		t.Fatal("external dependency leaked into local execution or mutated the master", local, err)
	}
	if segments := developmentplan.WorkspaceSegments(plan); !reflect.DeepEqual(segments, map[string]int{"core": 1, "tooling": 2}) {
		t.Fatal("workspace segments do not describe the confirmed graph", segments)
	}
	later := plan.Batches[0]
	later.ID, later.Subtasks = "later-core", []developmentplan.DevelopmentSubtask{{ID: "later-core", Description: "Consume the tooling contribution"}}
	later.DependsOn = []string{plan.Batches[1].ID}
	plan.Batches = append(plan.Batches, later)
	if err := developmentplan.ValidatePlanGraph(plan); err != nil {
		t.Fatal("unit graph should be acyclic", err)
	}
	if err := state.validateSplitPlan(plan); err == nil || !strings.Contains(err.Error(), "工作区依赖形成循环：core → tooling → core") || !strings.Contains(err.Error(), "请删除或调整") {
		t.Fatal("one workspace would need to be created twice but its cycle was accepted", err)
	}
}

func TestRebuiltDependentChildRequiresItsCurrentMergeCheckpoint(t *testing.T) {
	s, _, _ := developmentCheckState(t)
	plan := s.Results["readiness"].Review.GranularityReview
	plan.Batches[0].Owner = "core"
	plan.Batches[1].Owner = "dependent"
	s.Topology = &TopologyBinding{Decision: developmentplan.TopologySplit, Slices: []string{"core", "dependent"}}
	deliverSlices(t, s, plan, "core")
	s.ChildCreation = &ChildCreation{Source: "base", Digest: "base-tree", Children: []ChildPreparation{{SliceID: "core", RunID: "child-core"}, {SliceID: "dependent", RunID: "rebuilt-dependent"}}}
	s.SliceChildren["dependent"] = "retired-dependent"
	s.SelectedGates = []string{settings.MergeGateID}
	merged := mergeSlices(t, s, "base", "core")
	e := &Engine{cfg: Config{Definition: compiledCanonicalWorkflow(t)}}
	if !e.advanceIntegrationCheckpoint(s) || len(s.Validation.Waves) != 1 {
		t.Fatal("retired child release suppressed rebuilt child's checkpoint")
	}
	if s.Validation.Waves[0].Candidate.Identity != merged {
		t.Fatal("checkpoint did not use current accepted merge", s.Validation.Waves[0])
	}
	if e.advanceIntegrationCheckpoint(s) {
		t.Fatal("pending current checkpoint was duplicated")
	}
}

func TestDependencyCheckpointWaitsForChildPreparation(t *testing.T) {
	s, _, _ := developmentCheckState(t)
	plan := s.Results["readiness"].Review.GranularityReview
	plan.Batches[0].Owner = "core"
	plan.Batches[1].Owner = "dependent"
	s.Topology = &TopologyBinding{Decision: developmentplan.TopologySplit, Slices: []string{"core", "dependent"}}
	s.ChildCreation = nil
	s.SelectedGates = []string{settings.MergeGateID}
	e := &Engine{cfg: Config{Definition: compiledCanonicalWorkflow(t)}}
	if e.advanceIntegrationCheckpoint(s) {
		t.Fatal("checkpoint issued before children were prepared")
	}
}
