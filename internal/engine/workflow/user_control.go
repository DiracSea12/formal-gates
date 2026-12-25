package workflow

import (
	"slices"

	"formal-gates/internal/engine/review"
)

// UserControlRequired classifies operations by their workflow effect. Host
// permission policy does not grant authority to request or approve them.
func (s *State) UserControlRequired(event Event) bool {
	if event.Request != nil {
		for _, decision := range event.Request.Additional {
			if s.UserControlRequired(Event{Decide: &decision}) {
				return true
			}
		}
	}
	if event.Decide != nil {
		for _, decision := range event.Decide.Additional {
			if s.UserControlRequired(Event{Decide: &decision}) {
				return true
			}
		}
	}
	if event.Observation != nil && event.Observation.Review != nil && event.Observation.Review.InvalidReason != "" {
		return true
	}
	control := ControlKind("")
	var validation *ValidationRequest
	var change *RequirementDecisionPackage
	if event.Request != nil {
		control = event.Request.Control
		validation, change = event.Request.Validation, event.Request.Package
	}
	if event.Decide != nil {
		ask := s.PendingAsks[string(event.Decide.Request)]
		control, validation = ask.Control, ask.Validation
		if event.Decide.Choice == requirementProceedOption {
			change = ask.Package
		}
	}
	switch control {
	case ControlRequestRequirementChange:
		if event.Request != nil && change == nil {
			// Opening a revision commits none; the user's decisions already owe one.
			if s.revisionOwed() {
				return false
			}
		}
		return !s.adoptedFindingRevision(change)
	case ControlContinueNode, ControlReset, ControlAbort, ControlReviewFindingDecision:
		return true
	case ControlValidation:
		if validation != nil {
			switch validation.Kind {
			case validationRequestThaw, validationRequestQAArtifactRepair, validationRequestDispose:
				return true
			}
		}
		if event.Decide != nil {
			switch event.Decide.Choice {
			case "waive", "skip", "requirement", "abort":
				return true
			}
			if event.Decide.Validation != nil {
				switch event.Decide.Validation.Remedy {
				case validationRequestRequestRequirementChange, "DISMISS":
					return true
				}
			}
		}
	case ControlRecovery:
		return event.Decide != nil && event.Decide.Choice == "abort"
	}
	return false
}

// adoptedFindingRevision reports a revision that only carries out what the user
// already decided in the window: adopted findings and the note on the plan.
// Adopting a finding of any severity agreed to its suggested change and to the
// redo the rules require for it, so carrying it out is not asked again. Redo
// beyond that and discarding issued work remain the user's decision.
func (s *State) adoptedFindingRevision(change *RequirementDecisionPackage) bool {
	if !s.RequirementFindingsAdopted(change) {
		return false
	}
	required := s.RequiredRequirementRedo(*change)
	further := func(item string) bool {
		return !slices.Contains(required, item)
	}
	discards := func(choices []RequirementWorkDecision) bool {
		return slices.ContainsFunc(choices, func(choice RequirementWorkDecision) bool {
			return choice.Disposition == RequirementWorkRedo && choice.Work.IssuedRevision != 0
		})
	}
	return !slices.ContainsFunc(requirementRedoScope(*change), further) && !discards(change.WorkDecisions) &&
		!slices.ContainsFunc(change.Children, func(child ChildRequirementDecision) bool { return discards(child.WorkDecisions) })
}

// RequirementFindingsAdopted checks the revision's review source against the
// current user dispositions. It does not authorize the revision's effects. The
// note on the development plan asks for no other meaning of the requirement.
func (s *State) RequirementFindingsAdopted(change *RequirementDecisionPackage) bool {
	if change == nil || len(change.FindingDigests) == 0 && (change.PlanChanged == nil || change.Classification != RequirementClassificationPreserved) || change.Source != RequirementSourceReviewFindingP1 && change.Source != RequirementSourceReviewFindingP2 || s.advisoryRequirementPackage(change) {
		return false
	}
	for _, digest := range change.FindingDigests {
		if _, decision, _, found := review.FindingDecision(s.ReviewSeries, digest); !found || decision != "CONFIRM" && decision != "RESEVERITIZE" {
			return false
		}
	}
	return true
}

// RedoesWork reports whether any decision discards its work.
func RedoesWork(choices []RequirementWorkDecision) bool {
	return slices.ContainsFunc(choices, func(choice RequirementWorkDecision) bool { return choice.Disposition == RequirementWorkRedo })
}

// Redoes reports whether a child decision discards any of its results.
func (d ChildRequirementDecision) Redoes() bool {
	return d.RouteDisposition == RequirementWorkRedo || d.ReceiptDisposition == RequirementWorkRedo || d.CandidateDisposition == RequirementWorkRedo || RedoesWork(d.WorkDecisions)
}

// NodeCompleted reports whether the business node has already produced its
// accepted result, so returning to it discards completed work. A node kind
// without a recorded result here is never completed.
func (s *State) NodeCompleted(node BusinessNode) bool {
	switch node.Kind {
	case "intake":
		return s.IntakeReceipt != nil
	case "product-review":
		return s.ReviewSeries.ProductReview.FirstPass
	case "start-readiness":
		return s.ReviewSeries.StartReadiness.FirstPass
	case "topology":
		return s.Topology != nil
	case "route":
		return s.RouteConfirmed
	case "candidate":
		return s.Validation != nil && s.Validation.Candidate != nil
	case "qa-review":
		return s.Validation != nil && s.Validation.Sets[node.Mode] != nil && s.Validation.Sets[node.Mode].Status == validationFrozen
	case "slice-ready":
		return s.SliceReceipt != nil
	}
	return false
}
