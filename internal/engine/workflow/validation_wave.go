package workflow

import (
	"cmp"
	"encoding/json"
	"fmt"
	"slices"
	"strconv"
	"strings"

	"formal-gates/internal/engine/definition"
	developmentplan "formal-gates/internal/engine/plan"
	"formal-gates/internal/engine/qa"
	"formal-gates/internal/engine/review"
)

func (s *State) projectValidationBoundary(view *PlanningState, cd *definition.CompiledDefinition, executable map[string]HostActionIntent) {
	if !pipelineEnabled(cd) {
		return
	}

	for _, step := range cd.Steps {
		p, ok := step.Payload.(definition.CompiledHostActionStep)
		if !ok || p.Operation != "op.candidate" {
			continue
		}
		view.RequiredTasks[step.Header.ID] = nil
		for _, intent := range s.PendingHostActions {
			if intent.Adapter != nil && intent.Adapter.Operation == p.Operation {
				task := RequiredTask{Task: TaskKey{Node: step.Header.NodeID, Step: step.Header.ID, Scope: intent.ActionID}}
				if _, ready := executable[intent.ActionID]; !ready || !s.nativeActionCurrent(intent, cd, nil) {
					task.BlockedBy = WaitDependencies
				}
				view.RequiredTasks[step.Header.ID] = append(view.RequiredTasks[step.Header.ID], task)
			}
		}
	}

	if fact := s.candidateFailureFact(cd); fact != nil {
		// A question the user kept already states the failure of its operation.
		stated := slices.ContainsFunc(view.OperatorFacts, func(kept Fact) bool {
			question := s.PendingAsks[kept.Key].Validation
			return question != nil && question.Target == fact.Key
		})
		if !stated {
			view.OperatorFacts = append(view.OperatorFacts, *fact)
		}
	}
	// Accepted abort retires ordinary delivery obligations; native failure
	// facts above remain authoritative until their effects are reconciled.
	if s.abortRequested() || !s.PreDevelopmentReviewsSatisfied() || !s.readinessPreparationReady() {
		return
	}
	message := ""
	// A development run waits for its accepted, current plan before execution.
	developmentPlanPending := func() bool {
		if !s.FlowNodeEnabled("development") {
			return false
		}
		_, p, _ := s.confirmedDevelopmentPlan()
		return p == nil || !s.developmentPlanCurrent(p)
	}
	if s.mergeMaster() && s.Validation != nil && s.DevelopmentSnapshot() == "" {
		// split 绑定锁定合并路线：保留总任务实例不涉常规路线与开发计划，
		// 停等 children（合并门＋合并 QA 属收尾）。
		ready, expected := s.sliceReceiptProgress()
		message = fmt.Sprintf("the retained master run waits for slice receipts: %d/%d accepted", ready, expected)
		if ready == expected {
			message = ""
		}
	} else if s.SliceChild != nil && !s.RouteConfirmed {
		message = "select the slice route (the topology is inherited from the master)"
	} else if s.SliceChild == nil && (s.Topology == nil || !s.RouteConfirmed) {
		message = "confirm topology and select route"
	} else if s.SliceChild == nil && !s.mergeMaster() && developmentPlanPending() {
		message = "confirm the current development plan with the route"
	} else if !s.validationRequirementCurrent() {
		message = "submit confirmed REQUIREMENT document via OPERATOR_OBSERVATION.validation"
	} else if w := s.currentValidationWave(); w != nil {
		if w.Status == validationComplete && s.promotionPending(cd) {
			message = "organize the final candidate with engine candidate promotion before terminal completion"
		}
		if message == "" && s.adjudicationWave() != nil {
			message = "submit per-finding ADJUDICATE observations"
		}
	}
	if message == "" && len(s.pendingDisputes()) != 0 {
		message = "submit ADJUDICATE rulings on the disputed case reviews"
	}
	if s.validationRequirementCurrent() && s.DevelopmentSnapshot() != "" && s.Validation.Candidate == nil {
		frozen := true
		for _, mode := range s.validationKinds() {
			if !s.caseSetReady(mode) {
				frozen = false
			}
		}
		if frozen {
			if err := s.validateFinalCoverage(); err != nil {
				message = err.Error()
			}
		}
	}
	if s.validationRequirementCurrent() && s.currentValidationWave() != nil {
		if err := s.validateCoverageRelations(); err != nil {
			message = err.Error()
		} else if waiting := s.executionScopePending(); waiting != "" {
			message = waiting
		} else if waiting := s.gateImpactPending(); waiting != "" {
			message = waiting
		}
	}
	if message != "" {
		view.OperatorFacts = append(view.OperatorFacts, Fact{Source: SourceReceipt, Key: "validation", Value: message})
	}
}

