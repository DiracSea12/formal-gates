package harness

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"

	"formal-gates/internal/atomicfile"
	"formal-gates/internal/engine/definition"
	"formal-gates/internal/host"
	"formal-gates/internal/jsondoc"

	"formal-gates/internal/engine/worker"
)

func TestClaudeLiveTurnBindsToolsAndNativeUsage(t *testing.T) {
	directory := t.TempDir()
	const session = "219d9f72-109f-466f-8198-aafbe604c41a"
	request := map[string]any{"provider": "claude", "workspace": directory, "prompt": "Issued development",
		"engine": map[string]any{"execution": map[string]any{"executionId": "issued-development"}}}
	requestPath := filepath.Join(directory, "native-request.json")
	if err := writeAtomicJSON(requestPath, request); err != nil {
		t.Fatal(err)
	}
	first := claudeContinuationInputID(request)
	second := claudeRetryInput(request, first)
	var transcript bytes.Buffer
	appendFrame := func(frame any) {
		t.Helper()
		if err := json.NewEncoder(&transcript).Encode(frame); err != nil {
			t.Fatal(err)
		}
	}
	publish := func() {
		t.Helper()
		if err := atomicfile.Publish(filepath.Join(directory, "native-events.jsonl"), transcript.Bytes(), 0600, false); err != nil {
			t.Fatal(err)
		}
	}
	lifecycle := func(id, state string) map[string]any {
		return map[string]any{"type": "command_lifecycle", "session_id": session, "command_uuid": id, "state": state}
	}
	start := func(id, sid, prompt string) {
		appendFrame(map[string]any{"request": claudeUserInput(prompt, sid, id)})
		appendFrame(lifecycle(id, "started"))
		appendFrame(map[string]any{"type": "system", "subtype": "init", "session_id": session, "cwd": directory,
			"model": "claude-haiku-4-5", "permissionMode": "default", "capabilities": []string{"msg_lifecycle_v1"}})
	}
	toolUse := func(id, name string) any {
		return map[string]any{"type": "assistant", "session_id": session,
			"message": map[string]any{"content": []any{map[string]any{"type": "tool_use", "id": id, "name": "mcp__gatetasks__" + name}}}}
	}
	result := func(id, reason string, isError bool, usage int) any {
		return map[string]any{"type": "result", "is_error": isError, "session_id": session, "user_message_uuid": id,
			"terminal_reason": reason, "usage": map[string]int{"input_tokens": 13, "output_tokens": usage}}
	}
	metadata := func(id string) json.RawMessage {
		raw, err := json.Marshal(map[string]any{"claudecode/toolUseId": id})
		if err != nil {
			t.Fatal(err)
		}
		return raw
	}
	start(first, "", request["prompt"].(string))
	appendFrame(toolUse("first-tool", nativeSemanticTool))
	appendFrame(result(first, "end_turn", false, 2))
	appendFrame(lifecycle(first, "completed"))
	start(second, session, nativeRetryPrompt("Claude", first, ErrSemanticSubmissionMissing.Error()))
	publish()
	cancelled, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := claudeToolTurn(cancelled, directory, nativeWorkspaceTool, metadata("not-yet-published"), ""); !errors.Is(err, context.Canceled) {
		t.Fatalf("early native tool did not obey MCP cancellation: %v", err)
	}
	if _, err := claudeToolTurn(context.Background(), directory, nativeSemanticTool, metadata("first-tool"), ""); err == nil {
		t.Fatal("stale tool was permitted in the current turn")
	}
	ctx, stop := context.WithTimeout(context.Background(), 5*time.Second)
	defer stop()
	bound := make(chan string, 1)
	go func() {
		turn, _ := claudeToolTurn(ctx, directory, nativeWorkspaceTool, metadata("current-tool"), "")
		bound <- turn
	}()
	appendFrame(toolUse("current-tool", nativeWorkspaceTool))
	publish()
	if got := <-bound; got != second {
		t.Fatalf("independent MCP call did not bind to the native assistant use: %s", got)
	}
	if _, err := claudeToolTurn(ctx, directory, nativeSemanticTool, metadata("current-tool"), ""); err == nil {
		t.Fatal("native workspace call identity was accepted as a semantic submission")
	}
	appendFrame(result(second, "end_turn", false, 7))
	appendFrame(lifecycle(second, "completed"))
	publish()
	if _, err := claudeToolTurn(ctx, directory, nativeWorkspaceTool, metadata("current-tool"), ""); err == nil {
		t.Fatal("a closed input executed another MCP call")
	}
	if got, err := claudeToolTurn(ctx, directory, nativeSemanticTool, metadata("first-tool"), first); err != nil || got != first {
		t.Fatalf("original first-turn tool could not be reread: %s %v", got, err)
	}
	usage, err := claudeExecutionUsage(directory, transcript.Bytes(), os.ReadFile)
	if err != nil || usage != (host.Usage{InputCacheMissTokens: 26, OutputTokens: 9}) {
		t.Fatalf("original physical execution counted each turn once: %+v %v", usage, err)
	}
	appendFrame(result(first, "end_turn", false, 100))
	if _, err := claudeExecutionUsage(directory, transcript.Bytes(), os.ReadFile); err == nil {
		t.Fatal("an older result was accepted a second time")
	}
}

