package panel

import (
	"slices"
	"testing"

	"formal-gates/internal/app"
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
	server, _ := startDomServer(t, Backend{Application: testDependencies(), Root: root, Home: home}, make(chan struct{}, 4))
	window, err := server.NewWindow(root, "", "", "")
	if err != nil {
		t.Fatal(err)
	}
	keepDomWindowAlive(t, server, window.ID)
	dump := cdpDOM(t, browser, window.URL+"&probe=configidentity", 1440, 900)
	domResults(t, dump)
	state, err := (Backend{Application: testDependencies(), Root: root, Home: home}).State()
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

func TestPanelDOMBoundConfigurationKeepsIdentity(t *testing.T) {
	if testkit.RunLimitedNativePackageTest(t, browserSlots) {
		return
	}
	browser := panelBrowser(t)
	for _, mode := range []string{"run", "intake"} {
		t.Run(mode, func(t *testing.T) {
			home := panelHome(t)
			var root, candidate, runID string
			if mode == "run" {
				var run app.Run
				root, _, run = panelRun(t, home)
				runID = run.RunID
			} else {
				root = t.TempDir()
				candidate = intakeFixture(t, root)
			}
			server, _ := startDomServer(t, Backend{Application: testDependencies(), Root: root, Home: home}, make(chan struct{}, 4))
			window, err := server.NewWindow(root, candidate, runID, "")
			if err != nil {
				t.Fatal(err)
			}
			keepDomWindowAlive(t, server, window.ID)
			domResults(t, cdpDOM(t, browser, window.URL+"&probe=boundidentity", 1440, 900))
		})
	}
}

func TestPanelDOMConfigurationSemantics(t *testing.T) {
	if testkit.RunLimitedNativePackageTest(t, browserSlots) {
		return
	}
	home, root := panelHome(t), t.TempDir()
	server, _ := startDomServer(t, Backend{Application: testDependencies(), Root: root, Home: home}, make(chan struct{}, 4))
	window, err := server.NewWindow(root, "", "", "")
	if err != nil {
		t.Fatal(err)
	}
	keepDomWindowAlive(t, server, window.ID)
	domResults(t, cdpDOM(t, panelBrowser(t), window.URL+"&probe=semantics", 1440, 900))
}
