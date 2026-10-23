package harness

import (
	"encoding/json"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
)

func TestClaudeMetadataUsesSafeModeWithoutSettingsOverride(t *testing.T) {
	root, directory := resolveNativePath(t.TempDir()), t.TempDir()
	executable, echo := startPeer(t, peerScript{Workspace: root,
		Args: []string{"--print", "--input-format", "stream-json", "--output-format", "stream-json", "--verbose", "--no-session-persistence", "--tools", "", "--strict-mcp-config", "--safe-mode"},
		Steps: []peerStep{
			{On: `"subtype":"initialize"`, Send: `{"type":"control_response","response":{"subtype":"success","request_id":"models-1","response":{"models":[{"value":"native","resolvedModel":"native-model","displayName":"Native model","supportedEffortLevels":["low","high"]}]}}}`},
			{On: `"subtype":"get_settings"`, Send: `{"type":"control_response","response":{"subtype":"success","request_id":"models-2","response":{"effective":{},"applied":{"model":"native","effort":"high"}}}}`},
		}})
	catalogue, err := claudeSelectionOptions(map[string]any{"executable": executable}, root, directory, nil, "native-model")
	if err != nil || len(catalogue.Models) != 1 || catalogue.Current.Model != "native-model" || catalogue.Current.Effort != "high" || !reflect.DeepEqual(catalogue.Models[0].Efforts, []string{"low", "high"}) {
		t.Fatalf("native catalogue: %+v, %v", catalogue, err)
	}
	frames := strings.Split(strings.TrimSpace(readTestFile(t, echo)), "\n")
	if len(frames) != 2 {
		t.Fatalf("metadata admitted extra frames: %v", frames)
	}
	for i, method := range []string{"initialize", "get_settings"} {
		frame := decodeTestJSON(t, frames[i])
		if getOf(frame, "type") != "control_request" || !valuesEqual(getOf(frame, "request"), map[string]any{"subtype": method}) {
			t.Fatalf("unexpected metadata frame: %s", frames[i])
		}
	}
	if _, err := os.Stat(filepath.Join(directory, "source.json")); !os.IsNotExist(err) {
		t.Fatalf("metadata issued a user-turn source: %v", err)
	}
}

func TestClaudeResumeUsesJobMCPAndOriginalSettings(t *testing.T) {
	root, directory, configRoot := t.TempDir(), t.TempDir(), t.TempDir()
	settingsPath := filepath.Join(configRoot, "settings.json")
	settings := []byte(`{"permissions":{"deny":["mcp__formal-gates__workspace"]},"hooks":{}}`)
	if err := os.WriteFile(settingsPath, settings, 0600); err != nil {
		t.Fatal(err)
	}
	request := map[string]any{"identity": "original-session", "model": "native-model", "reasoning_effort": "high"}
	var original []byte
	for range 2 {
		argv, cwd, err := claudeArguments(request, directory, map[string]any{"executable": "registered-launcher"}, root, map[string]string{"CLAUDE_CONFIG_DIR": configRoot}, "original prompt")
		if err != nil || cwd != root || argsFlag(argv, "--resume") != "original-session" || argsFlag(argv, "--model") != "native-model" || argsFlag(argv, "--effort") != "high" || argsFlag(argv, "--settings") != "" || argsFlag(argv, "--safe-mode") != "" || argsFlag(argv, "--mcp-config") != filepath.Join(directory, "mcp-config.json") {
			t.Fatalf("original execution selection/configuration changed: %v %v", argv, err)
		}
		for _, arg := range argv {
			if arg == "--settings" || arg == "--safe-mode" {
				t.Fatalf("execution overrides original hooks/settings: %v", argv)
			}
		}
		body := []byte(readTestFile(t, filepath.Join(directory, "mcp-config.json")))
		mcp := decodeTestJSON(t, string(body))
		binary, err := os.Executable()
		if err != nil || !valuesEqual(mcp, map[string]any{"mcpServers": map[string]any{"formal-gates": map[string]any{"command": binary, "args": []any{"harness", "native-tools", directory}}}}) {
			t.Fatalf("original managed server/job changed: %v %v", mcp, err)
		}
		if original != nil && string(body) != string(original) {
			t.Fatal("same-job reopening changed MCP configuration")
		}
		original = body
	}
	if got := readTestFile(t, settingsPath); got != string(settings) {
		t.Fatalf("native permission/hook settings were rewritten: %s", got)
	}
}

