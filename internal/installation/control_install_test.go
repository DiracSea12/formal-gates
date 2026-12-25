package installation

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"formal-gates/internal/engine/testkit"
)

func TestControlServerConfigurationOwnership(t *testing.T) {
	for _, platform := range []string{"codex", "cursor", "zcode", "devin"} {
		for _, scope := range []string{"global", "project"} {
			t.Run(platform+"_"+scope, func(t *testing.T) {
				home, project := t.TempDir(), t.TempDir()
				t.Setenv("HOME", home)
				t.Setenv("APPDATA", home)
				t.Setenv("XDG_CONFIG_HOME", home)
				targets, err := newInstallTarget(platform, scope, project)
				if err != nil {
					t.Fatal(err)
				}
				target := targets
				target.launcherPath = filepath.Join(home, "stable launcher", NativeBinaryName())
				path := controlConfigPath(target)
				if platform == "cursor" {
					root := home
					if scope == "project" {
						root = project
					}
					if want := filepath.Join(root, ".cursor", "mcp.json"); path != want {
						t.Fatalf("Cursor control configuration path = %q, want %q", path, want)
					}
				}
				original := "model = \"user-choice\"\n[mcp_servers.other]\ncommand = \"other\"\n"
				if platform == "zcode" {
					original = "{\"theme\":\"dark\",\"mcp\":{\"servers\":{\"other\":{\"command\":\"other\"}}}}\n"
				} else if platform != "codex" {
					original = "{\"theme\":\"dark\",\"mcpServers\":{\"other\":{\"command\":\"other\"}}}\n"
				}
				mustWriteValidateTest(t, path, original)
				if changed, err := configureControlServer(target, false); err != nil || !changed {
					t.Fatalf("configure: changed=%v error=%v", changed, err)
				}
				installed, err := os.ReadFile(path)
				if err != nil {
					t.Fatal(err)
				}
				if !strings.Contains(string(installed), "workflow") || !strings.Contains(string(installed), "serve") || !strings.Contains(string(installed), filepath.ToSlash(target.launcherPath)) || !strings.Contains(string(installed), "other") {
					t.Fatalf("control command or unrelated server lost: %s", installed)
				}
				if platform == "cursor" {
					var config struct {
						Servers map[string]map[string]any `json:"mcpServers"`
					}
					if err := json.Unmarshal(installed, &config); err != nil {
						t.Fatal(err)
					}
					want := map[string]any{
						"command": filepath.ToSlash(target.launcherPath),
						"args":    []any{"workflow", "serve", "--package-root", filepath.ToSlash(target.targetPath)},
					}
					if !reflect.DeepEqual(config.Servers["formal-gates"], want) {
						t.Fatalf("invalid Cursor MCP registration: %s", installed)
					}
				}
				if changed, err := configureControlServer(target, false); err != nil || changed {
					t.Fatalf("repeat configure: changed=%v error=%v", changed, err)
				}
				if _, err := configureControlServer(target, true); err != nil {
					t.Fatal(err)
				}
				after, err := os.ReadFile(path)
				if err != nil {
					t.Fatal(err)
				}
				if platform == "codex" && string(after) != original {
					t.Fatalf("uninstall changed unrelated TOML: %s", after)
				}
				if platform != "codex" {
					var want, got any
					_ = json.Unmarshal([]byte(original), &want)
					_ = json.Unmarshal(after, &got)
					wantJSON, _ := json.Marshal(want)
					gotJSON, _ := json.Marshal(got)
					if string(wantJSON) != string(gotJSON) {
						t.Fatalf("uninstall changed unrelated JSON: %s", after)
					}
				}
				if err := os.Remove(path); err != nil {
					t.Fatal(err)
				}
				target.controlConfigs = map[string]bool{path: true}
				if _, err := configureControlServer(target, false); err != nil {
					t.Fatal(err)
				}
				if _, err := configureControlServer(target, true); err != nil {
					t.Fatal(err)
				}
				if _, err := os.Stat(path); !os.IsNotExist(err) {
					t.Fatalf("installer-only configuration remains: %v", err)
				}
			})
		}
	}
}

