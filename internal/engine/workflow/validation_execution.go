package workflow

import (
	"fmt"
	"slices"
	"strings"

	"formal-gates/internal/engine/qa"
)

func requiredExecutionCases(wave *ValidationWave, target *ValidationTarget, expected []string) []string {
	if wave.Scope == qa.ScopeFull {
		return expected
	}
	return target.RequiredCases
}

func (s *State) executionScopePending() string {
	wave := s.currentValidationWave()
	if wave == nil || wave.Status != validationCollecting || wave.Scope != qa.ScopeAffected {
		return ""
	}
	var modes []string
	for _, key := range sortedTargetKeys(wave) {
		target := wave.Targets[key]
		if target.Kind == validationTargetQA && target.Status == validationPending && len(target.RequiredCases) == 0 {
			modes = append(modes, string(target.Mode))
		}
	}
	if len(modes) == 0 {
		return ""
	}
	return fmt.Sprintf("submit EXECUTION_SCOPE observation for wave %s, modes %s: host-selected nonempty approved cases including every prior FAIL, with reason", wave.ID, strings.Join(modes, ", "))
}

func (s *State) acceptExecutionScope(subject string, o *ValidationObservation) error {
	wave := s.currentValidationWave()
	if wave == nil || wave.ID != subject || wave.Status != validationCollecting || wave.Scope != qa.ScopeAffected || s.Validation.RequirementRevision != s.RequirementRevision() || wave.RouteDigest != s.validationRouteDigest(s.RouteConfirmed) || s.requirementChangePending() {
		return validationError("execution scope needs the current collecting AFFECTED wave")
	}
	var target *ValidationTarget
	for _, candidate := range wave.Targets {
		if candidate.Kind == validationTargetQA && candidate.Mode == o.Mode {
			target = candidate
			break
		}
	}
	if target == nil || target.Status != validationPending || len(target.RequiredCases) != 0 {
		return validationError("execution scope needs an undecided QA target")
	}
	_, whitelist, err := s.executionContract(o.Mode, wave)
	if err != nil {
		return err
	}
	ids, err := whitelist.AffectedCases(o.AffectedCases)
	if err != nil {
		return validationReject(err)
	}
	baseline, original := s.executionBaseline(wave, target.Mode)
	if _, err := s.executionInheritance(wave, baseline, original, whitelist, ids, o.Reason); err != nil {
		return err
	}
	target.RequiredCases, target.ScopeReason = ids, o.Reason
	s.routingReleasedCapacity = true
	return nil
}

func (s *State) settledQAExecution(wave *ValidationWave, mode qa.ReviewKind) *ValidationTarget {
	for _, target := range wave.Targets {
		result := s.Results[target.ResultAction].Validation
		if result != nil && result.Execution != nil && !result.Checkpoint && target.Mode == mode && target.Execution != nil && slices.Contains([]string{OutcomePass, OutcomeFail, validationDisposed}, target.Status) && target.Execution.Binding.Candidate == wave.Candidate {
			return target
		}
	}
	return nil
}

// executionBaseline selects the latest authoritative mode result. A checkpoint
// or transport error cannot replace it, and a later FAIL cannot inherit an older PASS.
func (s *State) executionBaseline(current *ValidationWave, mode qa.ReviewKind) (*ValidationWave, *ValidationTarget) {
	if current.Scope != qa.ScopeAffected {
		return nil, nil
	}
	index := slices.IndexFunc(s.Validation.Waves, func(w ValidationWave) bool { return w.ID == current.ID })
	return s.latestExecution(current, s.Validation.Waves[:index], mode)
}

// latestExecution finds the latest settled execution in the waves before current
// whose cases are those of current or their earlier revision.
func (s *State) latestExecution(current *ValidationWave, earlier []ValidationWave, mode qa.ReviewKind) (*ValidationWave, *ValidationTarget) {
	next := current
	for i := len(earlier) - 1; i >= 0; i-- {
		old := &earlier[i]
		revised := mode == qa.ReviewBlackbox && s.casesRevised(old, next)
		if !revised && !sameWaveCases(old, next, mode) {
			return nil, nil
		}
		if target := s.settledQAExecution(old, mode); target != nil {
			if old.Generation != current.Generation && !s.validationWorkCarryAuthorized(target.ResultAction, target.Task) {
				return nil, nil
			}
			return old, target
		}
		next = old
	}
	return nil, nil
}

// passedBefore reports that a case of the kind passed in the latest execution
// that a new wave follows.
func (s *State) passedBefore(current *ValidationWave, mode qa.ReviewKind) bool {
	_, latest := s.latestExecution(current, s.Validation.Waves, mode)
	if latest == nil {
		return false
	}
	return slices.ContainsFunc(latest.Execution.Records, func(row qa.ExecutionRecord) bool { return row.Result == qa.ExecutedPass })
}

