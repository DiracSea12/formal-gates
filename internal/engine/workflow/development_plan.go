package workflow

import (
	"fmt"
	"maps"
	"slices"
	"strings"

	"formal-gates/internal/engine/definition"
	developmentplan "formal-gates/internal/engine/plan"
	"formal-gates/internal/engine/review"
)

// DevelopmentStarted projects current or explicitly carried issued work.
// Completed work retains its binding; obsolete and replaced duties do not.
func (s *State) DevelopmentStarted() bool {
	for action, binding := range s.DispatchBindings {
		if binding.PlanRequest == "" || binding.BatchID == "" {
			continue
		}
		if _, obsolete := s.ObsoleteActions[action]; obsolete {
			continue
		}
		current, _ := s.requirementWorkReplacement(binding.Task)
		if current != binding.Task {
			continue
		}
		if binding.RequirementRevision == s.RequirementRevision() || s.validationWorkCarryAuthorized(action, binding.Task) {
			return true
		}
	}
	return false
}

// AcceptedPlan owns the current contract and the contracts that issued work
// can still reference after a replan.
type AcceptedPlan struct {
	Current      string                          `json:"current"`
	SourceAction string                          `json:"sourceAction,omitempty"`
	Contracts    map[string]AcceptedPlanContract `json:"contracts"`
}

type AcceptedPlanContract struct {
	Proposal            *developmentplan.GranularityReview `json:"proposal"`
	RequirementRevision string                             `json:"requirementRevision"`
}

type DevelopmentInput struct {
	Batch        developmentplan.DevelopmentBatch `json:"batch"`
	Dependencies map[string]WorkerResult          `json:"dependencies"`
	Result       *WorkerResult                    `json:"result,omitempty"`
	// Checks uses Batch.Checks positions; nil entries have no receipt.
	Checks []*CheckEvidence `json:"checks,omitempty"`
	// Superseded is the redone writer's unfinished edits, for reference only.
	Superseded *SupersededEdits `json:"superseded,omitempty"`
	// Retained names the files of the replaced delivery of this batch that the
	// workspace still holds.
	Retained []string `json:"retained,omitempty"`
}

func (s *State) readinessProposal() (string, *developmentplan.GranularityReview) {
	if s.effectivePass(s.ReviewSeries.StartReadiness) {
		if action, plan := s.readinessCandidatePlan(); plan != nil {
			return action, plan
		}
	}
	if !s.FlowNodeEnabled("start-readiness") {
		return s.preparedDevelopmentPlan()
	}
	return "", nil
}

// proposedPlan is the current proposal while its review findings may still
// await the user's disposition.
func (s *State) proposedPlan() (string, *developmentplan.GranularityReview) {
	if !s.FlowNodeEnabled("start-readiness") {
		return s.preparedDevelopmentPlan()
	}
	series := s.ReviewSeries.StartReadiness
	if series.FreshOwed || !s.confirmedRequirementRevision(series.Effective.RequirementRevision) || s.reviewVerificationPending(review.StartReadiness) || review.ResultExcluded(series, series.Effective.ResultDigest) {
		return "", nil
	}
	return s.readinessCandidatePlan()
}

func (s *State) readinessCandidatePlan() (string, *developmentplan.GranularityReview) {
	series := s.ReviewSeries.StartReadiness
	for _, candidate := range series.RawCandidates {
		if candidate.ResultDigest != series.Effective.ResultDigest {
			continue
		}
		result := s.Results[candidate.DispatchID]
		if result.Review != nil && result.Review.Action == review.StartReadiness {
			return candidate.DispatchID, result.Review.GranularityReview
		}
	}
	return "", nil
}

// planBase is the plan a planning role revises: the settled one, or before any
// plan is settled the previous proposal.
func (s *State) planBase(actionID string) (*developmentplan.GranularityReview, *PlanRedo) {
	previous, redo := s.planRedo(actionID)
	if redo == nil {
		previous = s.settledPlan()
	}
	return previous, redo
}

