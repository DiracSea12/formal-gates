package workflow

import (
	"encoding/json"
	"reflect"
	"slices"
	"strings"
	"testing"

	"formal-gates/internal/engine/qa"
	"formal-gates/internal/settings"
)

// adjudicationFixture holds a run in which review waves accept finding
// adjudications through the engine's own acceptance path.
type adjudicationFixture struct {
	t *testing.T
	s *State
}

func newAdjudicationFixture(t *testing.T) *adjudicationFixture {
	s := &State{Decisions: map[string]RecordedDecision{}, PendingAsks: map[string]PendingAsk{}, DispatchBindings: map[string]WorkBinding{}, Tasks: map[TaskKey]Task{}, Results: map[string]WorkerResult{}}
	s.Validation = &Validation{Problems: map[string]*ValidationProblem{}, Findings: map[string]*ValidationFinding{}}
	return &adjudicationFixture{t: t, s: s}
}

func (f *adjudicationFixture) gateWave(id, scope, identity string) *ValidationTarget {
	target := &ValidationTarget{Task: TaskKey{Node: "validation", Step: "gate", Scope: scope}, Kind: validationTargetGate, Gate: "quality", Status: OutcomeFail, ResultAction: id + "-quality"}
	f.s.Validation.Waves = append(f.s.Validation.Waves, ValidationWave{ID: id, Status: validationAdjudicating, Candidate: qa.ValidationCandidate{Identity: identity}, Targets: map[string]*ValidationTarget{target.Task.String(): target}})
	return target
}

func (f *adjudicationFixture) raise(id, wave string, target *ValidationTarget) {
	f.s.Validation.Findings[id] = &ValidationFinding{ID: id, WaveID: wave, Target: target.Task.String()}
}

func (f *adjudicationFixture) adjudicate(wave, finding, decision, problem, severity, reason string) error {
	item := FindingResolution{FindingID: finding, Decision: decision, ProblemID: problem, RootCause: "root", Severity: severity, Reason: reason}
	if f.s.Validation.Findings[finding].ExecutionFailure != nil {
		item.Severity = ""
	}
	item.Supersedes = len(f.s.Validation.Findings[finding].History)
	return (&Engine{}).adjudicateValidation(f.s, f.s.validationWave(wave), []FindingResolution{item}, 1)
}

func (f *adjudicationFixture) mustAdjudicate(wave, finding, decision, problem, severity, reason string) {
	f.t.Helper()
	if err := f.adjudicate(wave, finding, decision, problem, severity, reason); err != nil {
		f.t.Fatal(err)
	}
}

func (f *adjudicationFixture) obligations(wave string) []string {
	return f.s.validationObligations(f.s.validationWave(wave))
}

func TestProblemJudgedBelowRepairThresholdStaysSoOnLaterCandidates(t *testing.T) {
	t.Parallel()
	f := newAdjudicationFixture(t)
	f.raise("original", "first", f.gateWave("first", "first", "base"))
	f.raise("again", "second", f.gateWave("second", "second", "repaired"))
	problem := FindingProblemID(*f.s.Validation.Findings["original"])
	f.mustAdjudicate("first", "original", FindingNew, "", "P3", "minor")
	f.mustAdjudicate("second", "again", FindingSameAs, problem, "P1", "same root cause")
	if got := f.s.Validation.Findings["again"].History[0].Inherited; got != "notOwed" {
		t.Fatalf("inherited = %q, want notOwed", got)
	}
	if got := f.obligations("second"); len(got) != 0 {
		t.Fatalf("a repeat of a below-threshold problem owes %v", got)
	}
}

func TestDeferredGateProblemIsNotOwedAndItsRepeatsInheritIt(t *testing.T) {
	t.Parallel()
	f := newAdjudicationFixture(t)
	f.s.SelectedGates = []string{settings.BlackboxQAID}
	f.raise("original", "first", f.gateWave("first", "first", "base"))
	f.raise("again", "second", f.gateWave("second", "second", "repaired"))
	f.raise("other", "second", f.s.Validation.Waves[1].Targets["validation/gate/second"])
	problem := FindingProblemID(*f.s.Validation.Findings["original"])
	if f.s.ValidationNotGuaranteed() {
		t.Fatal("a run without exceptions is not guaranteed")
	}
	f.mustAdjudicate("first", "original", FindingDeferred, "", "P1", "not this time")
	if got := f.obligations("first"); len(got) != 0 {
		t.Fatalf("a deferred problem owes %v", got)
	}
	otherProblem := FindingProblemID(*f.s.Validation.Findings["other"])
	f.mustAdjudicate("second", "again", FindingSameAs, problem, "P1", "same root cause")
	f.mustAdjudicate("second", "other", FindingNew, "", "P1", "new root cause")
	if got := f.s.Validation.Findings["again"].History[0].Inherited; got != "deferred" {
		t.Fatalf("inherited = %q, want deferred", got)
	}
	if got, want := f.obligations("second"), []string{otherProblem}; !reflect.DeepEqual(got, want) {
		t.Fatalf("obligations = %v, want only the new problem %v", got, want)
	}
	if !f.s.ValidationNotGuaranteed() {
		t.Fatal("a deferred problem must make the delivery not guaranteed")
	}
}

