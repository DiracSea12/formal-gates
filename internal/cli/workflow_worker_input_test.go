package cli

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"formal-gates/internal/app"
	"formal-gates/internal/engine/testkit"
	"formal-gates/internal/engine/workflow"
	"formal-gates/internal/harness"
	"formal-gates/internal/harness/workertest"
	"formal-gates/internal/host"
	"formal-gates/internal/settings"
)

func workerInputFixture(t *testing.T) (*app.Application, string, IO, workflow.ExecutionOperation, host.Invocation) {
	t.Helper()
	f, root, streams := codexConsumer(t)
	view, err := consumeWorkflow(streams, f, root, "native-consumer")
	if err != nil {
		t.Fatal(err)
	}
	op := nativeConsumerOperation(t, view)
	ref := nativeConsumerSource(t, op, "33333333-3333-4333-8333-333333333333", "input-turn")
	nativeConsumerObserve(t, streams, root, op, nativeConsumerFact(t, op, ref, workflow.ExecutionRunning, ""))
	return f, root, streams, op, ref
}

type workerInputConnection struct {
	feed    *io.PipeWriter
	decoder *json.Decoder
}

func connectWorkerInput(t *testing.T, root string, streams IO, capabilities map[string]any) *workerInputConnection {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	input, feed := io.Pipe()
	output, writer := io.Pipe()
	var diagnostics lockedTestBuffer
	done := make(chan int, 1)
	go func() {
		defer writer.Close()
		done <- harness.ServeToolsWithContext(ctx, input, writer, &diagnostics, confirmationTools(), func(callCtx context.Context, name string, raw json.RawMessage, confirm func(any) error, _ json.RawMessage) (any, error) {
			current := streams
			caller, _ := harness.NativeCall(callCtx)
			current.Context, current.nativeCall, current.nativeTool, current.nativeArguments = callCtx, &caller, name, raw
			return callConfirmationTool(name, raw, current, confirm, root, "")
		}, nil, nil)
	}()
	connection := &workerInputConnection{feed: feed, decoder: json.NewDecoder(output)}
	t.Cleanup(func() {
		feed.Close()
		cancel()
		output.Close()
		if code := <-done; code != 0 || diagnostics.String() != "" {
			t.Error("原MCP服务收尾失败", code, diagnostics.String())
		}
		input.Close()
	})
	connection.send(t, map[string]any{"id": "initialize", "method": "initialize", "params": map[string]any{"protocolVersion": "2025-11-25", "capabilities": capabilities}})
	if frame := connection.next(t); frame["id"] != "initialize" || frame["result"] == nil {
		t.Fatal("真实initialize未被使用", frame)
	}
	return connection
}

func (connection *workerInputConnection) send(t *testing.T, value any) {
	t.Helper()
	if err := json.NewEncoder(connection.feed).Encode(value); err != nil {
		t.Fatal(err)
	}
}

func (connection *workerInputConnection) next(t *testing.T) map[string]any {
	t.Helper()
	var frame map[string]any
	if err := connection.decoder.Decode(&frame); err != nil {
		t.Fatal("原MCP连接没有返回预期帧", err)
	}
	return frame
}

func (connection *workerInputConnection) call(t *testing.T, id, operation string, op workflow.ExecutionOperation, ref host.Invocation, arguments any) {
	t.Helper()
	connection.send(t, map[string]any{"id": id, "method": "tools/call", "params": map[string]any{
		"name": "worker", "arguments": map[string]any{"operation": operation, "execution": op.Ref, "arguments": arguments},
		"_meta": map[string]any{"callId": "call-" + id, "x-codex-turn-metadata": map[string]any{"thread_id": ref.Session, "turn_id": "input-turn"}},
	}})
}

