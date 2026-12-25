package app

import (
	"context"
	"formal-gates/internal/settings"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"formal-gates/internal/engine/testkit"
)

func TestStartRequiresCurrentClarificationAfterConfigurationSelection(t *testing.T) {
	for _, test := range []struct{ name, marker, reason string }{
		{"missing", "", "completion is missing"},
		{"invalid", "true", "must be a lowercase sha256 digest"},
		{"outdated", "sha256:" + strings.Repeat("0", 64), "completion is outdated"},
		{"current", "current", ""},
	} {
		t.Run(test.name, func(t *testing.T) {
			root := t.TempDir()
			verifiedStartFixture(t, root)
			receipt, candidate := publishSelectionIntake(t, root)
			configuration, err := StartConfiguration(root, "")
			if err != nil {
				t.Fatal(err)
			}
			if _, err := SelectIntake(context.Background(), root, candidate, configuration.ConfigurationName, func(IntakeSelection, settings.Effective, IntakePreview) error { return nil }, nil, ""); err != nil {
				t.Fatal(err)
			}
			if test.marker != "current" {
				receipt.ClarificationDigest = test.marker
			}
			options := StartOptions{Root: testkit.WithVCSRunner(root, testkit.NewFrozenGitRepo()), ArtifactRoot: root, Admission: testAdmission(t, root, "clarification-runtime", "sha256:package", fixtureProvider), Request: StartRequest{RunID: "clarified-intake", BaseSnapshot: testkit.FrozenSnapshot, IntakeConfirmationReceipt: receipt}}
			_, run, err := testDependencies().Start(options)
			if test.reason != "" {
				if err == nil || !strings.Contains(err.Error(), InvalidIntakeClarification) || !strings.Contains(err.Error(), test.reason) {
					t.Fatalf("expected specific clarification rejection: %v", err)
				}
				if _, err := os.Stat(filepath.Join(root, EngineNamespace, options.Request.RunID)); !os.IsNotExist(err) {
					t.Fatalf("clarification rejection wrote run: %v", err)
				}
				return
			}
			if err != nil || run.Status != "ACTIVE" || !reflect.DeepEqual(run.IntakeConfirmationReceipt, &receipt) {
				t.Fatalf("current clarification failed startup: %+v %v", run, err)
			}
			reopened, err := testDependencies().Open(root, run.RunID)
			if err != nil {
				t.Fatal(err)
			}
			shown, err := reopened.Show()
			if err != nil || !reflect.DeepEqual(shown.IntakeConfirmationReceipt, run.IntakeConfirmationReceipt) {
				t.Fatalf("reopen lost original clarification: %+v %v", shown, err)
			}
		})
	}
}

func TestClarificationBindsEveryMaterialWithoutPreviewRefresh(t *testing.T) {
	for _, changed := range []string{"requirements.md", "design.md", "reference.md"} {
		t.Run(changed, func(t *testing.T) {
			root := t.TempDir()
			verifiedStartFixture(t, root)
			for _, path := range []string{"design.md", "reference.md"} {
				if err := os.WriteFile(filepath.Join(root, path), []byte("original material\n"), 0600); err != nil {
					t.Fatal(err)
				}
			}
			preview, err := PrepareIntake(root, "requirements.md", "design.md", []string{"reference.md"}, true)
			if err != nil || preview.IntakeCandidate.ClarificationDigest != "" {
				t.Fatalf("ordinary preview declared clarification: %+v %v", preview, err)
			}
			receipt := preview.IntakeCandidate
			if err := CompleteIntakeClarification(&receipt); err != nil {
				t.Fatal(err)
			}
			digest, err := IntakeDigest(receipt)
			if err != nil || receipt.ClarificationDigest != digest || receipt.Digest != digest {
				t.Fatalf("clarification changed material digest: %+v %v", receipt, err)
			}
			checked, err := CheckIntakeCandidate(root, receipt, true)
			if err != nil || checked.IntakeCandidate.ClarificationDigest != digest {
				t.Fatalf("unchanged preview lost marker: %+v %v", checked, err)
			}
			body, err := os.ReadFile(filepath.Join(root, changed))
			if err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(root, changed), append(body, []byte("\nchanged material\n")...), 0600); err != nil {
				t.Fatal(err)
			}
			if _, err := CheckIntakeCandidate(root, receipt, true); err == nil {
				t.Fatal("check accepted changed original material")
			}
			current, err := intakeFiles{}.prepareConfirmed(root, &receipt, true)
			if err != nil || current.IntakeCandidate.ClarificationDigest != digest || current.IntakeCandidate.Digest == digest {
				t.Fatalf("refresh changed completion marker: %+v %v", current, err)
			}
			if err := IdentifyIntake(&current.IntakeCandidate); err != nil {
				t.Fatal(err)
			}
			selectOriginalIntake(t, StartOptions{Root: root, Request: StartRequest{IntakeConfirmationReceipt: current.IntakeCandidate}})
			options := StartOptions{Root: testkit.WithVCSRunner(root, testkit.NewFrozenGitRepo()), ArtifactRoot: root, Admission: testAdmission(t, root, "clarification-runtime", "sha256:package", fixtureProvider), Request: StartRequest{RunID: "changed-intake", BaseSnapshot: testkit.FrozenSnapshot, IntakeConfirmationReceipt: current.IntakeCandidate}}
			if _, _, err := testDependencies().Start(options); err == nil || !strings.Contains(err.Error(), "completion is outdated") {
				t.Fatalf("selected current materials accepted old clarification: %v", err)
			}
			if err := CompleteIntakeClarification(&options.Request.IntakeConfirmationReceipt); err != nil {
				t.Fatal(err)
			}
			if _, _, err := testDependencies().Start(options); err != nil {
				t.Fatalf("explicit renewed clarification failed: %v", err)
			}
		})
	}
}
