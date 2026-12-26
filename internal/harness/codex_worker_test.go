package harness

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"formal-gates/internal/engine/definition"
	"formal-gates/internal/engine/worker"
	"formal-gates/internal/engine/workflow"
	"formal-gates/internal/host"
	"formal-gates/internal/jsondoc"
	"formal-gates/internal/mcp"
)

func TestCodexParentDeclaresTheWorkerInCanonicalToolFormat(t *testing.T) {
	parent, child := codexDispatchDeclaration(), codexWorkerDeclaration()
	if parent["type"] != "namespace" || child["type"] != "function" || child["name"] != "worker" {
		t.Fatal("the native parent requires consistent canonical tool declarations")
	}
	fields := jsondoc.Get(child["inputSchema"], "properties")
	if jsondoc.Get(jsondoc.Get(fields, "arguments"), "type") != "object" || !hostEvidenceEqual(jsondoc.Get(jsondoc.Get(fields, "operation"), "enum"), []string{"workspace", "submit", "input", "run_command"}) {
		t.Fatal("the registered worker declaration lost the original tool operations")
	}
}

func codexWorkerFixture(t *testing.T, handler string, grant *host.ExecutionGrant) (workflow.ExecutionOperation, host.Invocation, ExecutionServices) {
	t.Helper()
	input := semanticAdmissionInput(handler)
	if handler == definition.HandlerGate {
		input.Validation = &workflow.ValidationInput{Gate: &workflow.GateInput{Gate: "implementation-quality-gate"}}
	}
	directory := nativeSchemaToolFixture(t, filepath.Join(t.TempDir(), "native", "issued-action", "call"), host.Codex, input)
	operation := fixtureOperation(directory)
	operation.Provider, operation.Parent, operation.Locator = host.Codex, creationRoot, "worker"
	operation.Choice = workflow.ExecutionChoice{Provider: operation.Provider, Model: "child-model", ReasoningEffort: "low"}
	operation.Ref.AttemptID = input.Pending.AttemptID
	request, _, err := readNativeRequest(directory)
	if err != nil {
		t.Fatal(err)
	}
	operation.Workspace = jsondoc.Text(jsondoc.Get(request, "workspace"))
	operation.ReadOnly, err = worker.ReadOnly(input)
	if err != nil {
		t.Fatal(err)
	}
	engine := jsondoc.Object(jsondoc.Get(request, "engine"))
	if err := decodeValue(engine["workerMaterial"], &operation.Material); err != nil {
		t.Fatal(err)
	}
	material := mustJSON(t, worker.Material{Input: input, ReadOnly: operation.ReadOnly})
	if err := os.WriteFile(operation.Material.Path, material, 0600); err != nil {
		t.Fatal(err)
	}
	operation.Material.ReadOnly, operation.Material.Digest = operation.ReadOnly, definition.Digest(material)
	engine["execution"], engine["workerMaterial"] = operation.Ref, operation.Material
	signed := jsondoc.Object(request)
	signed["model"], signed["reasoning_effort"], signed["read_only"] = operation.Choice.Model, operation.Choice.ReasoningEffort, operation.ReadOnly
	signed["prompt"] = "Perform the issued duty."
	if grant != nil {
		signed["binding"] = map[string]any{host.ExecutionGrantField: grant}
	}
	operation.Request = mustJSON(t, signed)
	operation.RequestDigest = definition.Digest(operation.Request)
	if err := os.WriteFile(filepath.Join(directory, "native-request.json"), operation.Request, 0600); err != nil {
		t.Fatal(err)
	}
	ref := host.Invocation{Provider: host.Codex, Session: creationChild, Parent: operation.Parent, Turn: "child-turn", AgentPath: "/root/worker"}
	body := creationIdentity(ref.Session, ref.Parent, ref.AgentPath) + codexWorkerTurn(operation, ref.Turn)
	ref.Transcript = creationRollout(t, t.TempDir(), ref.Session, body)
	thread, err := host.ReadCodexThread(ref.Transcript)
	if err != nil {
		t.Fatal(err)
	}
	registration, err := thread.Registration(operation.Parent, operation.Locator)
	if err != nil {
		t.Fatal(err)
	}
	services := referenceServices(registration)
	services.AdmitWorkspace = nativeToolAdmission
	services.Messages = func(job, session string, entry int) ([]workflow.TaskMessage, error) {
		if job != directory || session != ref.Session || entry != 0 {
			return nil, fmt.Errorf("messages requested for a different worker")
		}
		return nil, nil
	}
	return operation, ref, services
}

