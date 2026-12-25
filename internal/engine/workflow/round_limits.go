package workflow

import (
	"fmt"

	"formal-gates/internal/engine/definition"
	"formal-gates/internal/engine/qa"
	"formal-gates/internal/engine/review"
	"formal-gates/internal/settings"
)

func reviewLimitNode(action review.Action) string {
	if action == review.StartReadiness {
		return "tech-review"
	}
	return "product-review"
}

func qaLimitNode(mode qa.ReviewKind) string {
	if mode == qa.ReviewBlackbox {
		return "qa-blackbox"
	}
	return "qa-whitebox"
}

func (s *State) roundLimit(node string) int {
	return s.AppliedConfiguration().RoundLimit(node)
}

func (s *State) roundLimitInterval(node string) review.LimitInterval {
	entry := review.LimitInterval{Value: settings.Configuration{}.RoundLimit(node)}
	for _, applied := range s.AppliedConfigurations {
		if applied.Bypassed {
			continue
		}
		value := applied.Configuration.RoundLimit(node)
		if entry.Revision == 0 || value != entry.Value {
			entry = review.LimitInterval{Value: value, Revision: applied.Revision}
		}
	}
	return entry
}

func (s *State) applyRoundLimits(configuration settings.Configuration, revision uint64) {
	for _, action := range []review.Action{review.ProductReview, review.StartReadiness} {
		s.ReviewSeries = review.SetLimit(s.ReviewSeries, action, configuration.RoundLimit(reviewLimitNode(action)), revision)
	}
	if s.Validation == nil {
		return
	}
	for mode, set := range s.Validation.Sets {
		if set != nil {
			set.LimitHistory = review.AppendLimit(set.LimitHistory, configuration.RoundLimit(qaLimitNode(mode)), revision)
		}
	}
	for i := range s.Validation.Waves {
		wave := &s.Validation.Waves[i]
		wave.LimitHistory = review.AppendLimit(wave.LimitHistory, configuration.RoundLimit("repair"), revision)
	}
}

func (s *State) qaRoundLimit(mode qa.ReviewKind) int {
	if s.Validation != nil {
		if set := s.Validation.Sets[mode]; set != nil && len(set.LimitHistory) != 0 {
			return set.LimitHistory[len(set.LimitHistory)-1].Value
		}
	}
	return s.roundLimit(qaLimitNode(mode))
}

func lastRoundLimit(history []review.LimitInterval) int {
	if len(history) == 0 {
		return settings.DefaultRoundLimit
	}
	return history[len(history)-1].Value
}

func (s *State) repairRoundLimit(work *repairWork) int {
	if len(work.wave.LimitHistory) != 0 {
		return lastRoundLimit(work.wave.LimitHistory)
	}
	return s.roundLimit("repair")
}

func (s *State) repairRoundBlocked(work *repairWork) bool {
	if s.repairExtraAuthorized(work) || work.wave.Repair.PureP2 || work.pureP2 {
		return false
	}
	// A live or retryable execution already passed admission. Reconfiguration
	// does not revoke that promise or create an extra authorization obligation.
	for action, binding := range s.DispatchBindings {
		if binding.Task == work.task && (s.liveDispatch(action) || s.EndedAttempts()[work.task].ActionID == action) {
			return false
		}
	}
	return s.completedValidationWaves() >= s.repairRoundLimit(work)
}

func (s *State) roundExecution(keyRole string, issued uint64) review.RoundExecution {
	if keyRole == definition.HandlerRepair {
		return review.RoundExecution{Revision: issued, Completed: s.completedValidationWaves()}
	}
	return review.RoundExecution{}
}

func (s *State) verifyValidationRoundLimits(cd *definition.CompiledDefinition) error {
	if s.Validation == nil {
		return nil
	}
	for mode, set := range s.Validation.Sets {
		if set != nil {
			if err := review.ValidateLimits(set.LimitHistory); err != nil {
				return fmt.Errorf("%s: %w", mode, err)
			}
		}
	}
	for _, wave := range s.Validation.Waves {
		if err := review.ValidateLimits(wave.LimitHistory); err != nil {
			return fmt.Errorf("wave %s: %w", wave.ID, err)
		}
	}
	for action, binding := range s.DispatchBindings {
		if binding.RoundExecution.Completed < 0 {
			return fmt.Errorf("dispatch %s has a negative round count", action)
		}
		if s.validationRole(binding.Task, cd) != definition.HandlerRepair {
			continue
		}
		revision := binding.RoundExecution.Revision
		if revision == 0 {
			return fmt.Errorf("dispatch %s has no repair round admission", action)
		}
		wave := s.validationWave(binding.WaveID)
		if wave == nil {
			// Reset archives the wave projection while retaining immutable
			// dispatch evidence. Its boundary is owned by the reset decision.
			if s.beforeResetBoundary(action) {
				continue
			}
			return fmt.Errorf("dispatch %s has no repair wave", action)
		}
		limit, known := review.LimitAt(wave.LimitHistory, revision)
		if !known {
			return fmt.Errorf("dispatch %s has no effective repair limit", action)
		}
		authorized := wave.Repair != nil && wave.ExtraAuthorized && binding.Task == wave.Repair.Task
		if wave.ExtraAuthorized {
			for _, execution := range s.repairExecutionHistory(wave) {
				if execution.previous == nil && s.sourceValidationTask(execution.task) == s.sourceValidationTask(binding.Task) {
					authorized = true
				}
			}
		}
		for id, decision := range s.Decisions {
			request := s.PendingAsks[id].Validation
			authorized = authorized || request != nil && request.Kind == validationRepair && request.Binding.Task == binding.Task && decision.Choice == "approve"
		}
		if binding.RoundExecution.Completed >= limit && !authorized && !binding.PureP2 {
			return fmt.Errorf("dispatch %s exceeds its repair limit without authorization", action)
		}
	}
	return nil
}