func (connection *workerInputConnection) result(t *testing.T, id string, failed bool) map[string]any {
	t.Helper()
	for {
		frame := connection.next(t)
		if frame["method"] == "notifications/cancelled" {
			continue
		}
		result, ok := frame["result"].(map[string]any)
		if frame["id"] != id || !ok || result["isError"] != failed {
			t.Fatal("结果未返回原调用或错误状态不符", id, frame)
		}
		if failed {
			return result
		}
		var value map[string]any
		if err := json.Unmarshal([]byte(result["content"].([]any)[0].(map[string]any)["text"].(string)), &value); err != nil {
			t.Fatal(err)
		}
		return value
	}
}

func originalWorkerInput(question string) map[string]any {
	return map[string]any{"message": "原问题 " + question, "requestedSchema": map[string]any{"type": "object", "properties": map[string]any{
		question: map[string]any{"type": "string", "title": "提货地点", "enum": []string{"North dock " + question, "Blue box " + question}, "enumNames": []string{"北码头", "蓝盒"}}, "note": map[string]any{"type": "string", "title": "补充说明"},
	}, "required": []string{question}}, "questions": []map[string]any{{"choice": question, "text": "note"}}}
}

const (
	workerInputFormMessage = "题面与选项说明见对话，请在此作答。"
	workerInputFormTitle   = "执行者提问\n\n" + workerInputFormMessage
)

// presentWorkerInput waits for the held question, shows its body in the
// controlling conversation and then lets that conversation answer the form.
func presentWorkerInput(t *testing.T, f *app.Application, root string, streams IO, wantBody []string, reply func(*harness.Form)) bool {
	t.Helper()
	run, err := f.Show()
	if err != nil {
		t.Fatal(err)
	}
	shown := false
	streams.inlineConfirmation = &workflowInlineConfirmation{}
	streams.nativeForm = func(value any) error {
		if !shown {
			t.Fatal("正文进入主对话前打开了表单")
		}
		form := value.(*harness.Form)
		if form.Message != workerInputFormMessage {
			t.Fatal("原生表单携带了正文", form.Message)
		}
		reply(form)
		return nil
	}
	var display *workflowInlineDisplay
	deadline := time.Now().Add(5 * time.Second)
	for display == nil {
		changed, err := relayWorkflowNativeInteractions(streams, root, run)
		if display = workflowDisplayFrom(err); display == nil && (changed || err != nil || time.Now().After(deadline)) {
			t.Fatal("子职责问题没有先交主对话展示", changed, err)
		}
		time.Sleep(10 * time.Millisecond)
	}
	for _, text := range wantBody {
		if !strings.Contains(display.body, text) {
			t.Fatal("主对话正文缺少原题内容", text, display.body)
		}
	}
	receipts := workflowInlineReceipts{}
	receipt, _ := receipts.reserve(display, "drive", mustJSON(t, map[string]any{"root": root, "run": 1}), nil, *streams.nativeCall, true, false)
	if streams.inlineConfirmation.receipt, err = receipts.claim(receipt.token, streams.nativeCall.Session, false, streams.Application); err != nil {
		t.Fatal(err)
	}
	shown = true
	changed, err := relayWorkflowNativeInteractions(streams, root, run)
	if err != nil {
		t.Fatal(err)
	}
	return changed
}

func originalWorkerReply(question, note string, position int) func(*harness.Form) {
	return func(form *harness.Form) {
		form.RequestID, form.Action, form.HostAction = "form-"+question, "accept", "accept"
		form.Content, _ = json.Marshal(map[string]string{question: []string{"North dock " + question, "Blue box " + question}[position], "note": note})
		form.RawContent = form.Content
	}
}