func (e *Engine) advanceValidation(s *State, nextRevision uint64) (changed bool, err error) {
	defer func() {
		if err == nil {
			retired, retireErr := e.retireSupersededObservations(s, nextRevision)
			changed, err = changed || retired, retireErr
		}
	}()
	if s.abortRequested() {
		return e.advanceAbort(s, nextRevision)
	}
	if s.resetPending() {
		return e.advanceReset(s, nextRevision)
	}
	for _, d := range s.nodeContinuationDecisions() {
		if d.Continuation.AppliedRevision == 0 && d.Preview.To.Kind == "configuration" {
			return false, nil
		}
	}
	if !s.parentReviewReady() || s.SliceChild != nil && s.Phase == PhaseSliceReady {
		return false, nil
	}
	changed = e.releaseReplacedContent(s)
	changed = s.reconcileValidationRemedyAsks(nextRevision, e.cfg.Definition) || changed
	// token cap 到达＝预算边界：落账 DISPATCH_BUDGET_DISPOSITION Ask（零签发由
	// 签发闸执行、Ask 经本收尾单点）。cap 属派发预算包络——包络未就位（受理
	// 前）不产生该边界；无配置时 cap 维度不参与判定。
	if e.guardEngaged(s) && s.tokenCapExceeded() {
		changed = s.ensureDispatchBudgetAsk(budgetDispositionTarget, nextRevision) || changed
	}
	if made, err := e.advanceCandidateFailures(s, nextRevision); err != nil {
		return changed, err
	} else if made {
		return true, nil
	}
	if s.requirementChangePending() {
		return changed, nil
	}
	bound, err := e.bindConfiguredWorkflow(s)
	if err != nil {
		return changed, err
	}
	changed = changed || bound
	if pipelineEnabled(e.cfg.Definition) && s.RouteConfirmationDue(e.cfg.Definition) && !s.workflowChoiceBlocked(e.cfg.Definition) {
		plan, err := e.currentChildPlan(s)
		if err != nil {
			return changed, err
		}
		if _, confirmed, _ := s.confirmedDevelopmentPlan(); plan != nil && developmentplan.SameWork(confirmed, plan) {
			s.acceptDevelopmentPlan(plan, "")
			if err := e.confirmConfiguredRoute(s); err != nil {
				return changed, err
			}
			changed = true
		}
	}
	if !pipelineEnabled(e.cfg.Definition) || !s.validationRequirementCurrent() || s.Topology == nil || !s.RouteConfirmed {
		return changed, nil
	}
	if s.DeliveryComplete(e.cfg.Definition) {
		return changed, nil
	}
	v := s.Validation
	changed = s.carryCaseBindings() || changed
	if s.RequirementAssemblySource() != "" && v.Candidate != nil {
		v.Candidate = nil
		changed = true
	}
	if prior := s.currentValidationWave(); v.Candidate != nil && prior != nil && prior.Generation != v.Generation {
		sources, _, _, complete := s.developmentSources(e.cfg.Definition)
		if complete && s.validateFinalCoverage() == nil {
			changed = e.freezeValidationWave(s, prior.Scope, "", sources) || changed
		}
	}
	if w := s.currentValidationWave(); w != nil && w.RouteDigest != s.validationRouteDigest(s.RouteConfirmed) && w.Status != validationInvalidated && w.Status != validationRepaired {
		changed = e.rebindValidationRoute(s) || changed
	}
	for _, mode := range s.validationKinds() {
		set := v.Sets[mode]
		if set == nil {
			continue
		}
		if s.restoreQAArtifactScope(mode) {
			changed = true
			continue
		}
		changed = s.settleCaseReview(mode) || changed
		// A frozen blackbox set retires its design-role projection; its resource
		// remains registered until native cleanup proves removal.
		if mode == qa.ReviewBlackbox && set.Status == validationFrozen && s.QAWorktree != "" {
			s.QAWorktree = ""
			changed = true
		}
	}
	w := s.currentValidationWave()
	changed = s.resolveValidationProblems(w, e.cfg.Definition) || changed
	if w != nil && w.Status == validationCollecting {
		changed = s.carryRequirementTargets(w) || changed
		complete := true
		for _, t := range w.Targets {
			if !validationTargetSettled(t.Status) {
				complete = false
			}
		}
		if complete {
			w.Status = validationAdjudicating
			changed = true
		}
	}
	for i := range v.Waves {
		settled, err := e.settleValidationWave(s, &v.Waves[i])
		if err != nil {
			return changed, err
		}
		changed = settled || changed
	}
	changed = s.ensureRepairGates(e.cfg.Definition) || changed
	if s.validationRepairPending(w) && s.repairCompleted(w, e.cfg.Definition) {
		w.Status = validationRepaired
		changed = true
	}
	if e.returnUnrunnableCases(s) {
		return true, nil
	}
	// Checks and workspaces are signed against the wave, the carried verdicts and
	// the wave status that this advance has settled above.
	if made, err := e.advanceQAOperations(s, nextRevision); err != nil || made {
		return changed || made, err
	}
	if made, err := e.advanceProjectChecks(s, nextRevision); err != nil || made {
		return changed || made, err
	}
	if made, err := e.advanceStartChecks(s, nextRevision); err != nil || made {
		return changed || made, err
	}
	if made, err := e.advanceRepairComparisons(s, nextRevision); err != nil || made {
		return changed || made, err
	}
	if made, err := e.advanceDevelopmentChecks(s, nextRevision); err != nil || made {
		return changed || made, err
	}
	if made, err := e.advanceWorkspaces(s, nextRevision); err != nil || made {
		return changed || made, err
	}
	if e.advanceIntegrationCheckpoint(s) {
		return true, nil
	}
	if p, ready := s.nextEditSource(e.cfg.Definition); ready {
		for _, intent := range s.PendingHostActions {
			if intent.Adapter != nil && intent.Adapter.Operation == "op.candidate" && intent.Correlation == candidateCorrelation(p) {
				return changed, nil
			}
		}
		intent, err := e.prepareAdapterIntent(s, nextRevision, "op.candidate", p, "")
		if err != nil {
			return changed, err
		}
		s.PendingHostActions[intent.ActionID] = intent
		return true, nil
	}
	if _, ready := s.repairCandidateParameters(e.cfg.Definition); ready {
		return e.advanceIntegration(s, nextRevision)
	}
	if work := s.nextRepairWork(); work != nil {
		if s.validationDispositionBlocked(work.wave) {
			return changed, nil
		}
		if s.repairRoundBlocked(work) {
			changed = s.ensureValidationAsk(ValidationRequest{Kind: validationRepair, Target: work.wave.ID}, nextRevision) || changed
		}
		if s.repairReady(work) && s.developmentEditResult(work.task) == nil {
			return changed, nil
		}
	}
	if e.advanceDevelopmentGates(s) {
		return true, nil
	}
	if wave := s.currentValidationWave(); developmentGateWave(wave) && wave.Status == validationComplete && s.Validation.Candidate != nil && *s.Validation.Candidate == wave.Candidate {
		s.Validation.Candidate = nil
		changed = true
	}
	if wave := s.currentValidationWave(); developmentGateWave(wave) && wave.Status != validationComplete && wave.Status != validationInvalidated && wave.Status != validationRepaired {
		return changed, nil
	}
	if wave := s.currentValidationWave(); wave != nil && len(wave.IntegratedSlices) > 0 && s.mainlineHeld() {
		return changed, nil
	}
	if _, _, _, complete := s.developmentSources(e.cfg.Definition); !complete {
		if _, integration := s.integrationParameters(e.cfg.Definition); integration {
			return e.advanceIntegration(s, nextRevision)
		}
		return changed, nil
	}
	for _, intent := range s.PendingHostActions {
		if intent.Adapter != nil && intent.Adapter.Operation == "op.candidate" && s.candidateInputsCurrent(intent, e.cfg.Definition, nil) {
			return changed, nil
		}
	}
	set := v.Sets[qa.ReviewWhitebox]
	if s.NativeRoot == "" && set != nil && set.Status == validationReview && set.Candidate == "" && len(set.Paths) == 0 {
		set.Candidate = s.DevelopmentSnapshot()
		changed = true
	}
	params, ready, err := s.currentCandidateParameters(e.cfg.Definition)
	if err != nil || !ready {
		return changed, err
	}
	// Rulings may release a returned case set without changing what it is built from.
	for _, built := range s.candidateHistory(candidateStageReviewReady) {
		p := built.parameters
		if p.Generation == params.Generation && slices.Equal(p.SourceTasks, params.SourceTasks) && candidateCorrelation(p) == candidateCorrelation(params) {
			v.Candidate = &qa.ValidationCandidate{Identity: built.evidence.Identity, Digest: built.evidence.Digest}
			return e.freezeValidationWave(s, qa.ScopeFull, "", params.SourceTasks), nil
		}
	}
	if s.NativeRoot != "" {
		if params.Stage == candidateStageQAArtifact {
			base := s.resource("candidate", params.Base, "ownership:"+candidateCorrelation(params)+":"+strconv.FormatUint(s.Validation.Generation, 10))
			if r, ok := s.NativeResources[base.ID]; !ok || r.Status != resourceReady || s.ResourceCleanupPending(base.ID) {
				made, err := e.ensureWorkspace(s, base, nextRevision)
				return changed || made, err
			}
		}
		r := s.candidateResource(params, e.cfg.Definition)
		if registered, ok := s.NativeResources[r.ID]; !ok || registered.Status != resourceReady || !s.resourceUsable(r.ID) {
			made, err := e.ensureWorkspace(s, r, nextRevision)
			return changed || made, err
		}
	}
	intent, err := e.prepareAdapterIntent(s, nextRevision, "op.candidate", params, "")
	if err != nil {
		return changed, err
	}
	s.PendingHostActions[intent.ActionID] = intent
	return true, nil
}

