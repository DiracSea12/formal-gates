package host

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
)

const (
	codexChildID  = "01900000-0000-7000-8000-000000000001"
	codexParentID = "01900000-0000-7000-8000-000000000002"
)

func TestCodexMCPResultPreservesNativeCallFacts(t *testing.T) {
	for _, scenario := range []struct {
		name, status string
		toolError    any
		isError      any
	}{
		{name: "completed", status: "completed"},
		{name: "failed", status: "failed"},
		{name: "failed with success result", status: "failed", isError: false},
		{name: "in progress", status: "inProgress"},
		{name: "missing status"},
		{name: "transport error", status: "completed", toolError: map[string]string{"message": "transport failed"}},
		{name: "result error", status: "completed", isError: true},
	} {
		t.Run(scenario.name, func(t *testing.T) {
			result := map[string]any{"content": []any{}, "structuredContent": map[string]any{"boundary": "HOST_FEEDBACK", "feedbackSources": []any{map[string]string{"finding": "1"}}}}
			if scenario.isError != nil {
				result["isError"] = scenario.isError
			}
			item := map[string]any{"type": "McpToolCall", "id": "feedback", "server": "formal-gates", "tool": "drive", "arguments": map[string]any{}, "status": scenario.status, "result": result, "error": scenario.toolError}
			path := filepath.Join(t.TempDir(), "rollout.jsonl")
			body := codexIdentity(codexChildID, codexParentID) + codexStarted("turn") + codexContext("turn", "model", "high") + codexRecord("event_msg", map[string]any{"type": "item_completed", "thread_id": codexChildID, "turn_id": "turn", "item": item})
			if err := os.WriteFile(path, []byte(body), 0600); err != nil {
				t.Fatal(err)
			}
			thread, err := ReadCodexThread(path)
			if err != nil || len(thread.Turns) != 1 || len(thread.Turns[0].Tools) != 1 {
				t.Fatal("native completed item unavailable", err, thread)
			}
			call := thread.Turns[0].Tools[0]
			original, _ := json.Marshal(result)
			if call.Namespace != "formal-gates" || call.Name != "drive" || call.NativeStatus != scenario.status || string(call.Output) != string(original) {
				t.Fatal("native parser changed the original call facts", call)
			}

		})
	}
}

func codexRecord(kind string, payload any) string {
	raw, err := json.Marshal(map[string]any{"type": kind, "payload": payload})
	if err != nil {
		panic(err)
	}
	return string(raw) + "\n"
}

func codexIdentity(id, parent string) string {
	var source any = "vscode"
	if parent != "" {
		source = map[string]any{"subagent": map[string]any{"thread_spawn": map[string]any{"parent_thread_id": parent, "agent_path": "/root/worker"}}}
	}
	return codexRecord("session_meta", map[string]any{"id": id, "session_id": codexParentID, "model_provider": "openai", "originator": "Codex Desktop", "cli_version": "0.163.0", "source": source})
}

func codexStarted(id string) string {
	return codexRecord("event_msg", map[string]any{"type": "task_started", "turn_id": id})
}

func codexContext(id, model, effort string) string {
	return codexRecord("turn_context", map[string]any{"turn_id": id, "model": model, "effort": effort, "approval_policy": "on-request", "approvals_reviewer": "auto_review", "sandbox_policy": map[string]any{"type": "workspace-write"}})
}

func codexResponseUsage(thread, turn, response string, input, cached, output int) string {
	return codexRecord("token_usage_record", map[string]any{"thread_id": thread, "turn_id": turn, "response_id": response, "usage": map[string]int{"input_tokens": input, "cached_input_tokens": cached, "output_tokens": output}, "thread_token_usage": map[string]int{"input_tokens": 99999, "output_tokens": 99999}})
}

func codexTool(kind, call, turn string, fields map[string]any) string {
	fields["type"], fields["call_id"] = kind, call
	fields["internal_chat_message_metadata_passthrough"] = map[string]string{"turn_id": turn}
	return codexRecord("response_item", fields)
}

func TestCodexThreadCountsOriginalResponsesWithinEachTurn(t *testing.T) {
	start := codexIdentity(codexParentID, "") + codexStarted("first")
	missing := codexRecord("token_usage_record", map[string]string{
		"thread_id": codexParentID, "turn_id": "first", "response_id": "r",
	})
	for _, end := range []string{"", codexStarted("second")} {
		if _, err := parseCodexThread(strings.NewReader(start + missing + end)); err == nil || !strings.Contains(err.Error(), "no parseable token usage") {
			t.Fatal("turn with only missing usage", err)
		}
	}
	mirror := codexRecord("token_usage_record", map[string]any{
		"thread_id": codexParentID, "turn_id": "first", "response_id": "r",
		"usage": map[string]int{"input_tokens": 8}, "thread_token_usage": map[string]int{},
	})
	raw := start + missing + mirror + codexResponseUsage(codexParentID, "first", "r", 9, 2, 1) +
		codexResponseUsage(codexParentID, "first", "other", 4, 7, 2) + missing +
		codexStarted("second") + codexResponseUsage(codexParentID, "second", "r", 11, 3, 5)
	thread, err := parseCodexThread(strings.NewReader(raw))
	if err != nil || len(thread.Turns) != 2 {
		t.Fatal(err, thread.Turns)
	}
	first, second := thread.Turns[0], thread.Turns[1]
	if !first.UsageAvailable || first.Usage != (Usage{InputCacheHitTokens: 7, OutputTokens: 2}) ||
		!second.UsageAvailable || second.Usage != (Usage{InputCacheHitTokens: 3, InputCacheMissTokens: 8, OutputTokens: 5}) {
		t.Fatal("response identity or cumulative baseline leaked across turns", first.Usage, second.Usage)
	}
}

