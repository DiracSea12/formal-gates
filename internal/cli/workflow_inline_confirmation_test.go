package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"formal-gates/internal/app"
	"formal-gates/internal/engine/plan"
	"formal-gates/internal/engine/testkit"
	"formal-gates/internal/engine/workflow"
	"formal-gates/internal/harness"
	"formal-gates/internal/host"
	"formal-gates/internal/installation"
)

func workflowDisplayFrom(err error) *workflowInlineDisplay {
	var pending *workflowControlFeedbackRequired
	if errors.As(err, &pending) {
		return pending.display
	}
	return nil
}

func workflowConfirmationWire(t *testing.T, root, packageRoot string, params map[string]any) (func(int, string, map[string]any), func() map[string]any, func(any), func()) {
	t.Helper()
	ctx := testWaitContext(t, t.Context())
	input, feed := io.Pipe()
	output, writer := io.Pipe()
	t.Cleanup(func() { _ = feed.Close() })
	t.Cleanup(func() { _ = output.Close() })
	served := make(chan error, 1)
	go func() {
		defer input.Close()
		defer writer.Close()
		var diagnostics bytes.Buffer
		dependencies := testDependencies()
		dependencies.NativeConfigRoot = harness.NativeConfigRoot
		code, err := runWorkflowServe([]string{"--root", root, "--package-root", packageRoot}, IO{
			Application: dependencies, Services: testExecutionServices(), Context: ctx,
			Stdin: input, Stdout: writer, Stderr: &diagnostics,
		})
		if err == nil && (code != 0 || diagnostics.Len() != 0) {
			err = fmt.Errorf("serve exit %d: %s", code, &diagnostics)
		}
		served <- err
	}()
	encoder, decoder := json.NewEncoder(feed), json.NewDecoder(output)
	send := func(value any) {
		t.Helper()
		if err := encoder.Encode(value); err != nil {
			t.Fatal(err)
		}
	}
	read := func() map[string]any {
		t.Helper()
		var value map[string]any
		if err := decoder.Decode(&value); err != nil {
			t.Fatal(err)
		}
		return value
	}
	request := func(id int, method string, params map[string]any) {
		send(map[string]any{"jsonrpc": "2.0", "id": id, "method": method, "params": params})
	}
	request(1, "initialize", params)
	read()
	return request, read, send, func() {
		_ = feed.Close()
		if err := <-served; err != nil {
			t.Fatal(err)
		}
	}
}

func nativeConfirmationFixture(t *testing.T) (*app.Application, string, map[string]any) {
	t.Helper()
	nativeReviewHome(t)
	root := filepath.Join(t.TempDir(), "project")
	if err := os.Mkdir(root, 0700); err != nil {
		t.Fatal(err)
	}
	writeWriterRequirement(t, root)
	cliStartRepo(t, root)
	base := strings.TrimSpace(cliGit(t, root, "rev-parse", "HEAD"))
	owner := writeNativeConfirmationOwner(t, root)
	f := startAdmittedEngineRunForOwner(t, root, "dsh", owner, nil, base)
	admission, err := installation.ResolveEngineAdmission(root, "")
	if err != nil {
		t.Fatal(err)
	}
	init := map[string]any{"protocolVersion": "2025-11-25", "capabilities": map[string]any{
		"elicitation":  map[string]any{"form": map[string]any{}},
		"experimental": map[string]any{harness.NativeConfirmationDisplay: map[string]any{"provider": host.DeepSeek, "version": 2}},
	}}
	return f, admission.Target, init
}

// writeNativeConfirmationOwner records the conversation nativeConfirmationCall
// names: its transcript and full-access policy.
func writeNativeConfirmationOwner(t *testing.T, root string) app.OwnerBinding {
	t.Helper()
	owner := app.OwnerBinding{Provider: host.DeepSeek, Session: feedbackParent, Transcript: filepath.Join(filepath.Dir(root), feedbackParent+".jsonl")}
	mustWriteCLI(t, owner.Transcript, "")
	mustWriteCLI(t, filepath.Join(filepath.Dir(root), "policy.json"), string(mustJSON(t, map[string]any{
		"session": owner.Session, "transcript": owner.Transcript, "mode": "danger-full-access", "pid": os.Getpid(),
	})))
	return owner
}

func nativeConfirmationRun(t *testing.T) (*app.Application, app.Run, string, map[string]any) {
	t.Helper()
	f, target, init := nativeConfirmationFixture(t)
	workflowTopologyFixture(t, f, f.Root(), &plan.TopologyDecision{Decision: "no-split"})
	original, err := f.Show()
	if err != nil || original.Review.PlanProposal == nil {
		t.Fatal("expected one plan decision", err, original.PendingAsks)
	}
	return f, original, target, init
}