func TestOnlyGateFindingsCanBeDeferred(t *testing.T) {
	t.Parallel()
	f := newAdjudicationFixture(t)
	qaTarget := &ValidationTarget{Task: TaskKey{Node: "validation", Step: "qa", Scope: "first"}, Kind: validationTargetQA, Status: OutcomeFail, ResultAction: "qa-run", Execution: &qa.ExecutionReport{Records: []qa.ExecutionRecord{{CaseID: "c1", Result: qa.ExecutedFail}}}}
	f.s.Validation.Waves = []ValidationWave{{ID: "first", Status: validationAdjudicating, Targets: map[string]*ValidationTarget{qaTarget.Task.String(): qaTarget}}}
	f.s.DispatchBindings["qa-run"] = WorkBinding{WaveID: "first", Task: qaTarget.Task}
	f.s.Validation.Findings["failure"] = &ValidationFinding{ID: "failure", WaveID: "first", Target: qaTarget.Task.String(), ExecutionFailure: &ExecutionFailure{ResultAction: "qa-run", Cases: []string{"c1"}}}
	if err := f.adjudicate("first", "failure", FindingDeferred, "", "", "not now"); err == nil {
		t.Fatal("an execution failure was deferred")
	}
}

// A failed case has no severity, yet its own new problem owes repair, which
// also accounts for the failed case.
func TestExecutionFailureOfANewProblemOwesItsRepair(t *testing.T) {
	t.Parallel()
	f := newAdjudicationFixture(t)
	qaTarget := &ValidationTarget{Task: TaskKey{Node: "validation", Step: "qa", Scope: "first"}, Kind: validationTargetQA, Status: OutcomeFail, ResultAction: "qa-run", Execution: &qa.ExecutionReport{Records: []qa.ExecutionRecord{{CaseID: "c1", Result: qa.ExecutedFail}}}}
	f.s.Validation.Waves = append(f.s.Validation.Waves, ValidationWave{ID: "first", Status: validationAdjudicating, Targets: map[string]*ValidationTarget{qaTarget.Task.String(): qaTarget}})
	f.s.DispatchBindings["qa-run"] = WorkBinding{WaveID: "first", Task: qaTarget.Task}
	f.s.Validation.Findings["failure"] = &ValidationFinding{ID: "failure", WaveID: "first", Target: qaTarget.Task.String(), ExecutionFailure: &ExecutionFailure{ResultAction: "qa-run", Cases: []string{"c1"}}}
	problem := FindingProblemID(*f.s.Validation.Findings["failure"])
	f.mustAdjudicate("first", "failure", FindingNew, "", "", "real failure")
	if got, want := f.obligations("first"), []string{problem}; !reflect.DeepEqual(got, want) {
		t.Fatalf("obligations = %v, want the repair of the new problem %v", got, want)
	}
}

// A failure is either the product's, which is repaired, or the case's, which is
// returned. A problem that was settled earlier cannot take it over.
func TestExecutionFailureCannotJoinASettledProblem(t *testing.T) {
	t.Parallel()
	f := newAdjudicationFixture(t)
	f.raise("original", "first", f.gateWave("first", "first", "base"))
	problem := FindingProblemID(*f.s.Validation.Findings["original"])
	f.mustAdjudicate("first", "original", FindingDeferred, "", "P1", "not this time")
	qaTarget := &ValidationTarget{Task: TaskKey{Node: "validation", Step: "qa", Scope: "second"}, Kind: validationTargetQA, Status: OutcomeFail, ResultAction: "qa-run", Execution: &qa.ExecutionReport{Records: []qa.ExecutionRecord{{CaseID: "c1", Result: qa.ExecutedFail}}}}
	f.s.Validation.Waves = append(f.s.Validation.Waves, ValidationWave{ID: "second", Status: validationAdjudicating, Targets: map[string]*ValidationTarget{qaTarget.Task.String(): qaTarget}})
	f.s.DispatchBindings["qa-run"] = WorkBinding{WaveID: "second", Task: qaTarget.Task}
	f.s.Validation.Findings["failure"] = &ValidationFinding{ID: "failure", WaveID: "second", Target: qaTarget.Task.String(), ExecutionFailure: &ExecutionFailure{ResultAction: "qa-run", Cases: []string{"c1"}}}
	if err := f.adjudicate("second", "failure", FindingSameAs, problem, "", "same root cause"); err == nil {
		t.Fatal("a failed case was settled by a problem left unrepaired")
	}
}

