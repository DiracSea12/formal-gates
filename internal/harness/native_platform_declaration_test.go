package harness

import (
	"bytes"
	"maps"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"

	"formal-gates/internal/host"
	"formal-gates/internal/settings"
)

// registeredNativePlatforms names every platform with a native implementation,
// so a newly registered platform must state its expectations here.
func registeredNativePlatforms(t *testing.T) []string {
	t.Helper()
	names := []string{}
	for _, entry := range host.RegisteredAdapters() {
		if _, ok := entry.(nativeCapability); ok {
			names = append(names, entry.HostDescriptor().InstallName)
		}
	}
	return names
}

// platformInstall is an isolated user profile with one platform's CLI on PATH.
type platformInstall struct{ root, home, program string }

func newPlatformInstall(t *testing.T, command string) platformInstall {
	t.Helper()
	root := resolveNativePath(t.TempDir())
	install := platformInstall{root: root, home: filepath.Join(root, "home")}
	bin := filepath.Join(root, "bin")
	install.program = filepath.Join(bin, command)
	if runtime.GOOS == "windows" {
		install.program += ".exe"
	}
	for _, directory := range []string{install.home, bin} {
		if err := os.MkdirAll(directory, 0700); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(install.program, []byte("native program"), 0700); err != nil {
		t.Fatal(err)
	}
	for _, key := range []string{
		"CLAUDE_CONFIG_DIR", "CODEX_HOME", "CODEX_PERMISSION_PROFILE", "CURSOR_CONFIG_DIR", "XDG_CONFIG_HOME", "CURSOR_DATA_DIR",
		"NODE_COMPILE_CACHE", "AGENT_CLI_CREDENTIAL_STORE", "DSH_HOME", "CODEBUDDY_CONFIG_DIR", "WORKBUDDY_CONFIG_DIR", "ACC_PRODUCT_CONFIG_PATH",
		"FORMAL_GATES_ZCODE_SCRIPT", "ZCODE_DATA_BASE_DIR", zcodeBuiltinCatalogueEnv, zcodePersonalConfigEnv, zcodeCredentialHelperEnv,
	} {
		t.Setenv(key, "")
	}
	t.Setenv("PATH", bin)
	t.Setenv("PATHEXT", ".EXE")
	t.Setenv("HOME", install.home)
	t.Setenv("USERPROFILE", install.home)
	t.Setenv("ProgramFiles", filepath.Join(root, "programs"))
	t.Setenv("APPDATA", filepath.Join(install.home, "AppData", "Roaming"))
	t.Setenv("LOCALAPPDATA", filepath.Join(install.home, "AppData", "Local"))
	return install
}

// platformBinding is what one platform's paths resolve to: the environment
// besides the home variables, and the binding's own extra fields.
type platformBinding struct {
	environment map[string]any
	extra       map[string]any
}

// platformPaths gives one platform's command and its expected bindings: the
// default ones, those selected by its variables, and those under a chosen home.
type platformPaths struct {
	command     string
	variables   map[string]string
	defaults    func(install platformInstall) platformBinding
	environment func(install platformInstall) platformBinding
	configured  func(install platformInstall, home string) platformBinding
}

func (install platformInstall) at(parts ...string) string {
	return filepath.Join(append([]string{install.root}, parts...)...)
}

func cursorExpectedEnvironment(config, data, cache, store string) map[string]any {
	environment := map[string]any{"CURSOR_CONFIG_DIR": config, "CURSOR_DATA_DIR": data, "NODE_COMPILE_CACHE": cache, "AGENT_CLI_CREDENTIAL_STORE": store}
	if runtime.GOOS == "windows" {
		environment["APPDATA"] = resolveNativePath(os.Getenv("APPDATA"))
	}
	return environment
}

func cursorDefaultCache(home string) string {
	if runtime.GOOS == "darwin" {
		return filepath.Join(home, "Library", "Caches", "cursor-compile-cache")
	}
	return filepath.Join(home, ".cache", "cursor-compile-cache")
}

func zcodeExpectedBinding(data, catalogue, personal, credentials string) platformBinding {
	return platformBinding{
		environment: map[string]any{"ZCODE_DATA_BASE_DIR": data, zcodeBuiltinCatalogueEnv: catalogue, zcodePersonalConfigEnv: personal, zcodeCredentialHelperEnv: credentials},
		extra:       map[string]any{"cataloguePinned": false},
	}
}

var platformPathExpectations = map[string]platformPaths{
	"claude": {
		command:   "claude",
		variables: map[string]string{"CLAUDE_CONFIG_DIR": "selected"},
		defaults: func(platformInstall) platformBinding {
			return platformBinding{environment: map[string]any{"CLAUDE_CONFIG_DIR": ""}}
		},
		environment: func(install platformInstall) platformBinding {
			return platformBinding{environment: map[string]any{"CLAUDE_CONFIG_DIR": install.at("selected")}}
		},
		configured: func(platformInstall, string) platformBinding {
			return platformBinding{environment: map[string]any{"CLAUDE_CONFIG_DIR": ""}}
		},
	},
	"codex": {
		command:   "codex",
		variables: map[string]string{"CODEX_HOME": "selected"},
		defaults: func(install platformInstall) platformBinding {
			return platformBinding{environment: map[string]any{"CODEX_HOME": filepath.Join(install.home, ".codex")}}
		},
		environment: func(install platformInstall) platformBinding {
			return platformBinding{environment: map[string]any{"CODEX_HOME": install.at("selected")}}
		},
		configured: func(_ platformInstall, home string) platformBinding {
			return platformBinding{environment: map[string]any{"CODEX_HOME": filepath.Join(home, ".codex")}}
		},
	},
	"cursor": {
		command:   "cursor-agent",
		variables: map[string]string{"CURSOR_CONFIG_DIR": "config", "CURSOR_DATA_DIR": "data", "NODE_COMPILE_CACHE": "cache"},
		defaults: func(install platformInstall) platformBinding {
			root := filepath.Join(install.home, ".cursor")
			return platformBinding{environment: cursorExpectedEnvironment(root, root, cursorDefaultCache(install.home), "default")}
		},
		environment: func(install platformInstall) platformBinding {
			return platformBinding{environment: cursorExpectedEnvironment(install.at("config"), install.at("data"), install.at("cache"), "default")}
		},
		configured: func(_ platformInstall, home string) platformBinding {
			root := filepath.Join(home, ".cursor")
			return platformBinding{environment: cursorExpectedEnvironment(root, root, cursorDefaultCache(home), "default")}
		},
	},
	// Devin and DSH have no home field: the user's own home always applies.
	"devin": {
		command:     "devin",
		defaults:    func(platformInstall) platformBinding { return platformBinding{} },
		environment: func(platformInstall) platformBinding { return platformBinding{} },
	},
	"dsh": {
		command:   "dsh",
		variables: map[string]string{"DSH_HOME": "selected"},
		defaults: func(install platformInstall) platformBinding {
			return platformBinding{environment: map[string]any{"DSH_HOME": filepath.Join(install.home, ".dsh")}}
		},
		environment: func(install platformInstall) platformBinding {
			return platformBinding{environment: map[string]any{"DSH_HOME": install.at("selected")}}
		},
	},
	// WorkBuddy's own variable outranks a chosen home.
	"workbuddy": {
		command:   "codebuddy",
		variables: map[string]string{"CODEBUDDY_CONFIG_DIR": "selected"},
		defaults: func(install platformInstall) platformBinding {
			return platformBinding{environment: map[string]any{"CODEBUDDY_CONFIG_DIR": filepath.Join(install.home, ".codebuddy"), "WORKBUDDY_CONFIG_DIR": "", "ACC_PRODUCT_CONFIG_PATH": ""}}
		},
		environment: func(install platformInstall) platformBinding {
			return platformBinding{environment: map[string]any{"CODEBUDDY_CONFIG_DIR": install.at("selected"), "WORKBUDDY_CONFIG_DIR": "", "ACC_PRODUCT_CONFIG_PATH": ""}}
		},
		configured: func(install platformInstall, _ string) platformBinding {
			return platformBinding{environment: map[string]any{"CODEBUDDY_CONFIG_DIR": install.at("selected"), "WORKBUDDY_CONFIG_DIR": "", "ACC_PRODUCT_CONFIG_PATH": ""}}
		},
	},
	"zcode": {
		command:   "zcode",
		variables: map[string]string{"ZCODE_DATA_BASE_DIR": "data", zcodeBuiltinCatalogueEnv: "catalogue.json", zcodePersonalConfigEnv: "personal.json", zcodeCredentialHelperEnv: "credentials.json"},
		defaults: func(install platformInstall) platformBinding {
			return zcodeExpectedBinding(install.home, "", "", filepath.Join(install.home, ".zcode", "v2", "credentials.json"))
		},
		environment: func(install platformInstall) platformBinding {
			return zcodeExpectedBinding(install.at("data"), install.at("catalogue.json"), install.at("personal.json"), install.at("credentials.json"))
		},
		configured: func(install platformInstall, home string) platformBinding {
			return zcodeExpectedBinding(home, install.at("catalogue.json"), install.at("personal.json"), install.at("credentials.json"))
		},
	},
}

func TestEveryPlatformBindsItsConfiguredEnvironmentAndDefaultPaths(t *testing.T) {
	for _, provider := range registeredNativePlatforms(t) {
		expected, known := platformPathExpectations[provider]
		if !known {
			t.Errorf("%s states no expected paths", provider)
			continue
		}
		for _, selection := range []string{"default", "environment", "configured"} {
			t.Run(provider+"/"+selection, func(t *testing.T) {
				install := newPlatformInstall(t, expected.command)
				home, program := install.home, install.program
				native := map[string]string{}
				for name, field := range host.Configuration() {
					native[name] = field.Default
				}
				want := expected.defaults(install)
				if selection != "default" {
					for name, value := range expected.variables {
						t.Setenv(name, install.at(value))
					}
					want = expected.environment(install)
				}
				if selection == "configured" {
					program = filepath.Join(install.root, "chosen", filepath.Base(install.program))
					if err := os.MkdirAll(filepath.Dir(program), 0700); err != nil {
						t.Fatal(err)
					}
					if err := os.WriteFile(program, []byte("chosen program"), 0700); err != nil {
						t.Fatal(err)
					}
					native[provider+"Executable"] = program
					if expected.configured != nil {
						home = filepath.Join(install.root, "chosen-home")
						if err := os.MkdirAll(home, 0700); err != nil {
							t.Fatal(err)
						}
						native[provider+"Home"] = home
						want = expected.configured(install, home)
					}
				}
				frozen, err := settings.Freeze(provider, settings.Effective{Values: settings.Values{Native: native}})
				if err != nil {
					t.Fatal(err)
				}
				binding, err := NativeBinding(provider, frozen.Values)
				if err != nil {
					t.Fatal(err)
				}
				proof, err := fileProofOf(program)
				if err != nil {
					t.Fatal(err)
				}
				environment := map[string]any{"HOME": home}
				if runtime.GOOS == "windows" {
					environment["USERPROFILE"] = home
				}
				maps.Copy(environment, want.environment)
				full := map[string]any{"provider": provider, "launch": map[string]any{"executable": program}, "files": map[string]any{program: proof}, "environment": environment}
				maps.Copy(full, want.extra)
				if got, want := string(mustJSON(t, binding)), string(mustJSON(t, full)); got != want {
					t.Errorf("binding\n got %s\nwant %s", got, want)
				}
			})
		}
	}
}

// platformOptions lists the accepted and refused values of every option.
type platformOptions struct {
	accepted map[string][]string
	refused  map[string][]string
}

var platformOptionExpectations = map[string]platformOptions{
	"claude": {
		accepted: map[string][]string{"fast_mode": {"on", "off"}, "autoCompactWindow": {"auto", "100000", "1000000"}},
		refused:  map[string][]string{"fast_mode": {"", "true"}, "autoCompactWindow": {"", "99999", "1000001", "many"}},
	},
	"codex": {
		accepted: map[string][]string{"service_tier": {"fast", "any-native-tier"}, "model_context_window": {"262000", "0", "-1"}},
		refused:  map[string][]string{"service_tier": {""}, "model_context_window": {"", "large", "1.5", "9223372036854775808"}},
	},
	"cursor": {
		accepted: map[string][]string{"trust": {"true", "false"}, "force": {"true", "false"}},
		refused:  map[string][]string{"trust": {"", "yes"}, "force": {"", "1"}, "permission_mode": {"plan"}},
	},
	"devin": {
		accepted: map[string][]string{"permission_mode": {"accept-edits", "ask", "plan", "bypass"}},
		refused:  map[string][]string{"permission_mode": {"", "dangerous"}, "force": {"true"}},
	},
	"dsh": {refused: map[string][]string{"permission_mode": {"plan"}}},
	"workbuddy": {
		accepted: map[string][]string{
			"permission_mode": {"default", "acceptEdits", "bypassPermissions", "plan", "dontAsk", "auto"},
			"context_window":  {"1", "9007199254740991"}, "autoCompactWindow": {"1", "9007199254740991"},
		},
		refused: map[string][]string{
			"permission_mode": {"", "yolo"},
			"context_window":  {"", "0", "-1", "1.5", "9007199254740992"}, "autoCompactWindow": {"0", "auto"}, "contextWindow": {"123"},
		},
	},
	"zcode": {
		accepted: map[string][]string{"permission_mode": {"build", "edit", "plan", "yolo", "guarded"}},
		refused:  map[string][]string{"permission_mode": {"", "auto"}, "force": {"true"}},
	},
}

func TestEveryPlatformAcceptsOnlyItsNativeOptions(t *testing.T) {
	for _, provider := range registeredNativePlatforms(t) {
		expected, known := platformOptionExpectations[provider]
		if !known {
			t.Errorf("%s states no expected options", provider)
			continue
		}
		t.Run(provider, func(t *testing.T) {
			implementation := registeredNativeImplementation(t, provider)
			check := func(options map[string]any) error {
				return implementation.checkOptions(map[string]any{"provider": provider, "options": options})
			}
			if err := check(nil); err != nil {
				t.Error("a request without options was refused", err)
			}
			for name, values := range expected.accepted {
				for _, value := range values {
					if err := check(map[string]any{name: value}); err != nil {
						t.Errorf("%s=%q was refused: %v", name, value, err)
					}
				}
			}
			for name, values := range expected.refused {
				for _, value := range values {
					if err := check(map[string]any{name: value}); err == nil {
						t.Errorf("%s=%q was accepted", name, value)
					}
				}
				if err := check(map[string]any{name: true}); err == nil {
					t.Errorf("%s accepted a value that is not text", name)
				}
			}
			if err := check(map[string]any{"unadvertised": "value"}); err == nil {
				t.Error("an unknown option was accepted")
			}
		})
	}
}

// Installed hooks call these commands, so names, argument counts, exit codes
// and refusal texts are fixed.
func TestPlatformCommandsRefuseOtherArgumentCounts(t *testing.T) {
	for _, command := range []struct {
		name    string
		counts  []int
		refusal string
	}{
		{"codex-hook-client", []int{0, 2}, "Codex hook maintenance requires its original evidence directory"},
		{"codex-hook-target", []int{0, 2}, "Codex hook maintenance requires its original evidence directory"},
		{"codex-tool-permission", []int{0, 2}, "harness codex-tool-permission requires the original job directory"},
		{"codex-parent-permission", []int{1, 2}, "unknown native command"},
		{"cursor-tool-permission", []int{0, 2}, "harness cursor-tool-permission requires the original job directory"},
		{"devin-tool-permission", []int{0, 1, 3}, "harness devin-tool-permission requires the original job directory and invocation endpoint"},
		{"native-tools", []int{0, 2}, "harness native-tools requires the original job directory"},
		{"supervise", []int{0}, "harness supervise requires a job directory"},
		{"native", []int{0}, "harness native requires a job directory"},
		{"invented-tool-permission", []int{0, 1}, "unknown native command"},
	} {
		for _, count := range command.counts {
			var out, errout bytes.Buffer
			args := append([]string{command.name}, slices.Repeat([]string{"value"}, count)...)
			code := RunCommand(args, strings.NewReader("{}"), &out, &errout, ExecutionServices{})
			if code != 2 || out.Len() != 0 || strings.TrimSpace(errout.String()) != command.refusal {
				t.Errorf("%v = %d %q %q", args, code, out.String(), errout.String())
			}
		}
	}
}
