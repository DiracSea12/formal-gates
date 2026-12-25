package workflow

import (
	"cmp"
	"encoding/json"
	"fmt"
	"maps"
	"slices"
	"strings"

	"formal-gates/internal/engine/definition"
	"formal-gates/internal/engine/qa"
)

// ApprovalLabel names what approving the request does.
func (r *ValidationRequest) ApprovalLabel() string {
	switch r.Kind {
	case validationRequestRetry:
		return "追加一次执行尝试"
	case validationRepair:
		return "追加一次返修"
	case validationRequestQARetry:
		return "重试所选质量检查"
	case validationRequestDispose:
		if r.Mode != "" {
			return "豁免本用例集"
		}
		return "跳过本项检查"
	case validationRequestThaw, validationRequestQAArtifactRepair:
		return "修订测试材料"
	}
	return "批准本次操作"
}

// keepBlockedLabel names the choice that leaves a stopped obligation as it is.
const keepBlockedLabel = "保留当前阻塞"

// Offers describe current obligations; decisions own the selected remedy and reason.
func (s *State) validationOffer(r ValidationRequest) (ValidationRequest, []AskOption) {
	options := []AskOption{{ID: "approve", Label: r.ApprovalLabel()}}
	if s.Validation != nil {
		r.Binding.RequirementRevision = s.Validation.RequirementRevision
		r.Binding.Generation = s.Validation.Generation
		r.Binding.RouteScope = s.validationRouteDigest(s.RouteConfirmed)
		if set := s.Validation.Sets[r.Mode]; set != nil {
			r.Binding.Task, r.Binding.CaseVersion = set.DesignTask, set.Version
			r.Binding.Candidate = s.DevelopmentSnapshot()
		}
	}
	switch r.Kind {
	case validationRequestValidationDetailDisposition:
		return r, options
	case KindDispatchBudgetDisposition:
		return r, s.dispatchBudgetOptions()
	case validationRepair:
		r.Remedies = []string{validationRepair}
		if work := s.nextRepairWork(); work != nil {
			r.Obligations = s.validationObligations(work.wave)
			r.Binding.WaveID = work.wave.ID
			r.Binding.Task = work.task
			r.Binding.Candidate = work.wave.Candidate.Identity
			if work.task != work.wave.Repair.Task {
				r.Binding.Candidate = s.DevelopmentSnapshot()
			}
			if targets, err := s.retryableValidationQA(work.wave, s.currentValidationWave()); err == nil && len(targets) > 0 {
				options = append(options, AskOption{ID: "retry_qa", Label: "重试所选 QA"})
				r.Remedies = append(r.Remedies, "RETRY_QA")
			}
			if (work.wave.Status == validationRepair || work.wave.Status == validationAdjudicating) && len(r.Obligations) > 0 {
				options = append(options, AskOption{ID: "waive", Label: "豁免所选检查"})
				r.Remedies = append(r.Remedies, "WAIVE")
			}
		}
		r.Remedies = append(r.Remedies, validationRequestRequestRequirementChange, "ABORT")
	case validationRequestQARetry:
		r.Obligations = nil
		w := s.currentValidationWave()
		if w == nil || r.Target != w.ID || r.Binding.WaveID != w.ID {
			options = nil
		} else if targets, err := s.retryableValidationQA(w, w); err != nil || len(targets) == 0 {
			options = nil
		} else {
			for _, target := range targets {
				if len(r.AffectedCases) > 0 && target.Mode != r.Mode {
					continue
				}
				r.Obligations = append(r.Obligations, target.Task.String())
				if len(r.AffectedCases) > 0 {
					r.Binding.Task = target.Task
					r.Binding.CaseVersion = w.Versions[target.Mode]
					r.Binding.Candidate = w.Candidate.Identity
				}
			}
			slices.Sort(r.Obligations)
		}
	case validationRequestDispose:
		if w := s.currentValidationWave(); w != nil && r.Mode == "" {
			if target := w.target(r.Target); target != nil {
				r.Binding = WorkBinding{Task: target.Task, WaveID: w.ID, RequirementRevision: s.Validation.RequirementRevision, Generation: s.Validation.Generation, Candidate: w.Candidate.Identity}
				for _, binding := range s.DispatchBindings {
					if binding.Task == target.Task {
						r.Binding = binding
						break
					}
				}
				r.Binding.WaveID = w.ID
				r.Obligations = []string{r.Target}
			}
		}
	case validationRequestRetry:
		if s.candidateRetryGrantTarget(s.PendingHostActions[r.Target].Correlation) != "" {
			options = nil
		}
		r.Remedies = []string{validationRequestRetry, validationRequestRequestRequirementChange, "ABORT"}
	}
	if r.Kind == validationRepair || r.Kind == validationRequestRetry {
		options = append(options, AskOption{ID: "requirement", Label: "修订需求"}, AbortOption())
	}
	options = append(options, AskOption{ID: "decline", Label: keepBlockedLabel})
	if s.abortRequested() && s.cleanupRetryRequest(&r) {
		options = slices.DeleteFunc(options, func(o AskOption) bool { return o.ID != "approve" && o.ID != "decline" })
		r.Remedies = []string{validationRequestRetry}
	}
	return r, options
}

