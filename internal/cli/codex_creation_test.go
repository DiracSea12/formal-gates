package cli

import (
	"bytes"
	"cmp"
	"encoding/json"
	"os"
	"path/filepath"
	"testing"

	"formal-gates/internal/app"
	"formal-gates/internal/engine/definition"
	"formal-gates/internal/engine/vcs"
	"formal-gates/internal/engine/workflow"
	"formal-gates/internal/harness"
	"formal-gates/internal/host"
	"formal-gates/internal/lifecycle"
	"formal-gates/internal/panel"
	"formal-gates/internal/settings"
)

func codexCreationDirectory(t *testing.T, operation workflow.ExecutionOperation) string {
	t.Helper()
	home, err := host.CodexCreationHome(operation.Request)
	if err != nil {
		t.Fatal(err)
	}
	dir := filepath.Join(home, "sessions", "2026", "11", "15")
	if err := os.MkdirAll(dir, 0700); err != nil {
		t.Fatal(err)
	}
	return dir
}

func codexCreationFiles(t *testing.T, operation workflow.ExecutionOperation) (string, string) {
	t.Helper()
	dir := codexCreationDirectory(t, operation)
	parent := filepath.Join(dir, "rollout-original-"+operation.Parent+".jsonl")
	nativeConsumerRecord(t, parent, map[string]any{"type": "session_meta", "payload": map[string]any{"id": operation.Parent, "session_id": operation.Parent, "source": "cli"}})
	nativeConsumerRecord(t, parent, map[string]any{"type": "event_msg", "payload": map[string]string{"type": "task_started", "turn_id": "parent-turn"}})
	return parent, dir
}

func codexCreationChild(t *testing.T, op workflow.ExecutionOperation, dir, parent, child string) string {
	t.Helper()
	transcript := filepath.Join(dir, "rollout-original-"+child+".jsonl")
	nativeConsumerRecord(t, transcript, map[string]any{"type": "session_meta", "payload": map[string]any{"id": child, "session_id": op.Parent, "source": map[string]any{"subagent": map[string]any{"thread_spawn": map[string]string{"parent_thread_id": op.Parent, "agent_path": "/root/" + op.Locator}}}}})
	nativeConsumerRecord(t, parent, map[string]any{"type": "event_msg", "payload": map[string]any{"type": "item_completed", "thread_id": op.Parent, "turn_id": "parent-turn", "item": map[string]string{"type": "SubAgentActivity", "agent_thread_id": child, "agent_path": "/root/" + op.Locator}}})
	return transcript
}

func codexCreationRunningChild(t *testing.T, op workflow.ExecutionOperation, dir, child, parent, agentPath string) host.Invocation {
	t.Helper()
	const turn = "input-turn"
	transcript := filepath.Join(dir, "rollout-original-"+child+".jsonl")
	nativeConsumerRecord(t, transcript, map[string]any{"type": "session_meta", "payload": map[string]any{"id": child, "session_id": op.Parent, "source": map[string]any{"subagent": map[string]any{"thread_spawn": map[string]string{"parent_thread_id": parent, "agent_path": agentPath}}}}})
	nativeConsumerRecord(t, transcript, map[string]any{"type": "event_msg", "payload": map[string]string{"type": "task_started", "turn_id": turn}})
	nativeConsumerRecord(t, transcript, map[string]any{"type": "turn_context", "payload": map[string]string{"turn_id": turn, "model": cmp.Or(op.Choice.Model, "native-default-model"), "effort": cmp.Or(op.Choice.ReasoningEffort, "medium")}})
	return host.Invocation{Provider: host.Codex, Session: child, Parent: parent, Transcript: transcript, AgentPath: agentPath}
}