func TestCodexThreadExcludesInheritedIdentityContextAndUsage(t *testing.T) {
	usage := codexResponseUsage(codexChildID, "child-turn", "child-response", 70, 40, 9)
	raw := codexIdentity(codexChildID, codexParentID) + codexIdentity(codexParentID, "") +
		codexContext("parent-turn", "parent-model", "low") + codexResponseUsage(codexParentID, "parent-turn", "parent-response", 500, 100, 80) +
		codexStarted("child-turn") + codexContext("child-turn", "child-model", "high") + usage + usage +
		codexRecord("event_msg", map[string]any{"type": "token_count", "info": map[string]any{"total_token_usage": map[string]int{"input_tokens": 88888}}}) +
		codexRecord("event_msg", map[string]string{"type": "task_complete", "turn_id": "child-turn"}) +
		codexStarted("followup-turn") + codexContext("followup-turn", "followup-model", "medium") +
		codexResponseUsage(codexChildID, "followup-turn", "followup-response", 32, 5, 3)
	thread, err := parseCodexThread(strings.NewReader(raw))
	if err != nil {
		t.Fatal(err)
	}
	if err := thread.ValidateIdentity(codexChildID, codexParentID); err != nil {
		t.Fatal(err)
	}
	if !thread.SourceSubagent || thread.AgentPath != "/root/worker" {
		t.Fatalf("native identity lost: %+v", thread)
	}
	if len(thread.Turns) != 2 {
		t.Fatal(thread.Turns)
	}
	first, current := thread.Turns[0], thread.Turns[1]
	if first.State != "completed" || first.Model != "child-model" || first.Effort != "high" || string(first.ApprovalPolicy) != `"on-request"` || first.ApprovalsReviewer != "auto_review" || string(first.SandboxPolicy) != `{"type":"workspace-write"}` || first.Usage != (Usage{InputCacheHitTokens: 40, InputCacheMissTokens: 30, OutputTokens: 9}) || !first.UsageAvailable {
		t.Fatalf("first local turn: %+v", first)
	}
	if current.ID != "followup-turn" || current.State != "running" || current.Model != "followup-model" || current.Effort != "medium" || current.Usage != (Usage{InputCacheHitTokens: 5, InputCacheMissTokens: 27, OutputTokens: 3}) {
		t.Fatalf("current local turn: %+v", current)
	}
	repeated, err := parseCodexThread(strings.NewReader(raw))
	if err != nil || !reflect.DeepEqual(thread, repeated) {
		t.Fatal("repeated observation changed native facts", err)
	}
	if err := thread.ValidateIdentity(codexChildID, "01900000-0000-7000-8000-000000000003"); err == nil {
		t.Fatal("accepted wrong parent")
	}
	if err := thread.ValidateIdentity(codexParentID, ""); err == nil {
		t.Fatal("accepted inherited parent as entity")
	}
}

func TestCodexThreadReadsMarkedConversationBeforeFirstTask(t *testing.T) {
	for _, scenario := range []struct {
		name, item    string
		inherited     bool
		afterStart    bool
		rootSession   bool
		wantInherited bool
	}{
		{name: "standalone tool output", item: `{"type":"function_call_output","name":"delivery","output":"parent text"}`, inherited: true, wantInherited: true},
		{name: "user message", item: `{"type":"message","role":"user"}`, inherited: true, wantInherited: true},
		{name: "assistant message", item: `{"type":"message","role":"assistant"}`, inherited: true, wantInherited: true},
		{name: "developer instructions", item: `{"type":"message","role":"developer"}`, inherited: true},
		{name: "system instructions", item: `{"type":"message","role":"system"}`, inherited: true},
		{name: "linked inherited tool output", item: `{"type":"function_call_output","call_id":"call-1","output":"parent text"}`, inherited: true, wantInherited: true},
		{name: "linked unmarked tool output", item: `{"type":"function_call_output","call_id":"call-1","output":"local text"}`},
		{name: "unmarked context output", item: `{"type":"function_call_output","output":"inherited_user_message: true"}`},
		{name: "message after the first task starts", item: `{"type":"message","role":"user"}`, inherited: true, afterStart: true},
		{name: "root conversation", item: `{"type":"message","role":"user"}`, inherited: true, rootSession: true},
	} {
		t.Run(scenario.name, func(t *testing.T) {
			item, err := json.Marshal(map[string]any{
				"type":     "response_item",
				"payload":  json.RawMessage(scenario.item),
				"metadata": map[string]bool{"inherited_user_message": scenario.inherited},
			})
			if err != nil {
				t.Fatal(err)
			}
			record := string(item) + "\n"
			start := codexStarted("native-task") + codexContext("native-task", "model", "low")
			body := codexIdentity(codexChildID, codexParentID)
			if scenario.rootSession {
				body = codexIdentity(codexParentID, "")
			}
			if scenario.afterStart {
				body += start + record
			} else {
				body += record + start
			}
			thread, err := parseCodexThread(strings.NewReader(body))
			if err != nil {
				t.Fatal(err)
			}
			if thread.InheritedParentConversation != scenario.wantInherited {
				t.Fatalf("inherited parent conversation = %t, want %t", thread.InheritedParentConversation, scenario.wantInherited)
			}
		})
	}
}

func TestCodexThreadPreservesNativeToolFactsWithoutInferringSuccess(t *testing.T) {
	raw := codexIdentity(codexChildID, codexParentID) + codexStarted("turn") + codexContext("turn", "model", "high") +
		codexTool("function_call", "message", "turn", map[string]any{"namespace": "collaboration", "name": "send_message", "arguments": `{"target":"/root","message":"status"}`}) +
		codexTool("function_call_output", "message", "turn", map[string]any{"output": ""}) +
		codexTool("custom_tool_call", "wrapper", "turn", map[string]any{"name": "exec", "input": `await tools.mcp__formal_gates__submit_semantics({semantic:{status:"PASS"}})`}) +
		codexTool("custom_tool_call_output", "wrapper", "turn", map[string]any{"output": []any{map[string]any{"type": "input_text", "text": `{"isError":true,"error":"rejected"}`}}}) +
		codexTool("function_call", "pending", "turn", map[string]any{"namespace": "collaboration", "name": "send_message", "arguments": `{}`})
	thread, err := parseCodexThread(strings.NewReader(raw))
	if err != nil {
		t.Fatal(err)
	}
	if thread.InheritedParentConversation {
		t.Fatal("the child's own tool calls were marked as inherited context")
	}
	tools := thread.Turns[0].Tools
	if len(tools) != 3 || tools[0].Name != "send_message" || tools[0].Namespace != "collaboration" || string(tools[0].Output) != `""` || tools[1].Name != "exec" || tools[1].Type != "custom_tool_call" || tools[1].Input == "" || !strings.Contains(string(tools[1].Output), "rejected") || tools[2].Output != nil {
		t.Fatalf("native calls/results changed: %+v", tools)
	}
	if thread.Turns[0].UsageAvailable || thread.Turns[0].State != "running" {
		t.Fatal("unfinished tool or missing metering was treated as completion")
	}
}

func TestCodexStopRequiresRegisteredPathAndOriginalTurn(t *testing.T) {
	descriptor, err := Lookup(Codex)
	if err != nil {
		t.Fatal(err)
	}
	children := descriptor.Children
	identity := codexIdentity(codexChildID, codexParentID)
	path := writeCodexRollout(t, t.TempDir(), codexChildID, identity)
	ref := Invocation{Provider: Codex, Session: codexChildID, Parent: codexParentID, AgentPath: "/root/worker", Transcript: path}
	if !children.StopRetryTarget(ref, "worker") || children.StopRetryTarget(ref, "sibling") {
		t.Fatal("retry did not identify the registered locator")
	}
	if active, err := children.StopTargetActive(ref); active || !errors.Is(err, ErrInvocationPending) {
		t.Fatal("a child without a turn acquired an active stop", active, err)
	}
	if err := os.WriteFile(path, []byte(identity+codexStarted("original")+codexStarted("followup")), 0600); err != nil {
		t.Fatal(err)
	}
	if active, err := children.StopTargetActive(ref); err != nil || active {
		t.Fatal("the initial turn was replaced by later activity", active, err)
	}
	ref.Turn = "followup"
	if active, err := children.StopTargetActive(ref); err != nil || !active {
		t.Fatal("an explicitly bound turn was lost", active, err)
	}
	for _, alter := range []func(*Invocation){
		func(r *Invocation) { r.Parent = codexChildID },
		func(r *Invocation) { r.Session = codexParentID },
		func(r *Invocation) { r.AgentPath = "/root/sibling/worker" },
		func(r *Invocation) { r.Turn = "missing" },
	} {
		other := ref
		alter(&other)
		if active, err := children.StopTargetActive(other); active || err == nil {
			t.Fatal("another native target was accepted", other)
		}
	}
}

