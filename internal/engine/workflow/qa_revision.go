package workflow

import (
	"fmt"
	"maps"
	"reflect"
	"slices"

	"formal-gates/internal/engine/definition"
	"formal-gates/internal/engine/qa"
)

func (s *State) blackboxReopenRequest(wave *ValidationWave) *ValidationRequest {
	id := wave.AuthorizationRequest
	r := s.PendingAsks[id].Validation
	d := s.Decisions[id]
	if !qaArtifactReopenApproved(r, d.Choice) || r.Mode != qa.ReviewBlackbox || len(r.AffectedCases) == 0 {
		return nil
	}
	return r
}

// casesRevised reports that the blackbox cases of a wave revise those of the wave
// before it: the user reopened them, or the execution returned some to their
// designer.
func (s *State) casesRevised(prior, current *ValidationWave) bool {
	if s.blackboxReopenRequest(current) != nil {
		return true
	}
	set := s.Validation.Sets[qa.ReviewBlackbox]
	if set == nil {
		return false
	}
	return slices.ContainsFunc(set.ReviewHistory, func(reviewed qa.CaseReviewEvidence) bool {
		return reviewed.Executed && reviewed.Manifest.Version() == prior.Versions[qa.ReviewBlackbox]
	})
}

// onlyCasesRevised reports that the current wave checks the content of the wave
// before it, for the same requirement and work, with revised blackbox cases.
func (s *State) onlyCasesRevised(prior, current *ValidationWave) bool {
	return s.casesRevised(prior, current) && prior.Candidate == current.Candidate &&
		prior.Generation == current.Generation && prior.RequirementRevision == current.RequirementRevision &&
		reflect.DeepEqual(prior.Coverage.RequiredSources, current.Coverage.RequiredSources) &&
		prior.RouteDigest == current.RouteDigest && sameTaskSet(prior.SourceTasks, current.SourceTasks)
}

func sameWaveCase(prior, current *ValidationWave, mode qa.ReviewKind, caseID string) bool {
	identity := func(w *ValidationWave) string {
		for _, manifest := range w.Coverage.Manifests {
			if manifest.Binding.ReviewKind == mode {
				return qa.CaseReviewIdentity(manifest, caseID)
			}
		}
		return ""
	}
	before := identity(prior)
	return before != "" && before == identity(current)
}

// QARevisionInstruction projects original accepted sources for the issued
// revision. Their result, review and decision owners remain in State.
type QARevisionInstruction struct {
	Decision       *RecordedDecision  `json:"decision,omitempty"`
	Request        *ValidationRequest `json:"request,omitempty"`
	ReviewFeedback *qa.ReviewResult   `json:"reviewFeedback,omitempty"`
	// FailedItems holds what each place that still has to change was judged by.
	FailedItems map[string]string `json:"failedItems,omitempty"`
	// ReviewedItems holds the reviewed text of every case and shared step.
	ReviewedItems map[string]string    `json:"reviewedItems,omitempty"`
	Execution     *QARevisionExecution `json:"execution,omitempty"`
	// FailedRuns holds the failures of the cases that the user reopened.
	FailedRuns []FailedCaseRun `json:"failedRuns,omitempty"`
}

// FailedCaseRun is a failure that the listed cases share, as they last ran.
type FailedCaseRun struct {
	Cases       []string `json:"cases"`
	Comparisons []string `json:"comparisons"`
	Run         string   `json:"run"`
}

func (r *QARevisionInstruction) Review() *qa.ReviewResult {
	if r == nil {
		return nil
	}
	return r.ReviewFeedback
}

// QARevisionExecution holds the calls that an interrupted execution still lacks.
type QARevisionExecution struct {
	CommandCases       []string `json:"commandCases"`
	CommandSources     []string `json:"commandSources"`
	InterruptionReason string   `json:"interruptionReason,omitempty"`
	BlockingFact       string   `json:"blockingFact,omitempty"`
	NoValidSubmission  bool     `json:"noValidSubmission,omitempty"`
}

