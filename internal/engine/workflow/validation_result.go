package workflow

import (
	"encoding/json"
	"fmt"
	"maps"
	"slices"
	"strings"

	"formal-gates/internal/engine/definition"
	"formal-gates/internal/engine/qa"
	"formal-gates/internal/engine/review"
)

const CodeValidationEvidenceRejected = "VALIDATION_EVIDENCE_REJECTED"

func validationReject(err error) error {
	return &RejectedError{Code: CodeValidationEvidenceRejected, Detail: err.Error()}
}
func validationError(message string) error { return validationReject(fmt.Errorf("%s", message)) }

// CheckResult reports whether the accepting predicate rejects the content of a
// result whose worker is still running. Conditions of the run, such as a
// superseded duty or a pending review sequence, are settled when it finishes.
func (e *Evaluation) CheckResult(result *WorkerResultPayload) error {
	state := e.before.State
	if state == nil {
		return &RejectedError{Code: CodeNotInitialized, Detail: "engine state does not exist"}
	}
	if !state.validationDispatchCurrent(result.ActionID, e.cfg.Definition) ||
		result.Review != nil && state.reviewAdmission(result.Review, result.ActionID, state.DispatchIssueRevisions[result.ActionID]) != nil {
		return nil
	}
	_, err := e.prepareResult(state, workerResultRecord(result), state.PendingActions()[result.ActionID].Task, e.before.Revision+1)
	if e.requiredFact.Kind != 0 {
		return errFactRequired
	}
	return err
}

func (e *Engine) acceptValidationObservation(s *State, p *OperatorObservationPayload, nextRevision uint64) error {
	if !pipelineEnabled(e.cfg.Definition) {
		return validationError("validation is not part of this definition/route")
	}
	o := p.Validation
	if s.Validation == nil {
		return validationError("confirmed requirement inventory is missing")
	}
	switch o.Kind {
	case "GATE_IMPACT":
		return s.acceptGateImpact(p.Subject, o)
	case "EXECUTION_SCOPE":
		return s.acceptExecutionScope(p.Subject, o)
	case "ADJUDICATE":
		if len(o.Rulings) != 0 {
			return e.acceptRulings(s, o, nextRevision)
		}
		w, err := e.adjudicationMembers(s, p.Subject, o)
		if err != nil {
			return err
		}
		return e.adjudicateValidation(s, w, o.Findings, nextRevision)
	default:
		return validationError("unknown validation observation kind")
	}
}
func recordAffectedCases(set *CaseSet, ids []string) error {
	for _, id := range ids {
		if !slices.ContainsFunc(set.Manifest.Cases, func(item qa.AcceptanceCase) bool { return item.CaseID == id }) {
			return validationError("affected case is not in the manifest: " + id)
		}
	}
	set.addAffectedCases(ids)
	return nil
}

func (set *CaseSet) addAffectedCases(ids []string) {
	for _, id := range ids {
		if !slices.Contains(set.AffectedCases, id) {
			set.AffectedCases = append(set.AffectedCases, id)
		}
	}
}

// Reopening invalidates current approval; prior reviews remain inheritance evidence.
func (set *CaseSet) reopen(ids []string) {
	set.addAffectedCases(ids)
	set.Status = validationDraft
	set.Review = nil
	set.Candidate = ""
}

func (s *State) validateManifest(mode qa.ReviewKind, m qa.AcceptanceManifest) error {
	_, err := s.validateDesignManifest(mode, m, true)
	return err
}

func (set *CaseSet) reviewedDesign(binding qa.ManifestBinding) *qa.AcceptanceManifest {
	if set != nil {
		for i := len(set.ReviewHistory) - 1; i >= 0; i-- {
			reviewed := &set.ReviewHistory[i].Manifest
			if reviewed.Binding == binding {
				return reviewed
			}
		}
	}
	return nil
}

func (set *CaseSet) reviewedDesignDigest(binding qa.ManifestBinding) string {
	if reviewed := set.reviewedDesign(binding); reviewed != nil {
		return reviewed.DesignDigest()
	}
	return ""
}