func TestCodexThreadInterruptedTurnAndFollowupShareOriginalIdentity(t *testing.T) {
	raw := codexIdentity(codexChildID, codexParentID) + codexStarted("interrupted-turn") + codexContext("interrupted-turn", "model", "high") +
		codexResponseUsage(codexChildID, "interrupted-turn", "interrupted-response", 9, 3, 2) +
		codexRecord("event_msg", map[string]string{"type": "turn_aborted", "turn_id": "interrupted-turn", "reason": "interrupted"}) +
		codexStarted("followup-turn") + codexContext("followup-turn", "model", "high") +
		codexRecord("event_msg", map[string]string{"type": "turn_aborted", "turn_id": "followup-turn", "reason": "other"})
	thread, err := parseCodexThread(strings.NewReader(raw))
	if err != nil {
		t.Fatal(err)
	}
	if err := thread.ValidateIdentity(codexChildID, codexParentID); err != nil {
		t.Fatal(err)
	}
	if len(thread.Turns) != 2 || thread.Turns[0].State != "interrupted" || thread.Turns[0].Reason != "interrupted" || thread.Turns[0].Usage.OutputTokens != 2 || thread.Turns[1].State != "aborted" || thread.Turns[1].UsageAvailable {
		t.Fatal("interruption or followup replaced native evidence", thread.Turns)
	}
}

func TestCodexThreadPreservesUnfinishedTurnAcrossNativeStarts(t *testing.T) {
	prefix := codexIdentity(codexChildID, codexParentID) + codexStarted("unfinished") + codexContext("unfinished", "original-model", "high") +
		codexResponseUsage(codexChildID, "unfinished", "original-response", 9, 3, 2) +
		codexTool("function_call", "pending-call", "unfinished", map[string]any{"name": "read_object", "arguments": `{}`})
	original, err := parseCodexThread(strings.NewReader(prefix))
	if err != nil {
		t.Fatal(err)
	}
	raw := prefix + codexRecord("event_msg", map[string]string{"type": "thread_settings_applied"}) +
		codexStarted("resumed") + codexContext("resumed", "resumed-model", "medium") +
		codexResponseUsage(codexChildID, "resumed", "resumed-response", 20, 7, 5) +
		codexTool("function_call", "resumed-call", "resumed", map[string]any{"name": "read_object", "arguments": `{"key":"resumed"}`}) +
		codexTool("function_call_output", "resumed-call", "resumed", map[string]any{"output": "resumed result"}) +
		codexRecord("event_msg", map[string]string{"type": "task_complete", "turn_id": "resumed"})
	thread, err := parseCodexThread(strings.NewReader(raw))
	if err != nil {
		t.Fatal(err)
	}
	if len(thread.Turns) != 2 || !reflect.DeepEqual(thread.Turns[0], original.Turns[0]) {
		t.Fatal("later native start changed unfinished turn facts", thread.Turns)
	}
	first, resumed := thread.Turns[0], thread.Turns[1]
	if first.State != "running" || first.Reason != "" || first.Usage != (Usage{InputCacheHitTokens: 3, InputCacheMissTokens: 6, OutputTokens: 2}) || !first.UsageAvailable || len(first.Tools) != 1 || first.Tools[0].Output != nil {
		t.Fatal("unfinished turn acquired terminal or later execution facts", first)
	}
	if resumed.ID != "resumed" || resumed.State != "completed" || resumed.Model != "resumed-model" || resumed.Effort != "medium" || resumed.Usage != (Usage{InputCacheHitTokens: 7, InputCacheMissTokens: 13, OutputTokens: 5}) || !resumed.UsageAvailable || len(resumed.Tools) != 1 || resumed.Tools[0].CallID != "resumed-call" || string(resumed.Tools[0].Output) != `"resumed result"` {
		t.Fatal("resumed turn did not retain its independent facts", resumed)
	}
	repeated, err := parseCodexThread(strings.NewReader(raw))
	if err != nil || !reflect.DeepEqual(thread, repeated) {
		t.Fatal("reopening changed native facts", err)
	}

	boundary := prefix + codexStarted("resumed") + codexContext("resumed", "resumed-model", "medium")
	for name, record := range map[string]string{
		"duplicate unfinished turn": codexStarted("unfinished"),
		"duplicate current turn":    codexStarted("resumed"),
		"previous context":          codexContext("unfinished", "original-model", "high"),
		"previous usage":            codexResponseUsage(codexChildID, "unfinished", "late-response", 1, 0, 1),
		"foreign thread usage":      codexResponseUsage(codexParentID, "resumed", "late-response", 1, 0, 1),
		"previous completion":       codexRecord("event_msg", map[string]string{"type": "task_complete", "turn_id": "unfinished"}),
		"previous call":             codexTool("function_call", "late-call", "unfinished", map[string]any{"name": "read_object", "arguments": `{}`}),
		"previous output":           codexTool("function_call_output", "pending-call", "unfinished", map[string]any{"output": "late result"}),
		"rebound previous output":   codexTool("function_call_output", "pending-call", "resumed", map[string]any{"output": "late result"}),
		"unbound output":            codexTool("function_call_output", "missing-call", "resumed", map[string]any{"output": "late result"}),
	} {
		t.Run(name, func(t *testing.T) {
			if _, err := parseCodexThread(strings.NewReader(boundary + record)); err == nil {
				t.Fatal("accepted native facts outside their original turn boundary")
			}
		})
	}
}

