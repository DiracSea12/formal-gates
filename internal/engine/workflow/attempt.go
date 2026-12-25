package workflow

import (
	"cmp"
	"fmt"

	"formal-gates/internal/engine/definition"
	"formal-gates/internal/engine/review"
)

type RejectedResult struct {
	ActualError     string       `json:"actualError,omitempty"`
	DeferralImpact  string       `json:"deferralImpact,omitempty"`
	SuggestedChange string       `json:"suggestedChange,omitempty"`
	ActionID        string       `json:"actionId"`
	AttemptID       string       `json:"attemptId"`
	Task            TaskKey      `json:"task"`
	Status          string       `json:"status"`
	Reason          string       `json:"reason"`
	Payload         WorkerResult `json:"payload"`
}

func (e *Engine) businessTask(key TaskKey) bool {
	for _, step := range e.cfg.Definition.Steps {
		if step.Header.ID == key.Step {
			_, ok := step.Payload.(definition.CompiledAgentStep)
			return ok
		}
	}
	return false
}

// endInvalidAttempt closes one identified business execution. The ended Attempt
// owns its retry policy until it is replaced; it never records a business PASS.
// A transient host failure, whether observed at termination or reported by the
// worker, consumes no business attempt (formal-flow.md 开发与快照), nor does a
// report of what keeps the worker from going on.
func (s *State) endInvalidAttempt(actionID, status string, rejection *RejectedError, record WorkerResult, nextRevision uint64) (resultCompletion, error) {
	reason := rejection.Detail
	transient := record.Outcome == OutcomeRuntimeError && record.FailureClass == definition.FailureTransientEngine && record.InvalidReason == ""
	counted := false
	if record.Execution.ExecutionID != "" {
		_, execution, err := s.Execution(record.Execution)
		if err != nil {
			return resultCompletion{}, err
		}
		if execution.Termination() == nil {
			return resultCompletion{}, rejection
		}
		if execution.externallyInterrupted() || execution.frozenWrite() != nil && record.Outcome == OutcomeRuntimeError &&
			record.FailureClass == definition.FailureAgentRecoverable && record.InvalidReason == "" {
			s.archiveObsoleteResult(record)
			return resultCompletion{}, s.retireStoppedExecution(record.Execution, reason)
		}
		counted = execution.countedTerminalTurn()
	}
	pending, attempt, ok := s.workerActionTarget(actionID)
	if !ok && s.reviewResultAwaitingVerification(actionID) {
		attempt, ok = s.AttemptForAction(actionID)
		pending = PendingAction{ActionID: actionID, Task: attempt.Task, Step: string(attempt.Step), AttemptID: attempt.ID}
	}
	if !ok {
		return resultCompletion{}, &RejectedError{Code: CodeUnknownAction, Detail: "invalid result has no current dispatch"}
	}
	s.RejectedResults[actionID] = RejectedResult{ActionID: actionID, AttemptID: attempt.ID, Task: pending.Task, Status: status, Reason: reason, ActualError: rejection.ActualError, DeferralImpact: rejection.DeferralImpact, SuggestedChange: rejection.SuggestedChange, Payload: record}
	if !counted && !transient && record.BlockingFact == "" {
		attempt.consume()
	}
	s.endBusinessAttempt(pending, attempt, status+": "+reason, nextRevision)
	return resultCompletion{Recovery: RecoveryWait}, nil
}

// endBusinessAttempt owns finite execution completion; wire evidence stays in
// its receipt or worker-result owner. The caller accounts for this failure once.
func (s *State) endBusinessAttempt(pending PendingAction, attempt Attempt, reason string, nextRevision uint64) {
	actionID := pending.ActionID
	s.retireAction(actionID, "", reason)
	s.storeAttempt(attempt, true)
	// Re-queuing preserves the completed business attempt and all native facts.
	s.setTaskStatus(pending.Task, TaskQueued)
	s.routingReleasedCapacity = true
	failure := s.RejectedResults[actionID].Payload
	s.RecoveryRecords = append(s.RecoveryRecords, RecoveryRecord{ActionID: actionID, Task: pending.Task, AttemptID: attempt.ID, Class: cmp.Or(failure.FailureClass, definition.FailureTransientEngine), Action: RecoveryWait, InterruptionReason: failure.InterruptionReason, Detail: fmt.Sprintf("%s; attempts %d/%d", reason, attempt.BusinessFailures, attempt.MaxAttempts), Revision: nextRevision})
	if wave := s.validationWaveForTask(pending.Task); wave != nil {
		wave.target(pending.Task.String()).Status = OutcomeRuntimeError
	}
}

