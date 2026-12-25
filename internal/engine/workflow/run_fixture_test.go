package workflow

import (
	"cmp"
	"encoding/json"
	"fmt"
	"time"

	"formal-gates/internal/commandline"
	"formal-gates/internal/engine/persistence"
	developmentplan "formal-gates/internal/engine/plan"
	"formal-gates/internal/engine/review"
	"formal-gates/internal/settings"
)

// FixtureObservation carries the production control's exact inputs.
type FixtureObservation struct {
	Facts         Facts
	Executions    []ExecutionObservation
	Receipts      []Event
	Costs         map[CostSourceRef]ResolvedCostSource
	Confirmation  string
	Read          func() (Facts, error)
	UserConfirmed bool
}

type fixtureObservation = FixtureObservation

func (o FixtureObservation) values() Observation {
	return Observation{Facts: o.Facts, Executions: o.Executions, Receipts: o.Receipts, Costs: o.Costs, Confirmation: o.Confirmation, At: time.Now().UTC()}
}

func (o FixtureObservation) Fingerprint() (string, error) {
	return FixtureFingerprint(o)
}

// FixtureContext reads the current test configuration, source bindings and Store.
type FixtureContext struct {
	Store         *persistence.Store
	Config        Config
	Configuration func(string) (settings.Configuration, error)
	RouteGates    func() ([]string, error)
	Parent        func(string) (Snapshot, error)
}

// FixtureControl is implemented by the external test package using runstate.Control.
type FixtureControl interface {
	Load() (Snapshot, error)
	InitWithMetadata(view *PlanningState, provider string, input FixtureObservation, id string, receipt *IntakeConfirmationReceipt, base, initial string, slice *SliceRunStart) error
	Plan(input FixtureObservation) (*Plan, uint64, error)
	Project(input FixtureObservation) (Projection, error)
	Freshness(request RequestID) (string, error)
	ConfigurationNodeStates(configuration settings.Configuration) ([]ExecutionNodeState, error)
	Submit(event Event, input FixtureObservation) (Acceptance, error)
	Drive(input FixtureObservation) (*Plan, uint64, error)
	IssueFromPlan(plan *Plan, admission Admission, input FixtureObservation) (IssuedSet, uint64, error)
	RecordIntakeReceipt(receipt IntakeReceipt, input FixtureObservation) (uint64, error)
	ReserveExecution(actionID, parent string, input FixtureObservation) (ExecutionRef, uint64, error)
	ClaimExecution(operation ExecutionOperation, input FixtureObservation) (bool, uint64, error)
	ClaimExecutionStop(operation ExecutionOperation) (uint64, error)

	RecordWorkspaceWrites(writer WorkspaceWriter, paths []string) error
	ClaimTaskMessage(ref ExecutionRef, selected string) (*TaskMessage, error)
	QueueTaskMessage(action, text string, revision uint64, input FixtureObservation) (TaskMessage, error)
	ConfirmTaskMessageRead(ref ExecutionRef, id string, input FixtureObservation) error
	RecordOwnerCost(entry OwnerCost, input FixtureObservation) error
	RecordTaskMessage(message TaskMessage, input FixtureObservation) error
	SyncParentRequirement(parent *State, input FixtureObservation) error
}

// The external test package installs these adapters once before tests run.
var (
	NewFixtureControl  func(func() FixtureContext) FixtureControl
	FixtureFingerprint func(FixtureObservation) (string, error)
)

type fixtureEngine struct {
	*Engine
	FixtureControl
	store               *persistence.Store
	configurationReader func(string) (settings.Configuration, error)
	gateReader          func() ([]string, error)
	parentReader        func(string) (Snapshot, error)
}

func (r *fixtureEngine) connect() *fixtureEngine {
	r.FixtureControl = NewFixtureControl(func() FixtureContext {
		return FixtureContext{Store: r.store, Config: r.Engine.cfg, Configuration: r.configurationReader, RouteGates: r.gateReader, Parent: r.parentReader}
	})
	return r
}

// appliedAt is a configuration in effect since the state revision.
func appliedAt(revision uint64, configuration settings.Configuration) AppliedConfiguration {
	return AppliedConfiguration{Revision: revision, Configuration: configuration,
		Preview: &NodeContinuationPreview{StateRevision: revision}, Effect: &NodeContinuationDecision{AppliedRevision: revision}}
}

// newRunState is a state holding what every started run records.
func newRunState(view PlanningState) *State {
	state := NewState(view)
	state.AppliedConfigurations = []AppliedConfiguration{appliedAt(1, settings.DefaultConfiguration())}
	state.ReviewSeries = review.NewSetWithLimits(settings.DefaultRoundLimit, settings.DefaultRoundLimit, 1)
	return state
}