func TestWaivedGateProblemReleasesDependentBatchAfterReload(t *testing.T) {
	t.Parallel()
	f := newAdjudicationFixture(t)
	target := f.gateWave("first", "first", "base")
	f.raise("original", "first", target)
	f.s.Results[target.ResultAction] = WorkerResult{WorkerResultPayload: WorkerResultPayload{ActionID: target.ResultAction, Outcome: OutcomePass, Validation: &ValidationResult{Status: "FAIL"}}}
	problem := FindingProblemID(*f.s.Validation.Findings["original"])
	f.mustAdjudicate("first", "original", FindingNew, "", "P1", "real defect")
	wave := &f.s.Validation.Waves[0]
	if developmentGateTargetPassed(f.s, wave, target) {
		t.Fatal("an open P1 obligation released the dependent batch")
	}
	f.s.PendingAsks["waive"] = PendingAsk{Validation: &ValidationRequest{Kind: validationRequestValidationDetailDisposition, Binding: WorkBinding{WaveID: "first"}, Obligations: []string{problem}}}
	f.s.Decisions["waive"] = RecordedDecision{Choice: "waive", Validation: &ValidationDecision{Obligations: []string{problem}, Reason: "accepted risk"}}
	raw, err := json.Marshal(f.s)
	if err != nil {
		t.Fatal(err)
	}
	var reloaded State
	if err := json.Unmarshal(raw, &reloaded); err != nil {
		t.Fatal(err)
	}
	wave = &reloaded.Validation.Waves[0]
	if !developmentGateTargetPassed(&reloaded, wave, wave.Targets[target.Task.String()]) {
		t.Fatal("a waived gate problem kept the dependent batch blocked")
	}
}

func TestSameAsFreezesTheDispositionTheProblemHasWhenAccepted(t *testing.T) {
	t.Parallel()
	f := newAdjudicationFixture(t)
	f.raise("original", "first", f.gateWave("first", "first", "base"))
	f.raise("waived-repeat", "second", f.gateWave("second", "second", "repaired"))
	f.raise("resolved-repeat", "second", f.s.Validation.Waves[1].Targets["validation/gate/second"])
	f.raise("open-repeat", "third", f.gateWave("third", "third", "again"))
	problem := FindingProblemID(*f.s.Validation.Findings["original"])
	f.mustAdjudicate("first", "original", FindingNew, "", "P1", "real defect")
	f.mustAdjudicate("third", "open-repeat", FindingSameAs, problem, "P1", "repeat while open")
	f.s.PendingAsks["waive"] = PendingAsk{Validation: &ValidationRequest{Kind: validationRequestValidationDetailDisposition, Binding: WorkBinding{WaveID: "first"}, Obligations: []string{problem}}}
	f.s.Decisions["waive"] = RecordedDecision{Choice: "waive", Validation: &ValidationDecision{Reason: "accepted risk", Remedy: "DISMISS"}}
	f.mustAdjudicate("second", "waived-repeat", FindingSameAs, problem, "P1", "repeat after the waiver")
	delete(f.s.Decisions, "waive")
	f.s.Validation.Problems[problem].ResolvedWave = "first"
	f.mustAdjudicate("second", "resolved-repeat", FindingSameAs, problem, "P1", "repeat after the fix")
	for finding, want := range map[string]string{"open-repeat": "", "waived-repeat": "waived", "resolved-repeat": "resolved"} {
		if got := f.s.Validation.Findings[finding].History[0].Inherited; got != want {
			t.Fatalf("%s inherited %q, want %q", finding, got, want)
		}
	}
	if f.s.Validation.Findings["open-repeat"].History[0].noRepairDuty() {
		t.Fatal("a repeat of a problem still open owes nothing")
	}
}

