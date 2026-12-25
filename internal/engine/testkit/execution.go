package testkit

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"

	"formal-gates/internal/app/runstate"
	"formal-gates/internal/engine/definition"
	"formal-gates/internal/engine/workflow"
	"formal-gates/internal/host"
)

// ReserveExecution gives fixture peers the same claim-before-create boundary
// as the application. Its payload is explicitly synthetic native evidence.
func ReserveExecution(engine *runstate.Control, action string, observed runstate.Observation) (workflow.ExecutionOperation, error) {
	snapshot, err := engine.Load()
	if err != nil {
		return workflow.ExecutionOperation{}, err
	}
	var ref workflow.ExecutionRef
	for _, attempt := range snapshot.State.Attempts {
		if attempt.ActionID != action {
			continue
		}
		if execution, ok := attempt.CurrentExecution(); ok && execution.RetiredReason == "" {
			ref = workflow.ExecutionRef{RunID: snapshot.State.RunID, Task: attempt.Task, Generation: attempt.Generation, AttemptID: attempt.ID, ExecutionID: execution.ID}
		}
	}
	if ref.ExecutionID == "" {
		ref, _, err = engine.ReserveExecution(action, "fixture-parent", observed)
		if err != nil {
			return workflow.ExecutionOperation{}, err
		}
		snapshot, err = engine.Load()
		if err != nil {
			return workflow.ExecutionOperation{}, err
		}
	}
	attempt, execution, err := snapshot.State.Execution(ref)
	if err != nil {
		return workflow.ExecutionOperation{}, err
	}
	choice, _ := snapshot.State.ActionExecutionChoice(action)
	if attempt.Choice != nil {
		choice = *attempt.Choice
	}
	body, _ := json.Marshal(map[string]any{"execution": ref, "fixture": "native-peer"})
	material := workflow.WorkerMaterial{ActionID: action, AttemptID: ref.AttemptID, Path: "fixture-material:" + action, Digest: definition.Digest([]byte(action))}
	if attempt.Material != nil {
		material = *attempt.Material
	}
	operation := workflow.ExecutionOperation{Ref: ref, Kind: workflow.ExecutionStart, Provider: choice.Provider, Parent: execution.Parent,
		Locator: execution.Locator, Directory: "fixture-execution:" + ref.ExecutionID, Material: material, Choice: choice,
		Workspace: "fixture-workspace", ReadOnly: material.ReadOnly, Request: body, RequestDigest: definition.Digest(body), Reference: execution.Reference, SourceResult: execution.SourceResult}
	if execution.ClaimRevision == 0 {
		if _, _, err := engine.ClaimExecution(operation, observed); err != nil {
			return operation, err
		}
	}
	return operation, nil
}

func executionEvent(engine *runstate.Control, id workflow.EventID, action, identity, status string, observed runstate.Observation) (workflow.Event, error) {
	operation, err := ReserveExecution(engine, action, observed)
	if err != nil {
		return workflow.Event{}, err
	}
	fact := workflow.ExecutionObservation{Ref: operation.Ref, RequestDigest: operation.RequestDigest, EventID: string(id), Source: "fake-host:" + operation.Ref.ExecutionID}
	switch status {
	case "spawned", "attached":
		fact.Kind = workflow.ExecutionStarted
		payload, _ := json.Marshal(map[string]string{"session": identity})
		fact.Reference = workflow.NativeHandle{Provider: operation.Provider, Payload: payload}
	case "unknown":
		fact.Kind, fact.Reason = workflow.ExecutionStartUncertain, "fixture lost the native creation acknowledgement"
	case "failed":
		fact.Kind, fact.Reason = workflow.ExecutionStartFailed, "fixture native creation failed"
	default:
		return workflow.Event{}, fmt.Errorf("testkit: unknown native start status %q", status)
	}
	return workflow.NewExecutionObservationEvent(fact)
}

// Finish reports the fake native writer's termination independently of whether
// its semantic result was delivered before or after that observation.
func (h *FakeHost) Finish(id workflow.EventID, action string, cause workflow.ExecutionEndCause) (workflow.Acceptance, error) {
	observed, err := h.collectObservation()
	if err != nil {
		return workflow.Acceptance{}, err
	}
	operation, err := ReserveExecution(h.Engine, action, observed)
	if err != nil {
		return workflow.Acceptance{}, err
	}
	event, err := workflow.NewExecutionObservationEvent(workflow.ExecutionObservation{Ref: operation.Ref, RequestDigest: operation.RequestDigest,
		EventID: string(id), Source: "fake-host:" + operation.Ref.ExecutionID, Kind: workflow.ExecutionEnded, Cause: cause, Reference: operation.Reference})
	if err != nil {
		return workflow.Acceptance{}, err
	}
	return h.Engine.Submit(event, observed)
}

func bindWorkerResult(engine *runstate.Control, event *workflow.Event, observed *runstate.Observation, finished bool) error {
	operation, err := ReserveExecution(engine, event.Result.ActionID, *observed)
	if err != nil {
		return err
	}
	event.Result.Execution = operation.Ref
	if finished && operation.Reference.Provider != "" {
		observed.Executions = append(observed.Executions, workflow.ExecutionObservation{Ref: operation.Ref, RequestDigest: operation.RequestDigest,
			EventID: operation.Ref.ExecutionID + ":ended", Source: "fake-host:" + operation.Ref.ExecutionID,
			Kind: workflow.ExecutionEnded, Cause: workflow.ExecutionCompleted, Reference: operation.Reference})
	}
	return nil
}

// The fixture may predate native registration. Always read the registered
// identity and use the separately supplied caller for the actual tool call.
func issuedWorkerOperation(directory string, reference func(string) (workflow.NativeHandle, error)) (workflow.ExecutionOperation, error) {
	op := workflow.ExecutionOperation{Directory: directory}
	var err error
	op.Reference, err = reference(directory)
	if err != nil {
		return op, err
	}
	op.Request, err = os.ReadFile(filepath.Join(directory, "native-request.json"))
	if err != nil {
		return op, err
	}
	op.RequestDigest = definition.Digest(op.Request)
	return op, nil
}

// IssuedWorkerCall admits only the registered caller, as the application does
// before it hands an operation to the native worker boundary.
func IssuedWorkerCall(directory string, caller host.Call, reference func(string) (workflow.NativeHandle, error)) (workflow.ExecutionOperation, host.Call, error) {
	op, err := issuedWorkerOperation(directory, reference)
	if err != nil {
		return op, caller, err
	}
	if caller.Provider == "" {
		caller.Provider = op.Reference.Provider
	}
	native, err := host.ReadChildInvocation(op.Reference.Provider, op.Reference.Payload)
	if err == nil && (native.Session != caller.Session || native.Provider != caller.Provider || caller.Parent != "" && native.Parent != caller.Parent) {
		err = fmt.Errorf("native caller differs from the registered worker")
	}
	return op, caller, err
}

func ReloadWorkerAfterInput(directory string, reference func(string) (workflow.NativeHandle, error), verify func() error) func() (workflow.ExecutionOperation, error) {
	return func() (workflow.ExecutionOperation, error) {
		if verify != nil {
			if err := verify(); err != nil {
				return workflow.ExecutionOperation{}, err
			}
		}
		return issuedWorkerOperation(directory, reference)
	}
}