// A referenced whitebox file or an answer to the review can advance a design
// without changing its manifest. Otherwise checkpoints advance the draft and
// completion advances the review.
func (p *ValidationResult) DesignBaseline(draft qa.AcceptanceManifest, reviewed string) string {
	if len(p.Answers) != 0 || draft.Binding.ReviewKind == qa.ReviewWhitebox && p.Development != nil && draft.ReferencesChange(p.Development.Paths) {
		return ""
	}
	if p.Checkpoint {
		return draft.DesignDigest()
	}
	return reviewed
}

// A confirmed relation may still need a case even when both endpoints are covered.
func (s *State) validateDesignManifest(mode qa.ReviewKind, m qa.AcceptanceManifest, complete bool) (map[SourcePoint]bool, error) {
	contract := s.coverageContract(nil)
	want := s.manifestBinding(mode, contract.RequiredSources.Binding)
	if m.Binding != want {
		return nil, validationError("manifest has wrong run/revision/mode/route/topology binding")
	}
	points, links := s.coveragePoints()
	pointIndex := map[string]qa.AcceptancePoint{}
	for _, point := range points {
		pointIndex[point.PointID] = point
	}
	for _, point := range m.Points {
		if want, ok := pointIndex[point.PointID]; !ok || want != point {
			return nil, validationError("manifest point differs from confirmed acceptance point")
		}
	}
	relations := make(map[SourcePoint]bool, len(links))
	for _, link := range links {
		relations[link] = false
	}
	for _, edge := range m.Edges {
		link := SourcePoint{SourceID: edge.SourceID, PointID: edge.PointID}
		if _, confirmed := relations[link]; !confirmed {
			return nil, validationError("edge is not a confirmed source-point relation")
		}
		relations[link] = true
	}
	validate := qa.ValidateRecordedScenarios
	if complete {
		validate = qa.ValidateScenarios
	}
	if err := validate(m); err != nil {
		return nil, validationReject(err)
	}
	contract.Manifests = []qa.AcceptanceManifest{m}
	contract = modeCoverageContract(contract, mode)
	if err := contract.Validate(); err != nil {
		return nil, validationReject(err)
	}
	return relations, nil
}
func (s *State) validateCaseReview(mode qa.ReviewKind, r qa.ReviewResult) error {
	c := modeCoverageContract(s.coverageContract(nil), mode)
	if err := c.ValidateReviewEvidence([]qa.ReviewResult{r}); err != nil {
		return validationReject(err)
	}
	return nil
}

// prepareValidationResult builds only the next QA domain value. Transport,
// capacity, barrier and attempt facts stay in their existing transaction.
func (e *Engine) prepareValidationResult(s *State, record WorkerResult, nextRevision uint64) (*Validation, error) {
	copy := *s
	data, err := json.Marshal(s.Validation)
	if err != nil {
		return nil, err
	}
	var next Validation
	if err := json.Unmarshal(data, &next); err != nil {
		return nil, err
	}
	copy.Validation = &next
	if err := e.acceptValidationResult(&copy, record, nextRevision); err != nil {
		return nil, err
	}
	return &next, nil
}

