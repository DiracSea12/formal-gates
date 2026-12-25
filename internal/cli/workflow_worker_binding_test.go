package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"formal-gates/internal/app"
	"formal-gates/internal/engine/review"
	"formal-gates/internal/engine/vcs"
	"formal-gates/internal/engine/worker"
	"formal-gates/internal/engine/workflow"
	"formal-gates/internal/harness"
	"formal-gates/internal/host"
	"formal-gates/internal/lifecycle"
	"formal-gates/internal/panel"
	"formal-gates/internal/settings"
)

func workerBindingFixture(t *testing.T, provider string) (*app.Application, string, IO, workflow.ExecutionOperation, host.Invocation) {
	t.Helper()
	var f *app.Application
	var root string
	var streams IO
	var op workflow.ExecutionOperation
	if provider == host.Claude {
		f, root, streams = claudeConsumer(t)
	} else if provider == host.DeepSeek {
		f, root, streams = nativeConsumer(t, provider, `["provider","model"]`, "high")
	} else {
		f, root, streams = codexConsumer(t)
	}
	if provider == host.DeepSeek {
		run, err := f.Drive()
		if err != nil || len(run.PendingActions) != 1 {
			t.Fatal("fixture needs one issued review action", run.PendingActions, err)
		}
		for action := range run.PendingActions {
			op = workflowExecutionFixture(t, f, action)
		}
	} else {
		view, err := consumeWorkflow(streams, f, root, "native-consumer")
		if err != nil {
			t.Fatal(err)
		}
		op = nativeConsumerOperation(t, view)
	}
	return f, root, streams, op, workerBindingSource(t, root, streams, op, "33333333-3333-4333-8333-333333333333")
}

func workerBindingSource(t *testing.T, root string, streams IO, op workflow.ExecutionOperation, child string) host.Invocation {
	t.Helper()
	if op.Provider != host.DeepSeek {
		ref := nativeConsumerSource(t, op, child, "input-turn")
		nativeConsumerObserve(t, streams, root, op, nativeConsumerFact(t, op, ref, workflow.ExecutionRunning, ""))
		return ref
	}
	ref := host.Invocation{Provider: op.Provider, Session: op.Locator, Parent: op.Parent, RunID: "native-activation-" + child, Transcript: filepath.Join(op.Directory, "native-session.jsonl"), UsageTranscript: filepath.Join(op.Directory, "native-events.jsonl")}
	nativeConsumerRecord(t, ref.Transcript, map[string]any{"header": map[string]any{"id": ref.Session, "parentSession": ref.Parent, "origin": "subagent", "isSeeded": false, "cwd": op.Workspace}, "inheritedEventCount": 0})
	for index, event := range []struct {
		kind string
		data any
	}{
		{"turn/start", map[string]any{"turn": 0}},
		{"subagent/descriptor", map[string]any{"version": 3, "mode": "continuable"}},
		{"approval/policy", map[string]any{"policy": "ask"}},
		{"sandbox/mode", map[string]any{"mode": "workspace-write"}},
		{"request/header", map[string]any{"header": map[string]any{"config": map[string]any{"provider": "provider", "model": "model", "reasoningEffort": "high"}}}},
	} {
		nativeConsumerRecord(t, ref.Transcript, map[string]any{"sessionId": ref.Session, "event": map[string]any{"seq": index, "type": event.kind, "data": event.data}})
	}
	mustWriteCLI(t, ref.UsageTranscript, "")
	fact := nativeConsumerFact(t, op, ref, workflow.ExecutionStarted, "")
	fact.Source = filepath.Join(op.Directory, "native-observation-started.json")
	body := mustJSON(t, struct {
		workflow.ExecutionObservation
		Native any `json:"native"`
	}{fact, map[string]any{"id": ref.Session, "runId": ref.RunID}})
	mustWriteCLI(t, fact.Source, string(body))
	nativeConsumerObserve(t, streams, root, op, fact)
	return ref
}

// workerContextCall is a child's request for the context of its own duty.
const workerContextCall = `{"operation":"workspace","arguments":{"action":"context"}}`

// workerCallReached reports whether the native call with this id was carried
// out in the operation's own execution.
func workerCallReached(t *testing.T, op workflow.ExecutionOperation, id string) bool {
	t.Helper()
	for call, err := range worker.ToolCalls(op.Directory, 0) {
		var params struct{ Caller host.Call }
		if err != nil || json.Unmarshal(call.Params, &params) != nil {
			t.Fatal("the execution's worker calls cannot be read back", err)
		}
		if params.Caller.CallID == id {
			return call.Execution == op.Ref
		}
	}
	return false
}