// ValidationTargets projects only the targets selectable for each current option.
// A repair obligation can be a problem ID, whereas a retry always names a QA task.
func (s *State) ValidationTargets(r *ValidationRequest, options []AskOption) map[AskOptionID][]string {
	if r == nil {
		return nil
	}
	var targets map[AskOptionID][]string
	for _, option := range options {
		var ids []string
		switch {
		case option.ID == "retry_qa":
			eligible, _ := s.retryableValidationQA(s.validationWave(r.Binding.WaveID), s.currentValidationWave())
			for _, target := range eligible {
				ids = append(ids, target.Task.String())
			}
			slices.Sort(ids)
		case option.ID == "waive", option.ID == "DISMISS", option.ID == "approve" && r.Kind == validationRequestQARetry:
			ids = r.Obligations
		}
		if len(ids) > 0 {
			if targets == nil {
				targets = make(map[AskOptionID][]string)
			}
			targets[option.ID] = ids
		}
	}
	return targets
}

// An omitted dismissal covers the whole offer. Other actions can infer only a single target.
func (choice AskOptionID) DefaultTargets(available []string) ([]string, bool) {
	if choice == "DISMISS" {
		return nil, true
	}
	return available, len(available) <= 1
}

func (r *ValidationRequest) IsDetailDisposition() bool {
	return r != nil && r.Kind == validationRequestValidationDetailDisposition
}

// RevisesRequirement reports the option that asks for a requirement revision.
func (choice AskOptionID) RevisesRequirement() bool {
	return choice == "requirement" || choice == validationRequestRequestRequirementChange
}

func (d RecordedDecision) revisesRequirement() bool {
	return d.Validation != nil && (d.Choice.RevisesRequirement() || AskOptionID(d.Validation.Remedy).RevisesRequirement())
}

func (ask PendingAsk) DecisionOptions() []AskOption {
	r := ask.Validation
	if !r.IsDetailDisposition() {
		return slices.Clone(ask.Options)
	}
	labels := map[string]string{
		validationRepair: "返修实现",
		validationRequestRequestRequirementChange: "修订需求",
		"DISMISS": "驳回本次验证失败",
	}
	var options []AskOption
	for _, remedy := range r.Remedies {
		options = append(options, AskOption{ID: AskOptionID(remedy), Label: labels[remedy]})
	}
	return options
}

func (r *ValidationRequest) BindChoice(decision *DecidePayload) {
	decision.Validation = &ValidationDecision{Digest: r.Digest, StateRevision: r.StateRevision}
	if r.IsDetailDisposition() {
		decision.Validation.Remedy = string(decision.Choice)
		decision.Choice = "approve"
	}
}

func (decision *DecidePayload) OptionID() AskOptionID {
	if decision.Validation != nil && decision.Validation.Remedy != "" {
		return AskOptionID(decision.Validation.Remedy)
	}
	return decision.Choice
}

func (decision *DecidePayload) OptionLabel(options []AskOption) string {
	if decision == nil {
		return ""
	}
	id := decision.OptionID()
	for _, option := range options {
		if option.ID == id {
			return option.Label
		}
	}
	return ""
}

const dispositionPrefix = "disposition:"

func (ask PendingAsk) automaticDisposition() bool {
	return strings.HasPrefix(ask.RequestID, dispositionPrefix)
}

func (r *ValidationRequest) sameDispositionScope(other *ValidationRequest) bool {
	return other != nil && r.Target == other.Target && slices.Equal(r.Obligations, other.Obligations)
}