func nativeConfirmationCall(root, name, session string, args map[string]any, id int) map[string]any {
	owner := map[string]string{"provider": host.DeepSeek, "session": session, "transcript": filepath.Join(filepath.Dir(root), session+".jsonl")}
	meta := map[string]any{"formal-gates/owner": owner}
	source := map[string]string{"policy": filepath.Join(filepath.Dir(root), "policy.json")}
	if name != workflowConfirmationReceiptTool {
		meta["formal-gates/native-command-source"] = source
	}
	if name == "drive" {
		meta["formal-gates/call-id"] = fmt.Sprintf("drive-%d", id)
		source["turn"] = fmt.Sprintf("turn-%d", id)
	}
	return map[string]any{"name": name, "arguments": args, "_meta": meta}
}

func nativeConfirmationDisplay(t *testing.T, frame map[string]any, want string) (any, string) {
	t.Helper()
	params, _ := frame["params"].(map[string]any)
	receipt, _ := params["receipt"].(string)
	body, _ := params["body"].(string)
	if frame["method"] != harness.NativeConfirmationDisplay || frame["id"] == nil || len(params) != 3 ||
		params["session"] != feedbackParent || receipt == "" || !strings.Contains(body, want) {
		t.Fatal("missing original private display request", frame["method"], frame["id"], params)
	}
	return frame["id"], receipt
}

func nativeConfirmationReply(t *testing.T, frame map[string]any, id int, failed bool) map[string]any {
	t.Helper()
	reply, _ := frame["result"].(map[string]any)
	if frame["method"] != nil || frame["id"] != float64(id) || reply["isError"] != failed {
		t.Fatal("unexpected response, duplicated display or form", frame["id"], frame["method"], reply["content"])
	}
	return reply
}

func TestNativeFormReceiptBindsOriginalRequest(t *testing.T) {
	if testkit.RunNativePackageTest(t) {
		return
	}
	t.Run("withdrawn", func(t *testing.T) { relayIdenticalNativeForms(t, true) })
	t.Run("dismissed", func(t *testing.T) { relayIdenticalNativeForms(t, false) })
}

func workBuddyFormRequest(session, question string) map[string]any {
	return map[string]any{
		"connection": 7, "request_id": "elic_transport_" + session, "sessionId": session, "status": "pending",
		"method": "elicitation_create", "mode": "form", "message": question,
		"_meta": map[string]any{"codebuddy.ai": map[string]string{"sessionId": session, "elicitationId": "elic_logical_1"}},
		"options": []any{
			map[string]string{"decision": "accept", "value": "accept"},
			map[string]string{"decision": "decline", "value": "decline"},
			map[string]string{"decision": "cancel", "value": "cancel"},
		},
		"requestedSchema": map[string]any{
			"type": "object", "required": []string{"choice"}, "properties": map[string]any{
				"choice": map[string]any{"type": "string", "enum": []string{"东岸", "西岸"}},
			},
		},
	}
}

func relayIdenticalNativeForms(t *testing.T, withdraw bool) {
	f, target, init := nativeConfirmationFixture(t)
	root := f.Root()
	run, err := f.Show()
	if err != nil {
		t.Fatal(err)
	}
	job := filepath.Join(root, app.EngineNamespace, run.RunID, "jobs", "forms")
	path := filepath.Join(job, "interaction-pending.json")
	const question = "从哪个码头出发？"
	pending := []map[string]any{
		workBuddyFormRequest("original-session", question),
		workBuddyFormRequest("child-session", question),
	}
	writeLiveNativePendingCLI(t, "workbuddy", path, string(mustJSON(t, pending)))
	request, read, send, closeConnection := workflowConfirmationWire(t, root, target, init)
	drive := func(id int) {
		request(id, "tools/call", nativeConfirmationCall(root, "drive", feedbackParent, map[string]any{"root": root, "run": 1}, id))
	}
	pendingDisplay := func(id int) {
		t.Helper()
		reply := nativeConfirmationReply(t, read(), id, false)
		if text := replyText(t, reply); !strings.Contains(text, "用户答复另行接纳") {
			t.Fatal("drive did not wait for the first display receipt", id, text)
		}
	}
	display := func() string {
		t.Helper()
		message, receipt := nativeConfirmationDisplay(t, read(), question)
		send(map[string]any{"id": message, "result": map[string]any{"ok": true}})
		return receipt
	}
	callback := func(id int, receipt string) {
		request(id, "tools/call", nativeConfirmationCall(root, workflowConfirmationReceiptTool, feedbackParent, map[string]any{"receipt": receipt}, id))
	}
	answer := func(response map[string]any) {
		t.Helper()
		form := read()
		params, _ := form["params"].(map[string]any)
		if form["method"] != "elicitation/create" || len(params) != 3 || params["mode"] != "form" ||
			params["message"] != workerInputFormTitle || params["requestedSchema"] == nil {
			t.Fatal("receipt did not open the original form", form)
		}
		send(map[string]any{"id": form["id"], "result": response})
	}
	drive(2)
	first := display()
	pendingDisplay(2)
	drive(3)
	pendingDisplay(3)
	if withdraw {
		pending[0]["status"] = "invalidated"
		mustWriteCLI(t, path, string(mustJSON(t, pending)))
		callback(4, first)
		stale := nativeConfirmationReply(t, read(), 4, true)
		if !bytes.Contains(mustJSON(t, stale), []byte("当前待办已变化")) {
			t.Fatal("withdrawn request did not invalidate its receipt", stale)
		}
		drive(5)
	} else {
		callback(5, first)
		answer(map[string]any{"action": "cancel"})
	}
	second := display()
	nativeConfirmationReply(t, read(), 5, false)
	answerPath := filepath.Join(job, "interaction-answer.json")
	if _, err := os.Stat(answerPath); !os.IsNotExist(err) || first == second {
		t.Fatal("second form reused the first receipt or wrote an answer before its own receipt", err)
	}
	callback(6, second)
	answer(map[string]any{"action": "accept"})
	unanswered := nativeConfirmationReply(t, read(), 6, true)
	if text := replyText(t, unanswered); text != unansweredDriveText {
		t.Fatal("the card did not say why its question still waits", text)
	}
	if _, err := os.Stat(answerPath); !os.IsNotExist(err) {
		t.Fatal("a form without the user's answer wrote one", err)
	}
	drive(7)
	third := display()
	nativeConfirmationReply(t, read(), 7, false)
	callback(8, third)
	answer(map[string]any{"action": "accept", "content": map[string]any{"choice": "2"}})
	nativeConfirmationReply(t, read(), 8, false)
	closeConnection()
	var saved map[string]any
	if err := readJSONFileInto(answerPath, &saved); err != nil || saved["connection"] != float64(7) ||
		saved["request_id"] != "elic_transport_child-session" || !reflect.DeepEqual(saved["answers"], map[string]any{"choice": "西岸"}) {
		t.Fatal("the second answer did not reach its original request", saved, err)
	}
}

