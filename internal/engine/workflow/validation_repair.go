package workflow

import (
	"cmp"
	"slices"
	"strings"

	developmentplan "formal-gates/internal/engine/plan"
	"formal-gates/internal/engine/qa"
	"formal-gates/internal/requirement"
)

// repairWork selects one frozen obligation per Task. WorkDecisions replace
// identity; Results discharge the duty. Issued work retains its original wave;
// unissued work follows its latest projection.
type repairWork struct {
	wave            *ValidationWave
	task            TaskKey
	result          *WorkerResult
	plan            *developmentplan.GranularityReview
	batch           *developmentplan.DevelopmentBatch
	planAction      string
	verification    bool
	previous        *WorkerResult
	pureP2          bool
	businessRepairs int
}

func (s *State) repairWork() []repairWork {
	if s.Validation == nil || !s.FlowNodeEnabled("repair") {
		return nil
	}
	required := s.requiredWorkTasks()
	var work []repairWork
	for i := range s.Validation.Waves {
		w := &s.Validation.Waves[i]
		if w.Repair == nil {
			continue
		}
		for _, current := range s.repairMembers(w) {
			task := current.task
			binding, issued := s.repairIssue(task)
			if issued != 0 && binding.WaveID != w.ID {
				continue
			}
			current.result = s.developmentResultRecord(task)
			if current.result != nil && current.result.Validation.Binding.Generation != s.Validation.Generation && !s.validationWorkCarryAuthorized(current.result.ActionID, task) {
				current.result = nil
			}
			if current.result == nil {
				owed := slices.Contains(required, task) || s.validationRepairPending(w)
				if !owed || s.developmentEditResult(task) == nil && s.repairTaskFinished(task) {
					continue
				}
			}
			if prior := slices.IndexFunc(work, func(previous repairWork) bool { return previous.task == task }); prior >= 0 {
				work[prior] = current
			} else {
				work = append(work, current)
			}
		}
	}

	return work
}

// A terminal Task without a remaining attempt has no executable repair work.
// Its original result, if any, remains a separate completion fact.
func (s *State) repairTaskFinished(task TaskKey) bool {
	_, active := s.ActiveAttempts()[task]
	_, ended := s.EndedAttempts()[task]
	return s.TaskStatusOf(task) == TaskTerminal && !active && !ended
}

// waveProjections returns the wave and those before it that check the same
// candidate with the same cases. They share one repair plan. Whitebox tests are
// part of the candidate, so only the other cases can change without it.
func (s *State) waveProjections(w *ValidationWave) []ValidationWave {
	waves := s.Validation.Waves
	last := slices.IndexFunc(waves, func(wave ValidationWave) bool { return wave.ID == w.ID })
	first := last
	for first > 0 {
		prior, next := &waves[first-1], &waves[first]
		if prior.Candidate != w.Candidate || s.casesRevised(prior, next) || !sameWaveCases(prior, next, qa.ReviewMerge) {
			break
		}
		first--
	}
	return waves[first : last+1]
}

func (s *State) signedCandidateRepair(w *ValidationWave) *ValidationWave {
	projections := s.waveProjections(w)
	for i := range projections {
		original := &projections[i]
		if original.Repair != nil {
			binding, issued := s.repairIssue(original.Repair.Task)
			if issued != 0 && binding.WaveID == original.ID {
				return original
			}
		}
	}
	return nil
}

func (s *State) candidateRepairPending(w *ValidationWave) bool {
	for _, work := range s.repairWork() {
		if work.wave.Candidate == w.Candidate && work.result == nil {
			return true
		}
	}
	return false
}

func (s *State) repairInProgress(w *ValidationWave, next *repairWork) bool {
	if next != nil {
		return !s.repairRoundBlocked(next)
	}
	// After member delivery the wave still owns gates, integration and verification.
	return s.FlowNodeEnabled("repair") && s.validationRepairPending(w)
}

func (s *State) nextRepairWork() *repairWork {
	work := s.repairWork()
	// A signed in-flight duty keeps its input before queued replacement work.
	for _, w := range work {
		if w.result == nil {
			if _, ok := s.ActiveAttempts()[w.task]; ok {
				return &w
			}
			if a, ok := s.EndedAttempts()[w.task]; ok && a.AwaitingResult {
				return &w
			}
		}
	}
	for _, w := range work {
		if w.result == nil {
			return &w
		}
	}
	return nil
}
func (s *State) repairReady(w *repairWork) bool {
	if w == nil || !s.repairDependenciesReady(*w) {
		return false
	}
	if s.repairAwaitsAssembly(*w) {
		if s.DevelopmentSnapshot() == "" {
			return false
		}
		for _, member := range s.repairWork() {
			if s.repairAwaitsAssembly(member) {
				return member.task == w.task
			}
		}
	}
	return true
}

