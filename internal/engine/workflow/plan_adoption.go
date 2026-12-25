package workflow

import (
	"fmt"
	"maps"
	"slices"
	"strings"

	developmentplan "formal-gates/internal/engine/plan"
	"formal-gates/internal/requirement"
)

// SettledPlan is the development plan the last decision left current, kept
// until development starts from it. It answers the proposal of SourceAction;
// once a revision has the plan proposed again it answers none.
type SettledPlan struct {
	SourceAction string                             `json:"sourceAction,omitempty"`
	Proposal     *developmentplan.GranularityReview `json:"proposal"`
}

// PlanProposal is a proposed development plan and what it changes in the
// current one. The user decides it as one item.
type PlanProposal struct {
	Request      string                             `json:"request"`
	Current      *developmentplan.GranularityReview `json:"current,omitempty"`
	Proposal     *developmentplan.GranularityReview `json:"proposal"`
	Differences  []developmentplan.PlanDifference   `json:"differences"`
	Descriptions []developmentplan.PlanDifference   `json:"descriptions,omitempty"`
}

// PlanRevision is a decided plan that the revision carrying out the user's
// decisions may still change, because development has not started from it.
type PlanRevision struct {
	Action string `json:"action"`
	// Adopted is the plan development starts from unless the revision changes it.
	Adopted *developmentplan.GranularityReview `json:"adopted,omitempty"`
	// Declined is the plan the user did not choose, while the note written
	// beside that choice awaits its answer.
	Declined *developmentplan.GranularityReview `json:"declined,omitempty"`
}

// PlanNotice tells the user about a plan adopted without a question: one that
// only changes descriptions, or one revised to carry out the user's decisions,
// whose differences are those from the proposal.
type PlanNotice struct {
	Action       string                             `json:"action"`
	Plan         *developmentplan.GranularityReview `json:"plan"`
	Revised      bool                               `json:"revised,omitempty"`
	Differences  []developmentplan.PlanDifference   `json:"differences,omitempty"`
	Descriptions []developmentplan.PlanDifference   `json:"descriptions,omitempty"`
}

// planAdoptionPrefix starts the Ask that decides the proposal of one action.
const planAdoptionPrefix = reviewFindingPrefix + "plan-"

// PlanSettled reports that a plan is settled, so the requirement document's
// route draft is no longer the plan in use.
func (s *State) PlanSettled() bool {
	return s.settledPlan() != nil
}

// settledPlan is the plan the last decision left current, released or not.
func (s *State) settledPlan() *developmentplan.GranularityReview {
	if s.SettledPlan != nil {
		return s.SettledPlan.Proposal
	}
	_, released, _ := s.confirmedDevelopmentPlan()
	return released
}

// routeDraft is the route draft of the requirement document. It is the current
// plan until a plan is settled and plays no part afterwards.
func (s *State) routeDraft() *developmentplan.GranularityReview {
	if s.Validation == nil || s.settledPlan() != nil {
		return nil
	}
	draft, _ := ParseDevelopmentPlan(s.Validation.Document.Content)
	return draft
}

// currentPlan is the plan a proposal is compared with and replaces.
func (s *State) currentPlan() *developmentplan.GranularityReview {
	if settled := s.settledPlan(); settled != nil {
		return settled
	}
	return s.routeDraft()
}

// proposalSettled reports that the current plan already answers a proposal.
func (s *State) proposalSettled(action string) bool {
	return s.SettledPlan != nil && s.SettledPlan.SourceAction == action || s.AcceptedPlan != nil && s.AcceptedPlan.SourceAction == action
}

// unsettledProposal is the current proposal the current plan does not answer yet.
func (s *State) unsettledProposal() (string, *developmentplan.GranularityReview) {
	if s.SliceChild != nil || !s.FlowNodeEnabled("development") || s.developmentPlanConfirmed() {
		return "", nil
	}
	action, proposal := s.proposedPlan()
	if proposal == nil || s.proposalSettled(action) {
		return "", nil
	}
	return action, proposal
}

