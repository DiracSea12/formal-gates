package app

import (
	"fmt"

	"formal-gates/internal/engine/workflow"
)

// rebindControl carries a displayed decision over to the current run. The run
// may advance while the user decides, but the content the user saw must still
// hold: the requirement, the configuration and the decision's own effect. A
// changed content goes back to the user. Every submission channel uses this rule.
func (f *Application) rebindControl(snapshot workflow.Snapshot, original ControlCandidate) (workflow.Event, error) {
	event := original.Event
	if event.Observation != nil {
		// The engine binds an operator fact to its original result.
		return event, nil
	}
	if err := original.scopeCurrent(snapshot.State); err != nil {
		return event, err
	}
	run, err := f.project(&snapshot)
	if err != nil {
		return event, err
	}
	decisions := append([]workflow.DecidePayload{}, event.ControlDecisions()...)
	for i := range decisions {
		decisions[i].Additional = nil
		if err := f.rebindDecision(snapshot, run, original.Run, &decisions[i]); err != nil {
			return event, err
		}
		if decisions[i].Reset != nil {
			reset, err := f.rebindReset(snapshot, original.Run.pendingAsk(decisions[i].Request))
			if err != nil {
				return event, err
			}
			event = event.WithResetPreview(reset)
		}
	}
	if event.Request != nil {
		request, err := f.rebindRequest(snapshot, run, original)
		if err != nil {
			return event, err
		}
		request.Additional = decisions
		event.Request = &request
	} else {
		decisions[0].Additional = decisions[1:]
		event.Decide = &decisions[0]
	}
	return event.WithOriginalRequest(original.Event)
}

func staleControl(detail string) error {
	return &workflow.RejectedError{Code: workflow.CodeStaleFreshness, Detail: detail}
}

// scopeCurrent requires the requirement, delivery and configuration the
// decision was displayed with.
func (candidate ControlCandidate) scopeCurrent(state *workflow.State) error {
	displayed, current := candidate.controlConfiguration(candidate.Run.Configuration), candidate.controlConfiguration(state.EffectiveConfiguration())
	switch {
	case state.RequirementRevision() != candidate.Run.Review.RequirementRevision:
		return staleControl("待决定的需求已变化，请重新查看后决定")
	case state.PromotedSnapshot() != candidate.Run.PromotedSnapshot:
		return staleControl("交付快照已变化，请重新查看后决定")
	case controlDigest(displayed) != controlDigest(current):
		return staleControl("保存配置已变化，请重新查看后决定")
	}
	return nil
}

func (f *Application) rebindDecision(snapshot workflow.Snapshot, run, displayed Run, decision *workflow.DecidePayload) error {
	token, err := snapshot.Freshness(decision.Request)
	if err != nil {
		return err
	}
	ask := displayed.pendingAsk(decision.Request)
	if controlDigest(controlAskEffect(ask)) != controlDigest(controlAskEffect(run.pendingAsk(decision.Request))) {
		return staleControl("原待办的选项或影响已变化，请重新查看后决定")
	}
	decision.Token = token
	if review := decision.Review; review != nil && review.Correction != nil {
		binding, found := snapshot.State.ReviewFindingBinding(string(decision.Request))
		binding.Decision, binding.Reason = review.Correction.Decision, review.Correction.Reason
		binding.ExpectedEffectiveRevision = review.Correction.ExpectedEffectiveRevision
		if !found || binding != *review.Correction {
			return staleControl("原审查意见或开发计划提案已变化，请重新查看后决定")
		}
	}
	if ask.Control == workflow.ControlSelectRoute && controlDigest(run.Review.ReadinessProposal) != controlDigest(displayed.Review.ReadinessProposal) {
		return staleControl("原开发计划已变化，请重新查看后决定")
	}
	if decision.Continuation != nil {
		if err := f.continuationCurrent(*ask.Continuation); err != nil {
			return err
		}
		continuation := *decision.Continuation
		continuation.FreshnessToken = token
		decision.Continuation = &continuation
	}
	if decision.Validation != nil {
		validation := *decision.Validation
		validation.StateRevision = snapshot.Revision
		decision.Validation = &validation
	}
	return nil
}

func (f *Application) rebindReset(snapshot workflow.Snapshot, ask PendingAskFace) (workflow.ResetPreview, error) {
	current, _, err := f.currentResetPreview(snapshot)
	if err != nil {
		return current, err
	}
	if err := ask.Reset.ValidateEffect(current); err != nil {
		return current, staleControl(err.Error())
	}
	return current, nil
}