func TestCodexFirstWorkerCallRegistersOriginalChild(t *testing.T) {
	for _, operation := range []string{"workspace", "input", "submit"} {
		t.Run(operation, func(t *testing.T) {
			model, effort := "worker-model", "high"
			if operation == "workspace" {
				model, effort = "", ""
			}
			f, root, streams := nativeConsumer(t, host.Codex, model, effort)
			first, err := consumeWorkflow(streams, f, root, "native-consumer")
			if err != nil {
				t.Fatal(err)
			}
			op := nativeConsumerOperation(t, first)
			if op.Choice.Model != model || op.Choice.ReasoningEffort != effort {
				t.Fatal("issuance changed the configured model or effort", op.Choice)
			}
			dir := codexCreationDirectory(t, op)
			t.Setenv("CODEX_HOME", first.Run.Settings.Values.Native["codexConfigRoot"])
			ref := codexCreationRunningChild(t, op, dir, "55555555-5555-4555-8555-555555555555", op.Parent, "/root/"+op.Locator)
			arguments := map[string]any{"operation": operation}
			switch operation {
			case "workspace":
				arguments["root"], arguments["runId"], arguments["execution"] = root, op.Ref.RunID, op.Ref
				arguments["arguments"] = map[string]string{"action": "list"}
			case "input":
				arguments["arguments"] = originalWorkerInput("original")
			case "submit":
				arguments["arguments"] = map[string]any{"findings": []any{}}
			}
			raw := mustJSON(t, arguments)
			current := workerBindingCall(t, streams, op, ref, "first-"+operation, raw)
			statePath := filepath.Join(root, app.EngineNamespace, op.Ref.RunID, "state.json")
			before := readNativeConsumerFile(t, statePath)
			canonical, err := panel.CanonicalRoot(root)
			if err != nil {
				t.Fatal(err)
			}
			lookup := &toolCall{serveRoot: root, IO: current}
			if got := lookup.scope("worker", raw, *current.nativeCall); got != canonical+"\x00"+op.Ref.RunID {
				t.Fatal("first tool resolved to the wrong scheduling scope", got)
			}
			if !bytes.Equal(before, readNativeConsumerFile(t, statePath)) {
				t.Fatal("read-only scope registered the new child")
			}
			if operation == "input" {
				connection := connectWorkerInput(t, root, streams, nil)
				connection.send(t, map[string]any{"id": "first-call", "method": "tools/call", "params": map[string]any{
					"name": "worker", "arguments": json.RawMessage(raw), "_meta": map[string]any{
						"itemId": "original-item", "callId": "first-call",
						"x-codex-turn-metadata": map[string]string{"thread_id": ref.Session, "turn_id": "input-turn"},
					},
				}})
				presentWorkerInput(t, f, root, streams, []string{"原问题 original"}, originalWorkerReply("original", "native answer", 1))
				answer := connection.result(t, "first-call", false)
				if content, _ := answer["content"].(map[string]any); content["original"] != "Blue box original" || content["note"] != "native answer" {
					t.Fatal("first worker input lost its original answer", answer)
				}
			} else {
				value, err := callConfirmationTool("worker", raw, current, nil, root, "")
				if err != nil {
					t.Fatal("issued worker tool failed before parent observation", err)
				}
				reply := value.(map[string]any)
				if operation == "workspace" && reply["entries"] == nil ||
					operation == "submit" && reply["submitted"] != true {
					t.Fatal("first worker tool lost its original input or result", reply)
				}
			}
			f, err = streams.Application.Open(root, op.Ref.RunID)
			if err != nil {
				t.Fatal(err)
			}
			attempt, execution, err := nativeConsumerState(t, f).Execution(op.Ref)
			var registered host.Invocation
			if err != nil || json.Unmarshal(execution.Reference.Payload, &registered) != nil || registered != ref ||
				execution.Observed.Kind != workflow.ExecutionRunning || len(attempt.Executions) != 1 || attempt.BusinessFailures != 0 {
				t.Fatal("first worker call changed the original child, execution or business budget", registered, err)
			}
			reopened := json.RawMessage(workerContextCall)
			current = workerBindingCall(t, streams, op, ref, "reopened-context", reopened)
			if _, err := callConfirmationTool("worker", reopened, current, nil, root, ""); err != nil || !workerCallReached(t, op, "reopened-context") {
				t.Fatal("reopened worker lost the original registration", err)
			}
		})
	}
}

func TestManagedWorkerResolvesTheIssuedChildBeforeParentActivity(t *testing.T) {
	f, root, streams := codexConsumer(t)
	first, err := consumeWorkflow(streams, f, root, "native-consumer")
	if err != nil {
		t.Fatal(err)
	}
	op := nativeConsumerOperation(t, first)
	child := codexCreationRunningChild(t, op, codexCreationDirectory(t, op), "55555555-5555-4555-8555-555555555555", op.Parent, "/root/"+op.Locator)
	caller := host.Call{Provider: host.Codex, Parent: op.Parent, Session: child.Session, Turn: "input-turn", CallID: "first-call", ManagedChild: true}
	path := filepath.Join(root, app.EngineNamespace, op.Ref.RunID, "state.json")
	before := readNativeConsumerFile(t, path)
	opens := 0
	install := streams.Application.ResolveInstallation
	streams.Application.ResolveInstallation = func(a app.Admission) (app.Admission, vcs.RuntimeFiles, error) {
		opens++
		return install(a)
	}
	resolve := streams.Application.ResolveWorker
	wrong := caller
	wrong.Turn = "another-turn"
	if _, err := resolve(t.Context(), root, op.Ref.RunID, wrong); err == nil || !bytes.Equal(before, readNativeConsumerFile(t, path)) {
		t.Fatal("a different turn registered this child")
	}
	for call := range 2 {
		opens = 0
		current, err := resolve(t.Context(), root, op.Ref.RunID, caller)
		if err != nil || current.Ref != op.Ref || current.Material != op.Material || current.RequestDigest != op.RequestDigest || !bytes.Equal(current.Request, op.Request) {
			t.Fatal("managed caller lost its issued execution", err)
		}
		if opens != 1 {
			t.Fatalf("managed call %d opened the installation %d times, want one", call, opens)
		}
		registered, err := host.ReadChildInvocation(current.Reference.Provider, current.Reference.Payload)
		if err != nil || registered != child {
			t.Fatal("worker did not register its original creation", registered, err)
		}
		if _, err := harness.OpenHostWorker(current, caller); err != nil {
			t.Fatal("the resolved execution did not open for its caller", err)
		}
	}
	_, current, err := streams.Application.ResolveCallingWorker(t.Context(), root, caller, true)
	if err != nil || current.Ref != op.Ref || current.Material != op.Material {
		t.Fatal("registered caller lost its issued execution", err)
	}
	wrong = caller
	wrong.Session = "66666666-6666-4666-8666-666666666666"
	if _, _, err := streams.Application.ResolveCallingWorker(t.Context(), root, wrong, true); err == nil {
		t.Fatal("a different child acquired the registered execution")
	}
	wrong = caller
	wrong.Parent = "99999999-9999-4999-8999-999999999999"
	if _, err := resolve(t.Context(), root, op.Ref.RunID, wrong); err == nil {
		t.Fatal("a different parent acquired the registered child")
	}
}