// The operation reply and the private display travel independently. Neither
// can require an acknowledgement of the display to reach the host.
func nativeClaimAndDisplay(read func() map[string]any) (map[string]any, map[string]any) {
	reply, display := read(), read()
	if reply["method"] != nil {
		reply, display = display, reply
	}
	return reply, display
}

func nativeOperationsDisplay(t *testing.T, read func() map[string]any, id int, runID string) (any, string, string) {
	t.Helper()
	reply, display := nativeClaimAndDisplay(read)
	message, receipt := nativeConfirmationDisplay(t, display, "开发计划改动")
	result := nativeConfirmationReply(t, reply, id, false)
	if replyFacts(t, result).Runs[runID] == nil || bytes.Contains(mustJSON(t, result), []byte(receipt)) {
		t.Fatal("operation reply lost its run or exposed its private receipt", id)
	}
	return message, receipt, display["params"].(map[string]any)["body"].(string)
}

func TestNativeConfirmationFollowsOriginalRunAcrossCalls(t *testing.T) {
	if testkit.RunNativePackageTest(t) {
		return
	}
	f, original, target, init := nativeConfirmationRun(t)
	root := f.Root()
	request, read, send, closeConnection := workflowConfirmationWire(t, root, target, init)
	call := func(id int, name, session string, args map[string]any) {
		request(id, "tools/call", nativeConfirmationCall(root, name, session, args, id))
	}
	result := func(id int, failed bool) map[string]any {
		t.Helper()
		return nativeConfirmationReply(t, read(), id, failed)
	}
	operations := map[string]any{"operation": "operations", "root": root, "parent": feedbackParent}
	drive := map[string]any{"root": root, "run": 1}
	delivery := func(id int, want string) map[string]any {
		t.Helper()
		reply := result(id, false)
		if text := replyText(t, reply); strings.Count(text, want) != 1 {
			t.Errorf("call %d returned incorrect confirmation delivery feedback: %s", id, text)
		}
		return reply
	}
	const forwarded = "本次确认由原连接异步处理，无需补发。本次返回无法判断确认卡是否已弹出。程序收到原对话的正文显示回执后自动打开确认选项，用户答复另行接纳。"
	call(2, "worker", feedbackParent, operations)
	message, failed, originalBody := nativeOperationsDisplay(t, read, 2, original.RunID)
	send(map[string]any{"id": message, "result": map[string]any{"ok": false}})
	call(3, "drive", feedbackParent, drive)
	rejected := delivery(3, "HOST_PRESENTATION_UNAVAILABLE: 确认正文投递失败，原决定仍待处理。宿主未确认投递。")
	if bytes.Contains(mustJSON(t, rejected), []byte(failed)) {
		t.Fatal("failed native delivery exposed its private receipt")
	}
	callback := func(id int, session, receipt string) {
		call(id, workflowConfirmationReceiptTool, session, map[string]any{"receipt": receipt})
	}
	inactive := func(id int, receipt string) {
		t.Helper()
		callback(id, feedbackParent, receipt)
		meta := result(id, false)["_meta"].(map[string]any)
		if meta[workflowConfirmationMetadata].(map[string]any)["status"] != "inactive" {
			t.Fatal("expired receipt opened another form")
		}
	}
	inactive(4, failed)
	call(5, "drive", feedbackParent, drive)
	card := read()
	message, receipt := nativeConfirmationDisplay(t, card, "开发计划改动")
	if receipt == failed || card["params"].(map[string]any)["body"] != originalBody {
		t.Fatal("the new delivery reused the rejected receipt or changed its question")
	}
	send(map[string]any{"id": message, "result": map[string]any{"ok": true}})
	pending := func(id int) {
		t.Helper()
		body := mustJSON(t, delivery(id, forwarded))
		if bytes.Contains(body, []byte(receipt)) || bytes.Contains(body, []byte("HOST_PRESENTATION_UNAVAILABLE")) {
			t.Fatal("public reply leaked or lost the pending confirmation", id)
		}
	}
	pending(5)
	call(6, "worker", feedbackParent, operations)
	if told := replyText(t, result(6, false)); told != "" {
		t.Fatal("the plugin's request told the driven decision again", told)
	}
	call(13, "drive", feedbackParent, drive)
	pending(13)
	callback(7, "different-parent", receipt)
	result(7, true)
	child := nativeConfirmationCall(root, workflowConfirmationReceiptTool, "native-child", map[string]any{"receipt": receipt}, 12)
	childMeta := child["_meta"].(map[string]any)
	childMeta["formal-gates/owner"].(map[string]string)["parent"] = feedbackParent
	childMeta["formal-gates/call-id"] = "worker-call"
	request(12, "tools/call", child)
	result(12, true)
	current, err := f.Show()
	if err != nil || !reflect.DeepEqual(current.PendingAsks, original.PendingAsks) {
		t.Fatal("delivery or cross-session callback changed the pending decisions", err)
	}
	closeConnection()
	request, read, send, closeConnection = workflowConfirmationWire(t, root, target, init)
	defer closeConnection()
	inactive(8, receipt)
	call(9, "drive", feedbackParent, drive)
	message, fresh := nativeConfirmationDisplay(t, read(), "开发计划改动")
	if fresh == receipt || fresh == failed {
		t.Fatal("reconnect reused a stale receipt")
	}
	send(map[string]any{"id": message, "result": map[string]any{"ok": true}})
	delivery(9, forwarded)
	callback(10, feedbackParent, fresh)
	window := read()
	if window["method"] != "elicitation/create" {
		t.Fatal("the original visible card did not open its native form", window["method"], window["id"])
	}
	inactive(11, fresh)
	cancelForm := func(id int, form map[string]any) map[string]string {
		t.Helper()
		send(map[string]any{"id": form["id"], "result": map[string]any{"action": "cancel"}})
		closed := replyText(t, result(id, false))
		saved, err := readPendingWorkflowUserReplies(root, original.RunID, false)
		if err != nil || len(saved) != 1 || saved[0].RunID != original.RunID || saved[0].Action != "cancel" || saved[0].Accepted || saved[0].Control != nil {
			t.Fatal("取消只应保留原关窗记录和原待办", err, saved, closed)
		}
		return reopenDecisionReply(t, closed, "")
	}
	reopen := cancelForm(10, window)
	if run, kind, err := app.WorkIdentity(reopen["item"]); err != nil || run != original.RunID || kind != "DECISION" {
		t.Fatal("closed decision does not belong to the original run", reopen, err)
	}
	call(14, "drive", feedbackParent, drive)
	repeated := replyText(t, result(14, false))
	if again := reopenDecisionReply(t, repeated, ""); !reflect.DeepEqual(reopen, again) {
		t.Fatal("ordinary drive lost the closed question", reopen, again)
	}
	call(15, "drive", feedbackParent, map[string]any{"root": root, "reply": reopen})
	card = read()
	message, renewed := nativeConfirmationDisplay(t, card, "开发计划改动")
	if renewed == fresh || renewed == receipt || renewed == failed || card["params"].(map[string]any)["body"] != originalBody {
		t.Fatal("reopening reused a receipt or changed the original body", card)
	}
	send(map[string]any{"id": message, "result": map[string]any{"ok": true}})
	if published := delivery(15, forwarded); bytes.Contains(mustJSON(t, published), []byte(renewed)) {
		t.Fatal("reopening exposed its private display receipt")
	}
	inactive(16, fresh)
	callback(17, feedbackParent, renewed)
	reopened := read()
	if reopened["method"] != "elicitation/create" || reopened["id"] == window["id"] || !reflect.DeepEqual(reopened["params"], window["params"]) {
		t.Fatal("the fresh receipt did not reopen the same decision form", reopened)
	}
	inactive(18, renewed)
	if again := cancelForm(17, reopened); !reflect.DeepEqual(again, reopen) {
		t.Fatal("closing the same group again changed its identity", again, reopen)
	}
	call(19, "drive", feedbackParent, drive)
	afterClose := replyText(t, result(19, false))
	if again := reopenDecisionReply(t, afterClose, ""); !reflect.DeepEqual(again, reopen) {
		t.Fatal("ordinary drive after a second cancellation lost the closed question", again, reopen)
	}
	current, err = f.Show()
	if err != nil || !reflect.DeepEqual(current.PendingAsks, original.PendingAsks) {
		t.Fatal("cancel changed a decision", err)
	}
}

