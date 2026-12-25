package app

import (
	"bytes"
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"testing"

	"formal-gates/internal/engine/workflow"
	"formal-gates/internal/harness/workertest"
	"formal-gates/internal/host"
	"formal-gates/internal/settings"
)

func nativeChildApplication(t *testing.T, provider, model, effort string) (*Application, workflow.ExecutionOperation) {
	t.Helper()
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	descriptor, err := host.Lookup(provider)
	if err != nil {
		t.Fatal(err)
	}
	provider = descriptor.ID
	f, root := workerMaterialHostFacade(t, provider, controllerBinding(t, provider, "native-parent"))
	bindHostWorkerDependencies(f)
	run, err := f.Show()
	if err != nil {
		t.Fatal(err)
	}
	if _, err := settings.EditConfiguration(root, home, "project", run.Configuration.Name, nil, func(c *settings.Configuration) error {
		c.Execution = map[string]settings.ExecutionChoice{"product-review": {Provider: provider, Model: model, ReasoningEffort: effort}}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	run, err = f.Drive()
	if err != nil {
		t.Fatal(err)
	}
	for action := range run.WorkerMaterials {
		operation, err := fixtureExecution(t, f, action, controlledBy(t, f, Session{
			Provider: provider, Parent: "native-parent",
			ReceiveOperations: func() bool { return true },
			NativeStart:       func() bool { return true },
		}))
		if err != nil {
			t.Fatal(err)
		}
		return f, operation
	}
	t.Fatal("original native action missing")
	return nil, workflow.ExecutionOperation{}
}

func nativeChildFact(t *testing.T, operation workflow.ExecutionOperation, reference host.Invocation, kind workflow.ExecutionObservationKind, cause workflow.ExecutionEndCause, native any) workflow.ExecutionObservation {
	t.Helper()
	handle, err := json.Marshal(reference)
	if err != nil {
		t.Fatal(err)
	}
	fact := workflow.ExecutionObservation{Ref: operation.Ref, RequestDigest: operation.RequestDigest, Reference: workflow.NativeHandle{Provider: operation.Provider, Payload: handle}, Kind: kind, Cause: cause, Source: filepath.Join(operation.Directory, "native-observation-"+string(kind)+".json")}
	body, err := json.Marshal(struct {
		workflow.ExecutionObservation
		Native any `json:"native"`
	}{fact, native})
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(fact.Source, body, 0600); err != nil {
		t.Fatal(err)
	}
	return fact
}

func admitNativeChild(t *testing.T, f *Application, operation workflow.ExecutionOperation, fact workflow.ExecutionObservation) AdvanceResult {
	t.Helper()
	result, err := observeExecution(f, context.Background(), Session{ObserveOnly: true}, operation.Ref, fact, host.Call{Provider: operation.Provider, Session: operation.Parent})
	if err != nil {
		t.Fatal("original native callback rejected", err)
	}
	return result
}

func TestDSHHostWorkerReservationClaimAndResultSurviveReopen(t *testing.T) {
	requireEndToEnd(t)
	f, operation := nativeChildApplication(t, "dsh", `["provider","model"]`, "high")
	original := readWorkerFile(t, filepath.Join(operation.Directory, "native-request.json"))
	reference := host.Invocation{Provider: host.DeepSeek, Session: operation.Locator, Parent: operation.Parent, RunID: "native-activation", Transcript: filepath.Join(operation.Directory, "native-session.jsonl"), UsageTranscript: filepath.Join(operation.Directory, "native-events.jsonl")}
	var source bytes.Buffer
	write := func(value any) {
		t.Helper()
		if err := json.NewEncoder(&source).Encode(value); err != nil {
			t.Fatal(err)
		}
	}
	write(map[string]any{"header": map[string]any{"id": reference.Session, "parentSession": reference.Parent, "origin": "subagent", "isSeeded": false, "cwd": operation.Workspace}, "inheritedEventCount": 0})
	seq := 0
	event := func(kind string, data any) {
		write(map[string]any{"sessionId": reference.Session, "event": map[string]any{"seq": seq, "type": kind, "data": data}})
		seq++
	}
	event("turn/start", map[string]any{"turn": 0})
	event("subagent/descriptor", map[string]any{"version": 3, "mode": "continuable"})
	event("approval/policy", map[string]any{"policy": "ask"})
	event("sandbox/mode", map[string]any{"mode": "workspace-write"})
	event("request/header", map[string]any{"header": map[string]any{"config": map[string]any{"provider": "provider", "model": "model", "reasoningEffort": "high"}}})
	publish := func() {
		t.Helper()
		if err := os.WriteFile(reference.Transcript, source.Bytes(), 0600); err != nil {
			t.Fatal(err)
		}
	}
	publish()
	if err := os.WriteFile(reference.UsageTranscript, nil, 0600); err != nil {
		t.Fatal(err)
	}
	started := nativeChildFact(t, operation, reference, workflow.ExecutionStarted, "", map[string]any{"id": reference.Session, "runId": reference.RunID})
	if _, err := observeExecution(f, context.Background(), Session{ObserveOnly: true}, operation.Ref, started, host.Call{Provider: operation.Provider, Session: "another-parent"}); err == nil {
		t.Fatal("foreign parent registered original child")
	}
	admitNativeChild(t, f, operation, started)
	f, err := f.dependencies.Open(f.root, f.runID)
	if err != nil {
		t.Fatal(err)
	}
	repeated, err := fixtureExecution(t, f, operation.Material.ActionID)
	if err != nil || repeated.Ref != operation.Ref || repeated.Kind != workflow.ExecutionObserve {
		t.Fatal("reopen dispatched another native child", err)
	}
	before, _ := f.engine.Load()
	wrong := bytes.Replace(source.Bytes(), []byte(`"reasoningEffort":"high"`), []byte(`"reasoningEffort":"low"`), 1)
	if err := os.WriteFile(reference.Transcript, wrong, 0600); err != nil {
		t.Fatal(err)
	}
	if _, err := workertest.Tool(operation.Directory, "submit", reference.Session, json.RawMessage(`{"findings":[]}`), hostWorkerServices(f)); err == nil {
		t.Fatal("different actual selection acquired write qualification")
	}
	after, _ := f.engine.Load()
	if before.Revision != after.Revision {
		t.Fatal("invalid actual selection changed authoritative state")
	}
	publish()
	if _, err := workertest.Tool(operation.Directory, "submit", reference.Parent, json.RawMessage(`{"findings":[]}`), hostWorkerServices(f)); err == nil {
		t.Fatal("parent submitted child's result")
	}
	if _, err := workertest.Tool(operation.Directory, "submit", reference.Session, json.RawMessage(`{"findings":[]}`), hostWorkerServices(f)); err != nil {
		t.Fatal(err)
	}
	usage := map[string]any{"turn": 0, "step": 0, "usage": map[string]any{"inputTokens": 9, "cacheReadTokens": 4, "outputTokens": 3}}
	event("assistant/message", usage)
	metered, _ := json.Marshal(map[string]any{"sessionId": reference.Session, "event": map[string]any{"seq": seq - 1, "type": "assistant/message", "data": usage}})
	if err := os.WriteFile(reference.UsageTranscript, append(metered, '\n'), 0600); err != nil {
		t.Fatal(err)
	}
	event("turn/end", map[string]any{"turn": 0, "reason": map[string]any{"kind": "completed"}})
	publish()
	ended := nativeChildFact(t, operation, reference, workflow.ExecutionEnded, workflow.ExecutionCompleted, map[string]any{"id": reference.Session, "runId": reference.RunID, "stopReason": "completed"})
	admitNativeChild(t, f, operation, ended)
	before, _ = f.engine.Load()
	admitNativeChild(t, f, operation, ended)
	after, err = f.engine.Load()
	if err != nil || before.Revision != after.Revision || after.State.Results[operation.Material.ActionID].Execution != operation.Ref {
		t.Fatal("DSH original result or replay changed", err)
	}
	assertHostWorkerCost(t, f, after.State, operation.Ref, host.Usage{InputCacheMissTokens: 9, InputCacheHitTokens: 4, OutputTokens: 3})
	if !bytes.Equal(original, readWorkerFile(t, filepath.Join(operation.Directory, "native-request.json"))) {
		t.Fatal("native request changed on registration or reopen")
	}
	for _, name := range []string{"owner", "identity.json", "process.json", "exit.json"} {
		if _, err := os.Stat(filepath.Join(operation.Directory, name)); !os.IsNotExist(err) {
			t.Fatal("native child fabricated runner evidence", name, err)
		}
	}
}