func (e *Engine) acceptValidationResult(s *State, record WorkerResult, nextRevision uint64) error {
	p := record.Validation
	b, known := s.DispatchBindings[record.ActionID]
	if !known {
		return validationError("business result is not bound to an issued validation task")
	}
	if p == nil || p.Binding != b {
		return validationError("business result binding differs from its dispatch")
	}
	if s.Validation == nil {
		return validationError("requirement inventory is missing")
	}
	requirementCarry := b.Generation != s.Validation.Generation
	routeCarry := b.RouteScope != "" && b.RouteScope != s.validationRouteDigest(s.RouteConfirmed)
	if requirementCarry || routeCarry {
		if requirementCarry && !s.prewaveCarryAuthorized(b.Task, e.cfg.Definition) {
			return validationError("result has no current requirement carry authorization")
		}
		projected := *p
		mode := s.validationMode(b.Task)
		binding := s.manifestBinding(mode, s.coverageBinding())
		if p.Manifest != nil {
			m := *p.Manifest
			if routeCarry && m.Binding.RouteScope != b.RouteScope {
				return validationError("design differs from its issued route scope")
			}
			m.Binding, m.Points = binding, s.confirmedPoints(m.Points)
			projected.Manifest = &m
		}
		if p.Review != nil {
			r := *p.Review
			r.Binding = binding
			projected.Review = &r
		}
		if set := s.Validation.Sets[mode]; set != nil && p.Review != nil {
			b.CaseVersion = set.Version
		}
		p = &projected
	}
	role := s.validationRole(b.Task, e.cfg.Definition)
	if p.Development != nil && len(p.Development.RequirementResults) > 0 && role != definition.HandlerRepair {
		return validationError("direct point evidence belongs to standalone repair")
	}
	if p.Status == validationContinue && role != definition.HandlerDevelopmentBatch && role != definition.HandlerRepair {
		return validationError("only development and repair can continue unfinished work")
	}
	if p.GranularityReview != nil && role != definition.HandlerRepair && role != definition.HandlerDevelopmentPlan {
		return validationError("development proposals belong to plan preparation or repair")
	}
	if p.DesignChange != nil && role != definition.HandlerQADesign {
		return validationError("only QA design can change its manifest")
	}
	if len(p.QACommands) > 0 && role != definition.HandlerQAExecution && b.QACommandIssue == "" {
		return validationError("only the issued QA obligation can bind an invocation")
	}
	if len(p.QACommandIssues) > 0 && (role != definition.HandlerQAExecution || record.Outcome != OutcomePass || p.Execution == nil) {
		return validationError("QA command errors belong to the current comparison")
	}
	if p.Checkpoint && role != definition.HandlerQADesign && role != definition.HandlerQAExecution {
		return validationError("only QA design and execution can record a checkpoint")
	}
	if len(p.RequirementResults) > 0 && role != definition.HandlerGate {
		return validationError("independent requirement judgments belong to the gate")
	}
	mode := s.validationMode(b.Task)
	if record.Outcome != OutcomePass && !(record.Outcome == OutcomeRuntimeError && role == definition.HandlerQAExecution && p.Checkpoint && p.Execution != nil) {
		return validationError("semantic result requires a completed worker transport")
	}
	count := 0
	for _, present := range []bool{p.Development != nil, p.Manifest != nil, p.Review != nil, p.Execution != nil, len(p.QACommands) > 0, p.Resolution != nil, len(p.Observations) > 0} {
		if present {
			count++
		}
	}
	if len(p.Observations) > 0 && role != definition.HandlerValidationObservation {
		return validationError("observation duties belong to the semantic observation worker")
	}
	switch role {
	case definition.HandlerDevelopmentPlan:
		if count != 0 || p.Status != OutcomePass || p.GranularityReview == nil || len(p.Findings) != 0 || !s.FlowNodeEnabled("development") || s.FlowNodeEnabled("start-readiness") || s.SliceChild != nil || b.Task != pipelineTask(e.cfg.Definition, role, s.developmentPlanPreparationScope()) || !s.validationRequirementCurrent() {
			return validationError("development plan preparation requires only its current proposed execution contract")
		}
		return e.validatePreparedPlan(s, s.routeDraft(), p.GranularityReview, record.ActionID, record.UnresolvedReferences)
	case definition.HandlerValidationObservation:
		if count != 1 || p.Status != OutcomePass || p.Observations == nil {
			return validationError("semantic observation requires only its complete issued judgments")
		}
		return e.acceptWorkerObservations(s, record, nextRevision)
	case definition.HandlerMergeResolve:
		input := s.conflictInput(b.Task.Scope)
		if count != 1 || p.Status != OutcomePass || p.Resolution == nil || input == nil || p.Resolution.Summary == "" {
			return validationError("conflict resolution requires the original conflict input and complete manifest")
		}
		expected := []string{}
		for _, conflict := range input.Evidence.Conflicts {
			expected = append(expected, conflict.Path)
		}
		actual := slices.Clone(p.Resolution.Paths)
		slices.Sort(expected)
		slices.Sort(actual)
		if len(expected) == 0 || !slices.Equal(actual, expected) {
			return validationError("resolution manifest must cover exactly the original conflict paths")
		}
	case definition.HandlerRepairVerify:
		return s.acceptRepairComparison(record, e.cfg.Definition)
	case definition.HandlerRepair:
		return e.acceptRepairResult(s, record)
	case definition.HandlerDevelopmentBatch:
		if count != 1 || p.Development == nil || (p.Status != OutcomePass && p.Status != validationContinue) {
			return validationError("development requires actual work and summary")
		}
		_, _, batch, ok := s.developmentBatch(p.Binding.Task, e.cfg.Definition)
		if !ok {
			return validationError("development task is not a confirmed batch")
		}
		if err := e.validateDevelopmentCalls(s, record.ActionID, batch, p.Development.Commands); err != nil {
			return err
		}
		if p.Status == validationContinue {
			if err := ValidateDevelopmentContinuation(p.Development); err != nil {
				return err
			}
		} else {
			if err := ValidateDevelopmentCompletion(&batch, p.Development); err != nil {
				return err
			}
			if len(p.Development.Paths) == 0 {
				prior := s.Results[record.ActionID].Validation
				if len(p.Development.Commands) == 0 || prior != nil && prior.Development != nil && slices.Equal(prior.Development.Commands, p.Development.Commands) {
					return validationError("development completion requires file changes or newly prepared verification calls")
				}
			}
		}
		if set := s.Validation.Sets[qa.ReviewWhitebox]; set != nil && s.DevelopmentSnapshot() != "" {
			set.reopen(nil)
		}

	case definition.HandlerQADesign:
		if b.QACommandIssue != "" {
			if count != 1 || p.Status != OutcomePass || p.Checkpoint || p.DesignChange != nil || len(p.Findings) > 0 {
				return validationError("QA command repair can only replace the issued runtime invocation")
			}
			return e.validateQACommandRepair(s, *p)
		}
		if (count != 1 && !(count == 2 && mode == qa.ReviewWhitebox && p.Development != nil)) || p.Manifest == nil || p.Status != OutcomePass {
			return validationError("QA design requires one manifest")
		}
		old := s.Validation.Sets[mode]
		var prior qa.AcceptanceManifest
		if old != nil {
			prior = old.Manifest
		}
		change := qa.QADesignChange{}
		if p.DesignChange != nil {
			change = *p.DesignChange
		}
		manifest, err := qa.MergeQADesign(prior, *p.Manifest, change, p.DesignBaseline(prior, old.reviewedDesignDigest(record.Validation.Manifest.Binding)))
		if err != nil {
			return validationError(err.Error())
		}
		revision := s.qaRevisionInstruction(mode, b, s.DispatchIssueRevisions[record.ActionID], role)
		feedback := revision.Review()
		approved, affected := s.qaDesignScope(mode, old, feedback)
		if approved != nil {
			scoped := qa.ScopedDesign(*approved, manifest, affected, feedback)
			if !manifest.SameDesign(scoped) || !slices.Equal(manifest.Points, scoped.Points) || !slices.Equal(manifest.Sources, scoped.Sources) {
				return validationError("QA design exceeds its issued affected case scope")
			}
		}
		if err := revision.ValidateDesignRevision(prior, manifest, affected, p); err != nil {
			return validationError(err.Error())
		}
		recorded := manifest
		if p.Checkpoint {
			recorded = manifest.RecordedCoverage()
		}
		if _, err := s.validateDesignManifest(mode, recorded, !p.Checkpoint); err != nil {
			return err
		}
		var operations []qa.Operation
		for _, step := range manifest.SharedSteps {
			operations = append(operations, step.Operations...)
		}
		for _, item := range manifest.Cases {
			operations = append(operations, item.Operations...)
		}
		if err := e.checkExecutables(operations); err != nil {
			return validationReject(err)
		}
		set := &CaseSet{DesignTask: b.Task, Manifest: manifest, Status: validationReview, Version: manifest.Version()}
		set.LimitHistory = []review.LimitInterval{s.roundLimitInterval(qaLimitNode(mode))}
		if p.Checkpoint {
			set.Status = validationDraft
		}
		if p.Development != nil {
			set.Paths = slices.Clone(p.Development.Paths)
		}
		if old != nil {
			if p.Checkpoint && old.Status == validationThawed {
				set.Status = validationThawed
			}
			set.Paths = append(set.Paths, old.Paths...)
			slices.Sort(set.Paths)
			set.Paths = slices.Compact(set.Paths)
			set.AffectedCases = old.AffectedCases
			if len(affected) != 0 {
				set.AffectedCases = slices.Clone(affected)
			}
			set.ReviewHistory = old.ReviewHistory
			set.LimitHistory = old.LimitHistory
			if old.Status != validationDraft && old.Status != validationThawed {
				return validationError("case-set is not open for design")
			}
			set.answer(p.Answers)
		}
		s.Validation.Sets[mode] = set
	case definition.HandlerQAReview:
		set := s.Validation.Sets[mode]
		if set == nil || count != 1 || p.Review == nil || set.Status != validationReview || b.CaseVersion != set.Version {
			return validationError("review does not bind an open case-set version")
		}
		if err := p.Review.ValidateReviewPolicy(set.ReviewHistory, *s.carriedCaseReview(mode)); err != nil {
			return validationReject(err)
		}
		if err := s.validateCaseReview(mode, *p.Review); err != nil {
			return err
		}
		set.AffectedCases = nil
		rawManifest := set.Manifest
		rawManifest.Binding = record.Validation.Review.Binding
		set.ReviewHistory = append(set.ReviewHistory, qa.CaseReviewEvidence{Candidate: record.Validation.Binding.Candidate, Manifest: rawManifest, Review: *record.Validation.Review})
		if p.Review.Verdict() == qa.StatusFail {
			set.reopen(nil)
		}
	case definition.HandlerQAExecution, definition.HandlerGate:
		w := s.validationWave(b.WaveID)
		_, repairTarget := s.repairGateTarget(b.Task)
		if w == nil || w.Status != validationCollecting && repairTarget == nil && !(w.Status == validationInvalidated && s.validationCarryAuthorized(record.ActionID)) {
			return validationError("validation wave is not collecting this result")
		}
		target := w.target(b.Task.String())
		if target == nil || target.Status == validationDisposed || target.Status == OutcomePass || target.Status == OutcomeFail {
			return validationError("validation target is already settled or unknown")
		}
		if role == definition.HandlerQAExecution {
			if len(p.QACommands) > 0 {
				if count != 1 || !p.Checkpoint || p.Status != OutcomePass || len(p.Findings) != 0 {
					return validationError("QA command binding records only a checkpoint, not a verdict")
				}
				return e.validateQACommands(s, *p)
			}
			if count != 1 || p.Execution == nil {
				return validationError("QA execution requires per-case records")
			}
			if err := s.acceptExecution(target, *p, e.cfg.Definition); err != nil {
				return err
			}
			if p.Checkpoint {
				return nil
			}
			target.Status = string(qa.ExecutionVerdict(target.Execution.Records))
		} else {
			if count != 0 || (p.Status != OutcomePass && p.Status != OutcomeFail) {
				return validationError("gate requires PASS/FAIL and findings")
			}
			points, _ := s.gateRequirementContext(b)
			if err := ValidateRequirementDecisions(points, p.RequirementResults, len(p.Findings)); err != nil {
				return err
			}
			target.Status = p.Status
		}
		target.ResultAction = record.ActionID
		if err := p.validateFinalFindings(role); err != nil {
			return err
		}
		for i, raw := range p.Findings {
			id := validationFindingID(w.ID, b.Task.String(), i, raw)
			s.Validation.Findings[id] = &ValidationFinding{ID: id, WaveID: w.ID, Target: b.Task.String(), Raw: &raw}
		}
		if role == definition.HandlerQAExecution {
			s.recordExecutionFailures(w, target)
		} else if target.Status == OutcomeFail && len(p.Findings) == 0 {
			return validationError("a failed validation target needs a finding for Operator adjudication")
		}
	default:
		return validationError("unknown business handler")
	}
	return nil
}

