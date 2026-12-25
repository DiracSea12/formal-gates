package cli

import (
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"reflect"
	"strings"
	"testing"
	"unicode/utf8"

	"formal-gates/internal/app"
	"formal-gates/internal/engine/plan"
	"formal-gates/internal/engine/testkit"
	"formal-gates/internal/engine/workflow"
	"formal-gates/internal/harness"
)

// planProposalFixture offers the proposal to the user as one Ask.
func planProposalFixture(run *app.Run, current, proposal *plan.GranularityReview) {
	differences, descriptions := plan.PlanDifferences(current, proposal)
	run.Review.PlanProposal = &workflow.PlanProposal{Request: "plan", Current: current, Proposal: proposal, Differences: differences, Descriptions: descriptions}
	run.PendingAsks = append(run.PendingAsks, app.PendingAskFace{RequestID: "plan", Control: workflow.ControlReviewFindingDecision, Options: []workflow.AskOption{{ID: "confirm:plan", Label: "采纳"}, {ID: "dismiss:plan", Label: "不采纳"}}})
}

// The whole plan is one item beside the review findings, however many changes
// it makes. The conversation lists every change, and the note says that it also
// takes objections to the plan.
func TestPlanDecisionJoinsTheReviewFindings(t *testing.T) {
	run := admittedReviewFeedbackFixture()
	finding := run.Review.Actions[1].Candidates[0].Findings[0]
	run.PendingAsks = []app.PendingAskFace{{RequestID: "finding", Control: workflow.ControlReviewFindingDecision, Options: []workflow.AskOption{{ID: workflow.AskOptionID("confirm:" + finding.ID), Label: "采纳"}}}}
	unit, added := plan.DevelopmentBatch{ID: "command", Deliverable: "Command", DoD: []plan.DevelopmentCriterion{{ID: "outcome", Description: "草案完成条件"}}}, plan.DevelopmentBatch{ID: "release", Deliverable: "发布命令", RequirementPoints: []string{"AC-001"}, DependsOn: []string{"command"}}
	current := &plan.GranularityReview{Reason: "一个单元", Batches: []plan.DevelopmentBatch{unit}}
	unit.DoD = []plan.DevelopmentCriterion{{ID: "outcome", Description: "提案完成条件"}}
	proposal := &plan.GranularityReview{Reason: "两个单元", Batches: []plan.DevelopmentBatch{unit, added}, Notes: []plan.PlanNote{{Batch: "release", Reason: "发布与实现分开验证"}}}
	note := func() string {
		_, reports := workflowReviewDecisionText(run)
		pending, err := pendingReviewFindings(run, reports)
		if err != nil {
			t.Fatal(err)
		}
		fields := workflowReviewGroupForm(pending).RequestedSchema["properties"].(map[string]any)
		return fields["note"].(map[string]any)["description"].(string)
	}
	if strings.Contains(note(), "计划") {
		t.Fatal("the note mentions a plan that is not being decided", note())
	}
	planProposalFixture(&run, current, proposal)
	feedback, reports := workflowReviewDecisionText(run)
	for _, text := range []string{
		"采纳就整份换成改动后的计划，不采纳就保持原来的计划", "完成条件：", "「草案完成条件」改为「提案完成条件」", "新增开发单元「发布命令」", "发布与实现分开验证", "主工作区", "等待「Command」完成", "以下只改说明文字：", "两个单元",
	} {
		if strings.Count(feedback, text) != 1 {
			t.Fatalf("%q is not stated once:\n%s", text, feedback)
		}
	}
	if len(reports) != 2 || !reports[1].NeedsPresentation {
		t.Fatal("the plan must be presented once before its decision", reports)
	}
	pending, err := pendingReviewFindings(run, reports)
	if err != nil || len(pending) != 2 || pending[0].plan || !pending[1].plan {
		t.Fatal("the finding and the plan were not grouped in presentation order", pending, err)
	}
	form := workflowReviewGroupForm(pending)
	fields := form.RequestedSchema["properties"].(map[string]any)
	if len(fields) != 3 || len(form.Questions) != 0 || len(form.RequestedSchema["required"].([]string)) != 0 || !strings.Contains(form.Message, "勾选的会采纳，不勾选的不采纳") {
		t.Fatal("the finding and the plan must share one form of adopted items and a note", form)
	}
	assertPlanConfirmationBudget(t, form.Message)
	for index, title := range []string{pending[0].title(), "第2项：开发计划改动"} {
		entry := fields[workflowReviewField(index)].(map[string]any)
		number := fmt.Sprintf("第%d项：", index+1)
		if entry["type"] != "boolean" || entry["default"] != true || entry["title"] != title || !strings.HasPrefix(title, number) || !strings.HasPrefix(reports[index].problem, number) {
			t.Fatal("the item does not match its numbered text in chat", entry, reports[index].problem)
		}
	}
	if !strings.Contains(note(), "对计划有异议也写在这里") {
		t.Fatal("the note does not say that it takes objections to the plan", note())
	}
	if title := workflowReviewAskPosition(run.Review, run.PendingAsks[1]); title != "开发计划改动" {
		t.Fatal("the plan question is not named", title)
	}
}

