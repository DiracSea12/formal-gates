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

// allowanceFace 把三值可用性投影成摘要字段值：engine allowance 读权威
// Guard 投影（AllowanceSummary，nil＝包络未就位）；owner cost 与 token cap
// 按各自来源/配置独立判定（owner 终态差值只有可核对来源才 AVAILABLE；token
// cap 三值读 tokenCapStatus 单点派生，不在此重述规则）。
func (s *State) allowanceFaces() (engineAllowance, ownerCost, tokenCap string) {
	ownerCost = "UNAVAILABLE"
	if s.Cost != nil && s.Cost.Owner != nil && s.Cost.Owner.Source == CostTranscript {
		ownerCost = "AVAILABLE"
	}
	return s.Guard.AllowanceSummary(), ownerCost, s.tokenCapStatus()
}

// repairAskFace 是 REPAIR Ask 摘要的专用 Detail：完整 findings/problems（含
// 逐条理由/归并与历史裁决）、执行失败、QA scope（当前 wave 的逐 target 状态与
// 必跑用例）、已用/剩余轮数、dispatch signature/TaskKey 与需求/快照/wave 上下文。
type repairAskFace struct {
	Members []repairAskMember
	History []repairAskHistory

	RequirementRevision string
	DevelopmentSnapshot string
	Wave                string
	WaveScope           string
	Repair              *RepairInput
	Targets             []repairAskTarget
	WavesUsed           int
	RemainingAutomatic  int
	AutomaticLimit      int
	TaskKey             string
	DispatchActionID    string
}

type repairAskMember struct {
	Binding    WorkBinding
	Input      *RepairInput
	Completion *WorkerResult
	Source     *CandidateEvidence
}

type repairAskTarget struct {
	Task          string
	Kind          string
	Mode          string
	Gate          string
	Status        string
	RequiredCases []string
}

// repairAskHistory projects original validation and repair evidence without
// treating a historical result as a current completion or changing its binding.
type repairAskHistory struct {
	Wave                string
	RequirementRevision string
	Generation          uint64
	Candidate           qa.ValidationCandidate
	WaveScope           string
	Status              string
	Counted             bool
	Targets             []repairAskTarget
	Repair              *ValidationRepair
	Results             []WorkerResult
	Checks              []CheckEvidence
}

type validationSummary[T any] struct{ Detail T }

// QAReopenImpact names the work invalidated by the displayed QA reopen.
type QAReopenImpact struct {
	WaveID         string
	PendingRepairs []TaskKey
}

func (r *ValidationRequest) QAReopenImpact() QAReopenImpact {
	if !qaArtifactReopenApproved(r, "approve") {
		return QAReopenImpact{}
	}
	var scope validationSummary[QAReopenImpact]
	if json.Unmarshal(r.Summary, &scope) != nil {
		return QAReopenImpact{}
	}
	return scope.Detail
}

func (r *ValidationRequest) qaReopenDependency() TaskKey {
	if r != nil && r.Kind == validationRepair {
		return r.Binding.Task
	}
	return TaskKey{}
}

// ConflictingDecisionRequests separates offers whose work an offered QA reopen
// would retire. An explicitly selected offer keeps precedence.
func (s *State) ConflictingDecisionRequests(offers []DecidePayload, selected RequestID) map[RequestID]bool {
	reopens := make(map[RequestID]bool)
	for _, offer := range offers {
		ask := s.PendingAsks[string(offer.Request)]
		if slices.ContainsFunc(ask.Options, func(option AskOption) bool { return option.ID == "approve" }) &&
			qaArtifactReopenApproved(ask.Validation, "approve") {
			reopens[offer.Request] = true
		}
	}
	if len(reopens) == 0 {
		return nil
	}
	repairs := make(map[TaskKey]bool)
	for _, work := range s.qaReopenRepairs() {
		repairs[work.task] = true
	}
	isRetired := func(request RequestID) bool {
		return repairs[s.PendingAsks[string(request)].Validation.qaReopenDependency()]
	}
	if selected != "" && isRetired(selected) {
		return reopens
	}
	conflicts := make(map[RequestID]bool)
	for _, offer := range offers {
		if isRetired(offer.Request) {
			conflicts[offer.Request] = true
		}
	}
	return conflicts
}

