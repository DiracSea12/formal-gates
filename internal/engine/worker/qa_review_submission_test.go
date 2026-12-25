package worker

import (
	"encoding/json"
	"fmt"
	"regexp"
	"slices"
	"strings"
	"testing"

	"formal-gates/internal/engine/definition"
	"formal-gates/internal/engine/qa"
	"formal-gates/internal/engine/workflow"
	"formal-gates/internal/requirement"
)

func numberedReviewInput() workflow.WorkerInput {
	input := semanticInput()
	input.Handler = definition.HandlerQAReview
	input.Validation.Manifest.Cases = nil
	input.Validation.CarriedReview = &qa.ReviewResult{}
	for i := 1; i <= 11; i++ {
		id := fmt.Sprintf("case-%d", i)
		input.Validation.Manifest.Cases = append(input.Validation.Manifest.Cases, qa.AcceptanceCase{CaseID: id})
		if i != 9 && i != 10 {
			carryDecision(input, qa.ReviewCase, id, "original approved evidence")
		}
	}
	return input
}

func carryDecision(input workflow.WorkerInput, group qa.ReviewGroup, id, reason string) {
	rows := input.Validation.CarriedReview.Decisions(group)
	*rows = append(*rows, qa.ReviewDecision{ID: id, Status: qa.StatusPass, Reason: reason, Inherited: true})
}

func numberedReviewBody(cases string) []byte {
	const pass = `{"entry":%d,"status":"PASS","reason":"original coverage"}`
	const shared = `{"entry":1,"status":"PASS","reason":"original coverage"}`
	both := fmt.Sprintf(pass+","+pass, 1, 2)
	return []byte(fmt.Sprintf(`{"sourceDecisions":[%s],"pointDecisions":[%s],"sharedStepDecisions":[%s],"caseDecisions":[%s]}`, both, both, shared, cases))
}

func reviewOfTwoCases() (workflow.WorkerInput, CaseReview) {
	input := numberedReviewInput()
	input.RequirementDocument.Content = "Read a supplied input. Report invalid input and do not write output when validation fails."
	m := &input.Validation.Manifest
	m.SharedSteps[0].Procedure = "Write invalid input to bad.txt"
	m.SharedSteps[0].Operations = []qa.Operation{{Kind: qa.OperationArgv, Argv: []string{"fixture", "bad.txt"}}}
	m.Cases[8] = qa.AcceptanceCase{
		CaseID: "case-9", SharedSteps: []string{"setup"}, PublicEntry: "read", Preconditions: "bad.txt is invalid",
		Steps: "Copy bad.txt, run read and check for output", Oracle: "Invalid input diagnostic and no output file",
	}
	m.Cases[9] = qa.AcceptanceCase{CaseID: "case-10", PublicEntry: "read", Preconditions: "valid input", Steps: "Run read on valid input", Oracle: "Print the exact text"}
	return input, CaseReview{
		SourceDecisions: []Decision{{Entry: 1, Status: qa.StatusPass, Reason: "Invalid input rejected"}, {Entry: 2, Status: qa.StatusPass, Reason: "Valid input displayed"}},
		PointDecisions:  []Decision{{Entry: 1, Status: qa.StatusPass, Reason: "Rejection and output checked"}, {Entry: 2, Status: qa.StatusPass, Reason: "Exact text compared"}},
		CaseDecisions: []Decision{
			{Entry: 9, Status: qa.StatusPass, Reason: "Both rejection and absent output are required"},
			{Entry: 10, Status: qa.StatusPass, Reason: "The public read command suffices"},
		},
		SharedStepDecisions: []Decision{{Entry: 1, Status: qa.StatusPass, Reason: "One invalid fixture covers rejection"}},
	}
}

// An approval states what it detects and may add a suggestion, which only a case
// or a shared step can take up.
func TestCaseReviewApprovalMayCarryASuggestion(t *testing.T) {
	input, answer := reviewOfTwoCases()
	answer.CaseDecisions[0].SuggestedChange = "Drop the second read of output.txt"
	answer.SharedStepDecisions[0].SuggestedChange = "Write the file once"
	review := decodeSemantic(t, input, answer).Validation.Review
	if review.Verdict() != qa.StatusPass || review.CaseDecisions[8] != (qa.ReviewDecision{ID: "case-9", Status: qa.StatusPass, Reason: "Both rejection and absent output are required", SuggestedChange: "Drop the second read of output.txt"}) ||
		review.SharedStepDecisions[0].SuggestedChange != "Write the file once" || !review.CaseDecisions[7].Inherited {
		t.Fatal("the approval lost its reason, its suggestion or an inherited decision", review)
	}
	if findings := review.Findings(); len(findings) != 2 {
		t.Fatal("the suggestions do not reach the designer", findings)
	}
	answer.SourceDecisions[0].SuggestedChange = "Add an empty input"
	requireReviewFault(t, input, answer, "sourceDecisions 第 1 项（原编号 1）", "suggestedChange")
}

func trialFact(t *testing.T, caseID string, operation TrialOperation) LocationFact {
	t.Helper()
	content, err := json.Marshal(Trial{Case: caseID, Operations: []TrialOperation{operation}})
	if err != nil {
		t.Fatal(err)
	}
	return LocationFact{Kind: TrialFact, Content: content}
}

// trialOf is a run of the case's own command that ended with the given code.
func trialOf(t *testing.T, caseID string, code int) LocationFact {
	t.Helper()
	return trialFact(t, caseID, TrialOperation{JobResult: JobResult{ExitCode: code}})
}

