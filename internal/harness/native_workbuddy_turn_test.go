package harness

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"testing"

	"formal-gates/internal/engine/definition"
	"formal-gates/internal/host"
	"formal-gates/internal/jsondoc"
)

func TestWorkBuddyNativeTurnsBoundToOriginalInput(t *testing.T) {
	const session = "9dafe8d8-cc63-4ec9-b39c-15926b4ea315"
	const execution = "issued"
	const firstResult = "01a1f592-29e4-76d1-9bf2-5463a0b7a64e"
	const currentResult = "01a1f592-2f14-779d-b8a9-7699887ae233"
	directory, cwd, workspace := t.TempDir(), t.TempDir(), t.TempDir()
	request := map[string]any{"workspace": workspace, "prompt": "issued text",
		"engine": map[string]any{"execution": map[string]any{"executionId": execution}}}
	initial := workbuddyTurnInputID(request, "", workbuddyResultClock(firstResult))
	current := workbuddyTurnInputID(request, initial, workbuddyResultClock(firstResult))
	init := map[string]any{"type": "system", "subtype": "init", "session_id": session, "cwd": cwd}
	start := func(id string) map[string]any {
		return map[string]any{"type": "system", "subtype": "status", "session_id": session, "_requestId": id}
	}
	terminal := func(result, id string, out int) map[string]any {
		return map[string]any{"type": "result", "subtype": "success", "is_error": false, "uuid": result,
			"session_id": session, "_requestId": id, "usage": map[string]any{"output_tokens": 80},
			"_meta": map[string]any{"codebuddy.ai/requestId": id, "codebuddy.ai/turnUsage": map[string]any{
				"requestId": id, "version": 1, "scope": "turn", "kind": "snapshot", "stages": []any{map[string]any{
					"id": "same-stage-name", "usage": map[string]any{"input_tokens": 5, "cache_read_input_tokens": 2, "output_tokens": out},
				}},
			}},
		}
	}
	tool := func(input, message string) map[string]any {
		return map[string]any{"type": "assistant", "session_id": session, "_requestId": input, "_messageId": message,
			"message": map[string]any{"content": []any{
				map[string]any{"type": "tool_use", "name": "mcp__gatetasks__" + nativeSemanticTool},
				map[string]any{"type": "tool_use", "name": "mcp__gatetasks__" + nativeWorkspaceTool},
			}}}
	}
	source := map[string]any{"sessionId": session, "nativeWorkspace": cwd, "workspace": workspace}
	if err := writeAtomicJSON(filepath.Join(directory, "native-source.json"), source); err != nil {
		t.Fatal(err)
	}
	if err := writeAtomicJSON(filepath.Join(directory, "native-request.json"), request); err != nil {
		t.Fatal(err)
	}
	events, err := os.Create(filepath.Join(directory, "native-events.jsonl"))
	if err != nil {
		t.Fatal(err)
	}
	defer events.Close()
	enc := json.NewEncoder(events)
	appendEvents := func(frames ...any) {
		t.Helper()
		for _, frame := range frames {
			if err := enc.Encode(frame); err != nil {
				t.Fatal(err)
			}
		}
	}
	appendEvents(map[string]any{"request": workbuddyInputFrame("issued text", session, initial)},
		init, start(initial), tool(initial, "first-assistant"), terminal(firstResult, initial, 7),
		map[string]any{"request": workbuddyInputFrame("approved recovery", session, current)}, init,
		start(initial), terminal(firstResult, initial, 7), start(current), tool(current, "current-assistant"))
	readTool := func(tool, input, message, expected string) (string, error) {
		t.Helper()
		metadata, err := json.Marshal(map[string]any{"workbuddy.ai/conversationId": session, "workbuddy.ai/requestId": input,
			"workbuddy.ai/messageId": message, "baggage": initial})
		if err != nil {
			t.Fatal(err)
		}
		return workbuddyToolTurn(context.Background(), directory, tool, metadata, expected)
	}
	for _, tool := range []string{nativeSemanticTool, nativeWorkspaceTool} {
		if got, err := readTool(tool, initial, "first-assistant", ""); got != "" || err == nil {
			t.Fatalf("a prior %s tool became the current call: %s %v", tool, got, err)
		}
		if got, err := readTool(tool, current, "current-assistant", ""); got != current || err != nil {
			t.Fatalf("current %s tool did not use the original request and assistant IDs: %s %v", tool, got, err)
		}
	}
	if got, err := readTool(nativeSemanticTool, initial, "first-assistant", initial); got != initial || err != nil {
		t.Fatalf("historical read lost the first accepted tool: %s %v", got, err)
	}
	appendEvents(terminal(currentResult, current, 11), terminal(currentResult, current, 11))
	count := 0
	id, err := workbuddyReadFrames(directory, request, func(frame any) error {
		if jsondoc.Get(frame, "type") == "result" {
			count++
			if jsondoc.Get(frame, "_requestId") != current {
				t.Fatal("stale result escaped the input boundary")
			}
		}
		return nil
	})
	if err != nil || id != current || count != 1 {
		t.Fatalf("replay did not preserve one current result: %s %d %v", id, count, err)
	}
	journal, err := readWorkbuddyTurnJournal(directory, request, false)
	if err != nil {
		t.Fatal(err)
	}
	usage, err := journal.usage()
	if err != nil || len(usage) != 2 || intOf(jsondoc.Get(jsondoc.Get(jsondoc.Get(usage[0], "providerData"), "usage"), "outputTokens")) != 7 ||
		intOf(jsondoc.Get(jsondoc.Get(jsondoc.Get(usage[1], "providerData"), "usage"), "outputTokens")) != 11 {
		t.Fatalf("usage counted a stale or duplicate terminal: %#v %v", usage, err)
	}
	body, err := json.Marshal(usage)
	if err != nil {
		t.Fatal(err)
	}
	provider, err := host.Lookup(host.WorkBuddy)
	if err != nil {
		t.Fatal(err)
	}
	total, err := provider.ReadUsage(bytes.NewReader(body))
	if err != nil || total != (host.Usage{InputCacheMissTokens: 6, InputCacheHitTokens: 4, OutputTokens: 18}) {
		t.Fatalf("cached tokens were counted again as uncached: %+v %v", total, err)
	}

	cancelled := workbuddyTurnInputID(request, current, workbuddyResultClock(currentResult))
	appendEvents(map[string]any{"request": workbuddyInputFrame("another approved input", session, cancelled)}, init, start(cancelled),
		map[string]any{"request": map[string]any{"type": "control_request", "request_id": "stop",
			"request": map[string]any{"subtype": "interrupt", "session_id": session}}},
		map[string]any{"type": "control_response", "response": map[string]any{"request_id": "stop", "subtype": "success",
			"response": map[string]any{"session_id": session, "interrupted": true}}},
		terminal("01a1f592-2f61-7167-8196-92b1f8979dee", cancelled, 0))
	if _, err := workbuddyReadFrames(directory, request, func(any) error {
		t.Fatal("native success after the original interrupt reached result observation")
		return nil
	}); !errors.Is(err, context.Canceled) {
		t.Fatalf("native interrupt did not retain the original stop: %v", err)
	}
}

