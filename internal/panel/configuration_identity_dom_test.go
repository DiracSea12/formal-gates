package panel

import (
	"slices"
	"testing"

	"formal-gates/internal/engine/testkit"
	"formal-gates/internal/settings"
)

func TestPanelDOMConfigurationRecognitionAndBuiltinSave(t *testing.T) {
	if testkit.RunLimitedNativePackageTest(t, browserSlots) {
		return
	}
	browser := panelBrowser(t)
	home, root := panelHome(t), t.TempDir()
	configuration := settings.Configuration{
		QAModes:       []string{"blackbox", "whitebox"},
		FlowSelection: &settings.FlowSelection{Disabled: []string{"repair"}},
		RoundLimits:   map[string]int{"product-review": 5},
	}
	if _, err := settings.WriteConfiguration(root, home, "project", "审查五轮", configuration, false, nil); err != nil {
		t.Fatal(err)
	}
	server, _ := startDomServer(t, Backend{Root: root, Home: home}, make(chan struct{}, 4))
	window, err := server.NewWindow(root, "", "", "")
	if err != nil {
		t.Fatal(err)
	}
	keepDomWindowAlive(t, server, window.ID)
	dump := cdpDOM(t, browser, window.URL+"&probe=configidentity", 1440, 900)
	domResults(t, dump)
	state, err := (Backend{Root: root, Home: home}).State()
	if err != nil {
		t.Fatal(err)
	}
	if state.Active != settings.DefaultConfigurationName || len(state.Runs) != 0 {
		t.Fatalf("recognition changed activation or started a run: %+v", state)
	}
	for _, option := range state.Configurations {
		if option.Name == settings.DefaultConfigurationName {
			if !option.Builtin || option.Scope != "project" || option.Source == "default" || !option.Configuration.QAModeEnabled("blackbox") || !option.Configuration.QAModeEnabled("whitebox") || option.Configuration.FlowSelection == nil || !slices.Equal(option.Configuration.FlowSelection.Disabled, []string{"repair"}) || option.Configuration.RoundLimit("product-review") != 4 {
				t.Fatalf("builtin override did not persist the complete draft: %+v", option)
			}
			return
		}
	}
	t.Fatal("saved builtin missing from settings library")
}