func TestFirstAdjudicationNeedsTheShownDigestButCorrectionDoesNot(t *testing.T) {
	t.Parallel()
	e, s, judgment := adjudicationState(t)
	input := s.PendingAdjudication(e.cfg.Definition)
	observation, err := AssembleAdjudication(input, []FindingJudgment{judgment})
	if err != nil {
		t.Fatal(err)
	}
	payload := func(o ValidationObservation) *OperatorObservationPayload {
		return &OperatorObservationPayload{Subject: input.WaveID, Validation: &o}
	}
	unbound := observation
	unbound.InputDigest = ""
	if err := e.acceptValidationObservation(s, payload(unbound), 3); err == nil {
		t.Fatal("a first adjudication without the shown digest was accepted")
	}
	unjudged := *s.Validation.Findings["finding"]
	unjudged.ID = "unjudged"
	s.Validation.Findings["unjudged"] = &unjudged
	if err := e.acceptValidationObservation(s, &OperatorObservationPayload{Subject: input.WaveID, Validation: &ValidationObservation{Kind: "ADJUDICATE", InputDigest: s.PendingAdjudication(e.cfg.Definition).Digest, Findings: observation.Findings}}, 3); err == nil {
		t.Fatal("a first adjudication that leaves a pending finding unjudged was accepted")
	}
	delete(s.Validation.Findings, "unjudged")
	if err := e.acceptValidationObservation(s, payload(observation), 3); err != nil {
		t.Fatal(err)
	}
	correction := observation.Findings[0]
	correction.Supersedes, correction.ProblemID = 1, ""
	correction.Reason = "re-verified"
	if err := e.acceptValidationObservation(s, payload(ValidationObservation{Kind: "ADJUDICATE", Findings: []FindingResolution{correction}}), 4); err != nil {
		t.Fatalf("a correction of an accepted adjudication was rejected: %v", err)
	}
}

func TestSameAsSelectsTheShownCandidateNumberAmongMixedJudgments(t *testing.T) {
	t.Parallel()
	e, s, judgment := adjudicationState(t)
	base := s.Validation.Findings["finding"]
	for _, id := range []string{"a-dismissed", "b-deferred", "c-new", "d-repeat"} {
		copied := *base
		copied.ID = id
		s.Validation.Findings[id] = &copied
	}
	delete(s.Validation.Findings, "finding")
	input := s.PendingAdjudication(e.cfg.Definition)
	for i, f := range input.Findings {
		if f.Candidate != i+1 {
			t.Fatalf("finding %s is shown as candidate %d, want %d", f.Finding.ID, f.Candidate, i+1)
		}
	}
	judge := func(decision string, sameAs *int) FindingJudgment {
		j := judgment
		j.Decision, j.SameAs = decision, sameAs
		return j
	}
	number := func(n int) *int { return &n }
	judgments := []FindingJudgment{judge(FindingDismissed, nil), judge(FindingDeferred, nil), judge(FindingNew, nil), judge(FindingSameAs, number(3))}
	observation, err := AssembleAdjudication(input, judgments)
	if err != nil {
		t.Fatal(err)
	}
	for _, row := range observation.Findings {
		if row.FindingID == "d-repeat" && row.ProblemID != FindingProblemID(*s.Validation.Findings["c-new"]) {
			t.Fatalf("SAME_AS 3 joined %s, not the NEW finding shown as candidate 3", row.ProblemID)
		}
	}
	judgments[3].SameAs = number(1)
	if _, err := AssembleAdjudication(input, judgments); err == nil || !strings.Contains(err.Error(), "findings 第 4 项") {
		t.Fatal("SAME_AS selected a finding judged DISMISSED", err)
	}
	judgments[3].SameAs = number(2)
	if observation, err = AssembleAdjudication(input, judgments); err != nil {
		t.Fatal(err)
	}
	for _, row := range observation.Findings {
		if row.FindingID == "d-repeat" && row.ProblemID != FindingProblemID(*s.Validation.Findings["b-deferred"]) {
			t.Fatal("SAME_AS 2 did not join the finding shown as candidate 2")
		}
	}
}

func TestAdjudicationShowsOneExecutionReportForAllItsFailedCases(t *testing.T) {
	t.Parallel()
	e, s, _ := adjudicationState(t)
	wave := s.currentValidationWave()
	delete(s.Validation.Findings, "finding")
	// The second case failed twice with the same observation; each run is its
	// own record of the report.
	records := []qa.ExecutionRecord{{CaseID: "ok", Result: qa.ExecutedPass}, {CaseID: "first", Result: qa.ExecutedFail}, {CaseID: "second", Result: qa.ExecutedFail}, {CaseID: "second", Result: qa.ExecutedFail}}
	target := &ValidationTarget{Task: TaskKey{Node: "validation", Step: "qa", Scope: "blackbox"}, Kind: validationTargetQA, Status: OutcomeFail, ResultAction: "qa-run", Execution: &qa.ExecutionReport{Records: records}}
	wave.Targets[target.Task.String()] = target
	s.Results["qa-run"] = WorkerResult{WorkerResultPayload: WorkerResultPayload{ActionID: "qa-run", Outcome: OutcomePass, Validation: &ValidationResult{Status: "FAIL", Execution: &qa.ExecutionReport{Records: records}}}}
	s.DispatchBindings["qa-run"] = WorkBinding{WaveID: wave.ID, Task: target.Task}
	for _, id := range []string{"first", "second"} {
		s.Validation.Findings[id] = &ValidationFinding{ID: id, WaveID: wave.ID, Target: target.Task.String(), ExecutionFailure: &ExecutionFailure{ResultAction: "qa-run", Cases: []string{id}}}
	}
	input := s.PendingAdjudication(e.cfg.Definition)
	if len(input.Findings) != 2 {
		t.Fatal("failed cases are not issued as findings")
	}
	for i, want := range [][]int{{2}, {3, 4}} {
		if f := input.Findings[i]; f.Target.Execution != nil || !reflect.DeepEqual(f.FailedRecords, want) {
			t.Fatalf("finding %s does not point at each of its records in the report: %+v", f.Finding.ID, f)
		}
	}
	if got := input.Results["qa-run"].Validation.Execution.Records; len(got) != len(records) {
		t.Fatal("the original execution report is not shown once under Results")
	}
}

