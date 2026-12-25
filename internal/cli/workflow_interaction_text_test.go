package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	uv "github.com/charmbracelet/ultraviolet"
	"os"
	"reflect"
	"strings"
	"testing"

	"formal-gates/internal/app"
	"formal-gates/internal/engine/definition"
	"formal-gates/internal/engine/workflow"
	"formal-gates/internal/harness"
	"formal-gates/internal/host"
)

// workflowConsumptionText is what the conversation that owns a run reads after
// consuming it.
func workflowConsumptionText(value workflowConsumption) string {
	return value.conversation(nil, value.Run.RunID).text()
}

func TestWorkflowForegroundFeedbackOwnsReadableResponse(t *testing.T) {
	run := originalReviewFeedbackFixture()
	child := run
	child.RunID = "child-run"
	for _, foreground := range []string{"当前只需决定是否采用这版材料。", workflowReviewConversationText(run)} {
		value := workflowConsumption{Run: run, Boundary: workflowHostFeedback, Feedback: foreground, Children: map[string]workflowConsumption{child.RunID: {Run: child}}}
		if text := workflowConsumptionText(value); text != foreground {
			t.Fatal("the foreground question lost its own text or gained other content", text)
		}
	}
	run.PendingAsks = []app.PendingAskFace{{RequestID: "original-abort", Control: workflow.ControlAbort, Options: []workflow.AskOption{{ID: "abort", Label: "终止流程"}, {ID: "decline", Label: "保留当前流程"}}}}
	text := workflowConsumptionText(workflowConsumption{Run: run, Boundary: workflowAsk})
	if strings.Contains(text, "Original concern") || !strings.Contains(text, "终止当前流程") || !strings.Contains(text, "\n- 终止流程") || !strings.Contains(text, "\n- 保留当前流程") {
		t.Fatal("next boundary repeated background review or lost actual choices", text)
	}
}

func TestWorkflowForegroundFeedbackRetainsOriginalReplies(t *testing.T) {
	const foreground = "当前问题及建议改法。"
	const parentText = "  主运行原话。\n保留末尾空白。  "
	const childText = "  子运行原话。\n也保留末尾空白。  "
	child := workflowConsumption{Run: app.Run{RunID: "child"}}
	child.appendUserReply(workflowUserReply{RunID: "child", RequestID: "child-request", Reason: childText, Accepted: true})
	parent := workflowConsumption{Run: app.Run{RunID: "parent"}, Boundary: workflowHostFeedback, Feedback: foreground, Children: map[string]workflowConsumption{"child": child}}
	parent.appendUserReply(workflowUserReply{RunID: "parent", RequestID: "parent-request", Reason: parentText, Accepted: true})
	text := workflowConsumptionText(parent)
	for _, want := range []string{foreground, parentText, childText} {
		if strings.Count(text, want) != 1 {
			t.Fatal("feedback hid or duplicated an original reply", want, text)
		}
	}
}

func TestWorkflowAggregatePresentationPreservesEachBoundary(t *testing.T) {
	const question = "当前问题及建议改法。"
	const reply = "  原生回答原文。\n保留空白。  "
	material := mustJSON(t, map[string]string{"prompt": strings.Repeat("完整执行材料", 1000)})
	runs := map[string]workflowConsumption{
		"active": {Run: app.Run{RunID: "active"}, Boundary: workflowHostActionBoundary, Operations: []workflow.ExecutionOperation{{Request: material}}},
		"ask": {Run: app.Run{RunID: "ask", PendingAsks: []app.PendingAskFace{{RequestID: "abort", Control: workflow.ControlAbort,
			Options: []workflow.AskOption{{ID: "abort", Label: "终止流程"}, {ID: "decline", Label: "保留流程"}}}}}, Boundary: workflowAsk},
		"feedback": {Run: app.Run{RunID: "feedback"}, Boundary: workflowHostFeedback, Feedback: question, FeedbackProblem: "原反馈送达失败",
			UserReply: &workflowUserReply{RunID: "feedback", Reason: reply}},
	}
	text := workflowRunsConversation(runs).text()
	for _, want := range []string{"流程：active", "流程正在自行推进，没有要你做的事。本次调用结束后，再次调用 drive 等待结果。", "流程：ask", "- 保留流程", "- 终止流程", question, "原反馈送达失败", reply} {
		if strings.Count(text, want) != 1 {
			t.Fatal("aggregate hid or repeated a current boundary", want, text)
		}
	}
	if strings.Contains(text, "完整执行材料") {
		t.Fatal("aggregate presentation repeated execution material")
	}
}