// rebindRequest rebinds the requests whose effect is displayed before their Ask
// exists. The engine binds every other request to its scope when it is admitted.
func (f *Application) rebindRequest(snapshot workflow.Snapshot, run Run, original ControlCandidate) (workflow.RequestPayload, error) {
	request := *original.Event.Request
	switch {
	case request.Package != nil:
		return f.rebindRevision(snapshot, run, original)
	case request.Continuation != nil:
		return request, f.rebindContinuation(run, original)
	case request.AdoptsQAArtifactRepair():
		return request, snapshot.CheckQAArtifactRepairPreview(request.Validation)
	}
	return request, nil
}

// rebindRevision prepares the user's same answer against the current work.
func (f *Application) rebindRevision(snapshot workflow.Snapshot, run Run, original ControlCandidate) (workflow.RequestPayload, error) {
	request, displayed := *original.Event.Request, *original.Event.Request.Package
	if request.Request != "" {
		var err error
		if request.Token, err = snapshot.Freshness(request.Request); err != nil {
			return request, err
		}
	}
	input := *original.Input.Requirement
	if input.Revisions != nil && original.Run.revisionDigest() != run.revisionDigest() {
		return request, staleControl("修订要处理的意见已变化，请重新查看后决定")
	}
	input.Work = rebindWork(input.Work, displayed.WorkDecisions, run.RequirementWork)
	if len(input.Children) != 0 {
		children, err := f.requirementChildren(snapshot.State, nil, nil, nil)
		if err != nil {
			return request, err
		}
		input.Children = rebindChildren(input.Children, displayed.Children, children)
	}
	current, _, _, err := f.prepareRequirementChange(run, input)
	if err != nil {
		return request, staleControl(fmt.Sprintf("修订的材料或工作已变化，请重新查看后决定：%v", err))
	}
	if displayed.EffectDigest() != current.EffectDigest() {
		return request, staleControl("修订的材料、含义或重做范围已变化，请重新查看后决定")
	}
	request.Package = &current
	return request, nil
}

// rebindWork keeps each stated disposition on the work the user saw at its position.
func rebindWork(choices []WorkChoice, displayed []workflow.RequirementWorkDecision, current []workflow.RequirementWork) []WorkChoice {
	stated := map[workflow.TaskKey]WorkChoice{}
	for i, choice := range choices {
		stated[displayed[i].Work.Task] = choice
	}
	rebound := make([]WorkChoice, len(current))
	for i, work := range current {
		rebound[i] = stated[work.Task]
	}
	return rebound
}

// rebindChildren does the same for the children and the work inside each one.
func rebindChildren(choices []ChildChoice, displayed, current []workflow.ChildRequirementDecision) []ChildChoice {
	rebound := make([]ChildChoice, len(current))
	for i, child := range current {
		for j, choice := range choices {
			if displayed[j].ChildRunID != child.ChildRunID {
				continue
			}
			var work []workflow.RequirementWork
			for _, item := range child.WorkDecisions {
				work = append(work, item.Work)
			}
			choice.Work = rebindWork(choice.Work, displayed[j].WorkDecisions, work)
			rebound[i] = choice
		}
	}
	return rebound
}

func (f *Application) rebindContinuation(run Run, original ControlCandidate) error {
	if controlDigest(run.Review.ReadinessProposal) != controlDigest(original.Run.Review.ReadinessProposal) {
		return staleControl("节点继续绑定的计划已变化，请重新查看后决定")
	}
	if confirmedContinuation(run) != confirmedContinuation(original.Run) {
		return staleControl("已确认另一次节点继续，请重新查看当前流程")
	}
	return f.continuationCurrent(*original.Continuation)
}

func confirmedContinuation(run Run) string {
	if run.NodeContinuation == nil {
		return ""
	}
	return run.NodeContinuation.Receipt.EventID
}

// continuationCurrent previews the displayed target now and requires the same effect.
func (f *Application) continuationCurrent(displayed workflow.NodeContinuationPreview) error {
	current, err := f.engine.NodeContinuationPreview(displayed.To.ID)
	if err == nil {
		err = displayed.ValidateEffect(current)
	}
	if err != nil {
		return staleControl(err.Error())
	}
	return nil
}