// A plan adopted without a question is still told to the user, and needs no answer.
func TestPlanNoticeNeedsNoDecision(t *testing.T) {
	current := &plan.GranularityReview{Reason: "一个单元", Batches: []plan.DevelopmentBatch{{ID: "command", Deliverable: "命令"}}}
	reworded, revised := *current, *current
	reworded.Reason = "合并后一次验证"
	revised.Batches = []plan.DevelopmentBatch{{ID: "command", Deliverable: "共用规则"}}
	for _, test := range []struct {
		name    string
		plan    *plan.GranularityReview
		revised bool
		want    []string
	}{
		{"descriptions", &reworded, false, []string{"只改了说明文字", "不需要决定", "合并后一次验证"}},
		{"revised", &revised, true, []string{"已按你的决定改好开发计划并直接采用", "共用规则"}},
		{"revised back to the proposal", current, true, []string{"已按你的决定改好开发计划并直接采用", "没有差别"}},
	} {
		t.Run(test.name, func(t *testing.T) {
			differences, descriptions := plan.PlanDifferences(current, test.plan)
			run := app.Run{Review: app.ReviewFace{PlanNotice: &workflow.PlanNotice{Action: "review", Plan: test.plan, Revised: test.revised, Differences: differences, Descriptions: descriptions}}}
			shown, reports := workflowReviewDecisionText(run)
			for _, text := range test.want {
				if !strings.Contains(shown, text) {
					t.Fatalf("missing %q:\n%s", text, shown)
				}
			}
			if len(reports) != 1 || reports[0].number != 0 || reports[0].plan {
				t.Fatal("an adopted plan was offered for a decision", reports)
			}
		})
	}
}

func TestPlanDifferenceShowsChangedItemsInOrder(t *testing.T) {
	first := plan.DevelopmentCriterion{ID: "print", Description: "正常输出"}
	middle := plan.DevelopmentCriterion{ID: "error", Description: "输出错误说明"}
	last := plan.DevelopmentCriterion{ID: "cancel", Description: "取消时保留原任务"}
	revised := middle
	revised.Description = "错误说明只写入标准错误"
	added := revised
	added.ID = "stderr"
	draft := plan.GranularityReview{Batches: []plan.DevelopmentBatch{{ID: "command", DoD: []plan.DevelopmentCriterion{first, middle, last}}}}
	for _, test := range []struct {
		name     string
		criteria []plan.DevelopmentCriterion
		want     string
	}{
		{"edit", []plan.DevelopmentCriterion{first, revised, last}, "第 2 项「输出错误说明」改为「错误说明只写入标准错误」"},
		{"insert", []plan.DevelopmentCriterion{first, added, middle, last}, "从第 2 项起加入「错误说明只写入标准错误」"},
		{"remove", []plan.DevelopmentCriterion{first, last}, "删除原第 2 项「输出错误说明」"},
		{"reorder", []plan.DevelopmentCriterion{first, last, middle}, "「输出错误说明」、「取消时保留原任务」改为「取消时保留原任务」、「输出错误说明」"},
		{"edit after shift", []plan.DevelopmentCriterion{first, last, revised}, "「输出错误说明」、「取消时保留原任务」改为「取消时保留原任务」、「错误说明只写入标准错误」"},
	} {
		t.Run(test.name, func(t *testing.T) {
			proposal := plan.GranularityReview{Batches: []plan.DevelopmentBatch{{ID: "command", DoD: test.criteria}}}
			differences, descriptions := plan.PlanDifferences(&draft, &proposal)
			if len(differences) != 1 || len(descriptions) != 0 {
				t.Fatalf("expected one criteria difference, got %v and %v", differences, descriptions)
			}
			shown := workflowPlanChangesText(&proposal, differences, nil)
			if !strings.Contains(shown, test.want) || strings.Contains(shown, first.Description) || strings.Contains(shown, "error：") {
				t.Fatalf("unexpected changed criteria:\n%s", shown)
			}
		})
	}
}

