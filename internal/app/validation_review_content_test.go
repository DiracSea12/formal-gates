package app

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"testing"

	"formal-gates/internal/engine/qa"
	"formal-gates/internal/engine/vcs"
	"formal-gates/internal/engine/workflow"
)

// An approved white-box case stays approved while the developed code it tests is
// the same. A shared helper that another case's revision breaks shows when the
// test is executed.
func TestWhiteboxApprovalOutlastsTestFileChanges(t *testing.T) {
	requireEndToEnd(t)
	t.Parallel()
	for _, changed := range []bool{false, true} {
		t.Run(fmt.Sprintf("content-changed-%v", changed), func(t *testing.T) {
			root := t.TempDir()
			base := snapshotRepoCommits(t, root)[0]
			d := nativeMasterAt(t, root, base, nil)
			passPreDevelopmentReviews(t, d, commandPlan())

			d.confirmRoute(routeDecisionForGates([]string{"whitebox", "quality"}))
			d.drive()
			testBytes := "package main\nimport \"testing\"\nfunc sharedInput() string { return \"\" }\nfunc TestPositive(t *testing.T) { if !Validate(sharedInput()) { t.Fatal(\"valid input rejected\") } }\nfunc TestNegative(t *testing.T) { if Validate(sharedInput()) { t.Fatal(\"invalid input accepted\") } }\n"
			read := func(identity, path string) string {
				content, err := (vcs.ExecRunner{}).RunRaw(root, "git", nil, "show", identity+":"+path)
				if err != nil {
					t.Fatal(err)
				}
				return string(content)
			}
			negative := func(input workflow.ValidationInput, shouldFail bool) {
				cmd := exec.Command("go", "test", "-timeout=0", "-run", "^TestNegative$", "-count=1", ".")
				cmd.Dir = input.Workspace.Path
				output, err := cmd.CombinedOutput()
				t.Logf("negative test on actual candidate %s: error=%v output=%s", input.Binding.Candidate, err, output)
				if (err != nil) != shouldFail {
					t.Fatal("fixture did not establish the original negative-test behavior")
				}
			}
			id, input := d.action("engine.development.batch.v6")
			if err := os.WriteFile(filepath.Join(input.Workspace.Path, "app.go"), []byte("package main\nfunc main() {}\nfunc Validate(input string) bool { return input != \"\" }\n"), 0600); err != nil {
				t.Fatal(err)
			}
			d.business(id, workflow.ValidationResult{Binding: input.Binding, Status: "PASS", Development: &workflow.DevelopmentEvidence{Completion: commandCompletion(), Paths: []string{"app.go"}, Summary: "input validation"}})
			d.materialize()
			d.materialize()
			id, input = d.action("engine.qa.design.v6")
			m := input.Manifest
			m.Cases = []qa.AcceptanceCase{{CaseID: "positive", Scenario: "SUCCESS", TestRef: "app_test.go::TestPositive", Oracle: "valid input accepted", Files: []string{"app_test.go"}}, {CaseID: "negative", Scenario: "FAILURE", TestRef: "app_test.go::TestNegative", Oracle: "invalid input rejected", Files: []string{"app_test.go"}}}
			for _, c := range m.Cases {
				m.Edges = append(m.Edges, qa.CoverageEdge{SourceID: "REQ-001", PointID: "AC-001", CaseID: c.CaseID})
			}
			if err := os.WriteFile(filepath.Join(input.Workspace.Path, "app_test.go"), []byte(testBytes), 0600); err != nil {
				t.Fatal(err)
			}
			d.business(id, workflow.ValidationResult{Binding: input.Binding, Status: "PASS", Manifest: &m, Development: &workflow.DevelopmentEvidence{Paths: []string{"app_test.go"}}})
			d.materialize()
			id, input = d.action("engine.qa.review.rationale.v2")
			oldCandidate := input.Binding.Candidate
			negative(input, false)
			r := approvedReview(m)
			r.SetStatus = qa.StatusFail
			r.SourceDecisions[0].Status = qa.StatusFail
			r.PointDecisions[0].Status = qa.StatusFail
			r.CaseDecisions[0].Status = qa.StatusFail
			d.business(id, workflow.ValidationResult{Binding: input.Binding, Status: "FAIL", Review: &r})
			d.drive()
			if changed {
				testBytes = "package main\nimport \"testing\"\nfunc sharedInput() string { return \"two\" }\nfunc TestPositive(t *testing.T) { if !Validate(sharedInput()) { t.Fatal(\"valid input rejected\") } }\nfunc TestNegative(t *testing.T) { if Validate(sharedInput()) { t.Fatal(\"invalid input accepted\") } }\n"
			}
			id, input = d.action("engine.qa.design.v6")
			if err := os.WriteFile(filepath.Join(input.Workspace.Path, "app_test.go"), []byte(testBytes), 0600); err != nil {
				t.Fatal(err)
			}
			d.business(id, workflow.ValidationResult{Binding: input.Binding, Status: "PASS", Manifest: &m, Development: &workflow.DevelopmentEvidence{Paths: []string{"app_test.go"}, Summary: "Changed shared setup in app_test.go used by both tests"}})
			d.materialize()
			id, input = d.action("engine.qa.review.rationale.v2")
			if (read(oldCandidate, "app_test.go") == read(input.Binding.Candidate, "app_test.go")) == changed || read(oldCandidate, "app.go") != read(input.Binding.Candidate, "app.go") {
				t.Fatal("fixture did not isolate a real test-only shared-helper content change")
			}
			negative(input, changed)
			t.Logf("test content before=%q after=%q", read(oldCandidate, "app_test.go"), read(input.Binding.Candidate, "app_test.go"))
			t.Logf("old candidate=%s new=%s inheritable=%v modified=%v", oldCandidate, input.Binding.Candidate, input.CarriedReview.CaseDecisions, d.run.Validation.Sets[qa.ReviewWhitebox].Paths)
			r = approvedReview(m)
			r.CaseDecisions[1].Inherited = true
			d.business(id, workflow.ValidationResult{Binding: input.Binding, Status: "PASS", Review: &r})
			set := d.run.Validation.Sets[qa.ReviewWhitebox]
			if set.Status != "FROZEN" || len(set.ReviewHistory) != 2 || set.ReviewHistory[0].Candidate != oldCandidate || !set.ReviewHistory[1].Review.CaseDecisions[1].Inherited {
				t.Fatal("the approval of an unchanged case did not last", set.Status, d.run.RejectedResults)
			}
			// The approval starts the complete checks, which use the project until they end.
			d.drive()
		})
	}
}
