package workflow

import (
	"slices"
	"strings"

	"formal-gates/internal/engine/definition"
	"formal-gates/internal/engine/qa"
	"formal-gates/internal/engine/review"
)

// ResetPreview is the exact destructive scope owned by the pending Reset Ask.
// Accepted development and its native target survive; only registered scratch
// resources are candidates for cleanup.
type ResetPreview struct {
	Intake              *IntakeConfirmationReceipt `json:"intake,omitempty"`
	RunID               string                     `json:"runId"`
	RequirementRevision string                     `json:"requirementRevision"`
	Base                string                     `json:"base"`
	Current             string                     `json:"current"`
	Development         string                     `json:"development,omitempty"`
	Topology            *TopologyBinding           `json:"topology,omitempty"`
	RouteConfirmed      bool                       `json:"routeConfirmed"`
	Gates               []string                   `json:"gates"`
	Children            []string                   `json:"children"`
	ChildPreviews       []ResetPreview             `json:"childPreviews,omitempty"`
	Preserve            []string                   `json:"preserve"`
	Clear               []string                   `json:"clear"`
	Resources           []NativeResource           `json:"resources"`
	Work                []RequirementWork          `json:"work"`
	Digest              string                     `json:"digest"`
}

func (p ResetPreview) CanonicalDigest() string { p.Digest = ""; return digestOfCanonical(p) }

// ValidateEffect binds a decision to the displayed preservation and cleanup
// scope. Work, native resources and snapshots inside that scope may advance.
func (p ResetPreview) ValidateEffect(current ResetPreview) error {
	if p.effectDigest() != current.effectDigest() {
		return validationError("重置的保留或清理范围已变化，请重新查看后决定")
	}
	return nil
}

func (p ResetPreview) effectDigest() string {
	p.Current, p.Development = "", ""
	p.ChildPreviews, p.Resources, p.Work = nil, nil, nil
	return p.CanonicalDigest()
}

type ResetDecision struct {
	PreviewDigest string `json:"previewDigest"`
	Reason        string `json:"reason"`
	Applied       bool   `json:"applied,omitempty"`
	Confirmed     bool   `json:"confirmed,omitempty"`
}
type ResetAuthority struct {
	Decision RecordedDecision `json:"decision"`
	Event    EventRecord      `json:"event"`
	Preview  ResetPreview     `json:"preview"`
}

func (s *State) ResetPreview() ResetPreview {
	p := s.resetPreview()
	p.Digest = p.CanonicalDigest()
	return p
}

func (s *State) resetPreview() ResetPreview {
	p := ResetPreview{RunID: s.RunID, RequirementRevision: s.RequirementRevision(), Base: s.BaseSnapshot, Current: s.AcceptedNativeSnapshot(), Topology: s.Topology, RouteConfirmed: s.RouteConfirmed, Gates: slices.Clone(s.SelectedGates), Preserve: []string{
		"工作区内容和已提交的代码", "基线、当前、开发及返修前的版本记录", "拆分拓扑、分片来源和路线要求",
		"已接纳的开发结果和同一需求版本下已完成的批次", "受理、事件与结果记录及累计成本",
	}, Clear: []string{
		"当前审查结论和自动授权", "当前 QA 与质量门结果、沿用记录和验证候选", "验证轮次、问题、豁免和返修义务",
		"尚未接纳结果的执行和未决事项", "分片交付资格", "需求确认",
	}}
	if s.Validation != nil {
		p.Development = s.DevelopmentSnapshot()
	}
	if s.ChildCreation != nil {
		for _, c := range s.ChildCreation.Children {
			p.Children = append(p.Children, c.RunID)
		}
	}
	// The signed development freeze names the retained workspace. Equal native
	// content in a gate or candidate workspace does not give that resource the
	// development role or its preservation authority.
	developmentResources := map[string]bool{}
	if p.Development != "" {
		for _, accepted := range s.acceptedCandidateReceipts() {
			params, evidence := accepted.parameters, accepted.evidence
			if params.Stage != candidateStageDevelopment || s.HostActionReceipts[accepted.intent.ActionID].Status != HostActionStatusExecuted {
				continue
			}
			resource := s.NativeResources[params.WorkspaceID]
			if evidence.Identity == p.Development && resource.Owner == s.RunID && (resource.Role == "development" || resource.Role == "merge") {
				developmentResources[resource.ID] = true
			}
		}
	}
	for _, r := range s.NativeResources {
		if r.Status != resourceCleaned && r.Role != "child-target" && r.Path != s.NativeRoot && !developmentResources[r.ID] {
			p.Resources = append(p.Resources, r)
		}
	}
	slices.SortFunc(p.Resources, func(a, b NativeResource) int { return strings.Compare(a.ID, b.ID) })
	return p
}