// writtenTrial is a run of a command that the reviewer wrote for the case.
func writtenTrial(t *testing.T, caseID string, code int, changed ...string) LocationFact {
	t.Helper()
	return trialFact(t, caseID, TrialOperation{Argv: []string{"python", "-"}, JobResult: JobResult{ExitCode: code}, ChangedSources: changed})
}

type trialConclusion struct {
	name     string
	decision Decision
	fact     LocationFact
	want     string
}

// checkTrialConclusion puts one decision in the review and expects the refusal,
// or the conclusion that holds the run it names.
func checkTrialConclusion(t *testing.T, input workflow.WorkerInput, answer CaseReview, group qa.ReviewGroup, index int, test trialConclusion) {
	t.Helper()
	_, decisions := answer.decisions(group)
	original := decisions[index]
	decisions[index] = test.decision
	raw, err := json.Marshal(answer)
	decisions[index] = original
	if err != nil {
		t.Fatal(err)
	}
	facts := []LocationFact{test.fact}
	event, err := DecodeResultWithFacts(input, "review", raw, "original", nil, facts)
	submitted := submissionError(input, raw, nil, facts)
	if test.want != "" {
		if err == nil || submitted == nil || !strings.Contains(err.Error(), test.want) || !strings.Contains(submitted.Error(), test.want) {
			t.Errorf("%s: %v, %v, want %q", test.name, err, submitted, test.want)
		}
		return
	}
	if err != nil || submitted != nil {
		t.Errorf("%s: %v, %v", test.name, err, submitted)
		return
	}
	proof := ""
	if test.decision.Status == qa.StatusFail && test.decision.Trial != 0 {
		proof = string(test.fact.Content)
	}
	id := input.Validation.Manifest.ReviewIDs(group)[test.decision.Entry-1]
	if conclusion, _ := event.Result.Validation.Review.Decision(group, id); conclusion.Status != test.decision.Status || conclusion.Trial != proof {
		t.Errorf("%s: the conclusion is %+v, want the run %q", test.name, conclusion, proof)
	}
}

const (
	untriedCase   = "先用 trial 试跑，再判通过"
	unknownTrial  = "trial 须填本次试跑返回的编号，并且试跑的是这一项的用例"
	unprovenTrial = "trial 所指的试跑证明不了这条意见"
)

// A case that carries commands or an exact test is approved only after this
// review ran them. A failed run of its own shows that it cannot run, and a
// command of the reviewer shows only an error that the test lets through. An
// approval stands the same whether or not it names a run.
func TestCaseReviewConclusionsNeedTheirTrial(t *testing.T) {
	for name, attach := range map[string]func(*qa.AcceptanceManifest){
		"commands": func(m *qa.AcceptanceManifest) {
			m.Cases[8].Operations = []qa.Operation{{Kind: qa.OperationArgv, Argv: []string{"read", "input.txt"}}}
		},
		"exact test": func(m *qa.AcceptanceManifest) {
			m.Cases[8].TestRef, m.Binding.ReviewKind = "read_test.go::TestInvalid", qa.ReviewWhitebox
		},
	} {
		t.Run(name, func(t *testing.T) {
			input, answer := reviewWithFailure()
			attach(&input.Validation.Manifest)
			rejected := answer.CaseDecisions[0]
			rejected.Basis, rejected.Evidence, rejected.Trial = "Report invalid input", "The installed reader has no such option", 1
			approved := Decision{Entry: 9, Status: qa.StatusPass, Reason: "The diagnostic is compared"}
			cited, unknown, read := approved, approved, rejected
			cited.Trial, unknown.Trial, read.Trial = 1, 7, 0
			beyond := rejected
			beyond.Trial = 2
			for _, test := range []trialConclusion{
				{"approved without a run", approved, LocationFact{}, untriedCase},
				{"approved after a run of another case", approved, trialOf(t, "case-10", 0), untriedCase},
				{"approved after a run of another command", approved, writtenTrial(t, "case-9", 0), untriedCase},
				{"approved after its test missed an error", cited, writtenTrial(t, "case-9", 0, "read.go"), untriedCase},
				{"approved after its run", approved, trialOf(t, "case-9", 0), ""},
				{"approved after its failed run", approved, trialOf(t, "case-9", 2), ""},
				{"approved naming its run", cited, trialOf(t, "case-9", 0), ""},
				{"approved naming no known run", unknown, trialOf(t, "case-9", 0), ""},
				{"rejected from reading", read, LocationFact{}, ""},
				{"rejected with no such run", beyond, trialOf(t, "case-9", 2), unknownTrial},
				{"rejected with a run of another case", rejected, trialOf(t, "case-10", 2), unknownTrial},
				{"rejected with a run that worked", rejected, trialOf(t, "case-9", 0), unprovenTrial},
				{"rejected with its failed run", rejected, trialOf(t, "case-9", 2), ""},
				{"rejected with another command that failed", rejected, writtenTrial(t, "case-9", 2), unprovenTrial},
				{"rejected with another command that worked", rejected, writtenTrial(t, "case-9", 0), unprovenTrial},
				{"rejected with an error that its test finds", rejected, writtenTrial(t, "case-9", 1, "read.go"), unprovenTrial},
				{"rejected with an error that its test misses", rejected, writtenTrial(t, "case-9", 0, "read.go"), ""},
			} {
				checkTrialConclusion(t, input, answer, qa.ReviewCase, 0, test)
			}
		})
	}
	input, answer := reviewOfTwoCases()
	if review := decodeSemantic(t, input, answer).Validation.Review; review.Verdict() != qa.StatusPass {
		t.Fatal("a case whose commands are left to the executor needed a trial")
	}
}

