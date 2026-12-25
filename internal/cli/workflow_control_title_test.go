package cli

import (
	"strings"
	"testing"
	"unicode/utf8"

	"formal-gates/internal/app"
	developmentplan "formal-gates/internal/engine/plan"
	"formal-gates/internal/engine/workflow"
	"formal-gates/internal/harness"
)

func TestHostControlRequestWindowContainsOnlyTitleAndSummary(t *testing.T) {
	candidate := app.ControlCandidate{
		Input: app.ControlInput{Reason: strings.Repeat("完整理由\n", 100)},
		Event: workflow.Event{Request: &workflow.RequestPayload{Control: workflow.ControlAbort, Options: []workflow.AskOption{{ID: "abort", Label: "终止流程"}}}},
	}
	called := false
	confirm := hostControlConfirmation(IO{Application: testDependencies(), Services: testExecutionServices(), confirmation: func(value any) error {
		called = true
		form, ok := value.(*harness.Form)
		if !ok {
			t.Fatal("request confirmation is not a native form", value)
		}
		title, summary, card := strings.Cut(form.Message, "\n\n")
		if !card || title != "终止流程" || summary == "" || strings.ContainsAny(summary, "\r\n") ||
			utf8.RuneCountInString(summary) > workflowConfirmationSummaryLimit || strings.Contains(form.Message, "完整理由") {
			t.Fatal("request confirmation included payload", value)
		}
		return nil
	}})
	if err := confirm(candidate); err != nil || !called {
		t.Fatal(called, err)
	}
}

func TestChildPlanDifferenceTextNamesFieldsAndRemovedCheckpoints(t *testing.T) {
	prior := developmentplan.GranularityReview{
		VerificationTier: "CHECKPOINT", CheckpointGroups: [][]string{{"storage"}, {"cli"}}, CheckpointReason: "分组验证",
		Batches: []developmentplan.DevelopmentBatch{{ID: "storage", Deliverable: "存储接口", Subtasks: []developmentplan.DevelopmentSubtask{{ID: "write", Description: "写入原文件"}}}, {ID: "cli", Deliverable: "命令入口"}},
	}
	plan := prior
	plan.VerificationTier, plan.CheckpointGroups, plan.CheckpointReason = "FINAL", nil, ""
	plan.Batches = []developmentplan.DevelopmentBatch{{ID: "storage", Deliverable: "存储接口", Subtasks: []developmentplan.DevelopmentSubtask{{ID: "write", Description: "原子写入文件"}}, DoD: []developmentplan.DevelopmentCriterion{{ID: "complete", Description: "持久化完整载荷"}}, Checks: []developmentplan.DevelopmentCheck{{ID: "storage", Purpose: developmentplan.CheckEdit, Command: "go test ./storage", Goal: "核对恢复"}}}, prior.Batches[1]}
	candidate := childPlanCandidate(&plan, &prior)
	text := workflowControlPresentation(candidate, false).text()
	for _, value := range []string{"写入原文件", "原子写入文件", "持久化完整载荷", "核对恢复（每次编辑后验证）", "第 1 组验收存储接口，第 2 组验收命令入口", "完成开发后统一验收"} {
		if !strings.Contains(text, value) {
			t.Fatalf("missing readable plan field %q: %s", value, text)
		}
	}
	if strings.ContainsAny(text, "{}[]") || strings.Contains(text, "write：") || strings.Contains(text, "complete：") || strings.Contains(text, "分组验证") || strings.Contains(text, "go test ./storage") || strings.Contains(text, developmentplan.CheckEdit) {
		t.Fatal("plan text contains internal IDs or superseded plan details", text)
	}
}