// recordExecutionFailures opens a finding for each failure of a target. The last
// operation a case ran is its own unless a preparation ended it, and cases that
// the same failed preparation ended share one finding.
func (s *State) recordExecutionFailures(w *ValidationWave, target *ValidationTarget) {
	failures := map[string]*ExecutionFailure{}
	for _, row := range target.Execution.Records {
		if row.Result != qa.ExecutedFail {
			continue
		}
		key, place := row.CaseID, ""
		if target.Kind == validationTargetQA {
			runs := s.caseRuns(s.DispatchBindings[target.ResultAction], row.CaseID)
			place = runs[len(runs)-1].Parameters.QA.Source
			key = place
		}
		failure := failures[key]
		if failure == nil {
			failure = &ExecutionFailure{ResultAction: target.ResultAction, Place: place}
			failures[key] = failure
		}
		if !slices.Contains(failure.Cases, row.CaseID) {
			failure.Cases = append(failure.Cases, row.CaseID)
		}
	}
	for _, failure := range failures {
		id := digestOfCanonical(failure)
		s.Validation.Findings[id] = &ValidationFinding{ID: id, WaveID: w.ID, Target: target.Task.String(), ExecutionFailure: failure}
	}
}

// validateFinalFindings checks the evidence that settles a QA execution or gate.
func (p *ValidationResult) validateFinalFindings(role string) error {
	if role != definition.HandlerGate && (role != definition.HandlerQAExecution || p.Checkpoint) {
		return nil
	}
	for _, f := range p.Findings {
		if f.Message == "" || !slices.Contains([]string{"P0", "P1", "P2", "P3"}, f.Severity) {
			return validationError("finding requires message and severity")
		}
		if f.Severity != "P0" && f.Severity != "P1" {
			continue
		}
		missing := []string{}
		for _, field := range []struct{ name, value string }{
			{"severityRationale", f.SeverityRationale}, {"requirement", f.Requirement}, {"normalPath", f.NormalPath},
			{"actualError", f.ActualError}, {"deferralImpact", f.DeferralImpact}, {"locations", strings.Join(f.Locations, "")},
		} {
			if field.value == "" {
				missing = append(missing, field.name)
			}
		}
		if len(missing) > 0 {
			return validationError(fmt.Sprintf("%s 意见“%s”还缺 %s。", f.Severity, f.Title, strings.Join(missing, "、")))
		}
	}
	return nil
}