// Commands written from the steps are the run of a case that has none, or whose
// shared step has none.
func TestTrialsWrittenFromTheStepsAreRunsOfTheirCase(t *testing.T) {
	for name, attach := range map[string]func(*qa.AcceptanceManifest){
		"no commands": func(*qa.AcceptanceManifest) {},
		"shared step without commands": func(m *qa.AcceptanceManifest) {
			m.Cases[8].Operations, m.SharedSteps[0].Operations = m.SharedSteps[0].Operations, nil
		},
	} {
		t.Run(name, func(t *testing.T) {
			input, answer := reviewWithFailure()
			attach(&input.Validation.Manifest)
			rejected := answer.CaseDecisions[0]
			rejected.Basis, rejected.Evidence, rejected.Trial = "Report invalid input", "The installed reader has no such option", 1
			approved := Decision{Entry: 9, Status: qa.StatusPass, Reason: "The diagnostic is compared"}
			for _, test := range []trialConclusion{
				{"approved after the written run", approved, writtenTrial(t, "case-9", 0), ""},
				{"rejected with the failed written run", rejected, writtenTrial(t, "case-9", 2), ""},
				{"rejected with a written run that worked", rejected, writtenTrial(t, "case-9", 0), unprovenTrial},
			} {
				checkTrialConclusion(t, input, answer, qa.ReviewCase, 0, test)
			}
		})
	}
}

// A white-box source or point is rejected with an error that one of its own
// cases lets through.
func TestUncoveredRequirementsNameTheErrorTheirTestsMiss(t *testing.T) {
	input, answer := reviewWithFailure()
	manifest := &input.Validation.Manifest
	manifest.Binding.ReviewKind = qa.ReviewWhitebox
	answer.CaseDecisions[0] = Decision{Entry: 9, Status: qa.StatusFail, Reason: "Partial output passes", Basis: "Report invalid input", Evidence: "Only the exit code is read", DeferralImpact: "A broken file could ship", SuggestedChange: "Read the file"}
	for _, group := range []qa.ReviewGroup{qa.ReviewSource, qa.ReviewPoint} {
		t.Run(string(group), func(t *testing.T) {
			rejected := answer.CaseDecisions[0]
			rejected.Entry, rejected.Trial = 1, 1
			for _, test := range []trialConclusion{
				{"an error that its test misses", rejected, writtenTrial(t, "case-9", 0, "read.go"), ""},
				{"an error that its test finds", rejected, writtenTrial(t, "case-9", 1, "read.go"), unprovenTrial},
				{"a failed run", rejected, trialOf(t, "case-9", 2), unprovenTrial},
				{"an error that the test of another place misses", rejected, writtenTrial(t, "case-10", 0, "read.go"), unknownTrial},
			} {
				checkTrialConclusion(t, input, answer, group, 0, test)
			}
		})
	}
}

func TestCaseReviewRendersWhenEarlierDecisionsCarryOver(t *testing.T) {
	input, _ := reviewOfTwoCases()
	for _, item := range input.Validation.Manifest.Cases[8:10] {
		carryDecision(input, qa.ReviewCase, item.CaseID, "prior decision")
	}
	duty, err := Render(input, materialCatalog(t), nil)
	if err != nil {
		t.Fatal("shared preparation lost its independent review when all cases were inherited", err)
	}
	reopenDuty(t, duty)
	carryDecision(input, qa.ReviewSharedStep, "setup", "prior preparation")
	duty, err = Render(input, materialCatalog(t), nil)
	if err != nil {
		t.Fatal("the review contract changed when all operations were inherited", err)
	}
	reopenDuty(t, duty)
}

func TestCaseReviewRecordsEachDecisionAtItsNumber(t *testing.T) {
	input := numberedReviewInput()
	const bare = `{"status":"PASS","reason":"case 10 stderr"},{"status":"PASS","reason":"case 11 cancellation"}`
	const pass9 = `{"entry":9,"status":"PASS","reason":"case 9 original evidence"}`
	const pass10 = `{"entry":10,"status":"PASS","reason":"case 10 original evidence"}`
	const pass11 = `{"entry":11,"status":"PASS","reason":"case 11 original evidence"}`
	for name, test := range map[string]struct{ body, want string }{
		"unnumbered":   {bare, "caseDecisions 第 1 项.entry：缺少。"},
		"duplicate":    {pass9 + "," + pass9, "caseDecisions 第 2 项：编号 9 给出了不止一次。"},
		"omitted":      {pass9, "caseDecisions：还缺编号 10 的判断。"},
		"inherited":    {pass9 + "," + strings.Replace(pass11, "PASS", "FAIL", 1), "caseDecisions 第 2 项：编号 11 已沿用上次结论 PASS，本次不判断，去掉这一项。"},
		"out of range": {pass9 + "," + strings.Replace(pass10, `"entry":10`, `"entry":12`, 1), "caseDecisions 第 2 项：编号 12 不在待判断的编号里。"},
	} {
		t.Run(name, func(t *testing.T) {
			raw := numberedReviewBody(test.body)
			_, replay := DecodeResultWithFacts(input, "review", raw, "digest", nil, nil)
			for _, err := range []error{submissionError(input, raw, nil, nil), replay} {
				if err == nil || !strings.Contains(err.Error(), test.want) {
					t.Fatalf("want %q, got %v", test.want, err)
				}
			}
		})
	}
	// Case 11 carries its approval over, so repeating it needs no trial either.
	input.Validation.Manifest.Cases[10].TestRef = "read_test.go"
	raw := numberedReviewBody(pass10 + "," + pass11 + "," + pass9)
	result := decodeSemantic(t, input, json.RawMessage(raw)).Validation.Review
	if decisions := result.CaseDecisions; decisions[8].ID != "case-9" || !strings.Contains(decisions[8].Reason, "case 9 original evidence") || decisions[9].ID != "case-10" || !strings.Contains(decisions[9].Reason, "case 10 original evidence") || !decisions[10].Inherited || decisions[10].Reason != "original approved evidence" {
		t.Fatal("numbered decisions lost the original positions or replaced inherited evidence")
	}
	for _, index := range []int{8, 9} {
		carryDecision(input, qa.ReviewCase, result.CaseDecisions[index].ID, result.CaseDecisions[index].Reason)
	}
	for _, decision := range decodeSemantic(t, input, json.RawMessage(numberedReviewBody(""))).Validation.Review.CaseDecisions {
		if !decision.Inherited {
			t.Fatal("an inherited case required a new decision")
		}
	}
}