func workerBindingCall(t *testing.T, streams IO, op workflow.ExecutionOperation, ref host.Invocation, id string, raw json.RawMessage) IO {
	t.Helper()
	metadata := map[string]any{"callId": id, "x-codex-turn-metadata": map[string]string{"thread_id": ref.Session, "turn_id": "input-turn"}}
	var source *host.CallSource
	if ref.Provider == host.Claude {
		metadata = map[string]any{"claudecode/toolUseId": id}
		source = &host.CallSource{Session: op.Parent, Agent: ref.Session}
		nativeConsumerRecord(t, ref.Transcript, map[string]any{"type": "assistant", "uuid": id, "sessionId": op.Parent, "agentId": ref.Session, "isSidechain": true, "requestRef": "request-" + ref.Turn, "message": map[string]any{"model": "claude-opus-model", "content": []any{map[string]any{"type": "tool_use", "id": id, "name": "mcp__plugin_formal-gates_formal-gates__worker", "input": raw}}}})
	} else if ref.Provider == host.DeepSeek {
		metadata = map[string]any{"formal-gates/owner": map[string]string{"provider": ref.Provider, "session": ref.Session, "parent": ref.Parent}, "formal-gates/call-id": id}
	}
	caller, err := host.ReadCall(mustJSON(t, metadata), source)
	if err != nil || !caller.ManagedChild {
		t.Fatal("actual native child call lost its scope", caller, err)
	}
	streams.nativeCall, streams.nativeSource, streams.nativeTool, streams.nativeArguments = &caller, nil, "worker", raw
	return streams
}

func TestNativeWorkerSemanticCallsShareAutomaticBinding(t *testing.T) {
	for _, provider := range []string{host.Codex, host.Claude, host.DeepSeek} {
		t.Run(provider, func(t *testing.T) {
			f, root, streams, op, ref := workerBindingFixture(t, provider)
			serviceRoot := filepath.Join(root, "child-workspace")
			conflicting := op.Ref
			conflicting.ExecutionID = "different-execution"
			for index, stated := range []map[string]any{{"root": t.TempDir()}, {"runId": "different-run"}, {"execution": conflicting}} {
				stated["operation"], stated["arguments"] = "workspace", map[string]string{"action": "context"}
				raw, id := mustJSON(t, stated), fmt.Sprint("stated-", index)
				current := workerBindingCall(t, streams, op, ref, id, raw)
				if _, err := callConfirmationTool("worker", raw, current, nil, serviceRoot, ""); err != nil {
					t.Fatal("what the child wrote down kept it from its own work", stated, err)
				}
				if !workerCallReached(t, op, id) {
					t.Fatal("what the child wrote down changed its execution", stated)
				}
			}
			var request struct{ Prompt string }
			if err := json.Unmarshal(op.Request, &request); err != nil || !strings.Contains(request.Prompt, `"name":"workspace"`) || !strings.Contains(request.Prompt, `"name":"submit"`) || strings.Contains(request.Prompt, "submit_semantics") {
				t.Fatal("the first prompt names other operations than the ones the child can call", request.Prompt, err)
			}
			for _, operation := range []string{"workspace", "submit"} {
				for repeat := range 2 {
					id := fmt.Sprintf("%s-%d", operation, repeat)
					arguments := map[string]any{"action": "list"}
					if operation == "submit" {
						arguments = map[string]any{"findings": []any{}}
					}
					input := map[string]any{"operation": operation, "arguments": arguments}
					if repeat == 1 {
						input["runId"] = filepath.Base(root)
					}
					raw := mustJSON(t, input)
					current := workerBindingCall(t, streams, op, ref, id, raw)
					call := &toolCall{serveRoot: serviceRoot, IO: current}
					canonicalRoot, _ := panel.CanonicalRoot(root)
					confirm := func(any) error {
						t.Fatal("ordinary semantic call opened a business form")
						return nil
					}
					value, err := callConfirmationTool("worker", raw, current, confirm, serviceRoot, "")
					if err != nil {
						t.Fatal("native semantic call required copied binding", operation, err)
					}
					if scope := call.scope("worker", raw, *current.nativeCall); scope != canonicalRoot+"\x00"+op.Ref.RunID {
						t.Fatal("automatic worker lost its original scheduling scope", scope)
					}
					if !workerCallReached(t, op, id) {
						t.Fatal("the call was carried out for another execution", id)
					}
					if operation == "submit" && value.(map[string]any)["submitted"] != true {
						t.Fatal("the published submit operation did not accept the result", value)
					}
				}
			}
			raw := json.RawMessage(`{"operation":"submit_semantics","arguments":{"findings":[]}}`)
			current := workerBindingCall(t, streams, op, ref, "wrong-operation", raw)
			if _, err := callConfirmationTool("worker", raw, current, nil, serviceRoot, ""); err == nil || !strings.Contains(err.Error(), "unknown worker operation submit_semantics") {
				t.Fatal("app-server name became a native worker operation", err)
			}
			body := readNativeConsumerFile(t, filepath.Join(op.Directory, "native-tool-calls.jsonl"))
			decoder := json.NewDecoder(bytes.NewReader(body))
			count := 0
			for decoder.More() {
				if count >= 7 {
					t.Fatal("unexpected semantic receipt", count)
				}
				var receipt struct {
					Request struct {
						Method string
						Params struct {
							Execution workflow.ExecutionRef
							Session   string
							Operation string
							Arguments json.RawMessage
						}
					}
				}
				if err := decoder.Decode(&receipt); err != nil || receipt.Request.Method != "workflow/worker" || receipt.Request.Params.Execution != op.Ref || receipt.Request.Params.Session != ref.Session || receipt.Request.Params.Operation != []string{"workspace", "workspace", "workspace", "workspace", "workspace", "submit", "submit"}[count] {
					t.Fatal("semantic receipt lost exact caller or execution", count, receipt, err)
				}
				if receipt.Request.Params.Operation == "submit" && string(receipt.Request.Params.Arguments) != `{"findings":[]}` {
					t.Fatal("semantic receipt changed the submitted arguments", receipt)
				}
				count++
			}
			if count != 7 {
				t.Fatal("original semantic receipts are incomplete", count)
			}
			if _, err := streams.Application.Open(root, op.Ref.RunID); err != nil {
				t.Fatal("automatic calls prevented original state recovery", err)
			}
			if nativeConsumerState(t, f).RunID != op.Ref.RunID {
				t.Fatal("automatic call changed the original run")
			}
		})
	}
}