func (e *Engine) resetPreview(s *State, observed *ResetPreview) ResetPreview {
	p := s.resetPreview()
	p.Work = s.RequirementWork(e.cfg.Definition)
	if observed != nil {
		p.RequirementRevision = observed.RequirementRevision
		p.Intake = observed.Intake
		p.Children = observed.Children
		p.ChildPreviews = observed.ChildPreviews
	}
	p.Digest = p.CanonicalDigest()
	return p
}

// acceptResetDecision records the scope observed at acceptance on the Ask, so
// the reset applies to the work and resources that exist now.
func (e *Engine) acceptResetDecision(s *State, ask *PendingAsk, d *DecidePayload, observed *ResetPreview) error {
	if ask.Control != ControlReset {
		return validationError("reset payload requires the reset Ask")
	}
	if d.Choice == "decline" {
		if d.Reset != nil {
			return validationError("declining reset carries no payload")
		}
		return nil
	}
	if d.Choice != "proceed" || d.Reset == nil || d.Reset.Applied || d.Reset.Confirmed {
		return validationError("reset approval takes its typed decision and no recorded outcome")
	}
	current := e.resetPreview(s, observed)
	ask.Reset, d.Reset.PreviewDigest = &current, current.Digest
	return nil
}
func (s *State) resetDecision() (RecordedDecision, bool) {
	var found RecordedDecision
	for _, d := range s.Decisions {
		if d.Control == ControlReset && d.Choice == "proceed" && d.Reset != nil && d.Revision > found.Revision {
			found = d
		}
	}
	return found, found.Reset != nil
}
func (s *State) resetPending() bool {
	d, ok := s.resetDecision()
	return ok && !d.Reset.Confirmed && !s.abortRequested()
}
func (s *State) resetRequestID() string {
	d, ok := s.resetDecision()
	if ok {
		return d.RequestID
	}
	return ""
}

// stopControlledWorkers retains responsibility until exact lifecycle evidence
// or a confirmed native stop permits retirement. Missing agent identity is not
// lifecycle evidence; its original execution must be observed independently.
func (e *Engine) stopControlledWorkers(s *State, request, reason string, revision uint64, all bool) (bool, error) {
	actions := s.liveWorkerActions()
	ids := make([]string, 0, len(actions))
	for id := range actions {
		if _, obsolete := s.ObsoleteActions[id]; all || obsolete {
			ids = append(ids, id)
		}
	}
	slices.Sort(ids)
	changed := false
	for _, id := range ids {
		attempt, known := s.AttemptForAction(id)
		if !known {
			continue
		}
		if attempt.ExecutionStopped() {
			pending, retired := s.retireAction(id, "", reason+request)
			if retired {
				if err := s.terminalizeTask(pending.Task); err != nil {
					return changed, err
				}
				s.releaseAttempt(pending.Task, true)
				s.routingReleasedCapacity = true
				changed = true
			}
			continue
		}
		execution, _ := attempt.CurrentExecution()
		exists := false
		for _, intent := range s.PendingHostActions {
			exists = exists || intent.Terminate != nil && intent.Terminate.Execution.ExecutionID == execution.ID
		}
		if exists {
			continue
		}
		intent, err := e.agentHostIntent(s, HostActionTerminateAgent, id, execution.ID, reason+request, request, revision)
		if err != nil {
			return changed, err
		}
		s.PendingHostActions[intent.ActionID] = intent
		execution.StopRequestID = request
		s.updateExecution(attempt, execution)
		changed = true
	}
	return changed, nil
}

