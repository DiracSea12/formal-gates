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
	"formal-gates/internal/engine/testkit"
	"formal-gates/internal/host"
)

func TestCodexInterruptionWaitsForOriginalTerminalAcrossReentry(t *testing.T) {
	if testkit.RunNativePackageTest(t) {
		return
	}
	root, f, _, verification := terminalReviewSourceFixture(t, true, false, startReviewCodeModeRun)
	_, run, err := f.SubmitControl(verification, nil)
	if err != nil {
		t.Fatal(err)
	}
	streams := reviewConversationCaller(t, run, workflowReviewConversationText(run))
	first, err := consumeWorkflow(streams, f, root, run.RunID)
	if err != nil || len(first.HostWorkers) != 1 {
		t.Fatal("original native worker was not published", first.Boundary, err)
	}
	var issued workflowHostWorker
	for _, worker := range first.HostWorkers {
		issued = worker
	}
	const child, turn = "01900000-0000-7000-8000-000000000008", "native-turn"
	model, effort := issued.Model, issued.ReasoningEffort
	if model == "" {
		model = "native-model"
	}
	if effort == "" {
		effort = "high"
	}
	nativeRoot := first.Run.Settings.Values.Native["codexConfigRoot"]
	childPath := filepath.Join(nativeRoot, "sessions", "2026", "10", "25", "rollout-native-"+child+".jsonl")
	var childRecords []byte
	appendRecord := func(target *[]byte, kind string, value any) {
		body, _ := json.Marshal(map[string]any{"timestamp": "2026-10-25T16:00:00.000Z", "type": kind, "payload": value})
		*target = append(append(*target, body...), '\n')
	}
	appendRecord(&childRecords, "session_meta", map[string]any{"id": child, "source": map[string]any{"subagent": map[string]any{"thread_spawn": map[string]string{"parent_thread_id": feedbackParent, "agent_path": "/root/" + issued.Native["taskName"].(string)}}}})
	appendRecord(&childRecords, "event_msg", map[string]string{"type": "task_started", "turn_id": turn})
	appendRecord(&childRecords, "turn_context", map[string]string{"turn_id": turn, "model": model, "effort": effort})
	childAgent := "/root/" + issued.Native["taskName"].(string)
	appendRecord(&childRecords, "response_item", map[string]any{"type": "agent_message", "id": "native-input-" + turn, "author": "/root", "recipient": childAgent, "content": []any{map[string]any{"type": "input_text", "text": "Message Type: NEW_TASK\nTask name: " + childAgent + "\nSender: /root\nPayload:\n" + facade.HostWorkerDispatchPrompt(issued.Material, issued.ResumeActionID)}}, "internal_chat_message_metadata_passthrough": map[string]string{"turn_id": turn}})
	mustWriteCLI(t, childPath, string(childRecords))
	parentPath := filepath.Join(nativeRoot, "sessions", "2026", "10", "25", "rollout-feedback-"+feedbackParent+".jsonl")
	parentRecords, err := os.ReadFile(parentPath)
	if err != nil {
		t.Fatal(err)
	}
	appendRecord(&parentRecords, "event_msg", map[string]any{"type": "item_completed", "thread_id": feedbackParent, "turn_id": "review-turn", "item": map[string]any{"type": "SubAgentActivity", "agent_thread_id": child, "agent_path": "/root/" + issued.Native["taskName"].(string)}})
	mustWriteCLI(t, parentPath, string(parentRecords))
	if _, err := f.ClaimHostWorker(issued.Material, "", child, nativeRoot, turn); err != nil {
		t.Fatal("original native child could not claim its issued material", err)
	}
	request, err := f.PrepareControl(facade.ControlInput{Request: protocol.ControlAbort})
	if err != nil {
		t.Fatal(err)
	}
	_, run, err = submitCLIControlWithHost(t, f, request)
	if err != nil {
		t.Fatal(err)
	}
	position := 0
	for index, ask := range run.PendingAsks {
		if ask.Control == protocol.ControlAbort {
			position = index + 1
		}
	}
	decision, err := f.PrepareControl(facade.ControlInput{Ask: position, Choice: "abort", Reason: "User stops the original native responsibility"})
	if err != nil {
		t.Fatal(err)
	}
	_, run, err = submitCLIControlWithHost(t, f, decision)
	if err != nil {
		t.Fatal(err)
	}
	run, err = f.Drive()
	if err != nil {
		t.Fatal(err)
	}
	var signed protocol.HostActionIntent
	for _, intent := range run.AdapterIntents {
		if intent.Terminate != nil && intent.Terminate.Identity == child {
			signed = intent
		}
	}
	if signed.ActionID == "" || workflowReviewConversationText(run) == "" {
		t.Fatal("original signed interruption and review were not both present")
	}
	if err := interruptWorkflowHostWorker(context.Background(), streams, f, signed); err == nil {
		t.Fatal("no native request fact suppressed the original signed interruption")
	} else {
		var pending *hostWorkerInterrupt
		if !errors.As(err, &pending) || len(pending.native) != 1 {
			t.Fatal("original interruption projection unavailable", err)
		}
	}
	activity, err := json.Marshal(map[string]any{
		"timestamp": "2026-10-25T16:00:01.000Z", "type": "event_msg", "payload": map[string]any{
			"type": "item_completed", "thread_id": feedbackParent, "turn_id": "review-turn",
			"item":          map[string]any{"type": "SubAgentActivity", "id": "exec-native-interruption", "kind": "interrupted", "agent_thread_id": child, "agent_path": "/root/" + issued.Native["taskName"].(string)},
			"started_at_ms": time.Date(2026, 10, 25, 16, 0, 1, 0, time.UTC).UnixMilli(), "completed_at_ms": time.Date(2026, 10, 25, 16, 0, 1, 0, time.UTC).UnixMilli(),
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	parentRecords = append(append(parentRecords, activity...), '\n')
	mustWriteCLI(t, parentPath, string(parentRecords))
	t.Logf("original_signed_intent=%s/%s child=%s turn=%s attempt=%s parent=%s parentTurn=review-turn item=review-item nativeCall=exec-native-interruption", signed.ActionID, signed.PayloadDigest, child, turn, signed.Terminate.AttemptID, feedbackParent)
	originalRequest, err := workflowHostRequest(issued.directory, "interrupt")
	if err != nil {
		t.Fatal(err)
	}
	reference := originalRequest["reference"].(host.Invocation)
	observation := workflowInterruptionObservation{ActionID: signed.ActionID, PayloadDigest: signed.PayloadDigest, Reference: reference}
	for _, changed := range []struct {
		name string
		edit func(*workflowInterruptionObservation)
	}{
		{"missing", nil},
		{"action", func(value *workflowInterruptionObservation) { value.ActionID = "another-original-action" }},
		{"digest", func(value *workflowInterruptionObservation) { value.PayloadDigest = "sha256:another-original-payload" }},
		{"previous turn", func(value *workflowInterruptionObservation) { value.Reference.Turn = "previous-native-turn" }},
		{"following turn", func(value *workflowInterruptionObservation) { value.Reference.Turn = "following-native-turn" }},
		{"continuation", func(value *workflowInterruptionObservation) { value.Reference.AfterTurn = turn }},
		{"child", func(value *workflowInterruptionObservation) { value.Reference.Session = feedbackParent }},
		{"parent", func(value *workflowInterruptionObservation) { value.Reference.Parent = child }},
		{"input", func(value *workflowInterruptionObservation) { value.Reference.InputDigest = "sha256:other-input" }},
	} {
		candidate := streams
		source := *streams.nativeSource
		candidate.nativeSource = &source
		if changed.edit != nil {
			value := observation
			changed.edit(&value)
			source.ObserveInterruptions = []workflowInterruptionObservation{value}
		}
		ctx, cancel := context.WithTimeout(context.Background(), 150*time.Millisecond)
		waitErr := interruptWorkflowHostWorker(ctx, candidate, f, signed)
		cancel()
		var pending *hostWorkerInterrupt
		if !errors.As(waitErr, &pending) || len(pending.native) != 1 || pending.intent.ActionID != signed.ActionID || pending.intent.PayloadDigest != signed.PayloadDigest || pending.native[0]["reference"] != reference {
			t.Fatal("missing or mismatched observation hid the original pending interruption", changed.name, waitErr)
		}
		if handled, stopped, err := f.HostWorkerTermination(signed); !handled || stopped || err != nil {
			t.Fatal("wrong observation changed original stop responsibility", changed.name, handled, stopped, err)
		}
	}
	observeCommand, err := json.Marshal(map[string]any{"observeInterruptions": []any{map[string]any{"actionId": signed.ActionID, "payloadDigest": signed.PayloadDigest, "reference": originalRequest["reference"]}}})
	if err != nil || json.Unmarshal(observeCommand, streams.nativeSource) != nil {
		t.Fatal("temporary observation input unavailable", err)
	}
	t.Logf("original_observe_command=%s", observeCommand)
	for range 2 {
		ctx, cancel := context.WithTimeout(context.Background(), 150*time.Millisecond)
		waitErr := interruptWorkflowHostWorker(ctx, streams, f, signed)
		cancel()
		if !errors.Is(waitErr, context.DeadlineExceeded) {
			t.Fatalf("original interruption request did not continue common wait while child remained running: %T %v", waitErr, waitErr)
		}
		if handled, stopped, err := f.HostWorkerTermination(signed); !handled || stopped || err != nil {
			t.Fatal("request or cancelled wait discharged original stop responsibility", handled, stopped, err)
		}
		f, err = facade.Open(root, run.RunID)
		if err != nil {
			t.Fatal(err)
		}
	}
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	done := make(chan error, 1)
	go func() { done <- interruptWorkflowHostWorker(ctx, streams, f, signed) }()
	select {
	case err := <-done:
		t.Fatal("reopened observer ended before original child terminal", err)
	case <-time.After(150 * time.Millisecond):
	}
	appendRecord(&childRecords, "event_msg", map[string]string{"type": "turn_aborted", "turn_id": turn, "reason": "interrupted"})
	mustWriteCLI(t, childPath, string(childRecords))
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	var saved struct {
		Content protocol.State `json:"content"`
	}
	receiptBody, err := os.ReadFile(filepath.Join(root, facade.EngineNamespace, run.RunID, "state.json"))
	if err != nil || json.Unmarshal(receiptBody, &saved) != nil {
		t.Fatal("original stop receipt unavailable", err)
	}
	receipt := saved.Content.HostActionReceipts[signed.ActionID]
	if receipt.Status != protocol.HostActionStatusExecuted || receipt.PayloadDigest != signed.PayloadDigest || receipt.LifecycleEvidence == nil || receipt.LifecycleEvidence.Identity != child || receipt.LifecycleEvidence.Event != protocol.LifecycleStop {
		t.Fatal("actual terminal did not supply original signed stop receipt", receipt)
	}
}

func TestCodexInterruptionObservationRequiresControllingDrive(t *testing.T) {
	metadata := json.RawMessage(`{"itemId":"original-item","callId":"original-mcp-call","x-codex-turn-metadata":{"thread_id":"original-parent","turn_id":"original-turn"}}`)
	observation := workflowInterruptionObservation{ActionID: "signed-stop", PayloadDigest: "sha256:original", Reference: host.Invocation{Session: "original-child", Parent: "original-parent", Turn: "original-child-turn", Transcript: "original-rollout", InputDigest: "sha256:input"}}
	raw, err := json.Marshal(map[string]any{"root": "original-root", "source": map[string]any{"transport": "codex-code-mode", "observeInterruptions": []workflowInterruptionObservation{observation}}})
	if err != nil {
		t.Fatal(err)
	}
	body, source, owner, err := workflowClaudeSource("drive", raw, metadata)
	if err != nil || source.Session != "original-parent" || source.Transport != "codex-code-mode" || len(source.ObserveInterruptions) != 1 || source.ObserveInterruptions[0] != observation || owner.Session != "original-parent" || owner.Provider != host.Codex || string(body) != `{"root":"original-root"}` {
		t.Fatal("original drive source lost the exact observation or actual caller", string(body), source, owner, err)
	}
	for _, name := range []string{"confirm_control", "confirm_native", "worker", "program_source"} {
		if _, _, _, err := workflowClaudeSource(name, raw, metadata); err == nil {
			t.Fatal("observation admitted outside the controlling drive", name)
		}
	}
	for _, input := range []string{
		`{"source":{"observeInterruptions":[{"actionId":"signed-stop"}]}}`,
		`{"source":{"session":"claude-parent","observeInterruptions":[{"actionId":"signed-stop"}]}}`,
		`{"source":{"transport":"codex-code-mode","session":"filled-parent","observeInterruptions":[{"actionId":"signed-stop"}]}}`,
	} {
		if _, _, _, err := workflowClaudeSource("drive", json.RawMessage(input), metadata); err == nil {
			t.Fatal("observation admitted with a foreign transport or caller", input)
		}
	}
	for _, entry := range confirmationTools() {
		tool := entry.(map[string]any)
		properties := tool["inputSchema"].(map[string]any)["properties"].(map[string]any)
		sourceFields := properties["source"].(map[string]any)["properties"].(map[string]any)
		_, exists := sourceFields["observeInterruptions"]
		if exists != (tool["name"] == "drive") {
			t.Fatal("observation schema leaked to another tool", tool["name"])
		}
	}
}