func TestNativeDisplayFollowsAcceptedReview(t *testing.T) {
	if testkit.RunNativePackageTest(t) {
		return
	}
	t.Run("during form", func(t *testing.T) { followAcceptedReview(t, false) })
	t.Run("after callback", func(t *testing.T) { followAcceptedReview(t, true) })
}

func followAcceptedReview(t *testing.T, detached bool) {
	f, original, target, init := nativeConfirmationRun(t)
	root := f.Root()
	request, read, send, closeConnection := workflowConfirmationWire(t, root, target, init)
	defer closeConnection()
	request(3, "tools/call", nativeConfirmationCall(root, "worker", feedbackParent, map[string]any{"operation": "operations", "parent": feedbackParent}, 3))
	message, receipt, _ := nativeOperationsDisplay(t, read, 3, original.RunID)
	send(map[string]any{"id": message, "result": map[string]any{"ok": true}})
	request(4, "tools/call", nativeConfirmationCall(root, workflowConfirmationReceiptTool, feedbackParent, map[string]any{"receipt": receipt}, 4))
	window := read()
	params, _ := window["params"].(map[string]any)
	if window["method"] != "elicitation/create" || !strings.Contains(fmt.Sprint(params["message"]), "确认开发计划改动") {
		t.Fatal("callback did not present the original plan group", window["method"], window["id"], window["error"])
	}
	addReset := func() {
		t.Helper()
		reset, err := f.PrepareControl(app.ControlInput{Request: workflow.ControlReset})
		if err != nil {
			t.Fatal(err)
		}
		if _, _, err := f.SubmitConversationControl(host.Call{}, reset); err != nil {
			t.Fatal(err)
		}
	}
	if !detached {
		addReset()
	}
	const note = "  采纳本组计划改动。  "
	send(map[string]any{"id": window["id"], "result": nativeReviewAnswer(params, "accept", "CONFIRM", note)})
	nextDisplay := func(next map[string]any) {
		t.Helper()
		params, _ := next["params"].(map[string]any)
		nextReceipt, _ := params["receipt"].(string)
		if next["method"] != harness.NativeConfirmationDisplay || next["id"] == nil || nextReceipt == "" || nextReceipt == receipt || params["session"] != feedbackParent ||
			!strings.Contains(fmt.Sprint(params["body"]), "重置") {
			t.Fatal("the next original decision did not reach the same conversation", next["method"], next["id"], params)
		}
		send(map[string]any{"id": next["id"], "result": map[string]any{"ok": true}})
	}
	callback := func(frame map[string]any) {
		t.Helper()
		result, _ := frame["result"].(map[string]any)
		if frame["method"] != nil || frame["id"] != float64(4) || result["isError"] != false {
			t.Fatal("original native decision was not returned", frame["method"], frame["id"], result["content"])
		}
		if run, _, err := app.WorkIdentity(showTask(t, replyText(t, result)).item); err != nil || run != original.RunID || showTask(t, replyText(t, result)).text != note {
			t.Fatal("display callback lost the original run or the user's note", replyText(t, result))
		}
		if result["structuredContent"] != nil {
			t.Fatal("display callback repeated the parent polling request", result["structuredContent"])
		}
	}
	if detached {
		callback(read())
	} else if first := read(); first["method"] == nil {
		callback(first)
		nextDisplay(read())
	} else {
		nextDisplay(first)
		callback(read())
	}
	var event string
	for _, ask := range original.PendingAsks {
		decision, err := recordedUserDecision(f, ask.RequestID)
		if err != nil || decision == nil || decision.UserInput == nil || decision.UserInput.Session != feedbackParent ||
			decision.UserInput.Text != note || decision.Review.Correction.Decision != "CONFIRM" {
			t.Fatal("the original decision or note was lost", err, decision)
		}
		if decision.EventID == "" || event != "" && decision.EventID != event {
			t.Fatal("one form must record one grouped decision", event, decision.EventID)
		}
		event = decision.EventID
	}
	if detached {
		addReset()
		nextDisplay(read())
	}
	current, err := f.Show()
	pending := map[workflow.ControlKind]bool{}
	for _, ask := range current.PendingAsks {
		pending[ask.Control] = true
	}
	// The adopted plan leaves its requirement revision to the main agent.
	if err != nil || current.RunID != original.RunID || len(pending) != 2 || !pending[workflow.ControlReset] || !pending[workflow.ControlRequestRequirementChange] {
		t.Fatal("the original run must keep the reset beside the adopted plan's revision", err, current.PendingAsks)
	}
}