func TestDeferredFindingOfAReusedGateResultReleasesDependentBatch(t *testing.T) {
	t.Parallel()
	f := newAdjudicationFixture(t)
	original := f.gateWave("first", "first", "base")
	f.raise("original", "first", original)
	f.s.Results[original.ResultAction] = WorkerResult{WorkerResultPayload: WorkerResultPayload{ActionID: original.ResultAction, Outcome: OutcomePass, Validation: &ValidationResult{Status: "FAIL"}}}
	f.s.DispatchBindings[original.ResultAction] = WorkBinding{WaveID: "first", Task: original.Task}
	reused := *original
	f.s.Validation.Waves = append(f.s.Validation.Waves, ValidationWave{ID: "second", Status: validationAdjudicating, Candidate: qa.ValidationCandidate{Identity: "base"}, Targets: map[string]*ValidationTarget{reused.Task.String(): &reused}})
	f.mustAdjudicate("first", "original", FindingDeferred, "", "P1", "known limitation")
	wave := &f.s.Validation.Waves[1]
	if !developmentGateTargetPassed(f.s, wave, &reused) {
		t.Fatal("a deferred finding of the reused gate result kept the dependent batch blocked")
	}
}

// A receipt built from the child's own state carries its problems delivered
// without repair and the targets the user settled, never the child's own lack of
// a QA route; the master's summary keeps them across a reload. Each lost
// guarantee names what it concerns, who decided it and why. A suggestion left
// out is listed and costs no guarantee.
func TestSliceReceiptCarriesOnlyItsChildsRealExceptionsToTheMaster(t *testing.T) {
	t.Parallel()
	childReceipt := func(t *testing.T, exception string) SliceValidationReceipt {
		f := newAdjudicationFixture(t)
		f.s.SelectedGates = []string{"quality"}
		gate := f.gateWave("first", "first", "base")
		switch exception {
		case "none":
			gate.Status = OutcomePass
		case "skipped":
			gate.Status, gate.DispositionReason = validationAuthorizedSkip, "checked by hand"
		case "suggestion":
			f.raise("finding", "first", gate)
			f.mustAdjudicate("first", "finding", FindingDeferred, "", "P3", "later")
		case "deferred":
			f.raise("finding", "first", gate)
			f.mustAdjudicate("first", "finding", FindingDeferred, "", "P2", "later")
		case "complete check":
			gate.Status = OutcomePass
			check := &ValidationTarget{Task: TaskKey{Node: "validation", Step: "check", Scope: "first"}, Kind: validationTargetCheck, Status: OutcomeFail, ResultAction: "check-run"}
			f.s.Validation.Waves[0].Targets[check.Task.String()] = check
			failure := &ValidationFinding{ID: "failure", WaveID: "first", Target: check.Task.String(), ExecutionFailure: &ExecutionFailure{ResultAction: "check-run", Cases: []string{"npm test"}}}
			problem := FindingProblemID(*failure)
			failure.History = []FindingResolution{{FindingID: "failure", Decision: FindingDeferred, ProblemID: problem, RootCause: "old test", Reason: "failed before"}}
			f.s.Validation.Findings["failure"] = failure
			f.s.Validation.Problems[problem] = &ValidationProblem{ID: problem, FindingIDs: []string{"failure"}}
			if own := f.s.ValidationExceptions().Deferred; len(own) != 1 || own[0].Reason != "failed before" {
				t.Fatal("the child does not list its own old failure", own)
			}
		case "waived":
			f.raise("finding", "first", gate)
			problem := FindingProblemID(*f.s.Validation.Findings["finding"])
			f.mustAdjudicate("first", "finding", FindingNew, "", "P1", "root cause")
			f.s.PendingAsks["waive"] = PendingAsk{Validation: &ValidationRequest{Kind: validationRequestValidationDetailDisposition, Binding: WorkBinding{WaveID: "first"}, Obligations: []string{problem}}}
			f.s.Decisions["waive"] = RecordedDecision{Choice: "waive", Validation: &ValidationDecision{Obligations: []string{problem}, Reason: "accepted risk"}}
		}
		if !f.s.ValidationNotGuaranteed() {
			t.Fatal("a child run without a QA route reports its own delivery as guaranteed")
		}
		return f.s.sliceValidationReceipt(f.s.currentValidationWave())
	}
	topology := TopologyBinding{Decision: "split", Slices: []string{"left"}}
	reasons := map[string][]string{
		"none":       nil,
		"suggestion": nil,
		// The master judges the complete checks of its own candidate.
		"complete check": nil,
		"skipped":        {"「质量门：quality」", "用户决定不再要求", "checked by hand"},
		"deferred":       {"[P2]质量门：quality：", "root", "裁决时决定本次不修", "later"},
		"waived":         {"[P1]质量门：quality：", "root", "用户决定不修", "accepted risk"},
	}
	for exception, reason := range reasons {
		t.Run(exception, func(t *testing.T) {
			receipt := SliceTerminalReceipt{ChildRunID: "child", SliceID: "left", MasterRunID: "master", Topology: topology, Validation: childReceipt(t, exception)}
			master := &State{RunID: "master", SelectedGates: []string{settings.BlackboxQAID}, Topology: &topology, SliceChildren: map[string]string{"left": "child"}, SliceReceipts: map[string]SliceReceipt{"child": {Receipt: receipt}}, Validation: &Validation{Problems: map[string]*ValidationProblem{}, Findings: map[string]*ValidationFinding{}}, SliceResetAuthorities: map[string]ResetAuthority{}}
			body, err := json.Marshal(master)
			if err != nil {
				t.Fatal(err)
			}
			var reloaded State
			if err := json.Unmarshal(body, &reloaded); err != nil {
				t.Fatal(err)
			}
			for _, s := range []*State{master, &reloaded} {
				got := s.ValidationExceptions()
				if s.ValidationNotGuaranteed() != (reason != nil) || reason == nil && len(got.NotGuaranteed) != 0 || reason != nil && len(got.NotGuaranteed) != 1 {
					t.Fatalf("master guarantee with the child's %s exception: summary %q, answer %v", exception, got.NotGuaranteed, s.ValidationNotGuaranteed())
				}
				for _, fact := range reason {
					if !strings.Contains(got.NotGuaranteed[0], fact) {
						t.Fatalf("the reason of the child's %s exception lacks %q: %q", exception, fact, got.NotGuaranteed[0])
					}
				}
				deferred := len(got.Deferred) == 1 && got.Deferred[0].Reason == "later" && got.Deferred[0].Severity == map[string]string{"deferred": "P2", "suggestion": "P3"}[exception]
				waived := len(got.Waived) == 1 && got.Waived[0].Reason == "accepted risk" && got.Waived[0].Severity == "P1"
				if deferred != (exception == "deferred" || exception == "suggestion") || waived != (exception == "waived") || len(got.Deferred)+len(got.Waived) > 1 {
					t.Fatalf("master lists for the child's %s exception: %+v", exception, got)
				}
			}
		})
	}
}