func TestWorkerInputOriginalMCPRoundTrip(t *testing.T) {
	f, root, streams, op, ref := workerInputFixture(t)
	before := nativeConsumerState(t, f)
	connection := connectWorkerInput(t, root, streams, map[string]any{})
	var request struct{ Prompt string }
	if err := json.Unmarshal(op.Request, &request); err != nil || !strings.Contains(request.Prompt, "operation=input") || !strings.Contains(request.Prompt, `"requestedSchema"`) {
		t.Fatal("首条提示词没有说明怎样提问", request.Prompt, err)
	}
	notes := []string{"  本人原备注\n第二行  ", "另选蓝盒", ""}
	for index, note := range notes {
		question := fmt.Sprintf("label_%d", index)
		connection.call(t, question, "input", op, ref, originalWorkerInput(question))
		choice := index % 2
		if !presentWorkerInput(t, f, root, streams, []string{"原问题 " + question, "1. 北码头\n2. 蓝盒"}, originalWorkerReply(question, note, choice)) {
			t.Fatal("主对话的答复没有提交")
		}
		value := connection.result(t, question, false)
		if !reflect.DeepEqual(value, map[string]any{"action": "accept", "content": map[string]any{question: []string{"North dock " + question, "Blue box " + question}[choice], "note": note}}) {
			t.Fatal("原题身份、实际选择或原备注未逐字返回", value)
		}
	}
	if !reflect.DeepEqual(before, nativeConsumerState(t, f)) {
		t.Fatal("工具输入改变执行或完成事实")
	}
	run, err := f.Show()
	if err != nil {
		t.Fatal(err)
	}
	delivered := workflowConsumption{Run: run}
	if err := collectWorkflowUserReplies(&delivered, streams, f, root, run.RunID); err != nil {
		t.Fatal(err)
	}
	if delivered.UserReply == nil || len(delivered.UserReplies) != 1 || len(delivered.Work) != 2 {
		t.Fatal("主对话只需交付含文字的两次回答", delivered.UserReply, delivered.UserReplies)
	}
	for index, reply := range append([]workflowUserReply{*delivered.UserReply}, delivered.UserReplies...) {
		var content map[string]string
		question := fmt.Sprintf("label_%d", index)
		if err := json.Unmarshal([]byte(reply.Content), &content); err != nil || !reply.Accepted || !reply.acceptedIn(streams.nativeCall.Session) || content[question] != []string{"North dock " + question, "Blue box " + question}[index] {
			t.Fatal("主对话收到的不是用户的原回答", reply, err)
		}
		show := delivered.Work[index]
		want := "原问题 " + question + "\n提货地点：" + []string{"北码头", "蓝盒"}[index] + "\n补充说明：" + notes[index]
		if show.Kind != app.WorkShow || show.Text != want {
			t.Fatal("SHOW 应使用原题面、选项名称和逐字备注", show, want)
		}
	}
	answers, err := workflowWorkerAnswers(root, run)
	if want := []string{"提货地点：北码头；补充说明：" + notes[0], "提货地点：蓝盒；补充说明：另选蓝盒", "提货地点：北码头"}; err != nil || !reflect.DeepEqual(answers, want) {
		t.Fatal("三次回答应各有短标题和所选内容，不重复题面", answers, err)
	}
	item := workflowReplyInput{Item: delivered.Work[0].Item}
	if _, err := item.submit(&streams, f, app.WorkShow); err != nil {
		t.Fatal(err)
	}
	if remaining, err := pendingWorkflowUserReplies(f, root, run.RunID); err != nil || len(remaining) != 1 || remaining[0].Content != delivered.UserReplies[0].Content {
		t.Fatal("首项收悉影响了第二项的原始回复", remaining, err)
	}
	if _, err := (workflowReplyInput{Item: delivered.Work[1].Item}).submit(&streams, f, app.WorkShow); err != nil {
		t.Fatal(err)
	}
	if remaining, err := pendingWorkflowUserReplies(f, root, run.RunID); err != nil || len(remaining) != 0 {
		t.Fatal("已确认收悉的回答再次送达", remaining, err)
	}
	file, err := os.Open(filepath.Join(op.Directory, "native-tool-calls.jsonl"))
	if err != nil {
		t.Fatal(err)
	}
	defer file.Close()
	scan := bufio.NewScanner(file)
	count := 0
	for scan.Scan() {
		var receipt struct {
			Request struct {
				Params struct {
					Caller    host.Call
					Execution workflow.ExecutionRef
					Arguments map[string]any
				}
			}
			Result struct {
				IsError bool
				Form    harness.Form
			}
		}
		if err := json.Unmarshal(scan.Bytes(), &receipt); err != nil {
			t.Fatal(err)
		}
		question := fmt.Sprintf("label_%d", count)
		if receipt.Request.Params.Caller.Session != ref.Session || receipt.Request.Params.Caller.Turn != "input-turn" || receipt.Request.Params.Caller.CallID != "call-"+question || receipt.Request.Params.Execution != op.Ref || receipt.Request.Params.Arguments["message"] != "原问题 "+question || receipt.Result.IsError || receipt.Result.Form.RequestID != "form-"+question || receipt.Result.Form.HostAction != "accept" || len(receipt.Result.Form.RawContent) == 0 {
			t.Fatal("原调用、原表单请求或原回包未保存在原收据", string(scan.Bytes()))
		}
		count++
	}
	if count != len(notes) || scan.Err() != nil {
		t.Fatal("原调用收据不完整", count, scan.Err())
	}
}

