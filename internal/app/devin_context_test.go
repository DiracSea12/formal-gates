package app

import (
	"encoding/json"
	"formal-gates/internal/host"
	"path/filepath"
	"strings"
	"testing"
)

func TestDevinHookUsesNativeProjectDirectory(t *testing.T) {
	root := t.TempDir()
	writeCurrentHookFixture(t, root, "hook", true, true, "", "owner")
	t.Setenv("DEVIN_PROJECT_DIR", root)
	payload, err := json.Marshal(map[string]any{
		"hook_event_name": "PreToolUse",
		"tool_name":       "write",
		"tool_input":      map[string]any{"file_path": filepath.Join(root, "app.go")},
		"session_id":      "owner",
		"prompt_id":       "native-prompt",
	})
	if err != nil {
		t.Fatal(err)
	}
	decision, err := Hook(testDependencies(), payload, "devin")
	if err != nil || decision.Decision != "block" || host.HookExitCode("devin", decision) != 2 {
		t.Fatalf("native project directory did not protect the active run: %+v %v", decision, err)
	}
}

func TestDevinHookExplicitDirectoryPrecedesEnvironment(t *testing.T) {
	root := t.TempDir()
	writeCurrentHookFixture(t, root, "hook", true, true, "", "owner")
	t.Setenv("DEVIN_PROJECT_DIR", root)
	other := t.TempDir()
	payload, err := json.Marshal(map[string]any{
		"cwd":        other,
		"tool_name":  "write",
		"tool_input": map[string]any{"file_path": filepath.Join(other, "app.go")},
		"session_id": "owner",
	})
	if err != nil {
		t.Fatal(err)
	}
	for _, provider := range []string{"devin", "codex"} {
		decision, err := Hook(testDependencies(), payload, provider)
		if err != nil || decision.Decision != "approve" {
			t.Fatalf("%s ignored the explicit project directory: %+v %v", provider, decision, err)
		}
	}
	// A relative target resolves only against the directory the provider declares.
	payload, err = json.Marshal(map[string]any{
		"tool_name":  "write",
		"tool_input": map[string]any{"file_path": "app.go"},
		"session_id": "owner",
	})
	if err != nil {
		t.Fatal(err)
	}
	if decision, err := Hook(testDependencies(), payload, "devin"); err != nil || decision.Decision != "block" {
		t.Fatalf("Devin ignored its native project directory: %+v %v", decision, err)
	}
	decision, err := Hook(testDependencies(), payload, "codex")
	if err != nil || decision.Decision != "approve" {
		t.Fatalf("Devin environment leaked into another provider: %+v %v", decision, err)
	}
}

func TestDevinNativeHookToolNames(t *testing.T) {
	root := t.TempDir()
	writeCurrentHookFixture(t, root, "hook", true, true, "", "owner")
	t.Setenv("DEVIN_PROJECT_DIR", root)
	for _, tool := range []string{"exec", "write", "edit"} {
		input := map[string]any{"file_path": filepath.Join(root, "app.go")}
		if tool == "exec" {
			input = map[string]any{"command": "git commit -m test"}
		}
		payload, _ := json.Marshal(map[string]any{"session_id": "owner", "tool_name": tool, "tool_input": input})
		decision, err := Hook(testDependencies(), payload, "devin")
		if err != nil || decision.Decision != "block" || host.HookExitCode("devin", decision) != 2 {
			t.Fatalf("%s native write escaped: %+v %v", tool, decision, err)
		}
		response, _ := json.Marshal(host.HookResponse("devin", decision))
		if !strings.Contains(string(response), `"decision":"block"`) {
			t.Fatalf("missing native decision: %s", response)
		}
	}
}