// planRedo selects the settled plan or the latest reusable admitted proposal, and
// after it the parsed rejected ones. Parsed revisions must preserve the incremental contract and explicitly correct
// unresolved references; P0/P1 requires a complete review instead.
func (s *State) planRedo(actionID string) (*developmentplan.GranularityReview, *PlanRedo) {
	series := s.ReviewSeries.StartReadiness
	var previous *developmentplan.GranularityReview
	var redo *PlanRedo
	fullReview := false
	for i := len(series.RawCandidates) - 1; i >= 0; i-- {
		candidate := series.RawCandidates[i]
		if candidate.DispatchID == actionID || review.ResultExcluded(series, candidate.ResultDigest) {
			continue
		}
		evidence := s.Results[candidate.DispatchID].Review
		if candidate.RawStatus != OutcomePass || evidence == nil || evidence.GranularityReview == nil {
			fullReview = true
			break
		}
		previous, redo = evidence.GranularityReview, &PlanRedo{Revision: candidate.RequirementRevision, DispatchID: candidate.DispatchID}
		break
	}
	for id, result := range s.Results {
		if _, obsolete := s.ObsoleteActions[id]; obsolete {
			continue
		}
		if fullReview || id == actionID || result.Validation == nil || result.Validation.Binding.Task.Step != definition.DevelopmentPlanStep || result.Validation.GranularityReview == nil {
			continue
		}
		if redo != nil && s.DispatchIssueRevisions[id] <= s.DispatchIssueRevisions[redo.DispatchID] {
			continue
		}
		previous, redo = result.Validation.GranularityReview, &PlanRedo{Revision: result.Validation.Binding.RequirementRevision, DispatchID: id}
	}
	if settled := s.settledPlan(); redo != nil && settled != nil {
		previous = settled
	}
	var rejected []RejectedResult
	if pending, ok := s.PendingActions()[actionID]; ok {
		prior := s.ActiveAttempts()[pending.Task].PreviousAction
		for prior != "" {
			value, ok := s.RejectedResults[prior]
			if !ok || value.Task != pending.Task {
				break
			}
			rejected = append(rejected, value)
			predecessor := ""
			for id, obsolete := range s.ObsoleteActions {
				if obsolete.ReplacedBy == prior && obsolete.Task == pending.Task {
					predecessor = id
					break
				}
			}
			prior = predecessor
		}
	}
	for i := len(rejected) - 1; i >= 0; i-- {
		record := rejected[i]
		proposal, revision, findings := record.Payload.planEvidence()
		blocking := slices.ContainsFunc(findings, func(finding review.Finding) bool { return finding.Severity == "P0" || finding.Severity == "P1" })
		if blocking {
			previous, redo = nil, nil
			fullReview = true
			continue
		}
		if proposal == nil {
			continue
		}
		if previous != nil {
			if developmentplan.ValidateIncrementalPlan(previous, proposal) != nil || developmentplan.ValidateReferenceCorrections(previous, proposal, redo.UnresolvedReferences, record.Payload.UnresolvedReferences) != nil {
				continue
			}
		}
		previous, redo = proposal, &PlanRedo{Revision: revision, DispatchID: record.ActionID, UnresolvedReferences: record.Payload.UnresolvedReferences}
	}
	if fullReview && previous == nil {
		return nil, nil
	}
	if len(rejected) > 0 {
		if redo == nil {
			redo = &PlanRedo{Revision: s.RequirementRevision(), DispatchID: rejected[0].ActionID}
		}
		redo.Reason = rejected[0].Reason
	}
	if redo == nil {
		return nil, nil
	}
	if previous == nil {
		previous = s.settledPlan()
	}
	if previous == nil {
		return nil, nil
	}
	for _, entry := range s.RequirementRevisions {
		if entry.Revision == redo.Revision {
			redo.Changes = nil
			continue
		}
		redo.Changes = append(redo.Changes, RedoChange{Source: entry.Source, Classification: entry.Classification})
	}
	return previous, redo
}

// planEvidence reads the original plan facts without changing result admission.
func (result WorkerResult) planEvidence() (*developmentplan.GranularityReview, string, []review.Finding) {
	if result.Review != nil {
		return result.Review.GranularityReview, result.Review.RequirementRevision, result.Review.Findings
	}
	if result.Validation != nil {
		return result.Validation.GranularityReview, result.Validation.Binding.RequirementRevision, result.Validation.Findings
	}
	return nil, "", nil
}

func (s *State) developmentPlanPreparationScope() string {
	return fmt.Sprintf("%d:%s", s.requirementGeneration(), s.RequirementRevision())
}

// Preparation is development input work. Its original accepted result supplies
// the proposal; route or topology confirmation supplies execution authorization.
func (s *State) preparedDevelopmentPlan() (string, *developmentplan.GranularityReview) {
	if s.RouteConfirmed && s.Topology != nil {
		if _, plan, _ := s.confirmedDevelopmentPlan(); plan != nil {
			return s.AcceptedPlan.SourceAction, plan
		}
	}
	if s.SettledPlan != nil && s.SettledPlan.SourceAction != "" {
		return s.SettledPlan.SourceAction, s.SettledPlan.Proposal
	}
	var action string
	var latest uint64
	var plan *developmentplan.GranularityReview
	for id, result := range s.Results {
		if _, obsolete := s.ObsoleteActions[id]; obsolete {
			continue
		}
		if result.Outcome != OutcomePass || result.Validation == nil || result.Validation.Status != OutcomePass || result.Validation.GranularityReview == nil {
			continue
		}
		binding := result.Validation.Binding
		if binding.Task.Step != definition.DevelopmentPlanStep || binding.Task.Scope != s.developmentPlanPreparationScope() || binding.RequirementRevision != s.RequirementRevision() || binding.Generation != s.requirementGeneration() {
			continue
		}
		if issued := s.DispatchIssueRevisions[id]; plan == nil || issued > latest || issued == latest && id < action {
			action, plan, latest = id, result.Validation.GranularityReview, issued
		}
	}
	return action, plan
}

func (s *State) readinessPreparationReady() bool {
	if s.FlowNodeEnabled("start-readiness") {
		return s.effectivePass(s.ReviewSeries.StartReadiness)
	}
	if !s.FlowNodeEnabled("development") || s.SliceChild != nil {
		return true
	}
	_, plan := s.readinessProposal()
	return plan != nil
}

