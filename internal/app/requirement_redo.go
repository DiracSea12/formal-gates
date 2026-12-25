package app

import (
	"sort"

	"formal-gates/internal/engine/workflow"
)

func requirementRedoTargets(p *workflow.RequirementDecisionPackage) map[string]*bool {
	return map[string]*bool{
		"product-review":  &p.RedoProductReview,
		"start-readiness": &p.RedoStartReadiness,
		"topology":        &p.RedoTopology,
		"route":           &p.RedoRoute,
	}
}

// RequirementRedoChoices lists the names accepted by requirement changes.
func RequirementRedoChoices() []string {
	var p workflow.RequirementDecisionPackage
	targets := requirementRedoTargets(&p)
	choices := make([]string, 0, len(targets))
	for name := range targets {
		choices = append(choices, name)
	}
	sort.Strings(choices)
	return choices
}
