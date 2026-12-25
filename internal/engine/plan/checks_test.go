package plan

import (
	"strings"
	"testing"
)

func TestProjectVerificationPurposesRequireApprovedMeaning(t *testing.T) {
	t.Parallel()
	base := implementationPlan()
	for _, item := range []struct {
		name     string
		purposes []string
		missing  string
	}{
		{"explicit", []string{CheckFullBuild, CheckFullTests}, ""},
		{"unmarked-command-text", []string{"", ""}, CheckFullBuild},
		{"build-with-targeted-regression", []string{CheckFullBuild, ""}, ""},
		{"tests-only", []string{"", CheckFullTests}, CheckFullBuild},
	} {
		t.Run(item.name, func(t *testing.T) {
			p := *base
			b := base.Batches[0]
			b.Checks = append([]DevelopmentCheck(nil), b.Checks...)
			p.Batches = []DevelopmentBatch{b}
			for i, purpose := range item.purposes {
				p.Batches[0].Checks[i].Purpose = purpose
			}
			err := ValidateProjectChecks(&p)
			if item.missing == "" {
				if err != nil {
					t.Fatal(err)
				}
			} else if err == nil || !strings.Contains(err.Error(), item.missing) {
				t.Fatalf("missing exact purpose %s: %v", item.missing, err)
			}
			if p.Batches[0].Checks[0].Command != base.Batches[0].Checks[0].Command || p.Batches[0].Checks[1].Command != base.Batches[0].Checks[1].Command {
				t.Fatal("purpose validation changed approved command bytes")
			}
		})
	}
	p := *base
	b := base.Batches[0]
	b.Checks = append([]DevelopmentCheck(nil), b.Checks...)
	b.Checks[0].Purpose = "LANGUAGE_GUESS"
	p.Batches = []DevelopmentBatch{b}
	if ValidateGranularity(&p) == nil {
		t.Fatal("unknown command purpose admitted")
	}
}

func TestEveryBatchDeclaresCompleteProjectChecks(t *testing.T) {
	t.Parallel()
	plan := planWithOwnedBatches()
	plan.Batches[0].Checks = []DevelopmentCheck{{ID: "local", Command: "verify core"}}
	if err := ValidateProjectChecks(plan); err == nil || !strings.Contains(err.Error(), "core") || !strings.Contains(err.Error(), CheckFullBuild) {
		t.Fatalf("later full checks satisfied an earlier batch: %v", err)
	}
	plan.Batches[0].Checks = []DevelopmentCheck{{ID: "build", Purpose: CheckFullBuild, Goal: "Build the complete core project"}, {ID: "tests", Purpose: CheckFullTests, Goal: "Test the complete core project"}}
	if err := ValidateProjectChecks(plan); err != nil {
		t.Fatalf("developer-prepared goals were rejected: %v", err)
	}
}

func TestPlanChecksRejectUnquotedShellOperators(t *testing.T) {
	t.Parallel()
	plan := planWithOwnedBatches()
	plan.Batches[0].Checks[0].Command = "node --check a.mjs && node --check b.mjs"
	err := ValidateProjectChecks(plan)
	if err == nil {
		t.Fatal("a plan check would silently skip its second command")
	}
	for _, part := range []string{plan.Batches[0].ID, plan.Batches[0].Checks[0].ID, "&&"} {
		if !strings.Contains(err.Error(), part) {
			t.Fatalf("rejection does not locate %q: %v", part, err)
		}
	}
	plan.Batches[0].Checks[0].Command = "sh -c 'node --check a.mjs && node --check b.mjs'"
	if err := ValidateProjectChecks(plan); err != nil {
		t.Fatal(err)
	}
}