// An opened revision leaves the user nothing to choose until the main agent
// has delivered it.
func TestWorkflowFeedbackLeavesOpenRevisionToMainAgent(t *testing.T) {
	const question = "需求修订已经写好，由你决定是否采用。"
	revision := app.PendingAskFace{RequestID: "revision", Control: workflow.ControlRequestRequirementChange, Options: []workflow.AskOption{{ID: "proceed", Label: "确认修订后的需求"}, {ID: "abort", Label: "保留当前需求"}}}
	for _, test := range []struct {
		name     string
		prepared bool
		others   []app.PendingAskFace
		headline string
	}{
		{"opened", false, nil, "流程正在等待需求修订"},
		{"beside another decision", false, []app.PendingAskFace{{RequestID: "abort", Control: workflow.ControlAbort}}, "流程正在等待决定。"},
		{"complete revision", true, nil, "流程正在等待决定。"},
	} {
		ask := revision
		if test.prepared {
			ask.Package = &workflow.RequirementDecisionPackage{}
		}
		run := app.Run{RunID: "run", PendingAsks: append([]app.PendingAskFace{ask}, test.others...), PendingRequirementAsk: &ask}
		result := workflowConsumption{Run: run, Boundary: workflowAsk}
		for name, text := range map[string]string{
			"drive":             workflowConsumptionText(result),
			"worker operations": workflowRunsConversation(map[string]workflowConsumption{"run": result}).text(),
			"workflow_next":     workflowStateText([]app.Run{run}),
		} {
			t.Run(test.name+"/"+name, func(t *testing.T) {
				if name != "workflow_next" && !strings.Contains(text, test.headline) {
					t.Fatal("wrong boundary headline", text)
				}
				if strings.Contains(text, question) != test.prepared {
					t.Fatal("wrong revision choices", text)
				}
			})
		}
	}
}

func TestWorkflowOperationFeedbackPreservesBlockedDuty(t *testing.T) {
	action := "original-development-action"
	const reason = "HOST_PERMISSION_UNAVAILABLE: the original controller cannot supply command permissions"
	task := workflow.TaskKey{Node: "validation", Step: "development.worker", Scope: "core"}
	run := app.Run{
		RunID:     "original-run",
		Attempts:  map[workflow.TaskKey]workflow.Attempt{task: {IssuedAction: workflow.IssuedAction{ActionID: action, Task: task}}},
		DutyNames: map[workflow.TaskKey]string{task: "开发：core"},
	}
	result := workflowConsumption{
		Run:      run,
		Boundary: workflowBlocked,
		Blocked:  map[string]string{action: reason},
	}
	for name, text := range map[string]string{"drive": workflowConsumptionText(result), "worker operations": workflowRunsConversation(map[string]workflowConsumption{run.RunID: result}).text()} {
		t.Run(name, func(t *testing.T) {
			want := "「开发：core」停在下面的问题，处理后继续；原文给出入口时按该入口操作。\n程序检查原文：the original controller cannot supply command permissions"
			if strings.Count(text, want) != 1 || strings.Contains(text, "HOST_PERMISSION_UNAVAILABLE") || strings.Contains(text, task.String()) {
				t.Fatalf("readable feedback lost or repeated the original blocked duty: %s", text)
			}
		})
	}
}

func TestFailureReportedByRunAndContinuationIsExplainedOnce(t *testing.T) {
	const reason = "the original workspace is unavailable"
	run := app.Run{RunID: "original-run"}
	result := workflowConsumption{Run: run, Boundary: workflowBlocked, Blocked: map[string]string{run.RunID: reason, "continuation": reason}}
	want := "流程停在下面的问题，处理后继续；原文给出入口时按该入口操作。\n程序检查原文：" + reason
	if text := workflowConsumptionText(result); strings.Count(text, want) != 1 || strings.Count(text, reason) != 1 {
		t.Fatal("one failure was explained more than once", text)
	}
}

func TestExecutionOutageFeedbackAlsoShowsIndependentBlockedDuty(t *testing.T) {
	const reason = "the original connection is temporarily unavailable"
	const execution, action = "original-execution", "original-development-action"
	task := workflow.TaskKey{Node: "validation", Step: "development.worker", Scope: "core"}
	run := app.Run{
		RunID:     "original-run",
		Attempts:  map[workflow.TaskKey]workflow.Attempt{task: {IssuedAction: workflow.IssuedAction{ActionID: action, Task: task}}},
		DutyNames: map[workflow.TaskKey]string{task: "开发：core"},
		ExecutionOutages: []app.ExecutionOutage{{
			Execution: workflow.ExecutionRef{RunID: "original-run", ExecutionID: execution, Task: task},
			EventID:   "original-outage",
			Source:    "native-events.jsonl",
			Reason:    reason,
		}},
	}
	result := workflowConsumption{
		Run:      run,
		Boundary: workflowBlocked,
		Blocked:  map[string]string{execution: reason, action: reason},
	}
	outage := workflowOutageText(run, run.ExecutionOutages[0])
	message := workflowConsumptionText(result)
	if strings.Count(message, reason) != 2 || !strings.Contains(message, outage) ||
		strings.Count(message, "「开发：core」停在下面的问题") != 1 || strings.Contains(message, execution) {
		t.Fatalf("the outage must only replace its own diagnosis: %s", message)
	}
	result.Boundary = workflowHostFeedback
	if text := workflowConsumptionText(result); text != outage {
		t.Fatalf("other diagnostics changed the original confirmation text: %s", text)
	}
}

