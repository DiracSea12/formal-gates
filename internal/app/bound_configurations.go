package app

import "formal-gates/internal/engine/workflow"

// BoundConfigurations maps each configuration name to the unfinished runs
// bound to it.
func (dependencies Dependencies) BoundConfigurations(root string) (map[string][]string, error) {
	runs, err := dependencies.ProjectRuns(root)
	if err != nil {
		return nil, err
	}
	return ConfigurationBindings(runs), nil
}

// ConfigurationBindings maps each configuration name to the unfinished runs
// bound to it. A slice child counts under its master run; runs the engine
// cannot open are not counted.
func ConfigurationBindings(runs []ProjectRun) map[string][]string {
	bound := map[string][]string{}
	for name, bindings := range configurationRuns(runs) {
		bound[name] = bindings.masters
	}
	return bound
}

type configurationBindings struct {
	masters  []string
	children map[string][]string
}

func configurationRuns(runs []ProjectRun) map[string]*configurationBindings {
	bindings := map[string]*configurationBindings{}
	for _, run := range runs {
		state := run.state
		if state == nil || state.Phase == workflow.PhaseTerminal {
			continue
		}
		master := run.RunID
		if state.SliceChild != nil {
			master = state.SliceChild.MasterRunID
		}
		name := state.ConfigurationName()
		bound := bindings[name]
		if bound == nil {
			bound = &configurationBindings{children: map[string][]string{}}
			bindings[name] = bound
		}
		children, seen := bound.children[master]
		if !seen {
			bound.masters = append(bound.masters, master)
		}
		if state.SliceChild != nil {
			children = append(children, run.RunID)
		}
		bound.children[master] = children
	}
	return bindings
}