func TestClaudeLiveTurnBusinessFailureRequiresOriginalContractProof(t *testing.T) {
	directory := t.TempDir()
	requestPath := filepath.Join(directory, "native-request.json")
	if err := writeAtomicJSON(requestPath, map[string]any{"provider": "claude", "workspace": resolveNativePath(directory)}); err != nil {
		t.Fatal(err)
	}
	proof, err := fileProofOf(requestPath)
	if err != nil {
		t.Fatal(err)
	}
	if err := writeAtomicJSON(filepath.Join(directory, nativeToolContextFile), nativeToolContext{Workspace: resolveNativePath(directory), RequestDigest: jsondoc.Text(proof["sha256"])}); err != nil {
		t.Fatal(err)
	}
	current := claudeTurn{input: "current", started: true, init: true, terminal: map[string]any{"is_error": false}}
	check := func(want definition.FailureClass, reason string) {
		t.Helper()
		err := claudeTurnFailure(directory, &current, ExecutionServices{})
		var failure *nativeTurnError
		if errors.As(err, &failure) != (want != "") || want != "" && (failure.failureClass != want || !bytes.Contains([]byte(err.Error()), []byte(reason))) {
			t.Fatalf("wrong original classification: want %q containing %q, got %v", want, reason, err)
		}
	}
	check("", "")
	current.init = map[string]any{"mcp_servers": []any{map[string]any{"name": "gatetasks", "status": "failed"}}}
	check(definition.FailureTransientEngine, "original semantic tool is unavailable")
	current.init = map[string]any{
		"mcp_servers": []any{map[string]any{"name": "gatetasks", "status": "connected"}},
		"tools":       []any{"mcp__gatetasks__" + nativeSemanticTool},
	}
	check(definition.FailureAgentRecoverable, ErrSemanticSubmissionMissing.Error())
	current.semanticTools = []string{"required-submit"}
	check("", "")
	putCall := func(id string, marked bool) {
		t.Helper()
		line, err := json.Marshal(map[string]any{"request": map[string]any{"method": "tools/call", "params": map[string]any{"name": nativeSemanticTool,
			"_meta": map[string]any{"claudecode/toolUseId": id}}}, "result": map[string]any{"isError": true,
			"structuredContent": map[string]any{"requirementRejected": marked}, "content": []any{map[string]any{"type": "text", "text": "original role result has an unknown field"}}}})
		if err != nil {
			t.Fatal(err)
		}
		if err := atomicfile.Publish(filepath.Join(directory, worker.ToolCallsFile), append(line, '\n'), 0600, false); err != nil {
			t.Fatal(err)
		}
	}
	putCall("previous-submit", true)
	check("", "")
	putCall("required-submit", false)
	check("", "")
	putCall("required-submit", true)
	check(definition.FailureAgentRecoverable, "original role result has an unknown field")
	current.terminal = map[string]any{"is_error": true, "terminal_reason": "api_error", "result": "original upstream refused"}
	check(definition.FailureTransientEngine, "original upstream refused")
}