func TestCaseReviewPublishesOneFormatForEveryDecision(t *testing.T) {
	for kind, trials := range map[qa.ReviewKind]map[qa.ReviewGroup]string{
		qa.ReviewBlackbox: {qa.ReviewCase: "仅判跑不通时填写"},
		qa.ReviewWhitebox: {qa.ReviewCase: "判放过错误时", qa.ReviewSource: "判放过错误时", qa.ReviewPoint: "判放过错误时"},
	} {
		input := numberedReviewInput()
		input.Validation.Manifest.Binding.ReviewKind = kind
		published := publishedFields(t, input)
		for _, group := range qa.ReviewGroups() {
			name, _ := CaseReview{}.decisions(group)
			decision := published[name].(map[string]any)["items"].(map[string]any)
			properties := decision["properties"].(map[string]any)
			want := []string{"basis", "deferralImpact", "entry", "evidence", "reason", "status", "suggestedChange"}
			if guide := trials[group]; guide != "" {
				want = append(want, "trial")
				if field, _ := properties["trial"].(map[string]any); !strings.HasPrefix(fmt.Sprint(field["description"]), guide) {
					t.Errorf("%s %s explains trial as %v", kind, name, field["description"])
				}
			}
			if got := sortedKeys(properties); !slices.Equal(got, want) {
				t.Errorf("%s %s offers %v, want %v", kind, name, got, want)
			}
			if required := decision["required"].([]string); !slices.Equal(required, []string{"entry", "status", "reason"}) {
				t.Errorf("%s lost its required judgment: %v", name, required)
			}
		}
	}
}

func TestCaseReviewOwesOnlyOutstandingPlaces(t *testing.T) {
	for _, group := range qa.ReviewGroups() {
		input := numberedReviewInput()
		field, _ := CaseReview{}.decisions(group)
		if err := submissionError(input, []byte(`{}`), nil, nil); err == nil || !strings.Contains(err.Error(), field+"：缺少。") {
			t.Fatal("an outstanding place was not requested", field, err)
		}
		for _, index := range owedDecisions(input.Validation, group) {
			carryDecision(input, group, input.Validation.Manifest.ReviewIDs(group)[index], "Original decision")
		}
		if err := submissionError(input, []byte(`{}`), nil, nil); err == nil || strings.Contains(err.Error(), field+"：缺少。") {
			t.Fatal("a carried place was requested again", field, err)
		}
	}
	input := numberedReviewInput()
	for _, group := range qa.ReviewGroups() {
		for _, index := range owedDecisions(input.Validation, group) {
			carryDecision(input, group, input.Validation.Manifest.ReviewIDs(group)[index], "Original decision")
		}
	}
	_, sections := contextBytes(t, input)
	for _, section := range []string{"sources", "coverage", "cases", "sharedSteps"} {
		for _, entry := range sections[section] {
			if entry.(map[string]any)["review"] != "沿用上次结论，本次不判断" {
				t.Fatalf("%s does not say that its decision carries over: %+v", section, entry)
			}
		}
	}
}

// What was said about a place in earlier rounds goes with it to the designer and
// the next reviewer alike.
func TestEarlierRoundsGoWithTheirPlace(t *testing.T) {
	input := numberedReviewInput()
	round := qa.CaseExchange{
		Finding: qa.ReviewDecision{ID: "two", Status: qa.StatusFail, Reason: "Empty input is not covered", Basis: "Print the exact text", SuggestedChange: "Cover an empty input", Trial: `{"case":"case-9"}`},
		Answer:  &qa.CaseAnswer{Group: qa.ReviewPoint, ID: "two", Reason: "The requirement excludes empty input"},
		Ruling:  &qa.CaseRuling{Group: qa.ReviewPoint, ID: "two", Decision: workflow.FindingDeferred, Reason: "No case can produce it"},
	}
	input.Validation.Exchanges = map[string][]qa.CaseExchange{"source:beta": {round}, "point:two": {round}}
	for _, handler := range []string{definition.HandlerQAReview, definition.HandlerQADesign} {
		input.Handler = handler
		_, sections := contextBytes(t, input)
		for _, section := range []string{"sources", "coverage"} {
			for index, entry := range sections[section] {
				raw, err := json.Marshal(entry.(map[string]any)["exchange"])
				if err != nil {
					t.Fatal(err)
				}
				for _, said := range []string{round.Finding.Reason, "case-9", round.Answer.Reason, round.Ruling.Reason} {
					if strings.Contains(string(raw), said) != (index == 1) {
						t.Fatalf("%s: %s %d has the wrong earlier rounds: %s", handler, section, index+1, raw)
					}
				}
			}
		}
	}
}

