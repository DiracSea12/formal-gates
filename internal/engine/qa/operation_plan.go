package qa

import (
	"fmt"
	"slices"
)

// OperationPlan is one approved case or shared preparation operation.
type OperationPlan struct {
	OutputArtifacts    []string
	Preparation        *SharedStep
	PreparationOrdinal int
	Recipe             []Operation
	Source             string
	Operation          Operation
	Directory          string
	GoTestRef          string
}

// CaseOperationPlans emits shared preparation in the case's declared order,
// then the case operations. An entry without invocation is a recipe duty.
func CaseOperationPlans(manifest AcceptanceManifest, item AcceptanceCase) ([]OperationPlan, error) {
	var plans []OperationPlan
	for _, sharedID := range item.SharedSteps {
		index := slices.IndexFunc(manifest.SharedSteps, func(step SharedStep) bool { return step.ID == sharedID })
		if index < 0 {
			return nil, fmt.Errorf("approved shared step is missing: %s", sharedID)
		}
		step := manifest.SharedSteps[index]
		outputs := []string{}
		// Repeated references to a preparation share its original output declaration.
		remaining := item.SharedSteps[slices.Index(item.SharedSteps, sharedID):]
		for _, possible := range manifest.SharedSteps {
			if slices.Contains(remaining, possible.ID) {
				outputs = append(outputs, possible.Artifacts...)
			}
		}
		slices.Sort(outputs)
		outputs = slices.Compact(outputs)
		plan := OperationPlan{OutputArtifacts: outputs, Preparation: &step, Source: "shared:" + sharedID, Directory: "."}
		plans = append(plans, operationPlans(plan, step.Operations)...)
	}
	plan := OperationPlan{Source: "case:" + item.CaseID, Directory: "."}
	if directory, _ := CaseInvocation(item.Operations, item.TestRef); directory != "" {
		plan.GoTestRef, plan.Directory = item.TestRef, directory
	}
	return append(plans, operationPlans(plan, item.Operations)...), nil
}

// CaseInvocation reports whether a case supplies its own invocation.
// Only an exact Go test selected without explicit operations sets goDirectory.
func CaseInvocation(operations []Operation, testRef string) (goDirectory string, executable bool) {
	if len(operations) != 0 {
		return "", true
	}
	if testRef == "" {
		return "", false
	}
	invocation, err := GoTestOperation(testRef)
	return invocation.Directory, err == nil
}

func NeedsRecipe(operation Operation, goTestRef string) bool {
	return operation.Kind == "" && goTestRef == ""
}

// RecipeOperations resolves only missing invocations and binds the full recipe to each operation.
func (plan OperationPlan) RecipeOperations(recipe func(string) []Operation) []OperationPlan {
	if NeedsRecipe(plan.Operation, plan.GoTestRef) {
		plan.Recipe = slices.Clone(recipe(plan.Source))
	}
	if len(plan.Recipe) != 0 && plan.Preparation != nil {
		step := *plan.Preparation
		step.Operations = plan.Recipe
		plan.Preparation = &step
	}
	return operationPlans(plan, plan.Recipe)
}

func operationPlans(plan OperationPlan, operations []Operation) []OperationPlan {
	if len(operations) == 0 {
		return []OperationPlan{plan}
	}
	plans := make([]OperationPlan, 0, len(operations))
	for ordinal, operation := range operations {
		plan.Operation = operation
		if plan.Preparation != nil {
			plan.PreparationOrdinal = ordinal
		}
		plans = append(plans, plan)
	}
	return plans
}