// ValidateDesignRevision compares the issued draft and the proposal against
// the same accepted review and invocation sources. A checkpoint must leave
// a strict subset of their combined duties. Only places with an accepted
// finding change; what the user reopened is free to.
func (r *QARevisionInstruction) ValidateDesignRevision(issued, manifest qa.AcceptanceManifest, affected []string, result *ValidationResult) error {
	if r == nil {
		return nil
	}
	declined := map[string]bool{}
	for _, answer := range result.Answers {
		if !answer.Accept {
			declined[qa.ReviewPlace(answer.Group, answer.ID)] = true
		}
	}
	if err := r.keepsReviewedItems(issued, manifest, declined); err != nil {
		return err
	}
	sources := slices.DeleteFunc(slices.Sorted(maps.Keys(r.FailedItems)), func(source string) bool { return declined[source] })
	calls := r.Execution != nil && len(r.Execution.CommandSources) != 0
	if !calls && len(sources) == 0 {
		return nil
	}
	var editable map[string]bool
	if calls {
		editable = qa.EditableSharedSteps(issued, affected, r.Review())
	}
	type duty struct {
		source      string
		missingCall bool
	}
	pending := func(m qa.AcceptanceManifest, changed []string) ([]duty, error) {
		var items []duty
		if calls {
			missing, err := r.Execution.missingCalls(m, affected, editable)
			if err != nil {
				return nil, err
			}
			for _, source := range missing {
				items = append(items, duty{source: source, missingCall: true})
			}
		}
		for _, source := range sources {
			if qa.ReviewSourceIdentity(m, source, changed...) == r.FailedItems[source] {
				items = append(items, duty{source: source})
			}
		}
		return items, nil
	}
	var paths []string
	if manifest.Binding.ReviewKind == qa.ReviewWhitebox && result.Development != nil {
		paths = result.Development.Paths
	}
	remaining, err := pending(manifest, paths)
	if err != nil {
		return err
	}
	if result.Checkpoint {
		before, err := pending(issued, nil)
		if err != nil {
			return err
		}
		hint := "每次至少修订一项尚未修改的退回项，或为 missingCalls 中一项仍需执行且可修改的条目补齐实际 operations 或精确 Go 测试引用。"
		for _, item := range remaining {
			if !slices.Contains(before, item) {
				return fmt.Errorf("checkpoint 不能重新产生缺项或恢复已修订的退回原稿。请核对 %s。%s", qaSourcePosition(issued, item.source), hint)
			}
		}
		if len(remaining) < len(before) {
			return nil
		}
		if len(before) == 0 {
			return fmt.Errorf("已无待修订的原项或待补调用。请保留有效 operations 和失败对照，完善后直接送审，不再提交 checkpoint")
		}
		return fmt.Errorf("checkpoint 未减少待处理项。请核对 %s。%s", qaSourcePosition(issued, before[0].source), hint)
	}
	if len(remaining) == 0 {
		return nil
	}
	position := qaSourcePosition(issued, remaining[0].source)
	if remaining[0].missingCall {
		return fmt.Errorf("missingCalls 中的调用仍未补齐。请为 %s 的条目按执行顺序提交实际 operations。可用 reuse 保留原操作。送审前请补齐全部实际验证和失败对照，保留验收条件，删除无关自检。准备操作不能代替验证", position)
	}
	return fmt.Errorf("answers 采纳了 %s 的意见，但没有对应的修改。请改好，或改为不采纳并写明理由", position)
}

// keepsReviewedItems rejects changes to a declined finding's item, and to any
// item without a finding unless the user reopened the design.
func (r *QARevisionInstruction) keepsReviewedItems(issued, manifest qa.AcceptanceManifest, declined map[string]bool) error {
	found := map[string]bool{}
	for _, finding := range r.ReviewFeedback.Findings() {
		found[qa.ReviewPlace(finding.Group, finding.ID)] = true
	}
	for _, place := range slices.Sorted(maps.Keys(r.ReviewedItems)) {
		if qa.ItemIdentity(manifest, place) == r.ReviewedItems[place] {
			continue
		}
		if declined[place] {
			return fmt.Errorf("answers 没有采纳 %s 的意见，请让该条保持原样", qaSourcePosition(issued, place))
		}
		if !found[place] && r.Decision == nil {
			return fmt.Errorf("%s 没有审查意见，请保持原样，需要补充验证时新增用例", qaSourcePosition(issued, place))
		}
	}
	return nil
}

func qaSourcePosition(issued qa.AcceptanceManifest, source string) string {
	for _, place := range []struct {
		group   qa.ReviewGroup
		section string
	}{{qa.ReviewSource, "sources"}, {qa.ReviewPoint, "coverage"}, {qa.ReviewSharedStep, "sharedSteps"}, {qa.ReviewCase, "cases"}} {
		position := slices.IndexFunc(issued.ReviewIDs(place.group), func(id string) bool { return source == qa.ReviewPlace(place.group, id) })
		if position >= 0 {
			return fmt.Sprintf("context 中 %s 原序号 %d", place.section, position+1)
		}
	}
	return "已删除的条目"
}

