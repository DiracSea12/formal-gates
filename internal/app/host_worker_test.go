package app

import (
	"bytes"
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"formal-gates/internal/app/runstate"
	developmentplan "formal-gates/internal/engine/plan"
	"formal-gates/internal/engine/testkit"
	"formal-gates/internal/engine/worker"
	"formal-gates/internal/engine/workflow"
	"formal-gates/internal/harness"
	"formal-gates/internal/harness/workertest"
	"formal-gates/internal/host"
	"formal-gates/internal/settings"
)

func writeHostWorkerRollout(t *testing.T, home, session, parent, turn, model, effort string, locators ...string) string {
	t.Helper()
	path := filepath.Join(home, "sessions", "2026", "10", "22", "rollout-local-"+session+".jsonl")
	if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
		t.Fatal(err)
	}
	agentPath := "/root/original-worker"
	if len(locators) != 0 {
		agentPath = "/root/" + locators[0]
	}
	records := []map[string]any{
		{"type": "session_meta", "payload": map[string]any{"id": session, "source": map[string]any{"subagent": map[string]any{"thread_spawn": map[string]any{"parent_thread_id": parent, "agent_path": agentPath}}}}},
		{"type": "event_msg", "payload": map[string]any{"type": "task_started", "turn_id": turn}},
		{"type": "turn_context", "payload": map[string]any{"turn_id": turn, "model": model, "effort": effort}},
		{"type": "token_usage_record", "payload": map[string]any{"thread_id": session, "turn_id": turn, "response_id": "response-" + session, "usage": map[string]any{"input_tokens": 13, "cached_input_tokens": 5, "output_tokens": 3}, "thread_token_usage": map[string]any{"input_tokens": 13, "cached_input_tokens": 5, "output_tokens": 3}}},
	}
	var data bytes.Buffer
	for _, record := range records {
		body, err := json.Marshal(record)
		if err != nil {
			t.Fatal(err)
		}
		data.Write(body)
		data.WriteByte('\n')
	}
	if err := os.WriteFile(path, data.Bytes(), 0600); err != nil {
		t.Fatal(err)
	}
	return path
}

// recordedHostWorker admits the exact persisted native source through the public observation boundary.
func recordedHostWorker(t *testing.T, f *Application, operation workflow.ExecutionOperation, reference host.Invocation) AdvanceResult {
	t.Helper()
	result, err := observeHostWorker(f, operation, reference)
	if err != nil {
		t.Fatal("original native creation was not admitted", err)
	}
	return result
}

func observeHostWorker(f *Application, operation workflow.ExecutionOperation, reference host.Invocation) (AdvanceResult, error) {
	handle, err := json.Marshal(reference)
	if err != nil {
		return AdvanceResult{}, err
	}
	fact := workflow.ExecutionObservation{Ref: operation.Ref, RequestDigest: operation.RequestDigest, Reference: workflow.NativeHandle{Provider: operation.Provider, Payload: handle}}
	return observeExecution(f, context.Background(), Session{ObserveOnly: true}, operation.Ref, fact, host.Call{Provider: operation.Provider, Session: operation.Parent})
}

func bindHostWorkerDependencies(f *Application) {
	var services harness.ExecutionServices
	dependencies := f.dependencies
	dependencies.NativeExecutionBinding = harness.NativeBinding
	dependencies.NativeStartVerifier = harness.VerifyNativeStart
	dependencies.NativeUsageSource = harness.NativeUsageSource
	dependencies.WorkerResultEvidence = func(provider, directory string, source map[string]any) (worker.ResultSource, error) {
		return harness.NativeWorkerResultEvidence(provider, directory, source, services)
	}
	dependencies.VerifyExecutionObservation = func(operation workflow.ExecutionOperation, fact workflow.ExecutionObservation, caller host.Call) (workflow.ExecutionObservation, error) {
		return harness.VerifyExecutionObservation(operation, fact, caller, services)
	}
	dependencies.PerformExecution = func(ctx context.Context, operation workflow.ExecutionOperation) (workflow.ExecutionObservation, error) {
		return harness.PerformExecution(ctx, operation, services)
	}
	f.dependencies = dependencies
	services = hostWorkerServices(f)
}