func TestCodexThreadObservesChildActivityFromKnownTurns(t *testing.T) {
	activity := func(turn, path, child string) string {
		return codexRecord("event_msg", map[string]any{"type": "item_completed", "thread_id": codexParentID, "turn_id": turn, "item": map[string]any{"type": "SubAgentActivity", "agent_thread_id": child, "agent_path": path}})
	}
	for _, state := range []string{"running", "completed", "interrupted", "aborted"} {
		t.Run(state, func(t *testing.T) {
			prefix := codexIdentity(codexParentID, "") + codexStarted("origin") + codexContext("origin", "original-model", "high") +
				codexResponseUsage(codexParentID, "origin", "original-response", 9, 3, 2) +
				codexTool("function_call", "pending-call", "origin", map[string]any{"name": "read_object", "arguments": `{}`})
			if state == "completed" {
				prefix += codexRecord("event_msg", map[string]string{"type": "task_complete", "turn_id": "origin"})
			} else if state != "running" {
				prefix += codexRecord("event_msg", map[string]string{"type": "turn_aborted", "turn_id": "origin", "reason": state})
			}
			prefix += codexStarted("current") + codexContext("current", "current-model", "medium") +
				codexResponseUsage(codexParentID, "current", "current-response", 20, 7, 5) +
				codexRecord("event_msg", map[string]any{"type": "item_completed", "thread_id": codexParentID, "turn_id": "current", "item": map[string]any{"type": "McpToolCall", "id": "current-call", "server": "native-server", "tool": "read_object", "arguments": map[string]string{"key": "current"}, "result": "current result"}})
			baseline, err := parseCodexThread(strings.NewReader(prefix))
			if err != nil {
				t.Fatal(err)
			}
			late := activity("origin", "/root/worker", codexChildID)
			raw := prefix + late + activity("current", "/root/observer", "01900000-0000-7000-8000-000000000003") + late
			thread, err := parseCodexThread(strings.NewReader(raw))
			if err != nil {
				t.Fatal(err)
			}
			if !reflect.DeepEqual(thread.Turns, baseline.Turns) {
				t.Fatal("child activity changed execution, usage or terminal facts", thread.Turns)
			}
			wantChildren := map[string]string{"/root/worker": codexChildID, "/root/observer": "01900000-0000-7000-8000-000000000003"}
			if !reflect.DeepEqual(thread.Children, wantChildren) {
				t.Fatal("known-turn activity lost or rebound child identity", thread.Children)
			}
			reopened, err := parseCodexThread(strings.NewReader(raw))
			if err != nil || !reflect.DeepEqual(reopened, thread) {
				t.Fatal("reopening changed child or turn facts", err)
			}
		})
	}
}

func TestCodexThreadKeepsMCPCompletionsWithTheirOriginalTurn(t *testing.T) {
	for _, state := range []string{"running", "completed", "interrupted", "aborted"} {
		for _, followup := range []bool{false, true} {
			t.Run(state+"/followup="+fmt.Sprint(followup), func(t *testing.T) {
				prefix := codexIdentity(codexChildID, codexParentID) + codexStarted("origin") + codexContext("origin", "original-model", "high") +
					codexResponseUsage(codexChildID, "origin", "original-response", 9, 3, 2)
				if state == "completed" {
					prefix += codexRecord("event_msg", map[string]string{"type": "task_complete", "turn_id": "origin"})
				} else if state != "running" {
					prefix += codexRecord("event_msg", map[string]string{"type": "turn_aborted", "turn_id": "origin", "reason": state})
				}
				if followup {
					prefix += codexStarted("current") + codexContext("current", "current-model", "medium") +
						codexResponseUsage(codexChildID, "current", "current-response", 20, 7, 5) +
						codexTool("function_call", "current-call", "current", map[string]any{"name": "read_object", "arguments": `{}`})
				}
				baseline, err := parseCodexThread(strings.NewReader(prefix))
				if err != nil {
					t.Fatal(err)
				}
				arguments := json.RawMessage(`{"key":"origin"}`)
				result := json.RawMessage(`{"content":[{"type":"text","text":"original result"}],"isError":false}`)
				item := map[string]any{"type": "McpToolCall", "id": "original-call", "server": "native-server", "tool": "read_object", "arguments": arguments, "status": "completed", "result": result}
				completion := codexRecord("event_msg", map[string]any{"type": "item_completed", "thread_id": codexChildID, "turn_id": "origin", "item": item})
				raw := prefix + completion + completion
				thread, err := parseCodexThread(strings.NewReader(raw))
				if err != nil {
					t.Fatal(err)
				}
				baseline.Turns[0].Tools = append(baseline.Turns[0].Tools, CodexToolCall{Type: "McpToolCall", CallID: "original-call", Namespace: "native-server", Name: "read_object", NativeStatus: "completed", Arguments: string(arguments), Output: result})
				if !reflect.DeepEqual(thread, baseline) {
					t.Fatal("native completion changed original scope, terminal, usage or current-turn facts", thread, baseline)
				}
				reopened, err := parseCodexThread(strings.NewReader(raw))
				if err != nil || !reflect.DeepEqual(reopened, thread) {
					t.Fatal("reopening changed original MCP facts", err)
				}
			})
		}
	}
}

func TestCodexThreadPreservesModelAndNativeMCPFactsForTheSameCall(t *testing.T) {
	const turnID = "turn"
	const callID = "mcp-call"
	const arguments = `{"code":"await cua.getState();"}`
	nativeResult := json.RawMessage(`{"content":[{"type":"text","text":"native result"}],"isError":false}`)
	modelOutput := json.RawMessage(`[{"type":"input_text","text":"model result"}]`)
	modelCall := codexTool("function_call", callID, turnID, map[string]any{
		"id": "model-item", "namespace": "mcp__cua_repl", "name": "js", "arguments": arguments,
	})
	nativeCompletion := codexRecord("event_msg", map[string]any{
		"type": "item_completed", "thread_id": codexChildID, "turn_id": turnID,
		"item": map[string]any{"type": "McpToolCall", "id": callID, "server": "cua_repl", "tool": "js", "arguments": json.RawMessage(arguments), "status": "completed", "result": nativeResult},
	})
	modelCompletion := codexTool("function_call_output", callID, turnID, map[string]any{"output": modelOutput})
	raw := codexIdentity(codexChildID, codexParentID) + codexStarted(turnID) + modelCall + nativeCompletion + modelCompletion
	path := filepath.Join(t.TempDir(), "rollout.jsonl")
	if err := os.WriteFile(path, []byte(raw), 0600); err != nil {
		t.Fatal(err)
	}
	thread, err := ReadCodexThread(path)
	if err != nil {
		t.Fatal(err)
	}
	want := []CodexToolCall{
		{Type: "function_call", ItemID: "model-item", CallID: callID, Namespace: "mcp__cua_repl", Name: "js", Arguments: arguments, Output: modelOutput},
		{Type: "McpToolCall", CallID: callID, Namespace: "cua_repl", Name: "js", NativeStatus: "completed", Arguments: arguments, Output: nativeResult},
	}
	if len(thread.Turns) != 1 || thread.Turns[0].ID != turnID || !reflect.DeepEqual(thread.Turns[0].Tools, want) {
		t.Fatalf("model or native MCP facts changed: %+v", thread.Turns)
	}
	reopened, err := ReadCodexThread(path)
	if err != nil || !reflect.DeepEqual(reopened, thread) {
		t.Fatal("reopening changed model or native MCP facts", err)
	}
}

