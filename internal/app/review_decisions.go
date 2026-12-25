package app

import (
	"errors"
	"fmt"
	"slices"

	"formal-gates/internal/engine/workflow"
)

type PreparedControlDecision struct {
	Control workflow.ControlKind
	Preview ControlCandidate
	Options []workflow.AskOption
}

type DecisionChannel uint8

const (
	DecisionConversation DecisionChannel = iota
	DecisionTerminal
	DecisionNativeForm
)

// PrepareControlDecisionGroup offers the current Asks for a single decision.
// A recovery choice is offered automatically only when the main conversation
// can display the question and collect an explicit answer.
func (f *Application) PrepareControlDecisionGroup(run Run, selected *ControlCandidate, channel DecisionChannel) ([]PreparedControlDecision, error) {
	if len(run.PendingAsks) == 0 {
		return nil, nil
	}
	unlock, err := f.acquireControlReadWindow()
	if err != nil {
		return nil, err
	}
	defer unlock()
	return f.prepareControlDecisionGroup(run, selected, channel)
}

func (f *Application) prepareControlDecisionGroup(run Run, selected *ControlCandidate, channel DecisionChannel) ([]PreparedControlDecision, error) {
	if len(run.PendingAsks) == 0 {
		return nil, nil
	}
	snapshot, err := f.engine.Load()
	if err != nil {
		return nil, err
	}
	state := snapshot.State
	automatic := selected == nil && (channel != DecisionTerminal || len(run.PendingAsks) == 1)
	var explicitRequest *workflow.RequestPayload
	var selectedAsk workflow.RequestID
	var pending []PreparedControlDecision
	if selected != nil {
		explicitRequest = selected.Event.Request
		if explicitRequest != nil {
			// The form adopts the request or, where its Ask offers it, keeps the current run.
			options := slices.Clone(explicitRequest.Options)
			for _, ask := range run.PendingAsks {
				if ask.RequestID == string(explicitRequest.Request) {
					options = slices.Clone(ask.Options)
				}
			}
			for i, id := range []workflow.AskOptionID{"proceed", "abort"}[:len(options)] {
				options[i].ID = id
			}
			pending = append(pending, PreparedControlDecision{Control: explicitRequest.Control, Preview: *selected, Options: options})
		} else if selected.Event.Decide != nil {
			selectedAsk = selected.Event.Decide.Request
		}
	}
	var offers []workflow.DecidePayload
	for index, ask := range run.PendingAsks {
		request := workflow.RequestID(ask.RequestID)
		if len(ask.Options) == 0 || explicitRequest != nil && (request == explicitRequest.Request || ask.RequestID == string(selected.Event.ID)) {
			continue
		}
		validationChoice := false
		switch ask.Control {
		case workflow.ControlReviewFindingDecision:
		case workflow.ControlRecovery:
			if automatic && channel != DecisionNativeForm {
				continue
			}
		case workflow.ControlValidation:
			validationChoice = len(ask.Options) > 2 || len(ask.Targets) != 0 || len(ask.Validation.Remedies) > 1
			if automatic && (channel == DecisionConversation || !validationChoice) {
				continue
			}
		case workflow.ControlRequestRequirementChange:
			if !hasBoundRequirementDecision(run, ask) {
				continue
			}
			if automatic {
				conversation, err := f.requirementConversationEligible(state, ask.RequestID)
				if err != nil {
					return nil, err
				}
				if conversation || !f.pendingUserControlRequest(state, ask.RequestID) {
					continue
				}
			}
		case workflow.ControlContinueNode, workflow.ControlReset:
			if !f.pendingUserControlRequest(state, ask.RequestID) {
				continue
			}
		default:
			if automatic {
				continue
			}
		}
		options := ask.Options
		input := ControlInput{Ask: index + 1}
		var preview ControlCandidate
		if ask.Control == workflow.ControlReviewFindingDecision {
			input.Choice = "CONFIRM"
			options = []workflow.AskOption{{ID: "CONFIRM", Label: "采纳"}, {ID: "DISMISS", Label: "不采纳"}}
		}
		switch {
		case request == selectedAsk:
			preview = *selected
		case ask.Control == workflow.ControlReviewFindingDecision, ask.Control == workflow.ControlRecovery, validationChoice:
			preview = ControlCandidate{Root: f.root, Input: input, Run: run, Event: workflow.Event{Decide: &workflow.DecidePayload{Request: request}}}
		default:
			input.Choice = string(options[0].ID)
			// A sole requirement decision presents its current evidence before
			// preparing adoption, including when the original file must be restored.
			if ask.Control == workflow.ControlRequestRequirementChange && len(run.PendingAsks) == 1 && automatic {
				preview = ControlCandidate{Root: f.root, Input: input, Run: run, Event: workflow.Event{Decide: &workflow.DecidePayload{Request: request}}}
				break
			}
			preview, err = f.prepareControl(input, run)
			if err != nil {
				return nil, err
			}
		}
		if automatic && (ask.Control == workflow.ControlContinueNode || ask.Control == workflow.ControlReset || ask.Control == workflow.ControlReviewFindingDecision && channel == DecisionConversation) {
			err := f.validateConversationControl(state, preview.Event)
			var window *UserWindowRequired
			if !errors.As(err, &window) {
				if err != nil {
					return nil, err
				}
				continue
			}
		}
		pending = append(pending, PreparedControlDecision{Control: ask.Control, Preview: preview, Options: options})
		if ask.Control == workflow.ControlValidation {
			offers = append(offers, *preview.Event.Decide)
		}
	}
	conflicting := state.ConflictingDecisionRequests(offers, selectedAsk)
	pending = slices.DeleteFunc(pending, func(item PreparedControlDecision) bool {
		decision := item.Preview.Event.Decide
		return decision != nil && conflicting[decision.Request]
	})
	return pending, nil
}

