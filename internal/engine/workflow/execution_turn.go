package workflow

import (
	"cmp"
	"fmt"
	"strconv"

	"formal-gates/internal/engine/definition"
)

// ExecutionTurnRetry holds the current failed native turn and the single
// possible delivery of its continuation. Physical observations remain independent.
type ExecutionTurnRetry struct {
	Failure ExecutionObservation `json:"failure"`
	// DeliveryRevision is the latest possible continuation send. It is kept
	// across turns for the existing dispatch budget disposition.
	DeliveryRevision uint64 `json:"deliveryRevision,omitempty"`
	StartedTurn      string `json:"startedTurn,omitempty"`
}

func (s *State) resultTurn(r *ExecutionTurnRetry) string {
	if r.StartedTurn != "" {
		return r.StartedTurn
	}
	if s.turnDeliveryClaimed(r) {
		return ""
	}
	return r.Failure.TurnID
}

type ExecutionTurnDisposition string

const (
	ExecutionTurnWait         ExecutionTurnDisposition = "wait"
	ExecutionTurnResume       ExecutionTurnDisposition = "resume"
	ExecutionTurnAwaitReceipt ExecutionTurnDisposition = "await-receipt"
	ExecutionTurnAcknowledged ExecutionTurnDisposition = "acknowledged"
	ExecutionTurnInactive     ExecutionTurnDisposition = "inactive"
)

type ExecutionTurnDirective struct {
	Disposition ExecutionTurnDisposition
	RetryOf     string
	Reason      string
}

// ExecutionTurnClaim checks current eligibility for an admitted failed turn.
type ExecutionTurnClaim func() (ExecutionTurnDirective, error)

func (execution Execution) countedTerminalTurn() bool {
	retry, ended := execution.TurnRetry, execution.Termination()
	return retry != nil && retry.StartedTurn == "" && ended != nil &&
		(execution.Parent != "" || ended.TurnID == retry.Failure.TurnID) &&
		retry.Failure.FailureClass == definition.FailureAgentRecoverable
}

// ChildTurn numbers the parts of a native child's single host turn. The host
// names them all alike, so only the continuations granted here separate them.
func (execution Execution) ChildTurn() string {
	retry := execution.TurnRetry
	if retry == nil {
		return "1"
	}
	return cmp.Or(retry.StartedTurn, retry.Failure.TurnID)
}

func (s *State) turnDeliveryClaimed(retry *ExecutionTurnRetry) bool {
	recorded, known := s.Events[retry.Failure.EventID]
	return known && retry.DeliveryRevision > recorded.Acceptance.Revision
}

func (s *State) turnAuthorized(attempt Attempt, execution Execution) bool {
	_, obsolete := s.ObsoleteActions[attempt.ActionID]
	return !obsolete && execution.StopRequestID == "" && !s.abortRequested()
}

func (s *State) currentTurnWriter(ref ExecutionRef, attempt Attempt, execution Execution) bool {
	return s.turnAuthorized(attempt, execution) && s.executionCurrent(ref) && !execution.Stopped()
}

func (s *State) admitExecutionTurn(attempt *Attempt, execution *Execution, fact ExecutionObservation) error {
	if !attempt.Business || execution.Reference.Provider == "" || execution.Observed == nil {
		return fmt.Errorf("native turn requires its registered business execution")
	}
	retry := execution.TurnRetry
	switch fact.Kind {
	case ExecutionTurnFailed:
		if retry != nil && retry.StartedTurn != fact.TurnID {
			return fmt.Errorf("failed turn differs from the acknowledged continuation of the original execution")
		}
		if fact.FailureClass == definition.FailureAgentRecoverable {
			attempt.consume()
		}
		next := &ExecutionTurnRetry{Failure: fact}
		if retry != nil {
			next.DeliveryRevision = retry.DeliveryRevision
		}
		execution.TurnRetry = next
	case ExecutionTurnStarted:
		if retry == nil || !s.turnDeliveryClaimed(retry) || retry.Failure.TurnID != fact.RetryOf || retry.StartedTurn != "" {
			return fmt.Errorf("started turn differs from the original authorized continuation")
		}
		updated := *retry
		updated.StartedTurn = fact.TurnID
		execution.TurnRetry = &updated
	}
	return nil
}