func TestCodexThreadRejectsConflictingMCPCompletionFacts(t *testing.T) {
	prefix := codexIdentity(codexParentID, "") + codexStarted("origin") + codexContext("origin", "model", "high") +
		codexRecord("event_msg", map[string]string{"type": "task_complete", "turn_id": "origin"}) +
		codexStarted("current") + codexContext("current", "model", "high")
	completion := func(changes map[string]any) string {
		item := map[string]any{"type": "McpToolCall", "id": "original-call", "server": "native-server", "tool": "read_object", "arguments": map[string]string{"key": "origin"}, "result": "original result"}
		for key, value := range changes {
			item[key] = value
		}
		return codexRecord("event_msg", map[string]any{"type": "item_completed", "thread_id": codexParentID, "turn_id": "origin", "item": item})
	}
	prefix += completion(nil)
	baseline, err := parseCodexThread(strings.NewReader(prefix))
	if err != nil {
		t.Fatal(err)
	}
	for _, field := range []string{"server", "tool", "arguments", "result"} {
		t.Run(field, func(t *testing.T) {
			thread, err := parseCodexThread(strings.NewReader(prefix + completion(map[string]any{field: "changed"})))
			if err == nil || !strings.Contains(err.Error(), "changes its original facts") {
				t.Fatal("conflicting native completion replaced original facts", err)
			}
			if !reflect.DeepEqual(thread, baseline) {
				t.Fatal("rejected completion changed original facts", thread)
			}
		})
	}
}

func TestCodexThreadRejectsUnboundNativeItems(t *testing.T) {
	item := map[string]any{"type": "SubAgentActivity", "agent_thread_id": codexChildID, "agent_path": "/root/worker"}
	activity := func(thread, turn string, value map[string]any) string {
		return codexRecord("event_msg", map[string]any{"type": "item_completed", "thread_id": thread, "turn_id": turn, "item": value})
	}
	for _, completed := range []bool{false, true} {
		prefix := codexIdentity(codexParentID, "") + codexStarted("origin") + codexContext("origin", "model", "high") + activity(codexParentID, "origin", item)
		if completed {
			prefix += codexRecord("event_msg", map[string]string{"type": "task_complete", "turn_id": "origin"})
		}
		prefix += codexStarted("current") + codexContext("current", "model", "high")
		mcp := map[string]any{"type": "McpToolCall", "id": "call", "server": "native-server", "tool": "read_object", "arguments": map[string]string{"key": "origin"}, "result": "origin result"}
		for name, record := range map[string]string{
			"unknown origin":     activity(codexParentID, "unknown", item),
			"missing origin":     activity(codexParentID, "", item),
			"wrong parent":       activity(codexChildID, "origin", item),
			"missing parent":     activity("", "origin", item),
			"path conflict":      activity(codexParentID, "current", map[string]any{"type": "SubAgentActivity", "agent_thread_id": "01900000-0000-7000-8000-000000000003", "agent_path": "/root/worker"}),
			"unknown MCP":        activity(codexParentID, "unknown", mcp),
			"missing MCP turn":   activity(codexParentID, "", mcp),
			"foreign MCP":        activity(codexChildID, "current", mcp),
			"missing MCP thread": activity("", "current", mcp),
			"missing MCP id":     activity(codexParentID, "current", map[string]any{"type": "McpToolCall", "server": "native-server", "tool": "read_object"}),
			"missing MCP server": activity(codexParentID, "current", map[string]any{"type": "McpToolCall", "id": "call", "tool": "read_object"}),
			"missing MCP tool":   activity(codexParentID, "current", map[string]any{"type": "McpToolCall", "id": "call", "server": "native-server"}),
		} {
			t.Run(name+"/completed="+fmt.Sprint(completed), func(t *testing.T) {
				thread, err := parseCodexThread(strings.NewReader(prefix + record))
				if err == nil {
					t.Fatal("accepted native facts outside their original identity boundary")
				}
				if len(thread.Turns[0].Tools) != 0 || len(thread.Turns[1].Tools) != 0 || len(thread.Children) != 1 || thread.Children["/root/worker"] != codexChildID {
					t.Fatal("rejected item changed original child or tool facts", thread)
				}
			})
		}
	}
}

func TestCodexTranscriptMetersLocalSubagentResponsesThroughOriginalParser(t *testing.T) {
	parentUsage := codexResponseUsage(codexParentID, "parent-turn", "parent-response", 900, 400, 100)
	localUsage := codexResponseUsage(codexChildID, "local-turn", "local-response", 14, 8, 3)
	prefix := codexIdentity(codexChildID, codexParentID) + codexIdentity(codexParentID, "") + parentUsage
	raw := prefix + codexStarted("local-turn") + codexContext("local-turn", "model", "high") + localUsage + localUsage
	usage, err := parseCodexTranscript(strings.NewReader(raw))
	if err != nil || usage != (Usage{InputCacheHitTokens: 8, InputCacheMissTokens: 6, OutputTokens: 3}) {
		t.Fatal("original parser included inherited or repeated response usage", usage, err)
	}
	if _, err := parseCodexTranscript(strings.NewReader(prefix)); err == nil {
		t.Fatal("inherited usage supplied unavailable subagent metering")
	}
	for _, identity := range []string{codexIdentity("", codexParentID), codexIdentity(codexChildID, codexChildID)} {
		if usage, err := parseCodexTranscript(strings.NewReader(identity + parentUsage)); err == nil || usage != (Usage{}) {
			t.Fatal("invalid spawn was billed as a standalone rollout", usage, err)
		}
	}
	for name, source := range map[string]string{
		"root":             codexIdentity(codexParentID, "") + parentUsage,
		"without metadata": parentUsage,
		"blank prefix":     "\n\n" + codexIdentity(codexParentID, "") + parentUsage,
	} {
		t.Run(name, func(t *testing.T) {
			usage, err := parseCodexTranscript(strings.NewReader(source))
			if err != nil || usage != (Usage{InputCacheHitTokens: 400, InputCacheMissTokens: 500, OutputTokens: 100}) {
				t.Fatal("standalone source changed", usage, err)
			}
		})
	}
}

func TestCodexThreadRejectsUnboundTurnFacts(t *testing.T) {
	prefix := codexIdentity(codexChildID, codexParentID) + codexStarted("local") + codexContext("local", "model", "high")
	for name, suffix := range map[string]string{
		"parent context":       codexContext("parent", "parent-model", "low"),
		"changed model":        codexContext("local", "other-model", "high"),
		"changed effort":       codexContext("local", "model", "low"),
		"parent usage":         codexResponseUsage(codexParentID, "local", "response", 1, 0, 1),
		"different turn usage": codexResponseUsage(codexChildID, "other", "response", 1, 0, 1),
		"unbound output":       codexTool("function_call_output", "absent", "local", map[string]any{"output": "ok"}),
		"parent tool":          codexTool("function_call", "parent-call", "parent", map[string]any{"name": "submit_semantics", "arguments": `{}`}),
		"wrong completion":     codexRecord("event_msg", map[string]string{"type": "task_complete", "turn_id": "other"}),
		"duplicate start":      codexStarted("local"),
	} {
		t.Run(name, func(t *testing.T) {
			if _, err := parseCodexThread(strings.NewReader(prefix + suffix)); err == nil {
				t.Fatal("accepted facts without the original thread/turn boundary")
			}
		})
	}
	if _, err := parseCodexThread(strings.NewReader(codexContext("parent", "model", "high") + codexIdentity(codexChildID, codexParentID))); err == nil {
		t.Fatal("scanned past first record to find identity")
	}
}

