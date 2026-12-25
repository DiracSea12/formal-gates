package app

import (
	"encoding/json"
	"os"
	"slices"
	"testing"

	"formal-gates/internal/engine/workflow"
	"formal-gates/internal/settings"
)

func runJSON(t *testing.T, run Run) string {
	t.Helper()
	data, err := json.MarshalIndent(run, "", " ")
	if err != nil {
		t.Fatal(err)
	}
	return string(data)
}

// requireFinishedRunsStandAlone reads finished runs before and after the user
// changes and deletes their bound configuration, and requires the same view.
func requireFinishedRunsStandAlone(t *testing.T, root string, runs ...*Application) {
	t.Helper()
	home, err := os.UserHomeDir()
	if err != nil {
		t.Fatal(err)
	}
	show := func(f *Application) Run {
		t.Helper()
		run, err := f.Show()
		if err != nil {
			t.Fatal(err)
		}
		return run
	}
	name := show(runs[0]).Configuration.Name
	before := make([]string, len(runs))
	for i, f := range runs {
		before[i] = runJSON(t, show(f))
	}
	require := func(change string) {
		t.Helper()
		for i, f := range runs {
			if after := runJSON(t, show(f)); after != before[i] {
				t.Errorf("%s changed the finished run %s:\n%s\nwas\n%s", change, f.runID, after, before[i])
			}
		}
	}
	if _, err := settings.EditConfiguration(root, home, "project", name, nil, func(configuration *settings.Configuration) error {
		for _, node := range []string{"product-review", "start-readiness", "gate"} {
			configuration.SetFlowNodeEnabled(node, false)
		}
		configuration.QAModes = nil
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	require("disabling nodes")
	if _, err := settings.UseConfiguration(root, home, "project", settings.DefaultConfigurationName, nil); err != nil {
		t.Fatal(err)
	}
	if _, err := settings.DeleteConfiguration(root, home, "project", name, func() (map[string][]string, error) {
		return testDependencies().BoundConfigurations(root)
	}, nil); err != nil {
		t.Fatal(err)
	}
	if library, _, err := settings.LoadConfigurations(root, home); err != nil || library.ConfigurationName == name {
		t.Fatal("the bound configuration was not deleted", library.ConfigurationName, err)
	}
	require("deleting the configuration")
}

// A terminated run reports only the nodes whose work was really done, in the
// drive that ends it and in every later view.
func TestTerminatedRunLeavesUndoneNodesIncomplete(t *testing.T) {
	requireEndToEnd(t)
	for name, test := range map[string]struct {
		advance   func(*testing.T, *validationDriver)
		completed []string
	}{
		"before any work": {func(*testing.T, *validationDriver) {}, nil},
		"after the reviews": {func(t *testing.T, d *validationDriver) {
			passPreDevelopmentReviews(t, d, commandPlan())
		}, []string{"product-review", "start-readiness"}},
	} {
		t.Run(name, func(t *testing.T) {
			root := t.TempDir()
			d := startValidationDriverAtVCS(t, root, fixtureProvider, nil, snapshotRepoCommits(t, root)[0], nil)
			test.advance(t, d)
			abortRun(t, d)
			d.drive()
			if d.run.Status != "ABORTED" {
				t.Fatal("the run did not end", d.run.Status)
			}
			var completed []string
			for _, node := range d.run.NodeStates {
				if node.Completed {
					completed = append(completed, node.Node)
				}
				if node.Owed || node.Dispatchable || node.Waiting || node.Running {
					t.Errorf("the ended run still expects work: %+v", node)
				}
			}
			if !slices.Equal(completed, test.completed) {
				t.Errorf("completed nodes = %v, want %v", completed, test.completed)
			}
			d.reopen()
			shown, err := d.f.Show()
			if err != nil || !slices.Equal(shown.NodeStates, d.run.NodeStates) {
				t.Error("the later view differs from the drive that ended the run", shown.NodeStates, d.run.NodeStates, err)
			}
			requireFinishedRunsStandAlone(t, root, d.f)
		})
	}
}

func requireEnabledNodesCompleted(t *testing.T, states []workflow.ExecutionNodeState) {
	t.Helper()
	if len(states) == 0 {
		t.Fatal("the delivered run has no node states")
	}
	for _, node := range states {
		if node.Enabled != node.Completed || node.Owed || node.Waiting || node.Running {
			t.Errorf("a delivered run keeps open work: %+v", node)
		}
	}
}