func TestPlanDifferenceRemovesTheRepeatedTailWithoutChangingOrder(t *testing.T) {
	shown := workflowPlanValueChange([]string{"输入", "输出", "输入"}, []string{"输入", "输出"}, nil)
	if !strings.Contains(shown, "删除原第 3 项「输入」") || strings.Contains(shown, "输出") || strings.Contains(shown, "改为") {
		t.Fatal("removing the repeated tail reported another change", shown)
	}
}

func TestPlanCheckDifferenceShowsWhatWillBeCheckedBeforeAndAfter(t *testing.T) {
	unit := plan.DevelopmentBatch{ID: "labels", Deliverable: "特殊输入测试", Checks: []plan.DevelopmentCheck{
		{ID: "syntax", Purpose: plan.CheckFullBuild, Command: "node --check labels.mjs", Goal: "只检查命令的语法"},
		{ID: "behavior", Command: "node --test labels.test.mjs", Goal: "运行特殊输入测试，核对退出码和输出"},
	}}
	changed := unit
	changed.Checks = []plan.DevelopmentCheck{
		{ID: "project-syntax", Purpose: plan.CheckFullBuild, Command: "node syntax.mjs", Goal: "检查现有命令、原测试和新增测试的语法"},
		unit.Checks[1],
	}
	second, secondChanged := unit, changed
	second.ID, second.Deliverable = "spacing", "空白输入测试"
	secondChanged.ID, secondChanged.Deliverable = second.ID, second.Deliverable
	draft := &plan.GranularityReview{Batches: []plan.DevelopmentBatch{unit, second}, Reason: "按新增文件安排验证"}
	proposal := &plan.GranularityReview{Batches: []plan.DevelopmentBatch{changed, secondChanged}, Reason: "一并验证完整交付"}
	var run app.Run
	planProposalFixture(&run, draft, proposal)
	if differences := run.Review.PlanProposal.Differences; len(differences) != 2 || differences[0].Field != "checks" || differences[1].Field != "checks" {
		t.Fatalf("expected the changed check of each unit, got %+v", differences)
	}
	shown, _ := workflowReviewDecisionText(run)
	for _, value := range []string{draft.Reason, proposal.Reason, "特殊输入测试", "空白输入测试", "只检查命令的语法", "检查现有命令、原测试和新增测试的语法"} {
		if !strings.Contains(shown, value) {
			t.Fatalf("missing %q from review conversation:\n%s", value, shown)
		}
	}
	for _, value := range []string{plan.CheckFullBuild, "node ", unit.Checks[1].Goal} {
		if strings.Contains(shown, value) {
			t.Fatalf("unneeded execution detail %q in review conversation:\n%s", value, shown)
		}
	}
}

func assertPlanConfirmationBudget(t *testing.T, message string) {
	t.Helper()
	title, summary, ok := strings.Cut(message, "\n\n")
	if !ok || utf8.RuneCountInString(title) > 12 || utf8.RuneCountInString(summary) > 48 || strings.ContainsAny(title+summary, "\r\n") || !strings.HasSuffix(summary, "。") {
		t.Fatalf("window needs a title of up to 12 characters and a complete summary of up to 48: %q", message)
	}
}

