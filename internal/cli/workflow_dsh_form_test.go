package cli

import (
	"context"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"formal-gates/internal/engine/definition"
	"formal-gates/internal/engine/facade"
	"formal-gates/internal/engine/testkit"
	"formal-gates/internal/engine/vcs"
	"formal-gates/internal/validate"
)

// The SDK owns registered tool execution and UserQuestionService; its UI answerer
// is a local fixture. The original public CLI owns both MCP and run acceptance.
func TestWorkflowDSHChoiceTextUsesOriginalCandidate(t *testing.T) {
	if testkit.RunNativePackageTest(t) {
		return
	}
	sdk := os.Getenv("FORMAL_GATES_DSH_SDK_ROOT")
	if sdk == "" {
		t.Skip("installed DSH SDK root not supplied")
	}
	node, err := exec.LookPath("node")
	if err != nil {
		t.Skip("node not installed")
	}
	executable, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	for _, mode := range []string{"CONFIRM", "DISMISS", "DEFER", "missing-reason", "text-only", "cancel"} {
		t.Run(mode, func(t *testing.T) {
			home := t.TempDir()
			t.Setenv("HOME", home)
			t.Setenv("USERPROFILE", home)
			t.Setenv("LOCALAPPDATA", filepath.Join(home, "AppData", "Local"))
			t.Setenv("APPDATA", filepath.Join(home, "AppData", "Roaming"))
			root, f, _, verification := terminalReviewSourceFixture(t, false, true, func(t *testing.T, root string) *facade.Facade {
				target := installConfirmationHost(t, root, "dsh", true)
				admission, err := validate.ResolveEngineAdmission(root, target)
				if err != nil {
					t.Fatal(err)
				}
				receipt := writerIntakeReceipt(t, root)
				cliStartRepo(t, root)
				base := strings.TrimSpace(cliGit(t, root, "rev-parse", "HEAD"))
				started, _, err := facade.Start(facade.StartOptions{Root: root, ArtifactRoot: root, VCSRunner: vcs.ExecRunner{}, Request: facade.StartRequest{RunID: "native-form", BaseSnapshot: base, Provider: admission.Provider, DefinitionSource: facade.DefaultDefinitionSource, DefinitionDigest: definition.WorkflowDefinitionDigest, IntakeConfirmationReceipt: receipt}, Admission: &facade.Admission{RegistryPath: admission.RegistryPath, Target: admission.Target, Provider: admission.Provider, PackageDigest: admission.PackageDigest, InstalledTargetIdentity: admission.RecordID, Generation: admission.Generation, Lease: admission.Lease, Token: admission.Token}})
				if err != nil {
					t.Fatal(err)
				}
				return started
			})
			_, before, err := f.SubmitControl(verification)
			if err != nil || len(before.PendingAsks) != 1 {
				t.Fatal(before.PendingAsks, err)
			}
			binary := os.Args[0]
			relative, err := filepath.Rel(os.Getenv("HOME"), binary)
			if err != nil || relative == ".." || strings.HasPrefix(relative, ".."+string(filepath.Separator)) {
				t.Fatal("fixture executable escaped isolated home", binary, err)
			}
			body, err := os.ReadFile(executable)
			if err != nil {
				t.Fatal(err)
			}
			if err := os.MkdirAll(filepath.Dir(binary), 0700); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(binary, body, 0700); err != nil {
				t.Fatal(err)
			}
			evidence := t.TempDir()
			ctx, cancel := context.WithTimeout(context.Background(), 25*time.Second)
			defer cancel()
			command := exec.CommandContext(ctx, node, filepath.Join("testdata", "dsh_choice_text.test.mjs"), sdk, root, mode, filepath.Join(root, facade.EngineNamespace, before.RunID, "state.json"), evidence)
			command.Env = append(os.Environ(), "FORMAL_GATES_DSH_CONTROL_SERVICE=1")
			output, err := command.CombinedOutput()
			if err != nil {
				t.Fatalf("merged original native form chain: %v\n%s", err, output)
			}
			after, err := f.Show()
			decisions, decisionErr := f.RecordedUserDecisions(before.PendingAsks[0].RequestID)
			expected := mode
			if mode == "missing-reason" || mode == "text-only" || mode == "cancel" {
				expected = "DEFER"
			}
			if err != nil || decisionErr != nil || after.Revision != before.Revision+1 || len(decisions) != 1 || decisions[0].UserInput == nil || decisions[0].UserInput.Choice != expected || after.Review.Actions[0].Candidates[0].Findings[0].EffectiveDecision != expected {
				t.Fatal("original candidate acceptance changed", after.Revision, before.Revision, decisions, err, decisionErr)
			}
			for _, ask := range after.PendingAsks {
				if ask.RequestID == before.PendingAsks[0].RequestID {
					t.Fatal("accepted original Ask remained pending", ask)
				}
			}
			paths, err := facade.OriginalPayloadPaths(workflowPayloadDirectory(root, before.RunID, "native-replies"))
			if err != nil {
				t.Fatal(err)
			}
			expectedReplies := 1
			if expected != mode {
				expectedReplies = 2
			}
			if len(paths) != expectedReplies {
				t.Fatal("native original replies lost or duplicated", paths)
			}
			var originals []workflowNativeReplyEvidence
			for _, path := range paths {
				var original workflowNativeReplyEvidence
				if err := readJSONFileInto(path, &original); err != nil {
					t.Fatal(err)
				}
				if original.RequestID != before.PendingAsks[0].RequestID || original.Provider != "deepseek-harness" || original.Session != "original-dsh-form" {
					t.Fatal("native source identity changed", original)
				}
				originals = append(originals, original)
			}
			var accepted *workflowNativeReplyEvidence
			for i := range originals {
				if originals[i].CallID == "accepted-form" {
					accepted = &originals[i]
				}
			}
			const raw = "  SDK 原话\n保留🙂  "
			if accepted == nil || accepted.Choice != expected || accepted.Text != raw || decisions[0].UserInput.Text != raw || decisions[0].UserInput.ContentDigest != workflowReplyContentDigest(accepted.Content) {
				t.Fatal("raw original text/digest changed", accepted, decisions)
			}
			if outputRoot := os.Getenv("FORMAL_GATES_FORM_INTEGRATION_EVIDENCE"); outputRoot != "" {
				directory := filepath.Join(outputRoot, mode)
				if err := os.MkdirAll(directory, 0700); err != nil {
					t.Fatal(err)
				}
				for _, name := range []string{"protocol.jsonl", "sdk-result.json"} {
					data, err := os.ReadFile(filepath.Join(evidence, name))
					if err != nil {
						t.Fatal(err)
					}
					if err := os.WriteFile(filepath.Join(directory, name), data, 0600); err != nil {
						t.Fatal(err)
					}
				}
				data, _ := json.MarshalIndent(map[string]any{"runId": after.RunID, "beforeRevision": before.Revision, "afterRevision": after.Revision, "originalReplies": originals, "decisions": decisions}, "", "  ")
				if err := os.WriteFile(filepath.Join(directory, "accepted-originals.json"), data, 0600); err != nil {
					t.Fatal(err)
				}
			}
			t.Log(string(output))
		})
	}
}
