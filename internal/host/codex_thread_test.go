package host

import (
	"encoding/json"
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

func TestCodexThreadExcludesInheritedIdentityContextAndUsage(t *testing.T) {
	usage := codexResponseUsage(codexChildID, "child-turn", "child-response", 70, 40, 9)
	raw := codexIdentity(codexChildID, codexParentID) + codexIdentity(codexParentID, "") +
		codexContext("parent-turn", "parent-model", "low") + codexResponseUsage(codexParentID, "parent-turn", "parent-response", 500, 100, 80) +
		codexStarted("child-turn") + codexContext("child-turn", "child-model", "high") + usage + usage +
		codexRecord("event_msg", map[string]any{"type": "token_count", "info": map[string]any{"total_token_usage": map[string]int{"input_tokens": 88888}}}) +
		codexRecord("event_msg", map[string]string{"type": "task_complete", "turn_id": "child-turn"}) +
		codexStarted("followup-turn") + codexContext("followup-turn", "followup-model", "medium") +
		codexResponseUsage(codexChildID, "followup-turn", "followup-response", 32, 5, 3)
	thread, err := parseCodexThread([]byte(raw))
	if err != nil {
		t.Fatal(err)
	}
	if err := thread.ValidateIdentity(codexChildID, codexParentID); err != nil {
		t.Fatal(err)
	}
	if !thread.SourceSubagent || thread.AgentPath != "/root/worker" || thread.ModelProvider != "openai" || thread.Originator != "Codex Desktop" || thread.CLIVersion != "0.163.0" {
		t.Fatalf("native identity lost: %+v", thread)
	}
	if len(thread.Turns) != 2 {
		t.Fatal(thread.Turns)
	}
	first, current := thread.Turns[0], thread.Turns[1]
	if first.State != "completed" || first.Model != "child-model" || first.Effort != "high" || first.ApprovalPolicy != "on-request" || first.ApprovalsReviewer != "auto_review" || string(first.SandboxPolicy) != `{"type":"workspace-write"}` || first.Usage != (Usage{InputCacheHitTokens: 40, InputCacheMissTokens: 30, OutputTokens: 9}) || !first.UsageAvailable {
		t.Fatalf("first local turn: %+v", first)
	}
	if current.ID != "followup-turn" || current.State != "running" || current.Model != "followup-model" || current.Effort != "medium" || current.Usage != (Usage{InputCacheHitTokens: 5, InputCacheMissTokens: 27, OutputTokens: 3}) {
		t.Fatalf("current local turn: %+v", current)
	}
	repeated, err := parseCodexThread([]byte(raw))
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

func TestCodexThreadPreservesNativeToolFactsWithoutInferringSuccess(t *testing.T) {
	raw := codexIdentity(codexChildID, codexParentID) + codexStarted("turn") + codexContext("turn", "model", "high") +
		codexTool("function_call", "message", "turn", map[string]any{"namespace": "collaboration", "name": "send_message", "arguments": `{"target":"/root","message":"status"}`}) +
		codexTool("function_call_output", "message", "turn", map[string]any{"output": ""}) +
		codexTool("custom_tool_call", "wrapper", "turn", map[string]any{"name": "exec", "input": `await tools.mcp__formal_gates__submit_semantics({semantic:{status:"PASS"}})`}) +
		codexTool("custom_tool_call_output", "wrapper", "turn", map[string]any{"output": []any{map[string]any{"type": "input_text", "text": `{"isError":true,"error":"rejected"}`}}}) +
		codexTool("function_call", "pending", "turn", map[string]any{"namespace": "collaboration", "name": "send_message", "arguments": `{}`})
	thread, err := parseCodexThread([]byte(raw))
	if err != nil {
		t.Fatal(err)
	}
	tools := thread.Turns[0].Tools
	if len(tools) != 3 || tools[0].Name != "send_message" || tools[0].Namespace != "collaboration" || string(tools[0].Output) != `""` || tools[1].Name != "exec" || tools[1].Type != "custom_tool_call" || tools[1].Input == "" || !strings.Contains(string(tools[1].Output), "rejected") || tools[2].Output != nil {
		t.Fatalf("native calls/results changed: %+v", tools)
	}
	if thread.Turns[0].UsageAvailable || thread.Turns[0].State != "running" {
		t.Fatal("unfinished tool or missing metering was treated as completion")
	}
}

func TestCodexThreadInterruptedTurnAndFollowupShareOriginalIdentity(t *testing.T) {
	raw := codexIdentity(codexChildID, codexParentID) + codexStarted("interrupted-turn") + codexContext("interrupted-turn", "model", "high") +
		codexResponseUsage(codexChildID, "interrupted-turn", "interrupted-response", 9, 3, 2) +
		codexRecord("event_msg", map[string]string{"type": "turn_aborted", "turn_id": "interrupted-turn", "reason": "interrupted"}) +
		codexStarted("followup-turn") + codexContext("followup-turn", "model", "high") +
		codexRecord("event_msg", map[string]string{"type": "turn_aborted", "turn_id": "followup-turn", "reason": "other"})
	thread, err := parseCodexThread([]byte(raw))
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
	original, err := parseCodexThread([]byte(prefix))
	if err != nil {
		t.Fatal(err)
	}
	raw := prefix + codexRecord("event_msg", map[string]string{"type": "thread_settings_applied"}) +
		codexStarted("resumed") + codexContext("resumed", "resumed-model", "medium") +
		codexResponseUsage(codexChildID, "resumed", "resumed-response", 20, 7, 5) +
		codexTool("function_call", "resumed-call", "resumed", map[string]any{"name": "read_object", "arguments": `{"key":"resumed"}`}) +
		codexTool("function_call_output", "resumed-call", "resumed", map[string]any{"output": "resumed result"}) +
		codexRecord("event_msg", map[string]string{"type": "task_complete", "turn_id": "resumed"})
	thread, err := parseCodexThread([]byte(raw))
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
	repeated, err := parseCodexThread([]byte(raw))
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
			if _, err := parseCodexThread([]byte(boundary + record)); err == nil {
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
			baseline, err := parseCodexThread([]byte(prefix))
			if err != nil {
				t.Fatal(err)
			}
			late := activity("origin", "/root/worker", codexChildID)
			raw := prefix + late + activity("current", "/root/observer", "01900000-0000-7000-8000-000000000003") + late
			thread, err := parseCodexThread([]byte(raw))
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
			reopened, err := parseCodexThread([]byte(raw))
			if err != nil || !reflect.DeepEqual(reopened, thread) {
				t.Fatal("reopening changed child or turn facts", err)
			}
		})
	}
}