func codexWorkerTurn(operation workflow.ExecutionOperation, turn string) string {
	return creationRecord("event_msg", map[string]string{"type": "task_started", "turn_id": turn}) +
		creationRecord("turn_context", map[string]string{"turn_id": turn, "model": operation.Choice.Model, "effort": operation.Choice.ReasoningEffort, "cwd": operation.Workspace})
}

func codexWorkerParams(ref host.Invocation, operation, call string, arguments map[string]any) map[string]any {
	return map[string]any{"threadId": ref.Session, "turnId": ref.Turn, "callId": call, "namespace": nil, "tool": "worker",
		"arguments": map[string]any{"operation": operation, "arguments": arguments}}
}

func workerReplyContent(t *testing.T, reply *nativeReply, err error, success bool) string {
	t.Helper()
	if err != nil || reply == nil {
		t.Fatal("worker lost its native reply", err)
	}
	result := reply.payload["result"]
	items := jsondoc.List(jsondoc.Get(result, "contentItems"))
	if jsondoc.Get(result, "success") != success || len(items) != 1 || jsondoc.Get(items[0], "type") != "inputText" {
		t.Fatal("unexpected original dynamic tool response", result)
	}
	return jsondoc.Text(jsondoc.Get(items[0], "text"))
}

func registeredWorkerParent(ctx context.Context, op workflow.ExecutionOperation, child host.Invocation, services ExecutionServices) *codexParent {
	services.ResolveWorker = func(_ context.Context, root, runID string, caller host.Call) (workflow.ExecutionOperation, error) {
		if root != op.Workspace || runID != op.Ref.RunID || caller.Provider != op.Provider || caller.Session != child.Session || caller.Parent != op.Parent || !caller.ManagedChild || caller.Turn == "" || caller.CallID == "" {
			return workflow.ExecutionOperation{}, fmt.Errorf("Codex worker has no issued operation")
		}
		current := op
		var err error
		current.Reference, err = services.Reference(op.Directory)
		return current, err
	}
	return &codexParent{id: op.Parent, root: op.Workspace, runID: op.Ref.RunID, ctx: ctx, services: services}
}

func TestCodexWorkerRejectsMissingToolIdentityAtTheProtocol(t *testing.T) {
	op, child, services := codexWorkerFixture(t, definition.HandlerGate, nil)
	reads := countWorkerReferences(&services, op.Directory)
	parent := registeredWorkerParent(t.Context(), op, child, services)
	client := newNativeInteractionClient(op.Directory)
	client.hooks.respond = parent.respond
	for _, field := range []string{"threadId", "turnId", "callId"} {
		params := codexWorkerParams(child, "workspace", "read", map[string]any{"action": "context"})
		params[field] = ""
		var wire bytes.Buffer
		client.stdin = immediateReplyWriter{write: wire.Write}
		if err := client.answerReverse(map[string]any{"id": field, "method": "item/tool/call", "params": params}); err != nil {
			t.Fatal(err)
		}
		response := decodeTestJSON(t, wire.String())
		if jsondoc.Get(response, "id") != field || jsondoc.Get(response, "result") != nil ||
			intOf(jsondoc.Get(jsondoc.Get(response, "error"), "code")) != nativeUnsupportedMethod || reads.Load() != 0 {
			t.Fatal("incomplete identity reached a worker", field, wire.String(), reads.Load())
		}
	}
}

