package harness

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"formal-gates/internal/engine/definition"
	"formal-gates/internal/engine/testkit"
	"formal-gates/internal/engine/worker"
	"formal-gates/internal/engine/workflow"
	"formal-gates/internal/host"
	"formal-gates/internal/jsondoc"
	"formal-gates/internal/mcp"
)

func fixtureWorkerRead(directory string, caller host.Call, services ExecutionServices) (*hostWorkerRead, error) {
	op, caller, err := testkit.IssuedWorkerCall(directory, caller, services.Reference)
	if err != nil {
		return nil, err
	}
	return OpenHostWorker(op, caller)
}

func InvokeHostWorkerTool(directory, operation, session string, arguments json.RawMessage, services ExecutionServices) (any, error) {
	caller := host.Call{Session: session}
	read, err := fixtureWorkerRead(directory, caller, services)
	if err != nil {
		return nil, err
	}
	return read.InvokeTool(context.Background(), operation, arguments, services)
}

func InvokeHostWorkerInput(ctx context.Context, directory string, caller host.Call, arguments json.RawMessage, confirm func(any) error, verify func() error, services ExecutionServices) (any, error) {
	read, err := fixtureWorkerRead(directory, caller, services)
	if err != nil {
		return nil, err
	}
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	answered := make(chan error, 1)
	go func() { answered <- answerHeldWorkerForm(ctx, directory, confirm, read.reference) }()
	invocation := &mcp.ToolCall{ConnectionDone: ctx.Done()}
	value, err := read.InvokeInput(context.WithValue(ctx, mcp.ToolCallKey{}, invocation), arguments, testkit.ReloadWorkerAfterInput(directory, services.Reference, verify), services)
	if invocation.AfterReply != nil {
		invocation.AfterReply(err, nil)
	}
	cancel()
	if answerErr := <-answered; !errors.Is(answerErr, context.Canceled) {
		err = errors.Join(err, answerErr)
	}
	return value, err
}

// answerHeldWorkerForm answers the child's next held form as its controller.
func answerHeldWorkerForm(ctx context.Context, directory string, confirm func(any) error, reference host.Invocation) error {
	for {
		records, err := readNativePendings(directory)
		if err != nil {
			return err
		}
		for _, raw := range records {
			held := nativeHeldQuestion{directory, jsondoc.Object(raw)}
			projection, err := readNativeInteractionProjection(directory, held.Record)
			if err != nil {
				return err
			}
			if projection.workerForm == nil || !projection.answerableBy(host.Call{Provider: reference.Provider, Session: reference.Parent}) {
				continue
			}
			if answered, err := held.relayForm(projection, "controller", confirm); answered || err != nil {
				return err
			}
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(10 * time.Millisecond):
		}
	}
}

func TestWorkerFixturePreservesCallerIdentity(t *testing.T) {
	op, ref, services := codexWorkerFixture(t, definition.HandlerGate, nil)
	caller := host.Call{Session: ref.Session}
	read, err := fixtureWorkerRead(op.Directory, caller, services)
	if err != nil {
		t.Fatal(err)
	}
	if read.caller.Provider != ref.Provider || read.caller.Session != ref.Session {
		t.Fatal("worker fixture lost the registered provider or caller session")
	}
	caller.Provider = host.DeepSeek
	if _, err := fixtureWorkerRead(op.Directory, caller, services); err == nil {
		t.Fatal("worker fixture replaced a mismatched caller provider")
	}
}

func TestHostWorkerManagedToolsRetainOriginalCallerAndCompletion(t *testing.T) {
	for _, terminal := range []string{"task_complete", "turn_aborted"} {
		for _, timing := range []string{"before-source", "after-source"} {
			t.Run(terminal+"/"+timing, func(t *testing.T) { testHostWorkerManagedCompletion(t, terminal, timing == "before-source") })
		}
	}
}