// A runnable repair owns the outstanding problems. Otherwise the user settles them.
func (s *State) validationDisposition(w *ValidationWave, work *repairWork) *ValidationRequest {
	if w == nil || w.Status != validationAdjudicating && w.Status != validationRepair ||
		s.abortRequested() || s.requirementChangePending() || !s.validationRequirementCurrent() ||
		w.Generation != s.Validation.Generation || w.RequirementRevision != s.Validation.RequirementRevision ||
		w.RouteDigest != s.validationRouteDigest(s.RouteConfirmed) || !s.validationFindingsAdjudicated(w) ||
		s.repairInProgress(w, work) {
		return nil
	}
	for _, ask := range s.PendingAsks {
		r := ask.Validation
		if !ask.Resolved && r != nil && !ask.automaticDisposition() && r.Binding.WaveID == w.ID {
			return nil
		}
	}
	problems := s.validationObligations(w)
	if len(problems) == 0 {
		return nil
	}
	return &ValidationRequest{Kind: validationRequestValidationDetailDisposition, Target: w.ID, Obligations: problems,
		Remedies: []string{validationRequestRequestRequirementChange, "DISMISS"}}
}

// PendingValidationDisposition is the question owed about the current wave.
func (s *State) PendingValidationDisposition(cd *definition.CompiledDefinition) *ValidationRequest {
	if s.hasPendingAsks(cd) {
		return nil
	}
	return s.validationDisposition(s.currentValidationWave(), s.nextRepairWork())
}

func (s *State) ValidationDispositionEvent(r ValidationRequest) Event {
	retired := 0
	for _, ask := range s.PendingAsks {
		if ask.Resolved && ask.automaticDisposition() && ask.Validation.Target == r.Target {
			retired++
		}
	}
	id := EventID(dispositionPrefix + digestOfCanonical(struct {
		Retired int
		Request ValidationRequest
	}{retired, r}))
	_, options := s.validationOffer(r)
	return Event{
		ID:      id,
		Kind:    KindRequestControl,
		Request: &RequestPayload{Control: ControlValidation, Validation: &r, Options: options},
	}
}

// validationObligations are the problems the wave still has to settle.
func (s *State) validationObligations(w *ValidationWave) []string {
	problems, _ := validationRepairProblems(s.validationObligationDetails(w))
	return problems
}

// repairableValidationFinding is a finding whose accepted record owes repair: an
// execution failure, or a rating at the repair threshold (P0 and P1, and P2 on
// a gate), unless the record froze no repair duty.
func repairableValidationFinding(target *ValidationTarget, finding *ValidationFinding, a FindingResolution) bool {
	return !a.noRepairDuty() && (finding.ExecutionFailure != nil || a.Severity == "P0" || a.Severity == "P1" || target.Kind == validationTargetGate && a.Severity == "P2")
}

// waivedObligations is the obligation set a user decision waives: the request's
// own obligations when a DISMISS names none.
func waivedObligations(ask PendingAsk, decision RecordedDecision) []string {
	if ask.Validation == nil || decision.Validation == nil || (decision.Choice != "waive" && decision.Validation.Remedy != "DISMISS") {
		return nil
	}
	if len(decision.Validation.Obligations) == 0 && decision.Validation.Remedy == "DISMISS" {
		return ask.Validation.Obligations
	}
	return decision.Validation.Obligations
}

// A waived gate problem stays waived on every later candidate, because gate
// review evidence is reused across candidates. A failed QA target, and any
// execution failure, stays bound to the waiving wave's candidate, result action
// and case set.
func (s *State) validationObligationWaived(w *ValidationWave, target *ValidationTarget, id string) bool {
	if target.Kind == validationTargetGate {
		return s.problemWaived(id)
	}
	for request, decision := range s.Decisions {
		ask := s.PendingAsks[request]
		if !slices.Contains(waivedObligations(ask, decision), id) {
			continue
		}
		source := s.validationWave(ask.Validation.Binding.WaveID)
		if source == nil || source.Candidate != w.Candidate {
			continue
		}
		for _, original := range source.controlTargets() {
			if !sameTarget(original, target) || original.ResultAction == "" || original.ResultAction != target.ResultAction {
				continue
			}
			if target.Mode != "" && !sameWaveCases(source, w, target.Mode) {
				continue
			}
			if source.Generation != w.Generation && !s.validationCarryAuthorized(original.ResultAction) {
				continue
			}
			for _, finding := range s.Validation.Findings {
				if len(finding.History) > 0 && finding.History[len(finding.History)-1].ProblemID == id && s.validationFindingResponsibility(source, finding) == original {
					return true
				}
			}
		}
	}
	return false
}

// problemWaived reports a user waiver of the problem, whichever finding
// created it; gate review targets reuse it across candidates.
func (s *State) problemWaived(id string) bool {
	for request, decision := range s.Decisions {
		if slices.Contains(waivedObligations(s.PendingAsks[request], decision), id) {
			return true
		}
	}
	return false
}