// modeCoverageContract projects the QA-owned portion without sharing other
// modes' cases or non-QA verification evidence with the recipient.
func modeCoverageContract(c qa.CoverageContract, mode qa.ReviewKind) qa.CoverageContract {
	manifests := []qa.AcceptanceManifest{}
	for _, m := range c.Manifests {
		if m.Binding.ReviewKind == mode {
			manifests = append(manifests, m)
		}
	}
	c.Manifests = manifests
	c.SelectedKinds = []qa.ReviewKind{mode}
	sources := []qa.RequiredSource{}
	for _, src := range c.RequiredSources.Sources {
		if len(manifests) == 0 && src.Applicability == qa.QAApplicability || len(manifests) == 1 && slices.Contains(manifests[0].Sources, src.SourceID) {
			sources = append(sources, src)
		}
	}
	c.RequiredSources.Sources = sources
	c.AlternativeVerifications = nil
	return c
}

func (s *State) executionContract(mode qa.ReviewKind, wave *ValidationWave) (qa.CoverageContract, qa.ApprovedWhitelist, error) {
	c := modeCoverageContract(wave.Coverage, mode)
	var approved qa.ReviewResult
	for _, r := range wave.Reviews {
		if r.Binding.ReviewKind == mode {
			approved = r
		}
	}
	if len(c.Manifests) != 1 {
		return c, qa.ApprovedWhitelist{}, validationError("frozen wave has no mode contract")
	}
	w, err := c.ValidateReviews([]qa.ReviewResult{approved})
	return c, w, err
}
func (s *State) acceptExecution(target *ValidationTarget, result ValidationResult, cd *definition.CompiledDefinition) error {
	report, tool, environment := *result.Execution, result.Tool, result.Environment
	if (tool == "" || environment == "") && len(result.QACommandIssues) == 0 {
		return validationError("execution requires tool and environment identities")
	}
	wave := s.validationWaveForTask(target.Task)
	if wave == nil {
		return validationError("execution has no frozen wave")
	}
	issued := s.qaExecutionInput(target, cd)
	if len(issued.ExecutionCaseIDs()) == 0 {
		return validationError("QA execution requires pending original receipts to compare")
	}
	c, w := issued.Contract, issued.Whitelist
	if report.Binding.RequiredSourcesDigest != w.RequiredSourcesDigest || report.Binding.ManifestDigest != w.ManifestDigest || report.Binding.MapDigest != w.MapDigest || report.Binding.WhitelistDigest != w.Digest || report.Binding.Candidate != wave.Candidate {
		return validationError("execution is not bound to the current approved candidate")
	}
	if report.Binding.Scope != wave.Scope {
		return validationError("execution scope differs from the frozen wave")
	}
	expected := issued.Execution.ExpectedCaseIDs
	required := issued.RequiredCases
	baseline, original := s.executionBaseline(wave, target.Mode)
	inherited, err := s.executionInheritance(wave, baseline, original, *w, required, target.ScopeReason)
	if err != nil {
		return err
	}
	ids := slices.Clone(report.Binding.ExpectedCaseIDs)
	slices.Sort(ids)
	if !slices.Equal(ids, expected) {
		return validationError("expected cases differ from approved whitelist")
	}
	declared := slices.Clone(report.Binding.ActualCaseIDs)
	slices.Sort(declared)
	if !slices.Equal(executionCaseIDs(report.Records), declared) {
		return validationError("submitted actual case IDs do not match submitted execution records")
	}

	nativeFacts := issued.ExecutionFacts
	if err := validateQACommandIssues(target, result, nativeFacts); err != nil {
		return err
	}
	expectedTool, expectedEnvironment := ExecutionIdentities(nativeFacts)
	if tool != expectedTool || environment != expectedEnvironment {
		return validationError("execution tool/environment differ from native receipts")
	}
	rows := map[string]qa.ExecutionRecord{}
	key := func(r qa.ExecutionRecord) string {
		return string(r.ReviewKind) + "/" + r.SourceID + "/" + r.PointID + "/" + r.CaseID
	}
	type checkedCase struct {
		fact                   ExecutionFact
		procedure, observation string
		err                    error
	}
	current := make(map[string]checkedCase, len(nativeFacts))
	for _, fact := range nativeFacts {
		if !fact.Comparable() {
			continue
		}
		procedure, observation, err := fact.Render()
		current[fact.CaseID] = checkedCase{fact, procedure, observation, err}
	}
	if target.Execution != nil && target.Execution.Binding.Candidate == report.Binding.Candidate {
		retry := s.caseQARetry(wave, target.Mode)
		for _, r := range target.Execution.Records {
			fact, ok := current[r.CaseID]
			if r.Provenance == qa.ProvenanceInherited || retry != nil && !slices.Contains(retry.AffectedCases, r.CaseID) ||
				ok && fact.err == nil && r.Procedure == fact.procedure && r.Observation == fact.observation {
				rows[key(r)] = r
			}
		}
	}
	for _, r := range report.Records {
		k := key(r)
		if _, exists := rows[k]; exists {
			return validationError("duplicate execution evidence: " + r.CaseID)
		}
		if !slices.ContainsFunc(w.Entries, r.Matches) {
			return validationError("execution has an unapproved edge")
		}
		if r.Result != qa.ExecutedPass && r.Result != qa.ExecutedFail {
			return validationError("unfinished/skipped cases cannot supply completed evidence")
		}
		if r.Provenance == qa.ProvenanceExecuted {
			if !slices.Contains(required, r.CaseID) {
				return validationError("executed case is outside the fixed host scope: " + r.CaseID)
			}
			checked, ok := current[r.CaseID]
			if !ok {
				return validationError("execution case has no complete native receipts: " + r.CaseID)
			}
			if checked.err != nil {
				return checked.err
			}
			if r.Procedure != checked.procedure || r.Observation != checked.observation {
				return validationError("execution facts differ from original receipts: " + r.CaseID)
			}
			if !checked.fact.AllowsResult(r.Result) {
				return validationError("a preparation or Go test did not actually pass: " + r.CaseID)
			}
			if err := qa.ValidateEvidence(r.CaseID, r.Procedure, r.Observation, r.Comparison); err != nil {
				return validationReject(err)
			}
		} else {
			if r.Provenance != qa.ProvenanceInherited || r.Result != qa.ExecutedPass || r.ReuseEvidence == "" || r.InheritedFromCandidate == "" || slices.Contains(required, r.CaseID) {
				return validationError("inheritance is outside the fixed partition")
			}
			edge := qa.WhitelistEntry{ReviewKind: r.ReviewKind, SourceID: r.SourceID, PointID: r.PointID, CaseID: r.CaseID}
			// A different explicit origin still needs its own continuity check.
			if !slices.ContainsFunc(inherited, func(prior qa.ExecutionRecord) bool {
				return prior.Matches(edge) && prior.InheritedFromCandidate == r.InheritedFromCandidate
			}) {
				if _, err := s.inheritedExecutionRecord(wave, baseline, original, edge, r.InheritedFromCandidate, r.ReuseEvidence); err != nil {
					return err
				}
			}
		}
		rows[k] = r
	}
	merged := report
	merged.Records = nil
	for _, k := range slices.Sorted(maps.Keys(rows)) {
		merged.Records = append(merged.Records, rows[k])
	}
	merged.Binding.ActualCaseIDs = executionCaseIDs(merged.Records)
	if !result.Checkpoint {
		if err := w.ReconcileResults(c.Candidate, merged); err != nil {
			return validationReject(err)
		}
	}
	target.Execution = &merged
	target.Tool = tool
	target.Environment = environment
	return nil
}

