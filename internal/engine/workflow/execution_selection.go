package workflow

import (
	"slices"

	"formal-gates/internal/engine/definition"
	"formal-gates/internal/engine/qa"
	"formal-gates/internal/settings"
)

type ExecutionChoice = settings.ExecutionChoice

func ExecutionNodeIDs() []string {
	nodes := definition.ExecutionNodes()
	ids := make([]string, 0, len(nodes))
	for _, node := range nodes {
		ids = append(ids, node.ID)
	}
	return ids
}

// EffectiveExecutionChoice applies the latest applied configuration to the
// run defaults.
func (s *State) EffectiveExecutionChoice(node string) ExecutionChoice {
	choice := ExecutionChoice{Provider: s.RunProvider}
	if s.Settings != nil {
		choice.Model, choice.ReasoningEffort = s.Settings.Values.Model, s.Settings.Values.ReasoningEffort
	}
	if !slices.Contains(ExecutionNodeIDs(), node) {
		return choice
	}
	return s.AppliedConfiguration().EffectiveExecutionChoice(node, choice)
}

// ExecutionNode uses the main-flow catalogue. Auxiliary responsibilities retain
// the frozen run defaults without creating another selectable node.
func (s *State) ExecutionNode(task TaskKey, cd *definition.CompiledDefinition) string {
	return s.executionNode(task, cd, s.AppliedConfiguration().QAModes)
}

func mergeQANode(modes []string) string {
	if slices.Contains(modes, settings.WhiteboxQAID) {
		return "qa-whitebox"
	}
	return "qa-blackbox"
}

func (s *State) executionNode(task TaskKey, cd *definition.CompiledDefinition, modes []string) string {
	for _, step := range cd.Steps {
		if step.Header.ID == task.Step {
			node := flowStepNode(step)
			if node == "qa" {
				switch s.validationMode(task) {
				case qa.ReviewBlackbox:
					return "qa-blackbox"
				case qa.ReviewWhitebox:
					return "qa-whitebox"
				case qa.ReviewMerge:
					return mergeQANode(modes)
				}
			}
			return node
		}
	}
	return ""
}

func (s *State) executionChoice(b AttemptBindings) ExecutionChoice {
	choice := s.EffectiveExecutionChoice("")
	choice.Provider = b.Responsibility
	if b.Model != nil {
		choice.Model = *b.Model
	}
	if b.ReasoningEffort != nil {
		choice.ReasoningEffort = *b.ReasoningEffort
	}
	choice.Options = (ExecutionChoice{Options: b.Options}).Clone().Options
	return choice
}

// ActionExecutionChoice finds original execution facts, including retired work.
// It does not resolve a current stage choice for a previously issued action.
func (s *State) ActionExecutionChoice(actionID string) (ExecutionChoice, bool) {
	attempt, ok := s.AttemptForAction(actionID)
	if !ok {
		return ExecutionChoice{}, false
	}
	if attempt.Choice != nil {
		return attempt.Choice.Clone(), true
	}
	return s.executionChoice(attempt.Bindings), true
}

func (s *State) actionProvider(actionID string) string {
	choice, known := s.ActionExecutionChoice(actionID)
	if known {
		return choice.Provider
	}
	return s.RunProvider
}

func (s *State) hostActionProvider(intent HostActionIntent) string {
	target := intent.Terminate
	if target != nil {
		attempt, _, err := s.Execution(target.Execution)
		if err == nil {
			return s.actionProvider(attempt.ActionID)
		}
		return ""
	}
	return s.RunProvider
}

func (s *State) checkHostActionProvider(actionID, provider string) error {
	if intent, known := s.HostIntent(actionID); known {
		return s.checkProvider(provider, s.hostActionProvider(intent))
	}
	if receipt, known := s.HostActionReceipts[actionID]; known {
		return s.checkProvider(provider, receipt.Provider)
	}
	return s.checkProvider(provider, s.RunProvider)
}

func (e *Engine) rebindUnclaimedExecution(s *State, node string, choice ExecutionChoice) error {
	var unclaimed []PendingAction
	for _, pending := range s.PendingActions() {
		if s.ExecutionNode(pending.Task, e.cfg.Definition) != node {
			continue
		}
		attempt := s.ActiveAttempts()[pending.Task]
		if attempt.Choice != nil {
			continue
		}
		if execution, exists := attempt.CurrentExecution(); exists && execution.ClaimRevision != 0 {
			continue
		}

		unclaimed = append(unclaimed, pending)
	}
	for _, pending := range unclaimed {
		attempt := s.ActiveAttempts()[pending.Task]
		if attempt.Bindings.Responsibility != choice.Provider && len(attempt.Executions) != 0 {
			attempt.Executions[len(attempt.Executions)-1].Parent = ""
		}
		attempt.Bindings.Responsibility, attempt.Bindings.Model, attempt.Bindings.ReasoningEffort = choice.Provider, &choice.Model, &choice.ReasoningEffort
		attempt.Bindings.Options = choice.Clone().Options
		s.storeAttempt(attempt, false)
	}
	return nil
}
