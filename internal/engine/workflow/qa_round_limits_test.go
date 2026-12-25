package workflow

import (
	"slices"
	"strings"
	"testing"

	"formal-gates/internal/engine/qa"
	"formal-gates/internal/engine/review"
)

// caseReviewState has a case set whose latest reviews all rejected the case that
// covers both points.
func caseReviewState(t *testing.T, failures int) (*State, *CaseSet) {
	t.Helper()
	s, _, _ := qaOperationState(t)
	set := s.Validation.Sets[qa.ReviewBlackbox]
	set.Status, set.LimitHistory = validationDraft, []review.LimitInterval{{Value: 3, Revision: 1}}
	s.Results, s.DispatchIssueRevisions, s.Decisions = map[string]WorkerResult{}, map[string]uint64{}, map[string]RecordedDecision{}
	for index := range failures {
		reviewed := s.Validation.Waves[0].Reviews[0]
		reviewed.SetStatus = qa.StatusFail
		reviewed.CaseDecisions = []qa.ReviewDecision{{ID: "case", Status: qa.StatusFail, Reason: "round " + string(rune('1'+index))}, {ID: "complement", Status: qa.StatusPass}}
		set.ReviewHistory = append(set.ReviewHistory, qa.CaseReviewEvidence{Manifest: set.Manifest, Review: reviewed})
		action := "review-" + string(rune('1'+index))
		s.DispatchIssueRevisions[action] = uint64(index + 1)
		s.Results[action] = WorkerResult{WorkerResultPayload: WorkerResultPayload{ActionID: action, Validation: &ValidationResult{Review: &reviewed}}, Digest: "digest of " + action}
	}
	return s, set
}

func reviseRequirement(s *State, impact RequirementImpact) {
	s.RequirementRevisions = append(s.RequirementRevisions, ConfirmedRevision{Revision: "revised", Impact: &impact})
}

// rejectWithItsStep records another review of the case, given its conclusion, that
// rejects the shared step it uses.
func rejectWithItsStep(s *State, set *CaseSet, status qa.DecisionStatus) {
	reviewed := s.Validation.Waves[0].Reviews[0]
	reviewed.SetStatus = qa.StatusFail
	reviewed.CaseDecisions = []qa.ReviewDecision{{ID: "case", Status: status, Reason: "the preparation fails"}, {ID: "complement", Status: qa.StatusPass}}
	reviewed.SharedStepDecisions = []qa.ReviewDecision{{ID: "setup", Status: qa.StatusFail, Reason: "the command does not start"}}
	set.ReviewHistory = append(set.ReviewHistory, qa.CaseReviewEvidence{Manifest: set.Manifest, Review: reviewed})
}

// ruleCase records a judgment of the rejected case in its latest review.
func ruleCase(set *CaseSet, decision string, revision uint64) {
	last := &set.ReviewHistory[len(set.ReviewHistory)-1]
	last.Rulings = append(last.Rulings, qa.CaseRuling{Group: qa.ReviewCase, ID: "case", Decision: decision, Reason: "judged", Revision: revision})
}

// The rejections of one place count while their text stands and no judgment has
// settled them; revising the cases does not take one back.
func TestConsecutiveRejectionsOfOnePlace(t *testing.T) {
	for name, test := range map[string]struct {
		change func(*State, *CaseSet)
		want   int
	}{
		"rejected three times": {func(*State, *CaseSet) {}, 3},
		"cases revised": {func(_ *State, set *CaseSet) {
			set.Manifest.Cases = slices.Clone(set.Manifest.Cases)
			set.Manifest.Cases[0].Steps, set.Status = "revised", validationReview
		}, 3},
		"another point reworded": {func(s *State, _ *CaseSet) {
			reviseRequirement(s, RequirementImpact{RewordedPoints: []string{"unrelated"}})
		}, 3},
		"point reworded": {func(s *State, _ *CaseSet) {
			reviseRequirement(s, RequirementImpact{RewordedPoints: []string{"other"}})
		}, 0},
		"passed since": {func(s *State, set *CaseSet) {
			set.ReviewHistory = append(set.ReviewHistory, qa.CaseReviewEvidence{Manifest: set.Manifest, Review: s.Validation.Waves[0].Reviews[0]})
		}, 0},
		"another place rejected instead": {func(s *State, set *CaseSet) {
			passed := s.Validation.Waves[0].Reviews[0]
			passed.PointDecisions = slices.Clone(passed.PointDecisions)
			passed.PointDecisions[0].Status = qa.StatusFail
			set.ReviewHistory = append(set.ReviewHistory, qa.CaseReviewEvidence{Manifest: set.Manifest, Review: passed})
		}, 0},
		"rejected with its step":        {func(s *State, set *CaseSet) { rejectWithItsStep(s, set, qa.StatusFail) }, 3},
		"passed with its step rejected": {func(s *State, set *CaseSet) { rejectWithItsStep(s, set, qa.StatusPass) }, 3},
		"rejected again with its step left unverified": {func(s *State, set *CaseSet) {
			rejectWithItsStep(s, set, qa.StatusFail)
			set.ReviewHistory[3].Review.SharedStepDecisions[0].Waived = true
		}, 4},
		"judged unfounded":       {func(_ *State, set *CaseSet) { ruleCase(set, FindingDismissed, 9) }, 0},
		"judged to be rewritten": {func(_ *State, set *CaseSet) { ruleCase(set, FindingNew, 9) }, 3},
	} {
		t.Run(name, func(t *testing.T) {
			s, set := caseReviewState(t, 3)
			test.change(s, set)
			if got := len(s.rejectedReviews(qa.ReviewBlackbox, qa.ReviewCase, "case")); got != test.want {
				t.Fatalf("%d failures count, want %d", got, test.want)
			}
		})
	}
}