func nativeQuestionFeedback(id, text string) workflowConsumption {
	source := map[string]string{"kind": "native-form", "runId": id, "material": id}
	source[workflowPreparedConfirmation] = host.ConfirmationMarker([]map[string]string{source}, text)
	return workflowConsumption{Run: app.Run{RunID: id}, Boundary: workflowHostFeedback, Feedback: text,
		FeedbackSources: []map[string]string{{"kind": "native-reply", "runId": id}, source}}
}

func TestWorkflowConfirmationDeliveryFollowsEachReceivingRun(t *testing.T) {
	first := nativeQuestionFeedback("a", "请选择港口")
	second := nativeQuestionFeedback("b", "请选择船期")
	attached := nativeQuestionFeedback("c", "另一运行的问题")
	parent := workflowConsumption{Run: app.Run{RunID: "owner"}, Boundary: workflowBlocked,
		Children: map[string]workflowConsumption{"b": second, "a": first}}
	check := func(deliveries []workflowFeedbackDelivery, expected []workflowConsumption, owners ...string) {
		t.Helper()
		if len(deliveries) != len(expected) {
			t.Fatal("unexpected published feedback", deliveries)
		}
		for i, delivery := range deliveries {
			original := expected[i]
			marker := ""
			if original.Boundary == workflowHostFeedback {
				marker = original.FeedbackSources[1][workflowPreparedConfirmation]
			}
			if delivery.Feedback != original.Feedback || !reflect.DeepEqual(delivery.FeedbackSources, original.FeedbackSources) ||
				delivery.ConfirmationMarker != marker || delivery.ResumeRunID != owners[i] {
				t.Fatal("wrong confirmation source, order or receiving run", i, delivery)
			}
		}
	}
	check(first.conversation(nil, "a").deliveries, []workflowConsumption{first}, "a")
	check(parent.conversation(nil, "owner").deliveries, []workflowConsumption{first, second}, "owner", "")
	parent.Children["c"] = attached
	check(workflowRunsConversation(map[string]workflowConsumption{"owner": parent, "c": attached}).deliveries,
		[]workflowConsumption{attached, first, second}, "c", "owner", "")
	first.Boundary = workflowAsk
	check(first.conversation(nil, "a").deliveries, []workflowConsumption{first}, "")
}

func TestWorkflowFeedbackDeliveryUsesOriginalScopedTextAndSources(t *testing.T) {
	foreground := workflowFeedbackDelivery{Feedback: "foreground", FeedbackSources: []map[string]string{{"eventId": "parent"}}}
	background := workflowFeedbackDelivery{Feedback: "  original child message\n ", FeedbackSources: []map[string]string{{"eventId": "child", "runId": "child-run"}}}
	parent := workflowConsumption{Run: app.Run{RunID: "parent"}, Boundary: workflowHostFeedback, Feedback: foreground.Feedback, FeedbackSources: foreground.FeedbackSources,
		Children: map[string]workflowConsumption{"child": {Run: app.Run{RunID: "child"}, Feedback: background.Feedback, FeedbackSources: background.FeedbackSources}}}
	for name, reply := range map[string]workflowConversation{"drive": parent.conversation(nil, "parent"), "worker operations": workflowRunsConversation(map[string]workflowConsumption{"parent": parent})} {
		if text := reply.text(); text != foreground.Feedback {
			t.Fatal(name, "delivery changed established foreground text", text)
		}
		if !reflect.DeepEqual(reply.deliveries, []workflowFeedbackDelivery{foreground, background}) {
			t.Fatal(name, "scoped feedback lost its own text or sources", reply.deliveries)
		}
	}
}

func workflowQuestionResponses(run app.Run, observed string) (map[string]string, string) {
	result := workflowConsumption{Run: run, Boundary: workflowAsk}
	plain := workflowConsumptionText(result)
	outage := app.ExecutionOutage{Execution: workflow.ExecutionRef{RunID: run.RunID, ExecutionID: "other"}, Reason: observed, EventID: "outage", Source: "events.jsonl"}
	result.Run.ExecutionOutages = []app.ExecutionOutage{outage}
	return map[string]string{
		"ask":        plain,
		"drive":      workflowConsumptionText(result),
		"operations": workflowRunsConversation(map[string]workflowConsumption{run.RunID: result}).text(),
	}, workflowOutageText(result.Run, outage)
}

