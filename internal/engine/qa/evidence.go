package qa

import (
	"fmt"
	"slices"
	"strings"
)

// Scenarios is the closed machine classification used by acceptance cases.
func Scenarios() []string { return []string{"SUCCESS", "FAILURE", "MISUSE", "BOUNDARY"} }

// ValidateScenarios requires each acceptance point to have an explicit normal
// failure, misuse or boundary exercise. Reviewers judge whether it is sufficient.
func ValidateScenarios(manifest AcceptanceManifest) error {
	if err := ValidateRecordedScenarios(manifest); err != nil {
		return err
	}
	scenarios := map[string]string{}
	for _, c := range manifest.Cases {
		scenarios[c.CaseID] = c.Scenario
	}
	covered := map[string]bool{}
	for _, edge := range manifest.Edges {
		if v := scenarios[edge.CaseID]; v != "" && v != "SUCCESS" {
			covered[edge.PointID] = true
		}
	}
	for index, point := range manifest.Points {
		if !covered[point.PointID] {
			return fmt.Errorf("第 %d 个验收点 %s 缺少失败、误用或边界用例。请在 coverage 中为它关联至少一条 scenario 为 FAILURE、MISUSE 或 BOUNDARY 的用例", index+1, point.PointID)
		}
	}
	return nil
}

// ValidateRecordedScenarios validates the cases recorded so far without declaring
// the design's scenario coverage complete.
func ValidateRecordedScenarios(manifest AcceptanceManifest) error {
	for _, c := range manifest.Cases {
		if !slices.Contains(Scenarios(), c.Scenario) {
			return fmt.Errorf("case %s needs a scenario (SUCCESS, FAILURE, MISUSE, BOUNDARY)", c.CaseID)
		}
	}
	return nil
}

// RecordedCoverage keeps the sources and points that a case already exercises.
// An unfinished design answers only for these.
func (manifest AcceptanceManifest) RecordedCoverage() AcceptanceManifest {
	manifest.Sources = slices.DeleteFunc(slices.Clone(manifest.Sources), func(id string) bool {
		return !slices.ContainsFunc(manifest.Edges, func(edge CoverageEdge) bool { return edge.SourceID == id })
	})
	manifest.Points = slices.DeleteFunc(slices.Clone(manifest.Points), func(point AcceptancePoint) bool {
		return !slices.ContainsFunc(manifest.Edges, func(edge CoverageEdge) bool { return edge.PointID == point.PointID })
	})
	return manifest
}

// ValidateEvidence checks required execution fields. The semantic reviewer judges
// their meaning against the approved oracle and native execution facts.
func ValidateEvidence(caseID, procedure, observation, comparison string) error {
	for _, field := range []struct{ name, value string }{{"procedure", procedure}, {"observation", observation}, {"oracle result", comparison}} {
		if strings.TrimSpace(field.value) == "" {
			return fmt.Errorf("QA result %s %s is empty", caseID, field.name)
		}
	}
	return nil
}