// releaseReplacedContent retires the candidate and the unfinished wave of
// content the run has moved on from. A changed requirement ends a checkpoint
// wave as well, but its running gates continue on the unchanged content.
func (e *Engine) releaseReplacedContent(s *State) bool {
	v := s.Validation
	if v == nil {
		return false
	}
	changed := false
	if v.Candidate != nil && s.DevelopmentSnapshot() == "" {
		v.Candidate = nil
		changed = true
	}
	w := s.currentValidationWave()
	if w == nil || w.Status == validationComplete || w.Status == validationRepaired || s.validationRepairPending(w) {
		return changed
	}
	replaced := !s.waveDeliveriesCurrent(w)
	outdated := len(w.IntegratedSlices) > 0 && (w.RequirementRevision != v.RequirementRevision || w.Generation != v.Generation)
	if (replaced || outdated) && w.Status != validationInvalidated {
		w.Status = validationInvalidated
		changed = true
	}
	if replaced {
		changed = e.retireValidationWave(s, w.ID, "a slice delivery in the candidate was replaced") || changed
	}
	return changed
}

func (s *State) validateFinalCoverage() error {
	if s.routeHasNoQAModes() {
		return nil
	}
	contract := s.coverageContract(s.Validation.Candidate)
	if err := contract.Validate(); err != nil {
		return err
	}
	for _, mode := range contract.SelectedKinds {
		if s.caseSetWaiver(mode) != "" {
			continue
		}
		set := s.Validation.Sets[mode]
		if set == nil || set.Review == nil {
			return fmt.Errorf("QA %s has no complete review", mode)
		}
		c := modeCoverageContract(contract, mode)
		if _, err := c.ValidateReviews([]qa.ReviewResult{*set.Review}); err != nil {
			return err
		}
	}
	return s.validateManifestRelations(contract.Manifests)
}

func decodeCandidateEvidence(receipt HostActionReceipt) (CandidateEvidence, error) {
	var evidence CandidateEvidence
	if receipt.AdapterEvidence == nil {
		return evidence, validationError("candidate receipt needs typed adapter evidence")
	}
	data, err := json.Marshal(receipt.AdapterEvidence.Values)
	if err != nil {
		return evidence, err
	}
	err = json.Unmarshal(data, &evidence)
	return evidence, err
}

// ReadCandidateReceipt reads a receipt together with the parameters it was
// signed for.
func ReadCandidateReceipt(intent HostActionIntent, receipt HostActionReceipt) (CandidateParameters, CandidateEvidence, error) {
	params, err := candidateParameters(intent)
	if err != nil {
		return params, CandidateEvidence{}, err
	}
	evidence, err := decodeCandidateEvidence(receipt)
	if err != nil {
		return params, CandidateEvidence{}, err
	}
	if evidence.ParametersDigest != intent.PayloadDigest {
		return params, CandidateEvidence{}, validationError("candidate receipt differs from its signed parameters")
	}
	return params, evidence, nil
}