func (s *State) qaReopenRepairs() []repairWork {
	return slices.DeleteFunc(s.repairWork(), func(work repairWork) bool { return work.result != nil })
}

// describeValidation identifies the question by its digest and records what is
// shown and kept with it. The digest covers the request, its target and the
// failure, cases or scope behind it. Allowances, costs and limits belong to the
// record alone: they may move while the question stays the same.
func (s *State) describeValidation(r ValidationRequest) ValidationRequest {
	question := r
	question.Digest, question.StateRevision, question.Summary = "", 0, nil
	identity, detail := s.validationDetail(r)
	engineAllowance, ownerCost, tokenCap := s.allowanceFaces()
	r.Digest = digestOfCanonical(struct {
		Request ValidationRequest
		Detail  any
	}{question, identity})
	r.Summary, _ = json.Marshal(struct {
		Request                              ValidationRequest
		Detail                               any
		EngineAllowance, OwnerCost, TokenCap string
	}{question, detail, engineAllowance, ownerCost, tokenCap})
	return r
}

// validationDetail returns the complete facts recorded with the request, and
// the part of them that makes it this question.
func (s *State) validationDetail(r ValidationRequest) (identity, detail any) {
	switch r.Kind {
	case validationRequestRetry:
		return s.retryAskDetail(r)
	case validationRepair:
		face := s.repairAskDetail(r)
		if face == nil {
			return nil, nil
		}
		question := *face
		question.RemainingAutomatic, question.AutomaticLimit = 0, 0
		return question, face
	case KindDispatchBudgetDisposition:
		// The allowance is the subject here: it is what the user releases work from.
		attempt, _ := s.dispatchBudgetAttempt(r.Target)
		return struct {
				ActionID, AttemptID       string
				Attempts                  int
				EngineAllowance, TokenCap string
			}{attempt.ActionID, attempt.ID, attempt.BusinessFailures, s.Guard.AllowanceSummary(), s.tokenCapStatus()}, struct {
				ActionID, AttemptID   string
				Attempts, MaxAttempts int
			}{attempt.ActionID, attempt.ID, attempt.BusinessFailures, attempt.MaxAttempts}
	}
	scope := s.dispositionScope(r)
	question := scope
	question.Sets = map[qa.ReviewKind]*CaseSet{r.Mode: scope.Sets[r.Mode].withoutLimits()}
	return question, scope
}

// retryAskDetail describes the failures of a native operation that another try
// would follow.
func (s *State) retryAskDetail(r ValidationRequest) (identity, detail any) {
	intent, ok := s.PendingHostActions[r.Target]
	if !ok {
		return nil, nil
	}
	_, _, max := s.candidateFailureRoute(intent)
	failures := s.candidateFailures(intent.Correlation)
	return struct {
			Intent   HostActionIntent
			Failures []HostActionReceipt
		}{intent, failures}, struct {
			Intent      HostActionIntent
			Failures    []HostActionReceipt
			MaxAttempts int
		}{intent, failures, max}
}

// validationScope names the wave a disposition acts on and the work it would redo.
type validationScope struct {
	Sets           map[qa.ReviewKind]*CaseSet
	Candidate      *qa.ValidationCandidate
	WaveID         string
	PendingRepairs []TaskKey
}