func hostWorkerServices(f *Application) harness.ExecutionServices {
	dependencies := f.dependencies
	return harness.ExecutionServices{Observed: dependencies.ExecutionObserved, Reference: dependencies.ExecutionReference, Context: dependencies.ExecutionContext, RecordWrites: dependencies.RecordWorkerWrites, AdmitWorkspace: dependencies.AdmitWorkspaceExecution, Messages: dependencies.NativeTaskMessages, ReadMessage: dependencies.ReadNativeMessage, ReceiptMessage: dependencies.RecordNativeMessage, EvidenceWindow: dependencies.WorkerEvidenceWindow, Payload: dependencies.NativeMessagePayload, WorkspacePaths: dependencies.WorkerWorkspacePaths}
}

func codexWorkerSource(t *testing.T, operation workflow.ExecutionOperation, session, turn string) host.Invocation {
	t.Helper()
	model, effort := operation.Choice.Model, operation.Choice.ReasoningEffort
	if model == "" {
		model = "worker-model"
	}
	if effort == "" {
		effort = "high"
	}
	path := writeHostWorkerRollout(t, t.TempDir(), session, operation.Parent, turn, model, effort, operation.Locator)
	return host.Invocation{Provider: host.Codex, Session: session, Parent: operation.Parent, Transcript: path, AgentPath: "/root/" + operation.Locator}
}

func TestHostWorkerClaimCompetitionRetainsWinningOriginalSource(t *testing.T) {
	requireEndToEnd(t)
	const parent = "11111111-1111-4111-8111-111111111111"
	f, root, material := hostWorkerFacade(t, parent)
	nativeHome := t.TempDir()
	hostWorkerClaimCompetition(t, f, root, material, nativeHome, parent)
}