func TestWorkerInputReachesTheConversationAdvancingTheRun(t *testing.T) {
	if testkit.RunNativePackageTest(t) {
		return
	}
	nativeReviewHome(t)
	root := t.TempDir()
	saveReviewOnlyConfiguration(t, root)
	home, err := os.UserHomeDir()
	if err != nil {
		t.Fatal(err)
	}
	if _, err := settings.EditConfiguration(root, home, "project", "仅评审", nil, func(c *settings.Configuration) error {
		c.Execution = map[string]settings.ExecutionChoice{"product-review": {Provider: host.Claude, Model: "opus", ReasoningEffort: "max"}}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	f := startAdmittedEngineRunForOwner(t, root, host.Claude, app.OwnerBinding{Session: "starting-parent"}, nil)
	// claudeDisplayCalls drives as this conversation.
	const advancing = "displaying-parent"
	streams := IO{Application: testDependencies(), Services: testExecutionServices(), Context: t.Context(), owner: &app.OwnerBinding{Session: advancing},
		nativeCall: &host.Call{Provider: host.Claude, Session: advancing}, nativeSource: &workflowNativeSource{Session: advancing}}
	view, err := consumeWorkflow(streams, f, root, f.RunID())
	if err != nil {
		t.Fatal(err)
	}
	op := nativeConsumerOperation(t, view)
	if started := nativeConsumerState(t, f).OwnerSession; started != "starting-parent" || op.Parent != advancing {
		t.Fatal("执行应由启动会话之外的主会话派发", started, op.Parent)
	}
	ref := nativeConsumerSource(t, op, "native-child", "input-turn")
	nativeConsumerObserve(t, streams, root, op, nativeConsumerFact(t, op, ref, workflow.ExecutionRunning, ""))
	forms := 0
	drive := claudeDisplayCalls(t, root, view.Run, func(id any, params map[string]any) (any, map[string]any) {
		forms++
		if params["message"] != workerInputFormTitle {
			t.Error("主会话收到的不是执行者提问", params["message"])
		}
		return id, map[string]any{"action": "accept", "content": map[string]any{"label": "Blue box label", "label-note": "本人备注"}}
	})

	question := map[string]any{"root": root, "operation": "input", "execution": op.Ref, "arguments": originalWorkerInput("label")}
	nativeConsumerRecord(t, ref.Transcript, map[string]any{"type": "assistant", "uuid": "question", "sessionId": advancing, "agentId": ref.Session, "isSidechain": true, "requestRef": "request-" + ref.Turn, "message": map[string]any{"model": "claude-opus-model", "content": []any{map[string]any{"type": "tool_use", "id": "question-call", "name": "mcp__plugin_formal-gates_formal-gates__worker", "input": question}}}})
	question["source"] = host.CallSource{Session: advancing, Agent: ref.Session}
	worker, closeWorker := serveToolConnection(t, []string{"--root", root}, false, nil)
	t.Cleanup(closeWorker)
	answered := make(chan map[string]any, 1)
	go func() {
		answered <- worker(host.WorkerTool, question, map[string]string{"claudecode/toolUseId": "question-call"})
	}()
	waitWorkerInputPending(t, op)

	child := host.Call{Provider: host.Claude, Session: advancing, Agent: ref.Session}
	if changed, err := harness.RelayNativeInteractions(filepath.Join(root, app.EngineNamespace, op.Ref.RunID), "child", nil, func(any) error {
		return fmt.Errorf("子代理取到了交给主会话的提问")
	}, nil, child); changed || err != nil {
		t.Fatal("子代理不能取走提问", changed, err)
	}
	type driven struct{ shown, reply claudeReply }
	returned := make(chan driven, 1)
	go func() {
		defer close(returned)
		shown, reply := drive("drive", "answering-drive", map[string]any{})
		returned <- driven{shown, reply}
	}()
	select {
	case result := <-answered:
		var value any
		if err := json.Unmarshal([]byte(replyText(t, result)), &value); err != nil || result["isError"] != false || !reflect.DeepEqual(value, map[string]any{"action": "accept", "content": map[string]any{"label": "Blue box label", "note": "本人备注"}}) {
			t.Fatal("答复没有回到原调用", result)
		}
	case <-time.After(20 * time.Second):
		t.Fatal("原调用没有收到答复")
	}

	if _, err := workertest.Tool(op.Directory, "submit", ref.Session, json.RawMessage(`{"findings":[]}`), streams.Services); err != nil {
		t.Fatal(err)
	}
	nativeConsumerComplete(t, ref, "answer")
	nativeConsumerObserve(t, streams, root, op, nativeConsumerFact(t, op, ref, workflow.ExecutionEnded, workflow.ExecutionCompleted))
	result := <-returned
	if body := result.shown.facts.FeedbackDeliveries[0].Feedback; forms != 1 || !strings.Contains(body, "原问题 label") {
		t.Fatal("主会话没有先收到题面再作答", forms, body)
	}
	if !strings.Contains(result.reply.text, "提货地点：蓝盒\n补充说明：本人备注") {
		t.Fatal("主会话没有收到用户的原回答", result.reply.text)
	}
}

func TestWorkerInputRejectsNonObjectFieldBeforeElicitation(t *testing.T) {
	f, root, streams, op, ref := workerInputFixture(t)
	connection := connectWorkerInput(t, root, streams, map[string]any{})
	fields := map[string]any{"path": "string"}
	input := map[string]any{"message": "请输入路径", "requestedSchema": map[string]any{
		"type": "object", "properties": fields, "required": []string{"path"},
	}}
	connection.call(t, "invalid", "input", op, ref, input)
	result := connection.result(t, "invalid", true)
	message := result["content"].([]any)[0].(map[string]any)["text"].(string)
	if !strings.Contains(message, "path") || !strings.Contains(message, "object") {
		t.Fatal("原调用未收到字段名和所需格式", result)
	}
	run, err := f.Show()
	if err != nil {
		t.Fatal(err)
	}
	streams.inlineConfirmation = &workflowInlineConfirmation{}
	streams.nativeForm = func(any) error { return fmt.Errorf("错误字段交给了父宿主") }
	if changed, err := relayWorkflowNativeInteractions(streams, root, run); changed || err != nil {
		t.Fatal("错误字段进入待答流程", changed, err)
	}

	fields["path"] = map[string]any{"type": "string", "title": "路径"}
	connection.call(t, "corrected", "input", op, ref, input)
	answer := map[string]any{"action": "accept", "content": map[string]any{"path": "docs"}}
	presentWorkerInput(t, f, root, streams, []string{"请输入路径"}, func(form *harness.Form) {
		if !reflect.DeepEqual(form.RequestedSchema["properties"], fields) {
			t.Fatal("更正后的原字段未交给宿主", form.RequestedSchema)
		}
		form.Action, form.Content = "accept", json.RawMessage(`{"path":"docs"}`)
	})
	if value := connection.result(t, "corrected", false); !reflect.DeepEqual(value, answer) {
		t.Fatal("更正后的调用没有收到原答复", value)
	}
}

func TestWorkerInputUnansweredCallsReuseOriginalExecution(t *testing.T) {
	for _, action := range []string{"decline", "disconnect", "cancel-call"} {
		t.Run(action, func(t *testing.T) {
			f, root, streams, op, ref := workerInputFixture(t)
			before := nativeConsumerState(t, f)
			connection := connectWorkerInput(t, root, streams, map[string]any{})
			connection.call(t, "unanswered", "input", op, ref, originalWorkerInput("original"))
			switch action {
			case "disconnect":
				waitWorkerInputPending(t, op)
				connection.feed.Close()
			case "cancel-call":
				waitWorkerInputPending(t, op)
				connection.send(t, map[string]any{"method": "notifications/cancelled", "params": map[string]any{"requestId": "unanswered"}})
			default:
				presentWorkerInput(t, f, root, streams, nil, func(form *harness.Form) {
					originalWorkerReply("original", "  未采纳原话  ", 0)(form)
					form.Action, form.HostAction = action, action
				})
			}
			connection.result(t, "unanswered", true)
			if !reflect.DeepEqual(before, nativeConsumerState(t, f)) {
				t.Fatal("未答原问题被记为执行或完成")
			}
			if action == "disconnect" {
				connection = connectWorkerInput(t, root, streams, map[string]any{})
			}
			connection.call(t, "answered", "input", op, ref, originalWorkerInput("original"))
			presentWorkerInput(t, f, root, streams, []string{"原问题 original"}, originalWorkerReply("original", "", 1))
			value := connection.result(t, "answered", false)
			if value["content"].(map[string]any)["original"] != "Blue box original" {
				t.Fatal("恢复未使用同一原执行或消费了旧答复", value)
			}
		})
	}
}

func waitWorkerInputPending(t *testing.T, op workflow.ExecutionOperation) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for {
		var pending []map[string]any
		body, _ := os.ReadFile(filepath.Join(op.Directory, "interaction-pending.json"))
		if json.Unmarshal(body, &pending) == nil && len(pending) == 1 && pending[0]["status"] == "pending" {
			return
		}
		if time.Now().After(deadline) {
			t.Fatal("原调用没有保留问题", string(body))
		}
		time.Sleep(10 * time.Millisecond)
	}
}

func TestDismissedWorkerInputReopensForItsOriginalCall(t *testing.T) {
	f, root, streams, op, ref := workerInputFixture(t)
	before := nativeConsumerState(t, f)
	connection := connectWorkerInput(t, root, streams, map[string]any{})
	connection.call(t, "unanswered", "input", op, ref, originalWorkerInput("original"))
	var material string
	dismiss := func(form *harness.Form) {
		if material == "" {
			material = form.RequestMaterial
		}
		form.Action, form.HostAction = "cancel", "cancel"
	}
	question := []string{"原问题 original", "1. 北码头\n2. 蓝盒"}
	if presentWorkerInput(t, f, root, streams, question, dismiss) {
		t.Fatal("关闭表单生成了答复")
	}
	parent := host.Call{Provider: ref.Provider, Session: ref.Parent}
	runDir := filepath.Join(root, app.EngineNamespace, op.Ref.RunID)
	quiet := func() {
		t.Helper()
		if changed, err := harness.RelayNativeInteractions(runDir, "reconnected-parent", nil, func(any) error {
			return fmt.Errorf("automatic drive presented a dismissed worker form")
		}, nil, parent); changed || err != nil {
			t.Fatal("关闭后应安静保留原问题", changed, err)
		}
	}
	quiet()
	if _, err := os.Stat(filepath.Join(op.Directory, "interaction-answer.json")); !os.IsNotExist(err) {
		t.Fatal("关闭生成了业务答复", err)
	}
	var shown, diagnostics bytes.Buffer
	var views []map[string]any
	if code := harness.NativeShow(runDir, &shown, &diagnostics); code != 0 || json.Unmarshal(shown.Bytes(), &views) != nil ||
		len(views) != 1 || views[0]["question"] != float64(1) || views[0]["summary"] != "原问题 original" {
		t.Fatal("原问题未保持可查询", code, shown.String(), diagnostics.String())
	}
	if _, exposed := views[0]["material"]; exposed {
		t.Fatal("问题查询泄漏了内部材料路径", shown.String())
	}
	if err := harness.ReopenNativeForm(material, host.Call{Provider: ref.Provider, Session: ref.Session, Parent: ref.Parent}); err == nil {
		t.Fatal("子代理重新打开了交给主会话的提问")
	}
	note := "  本人原备注\n第二行  "
	for i, reply := range []func(*harness.Form){dismiss, originalWorkerReply("original", note, 1)} {
		closed, err := harness.DismissedNativeForms(runDir)
		if err != nil || len(closed) != 1 || material == "" || closed[0].RequestMaterial != material || closed[0].ReopenCount != i {
			t.Fatal("未保留唯一关闭的原问题、材料和重开次数", i, closed, err)
		}
		if err := harness.ReopenNativeForm(closed[0].RequestMaterial, parent); err != nil {
			t.Fatal(err)
		}
		if presentWorkerInput(t, f, root, streams, question, reply) != (i == 1) {
			t.Fatal("原父宿主未能接回未答问题")
		}
		quiet()
	}
	if value := connection.result(t, "unanswered", false); !reflect.DeepEqual(value, map[string]any{"action": "accept", "content": map[string]any{"original": "Blue box original", "note": note}}) {
		t.Fatal("旧调用没有消费同一原问题的答复", value)
	}
	if !reflect.DeepEqual(before, nativeConsumerState(t, f)) {
		t.Fatal("关闭或恢复原表单改变了原执行状态")
	}
}

func TestWorkerInputStoppedCallerRejectsLateAnswer(t *testing.T) {
	f, root, streams, op, ref := workerInputFixture(t)
	connection := connectWorkerInput(t, root, streams, map[string]any{})
	foreign := ref
	foreign.Session = "44444444-4444-4444-8444-444444444444"
	connection.call(t, "foreign", "input", op, foreign, originalWorkerInput("foreign"))
	connection.result(t, "foreign", true)
	before := nativeConsumerState(t, f)
	connection.call(t, "stopped", "input", op, ref, originalWorkerInput("late"))
	presentWorkerInput(t, f, root, streams, nil, func(form *harness.Form) {
		nativeConsumerRecord(t, ref.Transcript, map[string]any{"type": "event_msg", "payload": map[string]any{"type": "task_complete", "turn_id": "input-turn"}})
		originalWorkerReply("late", "  迟到原话  ", 1)(form)
	})
	connection.result(t, "stopped", true)
	if !reflect.DeepEqual(before, nativeConsumerState(t, f)) {
		t.Fatal("迟到回答改变原执行状态")
	}
	body, err := os.ReadFile(filepath.Join(op.Directory, "native-tool-calls.jsonl"))
	var receipt struct {
		Result struct {
			IsError bool
			Value   any
			Form    harness.Form
		}
	}
	if err != nil || json.Unmarshal(body, &receipt) != nil || !receipt.Result.IsError || receipt.Result.Value != nil || string(receipt.Result.Form.Content) != "null" || !strings.Contains(string(receipt.Result.Form.UnacceptedContent), "迟到原话") {
		t.Fatal("迟到原回包被接纳或未保留原证据", err, string(body))
	}
}

func TestWorkerInputWaitReleasesExecutionWriteWindow(t *testing.T) {
	f, root, streams, op, ref := workerInputFixture(t)
	connection := connectWorkerInput(t, root, streams, map[string]any{})
	connection.call(t, "question", "input", op, ref, originalWorkerInput("pending"))
	waitWorkerInputPending(t, op)
	connection.call(t, "workspace", "workspace", op, ref, map[string]any{"action": "list"})
	if value := connection.result(t, "workspace", false); value["listing"] == nil {
		t.Fatal("等待本人输入阻塞了原工作区通道", value)
	}
	presentWorkerInput(t, f, root, streams, nil, originalWorkerReply("pending", "", 0))
	connection.result(t, "question", false)
}