// problemCreation is the finding whose current record created the problem; a
// corrected creation no longer stands for it.
func (s *State) problemCreation(id string) (*ValidationFinding, FindingResolution) {
	if p := s.Validation.Problems[id]; p != nil {
		for _, findingID := range p.FindingIDs {
			f := s.Validation.Findings[findingID]
			if a, ok := findingResolutionAt(f, 0); ok && a.ProblemID == id && createsProblem(a.Decision) {
				return f, a
			}
		}
	}
	return nil, FindingResolution{}
}

// inheritedDisposal is the disposition a SAME_AS finding takes over from the
// problem it joins, frozen into its record when it is accepted. A failed case
// is real however low the problem was first rated, so it never takes over a
// below-threshold rating.
func (s *State) inheritedDisposal(id string, executionFailure bool) string {
	creation, a := s.problemCreation(id)
	switch {
	case creation == nil:
		return ""
	case a.Decision == FindingDeferred:
		return "deferred"
	case s.problemWaived(id):
		return "waived"
	case !executionFailure && !repairableValidationFinding(s.validationFindingTarget(s.validationWave(creation.WaveID), creation), creation, a):
		return "notOwed"
	case s.validationProblemResolved(id):
		return "resolved"
	}
	return ""
}

// A case-set waiver never approves a review. It applies only to the accepted
// design and fixed development source described in its original request.
func (s *State) caseSetWaiver(mode qa.ReviewKind) string {
	if s.Validation == nil {
		return ""
	}
	set := s.Validation.Sets[mode]
	snapshot := s.DevelopmentSnapshot()
	if set == nil || snapshot == "" {
		return ""
	}
	for id, d := range s.Decisions {
		r := s.PendingAsks[id].Validation
		if r == nil {
			continue
		}
		waived := r.Kind == validationRequestDispose && d.Choice == "approve"
		sameDesign := r.Mode == mode && r.Binding.Candidate == snapshot && r.Binding.Task == set.DesignTask
		if !waived || !sameDesign || d.Validation == nil {
			continue
		}
		originalSet := requestCaseSet(r)
		if originalSet == nil {
			continue
		}
		if len(set.AffectedCases) > 0 && !slices.Equal(set.AffectedCases, originalSet.AffectedCases) {
			continue
		}
		invalidated := false
		for otherID, later := range s.Decisions {
			request := s.PendingAsks[otherID].Validation
			if later.Revision > d.Revision && request != nil && request.Mode == mode && qaArtifactReopenApproved(request, later.Choice) {
				invalidated = true
			}
		}
		if invalidated {
			continue
		}
		current, original := set.Manifest, originalSet.Manifest
		current.Binding, original.Binding = qa.ManifestBinding{}, qa.ManifestBinding{}
		if digestOfCanonical(current) != digestOfCanonical(original) {
			continue
		}
		if r.Binding.Generation != s.Validation.Generation {
			carried := false
			for action, result := range s.Results {
				if result.Validation != nil && result.Validation.Binding.Task == r.Binding.Task && s.validationCarryAuthorized(action) {
					carried = true
				}
			}
			if !carried {
				continue
			}
		}
		return id
	}
	return ""
}

// caseSetWaivable reports a case set still in design or review that the user can
// waive on the fixed development source.
func (s *State) caseSetWaivable(mode qa.ReviewKind) bool {
	set := s.Validation.Sets[mode]
	return set != nil && s.DevelopmentSnapshot() != "" && !s.caseSetReady(mode)
}

// targetUnavailable reports a check without a result that is not being run.
func (s *State) targetUnavailable(target *ValidationTarget, cd *definition.CompiledDefinition) bool {
	if target == nil {
		return false
	}
	_, stop := s.stoppedAttempt(target.Task, cd)
	return target.Status == OutcomeRuntimeError || stop != nil
}

func (s *State) caseSetReady(mode qa.ReviewKind) bool {
	set := s.Validation.Sets[mode]
	return set != nil && (set.Status == validationFrozen || s.caseSetWaiver(mode) != "")
}

