package workflow

import (
	"errors"
	"slices"
	"time"

	"formal-gates/internal/commandline"
	"formal-gates/internal/engine/qa"
	"formal-gates/internal/settings"
)

// Observation contains the external facts sampled for a workflow evaluation.
type Observation struct {
	Facts        Facts
	Executions   []ExecutionObservation
	Receipts     []Event
	Costs        map[CostSourceRef]ResolvedCostSource
	At           time.Time
	Confirmation string
	Control      ControlFacts
	Executables  map[string]error
	WorkerInputs map[WorkerMaterial]WorkerInput
}

// ControlFacts carries current configuration, route and parent observations.
// The source set describes which facts belong to this operation.
type ControlFacts struct {
	Sources       ControlSources
	Configuration *ConfigurationRead
	RouteGates    *RouteGatesRead
	Parent        *ParentRead
}

type ControlSources struct {
	Configuration bool
	RouteGates    bool
	Parent        bool
}

type ConfigurationRead struct {
	Name  string
	Value settings.Configuration
	Err   error
}

type RouteGatesRead struct {
	Gates []string
	Err   error
}

type ParentRead struct {
	RunID    string
	Snapshot Snapshot
	Err      error
}

type FactKind uint8

const (
	BoundConfigurationFact FactKind = iota + 1
	RouteGatesFact
	ParentSnapshotFact
	ExecutableFact
	WorkerInputFact
)

// FactRequest identifies a fact needed to finish preparing this operation.
type FactRequest struct {
	Kind     FactKind
	Key      string
	Programs []string
	Material WorkerMaterial
	// SnapshotUnchanged permits reuse only when the requesting operation has
	// not modified its input snapshot before reaching this missing fact.
	SnapshotUnchanged bool
}

var errFactRequired = errors.New("workflow needs an external observation")

func (e *Engine) requireFact(kind FactKind, key string) error {
	if e.requiredFact.Kind == 0 {
		e.requiredFact.Kind, e.requiredFact.Key = kind, key
	}
	return errFactRequired
}

func (e *Engine) controlFacts() ControlFacts {
	if e.observation == nil {
		return ControlFacts{}
	}
	return e.observation.Control
}

// Missing programs accumulate until the command group has been inspected.
// RequiredFact prevents that provisional calculation from being committed.
func (e *Engine) checkExecutable(program string) error {
	if !commandline.IsBareExecutable(program) {
		return nil
	}
	if e.observation != nil {
		if err, sampled := e.observation.Executables[program]; sampled {
			return err
		}
	}
	if e.requiredFact.Kind == 0 {
		e.requiredFact.Kind = ExecutableFact
	}
	if !slices.Contains(e.requiredFact.Programs, program) {
		e.requiredFact.Programs = append(e.requiredFact.Programs, program)
	}
	return nil
}

func (e *Engine) checkExecutables(operations []qa.Operation) error {
	err := qa.CheckExecutables(operations, e.checkExecutable)
	if e.requiredFact.Kind == ExecutableFact {
		return errFactRequired
	}
	return err
}

func (e *Engine) facts() Facts {
	if e.observation == nil {
		return Facts{}
	}
	return e.observation.Facts
}

// ForDrive keeps the configuration evaluation across successive observations.
func (e *Engine) ForDrive() *Engine {
	return e.evaluatingConfiguration()
}

// observing scopes the facts to a single calculation.
func (e *Engine) observing(input Observation) *Engine {
	if e.observation != nil {
		return e
	}
	e = e.evaluatingConfiguration()
	local := *e
	local.sourceFacts = input.Facts
	input.Facts.Facts = append([]Fact(nil), input.Facts.Facts...)
	local.observation = &input
	return &local
}
