package workflow

import (
	"slices"
	"strings"

	"formal-gates/internal/engine/definition"
	"formal-gates/internal/engine/qa"
	"formal-gates/internal/engine/review"
	"formal-gates/internal/settings"
)

type FlowSelection = settings.FlowSelection

func (s *State) FlowNodeEnabled(id string) bool {
	return s.FlowSelection == nil || !slices.Contains(s.FlowSelection.Disabled, id)
}

// PreDevelopmentReviewsSatisfied checks real PASS only for selected reviews.
// A disabled review retains its original result, effective status and quota.
func (s *State) PreDevelopmentReviewsSatisfied() bool {
	return s.preDevelopmentReviewSatisfied(review.ProductReview) && s.preDevelopmentReviewSatisfied(review.StartReadiness)
}

func (s *State) preDevelopmentReviewSatisfied(action review.Action) bool {
	if !s.FlowNodeEnabled(string(action)) {
		return true
	}
	series, ok := s.ReviewSeries.Series(action)
	return ok && s.effectivePass(series)
}

func flowStepNode(step definition.CompiledStep) string {
	payload, ok := step.Payload.(definition.CompiledAgentStep)
	if !ok {
		return ""
	}
	if validReviewAction(review.Action(payload.ReviewSeries)) {
		return string(payload.ReviewSeries)
	}
	for _, node := range definition.MainFlowNodes() {
		if slices.Contains(node.Handlers, payload.Handler) {
			return node.ID
		}
	}
	return ""
}

func (s *State) projectFlowSelection(view *PlanningState, cd *definition.CompiledDefinition) {
	for _, step := range cd.Steps {
		if node := flowStepNode(step); node != "" && !s.FlowNodeEnabled(node) {
			if node == "repair" {
				for i := range view.RequiredTasks[step.Header.ID] {
					view.RequiredTasks[step.Header.ID][i].BlockedBy = WaitDependencies
				}
			} else {
				view.RequiredTasks[step.Header.ID] = nil
			}
		}
	}
}

func (s *State) taskFlowEnabled(task TaskKey, cd *definition.CompiledDefinition) bool {
	node := s.ExecutionNode(task, cd)
	if mode := settings.QAModeForNode(node); mode != "" {
		if s.validationMode(task) == qa.ReviewMerge {
			return s.FlowNodeEnabled("qa") && slices.Contains(s.validationKinds(), qa.ReviewMerge)
		}
		return s.FlowNodeEnabled("qa") && slices.Contains(s.SelectedGates, mode)
	}
	if node == "gate" {
		if !s.FlowNodeEnabled("gate") {
			return false
		}
		for _, gate := range s.SelectedGates {
			if gate != settings.BlackboxQAID && gate != settings.WhiteboxQAID && strings.HasSuffix(s.sourceValidationTask(task).Scope, ":"+gate) {
				return true
			}
		}
		return false
	}
	return s.FlowNodeEnabled(node)
}

func (s *State) flowNodeWasDisabled(id string) bool {
	if !s.FlowNodeEnabled(id) {
		return true
	}
	for _, applied := range s.AppliedConfigurations {
		if !applied.Bypassed && applied.Effect != nil && applied.Effect.AppliedRevision != 0 {
			if selection := applied.Configuration.FlowSelection; selection != nil && slices.Contains(selection.Disabled, id) {
				return true
			}
		}
	}
	return false
}