// A case review's format faults reach the reviewer at submit_semantics, in its
// own session, with the items to correct; acceptance applies the same decode.
func TestCaseReviewSubmissionNamesItsFormatFault(t *testing.T) {
	input := semanticInput()
	input.Handler = definition.HandlerQAReview
	input.Validation.Manifest.Edges = []qa.CoverageEdge{{ReviewKind: qa.ReviewBlackbox, SourceID: "alpha", PointID: "one", CaseID: "new"}}
	pass := Decision{Entry: 1, Status: qa.StatusPass, Reason: "actual reason"}
	pass2 := Decision{Entry: 2, Status: qa.StatusPass, Reason: "actual reason"}
	fail := Decision{Entry: 1, Status: qa.StatusFail, Reason: "actual reason"}
	sharedPass := Decision{Entry: 1, Status: qa.StatusPass, Reason: "actual reason"}
	review := func(source, point, cases []Decision) []byte {
		numbered := slices.Clone(cases)
		for index := range numbered {
			value := &numbered[index]
			if value.Status == qa.StatusFail {
				value.Basis = "first behavior"
				value.Evidence = "The exit check also accepts a crash with no diagnostic"
				value.DeferralImpact = "An unrelated error can satisfy the check"
				value.SuggestedChange = "Require the documented stderr diagnostic"
			}
		}
		raw, err := json.Marshal(CaseReview{SourceDecisions: source, PointDecisions: point, CaseDecisions: numbered, SharedStepDecisions: []Decision{sharedPass}})
		if err != nil {
			t.Fatal(err)
		}
		return raw
	}
	for name, test := range map[string]struct {
		raw  []byte
		want string
	}{
		"cases":  {review([]Decision{pass, pass2}, []Decision{pass, pass2}, []Decision{pass}), "caseDecisions：还缺编号 2 的判断。"},
		"points": {review([]Decision{pass, pass2}, []Decision{pass}, []Decision{pass, pass2}), "pointDecisions：还缺编号 2 的判断。"},
	} {
		t.Run(name, func(t *testing.T) {
			if err := submissionError(input, test.raw, nil, nil); err == nil || !strings.Contains(err.Error(), test.want) {
				t.Fatalf("submission fault = %v, want %q", err, test.want)
			}
			if _, err := DecodeResultWithPaths(input, "result", test.raw, "original-raw-digest", []string{}); err == nil || !strings.Contains(err.Error(), test.want) {
				t.Fatalf("acceptance fault = %v, want %q", err, test.want)
			}
		})
	}
	// The program relates a failed case to its points and sources.
	alone := review([]Decision{pass, pass2}, []Decision{pass, pass2}, []Decision{fail, pass2})
	result := decodeSemantic(t, input, json.RawMessage(alone)).Validation.Review
	if result.Verdict() != qa.StatusFail || result.CaseDecisions[0].Status != qa.StatusFail || result.PointDecisions[0].Status != qa.StatusPass || result.SourceDecisions[0].Status != qa.StatusPass {
		t.Fatalf("a failed case changed other decisions: %+v", result)
	}
}