func TestWorkflowCurrentQuestionOwnsTheOriginalChoices(t *testing.T) {
	const cause = "候选提交被拒绝"
	const observed = "另一个执行暂时失联。"
	request := workflow.ValidationRequest{Kind: "RETRY", Target: "private-action", Remedies: []string{"RETRY", "REQUEST_REQUIREMENT_CHANGE", "ABORT"}}
	failure := workflow.HostActionReceipt{ActionID: "private-action", Status: workflow.HostActionStatusFailed, FailureClass: definition.FailureTransientEngine, Reason: "HOST_CANDIDATE_FAILED: " + cause}
	request.Summary = mustJSON(t, map[string]any{"Detail": map[string]any{
		"Intent": workflow.HostActionIntent{ActionID: "private-action", Adapter: &workflow.AdapterHostAction{Operation: "op.candidate"}}, "Failures": []workflow.HostActionReceipt{failure, failure, failure},
	}})
	ask := app.PendingAskFace{RequestID: "private-request", Token: "private-token", Control: workflow.ControlValidation, Validation: &request, Options: []workflow.AskOption{
		{ID: "requirement", Label: "修订需求"}, {ID: "abort", Label: "终止流程"}, {ID: "decline", Label: "保留当前阻塞"},
	}}
	other := workflow.TaskKey{Node: "validation", Step: "gate", Scope: "unrelated"}
	run := app.Run{RunID: "current", PendingAsks: []app.PendingAskFace{ask}, Next: workflow.NextResult{Kind: workflow.KindAsk},
		DutyNames: map[workflow.TaskKey]string{other: "质量门：unrelated-gate"},
		Review:    app.ReviewFace{Actions: []app.ReviewActionFace{{Action: "start-readiness", Candidates: []app.ReviewCandidateFace{{RawStatus: "PASS"}}}}}}
	responses, feedback := workflowQuestionResponses(run, observed)
	for name, body := range responses {
		t.Run(name, func(t *testing.T) {
			for _, part := range []string{"\n宿主原文：" + cause + "\n", "「整理候选」执行 3 次后仍未成功，已达到自动重试上限。", "可选处理：", "\n- 修订需求：", "\n- 终止流程：", "\n- 保留当前阻塞："} {
				if strings.Count(body, part) != 1 {
					t.Errorf("missing or repeated %q in %s", part, body)
				}
			}
			for _, unwanted := range []string{"已展示", "已批准", "private-", "追加一次执行尝试", "技术审", "unrelated-gate"} {
				if strings.Contains(body, unwanted) {
					t.Errorf("unexpected %q in %s", unwanted, body)
				}
			}
			if name != "ask" && (strings.Count(body, observed) != 1 || !strings.Contains(body, feedback)) {
				t.Error("question replaced or repeated the independent observation", body)
			}
		})
	}
}

func TestWorkflowQuestionDeliveryFollowsTheOriginalAsk(t *testing.T) {
	const observation = "独立执行的观察失败。"
	const reply = "  另一项决定的原回复。  "
	pending := func(id, label string) workflowConsumption {
		run := app.Run{RunID: id, PendingAsks: []app.PendingAskFace{{
			Control: workflow.ControlAbort, RequestID: "shared-request", Token: "private-token",
			Options: []workflow.AskOption{{ID: "abort", Label: label}, {ID: "decline", Label: "保留流程"}},
		}}}
		return workflowConsumption{Run: run, Boundary: workflowAsk}
	}
	parent, child := pending("parent", "终止主流程"), pending("child", "终止子流程")
	parent.Feedback, parent.FeedbackSources = observation, []map[string]string{{"kind": "execution-observation", "runId": "parent", "executionId": "execution", "eventId": "event", "source": "original"}}
	child.UserReply = &workflowUserReply{RunID: "child", RequestID: "previous", Reason: reply, Accepted: true}
	parent.Children = map[string]workflowConsumption{child.Run.RunID: child}
	var expected []workflowFeedbackDelivery
	for _, operation := range []string{"observe", "operations"} {
		result := parent.conversation(nil, "parent")
		if operation == "operations" {
			result = workflowRunsConversation(map[string]workflowConsumption{"parent": parent})
		}
		for _, part := range []string{observation, "终止主流程", "终止子流程", reply} {
			if strings.Count(result.text(), part) != 1 {
				t.Errorf("%s lost or repeated %q: %s", operation, part, result.text())
			}
		}
		if len(result.deliveries) != 3 {
			t.Fatalf("%s must retain separate observation and original Ask deliveries: %+v", operation, result.deliveries)
		}
		want := map[string]string{"parent": "终止主流程", "child": "终止子流程"}
		for _, item := range result.deliveries {
			if len(item.FeedbackSources) != 1 || !strings.Contains(result.text(), item.Feedback) {
				t.Fatal("delivery changed its visible text or merged sources", item)
			}
			source := item.FeedbackSources[0]
			if item.Feedback == observation && reflect.DeepEqual(item.FeedbackSources, parent.FeedbackSources) {
				continue
			}
			id := source["runId"]
			if want[id] == "" || !strings.Contains(item.Feedback, want[id]) || source["requestId"] != "shared-request" ||
				source["kind"] == "" || source["kind"] == "native-reply" || strings.Contains(item.Feedback, "shared-request") || strings.Contains(item.Feedback, observation) {
				t.Fatal("delivery did not identify its own original question", item)
			}
			delete(want, id)
		}
		if len(want) != 0 {
			t.Fatal("missing original question", want)
		}
		if expected != nil && !reflect.DeepEqual(expected, result.deliveries) {
			t.Fatal("the same pending question changed delivery identity during observation")
		}
		expected = result.deliveries
		parent.Run.Revision++
		parent.Run.PendingAsks[0].Token = "refreshed-token"
	}
	attached := workflowRunsConversation(map[string]workflowConsumption{"parent": parent, "child": child})
	asks := 0
	for _, item := range attached.deliveries {
		if item.FeedbackSources[0]["kind"] == "pending-ask" {
			asks++
		}
	}
	if strings.Count(attached.text(), "终止子流程") != 1 || strings.Count(attached.text(), reply) != 1 || asks != 2 {
		t.Error("the same attached child was presented twice", attached.text())
	}
}

