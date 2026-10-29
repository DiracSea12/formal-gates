package facade

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"formal-gates/internal/harness"
	"formal-gates/internal/host"
)

func writeCodexController(t *testing.T, f *Facade, session, turn string) (string, json.RawMessage) {
	t.Helper()
	run, err := f.Show()
	if err != nil {
		t.Fatal(err)
	}
	home := run.Settings.Values.Native["codexConfigRoot"]
	path := filepath.Join(home, "sessions", "2026", "10", "25", "rollout-controller-"+session+".jsonl")
	if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
		t.Fatal(err)
	}
	meta, _ := json.Marshal(map[string]any{"type": "session_meta", "payload": map[string]any{"id": session, "source": "vscode"}})
	if err := os.WriteFile(path, append(meta, '\n'), 0600); err != nil {
		t.Fatal(err)
	}
	appendHostWorkerRecord(t, path, "event_msg", map[string]any{"type": "task_started", "turn_id": turn})
	appendHostWorkerRecord(t, path, "turn_context", map[string]any{"turn_id": turn, "model": "controller-model", "effort": "high"})
	appendHostWorkerRecord(t, path, "response_item", map[string]any{"type": "custom_tool_call", "id": "controller-item", "call_id": "controller-cell", "name": "exec", "input": "original driver cell", "internal_chat_message_metadata_passthrough": map[string]any{"turn_id": turn}})
	metadata, _ := json.Marshal(map[string]any{"itemId": "controller-item", "callId": "controller-nested-call", "x-codex-turn-metadata": map[string]string{"thread_id": session, "turn_id": turn}})
	return path, metadata
}