// settleProposedPlan settles the current proposal unless its user still has to
// decide it, or wrote a note that may ask for another plan. A review that left
// the draft it was issued with unchanged proposes nothing against a draft
// revised meanwhile.
func (e *Engine) settleProposedPlan(s *State) error {
	action, proposal := s.unsettledProposal()
	if proposal == nil {
		return nil
	}
	if developmentplan.SameWork(s.currentPlan(), proposal) {
		return s.settlePlan(action, proposal)
	}
	if result := s.Results[action]; result.Review != nil && s.settledPlan() == nil {
		issued, err := e.reviewPlanDraft(s, result)
		if err != nil {
			return err
		}
		if issued != nil && developmentplan.SameWork(issued, proposal) {
			return s.settlePlan(action, s.currentPlan())
		}
	}
	if decision, decided := s.Decisions[planAdoptionPrefix+action]; !decided || strings.TrimSpace(decision.note()) != "" {
		return nil
	}
	chosen, _ := s.chosenPlan(action, proposal)
	return s.settlePlan(action, chosen)
}

// chosenPlan is the whole plan the user's decision keeps, and the one it leaves out.
func (s *State) chosenPlan(action string, proposal *developmentplan.GranularityReview) (chosen, declined *developmentplan.GranularityReview) {
	if s.recordedChoice(planAdoptionPrefix + action).dismisses() {
		return s.currentPlan(), proposal
	}
	return proposal, s.currentPlan()
}

func (s *State) settlePlan(action string, plan *developmentplan.GranularityReview) error {
	if plan == nil {
		return validationError("需求文件里没有开发计划草案，不采纳提案就没有计划可用。请采纳提案，或在说明里写明计划怎么安排，由主代理写成草案并把 planChanged 填 true")
	}
	// Notes explain what a proposal changed; the same plan proposed again with
	// other notes stays the same contract.
	settled := *plan
	settled.Notes = nil
	s.SettledPlan = &SettledPlan{SourceAction: action, Proposal: &settled}
	return nil
}

// planNoteOwed reports a decided proposal whose note still has to be read for
// changes to the plan.
func (s *State) planNoteOwed() bool {
	if s.Phase == PhaseTerminal || s.abortRequested() {
		return false
	}
	action, _ := s.unsettledProposal()
	return strings.TrimSpace(s.Decisions[planAdoptionPrefix+action].note()) != ""
}

// planRevision presents the decided plan to the revision that carries out the
// adopted findings and the note on the plan.
func (s *State) planRevision() *PlanRevision {
	if !s.revisionOwed() {
		return nil
	}
	if s.planNoteOwed() {
		action, proposal := s.unsettledProposal()
		chosen, declined := s.chosenPlan(action, proposal)
		return &PlanRevision{Action: action, Adopted: chosen, Declined: declined}
	}
	if s.SettledPlan == nil || s.SettledPlan.SourceAction == "" {
		return nil
	}
	return &PlanRevision{Action: s.SettledPlan.SourceAction, Adopted: s.SettledPlan.Proposal}
}

// settleRevisedPlan settles the plan by the revision's answer: the document's
// draft edited to what the user decided, or without such a change the plan the
// user already has.
func (s *State) settleRevisedPlan(changed bool, document string) error {
	revision := s.planRevision()
	if revision == nil {
		return validationError("当前没有可以随本次修订改动的开发计划，不能填写 planChanged")
	}
	draft, err := ParseDevelopmentPlan(document)
	if err != nil {
		return validationReject(err)
	}
	if changed {
		if draft == nil {
			return validationError("planChanged 为 true 时，需求文件里须有改好的开发计划草案")
		}
		return s.settlePlan(revision.Action, draft)
	}
	if original, _ := ParseDevelopmentPlan(s.Validation.Document.Content); digestOfCanonical(original) != digestOfCanonical(draft) {
		return validationError("需求文件里的开发计划草案已改动，planChanged 须填 true；意见和说明没有要求改计划时请恢复草案")
	}
	return s.settlePlan(revision.Action, revision.Adopted)
}