func (e *Engine) waiveValidation(s *State, ask PendingAsk, d *ValidationDecision, w *ValidationWave) error {
	r := ask.Validation
	if r.Kind == validationRequestDispose && r.Mode != "" {
		set := s.Validation.Sets[r.Mode]
		if !s.caseSetWaivable(r.Mode) || r.Binding.Candidate != s.DevelopmentSnapshot() || r.Binding.Task != set.DesignTask {
			return validationError("case-set waiver requires the current design and fixed development candidate")
		}
		if len(set.Paths) > 0 {
			if len(set.ReviewHistory) == 0 {
				return validationError("case-set artifact must be materialized before waiver")
			}
			set.Candidate = set.ReviewHistory[len(set.ReviewHistory)-1].Candidate
			if set.Candidate == "" {
				return validationError("case-set artifact has no fixed candidate")
			}
		}
		for _, binding := range s.DispatchBindings {
			if binding.WaveID == "" && s.validationMode(binding.Task) == r.Mode {
				e.retireWaivedWork(s, binding.Task, d.Reason)
			}
		}
		return nil
	}
	if w == nil || w.ID != r.Binding.WaveID || len(d.Obligations) == 0 {
		return validationError("waiver requires exact current obligations")
	}
	seen := map[string]bool{}
	for _, id := range d.Obligations {
		if seen[id] || !slices.Contains(r.Obligations, id) {
			return validationError("waiver obligation is not in the bound offer")
		}
		seen[id] = true
	}
	if r.Kind == validationRequestDispose {
		for _, id := range d.Obligations {
			target := w.target(id)
			if target == nil {
				return validationError("skip requires an unavailable validation target")
			}
			if !s.targetUnavailable(target, e.cfg.Definition) {
				return validationError("skip requires an unavailable validation target")
			}
			target.Status = validationDisposed
			target.DispositionReason = d.Reason
			e.retireWaivedWork(s, target.Task, d.Reason)
		}
	} else if w.Status == validationRepair || w.Status == validationAdjudicating {
		for _, work := range s.repairWork() {
			if work.wave.ID == w.ID && work.result == nil && s.repairMember(work.task) == nil {
				if err := s.retireRepairWork(work, "user waived the repair source obligation: "+d.Reason); err != nil {
					return err
				}
			}
		}
	} else {
		return validationError("semantic waiver requires collected and adjudicated findings")
	}
	return nil
}

// retireWaivedWork stops the work on a duty the user no longer asks for.
func (e *Engine) retireWaivedWork(s *State, key TaskKey, reason string) {
	reason = "user authorized skip: " + reason
	attempt, stop := s.stoppedAttempt(key, e.cfg.Definition)
	if stop != nil && !attempt.Ended {
		pending, _, _ := s.workerActionTarget(attempt.ActionID)
		s.recordObsoleteAction(pending, attempt, "", reason)
	} else if s.liveDispatch(attempt.ActionID) {
		s.retireAction(attempt.ActionID, "", reason)
	}
	s.releaseAttempt(key, true)
}

// Rerunning QA creates a new semantic obligation on the same snapshot. The
// original request identifies it; attempts and repairs keep their own identities.
func (e *Engine) retryValidationQA(s *State, ask PendingAsk, d *ValidationDecision, source *ValidationWave) error {
	request := ask.Validation
	if source == nil || source.ID != request.Target || len(d.Obligations) == 0 {
		return validationError("QA retry needs selected targets on the current wave")
	}
	projection := s.currentValidationWave()
	eligible, err := s.retryableValidationQA(source, projection)
	if err != nil {
		return err
	}
	var completed *qa.ExecutionReport
	var original *ValidationTarget
	if request.Kind == validationRequestQARetry && len(request.AffectedCases) > 0 {
		if len(d.Obligations) != 1 || !slices.Equal(d.Obligations, request.Obligations) || d.Obligations[0] != request.Binding.Task.String() {
			return validationError("scoped QA retry needs its original QA target")
		}
		original = source.Targets[request.Binding.Task.String()]
		completed, err = s.qaRetryCompleted(source, original, request.AffectedCases)
		if err != nil {
			return err
		}
	}
	selected := map[string]bool{}
	for _, id := range d.Obligations {
		target := source.Targets[id]
		if selected[id] || target == nil || !slices.Contains(eligible, target) {
			return validationError("QA retry target must be a selected approved QA obligation")
		}
		if completed == nil {
			if _, _, err := s.executionContract(target.Mode, source); err != nil {
				return err
			}
		}
		selected[id] = true
		for key, current := range projection.Targets {
			if current.Kind == target.Kind && current.Mode == target.Mode {
				selected[key] = true
			}
		}
	}
	for action, binding := range s.DispatchBindings {
		if selected[binding.Task.String()] && s.liveDispatch(action) {
			s.retireAction(action, "", "user requested fresh QA on the same snapshot")
		}
	}
	for _, wave := range []*ValidationWave{source, projection} {
		for key, target := range wave.Targets {
			if selected[key] {
				s.releaseAttempt(target.Task, true)
			}
		}
	}
	projectionID := projection.ID
	if !e.freezeValidationWave(s, projection.Scope, ask.RequestID, projection.SourceTasks) {
		return validationError("confirmed coverage relations are incomplete")
	}
	current := s.currentValidationWave()
	// Appending can relocate the wave slice; source identity stays explicit.
	projection = s.validationWave(projectionID)
	for key, target := range current.Targets {
		for oldKey, previous := range projection.Targets {
			if !sameTarget(target, previous) {
				continue
			}
			if selected[oldKey] {
				if previous == original {
					target.Execution = completed
					if current.Scope == qa.ScopeAffected {
						target.RequiredCases = slices.Clone(original.RequiredCases)
						for _, id := range request.AffectedCases {
							if !slices.Contains(target.RequiredCases, id) {
								target.RequiredCases = append(target.RequiredCases, id)
							}
						}
						target.ScopeReason = original.ScopeReason
					}
				}
				break
			}
			delete(current.Targets, key)
			copy := *previous
			current.Targets[copy.Task.String()] = &copy
			break
		}
	}
	current.ExpectedDigest = validationExpectedDigest(current)
	return nil
}