func (s *State) developmentPlanTasks(cd *definition.CompiledDefinition) []RequiredTask {
	if s.FlowNodeEnabled("start-readiness") || !s.FlowNodeEnabled("development") || s.SliceChild != nil || !pipelineEnabled(cd) || !s.PreDevelopmentReviewsSatisfied() || !s.validationRequirementCurrent() || s.requirementChangePending() || s.abortRequested() {
		return nil
	}
	if _, plan := s.readinessProposal(); plan != nil {
		return nil
	}
	if _, registered := pipelineStep(cd, definition.HandlerDevelopmentPlan); !registered {
		return nil
	}
	key := pipelineTask(cd, definition.HandlerDevelopmentPlan, s.developmentPlanPreparationScope())
	reason := WaitReason("")
	if retry, ok := s.EndedAttempts()[key]; ok && s.stoppedWork(retry) != nil {
		reason = WaitCapacity
	}
	return []RequiredTask{{Task: key, BlockedBy: reason}}
}

func (s *State) projectDevelopmentPlanTasks(view *PlanningState, cd *definition.CompiledDefinition) {
	if step, registered := pipelineStep(cd, definition.HandlerDevelopmentPlan); registered {
		view.RequiredTasks[step.Header.ID] = s.developmentPlanTasks(cd)
	}
}

// ReadinessProposal projects the original development proposal supplying confirmation.
func (s *State) ReadinessProposal() *developmentplan.GranularityReview {
	if s.Topology != nil {
		_, proposal, _ := s.confirmedDevelopmentPlan()
		if proposal != nil && s.developmentPlanCurrent(proposal) {
			return proposal
		}
	}
	_, proposal := s.readinessProposal()
	return proposal
}
func planTaskScope(plan *developmentplan.GranularityReview, id string) string {
	return "plan:" + strings.TrimPrefix(developmentplan.ContractDigest(plan), "sha256:") + ":" + id
}

// SliceDevelopmentPlan projects only the original confirmed master's ownership.
// The inherited projection retains the parent topology confirmation.
func (s *State) SliceDevelopmentPlan(sliceID string) (*developmentplan.GranularityReview, error) {
	_, proposal, _ := s.confirmedDevelopmentPlan()
	return s.sliceDevelopmentPlan(proposal, sliceID)
}

func (s *State) sliceDevelopmentPlan(proposal *developmentplan.GranularityReview, owner string) (*developmentplan.GranularityReview, error) {
	if s.Topology == nil || !slices.Contains(s.Topology.Slices, owner) || proposal == nil {
		return nil, validationError("slice development plan needs its confirmed topology and master proposal")
	}
	result, err := developmentplan.SliceDevelopmentPlan(proposal, owner)
	return result, RejectPlanValidation(err)
}

func (s *State) validateSplitPlan(proposal *developmentplan.GranularityReview) error {
	if err := developmentplan.ValidateSplitAssignments(proposal, s.Topology.Slices, s.Topology.ACOwners); err != nil {
		return RejectPlanValidation(err)
	}
	for _, owner := range s.Topology.Slices {
		if _, err := s.sliceDevelopmentPlan(proposal, owner); err != nil {
			return validationError(fmt.Sprintf("slice %s: %v", owner, err))
		}
	}
	return nil
}

func (e *Evaluation) ChildPlanPreview(gates []string) (*developmentplan.RouteDecision, error) {
	s := e.before.State
	if s == nil {
		return nil, &RejectedError{Code: CodeNotInitialized}
	}
	if s.SliceChild == nil {
		return nil, nil
	}
	configuration := s.AppliedConfiguration()
	if e.controlFacts().Sources.Configuration {
		var err error
		configuration, err = e.readConfiguration(s.ConfigurationName())
		if err != nil {
			return nil, err
		}
	}
	if !configuration.FlowNodeRuns("development") {
		return nil, nil
	}
	plan, err := e.changedChildPlan(s)
	if err != nil || plan == nil {
		return nil, err
	}
	if err := s.validatePlanRequirementCoverage(plan.Proposal, true); err != nil {
		return nil, err
	}
	return &developmentplan.RouteDecision{DevelopmentPlan: plan, Gates: slices.Clone(gates), Selected: (ConfigurationSelection{Configuration: configuration}).SelectedGates(gates)}, nil
}

func (e *Engine) currentChildPlan(s *State) (*developmentplan.GranularityReview, error) {
	parent, err := e.readBoundParent(s)
	if err != nil || parent == nil {
		return nil, err
	}
	p := parent.State
	if !s.ReleasedBy(p) || !p.ChildCreationCurrent() ||
		p.RequirementRevision() != s.RequirementRevision() || !p.developmentPlanConfirmed() || !p.PreDevelopmentReviewsSatisfied() ||
		p.requirementChangePending() || p.abortRequested() || p.resetPending() {
		return nil, nil
	}
	return p.SliceDevelopmentPlan(s.SliceChild.SliceID)
}

func (e *Engine) changedChildPlan(s *State) (*developmentplan.DevelopmentPlanConfirmation, error) {
	plan, err := e.currentChildPlan(s)
	if err != nil || plan == nil {
		return nil, err
	}
	if _, confirmed, _ := s.confirmedDevelopmentPlan(); developmentplan.SameWork(confirmed, plan) {
		return nil, nil
	}
	return &developmentplan.DevelopmentPlanConfirmation{Digest: developmentplan.ContractDigest(plan), Proposal: plan}, nil
}