func TestCodexControlUninstallRemovesSubtablesOutsideMarkers(t *testing.T) {
	root := t.TempDir()
	path := filepath.Join(root, "config.toml")
	target := installTarget{host: "codex", targetPath: filepath.Join(root, "skills", "formal-gates"), launcherPath: filepath.Join(root, "bin", NativeBinaryName()), controlPaths: []string{path}}
	original := "model = 'user-choice'\n"
	mustWriteValidateTest(t, path, original)
	if changed, err := configureControlServer(target, false); err != nil || !changed {
		t.Fatal("install", changed, err)
	}
	installed, err := os.ReadFile(path)
	if err != nil || !strings.Contains(string(installed), controlTOMLEnd) {
		t.Fatal("missing marked installation", string(installed), err)
	}
	other := "[mcp_servers.formal-gates-extra]\ncommand = 'keep'\n"
	mustWriteValidateTest(t, path, string(installed)+"[mcp_servers.formal-gates.env]\nKEY = 'value'\n"+
		other+"[mcp_servers.'formal-gates'.tools.review]\nenabled = true\n")
	if changed, err := configureControlServer(target, true); err != nil || !changed {
		t.Fatal("uninstall", changed, err)
	}
	if body, err := os.ReadFile(path); err != nil || string(body) != original+other {
		t.Fatalf("unexpected remaining Codex configuration: %s %v", body, err)
	}
}

func TestCodexControlPreservesMatchingUnmarkedEntry(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	target := installTarget{host: "codex", targetPath: filepath.Join(root, "skills", "formal-gates"), launcherPath: filepath.Join(root, "bin", NativeBinaryName())}
	path := filepath.Join(root, "config.toml")
	target.controlPaths = []string{path}
	command, destination := filepath.ToSlash(target.launcherPath), filepath.ToSlash(target.targetPath)
	for _, header := range []string{"[mcp_servers.formal-gates]", "[ 'mcp_servers' . \"formal-gates\" ]"} {
		for _, args := range []string{
			"['workflow','serve']",
			fmt.Sprintf("[ 'workflow', 'serve', '--package-root', '%s' ]", destination),
			fmt.Sprintf("[\n  \"workflow\", \"serve\", # native control\n  \"--package-root\", %q,\n]", destination),
		} {
			original := "# user preferences\napproval_policy = 'never'\n[sandbox_workspace_write]\nnetwork_access = true\n" + header + fmt.Sprintf("\ncommand = '%s'\nargs = %s\nenabled = true\n[mcp_servers.formal-gates.env]\nKEEP = 'native'\n[mcp_servers.other]\ncommand = 'keep'\n", command, args)
			mustWriteValidateTest(t, path, original)
			upgraded := strings.Replace(original, header, header+"\ntool_timeout_sec = 86400", 1)
			for _, wantChange := range []bool{true, false} {
				if changed, err := configureControlServer(target, false); err != nil || changed != wantChange {
					t.Fatalf("upgrading matching native entry: changed=%v error=%v", changed, err)
				}
				body, err := os.ReadFile(path)
				if err != nil || string(body) != upgraded {
					t.Fatalf("matching entry should only gain a tool timeout: %s %v", body, err)
				}
			}
			if changed, err := configureControlServer(target, true); err != nil || !changed {
				t.Fatal("uninstall did not remove the same owned entry", changed, err)
			}
			want := "# user preferences\napproval_policy = 'never'\n[sandbox_workspace_write]\nnetwork_access = true\n[mcp_servers.other]\ncommand = 'keep'\n"
			body, err := os.ReadFile(path)
			if err != nil || string(body) != want {
				t.Fatalf("uninstall changed unrelated native settings: %s %v", body, err)
			}

		}
	}
	for _, args := range []string{"['workflow','serve','--package-root','other/root']", "['workflow','bogus']"} {
		original := fmt.Sprintf("[mcp_servers.formal-gates]\ncommand = %q\nargs = %s\n", command, args)
		mustWriteValidateTest(t, path, original)
		if _, err := configureControlServer(target, false); err == nil {
			t.Fatal("entry without the exact package target was accepted", args)
		}
		if changed, err := configureControlServer(target, true); err != nil || changed {
			t.Fatal("uninstall changed foreign args", changed, err)
		}
		body, err := os.ReadFile(path)
		if err != nil || string(body) != original {
			t.Fatal("foreign entry was changed", err)
		}
	}
}

