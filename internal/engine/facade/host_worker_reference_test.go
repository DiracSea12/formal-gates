package facade

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"formal-gates/internal/engine/protocol"
	"formal-gates/internal/engine/vcs"
	"formal-gates/internal/harness"
	"formal-gates/internal/host"
	"formal-gates/internal/settings"
)

func TestClaudeHostWorkerReferenceRetainsCurrentContinuationOnRecovery(t *testing.T) {
	requireEndToEnd(t)
	originalVerifier := NativeSourceVerifier
	NativeSourceVerifier = func(provider, directory string, source map[string]any) ([]byte, string, string, error) {
		if source["source"] == "host" {
			return harness.NativeResultEvidence(provider, directory, source)
		}
		return originalVerifier(provider, directory, source)
	}
	t.Cleanup(func() { NativeSourceVerifier = originalVerifier })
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
		c.Execution = map[string]settings.ExecutionChoice{
			"product-review":  {Provider: DefaultProvider},
			"start-readiness": {Provider: DefaultProvider},
			"development":     {Provider: "claude", Model: "opus", ReasoningEffort: "max"},
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	run, err = f.Drive()
	if err != nil {
		t.Fatal(err)
	}
	var product WorkerMaterial
	for _, material := range run.WorkerMaterials {
		product = material
	}
	issued, err := readWorkerMaterial(product)
	if err != nil {
		t.Fatal(err)
	}
	d := &validationDriver{t: t, f: f, run: run, revision: issued.Input.RequirementDocument.ContentDigest, provider: DefaultProvider, git: vcs.New(root, nil)}
	plan := commandPlan()
	var commands []string
	for i := range plan.Batches[0].Checks {
		check := &plan.Batches[0].Checks[i]
		commands = append(commands, check.Command)
		check.Goal, check.Command = check.Command, ""
	}
	passPreDevelopmentReviews(t, d, plan)
	d.control(protocol.ControlConfirmTopology, "no-split", protocol.ReviewDecisionPayload{Topology: &protocol.TopologyDecision{Decision: "no-split", Note: "one command"}})
	d.confirmRoute(routeDecisionForGates(nil))
	d.drive()
	action, _ := d.action("engine.development.batch.v6")
	material := d.run.WorkerMaterials[action]
	reserved, err := f.PrepareHostWorker(material, "", "native-parent", nil)
	if err != nil {
		t.Fatal(err)
	}
	value, err := readWorkerMaterial(material)
	if err != nil {
		t.Fatal(err)
	}
	model, effort := value.Input.Execution.Model, value.Input.Execution.ReasoningEffort
	if !host.ClaudeModelMatches(model, "claude-opus-model") || effort != "max" {
		t.Fatal("development fixture did not freeze its declared native selection", model, effort)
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
	startTurn := func(directory, inputID, turnID, prompt string) {
		t.Helper()
		appendRecord(sourcePath, map[string]any{"type": "user", "uuid": inputID, "sessionId": "native-parent", "agentId": "native-child", "isSidechain": true, "cwd": reserved.Request["workspace"], "message": map[string]any{"content": prompt}})
		appendRecord(sourcePath, map[string]any{"type": "api-request", "id": "request-" + turnID, "sessionId": "native-parent", "agentId": "native-child", "params": map[string]any{"model": "claude-opus-model", "output_config": map[string]any{"effort": effort}}})
		events := filepath.Join(directory, "native-events.jsonl")
		appendRecord(events, map[string]any{"type": "session.append", "event": map[string]any{"uuid": inputID, "agentId": "native-child", "message": map[string]any{"type": "user", "content": []any{map[string]any{"type": "text", "text": prompt}}}}})
		appendRecord(events, map[string]any{"type": "turn.step", "event": map[string]any{"turnId": turnID, "agentId": "native-child", "index": 0, "model": "claude-opus-model", "effort": effort}})
	}
	completeTurn := func(directory, turnID string) {
		t.Helper()
		usage := map[string]any{"input_tokens": 11, "output_tokens": 3, "cache_read_input_tokens": 2}
		appendRecord(sourcePath, map[string]any{"type": "assistant", "uuid": "response-" + turnID, "sessionId": "native-parent", "agentId": "native-child", "isSidechain": true, "requestRef": "request-" + turnID, "message": map[string]any{"model": "claude-opus-model", "content": []any{map[string]any{"type": "text", "text": "complete"}}, "stop_reason": "end_turn", "usage": usage}})
		appendRecord(filepath.Join(directory, "native-events.jsonl"), map[string]any{"type": "turn.complete", "event": map[string]any{"turnId": turnID, "agentId": "native-child", "reason": "answer", "isAborted": false, "usage": map[string]any{"model": "claude-opus-model", "input_tokens": 11, "output_tokens": 3, "cache_read_input_tokens": 2}}})
	}
	startTurn(reserved.Directory, "input-preparation", "turn-preparation", HostWorkerDispatchPrompt(material, ""))
	if _, err := f.ClaimHostWorker(material, "", "native-child", nativeHome, ""); err != nil {
		t.Fatal(err)
	}
	if selected, err := f.HostWorkerMaterial("native-child"); err != nil || selected != material {
		t.Fatal("calling child did not select its original preparation", selected, err)
	}
	preparation, err := json.Marshal(map[string]any{"summary": "Prepared checks", "commands": commands, "remainingWork": "Implement the command"})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := harness.InvokeHostWorkerTool(reserved.Directory, "submit", "native-child", preparation, harness.ExecutionServices{Admit: AdmitExecution}); err != nil {
		t.Fatal(err)
	}
	completeTurn(reserved.Directory, "turn-preparation")
	if err := f.ObserveWorkerStart(material, reserved.Directory, f.HostWorkerStartEvidence); err != nil {
		t.Fatal(err)
	}
	source, err := harness.HostWorkerResultSource(reserved.Directory)
	if err != nil {
		t.Fatal(err)
	}
	accepted, _, err := f.SubmitWorkerResult(WorkerResultEventID(material, ""), material, reserved.Directory, source, harness.NativeWorkerResultEvidence)
	if err != nil || accepted.Status != "ACCEPTED" {
		t.Fatal("original preparation was not accepted", accepted, err)
	}
	_, _, nextDirectory, current, err := f.WorkerExecutionRequest(material, "")
	if err != nil || current == material || current.ActionID != material.ActionID || current.AttemptID != material.AttemptID {
		t.Fatal("continuation lost its original action or attempt", current, err)
	}
	if _, err := f.HostWorkerContinuation(material); err == nil || !strings.Contains(err.Error(), "host continuation input changed") {
		t.Fatal("stale original input bypassed the continuation guard", err)
	}
	if _, err := f.ClaimHostWorker(current, "", "native-child", nativeHome, ""); err == nil {
		t.Fatal("accepted original turn was claimed as a new invocation")
	}
	continued, err := f.PrepareHostWorker(current, "", "native-parent", nil)
	if err != nil || continued.Directory != nextDirectory || continued.Identity != "native-child" || continued.Operation != "start" {
		t.Fatal("original child did not receive its next material", continued, err)
	}
	startTurn(nextDirectory, "input-implementation", "turn-implementation", host.ClaudeInput(HostWorkerDispatchPrompt(current, ""), true))
	if _, err := f.ClaimHostWorker(current, "", "other-child", nativeHome, ""); err == nil || !strings.Contains(err.Error(), "another native child") {
		t.Fatal("another child claimed the original continuation", err)
	}
	for range 2 {
		if directory, err := f.ClaimHostWorker(current, "", "native-child", nativeHome, ""); err != nil || directory != nextDirectory {
			t.Fatal("new native turn did not advance the original reference", directory, err)
		}
	}
	pointerPath, err := f.hostWorkerReferencePath("native-child")
	if err != nil {
		t.Fatal(err)
	}
	pointer, err := os.ReadFile(pointerPath)
	if err != nil {
		t.Fatal(err)
	}
	var published struct{ Job string }
	if err := json.Unmarshal(pointer, &published); err != nil || !sameExecutionPath(published.Job, nextDirectory) {
		t.Fatal("new native turn did not publish its own job", published, err)
	}
	oldInvocation, err := readNativeWorkerInvocation(root, f.runID, reserved.Directory)
	if err != nil {
		t.Fatal(err)
	}
	oldReference, err := hostInvocation(oldInvocation.request)
	if err != nil {
		t.Fatal(err)
	}
	oldThread, _, err := oldReference.Observe()
	if err != nil || len(oldThread.Turns) != 1 {
		t.Fatal("original invocation did not retain its local turn history", oldThread, err)
	}
	newInvocation, err := readNativeWorkerInvocation(root, f.runID, nextDirectory)
	if err != nil {
		t.Fatal(err)
	}
	newReference, err := hostInvocation(newInvocation.request)
	if err != nil {
		t.Fatal(err)
	}
	newThread, newTurn, err := newReference.Observe()
	if err != nil || len(newThread.Turns) != 2 || newTurn.ID != "turn-implementation" {
		t.Fatal("current invocation did not carry the original ordered native turns", newThread, newTurn, err)
	}
	reader, err := Open(root, f.runID)
	if err != nil {
		t.Fatal(err)
	}
	for range 2 {
		if err := reader.ObserveWorkerStart(material, reserved.Directory, reader.HostWorkerStartEvidence); err != nil {
			t.Fatal("old invocation recovery rejected the current accepted continuation", err)
		}
		if _, err := reader.driveNative(nil); err != nil {
			t.Fatal("recovery could not observe the original invocation chain", err)
		}
		after, err := os.ReadFile(pointerPath)
		if err != nil || !bytes.Equal(pointer, after) {
			t.Fatal("old invocation recovery moved the current reference backwards", err)
		}
		for range 16 {
			selected, err := reader.HostWorkerMaterial("native-child")
			if err != nil || selected != current {
				t.Fatal("automatic material selection lost the current continuation", selected, err)
			}
			if directory, turn, err := reader.HostWorkerExecution(selected, "native-child", false); err != nil || directory != nextDirectory || turn.ID != "turn-implementation" {
				t.Fatal("automatically selected material did not locate the current execution", directory, turn, err)
			}
		}
	}
	if directory, turn, err := reader.HostWorkerExecution(current, "native-child", false); err != nil || directory != nextDirectory || turn.ID != "turn-implementation" {
		t.Fatal("continued tools lost their original current material", directory, turn, err)
	}
	if _, err := harness.InvokeHostWorkerTool(nextDirectory, "submit", "native-child", json.RawMessage(`{"summary":"Continued implementation","remainingWork":"Complete the command"}`), harness.ExecutionServices{Admit: AdmitExecution}); err != nil {
		t.Fatal(err)
	}
	completeTurn(nextDirectory, "turn-implementation")
	if err := reader.ObserveWorkerStart(current, nextDirectory, reader.HostWorkerStartEvidence); err != nil {
		t.Fatal(err)
	}
	source, err = harness.HostWorkerResultSource(nextDirectory)
	if err != nil {
		t.Fatal(err)
	}
	accepted, _, err = reader.SubmitWorkerResult(WorkerResultEventID(current, ""), current, nextDirectory, source, harness.NativeWorkerResultEvidence)
	if err != nil || accepted.Status != "ACCEPTED" {
		t.Fatal("continued original material was not accepted", accepted, err)
	}
}