// Explicit requests report the reason an automatic offer must wait.
func (e *Engine) routeRequestDue(s *State, explicit bool) (bool, error) {
	if s.workflowChoiceBlocked(e.cfg.Definition) {
		if explicit {
			return false, validationError("route confirmation is not due while Asks are pending; answer the current RETRY or other pending Ask first, then request route confirmation again")
		}
		return false, nil
	}
	due := s.RouteConfirmationDue(e.cfg.Definition)
	if due && pipelineEnabled(e.cfg.Definition) {
		plan, err := e.changedChildPlan(s)
		if err != nil {
			return false, err
		}
		due = plan != nil
	}
	if !due && explicit {
		return false, validationError("route confirmation is not due for the current slice plan")
	}
	return due, nil
}

func (e *Evaluation) ChildPlanRequest(explicit bool) (*Event, error) {
	s := e.before.State
	if s == nil || !pipelineEnabled(e.cfg.Definition) {
		return nil, nil
	}
	if due, err := e.routeRequestDue(s, explicit); err != nil || !due {
		return nil, err
	}
	gates, err := e.configurationGates(s)
	if err != nil {
		return nil, err
	}
	id := EventID(fmt.Sprintf("native-choice:%s:%d", ControlSelectRoute, e.before.Revision))
	event, err := NewRouteRequestEvent(id, gates, AskOption{ID: "approve", Label: "采用分片开发计划"})
	return &event, err
}
func (s *State) confirmedDevelopmentPlan() (string, *developmentplan.GranularityReview, string) {
	if s.AcceptedPlan == nil {
		return "", nil, ""
	}
	id := s.AcceptedPlan.Current
	contract := s.AcceptedPlan.Contracts[id]
	return id, contract.Proposal, contract.RequirementRevision
}

// ConfirmedDeliverables says what each batch of the confirmed plan delivers.
func (s *State) ConfirmedDeliverables() []string {
	_, proposal, _ := s.confirmedDevelopmentPlan()
	if proposal == nil {
		return nil
	}
	var deliverables []string
	for _, batch := range proposal.Batches {
		deliverables = append(deliverables, batch.Deliverable)
	}
	return deliverables
}

// PlannedDeliverables says what the planned batches among tasks deliver.
func (s *State) PlannedDeliverables(tasks []TaskKey) []string {
	var deliverables []string
	for _, task := range tasks {
		if batch, planned := s.plannedBatchSource(task); planned {
			deliverables = append(deliverables, batch.Deliverable)
		}
	}
	return deliverables
}

func (s *State) acceptedPlanProposal(id string) *developmentplan.GranularityReview {
	if s.AcceptedPlan == nil {
		return nil
	}
	return s.AcceptedPlan.Contracts[id].Proposal
}

// InheritedDevelopmentPlan returns the run's original projection of its parent plan.
func (s *State) InheritedDevelopmentPlan() *developmentplan.GranularityReview {
	if s.SliceChild == nil {
		return nil
	}
	return s.acceptedPlanProposal(s.SliceChild.ProjectionID)
}

func (s *State) acceptDevelopmentPlan(proposal *developmentplan.GranularityReview, sourceAction string) {
	if s.AcceptedPlan == nil {
		s.AcceptedPlan = &AcceptedPlan{Contracts: map[string]AcceptedPlanContract{}}
	}
	s.AcceptedPlan.SourceAction = sourceAction
	id := developmentplan.ContractDigest(proposal)
	if _, exists := s.AcceptedPlan.Contracts[id]; !exists {
		s.AcceptedPlan.Contracts[id] = AcceptedPlanContract{Proposal: proposal, RequirementRevision: s.RequirementRevision()}
	}
	s.AcceptedPlan.Current = id
}

func (s *State) developmentBatchRequired(batch developmentplan.DevelopmentBatch) bool {
	return !s.mergeMaster() || batch.Owner == developmentplan.MasterMergeOwner && slices.ContainsFunc(batch.Checks, func(check developmentplan.DevelopmentCheck) bool { return check.Command == "" })
}

func (s *State) plannedBatchSource(task TaskKey) (developmentplan.DevelopmentBatch, bool) {
	original := s.sourceValidationTask(task)
	scope, ok := strings.CutPrefix(original.Scope, "plan:")
	if !ok {
		return developmentplan.DevelopmentBatch{}, false
	}
	digest, batchID, ok := strings.Cut(scope, ":")
	if !ok {
		return developmentplan.DevelopmentBatch{}, false
	}
	p := s.acceptedPlanProposal("sha256:" + digest)
	if p == nil {
		return developmentplan.DevelopmentBatch{}, false
	}
	for _, batch := range p.Batches {
		if batch.ID == batchID {
			return batch, true
		}
	}
	return developmentplan.DevelopmentBatch{}, false
}
func (s *State) currentPlanTask(cd *definition.CompiledDefinition, p *developmentplan.GranularityReview, id string) TaskKey {
	return s.currentPlanTaskFrom(pipelineTask(cd, definition.HandlerDevelopmentBatch, ""), p, id)
}
func (s *State) currentPlanTaskFrom(task TaskKey, p *developmentplan.GranularityReview, id string) TaskKey {
	task.Scope = planTaskScope(p, id)
	var batch developmentplan.DevelopmentBatch
	for _, b := range p.Batches {
		if b.ID == id {
			batch = b
		}
	}
	for _, entry := range s.workAuthorizations() {
		for i, c := range entry.WorkDecisions {
			matches := c.Work.Task == task
			if !matches {
				prior, known := s.plannedBatchSource(c.Work.Task)
				matches = known && prior.ID == id && (c.Disposition == RequirementWorkRedo || digestOfCanonical(prior) == digestOfCanonical(batch))
			}
			if matches {
				if c.Disposition == RequirementWorkRedo {
					task = replacementWorkTask(entry, i)
				} else {
					task = c.Work.Task
				}
			}
		}
	}
	return task
}
func (s *State) developmentEditResult(task TaskKey) *WorkerResult {
	for action, r := range s.Results {
		if _, obsolete := s.ObsoleteActions[action]; obsolete {
			continue
		}
		if r.Validation != nil && r.Validation.Binding.Task == task && r.Outcome == OutcomePass && r.Validation.Development != nil {
			return &r
		}
	}
	return nil
}