func TestCodexWorkerBindsTheRegisteredChildAndRecoversItsSubmission(t *testing.T) {
	operation, ref, services := codexWorkerFixture(t, definition.HandlerGate, nil)
	registrations := countWorkerReferences(&services, operation.Directory)
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	var source string
	services.Observed = func(_ context.Context, job string, paths ...string) error {
		if job != operation.Directory || len(paths) != 1 || source != "" && source != paths[0] {
			return fmt.Errorf("replayed submission replaced original evidence")
		}
		source = paths[0]
		return nil
	}
	parent := registeredWorkerParent(ctx, operation, ref, services)
	call := func(params map[string]any, success bool) string {
		t.Helper()
		reply, err := parent.respond("item/tool/call", params)
		return workerReplyContent(t, reply, err, success)
	}
	call(codexWorkerParams(ref, "workspace", "read", map[string]any{"action": "context"}), true)
	if registrations.Load() != 1 {
		t.Fatal("the first call did not register its child once", registrations.Load())
	}
	for _, tc := range []struct{ field, value, reason string }{
		{"threadId", creationParent, "no issued operation"},
		{"turnId", "another-turn", "original running native child"},
	} {
		params := codexWorkerParams(ref, "submit", "transfer", map[string]any{"findings": []any{}})
		params[tc.field] = tc.value
		if got := call(params, false); !strings.Contains(got, tc.reason) {
			t.Fatal("unexpected denial for unregistered child or turn", tc.field, got)
		}
	}
	missingID := codexWorkerParams(ref, "submit", "", map[string]any{"findings": []any{}})
	if reply, err := parent.respond("item/tool/call", missingID); reply != nil || err != nil {
		t.Fatal("a missing call ID reached a worker", reply, err)
	}
	call(codexWorkerParams(ref, "submit", "incomplete", map[string]any{}), false)
	if len(semanticAdmissionFacts(t, operation.Directory)) != 0 {
		t.Fatal("invalid child call published semantic evidence")
	}
	misplaced := codexWorkerParams(ref, "submit", "misplaced", map[string]any{"findings": []any{}})
	misplaced["arguments"].(map[string]any)["basis"] = []any{"content"}
	if got := call(misplaced, false); !strings.Contains(got, `"basis"; put it in arguments`) || len(semanticAdmissionFacts(t, operation.Directory)) != 0 {
		t.Fatal("content beside arguments was not sent into them", got)
	}
	for _, id := range []string{"submit", "replay"} {
		submission := codexWorkerParams(ref, "submit", id, map[string]any{"findings": []any{}})
		submission["arguments"].(map[string]any)["basis"] = []any{}
		call(submission, true)
	}
	captured, err := readJSONFile(source)
	if err != nil {
		t.Fatal(err)
	}
	evidence, err := NativeWorkerResultEvidence(host.Codex, operation.Directory, jsondoc.Object(captured), services)
	if err != nil || evidence.Identity != ref.Session || string(evidence.Answer) != `{"findings":[]}` || len(semanticAdmissionFacts(t, operation.Directory)) != 1 {
		t.Fatal("original child submission could not be recovered", err)
	}
}

func TestCodexWorkerResumesOnlyItsCurrentTurn(t *testing.T) {
	operation, ref, services := codexWorkerFixture(t, definition.HandlerGate, nil)
	previous := ref
	ref.Turn = "followup-turn"
	body := creationRecord("event_msg", map[string]string{"type": "task_complete", "turn_id": previous.Turn}) + codexWorkerTurn(operation, ref.Turn)
	rollout, err := os.OpenFile(ref.Transcript, os.O_WRONLY|os.O_APPEND, 0600)
	if err != nil {
		t.Fatal(err)
	}
	_, err = rollout.WriteString(body)
	if err = errors.Join(err, rollout.Close()); err != nil {
		t.Fatal(err)
	}
	call := func(op workflow.ExecutionOperation, child host.Invocation, success bool) string {
		t.Helper()
		parent := registeredWorkerParent(t.Context(), op, ref, services)
		reply, err := parent.respond("item/tool/call", codexWorkerParams(child, "workspace", "read", map[string]any{"action": "context"}))
		return workerReplyContent(t, reply, err, success)
	}
	if !strings.Contains(call(operation, previous, false), "original running native child") {
		t.Fatal("the previous native turn obtained follow-up materials")
	}
	other := operation
	other.Workspace = t.TempDir()
	if !strings.Contains(call(other, ref, false), "signed request or workspace") {
		t.Fatal("another workspace obtained the child materials")
	}
	call(operation, ref, true)
}