func hostWorkerFacade(t *testing.T, parent string) (*Application, string, workflow.WorkerMaterial) {
	t.Helper()
	isolatedHome := t.TempDir()
	t.Setenv("HOME", isolatedHome)
	t.Setenv("USERPROFILE", isolatedHome)
	f, root := workerMaterialHostFacade(t, "codex", OwnerBinding{Session: parent})
	bindHostWorkerDependencies(f)
	run, err := f.Show()
	if err != nil {
		t.Fatal(err)
	}
	home, err := os.UserHomeDir()
	if err != nil {
		t.Fatal(err)
	}
	if _, err := settings.EditConfiguration(root, home, "project", run.Configuration.Name, nil, func(c *settings.Configuration) error {
		c.Execution = map[string]settings.ExecutionChoice{"product-review": {Provider: "codex", Model: "worker-model", ReasoningEffort: "high"}}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	run, err = f.Drive()
	if err != nil {
		t.Fatal(err)
	}
	var material workflow.WorkerMaterial
	for _, value := range run.WorkerMaterials {
		material = value
	}
	if material.Path == "" {
		t.Fatal("no original product worker")
	}
	return f, root, material
}

func hostWorkerClaimCompetition(t *testing.T, f *Application, root string, material workflow.WorkerMaterial, nativeHome, parent string) {
	t.Helper()
	operation, err := fixtureExecution(t, f, material.ActionID)
	if err != nil {
		t.Fatal(err)
	}
	requestPath := filepath.Join(operation.Directory, "native-request.json")
	original, err := os.ReadFile(requestPath)
	if err != nil || !bytes.Equal(original, operation.Request) {
		t.Fatal("native request differs from its signed bytes", err)
	}
	for _, test := range []struct{ name, session, parent, model, effort string }{
		{"different-parent", "66666666-6666-4666-8666-666666666666", "99999999-9999-4999-8999-999999999999", "worker-model", "high"},
		{"different-model", "77777777-7777-4777-8777-777777777777", parent, "other-model", "high"},
		{"different-effort", "88888888-8888-4888-8888-888888888888", parent, "worker-model", "low"},
	} {
		t.Run(test.name, func(t *testing.T) {
			path := writeHostWorkerRollout(t, nativeHome, test.session, test.parent, "native-turn", test.model, test.effort, operation.Locator)
			ref := host.Invocation{Provider: host.Codex, Parent: test.parent, Session: test.session, Transcript: path, AgentPath: "/root/" + operation.Locator}
			if _, err := observeHostWorker(f, operation, ref); err == nil {
				t.Fatal("unrelated native facts claimed original work")
			}
		})
	}
	children := []string{"22222222-2222-4222-8222-222222222222", "33333333-3333-4333-8333-333333333333"}
	refs := make([]host.Invocation, len(children))
	for i, child := range children {
		refs[i] = codexWorkerSource(t, operation, child, "original-turn")
	}
	type registration struct {
		reference host.Invocation
		err       error
	}
	start := make(chan struct{})
	results := make(chan registration, len(refs))
	for _, reference := range refs {
		go func() {
			<-start
			_, err := observeHostWorker(f, operation, reference)
			results <- registration{reference, err}
		}()
	}
	close(start)
	var winner host.Invocation
	failed := 0
	for range refs {
		result := <-results
		if result.err != nil {
			failed++
			continue
		}
		if winner.Session != "" {
			t.Fatal("two original children registered for one execution")
		}
		winner = result.reference
	}
	if winner.Session == "" || failed != 1 {
		t.Fatalf("original registration competition: winner=%+v failed=%d", winner, failed)
	}
	f, err = f.dependencies.Open(root, f.runID)
	if err != nil {
		t.Fatal(err)
	}
	recordedHostWorker(t, f, operation, winner)
	before, err := f.engine.Load()
	if err != nil {
		t.Fatal(err)
	}
	recordedHostWorker(t, f, operation, winner)
	after, err := f.engine.Load()
	if err != nil {
		t.Fatal(err)
	}
	if before.Revision != after.Revision {
		t.Fatal("duplicate original registration changed state")
	}
	_, registeredExecution, err := after.State.Execution(operation.Ref)
	if err != nil {
		t.Fatal(err)
	}
	assertHostWorkerMaterial(t, operation, winner, registeredExecution.Reference, hostWorkerServices(f))
	for _, reference := range refs {
		if reference.Session != winner.Session {
			if _, err := observeHostWorker(f, operation, reference); err == nil {
				t.Fatal("different child replaced original winner")
			}
		}
	}
	for _, method := range []string{"requirement", "requirement"} {
		if _, err := workertest.Tool(operation.Directory, "workspace", winner.Session, json.RawMessage(`{"action":"`+method+`"}`), hostWorkerServices(f)); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := workertest.Tool(operation.Directory, "submit", winner.Session, json.RawMessage(`{"findings":[]}`), hostWorkerServices(f)); err != nil {
		t.Fatal(err)
	}
	usageSource := f.dependencies.NativeUsageSource
	usageReads := 0
	f.dependencies.NativeUsageSource = func(provider, directory string, handle workflow.NativeHandle, request []byte) (string, error) {
		usageReads++
		return usageSource(provider, directory, handle, request)
	}
	appendHostWorkerRecord(t, winner.Transcript, "event_msg", map[string]any{"type": "task_complete", "turn_id": "original-turn"})
	recordedHostWorker(t, f, operation, winner)
	before, err = f.engine.Load()
	if err != nil {
		t.Fatal(err)
	}
	recordedHostWorker(t, f, operation, winner)
	after, err = f.engine.Load()
	if err != nil {
		t.Fatal(err)
	}
	_, execution, err := after.State.Execution(operation.Ref)
	if err != nil || before.Revision != after.Revision || execution.Termination() == nil || execution.Termination().Cause != workflow.ExecutionCompleted || after.State.Results[material.ActionID].Execution != operation.Ref {
		t.Fatal("original native result, end or replay changed", err)
	}
	if body, err := os.ReadFile(requestPath); err != nil || !bytes.Equal(original, body) {
		t.Fatal("registration or observation rewrote signed request", err)
	}
	for _, name := range []string{"owner", "process.json", "exit.json", "identity.json"} {
		if _, err := os.Stat(filepath.Join(operation.Directory, name)); !os.IsNotExist(err) {
			t.Fatal("native child fabricated independent source", name, err)
		}
	}
	assertHostWorkerCost(t, f, after.State, operation.Ref, host.Usage{InputCacheMissTokens: 8, InputCacheHitTokens: 5, OutputTokens: 3})
	if usageReads != 0 {
		t.Fatalf("cost re-verified the same observed child %d times", usageReads)
	}
	if path, reason := execution.Termination().UsageSource(); path != "" || reason != "" {
		t.Fatal("transient usage source survived native observation admission", path, reason)
	}
}

func assertHostWorkerCost(t *testing.T, f *Application, state *workflow.State, ref workflow.ExecutionRef, usage host.Usage) {
	t.Helper()
	if !state.ExecutionCostSettled(ref.ExecutionID) {
		t.Fatalf("original execution %s has no settled transcript cost: %+v", ref.ExecutionID, state.Cost)
	}
	want := workflow.DispatchCost{
		Target: ref.Task.String(), Kind: "action", Source: workflow.CostTranscript,
		InputCacheHitTokens: usage.InputCacheHitTokens, InputCacheMissTokens: usage.InputCacheMissTokens,
		TotalInputTokens: usage.InputCacheHitTokens + usage.InputCacheMissTokens, OutputTokens: usage.OutputTokens,
	}
	ledger := state.Cost
	if len(ledger.Dispatches) != 1 || ledger.Dispatches[ref.ExecutionID] != want ||
		ledger.TotalInputTokens != want.TotalInputTokens || ledger.InputCacheHitTokens != want.InputCacheHitTokens ||
		ledger.InputCacheMissTokens != want.InputCacheMissTokens || ledger.OutputTokens != want.OutputTokens {
		t.Fatalf("original execution %s was not charged exactly once: %+v, want %+v", ref.ExecutionID, ledger, want)
	}
	run, err := f.Show()
	if err != nil || !reflect.DeepEqual(run.Cost, ledger) {
		t.Fatalf("public cost differs from the settled ledger: %+v, want %+v, error=%v", run.Cost, ledger, err)
	}
}

func assertHostWorkerMaterial(t *testing.T, operation workflow.ExecutionOperation, winner host.Invocation, reference workflow.NativeHandle, services harness.ExecutionServices) {
	t.Helper()
	var registered host.Invocation
	if err := json.Unmarshal(reference.Payload, &registered); err != nil || reference.Provider != operation.Provider || registered.Provider != winner.Provider || registered.Session != winner.Session || registered.Parent != winner.Parent || registered.Transcript != winner.Transcript || registered.AgentPath != winner.AgentPath {
		t.Fatal("current material source differs from the winning native child", registered, err)
	}
	issued, err := readWorkerMaterial(operation.Material)
	if err != nil {
		t.Fatal(err)
	}
	request := fixtureNativeRequest(t, operation)
	signed, ok := request["prompt"].(string)
	if !ok || signed != fixturePrompt(t, operation, issued) || len(issued.Input.SourceRefs) != 0 {
		t.Fatal("signed prompt differs from the original material before child registration")
	}
	index, err := workertest.Tool(operation.Directory, "workspace", winner.Session, json.RawMessage(`{"action":"context","section":"inputs"}`), services)
	if err != nil {
		t.Fatal(err)
	}
	var source any
	if err := json.Unmarshal(contextBody(t, index.(map[string]any), "inputs", 1), &source); err != nil || !jsonValuesEqual(source, map[string]any{"records": []any{}}) {
		t.Fatal("registered source missing from the original workspace context", index, err)
	}
	for _, instruction := range []string{"operation=workspace", "operation=submit", "operation=input"} {
		if !strings.Contains(signed, instruction) {
			t.Fatal("the first prompt does not tell the child how to call its tools", instruction)
		}
	}
}

func appendHostWorkerRecord(t *testing.T, path, kind string, payload any) {
	t.Helper()
	body, err := json.Marshal(map[string]any{"type": kind, "payload": payload})
	if err != nil {
		t.Fatal(err)
	}
	file, err := os.OpenFile(path, os.O_APPEND|os.O_WRONLY, 0600)
	if err != nil {
		t.Fatal(err)
	}
	_, err = file.Write(append(body, '\n'))
	closeErr := file.Close()
	if err != nil || closeErr != nil {
		t.Fatal(err, closeErr)
	}
}

func TestHostWorkerInterruptionRetainsMessagesAndOriginalDuty(t *testing.T) {
	requireEndToEnd(t)
	f, root, material := hostWorkerFacade(t, messageParent)
	operation, err := fixtureExecution(t, f, material.ActionID)
	if err != nil {
		t.Fatal(err)
	}
	original := codexWorkerSource(t, operation, messageChild, messageTurn)
	recordedHostWorker(t, f, operation, original)
	queued, err := f.QueueWorkerMessage(1, "Original supplementary text")
	if err != nil {
		t.Fatal(err)
	}
	flight, err := f.QueueWorkerMessage(1, "Original in-flight text")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.engine.ClaimTaskMessage(operation.Ref, runstate.Observation{}, false, flight.ID, nil); err != nil {
		t.Fatal(err)
	}
	appendHostWorkerRecord(t, original.Transcript, "event_msg", map[string]any{"type": "turn_aborted", "turn_id": messageTurn, "reason": "host interrupted"})
	recordedHostWorker(t, f, operation, original)
	f, err = f.dependencies.Open(root, f.runID)
	if err != nil {
		t.Fatal(err)
	}
	replacement, err := fixtureExecution(t, f, material.ActionID)
	if err != nil || replacement.Ref.AttemptID != operation.Ref.AttemptID || replacement.Ref.ExecutionID == operation.Ref.ExecutionID {
		t.Fatal("interruption lost original obligation", err)
	}
	next := codexWorkerSource(t, replacement, "66666666-aaaa-4666-8666-666666666666", "replacement-turn")
	recordedHostWorker(t, f, replacement, next)
	if _, err := f.WorkerExecution(operation.Ref, host.Call{Provider: host.Codex, Session: messageChild}); err == nil {
		t.Fatal("retired original caller obtained write qualification")
	}
	if _, err := f.WorkerExecution(replacement.Ref, host.Call{Provider: host.Codex, Session: messageChild}); err == nil {
		t.Fatal("original caller selected replacement tools")
	}
	if _, err := f.WorkerExecution(replacement.Ref, host.Call{Provider: host.Codex, Session: next.Session}); err != nil {
		t.Fatal(err)
	}
	snapshot, _ := f.engine.Load()
	if snapshot.State.TaskMessages[queued.ID].Text != queued.Text || snapshot.State.TaskMessages[queued.ID].Read || snapshot.State.TaskMessages[flight.ID].Read {
		t.Fatal("interruption lost original text or fabricated read")
	}
	source, _ := json.Marshal(map[string]any{"method": "send_message", "arguments": map[string]any{"target": original.AgentPath, "message": flight.Text}, "returned": true, "result": ""})
	current, err := f.ExecutionOperation(operation.Ref)
	if err != nil {
		t.Fatal(err)
	}
	ack := workflow.ExecutionObservation{Ref: operation.Ref, RequestDigest: operation.RequestDigest, Reference: current.Reference, Kind: workflow.ExecutionMessageAccepted, MessageID: flight.ID, Source: string(source)}
	if _, err := observeExecution(f, context.Background(), Session{ObserveOnly: true}, operation.Ref, ack, host.Call{Provider: host.Codex, Session: operation.Parent}); err != nil {
		t.Fatal("late original send acknowledgement lost its recipient", err)
	}
	snapshot, _ = f.engine.Load()
	if actual := snapshot.State.TaskMessages[flight.ID]; actual.Status != "ACCEPTED" || actual.Execution != operation.Ref || actual.Read {
		t.Fatal("late native ACK changed original read or recipient", actual)
	}
	if _, err := workertest.Tool(replacement.Directory, "submit", next.Session, json.RawMessage(`{"findings":[]}`), hostWorkerServices(f)); err != nil {
		t.Fatal(err)
	}
	appendHostWorkerRecord(t, next.Transcript, "event_msg", map[string]any{"type": "task_complete", "turn_id": "replacement-turn"})
	recordedHostWorker(t, f, replacement, next)
	snapshot, _ = f.engine.Load()
	if snapshot.State.Results[material.ActionID].Execution != replacement.Ref || snapshot.State.Attempts[operation.Ref.AttemptID].BusinessFailures != 0 {
		t.Fatal("replacement lost normal result admission or budget")
	}
}

func TestHostWorkerTerminationRequiresNativeTerminalFact(t *testing.T) {
	requireEndToEnd(t)
	f, _, material := hostWorkerFacade(t, messageParent)
	operation, err := fixtureExecution(t, f, material.ActionID)
	if err != nil {
		t.Fatal(err)
	}
	reference := codexWorkerSource(t, operation, messageChild, messageTurn)
	recordedHostWorker(t, f, operation, reference)
	run := abortHostWorker(t, f)
	var control workflow.HostActionIntent
	for _, intent := range run.AdapterIntents {
		if intent.Terminate != nil && intent.Terminate.Execution == operation.Ref {
			control = intent
		}
	}
	if control.ActionID == "" {
		t.Fatal("abort did not issue original execution stop")
	}
	recordedHostWorker(t, f, operation, reference)
	snapshot, _ := f.engine.Load()
	if snapshot.State.ReconciledEffects[control.ActionID].Status == "FULFILLED" {
		t.Fatal("stop request replaced original terminal evidence")
	}
	appendHostWorkerRecord(t, reference.Transcript, "event_msg", map[string]any{"type": "turn_aborted", "turn_id": messageTurn, "reason": "interrupted"})
	recordedHostWorker(t, f, operation, reference)
	snapshot, err = f.currentOrTerminalState()
	if err != nil || snapshot.State.ReconciledEffects[control.ActionID].Status != "FULFILLED" {
		t.Fatal("native terminal did not fulfil its exact stop", err)
	}
	run, err = f.Drive()
	if err != nil || run.Status != "ABORTED" {
		t.Fatal("native termination did not finish original abort", run.Status, err)
	}
}

func TestHostWorkerMaterialKeepsItsTaskAfterPeerCompletion(t *testing.T) {
	requireEndToEnd(t)
	if testkit.RunNativePackageTest(t) {
		return
	}
	isolated := t.TempDir()
	t.Setenv("HOME", isolated)
	t.Setenv("USERPROFILE", isolated)
	plan := commandPlan()
	independent := commandPlan().Batches[0]
	independent.ID, independent.Artifacts = "independent", []string{"independent.go"}
	independent.Subtasks = []developmentplan.DevelopmentSubtask{{ID: "utility", Description: "Deliver the independent utility"}}
	plan.Batches = append(plan.Batches, independent)
	d := nativeMasterDriver(t)
	passPreDevelopmentReviews(t, d, plan)

	d.confirmRoute(routeDecisionForGates([]string{"quality"}))
	d.drive()
	// Independent units share the run's development workspace and are issued
	// one after another; each keeps its own original material.
	first, input := planBatchAction(d, "command")
	firstRef := d.run.WorkerMaterials[first]
	if err := os.WriteFile(filepath.Join(input.Workspace.Path, "app.go"), []byte("package main\nfunc main() { println(\"ready\") }\n"), 0600); err != nil {
		t.Fatal(err)
	}
	d.business(first, workflow.ValidationResult{Binding: input.Binding, Status: "PASS", Development: batchEvidence(input)})
	d.drive()
	passDevelopmentBatchGates(d)
	second, _ := planBatchAction(d, "independent")
	secondRef := d.run.WorkerMaterials[second]
	if firstRef.Path == secondRef.Path || firstRef.ActionID == secondRef.ActionID {
		t.Fatal("serial tasks did not retain distinct original materials")
	}
	if _, err := readWorkerMaterial(firstRef); err != nil {
		t.Fatal("a later dispatch changed the completed original material", err)
	}
	reader, err := testDependencies().Open(d.f.root, d.f.runID)
	if err != nil {
		t.Fatal(err)
	}
	operation, err := fixtureExecution(t, reader, second)
	if err != nil || operation.Material != secondRef {
		t.Fatal("late worker did not retain its exact issued task", operation.Material, err)
	}
	request := fixtureNativeRequest(t, operation)
	var binding struct {
		Engine struct {
			WorkerMaterial workflow.WorkerMaterial `json:"workerMaterial"`
		} `json:"engine"`
	}
	body, _ := json.Marshal(request)
	if err := json.Unmarshal(body, &binding); err != nil || binding.Engine.WorkerMaterial != secondRef {
		t.Fatal("stable path selected another task", err)
	}
}

func TestHostWorkerRejectsUnsupportedOptionsBeforeNativeClaim(t *testing.T) {
	requireEndToEnd(t)
	f, root, original := hostWorkerFacade(t, originalParentSession)
	run, err := f.Show()
	if err != nil {
		t.Fatal(err)
	}
	home, err := os.UserHomeDir()
	if err != nil {
		t.Fatal(err)
	}
	if _, err := settings.EditConfiguration(root, home, "project", run.Configuration.Name, nil, func(configuration *settings.Configuration) error {
		choice := configuration.Execution["product-review"]
		choice.Options = map[string]string{"service_tier": "fast"}
		configuration.Execution["product-review"] = choice
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if _, err = f.Drive(); err != nil {
		t.Fatal(err)
	}
	operation, err := fixtureExecution(t, f, original.ActionID)
	if err == nil || !strings.Contains(err.Error(), "HOST_OPTIONS_UNAVAILABLE") {
		t.Fatal("same-host route accepted unsupported configured options", operation.Choice, err)
	}
	snapshot, loadErr := f.engine.Load()
	if loadErr != nil {
		t.Fatal(loadErr)
	}
	for _, attempt := range snapshot.State.Attempts {
		for _, execution := range attempt.Executions {
			if execution.ClaimRevision != 0 {
				t.Fatal("unsupported native selection claimed Start")
			}
		}
	}
}

// observeExecution admits an observed native fact and advances the run, as the
// worker entry does.
func observeExecution(f *Application, ctx context.Context, session Session, ref workflow.ExecutionRef, fact workflow.ExecutionObservation, caller host.Call) (AdvanceResult, error) {
	event, err := f.ExecutionObservation(ref, fact, caller)
	if err != nil {
		return AdvanceResult{}, err
	}
	return f.AdmitAndAdvance(ctx, session, event)
}
