package facade

import (
	"bytes"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"formal-gates/internal/engine/protocol"
	"formal-gates/internal/harness"
	"formal-gates/internal/host"
	"formal-gates/internal/settings"
)

func TestDSHHostWorkerReservationClaimAndResultSurviveReopen(t *testing.T) {
	requireEndToEnd(t)
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	const parent = "native-parent"
	f, root := workerMaterialHostFacade(t, "dsh", OwnerBinding{Session: parent})
	run, err := f.Show()
	if err != nil {
		t.Fatal(err)
	}
	if _, err := settings.EditConfiguration(root, home, "project", run.Configuration.Name, nil, func(c *settings.Configuration) error {
		c.Execution = map[string]settings.ExecutionChoice{"product-review": {Provider: "dsh", Model: `["provider","model"]`, ReasoningEffort: "high"}}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	run, err = f.Drive()
	if err != nil {
		t.Fatal(err)
	}
	var material WorkerMaterial
	for _, ref := range run.WorkerMaterials {
		material = ref
	}
	if material.Path == "" {
		t.Fatal("missing issued product review")
	}
	if _, err := f.PrepareHostWorker(material, "", "another-parent", nil); err == nil || !strings.Contains(err.Error(), "current native controller cannot be verified") {
		t.Fatal("unverified DSH controller dispatched a worker", err)
	}
	reserved, err := f.PrepareHostWorker(material, "", parent, nil)
	if err != nil {
		t.Fatal(err)
	}
	before, err := os.ReadFile(filepath.Join(reserved.Directory, "native-request.json"))
	if err != nil {
		t.Fatal(err)
	}
	if err := HostWorkerCaller(reserved.Directory, reserved.Identity, parent); err != nil {
		t.Fatal("reserved native child lost its managed hook boundary", err)
	}
	if err := HostWorkerCaller(reserved.Directory, reserved.Identity, "different-parent"); err == nil {
		t.Fatal("foreign parent acquired original native hook boundary")
	}
	reopened, err := Open(root, f.runID)
	if err != nil {
		t.Fatal(err)
	}
	repeated, err := reopened.PrepareHostWorker(material, "", parent, nil)
	if err != nil || repeated.Identity != reserved.Identity {
		t.Fatal("reopen replaced native reservation", err)
	}
	if _, err := reopened.PrepareHostWorker(material, "", "another-parent", nil); err == nil {
		t.Fatal("foreign parent replaced native reservation")
	}
	if _, err := reopened.ClaimHostWorker(material, "", reserved.Identity, "", ""); err == nil {
		t.Fatal("reservation alone claimed a native execution")
	}
	var ref host.Invocation
	body, _ := json.Marshal(reserved.Request["host"])
	if err := json.Unmarshal(body, &ref); err != nil {
		t.Fatal(err)
	}
	var native bytes.Buffer
	write := func(v any) {
		t.Helper()
		body, err := json.Marshal(v)
		if err != nil {
			t.Fatal(err)
		}
		native.Write(body)
		native.WriteByte('\n')
	}
	write(map[string]any{"header": map[string]any{"id": ref.Session, "parentSession": parent, "cwd": reserved.Request["workspace"], "origin": "subagent", "isSeeded": false}, "inheritedEventCount": 0})
	seq := 0
	event := func(kind string, data any) {
		write(map[string]any{"sessionId": ref.Session, "event": map[string]any{"seq": seq, "type": kind, "data": data}})
		seq++
	}
	event("turn/start", map[string]any{"turn": 0})
	event("subagent/descriptor", map[string]any{"version": 3, "mode": "continuable"})
	event("approval/policy", map[string]any{"policy": "ask"})
	event("sandbox/mode", map[string]any{"mode": "workspace-write"})
	event("user/message", map[string]any{"id": "original-input", "role": "user", "content": []any{map[string]any{"type": "text", "text": HostWorkerDispatchPrompt(material, "")}}})
	event("request/header", map[string]any{"header": map[string]any{"config": map[string]any{"provider": "provider", "model": "model", "reasoningEffort": "high"}}})
	publish := func() {
		t.Helper()
		if err := os.WriteFile(ref.Transcript, native.Bytes(), 0600); err != nil {
			t.Fatal(err)
		}
	}
	publish()
	stateBefore, err := os.ReadFile(filepath.Join(root, EngineNamespace, f.runID, "state.json"))
	if err != nil {
		t.Fatal(err)
	}
	for _, metadata := range []json.RawMessage{nil, json.RawMessage(`{"formal-gates/owner":{"session":"another-parent"}}`)} {
		if _, err := reopened.PrepareHostWorker(material, "", "another-parent", metadata); err == nil || !strings.Contains(err.Error(), "current native controller cannot be verified") {
			t.Fatal("unverified DSH controller observed the original native child", err)
		}
		if after, err := os.ReadFile(filepath.Join(reserved.Directory, "native-request.json")); err != nil || !bytes.Equal(after, before) {
			t.Fatal("unverified DSH controller changed the reservation", err)
		}
		if after, err := os.ReadFile(filepath.Join(root, EngineNamespace, f.runID, "state.json")); err != nil || !bytes.Equal(after, stateBefore) {
			t.Fatal("unverified DSH controller changed workflow or cost state", err)
		}
	}
	wrongNative := bytes.Replace(native.Bytes(), []byte(`"reasoningEffort":"high"`), []byte(`"reasoningEffort":"low"`), 1)
	if err := os.WriteFile(ref.Transcript, wrongNative, 0600); err != nil {
		t.Fatal(err)
	}
	if _, err := reopened.ClaimHostWorker(material, "", ref.Session, "", ""); err == nil || !strings.Contains(err.Error(), "model/effort differs") {
		t.Fatal("different actual native selection acquired original work", err)
	}
	stateAfter, err := os.ReadFile(filepath.Join(root, EngineNamespace, f.runID, "state.json"))
	if err != nil || !bytes.Equal(stateBefore, stateAfter) {
		t.Fatal("rejected native selection changed workflow authority", err)
	}
	publish()
	directory, err := reopened.ClaimHostWorker(material, "", ref.Session, "", "")
	if err != nil || directory != reserved.Directory {
		t.Fatal("actual DSH source did not claim original material", err)
	}
	claimedState, err := os.ReadFile(filepath.Join(root, EngineNamespace, f.runID, "state.json"))
	if err != nil {
		t.Fatal(err)
	}
	claimedRequest, err := os.ReadFile(filepath.Join(directory, "native-request.json"))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := reopened.PrepareHostWorker(material, "", "another-parent", nil); err == nil || !strings.Contains(err.Error(), "current native controller cannot be verified") {
		t.Fatal("unverified DSH controller observed the claimed child", err)
	}
	if after, err := os.ReadFile(filepath.Join(directory, "native-request.json")); err != nil || !bytes.Equal(after, claimedRequest) {
		t.Fatal("unverified DSH controller changed the claimed reservation", err)
	}
	if after, err := os.ReadFile(filepath.Join(root, EngineNamespace, f.runID, "state.json")); err != nil || !bytes.Equal(after, claimedState) {
		t.Fatal("unverified DSH controller changed the claimed workflow or cost", err)
	}
	if _, err := harness.InvokeHostWorkerTool(directory, "submit", parent, json.RawMessage(`{"findings":[]}`), harness.ExecutionServices{Admit: AdmitExecution}); err == nil {
		t.Fatal("parent submitted child's result")
	}
	if _, err := harness.InvokeHostWorkerTool(directory, "submit", ref.Session, json.RawMessage(`{"findings":[]}`), harness.ExecutionServices{Admit: AdmitExecution}); err != nil {
		t.Fatal(err)
	}
	usage := map[string]any{"turn": 0, "step": 0, "usage": map[string]any{"inputTokens": 9, "cacheReadTokens": 4, "outputTokens": 3}}
	event("assistant/message", usage)
	metered, _ := json.Marshal(map[string]any{"sessionId": ref.Session, "event": map[string]any{"seq": seq - 1, "type": "assistant/message", "data": usage}})
	if err := os.WriteFile(ref.UsageTranscript, append(metered, '\n'), 0600); err != nil {
		t.Fatal(err)
	}
	event("turn/end", map[string]any{"turn": 0, "reason": map[string]any{"kind": "completed"}})
	publish()
	current, err := Open(root, f.runID)
	if err != nil {
		t.Fatal(err)
	}
	if err := current.ObserveWorkerStart(material, directory, current.HostWorkerStartEvidence); err != nil {
		t.Fatal(err)
	}
	resolve := CostSourceBridge(root, f.runID, harness.NativeResultEvidence)
	costRef := protocol.CostSourceRef{RunID: f.runID, ActionID: material.ActionID, Provider: host.DeepSeek}
	if resolved := resolve(costRef); resolved.State != protocol.CostSourceReady || resolved.Usage != (host.Usage{InputCacheMissTokens: 9, InputCacheHitTokens: 4, OutputTokens: 3}) {
		t.Fatalf("original native metering was not retained: %+v", resolved)
	}
	wrongMetered := bytes.Replace(metered, []byte(`"inputTokens":9`), []byte(`"inputTokens":900`), 1)
	if bytes.Equal(wrongMetered, metered) {
		t.Fatal("metering negative control did not alter the original usage")
	}
	if err := os.WriteFile(ref.UsageTranscript, append(wrongMetered, '\n'), 0600); err != nil {
		t.Fatal(err)
	}
	if resolved := resolve(costRef); resolved.State != protocol.CostSourceUnavailable {
		t.Fatalf("different metering projection was accepted: %+v", resolved)
	}
	if err := os.WriteFile(ref.UsageTranscript, append(metered, '\n'), 0600); err != nil {
		t.Fatal(err)
	}
	source, err := harness.HostWorkerResultSource(directory)
	if err != nil {
		t.Fatal(err)
	}
	for range 2 {
		accepted, _, err := current.SubmitWorkerResult(WorkerResultEventID(material, ""), material, directory, source, harness.NativeWorkerResultEvidence)
		if err != nil || accepted.Status != "ACCEPTED" {
			t.Fatal("original DSH source failed unified admission", accepted, err)
		}
	}
	after, err := os.ReadFile(filepath.Join(directory, "native-request.json"))
	if err != nil || !bytes.Equal(before, after) {
		t.Fatal("claim/reopen changed original request bytes", err)
	}
	if source["provider"] != "dsh" || source["identity"] != ref.Session {
		t.Fatal("native provider identity lost", source)
	}
	for _, name := range []string{"owner", "identity.json", "process.json", "exit.json"} {
		if _, err := os.Stat(filepath.Join(directory, name)); !os.IsNotExist(err) {
			t.Fatal(fmt.Sprintf("host source fabricated %s", name), err)
		}
	}
}