func TestParallelNativeCallersResolveTheirOwnOriginalProjectAndMaterial(t *testing.T) {
	for _, fixture := range []struct {
		provider string
		consumer func(*testing.T) (*app.Application, string, IO)
	}{{host.Codex, codexConsumer}, {host.Claude, claudeConsumer}} {
		t.Run(fixture.provider, func(t *testing.T) {
			_, firstRoot, firstStreams, first, firstRef := workerBindingFixture(t, fixture.provider)
			secondOwner, secondRoot, secondStreams := fixture.consumer(t)
			view, err := consumeWorkflow(secondStreams, secondOwner, secondRoot, "native-consumer")
			if err != nil {
				t.Fatal(err)
			}
			second := nativeConsumerOperation(t, view)
			secondRef := workerBindingSource(t, secondRoot, secondStreams, second, "44444444-4444-4444-8444-444444444444")
			home, _ := os.UserHomeDir()
			userGates, _ := settings.GateDirs(secondRoot, home)
			if err := lifecycle.RegisterProjectLocation(lifecycle.ProjectLocations(userGates), firstRoot); err != nil {
				t.Fatal(err)
			}
			raw := json.RawMessage(workerContextCall)
			calls := []string{"first-context", "second-context"}
			operations := []workflow.ExecutionOperation{first, second}
			streams := []IO{workerBindingCall(t, firstStreams, first, firstRef, calls[0], raw), workerBindingCall(t, secondStreams, second, secondRef, calls[1], raw)}
			serviceRoot := t.TempDir()
			for range 2 {
				completed := make(chan error, 2)
				for _, current := range streams {
					go func() {
						_, err := callConfirmationTool("worker", raw, current, nil, serviceRoot, "")
						completed <- err
					}()
				}
				for range streams {
					if err := <-completed; err != nil {
						t.Fatal("parallel native caller lost its own original binding", err)
					}
				}
			}
			for index, op := range operations {
				if !workerCallReached(t, op, calls[index]) || workerCallReached(t, op, calls[1-index]) {
					t.Fatal("native caller acquired a sibling project's original duty", index)
				}
			}
		})
	}
}

func TestClaudeAutomaticBindingPreservesOriginalNativeToolArguments(t *testing.T) {
	_, root, streams, op, ref := workerBindingFixture(t, host.Claude)
	original := json.RawMessage(`{"operation":"workspace","arguments":{"action":"list"}}`)
	current := workerBindingCall(t, streams, op, ref, "original-semantic-call", original)
	changed := json.RawMessage(`{"operation":"workspace","arguments":{"action":"context"}}`)
	current.nativeArguments = changed
	if _, err := callConfirmationTool("worker", changed, current, nil, root, ""); err == nil || !strings.Contains(err.Error(), "native tool arguments differ") {
		t.Fatal("automatic identity binding changed the original transcript argument proof", err)
	}
	if _, err := os.Stat(filepath.Join(op.Directory, "native-tool-calls.jsonl")); !os.IsNotExist(err) {
		t.Fatal("changed native semantic arguments reached the managed workspace", err)
	}
	current.nativeArguments = original
	if _, err := callConfirmationTool("worker", original, current, nil, root, ""); err != nil {
		t.Fatal("unchanged native semantic arguments were rejected", err)
	}
}