func TestPlanCheckDifferenceShowsOnlyTheChangedCommandForAnUnchangedGoal(t *testing.T) {
	goal := "核对完整命令的语法"
	draft := &plan.GranularityReview{Batches: []plan.DevelopmentBatch{{ID: "syntax", Checks: []plan.DevelopmentCheck{
		{ID: "existing", Command: "syntax check source", Goal: goal},
		{ID: "retained", Command: "syntax check retained", Goal: goal},
	}}}}
	unit := draft.Batches[0]
	unit.Checks = append([]plan.DevelopmentCheck(nil), unit.Checks...)
	unit.Checks[0].Command = "syntax check all"
	proposal := &plan.GranularityReview{Batches: []plan.DevelopmentBatch{unit}}
	differences, _ := plan.PlanDifferences(draft, proposal)
	if len(differences) != 1 {
		t.Fatalf("expected one check difference, got %+v", differences)
	}
	shown := workflowPlanChangesText(proposal, differences, nil)
	if !strings.Contains(shown, "syntax check source") || !strings.Contains(shown, "syntax check all") || strings.Contains(shown, "syntax check retained") {
		t.Fatalf("wrong commands for the changed check:\n%s", shown)
	}
}

func TestPlanConfirmationShowsEveryChangeAndBindsItsSource(t *testing.T) {
	const changedUnits = 13
	const reviewFix = "在开发指引里补齐取消示例。"
	run := admittedReviewFeedbackFixture()
	finding := &run.Review.Actions[1].Candidates[0].Findings[0]
	finding.Evidence.SuggestedChange = reviewFix
	run.PendingAsks = append(run.PendingAsks, app.PendingAskFace{
		RequestID: finding.ID, Control: workflow.ControlReviewFindingDecision,
		Options: []workflow.AskOption{{ID: workflow.AskOptionID("confirm:" + finding.ID), Label: "采纳"}},
	})
	var draft, proposal plan.GranularityReview
	for number := 1; number <= changedUnits; number++ {
		unit := plan.DevelopmentBatch{ID: fmt.Sprintf("unit-%02d", number), Deliverable: "原交付"}
		draft.Batches = append(draft.Batches, unit)
		unit.Deliverable = fmt.Sprintf("更新第 %02d 项交付", number)
		proposal.Batches = append(proposal.Batches, unit)
	}
	planProposalFixture(&run, &draft, &proposal)
	_, reports := workflowReviewDecisionText(run)
	pending, err := pendingReviewFindings(run, reports)
	if err != nil {
		t.Fatal(err)
	}
	items := presentedReviewItems(pending)
	if len(items) != 2 || items[0].fix != reviewFix {
		t.Fatal("the group is missing the finding or the plan", items)
	}
	values := workflowConfirmationValues(run)
	streams := IO{nativeCall: intakeFixtureCaller(t), nativeForm: func(any) error { return nil }}
	var prepared *workflowControlFeedbackRequired
	if err := requireWorkflowConfirmation(streams, workflowInlineRun{}, values, items); !errors.As(err, &prepared) || len(prepared.sources) != len(items) {
		t.Fatal("preparation lost a source", err)
	}
	if strings.Count(prepared.feedback, reviewFix) != 1 {
		t.Fatalf("the original review fix should appear once in the prepared decision:\n%s", prepared.feedback)
	}
	for number := 1; number <= changedUnits; number++ {
		// Each unit is named once and its new delivery stated once.
		if text := fmt.Sprintf("更新第 %02d 项交付", number); strings.Count(prepared.feedback, text) != 2 {
			t.Fatalf("missing the change of unit %d:\n%s", number, prepared.feedback)
		}
	}
	marker := prepared.sources[0][workflowPreparedConfirmation]
	for index, item := range items {
		source := maps.Clone(prepared.sources[index])
		if marker == "" || source[workflowPreparedConfirmation] != marker {
			t.Fatal("confirmation did not bind each source to its prepared body", source)
		}
		delete(source, workflowPreparedConfirmation)
		if !maps.Equal(source, item.source) {
			t.Fatal("confirmation changed an original source", source, item.source)
		}
	}
	recordConfirmationProof(t, run, *streams.nativeCall, "drive", preparedReply(prepared))
	if err := requireWorkflowConfirmation(streams, workflowInlineRun{}, values, items); err != nil {
		t.Fatal("the displayed body and all original sources did not satisfy the confirmation boundary", err)
	}
	items[1].source = items[0].source
	if err := requireWorkflowConfirmation(streams, workflowInlineRun{}, values, items); !errors.As(err, &prepared) {
		t.Fatal("matching prose accepted a changed original source", err)
	}
}