func TestWorkflowQuestionRespectsTheCurrentPresentation(t *testing.T) {
	const option = "确认当前操作"
	const feedback = "原确认正在等待用户决定。"
	run := app.Run{RunID: "child", MasterRunID: "parent", Next: workflow.NextResult{Kind: workflow.KindAsk}, PendingAsks: []app.PendingAskFace{{
		RequestID: "request", Control: workflow.ControlAbort, Options: []workflow.AskOption{{ID: "abort", Label: option}},
	}}}
	owner := app.Run{RunID: "parent", SliceChildren: map[string]string{"slice": run.RunID}, Next: workflow.NextResult{Kind: workflow.KindOperator}}
	if body := workflowConsumptionText(workflowConsumption{Run: owner, Children: map[string]workflowConsumption{run.RunID: {Run: run, Boundary: workflowAsk}}}); strings.Count(body, option) != 1 || !strings.Contains(body, "子流程 1") {
		t.Error("the current child question lost its scope or choices", body)
	}
	required := &workflowControlFeedbackRequired{feedback: feedback, sources: []map[string]string{{"request": "request", "runId": run.RunID}}}
	question := run
	question.Blocked = map[string]string{run.RunID: required.Error()}
	advance := app.AdvanceResult{
		Run:               owner,
		Children:          map[string]app.Run{run.RunID: question},
		InteractionErrors: map[string]error{run.RunID: required},
		Blocked:           question.Blocked,
	}
	asks := func(reply workflowConversation) int {
		count := 0
		for _, item := range reply.deliveries {
			if item.FeedbackSources[0]["kind"] == "pending-ask" {
				count++
			}
		}
		return count
	}
	parent := workflowConsumptionFrom(advance)
	child := parent.Children[run.RunID]
	if parent.Boundary != workflowHostFeedback || child.Boundary != workflowHostFeedback || len(parent.Blocked) != 0 ||
		!reflect.DeepEqual(child.Run.PendingAsks, run.PendingAsks) || !reflect.DeepEqual(child.FeedbackSources, required.sources) {
		t.Fatal("child feedback lost its original question or receiving boundary", parent)
	}
	for _, value := range []workflowConsumption{child, parent} {
		if reply := value.conversation(nil, value.Run.RunID); reply.text() != feedback || asks(reply) != 0 {
			t.Error("required feedback was hidden or reissued as a conversation decision", reply.text())
		}
	}
	observed := parent
	outage := app.ExecutionOutage{
		Execution: workflow.ExecutionRef{RunID: "parent", ExecutionID: "other"}, Reason: "父流程观察暂时中断。", EventID: "outage", Source: "events.jsonl",
	}
	observed.Run.ExecutionOutages = []app.ExecutionOutage{outage}
	if text := workflowConsumptionText(observed); strings.Count(text, feedback) != 1 || strings.Count(text, workflowOutageText(observed.Run, outage)) != 1 {
		t.Error("parent observation hid a required child presentation", text)
	}
	parentFeedback := &workflowControlFeedbackRequired{feedback: feedback, sources: []map[string]string{{"eventId": "parent"}}}
	advance.Children[run.RunID] = run
	advance.InteractionErrors = map[string]error{advance.Run.RunID: parentFeedback}
	advance.Blocked = map[string]string{advance.Run.RunID: parentFeedback.Error()}
	parent = workflowConsumptionFrom(advance)
	if reply := parent.conversation(nil, parent.Run.RunID); reply.text() != feedback || asks(reply) != 1 {
		t.Error("required parent feedback lost its scope or hid an independent child delivery", reply.text())
	}
}