func TestClaudeStepObservationKeepsItsOriginalExecutionWithoutReceivingWork(t *testing.T) {
	f, root, streams := claudeConsumer(t)
	initial, err := consumeWorkflow(streams, f, root, "native-consumer")
	if err != nil {
		t.Fatal(err)
	}
	op := nativeConsumerOperation(t, initial)
	forms := 0
	streams.nativeForm = func(any) error { forms++; return errors.New("unexpected native form") }
	observe := func(fact workflow.ExecutionObservation) (any, error) {
		return callConfirmationTool("worker", mustJSON(t, map[string]any{"root": root, "runId": op.Ref.RunID,
			"execution": op.Ref, "operation": "observe", "observation": fact, "observeOnly": true}), streams, nil, root, "")
	}
	projection := func(fact workflow.ExecutionObservation, connected, released bool) {
		t.Helper()
		value, err := observe(fact)
		if err != nil {
			t.Fatal("original observation could not use its read-only session", err)
		}
		response := hostAnswer(t, value, nil)
		if len(response.Operations) != 0 {
			t.Fatal("qualification observation claimed execution work", response.Operations)
		}
		binding := response.Binding
		exists := binding != nil
		if exists != connected || exists && (binding.Reference.Provider != host.Claude ||
			binding.Released != released || fact.Kind == workflow.ExecutionRunning && binding.Running == released) {
			t.Fatal("qualification observation lost its original binding or lifecycle", binding, exists)
		}
	}
	before := nativeConsumerState(t, f)
	for range 2 {
		projection(workflow.ExecutionObservation{}, false, false)
		if !reflect.DeepEqual(before.Attempts, nativeConsumerState(t, f).Attempts) {
			t.Fatal("pending native input advanced or replaced its original execution")
		}
	}
	ref := nativeConsumerSource(t, op, "observed-child", "observed-turn")
	running := nativeConsumerFact(t, op, ref, workflow.ExecutionRunning, "")
	for range 2 {
		projection(running, true, false)
	}
	if _, err := streams.Application.Open(root, op.Ref.RunID); err != nil {
		t.Fatal("read-only observation prevented the original run from reopening", err)
	}
	raw := json.RawMessage(workerContextCall)
	current := workerBindingCall(t, streams, op, ref, "observed-context", raw)
	if value, err := callConfirmationTool("worker", raw, current, nil, root, ""); err != nil || !workerCallReached(t, op, "observed-context") {
		t.Fatal("read-only observation lost original worker qualification", value, err)
	}
	candidate, err := f.PrepareControl(app.ControlInput{Request: workflow.ControlAbort})
	if err != nil {
		t.Fatal(err)
	}
	candidate.Event.Request.Adoption = nil
	_, pending, err := f.SubmitConversationControl(host.Call{}, candidate)
	if err != nil || len(pending.PendingAsks) != 1 {
		t.Fatal("original native question was not retained", pending.PendingAsks, err)
	}
	projection(workflow.ExecutionObservation{}, true, false)
	projection(running, true, false)
	shown, err := f.Show()
	if err != nil || !reflect.DeepEqual(pending.PendingAsks, shown.PendingAsks) {
		t.Fatal("qualification observation consumed an unrelated original question", shown.PendingAsks, err)
	}
	original := *streams.nativeCall
	foreign := original
	foreign.Session = "other-parent"
	streams.nativeCall = &foreign
	if _, err := observe(running); err == nil {
		t.Fatal("observation capability bypassed the original parent guard")
	}
	streams.nativeCall = &original
	nativeConsumerComplete(t, ref, "aborted")
	projection(nativeConsumerFact(t, op, ref, workflow.ExecutionEnded, workflow.ExecutionInterrupted), true, true)
	projection(running, true, true)
	if forms != 0 {
		t.Fatal("qualification observation opened an unrelated native form", forms)
	}
}

func TestClaudeStepObservationSharesOriginalConsumerWhileQuestionWaits(t *testing.T) {
	f, root, streams := claudeConsumer(t)
	ctx, cancel := context.WithCancel(context.Background())
	var consumers sync.WaitGroup
	defer func() { cancel(); consumers.Wait() }()
	streams.Context, streams.consumerContext = ctx, ctx
	streams.consumerWaits, streams.consumerRuns = &consumers, &sync.Map{}
	var forms atomic.Int32
	streams.nativeForm = func(any) error {
		forms.Add(1)
		<-ctx.Done()
		return ctx.Err()
	}
	initial, err := consumeWorkflow(streams, f, root, "native-consumer")
	if err != nil {
		t.Fatal(err)
	}
	op := nativeConsumerOperation(t, initial)
	key := f.Root() + "\x00" + op.Ref.RunID
	owner, active := streams.consumerRuns.Load(key)
	if !active {
		t.Fatal("original receiver lost its consumer")
	}
	candidate, err := f.PrepareControl(app.ControlInput{Request: workflow.ControlAbort})
	if err != nil {
		t.Fatal(err)
	}
	candidate.Event.Request.Adoption = nil
	_, pending, err := f.SubmitConversationControl(host.Call{}, candidate)
	if err != nil || len(pending.PendingAsks) != 1 {
		t.Fatal("original question was not retained", err)
	}
	before := nativeConsumerState(t, f)
	for _, running := range []bool{false, true} {
		fact := workflow.ExecutionObservation{}
		if running {
			ref := nativeConsumerSource(t, op, "observed-child", "observed-turn")
			fact = nativeConsumerFact(t, op, ref, workflow.ExecutionRunning, "")
		}
		observationContext, stop := context.WithTimeout(ctx, 3*time.Second)
		current := streams
		current.Context = observationContext
		value, err := callConfirmationTool("worker", mustJSON(t, map[string]any{"root": root, "runId": op.Ref.RunID,
			"execution": op.Ref, "operation": "observe", "observation": fact, "observeOnly": true}), current, nil, root, "")
		stop()
		if err != nil {
			t.Fatal("qualification observation waited for another caller's original question", err)
		}
		if operations := hostAnswer(t, value, nil).Operations; len(operations) != 0 {
			t.Fatal("observation received another caller's execution batch", len(operations), running)
		}
	}
	shown, err := f.Show()
	current := nativeConsumerState(t, f)
	retained := len(shown.PendingAsks) == 1 && shown.PendingAsks[0].RequestID == pending.PendingAsks[0].RequestID && shown.PendingAsks[0].Control == pending.PendingAsks[0].Control && reflect.DeepEqual(shown.PendingAsks[0].Options, pending.PendingAsks[0].Options)
	if err != nil || forms.Load() != 0 || !retained || len(current.Attempts) != len(before.Attempts) {
		t.Fatal("observation changed original question or execution responsibility", forms.Load(), err)
	}
	if execution := current.Attempts[op.Ref.AttemptID].Executions; len(execution) != 1 || execution[0].ID != op.Ref.ExecutionID {
		t.Fatal("observation duplicated or replaced the original native execution")
	}
	if held, active := streams.consumerRuns.Load(key); !active || held != owner {
		t.Fatal("observation replaced the original consumer")
	}
}

