package workflow

import (
	"slices"

	"formal-gates/internal/engine/definition"
	"formal-gates/internal/engine/qa"
)

// repairIssue freezes a logical repair's wave and adjudication input at its
// first actual issue. Retries and explicitly replaced attempts retain it.
func (s *State) repairIssue(task TaskKey) (WorkBinding, uint64) {
	task = s.sourceValidationTask(task)
	var binding WorkBinding
	var first uint64
	for id, b := range s.DispatchBindings {
		if s.sourceValidationTask(b.Task) == task {
			if r := s.DispatchIssueRevisions[id]; r != 0 && (first == 0 || r < first) {
				binding = b
				first = r
			}
		}
	}
	return binding, first
}

func findingResolutionAt(f *ValidationFinding, revision uint64) (FindingResolution, bool) {
	for i := len(f.History) - 1; i >= 0; i-- {
		a := f.History[i]
		if revision == 0 || a.AcceptedRevision <= revision {
			return a, true
		}
	}
	return FindingResolution{}, false
}

// validationFindingResponsibility includes corrections deferred from a signed
// repair only after that repair is present in the actual candidate sources.
func (s *State) validationFindingResponsibility(w *ValidationWave, f *ValidationFinding) *ValidationTarget {
	if target := s.validationFindingTarget(w, f); target != nil {
		return target
	}
	if w == nil {
		return nil
	}
	a, ok := findingResolutionAt(f, 0)
	if !ok {
		return nil
	}
	for _, work := range s.repairWork() {
		if work.result == nil || !slices.Contains(w.SourceTasks, work.task) || slices.Contains(work.wave.Repair.Problems, a.ProblemID) {
			continue
		}
		old := s.validationFindingTarget(work.wave, f)
		if old == nil {
			continue
		}
		for _, target := range w.Targets {
			if sameTarget(target, old) {
				return target
			}
		}
	}
	return nil
}

// resolveValidationProblems records completion on the problem itself. The
// referenced wave owns the actual candidate and immutable source/result facts.
func (s *State) resolveValidationProblems(wave *ValidationWave, cd *definition.CompiledDefinition) bool {
	if wave == nil || wave.Status == validationInvalidated {
		return false
	}
	changed := false
	complete := func(id string) {
		if p := s.Validation.Problems[id]; p != nil && p.ResolvedWave == "" {
			p.ResolvedWave = wave.ID
			changed = true
		}
	}
	work := s.repairWork()
	for _, repair := range work {
		if repair.result != nil && slices.Contains(wave.SourceTasks, repair.task) && repair.wave.Repair.PureP2 && s.repairSourcesComplete(wave, repair.wave, cd) {
			for _, id := range s.repairCompletedProblems(repair) {
				if s.repairProblemValidationComplete(wave, repair, id, true) {
					complete(id)
				}
			}
		}
	}
	if !s.validationFindingsAdjudicated(wave) {
		return changed
	}
	for _, target := range wave.Targets {
		if target.Status == OutcomePass {
			continue
		}
		if target.Status != OutcomeFail || target.Kind == validationTargetQA {
			return changed
		}
		found := false
		for _, f := range s.Validation.Findings {
			if s.validationFindingTarget(wave, f) != target {
				continue
			}
			found = true
			a, ok := findingResolutionAt(f, 0)
			if !ok || !a.noRepairDuty() && !s.validationProblemResolved(a.ProblemID) && (f.ExecutionFailure != nil || a.Severity == "P0" || a.Severity == "P1") {
				return changed
			}
		}
		if !found {
			return changed
		}
	}
	for _, repair := range work {
		if repair.result == nil || !slices.Contains(wave.SourceTasks, repair.task) || !s.repairSourcesComplete(wave, repair.wave, cd) {
			continue
		}
		for _, id := range s.repairCompletedProblems(repair) {
			if s.repairProblemValidationComplete(wave, repair, id, false) {
				complete(id)
			}
		}
	}
	return changed
}

func (s *State) validationProblemResolved(id string) bool {
	p := s.Validation.Problems[id]
	return p != nil && p.ResolvedWave != ""
}

type validationObligation struct {
	id          string
	target      *ValidationTarget
	pureP2      bool
	failedCases []string
}