func (execution *QARevisionExecution) missingCalls(manifest qa.AcceptanceManifest, affected []string, editable map[string]bool) ([]string, error) {
	var missing []string
	for _, item := range manifest.Cases {
		if len(affected) != 0 && !slices.Contains(affected, item.CaseID) {
			continue
		}
		plans, err := qa.CaseOperationPlans(manifest, item)
		if err != nil {
			return nil, err
		}
		for _, plan := range plans {
			if !qa.NeedsRecipe(plan.Operation, plan.GoTestRef) || !slices.Contains(execution.CommandSources, plan.Source) {
				continue
			}
			if prep := plan.Preparation; prep != nil && len(affected) != 0 && !editable[prep.ID] {
				continue
			}
			if !slices.Contains(missing, plan.Source) {
				missing = append(missing, plan.Source)
			}
		}
	}
	return missing, nil
}

func (s *State) qaRevisionWave(request *ValidationRequest) *ValidationWave {
	if request == nil || request.Category != "CASE_EXECUTABILITY" || len(request.AffectedCases) == 0 {
		return nil
	}
	wave := s.validationWave(request.Binding.WaveID)
	if wave == nil || wave.RequirementRevision != request.Binding.RequirementRevision || wave.Generation != request.Binding.Generation || wave.RouteDigest != request.Binding.RouteScope || wave.Versions[request.Mode] != request.Binding.CaseVersion {
		return nil
	}
	return wave
}

func (s *State) qaRevisionExecution(request *ValidationRequest, wave *ValidationWave, affected []string) *QARevisionExecution {
	var attempt Attempt
	var latest uint64
	for _, a := range s.Attempts {
		revision := s.DispatchIssueRevisions[a.ActionID]
		b := a.Work
		if revision <= latest || revision >= request.StateRevision || b == nil || b.WaveID != wave.ID ||
			b.Candidate != wave.Candidate.Identity || b.CaseVersion != request.Binding.CaseVersion || !sameQARevisionSource(*b, request.Binding) {
			continue
		}
		target := wave.target(a.Task.String())
		if target == nil || target.Kind != validationTargetQA || target.Mode != request.Mode || !executionPending(target.Status) || a.Generation != s.Tasks[a.Task].Generation {
			continue
		}
		attempt, latest = a, revision
	}
	if attempt.Work == nil {
		return nil
	}
	binding := *attempt.Work
	target := wave.target(attempt.Task.String())
	result := &QARevisionExecution{}
	// The previous report belongs to this retry only until accepted progress
	// changes its calls. Native errors can establish absence, never a reason.
	for {
		source, previous := s.validationAttemptProgress(attempt, binding, definition.HandlerQAExecution)
		execution, _ := attempt.CurrentExecution()
		report := s.RejectedResults[attempt.ActionID].Payload
		if report.Outcome == OutcomeRuntimeError && report.FailureClass == definition.FailureAgentRecoverable && report.SourceResult == source {
			if report.InvalidReason == "" && !report.fromTermination(execution.Termination()) && report.InterruptionReason != "" {
				result.InterruptionReason, result.BlockingFact = report.InterruptionReason, report.BlockingFact
				break
			}
			result.NoValidSubmission = true
		}
		if retry := execution.TurnRetry; retry != nil && retry.StartedTurn == "" && execution.SourceResult == source && retry.Failure.FailureClass == definition.FailureAgentRecoverable {
			result.NoValidSubmission = true
		}
		if previous == nil {
			break
		}
		attempt = s.Attempts[previous.AttemptID]
	}
	if result.InterruptionReason == "" && !result.NoValidSubmission {
		return nil
	}
	_, plans, err := s.frozenQAPlans(wave, target, binding)
	if err != nil {
		return nil
	}
	for _, p := range missingQACommands(plans) {
		id := p.QA.CaseID
		if !slices.Contains(request.AffectedCases, id) || len(affected) != 0 && !slices.Contains(affected, id) {
			continue
		}
		result.CommandCases = append(result.CommandCases, id)
		result.CommandSources = append(result.CommandSources, p.QA.Source)
	}
	if len(result.CommandCases) == 0 {
		return nil
	}
	return result
}