func TestClaudeStepObservationRetainsOriginalHeldNativeForm(t *testing.T) {
	var streams IO
	var op workflow.ExecutionOperation
	var reference host.Invocation
	root, f, _, verification := terminalReviewSource(t, false, false, func(t *testing.T, root string) *app.Application {
		current, _, original := claudeConsumerAt(t, root)
		streams = original
		view, err := consumeWorkflow(streams, current, root, "native-consumer")
		if err != nil {
			t.Fatal(err)
		}
		op = nativeConsumerOperation(t, view)
		reference = nativeConsumerSource(t, op, "review-child", "review-turn")
		nativeConsumerObserve(t, streams, root, op, nativeConsumerFact(t, op, reference, workflow.ExecutionRunning, ""))
		return current
	}, []review.Finding{
		{Title: "保留本人原说明", Severity: "P2", Message: "Preserve the original note.", ActualError: "原说明尚未处置。", DeferralImpact: "无法解释本人决定。", SuggestedChange: "将原回应交回原请求。"},
		{Title: "保留原组", Severity: "P3", Message: "Keep the original group pending.", ActualError: "原组尚未处置。", DeferralImpact: "无法继续本人决定。", SuggestedChange: "等待原回应。"},
	})
	_, original, err := f.SubmitControl(host.Call{}, verification, nil)
	if err != nil {
		t.Fatal(err)
	}
	nativeConsumerComplete(t, reference, "review conclusion")
	fact := nativeConsumerFact(t, op, reference, workflow.ExecutionEnded, workflow.ExecutionCompleted)
	streams.nativeForm = func(any) error { t.Error("feedback opened a native form"); return nil }
	feedback, err := consumeWorkflow(streams, f, root, original.RunID)
	if err != nil || feedback.Boundary != workflowHostFeedback {
		t.Fatal("original findings were not published before the form", feedback.Boundary, err)
	}
	original, err = f.Show()
	if err != nil {
		t.Fatal(err)
	}
	drive := recordHeldClaudeReviewDisplay(t, &streams, feedback)
	ctx, cancel := context.WithCancel(context.Background())
	var consumers sync.WaitGroup
	streams.Context, streams.consumerContext = ctx, ctx
	streams.consumerWaits, streams.consumerRuns = &consumers, &sync.Map{}
	input, feed := io.Pipe()
	output, sink := io.Pipe()
	serverDone := make(chan int, 1)
	go func() {
		defer sink.Close()
		serverDone <- harness.ServeToolsWithContext(ctx, input, sink, io.Discard, confirmationTools(), func(callCtx context.Context, name string, raw json.RawMessage, confirm func(any) error, _ json.RawMessage) (any, error) {
			return consumeHeldClaudeReview(callCtx, streams, f, name, raw, confirm)
		}, nil, nil)
	}()
	t.Cleanup(func() {
		cancel()
		feed.Close()
		output.Close()
		input.Close()
		if code := <-serverDone; code != 0 {
			t.Error("original MCP server failed", code)
		}
		consumers.Wait()
	})
	connection := &workerInputConnection{feed: feed, decoder: json.NewDecoder(output)}
	connection.send(t, map[string]any{"id": "initialize", "method": "initialize", "params": map[string]any{"protocolVersion": "2025-11-25", "capabilities": map[string]any{"elicitation": map[string]any{"form": map[string]any{}}}}})
	if frame := connection.next(t); frame["id"] != "initialize" || frame["result"] == nil {
		t.Fatal("original MCP initialization failed", frame)
	}
	connection.send(t, map[string]any{"id": "original-drive", "method": "tools/call", "params": map[string]any{"name": "drive", "arguments": drive}})
	form := connection.next(t)
	if form["method"] != "elicitation/create" || form["params"].(map[string]any)["mode"] != "form" {
		t.Fatal("original consumer did not hold its real native form", form)
	}
	key := f.Root() + "\x00" + original.RunID
	owner, active := streams.consumerRuns.Load(key)
	if !active {
		t.Fatal("native form has no original consumer")
	}
	for range 2 {
		observationContext, stop := context.WithTimeout(ctx, 3*time.Second)
		observer := streams
		observer.Context = observationContext
		value, err := callConfirmationTool("worker", mustJSON(t, map[string]any{"root": root, "runId": original.RunID, "execution": op.Ref, "operation": "observe", "observation": fact, "observeOnly": true}), observer, nil, root, "")
		stop()
		if answer := hostAnswer(t, value, err); answer.Acceptance == "" || len(answer.Operations) != 0 {
			t.Fatal("observer did not admit the original terminal fact while its native form waited", answer)
		}
		if current, active := streams.consumerRuns.Load(key); !active || current != owner {
			t.Fatal("observer replaced the original held consumer")
		}
	}
	connection.send(t, map[string]any{"id": "held-ping", "method": "ping"})
	if frame := connection.next(t); frame["id"] != "held-ping" || frame["error"] != nil {
		t.Fatal("observer reopened, cancelled or returned the original held form", frame)
	}
	const note = "  原表单原说明\n只交原请求  "
	connection.send(t, map[string]any{"id": form["id"], "result": map[string]any{"action": "accept", "content": map[string]string{"note": note}}})
	value := connection.result(t, "original-drive", false)
	var reply workflowUserReply
	if err := json.Unmarshal(mustJSON(t, value["userReply"]), &reply); err != nil || value["boundary"] == workflowUserReplyBoundary || reply.RunID != original.RunID || reply.Reason != note || !reply.Accepted || reply.Control == nil {
		t.Fatal("held native reply did not return its original group, note and request", reply.RequestID, reply.Reason, err)
	}
	belongs := false
	for _, ask := range original.PendingAsks {
		belongs = belongs || ask.RequestID == reply.RequestID
	}
	if !belongs {
		t.Fatal("held reply belongs to another original question", reply.RequestID)
	}
	for _, ask := range original.PendingAsks {
		decision, err := recordedUserDecision(f, ask.RequestID)
		if err != nil || decision == nil || decision.EventID != reply.EventID || decision.UserInput.Text != note {
			t.Fatal("held response did not settle its own original group", ask.RequestID, decision, err)
		}
	}
}