// validateCandidateReceipt checks the completed operation independently of
// whether its input still applies, before any requirement barrier can hold it.
func validateCandidateReceipt(provider string, intent HostActionIntent, receipt HostActionReceipt) (CandidateParameters, CandidateEvidence, error) {
	params, evidence, err := ReadCandidateReceipt(intent, receipt)
	if err != nil {
		return params, CandidateEvidence{}, err
	}
	if evidence.WorkspaceID != params.WorkspaceID || evidence.Identity == "" || evidence.Digest == "" {
		return params, CandidateEvidence{}, validationError("candidate receipt lacks bound workspace and native identity/digest")
	}
	expected := slices.Clone(params.Paths)
	actual := slices.Clone(evidence.Paths)
	slices.Sort(expected)
	slices.Sort(actual)
	if !slices.Equal(expected, actual) {
		return params, CandidateEvidence{}, validationError("candidate receipt does not account for every declared path")
	}
	if evidence.GateView != nil && params.Stage != candidateStageCheckSource && params.Stage != candidateStageReviewReady && !(params.Stage == candidateStageDevelopment && params.RepairTask != nil) {
		return params, CandidateEvidence{}, validationError("gate ownership evidence belongs to an issued editing, final or repair source range")
	}
	switch params.Stage {
	case candidateStagePromotion:
		p, proof := params.Promotion, evidence.Promotion
		if p == nil || proof == nil || proof.OperationID != intent.ActionID || proof.Provider != provider || proof.SourceWorkspace != p.SourceWorkspace || proof.Source != p.Source || proof.SourceDigest != p.SourceDigest || proof.TargetRoot != p.TargetRoot || proof.TargetBase != p.TargetBase || proof.Final != evidence.Identity || proof.FinalDigest != evidence.Digest || proof.FinalDigest != p.SourceDigest || proof.SupersedesActionID != p.SupersedesActionID || digestOfCanonical(proof.TargetStart) != digestOfCanonical(p.TargetStart) {
			return params, CandidateEvidence{}, validationError("promotion receipt lacks the signed native source, target prefix and final mapping")
		}
	case candidateStageMergeStart, candidateStageMergeFinish:
		if err := validateIntegrationReceipt(params, evidence); err != nil {
			return params, CandidateEvidence{}, err
		}
	case candidateStageDevelopment, candidateStageAuthoring, candidateStageCheckSource:
	case candidateStageQAArtifact:
		// The isolated immutable artifact supplies the original independent
		// review. Test-only judgment is admitted when that review is accepted.
	case candidateStageReviewReady:
		if len(params.QAArtifacts) > 0 && (!evidence.TestOnly || !evidence.ProductionViewEqual) {
			return params, CandidateEvidence{}, validationError("final QA artifact requires bound independent review and exact production comparison")
		}
		if strings.TrimSpace(params.ReviewBase) == "" || evidence.GateView == nil {
			return params, CandidateEvidence{}, validationError("final candidate requires its native review base and complete gate ownership view")
		}
		owned := map[string]bool{}
		for _, path := range evidence.GateView.TestOwnedPaths {
			if strings.TrimSpace(path) == "" || owned[path] {
				return params, CandidateEvidence{}, validationError("gate ownership view requires unique nonempty paths")
			}
			owned[path] = true
		}
		if !params.Finalize {
			return params, CandidateEvidence{}, validationError("final candidate must include commit organization before validation")
		}
	default:
		return params, CandidateEvidence{}, validationError("unknown candidate stage")
	}
	return params, evidence, nil
}

// applyCandidateReceipt settles completed receipts through the same
// applicability check; superseded output remains an observed external fact.
// The workspace's registered identity is the commit it now stands at, whether
// or not the run still adopts the effect.
func (e *Engine) applyCandidateReceipt(s *State, intent HostActionIntent, receipt HostActionReceipt) error {
	if intent.Adapter == nil || intent.Adapter.Operation != "op.candidate" {
		return nil
	}
	params, evidence, err := validateCandidateReceipt(s.NativeVCS(), intent, receipt)
	if err != nil {
		return err
	}
	if params.Stage == candidateStagePromotion {
		return e.applyPromotionReceipt(s, intent, params, evidence, receipt)
	}
	if effect := s.ReconciledEffects[intent.ActionID]; effect.Status == "SUPERSEDED" || effect.Status == "WITHDRAWN" {
		return nil
	}
	applicable := s.nativeEffectApplicable(intent, e.cfg.Definition)
	if r, ok := s.NativeResources[params.WorkspaceID]; ok {
		r.Identity = evidence.Identity
		s.NativeResources[r.ID] = r
	}
	if !applicable {
		return nil
	}
	v := s.Validation
	switch params.Stage {
	case candidateStageMergeStart:
		return nil
	case candidateStageQAArtifact:
		if v.Sets[qa.ReviewWhitebox].Candidate != "" {
			return nil
		}
	case candidateStageReviewReady:
		if v.Candidate != nil {
			return nil
		}
	}
	switch params.Stage {
	case candidateStageQAArtifact:
		v.Sets[qa.ReviewWhitebox].Candidate = evidence.Identity
	case candidateStageReviewReady:
		if err := s.validateFinalCoverage(); err != nil && s.developmentGateRepair() == nil {
			return validationReject(err)
		}
		v.Candidate = &qa.ValidationCandidate{Identity: evidence.Identity, Digest: evidence.Digest}
		scope := qa.ScopeFull
		if prior := s.currentValidationWave(); prior != nil {
			next := &ValidationWave{Candidate: *v.Candidate, RequirementRevision: v.RequirementRevision, Generation: v.Generation, RouteDigest: s.validationRouteDigest(s.RouteConfirmed), SourceTasks: params.SourceTasks, Coverage: s.coverageContract(v.Candidate)}
			if prior.Status == validationRepaired && s.sameDeliveries(prior.Candidate.Identity, v.Candidate.Identity) {
				scope = qa.ScopeAffected
			} else if s.RequirementAssemblyReceipt(prior, next) != "" {
				scope = qa.ScopeAffected
			} else if prior.Generation != v.Generation && prior.Candidate == *v.Candidate {
				scope = prior.Scope
			}
		}
		e.freezeValidationWave(s, scope, "", params.SourceTasks)
	}
	return nil
}
func (e *Engine) freezeValidationWave(s *State, scope qa.ScopeMode, authorization string, sources []TaskKey) bool {
	if repair := s.developmentGateRepair(); repair != nil {
		return e.freezeValidationWaveAt(s, scope, authorization, sources, *s.Validation.Candidate, repair.CheckpointTasks)
	}
	return e.freezeValidationWaveAt(s, scope, authorization, sources, *s.Validation.Candidate, nil)
}

