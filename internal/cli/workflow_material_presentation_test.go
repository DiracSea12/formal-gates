package cli

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"formal-gates/internal/app"
	"formal-gates/internal/engine/testkit"
	"formal-gates/internal/engine/workflow"
	"formal-gates/internal/harness"
	"formal-gates/internal/host"
)

func TestRequirementConversationPresentsProblemAndCorrection(t *testing.T) {
	if testkit.RunNativePackageTest(t) {
		return
	}
	nativeReviewHome(t)
	_, _, candidate := reviewRequirementCandidate(t)
	streams := reviewCodeModeCaller(t, candidate.Run)
	streams.inlineConfirmation = &workflowInlineConfirmation{}
	pending := requireWorkflowControlFeedback(streams, candidate, false)
	view := workflowDisplayFrom(pending)
	if view == nil {
		t.Fatal("requirement did not wait for its native display", pending)
	}
	caller, err := workflowCaller(streams)
	if err != nil {
		t.Fatal(err)
	}
	receipts := workflowInlineReceipts{}
	published := receipts.publish(view, "confirm_control", json.RawMessage(`{"run":1,"candidate":1}`), streams.nativeMetadata, caller, harness.MCPToolResult{}, true)
	display := published.Metadata[workflowConfirmationMetadata].(map[string]string)
	body := display["body"]
	finding := candidate.Run.Review.Actions[0].Candidates[0].Findings[0].Evidence
	if finding.ActualError == "" || !strings.Contains(body, "问题："+finding.ActualError) || strings.Contains(body, "建议改法：") || !strings.Contains(body, "实际修改：Documented command explanation") {
		t.Fatal("original practical problem or proposed correction missing", body)
	}
	for _, material := range candidate.Intake.Materials {
		if strings.Contains(body, material.Content) || strings.Contains(body, material.Revision) {
			t.Fatal("complete material or source hash leaked into required conversation")
		}
	}
	for _, internal := range []string{finding.Message, "完整差异", "独立核验说明", "原定级理由", "Accept the original documentation concern", "原需求版本", "sha256:", candidate.Run.RunID} {
		if strings.Contains(body, internal) {
			t.Fatal("internal verification or accumulated comments leaked", internal)
		}
	}
	receipt, err := receipts.claim(display["receipt"], caller.Session, false, testDependencies())
	if err != nil || receipt == nil {
		t.Fatal("could not claim the native display of the original requirement", err)
	}
	streams.inlineConfirmation.receipt = receipt
	if err := requireWorkflowControlFeedback(streams, candidate, false); err != nil || streams.inlineConfirmation.awaitingReceipt() {
		t.Fatal("original requirement asked to display its body again after the receipt", err)
	}
	if replay, err := receipts.claim(display["receipt"], caller.Session, false, testDependencies()); err != nil || replay != nil {
		t.Fatal("repeated native callback reopened the original decision", err)
	}
}

func TestRequirementPresentationNamesAffectedWorkAndChild(t *testing.T) {
	task := workflow.TaskKey{Node: "development", Step: "development.worker", Scope: "batch-one"}
	work := workflow.RequirementWork{ActionID: "development-action", Task: task, IssuedRevision: 1}
	later := workflow.RequirementWork{ActionID: "later-action", Task: workflow.TaskKey{Node: "development", Step: "development.worker", Scope: "batch-two"}}
	pkg := &workflow.RequirementDecisionPackage{
		WorkDecisions: []workflow.RequirementWorkDecision{{Work: work, Disposition: workflow.RequirementWorkRedo}, {Work: later, Disposition: workflow.RequirementWorkRedo}},
		Children: []workflow.ChildRequirementDecision{
			{SliceID: "checkout", CandidateDisposition: workflow.RequirementWorkRedo},
			{SliceID: "catalog", ReceiptDisposition: workflow.RequirementWorkRedo, EnteredMainline: true},
			{SliceID: "search", ReceiptDisposition: workflow.RequirementWorkCarry, EnteredMainline: true},
		},
	}
	candidate := app.ControlCandidate{
		Event: workflow.Event{Request: &workflow.RequestPayload{Control: workflow.ControlRequestRequirementChange, Package: pkg}},
		Run: app.Run{
			DutyNames: map[workflow.TaskKey]string{task: "开发：结账功能", later.Task: "开发：优惠券"},
		},
	}
	text := workflowControlFeedbackText(candidate, false)
	for _, expected := range []string{"采用后重做「开发：结账功能」。", "采用后重做分片「checkout」的「验证候选」。"} {
		if !strings.Contains(text, expected) {
			t.Fatalf("affected operation missing %q: %s", expected, text)
		}
	}
	const merged = "已合进主线，重新交付后会再次合入，主线整体重新验证；主线上已完成的返修保留。"
	if !strings.Contains(text, "分片「catalog」"+merged) || strings.Count(text, merged) != 1 {
		t.Fatalf("only a repeated slice on the main line merges again: %s", text)
	}
}

