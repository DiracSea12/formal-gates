package cli

import (
	"strings"
	"testing"

	"formal-gates/internal/app"
	developmentplan "formal-gates/internal/engine/plan"
	"formal-gates/internal/engine/workflow"
)

func childPlanCandidate(proposal, prior *developmentplan.GranularityReview) app.ControlCandidate {
	return app.ControlCandidate{
		Run: app.Run{
			Review:      app.ReviewFace{ReadinessProposal: prior},
			PendingAsks: []app.PendingAskFace{{RequestID: "route", Control: workflow.ControlSelectRoute}},
		},
		Event: workflow.Event{Decide: &workflow.DecidePayload{Request: "route", Review: &workflow.ReviewDecisionPayload{
			Route: &developmentplan.RouteDecision{DevelopmentPlan: &developmentplan.DevelopmentPlanConfirmation{Proposal: proposal, Digest: developmentplan.ContractDigest(proposal)}},
		}}},
	}
}

func TestChildPlanDifferenceTextShowsOnlyChangedVerificationFields(t *testing.T) {
	units := []developmentplan.DevelopmentBatch{{ID: "storage", Deliverable: "存储接口"}, {ID: "cli", Deliverable: "命令入口"}}
	for _, test := range []struct {
		name        string
		prior, plan developmentplan.GranularityReview
		want        string
	}{
		{
			name:  "verification tier",
			prior: developmentplan.GranularityReview{VerificationTier: "CHECKPOINT", CheckpointGroups: [][]string{{"storage"}, {"cli"}}},
			plan:  developmentplan.GranularityReview{VerificationTier: "FINAL"},
			want:  "将「分组验收，第 1 组验收存储接口，第 2 组验收命令入口」改为「完成开发后统一验收」",
		},
		{
			name:  "checkpoint groups",
			prior: developmentplan.GranularityReview{VerificationTier: "CHECKPOINT", CheckpointGroups: [][]string{{"storage"}, {"cli"}}, CheckpointReason: "分组验证"},
			plan:  developmentplan.GranularityReview{VerificationTier: "CHECKPOINT", CheckpointGroups: [][]string{{"cli"}, {"storage"}}, CheckpointReason: "分组验证"},
			want:  "将「分组验收，第 1 组验收存储接口，第 2 组验收命令入口」改为「分组验收，第 1 组验收命令入口，第 2 组验收存储接口」",
		},
		{
			name:  "checkpoint reason",
			prior: developmentplan.GranularityReview{VerificationTier: "CHECKPOINT", CheckpointGroups: [][]string{{"storage"}, {"cli"}}, CheckpointReason: "分组验证"},
			plan:  developmentplan.GranularityReview{VerificationTier: "CHECKPOINT", CheckpointGroups: [][]string{{"storage"}, {"cli"}}, CheckpointReason: "各组独立验证"},
			want:  "以下只改说明文字：\n- 检查点分组依据：将「分组验证」改为「各组独立验证」",
		},
		{name: "unchanged"},
	} {
		t.Run(test.name, func(t *testing.T) {
			test.prior.Batches, test.plan.Batches = units, units
			candidate := childPlanCandidate(&test.plan, &test.prior)
			text := workflowControlPresentation(candidate, false).text()
			if test.want != "" && !strings.Contains(text, test.want) {
				t.Fatalf("missing actual verification change %q: %s", test.want, text)
			}
			if test.want == "" && text != "分片已确认的计划有以下变化。" {
				t.Error("unchanged fields appeared as changes", text)
			}
		})
	}
}

func TestTopologyTextListsWorkspaceSegmentsFromItsUnitGraph(t *testing.T) {
	for _, dependent := range []bool{false, true} {
		t.Run(map[bool]string{false: "independent", true: "dependent"}[dependent], func(t *testing.T) {
			plan := developmentplan.GranularityReview{Batches: []developmentplan.DevelopmentBatch{{ID: "library", Owner: "library", Deliverable: "Library contract"}, {ID: "command", Owner: "command", Deliverable: "Command contract"}}}
			if dependent {
				plan.Batches[1].DependsOn = []string{"library"}
			}
			candidate := childPlanCandidate(&plan, nil)
			text := workflowControlPresentation(candidate, false).text()
			if strings.Contains(text, "工作区第 1 段：library") != dependent || strings.Contains(text, "工作区第 2 段") != dependent || strings.Contains(text, "段间屏障") != dependent {
				t.Fatal("confirmation did not use the unit graph's actual workspace segments", text)
			}
			if dependent && !strings.Contains(text, "工作区第 2 段：command；开发单元 2") {
				t.Fatal("dependent workspace lost its displayed unit allocation", text)
			}
		})
	}
}

func TestTopologyRevisionShowsChangedDependencyWithinSameSegment(t *testing.T) {
	prior := developmentplan.GranularityReview{Batches: []developmentplan.DevelopmentBatch{{ID: "a", Owner: "a"}, {ID: "b", Owner: "b"}, {ID: "c", Owner: "c", DependsOn: []string{"a"}}}}
	plan := prior
	plan.Batches = append([]developmentplan.DevelopmentBatch(nil), prior.Batches...)
	plan.Batches[2].DependsOn = []string{"b"}
	candidate := childPlanCandidate(&plan, &prior)
	text := workflowControlPresentation(candidate, false).text()
	if !strings.Contains(text, "工作区第 2 段：c") {
		t.Fatal("changed dependency omitted current segments", text)
	}
	candidate.Run.Review.ReadinessProposal = &plan
	if text = workflowControlPresentation(candidate, false).text(); strings.Contains(text, "工作区第") {
		t.Fatal("unchanged dependency repeats segments", text)
	}
}

func TestTopologyTextDistinguishesCarriedAndRemovedDraftUnits(t *testing.T) {
	for _, test := range []struct {
		name string
		note developmentplan.PlanNote
		want string
	}{
		{"carried", developmentplan.PlanNote{Draft: "parser", Batch: "input"}, "承接草案单元 parser：开发单元 1"},
		{"carried with reason", developmentplan.PlanNote{Draft: "parser", Batch: "input", Reason: "集中输入职责"}, "承接草案单元 parser：开发单元 1；集中输入职责"},
		{"removed", developmentplan.PlanNote{Draft: "format", Removed: true, Reason: "并入输入职责"}, "删减草案单元 format：并入输入职责"},
	} {
		t.Run(test.name, func(t *testing.T) {
			plan := developmentplan.GranularityReview{Batches: []developmentplan.DevelopmentBatch{{ID: "input", Deliverable: "解析输入"}}, Notes: []developmentplan.PlanNote{test.note}}
			candidate := childPlanCandidate(&plan, nil)
			text := workflowControlPresentation(candidate, false).text()
			if !strings.Contains(text, test.want) {
				t.Fatalf("missing draft disposition %q: %s", test.want, text)
			}
			wrong := "删减草案单元 " + test.note.Draft
			if test.note.Removed {
				wrong = "承接草案单元 " + test.note.Draft
			}
			if strings.Contains(text, wrong) {
				t.Fatalf("draft disposition mislabeled %q: %s", wrong, text)
			}
		})
	}
}