func TestNativeDisplayResumesRunWithoutReplayingObservation(t *testing.T) {
	if testkit.RunNativePackageTest(t) {
		return
	}
	f, target, init := nativeConfirmationFixture(t)
	root := f.Root()
	run, err := f.Drive()
	if err != nil || len(run.PendingActions) != 1 {
		t.Fatal("expected an issued native review", err)
	}
	var op workflow.ExecutionOperation
	for action := range run.PendingActions {
		op = workflowExecutionFixture(t, f, action)
	}
	if _, _, err := f.Submit(workflowExecutionEvent(t, op, workflow.ExecutionStarted, "")); err != nil {
		t.Fatal(err)
	}
	op, err = f.ExecutionOperation(op.Ref)
	if err != nil || op.Kind != workflow.ExecutionObserve || op.Parent != feedbackParent {
		t.Fatal("expected the active original parent observation", op.Kind, op.Parent, err)
	}
	reset, err := f.PrepareControl(app.ControlInput{Request: workflow.ControlReset})
	if err != nil {
		t.Fatal(err)
	}
	_, pending, err := f.SubmitConversationControl(host.Call{}, reset)
	if err != nil || len(pending.PendingAsks) != 1 {
		t.Fatal("protected reset was not pending", err)
	}
	request, read, send, closeConnection := workflowConfirmationWire(t, root, target, init)
	defer closeConnection()
	observe := func(id int, observeOnly bool) {
		fact := harness.ExecutionOperationErrorFact(op, fmt.Errorf("observation %d unavailable", id))
		args := map[string]any{"root": root, "operation": "observe", "execution": op.Ref, "observation": fact, "observeOnly": observeOnly}
		request(id, "tools/call", nativeConfirmationCall(root, "worker", feedbackParent, args, id))
	}
	observed := func(id int, frame map[string]any) {
		t.Helper()
		result, _ := frame["result"].(map[string]any)
		if frame["id"] != float64(id) || result["isError"] != false {
			t.Fatal("the original observation was not accepted alone", frame["method"], frame["id"], result["content"])
		}
		if facts := replyFacts(t, result); facts.Acceptance != "ACCEPTED" {
			t.Fatal("the original native observation was not admitted", facts)
		}
	}
	observe(2, true)
	observed(2, read())
	observe(3, false)
	reply, card := nativeClaimAndDisplay(read)
	observed(3, reply)
	message, failed := nativeConfirmationDisplay(t, card, "重置")
	send(map[string]any{"id": message, "result": map[string]any{"ok": false}})

	// Another execution report does not resolve the original reset.
	observe(4, false)
	observed(4, read())
	request(5, "tools/call", nativeConfirmationCall(root, "drive", feedbackParent, map[string]any{"root": root, "run": 1}, 5))
	if rejected := replyText(t, nativeConfirmationReply(t, read(), 5, false)); !strings.Contains(rejected, "确认正文投递失败，原决定仍待处理。宿主未确认投递。") {
		t.Fatal("another observation discarded the pending reset's delivery failure", rejected)
	}

	observe(6, false)
	reply, card = nativeClaimAndDisplay(read)
	observed(6, reply)
	message, receipt := nativeConfirmationDisplay(t, card, "重置")
	if receipt == failed {
		t.Fatal("the new observation reused the rejected display receipt")
	}
	send(map[string]any{"id": message, "result": map[string]any{"ok": true}})
	request(7, "tools/call", nativeConfirmationCall(root, workflowConfirmationReceiptTool, feedbackParent, map[string]any{"receipt": receipt}, 7))
	window := read()
	params, _ := window["params"].(map[string]any)
	if window["method"] != "elicitation/create" || !strings.Contains(fmt.Sprint(params["message"]), "重置") {
		t.Fatal("callback did not present the original reset", window["method"], window["id"])
	}
	send(map[string]any{"id": window["id"], "result": map[string]any{"action": "cancel"}})
	settled := nativeConfirmationReply(t, read(), 7, false)
	value := replyText(t, settled)
	saved, err := readPendingWorkflowUserReplies(root, pending.RunID, false)
	if err != nil || len(saved) != 1 || saved[0].RunID != pending.RunID || saved[0].RequestID != pending.PendingAsks[0].RequestID ||
		saved[0].Accepted || saved[0].Action != "cancel" {
		t.Fatal("取消只应记录原重置窗口已关闭", saved, value, err)
	}
	cancelled := saved[0]
	reopen := reopenDecisionReply(t, value, "")
	current, err := f.Show()
	if err != nil || len(current.PendingAsks) != 1 || current.PendingAsks[0].RequestID != cancelled.RequestID ||
		reopen["item"] != current.ReopenItem(cancelled.GroupDigest).Item {
		t.Fatal("cancel did not keep the original reset available to reopen", reopen, err)
	}
	if settled["structuredContent"] != nil {
		t.Fatal("display callback repeated the admitted observation", settled["structuredContent"])
	}
}