func TestUnclaimedHostWorkerUsesCurrentConversation(t *testing.T) {
	requireEndToEnd(t)
	const original = "11111111-1111-4111-8111-111111111111"
	const current = "22222222-2222-4222-8222-222222222222"
	const turn = "33333333-3333-4333-8333-333333333333"
	const child = "44444444-4444-4444-8444-444444444444"
	f, root, material := hostWorkerFacade(t, original)
	parentPath, metadata := writeCodexController(t, f, current, turn)
	_, originalMetadata := writeCodexController(t, f, original, "original-turn")
	statePath := filepath.Join(root, EngineNamespace, f.runID, "state.json")
	before, err := os.ReadFile(statePath)
	if err != nil {
		t.Fatal(err)
	}
	for _, invalid := range []json.RawMessage{
		nil,
		bytes.ReplaceAll(metadata, []byte(current), []byte(original)),
		bytes.ReplaceAll(metadata, []byte("controller-item"), []byte("different-item")),
	} {
		if _, err := f.PrepareHostWorker(material, "", current, invalid); err == nil {
			t.Fatal("unverified conversation reserved an original worker")
		}
	}
	directory := WorkerExecutionDirectory(material, "")
	if _, err := os.Stat(filepath.Join(directory, "native-request.json")); !os.IsNotExist(err) {
		t.Fatal("refused controller wrote a native reservation", err)
	}
	reserved, err := f.PrepareHostWorker(material, "", current, metadata)
	if err != nil || reserved.Operation != "start" || reserved.Identity != "" {
		t.Fatalf("current conversation did not reserve the issued worker: operation=%q err=%v", reserved.Operation, err)
	}
	state, err := os.ReadFile(statePath)
	if err != nil || !bytes.Equal(before, state) {
		t.Fatal("dispatch reservation changed the original owner or run state", err)
	}
	requestBytes, err := os.ReadFile(filepath.Join(directory, "native-request.json"))
	if err != nil {
		t.Fatal(err)
	}
	var saved struct {
		Controller host.Invocation `json:"controller"`
		Host       host.Invocation `json:"host"`
	}
	if err := json.Unmarshal(requestBytes, &saved); err != nil || saved.Controller.Session != current || saved.Controller.Turn != turn || saved.Host.Parent != current {
		t.Fatal("reservation did not retain the actual current controller", saved, err)
	}
	reopened, err := Open(root, f.runID)
	if err != nil {
		t.Fatal(err)
	}
	repeated, err := reopened.PrepareHostWorker(material, "", current, metadata)
	if err != nil || repeated.Operation != "" {
		t.Fatalf("reentry created a second native dispatch: operation=%q err=%v", repeated.Operation, err)
	}
	if _, err := reopened.PrepareHostWorker(material, "", original, originalMetadata); err == nil || !strings.Contains(err.Error(), "outcome is unknown") {
		t.Fatal("another conversation replaced an unresolved reservation", err)
	}
	if after, err := os.ReadFile(filepath.Join(directory, "native-request.json")); err != nil || !bytes.Equal(requestBytes, after) {
		t.Fatal("reentry changed the original reservation", err)
	}
	run, err := reopened.Show()
	if err != nil {
		t.Fatal(err)
	}
	nativeHome := run.Settings.Values.Native["codexConfigRoot"]
	childPath := writeHostWorkerRollout(t, nativeHome, child, current, "child-turn", "worker-model", "high")
	body, err := os.ReadFile(childPath)
	if err != nil {
		t.Fatal(err)
	}
	body = bytes.ReplaceAll(body, []byte("/root/original-worker"), []byte("/root/"+HostWorkerTaskName(material)))
	if err := os.WriteFile(childPath, body, 0600); err != nil {
		t.Fatal(err)
	}
	appendHostWorkerTask(t, childPath, "child-turn", "/root/"+HostWorkerTaskName(material), HostWorkerDispatchPrompt(material, ""))
	appendHostWorkerRecord(t, parentPath, "event_msg", map[string]any{"type": "item_completed", "thread_id": current, "turn_id": turn, "item": map[string]any{"type": "SubAgentActivity", "agent_thread_id": child, "agent_path": "/root/" + HostWorkerTaskName(material)}})
	if _, err := reopened.ClaimHostWorker(material, "", child, nativeHome, "child-turn"); err != nil {
		t.Fatal("actual child could not claim its original material", err)
	}
	bound, err := reopened.ProjectHostWorker(material, "")
	if err != nil || bound.Identity != child || bound.State != "running" {
		t.Fatalf("actual child was not observed under its current controller: identity=%q state=%q err=%v", bound.Identity, bound.State, err)
	}
	observed, err := reopened.PrepareHostWorker(material, "", original, originalMetadata)
	if err != nil || observed.Operation != "" || observed.Identity != child {
		t.Fatalf("another conversation could not observe the original child: operation=%q identity=%q err=%v", observed.Operation, observed.Identity, err)
	}
	ownerCost, err := reopened.engine.Load()
	if err != nil || ownerCost.State.Cost == nil || ownerCost.State.Cost.Owner == nil || ownerCost.State.Cost.Owner.Source != "unavailable" || ownerCost.State.Cost.Owner.UnmeteredSession != "" {
		t.Fatal("original owner was recorded as an additional controller despite the original reservation evidence", err)
	}
	if additional, err := reopened.unmeteredController(); err != nil || !additional {
		t.Fatal("the verified reservation controller was not retained as an additional source", err)
	}
	if _, err := harness.InvokeHostWorkerTool(directory, "submit", child, json.RawMessage(`{"findings":[]}`), harness.ExecutionServices{Admit: AdmitExecution}); err != nil {
		t.Fatal(err)
	}
	appendHostWorkerRecord(t, childPath, "event_msg", map[string]any{"type": "task_complete", "turn_id": "child-turn"})
	completed, err := reopened.ProjectHostWorker(material, "")
	if err != nil || completed.State != "completed" {
		t.Fatalf("original native completion was not observed: state=%q err=%v", completed.State, err)
	}
	source, err := harness.HostWorkerResultSource(directory)
	if err != nil {
		t.Fatal(err)
	}
	for range 2 {
		accepted, _, err := reopened.SubmitWorkerResult(WorkerResultEventID(material, ""), material, directory, source, harness.NativeWorkerResultEvidence)
		if err != nil || accepted.Status != "ACCEPTED" {
			t.Fatal("native result did not follow the original acceptance path", err)
		}
	}
}