func (ask PendingAskFace) validationTargets(choice workflow.AskOptionID, input *ValidationControlInput) ([]string, error) {
	available := ask.Targets[choice]
	if input == nil || len(input.Obligations)+len(input.TargetPositions) == 0 {
		selected, ok := choice.DefaultTargets(available)
		if !ok {
			return nil, fmt.Errorf("%s requires targets", choice)
		}
		return selected, nil
	}
	targets := input.Obligations
	if len(input.TargetPositions) != 0 {
		selected, err := selectStrings(available, input.TargetPositions, "检查项")
		if err != nil {
			return nil, err
		}
		targets = selected
	}
	for i, target := range targets {
		if !slices.Contains(available, target) || slices.Contains(targets[:i], target) {
			return nil, fmt.Errorf("invalid target %q for %s", target, choice)
		}
	}
	return targets, nil
}

func hasBoundRequirementDecision(run Run, ask PendingAskFace) bool {
	pending := run.PendingRequirementAsk
	return pending != nil && pending.RequestID == ask.RequestID && pending.Package != nil
}

// PrepareControlDecisions prepares one response to the displayed Asks. Its
// submission compares the displayed content with the current run.
func (f *Application) PrepareControlDecisions(displayed Run, inputs []ControlInput) (ControlCandidate, error) {
	unlock, err := f.acquireControlReadWindow()
	if err != nil {
		return ControlCandidate{}, err
	}
	defer unlock()
	return f.prepareControlDecisions(displayed, inputs)
}

func (run Run) pendingAsk(request workflow.RequestID) PendingAskFace {
	for _, ask := range run.PendingAsks {
		if ask.RequestID == string(request) {
			return ask
		}
	}
	return PendingAskFace{}
}

func (candidate ControlCandidate) controlConfiguration(selection workflow.ConfigurationSelection) workflow.ConfigurationSelection {
	return candidate.Event.ControlConfiguration(selection, func(request workflow.RequestID) workflow.ControlKind {
		return candidate.Run.pendingAsk(request).Control
	})
}

func controlAskEffect(ask PendingAskFace) PendingAskFace {
	ask.Token = ""
	if ask.Validation != nil {
		value := *ask.Validation
		value.StateRevision, value.Summary = 0, nil
		ask.Validation = &value
	}
	return ask
}