// repairAwaitsAssembly reports an undelivered repair that was ordered again. It
// starts from the content assembled after that order.
func (s *State) repairAwaitsAssembly(w repairWork) bool {
	return s.developmentEditResult(w.task) == nil && len(s.repairMembers(w.wave)) == 1 && s.requirementRevisionForTask(w.task) != ""
}

// RepairInput carries the original problem evidence, not only lookup IDs.
type RepairInput struct {
	RequiredPoints    []requirement.Point                `json:"requiredPoints,omitempty"`
	Result            *WorkerResult                      `json:"result,omitempty"`
	VerificationPaths []string                           `json:"verificationPaths,omitempty"`
	VerificationCases []string                           `json:"verificationCases,omitempty"`
	OriginTask        TaskKey                            `json:"originTask"`
	FinalCandidate    *qa.ValidationCandidate            `json:"finalCandidate,omitempty"`
	MemberResults     []WorkerResult                     `json:"memberResults,omitempty"`
	Plan              *developmentplan.GranularityReview `json:"plan,omitempty"`
	Route             developmentplan.RouteDecision      `json:"route"`
	Obligation        ValidationRepair                   `json:"obligation"`
	Findings          []RepairFinding                    `json:"findings"`
	Problems          []ValidationProblem                `json:"problems"`
	ExecutionFailures []RepairExecutionFailure           `json:"executionFailures,omitempty"`
}

// RepairFinding is a finding shown to a repair as evidence, with the
// disposition that decides whether this repair owes it: "repair" for a problem
// its obligation holds; otherwise its record's own disposition (dismissed,
// deferred, or the one it inherited), or "waived", "resolved" or "notOwed".
type RepairFinding struct {
	ValidationFinding
	Disposition string `json:"disposition"`
}

// RepairExecutionFailure expands the reference from the immutable source target.
type RepairExecutionFailure struct {
	FindingID string               `json:"findingId"`
	Binding   WorkBinding          `json:"binding"`
	Records   []qa.ExecutionRecord `json:"records"`
}

// executionFailureReport is the execution report of the source target a
// finding's failure reference names, or nil when it names none.
func (s *State) executionFailureReport(f *ValidationFinding) *qa.ExecutionReport {
	ref := f.ExecutionFailure
	if ref == nil {
		return nil
	}
	wave := s.validationWave(f.WaveID)
	if wave == nil {
		return nil
	}
	target := wave.Targets[f.Target]
	if target == nil || target.ResultAction != ref.ResultAction {
		return nil
	}
	return target.Execution
}

// failedRecords indexes each execution report's failed records by case once
// per projection, as 1-based positions in report order.
type failedRecords map[*qa.ExecutionReport]map[string][]int

// of is the finding's failed records in the report its reference names, as
// positions in that report.
func (p failedRecords) of(s *State, f *ValidationFinding) (*qa.ExecutionReport, []int) {
	report := s.executionFailureReport(f)
	if report == nil {
		return nil, nil
	}
	cases, indexed := p[report]
	if !indexed {
		cases = map[string][]int{}
		for i, row := range report.Records {
			if row.Result == qa.ExecutedFail {
				cases[row.CaseID] = append(cases[row.CaseID], i+1)
			}
		}
		p[report] = cases
	}
	var positions []int
	for _, id := range f.ExecutionFailure.Cases {
		positions = append(positions, cases[id]...)
	}
	return report, positions
}

// failureEvidence states how a failed case differs from its criteria, and what
// the case or complete check ran and returned.
func (s *State) failureEvidence(f *ValidationFinding) (comparisons []string, run string) {
	failure := f.ExecutionFailure
	report, positions := failedRecords{}.of(s, f)
	for _, position := range positions {
		row := report.Records[position-1]
		if failure.Place == "" {
			return nil, row.Observation
		}
		if row.CaseID == failure.Cases[0] && !slices.Contains(comparisons, row.Comparison) {
			comparisons = append(comparisons, row.Comparison)
		}
	}
	var runs []string
	for _, fact := range s.caseRuns(s.DispatchBindings[failure.ResultAction], failure.Cases[0]) {
		runs = append(runs, fact.failure())
	}
	return comparisons, strings.Join(runs, "\n")
}

func (s *State) repairInput(task TaskKey) *RepairInput {
	for _, work := range s.repairWork() {
		if work.task == task {
			return s.repairWorkInput(work)
		}
	}
	return nil
}

