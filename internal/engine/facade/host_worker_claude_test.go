package facade

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"formal-gates/internal/engine/protocol"
	"formal-gates/internal/harness"
	"formal-gates/internal/host"
	"formal-gates/internal/settings"
)

func TestClaudeHostWorkerReservationRecoveryAndManagedResult(t *testing.T) {
	requireEndToEnd(t)
	home := t.TempDir()
	for _, key := range []string{"HOME", "USERPROFILE", "LOCALAPPDATA", "APPDATA", "PROGRAMDATA", "TEMP", "TMP", "CLAUDE_CONFIG_DIR", "CODEX_HOME"} {
		t.Setenv(key, home)
	}
	f, root := workerMaterialHostFacade(t, "claude", OwnerBinding{Session: "native-parent"})
	home, err := os.UserHomeDir()
	if err != nil {
		t.Fatal(err)
	}
	run, err := f.Show()
	if err != nil {
		t.Fatal(err)
	}
	if _, err := settings.EditConfiguration(root, home, "project", run.Configuration.Name, nil, func(c *settings.Configuration) error {
		c.Execution = map[string]settings.ExecutionChoice{"product-review": {Provider: "claude", Model: "opus", ReasoningEffort: "max"}}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	run, err = f.Drive()
	if err != nil {
		t.Fatal(err)
	}
	var material WorkerMaterial
	for _, issued := range run.WorkerMaterials {
		material = issued
	}
	if _, err := f.PrepareHostWorker(material, "", "another-parent", nil); err == nil || !strings.Contains(err.Error(), "current native controller cannot be verified") {
		t.Fatal("unverified Claude controller dispatched a worker", err)
	}
	reserved, err := f.PrepareHostWorker(material, "", "native-parent", nil)
	if err != nil || reserved.Operation != "start" || reserved.Identity != "" {
		t.Fatal("original reservation did not issue exactly one native start", reserved, err)
	}
	reopened, err := Open(root, f.runID)
	if err != nil {
		t.Fatal(err)
	}
	repeated, err := reopened.PrepareHostWorker(material, "", "native-parent", nil)
	if err != nil || repeated.Operation != "" || repeated.Identity != "" {
		t.Fatal("reentry dispatched an unknown native execution", repeated, err)
	}
	if projection, err := reopened.ProjectHostWorker(material, ""); err != nil || projection.State != "pending" {
		t.Fatal("unobserved input lost UNKNOWN", projection, err)
	}
	nativeHome := run.Settings.Values.Native["claudeConfigRoot"]
	path := filepath.Join(nativeHome, "projects", "workspace", "native-parent", "subagents", "agent-native-child.jsonl")
	if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
		t.Fatal(err)
	}
	var source, events bytes.Buffer
	write := func(buffer *bytes.Buffer, value any) {
		t.Helper()
		body, err := json.Marshal(value)
		if err != nil {
			t.Fatal(err)
		}
		buffer.Write(body)
		buffer.WriteByte('\n')
	}
	input := HostWorkerDispatchPrompt(material, "")
	write(&source, map[string]any{"type": "user", "uuid": "native-input", "sessionId": "native-parent", "agentId": "native-child", "isSidechain": true, "cwd": reserved.Request["workspace"], "message": map[string]any{"content": input}})
	write(&source, map[string]any{"type": "api-request", "id": "native-request", "sessionId": "native-parent", "agentId": "native-child", "params": map[string]any{"model": "claude-opus-model", "output_config": map[string]any{"effort": "max"}}})
	write(&events, map[string]any{"type": "session.append", "event": map[string]any{"uuid": "native-input", "agentId": "native-child", "message": map[string]any{"type": "user", "content": []any{map[string]any{"type": "text", "text": input}}}}})
	write(&events, map[string]any{"type": "turn.step", "event": map[string]any{"turnId": "native-turn", "agentId": "native-child", "index": 0, "model": "claude-opus-model", "effort": "max"}})
	publish := func() {
		t.Helper()
		if err := os.WriteFile(path, source.Bytes(), 0600); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(reserved.Directory, "native-events.jsonl"), events.Bytes(), 0600); err != nil {
			t.Fatal(err)
		}
	}
	publish()
	requestPath := filepath.Join(reserved.Directory, "native-request.json")
	statePath := filepath.Join(root, EngineNamespace, f.runID, "state.json")
	requestBefore, err := os.ReadFile(requestPath)
	if err != nil {
		t.Fatal(err)
	}
	stateBefore, err := os.ReadFile(statePath)
	if err != nil {
		t.Fatal(err)
	}
	for _, metadata := range []json.RawMessage{nil, json.RawMessage(`{"claudecode/toolUseId":"unverified-call"}`)} {
		if _, err := reopened.PrepareHostWorker(material, "", "another-parent", metadata); err == nil || !strings.Contains(err.Error(), "current native controller cannot be verified") {
			t.Fatal("unverified Claude controller observed an unbound child", err)
		}
		if after, err := os.ReadFile(requestPath); err != nil || !bytes.Equal(after, requestBefore) {
			t.Fatal("unverified Claude controller changed the original reservation", err)
		}
		if after, err := os.ReadFile(statePath); err != nil || !bytes.Equal(after, stateBefore) {
			t.Fatal("unverified Claude controller changed workflow or cost state", err)
		}
	}
	if _, err := reopened.ClaimHostWorker(material, "", "another-child", nativeHome, ""); err == nil {
		t.Fatal("another caller claimed the native child")
	}
	projection, err := reopened.ProjectHostWorker(material, "")
	if err != nil || projection.Identity != "native-child" || projection.State != "running" {
		t.Fatal("recovery did not bind the original native child", projection, err)
	}
	bound, err := os.ReadFile(requestPath)
	if err != nil {
		t.Fatal(err)
	}
	boundState, err := os.ReadFile(statePath)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := reopened.PrepareHostWorker(material, "", "another-parent", nil); err == nil || !strings.Contains(err.Error(), "current native controller cannot be verified") {
		t.Fatal("unverified Claude controller observed the bound child", err)
	}
	if after, err := os.ReadFile(requestPath); err != nil || !bytes.Equal(after, bound) {
		t.Fatal("unverified Claude controller changed the bound reservation", err)
	}
	if after, err := os.ReadFile(statePath); err != nil || !bytes.Equal(after, boundState) {
		t.Fatal("unverified Claude controller changed bound workflow or cost state", err)
	}
	for range 2 {
		if _, err := reopened.ClaimHostWorker(material, "", "native-child", nativeHome, ""); err != nil {
			t.Fatal(err)
		}
	}
	stateBefore, err = os.ReadFile(statePath)
	if err != nil {
		t.Fatal(err)
	}
	wrongSource := bytes.Replace(source.Bytes(), []byte(`"effort":"max"`), []byte(`"effort":"high"`), 1)
	if bytes.Equal(wrongSource, source.Bytes()) {
		t.Fatal("native selection negative control did not change the request")
	}
	if err := os.WriteFile(path, wrongSource, 0600); err != nil {
		t.Fatal(err)
	}
	if _, err := reopened.ProjectHostWorker(material, ""); err == nil || !strings.Contains(err.Error(), "Claude request model/effort differs") {
		t.Fatal("projection accepted a different actual native selection", err)
	}
	snap, err := reopened.engine.Load()
	if err != nil {
		t.Fatal(err)
	}
	if _, err := reopened.observeWorkerExecutions(snap.State); err == nil || !strings.Contains(err.Error(), "Claude request model/effort differs") {
		t.Fatal("recovery accepted a different actual native selection", err)
	}
	stateAfter, err := os.ReadFile(statePath)
	if err != nil || !bytes.Equal(stateBefore, stateAfter) {
		t.Fatal("rejected native selection changed workflow authority", err)
	}
	publish()
	if _, _, err := harness.HostWorkerPromptAndToolSchemas(reserved.Directory); err != nil {
		t.Fatal(err)
	}
	if _, err := harness.InvokeHostWorkerTool(reserved.Directory, "submit", "native-child", json.RawMessage(`{"findings":[]}`), harness.ExecutionServices{Admit: AdmitExecution}); err != nil {
		t.Fatal(err)
	}
	write(&events, map[string]any{"type": "turn.complete", "event": map[string]any{"turnId": "native-turn", "agentId": "native-child", "reason": "answer", "isAborted": false, "usage": map[string]any{"model": "claude-opus-model", "input_tokens": 11, "output_tokens": 3, "cache_read_input_tokens": 2}}})
	publish()
	stateBefore, err = os.ReadFile(statePath)
	if err != nil {
		t.Fatal(err)
	}
	current, err := Open(root, f.runID)
	if err != nil {
		t.Fatal(err)
	}
	for range 2 {
		projection, err := current.ProjectHostWorker(material, "")
		if err != nil || projection.State != "pending" || projection.Identity != "native-child" || projection.Material != material || projection.Directory != reserved.Directory {
			t.Fatal("incomplete original terminal evidence lost its reservation", projection, err)
		}
		snap, err := current.engine.Load()
		if err != nil {
			t.Fatal(err)
		}
		if progress, err := current.observeWorkerExecutions(snap.State); err != nil || progress {
			t.Fatal("incomplete original terminal evidence advanced recovery", progress, err)
		}
		repeated, err := current.PrepareHostWorker(material, "", "native-parent", nil)
		if err != nil || repeated.Operation != "" || repeated.Identity != "native-child" || repeated.Material != material || repeated.Directory != reserved.Directory {
			t.Fatal("pending reentry replaced the original native child", repeated, err)
		}
	}
	stateAfter, err = os.ReadFile(statePath)
	if err != nil || !bytes.Equal(stateBefore, stateAfter) {
		t.Fatal("pending observation changed original material, attempt or receipts", err)
	}
	write(&source, map[string]any{"type": "assistant", "uuid": "native-response", "sessionId": "native-parent", "agentId": "native-child", "isSidechain": true, "requestRef": "native-request", "message": map[string]any{"model": "claude-opus-model", "content": []any{map[string]any{"type": "text", "text": "complete"}}, "stop_reason": "end_turn", "usage": map[string]any{"input_tokens": 11, "output_tokens": 3, "cache_read_input_tokens": 2}}})
	publish()
	snap, err = current.engine.Load()
	if err != nil {
		t.Fatal(err)
	}
	if progress, err := current.observeWorkerExecutions(snap.State); err != nil || !progress {
		t.Fatal("complete original evidence did not resume recovery", progress, err)
	}
	for range 2 {
		projection, err := current.ProjectHostWorker(material, "")
		if err != nil || projection.State != "completed" || projection.Identity != "native-child" || projection.Material != material {
			t.Fatal("complete original evidence did not survive repeated projection", projection, err)
		}
		snap, err := current.engine.Load()
		if err != nil {
			t.Fatal(err)
		}
		if progress, err := current.observeWorkerExecutions(snap.State); err != nil || progress {
			t.Fatal("repeated recovery changed the completed original invocation", progress, err)
		}
	}
	if err := reopened.ObserveWorkerStart(material, reserved.Directory, reopened.HostWorkerStartEvidence); err != nil {
		t.Fatal(err)
	}
	result, err := harness.HostWorkerResultSource(reserved.Directory)
	if err != nil {
		t.Fatal(err)
	}
	for range 2 {
		accepted, _, err := reopened.SubmitWorkerResult(WorkerResultEventID(material, ""), material, reserved.Directory, result, harness.NativeWorkerResultEvidence)
		if err != nil || accepted.Status != "ACCEPTED" {
			t.Fatal("original native result failed admission", accepted, err)
		}
	}
	after, err := os.ReadFile(filepath.Join(reserved.Directory, "native-request.json"))
	if err != nil || !bytes.Equal(bound, after) {
		t.Fatal("repeated claim/result rewrote the original binding", err)
	}
	if !strings.Contains(string(after), `"turn":"native-turn"`) || result["identity"] != "native-child" || result["provider"] != "claude" {
		t.Fatal("original source identity lost", string(after), result)
	}
	resolve := CostSourceBridge(root, f.runID, harness.NativeResultEvidence)
	resolved := resolve(protocol.CostSourceRef{RunID: f.runID, ActionID: material.ActionID, Provider: host.Claude})
	if resolved.State != protocol.CostSourceReady || resolved.Usage.InputCacheMissTokens != 11 {
		t.Fatal("native original usage was not admitted", resolved)
	}
	for _, name := range []string{"owner", "process.json", "identity.json", "exit.json"} {
		if _, err := os.Stat(filepath.Join(reserved.Directory, name)); !os.IsNotExist(err) {
			t.Fatal("host source created independent process state", name, err)
		}
	}
}