func TestReservedSpawnObservesOriginalChildFromAnotherConversation(t *testing.T) {
	requireEndToEnd(t)
	const original = "11111111-1111-4111-8111-111111111111"
	const child = "44444444-4444-4444-8444-444444444444"
	parents := []string{"22222222-2222-4222-8222-222222222222", "33333333-3333-4333-8333-333333333333"}
	f, root, material := hostWorkerFacade(t, original)
	parentPath, originalMetadata := writeCodexController(t, f, original, "original-turn")
	metadata := make([]json.RawMessage, len(parents))
	for index, parent := range parents {
		_, metadata[index] = writeCodexController(t, f, parent, "current-turn")
	}
	reserved, err := f.PrepareHostWorker(material, "", original, originalMetadata)
	if err != nil || reserved.Operation != "start" || reserved.Identity != "" {
		t.Fatal("original parent did not reserve the first native spawn", err)
	}
	requestPath := filepath.Join(reserved.Directory, "native-request.json")
	before, err := os.ReadFile(requestPath)
	if err != nil {
		t.Fatal(err)
	}
	for _, withParentActivity := range []bool{false, true} {
		if withParentActivity {
			appendHostWorkerRecord(t, parentPath, "event_msg", map[string]any{"type": "item_completed", "thread_id": original, "turn_id": "original-turn", "item": map[string]any{"type": "SubAgentActivity", "agent_thread_id": child, "agent_path": "/root/" + HostWorkerTaskName(material)}})
		}
		if _, err := f.PrepareHostWorker(material, "", parents[0], metadata[0]); err == nil || !strings.Contains(err.Error(), "original native dispatch outcome is unknown") {
			t.Fatal("incomplete native source was treated as an observed child", err)
		}
		if actual, err := os.ReadFile(requestPath); err != nil || !bytes.Equal(actual, before) {
			t.Fatal("incomplete native observation rewrote the reservation", err)
		}
	}
	run, err := f.Show()
	if err != nil {
		t.Fatal(err)
	}
	nativeHome := run.Settings.Values.Native["codexConfigRoot"]
	childPath := writeHostWorkerRollout(t, nativeHome, child, original, "native-child-turn", "worker-model", "high")
	body, err := os.ReadFile(childPath)
	if err != nil {
		t.Fatal(err)
	}
	body = bytes.ReplaceAll(body, []byte("/root/original-worker"), []byte("/root/"+HostWorkerTaskName(material)))
	if err := os.WriteFile(childPath, body, 0600); err != nil {
		t.Fatal(err)
	}
	appendHostWorkerTask(t, childPath, "native-child-turn", "/root/"+HostWorkerTaskName(material), "A different original task", "unrelated-input")
	if _, err := f.PrepareHostWorker(material, "", parents[0], metadata[0]); err == nil || !strings.Contains(err.Error(), "original native dispatch outcome is unknown") {
		t.Fatal("a different native task was mistaken for the reserved spawn", err)
	}
	if actual, err := os.ReadFile(requestPath); err != nil || !bytes.Equal(actual, before) {
		t.Fatal("unrelated native task rewrote the original reservation", err)
	}
	appendHostWorkerTask(t, childPath, "native-child-turn", "/root/"+HostWorkerTaskName(material), HostWorkerDispatchPrompt(material, ""))
	statePath := filepath.Join(root, EngineNamespace, f.runID, "state.json")
	stateBefore, err := os.ReadFile(statePath)
	if err != nil {
		t.Fatal(err)
	}
	for name, source := range map[string][]json.RawMessage{
		"absent":         nil,
		"null":           {json.RawMessage("null")},
		"malformed":      {json.RawMessage("{")},
		"wrong session":  {bytes.ReplaceAll(metadata[0], []byte(parents[0]), []byte(parents[1]))},
		"wrong turn":     {bytes.ReplaceAll(metadata[0], []byte("current-turn"), []byte("different-turn"))},
		"wrong item":     {bytes.ReplaceAll(metadata[0], []byte("controller-item"), []byte("different-item"))},
		"missing call":   {bytes.ReplaceAll(metadata[0], []byte("controller-nested-call"), nil)},
		"extra metadata": {metadata[0], metadata[0]},
	} {
		if _, err := f.PrepareHostWorker(material, "", parents[0], source...); err == nil || !strings.Contains(err.Error(), "HOST_SUBAGENT_UNAVAILABLE") {
			t.Fatal("unverified controller could observe an unbound child", name, err)
		}
		if actual, err := os.ReadFile(requestPath); err != nil || !bytes.Equal(actual, before) {
			t.Fatal("rejected controller bound the original child", name, err)
		}
		if actual, err := os.ReadFile(statePath); err != nil || !bytes.Equal(actual, stateBefore) {
			t.Fatal("rejected controller changed workflow or cost state", name, err)
		}
	}
	reopened, err := Open(root, f.runID)
	if err != nil {
		t.Fatal(err)
	}
	var wg sync.WaitGroup
	results := make([]HostWorkerProjection, len(parents))
	errors := make([]error, len(parents))
	for index := range parents {
		wg.Add(1)
		go func(index int) {
			defer wg.Done()
			results[index], errors[index] = reopened.PrepareHostWorker(material, "", parents[index], metadata[index])
		}(index)
	}
	wg.Wait()
	for index := range parents {
		if errors[index] != nil || results[index].Operation != "" || results[index].Identity != child {
			t.Fatalf("foreign observation did not retain the actual child: %+v %v", results[index], errors[index])
		}
	}
	boundRequest, err := os.ReadFile(requestPath)
	if err != nil {
		t.Fatal(err)
	}
	boundState, err := os.ReadFile(statePath)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := reopened.PrepareHostWorker(material, "", parents[0]); err == nil || !strings.Contains(err.Error(), "HOST_SUBAGENT_UNAVAILABLE") {
		t.Fatal("unverified controller observed an already bound child", err)
	}
	if actual, err := os.ReadFile(requestPath); err != nil || !bytes.Equal(actual, boundRequest) {
		t.Fatal("rejected bound observation changed its reservation", err)
	}
	if actual, err := os.ReadFile(statePath); err != nil || !bytes.Equal(actual, boundState) {
		t.Fatal("rejected bound observation changed workflow or cost state", err)
	}
	projection, err := reopened.ProjectHostWorker(material, "")
	if err != nil || projection.Identity != child || projection.State != "running" {
		t.Fatal("recovery did not observe the actual original child", projection, err)
	}
	appendHostWorkerRecord(t, childPath, "event_msg", map[string]any{"type": "task_complete", "turn_id": "native-child-turn"})
	reopened, err = Open(root, f.runID)
	if err != nil {
		t.Fatal(err)
	}
	projection, err = reopened.ProjectHostWorker(material, "")
	if err != nil || projection.Identity != child || projection.State != "completed" {
		t.Fatal("reopen lost the original completed child", projection, err)
	}
}