func TestCodexFirstWorkerCallFollowsItsCreation(t *testing.T) {
	f, root, streams := codexConsumer(t)
	first, err := consumeWorkflow(streams, f, root, "native-consumer")
	if err != nil {
		t.Fatal(err)
	}
	op := nativeConsumerOperation(t, first)
	dir := codexCreationDirectory(t, op)
	other, otherRoot, otherStreams := codexConsumer(t)
	otherView, err := consumeWorkflow(otherStreams, other, otherRoot, "native-consumer")
	if err != nil {
		t.Fatal(err)
	}
	otherOp := nativeConsumerOperation(t, otherView)
	home, _ := os.UserHomeDir()
	userGates, _ := settings.GateDirs(otherRoot, home)
	if err := lifecycle.RegisterProjectLocation(lifecycle.ProjectLocations(userGates), root); err != nil {
		t.Fatal(err)
	}
	t.Setenv("CODEX_HOME", first.Run.Settings.Values.Native["codexConfigRoot"])
	valid := codexCreationRunningChild(t, op, dir, "22222222-2222-4222-8222-222222222222", op.Parent, "/root/"+op.Locator)
	wrongParent := codexCreationRunningChild(t, op, dir, "33333333-3333-4333-8333-333333333333", "99999999-9999-4999-8999-999999999999", valid.AgentPath)
	wrongLocator := codexCreationRunningChild(t, op, dir, "44444444-4444-4444-8444-444444444444", op.Parent, "/root/another-worker")
	expired := codexCreationRunningChild(t, op, dir, "55555555-5555-4555-8555-555555555555", op.Parent, valid.AgentPath)
	nativeConsumerRecord(t, expired.Transcript, map[string]any{"type": "event_msg", "payload": map[string]string{"type": "task_complete", "turn_id": "input-turn"}})
	nativeConsumerRecord(t, expired.Transcript, map[string]any{"type": "event_msg", "payload": map[string]string{"type": "task_started", "turn_id": "next-turn"}})
	nativeConsumerRecord(t, expired.Transcript, map[string]any{"type": "turn_context", "payload": map[string]string{"turn_id": "next-turn", "model": op.Choice.Model, "effort": op.Choice.ReasoningEffort}})
	original := json.RawMessage(workerContextCall)
	conflicting := op.Ref
	conflicting.ExecutionID = "another-execution"
	path := filepath.Join(root, app.EngineNamespace, op.Ref.RunID, "state.json")
	originalState := readNativeConsumerFile(t, path)
	otherPath := filepath.Join(otherRoot, app.EngineNamespace, otherOp.Ref.RunID, "state.json")
	otherState := readNativeConsumerFile(t, otherPath)
	for _, spec := range []struct {
		name string
		ref  host.Invocation
		raw  json.RawMessage
	}{
		{"parent", wrongParent, original},
		{"locator", wrongLocator, original},
		{"expired turn", expired, original},
	} {
		t.Run(spec.name, func(t *testing.T) {
			current := workerBindingCall(t, streams, op, spec.ref, spec.name, spec.raw)
			if value, err := callConfirmationTool("worker", spec.raw, current, nil, otherRoot, ""); err == nil {
				t.Fatal("different original scope received the child's work", value)
			}
			if !bytes.Equal(originalState, readNativeConsumerFile(t, path)) || !bytes.Equal(otherState, readNativeConsumerFile(t, otherPath)) {
				t.Fatal("different original scope registered a new child")
			}
		})
	}
	// The root, run and execution the child writes down play no part.
	stated := mustJSON(t, map[string]any{"operation": "workspace", "arguments": map[string]string{"action": "context"}, "root": otherRoot, "runId": "another-run", "execution": conflicting})
	current := workerBindingCall(t, streams, op, valid, "original", stated)
	if _, err := callConfirmationTool("worker", stated, current, nil, otherRoot, ""); err != nil || !workerCallReached(t, op, "original") || !bytes.Equal(otherState, readNativeConsumerFile(t, otherPath)) {
		t.Fatal("first worker did not register only its original project", err)
	}
}

