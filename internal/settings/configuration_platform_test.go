package settings

import (
	"encoding/json"
	"formal-gates/internal/host"
	"os"
	"testing"
)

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
