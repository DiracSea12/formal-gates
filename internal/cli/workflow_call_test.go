package cli

import (
	"context"
	"encoding/json"
	"errors"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"formal-gates/internal/app"
	"formal-gates/internal/engine/testkit"
	"formal-gates/internal/engine/workflow"
	"formal-gates/internal/host"
)

func TestClaudeWorkerCallIsProvedByItsOriginalToolCall(t *testing.T) {
	f, root, streams := claudeConsumer(t)
	view, err := consumeWorkflow(streams, f, root, "native-consumer")
	if err != nil {
		t.Fatal(err)
	}
	op := nativeConsumerOperation(t, view)
	ref := nativeConsumerSource(t, op, "native-child", "original-turn")
	nativeConsumerObserve(t, streams, root, op, nativeConsumerFact(t, op, ref, workflow.ExecutionRunning, ""))
	nativeHome := view.Run.Settings.Values.Native["claudeConfigRoot"]
	t.Setenv("CLAUDE_CONFIG_DIR", nativeHome)
	mustWriteCLI(t, filepath.Join(nativeHome, "projects", "workspace", "native-parent.jsonl"), string(mustJSON(t, map[string]any{"type": "user", "uuid": "parent-input", "sessionId": "native-parent", "cwd": root, "message": map[string]any{"content": "original request"}})))
	read := workflowWorkerInput{Root: root, Execution: op.Ref, Operation: "workspace", Arguments: json.RawMessage(`{"action":"context"}`)}
	arguments := map[string]any{"root": root, "operation": "workspace", "arguments": read.Arguments, "execution": op.Ref}
	nativeConsumerRecord(t, ref.Transcript, map[string]any{"type": "assistant", "uuid": "tool", "sessionId": op.Parent, "agentId": ref.Session, "isSidechain": true, "requestRef": "request-" + ref.Turn, "message": map[string]any{"model": "claude-opus-model", "content": []any{map[string]any{"type": "tool_use", "id": "original-call", "name": "mcp__plugin_formal-gates_formal-gates__worker", "input": arguments}}}})
	expected := mustJSON(t, arguments)
	arguments["source"] = map[string]string{"session": op.Parent, "agent": ref.Session}
	raw := mustJSON(t, arguments)
	for range 2 {
		ctx, cancel := context.WithTimeout(context.Background(), time.Second)
		body, source, owner, err := workflowRequestSource(ctx, "worker", raw, json.RawMessage(`{"claudecode/toolUseId":"original-call"}`))
		cancel()
		if err != nil || string(body) != string(expected) || source.Agent != ref.Session || source.Transport != "" || owner.Session != op.Parent || owner.Provider != host.Claude {
			t.Fatal("original child call lost its arguments or scope", string(body), source, owner, err)
		}
		caller, err := host.ReadCall(json.RawMessage(`{"claudecode/toolUseId":"original-call"}`), &host.CallSource{Session: op.Parent, Agent: ref.Session})
		if err != nil {
			t.Fatal(err)
		}
		current := streams
		current.Context = t.Context()
		current.nativeCall, current.nativeSource, current.nativeTool, current.nativeArguments = &caller, source, "worker", body
		if _, err := callWorkflowWorker(read, current); err != nil || !workerCallReached(t, op, "original-call") {
			t.Fatal("original tool call rejected", err)
		}
		before := nativeConsumerState(t, f)
		expired, cancel := context.WithTimeout(t.Context(), time.Millisecond)
		defer cancel()
		current.Context = expired
		caller.CallID = "different-call"
		if _, err := callWorkflowWorker(read, current); !errors.Is(err, host.ErrInvocationPending) {
			t.Fatal("different tool-use acquired the original duty", err)
		}
		caller.CallID = "original-call"
		current.nativeTool = "different-tool"
		if _, err := callWorkflowWorker(read, current); !errors.Is(err, host.ErrInvocationPending) {
			t.Fatal("different tool name acquired the original duty", err)
		}
		current.nativeTool, current.nativeArguments = "worker", json.RawMessage(`{"operation":"submit"}`)
		if _, err := callWorkflowWorker(read, current); err == nil {
			t.Fatal("different native arguments acquired the original duty")
		}
		if !reflect.DeepEqual(before, nativeConsumerState(t, f)) {
			t.Fatal("rejected native tool source changed the original run")
		}

	}

	// Claude starts the calls of one message before it records that message.
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()
	call := func(id string) <-chan error {
		source := &host.CallSource{Session: op.Parent, Agent: ref.Session}
		caller, err := host.ReadCall(mustJSON(t, map[string]any{"claudecode/toolUseId": id}), source)
		if err != nil {
			t.Fatal(err)
		}
		current := streams
		current.Context, current.nativeCall, current.nativeSource = ctx, &caller, source
		current.nativeTool, current.nativeArguments = "worker", expected
		done := make(chan error, 1)
		go func() {
			_, err := callWorkflowWorker(read, current)
			done <- err
		}()
		return done
	}
	first, second := call("first-parallel-call"), call("second-parallel-call")
	if err := <-call("original-call"); err != nil {
		t.Fatal("waiting calls held up a recorded call", err)
	}
	select {
	case err := <-first:
		t.Fatal("a call was decided before its message was recorded", err)
	case err := <-second:
		t.Fatal("a call was decided before its message was recorded", err)
	default:
	}
	delete(arguments, "source")
	for _, id := range []string{"first-parallel-call", "second-parallel-call"} {
		nativeConsumerRecord(t, ref.Transcript, map[string]any{"type": "assistant", "uuid": id, "sessionId": op.Parent, "agentId": ref.Session, "isSidechain": true, "requestRef": "request-" + ref.Turn, "message": map[string]any{"model": "claude-opus-model", "stop_reason": "tool_use", "content": []any{map[string]any{"type": "tool_use", "id": id, "name": "mcp__plugin_formal-gates_formal-gates__worker", "input": arguments}}}})
	}
	if err := errors.Join(<-first, <-second); err != nil {
		t.Fatal("parallel calls of one message were refused", err)
	}
}

