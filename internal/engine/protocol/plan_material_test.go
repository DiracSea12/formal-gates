package protocol

import (
	"encoding/json"
	"reflect"
	"slices"
	"strings"
	"testing"
)

func TestPlanMaterialUsesOneNamedBlockAndExistingPlanRules(t *testing.T) {
	t.Parallel()
	plan := ownedDevelopmentPlan()
	body, err := json.Marshal(plan)
	if err != nil {
		t.Fatal(err)
	}
	block := "```formal-gates-plan\n" + string(body) + "\n```\n"
	for _, content := range []string{block, "~~~~formal-gates-plan\n" + string(body) + "\n~~~~\n"} {
		parsed, err := ParseDevelopmentPlan(content)
		if err != nil || !reflect.DeepEqual(plan, parsed) {
			t.Fatal("named material changed the existing plan values", err)
		}
	}
	for _, content := range []string{block + block, strings.TrimSuffix(block, "```\n"), "```formal-gates-plan\n{}\n```", "```formal-gates-plan\n" + string(body) + " {}\n```"} {
		if _, err := ParseDevelopmentPlan(content); err == nil {
			t.Fatal("invalid route material was accepted")
		}
	}
	parsed, err := ParseDevelopmentPlan("````markdown\n" + block + "````\n")
	if err != nil || parsed != nil {
		t.Fatal("documentation example became an active route proposal", err)
	}
}

func TestPlanStructureTracksDependenciesOwnershipAndCheckpoints(t *testing.T) {
	t.Parallel()
	base := ownedDevelopmentPlan()
	base.Batches[2].DependsOn = []string{"core", "tooling"}
	copyPlan := func() *GranularityReview {
		body, _ := json.Marshal(base)
		var value GranularityReview
		if err := json.Unmarshal(body, &value); err != nil {
			t.Fatal(err)
		}
		return &value
	}
	reordered := copyPlan()
	reordered.Reason = "Explanation changes do not change the route"
	reordered.VerificationTier = "FINAL"
	for i := range reordered.Batches {
		if len(reordered.Batches[i].DependsOn) == 0 {
			reordered.Batches[i].DependsOn = []string{}
		}
	}
	slices.Reverse(reordered.Batches)
	slices.Reverse(reordered.Batches[0].DependsOn)
	if changes := planChanges(base, reordered); len(changes) != 0 || DevelopmentPlanFlow(base, "draft").PlanRevision != DevelopmentPlanFlow(reordered, "proposal").PlanRevision {
		t.Fatal("ordering or explanation generated a route change", changes)
	}
	for _, change := range []func(*GranularityReview){
		func(p *GranularityReview) { p.Batches[1].DependsOn = []string{"core"} },
		func(p *GranularityReview) { p.Batches[0].Owner = "other" },
		func(p *GranularityReview) {
			p.Batches[0].Subtasks = append(p.Batches[0].Subtasks, DevelopmentSubtask{ID: "extra"})
		},
		func(p *GranularityReview) {
			p.VerificationTier, p.CheckpointGroups = "CHECKPOINT", [][]string{{"core", "tooling"}, {masterMergeOwner}}
		},
	} {
		updated := copyPlan()
		change(updated)
		if len(planChanges(base, updated)) == 0 || DevelopmentPlanFlow(base, "draft").PlanRevision == DevelopmentPlanFlow(updated, "proposal").PlanRevision {
			t.Fatal("actual route structure change was hidden")
		}
	}
}