func TestCodexFirstWorkerCallUsesFrozenCreationHome(t *testing.T) {
	f, root, streams := codexConsumer(t)
	first, err := consumeWorkflow(streams, f, root, "native-consumer")
	if err != nil {
		t.Fatal(err)
	}
	op := nativeConsumerOperation(t, first)
	directory := codexCreationDirectory(t, op)
	t.Setenv("CODEX_HOME", "")
	ambient, err := harness.NativeConfigRoot(host.Codex, settings.Values{})
	if err != nil {
		t.Fatal(err)
	}
	ambientDirectory := filepath.Join(ambient, "sessions", "2026", "11", "15")
	if ambientDirectory == directory {
		t.Fatal("fixture must isolate the MCP user profile from the signed Codex home")
	}
	if err := os.MkdirAll(ambientDirectory, 0700); err != nil {
		t.Fatal(err)
	}
	const wrongParent = "99999999-9999-4999-8999-999999999999"
	agentPath := "/root/" + op.Locator
	valid := codexCreationRunningChild(t, op, directory, "22222222-2222-4222-8222-222222222222", op.Parent, agentPath)
	otherParent := codexCreationRunningChild(t, op, directory, "33333333-3333-4333-8333-333333333333", wrongParent, agentPath)
	otherLocator := codexCreationRunningChild(t, op, directory, "44444444-4444-4444-8444-444444444444", op.Parent, "/root/another-worker")
	otherHome := codexCreationRunningChild(t, op, ambientDirectory, "55555555-5555-4555-8555-555555555555", op.Parent, agentPath)
	statePath := filepath.Join(root, app.EngineNamespace, op.Ref.RunID, "state.json")
	before := readNativeConsumerFile(t, statePath)
	connection := connectWorkerInput(t, root, streams, nil)
	readContext := func(id string, child host.Invocation, parent, turn string, failed bool) map[string]any {
		t.Helper()
		connection.send(t, map[string]any{"id": id, "method": "tools/call", "params": map[string]any{
			"name": "worker", "arguments": json.RawMessage(workerContextCall),
			"_meta": map[string]any{
				"itemId": "item-" + id, "callId": "call-" + id,
				"x-codex-turn-metadata": map[string]string{"thread_id": child.Session, "parent_thread_id": parent, "turn_id": turn},
			},
		}})
		return connection.result(t, id, failed)
	}
	readContext("unrelated-parent", valid, wrongParent, "input-turn", true)
	readContext("wrong-creation-parent", otherParent, op.Parent, "input-turn", true)
	readContext("wrong-locator", otherLocator, op.Parent, "input-turn", true)
	readContext("wrong-turn", valid, op.Parent, "another-turn", true)
	readContext("wrong-home", otherHome, op.Parent, "input-turn", true)
	if !bytes.Equal(before, readNativeConsumerFile(t, statePath)) {
		t.Fatal("unrelated native call registered or changed the original execution")
	}
	readContext("original", valid, op.Parent, "input-turn", false)
	if !workerCallReached(t, op, "call-original") {
		t.Fatal("first call did not reach the original issued duty")
	}
	_, execution, err := nativeConsumerState(t, f).Execution(op.Ref)
	var registered host.Invocation
	if err != nil || json.Unmarshal(execution.Reference.Payload, &registered) != nil || registered != valid {
		t.Fatal("first call did not register the exact original native child", registered, err)
	}
}