func (e *Engine) advanceReset(s *State, nextRevision uint64) (bool, error) {
	d, ok := s.resetDecision()
	if !ok || d.Reset.Confirmed {
		return false, nil
	}
	changed, err := e.stopControlledWorkers(s, d.RequestID, "Reset authorized by ", nextRevision, true)
	if err != nil {
		return changed, err
	}
	settled, err := e.executeHeldSettles(s, nextRevision)
	if err != nil {
		return changed, err
	}
	changed = changed || settled
	if len(s.PendingActions()) != 0 || len(s.PendingHostActions) != 0 {
		return changed, nil
	}
	for _, a := range s.EndedAttempts() {
		if a.AwaitingResult {
			return changed, nil
		}
	}
	if d.Reset.Applied {
		return changed, nil
	}
	preview := s.PendingAsks[d.RequestID].Reset
	if preview == nil && s.SliceChild != nil && s.SliceChild.ParentReset != nil {
		preview = &s.SliceChild.ParentReset.Preview
	}
	if preview == nil {
		return changed, validationError("reset has no accepted preview")
	}
	var resources []NativeResource
	for _, r := range preview.Resources {
		if s.NativeResources[r.ID].Status != resourceCleaned {
			resources = append(resources, s.NativeResources[r.ID])
		}
	}
	if len(resources) > 0 {
		intent, err := e.prepareAdapterIntent(s, nextRevision, "op.cleanup", CleanupParameters{Resources: resources}, "")
		if err != nil {
			return changed, err
		}
		s.PendingHostActions[intent.ActionID] = intent
		return true, nil
	}
	for id := range s.Results {
		binding := s.DispatchBindings[id]
		if s.validationRole(binding.Task, e.cfg.Definition) != definition.HandlerDevelopmentBatch {
			s.archiveDispatchResults(id)
		}
	}
	for _, attempt := range s.Attempts {
		if s.validationRole(attempt.Task, e.cfg.Definition) != definition.HandlerDevelopmentBatch {
			s.retireAction(attempt.ActionID, "", "Reset authorized by "+d.RequestID)
		}
	}
	for _, result := range s.StagedResults {
		s.archiveDispatchResults(result.ActionID)
	}
	for _, result := range s.QuarantinedResults {
		s.archiveDispatchResults(result.ActionID)
	}
	for id, ask := range s.PendingAsks {
		if !ask.Resolved {
			ask.Resolved = true
			s.PendingAsks[id] = ask
		}
	}
	configuration := s.AppliedConfiguration()
	s.ReviewSeries = review.NewSetWithLimits(configuration.RoundLimit("product-review"), configuration.RoundLimit("tech-review"), nextRevision)
	s.SliceReceipt = nil
	s.PromotedSnapshot = ""
	s.PromotedDigest = ""
	s.CandidatePromotion = nil
	s.Expected = nil
	s.Completed = nil
	keptTasks := make(map[TaskKey]Task, len(s.Tasks))
	for key, task := range s.Tasks {
		keptTasks[key] = Task{Status: TaskQueued, Generation: task.Generation + 1}
	}
	for id, result := range s.Results {
		if result.Outcome == OutcomePass && (result.Validation == nil || result.Validation.Status != validationContinue) {
			if binding, ok := s.DispatchBindings[id]; ok {
				keptTasks[binding.Task] = Task{Status: TaskTerminal, Generation: s.Tasks[binding.Task].Generation}
			}
		}
	}
	s.Tasks = keptTasks

	if s.Validation != nil {
		v := s.Validation
		s.Validation = &Validation{Document: v.Document, RequirementRevision: v.RequirementRevision, Generation: nextRevision, Sets: map[qa.ReviewKind]*CaseSet{}, Findings: map[string]*ValidationFinding{}, Problems: map[string]*ValidationProblem{}}
	}
	if s.Phase != PhasePreparing {
		s.Phase = PhaseIntakeRegistered
	}
	d.Reset.Applied = true
	s.Decisions[d.RequestID] = d
	request := "reset-confirm:" + d.RequestID
	pkg := &RequirementDecisionPackage{Intake: preview.Intake, Coverage: s.confirmedCoverage(), CandidateRevision: preview.RequirementRevision, DeltaDigest: preview.Digest, ImpactDigest: preview.Digest, Source: RequirementSourceReset, Classification: RequirementClassificationPreserved, RedoProductReview: s.SliceChild == nil && s.FlowNodeEnabled(string(review.ProductReview)), RedoStartReadiness: s.SliceChild == nil && s.FlowNodeEnabled(string(review.StartReadiness)), ResetRequestID: d.RequestID}
	for _, work := range s.RequirementWork(e.cfg.Definition) {
		disposition := RequirementWorkRedo
		if result, ok := s.Results[work.ActionID]; ok && result.Outcome == OutcomePass && (result.Validation == nil || result.Validation.Status != validationContinue) && s.validationRole(work.Task, e.cfg.Definition) == definition.HandlerDevelopmentBatch {
			disposition = RequirementWorkCarry
		}
		pkg.WorkDecisions = append(pkg.WorkDecisions, RequirementWorkDecision{Work: work, Disposition: disposition, Reason: "从重置节点重新确认需求"})
	}
	s.PendingAsks[request] = PendingAsk{RequestID: request, Control: ControlRequestRequirementChange, BaseRevision: s.RequirementRevision(), BaseGeneration: s.requirementGeneration(), Package: pkg, ResetRequestID: d.RequestID, Options: []AskOption{{ID: "proceed", Label: "确认完整当前需求和方案"}, {ID: "abort", Label: "保留需求未确认状态"}}}
	return true, nil
}
func (e *Evaluation) SyncParentReset(parent *State) error {
	revision, s := e.before.Revision, e.before.State
	d, ok := parent.resetDecision()
	if !ok || s.SliceChild == nil || s.Phase == PhaseTerminal {
		return nil
	}
	preview := parent.PendingAsks[d.RequestID].Reset
	if preview == nil || !slices.Contains(preview.Children, s.RunID) {
		return nil
	}
	if s.SliceChild.ParentReset != nil && s.SliceChild.ParentReset.Decision.RequestID == d.RequestID {
		local := s.Decisions[d.RequestID]
		if !d.Reset.Confirmed || local.Reset == nil || !local.Reset.Applied || local.Reset.Confirmed {
			return nil
		}
		request := "reset-confirm:" + d.RequestID
		ask := s.PendingAsks[request]
		pkg := ask.Package
		if pkg == nil {
			return validationError("cascaded reset has no local re-registration")
		}
		payload := pkg.Decision(s.RequirementRevision(), d.Reset.Reason)
		document := ""
		if parent.validationRequirementCurrent() {
			document = parent.Validation.Document.Content
		}
		if err := e.admitRequirementDecision(s, ask, request, &DecidePayload{Choice: requirementProceedOption, Requirement: &payload}, revision+1, document); err != nil {
			return err
		}
		ask.Resolved = true
		s.PendingAsks[request] = ask
		s.SliceChild.ParentReset.Decision = d
		_, err := e.commit(s, revision)
		return err
	}
	local := s.ResetPreview()
	for _, approved := range preview.ChildPreviews {
		if approved.RunID == s.RunID {
			local = approved
			break
		}
	}
	local.RequirementRevision = preview.RequirementRevision
	local.Digest = local.CanonicalDigest()
	localDecision := d
	localDecision.Revision = revision + 1
	localDecision.Reset = &ResetDecision{PreviewDigest: local.Digest, Reason: d.Reset.Reason}
	s.SliceChild.ParentReset = &ResetAuthority{Decision: d, Event: parent.Events[d.EventID], Preview: local}
	s.Decisions[d.RequestID] = localDecision
	s.PendingAsks[d.RequestID] = PendingAsk{RequestID: d.RequestID, Control: ControlReset, Reset: &local, Resolved: true}
	_, err := e.commit(s, revision)
	return err
}