func (s *State) dispositionScope(r ValidationRequest) validationScope {
	scope := validationScope{Sets: map[qa.ReviewKind]*CaseSet{r.Mode: s.Validation.Sets[r.Mode]}, Candidate: s.Validation.Candidate}
	if wave := s.currentValidationWave(); wave != nil {
		scope.WaveID = wave.ID
	}
	if r.offersQAReopen() {
		for _, work := range s.qaReopenRepairs() {
			scope.PendingRepairs = append(scope.PendingRepairs, work.task)
		}
	}
	return scope
}

func (r ValidationRequest) offersQAReopen() bool {
	return r.Kind == validationRequestThaw || r.Kind == validationRequestQAArtifactRepair
}

// repairAskDetail 展开当前返修责任的完整授权摘要；请求的 wave 必须由
// nextRepairWork 持有。
func (s *State) repairAskDetail(r ValidationRequest) *repairAskFace {
	work := s.nextRepairWork()
	if work == nil || work.wave.ID != r.Target {
		return nil
	}
	used, limit := s.completedValidationWaves(), s.repairRoundLimit(work)
	face := &repairAskFace{
		RequirementRevision: s.RequirementRevision(),
		Wave:                work.wave.ID,
		WaveScope:           string(work.wave.Scope),
		Repair:              s.repairWorkInput(*work),
		WavesUsed:           used,
		RemainingAutomatic:  max(limit-used, 0),
		AutomaticLimit:      limit,
		TaskKey:             work.task.String(),
	}
	for _, member := range s.repairWork() {
		if member.wave.ID != work.wave.ID {
			continue
		}
		item := repairAskMember{Binding: WorkBinding{Task: member.task, WaveID: member.wave.ID, PlanRequest: member.planAction}, Input: s.repairWorkInput(member), Completion: member.result}
		if _, source, frozen := s.repairFinalSource(member); frozen {
			item.Source = &source
		}
		face.Members = append(face.Members, item)
	}
	if s.Validation != nil {
		face.DevelopmentSnapshot = s.DevelopmentSnapshot()
		for i := range s.Validation.Waves {
			prior := &s.Validation.Waves[i]
			if prior.ID == work.wave.ID {
				break
			}
			face.History = append(face.History, s.repairHistory(prior))
		}
		for _, key := range sortedTargetKeys(work.wave) {
			target := work.wave.Targets[key]
			face.Targets = append(face.Targets, repairAskTarget{
				Task: target.Task.String(), Kind: target.Kind, Mode: string(target.Mode),
				Gate: target.Gate, Status: target.Status, RequiredCases: target.RequiredCases,
			})
		}
	}
	if attempt, ok := s.ActiveAttempts()[work.task]; ok {
		face.DispatchActionID = attempt.ActionID
	}
	if attempt, ok := s.EndedAttempts()[work.task]; ok && face.DispatchActionID == "" {
		face.DispatchActionID = attempt.ActionID
	}
	return face
}