func (e *Engine) freezeValidationWaveAt(s *State, scope qa.ScopeMode, authorization string, sources []TaskKey, candidate qa.ValidationCandidate, batchTasks []TaskKey) bool {
	if len(batchTasks) == 0 && s.validateCoverageRelations() != nil {
		return false
	}
	v := s.Validation
	versions := map[qa.ReviewKind]string{}
	if len(batchTasks) == 0 {
		for _, mode := range s.validationKinds() {
			versions[mode] = v.Sets[mode].Version
		}
	}
	w := ValidationWave{SourceTasks: slices.Clone(sources), AuthorizationRequest: authorization, Candidate: candidate, RequirementRevision: v.RequirementRevision, Generation: v.Generation, RouteDigest: s.validationRouteDigest(s.RouteConfirmed), Versions: versions, Status: validationCollecting, Scope: scope, Targets: map[string]*ValidationTarget{}}
	w.LimitHistory = []review.LimitInterval{s.roundLimitInterval("repair")}
	if _, plan, _ := s.confirmedDevelopmentPlan(); plan != nil {
		if tasks, checkpoint := s.planCheckpoint(e.cfg.Definition, plan); checkpoint {
			w.CheckpointTasks = tasks
		}
	}
	if len(batchTasks) > 0 {
		w.CheckpointTasks = slices.Clone(batchTasks)
	}
	w.Coverage = s.coverageContract(&candidate)
	if len(batchTasks) == 0 {
		for _, mode := range s.validationKinds() {
			if v.Sets[mode].Review != nil {
				w.Reviews = append(w.Reviews, *v.Sets[mode].Review)
			}
		}
	}
	prior := s.currentValidationWave()
	previous := ""
	casesOnly := false
	if prior != nil {
		previous = prior.ID
		if len(batchTasks) == 0 && authorization == "" {
			w.AuthorizationRequest, _, _ = s.qaArtifactRevisionScope(qa.ReviewBlackbox)
			if w.AuthorizationRequest == "" {
				w.AuthorizationRequest, _ = s.designReopening(qa.ReviewBlackbox)
			}
			// A reopening belongs to the wave after the one that it reopened.
			request := s.blackboxReopenRequest(&w)
			if request == nil || request.QAReopenImpact().WaveID != prior.ID {
				w.AuthorizationRequest = ""
			}
			casesOnly = s.onlyCasesRevised(prior, &w)
			if !casesOnly {
				w.AuthorizationRequest = ""
			}
			reusable := slices.ContainsFunc(w.Coverage.SelectedKinds, func(mode qa.ReviewKind) bool { return s.passedBefore(&w, mode) })
			if casesOnly && reusable {
				w.Scope = qa.ScopeAffected
			}
		}
	}
	// A new frozen responsibility follows its predecessor. Retrying an
	// obligation keeps its original wave, TaskKey and frozen expected set.
	w.ID = digestOfCanonical(struct {
		Previous      string
		Candidate     qa.ValidationCandidate
		Versions      map[qa.ReviewKind]string
		Route         string
		Scope         qa.ScopeMode
		Generation    uint64
		Authorization string
		Checkpoint    []TaskKey
		Sources       []TaskKey
	}{previous, w.Candidate, versions, w.RouteDigest, w.Scope, v.Generation, w.AuthorizationRequest, w.CheckpointTasks, w.SourceTasks})
	w.ID = strings.TrimPrefix(w.ID, "sha256:")
	if prior != nil && prior.Generation != w.Generation && prior.Candidate != w.Candidate && s.RequirementAssemblyReceipt(prior, &w) == "" {
		e.retireValidationWave(s, prior.ID, "candidate changed after requirement confirmation")
	}
	if prior != nil {
		if prior.Candidate == w.Candidate {
			w.ExtraAuthorized = prior.ExtraAuthorized
		}
	}
	if len(batchTasks) > 0 {
		for _, task := range batchTasks {
			batch, known := s.plannedBatchSource(task)
			if !known || batch.Spike {
				continue
			}
			var held *ValidationWave
			for _, wave := range s.acceptedWaves() {
				if slices.Contains(wave.SourceTasks, task) {
					held = wave
				}
			}
			for _, gate := range s.developmentGates() {
				key := s.validationRequiredTask(pipelineTask(e.cfg.Definition, definition.HandlerGate, s.developmentGateScope(w.ID, task, gate)), &w, e.cfg.Definition)
				target := &ValidationTarget{Task: key, Kind: validationTargetGate, Gate: gate, BatchID: batch.ID, Status: validationPending}
				if held != nil {
					s.carryGateResult(target, held, &w, e.cfg.Definition)
				}
				w.Targets[key.String()] = target
			}
		}
		w.ExpectedDigest = validationExpectedDigest(&w)
		v.Waves = append(v.Waves, w)
		return true
	}

	for _, gate := range s.SelectedGates {
		if s.mergeMaster() && !slices.Contains(mergeRouteGates(), gate) {
			continue
		}
		mode := gateReviewKind(gate)
		if mode != "" && !s.FlowNodeEnabled("qa") || mode == "" && !s.FlowNodeEnabled("gate") {
			continue
		}
		target := &ValidationTarget{Status: validationPending, Gate: gate, Kind: validationTargetGate}
		handler := definition.HandlerGate
		part := gate
		if mode != "" {
			handler = definition.HandlerQAExecution
			part = string(mode)
			target.Mode = mode
			target.Kind = validationTargetQA
			target.Gate = ""
		}
		target.Task = s.validationRequiredTask(pipelineTask(e.cfg.Definition, handler, w.ID+":"+part), &w, e.cfg.Definition)
		if prior != nil {
			if prior.Generation != w.Generation || s.RequirementAssemblyReceipt(prior, &w) != "" {
				s.carryRequirementTarget(target, prior, &w)
			} else if prior.Candidate == w.Candidate && prior.RouteDigest != w.RouteDigest {
				s.carryRouteTarget(target, prior, &w)
			}
			if mode == "" && target.Status == validationPending {
				s.carryGateResult(target, prior, &w, e.cfg.Definition)
			}
		}
		// Revised cases have their own scope, which is fixed once the wave exists.
		if prior != nil && w.AuthorizationRequest == "" && !casesOnly {
			s.carryExecutionScope(target, prior, &w)
		}
		if mode != "" {
			if request := s.caseSetWaiver(mode); request != "" {
				target.Status = validationAuthorizedSkip
				target.DispositionReason = s.Decisions[request].Validation.Reason
			} else if _, approved, err := s.executionContract(mode, &w); err == nil && len(approved.Entries) == 0 {
				continue // Rulings left none of its cases to execute.
			}
		}
		w.Targets[target.Task.String()] = target
	}
	s.addProjectCheckTarget(&w, prior)
	s.addChildValidationTargets(&w, e.cfg.Definition)
	w.ExpectedDigest = validationExpectedDigest(&w)
	v.Waves = append(v.Waves, w)
	current := &v.Waves[len(v.Waves)-1]
	if current.Scope == qa.ScopeAffected && casesOnly {
		s.fixReopenedExecutionScope(&v.Waves[len(v.Waves)-2], current)
	}
	return true
}