func TestClaudeHostWorkerTerminationWaitsForOriginalEvidence(t *testing.T) {
	requireEndToEnd(t)
	home := t.TempDir()
	for _, key := range []string{"HOME", "USERPROFILE", "LOCALAPPDATA", "APPDATA", "PROGRAMDATA", "TEMP", "TMP", "CLAUDE_CONFIG_DIR", "CODEX_HOME"} {
		t.Setenv(key, home)
	}
	f, root := workerMaterialHostFacade(t, "claude", OwnerBinding{Session: "native-parent"})
	run, err := f.Show()
	if err != nil {
		t.Fatal(err)
	}
	if _, err := settings.EditConfiguration(root, home, "project", run.Configuration.Name, nil, func(c *settings.Configuration) error {
		c.Execution = map[string]settings.ExecutionChoice{"product-review": {Provider: "claude", Model: "opus", ReasoningEffort: "max"}}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	run, err = f.Drive()
	if err != nil {
		t.Fatal(err)
	}
	var material WorkerMaterial
	for _, issued := range run.WorkerMaterials {
		material = issued
	}
	reserved, err := f.PrepareHostWorker(material, "", "native-parent", nil)
	if err != nil {
		t.Fatal(err)
	}
	nativeHome := run.Settings.Values.Native["claudeConfigRoot"]
	sourcePath := filepath.Join(nativeHome, "projects", "workspace", "native-parent", "subagents", "agent-native-child.jsonl")
	if err := os.MkdirAll(filepath.Dir(sourcePath), 0700); err != nil {
		t.Fatal(err)
	}
	appendRecord := func(path string, value any) {
		t.Helper()
		body, err := json.Marshal(value)
		if err != nil {
			t.Fatal(err)
		}
		file, err := os.OpenFile(path, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0600)
		if err != nil {
			t.Fatal(err)
		}
		_, writeErr := file.Write(append(body, '\n'))
		closeErr := file.Close()
		if writeErr != nil || closeErr != nil {
			t.Fatal(writeErr, closeErr)
		}
	}
	input := HostWorkerDispatchPrompt(material, "")
	appendRecord(sourcePath, map[string]any{"type": "user", "uuid": "native-input", "sessionId": "native-parent", "agentId": "native-child", "isSidechain": true, "cwd": reserved.Request["workspace"], "message": map[string]any{"content": input}})
	appendRecord(sourcePath, map[string]any{"type": "api-request", "id": "native-request", "sessionId": "native-parent", "agentId": "native-child", "params": map[string]any{"model": "claude-opus-model", "output_config": map[string]any{"effort": "max"}}})
	eventsPath := filepath.Join(reserved.Directory, "native-events.jsonl")
	appendRecord(eventsPath, map[string]any{"type": "session.append", "event": map[string]any{"uuid": "native-input", "agentId": "native-child", "message": map[string]any{"type": "user", "content": []any{map[string]any{"type": "text", "text": input}}}}})
	appendRecord(eventsPath, map[string]any{"type": "turn.step", "event": map[string]any{"turnId": "native-turn", "agentId": "native-child", "index": 0, "model": "claude-opus-model", "effort": "max"}})
	if _, err := f.ClaimHostWorker(material, "", "native-child", nativeHome, ""); err != nil {
		t.Fatal(err)
	}
	bound, err := os.ReadFile(filepath.Join(reserved.Directory, "native-request.json"))
	if err != nil {
		t.Fatal(err)
	}
	request, err := f.PrepareControl(ControlInput{Request: protocol.ControlAbort})
	if err != nil {
		t.Fatal(err)
	}
	_, run, err = submitControlWithHost(t, f, request)
	if err != nil {
		t.Fatal(err)
	}
	decision, err := f.PrepareControl(ControlInput{Ask: askPosition(t, run, protocol.ControlAbort), Choice: "abort", Reason: "Stop original native child"})
	if err != nil {
		t.Fatal(err)
	}
	_, run, err = submitControlWithHost(t, f, decision)
	if err != nil {
		t.Fatal(err)
	}
	var termination protocol.HostActionIntent
	for _, intent := range run.AdapterIntents {
		if intent.Terminate != nil {
			termination = intent
		}
	}
	if termination.ActionID == "" || termination.Terminate.Identity != "native-child" {
		t.Fatal("abort did not retain its original signed child target", termination)
	}
	statePath := filepath.Join(root, EngineNamespace, f.runID, "state.json")
	stateBefore, err := os.ReadFile(statePath)
	if err != nil {
		t.Fatal(err)
	}
	source, err := os.ReadFile(sourcePath)
	if err != nil {
		t.Fatal(err)
	}
	wrongSource := bytes.Replace(source, []byte(`"effort":"max"`), []byte(`"effort":"high"`), 1)
	if bytes.Equal(wrongSource, source) {
		t.Fatal("native selection negative control did not change the request")
	}
	if err := os.WriteFile(sourcePath, wrongSource, 0600); err != nil {
		t.Fatal(err)
	}
	if _, _, err := f.HostWorkerTermination(termination); err == nil || !strings.Contains(err.Error(), "Claude request model/effort differs") {
		t.Fatal("termination accepted a different actual native selection", err)
	}
	if err := os.WriteFile(sourcePath, source, 0600); err != nil {
		t.Fatal(err)
	}
	appendRecord(eventsPath, map[string]any{"type": "turn.complete", "event": map[string]any{"turnId": "native-turn", "agentId": "native-child", "reason": "answer", "isAborted": false, "usage": map[string]any{"model": "claude-opus-model", "input_tokens": 11, "output_tokens": 3, "cache_read_input_tokens": 2}}})
	current, err := Open(root, f.runID)
	if err != nil {
		t.Fatal(err)
	}
	for range 2 {
		if handled, stopped, err := current.HostWorkerTermination(termination); err != nil || !handled || stopped {
			t.Fatal("incomplete original evidence was treated as stopped or blocked", handled, stopped, err)
		}
	}
	stateAfter, err := os.ReadFile(statePath)
	if err != nil || !bytes.Equal(stateBefore, stateAfter) {
		t.Fatal("pending termination or rejected selection changed original authority", err)
	}
	appendRecord(sourcePath, map[string]any{"type": "assistant", "uuid": "native-response", "sessionId": "native-parent", "agentId": "native-child", "isSidechain": true, "requestRef": "native-request", "message": map[string]any{"model": "claude-opus-model", "content": []any{map[string]any{"type": "text", "text": "complete"}}, "stop_reason": "end_turn", "usage": map[string]any{"input_tokens": 11, "output_tokens": 3, "cache_read_input_tokens": 2}}})
	current, err = Open(root, f.runID)
	if err != nil {
		t.Fatal(err)
	}
	if handled, stopped, err := current.HostWorkerTermination(termination); err != nil || !handled || !stopped {
		t.Fatal("complete original evidence did not admit its signed termination", handled, stopped, err)
	}
	snap, err := current.engine.Load()
	if err != nil || snap.State.HostActionReceipts[termination.ActionID].Status != protocol.HostActionStatusExecuted {
		t.Fatal("actual stop lost its original executed receipt", err)
	}
	stateBefore, err = os.ReadFile(statePath)
	if err != nil {
		t.Fatal(err)
	}
	for range 2 {
		if progress, err := current.driveNative(nil); err != nil || progress {
			t.Fatal("repeated recovery changed the admitted original stop", progress, err)
		}
	}
	stateAfter, err = os.ReadFile(statePath)
	if err != nil || !bytes.Equal(stateBefore, stateAfter) {
		t.Fatal("repeated recovery changed the original termination receipt", err)
	}
	after, err := os.ReadFile(filepath.Join(reserved.Directory, "native-request.json"))
	if err != nil || !bytes.Equal(bound, after) {
		t.Fatal("termination changed the original material or child binding", err)
	}
}