// endedWorkCurrent separates an ended execution from its unfinished duty.
// Task replacement and each business owner decide applicability; temporary
// barriers and dispatch capacity do not terminate the duty.
func (s *State) endedWorkCurrent(a Attempt, cd *definition.CompiledDefinition) bool {
	if !a.Business || s.ObsoleteActions[a.ActionID].ReplacedBy != "" {
		return false
	}
	if result, ok := s.Results[a.ActionID]; ok && s.RejectedResults[a.ActionID].ActionID == "" && resultPassed(result) {
		role := s.validationRole(a.Task, cd)
		checksRequired := (role == definition.HandlerDevelopmentBatch || role == definition.HandlerRepair) && s.editResultCurrent(result)
		if !checksRequired {
			return false
		}
		if _, passed := s.developmentChecksPassed(result); passed {
			return false
		}
	}
	entries := s.workAuthorizations()
	for i := len(entries) - 1; i >= 0; i-- {
		for _, choice := range entries[i].WorkDecisions {
			if choice.Work.Task == a.Task && choice.Disposition == RequirementWorkRedo {
				return false
			}
		}
	}
	if series, ok := s.ReviewSeries.Series(s.PendingReviewSeries(a.Task, cd)); ok && s.DispatchIssueRevisions[a.ActionID] < series.FreshFloor {
		return false
	}
	if a.Work == nil {
		return true
	}
	if !s.validationWorkCurrent(*a.Work, cd) || s.caseSetWaiver(s.validationMode(a.Task)) != "" {
		return false
	}
	return s.validationWorkOwed(*a.Work, cd)
}

func (s *State) projectRetryTasks(view *PlanningState, cd *definition.CompiledDefinition) {
	for key, attempt := range s.EndedAttempts() {
		if !s.endedWorkCurrent(attempt, cd) || attempt.AwaitingResult || s.validationDispatchBlocked(attempt.ActionID) {
			continue
		}
		role := s.validationRole(key, cd)
		if role != "" && role != definition.HandlerDevelopmentPlan && !s.validationExecutionReady() {
			continue
		}
		blocked := WaitReason("")
		if role == definition.HandlerQAExecution {
			wave := s.validationWaveForTask(key)
			if wave != nil && !s.qaComparisonReady(wave.target(key.String()), cd) {
				blocked = WaitDependencies
			}
		}
		if s.stoppedWork(attempt) != nil {
			blocked = WaitCapacity
		}
		// A retry fulfills its original logical obligation, including a pre-wave
		// review; it does not request the next semantic review round.
		tasks := view.RequiredTasks[key.Step]
		replaced := false
		for i := range tasks {
			if tasks[i].Task == key {
				tasks[i].BlockedBy = blocked
				replaced = true
			}
		}
		if !replaced {
			// Review series have one semantic obligation. The pending retry
			// continues it instead of advancing the series round.
			if s.reviewSeriesBooked(s.PendingReviewSeries(key, cd)) {
				tasks = nil
			}
			tasks = append(tasks, RequiredTask{Task: key, BlockedBy: blocked})
		}
		view.RequiredTasks[key.Step] = tasks
	}
}

// workerActionTarget projects the current obligation from its Task and Attempt,
// including scheduler-terminal work that still awaits its original result.
func (s *State) workerActionTarget(workerActionID string) (PendingAction, Attempt, bool) {
	pending, ok := s.PendingActions()[workerActionID]
	if ok {
		return pending, s.ActiveAttempts()[pending.Task], true
	}
	for task, ended := range s.EndedAttempts() {
		if ended.ActionID == workerActionID && ended.AwaitingResult {
			return PendingAction{ActionID: workerActionID, Task: task, AttemptID: ended.ID}, ended, true
		}
	}
	return PendingAction{}, Attempt{}, false
}

// restoreRetryBinding transfers the ended execution's exact logical identity.
func (s *State) restoreRetryBinding(action IssuedAction, old Attempt) {
	if old.ID == "" {
		return
	}
	current := s.ActiveAttempts()[action.Task]
	current.Work = old.Work
	current.Business = old.Business
	current.BusinessFailures = old.BusinessFailures
	current.MaxAttempts = old.MaxAttempts
	current.PreviousAction = old.ActionID
	s.storeAttempt(current, false)
	if pending := s.PendingActions()[action.ActionID]; s.reviewSeriesBooked(pending.ReviewSeries) {
		s.ReviewSeries = review.BindReplacementDispatch(s.ReviewSeries, s.RunID, pending.ReviewSeries, old.ActionID, action.ActionID)
	}
	obsolete := s.ObsoleteActions[old.ActionID]
	obsolete.ReplacedBy = action.ActionID
	s.ObsoleteActions[old.ActionID] = obsolete
}

func (s *State) PendingReviewSeries(key TaskKey, cd *definition.CompiledDefinition) review.Action {
	for _, step := range cd.Steps {
		if step.Header.ID == key.Step {
			if a, ok := step.Payload.(definition.CompiledAgentStep); ok {
				return review.Action(a.ReviewSeries)
			}
		}
	}
	return ""
}

func (e *Engine) bindBusinessAttempt(s *State, key TaskKey) {
	a, ok := s.ActiveAttempts()[key]
	if !ok {
		return
	}
	a.Business = e.businessTask(key)
	if s.validationRole(key, e.cfg.Definition) != "" && a.Work == nil {
		b := s.validationBinding(key, e.cfg.Definition)
		b.RoundExecution = s.roundExecution(s.validationRole(key, e.cfg.Definition), s.DispatchIssueRevisions[a.ActionID])
		a.Work = &b
	}
	s.storeAttempt(a, false)
	if a.Work != nil {
		s.DispatchBindings[a.ActionID] = *a.Work
	}
}

func (a *Attempt) consume() {
	a.BusinessFailures++
}

func resultPassed(result WorkerResult) bool {
	return result.Outcome == OutcomePass && (result.Validation == nil || result.Validation.Status != "CONTINUE")
}
