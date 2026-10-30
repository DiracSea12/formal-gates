package facade

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"formal-gates/internal/harness"
	"formal-gates/internal/host"
)

func TestCodexHostWorkerReservationClaimAndManagedResultSurviveReopen(t *testing.T) {
	requireEndToEnd(t)
	previousVerifier := NativeSourceVerifier
	NativeSourceVerifier = harness.NativeResultEvidence
	t.Cleanup(func() { NativeSourceVerifier = previousVerifier })
	const parent = "11111111-1111-4111-8111-111111111111"
	const child = "22222222-2222-4222-8222-222222222222"
	f, root, material := hostWorkerFacade(t, parent)
	run, err := f.Show()
	if err != nil {
		t.Fatal(err)
	}
	nativeHome := run.Settings.Values.Native["codexConfigRoot"]
	directory := filepath.Join(nativeHome, "sessions", "2026", "10", "25")
	if err := os.MkdirAll(directory, 0700); err != nil {
		t.Fatal(err)
	}
	parentPath := filepath.Join(directory, "rollout-original-"+parent+".jsonl")
	parentMeta, _ := json.Marshal(map[string]any{"type": "session_meta", "payload": map[string]any{"id": parent, "source": "cli"}})
	if err := os.WriteFile(parentPath, append(parentMeta, '\n'), 0600); err != nil {
		t.Fatal(err)
	}
	appendHostWorkerRecord(t, parentPath, "event_msg", map[string]any{"type": "task_started", "turn_id": "parent-turn"})
	appendHostWorkerRecord(t, parentPath, "turn_context", map[string]any{"turn_id": "parent-turn", "model": "controller-model", "effort": "high", "cwd": root})
	appendHostWorkerRecord(t, parentPath, "response_item", map[string]any{"type": "custom_tool_call", "id": "actual-parent-item", "call_id": "original-wrapper-call", "name": "exec", "input": "original driver cell", "internal_chat_message_metadata_passthrough": map[string]any{"turn_id": "parent-turn"}})
	prepared, err := f.PrepareHostWorker(material, "", parent, nil)
	if err != nil || prepared.Operation != "start" || prepared.Identity != "" {
		t.Fatal("native start was not reserved once", prepared, err)
	}
	input, _ := json.Marshal(map[string]any{"task_name": HostWorkerTaskName(material), "message": HostWorkerDispatchPrompt(material, ""), "fork_turns": "none", "model": "worker-model", "reasoning_effort": "high"})
	report := HostWorkerDispatchError{Material: material, Operation: "spawn_agent", Input: input, Error: "original native creation error"}
	metadata := json.RawMessage(`{"itemId":"actual-parent-item","callId":"actual-parent-call","x-codex-turn-metadata":{"thread_id":"` + parent + `","turn_id":"parent-turn"}}`)
	stateBeforeError, err := os.ReadFile(filepath.Join(root, EngineNamespace, f.runID, "state.json"))
	if err != nil {
		t.Fatal(err)
	}
	for range 2 {
		if err := f.RecordHostWorkerDispatchError(root, report, metadata); err != nil {
			t.Fatal("original error evidence was not retained", err)
		}
	}
	if stateAfterError, err := os.ReadFile(filepath.Join(root, EngineNamespace, f.runID, "state.json")); err != nil || !bytes.Equal(stateBeforeError, stateAfterError) {
		t.Fatal("unknown native error changed workflow state or budget", err)
	}
	wrong := report
	wrong.AfterTurn = "another-boundary"
	if err := f.RecordHostWorkerDispatchError(root, wrong, metadata); err == nil {
		t.Fatal("error from another original boundary was accepted")
	}
	wrong = report
	wrong.Input = json.RawMessage(`{"task_name":"another-task"}`)
	if err := f.RecordHostWorkerDispatchError(root, wrong, metadata); err == nil {
		t.Fatal("error from a different native input was accepted")
	}
	childMetadata := bytes.ReplaceAll(metadata, []byte(parent), []byte(child))
	if err := f.RecordHostWorkerDispatchError(root, report, childMetadata); err == nil {
		t.Fatal("child reported a controlling parent's error")
	}
	if err := f.RecordHostWorkerDispatchError(root, report, bytes.ReplaceAll(metadata, []byte("actual-parent-item"), []byte("other-item"))); err == nil {
		t.Fatal("error metadata did not identify its original parent item")
	}
	var recorded hostWorkerDispatchErrorEvidence
	errorBody, err := os.ReadFile(filepath.Join(prepared.Directory, "native-dispatch-error.json"))
	if err != nil || json.Unmarshal(errorBody, &recorded) != nil || recorded.Report.Error != report.Error || !bytes.Equal(recorded.Metadata, metadata) {
		t.Fatal("original native error or actual metadata changed", string(errorBody), err)
	}
	before, err := os.ReadFile(filepath.Join(prepared.Directory, "native-request.json"))
	if err != nil {
		t.Fatal(err)
	}
	reopened, err := Open(root, f.runID)
	if err != nil {
		t.Fatal(err)
	}
	repeated, err := reopened.PrepareHostWorker(material, "", parent, nil)
	if err != nil || repeated.Operation != "" {
		t.Fatal("reopen dispatched an unknown original execution", repeated, err)
	}
	if projection, err := reopened.ProjectHostWorker(material, ""); err == nil || !strings.Contains(err.Error(), "HOST_DISPATCH_OUTCOME_UNKNOWN") || !strings.Contains(err.Error(), report.Error) || projection.State != "pending" {
		t.Fatal("unknown creation effect hid its original error or fabricated native facts", projection, err)
	}
	nativeCwd := t.TempDir()
	if err := os.WriteFile(filepath.Join(nativeCwd, "native-only.txt"), []byte("native cwd"), 0600); err != nil {
		t.Fatal(err)
	}
	childPath := writeHostWorkerRollout(t, nativeHome, child, parent, "child-turn", "worker-model", "high")
	childBody, err := os.ReadFile(childPath)
	if err != nil {
		t.Fatal(err)
	}
	childBody = bytes.ReplaceAll(childBody, []byte("/root/original-worker"), []byte("/root/"+HostWorkerTaskName(material)))
	if err := os.WriteFile(childPath, childBody, 0600); err != nil {
		t.Fatal(err)
	}
	appendHostWorkerTask(t, childPath, "child-turn", "/root/"+HostWorkerTaskName(material), HostWorkerDispatchPrompt(material, ""))
	appendHostWorkerRecord(t, childPath, "turn_context", map[string]any{"turn_id": "child-turn", "model": "worker-model", "effort": "high", "cwd": nativeCwd})
	appendHostWorkerRecord(t, parentPath, "event_msg", map[string]any{"type": "item_completed", "thread_id": parent, "turn_id": "parent-turn", "item": map[string]any{"type": "SubAgentActivity", "agent_thread_id": child, "agent_path": "/root/" + HostWorkerTaskName(material)}})
	validSource, err := os.ReadFile(childPath)
	if err != nil {
		t.Fatal(err)
	}
	wrongModel := bytes.ReplaceAll(validSource, []byte("worker-model"), []byte("different-model"))
	if err := os.WriteFile(childPath, wrongModel, 0600); err != nil {
		t.Fatal(err)
	}
	if _, err := reopened.ProjectHostWorker(material, ""); err == nil || !strings.Contains(err.Error(), "native model/effort differs") {
		t.Fatal("nonempty native model mismatch was treated as pending or accepted", err)
	}
	if err := os.WriteFile(childPath, validSource, 0600); err != nil {
		t.Fatal(err)
	}
	if _, err := reopened.ClaimHostWorker(material, "", child, nativeHome, "wrong-turn"); err == nil {
		t.Fatal("claim accepted a different actual caller turn")
	}
	after, err := os.ReadFile(filepath.Join(prepared.Directory, "native-request.json"))
	if err != nil || !bytes.Equal(before, after) {
		t.Fatal("rejected caller changed original reservation", err)
	}
	for range 2 {
		if _, err := reopened.ClaimHostWorker(material, "", child, nativeHome, "child-turn"); err != nil {
			t.Fatal("original native claim/reentry failed", err)
		}
	}
	bound, err := reopened.ProjectHostWorker(material, "")
	if err != nil || bound.Identity != child || bound.State != "running" {
		t.Fatal("native source was not bound", bound, err)
	}
	var ref host.Invocation
	body, _ := json.Marshal(bound.Request["host"])
	if err := json.Unmarshal(body, &ref); err != nil {
		t.Fatal(err)
	}
	thread, _, err := ref.Observe()
	if err != nil || !sameExecutionPath(thread.Workspace, nativeCwd) || !sameExecutionPath(bound.Request["workspace"].(string), root) {
		t.Fatal("native cwd and managed workspace lost their actual owners", thread, bound.Request["workspace"], err)
	}
	if _, _, err := harness.HostWorkerPromptAndToolSchemas(bound.Directory); err != nil {
		t.Fatal(err)
	}
	listed, err := harness.InvokeHostWorkerTool(bound.Directory, "workspace", child, json.RawMessage(`{"action":"list"}`), harness.ExecutionServices{Admit: AdmitExecution})
	if err != nil {
		t.Fatal(err)
	}
	listing, _ := json.Marshal(listed)
	if !strings.Contains(string(listing), "app.go") || strings.Contains(string(listing), "native-only.txt") {
		t.Fatal("managed operation used native cwd instead of original business workspace", string(listing))
	}
	if _, err := harness.InvokeHostWorkerTool(bound.Directory, "submit", child, json.RawMessage(`{"findings":[]}`), harness.ExecutionServices{Admit: AdmitExecution}); err != nil {
		t.Fatal(err)
	}
	appendHostWorkerRecord(t, childPath, "event_msg", map[string]any{"type": "task_complete", "turn_id": "child-turn"})
	if projection, err := reopened.ProjectHostWorker(material, ""); err != nil || projection.State != "completed" {
		t.Fatal("common observation did not admit the actual terminal source", projection, err)
	}
	source, err := harness.HostWorkerResultSource(bound.Directory)
	if err != nil {
		t.Fatal(err)
	}
	for range 2 {
		accepted, _, err := reopened.SubmitWorkerResult(WorkerResultEventID(material, ""), material, bound.Directory, source, harness.NativeWorkerResultEvidence)
		if err != nil || accepted.Status != "ACCEPTED" {
			t.Fatal("original native result lost admission/reentry", accepted, err)
		}
	}
	for _, name := range []string{"owner", "process.json", "exit.json", "identity.json"} {
		if _, err := os.Stat(filepath.Join(bound.Directory, name)); !os.IsNotExist(err) {
			t.Fatal("native child fabricated independent execution facts", name, err)
		}
	}
}
