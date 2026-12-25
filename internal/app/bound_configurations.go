package app

import (
	"os"
	"path/filepath"

	"formal-gates/internal/engine/workflow"
)

// BoundConfigurations maps each configuration name to the unfinished runs
// bound to it. A slice child counts under its master run; runs the engine
// cannot open are not counted.
func (dependencies Dependencies) BoundConfigurations(root string) (map[string][]string, error) {
	bindings, _, err := dependencies.boundConfigurationRuns(root)
	if err != nil {
		return nil, err
	}
	bound := map[string][]string{}
	for name, runs := range bindings {
		bound[name] = runs.masters
	}
	return bound, nil
}

type configurationBindings struct {
	masters  []string
	children map[string][]string
}

func (dependencies Dependencies) boundConfigurationRuns(root string) (map[string]*configurationBindings, map[string]*Application, error) {
	bindings := map[string]*configurationBindings{}
	owners := map[string]*Application{}
	entries, err := os.ReadDir(filepath.Join(root, EngineNamespace))
	if os.IsNotExist(err) {
		return bindings, owners, nil
	}
	if err != nil {
		return nil, nil, err
	}
	for _, entry := range entries {
		if !entry.IsDir() {
			continue
		}
		f, snapshot, err := dependencies.open(root, entry.Name(), dependencies.ResolveInstallation)
		if err != nil {
			continue
		}
		owners[f.runID] = f
		state := snapshot.State
		if state == nil || state.Phase == workflow.PhaseTerminal {
			continue
		}
		master := f.runID
		if state.SliceChild != nil {
			master = state.SliceChild.MasterRunID
		}
		name := state.ConfigurationName()
		runs := bindings[name]
		if runs == nil {
			runs = &configurationBindings{children: map[string][]string{}}
			bindings[name] = runs
		}
		children, seen := runs.children[master]
		if !seen {
			runs.masters = append(runs.masters, master)
		}
		if state.SliceChild != nil {
			children = append(children, f.runID)
		}
		runs.children[master] = children
	}
	return bindings, owners, nil
}