func TestCodexWorkerRunsOnlyItsSignedControllerCommand(t *testing.T) {
	grant := &host.ExecutionGrant{Method: host.GrantHandoff, Handoff: &host.CommandHandoff{Provider: host.DeepSeek, Parent: "controller"}}
	operation, ref, services := codexWorkerFixture(t, definition.HandlerDevelopmentBatch, grant)
	commands := 0
	services.AdmitWorkspace = func(job string, request map[string]any) (worker.WorkspaceAccess, error) {
		if handoff := signedGrant(request).Handoff; handoff == nil || *handoff != *grant.Handoff {
			return worker.WorkspaceAccess{}, fmt.Errorf("controller changed")
		}
		access, err := nativeToolAdmission(job, request)
		access.NativeCommand = func(id, command string) (func() (json.RawMessage, error), error) {
			commands++
			if id != "command" || command != "build" {
				return nil, fmt.Errorf("unexpected child command")
			}
			return func() (json.RawMessage, error) { return json.RawMessage(`{"stdout":"controller output"}`), nil }, nil
		}
		return access, err
	}
	params := codexWorkerParams(ref, "run_command", "command", map[string]any{"command": "build"})
	parent := registeredWorkerParent(t.Context(), operation, ref, services)
	reply, err := parent.respond("item/tool/call", params)
	if got := workerReplyContent(t, reply, err, true); got != `{"stdout":"controller output"}` {
		t.Fatal("controller output changed", got)
	}
	if err := os.WriteFile(filepath.Join(operation.Directory, "withdrawn"), nil, 0600); err != nil {
		t.Fatal(err)
	}
	reply, err = parent.respond("item/tool/call", params)
	if got := workerReplyContent(t, reply, err, false); !strings.Contains(got, "withdrawn") || commands != 1 {
		t.Fatal("withdrawn execution authorized another command", got)
	}
}

func TestCodexWorkerRejectsNonObjectFieldBeforeHoldingInput(t *testing.T) {
	op, child, services := codexWorkerFixture(t, definition.HandlerGate, nil)
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	var wire bytes.Buffer
	client := &nativeClient{stdin: immediateReplyWriter{write: wire.Write}}
	client.hooks.respond = registeredWorkerParent(ctx, op, child, services).respond
	params := codexWorkerParams(child, "input", "child-question", map[string]any{
		"message": "Select a path", "requestedSchema": map[string]any{
			"type": "object", "properties": map[string]any{"path": "string"}, "required": []string{"path"},
		},
	})
	if err := client.answerReverse(map[string]any{"id": "question-frame", "method": "item/tool/call", "params": params}); err != nil {
		t.Fatal(err)
	}
	if pending, err := readNativePendings(op.Directory); err != nil || len(pending) != 0 {
		t.Error("invalid input reached the controller", pending, err)
	}
	if _, err := os.Stat(nativeAnswerPath(op.Directory)); !os.IsNotExist(err) {
		t.Fatal("invalid input produced an answer", err)
	}
	response := decodeTestJSON(t, wire.String())
	result := jsondoc.Get(response, "result")
	items := jsondoc.List(jsondoc.Get(result, "contentItems"))
	if jsondoc.Get(response, "id") != "question-frame" || jsondoc.Get(result, "success") != false || len(items) != 1 || jsondoc.Get(items[0], "type") != "inputText" {
		t.Fatal("missing error on the original child call", response)
	}
	if message := jsondoc.Text(jsondoc.Get(items[0], "text")); !strings.Contains(message, "path") || !strings.Contains(message, "object") {
		t.Fatal("missing field and expected format", message)
	}
}

