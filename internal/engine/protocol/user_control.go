package protocol

// UserControlRequired classifies operations by their workflow effect. Host
// permission policy does not grant authority to request or approve them.
func (s *State) UserControlRequired(event Event) bool {
	if event.Observation != nil && event.Observation.Review != nil && event.Observation.Review.InvalidReason != "" {
		return true
	}
	control := ControlKind("")
	var validation *ValidationRequest
	if event.Request != nil {
		control = event.Request.Control
		validation = event.Request.Validation
	}
	if event.Decide != nil {
		ask := s.PendingAsks[string(event.Decide.Request)]
		control, validation = ask.Control, ask.Validation
	}
	switch control {
	case ControlContinueNode, ControlReset, ControlAbort, ControlRequestRequirementChange, ControlReviewFindingDecision:
		return true
	case ControlValidation:
		if validation != nil {
			switch validation.Kind {
			case CheckFullTests, "THAW", "QA_ARTIFACT_REPAIR", "DISPOSE":
				return true
			}
		}
		if event.Decide != nil {
			switch event.Decide.Choice {
			case "waive", "skip", "redesign", "requirement", "abort":
				return true
			}
			if event.Decide.Validation != nil {
				switch event.Decide.Validation.Remedy {
				case "REQUEST_REQUIREMENT_CHANGE", "QA_ARTIFACT_REPAIR", "DISMISS":
					return true
				}
			}
		}
	case ControlRecovery:
		return event.Decide != nil && event.Decide.Choice == "abort"
	}
	return false
}