func TestRegisteredCallReachesOriginalWorkerBindingThroughServe(t *testing.T) {
	if testkit.RunNativePackageTest(t) {
		return
	}
	var decoded atomic.Int32
	descriptor := &host.Descriptor{ID: "worker-call-peer", InstallName: "worker-call-peer", Children: &host.ChildWorkers{}}
	descriptor.ReadCall = func(metadata host.CallMetadata, _ *host.CallSource) (host.Call, error) {
		raw := metadata.Fields["peer/call"]
		if len(raw) == 0 {
			return host.Call{}, nil
		}
		decoded.Add(1)
		var call host.Call
		if err := json.Unmarshal(raw, &call); err != nil {
			return host.Call{}, err
		}
		call.Provider = descriptor.ID
		return call, nil
	}
	if err := host.Register(descriptor); err != nil {
		t.Fatal(err)
	}
	root := t.TempDir()
	f := startAdmittedEngineRun(t, root)
	before, err := f.Show()
	if err != nil {
		t.Fatal(err)
	}
	for _, session := range []string{"peer-one", "peer-two", "peer-one"} {
		result := serveToolCall(t, nil, "worker", map[string]any{"root": root, "runId": "writer-exclusive", "operation": "workspace", "arguments": map[string]any{"action": "context"}}, false, nil, map[string]any{"peer/call": host.Call{Session: session, Turn: "turn-" + session, CallID: "call-" + session}})
		body := string(mustJSON(t, result))
		if result["isError"] != true || !strings.Contains(body, "execution") || strings.Contains(body, "HOST_CONTEXT_UNAVAILABLE") {
			t.Fatal("worker did not use the registered caller to resolve its original binding", session, result)
		}
	}
	after, err := f.Show()
	if err != nil || !reflect.DeepEqual(before, after) || decoded.Load() != 3 {
		t.Fatal("calling facts changed run eligibility or were decoded repeatedly", err, decoded.Load())
	}
}

