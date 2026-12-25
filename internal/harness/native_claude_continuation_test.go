package harness

import (
	"bytes"
	"encoding/json"
	"path/filepath"
	"strings"
	"testing"

	"formal-gates/internal/host"
)

func TestClaudeContinuationBindsOriginalStartAndCurrentUsage(t *testing.T) {
	workspace := t.TempDir()
	const sessionID = "0e7badc3-b4fb-4413-a9fc-78ea01d4b323"
	request := map[string]any{
		"provider": "claude", "workspace": workspace, "model": "haiku", "reasoning_effort": "low",
		"sourceResult": "sha256:accepted-progress",
		"engine":       map[string]any{"execution": map[string]any{"executionId": "successor-of-normal-progress"}},
		"continuation": map[string]any{"provider": host.Claude, "payload": map[string]any{
			"sessionId": sessionID, "workspace": workspace, "model": "claude-haiku-4-5", "effort": "low", "permissionMode": "default",
		}},
	}
	init := func(cwd, session, model, permissionMode string) map[string]any {
		return map[string]any{"type": "system", "subtype": "init", "cwd": cwd, "session_id": session, "model": model, "permissionMode": permissionMode}
	}
	check := func(fields ...string) error {
		return claudeVerifyStart(request, init(fields[0], fields[1], fields[2], fields[3]), fields[1])
	}
	if err := check(workspace, sessionID, "claude-haiku-4-5", "default"); err != nil {
		t.Fatal(err)
	}
	for _, fields := range [][]string{
		{t.TempDir(), sessionID, "claude-haiku-4-5", "default"},
		{workspace, "other-session", "claude-haiku-4-5", "default"},
		{workspace, sessionID, "claude-haiku-other", "default"},
		{workspace, sessionID, "claude-haiku-4-5", "bypassPermissions"},
	} {
		if err := check(fields...); err == nil {
			t.Fatalf("admitted a different native init: %v", fields)
		}
	}
	argv, cwd, err := claudeArguments(request, t.TempDir(), map[string]any{"executable": "claude"}, workspace, map[string]string{"CLAUDE_CONFIG_DIR": t.TempDir()}, "")
	if err != nil || cwd != workspace || argsFlag(argv, "--model") != "claude-haiku-4-5" ||
		argsFlag(argv, "--effort") != "low" || !strings.Contains(strings.Join(argv, " "), "--resume="+sessionID) {
		t.Fatalf("resume did not carry the frozen start: %v, %s, %v", argv, cwd, err)
	}
	inputID := claudeContinuationInputID(request)
	result := func(relatedInput string, measured any) map[string]any {
		return map[string]any{"type": "result", "is_error": false, "session_id": sessionID, "user_message_uuid": relatedInput,
			"usage": measured, "modelUsage": map[string]any{"claude-haiku-4-5": map[string]any{"inputTokens": 599, "outputTokens": 61}}}
	}
	previous := result("previous-input", map[string]any{"input_tokens": 41, "output_tokens": 20})
	current := result(inputID, map[string]any{"input_tokens": 17, "output_tokens": 11, "cache_read_input_tokens": 13, "cache_creation_input_tokens": 700})
	if err := claudeCheckResult(request, previous); err == nil {
		t.Fatal("accepted a result for the previous input")
	}
	if err := claudeCheckResult(request, current); err != nil {
		t.Fatal(err)
	}
	evidence := func(events ...any) []byte {
		t.Helper()
		var transcript bytes.Buffer
		for _, event := range events {
			if err := json.NewEncoder(&transcript).Encode(event); err != nil {
				t.Fatal(err)
			}
		}
		return transcript.Bytes()
	}
	body, err := json.Marshal(request)
	if err != nil {
		t.Fatal(err)
	}
	read := func(path string) ([]byte, error) {
		if filepath.Base(path) != "native-request.json" {
			t.Fatalf("requested a non-original usage source: %s", path)
		}
		return body, nil
	}
	want := host.Usage{InputCacheMissTokens: 717, InputCacheHitTokens: 13, OutputTokens: 11}
	if usage, err := claudeExecutionUsage(workspace, evidence(previous, current), read); err != nil || usage != want {
		t.Fatalf("usage included other inputs or cumulative counters: %+v, %v", usage, err)
	}
	for _, frames := range [][]any{{previous}, {previous, result(inputID, nil)}, {result(inputID, map[string]any{"input_tokens": 17})}, {current, current}} {
		if usage, err := claudeExecutionUsage(workspace, evidence(frames...), read); err == nil {
			t.Fatalf("incomplete or repeated usage became known: %+v", usage)
		}
	}
}