// qaRetryCompleted selects the complement from a settled result on this snapshot.
func (s *State) qaRetryCompleted(wave *ValidationWave, target *ValidationTarget, selected []string) (*qa.ExecutionReport, error) {
	if s.Validation.Candidate == nil || wave.Candidate != *s.Validation.Candidate || wave.Generation != s.Validation.Generation ||
		wave.RequirementRevision != s.Validation.RequirementRevision || wave.RouteDigest != s.validationRouteDigest(s.RouteConfirmed) {
		return nil, validationError("scoped QA retry requires the current fixed validation candidate and coverage")
	}
	if target == nil || target.Execution == nil || target.Status != OutcomePass && target.Status != OutcomeFail {
		return nil, validationError("scoped QA retry requires an original settled QA result")
	}
	original := s.Results[target.ResultAction]
	if original.Outcome != OutcomePass || original.Validation == nil || original.Validation.Execution == nil || original.Validation.Checkpoint {
		return nil, validationError("scoped QA retry requires the accepted original execution")
	}
	contract, whitelist, err := s.executionContract(target.Mode, wave)
	if err != nil {
		return nil, err
	}
	if _, err := whitelist.AffectedCases(selected); err != nil {
		return nil, validationReject(err)
	}
	report := *target.Execution
	if report.Binding.Scope != wave.Scope {
		return nil, validationError("original execution scope differs from the frozen wave")
	}
	if err := whitelist.ReconcileResults(contract.Candidate, report); err != nil {
		return nil, validationReject(err)
	}
	report.Records = nil
	for _, row := range target.Execution.Records {
		if slices.Contains(selected, row.CaseID) {
			continue
		}
		if row.Result != qa.ExecutedPass {
			return nil, validationError("scoped QA retry must include every case without a passing result: " + row.CaseID)
		}
		report.Records = append(report.Records, row)
	}
	report.Binding.ActualCaseIDs = slices.DeleteFunc(slices.Clone(report.Binding.ActualCaseIDs), func(id string) bool {
		return slices.Contains(selected, id)
	})
	return &report, nil
}

func (s *State) caseQARetry(wave *ValidationWave, mode qa.ReviewKind) *ValidationRequest {
	id := wave.AuthorizationRequest
	r := s.PendingAsks[id].Validation
	if r == nil || r.Kind != validationRequestQARetry || r.Mode != mode || len(r.AffectedCases) == 0 ||
		len(r.Obligations) != 1 || r.Obligations[0] != r.Binding.Task.String() || s.Decisions[id].Choice != "approve" {
		return nil
	}
	return r
}

// Eligibility compares frozen prospective duties, without granting carry or
// validating contracts again. Accepted results keep their physical bindings;
// contract errors are returned by the existing selected-action acceptor.
func (s *State) retryableValidationQA(source, projection *ValidationWave) ([]*ValidationTarget, error) {
	if source == nil || projection == nil || projection.Status == validationInvalidated || projection.Status == validationRepaired {
		return nil, validationError("QA retry needs selected targets on the current wave")
	}
	for _, mode := range s.validationKinds() {
		if !s.caseSetReady(mode) {
			return nil, validationError("QA retry waits for the revision of the returned cases")
		}
	}
	for _, work := range s.repairWork() {
		if work.result != nil {
			continue
		}
		for action, binding := range s.DispatchBindings {
			if binding.Task == work.task && (s.liveDispatch(action) || s.EndedAttempts()[binding.Task].AwaitingResult) {
				return nil, validationError("wait for the issued candidate repair before QA retry")
			}
		}
	}
	var targets []*ValidationTarget
	for _, target := range source.Targets {
		if target.Kind != validationTargetQA || target.Status == validationAuthorizedSkip || target.Status == validationDisposed {
			continue
		}
		if !s.sameValidationDuty(WorkBinding{WaveID: source.ID, Task: target.Task}, projection) {
			continue
		}
		for _, current := range projection.Targets {
			if current.Kind == target.Kind && current.Mode == target.Mode && current.Status != validationAuthorizedSkip && current.Status != validationDisposed {
				targets = append(targets, target)
				break
			}
		}
	}
	return targets, nil
}

