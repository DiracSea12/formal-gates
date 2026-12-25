package app

import (
	"fmt"
	"path/filepath"
	"slices"
	"strings"

	"formal-gates/internal/app/runstate"
	"formal-gates/internal/engine/workflow"
	"formal-gates/internal/host"
	"formal-gates/internal/lifecycle"
)

// VerifyExecutionLifecycle projects the original accepted execution without
// admitting a writer or querying the host. An action with multiple physical
// executions requires the specific execution ID.
func VerifyExecutionLifecycle(root, runID, dispatchID string) (lifecycle.Verification, error) {
	runID, dispatchID = strings.TrimSpace(runID), strings.TrimSpace(dispatchID)
	if runID == "" || dispatchID == "" {
		return lifecycle.Verification{}, fmt.Errorf("run id and dispatch id are required")
	}
	if !validRunID(runID) {
		return lifecycle.Verification{}, fmt.Errorf("lifecycle verify: run id %q is invalid", runID)
	}
	stateDir := filepath.Join(root, EngineNamespace, runID)
	exists, err := runDirectoryEstablished(stateDir)
	if err != nil {
		return lifecycle.Verification{}, err
	}
	if !exists {
		return lifecycle.Verification{Outcome: lifecycle.Rejected, DispatchID: dispatchID,
			Diagnostic: "run has no engine state or terminal summary"}, nil
	}
	original, err := loadOriginalRun(root, runID)
	if err != nil {
		return lifecycle.Verification{}, err
	}
	cfg := workflow.Config{VCSName: original.request.VCS, NativeHandle: original.request.NativeHandle}
	loaded, err := original.loadState(cfg, nil, runstate.Sources{})
	if err != nil {
		return lifecycle.Verification{}, err
	}
	state := loaded.snapshot.State
	if loaded.terminal != nil {
		state = loaded.terminal.Termination
	}
	if state.RunID != runID {
		return lifecycle.Verification{}, fmt.Errorf("engine state belongs to run %s", state.RunID)
	}
	if result, found := executionLifecycle(state, dispatchID); found {
		return result, nil
	}
	return lifecycle.Verification{Outcome: lifecycle.Rejected, DispatchID: dispatchID,
		Diagnostic: "run has no accepted execution for this action or execution id"}, nil
}

func executionLifecycle(state *workflow.State, dispatchID string) (lifecycle.Verification, bool) {
	var selected workflow.Attempt
	var carrier workflow.Execution
	var executionIDs []string
	for _, attempt := range state.Attempts {
		for _, execution := range attempt.Executions {
			if execution.ID == dispatchID {
				return projectExecutionLifecycle(dispatchID, attempt, execution), true
			}
			if attempt.ActionID == dispatchID {
				executionIDs = append(executionIDs, execution.ID)
				selected, carrier = attempt, execution
			}
		}
	}
	switch len(executionIDs) {
	case 0:
		return lifecycle.Verification{}, false
	case 1:
		return projectExecutionLifecycle(dispatchID, selected, carrier), true
	default:
		slices.Sort(executionIDs)
		return lifecycle.Verification{Outcome: lifecycle.Rejected, DispatchID: dispatchID,
			Diagnostic: "action has multiple executions; select an execution id: " + strings.Join(executionIDs, ", ")}, true
	}
}

func projectExecutionLifecycle(dispatchID string, attempt workflow.Attempt, execution workflow.Execution) lifecycle.Verification {
	result := lifecycle.Verification{Outcome: lifecycle.Rejected, DispatchID: dispatchID, ExecutionID: execution.ID,
		Diagnostic: "no accepted native observation for this execution"}
	if attempt.Choice != nil {
		result.Provider = attempt.Choice.Provider
	}
	if execution.Reference.Provider != "" {
		result.Provider = execution.Reference.Provider
		if execution.Parent != "" {
			ref, err := host.ReadChildInvocation(result.Provider, execution.Reference.Payload)
			if err == nil {
				result.Identity = ref.Session
			}
		}
	}
	fact := execution.Observed
	if fact == nil {
		return result
	}
	result.Source = fact.Source
	result.Diagnostic = string(fact.Kind)
	if fact.Reason != "" {
		result.Diagnostic = fact.Reason
	}
	switch fact.Kind {
	case workflow.ExecutionStarted, workflow.ExecutionRunning:
		result.StartObserved = true
	case workflow.ExecutionEnded:
		result.StartObserved = execution.Reference.Provider != "" && len(execution.Reference.Payload) != 0 && string(execution.Reference.Payload) != "null"
		result.StopObserved = true
		if result.StartObserved {
			result.Outcome = lifecycle.Verified
		}
	case workflow.ExecutionStartUncertain, workflow.ExecutionUnobservable:
		result.Outcome = lifecycle.Unavailable
		if outage := execution.ObservationOutage; outage != nil {
			result.StartObserved = outage.LastConfirmed == workflow.ExecutionStarted || outage.LastConfirmed == workflow.ExecutionRunning
		}
	}
	return result
}