func TestCodexWorkerInputIsAnsweredByTheAdvancingMainConversation(t *testing.T) {
	advancing := host.Call{Provider: host.DeepSeek, Session: "advancing-session"}
	t.Run("delivered", func(t *testing.T) { testCodexWorkerInput(t, advancing, nil) })
	t.Run("disconnected", func(t *testing.T) { testCodexWorkerInput(t, advancing, io.ErrClosedPipe) })
	t.Run("codex main conversation", func(t *testing.T) {
		metadata := json.RawMessage(`{"callId":"main-call","x-codex-turn-metadata":{"thread_id":"main-thread","turn_id":"main-turn"}}`)
		main, err := host.ReadCall(metadata, &host.CallSource{Transport: host.CodexCodeModeTransport})
		if err != nil || main.Session != "main-thread" || main.Parent != "" || !main.ManagedChild {
			t.Fatal("the metadata is not a Codex main conversation's tool call", main, err)
		}
		testCodexWorkerInput(t, main, nil)
	})
}

func countWorkerReferences(services *ExecutionServices, directory string) *atomic.Int32 {
	var reads atomic.Int32
	reference := services.Reference
	services.Reference = func(job string) (workflow.NativeHandle, error) {
		if job != directory {
			return workflow.NativeHandle{}, fmt.Errorf("unknown worker")
		}
		reads.Add(1)
		return reference(job)
	}
	return &reads
}

func TestHostWorkerReadsIdentityOncePerCall(t *testing.T) {
	operation, ref, services := codexWorkerFixture(t, definition.HandlerGate, nil)
	reads := countWorkerReferences(&services, operation.Directory)
	check := func(action string, err error) {
		t.Helper()
		if n := reads.Swap(0); err != nil || n != 1 {
			t.Errorf("%s got %d identity reads, want one, error %v", action, n, err)
		}
	}
	_, err := InvokeHostWorkerTool(operation.Directory, "workspace", ref.Session, json.RawMessage(`{"action":"context"}`), services)
	check("context", err)
	_, err = InvokeHostWorkerTool(operation.Directory, "workspace", ref.Session, json.RawMessage(`{"action":"list"}`), services)
	check("workspace", err)
	_, err = InvokeHostWorkerTool(operation.Directory, "submit", ref.Session, json.RawMessage(`{"findings":[]}`), services)
	check("submit", err)
	if _, err := InvokeHostWorkerTool(operation.Directory, "workspace", ref.Parent, json.RawMessage(`{"action":"context"}`), services); err == nil {
		t.Fatal("parent received the child's material")
	}
}

