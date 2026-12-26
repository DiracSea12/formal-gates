package harness

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"formal-gates/internal/engine/definition"
	"formal-gates/internal/engine/workflow"
	"formal-gates/internal/host"
	"formal-gates/internal/jsondoc"
	"formal-gates/internal/settings"
)

func TestCodexParentChecksNativeOptionsBeforeOpening(t *testing.T) {
	var parents CodexParents
	root := t.TempDir()
	for _, provider := range []string{host.Codex, host.DeepSeek} {
		choice := settings.ExecutionChoice{Provider: provider, Options: map[string]string{"service_tier": "fast"}}
		id, err := parents.Open(t.Context(), root, root, choice, "", nil)
		if provider == host.Codex {
			if err == nil || !strings.Contains(err.Error(), "HOST_OPTIONS_UNAVAILABLE") {
				t.Fatal("child options were silently dropped", id, err)
			}
		} else if id != "" || err != nil {
			t.Fatal("an independent runner was claimed by the Codex parent", id, err)
		}
	}
	if entries, err := os.ReadDir(root); err != nil || len(entries) != 0 {
		t.Fatal("unsupported child settings opened an execution parent", entries, err)
	}
}

func TestCodexParentDefersOnlyTheOriginalCapacityRefusal(t *testing.T) {
	op := creationOperation(t, t.TempDir(), creationRoot, "worker")
	op.Kind, op.StartDelivery = workflow.ExecutionStart, 42
	descriptor, err := host.Lookup(host.Codex)
	if err != nil {
		t.Fatal(err)
	}
	for reason, expected := range map[string]workflow.ExecutionObservationKind{
		"collab spawn failed: agent thread limit reached": workflow.ExecutionStartDeferred,
		"native creation reply unavailable":               workflow.ExecutionStartUncertain,
	} {
		receipt := workflow.ExecutionObservation{Ref: op.Ref, RequestDigest: op.RequestDigest,
			Reason: reason, Operation: op.Kind, Source: string(mustJSON(t, map[string]any{
				"operation": op.Kind, "error": reason, "startDelivery": op.StartDelivery,
			}))}
		var child hostWorkerRead
		got, err := child.verifyChildObservation(op, receipt, descriptor, nil, ExecutionServices{})
		if err != nil || got.Kind != expected || !got.Reference.Empty() || expected == workflow.ExecutionStartDeferred && got.StartDelivery != op.StartDelivery {
			t.Fatalf("original creation refusal was classified as %q with delivery %d: %v", got.Kind, got.StartDelivery, err)
		}
		caller := host.Call{Session: op.Parent, Provider: op.Provider}
		unqualified, err := VerifyExecutionObservation(op, receipt, caller, ExecutionServices{})
		if err == nil && unqualified.Kind == workflow.ExecutionStartDeferred {
			t.Fatal("a callback without Code Mode evidence acquired the parent's authority")
		}
	}
}

func issuedCodexParentOperation(t *testing.T) (workflow.ExecutionOperation, map[string]any) {
	t.Helper()
	root := t.TempDir()
	op := creationOperation(t, root, creationRoot, "worker")
	op.Choice.Provider = op.Provider
	op.Workspace = root
	stateDir := filepath.Join(root, op.Ref.RunID)
	op.Material = workflow.WorkerMaterial{Path: filepath.Join(stateDir, "payloads", "material.json"), AttemptID: op.Ref.AttemptID}
	runtime := map[string]any{"provider": op.Provider, "environment": map[string]any{"CODEX_HOME": root}}
	binding := maps.Clone(runtime)
	binding[host.ExecutionGrantField] = map[string]string{"method": "child-only"}
	op.Request = mustJSON(t, map[string]any{
		"prompt":   "Resume the original worker duty.",
		"provider": op.Provider, "binding": binding, "workspace": root, "model": op.Choice.Model, "reasoning_effort": op.Choice.ReasoningEffort,
		"engine": map[string]any{"root": root, "runId": op.Ref.RunID, "execution": op.Ref, "workerMaterial": op.Material},
	})
	op.RequestDigest = definition.Digest(op.Request)
	if err := os.WriteFile(filepath.Join(op.Directory, "native-request.json"), op.Request, 0600); err != nil {
		t.Fatal(err)
	}
	return op, runtime
}

func checkIssuedOperation(op workflow.ExecutionOperation) func(string, workflow.ExecutionOperation) error {
	return func(_ string, issued workflow.ExecutionOperation) error {
		if issued.Ref != op.Ref || issued.RequestDigest != op.RequestDigest || issued.Parent != op.Parent || issued.StartDelivery != op.StartDelivery || issued.MessageID != op.MessageID || issued.StopDelivery != op.StopDelivery {
			return errors.New("unexpected execution")
		}
		return nil
	}
}

func TestCodexParentObservesIssuedChildWithoutWakingOrReplacingIt(t *testing.T) {
	op, runtime := issuedCodexParentOperation(t)
	root := op.Workspace
	stateDir := filepath.Join(root, op.Ref.RunID)
	creationRollout(t, root, op.Parent, parentCellRollout("parent-turn", codexDispatchCell)+creationActivity(op.Parent, "/root/worker", creationChild))
	childBody := creationIdentity(creationChild, op.Parent, "/root/worker") +
		creationRecord("event_msg", map[string]string{"type": "task_started", "turn_id": "child-turn"}) +
		creationRecord("turn_context", map[string]string{"turn_id": "child-turn", "model": op.Choice.Model, "effort": op.Choice.ReasoningEffort, "cwd": root})
	creationRollout(t, root, creationChild, childBody)
	parents := CodexParents{closed: true}
	op.Kind = workflow.ExecutionStart
	running, err := parents.Perform(t.Context(), op)
	if err != nil || running.Kind != workflow.ExecutionRunning {
		t.Fatal("repeated start did not recover the original native child", running.Kind, err)
	}
	op.Kind, op.Reference, op.ControlRequestID = workflow.ExecutionObserve, running.Reference, "original-stop"
	control, err := parents.Perform(t.Context(), op)
	if err != nil || control.Kind != workflow.ExecutionRunning || !hostEvidenceEqual(control.Reference, op.Reference) {
		t.Fatal("stop observation attempted to wake its target", control.Kind, err)
	}
	op.ControlRequestID = ""
	p := &codexParent{id: op.Parent, runtime: runtime, ctx: t.Context(), opened: openedConnection()}
	parents = CodexParents{runs: map[string]*codexParent{stateDir: p}}
	worker := p.registerWorker(creationChild)
	live, err := parents.Perform(t.Context(), op)
	if err != nil || live.Kind != workflow.ExecutionRunning || p.runtime[host.ExecutionGrantField] != nil || worker.Err() != nil {
		t.Fatal("monitoring replaced the registered child or shared a child-only grant", live.Kind, err)
	}
	childBody += creationRecord("event_msg", map[string]string{"type": "turn_aborted", "reason": "interrupted", "turn_id": "child-turn"})
	creationRollout(t, root, creationChild, childBody)
	ended, err := parents.Perform(t.Context(), op)
	if err != nil || ended.Kind != workflow.ExecutionEnded || ended.Cause != workflow.ExecutionInterrupted || worker.Err() == nil {
		t.Fatal("native interruption did not end this worker and its outstanding calls", ended.Kind, err)
	}
	if _, exists := p.workers.Load(creationChild); exists {
		t.Fatal("the completed worker retained an operation")
	}
}

func parentCellRollout(turn, cell string) string {
	return creationIdentity(creationRoot, "", "") +
		creationRecord("event_msg", map[string]string{"type": "task_started", "turn_id": turn}) +
		parentCellCall(turn, cell, "original-call")
}

func parentCellCall(turn, cell, call string) string {
	return creationRecord("response_item", map[string]any{
		"type": "custom_tool_call", "namespace": "functions", "name": "exec", "input": cell, "call_id": call,
		"internal_chat_message_metadata_passthrough": map[string]string{"turn_id": turn},
	})
}

func deferredParentTurn(t *testing.T, op workflow.ExecutionOperation, path string, delivery uint64) string {
	t.Helper()
	record := map[string]any{
		"threadId": op.Parent, "turn": map[string]string{"id": "capacity", "status": "inProgress"},
		"operation": workflow.ExecutionStart, "requestDigest": op.RequestDigest, "transcript": path,
	}
	if delivery != 0 {
		record["startDelivery"] = delivery
	}
	if err := writeAtomicJSON(filepath.Join(op.Directory, "native-parent-capacity.json"), record); err != nil {
		t.Fatal(err)
	}
	return creationRecord("event_msg", map[string]string{"type": "task_started", "turn_id": "capacity"}) +
		creationRecord("turn_context", map[string]string{"turn_id": "capacity", "model": op.Choice.Model, "effort": op.Choice.ReasoningEffort, "cwd": op.Workspace}) +
		parentCellCall("capacity", codexDispatchCell, "limit-call") +
		creationRecord("response_item", map[string]any{
			"type": "custom_tool_call_output", "call_id": "limit-call",
			"output": []map[string]string{{"type": "input_text", "text": "Script completed\nWall time 0.4 seconds\nOutput:\n"}},
			"internal_chat_message_metadata_passthrough": map[string]string{"turn_id": "capacity"},
		}) +
		creationRecord("token_usage_record", map[string]any{"thread_id": op.Parent, "turn_id": "capacity", "response_id": "limited", "usage": map[string]int{"input_tokens": 11}}) +
		creationRecord("event_msg", map[string]string{"type": "task_complete", "turn_id": "capacity"})
}