func (s *State) repairWorkInput(w repairWork) *RepairInput {
	task := w.task
	input := &RepairInput{OriginTask: w.wave.Repair.Task, Plan: w.plan, Route: s.repairRoute(), Obligation: ValidationRepair{Task: task, Problems: slices.Clone(w.wave.Repair.Problems), PureP2: w.wave.Repair.PureP2 || w.pureP2}}

	if result := s.developmentEditResult(task); result != nil && s.developmentUnfinished(*result) {
		input.Result = result
	}
	failures := failedRecords{}
	_, cutoff := s.repairIssue(w.wave.Repair.Task)
	if w.previous != nil {
		_, cutoff = s.repairIssue(task)
	}
	for _, id := range w.wave.Repair.Problems {
		problem := ValidationProblem{ID: id}
		for _, f := range s.Validation.Findings {
			a, ok := findingResolutionAt(f, cutoff)
			if ok && a.ProblemID == id {
				problem.FindingIDs = append(problem.FindingIDs, f.ID)
			}
		}
		slices.Sort(problem.FindingIDs)
		input.Problems = append(input.Problems, problem)
	}
	for _, f := range s.Validation.Findings {
		a, ok := findingResolutionAt(f, cutoff)
		if !ok || !slices.Contains(w.wave.Repair.Problems, a.ProblemID) && s.validationFindingTarget(w.wave, f) == nil {
			continue
		}
		copy := *f
		copy.History = nil
		for _, resolution := range f.History {
			if cutoff == 0 || resolution.AcceptedRevision <= cutoff {
				copy.History = append(copy.History, resolution)
			}
		}
		input.Findings = append(input.Findings, RepairFinding{ValidationFinding: copy, Disposition: s.repairFindingDisposition(w.wave, f, a)})
		if f.ExecutionFailure != nil && slices.Contains(w.wave.Repair.Problems, a.ProblemID) {
			failure := RepairExecutionFailure{FindingID: f.ID, Binding: s.DispatchBindings[f.ExecutionFailure.ResultAction]}
			report, positions := failures.of(s, f)
			for _, position := range positions {
				failure.Records = append(failure.Records, report.Records[position-1])
			}
			input.ExecutionFailures = append(input.ExecutionFailures, failure)
		}
	}
	slices.SortFunc(input.Problems, func(a, b ValidationProblem) int { return cmp.Compare(a.ID, b.ID) })
	slices.SortFunc(input.Findings, func(a, b RepairFinding) int { return cmp.Compare(a.ID, b.ID) })
	slices.SortFunc(input.ExecutionFailures, func(a, b RepairExecutionFailure) int { return cmp.Compare(a.FindingID, b.FindingID) })
	input.RequiredPoints = s.repairRequirementPoints(input)
	return input
}

func (s *State) repairFindingDisposition(w *ValidationWave, f *ValidationFinding, a FindingResolution) string {
	switch {
	case a.Decision == FindingDismissed:
		return "dismissed"
	case a.Decision == FindingDeferred:
		return "deferred"
	case a.Inherited != "":
		return a.Inherited
	case slices.Contains(w.Repair.Problems, a.ProblemID):
		return "repair"
	case s.validationObligationWaived(w, s.validationFindingTarget(w, f), a.ProblemID):
		return "waived"
	case s.validationProblemResolved(a.ProblemID):
		return "resolved"
	}
	return "notOwed"
}

func (s *State) repairExtraAuthorized(work *repairWork) bool {
	if work.wave.ExtraAuthorized && work.businessRepairs == 0 {
		return true
	}
	for request, decision := range s.Decisions {
		ask := s.PendingAsks[request].Validation
		if ask != nil && ask.Kind == validationRepair && ask.Binding.Task == work.task && decision.Choice == "approve" {
			return true
		}
	}
	return false
}

func (s *State) retireRepairWork(work repairWork, reason string) error {
	for action, binding := range s.DispatchBindings {
		if binding.Task == work.task && s.liveDispatch(action) {
			s.retireAction(action, "", reason)
		}
	}
	s.releaseAttempt(work.task, true)
	for id, ask := range s.PendingAsks {
		if ask.Validation != nil && ask.Validation.Binding.Task == work.task && !ask.Resolved {
			ask.Resolved = true
			s.PendingAsks[id] = ask
		}
	}
	return s.terminalizeTask(work.task)
}

// candidateRepairChanges uses the frozen candidate inputs. A changed Batch or
// unexplained removal cannot acquire repair-only inheritance or P2 treatment.
func (s *State) candidateRepairChanges(prior, current *ValidationWave) ([]repairWork, bool) {
	var old []TaskKey
	if prior != nil {
		old = prior.SourceTasks
	}
	var added []TaskKey
	for _, task := range current.SourceTasks {
		if !slices.Contains(old, task) {
			added = append(added, task)
		}
	}
	if len(added) == 0 {
		return nil, false
	}
	allRepairs := prior == nil || s.sameDeliveries(prior.Candidate.Identity, current.Candidate.Identity)
	var repairs []repairWork
	work := s.repairWork()
	for _, task := range added {
		found := false
		for _, r := range work {
			if r.task == task && r.result != nil {
				repairs = append(repairs, r)
				found = true
				break
			}
		}
		allRepairs = allRepairs && found
	}
	for _, removed := range old {
		if slices.Contains(current.SourceTasks, removed) {
			continue
		}
		replaced := false
		for _, task := range added {
			if s.sourceValidationTask(task) == s.sourceValidationTask(removed) {
				replaced = true
				break
			}
		}
		allRepairs = allRepairs && replaced
	}
	return repairs, allRepairs
}