func TestContinuationNamesItsNodeAndEveryAffectedWork(t *testing.T) {
	review := workflow.TaskKey{Node: "validation", Step: "qa.review", Scope: "1:blackbox:1:"}
	names := map[workflow.TaskKey]string{review: "黑盒用例审查"}
	redo := []workflow.RequirementWorkDecision{{Work: workflow.RequirementWork{ActionID: "review-action", Task: review, IssuedRevision: 1}, Disposition: workflow.RequirementWorkRedo}}
	for _, test := range []struct {
		name    string
		preview workflow.NodeContinuationPreview
		want    string
	}{
		{"nothing redone", workflow.NodeContinuationPreview{},
			"从「黑盒用例设计」继续流程。\n本次操作：从所选节点继续。本次只登记，随后由你决定是否执行。\n影响：其他工作保留。"},
		{"later work redone", workflow.NodeContinuationPreview{Work: redo, Effects: []string{"original-effect"}},
			"从「黑盒用例设计」继续流程。\n本次操作：从所选节点继续。本次只登记，随后由你决定是否执行。\n影响：重做「黑盒用例审查」。取消 1 项尚未完成的宿主操作。其他工作保留。"},
	} {
		t.Run(test.name, func(t *testing.T) {
			test.preview.To = workflow.BusinessNode{ID: "qa-design:blackbox", Kind: "qa-design", Label: "黑盒用例设计"}
			candidate := app.ControlCandidate{Run: app.Run{DutyNames: names}, Continuation: &test.preview, Event: workflow.Event{Request: &workflow.RequestPayload{
				Control: workflow.ControlContinueNode, Options: []workflow.AskOption{{ID: "approve", Label: "从所选节点继续"}, {ID: "decline", Label: "保留当前流程"}},
			}}}
			item := workflowControlPresentation(candidate, false)
			if text := item.text(); text != test.want {
				t.Fatalf("got %s\nwant %s", text, test.want)
			}
			message, err := item.card()
			if err != nil || message != "确认继续节点\n\n从「黑盒用例设计」继续流程。本次只登记，随后由你决定是否执行。" {
				t.Fatal("the form did not name the selected node", message, err)
			}
		})
	}
}

func TestRequirementDisplayReceiptBindsOriginalMaterial(t *testing.T) {
	if testkit.RunNativePackageTest(t) {
		return
	}
	nativeReviewHome(t)
	root, f, original := reviewRequirementCandidate(t)
	body := workflowControlFeedbackText(original, false)
	streams := reviewConversationCaller(t, original.Run)
	streams.inlineConfirmation = &workflowInlineConfirmation{}
	view := workflowDisplayFrom(requireWorkflowControlFeedback(streams, original, false))
	if view == nil || view.body != body {
		t.Fatal("original requirement cannot prepare its full confirmation")
	}
	path := filepath.Join(root, "requirements.md")
	content, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	mustWriteCLI(t, path, string(content)+"Another concrete requirement clarification.\n")
	current, err := f.PrepareControl(original.Input)
	if err != nil {
		t.Fatal(err)
	}
	if current.Event.ID == original.Event.ID || current.Intake.Revision == original.Intake.Revision || workflowControlFeedbackText(current, false) != body {
		t.Fatal("fixture did not create same wording with a different original version")
	}
	before := snapshotEngineRunTree(t, root, current.Run.RunID)
	streams.inlineConfirmation.receipt = &workflowInlineReceipt{run: view.run, marker: view.marker}
	if err := requireWorkflowControlFeedback(streams, current, false); err == nil || workflowDisplayFrom(err) != nil {
		t.Fatal("the original receipt accepted a different requirement version with identical wording", err)
	}
	streams.inlineConfirmation.receipt = nil
	updated := workflowDisplayFrom(requireWorkflowControlFeedback(streams, current, false))
	if updated == nil || updated.body != body || updated.marker == view.marker {
		t.Fatal("the revised material cannot prepare its own confirmation")
	}
	if _, _, err := f.SubmitUserControl(host.Call{}, original, func(any) error { return nil }); err == nil {
		t.Fatal("old material candidate was accepted after the actual source changed")
	}
	if _, recorded, err := f.RecordedControl(original); err != nil || recorded || !reflect.DeepEqual(before, snapshotEngineRunTree(t, root, current.Run.RunID)) {
		t.Fatal("rejected stale candidate changed the original state", recorded, err)
	}
}