func (s *State) executionReuseAllowed(current, baseline *ValidationWave, mode qa.ReviewKind, caseID string) bool {
	index := slices.IndexFunc(s.Validation.Waves, func(w ValidationWave) bool { return w.ID == current.ID })
	next := current
	for i := index - 1; i >= 0; i-- {
		old := &s.Validation.Waves[i]
		reopening := s.blackboxReopenRequest(next)
		if reopening != nil && mode == qa.ReviewBlackbox && slices.Contains(reopening.AffectedCases, caseID) {
			return false
		}
		revised := s.casesRevised(old, next)
		unchanged := sameWaveCases(old, next, mode)
		if revised {
			unchanged = sameWaveCase(old, next, mode, caseID)
		}
		if !unchanged {
			return false
		}
		requirementOnly := s.RequirementAssemblyReceipt(old, next) != ""
		if old.Candidate != next.Candidate && !requirementOnly {
			repairs, repairOnly := s.candidateRepairChanges(old, next)
			if !repairOnly || len(repairs) == 0 {
				return false
			}
			for _, work := range repairs {
				if slices.Contains(work.result.Validation.Development.AffectedCases, caseID) {
					return false
				}
			}
		}
		if old.ID == baseline.ID {
			return true
		}
		next = old
	}
	return false
}

// executionInheritance projects original PASS evidence for the complement of
// the fixed execution set. It is shared by host scope admission, input and results.
func (s *State) executionInheritance(wave, baseline *ValidationWave, original *ValidationTarget, whitelist qa.ApprovedWhitelist, required []string, reason string) ([]qa.ExecutionRecord, error) {
	var inherited []qa.ExecutionRecord
	for _, edge := range whitelist.Entries {
		if slices.Contains(required, edge.CaseID) {
			continue
		}
		row, err := s.inheritedExecutionRecord(wave, baseline, original, edge, "", reason)
		if err != nil {
			return nil, err
		}
		inherited = append(inherited, row)
	}
	return inherited, nil
}

func (s *State) inheritedExecutionRecord(wave, baseline *ValidationWave, original *ValidationTarget, edge qa.WhitelistEntry, origin, reason string) (qa.ExecutionRecord, error) {
	empty := qa.ExecutionRecord{}
	if baseline == nil {
		return empty, validationError("case has no prior authority and must execute: " + edge.CaseID)
	}
	latest := slices.IndexFunc(original.Execution.Records, func(row qa.ExecutionRecord) bool { return row.Matches(edge) })
	if latest < 0 || original.Execution.Records[latest].Result != qa.ExecutedPass {
		return empty, validationError("case lacks a latest authoritative PASS and must execute: " + edge.CaseID)
	}
	if origin == "" {
		origin = baseline.Candidate.Identity
		if inherited := original.Execution.Records[latest].InheritedFromCandidate; inherited != "" {
			origin = inherited
		}
	}
	index := slices.IndexFunc(s.Validation.Waves, func(w ValidationWave) bool { return w.ID == wave.ID })
	for i := index - 1; i >= 0; i-- {
		source := &s.Validation.Waves[i]
		if source.Candidate.Identity != origin {
			continue
		}
		if !s.executionReuseAllowed(wave, source, original.Mode, edge.CaseID) {
			break
		}
		for _, prior := range source.Targets {
			result := s.Results[prior.ResultAction].Validation
			if prior.Mode != original.Mode || prior.Execution == nil || result == nil || result.Execution == nil || result.Checkpoint || source.Generation != wave.Generation && !s.validationWorkCarryAuthorized(prior.ResultAction, prior.Task) {
				continue
			}
			for _, row := range prior.Execution.Records {
				if !row.Matches(edge) || row.Result != qa.ExecutedPass {
					continue
				}
				return row.Inherited(origin, reason), nil
			}
		}
	}
	return empty, validationError("case has no unaffected original PASS and must execute: " + edge.CaseID)
}

// unfinishedScope lists the cases that a narrowed wave ended without executing.
// They are undecided when the main agent had not chosen them yet.
func (s *State) unfinishedScope(wave *ValidationWave, mode qa.ReviewKind) (cases []string, decided bool) {
	if wave.Scope != qa.ScopeAffected || s.settledQAExecution(wave, mode) != nil {
		return nil, true
	}
	for _, target := range wave.Targets {
		if target.Kind == validationTargetQA && target.Mode == mode && executionPending(target.Status) {
			return target.RequiredCases, len(target.RequiredCases) != 0
		}
	}
	return nil, true
}

