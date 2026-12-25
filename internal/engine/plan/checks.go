package plan

import (
	"slices"
	"strings"

	"formal-gates/internal/engine/qa"
	"formal-gates/internal/requirement"
)

// BindDevelopmentChecks fills only the confirmed plan's missing calls in order.
// The accepted development result owns these values; the plan owns their duties.
func BindDevelopmentChecks(batch DevelopmentBatch, commands []string) ([]DevelopmentCheck, error) {
	checks := slices.Clone(batch.Checks)
	count := 0
	for i := range checks {
		if checks[i].Command != "" {
			continue
		}
		if count >= len(commands) || strings.TrimSpace(commands[count]) == "" {
			return nil, ValidationError("development must supply every missing verification call")
		}
		checks[i].Command, checks[i].Goal = commands[count], ""
		count++
	}
	if count != len(commands) {
		return nil, ValidationError("development cannot replace an existing verification call")
	}
	return checks, nil
}

// ValidateProjectChecks requires every batch to build the complete project and
// every written call to start as its author approved it.
func ValidateProjectChecks(p *GranularityReview) error {
	if p == nil || len(p.Batches) == 0 {
		return ValidationError("project verification contract is missing " + CheckFullBuild)
	}
	for _, batch := range p.Batches {
		if !slices.ContainsFunc(batch.Checks, func(check DevelopmentCheck) bool { return check.Purpose == CheckFullBuild }) {
			return ValidationError("batch " + batch.ID + " verification contract is missing " + CheckFullBuild)
		}
		for _, check := range batch.Checks {
			if check.Command == "" {
				continue
			}
			if _, err := qa.CommandInvocation(check.Command); err != nil {
				return ValidationError("batch " + batch.ID + " check " + check.ID + ": " + err.Error())
			}
		}
	}
	return nil
}

// ValidateBatchCompletion checks evidence against a confirmed development unit.
func ValidateBatchCompletion(batch DevelopmentBatch, completion *DevelopmentCompletion, commands []string, standaloneResults []requirement.PointResult) error {
	if _, err := BindDevelopmentChecks(batch, commands); err != nil {
		return err
	}
	if completion == nil || strings.TrimSpace(completion.Handoff) == "" {
		return ValidationError("batch completion requires DoD and handoff evidence")
	}
	if len(completion.DoD) != len(batch.DoD) {
		return ValidationError("batch completion must cover exactly its confirmed DoD")
	}
	for _, d := range batch.DoD {
		if strings.TrimSpace(completion.DoD[d.ID]) == "" {
			return ValidationError("missing batch DoD evidence: " + d.ID)
		}
	}
	if len(standaloneResults) > 0 {
		return ValidationError("batch completion keeps its point evidence in the confirmed completion contract")
	}
	return ValidatePointContributions(batch.RequirementPoints, completion.RequirementResults)
}