func TestCodexCreationAdmissionRetainsPendingOriginalDuty(t *testing.T) {
	f, root, streams := codexConsumer(t)
	first, err := consumeWorkflow(streams, f, root, "native-consumer")
	if err != nil {
		t.Fatal(err)
	}
	op := nativeConsumerOperation(t, first)
	parent, dir := codexCreationFiles(t, op)
	original := readNativeConsumerFile(t, filepath.Join(op.Directory, "native-request.json"))
	for range 2 {
		value, err := callWorkflowWorker(workflowWorkerInput{Root: root, Execution: op.Ref, Operation: "observe"}, streams)
		view := hostAnswer(t, value, err)
		got := nativeConsumerOperation(t, view)
		attempt, execution, err := nativeConsumerState(t, f).Execution(op.Ref)
		if err != nil || got.Ref != op.Ref || got.Kind != workflow.ExecutionObserve || len(currentRun(t, f).Blocked) != 0 || execution.Reference.Provider != "" || execution.Termination() != nil || len(attempt.Executions) != 1 || attempt.BusinessFailures != 0 {
			t.Fatal("pending creation changed original duty or budget", view.text, err)
		}
		f, err = streams.Application.Open(root, op.Ref.RunID)
		if err != nil {
			t.Fatal(err)
		}
	}
	const child = "33333333-3333-4333-8333-333333333333"
	transcript := codexCreationChild(t, op, dir, parent, child)
	view := nativeConsumerObserve(t, streams, root, op, workflow.ExecutionObservation{})
	_, execution, err := nativeConsumerState(t, f).Execution(op.Ref)
	if err != nil || execution.Observed.Kind != workflow.ExecutionStarted || execution.Reference.Provider != host.Codex {
		t.Fatal("original creation was not persisted", execution, err)
	}
	registered := execution.Reference
	childStreams := streams
	childStreams.nativeCall = &host.Call{Provider: host.Codex, Session: child, Turn: "child-turn", CallID: "child-context"}
	read := workflowWorkerInput{Root: root, Execution: op.Ref, Operation: "workspace", Arguments: json.RawMessage(`{"action":"context"}`)}
	if _, err := callWorkflowWorker(read, childStreams); err == nil {
		t.Fatal("unstarted child acquired its work")
	}
	nativeConsumerRecord(t, transcript, map[string]any{"type": "event_msg", "payload": map[string]string{"type": "task_started", "turn_id": "child-turn"}})
	if _, err := callWorkflowWorker(read, childStreams); err == nil {
		t.Fatal("child without frozen selection acquired its work")
	}
	nativeConsumerRecord(t, transcript, map[string]any{"type": "turn_context", "payload": map[string]any{"turn_id": "child-turn", "model": op.Choice.Model, "effort": op.Choice.ReasoningEffort, "approval_policy": map[string]any{"granular": map[string]bool{"rules": true, "sandbox_approval": false}}}})
	if _, err := callWorkflowWorker(read, childStreams); err != nil || !workerCallReached(t, op, "child-context") {
		t.Fatal("qualified original child could not read its original context", err)
	}
	for range 2 {
		f, err = streams.Application.Open(root, op.Ref.RunID)
		if err != nil {
			t.Fatal(err)
		}
		view = nativeConsumerObserve(t, streams, root, op, workflow.ExecutionObservation{})
		attempt, current, err := nativeConsumerState(t, f).Execution(op.Ref)
		if err != nil || current.Observed.Kind != workflow.ExecutionRunning || !bytes.Equal(current.Reference.Payload, registered.Payload) || len(attempt.Executions) != 1 || attempt.BusinessFailures != 0 {
			t.Fatal("reopened observation rebound original execution", err)
		}
	}
	if !bytes.Equal(original, readNativeConsumerFile(t, filepath.Join(op.Directory, "native-request.json"))) {
		t.Fatal("observation rewrote frozen original request")
	}
	if got := nativeConsumerOperation(t, view); got.Ref != op.Ref || got.Kind != workflow.ExecutionObserve {
		t.Fatal("live original child reissued creation", got)
	}
	nativeConsumerRecord(t, transcript, map[string]any{"type": "event_msg", "payload": map[string]string{"type": "task_complete", "turn_id": "child-turn"}})
	nativeConsumerObserve(t, streams, root, op, workflow.ExecutionObservation{})
	state := nativeConsumerState(t, f)
	attempt, ended, err := state.Execution(op.Ref)
	if err != nil || ended.Termination() == nil || ended.Termination().Cause != workflow.ExecutionCompleted || attempt.BusinessFailures != 1 || len(attempt.Executions) != 1 {
		t.Fatal("normal completion without semantics avoided original business failure", attempt.BusinessFailures, err)
	}
	if _, success := state.Results[op.Material.ActionID]; success {
		t.Fatal("missing semantic result became business success")
	}
	if state.Cost == nil || state.Cost.Dispatches[op.Ref.ExecutionID].Source != "unavailable" || state.Cost.Dispatches[op.Ref.ExecutionID].Reason == "" {
		t.Fatal("missing native usage lost its unknown reason", state.Cost)
	}
}