// The frozen expected set includes the current candidate and every native
// child reuse proof. Result status and execution progress remain mutable.
func validationExpectedDigest(w *ValidationWave) string {
	reuse := map[string]*ValidationReuse{}
	for key, target := range w.Targets {
		if target.Reuse != nil {
			reuse[key] = target.Reuse
		}
	}
	return digestOfCanonical(struct {
		IntegratedSlices []string `json:"integratedSlices,omitempty"`
		Candidate        qa.ValidationCandidate
		Versions         map[qa.ReviewKind]string
		Route            string
		Targets          []string
		Scope            qa.ScopeMode
		Reuse            map[string]*ValidationReuse `json:"reuse,omitempty"`
	}{w.IntegratedSlices, w.Candidate, w.Versions, w.RouteDigest, sortedTargetKeys(w), w.Scope, reuse})
}

// A verdict and its dispositions apply while the gate reviews the same content.
// P2 completion can carry only genuine passes or failures whose verified
// problems were covered by that repair.
func (s *State) carryGateResult(target *ValidationTarget, prior, current *ValidationWave, cd *definition.CompiledDefinition) {
	if slices.Contains(s.requiredWorkTasks(), target.Task) {
		return
	}
	for _, previous := range prior.Targets {
		if !sameTarget(previous, target) {
			continue
		}
		if !s.sameGateResponsibility(prior, previous, current, target) {
			return
		}
		sourceWave, responsibility := s.targetResponsibility(prior, previous)
		if prior.Generation != current.Generation && !s.validationWorkCarryAuthorized(responsibility.ResultAction, responsibility.Task) {
			return
		}
		if prior.Candidate == current.Candidate && (previous.GateImpact != nil || validationTargetSettled(previous.Status)) {
			s.carryValidationTarget(target, previous, prior, current)
			return
		}
		repairs, repairOnly := s.candidateRepairChanges(prior, current)
		if !repairOnly || len(repairs) == 0 {
			return
		}
		for _, repair := range repairs {
			if !repair.wave.Repair.PureP2 || !s.repairCompleted(repair.wave, cd) {
				return
			}
		}
		if previous.Status != OutcomePass && previous.Status != OutcomeFail {
			return
		}
		covered := false
		var completion *WorkerResult
		for _, finding := range s.Validation.Findings {
			if s.validationFindingTarget(sourceWave, finding) != responsibility || len(finding.History) == 0 {
				continue
			}
			resolution := finding.History[len(finding.History)-1]
			if resolution.noRepairDuty() || resolution.Severity == "P3" {
				continue
			}
			if resolution.Severity != "P2" {
				return
			}
			var matched *WorkerResult
			for _, repair := range repairs {
				if repair.result != nil && repair.wave.Repair.PureP2 && slices.Contains(repair.wave.Repair.Problems, resolution.ProblemID) {
					matched = repair.result
					break
				}
			}
			if matched == nil {
				return
			}
			if completion == nil || matched.ActionID < completion.ActionID {
				completion = matched
			}
			covered = true
		}
		if covered {
			target.Status, target.ResultAction = OutcomePass, completion.ActionID
			return
		}
		if previous.Status == OutcomePass && !s.mergeMaster() {
			target.GateImpact = &GateImpact{SourceWave: prior.ID}
		}
		return
	}
}