func TestWaivedProblemCoversLaterGateRepeatsWhicheverFindingCreatedIt(t *testing.T) {
	t.Parallel()
	for _, creator := range []string{"qa-failure", "gate-review"} {
		t.Run(creator, func(t *testing.T) {
			f := newAdjudicationFixture(t)
			gate := f.gateWave("first", "first", "base")
			wave := &f.s.Validation.Waves[0]
			records := []qa.ExecutionRecord{{CaseID: "failed", Result: qa.ExecutedFail}}
			failedQA := &ValidationTarget{Task: TaskKey{Node: "validation", Step: "qa", Scope: "blackbox"}, Kind: validationTargetQA, Status: OutcomeFail, ResultAction: "qa-run", Execution: &qa.ExecutionReport{Records: records}}
			wave.Targets[failedQA.Task.String()] = failedQA
			f.s.DispatchBindings["qa-run"] = WorkBinding{WaveID: "first", Task: failedQA.Task}
			f.s.Validation.Findings["failure"] = &ValidationFinding{ID: "failure", WaveID: "first", Target: failedQA.Task.String(), ExecutionFailure: &ExecutionFailure{ResultAction: "qa-run", Cases: []string{"failed"}}}
			f.raise("review", "first", gate)
			first, second := "failure", "review"
			if creator == "gate-review" {
				first, second = second, first
			}
			problem := FindingProblemID(*f.s.Validation.Findings[first])
			f.mustAdjudicate("first", first, FindingNew, "", "P1", "root cause")
			f.mustAdjudicate("first", second, FindingSameAs, problem, "P1", "same root cause")
			f.s.PendingAsks["waive"] = PendingAsk{Validation: &ValidationRequest{Kind: validationRequestValidationDetailDisposition, Binding: WorkBinding{WaveID: "first"}, Obligations: []string{problem}}}
			f.s.Decisions["waive"] = RecordedDecision{Choice: "waive", Validation: &ValidationDecision{Obligations: []string{problem}, Reason: "accepted risk"}}
			later := f.gateWave("second", "second", "repaired")
			f.raise("repeat", "second", later)
			f.mustAdjudicate("second", "repeat", FindingSameAs, problem, "P1", "reported again on the new candidate")
			if got := f.obligations("second"); len(got) != 0 {
				t.Fatalf("a waived problem raised a gate repair obligation on the next candidate: %v", got)
			}
		})
	}
}