func TestDisplayedRevisionFollowsItsEffect(t *testing.T) {
	source := func(result, disposition string) map[string]string {
		work := workflow.RequirementWorkDecision{Work: workflow.RequirementWork{ActionID: "develop", ResultDigest: result}, Disposition: disposition}
		pkg := workflow.RequirementDecisionPackage{CandidateRevision: "revised", WorkDecisions: []workflow.RequirementWorkDecision{work}}
		pending := app.PendingAskFace{RequestID: "revision", Control: workflow.ControlRequestRequirementChange, Package: &pkg}
		return workflowControlFeedbackSource(app.ControlCandidate{Run: app.Run{RunID: "run", PendingRequirementAsk: &pending}}, false)
	}
	displayed := source("", workflow.RequirementWorkCarry)
	if !reflect.DeepEqual(displayed, source("finished", workflow.RequirementWorkCarry)) {
		t.Fatal("finished work would show the same revision again")
	}
	if reflect.DeepEqual(displayed, source("", workflow.RequirementWorkRedo)) {
		t.Fatal("a wider redo scope kept the earlier explanation")
	}
}

func TestRequirementConversationReusesOriginalPackageDuringRecovery(t *testing.T) {
	if testkit.RunNativePackageTest(t) {
		return
	}
	nativeReviewHome(t)
	root, f, request := pendingReviewRequirementCandidate(t)
	if _, _, err := f.SubmitUserControl(host.Call{}, request, func(any) error { return nil }); err != nil {
		t.Fatal(err)
	}
	preview, err := f.PendingRequirementPreview()
	if err != nil {
		t.Fatal(err)
	}
	text := workflowControlFeedbackText(preview, false)
	source := workflowControlFeedbackSource(preview, false)
	streams := reviewConversationCaller(t, preview.Run)
	streams.inlineConfirmation = &workflowInlineConfirmation{}
	view := workflowDisplayFrom(requireWorkflowControlFeedback(streams, preview, false))
	if view == nil || view.body != text {
		t.Fatal("original pending package did not prepare its full confirmation")
	}
	reopened, err := testDependencies().Open(root, preview.Run.RunID)
	if err != nil {
		t.Fatal(err)
	}
	restored, err := reopened.PendingRequirementPreview()
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(source, workflowControlFeedbackSource(restored, false)) || text != workflowControlFeedbackText(restored, false) {
		t.Fatal("recovery changed the original decision source")
	}
	decision, err := reopened.PrepareControl(app.ControlInput{Ask: 1, Choice: "proceed", Reason: "Adopt the revision"})
	if err != nil {
		t.Fatal(err)
	}
	streams.inlineConfirmation.receipt = &workflowInlineReceipt{run: view.run, marker: view.marker}
	if err := requireWorkflowControlFeedback(streams, decision, false); err == nil || workflowDisplayFrom(err) != nil {
		t.Fatal("a package preview authorized a different selected operation", err)
	}
	if err := requireWorkflowControlFeedback(streams, restored, false); err != nil || streams.inlineConfirmation.awaitingReceipt() {
		t.Fatal("recovered package did not consume its original receipt", err)
	}
	if decision.Run.PendingAsks[0].Control != workflow.ControlRequestRequirementChange {
		t.Fatal("fixture lost original pending requirement Ask")
	}
}

func TestWorkflowPresentationRoutingDoesNotReadYieldedTranscript(t *testing.T) {
	if testkit.RunNativePackageTest(t) {
		return
	}
	nativeReviewHome(t)
	_, _, candidate := reviewRequirementCandidate(t)
	body := workflowControlFeedbackText(candidate, false)
	streams := reviewPresentedRequirementCaller(t, candidate, body)
	path := filepath.Join(candidate.Run.Settings.Values.Native["codexConfigRoot"], "sessions", "2026", "10", "25", "rollout-feedback-"+feedbackParent+".jsonl")
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	lines := strings.Split(strings.TrimSuffix(string(raw), "\n"), "\n")
	var completed map[string]any
	if err := json.Unmarshal([]byte(lines[4]), &completed); err != nil {
		t.Fatal(err)
	}
	payload := completed["payload"].(map[string]any)
	payload["type"], payload["call_id"] = "function_call_output", "feedback-wait-call"
	row := func(payload map[string]any) string {
		payload["internal_chat_message_metadata_passthrough"] = map[string]string{"turn_id": "review-turn"}
		return string(mustJSON(t, map[string]any{"type": "response_item", "payload": payload}))
	}
	facts := append(lines[:4:4],
		row(map[string]any{"type": "custom_tool_call_output", "call_id": "feedback-source-call", "output": "Script running with cell ID 54\nWall time 1.0 seconds\nOutput:\n"}),
		row(map[string]any{"type": "function_call", "call_id": "feedback-wait-call", "name": "wait", "arguments": `{"cell_id":"54"}`}),
		string(mustJSON(t, completed)),
	)
	facts = append(facts, lines[5:]...)
	mustWriteCLI(t, path, strings.Join(facts, "\n")+"\n")
	var required *workflowControlFeedbackRequired
	err = requireWorkflowControlFeedback(streams, candidate, false)
	if !errors.As(err, &required) || required.feedback != body || !strings.Contains(required.problem, "未取得本次正文的原生显示回执") {
		t.Fatal("a completed transcript must leave the original decision waiting for a native display receipt", err)
	}
}