// developmentResultProof returns the task's result whose checks passed with
// the frozen source they passed against.
func (s *State) developmentResultProof(task TaskKey) (*WorkerResult, CandidateEvidence) {
	record := s.developmentEditResult(task)
	if record == nil {
		return nil, CandidateEvidence{}
	}
	source, passed := s.developmentChecksPassed(*record)
	if !passed {
		return nil, CandidateEvidence{}
	}
	return record, source
}

func (s *State) developmentResultRecord(task TaskKey) *WorkerResult {
	record, _ := s.developmentResultProof(task)
	return record
}
func (s *State) developmentResult(task TaskKey) *DevelopmentEvidence {
	record := s.developmentResultRecord(task)
	if record == nil {
		return nil
	}
	return record.Validation.Development
}

// ValidateDevelopmentCompletion checks completed work and its issued batch, if any.
func ValidateDevelopmentCompletion(batch *developmentplan.DevelopmentBatch, e *DevelopmentEvidence) error {
	if e == nil || strings.TrimSpace(e.Summary) == "" {
		return validationError("development requires actual work and summary")
	}
	if e.RemainingWork != "" {
		return validationError("completion cannot retain unfinished work")
	}
	if batch == nil {
		if e.Completion != nil {
			return validationError("standalone repair has no batch completion contract")
		}
		return nil
	}
	return RejectPlanValidation(developmentplan.ValidateBatchCompletion(*batch, e.Completion, e.Commands, e.RequirementResults))
}

func (s *State) developmentBatch(task TaskKey, cd *definition.CompiledDefinition) (string, *developmentplan.GranularityReview, developmentplan.DevelopmentBatch, bool) {
	request, p, _ := s.confirmedDevelopmentPlan()
	if p == nil {
		return "", nil, developmentplan.DevelopmentBatch{}, false
	}
	for _, b := range p.Batches {
		if s.developmentBatchRequired(b) && s.currentPlanTask(cd, p, b.ID) == task {
			return request, p, b, true
		}
	}
	return "", nil, developmentplan.DevelopmentBatch{}, false
}
func (s *State) planTasks(cd *definition.CompiledDefinition) []TaskKey {
	if !s.FlowNodeEnabled("development") {
		return nil
	}
	_, p, _ := s.confirmedDevelopmentPlan()
	var tasks []TaskKey
	if p != nil {
		for _, b := range p.Batches {
			if !s.developmentBatchRequired(b) {
				continue
			}
			tasks = append(tasks, s.currentPlanTask(cd, p, b.ID))
		}
	}
	return tasks
}
func (s *State) developmentInput(task TaskKey, cd *definition.CompiledDefinition) *DevelopmentInput {
	_, p, b, ok := s.developmentBatch(task, cd)
	if !ok {
		return nil
	}
	input := &DevelopmentInput{Batch: b, Dependencies: map[string]WorkerResult{}, Superseded: s.supersededEdits(task), Retained: s.retainedDelivery(task)}
	if result := s.developmentEditResult(task); result != nil && s.developmentUnfinished(*result) {
		input.Result = result
		for index, check := range s.editChecks(*result) {
			if fact, ok := s.checkReceipt(result.ActionID, check.ID, nil); ok {
				if input.Checks == nil {
					input.Checks = make([]*CheckEvidence, len(b.Checks))
				}
				input.Checks[index] = &fact.Evidence
			}
		}
	}
	for _, dep := range b.DependsOn {
		if r := s.developmentResultRecord(s.currentPlanTask(cd, p, dep)); r != nil {
			input.Dependencies[dep] = *r
		}
	}
	return input
}

// developmentPlanConfirmed reports a confirmed, current development plan and
// route: plan units may run, and units the plan no longer contains retire.
func (s *State) developmentPlanConfirmed() bool {
	if s.Topology == nil || !s.RouteConfirmed {
		return false
	}
	_, plan, _ := s.confirmedDevelopmentPlan()
	return plan != nil && (s.mergeMaster() || s.developmentPlanCurrent(plan))
}

// recoveryHeld reports a retained plan unit awaiting confirmation. The current
// plan decides whether the unit still exists before its next execution starts.
func (s *State) recoveryHeld(task TaskKey) bool {
	_, planned := s.plannedBatchSource(task)
	return planned && !s.developmentPlanConfirmed()
}

