package workflow

import (
	"encoding/json"
	"reflect"
	"slices"
	"strings"
	"testing"

	developmentplan "formal-gates/internal/engine/plan"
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
	copyPlan := func() *developmentplan.GranularityReview {
		body, _ := json.Marshal(base)
		var value developmentplan.GranularityReview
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
	if changes := developmentplan.PlanChanges(base, reordered); len(changes) != 0 || DevelopmentPlanFlow(base, "draft").PlanRevision != DevelopmentPlanFlow(reordered, "proposal").PlanRevision {
		t.Fatal("ordering or explanation generated a route change", changes)
	}
	for _, change := range []func(*developmentplan.GranularityReview){
		func(p *developmentplan.GranularityReview) { p.Batches[1].DependsOn = []string{"core"} },
		func(p *developmentplan.GranularityReview) { p.Batches[0].Owner = "other" },
		func(p *developmentplan.GranularityReview) {
			p.Batches[0].Subtasks = append(p.Batches[0].Subtasks, developmentplan.DevelopmentSubtask{ID: "extra"})
		},
		func(p *developmentplan.GranularityReview) {
			p.VerificationTier, p.CheckpointGroups = "CHECKPOINT", [][]string{{"core", "tooling"}, {developmentplan.MasterMergeOwner}}
		},
	} {
		updated := copyPlan()
		change(updated)
		if len(developmentplan.PlanChanges(base, updated)) == 0 || DevelopmentPlanFlow(base, "draft").PlanRevision == DevelopmentPlanFlow(updated, "proposal").PlanRevision {
			t.Fatal("actual route structure change was hidden")
		}
	}
}
func TestRequirementBusinessProjectionPreservesBytesAndSourceLines(t *testing.T) {
	body, err := json.Marshal(ownedDevelopmentPlan())
	if err != nil {
		t.Fatal(err)
	}
	prefix := "# 原始业务\r\n```json\r\n{\"formal-gates-plan\":\"业务字段\",\"runId\":\"重复\"}\r\n```\r\n重复\r\n"
	block := "~~~formal-gates-plan\r\n" + string(body) + "\r\n~~~\r\n"
	suffix := "重复\r\n末行🙂"
	content, lines, err := RequirementBusinessProjection(prefix + block + suffix)
	if err != nil || content != prefix+suffix || !reflect.DeepEqual(lines, []int{1, 2, 3, 4, 5, 9, 10}) {
		t.Fatal("retained bytes or source line mapping changed", lines, err)
	}
	plain := "````markdown\r\n~~~formal-gates-plan\r\nnot a program block\r\n~~~\r\n````\r\n"
	content, lines, err = RequirementBusinessProjection(plain)
	if err != nil || content != plain || !reflect.DeepEqual(lines, []int{1, 2, 3, 4, 5}) {
		t.Fatal("ordinary example fence was consumed", lines, err)
	}
}

func TestDevelopmentPlanFlowCarriesWorkspaceNamesAndPlanFields(t *testing.T) {
	plan := ownedDevelopmentPlan()
	for _, owner := range []string{"", developmentplan.MasterMergeOwner, "parser"} {
		plan.Batches[0].Owner = owner
		flow := DevelopmentPlanFlow(plan, "proposal")
		entry := flow.DevelopmentBatches[0]
		if !reflect.DeepEqual(entry.DevelopmentBatch, plan.Batches[0]) {
			t.Fatal("projection lost plan fields")
		}
		want := owner
		if owner == "" || owner == developmentplan.MasterMergeOwner {
			want = "主工作区"
		}
		if entry.OwnerDisplayName != want || entry.Owner != owner {
			t.Fatalf("workspace display=%q owner=%q, want %q/%q", entry.OwnerDisplayName, entry.Owner, want, owner)
		}
	}
}