func TestCodexControlUpgradePreservesToolTimeout(t *testing.T) {
	root := t.TempDir()
	target := installTarget{host: "codex", targetPath: filepath.Join(root, "skills", "formal-gates"), launcherPath: filepath.Join(root, "bin", NativeBinaryName())}
	path := controlConfigPath(target)
	other := "[mcp_servers.other]\ncommand = 'keep'\ntool_timeout_sec = 60\n"
	header := "[mcp_servers.formal-gates]\n"
	command := fmt.Sprintf("command = %q\n", filepath.ToSlash(target.launcherPath))
	args := fmt.Sprintf("args = [\"workflow\", \"serve\", \"--package-root\", %q]\n", filepath.ToSlash(target.targetPath))
	timeout := "tool_timeout_sec = 17.5\n"
	managed := func(body string) string {
		return controlTOMLStart + "\n" + header + body + controlTOMLEnd + "\n"
	}
	for _, test := range []struct{ name, before, want string }{
		{"missing", managed(command + args), managed("tool_timeout_sec = 86400\n" + command + args)},
		{"configured", managed(command + args + timeout), managed(command + args + timeout)},
		{"unmarked", header + command + args + timeout, header + command + args + timeout},
		{"updated arguments", managed(command + "args = ['workflow', 'serve']\n" + timeout), managed(timeout + command + args)},
	} {
		t.Run(test.name, func(t *testing.T) {
			mustWriteValidateTest(t, path, other+test.before)
			for _, wantChange := range []bool{test.before != test.want, false} {
				if changed, err := configureControlServer(target, false); err != nil || changed != wantChange {
					t.Fatalf("configure: changed=%v error=%v", changed, err)
				}
				if body, err := os.ReadFile(path); err != nil || string(body) != other+test.want {
					t.Fatalf("unexpected control configuration: %s %v", body, err)
				}
			}
		})
	}
}

func TestZCodeControlKeepsUserToolTimeout(t *testing.T) {
	root := t.TempDir()
	target := installTarget{host: "zcode", targetPath: filepath.Join(root, "skills", "formal-gates"), launcherPath: filepath.FromSlash("stable/formal-gates")}
	path := controlConfigPath(target)
	timeout := func() any {
		t.Helper()
		var config struct {
			MCP struct {
				Servers map[string]map[string]any `json:"servers"`
			} `json:"mcp"`
		}
		body, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		if err := json.Unmarshal(body, &config); err != nil {
			t.Fatal(err)
		}
		return config.MCP.Servers[controlServerName]["timeoutMs"]
	}
	configure := func() {
		t.Helper()
		if _, err := configureControlServer(target, false); err != nil {
			t.Fatal(err)
		}
	}
	configure()
	if got := timeout(); got != float64(86400000) {
		t.Fatalf("timeout of a new entry = %v, want 24 hours in milliseconds", got)
	}
	body, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	mustWriteValidateTest(t, path, strings.Replace(string(body), "86400000", "45000", 1))
	configure()
	if got := timeout(); got != float64(45000) {
		t.Fatalf("reinstall replaced the user's timeout with %v", got)
	}
}