// retireReplannedDevelopment retires issued plan units that the confirmed plan
// no longer contains, releasing their workspace. A unit the plan revises under
// the same ID replaces the retired writer and receives its kept edits.
func (e *Engine) retireReplannedDevelopment(s *State) error {
	if !s.developmentPlanConfirmed() {
		return nil
	}
	cd := e.cfg.Definition
	_, plan, _ := s.confirmedDevelopmentPlan()
	issued := map[string]TaskKey{}
	for id, pending := range s.PendingActions() {
		issued[id] = pending.Task
	}
	for task, attempt := range s.EndedAttempts() {
		if attempt.AwaitingResult {
			issued[attempt.ActionID] = task
		}
	}
	for _, id := range slices.Sorted(maps.Keys(issued)) {
		task := issued[id]
		batch, planned := s.plannedBatchSource(task)
		if _, obsolete := s.ObsoleteActions[id]; obsolete || !planned {
			continue
		}
		if _, _, _, current := s.developmentBatch(task, cd); current {
			continue
		}
		replacedBy := ""
		if slices.ContainsFunc(plan.Batches, func(b developmentplan.DevelopmentBatch) bool { return b.ID == batch.ID }) {
			replacedBy = "act:" + s.currentPlanTask(cd, plan, batch.ID).String()
		}
		if err := s.supersedeWork(id, task, replacedBy, "superseded by the confirmed development plan"); err != nil {
			return err
		}
		s.routingReleasedCapacity = true
	}
	return nil
}

// planCheckpoint selects the first uncleared group using the original waves.
func (s *State) planCheckpoint(cd *definition.CompiledDefinition, p *developmentplan.GranularityReview) ([]TaskKey, bool) {
	if s.mergeMaster() || p.VerificationTier != "CHECKPOINT" {
		return s.planTasks(cd), false
	}
	var tasks []TaskKey
	for i, group := range p.CheckpointGroups {
		for _, id := range group {
			tasks = append(tasks, s.currentPlanTask(cd, p, id))
		}
		if i == len(p.CheckpointGroups)-1 {
			return tasks, false
		}
		delivery, complete := false, true
		for _, b := range p.Batches {
			task := s.currentPlanTask(cd, p, b.ID)
			if !slices.Contains(tasks, task) {
				continue
			}
			delivery = delivery || !b.Spike
			complete = complete && s.developmentResult(task) != nil
		}
		if !delivery && complete {
			continue
		}
		cleared := false
		if s.Validation != nil {
			for _, w := range s.Validation.Waves {
				if w.Status == "COMPLETE" && !developmentGateWave(&w) && sameTaskSet(w.CheckpointTasks, tasks) && s.validationEvidenceComplete(&w) {
					cleared = true
					break
				}
			}
		}
		if !cleared {
			return tasks, true
		}
	}
	return tasks, false
}
func sameTaskSet(a, b []TaskKey) bool {
	if len(a) != len(b) {
		return false
	}
	for _, task := range a {
		if !slices.Contains(b, task) {
			return false
		}
	}
	return true
}
func (s *State) projectDevelopmentTasks(view *PlanningState, cd *definition.CompiledDefinition) {
	if !s.FlowNodeEnabled("development") {
		return
	}
	if s.mergeMaster() {
		_, _, _, complete := s.integratedSources()
		if !complete {
			return
		}
	}
	_, p, _ := s.confirmedDevelopmentPlan()
	if p == nil || !s.mergeMaster() && !s.developmentPlanCurrent(p) {
		return
	}
	allowed, _ := s.planCheckpoint(cd, p)
	for _, b := range p.Batches {
		if !s.developmentBatchRequired(b) {
			continue
		}
		key := s.currentPlanTask(cd, p, b.ID)
		if s.developmentEditResult(key) != nil {
			continue
		}
		blocked := !slices.Contains(allowed, key) || !s.developmentDependenciesReady(p, b, cd) || !s.workspaceReady(key, cd)
		reason := WaitReason("")
		if blocked {
			reason = WaitDependencies
		}
		if retry, ok := s.EndedAttempts()[key]; ok && s.stoppedWork(retry) != nil {
			reason = WaitCapacity
		}
		view.RequiredTasks[key.Step] = append(view.RequiredTasks[key.Step], RequiredTask{Task: key, BlockedBy: reason})
	}
}

func (s *State) developmentDependenciesReady(p *developmentplan.GranularityReview, b developmentplan.DevelopmentBatch, cd *definition.CompiledDefinition) bool {
	group := Batch{ID: BatchID(b.ID)}
	for _, dep := range b.DependsOn {
		if s.mergeMaster() && !slices.ContainsFunc(p.Batches, func(batch developmentplan.DevelopmentBatch) bool {
			return batch.ID == dep && s.developmentBatchRequired(batch)
		}) {
			continue
		}
		task := s.currentPlanTask(cd, p, dep)
		group.Tasks = append(group.Tasks, task)
		if s.developmentResult(task) == nil || !s.developmentGatesComplete(task) {
			return false
		}
	}
	return group.Complete(s.taskStatuses())
}