func (s *State) repairHistory(w *ValidationWave) repairAskHistory {
	history := repairAskHistory{
		Wave: w.ID, RequirementRevision: w.RequirementRevision, Generation: w.Generation,
		Candidate: w.Candidate, WaveScope: string(w.Scope), Status: w.Status,
		Counted: w.Counted, Repair: w.Repair,
	}
	targets := w.controlTargets()
	slices.SortFunc(targets, func(a, b *ValidationTarget) int {
		return strings.Compare(a.Task.String(), b.Task.String())
	})
	results := map[string]WorkerResult{}
	for _, target := range targets {
		history.Targets = append(history.Targets, repairAskTarget{
			Task: target.Task.String(), Kind: target.Kind, Mode: string(target.Mode),
			Gate: target.Gate, Status: target.Status, RequiredCases: target.RequiredCases,
		})
		if result, ok := s.Results[target.ResultAction]; ok {
			results[result.ActionID] = result
		}
	}
	for action, result := range s.Results {
		v := result.Validation
		if v != nil && v.Binding.WaveID == w.ID && (v.Development != nil || v.GranularityReview != nil) {
			results[action] = result
		}
	}
	actions := make([]string, 0, len(results))
	for action := range results {
		actions = append(actions, action)
	}
	slices.Sort(actions)
	for _, action := range actions {
		history.Results = append(history.Results, results[action])
	}
	type recordedCheck struct {
		action, id string
		evidence   CheckEvidence
	}
	var checks []recordedCheck
	for action, receipt := range s.HostActionReceipts {
		if receipt.AdapterOperation != "op.check" || receipt.Status != HostActionStatusExecuted {
			continue
		}
		intent, known := s.HostIntent(action)
		if !known {
			continue
		}
		parameters, err := checkParameters(intent)
		result, recorded := results[parameters.SourceActionID]
		if err != nil || !recorded || result.Validation == nil || result.Validation.Development == nil {
			continue
		}
		var evidence CheckEvidence
		if err := decodeAdapterValues(receipt, &evidence); err != nil {
			continue
		}
		checks = append(checks, recordedCheck{action, parameters.Check.ID, evidence})
	}
	slices.SortFunc(checks, func(a, b recordedCheck) int {
		if order := strings.Compare(a.evidence.SourceActionID, b.evidence.SourceActionID); order != 0 {
			return order
		}
		if order := strings.Compare(a.id, b.id); order != 0 {
			return order
		}
		return strings.Compare(a.action, b.action)
	})
	for _, check := range checks {
		history.Checks = append(history.Checks, check.evidence)
	}
	return history
}

// rebindValidationAsks binds current validation Asks to the committed revision
// and their decision basis after dispatch and allowance projection.
func rebindValidationAsks(s *State, revision uint64, cd *definition.CompiledDefinition) {
	s.reconcileValidationRemedyAsks(revision, cd)
	for _, ask := range s.PendingAsks {
		if ask.Resolved || ask.Validation == nil {
			continue
		}
		*ask.Validation = s.describeValidation(*ask.Validation)
		ask.Validation.StateRevision = revision
	}
}

// Remedy requests retain their evidence when their duty or legal choices change.
// Retirement grants no decision or task outcome; replacements use the offer owner.
func (s *State) reconcileValidationRemedyAsks(revision uint64, cd *definition.CompiledDefinition) bool {
	work := s.nextRepairWork()
	wave := s.currentValidationWave()
	disposition := s.validationDisposition(wave, work)
	changed := false
	for id, ask := range s.PendingAsks {
		r := ask.Validation
		if ask.Resolved || r == nil {
			continue
		}
		current, managed := s.validationRemedyCurrent(ask, disposition, cd)
		switch {
		case r.Kind == validationRepair:
			current = work != nil && r.Target == work.wave.ID && r.Binding.Task == work.task && s.repairRoundBlocked(work)
		case r.Kind == validationRequestQARetry:
			current = wave != nil && r.Target == wave.ID && r.Binding.WaveID == wave.ID && wave.Status != validationInvalidated && wave.Status != validationRepaired
		case !managed:
			continue
		}
		if !current {
			ask.Resolved = true
			s.PendingAsks[id] = ask
			changed = true
			continue
		}
		offer, options := s.validationOffer(*r)
		if !slices.Equal(ask.Options, options) || !slices.Equal(r.Remedies, offer.Remedies) || !slices.Equal(r.Obligations, offer.Obligations) {
			changed = s.ensureValidationAsk(offer, revision) || changed
		}
	}
	return changed
}

// offerPrefix marks a question the program raised about work that stopped.
const offerPrefix = "validation:"