func TestCodexThreadRejectsUnboundChildActivityAndCrossTurnMCPItems(t *testing.T) {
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
			"unknown origin": activity(codexParentID, "unknown", item),
			"missing origin": activity(codexParentID, "", item),
			"wrong parent":   activity(codexChildID, "origin", item),
			"missing parent": activity("", "origin", item),
			"path conflict":  activity(codexParentID, "current", map[string]any{"type": "SubAgentActivity", "agent_thread_id": "01900000-0000-7000-8000-000000000003", "agent_path": "/root/worker"}),
			"previous MCP":   activity(codexParentID, "origin", mcp),
			"foreign MCP":    activity(codexChildID, "current", mcp),
			"completed MCP":  codexRecord("event_msg", map[string]string{"type": "task_complete", "turn_id": "current"}) + activity(codexParentID, "current", mcp),
		} {
			t.Run(name+"/completed="+fmt.Sprint(completed), func(t *testing.T) {
				thread, err := parseCodexThread([]byte(prefix + record))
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
		"partial append":       `{"type":"token_usage_record","payload":`,
	} {
		t.Run(name, func(t *testing.T) {
			if _, err := parseCodexThread([]byte(prefix + suffix)); err == nil {
				t.Fatal("accepted facts without the original thread/turn boundary")
			}
		})
	}
	if _, err := parseCodexThread([]byte(codexContext("parent", "model", "high") + codexIdentity(codexChildID, codexParentID))); err == nil {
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

func TestCodexThreadRetainsAllOriginalOutputsAndLatestOutput(t *testing.T) {
	prefix := codexIdentity(codexParentID, "") + codexStarted("current") + codexContext("current", "model", "high") + codexTool("custom_tool_call", "original-call", "current", map[string]any{"id": "original-item", "name": "exec", "input": "original driver"})
	first := "Original product feedback\nComplete content"
	second := []any{map[string]string{"type": "input_text", "text": "Original technical feedback\nComplete content"}}
	final := "driver completed"
	raw := prefix + codexTool("custom_tool_call_output", "original-call", "current", map[string]any{"output": first}) + codexTool("custom_tool_call_output", "original-call", "current", map[string]any{"name": "exec", "output": second}) + codexTool("custom_tool_call_output", "original-call", "current", map[string]any{"output": final})
	thread, err := parseCodexThread([]byte(raw))
	if err != nil {
		t.Fatal(err)
	}
	call := thread.Turns[0].Tools[0]
	last, _ := json.Marshal(final)
	if call.ItemID != "original-item" || call.CallID != "original-call" || string(call.Output) != string(last) || len(call.Outputs) != 3 || !reflect.DeepEqual(call.OutputNames, []string{"", "exec", ""}) {
		t.Fatal("output sequence or latest-output semantics changed", call)
	}
	for index, value := range []any{first, second, final} {
		expected, _ := json.Marshal(value)
		if string(call.Outputs[index]) != string(expected) {
			t.Fatal("original output bytes changed", index)
		}
	}
	observed, err := parseCodexThread([]byte(raw))
	if err != nil || !reflect.DeepEqual(thread, observed) {
		t.Fatal("reopening changed original output facts", err)
	}
}

func TestCodexThreadExcludesNamedContextOutputsFromExecutionFacts(t *testing.T) {
	prefix := codexIdentity(codexParentID, "") + codexStarted("current") + codexContext("current", "model", "high")
	background := codexTool("function_call_output", "", "current", map[string]any{"id": "context-output", "namespace": "host_context", "name": "open_object", "output": "approved"})
	call := codexTool("function_call", "actual-call", "current", map[string]any{"name": "read_object", "arguments": `{}`})
	output := codexTool("function_call_output", "actual-call", "current", map[string]any{"output": "actual result"})
	thread, err := parseCodexThread([]byte(prefix + background + call + output))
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
			if _, err := parseCodexThread([]byte(prefix + record)); err == nil {
				t.Fatal("accepted an unbound native tool fact")
			}
		})
	}
}
