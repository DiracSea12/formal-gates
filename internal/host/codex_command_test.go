package host

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
)

const commandThread = "01a1e412-4ebf-7c83-8799-b6dd454090d3"
const commandTurn = "01a1e412-4f29-7653-ae2b-89a3c98296ca"

func commandEventFixture(t *testing.T) []json.RawMessage {
	t.Helper()
	body, err := os.ReadFile(filepath.Join("testdata", "codex_command_events.jsonl"))
	if err != nil {
		t.Fatal(err)
	}
	var result []json.RawMessage
	for _, line := range bytes.Split(bytes.TrimSpace(body), []byte{'\n'}) {
		result = append(result, append(json.RawMessage(nil), line...))
	}
	return result
}

func TestCodexCanonicalCommandsPreserveFrozenToolsAndOriginalTurn(t *testing.T) {
	events := commandEventFixture(t)
	base := codexIdentity(commandThread, codexParentID) + codexStarted(commandTurn) + codexContext(commandTurn, "model", "high") +
		codexTool("custom_tool_call", "original-exec", commandTurn, map[string]any{"name": "exec", "input": "arbitrary mixed code"}) +
		codexTool("custom_tool_call_output", "original-exec", commandTurn, map[string]any{"output": "arbitrary mixed output"}) +
		codexTool("function_call", "original-wait", commandTurn, map[string]any{"name": "wait", "arguments": `{"cell_id":"original"}`}) +
		codexRecord("event_msg", map[string]any{"type": "task_complete", "turn_id": commandTurn})
	before, err := parseCodexThread(strings.NewReader(base))
	if err != nil {
		t.Fatal(err)
	}
	frozen, _ := json.Marshal(before.Turns[0])
	raw := base + string(events[0]) + "\n" + codexStarted("current-turn") + codexContext("current-turn", "model", "high") + string(events[1]) + "\n" + string(events[1]) + "\n" + string(events[2]) + "\n"
	parsed, err := parseCodexThread(strings.NewReader(raw))
	if err != nil || len(parsed.NativeCalls[commandTurn]) != 3 || len(parsed.Turns[0].Tools) != 2 || parsed.Turns[0].State != "completed" || parsed.Turns[1].State != "running" {
		t.Fatal("canonical commands changed the original tool or turn boundary", parsed, err)
	}
	actual, _ := json.Marshal(parsed.Turns[0])
	if !bytes.Equal(actual, frozen) || !parsed.Turns[0].Tools[0].Private || !parsed.Turns[0].Tools[1].Private || bytes.Contains(actual, []byte("Private")) {
		t.Fatal("original frozen tool JSON changed or opaque protocol identity was lost", string(actual))
	}
	for i, call := range parsed.NativeCalls[commandTurn] {
		var original struct {
			Payload json.RawMessage
		}
		if err := json.Unmarshal(events[i], &original); err != nil {
			t.Fatal(err)
		}
		if call.Type != "CommandExecution" || call.ItemID == "" || call.CallID != "" || !bytes.Equal(call.Output, original.Payload) {
			t.Fatal("native command was paired with an outer call or its original payload changed", call)
		}
	}
	path := filepath.Join(t.TempDir(), "original.jsonl")
	if err := os.WriteFile(path, []byte(raw), 0600); err != nil {
		t.Fatal(err)
	}
	ref := Invocation{Provider: Codex, Transcript: path, Session: commandThread, Parent: codexParentID, Turn: commandTurn, AgentPath: "/root/worker"}
	thread, turn, err := ref.Observe()
	if err != nil || !reflect.DeepEqual(thread.NativeCalls, parsed.NativeCalls[commandTurn]) || turn.State != "completed" || len(turn.Tools) != 2 {
		t.Fatal("registered observation selected another native turn", thread, turn, err)
	}
	again, err := parseCodexThread(strings.NewReader(raw))
	if err != nil || !reflect.DeepEqual(again, parsed) {
		t.Fatal("repeated original observation changed native facts", err)
	}
}