func TestAdjudicationShowsTheMergedReportOnceWhenTheResultHoldsOnlyTheRemainingRecords(t *testing.T) {
	t.Parallel()
	e, s, _ := adjudicationState(t)
	wave := s.currentValidationWave()
	delete(s.Validation.Findings, "finding")
	merged := []qa.ExecutionRecord{{CaseID: "ok", Result: qa.ExecutedPass}, {CaseID: "first", Result: qa.ExecutedFail}, {CaseID: "second", Result: qa.ExecutedFail}}
	target := &ValidationTarget{Task: TaskKey{Node: "validation", Step: "qa", Scope: "blackbox"}, Kind: validationTargetQA, Status: OutcomeFail, ResultAction: "qa-run", Execution: &qa.ExecutionReport{Records: merged}}
	wave.Targets[target.Task.String()] = target
	s.Results["qa-run"] = WorkerResult{WorkerResultPayload: WorkerResultPayload{ActionID: "qa-run", Outcome: OutcomePass, Validation: &ValidationResult{Status: "FAIL", Execution: &qa.ExecutionReport{Records: merged[2:]}}}}
	s.DispatchBindings["qa-run"] = WorkBinding{WaveID: wave.ID, Task: target.Task}
	for _, id := range []string{"first", "second"} {
		s.Validation.Findings[id] = &ValidationFinding{ID: id, WaveID: wave.ID, Target: target.Task.String(), ExecutionFailure: &ExecutionFailure{ResultAction: "qa-run", Cases: []string{id}}}
	}
	input := s.PendingAdjudication(e.cfg.Definition)
	for i, f := range input.Findings {
		if f.Target.Execution != nil || len(f.FailedRecords) != 1 || f.FailedRecords[0] != i+2 {
			t.Fatalf("finding %s repeats the merged report instead of pointing into it: %+v", f.Finding.ID, f)
		}
	}
	if report, shown := input.Reports["qa-run"]; !shown || len(report.Records) != 3 || len(input.Reports) != 1 {
		t.Fatalf("the merged report is not shown once: %+v", input.Reports)
	}
}

// A correction is accepted through the operator observation entry with its
// original record copied and changed. The engine derives what the corrected
// record inherits instead of taking the submitted value, and the delivery's
// exceptions follow each finding's current record only.
func TestCorrectedJudgmentInheritsOnlyWhatTheEngineDerivesAndExceptionsFollowCurrentRecords(t *testing.T) {
	t.Parallel()
	e, s, judgment := adjudicationState(t)
	repeat := *s.Validation.Findings["finding"]
	repeat.ID = "repeat"
	s.Validation.Findings["repeat"] = &repeat
	if s.ValidationNotGuaranteed() {
		t.Fatal("setup: the run is not guaranteed before any judgment")
	}
	deferred := judgment
	deferred.Decision, deferred.Reason = FindingDeferred, "known limitation for this release"
	input := s.PendingAdjudication(e.cfg.Definition)
	first := slices.IndexFunc(input.Findings, func(f ObservationFinding) bool { return f.Finding.ID == "finding" })
	joined := judgment
	joined.Decision, joined.SameAs = FindingSameAs, &input.Findings[first].Candidate
	judgments := []FindingJudgment{deferred, joined}
	if first == 1 {
		judgments = []FindingJudgment{joined, deferred}
	}
	if err := s.acceptAdjudication(e, input, judgments); err != nil {
		t.Fatal(err)
	}
	if got := s.Validation.Findings["repeat"].History[0].Inherited; got != "deferred" {
		t.Fatalf("setup: the joined finding inherited %q", got)
	}
	correct := func(id, decision string, revision uint64) {
		t.Helper()
		correction := s.Validation.Findings[id].History[0]
		correction.Decision, correction.ProblemID, correction.Supersedes = decision, "", 1
		correction.Reason = "re-verified as a separate defect"
		payload := &OperatorObservationPayload{Subject: input.WaveID, Validation: &ValidationObservation{Kind: "ADJUDICATE", Findings: []FindingResolution{correction}}}
		if err := e.acceptValidationObservation(s, payload, revision); err != nil {
			t.Fatal(err)
		}
	}
	correct("repeat", FindingNew, 4)
	current := s.Validation.Findings["repeat"].History[1]
	if current.Inherited != "" || current.noRepairDuty() || !slices.Contains(s.validationObligations(s.validationWave(input.WaveID)), current.ProblemID) {
		t.Fatalf("the corrected NEW record kept the submitted inheritance: %+v", current)
	}
	correct("finding", FindingNew, 5)
	exceptions := s.ValidationExceptions()
	if len(exceptions.Deferred) != 0 || len(exceptions.NotGuaranteed) != 0 || s.ValidationNotGuaranteed() {
		t.Fatalf("superseded deferral still excepts the delivery: %+v", exceptions)
	}
}