func (s *State) ensureValidationAsk(r ValidationRequest, nextRevision uint64) bool {
	var options []AskOption
	r, options = s.validationOffer(r)
	r = s.describeValidation(r)
	r.StateRevision = nextRevision
	var superseded []string
	for id, a := range s.PendingAsks {
		if a.Control != ControlValidation || a.Validation == nil || a.Validation.Kind != r.Kind || a.Validation.Target != r.Target {
			continue
		}
		if a.Validation.Digest == r.Digest && (!a.Resolved || s.validationAnswered(id)) {
			return false
		}
		if !a.Resolved {
			superseded = append(superseded, id)
		}
	}
	for _, id := range superseded {
		a := s.PendingAsks[id]
		a.Resolved = true
		s.PendingAsks[id] = a
	}
	id := fmt.Sprintf(offerPrefix+"%s:%s:%d", r.Kind, r.Target, nextRevision)
	s.PendingAsks[id] = PendingAsk{RequestID: id, Control: ControlValidation, Validation: &r, Options: options}
	return true
}

// validationAnswered reports whether the user's answer to a question still
// holds. Choosing to revise the requirement holds while that revision is open
// or adopted, and lapses once the user keeps the current requirement.
func (s *State) validationAnswered(id string) bool {
	decision, decided := s.Decisions[id]
	return decided && s.Decisions[validationRequirementID(s.PendingAsks[id].Validation.Target, decision.Revision)].Choice != requirementAbortOption
}

// keptBlocks identifies the blocked operations the user chose to keep, once no
// other work is running. A worker whose result is recorded has finished, although
// its action stays open until the operation settles it. The question stays
// answered, so the fact names it.
func (s *State) keptBlocks(cd *definition.CompiledDefinition) []Fact {
	for id, pending := range s.liveWorkerActions() {
		_, returned := s.Results[id]
		if _, stop := s.stoppedAttempt(pending.Task, cd); stop == nil && (!returned || s.developmentOpen(id, cd)) {
			return nil
		}
	}
	var facts []Fact
	for _, id := range slices.Sorted(maps.Keys(s.PendingAsks)) {
		ask := s.PendingAsks[id]
		if !strings.HasPrefix(id, offerPrefix) || s.Decisions[id].Choice != declineOption || !s.validationRequestCurrent(ask, cd) {
			continue
		}
		if offer, _ := s.validationOffer(*ask.Validation); s.describeValidation(offer).Digest != ask.Validation.Digest {
			continue
		}
		facts = append(facts, Fact{Source: SourceReceipt, Key: id, Value: ask.Validation.Kind + " " + ask.Validation.Target})
	}
	return facts
}

// The second result identifies offers that must be refreshed during reconciliation.
func (s *State) validationRemedyCurrent(ask PendingAsk, disposition *ValidationRequest, cd *definition.CompiledDefinition) (current, managed bool) {
	r := ask.Validation
	switch r.Kind {
	case validationRequestRetry:
		// Cleanup starts once every question is answered, so its own question
		// stands until the cleanup ends.
		intent, pending := s.PendingHostActions[r.Target]
		return pending && (s.cleanupRetryRequest(r) || s.nativeActionCurrent(intent, cd, nil)), true
	case validationRequestValidationDetailDisposition:
		if ask.automaticDisposition() {
			return r.sameDispositionScope(disposition), true
		}
		// An explicit intervention can suspend a runnable repair.
		return s.checkDispositionScope(*r) == nil, true
	}
	return true, false
}

func (s *State) validationRequestCurrent(ask PendingAsk, cd *definition.CompiledDefinition) bool {
	r := ask.Validation
	if r == nil {
		return false
	}
	var disposition *ValidationRequest
	if ask.automaticDisposition() {
		disposition = s.validationDisposition(s.currentValidationWave(), s.nextRepairWork())
	}
	current, _ := s.validationRemedyCurrent(ask, disposition, cd)
	return current
}

// Pending disposition suspends execution without replacing an issued Attempt.
func (s *State) validationDispositionBlocked(w *ValidationWave) bool {
	if w == nil {
		return false
	}
	for _, ask := range s.PendingAsks {
		r := ask.Validation
		if !ask.Resolved && r != nil && r.Kind == validationRequestValidationDetailDisposition && r.Target == w.ID {
			return true
		}
	}
	return false
}