func TestCodexCreationRecoversTerminalChildWithoutParentActivity(t *testing.T) {
	f, root, streams := codexConsumer(t)
	first, err := consumeWorkflow(streams, f, root, "native-consumer")
	if err != nil {
		t.Fatal(err)
	}
	op := nativeConsumerOperation(t, first)
	dir := codexCreationDirectory(t, op)
	writeChild := func(id, parent, path string) string {
		transcript := filepath.Join(dir, "rollout-original-"+id+".jsonl")
		nativeConsumerRecord(t, transcript, map[string]any{"type": "session_meta", "payload": map[string]any{"id": id, "session_id": op.Parent, "source": map[string]any{"subagent": map[string]any{"thread_spawn": map[string]string{"parent_thread_id": parent, "agent_path": path}}}}})
		nativeConsumerRecord(t, transcript, map[string]any{"type": "event_msg", "payload": map[string]string{"type": "task_started", "turn_id": "child-turn"}})
		nativeConsumerRecord(t, transcript, map[string]any{"type": "turn_context", "payload": map[string]string{"turn_id": "child-turn", "model": op.Choice.Model, "effort": op.Choice.ReasoningEffort}})
		nativeConsumerRecord(t, transcript, map[string]any{"type": "event_msg", "payload": map[string]string{"type": "task_complete", "turn_id": "child-turn"}})
		return transcript
	}
	const anotherParent = "44444444-4444-4444-8444-444444444444"
	const child = "55555555-5555-4555-8555-555555555555"
	agentPath := "/root/" + op.Locator
	writeChild("66666666-6666-4666-8666-666666666666", anotherParent, agentPath)
	writeChild("77777777-7777-4777-8777-777777777777", op.Parent, "/root/branch/"+op.Locator)
	nativeConsumerObserve(t, streams, root, op, workflow.ExecutionObservation{})
	_, pending, err := nativeConsumerState(t, f).Execution(op.Ref)
	if err != nil || pending.Reference.Provider != "" || pending.Termination() != nil {
		t.Fatal("unrelated native children resolved pending creation", pending, err)
	}
	transcript := writeChild(child, op.Parent, agentPath)
	for range 2 {
		f, err = streams.Application.Open(root, op.Ref.RunID)
		if err != nil {
			t.Fatal(err)
		}
		nativeConsumerObserve(t, streams, root, op, workflow.ExecutionObservation{})
		state := nativeConsumerState(t, f)
		attempt, ended, err := state.Execution(op.Ref)
		var ref host.Invocation
		if err != nil || ended.Reference.Provider != host.Codex || json.Unmarshal(ended.Reference.Payload, &ref) != nil || ref.Session != child || ref.Parent != op.Parent || ref.AgentPath != agentPath || ref.Transcript != transcript {
			t.Fatal("original child identity was not recovered", ended, err)
		}
		if finish := ended.Termination(); finish == nil || finish.Cause != workflow.ExecutionCompleted || finish.Source != transcript || attempt.BusinessFailures != 1 || len(attempt.Executions) != 1 {
			t.Fatal("original termination without semantics did not charge one business failure", finish, attempt.BusinessFailures)
		}
		if _, success := state.Results[op.Material.ActionID]; success {
			t.Fatal("native terminal event became a semantic result")
		}
	}
}

func TestCodexCreationRecoversAFailedFirstWorkerCall(t *testing.T) {
	f, root, streams := codexConsumer(t)
	first, err := consumeWorkflow(streams, f, root, "native-consumer")
	if err != nil {
		t.Fatal(err)
	}
	op := nativeConsumerOperation(t, first)
	dir := codexCreationDirectory(t, op)
	const child, turn = "55555555-5555-4555-8555-555555555555", "child-turn"
	const message = "native caller has no current registered worker execution"
	agentPath := "/root/" + op.Locator
	transcript := filepath.Join(dir, "rollout-original-"+child+".jsonl")
	nativeConsumerRecord(t, transcript, map[string]any{"type": "session_meta", "payload": map[string]any{"id": child, "session_id": op.Parent, "source": map[string]any{"subagent": map[string]any{"thread_spawn": map[string]string{"parent_thread_id": op.Parent, "agent_path": agentPath}}}}})
	nativeConsumerRecord(t, transcript, map[string]any{"type": "event_msg", "payload": map[string]string{"type": "task_started", "turn_id": turn}})
	nativeConsumerRecord(t, transcript, map[string]any{"type": "turn_context", "payload": map[string]string{"turn_id": turn, "model": op.Choice.Model, "effort": op.Choice.ReasoningEffort}})
	item := map[string]any{
		"type": "McpToolCall", "id": "first-call", "server": "formal-gates", "tool": "worker", "status": "failed",
		"arguments": json.RawMessage(workerContextCall),
		"result":    map[string]any{"content": []map[string]string{{"type": "text", "text": message}}, "isError": true},
	}
	nativeConsumerRecord(t, transcript, map[string]any{"type": "event_msg", "payload": map[string]any{"type": "item_completed", "thread_id": child, "turn_id": turn, "item": item}})
	nativeConsumerRecord(t, transcript, map[string]any{"type": "event_msg", "payload": map[string]string{"type": "task_complete", "turn_id": turn}})
	var eventID string
	for range 2 {
		f, err = streams.Application.Open(root, op.Ref.RunID)
		if err != nil {
			t.Fatal(err)
		}
		nativeConsumerObserve(t, streams, root, op, workflow.ExecutionObservation{})
		state := nativeConsumerState(t, f)
		attempt, execution, err := state.Execution(op.Ref)
		finish := execution.Termination()
		if err != nil || finish == nil || finish.Cause != workflow.ExecutionCompleted || finish.Source != transcript || finish.FailureClass != definition.FailureTransientEngine || execution.RetiredReason == "" || attempt.BusinessFailures != 0 {
			t.Fatal("verified registration failure did not recover the original duty without a business charge", finish, execution.RetiredReason, attempt.BusinessFailures, err)
		}
		if eventID != "" && eventID != finish.EventID {
			t.Fatal("rereading changed the original terminal event", eventID, finish.EventID)
		}
		eventID = finish.EventID
		if next, ok := attempt.CurrentExecution(); !ok || next.ID == execution.ID {
			t.Fatal("original attempt did not receive a replacement writer", next, ok)
		}
		if _, success := state.Results[op.Material.ActionID]; success {
			t.Fatal("registration failure became a semantic result")
		}
	}
}

