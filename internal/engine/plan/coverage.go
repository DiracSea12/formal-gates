package plan

import (
	"fmt"
	"formal-gates/internal/requirement"
	"slices"
	"strings"
)

// SplitACOwners binds exactly one primary owner per confirmed acceptance point.
func SplitACOwners(decision *TopologyDecision, points []requirement.Point) (map[string]string, error) {
	conditions := map[string]bool{}
	for _, point := range points {
		conditions[point.ID] = true
	}
	allowedOwners := map[string]bool{MasterMergeOwner: true}
	seenSlices := make(map[string]bool, len(decision.Slices))
	for _, slice := range decision.Slices {
		// 分片名是 child 认领键（SliceChildren 以它为唯一键）：逐项唯一，
		// 重复声明不可代表拆分数量。
		if seenSlices[slice] {
			return nil, fmt.Errorf("split slice name %q listed twice; each slice is a distinct claim identity", slice)
		}
		seenSlices[slice] = true
		allowedOwners[slice] = true
	}
	owners := make(map[string]string, len(decision.ACOwners))
	for _, entry := range decision.ACOwners {
		if !conditions[entry.AC] {
			return nil, fmt.Errorf("AC responsibility references unknown acceptance condition %s", entry.AC)
		}
		if !allowedOwners[entry.Owner] {
			return nil, fmt.Errorf("AC responsibility for %s references unknown owner %s", entry.AC, entry.Owner)
		}
		if _, duplicate := owners[entry.AC]; duplicate {
			return nil, fmt.Errorf("acceptance condition %s has duplicate primary responsibility", entry.AC)
		}
		owners[entry.AC] = entry.Owner
	}
	for condition := range conditions {
		if owners[condition] == "" {
			return nil, fmt.Errorf("%s is missing its one primary responsibility scope", condition)
		}
	}
	return owners, nil
}

// ResponsibilityPoints selects a workspace's primary points and batch contributions.
func ResponsibilityPoints(points []requirement.Point, primaryOwners map[string]string, plan *GranularityReview, owner string) []requirement.Point {
	var ids []string
	for id, responsible := range primaryOwners {
		if responsible == owner {
			ids = append(ids, id)
		}
	}
	if plan != nil {
		for _, batch := range plan.Batches {
			if batch.Owner == owner {
				ids = append(ids, batch.RequirementPoints...)
			}
		}
	}
	return requirement.SelectPoints(points, ids)
}

// ValidateRequirementCoverage checks known points, contribution order and required coverage.
func ValidateRequirementCoverage(plan *GranularityReview, points, required []requirement.Point) error {
	known := map[string]bool{}
	for _, point := range points {
		known[point.ID] = true
	}
	covered := map[string]bool{}
	for _, batch := range plan.Batches {
		seen := map[string]bool{}
		for _, id := range batch.RequirementPoints {
			if !known[id] || seen[id] {
				return ValidationError("batch requirement point is unknown or duplicate: " + id)
			}
			seen[id], covered[id] = true, true
		}
		if !slices.Equal(batch.RequirementPoints, requirement.PointIDs(requirement.SelectPoints(points, batch.RequirementPoints))) {
			return ValidationError("batch requirement points must retain the confirmed point order")
		}
	}
	for _, point := range required {
		if !covered[point.ID] {
			return ValidationError("development plan omits confirmed requirement point: " + point.ID)
		}
	}
	return nil
}

// ValidatePointContributions checks the evidence for each assigned point.
func ValidatePointContributions(points []string, results []requirement.PointResult) error {
	if err := requirement.ValidatePointResults(points, results); err != nil {
		return ValidationError(err.Error())
	}
	for _, result := range results {
		if result.Status != "PASS" || strings.TrimSpace(result.Evidence) == "" {
			return ValidationError("completion requires evidence of every assigned point contribution")
		}
	}
	return nil
}