func (s *State) validationDispatchBlocked(action string) bool {
	binding, ok := s.DispatchBindings[action]
	if !ok {
		return false
	}
	for _, work := range s.repairWork() {
		if work.task == binding.Task {
			return s.validationDispositionBlocked(work.wave)
		}
	}
	return false
}

// PreviewValidationRequest checks the same offer later used to record a request.
func (e *Evaluation) PreviewValidationRequest(r *ValidationRequest, revision uint64) (*ValidationRequest, error) {
	if e.before.Revision != revision {
		return nil, validationError("validation preview needs the current revision")
	}
	return e.acceptValidationRequest(e.before.State, r, revision+1)
}

// CheckQAArtifactRepairPreview keeps a displayed repair bound to the original
// validation scope even when unrelated work advances the run.
func (s Snapshot) CheckQAArtifactRepairPreview(r *ValidationRequest) error {
	current, _ := s.State.validationOffer(*r)
	if r.Digest != s.State.describeValidation(current).Digest {
		return &RejectedError{Code: CodeStaleFreshness, Detail: "测试材料修订的候选或范围已变化，请重新核对。"}
	}
	return nil
}

func (s *State) checkDispositionScope(r ValidationRequest) error {
	w := s.currentValidationWave()
	if !s.validationDispositionReady(w) || w.ID != r.Target || len(r.Remedies) < 2 {
		return validationError("detail disposition requires adjudicated findings and multiple concrete remedies")
	}
	available := s.validationObligations(w)
	for _, id := range r.Obligations {
		if !slices.Contains(available, id) {
			return validationError("detail remedy names an obligation outside this wave")
		}
	}
	if slices.Contains(r.Remedies, validationRepair) && !s.candidateRepairPending(w) {
		return validationError("implementation repair requires current executable work")
	}
	return nil
}

func (e *Engine) acceptValidationRequest(s *State, r *ValidationRequest, nextRevision uint64) (*ValidationRequest, error) {
	if r == nil || s.Validation == nil {
		return nil, validationError("validation request needs an active pipeline and typed payload")
	}
	if r.Kind != validationRequestThaw && r.Kind != validationRequestQAArtifactRepair && r.Kind != validationRequestDispose && r.Kind != validationRequestQARetry && r.Kind != validationRequestValidationDetailDisposition {
		return nil, validationError("retry and extra-round offers are generated from engine obligations")
	}
	updated := *r
	if updated.Kind == validationRequestQARetry {
		w := s.currentValidationWave()
		if w == nil || w.Status == validationInvalidated || w.Status == validationRepaired {
			return nil, validationError("QA retry requires the current fixed validation candidate")
		}
		if len(updated.AffectedCases) > 0 && updated.Target != "" && updated.Target != w.ID {
			return nil, validationError("scoped QA retry needs its original validation wave")
		}
		updated.Target = w.ID
		updated.Binding = WorkBinding{RequirementRevision: w.RequirementRevision, Generation: w.Generation, Candidate: w.Candidate.Identity, WaveID: w.ID}
	}
	updated, _ = s.validationOffer(updated)
	if updated.Kind == validationRequestQARetry && len(updated.AffectedCases) > 0 {
		if len(updated.Obligations) != 1 {
			return nil, validationError("scoped QA retry needs exactly one current QA target")
		}
		wave := s.currentValidationWave()
		if _, err := s.qaRetryCompleted(wave, wave.Targets[updated.Binding.Task.String()], updated.AffectedCases); err != nil {
			return nil, err
		}
	}
	updated.StateRevision = nextRevision
	if updated.Kind == validationRequestThaw || updated.Kind == validationRequestQAArtifactRepair {
		if !slices.Contains([]string{"REQUIREMENT_MEANING", "EXTERNAL_BEHAVIOR", "SUCCESS_FAILURE_CRITERIA", "CASE_EXECUTABILITY"}, updated.Category) {
			return nil, validationError("THAW category is not a stable semantic/executability change")
		}
		if s.Validation.Sets[updated.Mode] == nil {
			return nil, validationError("unknown case-set")
		}
	}
	if updated.Kind == validationRequestValidationDetailDisposition {
		wave := s.currentValidationWave()
		if err := s.checkDispositionScope(updated); err != nil {
			return nil, err
		}
		updated.Binding.WaveID = wave.ID
		updated.Binding.Candidate = wave.Candidate.Identity
		if len(updated.Obligations) == 0 {
			updated.Obligations = s.validationObligations(wave)
		}
		seen := map[string]bool{}
		for _, remedy := range updated.Remedies {
			if seen[remedy] || !slices.Contains([]string{validationRepair, validationRequestRequestRequirementChange, "DISMISS"}, remedy) {
				return nil, validationError("invalid or duplicate remedy")
			}
			seen[remedy] = true
		}
	}
	if updated.Kind == validationRequestDispose {
		if updated.Mode != "" && !s.caseSetWaivable(updated.Mode) {
			return nil, validationError("只有开发内容已固定、还没有通过审查的用例集才能豁免")
		}
		if updated.Mode == "" && !s.targetUnavailable(s.validationWave(updated.Binding.WaveID).target(updated.Target), e.cfg.Definition) {
			return nil, validationError("only an unresolved runtime/invalid-result target can be disposed")
		}
	}
	updated = s.describeValidation(updated)
	return &updated, nil
}