// The acceptance entry admits a first judgment only for the findings shown as
// awaiting judgment, each once and all of them, on the wave and digest they
// were shown with; a correction only for a judged finding of that wave and the
// history it supersedes, once. A refused adjudication records nothing.
func TestAdjudicationEntryAdmitsOnlyTheShownFindingsAndCurrentHistories(t *testing.T) {
	t.Parallel()
	e, s, judgment := adjudicationState(t)
	second := *s.Validation.Findings["finding"]
	second.ID = "second"
	s.Validation.Findings[second.ID] = &second
	input := s.PendingAdjudication(e.cfg.Definition)
	observation, err := AssembleAdjudication(input, []FindingJudgment{judgment, judgment})
	if err != nil {
		t.Fatal(err)
	}
	s.Validation.Waves = append([]ValidationWave{{ID: "earlier", Status: validationComplete, Candidate: input.Candidate}}, s.Validation.Waves...)
	other := *s.Validation.Findings["finding"]
	other.ID, other.WaveID = "other-wave", "earlier"
	other.History = []FindingResolution{observation.Findings[0]}
	s.Validation.Findings[other.ID] = &other
	accept := func(subject string, findings []FindingResolution, digest string, revision uint64) error {
		return e.acceptValidationObservation(s, &OperatorObservationPayload{Subject: subject, Validation: &ValidationObservation{Kind: "ADJUDICATE", InputDigest: digest, Findings: findings}}, revision)
	}
	unissued := observation.Findings[0]
	unissued.FindingID = other.ID
	for name, refused := range map[string]error{
		"another wave":      accept("earlier", observation.Findings, observation.InputDigest, 3),
		"another digest":    accept(input.WaveID, observation.Findings, "sha256:other", 3),
		"an unissued one":   accept(input.WaveID, []FindingResolution{unissued, observation.Findings[1]}, observation.InputDigest, 3),
		"only some of them": accept(input.WaveID, observation.Findings[:1], observation.InputDigest, 3),
		"one of them twice": accept(input.WaveID, []FindingResolution{observation.Findings[0], observation.Findings[0]}, observation.InputDigest, 3),
	} {
		if refused == nil {
			t.Fatalf("a first adjudication naming %s was accepted", name)
		}
	}
	if len(s.Validation.Findings["finding"].History)+len(s.Validation.Findings["second"].History) != 0 || len(s.Validation.Problems) != 0 {
		t.Fatal("a refused first adjudication recorded a judgment before it was refused")
	}
	if err := accept(input.WaveID, observation.Findings, observation.InputDigest, 3); err != nil {
		t.Fatal(err)
	}
	correction := s.Validation.Findings["finding"].History[0]
	correction.ProblemID, correction.Reason = "", "re-verified"
	stale, judgedAgain, foreign := correction, correction, correction
	stale.Supersedes = 2
	judgedAgain.Supersedes = 0
	foreign.FindingID, foreign.Supersedes = other.ID, 1
	correction.Supersedes = 1
	for name, refused := range map[string]error{
		"a stale history":         accept(input.WaveID, []FindingResolution{stale}, "", 4),
		"a judged finding anew":   accept(input.WaveID, []FindingResolution{judgedAgain}, "", 4),
		"a finding of other wave": accept(input.WaveID, []FindingResolution{foreign}, "", 4),
		"the same finding twice":  accept(input.WaveID, []FindingResolution{correction, correction}, "", 4),
	} {
		if refused == nil {
			t.Fatalf("a correction naming %s was accepted", name)
		}
	}
	if len(s.Validation.Findings["finding"].History) != 1 || len(other.History) != 1 {
		t.Fatal("a refused correction recorded a judgment before it was refused")
	}
	wave := s.validationWave(input.WaveID)
	wave.Status = validationCollecting
	if accept(input.WaveID, []FindingResolution{correction}, "", 4) == nil {
		t.Fatal("a correction on a wave still collecting its results was accepted")
	}
	wave.Status = validationAdjudicating
	if err := accept(input.WaveID, []FindingResolution{correction}, "", 4); err != nil || len(s.Validation.Findings["finding"].History) != 2 {
		t.Fatal("the correction of the current history was refused", err)
	}
}