func TestClaudeModuleToolCallsUsePersistedQualificationDuringReload(t *testing.T) {
	node, err := exec.LookPath("node")
	if err != nil {
		t.Skip("node not installed")
	}
	f, root, streams := claudeConsumer(t)
	view, err := consumeWorkflow(streams, f, root, "native-consumer")
	if err != nil {
		t.Fatal(err)
	}
	op := nativeConsumerOperation(t, view)
	nativeHome := view.Run.Settings.Values.Native["claudeConfigRoot"]
	t.Setenv("CLAUDE_CONFIG_DIR", nativeHome)
	mustWriteCLI(t, filepath.Join(nativeHome, "projects", "workspace", op.Parent+".jsonl"), string(mustJSON(t, map[string]any{"type": "user", "uuid": "parent-input", "sessionId": op.Parent, "cwd": root, "message": map[string]any{"content": "original request"}})))
	ref := nativeConsumerSource(t, op, "registered-child", "original-turn")
	ref.AgentType = "formal-gates:" + op.Locator
	nativeConsumerObserve(t, streams, root, op, nativeConsumerFact(t, op, ref, workflow.ExecutionRunning, ""))
	op, err = f.ExecutionOperation(op.Ref)
	if err != nil {
		t.Fatal(err)
	}
	before := nativeConsumerState(t, f)
	conflicting := op.Ref
	conflicting.ExecutionID = "different-execution"
	type request struct {
		ID        string         `json:"id"`
		Agent     string         `json:"agent"`
		Arguments map[string]any `json:"arguments"`
		Error     bool           `json:"error"`
		Contains  string         `json:"contains,omitempty"`
	}
	contextRead := func(stated map[string]any) map[string]any {
		stated["operation"], stated["arguments"] = "workspace", map[string]string{"action": "context"}
		return stated
	}
	requests := []request{
		{ID: "original-context", Agent: ref.Session, Arguments: contextRead(map[string]any{})},
		{ID: "unregistered-context", Agent: "unregistered-child", Arguments: contextRead(map[string]any{}), Error: true},
		{ID: "conflicting-execution", Agent: ref.Session, Arguments: contextRead(map[string]any{"execution": conflicting})},
		{ID: "different-caller", Agent: "another-child", Arguments: contextRead(map[string]any{"execution": op.Ref}), Error: true},
		{ID: "changed-arguments", Agent: ref.Session, Arguments: contextRead(map[string]any{}), Error: true, Contains: "native tool arguments differ"},
		{ID: "missing-native-call", Agent: ref.Session, Arguments: contextRead(map[string]any{}), Error: true},
	}
	for _, check := range requests[:len(requests)-1] {
		original := check.Arguments
		if check.ID == "changed-arguments" {
			original = map[string]any{"operation": "workspace", "arguments": map[string]any{"action": "list"}}
		}
		workerBindingCall(t, streams, op, ref, check.ID, mustJSON(t, original))
	}
	completed := make(chan struct{}, len(requests))
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var input struct {
			Method string
			Params struct {
				Name      string
				Arguments json.RawMessage
				Metadata  json.RawMessage `json:"_meta"`
			}
		}
		respond := func(value any) { _ = json.NewEncoder(w).Encode(value) }
		if err := json.NewDecoder(r.Body).Decode(&input); err != nil {
			respond(map[string]any{"deny": err.Error()})
			return
		}
		if input.Method != "tools/call" || input.Params.Name != "worker" {
			respond(map[string]any{"deny": "original MCP method or tool name differs"})
			return
		}
		metadata := input.Params.Metadata
		raw, source, owner, err := workflowRequestSource(context.Background(), input.Params.Name, input.Params.Arguments, metadata)
		if err != nil {
			respond(map[string]any{"deny": err.Error()})
			return
		}
		caller, err := host.ReadCall(metadata, &host.CallSource{Session: source.Session, Agent: source.Agent})
		if err != nil {
			respond(map[string]any{"deny": err.Error()})
			return
		}
		// The call that Claude never records is refused once its caller gives up.
		callContext, stop := context.WithTimeout(r.Context(), 3*time.Second)
		defer stop()
		current := streams
		current.Context = callContext
		current.nativeCall, current.nativeSource, current.owner = &caller, source, owner
		current.nativeMetadata, current.nativeTool, current.nativeArguments = metadata, input.Params.Name, input.Params.Arguments
		value, err := callConfirmationTool("worker", raw, current, nil, root, "")
		completed <- struct{}{}
		if err != nil {
			respond(map[string]any{"deny": err.Error()})
			return
		}
		respond(map[string]any{"result": value})
	}))
	defer server.Close()
	input := filepath.Join(t.TempDir(), "original-calls.json")
	mustWriteCLI(t, input, string(mustJSON(t, map[string]any{"url": server.URL, "root": root, "operation": op, "events": string(readNativeConsumerFile(t, ref.UsageTranscript)), "requests": requests})))
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	command := exec.CommandContext(ctx, node, filepath.Join("..", "validate", "testdata", "claude_worker_binding.test.mjs"), input)
	if output, err := command.CombinedOutput(); err != nil {
		t.Fatalf("original worker admission through the reloaded module: %v\n%s", err, output)
	} else {
		t.Log(string(output))
	}
	if len(completed) != len(requests) || !reflect.DeepEqual(before.Attempts, nativeConsumerState(t, f).Attempts) {
		t.Fatal("reloaded tool calls changed the original execution or skipped common admission", len(completed))
	}
	for _, check := range requests {
		if workerCallReached(t, op, check.ID) == check.Error {
			t.Fatal("the execution did not carry out exactly the admitted calls", check.ID)
		}
	}
}