func (e *Engine) acceptValidationDecision(s *State, ask PendingAsk, p *DecidePayload, nextRevision uint64) error {
	if ask.Control != ControlValidation || ask.Validation == nil {
		return validationError("decision is not for a validation request")
	}
	if p.Choice == "decline" {
		if p.Validation != nil {
			return validationError("decline has no typed action")
		}
		return nil
	}
	r := ask.Validation
	d := p.Validation
	if d == nil {
		return validationError("authorization needs its typed validation decision")
	}
	wave := s.currentValidationWave()
	var work *repairWork
	if r.Kind == validationRepair {
		work = s.nextRepairWork()
		if work == nil || work.wave.ID != r.Target || work.task != r.Binding.Task || s.repairExtraAuthorized(work) {
			return validationError("repair offer is no longer current")
		}
		wave = work.wave
	}
	if p.Choice == "requirement" {
		id := validationRequirementID(r.Target, nextRevision)
		s.PendingAsks[id] = s.validationRequirementAsk(id)
		return nil
	}
	if p.Choice == "abort" {
		return nil
	}
	if p.Choice == "retry_qa" || r.Kind == validationRequestQARetry {
		return e.retryValidationQA(s, ask, d, wave)
	}
	if p.Choice == "waive" {
		return e.waiveValidation(s, ask, d, wave)
	}
	switch r.Kind {
	case KindDispatchBudgetDisposition:
		allowed := false
		for _, option := range s.dispatchBudgetOptions() {
			allowed = allowed || option.ID == p.Choice
		}
		if !allowed {
			return validationError("budget choice does not apply to the current boundary")
		}
		switch p.Choice {
		case "continue", "skip":
			return nil
		}
		return validationError("budget disposition accepts only continue, skip or abort")
	case validationRequestRetry:
		intent := s.PendingHostActions[r.Target]
		route, used, max := s.candidateFailureRoute(intent)
		if (route.Action != RecoveryAsk && (route.Action != RecoveryRetryEffect || used < max)) || s.candidateRetryGrantTarget(intent.Correlation) != "" {
			return validationError("candidate retry is not an unused exhausted responsibility")
		}
		return nil
	case validationRepair:
		if work.businessRepairs == 0 {
			work.wave.ExtraAuthorized = true
		}
	case validationRequestThaw, validationRequestQAArtifactRepair:
		return e.reopenQAArtifact(s, s.Validation.Sets[r.Mode], r.AffectedCases)

	case validationRequestDispose:
		updated := *d
		updated.Obligations = []string{r.Target}
		return e.waiveValidation(s, ask, &updated, wave)
	case validationRequestValidationDetailDisposition:
		if !slices.Contains(r.Remedies, d.Remedy) {
			return validationError("selected remedy is not in the bound offer")
		}
		switch d.Remedy {
		case validationRequestRequestRequirementChange:
			id := validationRequirementID(wave.ID, nextRevision)
			s.PendingAsks[id] = s.validationRequirementAsk(id)
		case "DISMISS":
			updated := *d
			if len(updated.Obligations) == 0 {
				updated.Obligations = slices.Clone(r.Obligations)
			}
			return e.waiveValidation(s, ask, &updated, wave)
		}

	default:
		return validationError("unknown validation control")
	}
	return nil
}