func (s *State) developmentSources(cd *definition.CompiledDefinition) ([]TaskKey, []string, string, bool) {
	if s.Validation == nil {
		return nil, nil, "", false
	}
	if s.mergeMaster() {
		sources, paths, base, complete := s.integratedSources()
		if !complete {
			return nil, nil, "", false
		}
		for _, task := range s.planTasks(cd) {
			result := s.developmentEditResult(task)
			if result == nil {
				return nil, nil, "", false
			}
			source, ok := s.editSourceProof(result.ActionID)
			if !ok || !s.checksPassedAt(*result, source) {
				return nil, nil, "", false
			}
			sources = append(sources, task)
			paths = append(paths, result.Validation.Development.Paths...)
		}
		slices.Sort(paths)
		return sources, slices.Compact(paths), base, true
	}
	var sources []TaskKey
	var paths []string
	base := ""
	if !s.FlowNodeEnabled("development") {
		base = s.AcceptedNativeSnapshot()
		if base == "" {
			return nil, nil, "", false
		}
	} else {
		_, p, _ := s.confirmedDevelopmentPlan()
		if p == nil || !s.developmentPlanCurrent(p) {
			return nil, nil, "", false
		}
		tasks, _ := s.planCheckpoint(cd, p)
		if repair := s.developmentGateRepair(); repair != nil {
			tasks = repair.CheckpointTasks
		}
		for _, b := range p.Batches {
			task := s.currentPlanTask(cd, p, b.ID)
			if !slices.Contains(tasks, task) {
				continue
			}
			e := s.developmentResult(task)
			if e == nil {
				return nil, nil, "", false
			}
			if b.Spike {
				continue
			}
			sources = append(sources, task)
			for _, path := range e.Paths {
				if !slices.Contains(paths, path) {
					paths = append(paths, path)
				}
			}
		}
	}
	for _, work := range s.repairWork() {
		if s.repairAwaitsAssembly(work) {
			continue
		}
		if work.result == nil || !s.repairGatesComplete(work) {
			return nil, nil, "", false
		}
		if s.NativeRoot != "" {
			_, proof, ok := s.repairFinalSource(work)
			if !ok {
				return nil, nil, "", false
			}
			base = proof.Identity
			// Later units continue a repair inside the shared development workspace.
			if w := s.developmentResource(""); w.ID == work.result.Validation.Binding.WorkspaceID {
				base = w.Identity
			}
		} else {
			base = work.result.Validation.Binding.Candidate
		}
		sources = append(sources, work.task)
		paths = append(paths, work.result.Validation.Development.Paths...)
	}
	for i := range s.Validation.Waves {
		if work := s.repairVerificationWork(&s.Validation.Waves[i], cd); work != nil && !s.repairCompleted(&s.Validation.Waves[i], cd) {
			return nil, nil, "", false
		}
	}

	paths = s.candidateSourcePaths(paths)
	slices.SortFunc(sources, func(a, b TaskKey) int { return strings.Compare(a.String(), b.String()) })
	return sources, paths, base, len(sources) > 0 || !s.FlowNodeEnabled("development")
}

func (s *State) developmentPlanCurrent(p *developmentplan.GranularityReview) bool {
	digest := developmentplan.ContractDigest(p)
	if s.SliceChild != nil {
		return s.AcceptedPlan != nil && s.AcceptedPlan.Current == digest
	}
	action, proposed := s.readinessProposal()
	if proposed != nil && developmentplan.ContractDigest(proposed) == digest {
		return true
	}
	return action != "" && s.AcceptedPlan != nil && s.AcceptedPlan.SourceAction == action &&
		s.AcceptedPlan.Current == digest
}

func (s *State) plannedDevelopmentChecks(plan *developmentplan.GranularityReview, batch developmentplan.DevelopmentBatch) []developmentplan.DevelopmentCheck {
	for _, binding := range s.DispatchBindings {
		if binding.BatchID != batch.ID || s.currentPlanTaskFrom(binding.Task, plan, batch.ID) != binding.Task {
			continue
		}
		result := s.developmentEditResult(binding.Task)
		if result == nil || !s.editResultCurrent(*result) {
			continue
		}
		if result.Validation.Status == "CONTINUE" && len(result.Validation.Development.Commands) == 0 {
			return batch.Checks
		}
		checks, err := developmentplan.BindDevelopmentChecks(batch, result.Validation.Development.Commands)
		if err != nil {
			return nil
		}
		return checks
	}
	if checks := s.sliceDeliveryChecks(batch); len(checks) != 0 {
		return checks
	}
	return batch.Checks
}

// sliceDeliveryChecks are the checks of a slice's batch with the calls its
// accepted receipt bound.
func (s *State) sliceDeliveryChecks(batch developmentplan.DevelopmentBatch) []developmentplan.DevelopmentCheck {
	receipt, accepted := s.SliceReceipts[s.SliceChildren[batch.Owner]]
	if !accepted || receipt.Receipt.Status != PhaseSliceReady || !s.SliceReceiptQualified(receipt) {
		return nil
	}
	return receipt.Receipt.DevelopmentChecks[batch.ID]
}

// approvedDevelopmentChecks are the calls written by the confirmed plan or
// bound at a delivery, for every planned batch. Later duties may reuse them.
func (s *State) approvedDevelopmentChecks() []developmentplan.DevelopmentCheck {
	_, plan, _ := s.confirmedDevelopmentPlan()
	if plan == nil {
		return nil
	}
	batches := slices.Clone(plan.Batches)
	for i := range batches {
		batches[i].Checks = s.plannedDevelopmentChecks(plan, batches[i])
	}
	checks := checksOf(batches, developmentplan.CheckFullBuild, developmentplan.CheckFullTests)
	for _, batch := range batches {
		for _, check := range batch.Checks {
			if check.Purpose == "" || check.Purpose == developmentplan.CheckEdit {
				check.ID = batch.ID + ":" + check.ID
				checks = append(checks, check)
			}
		}
	}
	return slices.DeleteFunc(checks, func(check developmentplan.DevelopmentCheck) bool { return check.Command == "" })
}