// validationObligationDetails is the common current repair/disposition query.
// A failed report without a confirmed problem is owed by the case it was
// returned to.
func (s *State) validationObligationDetails(w *ValidationWave) []validationObligation {
	if w == nil {
		return nil
	}
	var obligations []validationObligation
	coveredCases := map[string]map[string]bool{}
	for _, f := range s.Validation.Findings {
		target := s.validationFindingResponsibility(w, f)
		if target == nil || target.Status == validationDisposed || target.Status == validationAuthorizedSkip {
			continue
		}
		a, ok := findingResolutionAt(f, 0)
		if !ok {
			continue
		}
		waived := s.validationObligationWaived(w, target, a.ProblemID)
		open := repairableValidationFinding(target, f, a) && !s.validationProblemResolved(a.ProblemID)
		if open && !waived {
			obligations = append(obligations, validationObligation{id: a.ProblemID, target: target, pureP2: target.Kind == validationTargetGate && a.Severity == "P2"})
		}
		// Only this execution's own judgment can account for its failure. A cause
		// the user left unrepaired, a case judged to stay unverified and a failure
		// judged to be there before the delivery do.
		failure := f.ExecutionFailure
		if failure == nil || failure.ResultAction != target.ResultAction {
			continue
		}
		leftByUser := waived || a.Inherited == "waived"
		if !open && !leftByUser && a.Decision != FindingDeferred && !s.returnSettled(target, f, a) {
			continue
		}
		covered := coveredCases[target.Task.String()]
		if covered == nil {
			covered = map[string]bool{}
			coveredCases[target.Task.String()] = covered
		}
		for _, id := range failure.Cases {
			covered[id] = true
		}
	}
	for _, key := range sortedTargetKeys(w) {
		target := w.Targets[key]
		if target.Execution == nil || target.Status != OutcomeFail {
			continue
		}
		id := target.Task.String()
		var failed []string
		for _, row := range target.Execution.Records {
			if row.Result == qa.ExecutedFail && !coveredCases[id][row.CaseID] && !slices.Contains(failed, row.CaseID) {
				failed = append(failed, row.CaseID)
			}
		}
		if len(failed) > 0 {
			obligations = append(obligations, validationObligation{id: id, target: target, failedCases: failed})
		}
	}
	return obligations
}

func (s *State) repairSourcesComplete(wave, original *ValidationWave, cd *definition.CompiledDefinition) bool {
	if !s.repairCompleted(original, cd) {
		return false
	}
	for _, member := range s.repairMembers(original) {
		if !slices.Contains(wave.SourceTasks, member.task) {
			return false
		}
	}
	return true
}

// Completion covers the signed input of each actual correction source. The
// issue cutoff excludes later adjudications on the same original finding.
func (s *State) repairProblemCoverage(work repairWork) []FindingResolution {
	var covered []FindingResolution
	_, cutoff := s.repairIssue(work.wave.Repair.Task)
	for _, finding := range s.Validation.Findings {
		resolution, known := findingResolutionAt(finding, cutoff)
		if cutoff != 0 && known && slices.Contains(work.wave.Repair.Problems, resolution.ProblemID) && s.validationFindingTarget(work.wave, finding) != nil {
			covered = append(covered, resolution)
		}
	}
	executions := s.repairExecutions(work.wave)
	for _, execution := range executions {
		if execution.previous == nil || execution.batch == nil || s.developmentResultRecord(execution.task) == nil {
			continue
		}
		_, cutoff := s.repairIssue(execution.task)
		if cutoff == 0 {
			continue
		}
		index := slices.IndexFunc(executions, func(source repairWork) bool { return source.task == execution.previous.Validation.Binding.Task })
		if index < 0 {
			continue
		}
		source := executions[index]
		for _, gate := range s.repairGates(source) {
			_, target := s.memberGateTarget(source, gate)
			if target == nil {
				continue
			}
			for _, finding := range s.Validation.Findings {
				if finding.WaveID != work.wave.ID || finding.Target != target.Task.String() {
					continue
				}
				resolution, known := findingResolutionAt(finding, cutoff)
				if known && repairableValidationFinding(target, finding, resolution) {
					covered = append(covered, resolution)
				}
			}
		}
	}
	return covered
}

func (s *State) repairCompletedProblems(work repairWork) []string {
	problems := slices.Clone(work.wave.Repair.Problems)
	for _, covered := range s.repairProblemCoverage(work) {
		if !slices.Contains(problems, covered.ProblemID) {
			problems = append(problems, covered.ProblemID)
		}
	}
	return problems
}

func (s *State) repairProblemValidationComplete(wave *ValidationWave, work repairWork, id string, carry bool) bool {
	covered := s.repairProblemCoverage(work)
	for _, finding := range s.Validation.Findings {
		resolution, known := findingResolutionAt(finding, 0)
		if !known || resolution.ProblemID != id {
			continue
		}
		target := s.validationFindingResponsibility(wave, finding)
		if target == nil {
			continue
		}
		if !slices.ContainsFunc(covered, func(original FindingResolution) bool {
			return original.FindingID == finding.ID && original.AcceptedRevision == resolution.AcceptedRevision && original.ProblemID == id
		}) {
			return false
		}
		if !carry && !s.validationTargetPassed(wave, target) {
			return false
		}
	}
	return true
}