// adjudicateValidation records judgments of findings adjudicationMembers
// admitted on wave w. A finding that creates a problem is recorded before any
// finding that joins it.
func (e *Engine) adjudicateValidation(s *State, w *ValidationWave, items []FindingResolution, revision uint64) error {
	failures := failedRecords{}
	returns := caseReturns{}
	var creating, joining []int
	for index, item := range items {
		if createsProblem(item.Decision) {
			creating = append(creating, index)
		} else {
			joining = append(joining, index)
		}
	}
	for _, index := range append(creating, joining...) {
		item := items[index]
		f := s.Validation.Findings[item.FindingID]
		target := s.validationFindingTarget(w, f)
		if f.ExecutionFailure != nil {
			if _, records := failures.of(s, f); len(records) == 0 {
				return validationError("execution failure does not reference actual failed case evidence")
			}
		}
		// What a record inherits is derived here from the problem it joins.
		item.Inherited = ""
		switch {
		case createsProblem(item.Decision):
			if item.Decision == FindingDeferred && target.Kind != validationTargetGate && !s.failedBefore(target, f) {
				return judgmentError(index, "只有门审发现，或改动前同样没通过的完整检查，才能判为 DEFERRED")
			}
			if item.ProblemID != "" {
				return validationError(item.Decision + " problem identity is assigned by the engine")
			}
			item.ProblemID = FindingProblemID(*f)
			s.Validation.Problems[item.ProblemID] = &ValidationProblem{ID: item.ProblemID, FindingIDs: []string{f.ID}}
		case item.Decision == FindingSameAs:
			p := s.Validation.Problems[item.ProblemID]
			if p == nil {
				return validationError("SAME_AS references an unknown problem")
			}
			item.Inherited = s.inheritedDisposal(item.ProblemID, f.ExecutionFailure != nil)
			if f.ExecutionFailure != nil && item.Inherited != "" && item.Inherited != "waived" {
				return judgmentError(index, "所选问题已经了结，执行仍然失败时不能判为 SAME_AS：产品有问题判 NEW，测试有问题判 DISMISSED，完整检查改动前就没通过判 DEFERRED")
			}
			if !slices.Contains(p.FindingIDs, f.ID) {
				p.FindingIDs = append(p.FindingIDs, f.ID)
			}
		case item.Decision == FindingDismissed:
			if item.ProblemID != "" {
				return validationError("dismissed finding cannot create a problem")
			}
			if target.Kind == validationTargetCheck {
				named := slices.ContainsFunc(w.checkCases(), func(c qa.AcceptanceCase) bool { return c.CaseID == item.Case })
				if !named {
					return validationError("a dismissed complete check names the whitebox case that broke it")
				}
			}
			if place := f.returnedPlace(item); place != "" {
				comparisons, run := s.failureEvidence(f)
				reason := strings.Join(append([]string{"执行时没有通过。"}, comparisons...), "\n")
				returns.add(target.caseKind(), place, caseReturn{reason: reason, run: run, ruling: item.Reason})
			}
		default:
			return validationError("finding decision must be NEW/SAME_AS/DISMISSED/DEFERRED")
		}
		item.AcceptedRevision = revision
		f.History = append(f.History, item)
	}
	s.returnCases(returns, revision)
	return nil
}
func (s *State) validationFindingsAdjudicated(w *ValidationWave) bool {
	for _, finding := range s.Validation.Findings {
		if s.validationFindingTarget(w, finding) != nil && len(finding.History) == 0 {
			return false
		}
	}
	return true
}

func (s *State) validationDispositionReady(w *ValidationWave) bool {
	return w != nil && (s.validationRepairPending(w) || w.Status == validationAdjudicating && len(s.validationObligations(w)) > 0 && s.validationFindingsAdjudicated(w))
}

func validationRepairProblems(obligations []validationObligation) ([]string, bool) {
	var problems []string
	pureP2 := true
	for _, obligation := range obligations {
		if len(obligation.failedCases) == 0 {
			problems = append(problems, obligation.id)
			pureP2 = pureP2 && obligation.pureP2
		}
	}
	slices.Sort(problems)
	return slices.Compact(problems), pureP2
}

func (e *Engine) settleValidationWave(s *State, w *ValidationWave) (bool, error) {
	if w == nil {
		return false, nil
	}
	// Settlement belongs to the current adjudicating projection or an unfinished
	// original repair. Replacement tasks retain their source wave as evidence.
	currentProjection := w == s.currentValidationWave() && w.Generation == s.Validation.Generation && w.RequirementRevision == s.Validation.RequirementRevision && (w.Status == validationAdjudicating || w.Status == validationRepair || w.Status == validationComplete)
	pending := s.validationRepairPending(w)
	if !currentProjection && (!pending || s.repairCompleted(w, e.cfg.Definition)) || !s.validationFindingsAdjudicated(w) {
		return false, nil
	}
	obligations := s.validationObligationDetails(w)
	problems, pureP2 := validationRepairProblems(obligations)
	if len(problems) == 0 {
		if pending {
			for _, work := range s.repairMembers(w) {
				if err := s.retireRepairWork(work, "candidate repair obligations were explicitly waived"); err != nil {
					return false, err
				}
			}
		}
		// Every failure left without a problem was returned to its case design.
		if len(obligations) != 0 && w == s.currentValidationWave() {
			e.invalidateValidation(s, w, "failed cases were returned to their design")
			return true, nil
		}
		// An earlier projection may already have retired the shared repair.
		changed := pending || w.Status == validationRepair
		if changed {
			w.Status = validationAdjudicating
		}
		if !s.validationEvidenceComplete(w) || !developmentGateWave(w) && len(w.IntegratedSlices) == 0 && s.validateCoverageRelations() != nil {
			return changed, nil
		}
		if w.Status == validationComplete {
			return changed, nil
		}
		if w.Repair == nil {
			w.Counted = s.validationWaveCountable(w)
		}
		w.Status = validationComplete
		return true, nil
	}
	// A candidate's signed plan is immutable across projections of its wave.
	// New obligations still need disposition when that plan can no longer run.
	if s.signedCandidateRepair(w) != nil {
		if w.Status == validationComplete {
			w.Status = validationAdjudicating
			return true, nil
		}
		return false, nil
	}
	if !s.FlowNodeEnabled("repair") {
		changed := w.Status != validationAdjudicating
		w.Status = validationAdjudicating
		return changed, nil
	}

	task := pipelineTask(e.cfg.Definition, definition.HandlerRepair, s.waveProjections(w)[0].ID)
	current := s.replacementFold(task)
	_, issued := s.repairIssue(current)
	requeued := issued == 0 && s.developmentResultRecord(current) == nil && s.repairTaskFinished(current)
	if requeued {
		// New findings continue the unique unsigned plan. No issued execution or
		// ended retry is reopened; the waiver decision retains its original scope.
		s.replaceTaskObligation(current)
	}
	changed := requeued || w.Status != validationRepair || w.Repair == nil || !slices.Equal(w.Repair.Problems, problems) || w.Repair.PureP2 != pureP2
	if !changed {
		return false, nil
	}
	w.Counted = w.Counted || s.validationWaveCountable(w)
	w.Status = validationRepair
	w.Repair = &ValidationRepair{Task: task, Problems: problems, PureP2: pureP2}
	return changed, nil
}

