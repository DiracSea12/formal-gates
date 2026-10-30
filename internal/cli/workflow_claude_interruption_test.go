package cli

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"

	"formal-gates/internal/engine/facade"
	"formal-gates/internal/engine/protocol"
	"formal-gates/internal/host"
)

func TestClaudeInterruptionWaitsForOriginalTerminalAcrossReentry(t *testing.T) {
	f, root, streams := claudeConsumer(t)
	first, err := consumeWorkflow(streams, f, root, "native-consumer")
	if err != nil || len(first.HostWorkers) != 1 {
		t.Fatal(first, err)
	}
	var issued workflowHostWorker
	for _, worker := range first.HostWorkers {
		issued = worker
	}
	write := func(path string, values ...any) {
		t.Helper()
		var body []byte
		for _, value := range values {
			line, err := json.Marshal(value)
			if err != nil {
				t.Fatal(err)
			}
			body = append(append(body, line...), '\n')
		}
		mustWriteCLI(t, path, string(body))
	}
	nativeHome := first.Run.Settings.Values.Native["claudeConfigRoot"]
	input := facade.HostWorkerDispatchPrompt(issued.Material, "")
	path := filepath.Join(nativeHome, "projects", "workspace", "native-parent", "subagents", "agent-native-child.jsonl")
	write(path, map[string]any{"type": "user", "uuid": "native-input", "sessionId": "native-parent", "agentId": "native-child", "isSidechain": true, "cwd": root, "message": map[string]any{"content": input}})
	events := []any{
		map[string]any{"type": "session.append", "event": map[string]any{"uuid": "native-input", "agentId": "native-child", "message": map[string]any{"type": "user", "content": []any{map[string]any{"type": "text", "text": input}}}}},
		map[string]any{"type": "turn.step", "event": map[string]any{"turnId": "native-turn", "agentId": "native-child", "index": 0, "model": "claude-opus-model", "effort": "max"}},
	}
	eventPath := filepath.Join(issued.directory, "native-events.jsonl")
	write(eventPath, events...)
	if _, err := f.ClaimHostWorker(issued.Material, "", "native-child", nativeHome, ""); err != nil {
		t.Fatal(err)
	}
	request, err := f.PrepareControl(facade.ControlInput{Request: protocol.ControlAbort})
	if err != nil {
		t.Fatal(err)
	}
	_, run, err := submitCLIControlWithHost(t, f, request)
	if err != nil {
		t.Fatal(err)
	}
	position := 0
	for index, ask := range run.PendingAsks {
		if ask.Control == protocol.ControlAbort {
			position = index + 1
		}
	}
	decision, err := f.PrepareControl(facade.ControlInput{Ask: position, Choice: "abort", Reason: "Stop the original isolated native responsibility"})
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err := submitCLIControlWithHost(t, f, decision); err != nil {
		t.Fatal(err)
	}
	run, err = f.Drive()
	if err != nil {
		t.Fatal(err)
	}
	var intent protocol.HostActionIntent
	for _, candidate := range run.AdapterIntents {
		if candidate.Terminate != nil {
			intent = candidate
		}
	}
	if intent.ActionID == "" {
		t.Fatal("original abort did not issue a signed native termination")
	}
	if err := interruptWorkflowHostWorker(context.Background(), streams, f, intent); err == nil {
		t.Fatal("missing actual SDK call evidence suppressed the original native control")
	} else {
		var action *hostWorkerInterrupt
		if !errors.As(err, &action) || len(action.native) != 1 {
			t.Fatal("original native TaskStop was not returned", err)
		}
	}
	ref := host.Invocation{Parent: "native-parent", Session: "native-child", Turn: "native-turn", UsageTranscript: eventPath}
	control := map[string]any{"agentId": ref.Session, "turnId": ref.Turn, "source": map[string]any{"session": ref.Parent}, "actionId": intent.ActionID, "payloadDigest": intent.PayloadDigest, "input": map[string]any{"tool": "TaskStop", "task_id": ref.Session}, "result": map[string]any{"result": map[string]any{"task_id": ref.Session, "task_type": "local_agent"}, "text": "original SDK response"}}
	controlRow := map[string]any{"type": "tool.call", "event": control}
	for _, changed := range []struct{ Field, Value string }{{"turnId", "previous-turn"}, {"actionId", "previous-intent"}, {"payloadDigest", "previous-payload"}} {
		original := control[changed.Field]
		control[changed.Field] = changed.Value
		write(eventPath, append(events, controlRow)...)
		if observed, err := host.ClaudeStopObserved(ref, intent.ActionID, intent.PayloadDigest); observed || err != nil {
			t.Fatal("another original turn/intent supplied this control fact", changed, observed, err)
		}
		control[changed.Field] = original
	}
	for _, result := range []any{map[string]any{"deny": "native permission declined"}, map[string]any{"isError": true, "text": "native interruption failed"}} {
		original := control["result"]
		control["result"] = result
		write(eventPath, append(events, controlRow)...)
		if observed, err := host.ClaudeStopObserved(ref, intent.ActionID, intent.PayloadDigest); observed || err != nil {
			t.Fatal("native refusal was treated as a successful call", observed, err)
		}
		if handled, stopped, err := f.HostWorkerTermination(intent); !handled || stopped || err != nil {
			t.Fatal("native refusal discharged the original stop responsibility", handled, stopped, err)
		}
		control["result"] = original
	}
	events = append(events, controlRow)
	write(eventPath, events...)
	for range 2 {
		ctx, cancel := context.WithTimeout(context.Background(), 150*time.Millisecond)
		err := interruptWorkflowHostWorker(ctx, streams, f, intent)
		cancel()
		if !errors.Is(err, context.DeadlineExceeded) {
			t.Fatal("successful original control returned another TaskStop or fabricated termination", err)
		}
		if handled, stopped, err := f.HostWorkerTermination(intent); !handled || stopped || err != nil {
			t.Fatal("call response or cancelled wait discharged stop", handled, stopped, err)
		}
		f, err = facade.Open(root, "native-consumer")
		if err != nil {
			t.Fatal(err)
		}
	}
	done := make(chan error, 1)
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	go func() { done <- interruptWorkflowHostWorker(ctx, streams, f, intent) }()
	select {
	case err := <-done:
		t.Fatal("reopened native wait ended before its terminal evidence", err)
	case <-time.After(150 * time.Millisecond):
	}
	events = append(events, map[string]any{"type": "turn.complete", "event": map[string]any{"agentId": ref.Session, "turnId": ref.Turn, "reason": "aborted", "isAborted": true}})
	write(eventPath, events...)
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	var saved struct {
		Content protocol.State `json:"content"`
	}
	body, err := os.ReadFile(filepath.Join(root, facade.EngineNamespace, "native-consumer", "state.json"))
	if err != nil || json.Unmarshal(body, &saved) != nil {
		t.Fatal("original stop receipt unavailable", err)
	}
	receipt := saved.Content.HostActionReceipts[intent.ActionID]
	if receipt.Status != protocol.HostActionStatusExecuted || receipt.PayloadDigest != intent.PayloadDigest || receipt.LifecycleEvidence == nil || receipt.LifecycleEvidence.Identity != ref.Session || receipt.LifecycleEvidence.Event != protocol.LifecycleStop {
		t.Fatal("actual terminal did not supply the original signed stop receipt", receipt)
	}
}