func TestInterruptedControllerKeepsUnknownReservationUntilNativeEvidence(t *testing.T) {
	requireEndToEnd(t)
	const parent = "11111111-1111-4111-8111-111111111111"
	const child = "22222222-2222-4222-8222-222222222222"
	f, root, material := hostWorkerFacade(t, parent)
	parentPath, metadata := writeCodexController(t, f, parent, "original-turn")
	reserved, err := f.PrepareHostWorker(material, "", parent, metadata)
	if err != nil || reserved.Operation != "start" {
		t.Fatal("actual controller did not reserve the original worker", err)
	}
	requestPath := filepath.Join(reserved.Directory, "native-request.json")
	before, err := os.ReadFile(requestPath)
	if err != nil {
		t.Fatal(err)
	}
	if projected, err := f.ProjectHostWorker(material, ""); err != nil || projected.State != "pending" {
		t.Fatal("running controller was treated as interrupted", projected, err)
	}
	appendHostWorkerRecord(t, parentPath, "event_msg", map[string]any{"type": "turn_aborted", "turn_id": "original-turn", "reason": "interrupted"})
	for range 2 {
		f, err = Open(root, f.runID)
		if err != nil {
			t.Fatal(err)
		}
		projected, err := f.ProjectHostWorker(material, "")
		if err == nil || !strings.Contains(err.Error(), "HOST_DISPATCH_OUTCOME_UNKNOWN") || projected.State != "pending" {
			t.Fatal("interrupted original controller appeared as an ordinary wait", projected.State, err)
		}
		after, err := os.ReadFile(requestPath)
		if err != nil || !bytes.Equal(before, after) {
			t.Fatal("unknown outcome replaced the original reservation", err)
		}
	}
	run, err := f.Show()
	if err != nil {
		t.Fatal(err)
	}
	nativeHome := run.Settings.Values.Native["codexConfigRoot"]
	childPath := writeHostWorkerRollout(t, nativeHome, child, parent, "child-turn", "worker-model", "high")
	body, err := os.ReadFile(childPath)
	if err != nil {
		t.Fatal(err)
	}
	body = bytes.ReplaceAll(body, []byte("/root/original-worker"), []byte("/root/"+HostWorkerTaskName(material)))
	if err := os.WriteFile(childPath, body, 0600); err != nil {
		t.Fatal(err)
	}
	appendHostWorkerTask(t, childPath, "child-turn", "/root/"+HostWorkerTaskName(material), HostWorkerDispatchPrompt(material, ""))
	appendHostWorkerRecord(t, parentPath, "event_msg", map[string]any{"type": "item_completed", "thread_id": parent, "turn_id": "original-turn", "item": map[string]any{"type": "SubAgentActivity", "agent_thread_id": child, "agent_path": "/root/" + HostWorkerTaskName(material)}})
	projected, err := f.ProjectHostWorker(material, "")
	if err != nil || projected.Identity != child || projected.State != "running" {
		t.Fatal("late original native input was not observed", projected.State, err)
	}
}

