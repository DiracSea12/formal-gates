package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"formal-gates/internal/settings"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"

	"formal-gates/internal/app"
	"formal-gates/internal/engine/testkit"
)

func TestIntakePrecheckMarksClarificationOnlyWhenExplicit(t *testing.T) {
	root := t.TempDir()
	setIntakePanelPreference(t, root, false)
	mustWriteCLI(t, filepath.Join(root, "README.md"), "Project notes.\n")
	commitWorkflowInputs(t, root)
	structured := cliStructuredRequirement("Accept the selected input.")
	unsourced := strings.Replace(structured, "#### 来源\n\nTest fixture.\n", "## 方案\n\nUse the existing input owner.\n", 1)

	mustWriteCLI(t, filepath.Join(root, "requirements.md"), unsourced)
	head := cliGit(t, root, "rev-parse", "HEAD")
	output, err := runPrecheckCLI(t, root, "--clarification-complete", "--requirement", "requirements.md")
	if err == nil || !strings.Contains(err.Error(), "requirements.md:13 [REQ-001]: missing direct #### 来源 field") {
		t.Fatalf("clarified requirement without a source was not reported: %v", err)
	}
	candidates, err := app.OriginalPayloadPaths(workflowPayloadDirectory(root, "", "intake"))
	if err != nil || len(candidates) != 0 || len(output) != 0 {
		t.Fatalf("rejected precheck published a candidate: %v, %v, %s", candidates, err, output)
	}
	if current := cliGit(t, root, "rev-parse", "HEAD"); current != head {
		t.Fatal("rejected precheck committed the requirement")
	}

	for _, test := range []struct {
		requirement string
		marked      bool
	}{{unsourced, false}, {structured, false}, {structured, true}} {
		mustWriteCLI(t, filepath.Join(root, "requirements.md"), test.requirement)
		args := []string{"--requirement", "requirements.md"}
		if test.marked {
			args = append(args, "--clarification-complete")
		}
		output, err := runPrecheckCLI(t, root, args...)
		if err != nil {
			t.Fatal(err)
		}
		preview, _ := repliedIntake(t, root, string(output))
		if preview.Content != test.requirement || (preview.RequirementDocument != nil) != (test.requirement == structured) {
			t.Fatalf("precheck did not preview the selected requirement: %+v", preview)
		}
		if (preview.IntakeCandidate.ClarificationDigest != "") != test.marked || (test.marked && preview.IntakeCandidate.ClarificationDigest != preview.IntakeCandidate.Digest) {
			t.Fatalf("unexpected explicit clarification marker: %+v", preview.IntakeCandidate)
		}
		if _, err := os.Stat(filepath.Join(root, app.EngineNamespace)); !os.IsNotExist(err) {
			t.Fatalf("precheck created run: %v", err)
		}
	}
	for _, flags := range [][]string{{"--clarification-complete"}, {"--precheck", "--materials", "--clarification-complete"}} {
		_, err := runWorkflowStart(append([]string{"--root", root}, flags...), IO{Application: testDependencies(), Services: testExecutionServices()})
		if err == nil || !strings.Contains(err.Error(), "requires --precheck with selected intake materials") {
			t.Fatalf("unsupported clarification flag accepted: %v", err)
		}
	}
}

func setIntakePanelPreference(t *testing.T, root string, enabled bool) {
	t.Helper()
	var out, stderr bytes.Buffer
	if code, err := runSettings([]string{"set", "panelSelection", strconv.FormatBool(enabled), "--root", root, "--scope", "project"}, IO{Application: testDependencies(), Services: testExecutionServices(), Stdout: &out, Stderr: &stderr}); err != nil || code != 0 {
		t.Fatal("set actual intake panel preference", code, err, stderr.String())
	}
}

func TestCLIAndMCPStartupRejectInvalidClarificationAfterSelection(t *testing.T) {
	if testkit.RunNativePackageTest(t) {
		return
	}
	root := t.TempDir()
	startAdmittedEngineRun(t, root)
	saveReviewOnlyConfiguration(t, root)
	cliStartRepo(t, root)
	for _, test := range []struct{ name, marker, reason string }{
		{"missing", "", "completion is missing"},
		{"invalid", "true", "must be a lowercase sha256 digest"},
		{"outdated", "sha256:" + strings.Repeat("0", 64), "completion is outdated"},
	} {
		t.Run(test.name, func(t *testing.T) {
			preview, err := app.PrepareIntake(root, "requirements.md", "", nil, true)
			if err != nil {
				t.Fatal(err)
			}
			if err := app.IdentifyIntake(&preview.IntakeCandidate); err != nil {
				t.Fatal(err)
			}
			preview.IntakeCandidate.ClarificationDigest = test.marker
			candidate, position, err := app.SaveOriginalPayload(workflowPayloadDirectory(root, "", "intake"), mustJSON(t, preview.IntakeCandidate))
			if err != nil {
				t.Fatal(err)
			}
			if _, err := app.SelectIntake(context.Background(), root, candidate, "仅评审", func(app.IntakeSelection, settings.Effective, app.IntakePreview) error { return nil }, nil, ""); err != nil {
				t.Fatalf("selection added clarification gate: %v", err)
			}
			before, err := filepath.Glob(filepath.Join(root, app.EngineNamespace, "*", "state.json"))
			if err != nil {
				t.Fatal(err)
			}
			assertRejected := func(err error) {
				t.Helper()
				if err == nil || !strings.Contains(err.Error(), app.InvalidIntakeClarification) || !strings.Contains(err.Error(), test.reason) {
					t.Fatalf("wrong clarification rejection: %v", err)
				}
			}
			var output bytes.Buffer
			_, err = runWorkflowStart([]string{"--root", root, "--intake", strconv.Itoa(position), "--configuration", "仅评审", "--run-id", "clarification-" + test.name}, IO{Application: testDependencies(), Services: testExecutionServices(), Stdout: &output})
			assertRejected(err)
			arguments := mustJSON(t, map[string]any{"root": root, "intake": position, "configuration": "仅评审"})
			_, err = callConfirmationTool("select_intake", arguments, IO{Application: testDependencies(), Services: testExecutionServices()}, func(any) error { t.Fatal("native startup form"); return nil }, "", "")
			assertRejected(err)
			after, err := filepath.Glob(filepath.Join(root, app.EngineNamespace, "*", "state.json"))
			if err != nil || strings.Join(before, "\n") != strings.Join(after, "\n") {
				t.Fatalf("rejected startup changed run set: before=%v after=%v err=%v", before, after, err)
			}
			body, err := os.ReadFile(candidate)
			var original app.IntakeConfirmationReceipt
			if err != nil || json.Unmarshal(body, &original) != nil || original.ClarificationDigest != test.marker {
				t.Fatalf("startup refreshed marker: %+v %v", original, err)
			}
		})
	}
}