func TestFindCodexThreadVerifiesFirstEntityAndRetainsOriginalPath(t *testing.T) {
	home := t.TempDir()
	directory := filepath.Join(home, "sessions", "2026", "10", "22")
	if err := os.MkdirAll(directory, 0700); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(directory, "rollout-2026-10-22T00-00-00-"+codexChildID+".jsonl")
	write := func(content string) {
		t.Helper()
		if err := os.WriteFile(path, []byte(content), 0600); err != nil {
			t.Fatal(err)
		}
	}
	write(codexIdentity(codexChildID, codexParentID) + codexStarted("pending"))
	thread, err := FindCodexThread(home, codexChildID)
	if err != nil || thread.Path != path || len(thread.Turns) != 1 || thread.Turns[0].State != "running" || thread.Turns[0].Model != "" {
		t.Fatal(thread, err)
	}
	archive := writeCodexRollout(t, filepath.Join(home, "archived_sessions"), codexChildID, codexIdentity(codexChildID, codexParentID)+codexStarted("pending"))
	if _, err := FindCodexThread(home, codexChildID); err == nil || errors.Is(err, ErrInvocationPending) {
		t.Fatal("accepted two physical copies of the same original rollout", err)
	}
	if err := os.Remove(archive); err != nil {
		t.Fatal(err)
	}
	write(codexIdentity(codexParentID, "") + codexIdentity(codexChildID, codexParentID))
	if _, err := FindCodexThread(home, codexChildID); err == nil {
		t.Fatal("accepted filename identity over first metadata")
	}
	for _, id := range []string{"", "../thread", "01900000-0000-7000-8000-000000000099"} {
		if _, err := FindCodexThread(home, id); err == nil {
			t.Fatal("accepted unavailable thread", id)
		}
	}
}

func TestCodexControllerVerifiesTheExactTurnAcrossRollouts(t *testing.T) {
	home := t.TempDir()
	active := filepath.Join(home, "sessions", "2026", "10", "22")
	archived := filepath.Join(home, "archived_sessions")
	const replacementID = "01900000-0000-7000-8000-000000000003"
	const newerID = "01900000-0000-7000-8000-000000000004"
	const turn = "continuing-turn"
	identity := codexIdentity(codexParentID, "")
	writeCodexRollout(t, archived, codexParentID, identity+codexStarted("original-turn"))
	writeCodexRollout(t, active, codexParentID+"_"+replacementID, identity+codexStarted(turn))
	writeCodexRollout(t, active, codexParentID+"_"+newerID, identity+codexStarted("another-turn"))
	for _, id := range []string{"original-turn", turn, "another-turn", ""} {
		if ok, err := verifyCodexController(Call{Session: codexParentID, Turn: id}, home); err != nil || !ok {
			t.Fatalf("original controller turn %q was missed: %v", id, err)
		}
	}
	if ok, err := verifyCodexController(Call{Session: codexParentID, Turn: "missing-turn"}, home); err == nil || ok {
		t.Fatal("the controller had no original matching turn")
	}
	writeCodexRollout(t, active, codexParentID+"_"+newerID, identity+codexStarted(turn))
	if ok, err := verifyCodexController(Call{Session: codexParentID, Turn: turn}, home); err == nil || ok {
		t.Fatal("accepted ambiguous controller turn facts")
	}
}

func TestCodexControllerTailFactsMatchTheFullRollout(t *testing.T) {
	turn := func(id, end string) string {
		body := codexStarted(id) + codexContext(id, "model-"+id, "high") +
			codexTool("function_call", "call-"+id, id, map[string]any{"name": "read_object", "arguments": `{}`}) +
			codexTool("function_call_output", "call-"+id, id, map[string]any{"output": "result"}) +
			codexResponseUsage(codexParentID, id, "response-"+id, 9, 3, 2)
		if end != "" {
			body += codexRecord("event_msg", map[string]string{"type": end, "turn_id": id})
		}
		return body
	}
	history := codexIdentity(codexParentID, "") + turn("first", "task_complete") + turn("second", "turn_aborted")
	for name, body := range map[string]string{
		"running": history + turn("current", ""),
		"ended":   history + turn("current", "task_complete"),
	} {
		t.Run(name, func(t *testing.T) {
			home := t.TempDir()
			path := writeCodexRollout(t, filepath.Join(home, "sessions", "2026", "10", "22"), codexParentID, body)
			writeCodexRollout(t, filepath.Join(home, "sessions", "2026", "10", "22"), codexChildID, codexIdentity(codexChildID, codexParentID)+turn("child", ""))
			full, err := ReadCodexThread(path)
			if err != nil {
				t.Fatal(err)
			}
			identity, err := ReadCodexIdentity(path)
			if err != nil || identity.ID != full.ID || identity.RootSessionID != full.RootSessionID || identity.ParentThreadID != full.ParentThreadID || identity.SourceSubagent != full.SourceSubagent {
				t.Fatal("creation metadata differs from the full rollout identity", identity, err)
			}
			last := full.Turns[len(full.Turns)-1]
			current, err := currentCodexRolloutTurn(path, codexParentID)
			if err != nil || current.ID != last.ID || (current.State == "running") != (last.State == "running") {
				t.Fatal("tail turn differs from the full rollout's current turn", current, last, err)
			}
			if last.State == "running" && current.Model != last.Model {
				t.Fatal("tail turn lost the running turn context", current, last)
			}
			for _, turn := range full.Turns {
				if ok, err := verifyCodexController(Call{Session: codexParentID, Turn: turn.ID}, home); err != nil || !ok {
					t.Fatalf("controller turn %s was missed: %v", turn.ID, err)
				}
			}
			for _, call := range []Call{{Session: codexParentID, Turn: "child"}, {Session: codexParentID, Turn: "absent"}} {
				if ok, err := verifyCodexController(call, home); err == nil || ok {
					t.Fatal("controller accepted a turn it did not start", call.Turn)
				}
			}
			if ok, err := verifyCodexController(Call{Session: codexChildID, Turn: "child"}, home); err != nil || ok {
				t.Fatal("a native child was accepted as a controller", err)
			}
		})
	}
}

