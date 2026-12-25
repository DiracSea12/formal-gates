package workflow

import (
	"maps"
	"slices"

	developmentplan "formal-gates/internal/engine/plan"
	"formal-gates/internal/engine/qa"
)

// addProjectCheckTarget makes the approved complete builds and tests a duty of
// a final candidate. The same candidate keeps the outcome it already has.
func (s *State) addProjectCheckTarget(w, prior *ValidationWave) {
	if len(s.projectChecks(w)) == 0 {
		return
	}
	target := &ValidationTarget{Task: TaskKey{Node: "validation", Step: "check.execute", Scope: w.ID}, Kind: validationTargetCheck, Status: validationPending}
	if prior != nil && prior.Candidate == w.Candidate && prior.Generation == w.Generation {
		for _, previous := range prior.Targets {
			if sameTarget(previous, target) {
				*target = *previous
			}
		}
	}
	w.Targets[target.Task.String()] = target
}

// projectCheckPlans lists the checks that the current wave still has to run on
// its final candidate, with the target that takes their results.
func (s *State) projectCheckPlans() (*ValidationTarget, NativeResource, []CheckParameters) {
	wave := s.currentValidationWave()
	if wave == nil || wave.Status != validationCollecting || s.requirementChangePending() {
		return nil, NativeResource{}, nil
	}
	for _, target := range wave.Targets {
		if target.Kind != validationTargetCheck || target.Status != validationPending {
			continue
		}
		workspace := s.checkResource(target.Task.String(), CandidateEvidence{Identity: wave.Candidate.Identity})
		binding := WorkBinding{Task: target.Task, WaveID: wave.ID, RequirementRevision: wave.RequirementRevision, Generation: wave.Generation, RouteScope: wave.RouteDigest, WorkspaceID: workspace.ID, Candidate: wave.Candidate.Identity}
		var plans []CheckParameters
		for _, check := range s.projectChecks(wave) {
			plans = append(plans, CheckParameters{Binding: binding, Check: check, SourceIdentity: wave.Candidate.Identity, SourceDigest: wave.Candidate.Digest, WorkspaceID: workspace.ID})
		}
		return target, workspace, plans
	}
	return nil, NativeResource{}, nil
}

// projectCheckFacts are the results of the checks of a final candidate, once all
// of them have one.
func (s *State) projectCheckFacts(plans []CheckParameters) ([]ExecutionOperationFact, bool) {
	if passed := s.unitsPassed(plans); passed != nil {
		return passed, true
	}
	var facts []ExecutionOperationFact
	for _, plan := range plans {
		fact, done := s.executionCheckReceipt(plan)
		if !done {
			return nil, false
		}
		facts = append(facts, fact)
	}
	return facts, len(facts) != 0
}

// unitsPassed are passes that units already have for every check on exactly the
// content of the final candidate. With one missing all checks run, because later
// ones use what earlier ones left in their copy.
func (s *State) unitsPassed(plans []CheckParameters) []ExecutionOperationFact {
	var passed []ExecutionOperationFact
	for _, plan := range plans {
		fact, found := s.unitPassed(plan)
		if !found {
			return nil
		}
		passed = append(passed, fact)
	}
	return passed
}

func (s *State) unitPassed(plan CheckParameters) (ExecutionOperationFact, bool) {
	for _, id := range slices.Sorted(maps.Keys(s.HostActionReceipts)) {
		receipt := s.HostActionReceipts[id]
		if !executedCheck(receipt) {
			continue
		}
		intent, current := s.currentCheckIntent(id)
		if !current || !developmentCheckIntent(intent) || adapterParam[string](intent, "sourceDigest") != plan.SourceDigest {
			continue
		}
		p, err := checkParameters(intent)
		if err != nil || !sameProjectCheck(p.Check, plan.Check) {
			continue
		}
		if fact, settled := s.settledCheckFact(intent, p, receipt); settled && fact.Evidence.Succeeded() {
			return fact, true
		}
	}
	return ExecutionOperationFact{}, false
}

// throughLastFailure are the checks from the first to the last failed one.
func throughLastFailure(records []qa.ExecutionRecord) []developmentplan.DevelopmentCheck {
	var checks, failed []developmentplan.DevelopmentCheck
	for _, record := range records {
		checks = append(checks, developmentplan.DevelopmentCheck{Command: record.CaseID})
		if record.Result == qa.ExecutedFail {
			failed = slices.Clone(checks)
		}
	}
	return failed
}

// checkAtStart is what a failed complete check returned at the start of the run.
func (s *State) checkAtStart(target *ValidationTarget, command string) *StartRun {
	records := target.Execution.Records
	runs, done := s.startRuns(throughLastFailure(records))
	if !done {
		return nil
	}
	return &runs[slices.IndexFunc(records, func(record qa.ExecutionRecord) bool { return record.CaseID == command })]
}

// failedBefore reports a failed complete check that also failed at the start of
// the run.
func (s *State) failedBefore(target *ValidationTarget, f *ValidationFinding) bool {
	if target.Kind != validationTargetCheck {
		return false
	}
	run := s.checkAtStart(target, f.ExecutionFailure.Cases[0])
	return run != nil && !run.Passed
}

// advanceProjectChecks runs the checks one at a time in their shared workspace.
// Every check gets a result, so the failures of a candidate are judged together,
// with what the same commands returned at the start of the run.
func (e *Engine) advanceProjectChecks(s *State, revision uint64) (bool, error) {
	target, workspace, plans := s.projectCheckPlans()
	if target == nil {
		return false, nil
	}
	facts, done := s.projectCheckFacts(plans)
	if !done {
		return e.runProjectChecks(s, workspace, plans, revision)
	}
	records := projectCheckRecords(plans, facts)
	if failed := throughLastFailure(records); len(failed) != 0 {
		if _, compared := s.startRuns(failed); !compared {
			return false, nil
		}
	}
	target.ResultAction = facts[len(facts)-1].ActionID
	target.Execution, target.Status = &qa.ExecutionReport{Records: records}, string(qa.ExecutionVerdict(records))
	s.recordExecutionFailures(s.currentValidationWave(), target)
	return true, nil
}

func (e *Engine) runProjectChecks(s *State, workspace NativeResource, plans []CheckParameters, revision uint64) (bool, error) {
	if workspace.Status != resourceReady {
		return e.ensureWorkspace(s, workspace, revision)
	}
	next := slices.IndexFunc(plans, func(plan CheckParameters) bool {
		_, done := s.executionCheckReceipt(plan)
		return !done
	})
	if s.latestNativeIntent("check:"+digestOfCanonical(plans[next])).ActionID != "" {
		return false, nil
	}
	return e.issueChecks(s, revision, plans[next:next+1])
}

// projectCheckRecords identify each check by its command, which is what a judge,
// a repairer and the user see.
func projectCheckRecords(plans []CheckParameters, facts []ExecutionOperationFact) []qa.ExecutionRecord {
	var records []qa.ExecutionRecord
	for index, fact := range facts {
		record := qa.ExecutionRecord{CaseID: plans[index].Check.Command, Result: qa.ExecutedPass, Provenance: qa.ProvenanceExecuted, Observation: fact.run()}
		if !fact.Evidence.Succeeded() {
			record.Result = qa.ExecutedFail
			record.Observation = fact.failure()
		}
		records = append(records, record)
	}
	return records
}