func TestCodexCanonicalCommandsRequireOriginalIdentity(t *testing.T) {
	event := commandEventFixture(t)[0]
	base := codexIdentity(commandThread, codexParentID) + codexStarted(commandTurn) + codexContext(commandTurn, "model", "high")
	for _, test := range []struct {
		name string
		edit func(map[string]any)
	}{
		{"missing thread", func(p map[string]any) { delete(p, "thread_id") }},
		{"different thread", func(p map[string]any) { p["thread_id"] = codexParentID }},
		{"missing turn", func(p map[string]any) { delete(p, "turn_id") }},
		{"unknown turn", func(p map[string]any) { p["turn_id"] = "unknown" }},
		{"missing item", func(p map[string]any) { delete(p["item"].(map[string]any), "id") }},
	} {
		t.Run(test.name, func(t *testing.T) {
			var value map[string]any
			if err := json.Unmarshal(event, &value); err != nil {
				t.Fatal(err)
			}
			test.edit(value["payload"].(map[string]any))
			body, _ := json.Marshal(value)
			if _, err := parseCodexThread(strings.NewReader(base + string(body) + "\n")); err == nil {
				t.Fatal("canonical command without its original source identity was accepted")
			}
		})
	}
	if _, err := parseCodexThread(strings.NewReader(codexIdentity(commandThread, codexParentID) + string(event) + "\n")); err == nil {
		t.Fatal("command without an original started turn was accepted")
	}
	var value map[string]any
	if err := json.Unmarshal(event, &value); err != nil {
		t.Fatal(err)
	}
	item := value["payload"].(map[string]any)["item"].(map[string]any)
	item["aggregated_output"] = "different original output"
	conflict, _ := json.Marshal(value)
	if _, err := parseCodexThread(strings.NewReader(base + string(event) + "\n" + string(conflict) + "\n")); err == nil {
		t.Fatal("same native command identity accepted conflicting output")
	}
	item["aggregated_output"] = "different original output"
	item["id"] = "another-native-command"
	distinct, _ := json.Marshal(value)
	parsed, err := parseCodexThread(strings.NewReader(base + string(conflict) + "\n" + string(distinct) + "\n"))
	if err != nil || len(parsed.NativeCalls[commandTurn]) != 2 {
		t.Fatal("equal command/output values merged independent native identities", parsed, err)
	}
}

func TestCodexTopLevelRolloutKeepsOnlyOutputSizes(t *testing.T) {
	command := string(commandEventFixture(t)[0]) + "\n"
	mcp := codexRecord("event_msg", map[string]any{"type": "item_completed", "thread_id": commandThread, "turn_id": commandTurn, "item": map[string]any{
		"type": "McpToolCall", "id": "mcp", "server": "native-server", "tool": "read_object", "arguments": map[string]any{}, "status": "completed",
		"result": map[string]any{"content": []any{map[string]string{"type": "text", "text": "native result"}}},
	}})
	body := codexStarted(commandTurn) + codexContext(commandTurn, "model", "high") +
		codexTool("custom_tool_call", "exec", commandTurn, map[string]any{"name": "exec", "input": "code"}) +
		codexTool("custom_tool_call_output", "exec", commandTurn, map[string]any{"output": "exec output"}) +
		codexTool("function_call", "read", commandTurn, map[string]any{"name": "read_object", "arguments": `{}`}) +
		codexTool("function_call_output", "read", commandTurn, map[string]any{"output": "read output"}) +
		mcp + mcp + command + command
	calls := func(thread CodexThread) []InvocationToolCall {
		return append(append([]InvocationToolCall{}, thread.Turns[0].Tools...), thread.NativeCalls[commandTurn]...)
	}
	child, err := parseCodexThread(strings.NewReader(codexIdentity(commandThread, codexParentID) + body))
	if err != nil || len(child.Turns) != 1 || len(child.Turns[0].Tools) != 3 || len(child.NativeCalls[commandTurn]) != 1 {
		t.Fatal("native child tool evidence unavailable", child, err)
	}
	want := calls(child)
	for i := range want {
		if want[i].OutputLen() == 0 || want[i].OutputLen() != len(want[i].Output) {
			t.Fatal("native child lost its original output", want[i])
		}
		want[i].omittedOutputSize, want[i].Output = len(want[i].Output), nil
	}
	top, err := parseCodexThread(strings.NewReader(codexIdentity(commandThread, "") + body))
	if err != nil || !reflect.DeepEqual(calls(top), want) {
		t.Fatal("top-level rollout kept output text or changed tool facts", calls(top), err)
	}
	for _, changed := range []string{strings.Replace(mcp, "native result", "other result", 1), strings.Replace(command, "tests 5", "tests 6", 1)} {
		if _, err := parseCodexThread(strings.NewReader(codexIdentity(commandThread, "") + body + changed)); err == nil || !strings.Contains(err.Error(), "changes its original facts") {
			t.Fatal("top-level rollout accepted a changed repeated native item", err)
		}
	}
}