func controlDecisionEffect(decision workflow.DecidePayload) string {
	decision.Token = ""
	if decision.Continuation != nil {
		value := *decision.Continuation
		value.FreshnessToken = ""
		decision.Continuation = &value
	}
	if decision.Validation != nil {
		value := *decision.Validation
		value.StateRevision = 0
		decision.Validation = &value
	}
	return controlDigest(decision)
}

// PrepareRequestedDecisions keeps the complete displayed request and adds the
// answers to the other displayed Asks to its atomic adoption transaction.
func (f *Application) PrepareRequestedDecisions(original ControlCandidate, inputs []ControlInput, userInput *workflow.ControlUserInput) (ControlCandidate, error) {
	if original.Event.Request == nil || original.Event.Request.Adoption == nil {
		return ControlCandidate{}, fmt.Errorf("合并修订决定需要原完整修订候选")
	}
	others, err := f.PrepareControlDecisions(original.Run, inputs)
	if err != nil {
		return ControlCandidate{}, err
	}
	candidate, request := original, *original.Event.Request
	request.Adoption = &workflow.ControlAdoption{Reason: request.Adoption.Reason, UserInput: userInput}
	request.Additional = others.Event.ControlDecisions()
	request.Additional[0].Additional = nil
	candidate.nativeInput, candidate.Event.Request = userInput, &request
	if candidate.Intake == nil {
		candidate.Intake, candidate.ReviewDelta = others.Intake, others.ReviewDelta
	}
	if candidate.Event, err = candidate.Event.WithOriginalRequest(original.Event); err != nil {
		return ControlCandidate{}, err
	}
	return candidate, candidate.Event.Validate()
}

func (f *Application) prepareControlDecisions(run Run, inputs []ControlInput) (ControlCandidate, error) {
	if len(inputs) == 0 {
		return ControlCandidate{}, fmt.Errorf("待办决定不能为空")
	}
	// The material owner remains the primary decision for evidence admission.
	inputs = slices.Clone(inputs)
	slices.SortStableFunc(inputs, func(a, b ControlInput) int {
		priority := func(input ControlInput) int {
			if input.Ask > 0 && input.Ask <= len(run.PendingAsks) && run.PendingAsks[input.Ask-1].Control == workflow.ControlRequestRequirementChange {
				return -1
			}
			return 0
		}
		return priority(a) - priority(b)
	})
	var combined ControlCandidate
	for index, input := range inputs {
		candidate, err := f.prepareControl(input, run)
		if err != nil {
			return ControlCandidate{}, err
		}
		decision := candidate.Event.Decide
		if decision == nil {
			return ControlCandidate{}, fmt.Errorf("批量处置只能回答原待办")
		}
		if index == 0 {
			combined = candidate
		} else {
			combined.Event.Decide.Additional = append(combined.Event.Decide.Additional, *decision)
		}
	}
	if len(inputs) > 1 {
		identityEvent := combined.Event
		decisions := identityEvent.ControlDecisions()
		for index := range decisions {
			decisions[index].UserInput = nil
		}
		decisions[0].Additional = decisions[1:]
		identityEvent.Decide = &decisions[0]
		combined.Event.ID = workflow.EventID("control:" + controlDigest(struct {
			Run      string
			Revision uint64
			Event    workflow.Event
		}{run.RunID, run.Revision, identityEvent}))
	}
	return combined, combined.Event.Validate()
}

// DecisionEffectDigest identifies the displayed pending question and selected effect,
// without invalidating it solely because an independent commit advanced the run.
func (candidate ControlCandidate) DecisionEffectDigest() string {
	decision := *candidate.Event.Decide
	return controlDigest(struct {
		Ask           PendingAskFace
		Effect        string
		Configuration workflow.ConfigurationSelection
		Requirement   string
	}{controlAskEffect(candidate.Run.pendingAsk(decision.Request)), controlDecisionEffect(decision), candidate.controlConfiguration(candidate.Run.Configuration), candidate.Run.Review.RequirementRevision})
}