func TestHostWorkerDispatchErrorUsesActualConversation(t *testing.T) {
	requireEndToEnd(t)
	const original = "11111111-1111-4111-8111-111111111111"
	const current = "22222222-2222-4222-8222-222222222222"
	f, root, material := hostWorkerFacade(t, original)
	_, metadata := writeCodexController(t, f, current, "current-turn")
	reserved, err := f.PrepareHostWorker(material, "", current, metadata)
	if err != nil {
		t.Fatal(err)
	}
	input, _ := json.Marshal(map[string]any{"task_name": HostWorkerTaskName(material), "message": HostWorkerDispatchPrompt(material, ""), "fork_turns": "none", "model": "worker-model", "reasoning_effort": "high"})
	report := HostWorkerDispatchError{Material: material, Operation: "spawn_agent", Input: input, Error: "actual native creation error"}
	statePath := filepath.Join(root, EngineNamespace, f.runID, "state.json")
	before, err := os.ReadFile(statePath)
	if err != nil {
		t.Fatal(err)
	}
	if err := f.RecordHostWorkerDispatchError(root, report, bytes.ReplaceAll(metadata, []byte(current), []byte(original))); err == nil {
		t.Fatal("different conversation reported the original controller's dispatch")
	}
	for range 2 {
		if err := f.RecordHostWorkerDispatchError(root, report, metadata); err != nil {
			t.Fatal("actual controller could not retain its dispatch error", err)
		}
	}
	if after, err := os.ReadFile(statePath); err != nil || !bytes.Equal(before, after) {
		t.Fatal("unknown dispatch outcome changed the run", err)
	}
	if _, err := os.Stat(filepath.Join(reserved.Directory, "native-dispatch-error.json")); err != nil {
		t.Fatal("actual dispatch error was not retained", err)
	}
	if _, err := f.ProjectHostWorker(material, ""); err == nil || !strings.Contains(err.Error(), "HOST_DISPATCH_OUTCOME_UNKNOWN") {
		t.Fatal("unknown dispatch outcome was treated as a completed or retryable action", err)
	}
}

func TestCompletedControllerTurnCannotReserveHostWorker(t *testing.T) {
	requireEndToEnd(t)
	const original = "11111111-1111-4111-8111-111111111111"
	const current = "22222222-2222-4222-8222-222222222222"
	f, _, material := hostWorkerFacade(t, original)
	path, metadata := writeCodexController(t, f, current, "current-turn")
	appendHostWorkerRecord(t, path, "event_msg", map[string]any{"type": "task_complete", "turn_id": "current-turn"})
	if _, err := f.PrepareHostWorker(material, "", current, metadata); err == nil || !strings.Contains(err.Error(), "turn is not running") {
		t.Fatal("completed controller turn reserved a new worker", err)
	}
	if _, err := os.Stat(filepath.Join(WorkerExecutionDirectory(material, ""), "native-request.json")); !os.IsNotExist(err) {
		t.Fatal("completed controller turn wrote a reservation", err)
	}
}

func TestConcurrentConversationsReserveOneHostWorker(t *testing.T) {
	requireEndToEnd(t)
	const original = "11111111-1111-4111-8111-111111111111"
	parents := []string{"22222222-2222-4222-8222-222222222222", "33333333-3333-4333-8333-333333333333"}
	f, _, material := hostWorkerFacade(t, original)
	metadata := make([]json.RawMessage, len(parents))
	for index, parent := range parents {
		_, metadata[index] = writeCodexController(t, f, parent, "current-turn")
	}
	var wg sync.WaitGroup
	results := make([]HostWorkerProjection, len(parents))
	errors := make([]error, len(parents))
	for index := range parents {
		wg.Add(1)
		go func(index int) {
			defer wg.Done()
			results[index], errors[index] = f.PrepareHostWorker(material, "", parents[index], metadata[index])
		}(index)
	}
	wg.Wait()
	started, blocked := 0, 0
	for index := range parents {
		if errors[index] == nil && results[index].Operation == "start" {
			started++
		} else if errors[index] != nil && strings.Contains(errors[index].Error(), "outcome is unknown") {
			blocked++
		} else {
			t.Fatalf("concurrent reservation lost its actual outcome: operation=%q err=%v", results[index].Operation, errors[index])
		}
	}
	if started != 1 || blocked != 1 {
		t.Fatal("concurrent conversations issued duplicate workers", started, blocked)
	}
}