func TestInlineControllerKeepsAdmissionAndInterruptedOriginalInput(t *testing.T) {
	caller := host.Call{Provider: host.Codex, Session: "owner", Turn: "turn", ItemID: "original-cell", CodeModeCorrelation: true,
		Source: host.CallSource{Session: "owner", Transport: host.CodexCodeModeTransport}}
	for _, scenario := range []struct {
		name, status     string
		accepted, stored bool
		displayRun       string
	}{
		{"accepted input", "accepted", true, true, ""},
		{"saved input", "resume", false, true, ""},
		{"no input", "pending", false, false, ""},
		{"another question", "resume", false, false, "original"},
		{"sibling question", "pending", false, false, "sibling"},
	} {
		t.Run(scenario.name, func(t *testing.T) {
			receipt := &workflowInlineReceipt{caller: caller, run: workflowInlineRun{"project", "original"}, continuation: "controller-only", completed: make(chan struct{})}
			receipts := workflowInlineReceipts{pending: map[string]*workflowInlineReceipt{"scope": receipt}}
			if !receipt.beginInteraction() {
				t.Fatal("the original native interaction did not take ownership")
			}
			// The foreground reply detaches while the original interaction is still saving the response.
			ctx, cancel := context.WithCancel(context.Background())
			cancel()
			receipt.complete(ctx, harness.MCPToolResult{}, context.Canceled)
			if receipt.finished() {
				t.Fatal("the foreground interruption lost the active native interaction")
			}
			receipt.stored.Store(scenario.stored)
			receipt.accepted.Store(scenario.accepted)
			if scenario.displayRun != "" {
				inline := &workflowInlineConfirmation{callback: receipt}
				view := workflowInlineDisplay{run: workflowInlineRun{"project", scenario.displayRun}, marker: "another question"}
				if err := inline.requiresDisplay(t.Context(), view); err == nil || workflowDisplayFrom(err) != nil {
					t.Fatal("a callback cannot publish a second question")
				}
			}
			receipt.endInteraction(nil)
			if got := receipts.wait(context.Background(), receipt.continuation, caller); got.Status != scenario.status {
				t.Fatal("the controller used transport success as authority for the original decision", got)
			}
			other := caller
			other.ItemID = "another-cell"
			if got := receipts.wait(context.Background(), receipt.continuation, other); got.Status != "inactive" {
				t.Fatal("another cell obtained the original continuation", got)
			}
		})
	}
}