func TestPlanDifferenceNamesExecutionCapability(t *testing.T) {
	draft := plan.GranularityReview{Batches: []plan.DevelopmentBatch{{ID: "deliver", Deliverable: "交付演示"}}}
	proposal := draft
	proposal.Batches = []plan.DevelopmentBatch{{ID: "deliver", Deliverable: "交付演示", ExecutionRequirements: []string{"USER_INTERACTION"}}}
	differences, _ := plan.PlanDifferences(&draft, &proposal)
	if len(differences) != 1 {
		t.Fatalf("expected one changed capability, got %+v", differences)
	}
	if text := workflowPlanChangesText(&proposal, differences, nil); !strings.Contains(text, "向用户提问") || strings.Contains(text, "USER_INTERACTION") {
		t.Fatal("the visible explanation did not name the capability in everyday language", text)
	}
}

func TestPlanFormAdoptsOrKeepsTheDecisionOpen(t *testing.T) {
	if testkit.RunNativePackageTest(t) {
		return
	}
	for _, action := range []string{"accept", "cancel"} {
		t.Run(action, func(t *testing.T) {
			root := t.TempDir()
			f := startReviewCodeModeRun(t, root)
			workflowTopologyFixture(t, f, root, &plan.TopologyDecision{Decision: "no-split"})
			run, err := f.Show()
			if err != nil {
				t.Fatal(err)
			}
			streams := reviewPresentedCaller(t, run)
			forms := 0
			var shown string
			streams.nativeForm = func(value any) error {
				forms++
				form := value.(*harness.Form)
				fields := form.RequestedSchema["properties"].(map[string]any)
				if len(run.PendingAsks) != 1 || len(fields) != 2 || len(form.Questions) != 0 || !strings.Contains(shown, "新增开发单元") || !strings.Contains(shown, "需求文件里还没有开发计划") {
					t.Fatal("the plan was not one item explained in the conversation", fields, shown)
				}
				if !strings.HasPrefix(form.Message, "确认开发计划改动\n\n") || !strings.Contains(form.Message, "勾选的会采纳，不勾选的不采纳") {
					t.Fatal("plan disposition did not explain the two choices", form.Message)
				}
				if title := fields[workflowReviewField(0)].(map[string]any)["title"].(string); title != "第1项：开发计划改动" || !strings.Contains(shown, title) {
					t.Fatal("the item does not match the numbered plan in conversation", title, shown)
				}
				content := map[string]any{}
				form.Action = action
				form.Content, _ = json.Marshal(content)
				return nil
			}
			shown = displayReviewFixture(t, &streams, f, run)
			changed, err := confirmPendingWorkflowDecisions(streams, f, run)
			if forms != 1 {
				t.Fatal("plan disposition opened multiple forms", forms)
			}
			if action == "cancel" {
				after, showErr := f.Show()
				if changed || err == nil || showErr != nil || after.Revision != run.Revision || !reflect.DeepEqual(after.PendingAsks, run.PendingAsks) || after.Review.RouteConfirmed || after.FlowProgress.PlanConfirmed {
					t.Fatal("cancel adopted the plan", err)
				}
				return
			}
			if !changed || err != nil {
				t.Fatal("plan disposition failed", err)
			}
			reopened, err := testDependencies().Open(root, run.RunID)
			if err != nil {
				t.Fatal(err)
			}
			after, err := reopened.Show()
			if err != nil || !after.FlowProgress.PlanConfirmed || !after.Review.RouteConfirmed || len(after.PendingAsks) != 0 {
				t.Fatal("one response did not bind the durable plan", err)
			}
		})
	}
}