func TestControlServerConfigurationRefusesUnownedEntry(t *testing.T) {
	t.Parallel()
	for _, platform := range []string{"codex", "cursor", "zcode", "devin"} {
		t.Run(platform, func(t *testing.T) {
			root := t.TempDir()
			target := installTarget{host: platform, targetPath: filepath.Join(root, "."+platform, "skills", "formal-gates"), launcherPath: filepath.Join(root, "launcher")}
			if platform == "cursor" {
				target.targetPath = filepath.Join(root, ".cursor", "formal-gates")
			}
			path := controlConfigPath(target)
			original := "[mcp_servers.\"formal-gates\"]\ncommand = \"user-owned\"\n"
			if platform == "zcode" {
				original = "{\"mcp\":{\"servers\":{\"formal-gates\":{\"command\":\"user-owned\"}}}}\n"
			} else if platform != "codex" {
				original = "{\"mcpServers\":{\"formal-gates\":{\"command\":\"user-owned\"}}}\n"
			}
			mustWriteValidateTest(t, path, original)
			if _, err := configureControlServer(target, false); err == nil {
				t.Fatal("overwrote an unrelated entry")
			}
			if _, err := configureControlServer(target, true); err != nil {
				t.Fatal(err)
			}
			after, err := os.ReadFile(path)
			if err != nil || string(after) != original {
				t.Fatalf("unrelated entry changed: %v %s", err, after)
			}
		})
	}
}

func TestControlServerConfigurationOwnsBareServeArgs(t *testing.T) {
	t.Parallel()
	for _, platform := range []string{"zcode", "devin"} {
		t.Run(platform, func(t *testing.T) {
			root := t.TempDir()
			target := installTarget{host: platform, targetPath: filepath.Join(root, "."+platform, "skills", "formal-gates"), launcherPath: filepath.Join(root, "launcher")}
			path := controlConfigPath(target)
			original := fmt.Sprintf(`{"mcp":{"servers":{"formal-gates":{"type":"stdio","command":%q,"args":["workflow","serve"],"env":{"USER":"keep"}},"other":{"command":"other"}}}}`, filepath.ToSlash(target.launcherPath))
			if platform == "devin" {
				original = fmt.Sprintf(`{"mcpServers":{"formal-gates":{"command":%q,"args":["workflow","serve"],"env":{"USER":"keep"}},"other":{"command":"other"}}}`, filepath.ToSlash(target.launcherPath))
			}
			serversOf := func(t *testing.T) map[string]any {
				raw, err := os.ReadFile(path)
				if err != nil {
					t.Fatal(err)
				}
				var config map[string]any
				if err := json.Unmarshal(raw, &config); err != nil {
					t.Fatal(err)
				}
				if platform == "devin" {
					return config["mcpServers"].(map[string]any)
				}
				return config["mcp"].(map[string]any)["servers"].(map[string]any)
			}
			mustWriteValidateTest(t, path, original)
			if changed, err := configureControlServer(target, false); err != nil || !changed {
				t.Fatalf("install over bare-args entry: changed=%v error=%v", changed, err)
			}
			entry := serversOf(t)["formal-gates"].(map[string]any)
			if !reflect.DeepEqual(entry["args"], []any{"workflow", "serve", "--package-root", filepath.ToSlash(target.targetPath)}) || entry["env"].(map[string]any)["USER"] != "keep" {
				raw, _ := os.ReadFile(path)
				t.Fatalf("bare-args entry not migrated or user fields lost: %s", raw)
			}
			mustWriteValidateTest(t, path, original)
			if changed, err := configureControlServer(target, true); err != nil || !changed {
				t.Fatalf("uninstall of bare-args entry: changed=%v error=%v", changed, err)
			}
			servers := serversOf(t)
			if _, present := servers["formal-gates"]; present || servers["other"].(map[string]any)["command"] != "other" {
				raw, _ := os.ReadFile(path)
				t.Fatalf("uninstall kept the bare-args entry or damaged others: %s", raw)
			}
			for _, foreign := range []string{`"args":["workflow","bogus"]`, `"args":["workflow","serve","--package-root","other/root"]`} {
				mustWriteValidateTest(t, path, strings.Replace(original, `"args":["workflow","serve"]`, foreign, 1))
				before, err := os.ReadFile(path)
				if err != nil {
					t.Fatal(err)
				}
				if _, err := configureControlServer(target, false); err == nil || !strings.Contains(err.Error(), "is not owned by this installation") {
					t.Fatalf("foreign args accepted: %v", err)
				}
				if changed, err := configureControlServer(target, true); err != nil || changed {
					t.Fatalf("uninstall touched a foreign-args entry: changed=%v error=%v", changed, err)
				}
				assertDevinFile(t, path, before)
			}
		})
	}
}

