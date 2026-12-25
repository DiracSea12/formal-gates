package workflow

import (
	"maps"
	"slices"
)

// advanceRecoveries consumes exact user requests. Physical interruption is
// admitted from native observations and does not create a user decision.
func (e *Engine) advanceRecoveries(s *State, revision uint64) error {
	for _, id := range slices.Sorted(maps.Keys(s.PendingAsks)) {
		ask := s.PendingAsks[id]
		decision, decided := s.Decisions[id]
		if ask.Control != ControlRecovery || ask.Execution == nil || !decided || decision.Choice != "fresh" {
			continue
		}
		attempt, execution, err := s.Execution(*ask.Execution)
		if err != nil {
			return err
		}
		current, active := s.CurrentAttempt(attempt.Task)
		latest, _ := current.CurrentExecution()
		if !active || current.ID != attempt.ID || latest.ID != execution.ID || execution.RetiredReason != "" {
			continue
		}
		if s.recoveryHeld(attempt.Task) {
			continue
		}
		if !attempt.ExecutionStopped() {
			pending := false
			for _, intent := range s.PendingHostActions {
				pending = pending || intent.Terminate != nil && intent.Terminate.Execution == *ask.Execution
			}
			if !pending {
				intent, err := e.agentHostIntent(s, HostActionTerminateAgent, attempt.ActionID, execution.ID, "User requested replacement of the original execution", id, revision)
				if err != nil {
					return err
				}
				s.PendingHostActions[intent.ActionID] = intent
				execution.StopRequestID = id
				s.updateExecution(attempt, execution)
			}
			continue
		}
		if execution.InheritedReviewContext && (e.dispatchCapacity(s) == 0 ||
			s.Settings != nil && qaRole(s.validationRole(attempt.Task, e.cfg.Definition)) && e.qaDispatchCapacity(s) == 0) {
			continue
		}
		if ask.Handoff == nil {
			execution.RetiredReason = "user requested a replacement execution: " + id
			s.updateExecution(attempt, execution)
			continue
		}
		pending := PendingAction{ActionID: attempt.ActionID, Task: attempt.Task, Step: string(attempt.Step), AttemptID: attempt.ID, ReviewSeries: s.PendingReviewSeries(attempt.Task, e.cfg.Definition)}
		retired, _ := s.retireAction(attempt.ActionID, "", "user requested same-host handoff: "+ask.Handoff.Reason)
		if retired.ActionID == "" {
			retired = pending
		}
		replacement, err := s.installReplacement(retired, revision, attempt.Bindings, attempt.Plan, attempt.BusinessFailures, attempt.MaxAttempts)
		if err != nil {
			return err
		}
		replacement.Work, replacement.PreviousAction = attempt.Work, attempt.ActionID
		s.storeAttempt(replacement, false)
		e.bindBusinessAttempt(s, pending.Task)
		obsolete := s.ObsoleteActions[attempt.ActionID]
		obsolete.ReplacedBy = replacement.ActionID
		s.ObsoleteActions[attempt.ActionID] = obsolete
		s.handoffTaskMessages(attempt.ActionID, replacement.ActionID, replacement.ID)
	}
	return nil
}

func (s *State) pendingAttemptRecovery(actionID, attemptID string) (RecoveryPlan, bool) {
	for id, ask := range s.PendingAsks {
		if ask.Control != ControlRecovery || ask.Execution == nil || ask.Execution.AttemptID != attemptID {
			continue
		}
		attempt, execution, err := s.Execution(*ask.Execution)
		if err != nil || attempt.ActionID != actionID || execution.RetiredReason != "" {
			continue
		}
		if !ask.Resolved {
			return RecoveryPlan{Action: RecoveryAsk, RequestID: id, Options: ask.Options, Detail: "original execution awaits the user's current handoff decision"}, true
		}
		if decision := s.Decisions[id]; decision.Choice == "fresh" && !attempt.ExecutionStopped() {
			return RecoveryPlan{Action: RecoveryWait, RequestID: id, Detail: "original native writer has not stopped"}, true
		}
	}
	return RecoveryPlan{}, false
}