// Validation counting follows the review-ready snapshot, not execution scope.
func (s *State) validationWaveCountable(w *ValidationWave) bool {
	var baseline *ValidationWave
	for i := range s.Validation.Waves {
		prior := &s.Validation.Waves[i]
		if prior.ID == w.ID {
			break
		}
		if prior.Candidate != w.Candidate || !sameTaskSet(prior.SourceTasks, w.SourceTasks) {
			baseline = prior
		}
	}
	repairs, repairOnly := s.candidateRepairChanges(baseline, w)
	if (len(w.CheckpointTasks) > 0 || len(w.IntegratedSlices) > 0) && len(repairs) == 0 {
		return false
	}
	pureP2 := repairOnly && len(repairs) > 0
	for _, work := range repairs {
		pureP2 = pureP2 && work.wave.Repair.PureP2
	}
	if pureP2 {
		for _, obligation := range s.validationObligationDetails(w) {
			if !obligation.pureP2 {
				pureP2 = false
				break
			}
		}
	}
	if pureP2 {
		return false
	}

	for i := range s.Validation.Waves {
		prior := &s.Validation.Waves[i]
		if prior.ID == w.ID {
			break
		}
		if prior.Candidate == w.Candidate && prior.Counted {
			return false
		}

	}
	return true
}

func (e *Engine) applyPromotionReceipt(s *State, intent HostActionIntent, params CandidateParameters, evidence CandidateEvidence, receipt HostActionReceipt) error {
	if effect := s.ReconciledEffects[intent.ActionID]; effect.Status == "SUPERSEDED" || effect.Status == "WITHDRAWN" {
		return nil
	}
	if !s.promotionAuthorized(params) {
		return validationError("promotion receipt has no originally qualified validation source")
	}
	p := evidence.Promotion
	chain, err := s.PromotionChain(intent)
	if err != nil {
		return err
	}
	for _, previous := range chain[1:] {
		s.retireNative(previous, "SUPERSEDED", receipt.Digest, nil, intent.Revision)
	}
	if s.CandidatePromotion != nil {
		if latest, ok := s.HostIntent(s.CandidatePromotion.OperationID); ok && latest.Revision > intent.Revision {
			return nil
		}
	}
	s.CandidatePromotion = p
	for id, resource := range s.NativeResources {
		if resource.Borrowed && (resource.Identity == p.TargetStart.Head || resource.Identity == p.Source) {
			resource.Identity = p.Final
			s.NativeResources[id] = resource
		}
	}
	s.PromotedSnapshot, s.PromotedDigest = p.Final, p.FinalDigest
	for _, step := range e.cfg.Definition.Steps {
		if payload, ok := step.Payload.(definition.CompiledHostActionStep); ok && payload.Operation == "op.candidate" && !slices.Contains(s.Completed, step.Header.ID) {
			if err := s.CompleteStep(step.Header.ID, e.cfg.Definition); err != nil {
				return err
			}
		}
	}
	return nil
}

type acceptedCandidateReceipt struct {
	intent     HostActionIntent
	parameters CandidateParameters
	evidence   CandidateEvidence
}

func (s *State) acceptedCandidateReceipts() []acceptedCandidateReceipt {
	return s.candidateReceipts(nil)
}

// candidateHistory lists the accepted candidate effects that stand, newest
// first: those of the given stages, or all.
func (s *State) candidateHistory(stages ...string) []acceptedCandidateReceipt {
	history := slices.DeleteFunc(s.candidateReceipts(nil, stages...), func(step acceptedCandidateReceipt) bool {
		status := s.ReconciledEffects[step.intent.ActionID].Status
		return status == "SUPERSEDED" || status == "WITHDRAWN"
	})
	slices.SortFunc(history, func(a, b acceptedCandidateReceipt) int { return cmp.Compare(b.intent.Revision, a.intent.Revision) })
	return history
}

func (s *State) candidateReceipts(candidate *qa.ValidationCandidate, stages ...string) []acceptedCandidateReceipt {
	var accepted []acceptedCandidateReceipt
	for action, receipt := range s.HostActionReceipts {
		if receipt.AdapterOperation != "op.candidate" || receipt.Status != HostActionStatusExecuted {
			continue
		}
		if candidate != nil && (receipt.AdapterEvidence == nil || receipt.AdapterEvidence.Values["identity"] != candidate.Identity || receipt.AdapterEvidence.Values["digest"] != candidate.Digest) {
			continue
		}
		intent, exists := s.HostIntent(action)
		if !exists || len(stages) != 0 && !slices.Contains(stages, adapterParam[string](intent, "stage")) {
			continue
		}
		parameters, evidence, err := ReadCandidateReceipt(intent, receipt)
		if err == nil {
			accepted = append(accepted, acceptedCandidateReceipt{intent, parameters, evidence})
		}
	}
	return accepted
}

func (s *State) finalizedDelivery(candidate qa.ValidationCandidate) acceptedCandidateReceipt {
	var selected acceptedCandidateReceipt
	for _, receipt := range s.candidateReceipts(&candidate) {
		status := s.ReconciledEffects[receipt.intent.ActionID].Status
		if receipt.parameters.Stage == candidateStageReviewReady && status != "SUPERSEDED" && status != "WITHDRAWN" && receipt.intent.Revision > selected.intent.Revision {
			selected = receipt
		}
	}
	return selected
}

func (selected acceptedCandidateReceipt) fileIdentities() map[string]string {
	var files map[string]string
	for _, change := range selected.evidence.Changes {
		if !slices.Contains(selected.evidence.Paths, change.Path) || change.Kind == "D" || change.Object == "" {
			continue
		}
		if files == nil {
			files = map[string]string{}
		}
		files[change.Path] = change.Object
	}
	return files
}