func TestCaseReviewRequiresExplanationsForTheIssuedItems(t *testing.T) {
	input := numberedReviewInput()
	input.Validation.Manifest.SharedSteps[0].Procedure = "Write invalid data to input.txt"
	input.Validation.Manifest.Cases[8].SharedSteps = []string{"setup"}
	input.Validation.Manifest.Cases[8].Steps = "1. Run the command on data.txt. 2. Check the exit code."
	input.Validation.Manifest.Cases[8].Oracle = "Exit code is 1"
	input.Validation.Manifest.Edges = []qa.CoverageEdge{{ReviewKind: qa.ReviewBlackbox, SourceID: "alpha", PointID: "one", CaseID: "case-9"}}
	body := map[string][]map[string]any{
		"sourceDecisions": {{
			"entry": 1, "status": "FAIL", "reason": "Missing failure evidence", "basis": "first behavior", "evidence": "No case starts from an unreadable input",
			"deferralImpact": "An unreadable input could be accepted", "suggestedChange": "Add a case with an unreadable input",
		}, {"entry": 2, "status": "PASS", "reason": "All inputs covered"}},
		"pointDecisions": {{
			"entry": 1, "status": "FAIL", "reason": "Rejection is not established", "basis": "first behavior", "evidence": "The cases together never read the diagnostic",
			"deferralImpact": "A silent rejection could pass", "suggestedChange": "Read the diagnostic in one case",
		}, {"entry": 2, "status": "PASS", "reason": "Successful output checked"}},
		"caseDecisions": {
			{
				"entry": 9, "status": "FAIL", "reason": "Only the exit code is checked", "basis": "first behavior",
				"evidence":        "Step 2 accepts exit 1 even with empty stderr",
				"deferralImpact":  "A crash could pass",
				"suggestedChange": "Require the documented validation message on stderr",
			},
			{"entry": 10, "status": "PASS", "reason": "Both output streams are checked"},
		},
		"sharedStepDecisions": {{
			"entry": 1, "status": "FAIL", "reason": "Setup ignores a missing fixture", "basis": "first behavior",
			"evidence":        "Setup writes input.txt but the command reads data.txt",
			"deferralImpact":  "The intended input might not exist",
			"suggestedChange": "Verify the file before invocation",
		}},
	}
	for _, test := range []struct {
		field, key string
		row        int
		value      any
	}{
		{"sourceDecisions", "reason", 0, " "},
		{"pointDecisions", "reason", 1, ""},
		{"caseDecisions", "reason", 0, nil},
		{"caseDecisions", "reason", 1, "\t"},
		{"sharedStepDecisions", "reason", 0, ""},
		{"sourceDecisions", "status", 1, "PENDING"},
		{"pointDecisions", "status", 0, nil},
		{"caseDecisions", "status", 0, nil},
		{"caseDecisions", "status", 0, "PENDING"},
		{"sharedStepDecisions", "status", 0, ""},
		{"caseDecisions", "evidence", 0, nil},
		{"caseDecisions", "evidence", 0, " \t"},
		{"sharedStepDecisions", "evidence", 0, nil},
		{"sharedStepDecisions", "evidence", 0, "\n"},
		{"caseDecisions", "deferralImpact", 0, ""},
		{"caseDecisions", "suggestedChange", 0, nil},
		{"sharedStepDecisions", "deferralImpact", 0, nil},
		{"sharedStepDecisions", "suggestedChange", 0, "\n"},
		{"sourceDecisions", "deferralImpact", 0, nil},
		{"sourceDecisions", "basis", 0, nil},
		{"pointDecisions", "suggestedChange", 0, ""},
		{"pointDecisions", "evidence", 0, nil},
		{"pointDecisions", "suggestedChange", 1, "extra remedy"},
	} {
		item := body[test.field][test.row]
		original, exists := item[test.key]
		if test.value == nil {
			delete(item, test.key)
		} else {
			item[test.key] = test.value
		}
		raw, _ := json.Marshal(body)
		if exists {
			item[test.key] = original
		} else {
			delete(item, test.key)
		}
		admission := submissionError(input, raw, nil, nil)
		_, replay := DecodeResult(input, "incomplete", raw, "original")
		for _, err := range []error{admission, replay} {
			if err == nil || !strings.Contains(err.Error(), test.field) || !strings.Contains(err.Error(), test.key) || !explainedInChinese(err) {
				t.Fatalf("missing Chinese correction for %s[%d].%s = %v: %v", test.field, test.row, test.key, test.value, err)
			}
		}
	}
	raw, _ := json.Marshal(body)
	if err := submissionError(input, raw, nil, nil); err != nil {
		t.Fatal("corrected review rejected", err)
	}
	review := decodeSemantic(t, input, body).Validation.Review
	failed := func(id, reason, evidence, impact, change string) qa.ReviewDecision {
		return qa.ReviewDecision{ID: id, Status: qa.StatusFail, Reason: reason, Basis: "“first behavior”\n" + evidence, Impact: impact, SuggestedChange: change}
	}
	if review.Verdict() != qa.StatusFail ||
		review.SourceDecisions[0] != failed("alpha", "Missing failure evidence", "No case starts from an unreadable input", "An unreadable input could be accepted", "Add a case with an unreadable input") ||
		review.PointDecisions[0] != failed("one", "Rejection is not established", "The cases together never read the diagnostic", "A silent rejection could pass", "Read the diagnostic in one case") ||
		review.CaseDecisions[8] != failed("case-9", "Only the exit code is checked", "Step 2 accepts exit 1 even with empty stderr", "A crash could pass", "Require the documented validation message on stderr") ||
		review.SharedStepDecisions[0] != failed("setup", "Setup ignores a missing fixture", "Setup writes input.txt but the command reads data.txt", "The intended input might not exist", "Verify the file before invocation") ||
		!strings.Contains(review.CaseDecisions[9].Reason, "Both output streams are checked") || !review.CaseDecisions[10].Inherited || review.CaseDecisions[10].Reason != "original approved evidence" {
		t.Fatalf("failed review changed original scope, reasons or verdict: %+v", review)
	}
	input.Validation.RevisionInstruction = &workflow.QARevisionInstruction{ReviewFeedback: review}
	input.Handler = definition.HandlerQADesign
	_, sections := contextBytes(t, input)
	feedback := sections["revision"][0].(map[string]any)["feedback"].([]any)
	for index, want := range []qa.ReviewDecision{review.SourceDecisions[0], review.PointDecisions[0], review.CaseDecisions[8], review.SharedStepDecisions[0]} {
		if got := feedback[index].(map[string]any); len(feedback) != 4 || got["reason"] != want.Reason || got["basis"] != want.Basis || got["deferralImpact"] != want.Impact || got["suggestedChange"] != want.SuggestedChange {
			t.Fatalf("design feedback lost the explanation of a failed item: %+v", feedback)
		}
	}
	input.Handler = definition.HandlerQAReview
	_, sections = contextBytes(t, input)
	if _, visible := sections["revision"][0].(map[string]any)["feedback"]; visible {
		t.Fatal("the independent reviewer received prior judgments")
	}
}

