package harness

import (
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
