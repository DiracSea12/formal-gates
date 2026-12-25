package cli

import (
	"bytes"
	"encoding/json"
	"fmt"
	"formal-gates/internal/installation"
	"path/filepath"
	"strings"
	"testing"

	"formal-gates/internal/app"
	"formal-gates/internal/engine/definition"
	"formal-gates/internal/engine/testkit"
	"formal-gates/internal/engine/workflow"
)

func TestWorkflowSubmissionPreservesAcceptedInputAndAdvanceDiagnostic(t *testing.T) {
	if testkit.RunNativePackageTest(t) {
		return
	}
	for _, machine := range []bool{false, true} {
		t.Run(fmt.Sprintf("machine=%t", machine), func(t *testing.T) {
			root := t.TempDir()
			startAdmittedEngineRun(t, root)
			mustWriteCLI(t, filepath.Join(root, "reference.md"), "Original selected reference.\n")
			preview, err := prepareCLIIntakeChoice(t, root, "requirements.md", "", []string{"reference.md"}, true)
			if err != nil {
				t.Fatal(err)
			}
			admission, err := installation.ResolveEngineAdmission(root, "")
			if err != nil {
				t.Fatal(err)
			}
			f, _, err := testDependencies().Start(app.StartOptions{Root: testkit.WithVCSRunner(root, frozenGitRunner{}), ArtifactRoot: root, Request: app.StartRequest{
				RunID: "submission-feedback", BaseSnapshot: frozenSnapshot, Provider: admission.Provider,
				DefinitionSource: app.DefaultDefinitionSource, DefinitionDigest: definition.WorkflowDefinitionDigest,
				IntakeConfirmationReceipt: preview.IntakeCandidate,
			}, Admission: &app.Admission{LauncherPath: admission.LauncherPath, RegistryPath: admission.RegistryPath, Target: admission.Target, Provider: admission.Provider, PackageDigest: admission.PackageDigest, InstalledTargetIdentity: admission.RecordID, Generation: admission.Generation, Lease: admission.Lease, Token: admission.Token}})
			if err != nil {
				t.Fatal(err)
			}
			mustWriteCLI(t, filepath.Join(root, "reference.md"), "Changed selected reference.\n")
			candidate, err := f.PrepareControl(app.ControlInput{Request: workflow.ControlReset})
			if err != nil {
				t.Fatal(err)
			}
			path := filepath.Join(t.TempDir(), "original-control.json")
			mustWriteCLI(t, path, string(mustJSON(t, candidate)))
			var out, diagnostics bytes.Buffer
			// The accepted control is advanced by the same consumer, which reports the dispatch diagnostic.
			arguments := []string{"workflow", "submit", "--root", root, "--run-id", candidate.Run.RunID, "--confirmation", path, "--conversation"}
			if machine {
				arguments = append(arguments, "--machine")
			}
			code := Run("formal-gates", arguments, IO{Application: testDependencies(), Services: testExecutionServices(), Stdout: &out, Stderr: &diagnostics})
			if !machine {
				current, err := f.Show()
				if code != 0 || !strings.Contains(out.String(), "流程停在下面的问题，处理后继续；原文给出入口时按该入口操作。\n程序检查原文：确认材料 reference.md") || strings.Contains(out.String(), "FROZEN_MATERIAL_CHANGED") || err != nil || len(current.PendingAsks) != 1 || current.PendingAsks[0].Control != workflow.ControlReset {
					t.Fatalf("text submission lost its advance diagnostic or original Ask: code=%d output=%s error=%v diagnostics=%s", code, out.String(), err, diagnostics.String())
				}
				return
			}
			var result struct {
				Acceptance workflow.Acceptance `json:"acceptance"`
				Run        app.Run             `json:"run"`
				Blocked    map[string]string   `json:"blocked"`
			}
			if err := json.Unmarshal(out.Bytes(), &result); err != nil || code != 0 || result.Acceptance.Status != "ACCEPTED" || result.Run.RunID != candidate.Run.RunID || !strings.Contains(result.Blocked[result.Run.RunID], "FROZEN_MATERIAL_CHANGED") || len(result.Run.PendingAsks) != 1 || result.Run.PendingAsks[0].Control != workflow.ControlReset {
				t.Fatalf("submission lost its receipt, original Ask or advance diagnostic: code=%d acceptance=%+v run=%s asks=%v blocked=%v error=%v diagnostics=%s", code, result.Acceptance, result.Run.RunID, result.Run.PendingAsks, result.Blocked, err, diagnostics.String())
			}
		})
	}
}