func reviewWithFailure() (workflow.WorkerInput, CaseReview) {
	input, answer := reviewOfTwoCases()
	m := &input.Validation.Manifest
	m.Points[0].ObservableBehavior = "Report invalid input and do not write output"
	m.Points[0].Oracle = "Return a diagnostic on stderr"
	m.Points[1].ObservableBehavior = "Print valid input verbatim"
	for i, c := range m.Cases {
		source, point := "beta", "two"
		if i == 8 {
			source, point = "alpha", "one"
		}
		m.Edges = append(m.Edges, qa.CoverageEdge{ReviewKind: qa.ReviewBlackbox, SourceID: source, PointID: point, CaseID: c.CaseID})
	}
	answer.CaseDecisions[0] = Decision{Entry: 9, Status: qa.StatusFail, Reason: "Reader may use an in-process worker", Evidence: "An in-process worker may be used", DeferralImpact: "Verification might fail", SuggestedChange: "Force a separate process"}
	return input, answer
}

// explainedInChinese allows English only in field names and quoted originals.
func explainedInChinese(err error) bool {
	explanation := regexp.MustCompile(`“[^”]*”`).ReplaceAllString(err.Error(), "")
	return !regexp.MustCompile(`[A-Za-z]+ [A-Za-z]+ [A-Za-z]+`).MatchString(explanation)
}

func requireReviewFault(t *testing.T, input workflow.WorkerInput, answer CaseReview, entry, field string) {
	t.Helper()
	raw, err := json.Marshal(answer)
	if err != nil {
		t.Fatal(err)
	}
	err = submissionError(input, raw, nil, nil)
	if err == nil || !strings.Contains(err.Error(), entry) || !strings.Contains(err.Error(), field) || !explainedInChinese(err) {
		t.Fatalf("want %s %s correction in Chinese, got %v", entry, field, err)
	}
}

func TestCaseReviewRejectsUnsupportedFailure(t *testing.T) {
	input, answer := reviewWithFailure()
	row := &answer.CaseDecisions[0]
	for _, basis := range []string{"", "   ", "。", "separate worker", "Print valid input verbatim"} {
		row.Basis = basis
		requireReviewFault(t, input, answer, "caseDecisions 第 1 项（原编号 9）", "basis")
	}
	row.Basis = "diagnostic on stderr"
	row.Reason = "Read does not check stderr"
	row.DeferralImpact = "A crash could pass"
	row.SuggestedChange = "Check the invalid input diagnostic"
	for _, e := range []string{"", "!", row.Basis, " " + row.Reason, row.DeferralImpact, row.SuggestedChange} {
		row.Evidence = e
		requireReviewFault(t, input, answer, "caseDecisions 第 1 项（原编号 9）", "evidence")
	}
	row.Evidence = "Step 3 checks only output.txt, so empty stderr goes unnoticed"
	review := decodeSemantic(t, input, answer).Validation.Review
	if review.Verdict() != qa.StatusFail || review.CaseDecisions[8].Reason != row.Reason || review.CaseDecisions[8].Basis != "“"+row.Basis+"”\n"+row.Evidence || !review.CaseDecisions[10].Inherited {
		t.Fatalf("incorrect failure projection: %+v", review)
	}
	input.Handler = definition.HandlerQADesign
	input.Validation.RevisionInstruction = &workflow.QARevisionInstruction{ReviewFeedback: review}
	_, sections := contextBytes(t, input)
	feedback := sections["revision"][0].(map[string]any)["feedback"].([]any)
	if len(feedback) != 1 || feedback[0].(map[string]any)["basis"] != review.CaseDecisions[8].Basis {
		t.Fatal("design feedback changed failure evidence", feedback)
	}
}

func TestCaseReviewSharedFailureUsesOnlyConsumersOrUnusedProcedure(t *testing.T) {
	input, answer := reviewOfTwoCases()
	m := &input.Validation.Manifest
	m.Edges = []qa.CoverageEdge{{SourceID: "alpha", PointID: "one", CaseID: "case-9"}, {SourceID: "beta", PointID: "two", CaseID: "case-10"}}
	m.SharedSteps[0].Procedure = "Write invalid input to wrong.txt"
	answer.SharedStepDecisions[0] = Decision{Entry: 1, Status: qa.StatusFail, Reason: "The fixture file differs", Evidence: "The command writes bad.txt but preparation promises wrong.txt", DeferralImpact: "The promised file will not exist", SuggestedChange: "Use bad.txt consistently"}
	step := &answer.SharedStepDecisions[0]
	for _, basis := range []string{"second oracle", "wrong.txt"} {
		step.Basis = basis
		requireReviewFault(t, input, answer, "sharedStepDecisions", "basis")
	}
	step.Basis = "first behavior"
	decodeSemantic(t, input, answer)
	m.Cases[8].SharedSteps = nil
	requireReviewFault(t, input, answer, "sharedStepDecisions", "basis")
	step.Basis = "wrong.txt"
	if !strings.Contains(decodeSemantic(t, input, answer).Validation.Review.SharedStepDecisions[0].Basis, "“wrong.txt”") {
		t.Fatal("procedure quote was lost")
	}
}