func TestControlServerNativeShapeSnapshots(t *testing.T) {
	for _, platform := range []string{"codex", "zcode"} {
		t.Run(platform, func(t *testing.T) {
			root := t.TempDir()
			target := installTarget{host: platform, targetPath: filepath.Join(root, "skills", "formal-gates"), launcherPath: filepath.FromSlash("stable/formal-gates")}
			path := controlConfigPath(target)
			original := "model = \"user-choice\"\n"
			want := original + controlTOMLStart + "\n[mcp_servers.formal-gates]\ntool_timeout_sec = 86400\ncommand = \"stable/formal-gates\"\nargs = [\"workflow\", \"serve\", \"--package-root\", \"" + filepath.ToSlash(target.targetPath) + "\"]\n" + controlTOMLEnd + "\n"
			if platform == "zcode" {
				original = "{\"theme\":\"dark\",\"mcp\":{\"custom\":true,\"servers\":{\"other\":{\"command\":\"other\"}}}}\n"
				want = "{\n  \"mcp\": {\n    \"custom\": true,\n    \"servers\": {\n      \"formal-gates\": {\n        \"args\": [\n          \"workflow\",\n          \"serve\",\n          \"--package-root\",\n          \"" + filepath.ToSlash(target.targetPath) + "\"\n        ],\n        \"command\": \"stable/formal-gates\",\n        \"timeoutMs\": 86400000,\n        \"type\": \"stdio\"\n      },\n      \"other\": {\n        \"command\": \"other\"\n      }\n    }\n  },\n  \"theme\": \"dark\"\n}\n"
			}
			mustWriteValidateTest(t, path, original)
			if _, err := configureControlServer(target, false); err != nil {
				t.Fatal(err)
			}
			body, err := os.ReadFile(path)
			if err != nil || string(body) != want {
				t.Fatalf("native configuration changed: %v\nwant=%s\ngot=%s", err, want, body)
			}
			t.Logf("installed snapshot: %q", body)
			if _, err := configureControlServer(target, true); err != nil {
				t.Fatal(err)
			}
			if platform == "zcode" {
				original = "{\n  \"mcp\": {\n    \"custom\": true,\n    \"servers\": {\n      \"other\": {\n        \"command\": \"other\"\n      }\n    }\n  },\n  \"theme\": \"dark\"\n}\n"
			}
			body, err = os.ReadFile(path)
			if err != nil || string(body) != original {
				t.Fatalf("native uninstall changed: %v %s", err, body)
			}
			t.Logf("uninstalled snapshot: %q", body)
		})
	}
}

func TestControlServerSkipHooksPreservesHostConfig(t *testing.T) {
	if testkit.RunNativePackageTest(t) {
		return
	}
	source := copyPackageFixture(t)
	for _, platform := range []string{"codex", "cursor", "zcode"} {
		t.Run(platform, func(t *testing.T) {
			home := t.TempDir()
			t.Setenv("HOME", home)
			t.Setenv("USERPROFILE", home)
			targets, err := resolveInstallTarget(platform, "global", "")
			if err != nil {
				t.Fatal(err)
			}
			path := controlConfigPath(targets)
			original := "model=\"user-choice\"\n"
			if platform != "codex" {
				original = "{\"theme\":\"dark\"}\n"
			}
			mustWriteValidateTest(t, path, original)
			options := InstallOptions{Source: source, Host: platform, Scope: "global", SkipHooks: true, Force: true, RegistryPath: filepath.Join(home, "registry.json"), BinaryTarget: filepath.Join(home, "stable", NativeBinaryName())}
			report, err := Install(options)
			if err != nil {
				t.Fatal(err)
			}
			if report.Targets[0].ControlAction != "SKIPPED" {
				t.Fatalf("incorrect skipped registration receipt: %+v", report.Targets[0])
			}
			if body, err := os.ReadFile(path); err != nil || string(body) != original {
				t.Fatalf("skip-hooks changed control configuration: %v %s", err, body)
			}
			if _, err := Uninstall(UninstallOptions{Host: platform, Scope: "global", RegistryPath: options.RegistryPath}); err != nil {
				t.Fatal(err)
			}
			if body, err := os.ReadFile(path); err != nil || string(body) != original {
				t.Fatalf("uninstall changed unowned control configuration: %v %s", err, body)
			}
		})
	}
}

