package cli

import (
	"strings"
	"testing"

	"formal-gates/internal/app"
	"formal-gates/internal/engine/definition"
	"formal-gates/internal/engine/qa"
	"formal-gates/internal/engine/workflow"
)

// The main agent reads the full exchange on every disputed place, with only the
// judgments that are open to it.
func TestDisputedCasesAreHandedOverWithTheirExchange(t *testing.T) {
	manifest := qa.AcceptanceManifest{
		Sources: []string{"REQ-001"}, Points: []qa.AcceptancePoint{{PointID: "AC-001"}},
		SharedSteps: []qa.SharedStep{{ID: "prepare"}},
		Cases: []qa.AcceptanceCase{
			{CaseID: "case-other", Oracle: "另一条的判据"},
			{CaseID: "case-kept", Preconditions: "已有原文件", Steps: "写入中途断开", Oracle: "原文件不变"},
		},
	}
	position := func(group qa.ReviewGroup, id string) workflow.CasePosition {
		return workflow.CasePosition{Group: group, ID: id}
	}
	kept := workflow.CaseDispute{Mode: qa.ReviewBlackbox, Position: position(qa.ReviewCase, "case-kept"), Number: 2, Manifest: manifest,
		Decisions: []string{workflow.FindingDismissed, workflow.FindingReassigned},
		Exchange: []qa.CaseExchange{
			{Finding: qa.ReviewDecision{Reason: "断开的时机不受控。", Basis: "中途失败时保留原文件", Trial: `{"exitCode":3}`}, Answer: &qa.CaseAnswer{Reason: "命令自带断开点。"}},
			{Finding: qa.ReviewDecision{Reason: "断开点在写入之前。", Basis: "中途失败时保留原文件"}, Answer: &qa.CaseAnswer{Accept: true, Reason: "改到写入一半。"}, Ruling: &qa.CaseRuling{Decision: workflow.FindingNew, Reason: "换故障注入。"}},
		}}
	step := workflow.CaseDispute{Mode: qa.ReviewBlackbox, Position: position(qa.ReviewSharedStep, "prepare"), Number: 1, Manifest: manifest, Decisions: []string{workflow.FindingDismissed},
		Exchange: []qa.CaseExchange{{Executed: true, Finding: qa.ReviewDecision{Reason: "执行时跑不起来：准备命令的退出码是 1", Trial: "退出码：1"}}}}
	source := workflow.CaseDispute{Mode: qa.ReviewBlackbox, Position: position(qa.ReviewSource, "REQ-001"), Number: 1, Manifest: manifest, Decisions: []string{workflow.FindingDismissed},
		Exchange: []qa.CaseExchange{{Finding: qa.ReviewDecision{Reason: "直接覆盖原文件时测试仍通过。", Basis: "中途失败时保留原文件", Trial: `{"argv":["python","-"]}`}, Answer: &qa.CaseAnswer{Reason: "另有用例。"}}}}

	message, text := workflowDisputeWork([]workflow.CaseDispute{kept, step, source})
	for _, choice := range []string{workflow.FindingDismissed, workflow.FindingRequirement, workflow.FindingNew, workflow.FindingReassigned, workflow.FindingDeferred} {
		open := choice == workflow.FindingDismissed || choice == workflow.FindingReassigned
		if strings.Contains(message, "\n- "+choice+"：") != open {
			t.Errorf("%s explained, want %t:\n%s", choice, open, message)
		}
	}
	for _, want := range []string{
		"【第 1 处】黑盒 第 2 条用例。可选：DISMISSED、REASSIGNED", "【第 2 处】黑盒 第 1 个共享步骤。可选：DISMISSED", "【第 3 处】黑盒 REQ-001 的覆盖。可选：DISMISSED",
		"前提：已有原文件\n步骤：写入中途断开\n判据：原文件不变",
		"第 1 轮意见：断开的时机不受控。\n依据：中途失败时保留原文件\n试跑：{\"exitCode\":3}\n设计者答复：不采纳。命令自带断开点。",
		"第 1 轮：执行时跑不起来：准备命令的退出码是 1\n执行记录：退出码：1",
		"第 1 轮意见：直接覆盖原文件时测试仍通过。\n依据：中途失败时保留原文件\n试跑：{\"argv\":[\"python\",\"-\"]}\n设计者答复：不采纳。另有用例。",
		"第 2 轮意见：断开点在写入之前。\n依据：中途失败时保留原文件\n此前裁决：NEW。换故障注入。\n设计者答复：采纳。改到写入一半。",
	} {
		if strings.Count(text, want) != 1 {
			t.Errorf("%q is not stated once:\n%s", want, text)
		}
	}
	for _, unrelated := range []string{"case-kept", "case-other", "prepare", "另一条的判据"} {
		if strings.Contains(text, unrelated) {
			t.Errorf("the hand-over holds %q:\n%s", unrelated, text)
		}
	}
}

// Every judgment is told in plain words and asks for no reply.
func TestCaseRulingsAreToldInPlainWords(t *testing.T) {
	outcomes := map[string]string{
		workflow.FindingDismissed:   "意见不成立，这一处按通过处理。",
		workflow.FindingNew:         "问题成立，换一种做法重写后再审。",
		workflow.FindingDeferred:    "问题成立，本次不验证这一处，完成时会列明。",
		workflow.FindingReassigned:  "改由白盒用例验证。",
		workflow.FindingRequirement: "需要先修改需求或方案，改好后请你确认。",
		workflow.FindingReturned:    "用例写错了，已退回设计者修订，复审后重新验证。",
	}
	var rulings []workflow.RuledCase
	for decision := range outcomes {
		rulings = append(rulings, workflow.RuledCase{Name: "黑盒第 2 条用例", Finding: "意见 " + decision + " 的内容", Verifier: qa.ReviewWhitebox,
			Ruling: qa.CaseRuling{Decision: decision, ID: "case-kept", Reason: "对应的理由"}})
	}
	text := workflowRulingsText(rulings)
	if !strings.HasPrefix(text, "有几处没通过的地方，主代理裁决如下。流程继续，不用回复；不同意可以直接说。\n\n") || strings.Contains(text, "case-kept") {
		t.Fatal(text)
	}
	for decision, outcome := range outcomes {
		want := "黑盒第 2 条用例\n问题：意见 " + decision + " 的内容\n裁决：" + outcome + "\n理由：对应的理由"
		if strings.Count(text, want) != 1 {
			t.Errorf("%q is not stated once:\n%s", want, text)
		}
	}
}