func TestCaseReviewCoverageFailureUsesConfirmedLinks(t *testing.T) {
	input, answer := reviewWithFailure()
	_, pass := reviewOfTwoCases()
	answer.CaseDecisions = pass.CaseDecisions
	gap := Decision{Entry: 1, Status: qa.StatusFail, Reason: "Invalid input not covered", DeferralImpact: "A silent failure passes", SuggestedChange: "Check the diagnostic"}
	answer.PointDecisions = []Decision{gap, pass.PointDecisions[1]}
	point, source := &answer.PointDecisions[0], &answer.SourceDecisions[0]
	requireReviewFault(t, input, answer, "pointDecisions", "basis")
	point.Basis = "Print valid input verbatim"
	requireReviewFault(t, input, answer, "pointDecisions", "basis")
	point.Basis = "Report invalid input"
	requireReviewFault(t, input, answer, "pointDecisions", "evidence")
	point.Evidence = "The set never checks stderr when invalid input exits with code 1"
	decodeSemantic(t, input, answer)
	answer.PointDecisions, *source = pass.PointDecisions, gap
	requireReviewFault(t, input, answer, "sourceDecisions", "basis")
	source.Basis = "Print valid input verbatim"
	source.Evidence = "Only beta exercises valid input, leaving alpha's valid input unchecked"
	requireReviewFault(t, input, answer, "sourceDecisions", "basis")
	input.Validation.SourcePoints = append(input.Validation.SourcePoints, workflow.SourcePoint{SourceID: "alpha", PointID: "two"})
	if !strings.Contains(decodeSemantic(t, input, answer).Validation.Review.SourceDecisions[0].Basis, source.Evidence) {
		t.Fatal("source gap lost")
	}
}

func TestFailureQuotesTheRequirementsBehindItsPlace(t *testing.T) {
	input, answer := reviewWithFailure()
	_, passed := reviewOfTwoCases()
	answer.CaseDecisions = passed.CaseDecisions
	const own = "Validate the whole file before writing.\n\nA failed write leaves no temporary file."
	input.RequirementDocument.Requirements = []requirement.FrozenRequirement{{ID: "alpha", Requirement: own}, {ID: "beta", Requirement: "Accept Windows line endings."}}
	gap := Decision{Entry: 1, Status: qa.StatusFail, Reason: "Leftover files are not covered", Evidence: "No case interrupts a write and lists the directory", DeferralImpact: "Temporary files could remain", SuggestedChange: "List the directory after a failed write"}
	source, point := &answer.SourceDecisions[0], &answer.PointDecisions[0]
	*source = gap
	for _, basis := range []string{"A failed write leaves no temporary file.", own, "Report invalid input"} {
		source.Basis = basis
		if got := decodeSemantic(t, input, answer).Validation.Review.SourceDecisions[0].Basis; got != "“"+basis+"”\n"+gap.Evidence {
			t.Fatalf("source quote was lost: %s", got)
		}
	}
	originals := []string{own, "Report invalid input and do not write output", "Return a diagnostic on stderr"}
	source.Basis = "Accept Windows line endings."
	for _, original := range originals {
		requireReviewFault(t, input, answer, "sourceDecisions 第 1 项（原编号 1）：basis", "“"+original+"”")
	}
	*source, *point = passed.SourceDecisions[0], gap
	input.Validation.SourcePoints = []workflow.SourcePoint{{SourceID: "alpha", PointID: "one"}, {SourceID: "beta", PointID: "two"}}
	point.Basis = "Accept Windows line endings."
	for _, original := range originals {
		requireReviewFault(t, input, answer, "pointDecisions 第 1 项（原编号 1）：basis", "“"+original+"”")
	}
	point.Basis = "A failed write leaves no temporary file."
	decodeSemantic(t, input, answer)
	*point = passed.PointDecisions[0]
	gap.Entry, gap.Basis = 9, "A failed write leaves no temporary file."
	answer.CaseDecisions = []Decision{gap, passed.CaseDecisions[1]}
	if got := decodeSemantic(t, input, answer).Validation.Review.CaseDecisions[8].Basis; got != "“"+gap.Basis+"”\n"+gap.Evidence {
		t.Fatalf("case quote of its requirement was lost: %s", got)
	}
}

func TestCaseReviewFailureRequiresProofAndRecoversUnchanged(t *testing.T) {
	input, answer := reviewWithFailure()
	answer.CaseDecisions[0].Basis = "Report invalid input"
	issued, err := Render(input, materialCatalog(t), nil)
	if err != nil {
		t.Fatal(err)
	}
	restored := reopenDuty(t, issued)
	pending := input
	context := restored.Context(pending)
	ref := workflow.WorkerMaterial{ActionID: input.Pending.ActionID, AttemptID: input.Pending.AttemptID}
	if _, err := FrozenRoleContext(&pending, map[workflow.WorkerMaterial]Material{ref: restored}); err != nil {
		t.Fatal(err)
	}
	raw, err := json.Marshal(answer)
	if err != nil {
		t.Fatal(err)
	}
	for _, resumed := range []workflow.WorkerInput{restored.Input, context, pending} {
		_, err := DecodeResult(resumed, "review", raw, "original")
		if err != nil || submissionError(resumed, raw, nil, nil) != nil {
			t.Fatal("replay changed failure contract", err)
		}
	}
}

func TestCaseReviewAllowsLiteralOracleButNotIncidentalPunctuation(t *testing.T) {
	input, answer := reviewWithFailure()
	point := &input.Validation.Manifest.Points[0]
	point.ObservableBehavior = "Print the + sign on stdout"
	row := &answer.CaseDecisions[0]
	row.Basis = "+"
	row.Reason = "The output is never read"
	row.Evidence = "The last operation checks only file existence, so an empty file passes"
	row.DeferralImpact = "Missing output goes undetected"
	row.SuggestedChange = "Compare stdout to the exact expected sign"
	requireReviewFault(t, input, answer, "caseDecisions 第 1 项（原编号 9）", "basis")
	point.Oracle = "+"
	if !strings.Contains(decodeSemantic(t, input, answer).Validation.Review.CaseDecisions[8].Basis, "“+”") {
		t.Fatal("literal oracle lost")
	}
}