func TestCodexStartHookAndObservationAdmitOneOriginalExecution(t *testing.T) {
	for _, order := range []string{"observation first", "hook first", "concurrent"} {
		t.Run(order, func(t *testing.T) {
			f, root, streams := codexConsumer(t)
			first, err := consumeWorkflow(streams, f, root, "native-consumer")
			if err != nil {
				t.Fatal(err)
			}
			op := nativeConsumerOperation(t, first)
			parent, dir := codexCreationFiles(t, op)
			const child = "44444444-4444-4444-8444-444444444444"
			transcript := codexCreationChild(t, op, dir, parent, child)
			hookStreams := streams
			hookStreams.nativeCall = &host.Call{Provider: host.Codex, Session: child, Turn: "input-turn"}
			input := workflowNativeHook{Event: "SubagentStart", Cwd: root, RootSession: op.Parent, Agent: child, Transcript: transcript, Turn: "input-turn"}
			if order == "concurrent" {
				t.Setenv("CODEX_HOME", first.Run.Settings.Values.Native["codexConfigRoot"])
				nativeConsumerRecord(t, transcript, map[string]any{"type": "event_msg", "payload": map[string]string{"type": "task_started", "turn_id": "input-turn"}})
				nativeConsumerRecord(t, transcript, map[string]any{"type": "turn_context", "payload": map[string]string{"turn_id": "input-turn", "model": op.Choice.Model, "effort": op.Choice.ReasoningEffort}})
			}
			originalTranscript := readNativeConsumerFile(t, transcript)
			request := filepath.Join(op.Directory, "native-request.json")
			originalRequest := readNativeConsumerFile(t, request)
			if order == "observation first" {
				nativeConsumerObserve(t, streams, root, op, workflow.ExecutionObservation{})
			}
			if order == "concurrent" {
				raw := json.RawMessage(workerContextCall)
				workerStreams := workerBindingCall(t, streams, op, host.Invocation{Provider: host.Codex, Session: child}, "first-context", raw)
				completed := make(chan error, 3)
				go func() {
					_, err := callWorkflowNativeHook(root, input, hookStreams)
					completed <- err
				}()
				go func() {
					_, err := callWorkflowWorker(workflowWorkerInput{Root: root, Execution: op.Ref, Operation: "observe"}, streams)
					completed <- err
				}()
				go func() {
					_, err := callConfirmationTool("worker", raw, workerStreams, nil, root, "")
					completed <- err
				}()
				for range 3 {
					if err := <-completed; err != nil {
						t.Fatal("concurrent original registration rejected", err)
					}
				}
			}
			for range 2 {
				if _, err := callWorkflowNativeHook(root, input, hookStreams); err != nil {
					t.Fatal("original SubagentStart registration refused", err)
				}
			}
			nativeConsumerObserve(t, streams, root, op, workflow.ExecutionObservation{})
			attempt, execution, err := nativeConsumerState(t, f).Execution(op.Ref)
			var ref host.Invocation
			if err != nil || json.Unmarshal(execution.Reference.Payload, &ref) != nil || ref.Session != child || ref.Parent != op.Parent || ref.Transcript != transcript || ref.AgentPath != "/root/"+op.Locator || len(attempt.Executions) != 1 || attempt.BusinessFailures != 0 {
				t.Fatal("Hook and observation did not converge on original execution", err)
			}
			if execution.Observed == nil || execution.Observed.Source != transcript || execution.Observed.Ref != op.Ref || execution.Observed.RequestDigest != op.RequestDigest {
				t.Fatal("accepted observation lost its original transcript or request binding", execution.Observed)
			}
			if !bytes.Equal(originalTranscript, readNativeConsumerFile(t, transcript)) || !bytes.Equal(originalRequest, readNativeConsumerFile(t, request)) {
				t.Fatal("repeated registration changed the original transcript or request")
			}
			if _, err := os.Stat(filepath.Join(op.Directory, "native-registration.json")); !os.IsNotExist(err) {
				t.Fatal("registration created a duplicate callback file", err)
			}
		})
	}
}

