package cli

import (
	"reflect"
	"testing"

	"formal-gates/internal/engine/testkit"
	"formal-gates/internal/engine/workflow"
)

func TestRequirementRedoNamesPrepareTheirOriginalBusinessScope(t *testing.T) {
	if testkit.RunNativePackageTest(t) {
		return
	}
	nativeReviewHome(t)
	_, f, original := reviewRequirementCandidate(t)
	for name, expected := range map[string][4]bool{
		"product-review":  {true, false, false, false},
		"start-readiness": {false, true, false, false},
		"topology":        {false, false, true, false},
		"route":           {false, false, false, true},
	} {
		t.Run(name, func(t *testing.T) {
			input := original.Input
			change := *input.Requirement
			change.Redo = []string{name}
			input.Requirement = &change
			candidate, err := f.PrepareControl(input)
			if err != nil {
				t.Fatal(err)
			}
			pkg := candidate.Event.Request.Package
			actual := [4]bool{pkg.RedoProductReview, pkg.RedoStartReadiness, pkg.RedoTopology, pkg.RedoRoute}
			if actual != expected || !reflect.DeepEqual(pkg.WorkDecisions, original.Event.Request.Package.WorkDecisions) || pkg.Source != workflow.RequirementSourceReviewFindingP2 {
				t.Fatal("redo changed another business scope", actual, pkg)
			}
		})
	}
}
