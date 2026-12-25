package workflow_test

import (
	"formal-gates/internal/app/runstate"
	"formal-gates/internal/engine/workflow"
	"formal-gates/internal/settings"
)

func init() {
	workflow.NewFixtureControl = func(context func() workflow.FixtureContext) workflow.FixtureControl {
		return fixtureControl{context: context}
	}
	workflow.FixtureFingerprint = func(input workflow.FixtureObservation) (string, error) {
		return runstate.Observation(input).Fingerprint()
	}
}

type fixtureControl struct {
	context func() workflow.FixtureContext
}

func (f fixtureControl) control() (*runstate.Control, error) {
	input := f.context()
	return runstate.New(input.Store, input.Config, runstate.Sources{Configuration: input.Configuration, RouteGates: input.RouteGates, Parent: input.Parent})
}

func (f fixtureControl) Load() (workflow.Snapshot, error) {
	control, err := f.control()
	if err != nil {
		return workflow.Snapshot{}, err
	}
	return control.Load()
}

func (f fixtureControl) InitWithMetadata(view *workflow.PlanningState, provider string, input workflow.FixtureObservation, id string, receipt *workflow.IntakeConfirmationReceipt, base, initial string, slice *workflow.SliceRunStart) error {
	control, err := f.control()
	if err != nil {
		return err
	}
	return control.InitWithMetadata(view, provider, runstate.Observation(input), id, receipt, base, initial, slice)
}

func (f fixtureControl) Plan(input workflow.FixtureObservation) (*workflow.Plan, uint64, error) {
	control, err := f.control()
	if err != nil {
		return nil, 0, err
	}
	return control.Plan(runstate.Observation(input))
}

func (f fixtureControl) Project(input workflow.FixtureObservation) (workflow.Projection, error) {
	control, err := f.control()
	if err != nil {
		return workflow.Projection{}, err
	}
	return control.Project(runstate.Observation(input))
}

func (f fixtureControl) Freshness(request workflow.RequestID) (string, error) {
	control, err := f.control()
	if err != nil {
		return "", err
	}
	return control.Freshness(request)
}

func (f fixtureControl) ConfigurationNodeStates(configuration settings.Configuration) ([]workflow.ExecutionNodeState, error) {
	input := f.context()
	control, err := runstate.New(input.Store, input.Config, runstate.Sources{
		Configuration: func(string) (settings.Configuration, error) { return configuration, nil },
		RouteGates:    input.RouteGates,
		Parent:        input.Parent,
	})
	if err != nil {
		return nil, err
	}
	projected, err := control.Project(runstate.Observation{})
	return projected.ExecutionNodes, err
}

func (f fixtureControl) Submit(event workflow.Event, input workflow.FixtureObservation) (workflow.Acceptance, error) {
	control, err := f.control()
	if err != nil {
		return workflow.Acceptance{}, err
	}
	return control.Submit(event, runstate.Observation(input))
}

func (f fixtureControl) Drive(input workflow.FixtureObservation) (*workflow.Plan, uint64, error) {
	control, err := f.control()
	if err != nil {
		return nil, 0, err
	}
	return control.Drive(runstate.Observation(input))
}

func (f fixtureControl) IssueFromPlan(plan *workflow.Plan, admission workflow.Admission, input workflow.FixtureObservation) (workflow.IssuedSet, uint64, error) {
	control, err := f.control()
	if err != nil {
		return nil, 0, err
	}
	return control.IssueFromPlan(plan, admission, runstate.Observation(input))
}

func (f fixtureControl) RecordIntakeReceipt(receipt workflow.IntakeReceipt, input workflow.FixtureObservation) (uint64, error) {
	control, err := f.control()
	if err != nil {
		return 0, err
	}
	return control.RecordIntakeReceipt(receipt, runstate.Observation(input))
}

func (f fixtureControl) ReserveExecution(actionID, parent string, input workflow.FixtureObservation) (workflow.ExecutionRef, uint64, error) {
	control, err := f.control()
	if err != nil {
		return workflow.ExecutionRef{}, 0, err
	}
	return control.ReserveExecution(actionID, parent, runstate.Observation(input))
}

func (f fixtureControl) ClaimExecution(operation workflow.ExecutionOperation, input workflow.FixtureObservation) (bool, uint64, error) {
	control, err := f.control()
	if err != nil {
		return false, 0, err
	}
	return control.ClaimExecution(operation, runstate.Observation(input))
}

func (f fixtureControl) ClaimExecutionStop(operation workflow.ExecutionOperation) (uint64, error) {
	control, err := f.control()
	if err != nil {
		return 0, err
	}
	return control.ClaimExecutionStop(operation)
}

func (f fixtureControl) RecordWorkspaceWrites(writer workflow.WorkspaceWriter, paths []string) error {
	control, err := f.control()
	if err != nil {
		return err
	}
	return control.RecordWorkspaceWrites(writer, paths)
}

func (f fixtureControl) ClaimTaskMessage(ref workflow.ExecutionRef, selected string) (*workflow.TaskMessage, error) {
	control, err := f.control()
	if err != nil {
		return nil, err
	}
	return control.ClaimTaskMessage(ref, runstate.Observation{}, false, selected, nil)
}

func (f fixtureControl) QueueTaskMessage(action, text string, revision uint64, input workflow.FixtureObservation) (workflow.TaskMessage, error) {
	control, err := f.control()
	if err != nil {
		return workflow.TaskMessage{}, err
	}
	return control.QueueTaskMessage(action, text, revision, runstate.Observation(input))
}

func (f fixtureControl) ConfirmTaskMessageRead(ref workflow.ExecutionRef, id string, input workflow.FixtureObservation) error {
	control, err := f.control()
	if err != nil {
		return err
	}
	return control.ConfirmTaskMessageRead(ref, id, runstate.Observation(input))
}

func (f fixtureControl) RecordOwnerCost(entry workflow.OwnerCost, input workflow.FixtureObservation) error {
	control, err := f.control()
	if err != nil {
		return err
	}
	return control.RecordOwnerCost(entry, runstate.Observation(input))
}

func (f fixtureControl) RecordTaskMessage(message workflow.TaskMessage, input workflow.FixtureObservation) error {
	control, err := f.control()
	if err != nil {
		return err
	}
	return control.RecordTaskMessage(message, runstate.Observation(input))
}

func (f fixtureControl) SyncParentRequirement(parent *workflow.State, input workflow.FixtureObservation) error {
	control, err := f.control()
	if err != nil {
		return err
	}
	return control.SyncParentRequirement(parent, runstate.Observation(input))
}
