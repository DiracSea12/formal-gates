package workflow

import (
	"encoding/json"
	"reflect"
	"strings"
	"testing"
)

// Changed meaning requires a fresh proposal; material inventories alone do not
// invalidate an existing plan, regardless of the revision source.
func TestChangedMeaningRequiresReproposal(t *testing.T) {
	for _, source := range []string{RequirementSourceUserInitiated, RequirementSourceReviewFindingP2} {
		for _, readiness := range []bool{true, false} {
			t.Run(source+map[bool]string{true: "/reviewed", false: "/prepared"}[readiness], func(t *testing.T) {
				_, s, _ := unfinishedDevelopmentState(t, "engine.development.batch.v6")
				if _, plan, _ := s.confirmedDevelopmentPlan(); plan == nil {
					t.Fatal("fixture lacks a confirmed development plan")
				}
				if !readiness {
					s.FlowSelection = &FlowSelection{Disabled: []string{"start-readiness"}}
				}
				pkg := RequirementDecisionPackage{Source: source, Classification: RequirementClassificationChanged, Impact: &RequirementImpact{ChangedItems: []string{"unit deliverable includes the newly confirmed diagnostic"}}}
				before, err := json.Marshal(s)
				if err != nil {
					t.Fatal(err)
				}
				// One rejection names every missing item, as preparation includes them.
				want := map[bool]string{true: "must also redo start-readiness, route;", false: "must also redo route;"}[readiness]
				if err := s.validateRequirementRedoScope(pkg); err == nil || !strings.Contains(err.Error(), want) {
					t.Fatal("changed scope rejection did not name every required redo", err)
				}
				if got := s.RequiredRequirementRedo(pkg); !reflect.DeepEqual(got, map[bool][]string{true: {"start-readiness", "route"}, false: {"route"}}[readiness]) {
					t.Fatal("required redo differs from the shared rule", got)
				}
				pkg.RedoRoute, pkg.RedoStartReadiness = true, readiness
				if err := s.validateRequirementRedoScope(pkg); err != nil {
					t.Fatal("complete reproposal scope rejected", err)
				}
				after, err := json.Marshal(s)
				if err != nil || !reflect.DeepEqual(before, after) {
					t.Fatal("scope validation mutated state", err)
				}
				// A meaning-preserving revision without a scope change keeps the
				// confirmed route, topology and technical review.
				preserved := RequirementDecisionPackage{Source: source, Classification: RequirementClassificationPreserved, Impact: &RequirementImpact{ChangedItems: []string{"document formatting"}}}
				if required := s.RequiredRequirementRedo(preserved); len(required) != 0 {
					t.Fatal("meaning-preserving revision required a redo", required)
				}
				if err := s.validateRequirementRedoScope(preserved); err != nil {
					t.Fatal("meaning-preserving revision was rejected", err)
				}
				preserved.RedoRoute = true
				preserved.Impact = &RequirementImpact{ChangedItems: []string{"implementation plan dependency changed"}}
				if required := s.RequiredRequirementRedo(preserved); !reflect.DeepEqual(required, map[bool][]string{true: {"start-readiness", "route"}, false: {"route"}}[readiness]) {
					t.Fatal("explicit changed plan lost its required review", required)
				}
			})
		}
	}
}
