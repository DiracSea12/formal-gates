package app

import (
	"slices"
	"strings"
	"time"

	"formal-gates/internal/engine/workflow"
)

// ExecutionOutage reports the current loss of visibility for a signed execution.
type ExecutionOutage struct {
	Execution      workflow.ExecutionRef `json:"execution"`
	Reason         string                `json:"reason"`
	Source         string                `json:"source"`
	EventID        string                `json:"eventId"`
	Parent         string                `json:"parent,omitempty"`
	Workspace      string                `json:"workspace,omitempty"`
	Directory      string                `json:"directory"`
	LastConfirmed  string                `json:"lastConfirmed"`
	Since          *time.Time            `json:"since,omitempty"`
	DurationMillis *int64                `json:"durationMillis,omitempty"`
	ResultRecorded bool                  `json:"resultRecorded"`
}

func (f *Application) executionOutages(state *workflow.State, attempts map[workflow.TaskKey]workflow.Attempt) []ExecutionOutage {
	switch state.Phase {
	case workflow.PhaseTerminal, workflow.PhaseSliceReady:
		return nil
	}
	var outages []ExecutionOutage
	now := time.Now()
	for _, attempt := range attempts {
		execution, active := attempt.CurrentExecution()
		if !active || execution.RetiredReason != "" || execution.Observed == nil || !execution.Observed.Kind.Unavailable() {
			continue
		}
		fact := execution.Observed
		outage := ExecutionOutage{Execution: fact.Ref, Reason: fact.Reason, Source: fact.Source, EventID: fact.EventID,
			Parent: execution.Parent, Directory: execution.Directory, LastConfirmed: "unknown",
			ResultRecorded: recordedExecutionResult(state, attempt.ActionID, fact.Ref)}
		if outageState := execution.ObservationOutage; outageState != nil {
			outage.Since = &outageState.Since
			duration := max(int64(0), now.Sub(outageState.Since).Milliseconds())
			outage.DurationMillis = &duration
			if outageState.LastConfirmed != "" {
				outage.LastConfirmed = string(outageState.LastConfirmed)
			}
		}
		if issued, err := f.executionOperation(state, attempt, execution); err == nil {
			outage.Workspace = issued.Workspace
		}
		outages = append(outages, outage)
	}
	slices.SortFunc(outages, func(a, b ExecutionOutage) int {
		return strings.Compare(a.Execution.ExecutionID, b.Execution.ExecutionID)
	})
	return outages
}

func recordedExecutionResult(state *workflow.State, action string, ref workflow.ExecutionRef) bool {
	for _, result := range []workflow.WorkerResult{state.StagedResults[ref.ExecutionID], state.Results[action], state.RejectedResults[action].Payload} {
		if result.Execution == ref {
			return true
		}
	}
	return slices.ContainsFunc(state.RecoverableResults[action], func(result workflow.WorkerResult) bool { return result.Execution == ref })
}