func TestClaudeFastModeRefusalPrecedesUserTurn(t *testing.T) {
	root, directory := resolveNativePath(t.TempDir()), t.TempDir()
	executable, echo := startPeer(t, peerScript{Workspace: root,
		Args:  []string{"--print", "--input-format", "stream-json", "--output-format", "stream-json", "--verbose", "--no-session-persistence", "--tools", "", "--strict-mcp-config", "--safe-mode", "--fast-mode", "on", "--model", "native-model"},
		Steps: []peerStep{{On: `"subtype":"initialize"`, Send: `{"type":"control_response","response":{"subtype":"success","request_id":"models-1","response":{"fast_mode_state":"off","fast_mode_disabled_reason":"preference"}}}`}}})
	binding, err := buildCaptureBinding("claude", map[string]any{"executable": executable})
	if err != nil {
		t.Fatal(err)
	}
	request := map[string]any{"provider": "claude", "binding": binding, "workspace": root, "model": "native-model", "prompt": "must not start", "read_only": true, "options": map[string]any{"fast_mode": "on"}}
	_, err = claudeExecute(request, directory, false)
	if err == nil || !strings.Contains(err.Error(), "state=off, reason=preference") {
		t.Fatalf("native speed refusal was hidden: %v", err)
	}
	frames := strings.Split(strings.TrimSpace(readTestFile(t, echo)), "\n")
	if len(frames) != 1 || !valuesEqual(getOf(decodeTestJSON(t, frames[0]), "request"), map[string]any{"subtype": "initialize"}) {
		t.Fatalf("refused speed admitted extra input: %v", frames)
	}
	if _, err := os.Stat(filepath.Join(directory, "native-events.jsonl")); !os.IsNotExist(err) {
		t.Fatalf("refused speed started an execution stream: %v", err)
	}
}

func TestClaudeFastModeChecksNativeTerminalState(t *testing.T) {
	for _, mode := range []string{"on", "off"} {
		request := map[string]any{"options": map[string]any{"fast_mode": mode}}
		for _, state := range []string{"on", "off", "cooldown", ""} {
			err := claudeCheckFastMode(request, map[string]any{"fast_mode_state": state})
			want := mode == state || mode == "on" && state == "cooldown"
			if (err == nil) != want {
				t.Fatalf("mode %s/native %s: %v", mode, state, err)
			}
		}
		argv, _, err := claudeArguments(request, t.TempDir(), map[string]any{"executable": "original-launcher"}, t.TempDir(), map[string]string{"CLAUDE_CONFIG_DIR": t.TempDir()}, "prompt")
		if err != nil || argsFlag(argv, "--fast-mode") != mode {
			t.Fatalf("native speed flag: %v %v", argv, err)
		}
	}
	if err := claudeValidateOptions(map[string]any{"options": map[string]any{"fast_mode": "invented"}}); err == nil {
		t.Fatal("unrecognized native speed accepted")
	}
}

func TestClaudeCompactionUsesOriginalNativeStateOnRecovery(t *testing.T) {
	root := t.TempDir()
	state := map[string]any{"enabled": true, "effective_window": 180000, "threshold": 160000, "enforced": true, "source": "settings"}
	initialization := map[string]any{"type": "system", "subtype": "init", "session_id": "session", "cwd": root, "model": "native-model", "effort": "high"}
	budget := map[string]any{"type": "autocompact_state", "session_id": "session", "value": state}
	terminal := map[string]any{"type": "result", "subtype": "success", "is_error": false, "session_id": "session"}
	var lines []string
	for _, event := range []any{initialization, budget, terminal} {
		body, err := json.Marshal(event)
		if err != nil {
			t.Fatal(err)
		}
		lines = append(lines, string(body))
	}
	request := map[string]any{"model": "native-model", "reasoning_effort": "high", "identity": "session", "options": map[string]any{"autoCompactWindow": "200000"}}
	_, directory := meteredNativeJob(t, root, "claude", "original", strings.Join(lines, "\n"), "", request)
	if err := writeAtomicJSON(filepath.Join(directory, "native-source.json"), map[string]any{"sessionId": "session", "workspace": root, "nativeWorkspace": root, "selection": map[string]any{"model": "native-model", "reasoning_effort": "high", "auto_compact_state": state}, "process": map[string]any{"exit_code": 0, "error": ""}}); err != nil {
		t.Fatal(err)
	}
	observed, err := streamObserve(claudeStream, directory)
	if err != nil || !valuesEqual(getOf(getOf(observed, "selection"), "auto_compact_state"), state) {
		t.Fatalf("native consumed compaction state was lost: %v %v", observed, err)
	}
	for range 2 {
		recovered, err := claudeReconcile(directory, map[string]any{"exit_code": 0, "error": ""})
		if err != nil || !valuesEqual(recovered, observed) {
			t.Fatalf("recovery changed original selection: %v %v", recovered, err)
		}
	}
	if err := os.WriteFile(filepath.Join(directory, "native-events.jsonl"), []byte(lines[0]+"\n"+lines[2]+"\n"), 0600); err != nil {
		t.Fatal(err)
	}
	if _, err := streamObserve(claudeStream, directory); err == nil || !strings.Contains(err.Error(), "auto-compaction state is missing") {
		t.Fatalf("missing native consumption evidence accepted: %v", err)
	}
	for _, window := range []string{"auto", "100000", "1000000"} {
		request["options"] = map[string]any{"autoCompactWindow": window}
		argv, _, err := claudeArguments(request, t.TempDir(), map[string]any{"executable": "registered-launcher"}, root, map[string]string{"CLAUDE_CONFIG_DIR": t.TempDir()}, "original prompt")
		if err != nil || argsFlag(argv, "--autocompact") != window {
			t.Fatalf("original auto/number option lost: %v %v", argv, err)
		}
	}
	for _, window := range []string{"99999", "1000001", "invalid"} {
		request["options"] = map[string]any{"autoCompactWindow": window}
		if err := claudeValidateOptions(request); err == nil {
			t.Fatalf("unsupported native window accepted: %s", window)
		}
	}
}