// A unit handed back unfinished again shows both results of its failed check, and
// explains only the judgments that are open.
func TestUnfinishedDevelopmentIsHandedOverWithBothResults(t *testing.T) {
	failed := workflow.WorkDispute{Unit: "开发单元“折扣计算”", Returns: 2, Summary: "折扣功能已完成。", Check: "npm test", Failure: "退出码：1\nstdout：fail 2", AtStart: &workflow.StartRun{Run: "退出码：1\nstdout：fail 1"},
		Decisions: []string{workflow.FindingNew, workflow.FindingDeferred}}
	broken := failed
	broken.AtStart, broken.Decisions = &workflow.StartRun{Passed: true, Run: "退出码：0"}, []string{workflow.FindingNew}
	left := workflow.WorkDispute{Unit: "返修", Returns: 3, Summary: "构建通过。", RemainingWork: "接受既有失败还是修。", Decisions: []string{workflow.FindingNew}}
	message, text := workflowUnfinishedWork([]workflow.WorkDispute{failed, broken, left})
	if !strings.Contains(message, "findings 恰好 3 项") || !strings.Contains(message, "\n- DEFERRED：改动前就有的失败") || strings.Contains(message, "REQUIREMENT") {
		t.Fatal(message)
	}
	for _, want := range []string{
		"【第 1 处】开发单元“折扣计算”，已交回 2 次。可选：NEW、DEFERRED\n开发者的说明：折扣功能已完成。\n没通过的检查：npm test\n改动后：\n退出码：1\nstdout：fail 2\n改动前：\n退出码：1\nstdout：fail 1",
		"stdout：fail 2\n改动前：通过",
		"【第 3 处】返修，已交回 3 次。可选：NEW\n已完成：构建通过。\n剩余工作：接受既有失败还是修。\n这次交回后没有执行检查。",
	} {
		if strings.Count(text, want) != 1 {
			t.Errorf("%q is not stated once:\n%s", want, text)
		}
	}
	told := workflowRulingsText([]workflow.RuledCase{{Work: true, Name: "开发单元“折扣计算”的检查 npm test", Finding: "折扣功能已完成。", Ruling: qa.CaseRuling{Decision: workflow.FindingDeferred, Reason: "两次只有这一项失败"}}})
	if !strings.HasSuffix(told, "裁决：改动前就有，本次不处理，完成时会列明。\n理由：两次只有这一项失败") {
		t.Fatal(told)
	}
}

// Stopped work states what its worker reported, or how often it returned
// nothing usable and what the program found.
func TestStoppedWorkIsHandedOverWithItsOriginal(t *testing.T) {
	reported := workflow.WorkDispute{Unit: "黑盒用例设计", Decisions: []string{workflow.FindingNew, workflow.FindingRequirement},
		Stopped: &workflow.StoppedWork{Status: "RUNTIME_ERROR", Reason: "没有写空输入的退出码。", FailureClass: definition.FailureAgentRecoverable, BlockingFact: "MISSING_CONFIRMED_DECISION"}}
	spent := workflow.WorkDispute{Unit: "黑盒用例执行", Decisions: []string{workflow.FindingNew, workflow.FindingReturned},
		Stopped: &workflow.StoppedWork{Failures: 3, Status: "REJECTED_INVALID_RESULT", Reason: "VALIDATION_EVIDENCE_REJECTED: 报告缺少签名"}}
	message, text := workflowUnfinishedWork([]workflow.WorkDispute{reported, spent})
	for _, want := range []string{"findings 恰好 2 项", "\n- NEW：", "不得带实现内容", "\n- RETURNED：", "\n- REQUIREMENT："} {
		if strings.Count(message, want) != 1 {
			t.Errorf("%q is not stated once:\n%s", want, message)
		}
	}
	if strings.Contains(message, "DEFERRED") {
		t.Error("a judgment that is open nowhere is explained", message)
	}
	for _, want := range []string{
		"【第 1 处】黑盒用例设计，执行者上报做不下去（MISSING_CONFIRMED_DECISION）。可选：NEW、REQUIREMENT\n执行者原文：没有写空输入的退出码。",
		"【第 2 处】黑盒用例执行，3 次执行都没有交回可用的结果。可选：NEW、RETURNED\n程序检查原文：报告缺少签名",
	} {
		if strings.Count(text, want) != 1 {
			t.Errorf("%q is not stated once:\n%s", want, text)
		}
	}
}

// Review findings that wait for the user are decided in the window.
func TestConversationSendsReviewFindingsToTheWindow(t *testing.T) {
	ask := app.PendingAskFace{RequestID: "product", Control: workflow.ControlReviewFindingDecision}
	value := workflowConsumption{Boundary: workflowAsk, Run: app.Run{RunID: "run", PendingAsks: []app.PendingAskFace{ask}}}
	if text := value.conversation(nil, "run").text(); !strings.Contains(text, "专用确认窗口") {
		t.Fatal(text)
	}
}