func TestRegisteredExplicitSourceReachesOriginalParentThroughServe(t *testing.T) {
	const transport = "registered-peer-source"
	var decoded atomic.Int32
	descriptor := &host.Descriptor{ID: "explicit-call-peer", CallSource: &host.CallSourcePolicy{Transport: transport, DeferredControl: true}}
	descriptor.ReadCall = func(metadata host.CallMetadata, source *host.CallSource) (host.Call, error) {
		if source == nil || source.Transport != transport {
			return host.Call{}, nil
		}
		decoded.Add(1)
		var call host.Call
		if err := json.Unmarshal(metadata.Fields["peer/call"], &call); err != nil {
			return host.Call{}, err
		}
		call.Provider = descriptor.ID
		return call, nil
	}
	if err := host.Register(descriptor); err != nil {
		t.Fatal(err)
	}
	var schema map[string]any
	for _, value := range confirmationTools() {
		tool := value.(map[string]any)
		if tool["name"] == "worker" {
			schema = tool["inputSchema"].(map[string]any)
			break
		}
	}
	sourceSchema := schema["properties"].(map[string]any)["source"].(map[string]any)
	transports := sourceSchema["properties"].(map[string]any)["transport"].(map[string]any)["enum"].([]string)
	if sourceSchema["additionalProperties"] != false || !slices.Contains(transports, transport) ||
		!workflowCodeModeConfirmation(IO{nativeSource: &workflowNativeSource{Transport: transport}}) {
		t.Fatal("registered capabilities did not supply the explicit transport")
	}
	f, root, streams := codexConsumer(t)
	parent := streams.nativeCall.Session
	call := func(name, session, agent, requestedParent string) map[string]any {
		t.Helper()
		input := map[string]any{"root": root, "source": map[string]string{"transport": transport}}
		if name == "worker" {
			input["operation"], input["runId"], input["parent"] = "operations", "native-consumer", requestedParent
		}
		return serveToolCall(t, []string{"--root", root}, name, input, false, nil, map[string]any{
			"peer/call": host.Call{Session: session, Agent: agent, CallID: "peer-original-call"},
		})
	}
	if value := call("worker", parent, "", parent); value["isError"] != false || !strings.Contains(string(mustJSON(t, value)), "native-consumer") {
		t.Fatal("registered explicit source did not reach its original parent run", value)
	}
	before := nativeConsumerState(t, f)
	for _, test := range []struct{ name, caller, agent, parent, diagnostic string }{
		{"worker", parent, "", "wrong-parent", "original calling parent"},
		{"worker", "sibling-parent", "", "sibling-parent", "not bound to the original calling parent"},
		{"drive", "sibling-worker", "sibling-worker", "", "native child requires its original worker tool"},
	} {
		value := call(test.name, test.caller, test.agent, test.parent)
		if value["isError"] != true || !strings.Contains(string(mustJSON(t, value)), test.diagnostic) {
			t.Fatal("registered explicit source acquired different scope", value, test)
		}
	}
	if decoded.Load() != 4 || !reflect.DeepEqual(before, nativeConsumerState(t, f)) {
		t.Fatal("invalid original identities decoded the source repeatedly or wrote run state", decoded.Load())
	}
}

func TestNativeReplySessionPreservesFallbackAndErrors(t *testing.T) {
	for _, test := range []struct {
		name, metadata, source, owner, want string
		wantError                           bool
	}{
		{"metadata", `{"thread_id":"metadata"}`, "source", "owner", "metadata", false},
		{"source", "", "source", "owner", "source", false},
		{"owner", "", "", "owner", "owner", false},
		{"empty", "", "", "", "", false},
		{"metadata-error-with-source", `{"thread_id":42}`, "source", "owner", "source", true},
		{"metadata-error-with-owner", `{`, "", "owner", "owner", true},
	} {
		t.Run(test.name, func(t *testing.T) {
			streams := IO{Application: testDependencies(), Services: testExecutionServices(), nativeMetadata: json.RawMessage(test.metadata), owner: &app.OwnerBinding{Session: test.owner}}
			if test.source != "" {
				streams.nativeSource = &workflowNativeSource{Session: test.source}
			}
			session, err := workflowNativeSession(streams)
			if session != test.want || (err != nil) != test.wantError {
				t.Fatal(session, err, test.want, test.wantError)
			}
		})
	}
}