func executionCaseIDs(records []qa.ExecutionRecord) []string {
	var ids []string
	for _, r := range records {
		ids = append(ids, r.CaseID)
	}
	slices.Sort(ids)
	return slices.Compact(ids)
}

func sameWaveCases(a, b *ValidationWave, mode qa.ReviewKind) bool {
	return a.Versions[mode] == b.Versions[mode] || a.Coverage.SameCases(b.Coverage, mode)
}

func (s *State) validateRepairEvidence(d DevelopmentEvidence, requireRuns bool) error {
	var manifests []qa.AcceptanceManifest
	for _, mode := range s.validationKinds() {
		if set := s.Validation.Sets[mode]; set != nil {
			manifest := set.Manifest
			manifest.Binding.ReviewKind = mode
			manifests = append(manifests, manifest)
		}
	}
	return ValidateRepairEvidence(manifests, d, requireRuns)
}

// ValidateRepairEvidence checks declared affected cases against the issued
// approved manifests. Supplied runs always belong to that exact declared set;
// requireRuns additionally requires complete self-run evidence for each case.
func ValidateRepairEvidence(manifests []qa.AcceptanceManifest, d DevelopmentEvidence, requireRuns bool) error {
	expected := map[string]qa.ReviewKind{}
	for _, manifest := range manifests {
		for _, c := range manifest.Cases {
			if _, exists := expected[c.CaseID]; exists {
				return validationError("repair needs unambiguous case IDs across selected modes")
			}
			expected[c.CaseID] = manifest.Binding.ReviewKind
		}
	}
	affected := map[string]bool{}
	for _, id := range d.AffectedCases {
		if affected[id] || expected[id] == "" {
			return validationError("repair affected case is duplicate or outside the approved set: " + id)
		}
		affected[id] = true
	}
	seen := map[string]bool{}
	for _, row := range d.CaseRuns {
		if !affected[row.CaseID] || expected[row.CaseID] != row.Mode || seen[row.CaseID] || row.Result != qa.ExecutedPass {
			return validationError("repair execution must uniquely match each affected mode/case and pass")
		}
		if err := qa.ValidateEvidence(row.CaseID, row.Procedure, row.Observation, row.Comparison); err != nil {
			return validationReject(err)
		}
		seen[row.CaseID] = true
	}
	if requireRuns && len(expected) > 0 && (len(affected) == 0 || len(seen) != len(affected)) {
		return validationError("pure P2 repair requires self-run evidence for every declared affected case")
	}
	return nil
}
