package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"formal-gates/internal/app"
	"formal-gates/internal/engine/definition"
	"formal-gates/internal/engine/testkit"
	"formal-gates/internal/engine/workflow"
	"formal-gates/internal/harness"
	"formal-gates/internal/host"
	"formal-gates/internal/prompts"
	"formal-gates/internal/settings"
	"formal-gates/internal/validate"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"
)

const codexCodeModeTransport = host.CodexCodeModeTransport

func codexConsumer(t *testing.T) (*app.Application, string, IO) {
	t.Helper()
	return nativeConsumer(t, host.Codex, "worker-model", "high")
}

func nativeDriveCaller(t *testing.T, provider string) (*app.Application, IO) {
	t.Helper()
	nativeReviewHome(t)
	root := testkit.ShortRoot(t)
	saveReviewOnlyConfiguration(t, root)
	if _, err := settings.EditConfiguration(root, os.Getenv("HOME"), "project", "仅评审", nil, func(c *settings.Configuration) error {
		c.Execution = map[string]settings.ExecutionChoice{"product-review": {Provider: provider, Model: "worker-model", ReasoningEffort: "high"}}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	owner := app.OwnerBinding{Session: feedbackParent}
	f := startAdmittedEngineRunForOwner(t, root, provider, owner, nil)
	call := host.Call{Provider: provider, Session: owner.Session, Source: host.CallSource{Session: owner.Session}}
	if provider == host.Codex {
		call = codexControllerCall(t, f, owner.Session)
	}
	return f, IO{Application: f.Dependencies(), Services: testExecutionServices(), Context: t.Context(), owner: &owner, nativeSource: &call.Source, nativeCall: &call}
}

func TestCodexStartRequiresTheInstalledControllerProgram(t *testing.T) {
	f, streams := nativeDriveCaller(t, host.Codex)
	root := f.Root()
	call := writeCodexControllerCell(t, f, streams.nativeCall.Session, "ordinary-cell", "text('ordinary tool call')")
	streams.nativeCall = &call
	view, err := callConfirmationTool("drive", json.RawMessage(`{}`), streams, nil, root, "")
	if err != nil {
		t.Fatal(err)
	}
	ordinary := hostAnswer(t, view, nil)
	if len(ordinary.Operations) != 0 {
		t.Fatalf("ordinary call returned %d operations", len(ordinary.Operations))
	}
	for _, attempt := range nativeConsumerState(t, f).Attempts {
		if len(attempt.Executions) != 0 || attempt.BusinessFailures != 0 {
			t.Fatalf("ordinary call consumed the duty: %+v", attempt)
		}
	}

	_, entry, found := strings.Cut(ordinary.text, "```js\n")
	code, _, complete := strings.Cut(entry, "\n```")
	if !found || !complete {
		t.Fatal("drive did not return the complete controller cell", ordinary.text)
	}
	call = writeCodexControllerCell(t, f, call.Session, "returned-cell", code)
	streams.nativeCall = &call
	first, err := consumeWorkflow(streams, f, root, f.RunID())
	if err != nil {
		t.Fatal(err)
	}
	start := originalOperation(t, first.Operations, workflow.ExecutionStart)
	if start.Parent != call.Session || start.StartDelivery == 0 {
		t.Fatalf("installed driver did not claim the original duty: %+v", start)
	}
	t.Run("dispatch", func(t *testing.T) {
		node, err := exec.LookPath("node")
		if err != nil {
			t.Skip("Node.js is unavailable")
		}
		program, err := programSourceResult(json.RawMessage(`{}`))
		if err != nil {
			t.Fatal(err)
		}
		cmd := exec.Command(node, "../validate/testdata/codex_parent_entry.test.mjs")
		cmd.Stdin = bytes.NewReader(mustJSON(t, map[string]any{"code": code, "served": map[string]any{"content": []any{map[string]string{"type": "text", "text": program.Text}}, "structuredContent": program.Program}, "operation": start}))
		if output, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("controller cell dispatch: %v\n%s", err, output)
		}
	})
	call = writeCodexControllerCell(t, f, call.Session, "observer-cell", "text('ordinary observer')")
	streams.nativeCall = &call
	observed, err := consumeWorkflow(streams, f, root, f.RunID())
	if err != nil {
		t.Fatal(err)
	}
	operation := originalOperation(t, observed.Operations, workflow.ExecutionObserve)
	if operation.Ref != start.Ref || operation.StartDelivery != start.StartDelivery {
		t.Fatalf("ordinary observer replaced the original native start: %+v", operation)
	}
}

func TestProgramSourceCodeIsTheControllerCell(t *testing.T) {
	const placeholder = "<JSON string containing the input object>"
	served, err := programSourceResult(json.RawMessage(`{}`))
	if err != nil {
		t.Fatal(err)
	}
	instruction, code, _ := strings.Cut(served.Text, "\n```js\n")
	code = strings.TrimSuffix(code, "\n```")
	if served.Program.(map[string]string)["source"] != validate.CodexWorkerProgram() || code != host.CodexWorkerCell(placeholder) {
		t.Fatal("program_source does not serve the installed driver and the controller cell")
	}
	if !strings.Contains(instruction, "Only replace "+placeholder+" with JSON.stringify(JSON.stringify(input))") ||
		!strings.Contains(instruction, "do not paste or eval the source yourself") ||
		strings.Contains(instruction, "<installed source>") || strings.Contains(instruction, "sourceTool") {
		t.Fatalf("program_source instruction does not describe the controller cell: %s", instruction)
	}

	f, root, streams := codexConsumer(t)
	input := mustJSON(t, map[string]string{"root": root})
	call := writeCodexControllerCell(t, f, streams.nativeCall.Session, "served-cell", strings.Replace(code, placeholder, string(mustJSON(t, string(input))), 1))
	streams.nativeCall = &call
	value, err := consumeWorkflow(streams, f, root, "native-consumer")
	if err != nil {
		t.Fatal(err)
	}
	if start := originalOperation(t, value.Operations, workflow.ExecutionStart); start.Parent != call.Session || start.StartDelivery == 0 {
		t.Fatalf("the filled program_source cell did not claim the original duty: %+v", start)
	}
}

func TestCodexDriverWithoutChildToolsLeavesOriginalDutyForAvailableReceiver(t *testing.T) {
	f, root, receiver := codexConsumer(t)
	metadata := mustJSON(t, map[string]any{
		"itemId": receiver.nativeCall.ItemID, "callId": receiver.nativeCall.CallID,
		"x-codex-turn-metadata": map[string]string{"thread_id": receiver.nativeCall.Session, "turn_id": receiver.nativeCall.Turn},
	})
	_, source, _, err := workflowRequestSource(context.Background(), "drive", json.RawMessage(`{"source":{"transport":"codex-code-mode","childOperationsUnavailable":true}}`), json.RawMessage(metadata))
	if err != nil {
		t.Fatal(err)
	}
	unavailable := receiver
	unavailable.nativeSource = source
	unavailable.nativeMetadata = json.RawMessage(metadata)
	unavailable.nativeCall = nil
	before := nativeConsumerState(t, f)
	value, err := consumeWorkflow(unavailable, f, root, before.RunID)
	if err != nil {
		t.Fatal(err)
	}
	if len(value.Operations) != 0 || value.Boundary != workflowBlocked {
		t.Fatalf("driver without child tools received %d operations at %s", len(value.Operations), value.Boundary)
	}
	deferred := nativeConsumerState(t, f)
	for _, attempt := range deferred.Attempts {
		if len(attempt.Executions) != 0 || attempt.BusinessFailures != 0 {
			t.Fatalf("unavailable receiver consumed the original duty: %+v", attempt)
		}
	}
	value, err = consumeWorkflow(receiver, f, root, before.RunID)
	if err != nil {
		t.Fatal(err)
	}
	start := originalOperation(t, value.Operations, workflow.ExecutionStart)
	attempt, ok := deferred.CurrentAttempt(start.Ref.Task)
	if !ok || start.Parent != receiver.nativeCall.Session || start.StartDelivery == 0 || attempt.ID != start.Ref.AttemptID {
		t.Fatalf("available receiver did not claim the original duty: %+v", start)
	}
	value, err = consumeWorkflow(unavailable, f, root, before.RunID)
	if err != nil {
		t.Fatal(err)
	}
	observation := originalOperation(t, value.Operations, workflow.ExecutionObserve)
	if len(value.Operations) != 1 || observation.Ref != start.Ref || observation.StartDelivery != start.StartDelivery {
		t.Fatalf("receiver without child tools did not observe the original delivery: %+v", value.Operations)
	}
}

// codexControllerCall writes the cell named by the Codex parent entry, which is
// how an original parent regains native operation authority.
func codexControllerCall(t *testing.T, f *app.Application, session string) host.Call {
	t.Helper()
	run, err := f.Show()
	if err != nil {
		t.Fatal(err)
	}
	descriptor, err := host.Lookup(host.Codex)
	if err != nil {
		t.Fatal(err)
	}
	_, code, _ := strings.Cut(strings.TrimSuffix(descriptor.ParentEntry(f.Root(), run.RunID), "\n```"), "```js\n")
	return writeCodexControllerCell(t, f, session, "controller-cell", code)
}

// codexControllerTurn records a running controller turn with full access.
func codexControllerTurn(session, turn string) []map[string]any {
	return []map[string]any{
		{"type": "session_meta", "payload": map[string]any{"id": session, "source": "vscode"}},
		{"type": "event_msg", "payload": map[string]any{"type": "task_started", "turn_id": turn}},
		{"type": "turn_context", "payload": map[string]any{"turn_id": turn, "model": "original-model", "effort": "low", "approval_policy": "on-request", "permission_profile": map[string]string{"type": "disabled"}}},
	}
}

func writeCodexControllerCell(t *testing.T, f *app.Application, session, item, code string) host.Call {
	t.Helper()
	run, err := f.Show()
	if err != nil {
		t.Fatal(err)
	}
	const turn = "parent-turn"
	file := filepath.Join(run.Settings.Values.Native["codexConfigRoot"], "sessions", "2026", "10", "25", "rollout-controller-"+session+"_01900000-0000-7000-8000-000000001234.jsonl")
	records := append(codexControllerTurn(session, turn),
		map[string]any{"type": "response_item", "payload": map[string]any{"type": "custom_tool_call", "id": item, "call_id": item + "-outer", "name": "exec", "input": code, "internal_chat_message_metadata_passthrough": map[string]string{"turn_id": turn}}})
	var body strings.Builder
	existing, err := os.ReadFile(file)
	if err == nil {
		body.Write(existing)
		records = records[3:]
	} else if !errors.Is(err, os.ErrNotExist) {
		t.Fatal(err)
	}
	for _, record := range records {
		body.Write(mustJSON(t, record))
		body.WriteByte('\n')
	}
	mustWriteCLI(t, file, body.String())
	return host.Call{Provider: host.Codex, Session: session, Turn: turn, ItemID: item, CallID: item + "-nested", Source: host.CallSource{Session: session, Transport: host.CodexCodeModeTransport}}
}

func nativeConsumer(t *testing.T, provider, model, effort string) (*app.Application, string, IO) {
	t.Helper()
	root, home := t.TempDir(), t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	testkit.ConfigureNativePaths(t, root, provider)
	saveReviewOnlyConfiguration(t, root)
	if _, err := settings.EditConfiguration(root, home, "project", "仅评审", nil, func(c *settings.Configuration) error {
		c.Execution = map[string]settings.ExecutionChoice{"product-review": {Provider: provider, Model: model, ReasoningEffort: effort}}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	registry, target, generation, lease, token := testkit.Installation(t, root, "native-child-runtime", "sha256:package", provider)
	catalog, err := prompts.LoadPromptCatalog(filepath.Join("..", ".."))
	if err != nil {
		t.Fatal(err)
	}
	mustWriteCLI(t, filepath.Join(target, "prompts", "reviewer-base.md"), catalog.Base)
	for _, p := range catalog.Actions {
		mustWriteCLI(t, filepath.Join(target, "prompts", "actions", p.ID+".md"), p.Content)
	}
	for _, p := range catalog.Gates {
		mustWriteCLI(t, filepath.Join(target, "gates", p.ID+".md"), p.Content)
	}
	const parent = "11111111-1111-4111-8111-111111111111"
	dependencies := testDependencies()
	f, _, err := dependencies.Start(app.StartOptions{Root: testkit.WithVCSRunner(root, frozenGitRunner{}), ArtifactRoot: root, Owner: controllerBinding(root, provider, parent), Request: app.StartRequest{RunID: "native-consumer", Provider: provider, BaseSnapshot: frozenSnapshot, IntakeConfirmationReceipt: writerIntakeReceipt(t, root)}, Admission: &app.Admission{RegistryPath: registry, Target: target, Root: root, Provider: provider, PackageDigest: "sha256:package", InstalledTargetIdentity: "native-child-runtime", Generation: generation, Lease: lease, Token: token}})
	if err != nil {
		t.Fatal(err)
	}
	source := &workflowNativeSource{Session: parent}
	call := host.Call{Provider: provider, Session: parent, Turn: "parent-turn", CallID: "original-call"}
	if provider == host.Codex {
		source.Transport = codexCodeModeTransport
		call = codexControllerCall(t, f, parent)
	}
	if provider == host.DeepSeek {
		call = runController(t, f)
		call.Turn, call.CallID = "parent-turn", "original-call"
	}
	return f, root, IO{Application: dependencies, Services: testExecutionServices(), Context: context.Background(), owner: &app.OwnerBinding{Session: parent}, nativeSource: source, nativeCall: &call}
}

func TestCodexProgramTransportUsesActualMCPIdentity(t *testing.T) {
	metadata := json.RawMessage(`{"itemId":"native-item","callId":"exec-native-call","x-codex-turn-metadata":{"thread_id":"actual-parent","turn_id":"actual-turn"}}`)
	for _, name := range []string{"select_intake", "drive", "confirm_control", "confirm_conversation"} {
		body, source, owner, err := workflowRequestSource(context.Background(), name, json.RawMessage(`{"root":"original","source":{"transport":"codex-code-mode"}}`), metadata)
		if err != nil || source.Session != "actual-parent" || source.Transport != codexCodeModeTransport || *owner != (app.OwnerBinding{Session: "actual-parent"}) || string(body) != `{"root":"original"}` {
			t.Fatal("transport changed original MCP identity", body, source, owner, err)
		}
		original, err := host.ReadCall(metadata, &host.CallSource{Transport: source.Transport})
		if err != nil {
			t.Fatal(err)
		}
		caller, err := workflowCaller(IO{nativeCall: &original, nativeSource: source, owner: owner})
		if err != nil || caller != original || caller.Provider != host.Codex || caller.Session != "actual-parent" || caller.Turn != "actual-turn" || caller.CallID != "exec-native-call" {
			t.Fatal("session-only owner lost the independent native caller", caller, err)
		}
	}
	_, source, owner, err := workflowRequestSource(context.Background(), "drive", json.RawMessage(`{"source":{"transport":"codex-code-mode"}}`), json.RawMessage(`{"x-codex-turn-metadata":{"thread_id":"actual-parent"}}`))
	if err != nil || source.Session != "actual-parent" || owner.Session != "actual-parent" {
		t.Fatal("session-scoped native transport requires no invented active turn", source, owner, err)
	}
	for _, metadata := range []json.RawMessage{
		nil,
		json.RawMessage(`{"x-codex-turn-metadata":{"turn_id":"actual-turn"}}`),
		json.RawMessage(`{"claudecode/toolUseId":"another-host-call","thread_id":"another-host-parent"}`),
	} {
		if _, _, _, err := workflowRequestSource(context.Background(), "drive", json.RawMessage(`{"source":{"transport":"codex-code-mode"}}`), metadata); err == nil {
			t.Fatal("missing or unrelated original metadata granted control")
		}
	}
}

func TestCodeModeFeedbackCorrelationKeepsNativeScopeUnbound(t *testing.T) {
	streams := IO{nativeMetadata: json.RawMessage(`{"itemId":"original-item","callId":"original-call"}`)}
	caller, err := workflowCaller(streams)
	if err != nil || caller != (host.Call{CodeModeCorrelation: true}) {
		t.Fatalf("original feedback correlation did not keep its separate scope: %+v %v", caller, err)
	}
	streams.nativeMetadata = json.RawMessage(`{"itemId":"original-item"}`)
	if caller, _ := workflowCaller(streams); caller.CodeModeCorrelation {
		t.Fatal("partial metadata established a Code Mode correlation")
	}
}

func TestCodexPublicContinuationUsesOriginalParentWorkAndAsk(t *testing.T) {
	f, session := workerCallbackApplication(t, host.Codex, true)
	root, parent := f.Root(), session.Parent
	driver := codexControllerCall(t, f, parent)
	connection, closeConnection := serveToolConnection(t, []string{"--root", root}, false, nil)
	defer closeConnection()
	callNumber := 0
	callOn := func(on func(string, any, ...any) map[string]any, name string, fields map[string]any) map[string]any {
		t.Helper()
		callNumber++
		callID := fmt.Sprintf("original-%s-%d", name, callNumber)
		fields["source"] = map[string]string{"transport": codexCodeModeTransport}
		metadata := map[string]any{"callId": callID, "itemId": driver.ItemID,
			"x-codex-turn-metadata": map[string]string{"thread_id": driver.Session, "turn_id": driver.Turn}}
		result := on(name, fields, metadata)
		if result["isError"] != false {
			t.Fatal("original Code Mode call failed", name, result)
		}
		return result
	}
	call := func(name string, fields map[string]any) map[string]any {
		return callOn(connection, name, fields)
	}
	type nativeBatch struct {
		Operations         []workflow.ExecutionOperation
		NativeContinuation *workflowNativeContinuation
	}
	batch := func(result map[string]any) nativeBatch {
		t.Helper()
		facts := replyFacts(t, result)
		return nativeBatch{dispatchedOperations(facts.Operations), facts.NativeContinuation}
	}
	drive := batch(call("drive", map[string]any{}))
	start := originalOperation(t, drive.Operations, workflow.ExecutionStart)
	if start.Parent != parent || drive.NativeContinuation != nil {
		t.Fatal("initial Start had no current original child to await", start, drive.NativeContinuation)
	}
	source := nativeConsumerSource(t, start, "88888888-8888-4888-8888-888888888888", "original-child-turn")
	fact := nativeConsumerFact(t, start, source, workflow.ExecutionRunning, "")
	observed := batch(call("worker", map[string]any{"operation": "observe", "execution": start.Ref, "observation": fact}))
	expected := &workflowNativeContinuation{Wait: &workflowNativeWait{Root: f.Root(), Parent: parent, Executions: []workflow.ExecutionRef{start.Ref}}}
	check := func(name string, view nativeBatch) {
		t.Helper()
		observe := originalOperation(t, view.Operations, workflow.ExecutionObserve)
		if observe.Ref != start.Ref || !reflect.DeepEqual(view.NativeContinuation, expected) {
			t.Fatal("same native execution lost its original wait", name, observe, view.NativeContinuation)
		}
	}
	check("worker observe", observed)
	time.Sleep(550 * time.Millisecond)
	for _, view := range []nativeBatch{
		batch(call("worker", map[string]any{"operation": "operations", "parent": parent})),
		batch(call("worker", map[string]any{"operation": "observe", "execution": start.Ref, "observation": fact})),
		batch(call("worker", map[string]any{"operation": "operations", "parent": parent})),
	} {
		if len(view.Operations) != 0 || !reflect.DeepEqual(view.NativeContinuation, expected) {
			t.Fatalf("same connection repeated its delivered Observe or lost its original wait: %d operations, continuation %+v", len(view.Operations), view.NativeContinuation)
		}
	}
	check("drive replay", batch(call("drive", map[string]any{})))
	wake := map[string]any{"executions": []workflow.ExecutionRef{start.Ref},
		"result": map[string]any{"message": "Wait completed.", "timed_out": false}}
	wakeCall := func() nativeBatch {
		return batch(call("worker", map[string]any{"operation": "operations", "parent": parent, "wake": wake}))
	}
	wake["unavailable"] = []workflow.ExecutionRef{start.Ref}
	if got := wakeCall(); len(got.Operations) != 0 {
		t.Fatal("wake reissued an observation still held by its original caller", len(got.Operations))
	}
	delete(wake, "unavailable")
	woken := wakeCall()
	check("native wake", woken)
	if len(woken.Operations) != 1 || woken.Operations[0].RequestDigest != start.RequestDigest ||
		!bytes.Equal(woken.Operations[0].Request, start.Request) {
		t.Fatal("native wake changed the original signed observation", len(woken.Operations))
	}
	if replay := batch(call("worker", map[string]any{"operation": "operations", "parent": parent})); len(replay.Operations) != 0 {
		t.Fatal("ordinary parent pull repeated an already issued observation", len(replay.Operations))
	}
	timeout := map[string]any{"message": "Wait timed out.", "timed_out": true}
	wake["result"] = timeout
	wake["unavailable"] = []workflow.ExecutionRef{start.Ref}
	if pending := wakeCall(); len(pending.Operations) != 0 {
		t.Fatal("native timeout reissued an in-flight observation", pending.Operations)
	}
	delete(wake, "unavailable")
	other := start.Ref
	other.ExecutionID += "-other"
	wake["executions"] = []workflow.ExecutionRef{other}
	if foreign := wakeCall(); len(foreign.Operations) != 0 {
		t.Fatal("native timeout reissued an observation outside the original wait", foreign.Operations)
	}
	wake["executions"] = []workflow.ExecutionRef{start.Ref}
	before, err := f.Show()
	if err != nil {
		t.Fatal(err)
	}
	for range 2 {
		check("native timeout", wakeCall())
		call("worker", map[string]any{"operation": "observe", "execution": start.Ref})
	}
	if after, err := f.Show(); err != nil || after.Revision != before.Revision {
		t.Fatal("unchanged native execution advanced the run on timeout", before.Revision, after.Revision, err)
	}
	wrongWake := map[string]any{"operation": "operations", "parent": parent, "wake": wake,
		"source": map[string]string{"transport": codexCodeModeTransport}}
	foreignMeta := map[string]any{"callId": "foreign-wake", "itemId": "foreign-item",
		"x-codex-turn-metadata": map[string]string{"thread_id": "99999999-9999-4999-8999-999999999999", "turn_id": "foreign-turn"}}
	if response := connection("worker", wrongWake, foreignMeta); response["isError"] != true {
		t.Fatal("native timeout bypassed the original parent", response)
	}
	wake["result"] = map[string]any{"message": "Wait timed out."}
	originalMeta := map[string]any{"callId": "original-wait-without-outcome", "itemId": driver.ItemID,
		"x-codex-turn-metadata": map[string]string{"thread_id": driver.Session, "turn_id": driver.Turn}}
	if response := connection("worker", wrongWake, originalMeta); response["isError"] != true {
		t.Fatal("native wait without an outcome was accepted", response)
	}
	wake["result"] = timeout
	reopened, closeReopened := serveToolConnection(t, []string{"--root", root}, false, nil)
	defer closeReopened()
	check("worker operations after reopen", batch(callOn(reopened, "worker", map[string]any{"operation": "operations", "parent": parent})))

	candidate, err := f.PrepareControl(app.ControlInput{Request: workflow.ControlAbort})
	if err != nil {
		t.Fatal(err)
	}
	candidate.Event.Request.Adoption = nil
	_, pending, err := f.SubmitConversationControl(host.Call{}, candidate)
	if err != nil || len(pending.PendingAsks) != 1 {
		t.Fatal("original Ask was not recorded", err, pending.PendingAsks)
	}
	group := call("worker", map[string]any{"operation": "operations", "parent": parent, "wake": wake})
	if len(batch(group).Operations) != 0 {
		t.Fatal("native timeout replaced the current original Ask with a repeated Observe")
	}
	if continuation := batch(group).NativeContinuation; continuation == nil || !continuation.ReturnToCaller || continuation.Wait != nil {
		t.Fatal("original Ask did not end automatic waiting", group)
	}
	asks := currentRun(t, f).PendingAsks
	if len(asks) != 1 || asks[0].RequestID != pending.PendingAsks[0].RequestID || !reflect.DeepEqual(asks[0].Options, pending.PendingAsks[0].Options) {
		t.Fatal("continuation replaced the original Ask and options", asks)
	}
	decision := replyText(t, group)
	for _, option := range asks[0].Options {
		if !strings.Contains(decision, fmt.Sprintf("choice = %s，%s", option.ID, option.Label)) {
			t.Fatal("the conversation cannot answer the original Ask", option, decision)
		}
	}
}

func TestOriginalParentOperationsIsolateReadOnlyHistory(t *testing.T) {
	_, oldOnly, oldStreams := codexConsumer(t)
	_, root, streams := codexConsumer(t)
	parent := streams.nativeCall.Session
	const current, archived = "native-consumer", "historical-run"
	call := func(root, run, session, selectedParent string) map[string]any {
		t.Helper()
		caller := streams.nativeCall
		if root == oldOnly {
			caller = oldStreams.nativeCall
		}
		return serveConfirmationCall(t, []string{"--root", root}, "worker",
			map[string]any{"operation": "operations", "root": root, "runId": run, "parent": selectedParent,
				"source": map[string]string{"transport": codexCodeModeTransport}}, false, "", nil, nil,
			map[string]any{"callId": caller.CallID, "itemId": caller.ItemID,
				"x-codex-turn-metadata": map[string]string{"thread_id": session, "turn_id": caller.Turn}})
	}
	writeHistory := func(root string) map[string][]byte {
		t.Helper()
		source := filepath.Join(root, app.EngineNamespace, current)
		history := filepath.Join(root, app.EngineNamespace, archived)
		files := map[string][]byte{}
		for _, name := range []string{"state.json", "request.json", "workflow.json"} {
			body := readNativeConsumerFile(t, filepath.Join(source, name))
			if name != "workflow.json" {
				var original map[string]any
				if err := json.Unmarshal(body, &original); err != nil {
					t.Fatal(err)
				}
				if name == "request.json" {
					original["runId"] = archived
				} else {
					original["stateSchemaVersion"] = "4"
					original["content"] = map[string]any{"runId": archived, "phase": "ACTIVE", "ownerSession": parent}
				}
				body = mustJSON(t, original)
			}
			path := filepath.Join(history, name)
			mustWriteCLI(t, path, string(body))
			files[path] = body
		}
		return files
	}
	assertDiscovery := func(root string, current bool) {
		t.Helper()
		response := call(root, "", parent, parent)
		view := hostReply{replyFacts(t, response), replyText(t, response)}
		_, listed := view.Runs[archived]
		_, diagnosis, told := strings.Cut(view.text, archived)
		if response["isError"] != false || !listed || !told || !strings.Contains(diagnosis, fmt.Sprintf(`stateSchemaVersion expected %q, got "4"`, definition.StateSchemaVersion)) {
			t.Fatal("implicit parent discovery lost its independent historical diagnostic", view)
		}
		if current {
			if received := originalOperation(t, view.issued(), workflow.ExecutionStart); received.Ref.RunID != "native-consumer" || received.Parent != parent {
				t.Fatalf("historical run prevented original current Start: %+v", received.Ref)
			}
		} else if len(view.Operations) != 0 || len(view.Runs) != 1 {
			t.Fatal("read-only history issued work", len(view.Operations), len(view.Runs))
		}
	}
	files := writeHistory(oldOnly)
	if err := os.Rename(filepath.Join(oldOnly, app.EngineNamespace, current), filepath.Join(oldOnly, current)); err != nil {
		t.Fatal(err)
	}
	for path, body := range writeHistory(root) {
		files[path] = body
	}
	assertDiscovery(oldOnly, false)
	assertDiscovery(root, true)
	if response := call(root, archived, parent, parent); response["isError"] != true ||
		!strings.Contains(string(mustJSON(t, response)), "UNSUPPORTED_RUN_VERSION") {
		t.Fatalf("explicit historical run lost its direct version refusal: %s", mustJSON(t, response))
	}
	if response := call(root, current, "native-foreign-parent", parent); response["isError"] != true {
		t.Fatalf("foreign parent could receive original work: %s", mustJSON(t, response))
	}
	if response := call(t.TempDir(), "", parent, parent); response["isError"] != false {
		t.Fatalf("empty discovery interrupted the original caller: %s", mustJSON(t, response))
	}
	for path, body := range files {
		if !bytes.Equal(body, readNativeConsumerFile(t, path)) {
			t.Fatal("native discovery modified read-only history", path)
		}
	}
}

func TestCodexContinuationWaitsForExactUnblockedExecution(t *testing.T) {
	const parent = "original-parent"
	streams := IO{nativeSource: &workflowNativeSource{Session: parent, Transport: codexCodeModeTransport},
		nativeCall: &host.Call{Provider: host.Codex, Session: parent}}
	operation := func(run, execution string) workflow.ExecutionOperation {
		return workflow.ExecutionOperation{Ref: workflow.ExecutionRef{RunID: run, ExecutionID: execution},
			Kind: workflow.ExecutionObserve, Provider: host.Codex, Parent: parent}
	}
	healthy := operation("working", "active")
	failed := operation("working", "unavailable")
	blockedStop := operation("working", "unregistered")
	blockedStop.Ref.Task = workflow.TaskKey{Node: "work", Step: "stop"}
	blockedStop.Ref.Generation, blockedStop.Ref.AttemptID = 1, "unregistered-attempt"
	blockedStop.ControlRequestID = "stop-unregistered"
	sibling := operation("sibling", "other-failure")
	foreign := operation("working", "foreign")
	foreign.Parent = "another-parent"
	stale := operation("finished", "ended")
	result := workflowConsumptionFrom(app.AdvanceResult{
		Run:     app.Run{RunID: "master"},
		Blocked: map[string]string{"working:unavailable": "execution failed", "sibling": "run failed"},
		Children: map[string]app.Run{
			"working": {
				RunID: "working",
				Blocked: map[string]string{
					"unavailable":                "execution failed",
					blockedStop.ControlRequestID: "original child identity unavailable",
				},
				AdapterIntents: map[string]workflow.HostActionIntent{
					blockedStop.ControlRequestID: {ActionID: blockedStop.ControlRequestID, Terminate: &workflow.AgentHostAction{Execution: blockedStop.Ref}},
				},
				Attempts: map[workflow.TaskKey]workflow.Attempt{
					blockedStop.Ref.Task: {ID: blockedStop.Ref.AttemptID, IssuedAction: workflow.IssuedAction{Task: blockedStop.Ref.Task},
						Generation: blockedStop.Ref.Generation, Choice: &workflow.ExecutionChoice{Provider: host.Codex},
						Executions: []workflow.Execution{{ID: blockedStop.Ref.ExecutionID, Parent: parent, ClaimRevision: 1}}},
				},
			},
			"sibling":  {RunID: "sibling", Blocked: map[string]string{"sibling": "run failed"}},
			"finished": {RunID: "finished", Status: "COMPLETE"},
		},
		Operations: []workflow.ExecutionOperation{failed, blockedStop, sibling, healthy, foreign, stale},
	})
	want := &workflowNativeContinuation{Wait: &workflowNativeWait{Root: "original-root", Parent: parent, Executions: []workflow.ExecutionRef{healthy.Ref}}}
	if got := workflowNativeContinuationFor(streams, "original-root", result.Operations, result); !reflect.DeepEqual(got, want) {
		t.Fatalf("independent failure hid or broadened the current original wait: got %+v, want %+v", got, want)
	}
	result.Operations = []workflow.ExecutionOperation{failed, sibling, foreign, stale}
	if got := workflowNativeContinuationFor(streams, "original-root", result.Operations, result); got != nil {
		t.Fatal("failed or stale execution still kept the original host waiting", got)
	}
}

func TestCodexDispatchErrorBlocksOriginalConsumerAcrossReopen(t *testing.T) {
	f, root, streams := codexConsumer(t)
	first, err := consumeWorkflow(streams, f, root, "native-consumer")
	if err != nil {
		t.Fatal(err)
	}
	op := nativeConsumerOperation(t, first)
	original := readNativeConsumerFile(t, filepath.Join(op.Directory, "native-request.json"))
	fact := harness.ExecutionOperationErrorFact(op, errors.New("original native call error"))
	raw := fact
	raw.Kind = ""
	callback := workflowWorkerInput{Root: root, Execution: op.Ref, Operation: "observe", Observation: raw}
	value, err := callWorkflowWorker(callback, streams)
	reply := hostAnswer(t, value, err)
	if !strings.Contains(reply.text, fact.Reason) || reply.NativeContinuation != nil {
		t.Fatal("known native error lost its original reason or started waiting", reply)
	}
	if next := nativeConsumerOperation(t, reply); next.Kind != workflow.ExecutionObserve || next.Ref != op.Ref {
		t.Fatal("unknown outcome reissued native child", next)
	}
	_, execution, err := nativeConsumerState(t, f).Execution(op.Ref)
	if err != nil || execution.Observed == nil || execution.Observed.Kind != workflow.ExecutionStartUncertain {
		t.Fatal("raw native error lost its original stage", execution.Observed, err)
	}
	observed := *execution.Observed
	if source := readNativeConsumerFile(t, observed.Source); string(source) != fact.Source {
		t.Fatalf("native error changed its original source: %s", source)
	}
	for range 2 {
		f, err = testDependencies().Open(root, op.Ref.RunID)
		if err != nil {
			t.Fatal(err)
		}
		callback.Observation = fact
		value, err := callWorkflowWorker(callback, streams)
		replayed := hostAnswer(t, value, err)
		_, execution, err := nativeConsumerState(t, f).Execution(op.Ref)
		if err != nil || replayed.Acceptance != "ACCEPTED" || execution.Observed.EventID != observed.EventID {
			t.Fatal("classified callback changed the already recorded raw native error", replayed, err)
		}
		view, err := consumeWorkflow(streams, f, root, op.Ref.RunID)
		if err != nil {
			t.Fatal(err)
		}
		if view.Boundary != workflowBlocked || view.Blocked[op.Ref.ExecutionID] != fact.Reason {
			t.Fatal("unknown native effect lost original reason", view, err)
		}
		if view.NativeContinuation != nil {
			t.Fatal("known native error started waiting for the failed exact execution", view.NativeContinuation)
		}
		next := nativeConsumerOperation(t, view)
		if next.Kind != workflow.ExecutionObserve || next.Ref != op.Ref {
			t.Fatal("unknown outcome reissued native child", next)
		}
	}
	if !bytes.Equal(original, readNativeConsumerFile(t, filepath.Join(op.Directory, "native-request.json"))) {
		t.Fatal("unknown source rewrote original request")
	}
	if _, err := os.Stat(filepath.Join(op.Directory, "exit.json")); !os.IsNotExist(err) {
		t.Fatal("unknown call fabricated exit", err)
	}
}

func TestCodexRawOperationErrorsKeepOriginalMessageAndStop(t *testing.T) {
	f, root, _, issued, _ := workerBindingFixture(t, host.Codex)
	streams := operationReceiver(t, f, issued.Parent)
	message, err := f.QueueWorkerMessage(1, "Retain the original message")
	if err != nil {
		t.Fatal(err)
	}
	send := originalOperation(t, receiveOriginalOperations(t, streams, root, issued.Parent), workflow.ExecutionSend)
	if send.Ref != issued.Ref || send.MessageID != message.ID || send.Message != message.Text {
		t.Fatal("send operation lost the original recipient or message", send)
	}
	observeFailure := func(operation workflow.ExecutionOperation, reason string) {
		t.Helper()
		fact := harness.ExecutionOperationErrorFact(operation, errors.New(reason))
		fact.Kind = ""
		value, err := callWorkflowWorker(workflowWorkerInput{Root: root, Execution: issued.Ref, Operation: "observe", ObserveOnly: true, Observation: fact}, streams)
		if reply := hostAnswer(t, value, err); reply.Acceptance != "ACCEPTED" {
			t.Fatal("raw callback was not admitted to its original operation", operation.Kind, reply)
		}
	}
	const sendError = "original native send was unavailable"
	observeFailure(send, sendError)
	state := nativeConsumerState(t, f)
	delivery, ok := state.TaskMessages[send.MessageID].Delivery(send.Ref)
	if !ok || delivery.Status != "UNKNOWN" || delivery.Reason != sendError || state.TaskMessages[send.MessageID].Read {
		t.Fatal("raw Send error changed original delivery", delivery)
	}
	requestOperationAbort(t, f)
	stop := originalOperation(t, receiveOriginalOperations(t, streams, root, issued.Parent), workflow.ExecutionStop)
	if stop.Ref != issued.Ref || stop.ControlRequestID == "" {
		t.Fatal("stop operation lost its original writer or control", stop)
	}
	const stopError = "original native stop was unavailable"
	observeFailure(stop, stopError)
	state = nativeConsumerState(t, f)
	_, running, err := state.Execution(issued.Ref)
	failures := state.HostActionFailures[stop.ControlRequestID]
	if err != nil || running.Termination() != nil || len(failures) != 1 || failures[0].Reason != stopError {
		t.Fatal("raw Stop error changed original writer or control", running, failures, err)
	}
}

func TestCodexWorkerCallerUsesOriginalMetadata(t *testing.T) {
	caller, err := workflowCaller(IO{nativeCall: &host.Call{Provider: host.Codex, Session: "actual-child", Parent: "actual-parent"}})
	if err != nil || caller.Session != "actual-child" || caller.Parent != "actual-parent" || caller.Provider != host.Codex {
		t.Fatal("original native caller changed", caller, err)
	}
}

func TestCodexConsumerKeepsUnknownReservationWithoutReceiver(t *testing.T) {
	f, root, streams := codexConsumer(t)
	first, err := consumeWorkflow(streams, f, root, "native-consumer")
	if err != nil {
		t.Fatal(err)
	}
	op := nativeConsumerOperation(t, first)
	streams.nativeSource = nil
	streams.nativeCall = nil
	streams.owner = nil
	for range 2 {
		f, err = testDependencies().Open(root, op.Ref.RunID)
		if err != nil {
			t.Fatal(err)
		}
		view, err := consumeWorkflow(streams, f, root, op.Ref.RunID)
		if err != nil {
			t.Fatal(err)
		}
		if len(view.Blocked) == 0 {
			t.Fatal("missing original receiver was reported executable", view)
		}
		state := nativeConsumerState(t, f)
		attempt, execution, err := state.Execution(op.Ref)
		if err != nil || len(attempt.Executions) != 1 || attempt.BusinessFailures != 0 || execution.Termination() != nil {
			t.Fatal("lost receiver restarted or ended original child", err)
		}
	}
}

// The original conversation keeps run control and supplies the execution
// permission; another conversation leaves the unclaimed duty to it.
func TestCodexConsumerLeavesUnclaimedWorkToOriginalConversation(t *testing.T) {
	f, root, streams := codexConsumer(t)
	original := streams.nativeCall.Session
	another := "01900000-0000-7000-8000-000000000099"
	call := codexControllerCall(t, f, another)
	foreign := streams
	foreign.nativeCall = &call
	foreign.nativeSource = &workflowNativeSource{Session: another, Transport: codexCodeModeTransport}
	refused, err := consumeWorkflow(foreign, f, root, "native-consumer")
	if err != nil {
		t.Fatal(err)
	}
	if len(refused.Operations) != 0 || refused.Boundary != workflowBlocked || !strings.Contains(fmt.Sprint(refused.Blocked), "HOST_PERMISSION_UNAVAILABLE") {
		t.Fatalf("another conversation issued the duty: count=%d boundary=%s blocked=%v", len(refused.Operations), refused.Boundary, refused.Blocked)
	}
	state := nativeConsumerState(t, f)
	if state.OwnerSession != original {
		t.Fatal("another conversation replaced the owner", state.OwnerSession)
	}
	for _, attempt := range state.Attempts {
		if len(attempt.Executions) != 0 || attempt.BusinessFailures != 0 {
			t.Fatalf("another conversation consumed the duty: %+v", attempt)
		}
	}
	first, err := consumeWorkflow(streams, f, root, "native-consumer")
	if err != nil {
		t.Fatal(err)
	}
	op := nativeConsumerOperation(t, first)
	if op.Kind != workflow.ExecutionStart || op.Parent != original {
		t.Fatal("the original conversation did not issue its unclaimed duty", op)
	}
}

func replySessionCaller(t *testing.T, run app.Run) IO {
	t.Helper()
	const session = "01900000-0000-7000-8000-000000000099"
	const turn, item = "another-controller-turn", "another-controller-item"
	records := []map[string]any{
		{"type": "session_meta", "payload": map[string]any{"id": session, "source": "vscode"}},
		{"type": "event_msg", "payload": map[string]any{"type": "task_started", "turn_id": turn}},
		{"type": "turn_context", "payload": map[string]any{"turn_id": turn, "model": "controller-model", "effort": "high"}},
		{"type": "response_item", "payload": map[string]any{"type": "custom_tool_call", "id": item, "call_id": "another-controller-call", "name": "exec", "input": "continue the original pending control", "internal_chat_message_metadata_passthrough": map[string]string{"turn_id": turn}}},
	}
	var body strings.Builder
	for _, record := range records {
		body.Write(mustJSON(t, record))
		body.WriteByte('\n')
	}
	mustWriteCLI(t, filepath.Join(run.Settings.Values.Native["codexConfigRoot"], "sessions", "2026", "10", "25", "rollout-controller-"+session+".jsonl"), body.String())
	return IO{Application: testDependencies(), Services: testExecutionServices(), Context: context.Background(), Stdout: io.Discard, Stderr: io.Discard, owner: &app.OwnerBinding{Session: session, Provider: host.Codex}, nativeSource: &workflowNativeSource{Session: session, Transport: "codex-code-mode"}, nativeMetadata: mustJSON(t, map[string]any{"itemId": item, "callId": "nested-another-controller-call", "x-codex-turn-metadata": map[string]string{"thread_id": session, "turn_id": turn}})}
}
