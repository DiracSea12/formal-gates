package qa

import (
	"strings"
	"testing"
)

func TestUnfinishedDesignAnswersOnlyForPointsItsCasesExercise(t *testing.T) {
	manifest := AcceptanceManifest{Sources: []string{"input", "output"},
		Points: []AcceptancePoint{{PointID: "accept"}, {PointID: "reject"}},
		Cases:  []AcceptanceCase{{CaseID: "valid", Scenario: "SUCCESS"}},
		Edges:  []CoverageEdge{{SourceID: "input", PointID: "accept", CaseID: "valid"}}}
	recorded := manifest.RecordedCoverage()
	if len(recorded.Sources) != 1 || recorded.Sources[0] != "input" || len(recorded.Points) != 1 || recorded.Points[0].PointID != "accept" {
		t.Fatal("a point without cases was kept or an exercised one was dropped", recorded)
	}
	if len(manifest.Sources) != 2 || len(manifest.Points) != 2 {
		t.Fatal("projecting recorded coverage changed the design", manifest)
	}
	err := ValidateScenarios(manifest)
	if err == nil || !strings.Contains(err.Error(), "第 1 个验收点 accept 缺少失败、误用或边界用例") {
		t.Fatal("a complete design did not name its uncovered point", err)
	}
}

func TestExecutionEvidenceRequiresFieldsWithoutInterpretingProse(t *testing.T) {
	if err := ValidateEvidence("command", "./command", "ok", "matched"); err != nil {
		t.Fatalf("valid short command output was classified semantically: %v", err)
	}
	for _, fields := range [][3]string{{"", "ok", "matched"}, {"./command", " ", "matched"}, {"./command", "ok", ""}} {
		if err := ValidateEvidence("command", fields[0], fields[1], fields[2]); err == nil {
			t.Fatal("missing execution field was accepted")
		}
	}
}
