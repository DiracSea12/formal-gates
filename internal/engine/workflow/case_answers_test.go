package workflow

import (
	"slices"
	"strings"
	"testing"

	"formal-gates/internal/engine/qa"
)

// answeredManifest covers one requirement with two cases that share a
// preparation, and another requirement with a case of its own.
func answeredManifest() qa.AcceptanceManifest {
	m := qa.AcceptanceManifest{
		Binding:     qa.ManifestBinding{ReviewKind: qa.ReviewBlackbox},
		Sources:     []string{"REQ-1", "REQ-2"},
		Points:      []qa.AcceptancePoint{{PointID: "AC-1"}, {PointID: "AC-2"}},
		SharedSteps: []qa.SharedStep{{ID: "setup", Procedure: "start from a clean project"}},
	}
	for id, source := range map[string]string{"first": "1", "second": "1", "third": "2"} {
		item := qa.AcceptanceCase{CaseID: id, Steps: "run " + id, Oracle: "exits zero"}
		if source == "1" {
			item.SharedSteps = []string{"setup"}
		}
		m.Cases = append(m.Cases, item)
		m.Edges = append(m.Edges, qa.CoverageEdge{SourceID: "REQ-" + source, PointID: "AC-" + source, CaseID: id})
	}
	slices.SortFunc(m.Cases, func(a, b qa.AcceptanceCase) int { return strings.Compare(a.CaseID, b.CaseID) })
	return m
}

// A revision changes what the designer accepted a finding on, and nothing else.
func TestAnswersDecideWhatARevisionChanges(t *testing.T) {
	reviewed := answeredManifest()
	review := &qa.ReviewResult{}
	for _, group := range qa.ReviewGroups() {
		for _, id := range reviewed.ReviewIDs(group) {
			rows := review.Decisions(group)
			*rows = append(*rows, qa.ReviewDecision{ID: id, Status: qa.StatusPass, Reason: "detects the missing behavior"})
		}
	}
	review.CaseDecisions[0].Status = qa.StatusFail
	review.CaseDecisions[1].SuggestedChange = "drop the read-back"
	review.SourceDecisions[1].Status = qa.StatusFail
	review.SharedStepDecisions[0].Status = qa.StatusFail

	edit := func(changes ...func(*qa.AcceptanceManifest)) qa.AcceptanceManifest {
		m := answeredManifest()
		for _, change := range changes {
			change(&m)
		}
		return m
	}
	step := func(index int) func(*qa.AcceptanceManifest) {
		return func(m *qa.AcceptanceManifest) { m.Cases[index].Steps += " with the documented input" }
	}
	setup := func(m *qa.AcceptanceManifest) { m.SharedSteps[0].Procedure += " and create the input" }
	added := func(m *qa.AcceptanceManifest) {
		m.Cases = append(m.Cases, qa.AcceptanceCase{CaseID: "fourth", Oracle: "keeps the original file"})
		m.Edges = append(m.Edges, qa.CoverageEdge{SourceID: "REQ-2", PointID: "AC-2", CaseID: "fourth"})
	}
	for name, test := range map[string]struct {
		accepted []string
		revised  qa.AcceptanceManifest
		refusal  string
	}{
		"everything declined":                {nil, edit(), ""},
		"every finding accepted and changed": {[]string{"first", "second", "REQ-2", "setup"}, edit(step(0), step(1), setup, added), ""},
		"accepted case unchanged":            {[]string{"first"}, edit(), "采纳了 context 中 cases 原序号 1 的意见，但没有对应的修改"},
		"accepted gap without a case":        {[]string{"REQ-2"}, edit(), "采纳了 context 中 sources 原序号 2 的意见，但没有对应的修改"},
		"accepted suggestion unchanged":      {[]string{"second"}, edit(), "采纳了 context 中 cases 原序号 2 的意见，但没有对应的修改"},
		"accepted preparation unchanged":     {[]string{"setup"}, edit(), "采纳了 context 中 sharedSteps 原序号 1 的意见，但没有对应的修改"},
		"declined case changed":              {nil, edit(step(0)), "没有采纳 context 中 cases 原序号 1 的意见，请让该条保持原样"},
		"declined preparation changed":       {[]string{"first"}, edit(step(0), setup), "没有采纳 context 中 sharedSteps 原序号 1 的意见，请让该条保持原样"},
		"approved case changed":              {[]string{"first"}, edit(step(0), step(2)), "context 中 cases 原序号 3 没有审查意见，请保持原样"},
	} {
		t.Run(name, func(t *testing.T) {
			instruction := &QARevisionInstruction{ReviewFeedback: review}
			instruction.bindFailedItems(reviewed, nil, nil)
			result := &ValidationResult{}
			for _, finding := range review.Findings() {
				result.Answers = append(result.Answers, qa.CaseAnswer{Group: finding.Group, ID: finding.ID, Accept: slices.Contains(test.accepted, finding.ID), Reason: "checked against the requirement"})
			}
			// The same submission is judged the same way every time.
			for range 2 {
				err := instruction.ValidateDesignRevision(reviewed, test.revised, nil, result)
				if test.refusal == "" && err != nil || test.refusal != "" && (err == nil || !strings.Contains(err.Error(), test.refusal)) {
					t.Fatalf("the revision was judged %v, want %q", err, test.refusal)
				}
			}
			// What the user reopened may change without a finding.
			if test.refusal != "" && strings.Contains(test.refusal, "没有审查意见") {
				instruction.Decision = &RecordedDecision{}
				if err := instruction.ValidateDesignRevision(reviewed, test.revised, nil, result); err != nil {
					t.Fatal("a reopened design kept its approved cases fixed", err)
				}
			}
		})
	}
}
