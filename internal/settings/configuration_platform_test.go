package settings

import (
	"bytes"
	"encoding/json"
	"os"
	"reflect"
	"testing"

	"formal-gates/internal/host"
)

func TestBuiltinConfigurationEditAndRejectedOverwritePreserveOverlays(t *testing.T) {
	root, home := t.TempDir(), t.TempDir()
	if _, err := EditConfiguration(root, home, "user", FullConfigurationName, nil, func(value *Configuration) error {
		value.SetQAMode("blackbox", false)
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := UseConfiguration(root, home, "project", FullConfigurationName, nil); err != nil {
		t.Fatal(err)
	}
	effective, err := Load(root, home)
	if err != nil || effective.ConfigurationSource != overlayPaths(root, home)[0] || effective.Configuration.QAModeEnabled("blackbox") || !effective.Configuration.QAModeEnabled("whitebox") {
		t.Fatalf("edited builtin = %+v %v", effective, err)
	}
	beforeUser, _ := os.ReadFile(overlayPaths(root, home)[0])
	beforeProject, _ := os.ReadFile(overlayPaths(root, home)[1])
	for reason, reject := range map[string]func() error{
		"unknown platform": func() error {
			_, err := WriteConfiguration(root, home, "project", FullConfigurationName, Configuration{Execution: map[string]ExecutionChoice{"development": {Provider: "unknown-platform"}}}, true, nil)
			return err
		},
		"invalid candidate": func() error {
			_, err := WriteConfiguration(root, home, "project", FullConfigurationName, Configuration{RoundLimits: map[string]int{"repair": 0}}, true, nil)
			return err
		},
		"stale revision": func() error {
			_, err := WriteConfiguration(root, home, "project", FullConfigurationName, DefaultConfiguration(), true, map[string]string{"user": "stale"})
			return err
		},
		"delete builtin override": func() error {
			_, err := DeleteConfiguration(root, home, "user", FullConfigurationName, configurationBindings(nil), nil)
			return err
		},
		"rename builtin override": func() error {
			_, err := RenameConfiguration(root, home, "user", FullConfigurationName, "renamed", configurationBindings(nil), nil)
			return err
		},
	} {
		if err := reject(); err == nil {
			t.Fatalf("%s accepted", reason)
		}
		afterUser, _ := os.ReadFile(overlayPaths(root, home)[0])
		afterProject, _ := os.ReadFile(overlayPaths(root, home)[1])
		if !bytes.Equal(beforeUser, afterUser) || !bytes.Equal(beforeProject, afterProject) {
			t.Fatalf("%s changed overlay bytes", reason)
		}
	}
	if _, err := WriteConfiguration(root, home, "project", FullConfigurationName, DefaultConfiguration(), true, effective.Revisions); err != nil {
		t.Fatal(err)
	}
	afterUser, _ := os.ReadFile(overlayPaths(root, home)[0])
	afterProject, _ := os.ReadFile(overlayPaths(root, home)[1])
	if bytes.Equal(beforeProject, afterProject) || !bytes.Equal(beforeUser, afterUser) {
		t.Fatal("project override did not change exactly its selected overlay")
	}
	if _, err := WriteConfiguration(root, home, "project", FullConfigurationName, Configuration{QAModes: []string{"blackbox"}}, true, effective.Revisions); err == nil {
		t.Fatal("reused stale revisions overwrote the project value")
	}
	current, err := Load(root, home)
	if err != nil || len(current.Configuration.QAModes) != 0 || current.ConfigurationName != FullConfigurationName {
		t.Fatalf("rejected replay changed selected value = %+v %v", current, err)
	}
}

func TestConfigurationPlatformAliasesStoreCanonicalIdentity(t *testing.T) {
	for _, platform := range host.All() {
		if !platform.Installable {
			continue
		}
		for _, alias := range platform.Aliases {
			t.Run(alias, func(t *testing.T) {
				root, home := t.TempDir(), t.TempDir()
				draft := Configuration{Execution: map[string]ExecutionChoice{"product-review": {Provider: alias, Model: "native-model", Options: map[string]string{"speed": "native-speed"}}}}
				if _, err := WriteConfiguration(root, home, "project", "selected", draft, false, nil); err != nil {
					t.Fatal(err)
				}
				if draft.Execution["product-review"].Provider != alias {
					t.Fatal("saving mutated the caller's draft")
				}
				data, err := os.ReadFile(overlayPaths(root, home)[1])
				if err != nil {
					t.Fatal(err)
				}
				var stored struct{ Configurations map[string]Configuration }
				if err := json.Unmarshal(data, &stored); err != nil {
					t.Fatal(err)
				}
				if got := stored.Configurations["selected"].Execution["product-review"]; got.Provider != platform.ID || got.Model != "native-model" || got.Options["speed"] != "native-speed" {
					t.Fatalf("stored choice = %+v", got)
				}
				_, options, err := LoadConfigurations(root, home)
				if err != nil {
					t.Fatal(err)
				}
				selected, err := SelectConfiguration(options, "selected")
				if err != nil || selected.Configuration.EffectiveExecutionChoice("product-review", ExecutionChoice{Provider: host.Codex}).Provider != platform.ID {
					t.Fatalf("reopened execution identity = %+v %v", selected, err)
				}
			})
		}
	}
}

func TestConfigurationFilePlatformAliasesResolveAtLoad(t *testing.T) {
	root, home := t.TempDir(), t.TempDir()
	putConfig(t, overlayPaths(root, home)[1], `{"configuration":"selected","configurations":{"selected":{"execution":{"product-review":{"provider":"dsh"},"start-readiness":{"provider":"claude"}}}}}`)
	effective, err := Load(root, home)
	if err != nil || effective.Configuration.Execution["product-review"].Provider != host.DeepSeek || effective.Configuration.Execution["start-readiness"].Provider != host.Claude {
		t.Fatalf("loaded choices = %+v %v", effective.Configuration.Execution, err)
	}
}

func TestBuiltinConfigurationOverwriteUsesOverlayPrecedence(t *testing.T) {
	for _, name := range []string{DefaultConfigurationName, FullConfigurationName} {
		t.Run(name, func(t *testing.T) {
			root, home := t.TempDir(), t.TempDir()
			user := Configuration{QAModes: []string{"blackbox"}}
			project := Configuration{QAModes: []string{"whitebox"}, RoundLimits: map[string]int{"repair": 5}}
			if _, err := WriteConfiguration(root, home, "user", name, user, true, nil); err != nil {
				t.Fatal(err)
			}
			if _, err := UseConfiguration(root, home, "project", name, nil); err != nil {
				t.Fatal(err)
			}
			if _, err := WriteConfiguration(root, home, "project", name, project, true, nil); err != nil {
				t.Fatal(err)
			}
			effective, err := Load(root, home)
			if err != nil || effective.ConfigurationName != name || effective.ConfigurationSource != overlayPaths(root, home)[1] || !effective.Configuration.QAModeEnabled("whitebox") || effective.Configuration.QAModeEnabled("blackbox") || effective.Configuration.RoundLimit("repair") != 5 {
				t.Fatalf("project override = %+v %v", effective, err)
			}
			if _, err := EditConfiguration(root, home, "project", name, nil, func(value *Configuration) error { value.RoundLimits["repair"] = 6; return nil }); err != nil {
				t.Fatal(err)
			}
			effective, err = Load(root, home)
			if err != nil || effective.ConfigurationName != name || effective.Configuration.RoundLimit("repair") != 6 {
				t.Fatalf("bound-name reload = %+v %v", effective, err)
			}
			if err := os.Remove(overlayPaths(root, home)[1]); err != nil {
				t.Fatal(err)
			}
			_, options, err := LoadConfigurations(root, home)
			selected, selectErr := SelectConfiguration(options, name)
			if err != nil || selectErr != nil || selected.Source != overlayPaths(root, home)[0] || !selected.Configuration.QAModeEnabled("blackbox") {
				t.Fatalf("user fallback = %+v %v %v", selected, err, selectErr)
			}
			if err := os.Remove(overlayPaths(root, home)[0]); err != nil {
				t.Fatal(err)
			}
			_, options, err = LoadConfigurations(root, home)
			selected, selectErr = SelectConfiguration(options, name)
			if err != nil || selectErr != nil || selected.Source != "default" || !reflect.DeepEqual(selected.Configuration, builtinConfigurations[name]) {
				t.Fatalf("builtin fallback = %+v %v %v", selected, err, selectErr)
			}
		})
	}
}