func testCodexWorkerInput(t *testing.T, advancing host.Call, writeErr error) {
	t.Helper()
	operation, ref, services := codexWorkerFixture(t, definition.HandlerGate, nil)
	reads := countWorkerReferences(&services, operation.Directory)
	ctx, cancel := context.WithTimeout(t.Context(), 8*time.Second)
	defer cancel()
	var wire bytes.Buffer
	client := &nativeClient{stdin: immediateReplyWriter{write: func(data []byte) (int, error) {
		if writeErr != nil {
			return 0, writeErr
		}
		return wire.Write(data)
	}}}
	client.hooks.respond = registeredWorkerParent(ctx, operation, ref, services).respond
	params := codexWorkerParams(ref, "input", "child-question", map[string]any{
		"message": "Select the original input", "requestedSchema": map[string]any{
			"type": "object", "properties": map[string]any{"answer": map[string]any{"type": "string", "title": "Original input", "enum": []string{"one", "two"}}},
			"required": []string{"answer"},
		},
	})
	done := make(chan error, 1)
	go func() {
		done <- client.answerReverse(map[string]any{"id": "question-frame", "method": "item/tool/call", "params": params})
	}()
	run := filepath.Dir(filepath.Dir(filepath.Dir(operation.Directory)))
	for {
		if questions, err := nativeRunQuestions(run); err != nil {
			t.Fatal(err)
		} else if len(questions) == 1 {
			owner, err := readHostWorkerFormOwner(questions[0].Record)
			if err != nil || owner.Caller.Session != ref.Session || owner.Caller.Parent != ref.Parent ||
				owner.Caller.Turn != ref.Turn || owner.Caller.CallID != "child-question" {
				t.Fatal("the held form lost its original child request", err)
			}
			break
		}
		select {
		case err := <-done:
			t.Fatal("input returned without an answer", err, wire.String())
		case <-ctx.Done():
			t.Fatal(context.Cause(ctx))
		case <-time.After(10 * time.Millisecond):
		}
	}
	for _, other := range []host.Call{
		{Provider: advancing.Provider},
		{Provider: advancing.Provider, Session: advancing.Session, Agent: "other-child"},
		{Provider: ref.Provider, Session: ref.Session, Parent: ref.Parent, ManagedChild: true},
	} {
		changed, err := RelayNativeInteractions(run, "controller", nil, func(any) error {
			t.Fatal("a caller other than a main conversation received the form", other)
			return nil
		}, nil, other)
		if err != nil || changed {
			t.Fatal("a caller other than a main conversation changed the held request", err)
		}
	}
	changed, err := RelayNativeInteractions(run, "controller", nil, func(value any) error {
		if n := reads.Load(); n != 1 {
			t.Errorf("before the main conversation answered, got %d worker reads, want one", n)
		}
		form := value.(*mcp.Form)
		if form.Message != "Select the original input" {
			return fmt.Errorf("worker form changed")
		}
		form.Action, form.Content = "accept", json.RawMessage(`{"answer":"two"}`)
		return nil
	}, nil, advancing)
	if err != nil || !changed {
		t.Fatal("the advancing main conversation could not answer the form", err)
	}
	wantStatus := "delivered"
	select {
	case err := <-done:
		if n := reads.Load(); n != 2 {
			t.Errorf("after the main conversation answered, got %d worker reads, want two", n)
		}
		if writeErr != nil {
			if !errors.Is(err, writeErr) || wire.Len() != 0 {
				t.Fatal("disconnected worker lost its delivery failure", err)
			}
			wantStatus = "invalidated"
			break
		}
		response, decodeErr := jsondoc.Decode(wire.Bytes())
		if err != nil || decodeErr != nil || jsondoc.Get(response, "id") != "question-frame" ||
			jsondoc.Get(jsondoc.Get(response, "result"), "success") != true || !strings.Contains(wire.String(), "two") {
			t.Fatal("missing original child answer", wire.String(), err, decodeErr)
		}
	case <-ctx.Done():
		t.Fatal(context.Cause(ctx))
	}
	for {
		pending, err := readNativePendings(operation.Directory)
		if err != nil {
			t.Fatal(err)
		}
		if len(pending) == 1 && jsondoc.Get(pending[0], "status") == wantStatus {
			break
		}
		if ctx.Err() != nil {
			t.Fatal("original form delivery status was not recorded", wantStatus, ctx.Err())
		}
		time.Sleep(10 * time.Millisecond)
	}
}

func TestHostWorkerInputRejectsTurnCompletedWhileWaiting(t *testing.T) {
	operation, ref, services := codexWorkerFixture(t, definition.HandlerGate, nil)
	reads := countWorkerReferences(&services, operation.Directory)
	question := json.RawMessage(`{"message":"Choose","requestedSchema":{"type":"object","properties":{"choice":{"type":"string","title":"Choice"}},"required":["choice"]}}`)
	confirm := func(value any) error {
		if n := reads.Load(); n != 1 {
			t.Errorf("before presentation got %d worker reads, want one", n)
		}
		file, err := os.OpenFile(ref.Transcript, os.O_APPEND|os.O_WRONLY, 0600)
		if err != nil {
			return err
		}
		_, err = file.WriteString(creationRecord("event_msg", map[string]string{"type": "task_complete", "turn_id": ref.Turn}))
		form := value.(*mcp.Form)
		form.Action, form.Content = "accept", json.RawMessage(`{"choice":"one"}`)
		return errors.Join(err, file.Close())
	}
	verified := false
	answer, err := InvokeHostWorkerInput(t.Context(), operation.Directory, host.Call{Session: ref.Session, CallID: "question"}, question, confirm, func() error {
		verified = true
		return nil
	}, services)
	if !verified || reads.Load() != 2 || answer != nil || err == nil || !strings.Contains(err.Error(), "original running native child") {
		t.Fatal("completed turn did not reject the answer", verified, reads.Load(), answer, err)
	}
}