func TestCodexNewestTurnMatchesTheFullRollout(t *testing.T) {
	turn := func(id string) string {
		return codexStarted(id) + codexContext(id, "model-"+id, "high") +
			codexTool("function_call", "call-"+id, id, map[string]any{"name": "read_object", "arguments": `{}`}) +
			codexResponseUsage(codexParentID, id, "response-"+id, 9, 3, 2)
	}
	ended := func(id string) string {
		return codexTool("function_call_output", "call-"+id, id, map[string]any{"output": "result"}) +
			codexRecord("event_msg", map[string]string{"type": "task_complete", "turn_id": id})
	}
	mcp := func(origin, id string) string {
		item := map[string]any{"type": "McpToolCall", "id": id, "server": "native-server", "tool": "read_object", "arguments": map[string]string{"key": id}, "status": "completed", "result": id + " result"}
		return codexRecord("event_msg", map[string]any{"type": "item_completed", "thread_id": codexParentID, "turn_id": origin, "item": item})
	}
	activity := codexRecord("event_msg", map[string]any{"type": "item_completed", "thread_id": codexParentID, "turn_id": "first", "item": map[string]any{"type": "SubAgentActivity", "agent_thread_id": codexChildID, "agent_path": "/root/worker"}})
	cell := codexTool("custom_tool_call", "exec-cell", "current", map[string]any{"name": "exec", "input": "dispatch"})
	cellOutput := codexTool("custom_tool_call_output", "exec-cell", "current", map[string]any{"output": "dispatched"})
	identity := codexIdentity(codexParentID, "")
	history := identity + turn("first") + ended("first") + turn("second") + ended("second")
	own := mcp("current", "current-call") + cell
	current := turn("current") + activity + mcp("first", "late-call") + own
	retried := codexTool("function_call", "retried-call", "current", map[string]any{"name": "read_object", "arguments": `{}`})
	for name, body := range map[string]string{
		"awaiting cell":      history + current,
		"answered cell":      history + current + cellOutput,
		"ended turn":         history + current + cellOutput + codexRecord("event_msg", map[string]string{"type": "task_complete", "turn_id": "current"}),
		"only turn":          identity + turn("current") + own,
		"abandoned write":    history + current + retried[:len(retried)/2] + "\n" + retried,
		"no turn":            identity,
		"abandoned identity": identity[:len(identity)/2] + "\n" + history + current,
	} {
		t.Run(name, func(t *testing.T) {
			path := writeCodexRollout(t, t.TempDir(), codexParentID, body)
			full, err := ReadCodexThread(path)
			if err != nil {
				t.Fatal(err)
			}
			newest, err := ReadCodexNewestTurn(path, codexParentID)
			if err != nil {
				t.Fatal(err)
			}
			if newest.Path != full.Path || newest.ID != full.ID || newest.RootSessionID != full.RootSessionID || newest.ParentThreadID != full.ParentThreadID ||
				newest.AgentPath != full.AgentPath || newest.SourceSubagent != full.SourceSubagent {
				t.Fatal("newest turn read differs from the full rollout identity", newest, full)
			}
			if len(full.Turns) == 0 {
				if len(newest.Turns) != 0 {
					t.Fatal("newest turn read invented a turn", newest.Turns)
				}
				return
			}
			if len(newest.Turns) != 1 || !reflect.DeepEqual(newest.Turns[0], full.Turns[len(full.Turns)-1]) {
				t.Fatal("newest turn differs from the full rollout's newest turn", newest.Turns, full.Turns[len(full.Turns)-1])
			}
		})
	}
	child := writeCodexRollout(t, t.TempDir(), codexChildID, codexIdentity(codexChildID, codexParentID)+turn("current"))
	thread, err := ReadCodexNewestTurn(child, codexParentID)
	if err != nil || len(thread.Turns) != 0 || thread.ValidateIdentity(codexParentID, "") == nil {
		t.Fatal("a native child rollout was read as the parent's newest turn", thread, err)
	}
}

func TestFindCodexChildThreadUsesParentActivityInItsOriginalRollout(t *testing.T) {
	home := t.TempDir()
	active := filepath.Join(home, "sessions", "2026", "10", "22")
	archived := filepath.Join(home, "archived_sessions")
	const replacementID = "01900000-0000-7000-8000-000000000003"
	const otherChildID = "01900000-0000-7000-8000-000000000004"
	const childReplacementID = "01900000-0000-7000-8000-000000000005"
	identity := codexIdentity(codexParentID, "")
	writeCodexRollout(t, archived, codexParentID, identity+codexStarted("older-turn"))
	activity := func(childID, turn string) string {
		return codexRecord("event_msg", map[string]any{
			"type": "item_completed", "thread_id": codexParentID, "turn_id": turn,
			"item": map[string]string{"type": "SubAgentActivity", "agent_thread_id": childID, "agent_path": "/root/worker"},
		})
	}
	writeCodexRollout(t, active, codexParentID+"_"+replacementID, identity+codexStarted("parent-turn")+activity(codexChildID, "parent-turn"))
	childPath := writeCodexRollout(t, active, codexChildID, codexIdentity(codexChildID, codexParentID)+codexStarted("child-turn"))
	writeCodexRollout(t, active, codexChildID+"_"+childReplacementID, codexIdentity(codexChildID, codexParentID)+codexStarted("different-turn"))
	writeCodexRollout(t, active, otherChildID, codexIdentity(otherChildID, codexParentID)+codexStarted("no-activity"))
	child, err := FindCodexChildThread(home, codexParentID, "worker")
	if err != nil || child.Path != childPath || child.ID != codexChildID || len(child.Turns) != 1 || child.Turns[0].ID != "child-turn" {
		t.Fatalf("original child creation was lost: %v, %v", child.Path, err)
	}
	if err := os.Remove(childPath); err != nil {
		t.Fatal(err)
	}
	if _, err := FindCodexChildThread(home, codexParentID, "worker"); !errors.Is(err, ErrInvocationPending) {
		t.Fatal("the replacement file cannot establish the missing creation rollout", err)
	}
	writeCodexRollout(t, archived, codexParentID, identity+codexStarted("older-turn")+activity(otherChildID, "older-turn"))
	if _, err := FindCodexChildThread(home, codexParentID, "worker"); err == nil || errors.Is(err, ErrInvocationPending) {
		t.Fatal("ambiguous parent activity was accepted", err)
	}
}

func writeCodexRollout(t *testing.T, directory, ids, body string) string {
	t.Helper()
	if err := os.MkdirAll(directory, 0700); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(directory, "rollout-2026-10-22T00-00-00-"+ids+".jsonl")
	if err := os.WriteFile(path, []byte(body), 0600); err != nil {
		t.Fatal(err)
	}
	return path
}