// projectChecks are the approved complete builds and tests that the wave's
// candidate has to pass.
func (s *State) projectChecks(wave *ValidationWave) []developmentplan.DevelopmentCheck {
	return checksOf(s.deliveredBatches(wave), developmentplan.CheckFullBuild, developmentplan.CheckFullTests)
}

// repairChecks are all checks that a repair of the wave takes over, including
// those that run after each edit. A check that failed on the wave's candidate
// comes along only when the repair owns its problem.
func (s *State) repairChecks(wave *ValidationWave) []developmentplan.DevelopmentCheck {
	checks := checksOf(s.deliveredBatches(wave), developmentplan.CheckFullBuild, developmentplan.CheckFullTests, developmentplan.CheckEdit)
	for _, finding := range s.Validation.Findings {
		target := s.validationFindingTarget(wave, finding)
		if target == nil || target.Kind != validationTargetCheck {
			continue
		}
		resolution, _ := findingResolutionAt(finding, 0)
		if wave.Repair == nil || !slices.Contains(wave.Repair.Problems, resolution.ProblemID) {
			checks = slices.DeleteFunc(checks, func(check developmentplan.DevelopmentCheck) bool {
				return check.Purpose != developmentplan.CheckEdit && slices.Contains(finding.ExecutionFailure.Cases, check.Command)
			})
		}
	}
	return checks
}

// deliveredBatches are the batches in the wave's candidate, each with the calls
// bound at the delivery that the wave froze.
func (s *State) deliveredBatches(wave *ValidationWave) []developmentplan.DevelopmentBatch {
	if !s.FlowNodeEnabled("development") {
		return nil
	}
	var batches []developmentplan.DevelopmentBatch
	for _, task := range wave.SourceTasks {
		batch, planned := s.plannedBatchSource(task)
		if delivery := s.developmentEditResult(task); planned && delivery != nil {
			batch.Checks = s.editChecks(*delivery)
			batches = append(batches, batch)
		}
	}
	return append(batches, s.mergedBatches(wave)...)
}

// mergedBatches are the batches in a merge wave's candidate that no developer of
// the main line delivered: the slices it integrates, with the calls of their
// receipts, or for a complete merge every batch of the plan.
func (s *State) mergedBatches(wave *ValidationWave) []developmentplan.DevelopmentBatch {
	_, plan, _ := s.confirmedDevelopmentPlan()
	if !s.mergeMaster() || plan == nil {
		return nil
	}
	batches := s.waveBatches(wave)
	if len(batches) == 0 {
		batches = slices.Clone(plan.Batches)
	}
	batches = slices.DeleteFunc(batches, s.developmentBatchRequired)
	for i := range batches {
		if batches[i].Owner != developmentplan.MasterMergeOwner {
			merged, _ := s.sliceReceipt(s.mergedDeliveries(wave.Candidate.Identity)[batches[i].Owner])
			batches[i].Checks = merged.Receipt.DevelopmentChecks[batches[i].ID]
		}
	}
	return batches
}

// checksOf lists the checks of the batches with the given purposes, once
// per purpose and call.
func checksOf(batches []developmentplan.DevelopmentBatch, purposes ...string) []developmentplan.DevelopmentCheck {
	var checks []developmentplan.DevelopmentCheck
	for _, batch := range batches {
		for _, check := range batch.Checks {
			if !slices.Contains(purposes, check.Purpose) {
				continue
			}
			if slices.ContainsFunc(checks, func(existing developmentplan.DevelopmentCheck) bool {
				return existing.Purpose == check.Purpose && existing.Command == check.Command
			}) {
				continue
			}
			check.ID = "project:" + strings.TrimPrefix(digestOfCanonical(struct{ Batch, Check string }{batch.ID, check.ID}), "sha256:")
			checks = append(checks, check)
		}
	}
	return checks
}

// ValidateDevelopmentContinuation checks progress without completion claims.
func ValidateDevelopmentContinuation(e *DevelopmentEvidence) error {
	if e == nil || strings.TrimSpace(e.Summary) == "" || strings.TrimSpace(e.RemainingWork) == "" || e.Completion != nil || len(e.RequirementResults) != 0 || len(e.CaseRuns) != 0 {
		return validationError("development continuation requires actual progress and remaining work without completion claims")
	}
	return nil
}

func (e *Engine) validatePreparedPlan(s *State, draft, plan *developmentplan.GranularityReview, action string, unresolved *developmentplan.ProposalReferences) error {
	if err := s.validatePlanProposal(draft, plan, action, unresolved); err != nil {
		return err
	}
	if _, err := developmentplan.DevelopmentTopology(plan); err != nil {
		return RejectPlanValidation(err)
	}
	if err := s.validatePlanRequirementCoverage(plan, true); err != nil {
		return err
	}
	if err := RejectPlanValidation(developmentplan.ValidateProjectChecks(plan)); err != nil {
		return err
	}
	return e.validatePlanCalls(s, action, plan)
}

// RejectPlanValidation classifies plan contract failures at the protocol boundary.
func RejectPlanValidation(err error) error {
	if invalid, ok := err.(developmentplan.ValidationError); ok {
		return validationReject(invalid)
	}
	return err
}
