package installation

import (
	"encoding/json"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"formal-gates/internal/host"
)

func TestCodexWorkerHooksPreserveOriginalPayloadAndOtherHooks(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	target := installTarget{host: host.Codex, targetPath: filepath.Join(root, "skill"), launcherPath: filepath.Join(root, "launcher"), hookConfig: filepath.Join(root, "hooks.json")}
	foreign := map[string]any{"hooks": []any{map[string]any{"type": "mcp_tool", "server": "other-service", "tool": "worker", "input": map[string]any{"operation": "hook"}}}}
	config := map[string]any{"hooks": map[string]any{"SubagentStart": []any{foreign}, "Stop": []any{foreign}}}
	if err := writeJSONAtomically(target.hookConfig, config); err != nil {
		t.Fatal(err)
	}
	for range 2 {
		if _, err := configureHookConfig(target, target.hookConfig); err != nil {
			t.Fatal(err)
		}
		current, err := readHookConfig(target.hookConfig)
		if err != nil {
			t.Fatal(err)
		}
		for _, event := range []string{"SubagentStart", "Stop"} {
			entries := hookObject(current)[event].([]any)
			want := 2
			if event == "Stop" {
				want = 3 // the decision command runs beside the worker hook
			}
			if len(entries) != want || !reflect.DeepEqual(entries[0], foreign) {
				t.Fatalf("%s replaced or duplicated original hooks: %v", event, entries)
			}
			own := entries[want-1].(map[string]any)["hooks"].([]any)[0].(map[string]any)
			if own["type"] != "mcp_tool" || own["server"] != controlServerName || own["tool"] != "worker" {
				t.Fatalf("native hook entry=%v", own)
			}
			input := own["input"].(map[string]any)
			if input["operation"] != "hook" || input["session_id"] != "${session_id}" || input["transcript_path"] != "${transcript_path}" || input["turn_id"] != "${turn_id}" || input["hook_event_name"] != "${hook_event_name}" {
				t.Fatalf("original native payload changed: %v", input)
			}
			if event == "SubagentStart" && input["agent_id"] != "${agent_id}" || event == "Stop" && input["agent_id"] != nil {
				t.Fatalf("event payload=%s %v", event, input)
			}
		}
	}
	if err := removeInstallHooks(target); err != nil {
		t.Fatal(err)
	}
	current, err := readHookConfig(target.hookConfig)
	if err != nil {
		t.Fatal(err)
	}
	for _, event := range []string{"SubagentStart", "Stop"} {
		if !reflect.DeepEqual(hookObject(current)[event], []any{foreign}) {
			t.Fatalf("removed foreign native hook: %v", current)
		}
	}
}

func TestInstallerRemovesOwnedLifecycleHooksAndPreservesUserEntries(t *testing.T) {
	t.Parallel()
	for _, provider := range []string{host.Claude, "claude", host.Codex, host.Cursor, host.ZCode} {
		for _, upgrade := range []bool{false, true} {
			t.Run(provider+map[bool]string{true: "/upgrade", false: "/uninstall"}[upgrade], func(t *testing.T) {
				root := t.TempDir()
				target := installTarget{host: provider, targetPath: filepath.Join(root, "skill"), launcherPath: filepath.Join(root, "launcher"), hookConfig: filepath.Join(root, "hooks.json")}
				descriptor, _ := host.Lookup(provider)
				events := map[string]any{}
				for _, event := range retiredLifecycleHookEvents(descriptor.ID) {
					if provider == host.ZCode {
						args := []string{"lifecycle", "capture", "--provider", descriptor.ID, "--event", event}
						events[event] = []any{zcodeHookGroup("Agent|Task", zcodeProcessEntry(target.launcherPath, args)), zcodeHookGroup("Agent|Task", zcodeProcessEntry("user-launcher", args))}
					} else {
						entries := []any{}
						for _, launcher := range []string{target.launcherPath, filepath.Join(target.targetPath, "bin", NativeBinaryName()), "user-launcher"} {
							command := nativeInstallCommand(launcher, "lifecycle", "capture", "--provider", descriptor.ID, "--event", event)
							if descriptor.Hook.Kind == host.HookFlat {
								entries = append(entries, flatHookEntry(command))
							} else {
								entries = append(entries, nestedHookEntry(descriptor.Hook.GateMatcher, command, descriptor.Hook.GateTimeout))
							}
						}
						events[event] = entries
					}
				}
				config := map[string]any{"hooks": events}
				if provider == host.ZCode {
					config = map[string]any{"hooks": map[string]any{"events": events}}
				}
				if err := writeJSONAtomically(target.hookConfig, config); err != nil {
					t.Fatal(err)
				}
				readConfig := readHookConfig
				if provider == host.ZCode {
					readConfig = readZCodeHookConfig
				}
				original, err := readConfig(target.hookConfig)
				if err != nil {
					t.Fatal(err)
				}
				originalEvents := hookObject(original)
				if provider == host.ZCode {
					originalEvents = zcodeHookEvents(zcodeHookRoot(original))
				}
				userEntries := map[string]any{}
				for _, event := range retiredLifecycleHookEvents(descriptor.ID) {
					entries := originalEvents[event].([]any)
					userEntries[event] = entries[len(entries)-1]
				}
				if upgrade {
					if _, err := configureHookConfig(target, target.hookConfig); err != nil {
						t.Fatal(err)
					}
				} else {
					if err := removeInstallHooks(target); err != nil {
						t.Fatal(err)
					}
				}
				updated, err := readConfig(target.hookConfig)
				if err != nil {
					t.Fatal(err)
				}
				updatedEvents := hookObject(updated)
				if provider == host.ZCode {
					updatedEvents = zcodeHookEvents(zcodeHookRoot(updated))
				}
				for event, expected := range userEntries {
					entries, _ := updatedEvents[event].([]any)
					found := false
					for _, entry := range entries {
						found = found || reflect.DeepEqual(entry, expected)
					}
					if !found {
						t.Fatalf("user hook content changed for %s: expected %+v, got %+v", event, expected, entries)
					}
				}
				raw, err := json.Marshal(updated)
				if err != nil {
					t.Fatal(err)
				}
				text := string(raw)
				expected := len(retiredLifecycleHookEvents(descriptor.ID))
				captureMarker := "lifecycle capture"
				if provider == host.ZCode {
					captureMarker = `"lifecycle"`
				}
				if strings.Count(text, captureMarker) != expected || strings.Count(text, "user-launcher") != expected {
					t.Fatalf("owned lifecycle hook removal or user preservation failed: %s", raw)
				}
				if upgrade {
					gateMarker := "hook decide"
					if provider == host.ZCode {
						gateMarker = `"decide"`
					}
					for _, event := range descriptor.Hook.Events() {
						gate, err := json.Marshal(updatedEvents[event])
						if err != nil {
							t.Fatal(err)
						}
						if strings.Count(string(gate), gateMarker) != 1 {
							t.Fatalf("%s decision hook missing or duplicated: %s", event, raw)
						}
					}
				} else if strings.Contains(text, target.launcherPath) || strings.Contains(text, filepath.ToSlash(target.targetPath)+"/bin") {
					t.Fatalf("owned hooks remain: %s", raw)
				}
			})
		}
	}
}