// A case that the execution returns is rejected whatever was concluded of it
// before, and keeps counting although each redesign was approved, whether it
// could not run or was judged a fault of the case. The last judgment cannot pass
// over a failed run.
func TestCaseReturnedByItsExecutionOverturnsItsApproval(t *testing.T) {
	for name, ruling := range map[string]string{"cannot run": "", "judged a fault of the case": "the case expects the wrong total"} {
		t.Run(name, func(t *testing.T) { returnedCaseCountsUntilTheLimit(t, ruling) })
	}
}

func returnedCaseCountsUntilTheLimit(t *testing.T, ruling string) {
	s, set := caseReviewState(t, 1)
	set.LimitHistory[0].Value = 2
	ruleCase(set, FindingDismissed, 9)
	unrunnable := ExecutionOperationFact{
		Parameters: CheckParameters{QA: &QACheckParameters{Source: qa.ReviewPlace(qa.ReviewCase, "case"), GoTestRef: "app_test.go::TestInput"}},
		Evidence:   CheckEvidence{Invocation: "go test -run TestInput", ExitCode: 1, StdoutText: strings.Repeat("progress\n", 1000), StderrText: "no such file"},
	}
	for round := 1; round <= 2; round++ {
		returned := caseReturns{}
		returned.add(qa.ReviewBlackbox, unrunnable.Parameters.QA.Source, caseReturn{reason: unrunnable.executionProblem(), run: unrunnable.failure(), ruling: ruling})
		s.returnCases(returned, uint64(round))
		for _, position := range s.casePositions(qa.ReviewBlackbox) {
			if open := position.Standing == CaseOpen; open != (position.ID == "case") {
				t.Fatal("not exactly the case that could not run is open", round, position)
			}
		}
		last := set.ReviewHistory[len(set.ReviewHistory)-1].Review
		if row, _ := last.Decision(qa.ReviewCase, "case"); !strings.Contains(row.Reason, "app_test.go::TestInput") || !strings.Contains(row.Trial, "no such file") || len(row.Trial) > 2000 || !strings.Contains(row.Trial, "省略 8000 字节") {
			t.Fatal("the failed run is not shown at a limited length", row)
		}
		if exchange := qa.Exchange(set.ReviewHistory, qa.ReviewCase, "case"); ruling != "" && (exchange[len(exchange)-1].Ruling == nil || exchange[len(exchange)-1].Ruling.Reason != ruling) {
			t.Fatal("the designer does not see why the case was returned", exchange)
		}
		disputes := s.caseDisputes(qa.ReviewBlackbox)
		if len(disputes) != round-1 {
			t.Fatal("the failed runs are not counted", round, len(disputes))
		}
		if round == 2 {
			if slices.Contains(disputes[0].Decisions, FindingDismissed) || !slices.Contains(disputes[0].Decisions, FindingDeferred) {
				t.Fatal("a run that did not happen may be passed over", disputes[0].Decisions)
			}
			return
		}
		set.ReviewHistory = append(set.ReviewHistory, qa.CaseReviewEvidence{Manifest: set.Manifest, Review: s.Validation.Waves[0].Reviews[0]})
	}
}

// A review and an execution that reject a shared step conclude nothing on the case
// that uses it: only the step goes back, and an earlier judgment of the case holds.
func TestRejectedSharedStepLeavesItsCaseUndecided(t *testing.T) {
	review := func(s *State, set *CaseSet) { rejectWithItsStep(s, set, qa.StatusFail) }
	execution := func(s *State, set *CaseSet) {
		set.ReviewHistory = append(set.ReviewHistory, qa.CaseReviewEvidence{Manifest: set.Manifest, Review: s.Validation.Waves[0].Reviews[0]})
		returned := caseReturns{}
		for group, id := range map[qa.ReviewGroup]string{qa.ReviewCase: "case", qa.ReviewSharedStep: "setup"} {
			returned.add(qa.ReviewBlackbox, qa.ReviewPlace(group, id), caseReturn{reason: "no command was written", run: "nothing ran"})
		}
		s.returnCases(returned, 10)
	}
	for name, test := range map[string]struct {
		ruling string
		reject func(*State, *CaseSet)
		want   CaseStanding
	}{
		"review of a rewritten case":          {FindingNew, review, CasePending},
		"execution of a rewritten case":       {FindingNew, execution, CasePending},
		"execution of a case judged reliable": {FindingDismissed, execution, CaseCarried},
	} {
		t.Run(name, func(t *testing.T) {
			s, set := caseReviewState(t, 3)
			ruleCase(set, test.ruling, 9)
			test.reject(s, set)
			for _, position := range s.casePositions(qa.ReviewBlackbox) {
				if position.ID == "case" && position.Standing != test.want || position.ID == "setup" && position.Standing != CaseOpen {
					t.Errorf("%s %s is %s", position.Group, position.ID, position.Standing)
				}
			}
			if disputes := s.caseDisputes(qa.ReviewBlackbox); len(disputes) != 0 {
				t.Error("a judgment is asked for", disputes)
			}
		})
	}
}