func TestFindCodexChildThreadRequiresOneExactCreationHeader(t *testing.T) {
	home := t.TempDir()
	active := filepath.Join(home, "sessions", "2026", "10", "22")
	archive := filepath.Join(home, "archived_sessions")
	const root = "01900000-0000-7000-8000-000000000003"
	const other = "01900000-0000-7000-8000-000000000004"
	identity := func(id, parent, path string) string {
		return codexRecord("session_meta", map[string]any{"id": id, "session_id": root, "source": map[string]any{"subagent": map[string]any{"thread_spawn": map[string]string{"parent_thread_id": parent, "agent_path": path}}}})
	}
	write := func(directory, id, contents string) string {
		t.Helper()
		target := filepath.Join(directory, "rollout-2026-10-22T00-00-00-"+id+".jsonl")
		if err := os.MkdirAll(directory, 0700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(target, []byte(contents), 0600); err != nil {
			t.Fatal(err)
		}
		return target
	}
	write(active, codexParentID, identity(codexParentID, root, "/root/branch"))
	const agentPath = "/root/branch/worker"
	// A later session_meta and a mismatched filename cannot supply first-record identity.
	write(active, root, codexIdentity(root, "")+identity(codexChildID, codexParentID, agentPath))
	write(active, other, identity(codexChildID, codexParentID, agentPath))
	if _, err := FindCodexChildThread(home, codexParentID, "worker"); !errors.Is(err, ErrInvocationPending) {
		t.Fatal("no exact original child should remain pending", err)
	}
	wanted := write(archive, codexChildID, identity(codexChildID, codexParentID, agentPath)+codexStarted("child-turn"))
	child, err := FindCodexChildThread(home, codexParentID, "worker")
	if err != nil || child.ID != codexChildID || child.Path != wanted || len(child.Turns) != 1 || child.Turns[0].ID != "child-turn" {
		t.Fatal("archived original child was not recovered", child, err)
	}
	write(active, other, identity(other, codexParentID, agentPath))
	if _, err := FindCodexChildThread(home, codexParentID, "worker"); err == nil || errors.Is(err, ErrInvocationPending) {
		t.Fatal("ambiguous original creation was not rejected", err)
	}
}

func TestCodexThreadRetainsLatestOutput(t *testing.T) {
	prefix := codexIdentity(codexChildID, codexParentID) + codexStarted("current") + codexContext("current", "model", "high") + codexTool("custom_tool_call", "original-call", "current", map[string]any{"id": "original-item", "name": "exec", "input": "original driver"})
	first := "Original product feedback\nComplete content"
	second := []any{map[string]string{"type": "input_text", "text": "Original technical feedback\nComplete content"}}
	final := "driver completed"
	raw := prefix + codexTool("custom_tool_call_output", "original-call", "current", map[string]any{"output": first}) + codexTool("custom_tool_call_output", "original-call", "current", map[string]any{"name": "exec", "output": second}) + codexTool("custom_tool_call_output", "original-call", "current", map[string]any{"output": final})
	thread, err := parseCodexThread(strings.NewReader(raw))
	if err != nil {
		t.Fatal(err)
	}
	call := thread.Turns[0].Tools[0]
	last, _ := json.Marshal(final)
	if call.ItemID != "original-item" || call.CallID != "original-call" || string(call.Output) != string(last) {
		t.Fatal("latest-output semantics changed", call)
	}
	observed, err := parseCodexThread(strings.NewReader(raw))
	if err != nil || !reflect.DeepEqual(thread, observed) {
		t.Fatal("reopening changed original output facts", err)
	}
}

func TestCodexThreadExcludesNamedContextOutputsFromExecutionFacts(t *testing.T) {
	prefix := codexIdentity(codexChildID, codexParentID) + codexStarted("current") + codexContext("current", "model", "high")
	background := codexTool("function_call_output", "", "current", map[string]any{"id": "context-output", "namespace": "host_context", "name": "open_object", "output": "approved"})
	call := codexTool("function_call", "actual-call", "current", map[string]any{"name": "read_object", "arguments": `{}`})
	output := codexTool("function_call_output", "actual-call", "current", map[string]any{"output": "actual result"})
	thread, err := parseCodexThread(strings.NewReader(prefix + background + call + output))
	if err != nil {
		t.Fatal(err)
	}
	if len(thread.Turns) != 1 || len(thread.Turns[0].Tools) != 1 || thread.Turns[0].Tools[0].CallID != "actual-call" || string(thread.Turns[0].Tools[0].Output) != `"actual result"` {
		t.Fatal("context output supplied or replaced execution evidence", thread.Turns)
	}
	for name, record := range map[string]string{
		"missing item":            codexTool("function_call_output", "", "current", map[string]any{"namespace": "host_context", "name": "open_object", "output": "approved"}),
		"different turn":          codexTool("function_call_output", "", "other", map[string]any{"id": "context-output", "namespace": "host_context", "name": "open_object", "output": "approved"}),
		"missing name":            codexTool("function_call_output", "", "current", map[string]any{"id": "context-output", "namespace": "host_context", "output": "approved"}),
		"missing namespace":       codexTool("function_call_output", "", "current", map[string]any{"id": "context-output", "name": "open_object", "output": "approved"}),
		"call without identity":   codexTool("function_call", "", "current", map[string]any{"id": "call-item", "namespace": "host_context", "name": "open_object", "arguments": `{}`}),
		"unmatched actual output": codexTool("function_call_output", "absent-call", "current", map[string]any{"id": "context-output", "namespace": "host_context", "name": "open_object", "output": "approved"}),
	} {
		t.Run(name, func(t *testing.T) {
			if _, err := parseCodexThread(strings.NewReader(prefix + record)); err == nil {
				t.Fatal("accepted an unbound native tool fact")
			}
		})
	}
}

func TestReadCodexChildEqualsFullReadAndRejectsTopLevel(t *testing.T) {
	child := writeCodexRollout(t, t.TempDir(), codexChildID, codexIdentity(codexChildID, codexParentID)+codexStarted("current")+codexContext("current", "model-current", "high"))
	full, err := ReadCodexThread(child)
	if err != nil {
		t.Fatal(err)
	}
	read, err := ReadCodexChild(child)
	if err != nil || !reflect.DeepEqual(read, full) {
		t.Fatal("child read differs from the full rollout read", read, full, err)
	}
	top := writeCodexRollout(t, t.TempDir(), codexParentID, codexIdentity(codexParentID, "")+codexStarted("current")+codexContext("current", "model-current", "high"))
	if _, err := ReadCodexChild(top); err == nil || !strings.Contains(err.Error(), "not a native child") {
		t.Fatal("top-level rollout was accepted as a native child", err)
	}
}

func TestCodexControllerTailSeesUnterminatedFinalRecord(t *testing.T) {
	turn := func(id string) string {
		return codexStarted(id) + codexContext(id, "model-"+id, "high")
	}
	end := func(kind, id string) string {
		return codexRecord("event_msg", map[string]string{"type": kind, "turn_id": id})
	}
	identity := codexIdentity(codexParentID, "")
	for name, test := range map[string]struct {
		body    string
		running bool
	}{
		"first start":    {identity + codexStarted("first"), true},
		"turn completed": {identity + turn("first") + end("task_complete", "first"), false},
		"turn aborted":   {identity + turn("first") + end("turn_aborted", "first"), false},
	} {
		t.Run(name, func(t *testing.T) {
			home := t.TempDir()
			path := writeCodexRollout(t, filepath.Join(home, "sessions", "2026", "10", "22"), codexParentID, strings.TrimSuffix(test.body, "\n"))
			full, err := ReadCodexThread(path)
			if err != nil || len(full.Turns) != 1 || (full.Turns[0].State == "running") != test.running {
				t.Fatal("full rollout does not read the unterminated final record", full.Turns, err)
			}
			current, err := currentCodexRolloutTurn(path, codexParentID)
			if err != nil || current.ID != full.Turns[0].ID {
				t.Fatal("tail turn differs from the full rollout's turn", current, err)
			}
			if ok, err := verifyCodexController(Call{Session: codexParentID, Turn: "first"}, home); err != nil || !ok {
				t.Fatal("controller missed the turn read from the full rollout", err)
			}
		})
	}
}