// sliceValidations are the validation receipts of the current qualified children.
func (s *State) sliceValidations() []SliceValidationReceipt {
	var receipts []SliceValidationReceipt
	if s.Topology == nil {
		return nil
	}
	for _, slice := range s.Topology.Slices {
		if receipt, ok := s.SliceReceipts[s.SliceChildren[slice]]; ok && s.SliceReceiptQualified(receipt) {
			receipts = append(receipts, receipt.Receipt.Validation)
		}
	}
	return receipts
}

// ValidationExceptions are the explicit exceptions a delivery carries: each
// reason it is not guaranteed, none when it is, and the problems delivered
// without repair, the run's own followed by its qualified children's.
type ValidationExceptions struct {
	NotGuaranteed []string
	Deferred      []ProblemDisposition
	Waived        []ProblemDisposition
}

// ValidationExceptions reads the qualified slice receipts and each listed
// problem's creation once.
func (s *State) ValidationExceptions() ValidationExceptions {
	if s.Validation == nil {
		return ValidationExceptions{}
	}
	var value ValidationExceptions
	for _, id := range slices.Sorted(maps.Keys(s.Validation.Problems)) {
		creation, a := s.problemCreation(id)
		if a.Decision != FindingDeferred {
			continue
		}
		// A failed check is judged again on every candidate.
		if creation.ExecutionFailure == nil || s.validationFindingTarget(s.currentValidationWave(), creation) != nil {
			value.Deferred = append(value.Deferred, s.problemDisposition(id, creation, a, "裁决时决定本次不修", a.Reason))
		}
	}
	for _, request := range slices.Sorted(maps.Keys(s.Decisions)) {
		decision := s.Decisions[request]
		for _, id := range waivedObligations(s.PendingAsks[request], decision) {
			if creation, a := s.problemCreation(id); creation != nil {
				value.Waived = append(value.Waived, s.problemDisposition(id, creation, a, "用户决定不修", decision.Validation.Reason))
			}
		}
	}
	waived, declined := s.unverifiedCases()
	value.Waived, value.Deferred = append(value.Waived, waived...), slices.Concat(value.Deferred, s.deferredUnitChecks(), declined)
	value.NotGuaranteed = s.guaranteeGaps(value)
	for _, v := range s.sliceValidations() {
		value.NotGuaranteed = append(value.NotGuaranteed, sliceGuaranteeGaps(v)...)
		value.Deferred = append(value.Deferred, v.Deferred...)
		value.Waived = append(value.Waived, v.Waived...)
	}
	return value
}

// ValidationNotGuaranteed answers only whether the delivery is guaranteed.
func (s *State) ValidationNotGuaranteed() bool {
	return len(s.ValidationExceptions().NotGuaranteed) != 0
}

// guaranteeGaps states what the run's own delivery lacks: a verification that
// did not take place, or an established problem delivered without repair. Each
// one names what it concerns, who decided it and why. listed holds the run's
// own exceptions.
func (s *State) guaranteeGaps(listed ValidationExceptions) []string {
	var gaps []string
	if s.routeHasNoQAModes() {
		gaps = append(gaps, "没有做黑盒和白盒验证。用户选择的配置没有启用 QA。")
	}
	for _, mode := range s.validationKinds() {
		if request := s.caseSetWaiver(mode); request != "" {
			gaps = append(gaps, fmt.Sprintf("没有执行%s用例：用例没有通过审查，用户决定不执行。理由：%s", mode.Name(), s.Decisions[request].Validation.Reason))
		}
	}
	w := s.currentValidationWave()
	if w != nil {
		for _, key := range sortedTargetKeys(w) {
			if target := w.Targets[key]; target.Kind != validationTargetQA || s.caseSetWaiver(target.Mode) == "" {
				gaps = append(gaps, target.guaranteeGaps()...)
			}
		}
	}
	for _, problem := range listed.Deferred {
		gaps = append(gaps, problem.guaranteeGaps()...)
	}
	for _, problem := range listed.Waived {
		if s.Validation.Problems[problem.ProblemID] == nil || s.problemWaiverCurrent(w, problem.ProblemID) {
			gaps = append(gaps, problem.guaranteeGaps()...)
		}
	}
	return gaps
}