// A child is named above what it says, by its place among the slices. One whose
// question is a work item, or whose revision is still being written, says nothing.
func TestWorkflowNamesOnlyChildrenThatSaySomething(t *testing.T) {
	ask := func(id string, control workflow.ControlKind) workflowConsumption {
		return workflowConsumption{Boundary: workflowAsk, Run: app.Run{RunID: id, MasterRunID: "parent", PendingAsks: []app.PendingAskFace{{
			RequestID: "ask-" + id, Control: control, Options: []workflow.AskOption{{ID: "abort", Label: "终止"}},
		}}}}
	}
	handed := ask("c", workflow.ControlAbort)
	handed.Work = []workflowWorkItem{{Kind: app.WorkDecision, Item: "c/DECISION/1", Message: "转告用户。", Request: "ask-c"}}
	parent := workflowConsumption{
		Run:      app.Run{RunID: "parent", SliceChildren: map[string]string{"one": "a", "two": "b", "three": "c"}},
		Children: map[string]workflowConsumption{"a": ask("a", workflow.ControlRequestRequirementChange), "b": ask("b", workflow.ControlAbort), "c": handed},
	}
	text := workflowConsumptionText(parent)
	if strings.Contains(text, "子流程 1") || strings.Contains(text, "子流程 3") || !strings.Contains(text, "子流程 2\n\n终止当前流程。") {
		t.Fatal("a child is named without content or not above its own", text)
	}
}

func TestWorkflowReviewQuestionsRequireTheOriginalWindow(t *testing.T) {
	run := admittedReviewFeedbackFixture()
	run.PendingAsks = []app.PendingAskFace{{
		RequestID: "review-finding:private-finding", Control: workflow.ControlReviewFindingDecision,
		Options: []workflow.AskOption{{ID: "confirm:private-finding", Label: "处置候选"}},
	}}
	reply := workflowConsumption{Run: run, Boundary: workflowAsk}.conversation(nil, run.RunID)
	if text := reply.text(); len(reply.deliveries) != 0 || strings.Count(text, "专用确认窗口") != 1 || strings.Contains(text, "处置候选") || strings.Contains(text, "private-finding") {
		t.Error("a dedicated review decision became a conversation choice", text)
	}
	if text := workflowStateText([]app.Run{run}); strings.Count(text, workflowReviewConversationText(run)) != 1 || strings.Contains(text, "private-finding") {
		t.Error("the original review explanation was missing or repeated", text)
	}
}

// Keyboard event replay exercises the actual editor and field loop. It does
// not stand in for terminal admission or a person's input authorization.
func interactionKeyboard(text string) *workflowTerminal {
	return &workflowTerminal{ctx: context.Background(), output: os.Stdout, pending: []uv.Event{uv.PasteEvent{Content: text}}}
}

func TestNativeQuestionTerminalFieldsPreserveOriginalChoice(t *testing.T) {
	if !userTerminal(os.Stdout) {
		t.Skip("keyboard editor requires a console")
	}
	var output bytes.Buffer
	keyboard := interactionKeyboard("2\n")
	form := harness.Form{Message: "original question", RequestedSchema: map[string]any{
		"title": "original title",
		"properties": map[string]any{"choice": map[string]any{
			"type": "string", "title": "original field", "oneOf": []any{
				map[string]any{"const": "first-id", "title": "First choice", "description": "First detail"},
				map[string]any{"const": "second-id", "title": "Second choice", "description": "Second detail"},
			},
		}},
		"required": []string{"choice"},
	}}
	if err := readWorkflowTerminalFields(IO{Stderr: &output}, keyboard, &form, []string{"choice"}); err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"original title", "original question", "original field", "First choice", "First detail", "Second choice", "Second detail"} {
		if strings.Count(output.String(), want) != 1 {
			t.Errorf("terminal did not display %q once in %q", want, &output)
		}
	}
	if string(form.Content) != `{"choice":"second-id"}` {
		t.Errorf("selected ordinal did not preserve its original value: %s", form.Content)
	}
}

func TestTerminalReviewReadsChoiceAndExplicitCancellation(t *testing.T) {
	if !userTerminal(os.Stdout) {
		t.Skip("keyboard editor requires a console; run the compiled test binary in a terminal")
	}
	for _, item := range []struct {
		input   string
		adopted bool
		choice  string
	}{
		{"1\n", false, "CONFIRM"},
		{"2\n", true, "DISMISS"},
		{"0\n", true, ""},
		{"\n", true, "CONFIRM"},
		{"\n", false, "DISMISS"},
	} {
		var out bytes.Buffer
		choice, err := readTerminalReviewDisposition(IO{Application: testDependencies(), Services: testExecutionServices(), Stderr: &out}, interactionKeyboard(item.input), item.adopted)
		if err != nil || choice != item.choice || strings.Contains(out.String(), "说明") {
			t.Fatal("terminal fabricated or discarded a semantic choice, or asked a per-finding note", choice, err)
		}
	}
}