func (s *State) qaArtifactRevisionScope(mode qa.ReviewKind) (string, *ValidationRequest, *qa.AcceptanceManifest) {
	wave := s.currentValidationWave()
	if wave == nil || wave.Status != validationInvalidated || wave.RouteDigest != s.validationRouteDigest(s.RouteConfirmed) {
		return "", nil, nil
	}
	var approval string
	var request *ValidationRequest
	var approved *qa.AcceptanceManifest
	var latest uint64
	for id, decision := range s.Decisions {
		r := s.PendingAsks[id].Validation
		if !r.IsQAArtifactRepair() || r.Mode != mode || !qaArtifactReopenApproved(r, decision.Choice) || len(r.AffectedCases) == 0 {
			continue
		}
		if r.Binding.WaveID != wave.ID || r.Binding.CaseVersion != wave.Versions[mode] {
			continue
		}
		if request != nil && decision.Revision <= latest {
			continue
		}
		for i := range wave.Coverage.Manifests {
			if manifest := &wave.Coverage.Manifests[i]; manifest.Binding.ReviewKind == mode {
				approval, request, approved, latest = id, r, manifest, decision.Revision
				break
			}
		}
	}
	return approval, request, approved
}

func (revision *QARevisionInstruction) bindFailedItems(reviewed qa.AcceptanceManifest, affected, paths []string) {
	feedback := revision.ReviewFeedback
	bind := func(source string) {
		if identity := qa.ReviewSourceIdentity(reviewed, source, paths...); identity != "" {
			if revision.FailedItems == nil {
				revision.FailedItems = map[string]string{}
			}
			revision.FailedItems[source] = identity
		}
	}
	editable := qa.EditableSharedSteps(reviewed, affected, feedback)
	for _, finding := range feedback.Findings() {
		reachable := editable[finding.ID]
		if finding.Group != qa.ReviewSharedStep {
			reachable = containsAny(reviewed.CasesOf(finding.Group, finding.ID), affected)
		}
		if len(affected) == 0 || reachable {
			bind(qa.ReviewPlace(finding.Group, finding.ID))
		}
	}
	revision.ReviewedItems = map[string]string{}
	for _, group := range []qa.ReviewGroup{qa.ReviewCase, qa.ReviewSharedStep} {
		for _, row := range *feedback.Decisions(group) {
			place := qa.ReviewPlace(group, row.ID)
			revision.ReviewedItems[place] = qa.ItemIdentity(reviewed, place)
		}
	}
}

func (s *State) qaDesignScope(mode qa.ReviewKind, set *CaseSet, feedback *qa.ReviewResult) (*qa.AcceptanceManifest, []string) {
	if set == nil {
		return nil, nil
	}
	_, request, original := s.qaArtifactRevisionScope(mode)
	if original == nil {
		if len(set.AffectedCases) == 0 || feedback != nil || s.needsCoverageDesign(mode, set) {
			return nil, nil
		}
		return &set.Manifest, set.AffectedCases
	}
	baseline := qa.ScopedDesign(*original, set.Manifest, request.AffectedCases, nil)
	if feedback == nil {
		return &baseline, request.AffectedCases
	}
	return &baseline, qaReviewAffectedCases(set.lastReview().Manifest, feedback, request.AffectedCases)
}

// A failed shared step names every consuming case. Aggregate coverage is
// reviewed independently and does not reopen a passing case by itself.
func qaReviewAffectedCases(manifest qa.AcceptanceManifest, result *qa.ReviewResult, approved []string) []string {
	failedCases, failedSteps := map[string]bool{}, map[string]bool{}
	for _, decision := range result.CaseDecisions {
		failedCases[decision.ID] = decision.Status == qa.StatusFail
	}
	for _, decision := range result.SharedStepDecisions {
		failedSteps[decision.ID] = decision.Status == qa.StatusFail
	}
	var affected []string
	for _, item := range manifest.Cases {
		if failedCases[item.CaseID] || slices.ContainsFunc(item.SharedSteps, func(id string) bool { return failedSteps[id] }) {
			if !slices.Contains(approved, item.CaseID) {
				return approved
			}
			affected = append(affected, item.CaseID)
		}
	}
	if len(affected) == 0 {
		return approved
	}
	return affected
}

func (s *State) restoreQAArtifactScope(mode qa.ReviewKind) bool {
	set := s.Validation.Sets[mode]
	_, request, original := s.qaArtifactRevisionScope(mode)
	if set == nil || original == nil {
		return false
	}
	scoped := qa.ScopedDesign(*original, set.Manifest, request.AffectedCases, nil)
	if set.Manifest.SameDesign(scoped) && slices.Equal(set.Manifest.Points, scoped.Points) && slices.Equal(set.Manifest.Sources, scoped.Sources) {
		return false
	}
	set.Manifest, set.Version = scoped, scoped.Version()
	set.reopen(nil)
	return true
}

