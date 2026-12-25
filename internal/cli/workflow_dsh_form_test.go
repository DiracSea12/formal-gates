package cli

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"formal-gates/internal/app"
	"formal-gates/internal/engine/definition"
	"formal-gates/internal/engine/review"
	"formal-gates/internal/engine/testkit"
	"formal-gates/internal/engine/vcs"
	"formal-gates/internal/engine/workflow"
	"formal-gates/internal/host"
	"formal-gates/internal/installation"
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
	for _, mode := range []string{"CONFIRM", "DISMISS", "no-comment", "text-only", "cancel"} {
		t.Run(mode, func(t *testing.T) {
			home := t.TempDir()
			t.Setenv("HOME", home)
			t.Setenv("USERPROFILE", home)
			t.Setenv("LOCALAPPDATA", filepath.Join(home, "AppData", "Local"))
			t.Setenv("APPDATA", filepath.Join(home, "AppData", "Roaming"))
			evidence := t.TempDir()
			var complete func(string) string
			root, f, _, verification := terminalReviewSource(t, false, true, func(t *testing.T, root string) *app.Application {
				target := installConfirmationHost(t, root, "dsh", true)
				admission, err := installation.ResolveEngineAdmission(root, target)
				if err != nil {
					t.Fatal(err)
				}
				receipt := writerIntakeReceipt(t, root)
				cliStartRepo(t, root)
				base := strings.TrimSpace(cliGit(t, root, "rev-parse", "HEAD"))
				var owner app.OwnerBinding
				stateFile := filepath.Join(root, app.EngineNamespace, "native-form", "state.json")
				owner, complete = startDSHReviewSDK(t, "original-dsh-form", 25*time.Second, filepath.Join("testdata", "dsh_choice_text.test.mjs"), sdk, root, mode, stateFile, evidence)
				started, _, err := testDependencies().Start(app.StartOptions{Root: testkit.WithVCSRunner(root, vcs.ExecRunner{}), ArtifactRoot: root, Owner: owner, Request: app.StartRequest{RunID: "native-form", BaseSnapshot: base, Provider: admission.Provider, DefinitionSource: app.DefaultDefinitionSource, DefinitionDigest: definition.WorkflowDefinitionDigest, IntakeConfirmationReceipt: receipt}, Admission: &app.Admission{LauncherPath: admission.LauncherPath, RegistryPath: admission.RegistryPath, Target: admission.Target, Provider: admission.Provider, PackageDigest: admission.PackageDigest, InstalledTargetIdentity: admission.RecordID, Generation: admission.Generation, Lease: admission.Lease, Token: admission.Token}})
				if err != nil {
					t.Fatal(err)
				}
				return started
			}, []review.Finding{{
				Severity: "P2", Message: "Original terminal review suggestion", NormalPath: "documented command invocation",
				ActualError: "missing documentation detail", DeferralImpact: "The consequence remains in the original report",
				Locations: []string{"requirements.md"}, SuggestedChange: "Add the missing command usage detail to the requirements document.",
			}})
			_, before, err := f.SubmitControl(host.Call{}, verification, nil)
			if err != nil || len(before.PendingAsks) != 1 {
				t.Fatal(before.PendingAsks, err)
			}
			output := complete(before.PendingAsks[0].RequestID)
			after, err := f.Show()
			decision, decisionErr := recordedUserDecision(f, before.PendingAsks[0].RequestID)
			expected := mode
			if mode == "cancel" {
				expected = "DISMISS"
			}
			if mode == "no-comment" || mode == "text-only" {
				expected = "CONFIRM"
			}
			const expectedAction = "review-findings"
			if err != nil || decisionErr != nil || decision == nil || decision.Revision != before.Revision+1 || decision.UserInput.Choice != expectedAction || after.Review.Actions[0].Candidates[0].Findings[0].EffectiveDecision != expected {
				t.Fatal("original candidate acceptance changed", after.Revision, before.Revision, decision, err, decisionErr)
			}
			state := after.Termination
			if state == nil {
				state = nativeConsumerState(t, f)
			}
			acceptances := 0
			for _, event := range state.Events {
				if event.Acceptance.RequestID == before.PendingAsks[0].RequestID {
					acceptances++
					if event.Acceptance.EventID != decision.EventID || event.Acceptance.Revision != before.Revision+1 {
						t.Fatal("original form acceptance lost its exact event or revision", event)
					}
				}
			}
			if acceptances != 1 {
				t.Fatal("original form was not accepted exactly once", acceptances)
			}
			if expected == "DISMISS" {
				assertNativeReviewConfiguredRoute(t, after)
				if after.Status != "COMPLETE" || after.Termination == nil || !after.Termination.ResourcesCleaned() {
					t.Fatal("accepted dismissal did not complete and clean up the configured review-only run", after.Status, after.Next)
				}
				var result struct {
					Reply string `json:"reply"`
				}
				body, err := os.ReadFile(filepath.Join(evidence, "sdk-result.json"))
				if err != nil {
					t.Fatal(err)
				}
				if err := json.Unmarshal(body, &result); err != nil || !strings.Contains(result.Reply, "流程已完成。") {
					t.Fatal("accepted dismissal did not report the completed workflow", result.Reply, err)
				}
			} else if !settledAt(after, before.Revision+1) {
				t.Fatal("accepted review confirmation advanced beyond its material boundary", after.Revision)
			}
			for _, ask := range after.PendingAsks {
				if ask.RequestID == before.PendingAsks[0].RequestID {
					t.Fatal("accepted original Ask remained pending", ask)
				}
			}
			accepted := originalDSHReviewAnswer(t, root, before, decision, mode == "cancel")
			const raw = "  SDK 原话\n保留🙂  "
			expectedText := raw
			if mode == "no-comment" {
				expectedText = ""
			}
			if accepted.Reason != expectedText || decision.UserInput.Text != expectedText {
				t.Fatal("raw original text changed", accepted, decision)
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
				data, _ := json.MarshalIndent(map[string]any{"runId": after.RunID, "beforeRevision": before.Revision, "afterRevision": after.Revision, "acceptedReply": accepted, "decision": decision}, "", "  ")
				if err := os.WriteFile(filepath.Join(directory, "accepted-originals.json"), data, 0600); err != nil {
					t.Fatal(err)
				}
			}
			t.Log(output)
		})
	}
}

