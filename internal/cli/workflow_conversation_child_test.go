package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"reflect"
	"testing"
	"time"

	"formal-gates/internal/engine/facade"
	"formal-gates/internal/engine/protocol"
	"formal-gates/internal/harness"
	"formal-gates/internal/host"
)

// The native peer creates one child from the original start request. Cancelling
// its transport wait leaves that child running while the conversation decides.
func TestWorkflowConversationWaitRetainsCreatedNativeChild(t *testing.T) {
	for _, pendingBeforeStart := range []bool{false, true} {
		t.Run(fmt.Sprintf("pendingBeforeStart=%t", pendingBeforeStart), func(t *testing.T) {
			assertWorkflowConversationNativeChild(t, pendingBeforeStart)
		})
	}
}

func assertWorkflowConversationNativeChild(t *testing.T, pendingBeforeStart bool) {
	t.Helper()
	f, root, streams := claudeConsumer(t)
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	input, feed := io.Pipe()
	output, writer := io.Pipe()
	t.Cleanup(func() { _ = feed.Close(); _ = input.Close(); _ = output.Close(); _ = writer.Close() })
	var diagnostics bytes.Buffer
	channel := &harness.HostChannel{}
	served := make(chan int, 1)
	go func() {
		served <- harness.ServeToolsWithContext(ctx, input, writer, &diagnostics, nil, func(context.Context, string, json.RawMessage, func(any) error, json.RawMessage) (any, error) {
			return nil, fmt.Errorf("the child peer cannot accept workflow controls")
		}, nil, channel)
	}()
	encoder, decoder := json.NewEncoder(feed), json.NewDecoder(output)
	send := func(value any) {
		t.Helper()
		if err := encoder.Encode(value); err != nil {
			t.Fatal(err)
		}
	}
	read := func() map[string]json.RawMessage {
		t.Helper()
		var value map[string]json.RawMessage
		if err := decoder.Decode(&value); err != nil {
			t.Fatal(err)
		}
		return value
	}
	send(map[string]any{"id": 1, "method": "initialize", "params": map[string]any{"protocolVersion": "2025-06-18", "capabilities": map[string]any{"experimental": map[string]any{"formal-gates/nativeChild": map[string]any{"provider": host.Claude, "version": 1}}}}})
	read()
	streams.Context = ctx
	streams.nativeChild = channel.NativeChild
	streams.nativeChildAvailable = channel.SupportsNativeChild
	streams.nativeForm = func(any) error { return fmt.Errorf("a pending chat decision opened a native form") }
	requestAbort := func() facade.Run {
		t.Helper()
		request, err := f.PrepareControl(facade.ControlInput{Request: protocol.ControlAbort})
		if err != nil {
			t.Fatal(err)
		}
		_, pending, err := f.SubmitConversationControl(request)
		if err != nil {
			t.Fatal(err)
		}
		return pending
	}
	var pending facade.Run
	if pendingBeforeStart {
		if _, err := f.Drive(); err != nil {
			t.Fatal(err)
		}
		pending = requestAbort()
	}
	type outcome struct {
		value workflowConsumption
		err   error
	}
	completed := make(chan outcome, 1)
	go func() {
		value, err := consumeWorkflow(streams, f, root, "native-consumer")
		completed <- outcome{value, err}
	}()
	start := read()
	var method string
	_ = json.Unmarshal(start["method"], &method)
	var issued struct {
		Operation, Directory, Prompt, Workspace, Model, ReasoningEffort string
		Reference                                                       host.Invocation
		Material                                                        facade.WorkerMaterial
	}
	if err := json.Unmarshal(start["params"], &issued); err != nil || method != "formal-gates/nativeChild" || issued.Operation != "start" || issued.Reference.Parent != streams.owner.Session || issued.Workspace != root || issued.Model != "opus" || issued.ReasoningEffort != "max" || issued.Prompt != facade.HostWorkerDispatchPrompt(issued.Material, "") {
		t.Fatal("native start lost its original operation, parent, material or configuration", issued, err)
	}
	run, err := f.Show()
	if err != nil {
		t.Fatal(err)
	}
	nativeHome := run.Settings.Values.Native["claudeConfigRoot"]
	path := filepath.Join(nativeHome, "projects", "workspace", "native-parent", "subagents", "agent-native-child.jsonl")
	var transcript, events bytes.Buffer
	appendRow := func(destination *bytes.Buffer, value any) {
		destination.Write(mustJSON(t, value))
		destination.WriteByte('\n')
	}
	appendRow(&transcript, map[string]any{"type": "user", "uuid": "native-input", "sessionId": "native-parent", "agentId": "native-child", "isSidechain": true, "cwd": root, "message": map[string]any{"content": issued.Prompt}})
	appendRow(&transcript, map[string]any{"type": "api-request", "id": "native-request", "sessionId": "native-parent", "agentId": "native-child", "params": map[string]any{"model": "claude-opus-model", "output_config": map[string]any{"effort": "max"}}})
	appendRow(&events, map[string]any{"type": "session.append", "event": map[string]any{"uuid": "native-input", "agentId": "native-child", "message": map[string]any{"type": "user", "content": []any{map[string]any{"type": "text", "text": issued.Prompt}}}}})
	appendRow(&events, map[string]any{"type": "turn.step", "event": map[string]any{"turnId": "native-turn", "agentId": "native-child", "index": 0, "model": "claude-opus-model", "effort": "max"}})
	mustWriteCLI(t, path, transcript.String())
	mustWriteCLI(t, filepath.Join(issued.Directory, "native-events.jsonl"), events.String())
	if _, err := f.ClaimHostWorker(issued.Material, "", "native-child", nativeHome, ""); err != nil {
		t.Fatal(err)
	}
	send(map[string]any{"id": json.RawMessage(start["id"]), "result": map[string]any{"accepted": true, "child": "native-child"}})
	if !pendingBeforeStart {
		observation := read()
		var observed struct {
			Operation string
			Material  facade.WorkerMaterial
		}
		if err := json.Unmarshal(observation["params"], &observed); err != nil || observed.Operation != "observe" || observed.Material != issued.Material {
			t.Fatal("observation lost the original child request", observed, err)
		}
		pending = requestAbort()
		cancelled := read()
		var cancelledMethod string
		var cancellation struct{ RequestID json.RawMessage }
		_ = json.Unmarshal(cancelled["method"], &cancelledMethod)
		_ = json.Unmarshal(cancelled["params"], &cancellation)
		if cancelledMethod != "notifications/cancelled" || !bytes.Equal(cancellation.RequestID, observation["id"]) {
			t.Fatal("foreground cancellation did not name the original native request", cancelled)
		}
		send(map[string]any{"id": json.RawMessage(observation["id"]), "result": map[string]any{"accepted": true, "child": "native-child"}})
	}
	result := <-completed
	if result.err != nil || result.value.Boundary != "ASK" || len(result.value.Run.PendingAsks) != 1 || result.value.Run.PendingAsks[0].RequestID != pending.PendingAsks[0].RequestID {
		t.Fatal("foreground wait did not return the unchanged chat decision", result.value.Boundary, result.err)
	}
	before := map[string]string{}
	for _, file := range []string{path, filepath.Join(issued.Directory, "native-request.json"), filepath.Join(issued.Directory, "native-events.jsonl")} {
		body, err := os.ReadFile(file)
		if err != nil {
			t.Fatal(err)
		}
		before[file] = string(body)
	}
	for range 2 {
		reopened, err := facade.Open(root, pending.RunID)
		if err != nil {
			t.Fatal(err)
		}
		value, err := consumeWorkflow(streams, reopened, root, pending.RunID)
		if err != nil || value.Boundary != "ASK" || len(value.HostActions) != 0 || len(value.HostWorkers) != 0 {
			t.Fatal("chat reentry repeated or interrupted the native child", value.Boundary, err)
		}
		projection, err := reopened.ProjectHostWorker(issued.Material, "")
		if err != nil || projection.State != "running" || projection.Identity != "native-child" || projection.Material != issued.Material {
			t.Fatal("the original child lost its running identity", projection, err)
		}
		for _, intent := range value.Run.AdapterIntents {
			if intent.Terminate != nil {
				t.Fatal("waiting for the user's chat decision issued a child termination", intent)
			}
		}
		for file, content := range before {
			body, err := os.ReadFile(file)
			if err != nil || string(body) != content {
				t.Fatal("chat reentry changed the original child evidence", file, err)
			}
		}
		if len(value.Run.PendingAsks) != 1 || value.Run.PendingAsks[0].RequestID != pending.PendingAsks[0].RequestID || value.Run.PendingAsks[0].Control != pending.PendingAsks[0].Control || !reflect.DeepEqual(value.Run.PendingAsks[0].Options, pending.PendingAsks[0].Options) {
			t.Fatal("chat reentry changed the pending decision")
		}
	}
	_ = feed.Close()
	if code := <-served; code != 0 || diagnostics.Len() != 0 {
		t.Fatal("native transport failed", code, diagnostics.String())
	}
}