func TestControlServerInstallRollbackAndUninstall(t *testing.T) {
	if testkit.RunNativePackageTest(t) {
		return
	}
	source := copyPackageFixture(t)
	for _, platform := range []string{"codex", "cursor", "zcode"} {
		t.Run(platform, func(t *testing.T) {
			home := t.TempDir()
			t.Setenv("HOME", home)
			t.Setenv("USERPROFILE", home)
			options := InstallOptions{Source: source, Host: platform, Scope: "global", Force: true, RegistryPath: filepath.Join(home, "registry.json"), BinaryTarget: filepath.Join(home, "stable", NativeBinaryName())}
			targets, err := resolveInstallTarget(platform, "global", "")
			if err != nil {
				t.Fatal(err)
			}
			path := controlConfigPath(targets)
			original := "model = \"user-choice\"\n"
			if platform != "codex" {
				original = "{\"theme\":\"dark\"}\n"
			}
			mustWriteValidateTest(t, path, original)
			t.Setenv("FORMAL_GATES_INSTALL_FAULT", "registry-commit")
			if _, err := Install(options); err == nil {
				t.Fatal("expected injected install failure")
			}
			if body, err := os.ReadFile(path); err != nil || string(body) != original {
				t.Fatalf("rollback changed original control configuration: %v %s", err, body)
			}
			t.Setenv("FORMAL_GATES_INSTALL_FAULT", "")
			report, err := Install(options)
			if err != nil {
				t.Fatal(err)
			}
			if report.Targets[0].ControlConfig != filepath.ToSlash(path) || report.Targets[0].ControlDigest == "" {
				t.Fatalf("missing actual control configuration receipt: %+v", report.Targets[0])
			}
			installed, err := os.ReadFile(path)
			if err != nil {
				t.Fatal(err)
			}
			t.Setenv("FORMAL_GATES_INSTALL_FAULT", "registry-commit")
			uninstall := UninstallOptions{Host: platform, Scope: "global", RegistryPath: options.RegistryPath}
			if _, err := Uninstall(uninstall); err == nil {
				t.Fatal("expected injected uninstall failure")
			}
			if body, err := os.ReadFile(path); err != nil || string(body) != string(installed) {
				t.Fatalf("uninstall rollback changed control configuration: %v %s", err, body)
			}
			t.Setenv("FORMAL_GATES_INSTALL_FAULT", "")
			if _, err := Uninstall(uninstall); err != nil {
				t.Fatal(err)
			}
			body, err := os.ReadFile(path)
			if err != nil || strings.Contains(string(body), "workflow") || strings.Contains(string(body), controlTOMLStart) {
				t.Fatalf("owned control entry remains: %v %s", err, body)
			}
		})
	}
}

func TestControlRemovalPreservesMultilineUserInstructions(t *testing.T) {
	root := t.TempDir()
	target := installTarget{host: "codex", targetPath: filepath.Join(root, "skills", "formal-gates"), launcherPath: filepath.Join(root, "bin", NativeBinaryName())}
	path := filepath.Join(root, "config.toml")
	target.controlPaths = []string{path}
	prefix := "developer_instructions = \"\"\"\nWhen explaining server settings, use this example:\n[mcp_servers.formal-gates]\nThis is documentation inside the instruction string.\n\"\"\"\n"
	own := fmt.Sprintf("[mcp_servers.formal-gates]\ncommand = %q\nargs = ['workflow','serve']\n", filepath.ToSlash(target.launcherPath))
	suffix := "[mcp_servers.other]\ncommand = 'keep'\nnotes = '''\n[mcp_servers.formal-gates]\nThis is also literal documentation.\n'''\n"
	mustWriteValidateTest(t, path, prefix+own+suffix)
	if _, err := configureControlServer(target, true); err != nil {
		t.Fatal(err)
	}
	actual, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if string(actual) != prefix+suffix {
		t.Fatalf("uninstall changed unrelated multiline instructions: %q", actual)
	}
}

