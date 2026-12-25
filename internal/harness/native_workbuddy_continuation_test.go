package harness

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"testing"

	"formal-gates/internal/host"
)

func TestWorkBuddyContinuationUsesOriginalStorageAndCurrentTurn(t *testing.T) {
	const session = "1a4b80e0-9a03-4fdf-bf5d-fd3d2b9dc0f1"
	temp := t.TempDir()
	t.Setenv("TMPDIR", temp)
	t.Setenv("TMP", temp)
	t.Setenv("TEMP", temp)
	directory, workspace, config := t.TempDir(), t.TempDir(), t.TempDir()
	t.Setenv("CODEBUDDY_CONFIG_DIR", t.TempDir())
	t.Setenv("WORKBUDDY_CONFIG_DIR", t.TempDir())
	cwd := filepath.Join(temp, "formal-gates-workbuddy", session)
	record := filepath.Join(config, "projects", "original", session+".jsonl")
	if err := os.MkdirAll(filepath.Dir(record), 0700); err != nil {
		t.Fatal(err)
	}
	persistedItem := func(id string, input, output int64) map[string]any {
		return map[string]any{"id": id, "type": "message", "role": "assistant", "sessionId": session, "cwd": cwd,
			"providerData": map[string]any{"usage": map[string]any{"inputTokens": input, "outputTokens": output}}}
	}
	writeFrames := func(path string, frames ...any) {
		t.Helper()
		var body bytes.Buffer
		for _, event := range frames {
			if err := json.NewEncoder(&body).Encode(event); err != nil {
				t.Fatal(err)
			}
		}
		if err := os.WriteFile(path, body.Bytes(), 0600); err != nil {
			t.Fatal(err)
		}
	}
	writeFrames(record, persistedItem("original-assistant", 5, 7), persistedItem("current-assistant", 6, 8))
	const previous = "01a1f55a-3495-7418-a04c-f3aef208be63"
	request := map[string]any{
		"provider": "workbuddy", "workspace": workspace, "read_only": true, "sourceResult": "sha256:accepted-progress",
		"engine":  map[string]any{"execution": map[string]any{"executionId": "signed-successor"}},
		"binding": map[string]any{"environment": map[string]any{"CODEBUDDY_CONFIG_DIR": config}},
		"options": map[string]any{"permission_mode": "plan"},
		"continuation": map[string]any{"provider": host.WorkBuddy, "payload": map[string]any{
			"session": session, "workspace": workspace, "nativeWorkspace": cwd, "model": "native-model",
			"record": record, "previousResult": previous,
		}},
	}
	argv, nativeCwd, err := workbuddyArguments(request, directory, map[string]any{"executable": "codebuddy"}, workspace, nil, "")
	if err != nil || nativeCwd != cwd || argsFlag(argv, "--resume") != session || argsFlag(argv, "--session-id") != "" ||
		argsFlag(argv, "--model") != "native-model" || argsFlag(argv, "--permission-mode") != "plan" {
		t.Fatalf("unexpected native resume arguments: %v, %s, %v", argv, nativeCwd, err)
	}
	t.Cleanup(func() { _ = workbuddyCleanup(cwd) })
	continuation, err := workbuddyContinuationBinding(request)
	if err != nil {
		t.Fatal(err)
	}
	current := continuation.requestID(request)
	init := map[string]any{"type": "system", "subtype": "init", "session_id": session, "cwd": cwd, "model": "native-model", "permissionMode": "plan"}
	history := map[string]any{"type": "result", "subtype": "success", "uuid": previous, "session_id": session, "is_error": false}
	result := map[string]any{"type": "result", "subtype": "success", "uuid": "01a1f55a-4237-7d65-baff-500429f77c4b",
		"session_id": session, "is_error": false, "_requestId": current, "usage": map[string]any{"input_tokens": 11, "output_tokens": 15}}
	check := workbuddyResumeFrames(request, continuation)
	if err := check(init); err != nil {
		t.Fatal(err)
	}
	if err := check(history); err == nil {
		t.Fatal("history replay completed the current input")
	}
	if err := check(result); err != nil {
		t.Fatal(err)
	}
	init["cwd"] = t.TempDir()
	if err := workbuddyVerifyStart(request, init, session); err == nil {
		t.Fatal("a different native workspace was accepted")
	}
	init["cwd"], init["permissionMode"] = cwd, "bypassPermissions"
	if err := workbuddyVerifyStart(request, init, session); err == nil {
		t.Fatal("a different permission mode was accepted")
	}
	writeFrames(filepath.Join(directory, "native-events.jsonl"),
		map[string]any{"type": "control_response", "response": map[string]any{"subtype": "success", "request_id": "setup"}},
		map[string]any{"type": "assistant", "session_id": session, "uuid": "original-assistant", "_requestId": "previous-input"},
		map[string]any{"type": "assistant", "session_id": session, "uuid": "current-assistant", "_requestId": current},
		history, result)
	source, err := workbuddyUsageSource(directory, session, request)
	if err != nil {
		t.Fatal(err)
	}
	data := readTestFileBytes(t, source)
	provider, err := host.Lookup(host.WorkBuddy)
	if err != nil {
		t.Fatal(err)
	}
	usage, err := provider.ReadUsage(bytes.NewReader(data))
	if err != nil || usage != (host.Usage{InputCacheMissTokens: 6, OutputTokens: 8}) {
		t.Fatalf("recording revisited history or cumulative output: %+v, %v", usage, err)
	}
	if err := os.Remove(record); err != nil {
		t.Fatal(err)
	}
	if err := continuation.verifyRecord(request); err == nil {
		t.Fatal("a missing original store was admitted")
	}
}

func TestWorkBuddyCompletedJobDoesNotReleaseSuccessorWorkspace(t *testing.T) {
	job, temp := t.TempDir(), t.TempDir()
	t.Setenv("TMPDIR", temp)
	t.Setenv("TMP", temp)
	t.Setenv("TEMP", temp)
	cwd := filepath.Join(temp, "formal-gates-workbuddy", "native-session")
	if err := os.MkdirAll(cwd, 0700); err != nil {
		t.Fatal(err)
	}
	for name, body := range map[string]any{
		"native-request.json": map[string]any{"provider": "workbuddy", "engine": map[string]any{"execution": "original"}},
		"native-source.json":  map[string]any{"nativeWorkspace": cwd},
		"exit.json":           map[string]any{"exit_code": 0},
	} {
		if err := writeAtomicJSON(filepath.Join(job, name), body); err != nil {
			t.Fatal(err)
		}
	}
	if err := workbuddyInvocationCleanup(job); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(cwd); err != nil {
		t.Fatalf("reading a completed predecessor removed the successor's workspace: %v", err)
	}
}