func TestCodexParentRecoversOnlyAnUndeliveredLoader(t *testing.T) {
	const turn = "parent-turn"
	const reason = "original restriction\nfull reason"
	op, runtime := issuedCodexParentOperation(t)
	op.Kind, op.StartDelivery = workflow.ExecutionStart, 42
	path := creationRollout(t, op.Workspace, op.Parent, creationIdentity(op.Parent, "", ""))
	turnStart := creationIdentity(op.Parent, "", "") + deferredParentTurn(t, op, path, op.StartDelivery-1) +
		creationRecord("event_msg", map[string]string{"type": "task_started", "turn_id": turn}) +
		creationRecord("turn_context", map[string]string{"turn_id": turn, "model": op.Choice.Model, "effort": op.Choice.ReasoningEffort, "cwd": op.Workspace})
	cell := turnStart + parentCellCall(turn, codexDispatchCell, "original-call")
	output := creationRecord("response_item", map[string]any{
		"type": "custom_tool_call_output", "call_id": "original-call",
		"output": []map[string]string{
			{"type": "input_text", "text": "Script failed\nWall time 0.3 seconds\nOutput:\n"},
			{"type": "input_text", "text": "Script error:\nany native wording"},
		},
		"internal_chat_message_metadata_passthrough": map[string]string{"turn_id": turn},
	})
	complete := creationRecord("event_msg", map[string]string{"type": "task_complete", "turn_id": turn})
	body := cell + output + complete
	client := newNativeInteractionClient(op.Directory)
	client.messages = newNativeQueue()
	var wire bytes.Buffer
	client.stdin = immediateReplyWriter{write: wire.Write}
	p := &codexParent{id: op.Parent, check: checkIssuedOperation(op), transcript: path, client: client, runtime: runtime, ctx: t.Context(), tasks: make(chan *codexDispatch), opened: openedConnection()}
	live := CodexParents{runs: map[string]*codexParent{filepath.Join(op.Workspace, op.Ref.RunID): p}}
	done := make(chan struct{})
	var first workflow.ExecutionObservation
	var startErr error
	go func() {
		defer close(done)
		first, startErr = live.Perform(t.Context(), op)
	}()
	task := receiveParentDispatch(t, p)
	creationRollout(t, op.Workspace, op.Parent, body)
	client.messages.put(map[string]any{"id": "native-1", "result": map[string]any{"turn": map[string]any{"id": turn, "status": "inProgress"}}})
	client.messages.put(map[string]any{"method": "hook/completed", "params": map[string]any{
		"threadId": op.Parent, "turnId": turn, "run": map[string]any{"id": "pre-tool-use:original-call", "eventName": "preToolUse", "status": "blocked",
			"entries": []any{map[string]any{"kind": "feedback", "text": reason}}},
	}})
	client.messages.put(map[string]any{"method": "turn/completed", "params": map[string]any{
		"threadId": op.Parent, "turn": map[string]any{"id": turn, "status": "completed"},
	}})
	p.run(task)
	<-done
	if startErr != nil || first.Kind != workflow.ExecutionStartFailed || first.Operation != workflow.ExecutionStart ||
		first.FailureClass != definition.FailureUserActionRequired || first.StartDelivery != op.StartDelivery ||
		!first.Reference.Empty() || first.Source != path || !strings.Contains(first.Reason, reason) {
		t.Fatal("the parent did not report the original loader rejection", first.Kind, first.Reason, startErr)
	}
	parents := CodexParents{closed: true}
	observe := func(raw string) (workflow.ExecutionObservation, error) {
		t.Helper()
		creationRollout(t, op.Workspace, op.Parent, raw)
		return parents.Perform(t.Context(), op)
	}
	if again, err := observe(body); err != nil || again.EventID != first.EventID {
		t.Fatal("repeating the same delivery attempted another launch", err)
	}
	op.Kind = workflow.ExecutionObserve
	var disconnected CodexParents
	if denied, err := disconnected.Perform(t.Context(), op); err != nil || denied.EventID != first.EventID {
		t.Fatal("lost the recorded denial while disconnected", denied.Kind, err)
	}
	if _, err := os.Stat(filepath.Join(op.Workspace, op.Ref.RunID, "payloads", "codex")); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("reading a recorded denial attempted to open the parent", err)
	}
	for _, delivery := range []uint64{op.StartDelivery - 1, op.StartDelivery + 1} {
		other := op
		other.StartDelivery = delivery
		if fact, err := parents.Perform(t.Context(), other); !errors.Is(err, host.ErrInvocationPending) || fact.StartBlocked() {
			t.Fatal("another delivery inherited the loader rejection", delivery, fact.Kind, err)
		}
	}
	event := func(kind string, item map[string]any) string {
		return creationRecord("event_msg", map[string]any{"type": kind, "thread_id": op.Parent, "turn_id": turn, "item": item})
	}
	dynamic := func(status string, success bool) string {
		return event("item_completed", map[string]any{
			"type": "DynamicToolCall", "namespace": "gates", "tool": "dispatch", "id": "exec-load", "status": status, "success": success,
		})
	}
	spawn := event("item_started", map[string]any{"type": "SubAgentActivity", "agent_path": "/root/worker"})
	matchingPrompt := event("item_started", map[string]any{
		"type": "CollabAgentToolCall", "tool": "spawnAgent", "prompt": "Resume the original worker duty.",
	})
	later := creationRecord("event_msg", map[string]string{"type": "task_started", "turn_id": "later"})
	other := strings.ReplaceAll(spawn, turn, "later")
	if again, err := observe(body + later + strings.Replace(other, "/root/worker", "/root/sibling", 1)); err != nil || again.EventID != first.EventID {
		t.Error("an unrelated sibling obscured the exact denied turn", err)
	}
	for name, raw := range map[string]string{
		"running":                 cell + output,
		"unconfirmed prior start": strings.Replace(body, creationRecord("event_msg", map[string]string{"type": "task_complete", "turn_id": "capacity"}), "", 1),
		"no output":               cell + complete,
		"loaded":                  cell + dynamic("completed", true) + output + complete,
		"failed tool":             cell + dynamic("failed", false) + output + complete,
		"spawn attempted":         cell + spawn + output + complete,
		"sibling in dispatch":     cell + strings.Replace(spawn, "/root/worker", "/root/sibling", 1) + output + complete,
		"later matching prompt":   body + later + strings.ReplaceAll(matchingPrompt, turn, "later"),
		"extra exec":              cell + output + parentCellCall(turn, codexDispatchCell, "another-call") + complete,
		"other input":             turnStart + parentCellCall(turn, strings.Replace(codexDispatchCell, "gates__dispatch", "other", 1), "original-call") + output + complete,
		"later delivery":          body + later + other,
	} {
		if fact, err := observe(raw); !errors.Is(err, host.ErrInvocationPending) || fact.Kind == workflow.ExecutionStartFailed {
			t.Error(name, "must not prove a refused start", fact.Kind, err)
		}
	}
	damaged := cell + strings.Replace(output, "original-call", "other-call", 1) + complete
	if fact, err := observe(damaged); err == nil || errors.Is(err, host.ErrInvocationPending) || fact.Kind != "" {
		t.Fatal("a damaged parent rollout was reported as missing evidence", fact.Kind, err)
	}
	op.ControlRequestID = "stop"
	if _, err := observe(body); !errors.Is(err, host.ErrInvocationPending) {
		t.Fatal("a stop target was settled as a loader failure", err)
	}
	op.ControlRequestID = "stop:" + op.Ref.ExecutionID + ":43"
	if stopped, err := observe(body); err != nil || stopped.EventID != first.EventID || !stopped.StartBlocked() {
		t.Fatal("observation under the original stop lost the denied start", err)
	}
	if _, err := observe(turnStart); !errors.Is(err, host.ErrInvocationPending) {
		t.Fatal("an unconfirmed loader was retried or settled during stop", err)
	}
	op.ControlRequestID = "stop:another:43"
	if _, err := observe(body); !errors.Is(err, host.ErrInvocationPending) {
		t.Fatal("another execution's stop was accepted", err)
	}
	op.ControlRequestID = ""
	receipt := filepath.Join(op.Directory, "native-parent-"+turn+".json")
	original, err := os.ReadFile(receipt)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(receipt, bytes.Replace(original, []byte(op.RequestDigest), []byte("different"), 1), 0600); err != nil {
		t.Fatal(err)
	}
	if fact, err := observe(body); err == nil || errors.Is(err, host.ErrInvocationPending) || fact.Kind != "" {
		t.Fatal("another signed request was used as denial evidence", fact.Kind, err)
	}
	var unrefused map[string]any
	if err := json.Unmarshal(original, &unrefused); err != nil {
		t.Fatal(err)
	}
	delete(unrefused, "blocked")
	if err := writeAtomicJSON(receipt, unrefused); err != nil {
		t.Fatal(err)
	}
	for _, kind := range []workflow.ExecutionOperationKind{workflow.ExecutionStart, workflow.ExecutionObserve} {
		op.Kind = kind
		if fact, err := observe(body); !errors.Is(err, host.ErrInvocationPending) || !strings.Contains(err.Error(), "recorded refusal") || fact.Kind != "" {
			t.Fatal("a turn without its recorded refusal was settled or started again", kind, fact.Kind, err)
		}
	}
	if err := os.WriteFile(receipt, original, 0600); err != nil {
		t.Fatal(err)
	}
	childPath := creationRollout(t, op.Workspace, creationChild, creationIdentity(creationChild, op.Parent, "/root/"+op.Locator))
	op.Kind = workflow.ExecutionStart
	if existing, err := observe(body); err != nil || existing.Kind != workflow.ExecutionStarted || existing.Source != childPath {
		t.Fatal("a registered child was displaced by a parent refusal", existing.Kind, err)
	}
	if err := os.Remove(childPath); err != nil {
		t.Fatal(err)
	}
	op.Kind = workflow.ExecutionObserve
	if err := writeAtomicJSON(filepath.Join(op.Directory, "native-parent-another.json"), map[string]any{
		"threadId": op.Parent, "turn": map[string]string{"id": "another", "status": "inProgress"},
		"operation": workflow.ExecutionStart, "requestDigest": op.RequestDigest, "transcript": path,
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := observe(body); !errors.Is(err, host.ErrInvocationPending) {
		t.Fatal("multiple parent dispatches were treated as one denied load", err)
	}
}

func TestCodexParentLimitsNativeCallsToTheOriginalCell(t *testing.T) {
	const turn = "parent-turn"
	home := t.TempDir()
	for _, tc := range []struct {
		agent, tool, cell string
		allow             bool
	}{
		{"", "collaborationspawn_agent", codexDispatchCell, true},
		{"", "collaborationinterrupt_agent", codexDispatchCell + "; text('extra')", false},
		{"", "exec_command", codexDispatchCell, false},
		{"", "worker", codexDispatchCell, false},
		{creationChild, "worker", codexDispatchCell, true},
		{creationChild, "collaborationfollowup_task", codexDispatchCell, false},
	} {
		path := creationRollout(t, home, creationRoot, parentCellRollout(turn, tc.cell))
		raw := mustJSON(t, map[string]string{
			"hook_event_name": "PreToolUse", "tool_name": tc.tool, "agent_id": tc.agent,
			"session_id": creationRoot, "turn_id": turn, "tool_use_id": "exec-original", "transcript_path": path,
		})
		var result, diagnostic bytes.Buffer
		if code := RunCommand([]string{"codex-parent-permission"}, bytes.NewReader(raw), &result, &diagnostic, ExecutionServices{}); code != 0 {
			t.Fatal(code, diagnostic.String())
		}
		denied := jsondoc.Get(jsondoc.Get(decodeTestJSON(t, result.String()), "hookSpecificOutput"), "permissionDecision") == "deny"
		if denied == tc.allow {
			t.Fatalf("wrong permission for %s by %q: %s", tc.tool, tc.agent, result.String())
		}
	}
}

func TestCodexParentRequiresTheActiveNativeExecCell(t *testing.T) {
	const turn = "parent-turn"
	home := t.TempDir()
	cell := parentCellRollout(turn, codexDispatchCell)
	for _, tc := range []struct {
		name, body, session, turn string
		allow                     bool
	}{
		{"without namespace", strings.Replace(cell, `"namespace":"functions",`, "", 1), creationRoot, turn, true},
		{"foreign namespace", strings.Replace(cell, `"namespace":"functions"`, `"namespace":"other"`, 1), creationRoot, turn, false},
		{"other session", cell, creationParent, turn, false},
		{"other turn", cell, creationRoot, "some-other-turn", false},
		{"other tool", strings.Replace(cell, `"name":"exec"`, `"name":"other"`, 1), creationRoot, turn, false},
		{"missing call", strings.Replace(cell, `"call_id":"original-call"`, `"call_id":""`, 1), creationRoot, turn, false},
		{"completed turn", cell + creationRecord("event_msg", map[string]string{"type": "task_complete", "turn_id": turn}), creationRoot, turn, false},
	} {
		path := creationRollout(t, home, creationRoot, tc.body)
		if err := checkCodexDispatchCell(path, tc.session, tc.turn); (err == nil) != tc.allow {
			t.Errorf("%s: got %v, expected allowed=%v", tc.name, err, tc.allow)
		}
	}
}

func TestCodexParentReportsOnlyItsOwnBlockedToolFeedback(t *testing.T) {
	const turn = "parent-turn"
	for _, blocked := range []bool{false, true} {
		op := creationOperation(t, t.TempDir(), creationRoot, "worker")
		op.Kind, op.StartDelivery = workflow.ExecutionStart, 42
		client := newNativeInteractionClient(op.Directory)
		client.messages = newNativeQueue()
		var wire bytes.Buffer
		client.stdin = immediateReplyWriter{write: wire.Write}
		p := &codexParent{id: op.Parent, client: client}
		client.messages.put(map[string]any{"id": "native-1", "result": map[string]any{"turn": map[string]any{"id": turn, "status": "inProgress"}}})
		hook := func(thread, id, event, status, feedback string) {
			client.messages.put(map[string]any{"method": "hook/completed", "params": map[string]any{
				"threadId": thread, "turnId": id, "run": map[string]any{
					"id": "hook-" + feedback, "eventName": event, "status": status,
					"entries": []any{map[string]any{"kind": "feedback", "text": feedback}, map[string]any{"kind": "context", "text": "unrelated context"}},
				},
			}})
		}
		hook(creationChild, turn, "preToolUse", "blocked", "unrelated child")
		hook(p.id, "earlier-turn", "preToolUse", "blocked", "unrelated turn")
		hook(p.id, turn, "preToolUse", "completed", "unrelated nonblocking hook")
		hook(p.id, turn, "postToolUse", "blocked", "unrelated after use")
		if blocked {
			hook(p.id, turn, "preToolUse", "blocked", "specific native refusal")
		}
		client.messages.put(map[string]any{"method": "turn/completed", "params": map[string]any{
			"threadId": p.id, "turn": map[string]any{"id": turn, "status": "completed"},
		}})
		task := &codexDispatch{operation: op}
		err := p.drive(task, nil)
		if err == nil || task.loaded || task.answered {
			t.Fatal("an unacknowledged dispatch was accepted", err)
		}
		descriptor, _ := host.Lookup(op.Provider)
		var child hostWorkerRead
		fact, err := child.verifyChildObservation(op, ExecutionOperationErrorFact(op, err), descriptor, nil, ExecutionServices{})
		if err != nil || fact.Kind != workflow.ExecutionStartUncertain || strings.Contains(fact.Reason, "unrelated") ||
			strings.Contains(fact.Reason, "specific native refusal") != blocked || strings.Contains(fact.Reason, "PreToolUse") != blocked {
			t.Fatal("the original parent diagnostic or launch status was lost", fact.Kind, fact.Reason, err)
		}
		var start map[string]any
		if err := json.Unmarshal(wire.Bytes(), &start); err != nil || start["method"] != "turn/start" || jsondoc.Get(start["params"], "threadId") != op.Parent {
			t.Fatal("expected exactly one turn on the issued parent", err)
		}
		input := jsondoc.List(jsondoc.Get(start["params"], "input"))
		if len(input) != 1 || jsondoc.Get(input[0], "type") != "text" {
			t.Fatal("expected a single parent instruction")
		}
		instruction, cell, ok := strings.Cut(jsondoc.Text(jsondoc.Get(input[0], "text")), "\n\n")
		if !ok || cell != codexDispatchCell || !strings.Contains(instruction, "authorized native subagent operation") ||
			!strings.Contains(instruction, "No other tools, file changes or work on the child task") || !strings.Contains(instruction, "without retrying") {
			t.Fatal("the parent did not receive its restricted duty and exact dispatch cell")
		}
	}
}

func TestCodexParentRejectsWorkerBeforeThreadRegistration(t *testing.T) {
	var parent codexParent
	client := newNativeInteractionClient(t.TempDir())
	client.hooks = nativeHooks{respond: parent.respond, deferReverse: parent.routeWorker}
	client.messages = newNativeQueue()
	var wire bytes.Buffer
	client.stdin = immediateReplyWriter{write: wire.Write}
	child := host.Invocation{Session: creationChild, Turn: "child-turn"}
	client.messages.put(map[string]any{
		"id": "early", "method": "item/tool/call",
		"params": codexWorkerParams(child, "workspace", "child-call", map[string]any{"action": "context"}),
	})
	client.messages.put(map[string]any{"id": "native-1", "result": map[string]any{}})
	if _, err := client.request("initialize", nil); err != nil {
		t.Fatal(err)
	}
	frames := json.NewDecoder(bytes.NewReader(wire.Bytes()))
	var request, response map[string]any
	if frames.Decode(&request) != nil || request["method"] != "initialize" || frames.Decode(&response) != nil ||
		response["id"] != "early" || jsondoc.Get(response["result"], "success") != false {
		t.Fatal("unregistered worker was not rejected on its original connection", wire.String())
	}
}

func TestCodexParentKeepsOnlyTheAcceptedReceipt(t *testing.T) {
	const turn = "parent-turn"
	op, runtime := issuedCodexParentOperation(t)
	op.Kind, op.StartDelivery = workflow.ExecutionStart, 7
	descriptor, _ := host.Lookup(op.Provider)
	task := &codexDispatch{operation: op, descriptor: descriptor, turn: turn, loaded: true, done: make(chan error, 1)}
	original := ExecutionOperationErrorFact(op, errors.New("original refusal"))
	p := &codexParent{id: creationRoot, runtime: runtime, current: task, transcript: creationRollout(t, t.TempDir(), creationRoot, parentCellRollout(turn, codexDispatchCell))}
	for _, call := range []struct {
		id, receipt string
		accepted    bool
	}{
		{"exec-invalid", `{"reason":"invalid receipt","kind":1}`, false},
		{"exec-accepted", string(mustJSON(t, original)), true},
		{"exec-repeat", `{"source":"replacement"}`, false},
	} {
		reply, err := p.respond("item/tool/call", map[string]any{
			"namespace": "gates", "tool": "dispatch", "threadId": p.id, "turnId": turn, "callId": call.id,
			"arguments": map[string]any{"receipt": call.receipt},
		})
		if err != nil || jsondoc.Get(reply.payload["result"], "success") != call.accepted {
			t.Fatal(call.id, reply, err)
		}
	}
	if !task.answered || <-task.done != nil || task.fact.Reason != original.Reason || task.fact.Kind != workflow.ExecutionStartUncertain {
		t.Fatalf("accepted receipt includes a rejected call: %+v", task.fact)
	}
}

func receiveParentDispatch(t *testing.T, p *codexParent) *codexDispatch {
	t.Helper()
	select {
	case task := <-p.tasks:
		return task
	case <-time.After(5 * time.Second):
		t.Fatal("the operation did not reach its original parent")
		return nil
	}
}

func TestCodexParentRejectsEarlyRequestOnStartFailure(t *testing.T) {
	op, _ := issuedCodexParentOperation(t)
	client := newNativeInteractionClient(op.Directory)
	client.messages = newNativeQueue()
	p := &codexParent{id: op.Parent, client: client}
	client.hooks = nativeHooks{respond: p.respond, deferReverse: p.routeWorker}
	var wire bytes.Buffer
	client.stdin = immediateReplyWriter{write: wire.Write}
	client.messages.put(map[string]any{"id": "load", "method": "item/tool/call", "params": map[string]any{
		"threadId": p.id, "turnId": "unconfirmed", "callId": "exec-load", "namespace": "gates", "tool": "dispatch", "arguments": map[string]any{},
	}})
	client.messages.put(map[string]any{"id": "native-1", "error": map[string]any{"message": "turn refused"}})
	task := &codexDispatch{operation: op}
	if err := p.drive(task, nil); err == nil || !strings.Contains(err.Error(), "turn refused") || task.loaded {
		t.Fatal("lost original turn refusal", err)
	}
	frames := json.NewDecoder(&wire)
	var start, reply map[string]any
	if frames.Decode(&start) != nil || start["method"] != "turn/start" || jsondoc.Get(start["params"], "threadId") != p.id ||
		frames.Decode(&reply) != nil || reply["id"] != "load" || jsondoc.Get(reply["result"], "success") != false {
		t.Fatal("unacknowledged loader did not receive a refusal", start, reply)
	}
}

func TestCodexParentRejectsAllPendingCallsAfterFailedStart(t *testing.T) {
	op, _ := issuedCodexParentOperation(t)
	client := newNativeInteractionClient(op.Directory)
	client.messages = newNativeQueue()
	p := &codexParent{id: op.Parent, client: client}
	client.hooks = nativeHooks{respond: p.respond, deferReverse: p.routeWorker}
	writeFailure := errors.New("first refusal failed")
	var rejected []string
	client.stdin = immediateReplyWriter{write: func(body []byte) (int, error) {
		var frame map[string]any
		if err := json.Unmarshal(body, &frame); err != nil {
			t.Fatal(err)
		}
		if frame["method"] == "turn/start" && jsondoc.Get(frame["params"], "threadId") == op.Parent {
			return len(body), nil
		}
		if jsondoc.Get(frame["result"], "success") != false {
			t.Fatal("an unacknowledged parent call did not receive a rejection", frame)
		}
		rejected = append(rejected, nativeSelectionString(frame["id"]))
		if frame["id"] == "first" {
			return 0, writeFailure
		}
		return len(body), nil
	}}
	for _, id := range []string{"first", "second"} {
		client.messages.put(map[string]any{"id": id, "method": "item/tool/call", "params": map[string]any{
			"threadId": p.id, "turnId": "unconfirmed", "callId": "exec-" + id, "namespace": "gates", "tool": "dispatch", "arguments": map[string]any{},
		}})
	}
	client.messages.put(map[string]any{"id": "native-1", "error": map[string]any{"message": "turn refused"}})
	err := p.drive(&codexDispatch{operation: op}, nil)
	if !errors.Is(err, writeFailure) || !strings.Contains(err.Error(), "turn refused") || strings.Join(rejected, ",") != "first,second" {
		t.Fatal("the parent lost a rejection or the original failure", rejected, err)
	}
}

func TestCodexParentBindsEarlyRequestsAndPreservesNativeReceipts(t *testing.T) {
	const turn = "parent-turn"
	op, child, services := codexWorkerFixture(t, definition.HandlerGate, nil)
	op.Kind = workflow.ExecutionStart
	op.Choice = settings.ExecutionChoice{Provider: host.Codex, Model: "child-model", ReasoningEffort: "low"}
	raw := parentCellRollout(turn, codexDispatchCell)
	home := filepath.Clean(filepath.Join(filepath.Dir(child.Transcript), "../../../.."))
	path := creationRollout(t, home, op.Parent, raw)
	client := newNativeInteractionClient(t.TempDir())
	p := &codexParent{id: op.Parent, transcript: path, client: client}
	p.ctx, p.cancel = context.WithCancelCause(t.Context())
	defer p.cancel(nil)
	client.hooks = nativeHooks{respond: p.respond, deferReverse: p.routeWorker, identify: func(c *nativeClient) any { return c.nextCounter() }}
	client.messages = newNativeQueue()
	var wire bytes.Buffer
	client.stdin = immediateReplyWriter{write: wire.Write}
	request, err := jsondoc.Decode(op.Request)
	if err != nil {
		t.Fatal(err)
	}
	jsondoc.Object(request)["binding"] = map[string]any{"environment": map[string]string{"CODEX_HOME": home}}
	op.Request = mustJSON(t, request)
	op.RequestDigest = definition.Digest(op.Request)
	if err := os.WriteFile(filepath.Join(op.Directory, "native-request.json"), op.Request, 0600); err != nil {
		t.Fatal(err)
	}
	p.check = checkIssuedOperation(op)
	p.services = registeredWorkerParent(p.ctx, op, child, services).services
	p.root, p.runID = op.Workspace, op.Ref.RunID
	descriptor, _ := host.Lookup(op.Provider)
	task := &codexDispatch{operation: op, descriptor: descriptor, done: make(chan error, 1), prompt: jsondoc.Get(request, "prompt").(string)}
	toolCall := func(id string, params map[string]any) {
		client.messages.put(map[string]any{"id": id, "method": "item/tool/call", "params": params})
	}
	dispatch := func(id string, arguments map[string]any) {
		toolCall(id, map[string]any{"threadId": p.id, "turnId": turn, "callId": "exec-" + id, "namespace": "gates", "tool": "dispatch", "arguments": arguments})
	}
	dispatch("load", map[string]any{})
	client.messages.put(map[string]any{"id": 1, "result": map[string]any{"turn": map[string]any{"id": turn, "status": "inProgress"}}})
	toolCall("context", codexWorkerParams(child, "workspace", "child-call", map[string]any{"action": "context"}))
	dispatch("receipt", map[string]any{"receipt": "{}"})
	client.messages.put(map[string]any{"method": "turn/completed", "params": map[string]any{
		"threadId": p.id, "turn": map[string]any{"id": turn, "status": "failed", "error": map[string]string{"message": "failed after dispatch"}},
	}})
	if err := p.drive(task, nil); err != nil {
		t.Fatal("a later parent failure invalidated an original dispatch", err)
	}
	if !task.answered || <-task.done != nil || task.fact.Kind != workflow.ExecutionRunning || task.fact.Source != child.Transcript {
		t.Fatal("parent receipt did not resolve the original running child", task.fact)
	}
	p.replies.Wait()
	frames := json.NewDecoder(&wire)
	var start map[string]any
	if err := frames.Decode(&start); err != nil {
		t.Fatal(err)
	}
	params := start["params"]
	if start["method"] != "turn/start" || jsondoc.Get(params, "threadId") != p.id || jsondoc.Get(params, "cwd") != op.Workspace ||
		jsondoc.Get(params, "model") != op.Choice.Model || jsondoc.Get(params, "effort") != op.Choice.ReasoningEffort {
		t.Fatal("the parent did not receive the issued workspace and execution choice", start)
	}
	pending := map[string]bool{"load": true, "receipt": true, "context": true}
	for len(pending) != 0 {
		var response map[string]any
		if err := frames.Decode(&response); err != nil {
			t.Fatal(err)
		}
		id := jsondoc.Text(response["id"])
		if !pending[id] || jsondoc.Get(response["result"], "success") != true {
			t.Fatal("a native result did not reach its original request", id, err, response)
		}
		delete(pending, id)
		content := jsondoc.Text(jsondoc.Get(jsondoc.List(jsondoc.Get(response["result"], "contentItems"))[0], "text"))
		if id == "load" && (!strings.Contains(content, "Perform the issued duty.") || strings.Contains(content, "CODEX_HOME")) {
			t.Fatal("the dispatch program did not carry only the issued public prompt")
		}
		if id == "context" && !strings.Contains(content, `"lines"`) {
			t.Fatal("the early child request did not receive its worker material")
		}
	}
	raw += creationRecord("token_usage_record", map[string]any{
		"thread_id": op.Parent, "turn_id": turn, "response_id": "original-response", "usage": map[string]int{"input_tokens": 7, "output_tokens": 3},
	})
	creationRollout(t, home, op.Parent, raw)
	if _, err := CodexParentUsage(os.ReadFile, os.ReadFile)(op.Directory, op.Parent, op.RequestDigest); err == nil {
		t.Fatal("an active parent turn was billed from a partial usage report")
	}
	raw += creationRecord("event_msg", map[string]string{"type": "task_complete", "turn_id": turn})
	creationRollout(t, home, op.Parent, raw)
	got, err := CodexParentUsage(os.ReadFile, os.ReadFile)(op.Directory, op.Parent, op.RequestDigest)
	if err != nil || got != (host.Usage{InputCacheMissTokens: 7, OutputTokens: 3}) {
		t.Fatalf("original parent usage = %+v, %v", got, err)
	}
	if _, err := CodexParentUsage(os.ReadFile, os.ReadFile)(op.Directory, op.Parent, "different-request"); err == nil {
		t.Fatal("a different operation was billed for this dispatch")
	}
}

func TestCodexParentUsageSharesOnlyTheOriginalRollout(t *testing.T) {
	rollout := func(second int) string {
		body := creationIdentity(creationRoot, "", "")
		for _, id := range []string{"first", "second"} {
			total := 10
			if id == "second" {
				total = second
			}
			body += creationRecord("event_msg", map[string]string{"type": "task_started", "turn_id": id})
			body += creationRecord("event_msg", map[string]any{"type": "token_count", "info": map[string]any{"total_token_usage": map[string]int{"input_tokens": total}}})
			body += creationRecord("event_msg", map[string]string{"type": "task_complete", "turn_id": id})
		}
		return creationRollout(t, t.TempDir(), creationRoot, body)
	}
	reads := 0
	readShared := func(path string) ([]byte, error) {
		reads++
		return os.ReadFile(path)
	}
	measure := CodexParentUsage(os.ReadFile, readShared)
	check := func(path, id string, want int64) {
		t.Helper()
		dir := t.TempDir()
		digest := definition.Digest([]byte(dir))
		receipt := map[string]any{"threadId": creationRoot, "turn": map[string]string{"id": id}, "requestDigest": digest, "transcript": path}
		if err := writeAtomicJSON(filepath.Join(dir, "native-parent-"+id+".json"), receipt); err != nil {
			t.Fatal(err)
		}
		got, err := measure(dir, creationRoot, digest)
		if err != nil || got != (host.Usage{InputCacheMissTokens: want}) {
			t.Fatalf("%s usage = %+v, %v", id, got, err)
		}
	}
	path := rollout(24)
	check(path, "first", 10)
	check(filepath.Dir(path)+"/./"+filepath.Base(path), "second", 14)
	alias := filepath.Join(filepath.Dir(path), "same-rollout.jsonl")
	if err := os.Link(path, alias); err != nil {
		t.Fatal(err)
	}
	check(alias, "second", 14)
	check(rollout(31), "second", 21)
	if reads != 2 {
		t.Fatalf("sampled %d times for two original rollouts", reads)
	}
}

func TestCodexParentUsageKeepsInterruptionWithItsExecution(t *testing.T) {
	body := creationIdentity(creationRoot, "", "")
	for _, id := range []string{"unfinished", "replacement"} {
		body += creationRecord("event_msg", map[string]string{"type": "task_started", "turn_id": id})
		body += creationRecord("token_usage_record", map[string]any{
			"thread_id": creationRoot, "turn_id": id, "response_id": id, "usage": map[string]int{"input_tokens": 7},
		})
	}
	body += creationRecord("event_msg", map[string]string{"type": "task_complete", "turn_id": "replacement"})
	path := creationRollout(t, t.TempDir(), creationRoot, body)
	measure := CodexParentUsage(os.ReadFile, os.ReadFile)
	for _, linked := range []bool{true, false} {
		dir := t.TempDir()
		digest := definition.Digest([]byte(dir))
		for _, id := range []string{"unfinished", "replacement"} {
			receipt := map[string]any{"threadId": creationRoot, "turn": map[string]string{"id": id}, "requestDigest": digest, "transcript": path}
			if linked && id == "replacement" {
				receipt["interrupted"] = "unfinished"
			}
			if err := writeAtomicJSON(filepath.Join(dir, "native-parent-"+id+".json"), receipt); err != nil {
				t.Fatal(err)
			}
		}
		got, err := measure(dir, creationRoot, digest)
		if linked && (err != nil || got.InputCacheMissTokens != 14) || !linked && err == nil {
			t.Fatal("interruption evidence from another execution changed usage", linked, got, err)
		}
	}
}

func TestCodexParentRechecksChildRegistrationsAfterReconnect(t *testing.T) {
	op, runtime := issuedCodexParentOperation(t)
	op.Kind, op.StartDelivery = workflow.ExecutionObserve, 42
	const turn = "interrupted"
	body := creationIdentity(op.Parent, "", "") + codexWorkerTurn(op, turn)
	path := creationRollout(t, op.Workspace, op.Parent, body)
	if err := writeAtomicJSON(filepath.Join(op.Directory, "native-parent-"+turn+".json"), map[string]any{
		"threadId": op.Parent, "turn": map[string]any{"id": turn, "status": "inProgress"},
		"operation": workflow.ExecutionStart, "requestDigest": op.RequestDigest, "transcript": path,
	}); err != nil {
		t.Fatal(err)
	}
	request := decodeTestJSON(t, string(op.Request))
	_, candidate, _ := codexParentStartEvidence(op, op.Workspace, jsondoc.Get(request, "prompt").(string))
	if candidate == nil || candidate.Turn.ID != turn {
		t.Fatal("missing original reconnect candidate")
	}
	client := newNativeInteractionClient(op.Directory)
	client.messages = newNativeQueue()
	p := &codexParent{id: op.Parent, check: checkIssuedOperation(op), transcript: path, client: client, runtime: runtime}
	client.stdin = immediateReplyWriter{write: func(body []byte) (int, error) {
		frame := decodeTestJSON(t, string(body))
		id, params := jsondoc.Get(frame, "id"), jsondoc.Get(frame, "params")
		if id == nil || jsondoc.Get(frame, "method") != "thread/read" || jsondoc.Get(params, "threadId") != op.Parent || jsondoc.Get(params, "includeTurns") != true {
			t.Fatal("expected a read of the original parent and its turns", frame)
		}
		client.messages.put(map[string]any{"id": id, "result": map[string]any{"thread": map[string]any{
			"id": op.Parent, "path": path, "status": map[string]any{"type": "idle"},
			"turns": []any{map[string]any{"id": turn, "status": "interrupted", "items": []any{map[string]any{"type": "userMessage"}}}},
		}}})
		return len(body), nil
	}}
	creationRollout(t, op.Workspace, creationParent, creationIdentity(creationParent, op.Parent, "/root/sibling"))
	if err := p.confirmInterruptedStart(op, candidate); err != nil {
		t.Fatal("an unrelated new child obscured the original turn", err)
	}
	creationRollout(t, op.Workspace, creationChild, creationIdentity(creationChild, op.Parent, "/root/"+op.Locator))
	if err := p.confirmInterruptedStart(op, candidate); !errors.Is(err, host.ErrInvocationPending) {
		t.Fatal("reconnection repeated a start after its child registered independently")
	}
}

func TestCodexParentResumesInterruptedStart(t *testing.T) {
	t.Run("unversioned", func(t *testing.T) { checkInterruptedParentStart(t, false, 0) })
	t.Run("after unversioned capacity refusal", func(t *testing.T) { checkInterruptedParentStart(t, true, 0) })
	t.Run("after capacity refusal", func(t *testing.T) { checkInterruptedParentStart(t, true, 41) })
}

func checkInterruptedParentStart(t *testing.T, deferred bool, priorDelivery uint64) {
	op, runtime := issuedCodexParentOperation(t)
	op.Kind, op.StartDelivery = workflow.ExecutionObserve, 42
	body := creationIdentity(op.Parent, "", "")
	path := creationRollout(t, op.Workspace, op.Parent, body)
	if deferred {
		body += deferredParentTurn(t, op, path, priorDelivery)
	}
	body += creationRecord("event_msg", map[string]string{"type": "task_started", "turn_id": "original"}) +
		creationRecord("turn_context", map[string]string{"turn_id": "original", "model": op.Choice.Model, "effort": op.Choice.ReasoningEffort, "cwd": op.Workspace})
	creationRollout(t, op.Workspace, op.Parent, body)
	record := map[string]any{
		"threadId": op.Parent, "turn": map[string]string{"id": "original", "status": "inProgress"},
		"operation": workflow.ExecutionStart, "requestDigest": op.RequestDigest, "transcript": path,
	}
	if deferred {
		record["startDelivery"] = op.StartDelivery
	}
	if err := writeAtomicJSON(filepath.Join(op.Directory, "native-parent-original.json"), record); err != nil {
		t.Fatal(err)
	}

	client := newNativeInteractionClient(op.Directory)
	client.messages = newNativeQueue()
	var wire bytes.Buffer
	client.stdin = immediateReplyWriter{write: wire.Write}
	p := &codexParent{id: op.Parent, check: checkIssuedOperation(op), transcript: path, client: client, runtime: runtime, ctx: t.Context(), tasks: make(chan *codexDispatch), opened: openedConnection()}
	parents := CodexParents{runs: map[string]*codexParent{filepath.Join(op.Workspace, op.Ref.RunID): p}}
	var observed workflow.ExecutionObservation
	done := make(chan error, 1)
	go func() {
		var err error
		observed, err = parents.Perform(t.Context(), op)
		done <- err
	}()
	task := receiveParentDispatch(t, p)
	if task.operation.Kind != workflow.ExecutionObserve || task.operation.Ref != op.Ref || task.operation.StartDelivery != op.StartDelivery ||
		!bytes.Equal(task.operation.Request, op.Request) || task.prompt != "Resume the original worker duty." {
		t.Fatal("lost signed start")
	}
	read := func(id, state, turn, status string, items ...string) {
		var content []any
		for _, kind := range items {
			content = append(content, map[string]any{"type": kind})
		}
		client.messages.put(map[string]any{"id": id, "result": map[string]any{"thread": map[string]any{
			"id": p.id, "path": path, "status": map[string]any{"type": state},
			"turns": []any{map[string]any{"id": turn, "status": status, "items": content}},
		}}})
	}
	read("native-1", "active", "original", "inProgress", "userMessage")
	read("native-2", "idle", "original", "interrupted", "userMessage", "dynamicToolCall")
	read("native-3", "idle", "another", "interrupted", "userMessage")
	for range 3 {
		probe := &codexDispatch{operation: op, descriptor: task.descriptor, prompt: task.prompt, done: make(chan error, 1)}
		p.run(probe)
		if err := <-probe.done; !errors.Is(err, host.ErrInvocationPending) {
			t.Fatal("ambiguous launch was retried", err)
		}
	}
	read("native-4", "idle", "original", "interrupted", "userMessage")
	client.messages.put(map[string]any{"id": "native-5", "result": map[string]any{"turn": map[string]any{"id": "replacement", "status": "inProgress"}}})
	client.messages.put(map[string]any{"method": "turn/completed", "params": map[string]any{"threadId": p.id, "turn": map[string]any{"id": "replacement", "status": "completed"}}})
	p.run(task)
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	if observed.Kind != workflow.ExecutionStartUncertain || !strings.Contains(observed.Reason, "without a native operation receipt") {
		t.Fatal("unconfirmed dispatch was accepted", observed.Kind)
	}
	raw, err := os.ReadFile(filepath.Join(op.Directory, "native-parent-replacement.json"))
	var replacement struct {
		Turn          struct{ ID, Status string }
		StartDelivery uint64
		Interrupted   string
	}
	if err != nil || json.Unmarshal(raw, &replacement) != nil || replacement.StartDelivery != op.StartDelivery || replacement.Interrupted != "original" ||
		replacement.Turn.ID != "replacement" || replacement.Turn.Status != "inProgress" {
		t.Fatal("replacement lost its delivery or interrupted turn", string(raw), err)
	}
	repeat := &codexDispatch{operation: op, descriptor: task.descriptor, prompt: task.prompt, done: make(chan error, 1)}
	p.run(repeat)
	if err := <-repeat.done; !errors.Is(err, host.ErrInvocationPending) {
		t.Fatal("a stale observer was allowed to repeat the operation", err)
	}
	creationRollout(t, op.Workspace, creationChild, creationIdentity(creationChild, op.Parent, "/root/"+op.Locator))
	p.registerWorker(creationChild)
	defer p.releaseWorker(creationChild)
	ctx, cancel := context.WithTimeout(t.Context(), time.Second)
	defer cancel()
	recovered, err := parents.Perform(ctx, op)
	if err != nil || recovered.Kind != workflow.ExecutionStarted {
		t.Fatal("registered child was not recovered", recovered.Kind, err)
	}
	frames := json.NewDecoder(&wire)
	for i := range 5 {
		var frame map[string]any
		if err := frames.Decode(&frame); err != nil {
			t.Fatal(err)
		}
		params := frame["params"]
		if jsondoc.Get(params, "threadId") != p.id {
			t.Fatal(frame)
		}
		if i == 4 {
			if frame["method"] != "turn/start" || jsondoc.Get(params, "cwd") != op.Workspace {
				t.Fatal(frame)
			}
		} else if frame["method"] != "thread/read" || jsondoc.Get(params, "includeTurns") != true {
			t.Fatal(frame)
		}
	}
	if frames.More() {
		t.Fatal("unexpected extra calls on the original parent")
	}
	for _, id := range []string{"original", "replacement"} {
		body += creationRecord("token_usage_record", map[string]any{"thread_id": p.id, "turn_id": id, "response_id": id, "usage": map[string]int{"input_tokens": 7}})
		if id == "original" {
			body += creationRecord("event_msg", map[string]string{"type": "task_started", "turn_id": "replacement"})
		}
	}
	body += creationRecord("event_msg", map[string]string{"type": "task_complete", "turn_id": "replacement"})
	creationRollout(t, op.Workspace, p.id, body)
	got, err := CodexParentUsage(os.ReadFile, os.ReadFile)(op.Directory, p.id, op.RequestDigest)
	want := 14
	if deferred {
		want += 11
	}
	if err != nil || got.InputCacheMissTokens != int64(want) {
		t.Fatal(got, err)
	}
}

func TestCodexParentReleasesRunWorkspace(t *testing.T) {
	executable, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	var parents CodexParents
	defer parents.Close()
	open := func(stateDir, workspace, previous string) *codexParent {
		t.Helper()
		binding, err := NativeBinding(host.Codex, settings.Values{Native: map[string]string{"codexExecutable": executable, "codexHome": stateDir, "codexConfigRoot": stateDir}})
		if err != nil {
			t.Fatal(err)
		}
		jsondoc.Object(binding["environment"])["FORMAL_GATES_CODEX_PROFILE_PEER"] = filepath.Join(stateDir, "peer.jsonl")
		p, err := parents.connect(t.Context(), workspace, stateDir, previous, binding, "profile-model", "low")
		if err != nil {
			t.Fatal(err)
		}
		return p
	}
	stateDir, workspace := t.TempDir(), t.TempDir()
	current := func() *codexParent {
		parents.mu.Lock()
		defer parents.mu.Unlock()
		return parents.runs[stateDir]
	}
	parent := open(stateDir, workspace, "")
	signed, err := jsondoc.Decode(mustJSON(t, parent.runtime))
	if err != nil {
		t.Fatal(err)
	}
	binding := jsondoc.Object(signed)
	if live, err := parents.connect(t.Context(), workspace, stateDir, parent.id, binding, "profile-model", "low"); err != nil || live != parent {
		t.Fatal("re-reading the signed executable proof displaced the live parent", err)
	}
	jsondoc.Object(binding["environment"])["CODEX_HOME"] = t.TempDir()
	if _, err := parents.connect(t.Context(), workspace, stateDir, parent.id, binding, "profile-model", "low"); err == nil {
		t.Fatal("the live parent accepted a different configuration directory")
	}
	other := open(t.TempDir(), t.TempDir(), "")
	if other.id == parent.id {
		t.Fatalf("independent runs share parent thread %q", parent.id)
	}
	if runtime.GOOS == "windows" && os.Remove(workspace) == nil {
		t.Fatal("the live peer did not hold its working directory")
	}
	func() {
		parent.replies.Add(1)
		defer parent.replies.Done()
		released := make(chan struct{})
		go func() {
			parents.Release(stateDir)
			close(released)
		}()
		select {
		case <-released:
			if current() != parent {
				t.Fatal("cleanup lost the parent before its outstanding reply finished")
			}
		case <-time.After(10 * time.Second):
			t.Fatal("cleanup waited for a worker reply in its own window")
		}
	}()
	parents.Release(stateDir)
	if err := os.Remove(workspace); err != nil {
		t.Fatal("workspace still in use at cleanup", err)
	}
	if parent.ctx.Err() == nil || other.ctx.Err() != nil || parents.closed {
		t.Fatal("cleanup did not release only the owning run")
	}
	<-parent.done
	deadline := time.Now().Add(time.Second)
	for current() != nil {
		if time.Now().After(deadline) {
			t.Fatal("released connection retained after shutdown")
		}
		time.Sleep(time.Millisecond)
	}
	reconnect := func(old *codexParent, previous string) *codexParent {
		t.Helper()
		p := open(stateDir, t.TempDir(), previous)
		wire := readTestFileBytes(t, filepath.Join(stateDir, "peer.jsonl"))
		if p == old || p.id != old.id || current() != p || !bytes.Contains(wire, []byte(`"method":"thread/resume"`)) {
			t.Fatalf("reconnection did not resume the original parent: %s", wire)
		}
		return p
	}
	resumed := reconnect(parent, parent.id)
	resumed.client.close()
	<-resumed.done
	if current() != resumed {
		t.Fatal("transport interruption discarded the original parent")
	}
	reconnected := reconnect(resumed, "")
	parents.Release(stateDir)
	reconnected = reconnect(reconnected, reconnected.id)
	parents.Release(stateDir)
	parents.Close()
	for _, p := range []*codexParent{other, reconnected} {
		select {
		case <-p.done:
		default:
			t.Fatal("shutdown returned before all connections finished")
		}
	}
}

func TestCodexParentObservesStartRecordedDuringHandoff(t *testing.T) {
	op, runtime := issuedCodexParentOperation(t)
	op.Kind, op.StartDelivery = workflow.ExecutionStart, 37
	turn := "active"
	path := creationRollout(t, op.Workspace, op.Parent, creationIdentity(op.Parent, "", "")+codexWorkerTurn(op, turn))
	client := newNativeInteractionClient(op.Directory)
	client.stdin = immediateReplyWriter{write: func(body []byte) (int, error) {
		t.Fatalf("duplicate native request %s", body)
		return 0, nil
	}}
	p := &codexParent{id: op.Parent, transcript: path, runtime: runtime, client: client, ctx: t.Context(), tasks: make(chan *codexDispatch), check: checkIssuedOperation(op), opened: openedConnection()}
	parents := CodexParents{runs: map[string]*codexParent{filepath.Join(op.Workspace, op.Ref.RunID): p}}
	for attempt := range 2 {
		done := make(chan error, 1)
		go func() {
			_, err := parents.Perform(t.Context(), op)
			done <- err
		}()
		task := receiveParentDispatch(t, p)
		if attempt == 0 {
			record := map[string]any{"threadId": p.id, "turn": map[string]any{"id": turn, "status": "inProgress"},
				"operation": op.Kind, "requestDigest": op.RequestDigest, "startDelivery": op.StartDelivery, "transcript": path}
			if err := writeAtomicJSON(filepath.Join(op.Directory, "native-parent-"+turn+".json"), record); err != nil {
				t.Fatal(err)
			}
		}
		p.run(task)
		if err := <-done; !errors.Is(err, host.ErrInvocationPending) {
			t.Fatal("an existing launch was not kept pending", err)
		}
	}
}

func TestCodexParentClassifiesMissingStopReceipt(t *testing.T) {
	for _, stage := range []string{"queued", "revoked", "loaded"} {
		t.Run(stage, func(t *testing.T) {
			op, runtime := issuedCodexParentOperation(t)
			op.Kind, op.ControlRequestID, op.StopDelivery = workflow.ExecutionStop, "cancel", 7
			child := host.Invocation{Provider: op.Provider, Parent: op.Parent, Session: creationChild, AgentPath: "/root/" + op.Locator}
			op.Reference = workflow.NativeHandle{Provider: op.Provider, Payload: mustJSON(t, child)}
			const turn = "stop-turn"
			client := newNativeInteractionClient(op.Directory)
			client.messages = newNativeQueue()
			p := &codexParent{id: op.Parent, runtime: runtime, client: client, ctx: t.Context(), tasks: make(chan *codexDispatch), opened: openedConnection(),
				transcript: creationRollout(t, op.Workspace, op.Parent, parentCellRollout(turn, codexDispatchCell))}
			parents := CodexParents{runs: map[string]*codexParent{filepath.Join(op.Workspace, op.Ref.RunID): p}}
			var wire bytes.Buffer
			client.stdin = immediateReplyWriter{write: wire.Write}
			client.hooks = nativeHooks{respond: p.respond, deferReverse: p.routeWorker}
			p.check = func(root string, issued workflow.ExecutionOperation) error {
				if stage == "revoked" && p.current != nil {
					return errors.New("operation withdrawn")
				}
				return checkIssuedOperation(op)(root, issued)
			}
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			if stage == "queued" {
				cancel()
			}
			got := make(chan workflow.ExecutionObservation, 2)
			done := make(chan error, 1)
			go func() {
				done <- parents.Deliver(ctx, op, func(fact workflow.ExecutionObservation) error {
					got <- fact
					return nil
				})
			}()
			if stage != "queued" {
				task := receiveParentDispatch(t, p)
				client.messages.put(map[string]any{"id": "native-1", "result": map[string]any{"turn": map[string]any{"id": turn, "status": "inProgress"}}})
				client.messages.put(map[string]any{"id": "load", "method": "item/tool/call", "params": map[string]any{
					"threadId": p.id, "turnId": turn, "callId": "exec-load", "namespace": "gates", "tool": "dispatch", "arguments": map[string]any{},
				}})
				client.messages.put(map[string]any{"method": "turn/completed", "params": map[string]any{"threadId": p.id, "turn": map[string]any{"id": turn, "status": "completed"}}})
				p.run(task)
				if task.loaded != (stage == "loaded") || stage == "revoked" && !strings.Contains(wire.String(), "operation withdrawn") {
					t.Fatal("dispatch did not use the current grant", wire.String())
				}
			}
			if err := <-done; err != nil || len(got) != 1 {
				t.Fatal("missing original transport failure", err)
			}
			fact := <-got
			var failure executionOperationFailure
			raw, err := os.ReadFile(fact.Source)
			if err != nil || json.Unmarshal(raw, &failure) != nil || failure.Error == "" || failure.StopDelivery != op.StopDelivery ||
				fact.Kind != workflow.ExecutionOperationError || fact.Operation != op.Kind || fact.StopNotSent != (stage != "loaded") ||
				failure.StopNotSent != fact.StopNotSent || fact.ControlRequestID != op.ControlRequestID || fact.Ref != op.Ref {
				t.Fatal("incorrect stop evidence", fact, string(raw), err)
			}
		})
	}
}

func TestCodexParentSettlesDeliveryBeforeTurnEnds(t *testing.T) {
	for _, kind := range []workflow.ExecutionOperationKind{workflow.ExecutionSend, workflow.ExecutionStop} {
		for _, scenario := range []string{"observer left", "observer attached", "acceptance failed", "connection closed"} {
			detach := scenario == "observer left"
			name := string(kind) + "/" + scenario
			t.Run(name, func(t *testing.T) {
				op, runtime := issuedCodexParentOperation(t)
				op.Kind = kind
				const turn = "parent-turn"
				child := host.Invocation{Provider: op.Provider, Session: creationChild, Parent: op.Parent, AgentPath: "/root/" + op.Locator}
				child.Transcript = creationRollout(t, op.Workspace, child.Session, creationIdentity(child.Session, op.Parent, child.AgentPath)+codexWorkerTurn(op, "child"))
				op.Reference = workflow.NativeHandle{Provider: op.Provider, Payload: mustJSON(t, child)}
				receipt := workflow.ExecutionObservation{Ref: op.Ref, RequestDigest: op.RequestDigest}
				if kind == workflow.ExecutionSend {
					op.MessageID, op.Message = "original-message", "supplement"
					receipt.Kind, receipt.MessageID = workflow.ExecutionMessageAccepted, op.MessageID
					receipt.Source = `{"method":"send_message","arguments":{"target":"/root/worker","message":"supplement"},"returned":true,"result":"","messageId":"original-message"}`
				} else {
					op.StopDelivery, op.ControlRequestID = 9, "stop"
					receipt.Kind, receipt.StopDelivery, receipt.ControlRequestID = workflow.ExecutionStopAccepted, op.StopDelivery, op.ControlRequestID
					receipt.Source = `{"method":"interrupt_agent","arguments":{"target":"/root/worker"},"returned":true,"result":{"previous_status":"running"},"controlRequestId":"stop","stopDelivery":9}`
				}
				client := newNativeInteractionClient(op.Directory)
				client.messages = newNativeQueue()
				client.closeOnce.Do(func() {})
				p := &codexParent{id: op.Parent, transcript: creationRollout(t, op.Workspace, op.Parent, parentCellRollout(turn, codexDispatchCell)),
					runtime: runtime, client: client, check: checkIssuedOperation(op), tasks: make(chan *codexDispatch), done: make(chan struct{}), opened: openedConnection()}
				p.ctx, p.cancel = context.WithCancelCause(t.Context())
				parents := CodexParents{runs: map[string]*codexParent{filepath.Join(op.Workspace, op.Ref.RunID): p}}
				client.hooks = nativeHooks{respond: p.respond, deferReverse: p.routeWorker}
				frames := make(chan string, 5)
				client.stdin = immediateReplyWriter{write: func(frame []byte) (int, error) {
					frames <- string(frame)
					return len(frame), nil
				}}
				go p.serve(func() {})
				defer func() {
					p.cancel(nil)
					client.messages.put(client.closureMessage(client.hooks.closedMessageOr()))
					<-p.done
				}()
				ctx, cancel := context.WithCancel(t.Context())
				defer cancel()
				var acceptErr error
				if scenario == "acceptance failed" {
					acceptErr = errors.New("application rejected the receipt")
				}
				accepted := make(chan workflow.ExecutionObservation, 2)
				done := make(chan error, 1)
				go func() {
					done <- parents.Deliver(ctx, op, func(fact workflow.ExecutionObservation) error {
						accepted <- fact
						return acceptErr
					})
				}()
				next := func() any {
					t.Helper()
					select {
					case frame := <-frames:
						return decodeTestJSON(t, frame)
					case <-time.After(3 * time.Second):
						t.Fatal("missing native frame")
					}
					return nil
				}
				request := next()
				if jsondoc.Get(request, "method") != "turn/start" || jsondoc.Get(jsondoc.Get(request, "params"), "threadId") != op.Parent {
					t.Fatal(request)
				}
				client.messages.put(map[string]any{"id": jsondoc.Get(request, "id"), "result": map[string]any{"turn": map[string]any{"id": turn, "status": "inProgress"}}})
				call := func(id string, args map[string]any, ok bool) string {
					t.Helper()
					client.messages.put(map[string]any{"id": id, "method": "item/tool/call", "params": map[string]any{
						"threadId": p.id, "turnId": turn, "callId": "exec-" + id, "namespace": "gates", "tool": "dispatch", "arguments": args,
					}})
					frame := next()
					if jsondoc.Get(frame, "id") != id || jsondoc.Get(jsondoc.Get(frame, "result"), "success") != ok {
						t.Fatal(frame)
					}
					return jsondoc.Text(jsondoc.Get(jsondoc.List(jsondoc.Get(jsondoc.Get(frame, "result"), "contentItems"))[0], "text"))
				}
				script := call("load", map[string]any{}, true)
				line, _, _ := strings.Cut(script, "\n")
				input := decodeTestJSON(t, strings.TrimPrefix(line, "const input = "))
				expected := map[string]any{"execution": op.Ref, "operation": op.Kind, "requestDigest": op.RequestDigest,
					"reference": map[string]any{"payload": map[string]string{"agentPath": child.AgentPath}}}
				if op.Kind == workflow.ExecutionStop {
					expected["controlRequestId"], expected["stopDelivery"] = op.ControlRequestID, op.StopDelivery
				} else {
					expected["messageId"], expected["message"] = op.MessageID, op.Message
				}
				if jsondoc.Get(input, "sourceTool") != "gates__dispatch" || !hostEvidenceEqual(jsondoc.Get(input, "operation"), expected) {
					t.Fatal("incorrect parent projection", line)
				}
				if detach {
					cancel()
					if err := <-done; !errors.Is(err, context.Canceled) {
						t.Fatal(err)
					}
				}
				wrong := receipt
				wrong.Ref.ExecutionID = "unrelated"
				call("wrong", map[string]any{"receipt": string(mustJSON(t, wrong))}, false)
				args := map[string]any{"receipt": string(mustJSON(t, receipt))}
				call("ack", args, acceptErr == nil)
				if len(accepted) != 1 {
					t.Fatal("tool succeeded before application acceptance")
				}
				fact := <-accepted
				body, err := os.ReadFile(fact.Source)
				if err != nil || string(body) != receipt.Source || fact.EventID == "" || fact.Kind != receipt.Kind || fact.MessageID != op.MessageID || fact.StopDelivery != op.StopDelivery || fact.Ref != op.Ref || !hostEvidenceEqual(fact.Reference, op.Reference) {
					t.Fatal("delivery lost its original operation", fact, string(body), err)
				}
				var recovered workflow.ExecutionObservation
				if kind == workflow.ExecutionSend {
					recovered, err = VerifyExecutionObservation(op, workflow.ExecutionObservation{}, host.Call{}, ExecutionServices{})
				} else {
					cold := CodexParents{closed: true}
					observe := op
					observe.Kind = workflow.ExecutionObserve
					recovered, err = cold.Perform(t.Context(), observe)
				}
				if err != nil || recovered.EventID != fact.EventID || recovered.Source != fact.Source || recovered.Kind != fact.Kind {
					t.Fatal("recovery lost the receipt while the parent was active", recovered, err)
				}
				if !detach {
					if err := <-done; !errors.Is(err, acceptErr) {
						t.Fatal(err)
					}
					cancel()
				}
				call("again", args, false)
				if scenario != "connection closed" {
					client.messages.put(map[string]any{"method": "turn/completed", "params": map[string]any{"threadId": p.id, "turn": map[string]any{"id": turn, "status": "failed"}}})
				}
				client.messages.put(client.closureMessage(client.hooks.closedMessageOr()))
				<-p.done
				if len(accepted) != 0 || !errors.Is(context.Cause(p.ctx), errNativeOutputClosed) {
					t.Fatal("duplicate acceptance or lost stream closure")
				}
			})
		}
	}
}

// The parent model may end its turn without calling any tool. That start never
// ran, so the program issues it again in the same parent session.
func TestCodexParentReissuesAStartItsTurnNeverRan(t *testing.T) {
	for _, scenario := range []string{"reissued live", "recovered later", "exhausted", "stopped"} {
		t.Run(scenario, func(t *testing.T) {
			op, runtime := issuedCodexParentOperation(t)
			op.Kind, op.StartDelivery = workflow.ExecutionStart, 42
			body := creationIdentity(op.Parent, "", "")
			path := creationRollout(t, op.Workspace, op.Parent, body)
			decline := func(turn string) {
				body += creationRecord("event_msg", map[string]string{"type": "task_started", "turn_id": turn}) +
					creationRecord("turn_context", map[string]string{"turn_id": turn, "model": op.Choice.Model, "effort": op.Choice.ReasoningEffort, "cwd": op.Workspace}) +
					creationRecord("event_msg", map[string]string{"type": "task_complete", "turn_id": turn})
				creationRollout(t, op.Workspace, op.Parent, body)
			}
			client := newNativeInteractionClient(op.Directory)
			client.messages = newNativeQueue()
			p := &codexParent{id: op.Parent, check: checkIssuedOperation(op), transcript: path, client: client, runtime: runtime, ctx: t.Context(), tasks: make(chan *codexDispatch), opened: openedConnection()}
			var starts int
			client.stdin = immediateReplyWriter{write: func(frame []byte) (int, error) {
				if jsondoc.Get(decodeTestJSON(t, string(frame)), "method") != "turn/start" {
					t.Errorf("a finished turn needs no further confirmation: %s", frame)
				}
				starts++
				turn := fmt.Sprintf("turn-%d", starts)
				launched := scenario == "reissued live" && starts == 2
				if launched {
					turn = "parent-turn"
				}
				client.messages.put(map[string]any{"id": fmt.Sprintf("native-%d", starts), "result": map[string]any{"turn": map[string]any{"id": turn, "status": "inProgress"}}})
				if launched {
					body += creationRecord("event_msg", map[string]string{"type": "task_started", "turn_id": turn}) +
						parentCellCall(turn, codexDispatchCell, "original-call") + creationActivity(op.Parent, "/root/"+op.Locator, creationChild)
					creationRollout(t, op.Workspace, op.Parent, body)
					creationRollout(t, op.Workspace, creationChild, creationIdentity(creationChild, op.Parent, "/root/"+op.Locator))
					if err := p.current.finish(p, workflow.ExecutionObservation{}, nil); err != nil {
						t.Error(err)
					}
				} else {
					decline(turn)
				}
				client.messages.put(map[string]any{"method": "turn/completed", "params": map[string]any{
					"threadId": op.Parent, "turn": map[string]any{"id": turn, "status": "completed"},
				}})
				return len(frame), nil
			}}
			if scenario == "recovered later" || scenario == "stopped" {
				decline("original")
				if err := writeAtomicJSON(filepath.Join(op.Directory, "native-parent-original.json"), map[string]any{
					"threadId": op.Parent, "turn": map[string]string{"id": "original", "status": "inProgress"},
					"operation": op.Kind, "requestDigest": op.RequestDigest, "transcript": path, "startDelivery": op.StartDelivery,
				}); err != nil {
					t.Fatal(err)
				}
				op.Kind = workflow.ExecutionObserve
			}
			if scenario == "stopped" {
				op.ControlRequestID = "stop:" + op.Ref.ExecutionID + ":43"
			}
			task := &codexDispatch{operation: op, prompt: "Resume the original worker duty.", done: make(chan error, 1)}
			task.descriptor, _ = host.Lookup(host.Codex)
			p.run(task)
			if err := <-task.done; err != nil {
				t.Fatal(err)
			}
			want := map[string]int{"reissued live": 2, "recovered later": 2, "exhausted": 3, "stopped": 0}[scenario]
			if starts != want {
				t.Fatalf("%d parent turns, want %d", starts, want)
			}
			if scenario == "reissued live" {
				if task.fact.Kind != workflow.ExecutionStarted || task.fact.Reference.Empty() {
					t.Fatal("the reissued start lost its child", task.fact.Kind, task.fact.Reason)
				}
				return
			}
			if !task.fact.StartBlocked() || task.fact.StartDelivery != op.StartDelivery || !task.fact.Reference.Empty() || !strings.Contains(task.fact.Reason, "without running the issued operation") {
				t.Fatal("the unexecuted start was not returned for the user's decision", task.fact.Kind, task.fact.Reason)
			}
		})
	}
}