// planAnswer is a revision's answer whether it changed the development plan.
func (s *State) planAnswer(entry ConfirmedRevision) *bool {
	if pkg := s.PendingAsks[entry.RequestID].Package; pkg != nil {
		return pkg.PlanChanged
	}
	return nil
}

// planProposal presents the current proposal while the user has to decide it.
func (s *State) planProposal() *PlanProposal {
	action, proposal := s.unsettledProposal()
	if proposal == nil || s.recordedChoice(planAdoptionPrefix+action) != "" {
		return nil
	}
	current := s.currentPlan()
	differences, descriptions := developmentplan.PlanDifferences(current, proposal)
	return &PlanProposal{Request: planAdoptionPrefix + action, Current: current, Proposal: proposal, Differences: differences, Descriptions: descriptions}
}

// planNotice presents the current plan when it answers the current proposal
// without the user having seen it.
func (s *State) planNotice() *PlanNotice {
	action, _ := s.proposedPlan()
	proposal, revision, _ := s.Results[action].planEvidence()
	if proposal == nil || s.SliceChild != nil || !s.proposalSettled(action) {
		return nil
	}
	notice := &PlanNotice{Action: action, Plan: s.settledPlan()}
	notice.Revised = slices.ContainsFunc(s.RequirementRevisions, func(entry ConfirmedRevision) bool {
		answer := s.planAnswer(entry)
		return answer != nil && *answer && entry.StateRevision > s.DispatchIssueRevisions[action]
	})
	if notice.Revised {
		notice.Differences, notice.Descriptions = developmentplan.PlanDifferences(proposal, notice.Plan)
		return notice
	}
	if s.recordedChoice(planAdoptionPrefix+action) == "" {
		_, notice.Descriptions = developmentplan.PlanDifferences(s.replacedPlan(notice.Plan, revision), notice.Plan)
	}
	if len(notice.Descriptions) == 0 {
		return nil
	}
	return notice
}

// replacedPlan is the plan a proposal of the same work replaced: an earlier
// contract, or the draft of the document revision the proposal was made for.
func (s *State) replacedPlan(plan *developmentplan.GranularityReview, revision string) *developmentplan.GranularityReview {
	if s.AcceptedPlan != nil {
		for _, id := range slices.Sorted(maps.Keys(s.AcceptedPlan.Contracts)) {
			if contract := s.AcceptedPlan.Contracts[id].Proposal; id != developmentplan.ContractDigest(plan) && developmentplan.SameWork(contract, plan) {
				return contract
			}
		}
	}
	if s.Validation != nil && s.Validation.RequirementRevision == revision {
		if draft, _ := ParseDevelopmentPlan(s.Validation.Document.Content); developmentplan.SameWork(draft, plan) {
			return draft
		}
	}
	return plan
}

// reviewPlanDraft is the route draft a review result was issued with.
func (e *Engine) reviewPlanDraft(s *State, result WorkerResult) (*developmentplan.GranularityReview, error) {
	if s.Validation == nil || result.Review.RequirementRevision == s.Validation.RequirementRevision {
		return s.routeDraft(), nil
	}
	attempt, _, err := s.workerResultExecution(&result.WorkerResultPayload)
	if err != nil || attempt.Material == nil {
		return nil, fmt.Errorf("technical review %s requires its original issued material", result.ActionID)
	}
	input, sampled := e.observation.WorkerInputs[*attempt.Material]
	if !sampled {
		if e.requiredFact.Kind == 0 {
			e.requiredFact.Kind, e.requiredFact.Material = WorkerInputFact, *attempt.Material
		}
		return nil, errFactRequired
	}
	return input.RouteDraft, nil
}

func (s *State) recordedChoice(request string) AskOptionID {
	return s.Decisions[request].Choice
}