func TestWorkflowControlLabelsRetainCustomMeaningAndEnums(t *testing.T) {
	options := []workflow.AskOption{{ID: "approve", Label: "Approve a specifically named business exception"}, {ID: "waive", Label: "Waive this exact obligation"}, {ID: "decline", Label: "Keep the obligation blocked"}}
	for _, ask := range []app.PendingAskFace{
		{Control: workflow.ControlSelectRoute},
		{Control: workflow.ControlValidation, Validation: &workflow.ValidationRequest{Kind: "QA_RETRY"}},
		{Control: workflow.ControlRecovery, Execution: &workflow.ExecutionRef{Task: workflow.TaskKey{Node: "review", Step: "review.worker"}}},
	} {
		control := ask.Control
		ask.RequestID, ask.Options = "original", options
		run := app.Run{PendingAsks: []app.PendingAskFace{ask}}
		candidate := app.ControlCandidate{Run: run, Event: workflow.Event{Decide: &workflow.DecidePayload{Request: "original", Choice: "approve"}}}
		form, err := workflowControlForm(candidate)
		if err != nil {
			t.Fatal(err)
		}
		if title, _, _ := strings.Cut(form.Message, "\n"); title != workflowControlTitle(control) || !strings.Contains(workflowControlPresentation(candidate, false).text(), "本次操作："+options[0].Label) {
			t.Fatal("custom label translated from its ID", title)
		}
		cancelled := errors.New("user cancelled the original choice")
		calls := 0
		streams := IO{Application: testDependencies(), Services: testExecutionServices(), nativeForm: func(value any) error {
			calls++
			form := value.(*harness.Form)
			choice := form.RequestedSchema["properties"].(map[string]any)["choice"].(map[string]any)
			title, _, _ := strings.Cut(form.Message, "\n")
			if !reflect.DeepEqual(choice["enum"], []string{"approve", "waive", "decline"}) || !reflect.DeepEqual(choice["enumNames"], []string{options[0].Label, options[1].Label, options[2].Label}) || choice["default"] != nil || title != workflowControlTitle(control) {
				t.Fatal("form changed the original labels, choices or Chinese question", form)
			}
			return cancelled
		}}
		publishFixtureConfirmation(t, &streams, run, "drive", func(preview IO) error {
			_, err := readWorkflowControlChoice(preview, run, ask)
			return err
		})
		_, err = readWorkflowControlChoice(streams, run, ask)
		if !errors.Is(err, cancelled) || calls != 1 {
			t.Fatal("original choice cancellation was lost", calls, err)
		}
	}

	for _, item := range []struct{ action, choice, label string }{{"accept", "approve", "批准本次操作"}, {"decline", "decline", "保留待办"}} {
		ask := app.PendingAskFace{RequestID: "original", Control: workflow.ControlValidation, Validation: &workflow.ValidationRequest{Kind: "QA_RETRY"}, Options: []workflow.AskOption{{ID: "approve", Label: "批准本次操作"}, {ID: "decline", Label: "保留待办"}}}
		run := app.Run{PendingAsks: []app.PendingAskFace{ask}}
		candidate := app.ControlCandidate{Run: run, Event: workflow.Event{Decide: &workflow.DecidePayload{Request: "original", Choice: workflow.AskOptionID(item.choice)}}}
		form, err := workflowControlForm(candidate)
		if err != nil {
			t.Fatal(err)
		}
		if got, _, _ := strings.Cut(form.Message, "\n"); got != item.label {
			t.Fatal("display label changed actual semantic choice", got)
		}
		streams := IO{Application: testDependencies(), Services: testExecutionServices(), nativeForm: func(value any) error {
			form := value.(*harness.Form)
			if form.RequestedSchema["properties"].(map[string]any)["choice"] != nil {
				t.Fatal("binary decision regained a choice field", form)
			}
			form.Action = item.action
			if item.action == "accept" {
				form.Content = json.RawMessage(`{}`)
			} else {
				form.UnacceptedContent = json.RawMessage(`{}`)
			}
			return nil
		}}
		publishFixtureConfirmation(t, &streams, run, "drive", func(preview IO) error {
			_, err := readWorkflowControlChoice(preview, run, ask)
			return err
		})
		input, err := readWorkflowControlChoice(streams, run, ask)
		if err != nil || input.Choice != item.choice {
			t.Fatal("host action changed actual semantic choice", input, err)
		}
	}

}