// RecordChildControl carries original child controls into the existing parent
// receipt qualification under the same native window. Checkpoint bytes stay frozen.
func (e *Evaluation) RecordChildControl(child *State) error {
	d, reset := child.resetDecision()
	authority := child.nodeContinuationAuthority()
	configuration := child.configurationAuthority()
	if !reset && authority == nil && configuration == nil {
		return nil
	}
	revision, s := e.before.Revision, e.before.State
	if s.SliceChildren[child.SliceChild.SliceID] != child.RunID {
		authority, err := s.replacedChildAuthority(child)
		if err != nil || authority != nil {
			return err
		}
		return validationError("child control has no current master claim")
	}
	changed := false
	if configuration != nil {
		if receipt, known := s.SliceReceipts[child.RunID]; known && (receipt.Configuration == nil || receipt.Configuration.Revision < configuration.Revision) {
			receipt.Configuration = configuration
			s.SliceReceipts[child.RunID] = receipt
			changed = true
		}
	}
	if reset {
		if prior := s.SliceResetAuthorities[child.RunID]; prior.Decision.RequestID != d.RequestID {
			if s.SliceResetAuthorities == nil {
				s.SliceResetAuthorities = map[string]ResetAuthority{}
			}
			preview := child.PendingAsks[d.RequestID].Reset
			if preview == nil {
				return validationError("child reset preview is missing")
			}
			authority := ResetAuthority{Decision: d, Event: child.Events[d.EventID], Preview: *preview}
			if child.SliceChild.ParentReset != nil && child.SliceChild.ParentReset.Decision.RequestID == d.RequestID {
				authority = *child.SliceChild.ParentReset
			}
			s.SliceResetAuthorities[child.RunID] = authority
			changed = true
		}
	}
	if authority != nil {
		if receipt, known := s.SliceReceipts[child.RunID]; known && (receipt.Continuation == nil || receipt.Continuation.Decision.Revision < authority.Decision.Revision) {
			receipt.Continuation = authority
			s.SliceReceipts[child.RunID] = receipt
			changed = true
		}
	}
	if !changed {
		return nil
	}
	_, err := e.commit(s, revision)
	return err
}

func (s *State) ResetPending() bool { return s.resetPending() }

// A reset retires the prior requirement-work projection, while the immutable
// confirmation ledger still identifies original duties and result evidence.
// Preserved unfinished development is explicitly decided again by the reset
// confirmation; fresh validation comes from the route and candidate owners.
func (s *State) requirementWorkRevisionCurrent(revision uint64) bool {
	d, ok := s.resetDecision()
	return !ok || !d.Reset.Applied || revision > d.Revision
}

func (s *State) beforeResetBoundary(actionID string) bool {
	d, ok := s.resetDecision()
	if !ok || !d.Reset.Applied {
		return false
	}
	if result, ok := s.Results[actionID]; ok && result.Outcome == OutcomePass && (result.Validation == nil || result.Validation.Status != validationContinue) {
		return false
	}
	return s.DispatchIssueRevisions[actionID] <= d.Revision
}
