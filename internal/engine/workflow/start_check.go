package workflow

import (
	developmentplan "formal-gates/internal/engine/plan"
)

// StartRun is what a failed check's command returned on the content the run
// started from. It shows whether the failure was there before the delivery.
type StartRun struct {
	Passed bool   `json:"passed"`
	Run    string `json:"run"`
}

// startCheckPlans are the commands run in order in one copy of the content the
// run started from. Equal commands share that copy and its results for the whole
// run. There are no plans until the copy is prepared.
func (s *State) startCheckPlans(checks []developmentplan.DevelopmentCheck) (NativeResource, []CheckParameters) {
	var commands []string
	for _, check := range checks {
		commands = append(commands, check.Command)
	}
	workspace := s.checkResource("start:"+digestOfCanonical(commands), CandidateEvidence{Identity: s.BaseSnapshot})
	prepared := s.workspacePreparations(workspace.ID)
	if len(prepared) == 0 {
		return workspace, nil
	}
	var plans []CheckParameters
	for _, command := range commands {
		plans = append(plans, CheckParameters{AtStart: true, Check: developmentplan.DevelopmentCheck{Command: command}, SourceIdentity: s.BaseSnapshot, SourceDigest: prepared[0].evidence.Digest, WorkspaceID: workspace.ID})
	}
	return workspace, plans
}

// owedStartChecks lists the commands whose results at the start of the run a
// judgment waits for: those of a unit up to its failed check, and those of the
// final candidate up to its last failed one.
func (s *State) owedStartChecks() [][]developmentplan.DevelopmentCheck {
	var owed [][]developmentplan.DevelopmentCheck
	for _, r := range s.developmentAwaitingRuling() {
		if fact, failed := s.failedCheck(r); failed {
			owed = append(owed, s.checksThrough(r, fact))
		}
	}
	_, _, plans := s.projectCheckPlans()
	if facts, done := s.projectCheckFacts(plans); done {
		if failed := throughLastFailure(projectCheckRecords(plans, facts)); len(failed) != 0 {
			owed = append(owed, failed)
		}
	}
	return owed
}

// nextStartCheck is the first owed command without a result, and its copy.
func (s *State) nextStartCheck() (workspace NativeResource, next *CheckParameters, owed bool) {
	for _, checks := range s.owedStartChecks() {
		workspace, plans := s.startCheckPlans(checks)
		if len(plans) == 0 {
			return workspace, nil, true
		}
		for _, plan := range plans {
			if _, done := s.executionCheckReceipt(plan); !done {
				return workspace, &plan, true
			}
		}
	}
	return NativeResource{}, nil, false
}

// startRuns are the results of the commands at the start of the run, once all
// of them have one.
func (s *State) startRuns(checks []developmentplan.DevelopmentCheck) ([]StartRun, bool) {
	_, plans := s.startCheckPlans(checks)
	var runs []StartRun
	for _, plan := range plans {
		fact, done := s.executionCheckReceipt(plan)
		if !done {
			return nil, false
		}
		run := StartRun{Passed: fact.Evidence.Succeeded(), Run: fact.run()}
		if !run.Passed {
			run.Run = fact.failure()
		}
		runs = append(runs, run)
	}
	return runs, len(runs) == len(checks)
}

// startCheckOwed reports a planned command of an owed comparison.
func (s *State) startCheckOwed(p CheckParameters) bool {
	for _, checks := range s.owedStartChecks() {
		if _, plans := s.startCheckPlans(checks); containsCheck(plans, p) {
			return true
		}
	}
	return false
}

// startWorkspaceOwed reports the copy of an owed comparison.
func (s *State) startWorkspaceOwed(id string) bool {
	for _, checks := range s.owedStartChecks() {
		if workspace, _ := s.startCheckPlans(checks); workspace.ID == id {
			return true
		}
	}
	return false
}

func (e *Engine) advanceStartChecks(s *State, revision uint64) (bool, error) {
	workspace, next, owed := s.nextStartCheck()
	if !owed {
		return false, nil
	}
	if next == nil {
		return e.ensureWorkspace(s, workspace, revision)
	}
	if s.latestNativeIntent("check:"+digestOfCanonical(*next)).ActionID != "" {
		return false, nil
	}
	return e.issueChecks(s, revision, []CheckParameters{*next})
}