func TestControlInstallationIgnoresDocumentedServerExample(t *testing.T) {
	root := t.TempDir()
	target := installTarget{host: "codex", targetPath: filepath.Join(root, "skills", "formal-gates"), launcherPath: filepath.Join(root, "bin", NativeBinaryName())}
	path := filepath.Join(root, "config.toml")
	target.controlPaths = []string{path}
	original := "developer_instructions = \"\"\"\n[mcp_servers.formal-gates]\nUse the example to explain the configuration.\n\"\"\"\n[mcp_servers.other]\ncommand = 'keep'\n"
	mustWriteValidateTest(t, path, original)
	if changed, err := configureControlServer(target, true); err != nil || changed {
		t.Fatal("example was treated as a real server", changed, err)
	}
	if changed, err := configureControlServer(target, false); err != nil || !changed {
		t.Fatal("example prevented installation", changed, err)
	}
	actual, err := os.ReadFile(path)
	if err != nil || !strings.HasPrefix(string(actual), original) {
		t.Fatal("installation changed the original settings", err)
	}
	if changed, err := configureControlServer(target, false); err != nil || changed {
		t.Fatal("repeat changed the native configuration", changed, err)
	}
	if _, err := configureControlServer(target, true); err != nil {
		t.Fatal(err)
	}
	actual, err = os.ReadFile(path)
	if err != nil || string(actual) != original {
		t.Fatalf("uninstall changed original instructions: %q %v", actual, err)
	}
}

func TestUninstallPreservesUserEmptyControlConfig(t *testing.T) {
	if testkit.RunNativePackageTest(t) {
		return
	}
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	t.Setenv("LOCALAPPDATA", filepath.Join(home, "AppData", "Local"))
	for _, present := range []bool{false, true} {
		t.Run(fmt.Sprint(present), func(t *testing.T) {
			project := t.TempDir()
			source := copyPackageFixture(t)
			options := InstallOptions{Source: source, Host: "devin", Scope: "project", Project: project, RegistryPath: filepath.Join(t.TempDir(), "registry.json"), BinaryTarget: filepath.Join(t.TempDir(), NativeBinaryName()), Force: true}
			target, err := resolveInstallTarget(options.Host, options.Scope, project)
			if err != nil {
				t.Fatal(err)
			}
			path := controlConfigPath(target)
			if present {
				mustWriteValidateTest(t, path, "{}\n")
			}
			t.Setenv("FORMAL_GATES_INSTALL_FAULT", "registry-commit")
			if _, err := Install(options); err == nil {
				t.Fatal("fault did not interrupt installation")
			}
			restored, err := os.ReadFile(path)
			if present {
				if err != nil || string(restored) != "{}\n" {
					t.Fatalf("rollback changed original config: %q, %v", restored, err)
				}
			} else if !os.IsNotExist(err) {
				t.Fatalf("rollback retained created config: %q, %v", restored, err)
			}
			t.Setenv("FORMAL_GATES_INSTALL_FAULT", "")
			for i := 0; i < 2; i++ {
				if _, err := Install(options); err != nil {
					t.Fatal(err)
				}
			}
			if _, err := Uninstall(UninstallOptions{Host: options.Host, Scope: options.Scope, Project: project, RegistryPath: options.RegistryPath}); err != nil {
				t.Fatal(err)
			}
			data, err := os.ReadFile(path)
			if present {
				if err != nil || strings.TrimSpace(string(data)) != "{}" {
					t.Fatalf("user empty config removed: %q, %v", data, err)
				}
			} else if !os.IsNotExist(err) {
				t.Fatalf("installer config retained: %q, %v", data, err)
			}
		})
	}
}
