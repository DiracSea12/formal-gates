package app

import (
	"path/filepath"
	"sort"

	"formal-gates/internal/engine/workflow"
	"formal-gates/internal/prompts"
)

// controlRun carries an actual query owner and its read-only projection.
type controlRun struct {
	owner *Application
	run   Run
}

func (f *Application) acquireControlReadWindow() (func(), error) {
	gateUnlock, err := prompts.ReadLockPackageGate(f.admission.Target)
	if err != nil {
		return nil, err
	}
	unlock, err := f.acquireControlNativeWindow()
	if err != nil {
		gateUnlock()
		return nil, err
	}
	return func() { unlock(); gateUnlock() }, nil
}

func (f *Application) acquireControlNativeWindow() (func(), error) {
	request, err := f.request()
	if err != nil {
		return nil, err
	}
	if request.MasterRunID == "" {
		return f.acquireNativeWindow()
	}
	master, _, err := f.openRelated(request.MasterRunID)
	if err != nil {
		return nil, err
	}
	parentUnlock, err := master.acquireNativeWindow()
	if err != nil {
		return nil, err
	}
	childUnlock, err := f.acquireNativeWindow()
	if err != nil {
		parentUnlock()
		return nil, err
	}
	return func() { childUnlock(); parentUnlock() }, nil
}

func (f *Application) controlRunsFrom(run Run, display bool) ([]controlRun, error) {
	runs := []controlRun{{owner: f, run: run}}
	if !display && run.terminal() || run.Status == "SLICE_READY" {
		return runs, nil
	}
	ids := make([]string, 0, len(run.SliceChildren))
	for _, id := range run.SliceChildren {
		ids = append(ids, id)
	}
	sort.Strings(ids)
	for _, id := range ids {
		established, err := runDirectoryEstablished(filepath.Join(f.root, EngineNamespace, id))
		if err != nil {
			return nil, err
		}
		if !established {
			continue
		}
		child, _, err := f.openRelated(id)
		if err != nil {
			return nil, err
		}
		current, err := child.projectOrSummary(nil)
		if err != nil {
			return nil, err
		}
		runs = append(runs, controlRun{owner: child, run: current})
	}
	return runs, nil
}

// ControlRuns presents the caller and established current children in Ask order.
func (f *Application) ControlRuns() ([]Run, error) {
	return f.readControlRuns(true)
}

// ControlRunStates supplies the same Ask order for controls and routing.
func (f *Application) ControlRunStates() ([]Run, error) {
	return f.readControlRuns(false)
}

func (f *Application) readControlRuns(display bool) ([]Run, error) {
	run, retired, err := f.RetiredTerminal()
	if err != nil {
		return nil, err
	}
	if !retired {
		unlock, err := f.acquireControlReadWindow()
		if err != nil {
			return nil, err
		}
		defer unlock()
		run, err = f.projectOrSummary(nil)
		if err != nil {
			return nil, err
		}
	}
	current, err := f.controlRunsFrom(run, display)
	if err != nil {
		return nil, err
	}
	runs := make([]Run, len(current))
	for i, item := range current {
		runs[i] = item.run
	}
	return runs, nil
}

// PrepareCurrentControl selects only an existing Ask by its displayed number.
// The original target, request, token and semantic assembly own the candidate.
func (f *Application) PrepareCurrentControl(input ControlInput) (ControlCandidate, error) {
	return f.prepareControlSelection(input, true)
}

func (f *Application) prepareControlSelection(input ControlInput, includeChildren bool) (ControlCandidate, error) {
	if input.Node != 0 && input.Request == "" {
		input.Request = workflow.ControlContinueNode
	}
	unlock, err := f.acquireControlReadWindow()
	if err != nil {
		return ControlCandidate{}, err
	}
	defer unlock()
	run, err := f.projectOrSummary(nil)
	if err != nil {
		return ControlCandidate{}, err
	}
	if !includeChildren {
		return f.prepareControl(input, run)
	}
	current, err := f.controlRunsFrom(run, false)
	if err != nil {
		return ControlCandidate{}, err
	}
	if input.Request == workflow.ControlContinueNode {
		remaining := input.Node
		for _, item := range current {
			if remaining > 0 && remaining <= len(item.run.BusinessNodes) {
				local := input
				local.Node = remaining
				candidate, err := item.owner.prepareControl(local, item.run)
				candidate.Input = input
				return candidate, err
			}
			remaining -= len(item.run.BusinessNodes)
		}
		return ControlCandidate{}, controlPositionError("业务节点", input.Node, input.Node-remaining)
	}
	if input.Request != "" && (input.Request != workflow.ControlRequestRequirementChange || input.Requirement == nil || input.Ask == 0) {
		return f.prepareControl(input, current[0].run)
	}
	remaining := input.Ask
	for _, item := range current {
		if remaining > 0 && remaining <= len(item.run.PendingAsks) {
			local := input
			local.Ask = remaining
			candidate, err := item.owner.prepareControl(local, item.run)
			candidate.Input = input
			return candidate, err
		}
		remaining -= len(item.run.PendingAsks)
	}
	return ControlCandidate{}, controlPositionError("Ask", input.Ask, input.Ask-remaining)
}