// retireValidationWave retires the wave's live work and reports whether any
// work or ended attempt was retired.
func (e *Engine) retireValidationWave(s *State, id, reason string) bool {
	actions := s.validationWaveActions(id)
	for _, action := range actions {
		if s.liveDispatch(action) {
			s.retireAction(action, "", reason)
		}
		task := s.DispatchBindings[action].Task
		if _, ended := s.EndedAttempts()[task]; ended {
			s.releaseAttempt(task, true)
		}
	}
	return len(actions) != 0
}

func (s *State) validationWaveActions(id string) []string {
	ended := s.EndedAttempts()
	var actions []string
	for action, binding := range s.DispatchBindings {
		if binding.WaveID == id {
			if _, finished := ended[binding.Task]; finished || s.liveDispatch(action) {
				actions = append(actions, action)
			}
		}
	}
	slices.Sort(actions)
	return actions
}

func (e *Engine) reopenQAArtifact(s *State, set *CaseSet, cases []string) error {
	if set == nil {
		return validationError("case-set missing")
	}
	if err := recordAffectedCases(set, cases); err != nil {
		return err
	}
	set.reopen(nil)
	set.Status = validationThawed
	for _, work := range s.qaReopenRepairs() {
		if err := s.retireRepairWork(work, "authorized QA artifact repair"); err != nil {
			return err
		}
	}
	e.invalidateValidation(s, s.currentValidationWave(), "authorized QA artifact repair")
	return nil
}

// invalidateValidation ends the validation of a candidate whose case sets were
// opened again.
func (e *Engine) invalidateValidation(s *State, wave *ValidationWave, reason string) {
	s.Validation.Candidate = nil
	if wave != nil {
		wave.Status = validationInvalidated
		e.retireValidationWave(s, wave.ID, reason)
	}
}

// RequirementRevisionDecision finds the validation question whose answer opened
// the requirement revision request, with what the user wrote to be changed: in
// the window, or else with the prepared decision.
func (s *State) RequirementRevisionDecision(request string) (disposition *ValidationRequest, change string) {
	for _, decision := range s.Decisions {
		if disposition := s.PendingAsks[decision.RequestID].Validation; decision.revisesRequirement() &&
			(request == validationRequirementID(disposition.Target, decision.Revision) || request == validationRequirementID(disposition.Binding.WaveID, decision.Revision)) {
			return disposition, cmp.Or(strings.TrimSpace(decision.note()), strings.TrimSpace(decision.Validation.Reason))
		}
	}
	return nil, ""
}

func validationRequirementID(target string, revision uint64) string {
	return fmt.Sprintf("requirement:%s:%d", target, revision)
}

func (s *State) validationRequirementAsk(id string) PendingAsk {
	return PendingAsk{RequestID: id, Control: ControlRequestRequirementChange, BaseRevision: s.RequirementRevision(), BaseGeneration: s.requirementGeneration(), Options: RequirementRevisionOptions()}
}