// fixReopenedExecutionScope narrows a wave whose cases alone were revised or
// judged: it executes the changed cases and those that the wave before it still
// owed.
func (s *State) fixReopenedExecutionScope(prior, wave *ValidationWave) {
	for _, target := range wave.Targets {
		if target.Kind != validationTargetQA || target.Status != validationPending {
			continue
		}
		_, whitelist, err := s.executionContract(target.Mode, wave)
		if err != nil {
			continue
		}
		owed, decided := s.unfinishedScope(prior, target.Mode)
		if !decided {
			continue
		}
		reason := "本次只处理了退回或重开的黑盒用例，这条用例没有改动"
		baseline, original := s.executionBaseline(wave, target.Mode)
		var inherited []qa.ExecutionRecord
		for _, edge := range whitelist.Entries {
			if slices.Contains(target.RequiredCases, edge.CaseID) {
				continue
			}
			row, err := s.inheritedExecutionRecord(wave, baseline, original, edge, "", reason)
			if err != nil || slices.Contains(owed, edge.CaseID) {
				target.RequiredCases = append(target.RequiredCases, edge.CaseID)
				continue
			}
			inherited = append(inherited, row)
		}
		slices.Sort(target.RequiredCases)
		target.ScopeReason = reason
		if len(target.RequiredCases) != 0 || len(inherited) == 0 {
			continue
		}
		carried := *original
		report := *original.Execution
		report.Binding.Candidate, report.Binding.Scope = wave.Candidate, wave.Scope
		report.Binding.ExpectedCaseIDs = whitelist.CaseIDs()
		report.Binding.ActualCaseIDs = slices.Clone(report.Binding.ExpectedCaseIDs)
		report.Records, report.NotExecuted = inherited, nil
		carried.Status, carried.Execution = OutcomePass, &report
		carried.RequiredCases, carried.ScopeReason = nil, reason
		wave.carryTarget(target, carried, whitelist)
	}
}

func (s *State) carryExecutionScope(target *ValidationTarget, previous, current *ValidationWave) {
	if target.Kind != validationTargetQA || current.Scope != qa.ScopeAffected || slices.Contains(s.requiredWorkTasks(), target.Task) {
		return
	}
	original, old := s.targetResponsibility(current, target)
	if original == current {
		for _, prior := range previous.Targets {
			if prior.Mode == target.Mode && prior.Kind == validationTargetQA {
				original, old = s.targetResponsibility(previous, prior)
				break
			}
		}
	}
	if original == current || original.Scope != current.Scope || original.Candidate != current.Candidate || !sameWaveCases(original, current, target.Mode) || original.Generation != current.Generation && !s.validationWorkCarryAuthorized(old.ResultAction, old.Task) {
		return
	}
	target.RequiredCases = slices.Clone(old.RequiredCases)
	target.ScopeReason = old.ScopeReason
}

// validationEvidenceComplete reconciles the frozen duties against approved
// case records and their original inheritance authority. Explicit dispositions
// remain dispositions; they do not supply execution PASS evidence.
func (s *State) validationEvidenceComplete(wave *ValidationWave) bool {
	if wave.Scope != qa.ScopeFull && wave.Scope != qa.ScopeAffected || !s.validationFindingsAdjudicated(wave) || len(s.validationObligationDetails(wave)) != 0 {
		return false
	}
	for _, target := range wave.Targets {
		switch target.Status {
		case validationDisposed, validationAuthorizedSkip:
			continue
		case OutcomePass, OutcomeFail:
		default:
			return false
		}
		if target.Kind == validationTargetCheck {
			continue
		}
		if target.Reuse == nil {
			result := s.Results[target.ResultAction]
			if result.Outcome != OutcomePass || result.Validation == nil || result.Validation.Checkpoint {
				return false
			}
		}
		if target.Kind != validationTargetQA {
			continue
		}
		contract, whitelist, err := s.executionContract(target.Mode, wave)
		if err != nil || target.Execution == nil || target.Execution.Binding.Scope != wave.Scope || whitelist.ReconcileResults(contract.Candidate, *target.Execution) != nil {
			return false
		}
		required := requiredExecutionCases(wave, target, target.Execution.Binding.ExpectedCaseIDs)
		if target.Status == OutcomePass && qa.ExecutionVerdict(target.Execution.Records) != qa.StatusPass {
			return false
		}
		baseline, original := s.executionBaseline(wave, target.Mode)
		for _, row := range target.Execution.Records {
			if row.Provenance != qa.ProvenanceExecuted && row.Provenance != qa.ProvenanceInherited || slices.Contains(required, row.CaseID) != (row.Provenance == qa.ProvenanceExecuted) {
				return false
			}
			if row.Provenance == qa.ProvenanceInherited {
				edge := qa.WhitelistEntry{ReviewKind: row.ReviewKind, SourceID: row.SourceID, PointID: row.PointID, CaseID: row.CaseID}
				if _, err := s.inheritedExecutionRecord(wave, baseline, original, edge, row.InheritedFromCandidate, row.ReuseEvidence); err != nil {
					return false
				}
			}
		}
	}
	return true
}