func TestCodexStartHookRegistersIssuedWorkerAcrossWorkspaces(t *testing.T) {
	f, project, streams := codexConsumer(t)
	first, err := consumeWorkflow(streams, f, project, "native-consumer")
	if err != nil {
		t.Fatal(err)
	}
	op := nativeConsumerOperation(t, first)
	dir := codexCreationDirectory(t, op)
	conversation := t.TempDir()
	const child, turn = "55555555-5555-4555-8555-555555555555", "child-turn"
	agentPath := "/root/" + op.Locator
	transcript := filepath.Join(dir, "rollout-original-"+child+".jsonl")
	nativeConsumerRecord(t, transcript, map[string]any{"type": "session_meta", "payload": map[string]any{"id": child, "session_id": op.Parent, "cwd": conversation, "source": map[string]any{"subagent": map[string]any{"thread_spawn": map[string]string{"parent_thread_id": op.Parent, "agent_path": agentPath}}}}})
	nativeConsumerRecord(t, transcript, map[string]any{"type": "event_msg", "payload": map[string]string{"type": "task_started", "turn_id": turn}})
	originalTranscript := readNativeConsumerFile(t, transcript)
	streams.nativeCall = &host.Call{Provider: host.Codex, Session: child, Turn: turn, CallID: "first-context"}
	hook := workflowWorkerInput{Operation: "hook", Root: conversation, workflowNativeHook: workflowNativeHook{Event: "SubagentStart", RootSession: op.Parent, Agent: child, Transcript: transcript, Turn: turn}}
	for range 2 {
		if _, err := callWorkflowWorker(hook, streams); err != nil {
			t.Fatal("original start hook could not register its issued project", err)
		}
	}
	attempt, execution, err := nativeConsumerState(t, f).Execution(op.Ref)
	var ref host.Invocation
	if err != nil || execution.Reference.Provider != host.Codex || json.Unmarshal(execution.Reference.Payload, &ref) != nil || ref.Session != child || ref.Parent != op.Parent || ref.AgentPath != agentPath || ref.Transcript != transcript || len(attempt.Executions) != 1 {
		t.Fatal("start hook did not bind the original child in the issued project", ref, err)
	}
	if !bytes.Equal(originalTranscript, readNativeConsumerFile(t, transcript)) {
		t.Fatal("start hook changed its original transcript")
	}
	nativeConsumerRecord(t, transcript, map[string]any{"type": "turn_context", "payload": map[string]string{"turn_id": turn, "model": op.Choice.Model, "effort": op.Choice.ReasoningEffort}})
	if _, err := callWorkflowWorker(workflowWorkerInput{Operation: "workspace", Arguments: json.RawMessage(`{"action":"context"}`), connectionRoot: conversation}, streams); err != nil || !workerCallReached(t, op, "first-context") {
		t.Fatal("child's first call did not use the issued project", err)
	}
}

func TestCodexStartHookUsesDirectParentAndSharedRootSeparately(t *testing.T) {
	f, root, streams := codexConsumer(t)
	first, err := consumeWorkflow(streams, f, root, "native-consumer")
	if err != nil {
		t.Fatal(err)
	}
	op := nativeConsumerOperation(t, first)
	dir := codexCreationDirectory(t, op)
	const rootSession = "55555555-5555-4555-8555-555555555555"
	const child = "66666666-6666-4666-8666-666666666666"
	transcript := filepath.Join(dir, "rollout-original-"+child+".jsonl")
	nativeConsumerRecord(t, transcript, map[string]any{"type": "session_meta", "payload": map[string]any{"id": child, "session_id": rootSession, "source": map[string]any{"subagent": map[string]any{"thread_spawn": map[string]string{"parent_thread_id": op.Parent, "agent_path": "/root/branch/" + op.Locator}}}}})
	hookStreams := streams
	hookStreams.nativeCall = &host.Call{Provider: host.Codex, Session: child, Turn: "child-turn"}
	input := workflowNativeHook{Event: "SubagentStart", Cwd: root, RootSession: rootSession, Agent: child, Transcript: transcript, Turn: "child-turn"}
	for _, changed := range []string{"root", "child", "caller", "provider"} {
		candidate, caller := input, *hookStreams.nativeCall
		switch changed {
		case "root":
			candidate.RootSession = op.Parent
		case "child":
			candidate.Agent = rootSession
		case "caller":
			caller.Session = rootSession
		case "provider":
			caller.Provider = host.Claude
		}
		current := hookStreams
		current.nativeCall = &caller
		if _, err := callWorkflowNativeHook(root, candidate, current); err == nil {
			t.Fatal("changed original hook identity accepted", changed)
		}
		_, execution, err := nativeConsumerState(t, f).Execution(op.Ref)
		if err != nil || execution.Reference.Provider != "" {
			t.Fatal("rejected Hook granted worker identity", err)
		}
	}
	if _, err := callWorkflowNativeHook(root, input, hookStreams); err != nil {
		t.Fatal("shared root was mistaken for direct parent", err)
	}
	_, execution, err := nativeConsumerState(t, f).Execution(op.Ref)
	var ref host.Invocation
	if err != nil || json.Unmarshal(execution.Reference.Payload, &ref) != nil || ref.Parent != op.Parent || ref.Session != child || ref.AgentPath != "/root/branch/"+op.Locator {
		t.Fatal("nested original registration identity changed", ref, err)
	}
}
