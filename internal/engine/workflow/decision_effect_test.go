package workflow

import (
	"testing"
)

// The effect of a revision is its meaning and which responsibilities it redoes.
// How far that work has got is not part of the user's decision.
func TestRevisionEffectIgnoresProgressAndFollowsScope(t *testing.T) {
	task := func(scope string) TaskKey {
		return TaskKey{Node: "validation", Step: "development.worker", Scope: scope}
	}
	work := func(scope, action, result, disposition string) RequirementWorkDecision {
		return RequirementWorkDecision{Disposition: disposition, Work: RequirementWork{ActionID: action, Task: task(scope), ResultDigest: result}}
	}
	child := func(disposition, receipt, result string) ChildRequirementDecision {
		return ChildRequirementDecision{
			ChildRunID: "child", SliceID: "core", ReceiptDigest: receipt, RouteDisposition: disposition, ReceiptDisposition: disposition,
			WorkDecisions: []RequirementWorkDecision{work("child", "child-development", result, disposition)},
		}
	}
	displayed := RequirementDecisionPackage{
		CandidateRevision: "revision", Classification: RequirementClassificationChanged, RedoStartReadiness: true,
		WorkDecisions: []RequirementWorkDecision{work("a", "develop-a", "", RequirementWorkRedo), work("b", "design-b", "", RequirementWorkCarry)},
		Children:      []ChildRequirementDecision{child(RequirementWorkRedo, "", "")},
	}
	for _, tc := range []struct {
		name   string
		change func(*RequirementDecisionPackage)
		same   bool
	}{
		{"a worker finishes", func(p *RequirementDecisionPackage) {
			p.WorkDecisions = []RequirementWorkDecision{work("a", "develop-a", "result", RequirementWorkRedo), work("b", "design-b", "result", RequirementWorkCarry)}
		}, true},
		{"a responsibility is dispatched again", func(p *RequirementDecisionPackage) {
			p.WorkDecisions = []RequirementWorkDecision{work("a", "retry-a", "", RequirementWorkRedo), work("b", "design-b", "", RequirementWorkCarry)}
		}, true},
		{"the work is listed in another order", func(p *RequirementDecisionPackage) {
			p.WorkDecisions = []RequirementWorkDecision{p.WorkDecisions[1], p.WorkDecisions[0]}
		}, true},
		{"carried work appears", func(p *RequirementDecisionPackage) {
			p.WorkDecisions = append(p.WorkDecisions, work("c", "develop-c", "", RequirementWorkCarry))
		}, true},
		{"the child finishes", func(p *RequirementDecisionPackage) {
			p.Children = []ChildRequirementDecision{child(RequirementWorkRedo, "receipt", "result")}
		}, true},
		{"a carried child appears", func(p *RequirementDecisionPackage) {
			carried := child(RequirementWorkCarry, "", "")
			carried.ChildRunID = "other"
			p.Children = append(p.Children, carried)
		}, true},
		{"more work is redone", func(p *RequirementDecisionPackage) {
			p.WorkDecisions = append(p.WorkDecisions, work("c", "develop-c", "", RequirementWorkRedo))
		}, false},
		{"redone work is carried", func(p *RequirementDecisionPackage) {
			p.WorkDecisions = []RequirementWorkDecision{work("a", "develop-a", "", RequirementWorkCarry), p.WorkDecisions[1]}
		}, false},
		{"the child is carried", func(p *RequirementDecisionPackage) {
			p.Children = []ChildRequirementDecision{child(RequirementWorkCarry, "", "")}
		}, false},
		{"another review is redone", func(p *RequirementDecisionPackage) { p.RedoProductReview = true }, false},
		{"the meaning changes", func(p *RequirementDecisionPackage) { p.Classification = RequirementClassificationPreserved }, false},
		{"the material changes", func(p *RequirementDecisionPackage) { p.CandidateRevision = "another revision" }, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			current := displayed
			current.WorkDecisions = append([]RequirementWorkDecision{}, displayed.WorkDecisions...)
			current.Children = append([]ChildRequirementDecision{}, displayed.Children...)
			tc.change(&current)
			if (displayed.EffectDigest() == current.EffectDigest()) != tc.same {
				t.Fatal("the displayed effect does not follow the actual scope")
			}
		})
	}
}

// A reset promises what it keeps and clears. The work, resources and snapshots
// it covers may advance until the user accepts.
func TestResetEffectIgnoresProgressAndFollowsScope(t *testing.T) {
	displayed := ResetPreview{
		RunID: "run", RequirementRevision: "revision", Base: "base", Current: "head", Children: []string{"child"}, Gates: []string{"quality"},
		ChildPreviews: []ResetPreview{{RunID: "child", Current: "head"}},
		Preserve:      []string{"completed development"}, Clear: []string{"reviews"}, Work: []RequirementWork{{ActionID: "develop"}},
	}
	for _, tc := range []struct {
		name   string
		change func(*ResetPreview)
		same   bool
	}{
		{"the developer finishes", func(p *ResetPreview) {
			p.Current, p.Development = "development", "development"
			p.Work = []RequirementWork{{ActionID: "develop", ResultDigest: "result"}}
		}, true},
		{"a workspace is created", func(p *ResetPreview) { p.Resources = []NativeResource{{ID: "workspace"}} }, true},
		{"the child advances", func(p *ResetPreview) { p.ChildPreviews = []ResetPreview{{RunID: "child", Current: "child head"}} }, true},
		{"other work is preserved", func(p *ResetPreview) { p.Preserve = nil }, false},
		{"other work is cleared", func(p *ResetPreview) { p.Clear = []string{"reviews", "development"} }, false},
		{"the requirement changes", func(p *ResetPreview) { p.RequirementRevision = "another revision" }, false},
		{"the baseline changes", func(p *ResetPreview) { p.Base = "another base" }, false},
		{"the gates change", func(p *ResetPreview) { p.Gates = nil }, false},
		{"the route is confirmed", func(p *ResetPreview) { p.RouteConfirmed = true }, false},
		{"another child joins", func(p *ResetPreview) { p.Children = []string{"child", "other"} }, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			current := displayed
			tc.change(&current)
			err := displayed.ValidateEffect(current)
			if (err == nil) != tc.same {
				t.Fatal("the displayed effect does not follow the actual scope", err)
			}
		})
	}
}