func TestInlineDisplayBindsReceiptToItsOwnCandidate(t *testing.T) {
	run := workflowInlineRun{root: "project", id: "original"}
	other := workflowInlineRun{root: "project", id: "sibling"}
	inline := &workflowInlineConfirmation{receipt: &workflowInlineReceipt{run: run, marker: "candidate"}}
	if err := inline.requiresDisplay(t.Context(), workflowInlineDisplay{run: run, marker: "different", body: "different candidate"}); err == nil {
		t.Fatal("a different candidate consumed the original receipt")
	}
	sibling := workflowDisplayFrom(inline.requiresDisplay(t.Context(), workflowInlineDisplay{run: other, marker: "sibling-candidate", body: "sibling body"}))
	result := workflowConsumption{
		Run:      app.Run{RunID: run.id},
		Children: map[string]workflowConsumption{other.id: {Run: app.Run{RunID: other.id}, inlineDisplay: sibling}},
	}
	if got := result.confirmationDisplay(); got == nil || got != sibling || got.body != "sibling body" {
		t.Fatal("independent feedback lost its own card", got)
	}
	if err := inline.requiresDisplay(t.Context(), workflowInlineDisplay{run: run, marker: "candidate", body: "original body"}); err != nil || inline.awaitingReceipt() {
		t.Fatal("the unchanged candidate could not consume its original receipt", err)
	}
}