func TestNativeWorkerUsesRegisteredCallerWithoutCopiedBinding(t *testing.T) {
	_, root, streams, op, ref := workerInputFixture(t)
	for index, serviceRoot := range []string{root, filepath.Join(root, "child-workspace"), root, filepath.Join(root, "child-workspace")} {
		id := fmt.Sprint("context-", index)
		current := workerBindingCall(t, streams, op, ref, id, json.RawMessage(workerContextCall))
		if _, err := callConfirmationTool("worker", json.RawMessage(workerContextCall), current, nil, serviceRoot, ""); err != nil {
			t.Fatal("registered caller required copied binding", err)
		}
		if !workerCallReached(t, op, id) {
			t.Fatal("caller acquired a different issued duty", id)
		}
	}
}

func TestCallingWorkerIgnoresUnrelatedInstallationWhileVerifyingItsOwn(t *testing.T) {
	_, root, streams, op, ref := workerInputFixture(t)
	_, unrelatedRoot, _ := codexConsumer(t)
	dependencies := streams.Application
	resolve := dependencies.ResolveInstallation
	var opened []string
	dependencies.ResolveInstallation = func(original app.Admission) (app.Admission, vcs.RuntimeFiles, error) {
		opened = append(opened, original.Root)
		if vcs.SamePath(original.Root, unrelatedRoot) {
			return app.Admission{}, vcs.RuntimeFiles{}, errors.New("original unrelated installation requires upgrade")
		}
		return resolve(original)
	}
	caller := host.Call{Provider: ref.Provider, Session: ref.Session}
	home, err := os.UserHomeDir()
	if err != nil {
		t.Fatal(err)
	}
	gates, _ := settings.GateDirs(unrelatedRoot, home)
	if err := lifecycle.RegisterProjectLocation(lifecycle.ProjectLocations(gates), root); err != nil {
		t.Fatal(err)
	}
	owner, operation, err := dependencies.ResolveCallingWorker(t.Context(), unrelatedRoot, caller, true)
	if err != nil || !vcs.SamePath(owner.Root(), root) || operation.Ref != op.Ref || len(opened) != 1 || !vcs.SamePath(opened[0], root) {
		t.Fatal("unrelated old installation blocked the exact original caller", opened, root, operation.Ref, op.Ref, err)
	}
	dependencies.ResolveInstallation = func(original app.Admission) (app.Admission, vcs.RuntimeFiles, error) {
		return app.Admission{}, vcs.RuntimeFiles{}, errors.New("original caller installation requires upgrade")
	}
	if _, _, err := dependencies.ResolveCallingWorker(t.Context(), unrelatedRoot, caller, true); err == nil || !strings.Contains(err.Error(), "original caller installation requires upgrade") {
		t.Fatal("caller skipped its own installation qualification", err)
	}
}