// ClaimExecutionTurn records possible delivery in the issued execution before
// releasing its original failure to the live runner. A replay only observes.
func (e *Evaluation) ClaimExecutionTurn(fact ExecutionObservation) (ExecutionTurnDirective, error) {
	revision, state := e.before.Revision, e.before.State
	attempt, execution, err := state.Execution(fact.Ref)
	if err != nil {
		return ExecutionTurnDirective{}, err
	}
	inactive := ExecutionTurnDirective{Disposition: ExecutionTurnInactive}
	if !state.currentTurnWriter(fact.Ref, attempt, execution) {
		return inactive, nil
	}
	retry := execution.TurnRetry
	if retry == nil || retry.Failure.EventID != fact.EventID || execution.RequestDigest != fact.RequestDigest {
		if _, seen := state.Events[fact.EventID]; seen {
			return inactive, nil
		}
		return ExecutionTurnDirective{}, fmt.Errorf("continuation requires its admitted native failure")
	}
	if retry.StartedTurn != "" {
		return ExecutionTurnDirective{Disposition: ExecutionTurnAcknowledged}, nil
	}
	if state.turnDeliveryClaimed(retry) {
		return ExecutionTurnDirective{Disposition: ExecutionTurnAwaitReceipt}, nil
	}
	wait := ExecutionTurnDirective{Disposition: ExecutionTurnWait}
	if attempt.BudgetExhausted() || state.errWriteBarrier("native turn continuation") != nil ||
		state.ResetPending() || !state.parentReviewReady() || state.recoveryHeld(attempt.Task) ||
		state.validationDispatchBlocked(attempt.ActionID) || execution.Observed == nil || execution.Observed.Kind.Unavailable() {
		return wait, nil
	}
	if _, err := state.WorkerExecutionIdentity(fact.Ref, e.cfg.Definition); err != nil {
		return inactive, nil
	}
	if rejected, changed := e.guardTokenBudget(state, attempt, "", revision+1); rejected != nil {
		if changed {
			if _, err := e.commit(state, revision); err != nil {
				return ExecutionTurnDirective{}, err
			}
		}
		return wait, nil
	}
	updated := *retry
	updated.DeliveryRevision = revision + 1
	if execution.Parent != "" {
		// A native child goes on in the call that delivers this answer.
		part, err := strconv.Atoi(retry.Failure.TurnID)
		if err != nil {
			return ExecutionTurnDirective{}, err
		}
		updated.StartedTurn = strconv.Itoa(part + 1)
	}
	execution.TurnRetry = &updated
	state.updateExecution(attempt, execution)
	state.discardExecutionStagedResult(execution.ID)
	if _, err := e.commit(state, revision); err != nil {
		return ExecutionTurnDirective{}, err
	}
	attempt, execution, err = state.Execution(fact.Ref)
	if err != nil {
		return ExecutionTurnDirective{}, err
	}
	if !state.currentTurnWriter(fact.Ref, attempt, execution) {
		return inactive, nil
	}
	return ExecutionTurnDirective{Disposition: ExecutionTurnResume, RetryOf: retry.Failure.TurnID, Reason: retry.Failure.Reason}, nil
}

// stoppedAttempt is the attempt whose current duty waits for a judgment, and
// what stopped it. An undelivered continuation survives physical loss of the
// writer while the same attempt still owns the duty. A native child cannot wait
// for the judgment, so it is asked for once the child has ended.
func (s *State) stoppedAttempt(key TaskKey, cd *definition.CompiledDefinition) (Attempt, *StoppedWork) {
	attempt, ok := s.CurrentAttempt(key)
	if !ok || attempt.AwaitingResult {
		return attempt, nil
	}
	if attempt.Ended {
		if !s.endedWorkCurrent(attempt, cd) {
			return attempt, nil
		}
		return attempt, s.stoppedWork(attempt)
	}
	execution, current := attempt.CurrentExecution()
	retry := execution.TurnRetry
	waits := current && retry != nil && (execution.Parent == "" || execution.Stopped()) &&
		s.turnAuthorized(attempt, execution) && !s.turnDeliveryClaimed(retry)
	if !waits || !s.validationDispatchCurrent(attempt.ActionID, cd) {
		return attempt, nil
	}
	return attempt, s.stoppedWork(attempt)
}