func (s *State) qaRevisionInstruction(mode qa.ReviewKind, binding WorkBinding, issued uint64, role string) *QARevisionInstruction {
	set := s.Validation.Sets[mode]
	if s.ResetPending() || set == nil {
		return nil
	}
	value := &QARevisionInstruction{}
	boundary := s.caseReviewIssued(mode)
	if boundary <= issued && role == definition.HandlerQADesign {
		value.ReviewFeedback = s.openCaseReview(mode)
	}
	wave := s.currentValidationWave()
	reopening := wave != nil && wave.Status == validationInvalidated && wave.RouteDigest == binding.RouteScope
	interrupted := reopening && s.settledQAExecution(wave, mode) == nil
	for id, decision := range s.Decisions {
		request := s.PendingAsks[id].Validation
		if request == nil || request.Mode != mode || decision.Validation == nil || request.Binding.Generation != binding.Generation || request.Binding.RequirementRevision != binding.RequirementRevision || decision.Revision > issued {
			continue
		}
		var execution *QARevisionExecution
		if interrupted && s.qaRevisionWave(request) == wave && qaArtifactReopenApproved(request, decision.Choice) {
			_, affected := s.qaDesignScope(mode, set, value.ReviewFeedback)
			execution = s.qaRevisionExecution(request, wave, affected)
		}
		// The interrupted calls take precedence over a later reopening.
		hasEvidence := execution != nil
		hadEvidence := value.Execution != nil
		if hasEvidence == hadEvidence && value.Decision != nil && decision.Revision <= value.Decision.Revision {
			continue
		}
		if !hasEvidence && (hadEvidence || decision.Revision <= boundary || !reopensCaseDesign(request, decision, mode, len(set.ReviewHistory))) {
			continue
		}
		original := *request
		original.Summary = nil
		details := *decision.Validation
		details.Reason = ""
		decision.Validation, decision.UserInput = &details, nil
		value.Decision, value.Request = &decision, &original
		value.Execution = execution
	}
	if value.Execution != nil && value.Decision.Revision >= boundary {
		value.ReviewFeedback = nil
	}
	if value.Decision == nil && value.ReviewFeedback == nil {
		return nil
	}
	if role == definition.HandlerQADesign && value.ReviewFeedback != nil {
		var paths []string
		if mode == qa.ReviewWhitebox {
			paths = s.whiteboxCheckpointPaths(binding, boundary, issued)
		}
		_, affected := s.qaDesignScope(mode, set, value.ReviewFeedback)
		value.bindFailedItems(set.lastReview().Manifest, affected, paths)
	}
	if role == definition.HandlerQADesign && value.Request != nil {
		value.FailedRuns = s.reopenedFailures(value.Request)
	}
	return value
}

// reopenedFailures lists the failures of the reopened cases in the execution
// that the user reopened them from. A request that names no case reopens all.
func (s *State) reopenedFailures(request *ValidationRequest) []FailedCaseRun {
	wave := s.validationWave(request.Binding.WaveID)
	var failures []FailedCaseRun
	for _, id := range slices.Sorted(maps.Keys(s.Validation.Findings)) {
		finding := s.Validation.Findings[id]
		failure := finding.ExecutionFailure
		target := s.validationFindingTarget(wave, finding)
		if failure == nil || target == nil || target.Mode != request.Mode || target.ResultAction != failure.ResultAction {
			continue
		}
		if len(request.AffectedCases) != 0 && !containsAny(failure.Cases, request.AffectedCases) {
			continue
		}
		comparisons, run := s.failureEvidence(finding)
		failures = append(failures, FailedCaseRun{Cases: failure.Cases, Comparisons: comparisons, Run: run})
	}
	return failures
}

// CaseSet.Paths also contains changes delivered before the current review.
// Only accepted checkpoints after that review can advance its failed items.
func (s *State) whiteboxCheckpointPaths(binding WorkBinding, boundary, issued uint64) []string {
	var paths []string
	for action, history := range s.RecoverableResults {
		if revision := s.DispatchIssueRevisions[action]; revision <= boundary || revision > issued {
			continue
		}
		for _, result := range history {
			v := result.Validation
			if result.FailureClass != "" || v == nil || !v.Checkpoint || v.Manifest == nil || v.Development == nil {
				continue
			}
			if v.Manifest.Binding.ReviewKind == qa.ReviewWhitebox && sameQARevisionSource(v.Binding, binding) {
				paths = append(paths, v.Development.Paths...)
			}
		}
	}
	return paths
}

func sameQARevisionSource(a, b WorkBinding) bool {
	return a.Generation == b.Generation && a.RequirementRevision == b.RequirementRevision && a.RouteScope == b.RouteScope
}
