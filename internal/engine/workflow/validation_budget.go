package workflow

import "formal-gates/internal/engine/definition"

// KindDispatchBudgetDisposition authorizes bounded work at the token cap
// through the existing validation Ask/DECIDE contract.
const KindDispatchBudgetDisposition = "DISPATCH_BUDGET_DISPOSITION"

// budgetDispositionTarget identifies the run-wide token boundary.
const budgetDispositionTarget = "engine-dispatch-budget"

// A token continuation releases current ready work once without changing the
// business retry limit. The main agent judges work without an attempt left.
func (s *State) dispatchBudgetOptions() []AskOption {
	return []AskOption{{ID: "continue", Label: "放行当前就绪任务一次"}, {ID: "skip", Label: keepBlockedLabel}, AbortOption()}
}

func (s *State) dispatchBudgetAttempt(target string) (Attempt, bool) {
	var task TaskKey
	if task.UnmarshalText([]byte(target)) != nil {
		return Attempt{}, false
	}
	if attempt, ok := s.ActiveAttempts()[task]; ok {
		return attempt, true
	}
	attempt, ok := s.EndedAttempts()[task]
	return attempt, ok
}

// ensureDispatchBudgetAsk 落账预算处置 Ask（幂等：同 kind/target 且摘要未变时
// 不重复创建）。target 是边界绑定的逻辑动作 TaskKey 字符串，或 run 级
// budgetDispositionTarget。
func (s *State) ensureDispatchBudgetAsk(target string, nextRevision uint64) bool {
	return s.ensureValidationAsk(ValidationRequest{Kind: KindDispatchBudgetDisposition, Target: target}, nextRevision)
}

// hasPendingBudgetAsk 报告是否存在未决的预算处置 Ask（预算边界的 Ask 判据：
// guard 零签发时外部边界是未决 Ask，不是错误）。
func (s *State) hasPendingBudgetAsk() bool {
	for _, ask := range s.PendingAsks {
		if !ask.Resolved && ask.Validation != nil && ask.Validation.Kind == KindDispatchBudgetDisposition {
			return true
		}
	}
	return false
}

// budgetContinueGranted ties the disposition to its original issuance. A
// verified deferred start can keep the authorization held by its own execution.
func (s *State) budgetContinueGranted(cd *definition.CompiledDefinition, action, deferredExecution string) bool {
	granted := false
	var grantRevision uint64
	for id, decision := range s.Decisions {
		ask := s.PendingAsks[id]
		if decision.Choice != "continue" || ask.Validation == nil || ask.Validation.Kind != KindDispatchBudgetDisposition {
			continue
		}
		if decision.Revision > grantRevision {
			granted, grantRevision = true, decision.Revision
		}
	}
	if !granted {
		return false
	}
	var issuedRevision uint64
	for issuedAction, revision := range s.DispatchIssueRevisions {
		if revision < grantRevision {
			continue
		}
		if task, known := s.issuedTaskOf(issuedAction); known && s.validationRole(task, cd) != "" && (issuedRevision == 0 || revision < issuedRevision) {
			issuedRevision = revision
		}
	}
	if issuedRevision != 0 {
		if action == "" || s.DispatchIssueRevisions[action] != issuedRevision {
			return false
		}
		attempt, known := s.AttemptForAction(action)
		if !known {
			return false
		}
		for _, execution := range attempt.Executions {
			if execution.ClaimRevision != 0 && execution.ID != deferredExecution {
				return false
			}
		}
		return true
	}
	for _, attempt := range s.Attempts {
		for _, execution := range attempt.Executions {
			if execution.TurnRetry != nil && execution.TurnRetry.DeliveryRevision >= grantRevision {
				return false
			}
			if max(execution.ClaimRevision, execution.StartDelivery) >= grantRevision && execution.ID != deferredExecution {
				return false
			}
		}
	}

	return true
}

// issuedTaskOf reads the original business attempt's immutable task identity.
func (s *State) issuedTaskOf(actionID string) (TaskKey, bool) {
	attempt, ok := s.AttemptForAction(actionID)
	return attempt.Task, ok
}