// problemWaiverCurrent reports a waived problem the delivered candidate still has.
func (s *State) problemWaiverCurrent(w *ValidationWave, id string) bool {
	for _, finding := range s.Validation.Findings {
		a, judged := findingResolutionAt(finding, 0)
		if !judged || a.ProblemID != id {
			continue
		}
		if a.Inherited == "waived" {
			return true
		}
		if w == nil {
			continue
		}
		if target := s.validationFindingResponsibility(w, finding); target != nil && s.validationObligationWaived(w, target, id) {
			return true
		}
	}
	return false
}

// sliceGuaranteeGaps states what a child's validation lacks. A child follows
// its master's route, so the route itself is stated once by the master.
func sliceGuaranteeGaps(v SliceValidationReceipt) []string {
	var gaps []string
	for _, result := range v.Results {
		gaps = append(gaps, result.Target.guaranteeGaps()...)
	}
	for _, problem := range slices.Concat(v.Deferred, v.Waived) {
		gaps = append(gaps, problem.guaranteeGaps()...)
	}
	return gaps
}

func (target ValidationTarget) guaranteeGaps() []string {
	if target.Status != validationAuthorizedSkip && target.Status != validationDisposed {
		return nil
	}
	return []string{fmt.Sprintf("「%s」没有得到通过的结果，用户决定不再要求。理由：%s", target.name(), target.DispositionReason)}
}

// name is what the user calls the target.
func (target ValidationTarget) name() string {
	if target.Kind == validationTargetQA {
		return dutyLabel("qa-execution", target.Mode, "")
	}
	if target.Kind == validationTargetCheck {
		return dutyLabel("op.check", "", "")
	}
	return dutyLabel("gate", "", target.Gate)
}

func requestCaseSet(r *ValidationRequest) *CaseSet {
	var basis validationSummary[Validation]
	if json.Unmarshal(r.Summary, &basis) != nil {
		return nil
	}
	return basis.Detail.Sets[r.Mode]
}

// ProblemDisposition names a problem delivered without repair and the reason it
// was left as it is.
type ProblemDisposition struct {
	ProblemID string `json:"problemId"`
	Target    string `json:"target"`
	// Name is what the user calls the target.
	Name      string `json:"name,omitempty"`
	Message   string `json:"message,omitempty"`
	RootCause string `json:"rootCause"`
	Severity  string `json:"severity,omitempty"`
	// Decided says who left it so; Reason is what they gave for it.
	Decided string `json:"decided,omitempty"`
	Reason  string `json:"reason"`
}

func (s *State) problemDisposition(id string, creation *ValidationFinding, a FindingResolution, decided, reason string) ProblemDisposition {
	value := ProblemDisposition{ProblemID: id, Target: creation.Target, RootCause: a.RootCause, Severity: a.Severity, Decided: decided, Reason: reason}
	if target := s.validationFindingTarget(s.validationWave(creation.WaveID), creation); target != nil {
		value.Name = target.name()
	}
	if creation.Raw != nil {
		value.Message = creation.Raw.Message
	}
	if failure := creation.ExecutionFailure; failure != nil && failure.Place == "" {
		value.Message = failure.Cases[0] + " 没有通过"
	}
	return value
}

// Text tells the user what the problem is and why it was left as it is.
func (p ProblemDisposition) Text() string {
	text := ""
	if p.Severity != "" {
		text = "[" + p.Severity + "]"
	}
	if p.Name != "" {
		text += p.Name + "："
	}
	text += strings.TrimSpace(cmp.Or(p.Message, p.RootCause))
	if p.Message != "" && p.RootCause != "" && p.RootCause != p.Message {
		text += "\n原因：" + strings.TrimSpace(p.RootCause)
	}
	if p.Decided != "" {
		text += "\n" + p.Decided + "。"
	}
	return text + "\n理由：" + strings.TrimSpace(p.Reason)
}

// Advisory reports a suggestion the delivery was never required to follow.
func (p ProblemDisposition) Advisory() bool {
	return p.Severity == "P3"
}

func (p ProblemDisposition) guaranteeGaps() []string {
	if p.Advisory() {
		return nil
	}
	return []string{p.Text()}
}