// A one-decision Ask uses the host's own accept and decline buttons: the form
// has only an optional note, decline submits the keep-current option with the
// note, and closing the window submits nothing.
func TestWorkflowControlBinaryAskUsesNativeAcceptAndDecline(t *testing.T) {
	for _, item := range []struct {
		control       workflow.ControlKind
		title         string
		options       []workflow.AskOption
		action, note  string
		choice        string
		pendingRemain bool
	}{
		{workflow.ControlValidation, "执行本次完整测试调用", []workflow.AskOption{{ID: "approve", Label: "执行本次完整测试调用"}, {ID: "decline", Label: "不执行，保留当前流程"}}, "accept", "", "approve", false},
		{workflow.ControlValidation, "执行本次完整测试调用", []workflow.AskOption{{ID: "approve", Label: "执行本次完整测试调用"}, {ID: "decline", Label: "不执行，保留当前流程"}}, "decline", "先别跑", "decline", false},
		{workflow.ControlRequestRequirementChange, "确认需求修订", []workflow.AskOption{{ID: "proceed", Label: "确认完整当前需求和方案"}, {ID: "abort", Label: "保留原确认，继续原流程"}}, "decline", "", "abort", false},
		{workflow.ControlSelectRoute, "确认开发计划及路线", []workflow.AskOption{{ID: "approve", Label: "确认开发计划及路线"}}, "accept", "可以", "approve", false},
		{workflow.ControlSelectRoute, "确认开发计划及路线", []workflow.AskOption{{ID: "approve", Label: "确认开发计划及路线"}}, "decline", "", "", true},
		{workflow.ControlValidation, "执行本次完整测试调用", []workflow.AskOption{{ID: "approve", Label: "执行本次完整测试调用"}, {ID: "decline", Label: "不执行，保留当前流程"}}, "cancel", "", "", true},
	} {
		ask := app.PendingAskFace{RequestID: "original", Control: item.control, Options: item.options}
		run := app.Run{PendingAsks: []app.PendingAskFace{ask}}
		switch item.control {
		case workflow.ControlValidation:
			run.PendingAsks[0].Validation = &workflow.ValidationRequest{Kind: "QA_RETRY"}
		case workflow.ControlRequestRequirementChange:
			run.PendingRequirementAsk = &run.PendingAsks[0]
		}
		streams := IO{Application: testDependencies(), Services: testExecutionServices(), nativeForm: func(value any) error {
			form := value.(*harness.Form)
			properties := form.RequestedSchema["properties"].(map[string]any)
			title, _, _ := strings.Cut(form.Message, "\n")
			if _, ok := properties["reason"]; !ok || len(properties) != 1 || len(form.RequestedSchema["required"].([]string)) != 0 || len(form.Questions) != 0 || title != item.title {
				t.Fatal("binary decision carries more than the host buttons and an optional note", form)
			}
			form.Action = item.action
			content := json.RawMessage(mustJSON(t, map[string]string{"reason": item.note}))
			if item.action != "accept" {
				form.UnacceptedContent = content
				return errors.New("native confirmation " + item.action)
			}
			form.Content = content
			return nil
		}}
		// A revision is displayed with its own package before this form.
		if run.PendingRequirementAsk == nil {
			publishFixtureConfirmation(t, &streams, run, "drive", func(preview IO) error {
				_, err := readWorkflowControlChoice(preview, run, ask)
				return err
			})
		}
		input, err := readWorkflowControlChoice(streams, run, ask)
		if item.pendingRemain {
			if err == nil {
				t.Fatal("closing or declining without a keep option submitted a decision", item, input)
			}
			continue
		}
		if err != nil || input.Choice != item.choice || input.Reason != item.note {
			t.Fatal("binary decision lost its choice or note", item, input, err)
		}
	}
}

func TestReviewPresentationPreservesProblemMarkdownWithoutOriginalReportDump(t *testing.T) {
	run := originalReviewFeedbackFixture()
	run.Review.Actions[1].Unadmitted[0].Findings[0].ActualError += "\n\n```text\n实际问题代码示例\n```"
	body, _ := workflowReviewDecisionText(run)
	if !strings.Contains(body, "```text\n实际问题代码示例\n```") || strings.Contains(body, "Original product conclusion") {
		t.Fatal("current problem markdown was changed or settled report was dumped", body)
	}
}

func TestNativeControlRejectsMissingRequiredReason(t *testing.T) {
	for _, reason := range []string{"", "  "} {
		form := harness.Form{RequestedSchema: map[string]any{"properties": map[string]any{
			"choice": map[string]any{"type": "string", "title": "本次操作", "enum": []string{"approve"}, "enumNames": []string{"授权本次处理"}},
			"reason": map[string]any{"type": "string", "title": "决定理由"},
			"remedy": map[string]any{"type": "string", "title": "后续措施"},
		}}}
		calls := 0
		err := readWorkflowNativeControlForm(func(value any) error {
			calls++
			page := value.(*harness.Form)
			if _, ok := page.RequestedSchema["properties"].(map[string]any)["remedy"]; !ok {
				t.Fatal("decision fields were split across forms")
			}
			page.Content, _ = json.Marshal(map[string]string{"choice": "approve", "reason": reason, "remedy": "retry"})
			return nil
		}, &form, []string{"choice", "reason", "remedy"})
		if err == nil || calls != 1 {
			t.Fatal("missing reason did not reject the original response", calls, string(form.Content), err)
		}
	}
}

func TestWorkflowConfirmationPreservesMessageAndOneOptionalNote(t *testing.T) {
	const message = "当前决定\n\n原因和影响范围"
	form := harness.ConfirmationForm(message)
	if form.Message != message || len(form.Questions) != 0 || len(form.RequestedSchema["properties"].(map[string]any)) != 1 || len(form.RequestedSchema["required"].([]string)) != 0 {
		t.Fatal(form)
	}
	ask := app.PendingAskFace{Control: workflow.ControlRecovery, Options: []workflow.AskOption{{ID: "retry"}, {ID: "fresh"}, {ID: "stop"}}}
	if _, _, binary := workflowAskConfirmation(ask); binary {
		t.Fatal("multiple business options lost their choice field")
	}
}