// Every place of a case set stands in exactly one way, and each kind of change
// ends only the conclusions that rest on it.
func TestCasePositionsFollowWhatTheirConclusionsRestOn(t *testing.T) {
	edited := func(set *CaseSet) *qa.AcceptanceManifest {
		set.Manifest.Cases, set.Manifest.Edges = slices.Clone(set.Manifest.Cases), slices.Clone(set.Manifest.Edges)
		return &set.Manifest
	}
	for name, test := range map[string]struct {
		change func(*State, *CaseSet)
		want   map[string]CaseStanding
	}{
		"rejected": {func(*State, *CaseSet) {}, map[string]CaseStanding{"case": CaseOpen}},
		"submitted again without a change": {func(_ *State, set *CaseSet) { set.Status = validationReview },
			map[string]CaseStanding{"case": CasePending}},
		"another case revised": {func(_ *State, set *CaseSet) { edited(set).Cases[1].Steps, set.Status = "revised", validationReview },
			map[string]CaseStanding{"case": CasePending, "complement": CasePending, "point": CasePending, "source": CasePending}},
		"one mapping removed": {func(_ *State, set *CaseSet) {
			m := edited(set)
			m.Edges, set.Status = m.Edges[:2], validationReview
		}, map[string]CaseStanding{"case": CasePending, "complement": CasePending, "point": CasePending, "source": CasePending}},
		"point reworded": {func(s *State, _ *CaseSet) {
			reviseRequirement(s, RequirementImpact{RewordedPoints: []string{"other"}})
		}, map[string]CaseStanding{"case": CasePending}},
		"point changed": {func(s *State, _ *CaseSet) {
			reviseRequirement(s, RequirementImpact{RewordedPoints: []string{"other"}, ChangedPoints: []string{"other"}})
		}, map[string]CaseStanding{"case": CasePending, "other": CasePending, "source": CasePending, "setup": CasePending}},
		"judged unfounded": {func(_ *State, set *CaseSet) { ruleCase(set, FindingDismissed, 9) },
			map[string]CaseStanding{}},
		"judged to be rewritten": {func(_ *State, set *CaseSet) { ruleCase(set, FindingNew, 9) },
			map[string]CaseStanding{"case": CaseOpen}},
		"left unverified": {func(_ *State, set *CaseSet) { ruleCase(set, FindingDeferred, 9) },
			map[string]CaseStanding{"case": CaseWaived}},
		"left unverified, then reworded": {func(s *State, set *CaseSet) {
			ruleCase(set, FindingDeferred, 9)
			reviseRequirement(s, RequirementImpact{RewordedPoints: []string{"other"}})
			set.Status = validationReview
		}, map[string]CaseStanding{"case": CaseWaived}},
		"left unverified, then changed": {func(s *State, set *CaseSet) {
			ruleCase(set, FindingDeferred, 9)
			reviseRequirement(s, RequirementImpact{ChangedPoints: []string{"point"}})
			set.Status = validationReview
		}, map[string]CaseStanding{"case": CasePending, "complement": CasePending, "point": CasePending, "source": CasePending, "setup": CasePending}},
	} {
		t.Run(name, func(t *testing.T) {
			s, set := caseReviewState(t, 3)
			test.change(s, set)
			for _, position := range s.casePositions(qa.ReviewBlackbox) {
				want := test.want[position.ID]
				if want == "" {
					want = CaseCarried
				}
				if position.Standing != want {
					t.Errorf("%s %s is %s, want %s", position.Group, position.ID, position.Standing, want)
				}
			}
		})
	}
}

// A failure returned to a shared step is accounted for once every case that uses
// the step was judged to stay unverified.
func TestReturnedSharedStepIsSettledWithItsCases(t *testing.T) {
	target := &ValidationTarget{Kind: validationTargetQA, Mode: qa.ReviewBlackbox}
	finding := &ValidationFinding{ExecutionFailure: &ExecutionFailure{Place: qa.ReviewPlace(qa.ReviewSharedStep, "setup")}}
	for decision, want := range map[string]bool{FindingDeferred: true, FindingDismissed: false, FindingNew: false} {
		s, set := caseReviewState(t, 3)
		ruleCase(set, decision, 9)
		if got := s.returnSettled(target, finding, FindingResolution{Decision: FindingDismissed}); got != want {
			t.Errorf("the step is settled: %t after %s, want %t", got, decision, want)
		}
	}
}