func TestInlineDisplayRetainsOriginalReceiptAcrossRunProgress(t *testing.T) {
	if testkit.RunNativePackageTest(t) {
		return
	}
	_, f, run, abort, fresh := workflowRecoveryDecisionFixture(t)
	streams := reviewConversationCaller(t, run)
	streams.inlineConfirmation = &workflowInlineConfirmation{}
	display := func(candidate app.ControlCandidate) *workflowInlineDisplay {
		t.Helper()
		err := requireWorkflowControlFeedback(streams, candidate, false)
		view := workflowDisplayFrom(err)
		if view == nil || view.body == "" {
			t.Fatal("control candidate did not prepare its full body", err)
		}
		return view
	}
	before := display(fresh)
	caller, err := workflowCaller(streams)
	if err != nil {
		t.Fatal(err)
	}
	receipts := workflowInlineReceipts{}
	arguments := json.RawMessage(`{"ask":1,"choice":"fresh","reason":"Transfer unfinished work"}`)
	published := receipts.publish(before, "workflow_next", arguments, nil, caller, harness.MCPToolResult{Text: "body pending"}, true)
	original := published.Metadata[workflowConfirmationMetadata].(map[string]string)["receipt"]

	other, err := f.PrepareControl(app.ControlInput{Request: workflow.ControlAbort})
	if err != nil {
		t.Fatal(err)
	}
	other.Event.Request.Adoption = nil
	_, current, err := f.SubmitConversationControl(host.Call{}, other)
	if err != nil || current.Revision <= run.Revision {
		t.Fatal("could not open an independent question", err)
	}
	result := workflowConsumption{Run: current, inlineDisplay: before}
	if result.confirmationDisplay() != before {
		t.Fatal("unrelated progress hid the original display")
	}
	closed := result
	closed.Run.Status = "ABORTED"
	if closed.confirmationDisplay() != nil {
		t.Fatal("a closed run still displays its pending confirmation")
	}
	var refreshed app.ControlCandidate
	for index, ask := range current.PendingAsks {
		if ask.RequestID == string(fresh.Event.Decide.Request) {
			input := fresh.Input
			input.Ask = index + 1
			refreshed, err = f.PrepareControl(input)
			if err != nil {
				t.Fatal(err)
			}
			break
		}
	}
	if refreshed.Event.Decide == nil {
		t.Fatal("the original question disappeared during independent progress")
	}
	after := display(refreshed)
	if after.marker != before.marker || after.body != before.body {
		t.Fatal("unrelated progress changed the prepared confirmation")
	}
	republished := receipts.publish(after, "workflow_next", arguments, nil, caller, harness.MCPToolResult{Text: "body pending"}, true)
	if token := republished.Metadata[workflowConfirmationMetadata].(map[string]string)["receipt"]; token != original {
		t.Fatal("unrelated progress replaced the original receipt")
	}
	claimed, err := receipts.claim(original, caller.Session, false, testDependencies())
	if err != nil || claimed == nil {
		t.Fatal("the original conversation could not claim its original receipt", err)
	}
	streams.inlineConfirmation.receipt = claimed
	if err := requireWorkflowControlFeedback(streams, abort, false); err == nil || workflowDisplayFrom(err) != nil {
		t.Fatal("a different effect on the same question accepted the receipt", err)
	}
	if err := requireWorkflowControlFeedback(streams, refreshed, false); err != nil || streams.inlineConfirmation.awaitingReceipt() {
		t.Fatal("the unchanged candidate did not consume its original receipt", err)
	}
}

func TestConfirmationDisplayReceiptsUseTheSameOriginalConversation(t *testing.T) {
	for _, provider := range []string{host.Codex, host.DeepSeek} {
		t.Run(provider, func(t *testing.T) {
			receipts := workflowInlineReceipts{}
			const body = "原问题。\n\n完整改法。"
			pending := (&workflowInlineConfirmation{}).requiresDisplay(t.Context(), workflowInlineDisplay{marker: "prepared", body: body})
			var feedback *workflowControlFeedbackRequired
			if !errors.As(pending, &feedback) || feedback.display == nil || feedback.problem != "等待当前宿主显示本次确认正文，原决定仍待处理。" {
				t.Fatal("preparing the body did not report that display is still pending", pending)
			}
			view := feedback.display
			caller := host.Call{Provider: provider, Session: "original", CallID: "original-call"}
			arguments := json.RawMessage("{\"candidate\":2}")
			reply := receipts.publish(view, "confirm_control", arguments, nil, caller, harness.MCPToolResult{Text: "body pending"}, provider == host.Codex)
			private := reply.Metadata[workflowConfirmationMetadata].(map[string]string)
			if reply.Text != "body pending" || private["body"] != body || private["receipt"] == "" {
				t.Fatalf("the public result and private display differ from the original: %#v", reply)
			}
			if _, appResource := reply.Metadata["ui"]; appResource != (provider == host.Codex) {
				t.Fatal("resource URI applies only to MCP Apps")
			}
			if _, err := receipts.claim(private["receipt"], "other", false, app.Dependencies{}); err == nil {
				t.Fatal("a different conversation consumed the receipt")
			}
			if _, err := receipts.claim(private["receipt"], caller.Session, true, app.Dependencies{}); err == nil {
				t.Fatal("a replaced program consumed its live receipt")
			}
			original, err := receipts.claim(private["receipt"], caller.Session, false, app.Dependencies{})
			if err != nil || original.caller != caller || string(original.arguments) != string(arguments) || original.name != "confirm_control" {
				t.Fatalf("receipt lost its original tool call: %+v %v", original, err)
			}
			if replay, err := receipts.claim(private["receipt"], caller.Session, true, app.Dependencies{}); replay != nil || err != nil {
				t.Fatalf("a replay in history must neither resume nor fail: %v %v", replay, err)
			}
		})
	}
}