// selectedNodes is a default configuration with the selection's nodes disabled.
func selectedNodes(selection *FlowSelection) settings.Effective {
	return settings.Effective{Configuration: settings.Configuration{FlowSelection: selection}}
}

func newFixtureEngine(store *persistence.Store, config Config) (*fixtureEngine, error) {
	if store == nil {
		return nil, fmt.Errorf("protocol: nil store")
	}
	config.Envelope = store.Envelope()
	config.NativeRoot = cmp.Or(config.NativeRoot, "project")
	if config.Settings.ConfigurationName == "" {
		config.Settings.ConfigurationName = settings.DefaultConfigurationName
		config.Settings.Values.Capacity, config.Settings.Values.QACapacity = config.Capacity, 4
	}
	if config.Settings.Configuration.QAModes == nil {
		config.Settings.Configuration.QAModes = []string{}
	}
	rules, err := New(config)
	if err != nil {
		return nil, err
	}
	return (&fixtureEngine{Engine: rules, store: store}).connect(), nil
}

func (r *fixtureEngine) reopen(store *persistence.Store) (*fixtureEngine, error) {
	restarted, err := newFixtureEngine(store, r.cfg)
	if err == nil {
		restarted.configurationReader = r.configurationReader
		restarted.gateReader = r.gateReader
		restarted.parentReader = r.parentReader
	}
	return restarted, err
}

func (r *fixtureEngine) load() (uint64, *State, error) {
	snapshot, err := r.Load()
	return snapshot.Revision, snapshot.State, err
}

func (r *fixtureEngine) RequirementWork() ([]RequirementWork, error) {
	snapshot, err := r.Load()
	if err != nil {
		return nil, err
	}
	return snapshot.State.RequirementWork(r.cfg.Definition), nil
}

// seedState persists explicit fixture data after the workflow's pure epilogue.
// Business operations use FixtureControl and the production transaction path.
func (r *fixtureEngine) seedState(state *State, revision uint64, input fixtureObservation) (uint64, error) {
	state, err := cloneState(state)
	if err != nil {
		return 0, err
	}
	work := r.Engine.Begin(Snapshot{Revision: revision, State: state}, input.values())
	committed, err := work.commit(state, revision)
	if err != nil {
		return 0, err
	}
	content, err := EncodeState(work.Candidate().State)
	if err != nil {
		return 0, err
	}
	fingerprint, err := input.Facts.Digest()
	if err != nil {
		return 0, err
	}
	_, err = r.store.Save(persistence.Transaction{
		ExpectedRevision: revision, ExpectedFingerprint: fingerprint,
		CollectFingerprint: input.Fingerprint, Content: json.RawMessage(content),
	})
	if err != nil {
		return 0, err
	}
	return committed, nil
}

func (r *fixtureEngine) observing(input fixtureObservation) *fixtureEngine {
	local := *r
	local.Engine = r.Engine.observing(input.values())
	return local.connect()
}

func fixtureDevelopmentCalls(s *State, action string, batch developmentplan.DevelopmentBatch, commands []string, programs ...string) error {
	work := (&Engine{}).Begin(Snapshot{State: s}, fixtureExecutables(programs...))
	return work.validateDevelopmentCalls(s, action, batch, commands)
}

func fixtureExecutables(programs ...string) Observation {
	values := Observation{Executables: make(map[string]error, len(programs))}
	for _, program := range programs {
		values.Executables[program] = commandline.ValidateExecutable(program)
	}
	return values
}

func withFixtureExecutables(e *Engine, programs ...string) *Engine {
	return e.observing(fixtureExecutables(programs...))
}

func fixtureValidateQACommands(e *Engine, s *State, result ValidationResult, programs ...string) error {
	work := e.Begin(Snapshot{State: s}, fixtureExecutables(programs...))
	return work.validateQACommands(s, result)
}

func addQACommandCheckpoint(s *State, result ValidationResult) {
	action := "command-checkpoint:" + result.Binding.Task.String()
	s.DispatchBindings[action] = result.Binding
	if s.RecoverableResults == nil {
		s.RecoverableResults = map[string][]WorkerResult{}
	}
	result.Checkpoint = true
	s.RecoverableResults[action] = append(s.RecoverableResults[action], WorkerResult{WorkerResultPayload: WorkerResultPayload{ActionID: action, Validation: &result}})
}

func fixtureAcceptRepairResult(s *State, record WorkerResult, programs ...string) error {
	work := (&Engine{}).Begin(Snapshot{State: s}, fixtureExecutables(programs...))
	return work.acceptRepairResult(s, record)
}
