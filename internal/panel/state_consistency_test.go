package panel

import (
	"reflect"
	"strings"
	"testing"

	"formal-gates/internal/engine/testkit"
	"formal-gates/internal/host"
	"formal-gates/internal/settings"
)

func TestPanelSaveComparesLockedNodesToLibraryValue(t *testing.T) {
	if testkit.RunNativePackageTest(t) {
		return
	}
	backend, _, run := panelReviewFixture(t, "PASS", "P3")
	const locked = "product-review"
	if node := nodeState(run.NodeStates, locked); !node.Completed || node.Editable {
		t.Fatal("fixture must have a completed product review", node)
	}
	original := run.Configuration.Configuration.RoundLimit(locked)
	_, err := settings.EditConfiguration(backend.Root, backend.Home, "project", "工作", nil, func(configuration *settings.Configuration) error {
		configuration.RoundLimits = map[string]int{locked: original + 1}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	state, err := backend.State()
	if err != nil {
		t.Fatal(err)
	}
	var candidate settings.Configuration
	for _, option := range state.Configurations {
		if option.Name == "工作" {
			candidate = settings.CloneConfiguration(option.Configuration)
		}
	}
	if candidate.RoundLimit(locked) != original+1 {
		t.Fatal("panel did not read the current library")
	}
	reverted := settings.CloneConfiguration(candidate)
	reverted.RoundLimits[locked] = original
	if _, err := backend.Save("project", "工作", reverted, true, state.Revisions); err == nil || !strings.Contains(err.Error(), "changes product-review, which is already completed") {
		t.Fatalf("the locked node was compared with the run instead of the library: %v", err)
	}
	candidate.Execution = map[string]settings.ExecutionChoice{"gate": {Provider: host.Claude, Model: "next-gate"}}
	if _, err := backend.Save("project", "工作", candidate, true, state.Revisions); err != nil {
		t.Fatalf("changing only the editable gate rejected the unchanged locked library value: %v", err)
	}
}

func TestPanelStateRevisionsDescribePublishedValuesDuringEdits(t *testing.T) {
	if testkit.RunNativePackageTest(t) {
		return
	}
	home := panelHome(t)
	root := t.TempDir()
	configuration := settings.DefaultConfiguration()
	if _, err := settings.WriteConfiguration(root, home, "project", "work", configuration, false, nil); err != nil {
		t.Fatal(err)
	}
	backend := Backend{Application: testDependencies(), Root: root, Home: home}
	stop := make(chan struct{})
	finished := make(chan error, 1)
	go func() {
		for index := 0; ; index++ {
			select {
			case <-stop:
				finished <- nil
				return
			default:
			}
			configuration.Execution = map[string]settings.ExecutionChoice{
				"gate": {Provider: "zcode", Model: "first"},
			}
			if index%2 != 0 {
				configuration.Execution["gate"] = settings.ExecutionChoice{Provider: "zcode", Model: "second"}
			}
			if _, err := settings.WriteConfiguration(root, home, "project", "work", configuration, true, nil); err != nil {
				finished <- err
				return
			}
		}
	}()
	defer func() {
		close(stop)
		if err := <-finished; err != nil {
			t.Error(err)
		}
	}()
	for index := 0; index < 500; index++ {
		state, err := backend.State()
		if err != nil {
			t.Fatal(err)
		}
		if !reflect.DeepEqual(state.Revisions, state.Effective.Revisions) {
			t.Fatalf("published revisions do not describe the published configuration bytes: values=%v revisions=%v", state.Effective.Revisions, state.Revisions)
		}
	}
}