// adoptedPlanTopology validates the exact layout and responsibilities of a main plan.
func (s *State) adoptedPlanTopology(plan *developmentplan.GranularityReview) (*TopologyBinding, error) {
	topology, err := developmentplan.DevelopmentTopology(plan)
	if err != nil {
		return nil, RejectPlanValidation(err)
	}
	// Supplemental coverage duties remain on their units; primary AC owners
	// refer only to acceptance conditions in the confirmed document.
	if s.Validation != nil {
		points, _ := requirement.ProjectPoints(s.Validation.Document)
		topology.ACOwners = slices.DeleteFunc(topology.ACOwners, func(owner developmentplan.ACOwner) bool {
			return !slices.ContainsFunc(points, func(point requirement.Point) bool { return point.ID == owner.AC })
		})
	}
	binding, err := s.topologyBinding(&topology)
	if err != nil {
		return nil, err
	}
	if n := len(s.RequirementRevisions); s.mergeMaster() && n > 0 {
		entry := s.RequirementRevisions[n-1]
		if slices.Contains(entry.DecidedScope, "route") && !slices.Contains(entry.DecidedScope, "topology") {
			if digestOfCanonical(binding) != digestOfCanonical(s.Topology) {
				return nil, validationError("重新编排计划必须保留已确认的拓扑和分片责任")
			}
			binding = s.Topology
		}
	}
	projected := *s
	projected.Topology = binding
	if binding.Decision == developmentplan.TopologySplit {
		if err := projected.validateSplitPlan(plan); err != nil {
			return nil, err
		}
	}
	if err := projected.validatePlanRequirementCoverage(plan, true); err != nil {
		return nil, err
	}
	return binding, RejectPlanValidation(developmentplan.ValidateProjectChecks(plan))
}

// adoptDevelopmentPlan settles the proposal the response decides and checks that
// the current plan fits the requirement. With release, development starts from
// the plan once every review and revision before it is complete.
func (e *Engine) adoptDevelopmentPlan(s *State, decisions []DecidePayload, release bool) error {
	if err := e.settleProposedPlan(s); err != nil {
		return err
	}
	action, proposal := s.proposedPlan()
	if proposal == nil || s.SliceChild != nil || !s.FlowNodeEnabled("development") || s.developmentPlanConfirmed() || !s.proposalSettled(action) {
		return nil
	}
	ready := pipelineEnabled(e.cfg.Definition) && s.PreDevelopmentReviewsSatisfied() && s.readinessPreparationReady()
	deciding := slices.ContainsFunc(decisions, func(d DecidePayload) bool {
		return strings.HasPrefix(string(d.Request), planAdoptionPrefix)
	})
	if !ready && !deciding {
		return nil
	}
	plan := s.settledPlan()
	binding, err := s.adoptedPlanTopology(plan)
	if err != nil {
		if deciding {
			return validationError("所选的开发计划不能用于当前需求：" + err.Error() + "。请改选，或在说明里写明计划怎么改")
		}
		return validationError("开发计划不能用于当前需求：" + err.Error() + "。请改正需求文件里的开发计划草案后重新交回")
	}
	if !release || !ready {
		return nil
	}
	s.Topology = binding
	if err := e.confirmConfiguredRoute(s); err != nil {
		return err
	}
	s.acceptDevelopmentPlan(plan, action)
	s.SettledPlan = nil
	s.routingReleasedCapacity = true
	return nil
}

// confirmConfiguredRoute confirms the route of a bound development topology
// with the gates of the run's current configuration.
func (e *Engine) confirmConfiguredRoute(s *State) error {
	gates, err := e.configurationGates(s)
	if err != nil {
		return err
	}
	before := s.validationRouteDigest(true)
	s.selectConfiguration(s.AppliedConfiguration(), gates)
	s.RouteConfirmed = true
	if before != s.validationRouteDigest(true) {
		e.rebindValidationRoute(s)
	}
	return nil
}
