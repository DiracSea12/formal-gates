package runstate

import (
	"errors"
	"fmt"
	"io/fs"

	"formal-gates/internal/commandline"
	"formal-gates/internal/engine/persistence"
	"formal-gates/internal/engine/workflow"
	"formal-gates/internal/settings"
)

// Sources reads application-owned configuration, parent state and worker inputs.
type Sources struct {
	Configuration func(string) (settings.Configuration, error)
	RouteGates    func() ([]string, error)
	Parent        func(string) (workflow.Snapshot, error)
	WorkerInput   func(workflow.WorkerMaterial) (workflow.WorkerInput, error)
}

func (r *Control) ControllerState(state *workflow.State) (*workflow.State, error) {
	id := state.ControllerParent()
	if id == "" {
		return state.ControllerState(nil), nil
	}
	if r.sources.Parent == nil {
		return nil, fmt.Errorf("parent snapshot reader is not configured for run %q", id)
	}
	parent, err := r.sources.Parent(id)
	if err != nil {
		return nil, err
	}
	return state.ControllerState(parent.State), nil
}

func (r *Control) values(input Observation) workflow.Observation {
	values := input.values()
	values.Control.Sources = workflow.ControlSources{
		Configuration: r.sources.Configuration != nil,
		RouteGates:    r.sources.RouteGates != nil,
		Parent:        r.sources.Parent != nil,
	}
	return values
}

func (r *Control) collect(request workflow.FactRequest, values *workflow.Observation) error {
	switch request.Kind {
	case workflow.BoundConfigurationFact:
		value, err := r.sources.Configuration(request.Key)
		values.Control.Configuration = &workflow.ConfigurationRead{Name: request.Key, Value: value, Err: err}
	case workflow.RouteGatesFact:
		gates, err := r.sources.RouteGates()
		values.Control.RouteGates = &workflow.RouteGatesRead{Gates: gates, Err: err}
	case workflow.ParentSnapshotFact:
		if r.sources.Parent == nil {
			return fmt.Errorf("parent snapshot reader is not configured for run %q", request.Key)
		}
		parent, err := r.sources.Parent(request.Key)
		values.Control.Parent = &workflow.ParentRead{RunID: request.Key, Snapshot: parent, Err: err}
	case workflow.ExecutableFact:
		if values.Executables == nil {
			values.Executables = make(map[string]error)
		}
		for _, program := range request.Programs {
			values.Executables[program] = commandline.ValidateExecutable(program)
		}
	case workflow.WorkerInputFact:
		if r.sources.WorkerInput == nil {
			return fmt.Errorf("original worker input reader is not configured for %s", request.Material.ActionID)
		}
		input, err := r.sources.WorkerInput(request.Material)
		if err != nil {
			return fmt.Errorf("read original worker input for %s: %w", request.Material.ActionID, err)
		}
		if values.WorkerInputs == nil {
			values.WorkerInputs = make(map[workflow.WorkerMaterial]workflow.WorkerInput)
		}
		values.WorkerInputs[request.Material] = input
	default:
		return fmt.Errorf("unknown workflow observation %v", request)
	}
	return nil
}

func (r *Control) original() (persistence.Snapshot, error) {
	stored, err := r.store.Load()
	if errors.Is(err, fs.ErrNotExist) {
		return persistence.Snapshot{}, nil
	}
	if err != nil {
		return persistence.Snapshot{}, err
	}
	return *stored, nil
}

func (r *Control) decode(stored persistence.Snapshot) (workflow.Snapshot, error) {
	if stored.Content == nil {
		return workflow.Snapshot{}, nil
	}
	state, err := r.rules.DecodeState(stored.Content)
	return r.rules.Snapshot(stored.Revision, state), err
}

// evaluate collects facts requested by the operation. A changed private
// candidate is discarded; retries use the same validated original and samples.
func (r *Control) evaluate(rules *workflow.Engine, snapshot workflow.Snapshot, content []byte, values *workflow.Observation, change func(*workflow.Evaluation) error) (*workflow.Evaluation, error) {
	for {
		work := rules.Begin(snapshot, *values)
		replyErr := change(work)
		request := work.RequiredFact()
		if request.Kind == 0 {
			return work, replyErr
		}
		if err := r.collect(request, values); err != nil {
			return nil, err
		}
		if content != nil && !request.SnapshotUnchanged {
			restored, err := r.decode(persistence.Snapshot{Revision: snapshot.Revision, Content: content})
			if err != nil {
				return nil, err
			}
			snapshot = restored
		}
	}
}

func missingState() error {
	return &workflow.RejectedError{Code: workflow.CodeNotInitialized, Detail: "engine state does not exist"}
}

// evaluateStored evaluates an operation on an existing run. Another process
// can end the run, and retire its State, after the operation was prepared.
func (r *Control) evaluateStored(rules *workflow.Engine, stored persistence.Snapshot, values *workflow.Observation, change func(*workflow.Evaluation) error) (*workflow.Evaluation, error) {
	if stored.Content == nil {
		return nil, missingState()
	}
	snapshot, err := r.decode(stored)
	if err != nil {
		return nil, err
	}
	return r.evaluate(rules, snapshot, stored.Content, values, change)
}

func (r *Control) prepare(input Observation, change func(*workflow.Evaluation) error) (*workflow.Evaluation, error) {
	stored, err := r.original()
	if err != nil {
		return nil, err
	}
	values := r.values(input)
	return r.evaluateStored(r.rules, stored, &values, change)
}