func TestWorkBuddyStructuredFailureKeepsExternalRetrySeparate(t *testing.T) {
	terminal := map[string]any{"subtype": "error_during_execution", "is_error": true, "errors": []any{"401 upstream refused"}}
	turn := &workbuddyNativeTurn{id: "current", terminal: terminal}
	var retry *nativeTurnError
	if err := workbuddyTurnFailure(t.TempDir(), "session", turn, ExecutionServices{}); errors.As(err, &retry) {
		t.Fatalf("an unstructured string authorized retry: %v", err)
	}
	terminal["errors_info"] = []any{map[string]any{"status": 401, "category": "custom_model_auth"}}
	if err := workbuddyTurnFailure(t.TempDir(), "session", turn, ExecutionServices{}); !errors.As(err, &retry) ||
		retry.failureClass != definition.FailureTransientEngine || retry.turnID != turn.id {
		t.Fatalf("original provider authentication error lost its retry category: %v", err)
	}
}

func TestWorkBuddySemanticOmissionUsesCurrentToolAvailability(t *testing.T) {
	const session = "9dafe8d8-cc63-4ec9-b39c-15926b4ea315"
	const initialResult = "01a1f592-29e4-76d1-9bf2-5463a0b7a64e"
	const currentResult = "01a1f592-2f14-779d-b8a9-7699887ae233"
	cwd := t.TempDir()
	request := map[string]any{"prompt": "issued text",
		"engine": map[string]any{"execution": map[string]any{"executionId": "issued"}}}
	initial := workbuddyTurnInputID(request, "", workbuddyResultClock(initialResult))
	current := workbuddyTurnInputID(request, initial, workbuddyResultClock(initialResult))
	connected := []any{map[string]any{"name": "gatetasks", "status": "connected"}}
	for _, tc := range []struct {
		name    string
		servers []any
		class   definition.FailureClass
	}{
		{"disconnected", []any{map[string]any{"name": "gatetasks", "status": "failed"}}, definition.FailureTransientEngine},
		{"connected", connected, definition.FailureAgentRecoverable},
		{"unrecorded", nil, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			directory := t.TempDir()
			if err := writeAtomicJSON(filepath.Join(directory, "native-request.json"), request); err != nil {
				t.Fatal(err)
			}
			journal, err := newWorkbuddyTurnJournal(request, cwd)
			if err != nil {
				t.Fatal(err)
			}
			record := func(id, result, prompt string, servers []any) {
				t.Helper()
				if err := journal.sent(workbuddyInputFrame(prompt, session, id)); err != nil {
					t.Fatal(err)
				}
				for _, frame := range []any{
					map[string]any{"type": "system", "subtype": "init", "session_id": session, "cwd": cwd,
						"mcp_servers": servers, "tools": []any{"mcp__gatetasks__" + nativeSemanticTool}},
					map[string]any{"type": "system", "subtype": "status", "session_id": session, "_requestId": id},
					map[string]any{"type": "result", "subtype": "success", "uuid": result, "session_id": session,
						"is_error": false, "_requestId": id, "_meta": map[string]any{"codebuddy.ai/requestId": id}},
				} {
					if err := journal.observe(frame); err != nil {
						t.Fatal(err)
					}
				}
			}
			record(initial, initialResult, "issued text", connected)
			record(current, currentResult, "continuation", tc.servers)

			err = workbuddyTurnFailure(directory, session, journal.current(), ExecutionServices{})
			var failure *nativeTurnError
			if tc.class == "" {
				if err != ErrSemanticSubmissionMissing {
					t.Fatalf("without current MCP evidence, expected the original diagnostic: %v", err)
				}
			} else if !errors.As(err, &failure) || failure.failureClass != tc.class || failure.turnID != current {
				t.Fatalf("current tool availability must classify as %q: %v", tc.class, err)
			}
		})
	}
}
