package cli

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"formal-gates/internal/app"
	developmentplan "formal-gates/internal/engine/plan"
	"formal-gates/internal/engine/testkit"
	"formal-gates/internal/settings"
)

func TestWorkflowViewsExposeTheLoadedPlanWithoutApprovingIt(t *testing.T) {
	if testkit.RunNativePackageTest(t) {
		return
	}
	cache := t.TempDir()
	t.Setenv("HOME", cache)
	t.Setenv("USERPROFILE", cache)
	t.Setenv("LOCALAPPDATA", cache)
	t.Setenv("XDG_CACHE_HOME", cache)
	root := t.TempDir()
	setIntakePanelPreference(t, root, false)
	mustWriteCLI(t, filepath.Join(root, "requirements.md"), cliStructuredRequirement("Validate the public command")+cliDraftPlan(t, nil))
	commitWorkflowInputs(t, root)
	var output, failures bytes.Buffer
	if code := Run("formal-gates", []string{"workflow", "start", "--root", root, "--precheck", "--clarification-complete", "--requirement", "requirements.md"}, IO{Application: testDependencies(), Services: testExecutionServices(), Stdout: &output, Stderr: &failures}); code != 0 {
		t.Fatal(code, &failures)
	}
	intake, _ := savedIntake(t, root)
	// A selection is the user's own interaction; the fixture records it directly.
	chooseCLIIntake(t, root, &intake.IntakeCandidate, settings.DefaultConfigurationName)
	if _, err := os.Stat(panelRecord(t)); !os.IsNotExist(err) {
		t.Fatalf("precheck with the panel disabled created a panel record: %v", err)
	}
	f, _, err := testDependencies().Start(app.StartOptions{Root: testkit.WithVCSRunner(root, frozenGitRunner{}), ArtifactRoot: root, Request: app.StartRequest{RunID: "planned-view", BaseSnapshot: frozenSnapshot, IntakeConfirmationReceipt: intake.IntakeCandidate}, Admission: engineWriterAdmission(t, root)})
	if err != nil {
		t.Fatal(err)
	}
	run, err := f.Drive()
	if err != nil || run.FlowProgress.PlanSource != "draft" || run.FlowProgress.PlanConfirmed || len(run.FlowProgress.DevelopmentBatches) != 1 {
		t.Fatal("engine did not retain the non-authorizing bound route", err)
	}
	batch := run.FlowProgress.DevelopmentBatches[0]
	text := workflowStateText([]app.Run{run})
	for _, want := range append([]string{"开发计划（草案，尚未确认）", batch.Deliverable}, batch.RequirementPoints...) {
		if !strings.Contains(text, want) {
			t.Fatal("the run no longer shows its plan", want, text)
		}
	}
}

func TestWorkflowPrecheckValidatesDraftRequirementPoints(t *testing.T) {
	for _, test := range []struct {
		name     string
		points   []string
		secondAC bool
		want     string
	}{
		{name: "parent requirement", points: []string{"REQ-001"}, want: "batch requirement point is unknown or duplicate: REQ-001"},
		{name: "duplicate", points: []string{"AC-001", "AC-001"}, want: "batch requirement point is unknown or duplicate: AC-001"},
		{name: "reversed", points: []string{"AC-002", "AC-001"}, secondAC: true, want: "batch requirement points must retain the confirmed point order"},
		{name: "acceptance condition", points: []string{"AC-001"}},
		{name: "partial draft coverage", points: []string{"AC-001"}, secondAC: true},
	} {
		t.Run(test.name, func(t *testing.T) {
			root := t.TempDir()
			setIntakePanelPreference(t, root, false)
			content := cliStructuredRequirement("Validate the public command")
			if test.secondAC {
				content = strings.Replace(content, "\n\n#### 来源", "\n- AC-002：The command rejects invalid input.\n\n#### 来源", 1)
			}
			mustWriteCLI(t, filepath.Join(root, "requirements.md"), content+cliDraftPlan(t, test.points))
			commitWorkflowInputs(t, root)
			var out, stderr bytes.Buffer
			code := Run("formal-gates", []string{"workflow", "start", "--root", root, "--precheck", "--clarification-complete", "--requirement", "requirements.md"}, IO{Application: testDependencies(), Services: testExecutionServices(), Stdout: &out, Stderr: &stderr})
			if test.want != "" {
				if code == 0 || !strings.Contains(stderr.String(), test.want) {
					t.Fatalf("precheck = %d, %q, want error %q", code, stderr.String(), test.want)
				}
				paths, err := app.OriginalPayloadPaths(workflowPayloadDirectory(root, "", "intake"))
				if err != nil || len(paths) != 0 || out.Len() != 0 {
					t.Fatalf("failed precheck published a candidate: %v, %v, %s", paths, err, out.String())
				}
				return
			}
			if code != 0 {
				t.Fatalf("precheck = %d, %s", code, stderr.String())
			}
			preview, _ := savedIntake(t, root)
			if preview.IntakeCandidate.ClarificationDigest == "" || len(preview.Flow.DevelopmentBatches) != 1 {
				t.Fatalf("precheck did not publish the ready draft: %s", out.String())
			}
		})
	}
}

func cliDraftPlan(t *testing.T, points []string) string {
	t.Helper()
	plan := developmentplan.GranularityReview{
		Reason: "One command boundary",
		Batches: []developmentplan.DevelopmentBatch{{
			ID:                "command",
			Subtasks:          []developmentplan.DevelopmentSubtask{{ID: "input", Description: "Validate command input"}},
			Deliverable:       "Validated command",
			PublicEntry:       "app run",
			Artifacts:         []string{"app.go"},
			Interfaces:        "Command arguments",
			StateBoundary:     "No durable state",
			Risk:              "Invalid input",
			RequirementPoints: points,
			DoD:               []developmentplan.DevelopmentCriterion{{ID: "contract", Description: "Normal and invalid inputs follow the contract"}},
			Checks: []developmentplan.DevelopmentCheck{
				{ID: "build", Purpose: developmentplan.CheckFullBuild, Command: "go build ./..."},
				{ID: "test", Goal: "Verify the public command"},
			},
			Rollback:    "Revert command",
			Recovery:    "Retry from original source",
			Handoff:     "Record verified command outcomes",
			ContextCost: "One command",
		}},
	}
	body, err := json.Marshal(plan)
	if err != nil {
		t.Fatal(err)
	}
	return "\n## 方案\n\n```formal-gates-plan\n" + string(body) + "\n```\n"
}
