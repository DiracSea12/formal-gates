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

	"formal-gates/internal/engine/facade"
	"formal-gates/internal/engine/testkit"
)

func TestIntakePrecheckMarksClarificationOnlyWhenExplicit(t *testing.T) {
	root := t.TempDir()
	setIntakePanelPreference(t, root, false)
	mustWriteCLI(t, filepath.Join(root, "requirements.md"), cliStructuredRequirement("Accept the selected input."))
	for _, marked := range []bool{false, true} {
		var output bytes.Buffer
		args := []string{"--root", root, "--precheck", "--requirement", "requirements.md"}
		if marked {
			args = append(args, "--clarification-complete")
		}
		if _, err := runWorkflowStart(args, IO{Stdout: &output}); err != nil {
			t.Fatal(err)
		}
		var preview facade.IntakePreview
		if err := json.Unmarshal(output.Bytes(), &preview); err != nil {
			t.Fatal(err)
		}
		if (preview.IntakeCandidate.ClarificationDigest != "") != marked || (marked && preview.IntakeCandidate.ClarificationDigest != preview.IntakeCandidate.Digest) {
			t.Fatalf("unexpected explicit clarification marker: %+v", preview.IntakeCandidate)
		}
		if _, err := os.Stat(filepath.Join(root, facade.EngineNamespace)); !os.IsNotExist(err) {
			t.Fatalf("precheck created run: %v", err)
		}
	}
	for _, flags := range [][]string{{"--clarification-complete"}, {"--precheck", "--materials", "--clarification-complete"}} {
		_, err := runWorkflowStart(append([]string{"--root", root}, flags...), IO{})
		if err == nil || !strings.Contains(err.Error(), "requires --precheck with selected intake materials") {
			t.Fatalf("unsupported clarification flag accepted: %v", err)
		}
	}
}

func setIntakePanelPreference(t *testing.T, root string, enabled bool) {
	t.Helper()
	var out, stderr bytes.Buffer
	if code, err := runSettings([]string{"set", "panelSelection", strconv.FormatBool(enabled), "--root", root, "--scope", "project"}, IO{Stdout: &out, Stderr: &stderr}); err != nil || code != 0 {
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
			preview, err := facade.PrepareIntake(root, "requirements.md", "", nil, true)
			if err != nil {
				t.Fatal(err)
			}
			if err := facade.IdentifyIntake(&preview.IntakeCandidate); err != nil {
				t.Fatal(err)
			}
			preview.IntakeCandidate.ClarificationDigest = test.marker
			candidate, position, err := facade.SaveOriginalPayload(workflowPayloadDirectory(root, "", "intake"), mustJSON(t, preview.IntakeCandidate))
			if err != nil {
				t.Fatal(err)
			}
			if _, err := facade.SelectIntake(context.Background(), root, candidate, "仅评审", func(facade.IntakeSelection, settings.Configuration) error { return nil }, nil, ""); err != nil {
				t.Fatalf("selection added clarification gate: %v", err)
			}
			before, err := filepath.Glob(filepath.Join(root, facade.EngineNamespace, "*", "state.json"))
			if err != nil {
				t.Fatal(err)
			}
			assertRejected := func(err error) {
				t.Helper()
				if err == nil || !strings.Contains(err.Error(), facade.InvalidIntakeClarification) || !strings.Contains(err.Error(), test.reason) {
					t.Fatalf("wrong clarification rejection: %v", err)
				}
			}
			var output bytes.Buffer
			_, err = runWorkflowStart([]string{"--root", root, "--intake", strconv.Itoa(position), "--configuration", "仅评审", "--run-id", "clarification-" + test.name}, IO{Stdout: &output})
			assertRejected(err)
			arguments := mustJSON(t, map[string]any{"root": root, "intake": position, "configuration": "仅评审"})
			_, err = callConfirmationTool("confirm_start", arguments, IO{}, func(any) error { t.Fatal("native startup form"); return nil }, "", "")
			assertRejected(err)
			after, err := filepath.Glob(filepath.Join(root, facade.EngineNamespace, "*", "state.json"))
			if err != nil || strings.Join(before, "\n") != strings.Join(after, "\n") {
				t.Fatalf("rejected startup changed run set: before=%v after=%v err=%v", before, after, err)
			}
			body, err := os.ReadFile(candidate)
			var original facade.IntakeConfirmationReceipt
			if err != nil || json.Unmarshal(body, &original) != nil || original.ClarificationDigest != test.marker {
				t.Fatalf("startup refreshed marker: %+v %v", original, err)
			}
		})
	}
}
