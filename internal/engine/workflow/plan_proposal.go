package workflow

import developmentplan "formal-gates/internal/engine/plan"

func (s *State) validatePlanProposal(draft, proposal *developmentplan.GranularityReview, actionID string, unresolved *developmentplan.ProposalReferences) error {
	previous, redo := s.planBase(actionID)
	var references *developmentplan.ProposalReferences
	if redo != nil {
		references = redo.UnresolvedReferences
	}
	return RejectPlanValidation(developmentplan.ValidatePlanProposal(previous, draft, proposal, redo != nil, references, unresolved))
}
