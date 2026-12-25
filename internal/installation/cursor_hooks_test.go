package installation

import (
	"path/filepath"
	"testing"

	"formal-gates/internal/host"
)

func TestCursorHookInstallationKeepsOnlyWriteGuardAndUserHooks(t *testing.T) {
	root := t.TempDir()
	target := installTarget{host: host.Cursor, targetPath: filepath.Join(root, "formal-gates"), launcherPath: filepath.Join(root, NativeBinaryName()), hookConfig: filepath.Join(root, "hooks.json")}
	user := map[string]any{"command": "user-observer"}
	command := nativeInstallCommand(target.launcherPath, "hook", "decide", "--provider", host.Cursor)
	hooks := map[string]any{}
	for _, event := range []string{"preToolUse", "postToolUse", "postToolUseFailure", "afterAgentResponse", "sessionEnd"} {
		hooks[event] = []any{flatHookEntry(command)}
	}
	hooks["postToolUse"] = append(hooks["postToolUse"].([]any), user)
	if err := writeJSONAtomically(target.hookConfig, map[string]any{"version": 1, "hooks": hooks}); err != nil {
		t.Fatal(err)
	}
	for attempt := 0; attempt < 2; attempt++ {
		if _, err := configureHookConfig(target, target.hookConfig); err != nil {
			t.Fatal(err)
		}
		config, err := readHookConfig(target.hookConfig)
		if err != nil {
			t.Fatal(err)
		}
		installed := hookObject(config)
		entries, ok := installed["preToolUse"].([]any)
		if !ok || len(entries) != 1 || entries[0].(map[string]any)["command"] != command || !exactFlatHookShape(entries[0].(map[string]any)) {
			t.Fatal("write guard is missing or duplicated", installed)
		}
		if entries := installed["postToolUse"].([]any); len(entries) != 1 || entries[0].(map[string]any)["command"] != "user-observer" {
			t.Fatal("user hook changed or unused observer retained", installed)
		}
		for _, event := range []string{"postToolUseFailure", "afterAgentResponse", "sessionEnd"} {
			if entries, _ := installed[event].([]any); len(entries) != 0 {
				t.Fatal("unused observation hook retained", event, entries)
			}
		}
	}
	if err := removeInstallHooks(target); err != nil {
		t.Fatal(err)
	}
	config, err := readHookConfig(target.hookConfig)
	if err != nil {
		t.Fatal(err)
	}
	hooks = hookObject(config)
	if len(hooks) != 1 || len(hooks["postToolUse"].([]any)) != 1 || hooks["postToolUse"].([]any)[0].(map[string]any)["command"] != "user-observer" {
		t.Fatal("uninstall changed user hooks or retained installer hooks", hooks)
	}
}
