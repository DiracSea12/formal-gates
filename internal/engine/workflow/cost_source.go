package workflow

import (
	"formal-gates/internal/engine/definition"
)

// Cost source resolution states.
type CostSourceState = string

const (
	// CostSourceReady carries measured usage from the exact execution source.
	CostSourceReady = "READY"
	// CostSourcePending keeps settlement pending while the source is incomplete.
	CostSourcePending = "PENDING"
	// CostSourceUnavailable preserves the unavailable reason without inventing zero usage.
	CostSourceUnavailable = "UNAVAILABLE"
)

// StatusCostPending marks a result waiting for its original usage source.
const StatusCostPending = "COST_PENDING"

// CostSourceRef binds usage to its exact execution and frozen provider.
type CostSourceRef struct {
	Execution   ExecutionRef `json:"execution"`
	RunID       string       `json:"runId"`
	ActionID    string       `json:"actionId"`
	Provider    string       `json:"provider"`
	Correlation string       `json:"correlation,omitempty"`
}

// ResolvedCostSource carries exact known usage; UNAVAILABLE also carries the
// reason that the complete dispatch consumption cannot be measured.
type ResolvedCostSource struct {
	State  CostSourceState
	Usage  TokenUsage
	Reason string
}

// ExecutionCostSettled reports complete measured usage for the original execution.
func (s *State) ExecutionCostSettled(executionID string) bool {
	return s.Cost != nil && s.Cost.Dispatches[executionID].Source == CostTranscript
}

// dispatchCostHeld uses the application-sampled source of the exact execution.
// Missing measurements remain unavailable; they never become a fabricated zero.
func (e *Engine) dispatchCostHeld(state *State, actionID string) bool {
	attempt, found := state.AttemptForAction(actionID)
	if !found {
		return false
	}
	execution, found := attempt.CurrentExecution()
	if !found {
		return false
	}
	ref := ExecutionRef{RunID: state.RunID, Task: attempt.Task, Generation: attempt.Generation, AttemptID: attempt.ID, ExecutionID: execution.ID}
	sources := map[CostSourceRef]ResolvedCostSource{}
	if e.observation != nil {
		sources = e.observation.Costs
	}
	for source, resolved := range sources {
		if source.Execution == ref {
			if resolved.State == CostSourcePending {
				return true
			}
			e.recordExecutionCost(state, attempt, execution, resolved)
			return false
		}
	}
	if state.ExecutionCostSettled(execution.ID) {
		return false
	}
	e.recordExecutionCost(state, attempt, execution, ResolvedCostSource{State: CostSourceUnavailable, Reason: "original execution usage source is unavailable"})
	return false
}

func (e *Engine) recordExecutionCost(state *State, attempt Attempt, execution Execution, resolved ResolvedCostSource) {
	entry := DispatchCost{Target: attempt.Task.String(), Kind: "action", Source: CostUnavailable, Reason: resolved.Reason}
	if state.validationRole(attempt.Task, e.cfg.Definition) == definition.HandlerGate {
		entry.Kind = "gate"
	}
	if resolved.State == CostSourceReady {
		entry.Source = CostTranscript
	}
	entry.InputCacheHitTokens = resolved.Usage.InputCacheHitTokens
	entry.InputCacheMissTokens = resolved.Usage.InputCacheMissTokens
	entry.OutputTokens = resolved.Usage.OutputTokens
	entry.TotalInputTokens = resolved.Usage.InputCacheHitTokens + resolved.Usage.InputCacheMissTokens
	if resolved.State != CostSourcePending {
		state.costLedger().recordDispatchCumulative(execution.ID, entry)
	}
}

// recordExecutionCosts receives the same original source values for live
// and retired executions. No callback reopens a run during protocol settlement.
func (e *Engine) recordExecutionCosts(state *State, expectedRevision uint64) error {
	if e.observation == nil {
		return nil
	}
	for ref, resolved := range e.observation.Costs {
		attempt, execution, err := state.Execution(ref.Execution)
		if err != nil {
			return err
		}
		if ref.ActionID != attempt.ActionID || ref.RunID != state.RunID || attempt.Choice == nil || ref.Provider != attempt.Choice.Provider {
			return &RejectedError{Code: CodeIntentMismatch, Detail: "cost source differs from its issued execution"}
		}
		e.recordExecutionCost(state, attempt, execution, resolved)
	}
	return nil
}

// costLedger 返回（必要时初始化）run 的 cost 投影。
func (s *State) costLedger() *RunCost {
	if s.Cost == nil {
		s.Cost = &RunCost{}
	}
	return s.Cost
}