func testHostWorkerManagedCompletion(t *testing.T, terminal string, completionBeforeSource bool) {
	directory := nativeSemanticToolFixture(t)
	const child = "11111111-1111-4111-8111-111111111111"
	const parent = "22222222-2222-4222-8222-222222222222"
	const turn = "33333333-3333-4333-8333-333333333333"
	rollout := filepath.Join(t.TempDir(), "child.jsonl")
	appendRecord := func(kind string, payload any) {
		t.Helper()
		body, err := json.Marshal(map[string]any{"type": kind, "payload": payload})
		if err != nil {
			t.Fatal(err)
		}
		file, err := os.OpenFile(rollout, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0600)
		if err != nil {
			t.Fatal(err)
		}
		_, writeErr := file.Write(append(body, '\n'))
		closeErr := file.Close()
		if writeErr != nil || closeErr != nil {
			t.Fatal(writeErr, closeErr)
		}
	}
	appendCompletion := func(id string) {
		t.Helper()
		appendRecord("event_msg", map[string]any{"type": "item_completed", "thread_id": child, "turn_id": turn, "item": map[string]any{"type": "McpToolCall", "id": id, "server": "formal-gates", "tool": "worker", "arguments": map[string]string{"operation": "submit"}, "status": "completed", "result": map[string]any{"isError": false}}})
	}
	appendRecord("session_meta", map[string]any{"id": child, "source": map[string]any{"subagent": map[string]any{"thread_spawn": map[string]any{"parent_thread_id": parent, "agent_path": "/root/worker"}}}})
	appendRecord("event_msg", map[string]any{"type": "task_started", "turn_id": turn})
	requestValue, err := readJSONFile(filepath.Join(directory, "native-request.json"))
	if err != nil {
		t.Fatal(err)
	}
	request := jsondoc.Object(requestValue)
	profile := map[string]any{"type": "disabled"}
	activeProfile := map[string]any{"id": ":danger-full-access"}
	filesystem := map[string]any{"kind": "restricted", "entries": []any{}}
	appendRecord("turn_context", map[string]any{
		"turn_id": turn, "model": "original-model", "effort": "high", "cwd": request["workspace"],
		"permission_profile": profile, "active_permission_profile": activeProfile, "file_system_sandbox_policy": filesystem,
	})
	request["provider"] = "codex"
	request["model"], request["reasoning_effort"] = "another-model", "high"
	ref := host.Invocation{Provider: host.Codex, Transcript: rollout, Session: child, Parent: parent, Turn: turn}
	services := referenceServices(ref)
	if err := writeAtomicJSON(filepath.Join(directory, "native-request.json"), request); err != nil {
		t.Fatal(err)
	}
	if _, err := InvokeHostWorkerTool(directory, "submit", child, json.RawMessage(`{"findings":[]}`), services); err == nil || !strings.Contains(err.Error(), "issued selection") {
		t.Fatalf("different native model admitted semantic write: %v", err)
	}
	request["model"], request["reasoning_effort"] = "original-model", "low"
	if err := writeAtomicJSON(filepath.Join(directory, "native-request.json"), request); err != nil {
		t.Fatal(err)
	}
	if _, err := InvokeHostWorkerTool(directory, "submit", child, json.RawMessage(`{"findings":[]}`), services); err == nil || !strings.Contains(err.Error(), "issued selection") {
		t.Fatalf("different native effort admitted semantic write: %v", err)
	}
	request["reasoning_effort"] = "high"
	if err := writeAtomicJSON(filepath.Join(directory, "native-request.json"), request); err != nil {
		t.Fatal(err)
	}
	if _, err := InvokeHostWorkerTool(directory, "submit", parent, json.RawMessage(`{"findings":[]}`), services); err == nil {
		t.Fatal("parent caller submitted another child's semantics")
	}
	body := json.RawMessage(`{"findings":[]}`)
	for range 2 {
		if _, err := InvokeHostWorkerTool(directory, "submit", child, body, services); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := InvokeHostWorkerTool(directory, "submit", child, json.RawMessage(`{"findings":[{"message":"different"}]}`), services); err == nil {
		t.Fatal("different repeated semantics replaced original body")
	}
	if _, err := HostWorkerResultSource(directory, services); err == nil {
		t.Fatal("running native child became a completed result")
	}
	appendRecord("event_msg", map[string]any{"type": terminal, "turn_id": turn})
	originalCalls := 0
	if completionBeforeSource {
		appendCompletion("original-call")
		originalCalls++
	}
	_, observed, err := ref.Observe()
	if err != nil || !hostStoppedTurn(observed) || len(observed.Tools) != originalCalls {
		t.Fatal("native completion changed the stopped child or lost its original call", observed, err)
	}
	source, err := HostWorkerResultSource(directory, services)
	if err != nil {
		t.Fatal(err)
	}
	evidence, err := NativeWorkerResultEvidence("codex", directory, source, services)
	if err != nil {
		t.Fatal(err)
	}
	if evidence.Identity != child || string(evidence.Answer) != string(body) {
		t.Fatalf("original child/body changed: %+v", evidence)
	}
	original := bytes.TrimSpace(readTestFileBytes(t, filepath.Join(directory, "tool-facts.jsonl")))
	wantLocations := []worker.LocationFact{{Kind: "semantics", Content: body}}
	if evidence.Digest != definition.Digest(original) || !reflect.DeepEqual(evidence.LocationFacts, wantLocations) {
		t.Fatalf("result does not identify the single original submission: %+v", evidence)
	}
	permissionFacts := map[string]any{
		"Workspace": request["workspace"], "PermissionProfile": profile,
		"ActivePermissionProfile": activeProfile, "FileSystemSandboxPolicy": filesystem,
	}
	for field, want := range permissionFacts {
		if got := jsondoc.Get(source["turn"], field); !hostEvidenceEqual(got, want) {
			t.Fatalf("source turn %s: got %v, want %v", field, got, want)
		}
	}
	captured, err := os.ReadFile(filepath.Join(directory, "source.json"))
	if err != nil {
		t.Fatal(err)
	}
	copySource := func() map[string]any {
		t.Helper()
		var copied map[string]any
		if err := json.Unmarshal(captured, &copied); err != nil {
			t.Fatal(err)
		}
		return copied
	}
	for _, name := range []string{"owner", "process.json", "exit.json", "identity.json", "native-source.json"} {
		if _, err := os.Stat(filepath.Join(directory, name)); !os.IsNotExist(err) {
			t.Fatalf("host worker fabricated independent process evidence: %s %v", name, err)
		}
	}
	appendRecord("event_msg", map[string]any{"type": "task_started", "turn_id": "following-turn"})
	appendRecord("turn_context", map[string]any{"turn_id": "following-turn", "model": "following-model", "effort": "low", "cwd": t.TempDir(), "sandbox_policy": map[string]any{"type": "read-only"}})
	appendCompletion("delayed-call")
	appendCompletion("delayed-call")
	thread, observed, err := ref.Observe()
	if err != nil || !hostStoppedTurn(observed) || len(observed.Tools) != originalCalls+1 || len(thread.Turns) != 2 || thread.Turns[1].State != "running" || len(thread.Turns[1].Tools) != 0 {
		t.Fatal("delayed completion changed original or following-turn facts", thread, observed, err)
	}
	if !completionBeforeSource {
		emptySource := copySource()
		emptySource["turn"].(map[string]any)["Tools"] = []any{}
		if _, err := NativeWorkerResultEvidence("codex", directory, emptySource, services); err != nil {
			t.Fatal("empty captured tool list differs from the zero-call prefix", err)
		}
	}
	lookup := services.Reference
	reads := 0
	single := services
	single.Reference = func(directory string) (workflow.NativeHandle, error) {
		reads++
		return lookup(directory)
	}
	repeated, err := HostWorkerResultSource(directory, single)
	if err != nil {
		t.Fatal(err)
	}
	if reads != 1 {
		t.Fatalf("reopening one host worker result read the original child %d times", reads)
	}
	if !hostEvidenceEqual(source, repeated) {
		t.Fatal("observing completed host worker changed original source")
	}
	reopened, err := NativeWorkerResultEvidence("codex", directory, repeated, services)
	if err != nil {
		t.Fatal(err)
	}
	for _, result := range []*worker.ResultSource{&evidence, &reopened} {
		if result.Continuation == nil {
			t.Fatal("missing Codex continuation lookup")
		}
		if _, err := result.Continuation(); !os.IsNotExist(err) {
			t.Fatal("host submission has no independent native-source.json for continuation", err)
		}
		result.Continuation = nil
	}
	if !reflect.DeepEqual(evidence, reopened) {
		t.Fatal("delayed completion changed original result evidence", reopened, err)
	}
	for _, name := range []string{worker.ToolCallsFile, nativeToolContextFile} {
		incomplete := copySource()
		delete(incomplete["files"].(map[string]any), name)
		if _, err := NativeWorkerResultEvidence("codex", directory, incomplete, services); err == nil {
			t.Fatalf("missing %s proof was admitted", name)
		}
	}
	retained, err := os.ReadFile(filepath.Join(directory, "source.json"))
	if err != nil || !bytes.Equal(captured, retained) {
		t.Fatal("delayed completion rewrote the captured result source", err)
	}
	if _, err := InvokeHostWorkerTool(directory, "submit", child, body, services); err == nil {
		t.Fatal("completed native turn issued another tool call")
	}
	for field, value := range map[string]any{"ID": "different-turn", "State": "running", "Model": "different-model", "Usage": map[string]any{"OutputTokens": 1}, "Tools": []any{host.InvocationToolCall{}, host.InvocationToolCall{}, host.InvocationToolCall{}}} {
		changed := copySource()
		changed["turn"].(map[string]any)[field] = value
		if _, err := NativeWorkerResultEvidence("codex", directory, changed, services); err == nil {
			t.Fatalf("changed captured %s facts were admitted", field)
		}
	}
	if completionBeforeSource {
		changed := copySource()
		changed["turn"].(map[string]any)["Tools"].([]any)[0].(map[string]any)["Name"] = "different-tool"
		if _, err := NativeWorkerResultEvidence("codex", directory, changed, services); err == nil {
			t.Fatal("changed captured tool fact was admitted as an original prefix")
		}
	}
	source["identity"] = parent
	if _, err := NativeWorkerResultEvidence("codex", directory, source, services); err == nil {
		t.Fatal("different child identity admitted")
	}
	for field := range permissionFacts {
		changed := copySource()
		changed["turn"].(map[string]any)[field] = "different"
		if _, err := NativeWorkerResultEvidence("codex", directory, changed, services); err == nil {
			t.Fatalf("changed source turn %s was admitted", field)
		}
	}
	partial := copySource()
	delete(partial["turn"].(map[string]any), "FileSystemSandboxPolicy")
	if _, err := NativeWorkerResultEvidence("codex", directory, partial, services); err == nil {
		t.Fatal("source turn with a missing captured field was admitted")
	}
	permissionsChanged := bytes.Replace(readTestFileBytes(t, rollout), []byte(`"id":":danger-full-access"`), []byte(`"id":":workspace"`), 1)
	if err := os.WriteFile(rollout, permissionsChanged, 0600); err != nil {
		t.Fatal(err)
	}
	if _, err := NativeWorkerResultEvidence("codex", directory, copySource(), services); err == nil {
		t.Fatal("source without matching original rollout provenance was admitted")
	}
}

func TestHostWorkerNativeFailureRetainsTerminalCause(t *testing.T) {
	for _, reason := range []string{"error", "blocked", "max-tokens"} {
		t.Run(reason, func(t *testing.T) {
			t.Parallel()
			directory := nativeSemanticToolFixture(t)
			value, err := readJSONFile(filepath.Join(directory, "native-request.json"))
			if err != nil {
				t.Fatal(err)
			}
			request := jsondoc.Object(value)
			prompt := "original managed action"
			ref := host.Invocation{Provider: host.DeepSeek, Session: "child", Parent: "parent", Turn: "0", Transcript: filepath.Join(directory, "native-session.jsonl")}
			var rows []any
			rows = append(rows, map[string]any{"header": map[string]any{"id": "child", "parentSession": "parent", "origin": "subagent", "isSeeded": false, "cwd": request["workspace"]}, "inheritedEventCount": 0})
			event := func(kind string, data any) {
				rows = append(rows, map[string]any{"sessionId": "child", "event": map[string]any{"seq": len(rows) - 1, "type": kind, "data": data}})
			}
			event("turn/start", map[string]any{"turn": 0})
			event("subagent/descriptor", map[string]any{"version": 3, "mode": "continuable"})
			event("user/message", map[string]any{"id": "input", "role": "user", "content": []any{map[string]any{"type": "text", "text": prompt}}})
			event("request/header", map[string]any{"header": map[string]any{"config": map[string]any{"provider": "native-provider", "model": "original-model", "reasoningEffort": "high"}}})
			publish := func() {
				t.Helper()
				var body []byte
				for _, row := range rows {
					line, err := json.Marshal(row)
					if err != nil {
						t.Fatal(err)
					}
					body = append(append(body, line...), '\n')
				}
				if err := os.WriteFile(ref.Transcript, body, 0600); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(filepath.Join(directory, "native-events.jsonl"), []byte("\n"), 0600); err != nil {
					t.Fatal(err)
				}
			}
			publish()
			request["provider"] = "dsh"
			services := referenceServices(ref)
			if err := writeAtomicJSON(filepath.Join(directory, "native-request.json"), request); err != nil {
				t.Fatal(err)
			}
			if _, err := HostWorkerResultSource(directory, services); err == nil {
				t.Fatal("running invocation became a failure")
			}
			if _, err := InvokeHostWorkerTool(directory, "submit", "child", json.RawMessage(`{"findings":[]}`), services); err != nil {
				t.Fatal(err)
			}
			terminal := map[string]any{"kind": reason}
			if reason == "error" {
				terminal["error"] = map[string]any{"message": "Original provider quota failure", "code": "RATE_LIMIT", "status": 429, "providerRetryAfterMs": 1234}
			}
			event("turn/end", map[string]any{"turn": 0, "reason": terminal})
			publish()
			source, err := HostWorkerResultSource(directory, services)
			if err != nil {
				t.Fatal(err)
			}
			evidence, err := NativeWorkerResultEvidence("dsh", directory, source, services)
			if err != nil || evidence.Identity != ref.Session || string(evidence.Answer) != `{"findings":[]}` {
				t.Fatal("failed native completion lost successful original submission", evidence, err)
			}
			actual, turn, err := hostWorkerInvocation(directory, services)
			if err != nil || actual != ref || turn.State != "failed" || turn.Reason != reason {
				t.Fatal("semantic evidence changed original terminal", actual, turn, err)
			}
			if reason == "error" && (!strings.Contains(nativeTurnFailure(turn), "Original provider quota failure") || !strings.Contains(nativeTurnFailure(turn), "1234")) {
				t.Fatal("structured native cause was lost", turn)
			}
			repeated, err := HostWorkerResultSource(directory, services)
			if err != nil || !hostEvidenceEqual(source, repeated) {
				t.Fatal("repeated observation changed original evidence", err)
			}
			if err := os.Remove(ref.Transcript); err != nil {
				t.Fatal(err)
			}
			if _, err := HostWorkerResultSource(directory, services); err == nil {
				t.Fatal("lost original native facts were accepted as a failure")
			}
		})
	}
}

func TestHostWorkerMissingSemanticsFailurePreservesSourceErrors(t *testing.T) {
	directory := nativeSemanticToolFixture(t)
	const child = "11111111-1111-4111-8111-111111111111"
	const parent = "22222222-2222-4222-8222-222222222222"
	const turn = "33333333-3333-4333-8333-333333333333"
	path := filepath.Join(t.TempDir(), "child.jsonl")
	var rollout []byte
	for _, record := range []map[string]any{
		{"type": "session_meta", "payload": map[string]any{"id": child, "source": map[string]any{"subagent": map[string]any{"thread_spawn": map[string]any{"parent_thread_id": parent}}}}},
		{"type": "event_msg", "payload": map[string]any{"type": "task_started", "turn_id": turn}},
		{"type": "turn_context", "payload": map[string]any{"turn_id": turn, "model": "original-model", "effort": "high"}},
	} {
		body, _ := json.Marshal(record)
		rollout = append(rollout, append(body, '\n')...)
	}
	if err := os.WriteFile(path, rollout, 0600); err != nil {
		t.Fatal(err)
	}
	value, err := readJSONFile(filepath.Join(directory, "native-request.json"))
	if err != nil {
		t.Fatal(err)
	}
	request := jsondoc.Object(value)
	request["provider"] = "codex"
	services := referenceServices(host.Invocation{Provider: host.Codex, Transcript: path, Session: child, Parent: parent, Turn: turn})
	if err := writeAtomicJSON(filepath.Join(directory, "native-request.json"), request); err != nil {
		t.Fatal(err)
	}
	if _, err := HostWorkerResultSource(directory, services); err == nil {
		t.Fatal("running turn became a completed failure")
	}
	complete, _ := json.Marshal(map[string]any{"type": "event_msg", "payload": map[string]any{"type": "task_complete", "turn_id": turn}})
	rollout = append(rollout, append(complete, '\n')...)
	if err := os.WriteFile(path, rollout, 0600); err != nil {
		t.Fatal(err)
	}
	if _, err := HostWorkerResultSource(directory, services); !errors.Is(err, ErrSemanticSubmissionMissing) {
		t.Fatal("missing result lost its exact failure", err)
	}
	if _, err := HostWorkerResultSource(directory, services); !errors.Is(err, ErrSemanticSubmissionMissing) {
		t.Fatal("repeated completion changed original missing semantics", err)
	}
	if err := os.WriteFile(filepath.Join(directory, worker.ToolCallsFile), []byte(""), 0600); err != nil {
		t.Fatal(err)
	}
	if _, err := HostWorkerResultSource(directory, services); err == nil || errors.Is(err, ErrSemanticSubmissionMissing) {
		t.Fatal("missing tool context became a model omission", err)
	}
	if _, err := HostWorkerResultSource(directory, services); err == nil {
		t.Fatal("unavailable tool evidence became an accepted failure")
	}
	if err := os.Remove(filepath.Join(directory, worker.ToolCallsFile)); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(directory, nativeToolContextFile), []byte(`{"facts":[]}`), 0600); err != nil {
		t.Fatal(err)
	}
	if _, err := HostWorkerResultSource(directory, services); err == nil {
		t.Fatal("lost original tool calls became a model omission")
	}
	if err := os.Remove(path); err != nil {
		t.Fatal(err)
	}
	if _, err := HostWorkerResultSource(directory, services); err == nil || errors.Is(err, ErrSemanticSubmissionMissing) {
		t.Fatal("lost native source became a model omission", err)
	}
	for _, name := range []string{"process.json", "exit.json", "native-error.json", "source.json"} {
		if _, err := os.Stat(filepath.Join(directory, name)); !os.IsNotExist(err) {
			t.Fatal("failure fabricated independent evidence", name, err)
		}
	}
}