func originalDSHReviewAnswer(t *testing.T, root string, before app.Run, decision *workflow.RecordedDecision, reopened bool) workflowUserReply {
	t.Helper()
	paths, err := app.OriginalPayloadPaths(workflowNativeReplyDirectory(root, before.RunID, workflowRepliesPayload))
	if err != nil {
		t.Fatal(err)
	}
	expected := 1
	if reopened {
		expected = 2
	}
	if len(paths) != expected {
		t.Fatal("native original replies lost or duplicated", paths)
	}
	read := func(path string) workflowUserReply {
		var original workflowUserReply
		if err := readJSONFileInto(path, &original); err != nil {
			t.Fatal(err)
		}
		if original.RunID != before.RunID || original.Revision != before.Revision || original.RequestID != before.PendingAsks[0].RequestID || original.Choice != "review-findings" {
			t.Fatal("native reply belongs to another candidate", original)
		}
		return original
	}
	if reopened {
		closed := read(paths[0])
		if closed.Action != "cancel" || closed.Accepted || closed.Reason != "" || closed.GroupDigest == "" {
			t.Fatal("original cancellation changed", closed)
		}
	}
	answer := read(paths[len(paths)-1])
	input := decision.UserInput
	if answer.Action != "accept" || input.Action != answer.Action || input.Choice != answer.Choice || input.Text != answer.Reason || input.ContentDigest != definition.Digest([]byte(answer.Content)) {
		t.Fatal("original answer does not match the accepted input", answer, input)
	}
	return answer
}
