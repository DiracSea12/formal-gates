package harness

import (
	"bytes"
	"encoding/json"
	"maps"
	"os"
	"path/filepath"
	"strings"
	"testing"

	proofcodec "formal-gates/internal/harness/proof"
)

func TestClaudeStreamChecksTheCompletedCommandAfterItsResult(t *testing.T) {
	job, init, result := nativeStreamResultFixture(t, claudeStream)
	finished := map[string]any{
		"type": "command_lifecycle", "state": "completed", "session_id": result["session_id"],
		"uuid": "d6a3aa99-dc7b-4d87-8061-fb668a1d28d3", "command_uuid": result["user_message_uuid"],
	}
	observe := func(terminal, tail map[string]any) (map[string]any, error) {
		saveNativeStreamFrames(t, job, init, terminal, tail)
		return streamObserve(claudeStream, job, ExecutionServices{})
	}
	want, err := observe(result, finished)
	if err != nil || !proofcodec.ValuesEqual(want["native_result"], result) {
		t.Fatalf("lost the original successful result: %v, %v", want, err)
	}
	again, err := streamObserve(claudeStream, job, ExecutionServices{})
	if err != nil || !proofcodec.ValuesEqual(want, again) {
		t.Fatalf("read back a different result: %v, %v", again, err)
	}

	for _, tc := range []struct {
		name, field string
		value       any
	}{
		{"another session", "session_id", "2bd405cc-aec6-4e82-97ff-cb9c6ad01f6a"},
		{"stale input", "command_uuid", "77617ded-ba08-480b-8633-a2bf216c07fb"},
		{"missing input", "command_uuid", nil},
		{"queued", "state", "queued"},
		{"cancelled", "state", "cancelled"},
		{"another result", "type", "result"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			tail := maps.Clone(finished)
			tail[tc.field] = tc.value
			if _, err := observe(result, tail); err == nil || !strings.Contains(err.Error(), "root message after terminal result") {
				t.Fatalf("accepted an unrelated terminal frame: %v", err)
			}
		})
	}
	missing := maps.Clone(result)
	delete(missing, "user_message_uuid")
	if _, err := observe(missing, finished); err == nil || !strings.Contains(err.Error(), "root message after terminal result") {
		t.Fatalf("accepted a completion with no input acknowledgement: %v", err)
	}
	malformed, malformedTail := maps.Clone(result), maps.Clone(finished)
	malformed["user_message_uuid"], malformedTail["command_uuid"] = "not-a-uuid", "not-a-uuid"
	if _, err := observe(malformed, malformedTail); err == nil || !strings.Contains(err.Error(), "root message after terminal result") {
		t.Fatalf("accepted an invalid input identity: %v", err)
	}
	failed := maps.Clone(result)
	failed["is_error"] = true
	failed["result"] = "original API failure"
	if _, err := observe(failed, finished); err == nil || !strings.Contains(err.Error(), "original API failure") {
		t.Fatalf("completed lifecycle replaced the terminal's original failure: %v", err)
	}
}

func TestWorkBuddyStreamChecksRepeatedInitializationAfterItsResult(t *testing.T) {
	job, init, result := nativeStreamResultFixture(t, workbuddyStream)
	repeated := maps.Clone(init)
	repeated["__timestamp"] = "native acknowledgement replay timestamp"
	saveNativeStreamFrames(t, job, init, result, repeated)
	if source, err := streamObserve(workbuddyStream, job, ExecutionServices{}); err != nil || !proofcodec.ValuesEqual(source["native_result"], result) {
		t.Fatalf("matching initialisation did not preserve the result: %v, %v", source, err)
	}
	repeated["model"] = "another model"
	saveNativeStreamFrames(t, job, init, result, repeated)
	if _, err := streamObserve(workbuddyStream, job, ExecutionServices{}); err == nil || !strings.Contains(err.Error(), "root message after terminal result") {
		t.Fatalf("accepted a different initialisation: %v", err)
	}
}

func nativeStreamResultFixture(t *testing.T, adapter streamAdapter) (string, map[string]any, map[string]any) {
	t.Helper()
	directory := nativeSemanticToolFixture(t)
	request, err := readJSONFile(filepath.Join(directory, "native-request.json"))
	if err != nil {
		t.Fatal(err)
	}
	workspace := getOf(request, "workspace")
	const session = "b2dd5f5d-8b6e-40d5-9ded-7239b603e190"
	init := map[string]any{
		"type": "system", "subtype": "init", "session_id": session, "cwd": workspace,
		"model": "native fixture model", "permissionMode": "plan",
	}
	result := map[string]any{
		"type": "result", "subtype": "success", "is_error": false, "session_id": session, "uuid": "native-result",
		"user_message_uuid": "89cc0445-e024-42ca-b05f-4a6fb6204bd8",
	}
	if err := writeAtomicJSON(filepath.Join(directory, "native-source.json"), map[string]any{
		"workspace": workspace, "sessionId": session, "selection": adapter.selection(request, init),
		"process": map[string]any{"exit_code": 0, "error": ""},
	}); err != nil {
		t.Fatal(err)
	}
	peerSubmitSemantics(directory, map[string]any{"status": "PASS"})
	return directory, init, result
}

func saveNativeStreamFrames(t *testing.T, directory string, frames ...map[string]any) {
	t.Helper()
	var out bytes.Buffer
	for _, frame := range frames {
		if err := json.NewEncoder(&out).Encode(frame); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(filepath.Join(directory, "native-events.jsonl"), out.Bytes(), 0600); err != nil {
		t.Fatal(err)
	}
}