func TestNativeWorkerAutomaticBindingRetainsExecutionAcrossReplacementAndRecovery(t *testing.T) {
	for _, provider := range []string{host.Codex, host.Claude, host.DeepSeek} {
		t.Run(provider, func(t *testing.T) {
			f, root, streams, op, ref := workerBindingFixture(t, provider)
			originalMaterial := readNativeConsumerFile(t, op.Material.Path)
			originalRequestPath := filepath.Join(op.Directory, "native-request.json")
			originalRequest := readNativeConsumerFile(t, originalRequestPath)
			switch provider {
			case host.Codex:
				nativeConsumerRecord(t, ref.Transcript, map[string]any{"type": "event_msg", "payload": map[string]any{"type": "turn_aborted", "turn_id": "input-turn", "reason": "interrupted"}})
			case host.Claude:
				nativeConsumerComplete(t, ref, "aborted")
			case host.DeepSeek:
				nativeConsumerRecord(t, ref.Transcript, map[string]any{"sessionId": ref.Session, "event": map[string]any{"seq": 5, "type": "turn/end", "data": map[string]any{"turn": 0, "reason": map[string]string{"kind": "aborted"}}}})
			}
			terminal := nativeConsumerFact(t, op, ref, workflow.ExecutionEnded, workflow.ExecutionInterrupted)
			if provider == host.DeepSeek {
				terminal.Source = filepath.Join(op.Directory, "native-observation-ended.json")
				mustWriteCLI(t, terminal.Source, string(mustJSON(t, struct {
					workflow.ExecutionObservation
					Native any `json:"native"`
				}{terminal, map[string]any{"id": ref.Session, "runId": ref.RunID, "stopReason": "aborted"}})))
			}
			view := nativeConsumerObserve(t, streams, root, op, terminal)
			var replacement workflow.ExecutionOperation
			if provider == host.DeepSeek {
				if len(view.Operations) != 0 || !strings.Contains(view.text, "original parent has no live tool authority for a new execution") {
					t.Fatal("original observation granted start authority to a replacement", view.Operations, view.text)
				}
				attempt, previous, err := nativeConsumerState(t, f).Execution(op.Ref)
				if err != nil || len(attempt.Executions) != 1 || previous.Termination() == nil || previous.Termination().Cause != workflow.ExecutionInterrupted {
					t.Fatal("the original interruption must be accepted without issuing replacement work", previous, err)
				}
				replacement = workflowExecutionFixture(t, f, op.Material.ActionID)
			} else {
				replacement = nativeConsumerOperation(t, view)
			}
			if replacement.Ref.AttemptID != op.Ref.AttemptID || replacement.Ref.ExecutionID == op.Ref.ExecutionID || replacement.Parent != op.Parent || replacement.Material != op.Material {
				t.Fatal("native interruption did not preserve the original duty", replacement)
			}
			next := workerBindingSource(t, root, streams, replacement, "44444444-4444-4444-8444-444444444444")
			for repeat := range 2 {
				var err error
				f, err = streams.Application.Open(root, op.Ref.RunID)
				if err != nil {
					t.Fatal(err)
				}
				nativeConsumerObserve(t, streams, root, op, terminal)
				raw, id := json.RawMessage(workerContextCall), fmt.Sprint("current-", repeat)
				current := workerBindingCall(t, streams, replacement, next, id, raw)
				if _, err := callConfirmationTool("worker", raw, current, nil, filepath.Join(root, "child-workspace"), ""); err != nil || !workerCallReached(t, replacement, id) {
					t.Fatal("reconnected caller lost its exact new execution", err)
				}
				old := workerBindingCall(t, streams, op, ref, fmt.Sprint("old-", repeat), raw)
				if _, err := callConfirmationTool("worker", raw, old, nil, root, ""); err == nil {
					t.Fatal("old native caller acquired a replacement execution")
				}
				stated, id := mustJSON(t, map[string]any{"operation": "workspace", "arguments": map[string]string{"action": "context"}, "execution": op.Ref}), fmt.Sprint("stated-", repeat)
				current = workerBindingCall(t, streams, replacement, next, id, stated)
				if _, err := callConfirmationTool("worker", stated, current, nil, root, ""); err != nil || !workerCallReached(t, replacement, id) {
					t.Fatal("the execution the child wrote down replaced its registered one", err)
				}
				state := nativeConsumerState(t, f)
				attempt, _, err := state.Execution(replacement.Ref)
				if err != nil || attempt.BusinessFailures != 0 || len(attempt.Executions) != 2 {
					t.Fatal("late original facts changed the duty or its retry budget", err)
				}
			}
			if !bytes.Equal(originalMaterial, readNativeConsumerFile(t, replacement.Material.Path)) ||
				!bytes.Equal(originalRequest, readNativeConsumerFile(t, originalRequestPath)) {
				t.Fatal("recovered material changed the original issued prompt or request")
			}
		})
	}
}
