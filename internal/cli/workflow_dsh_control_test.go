package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"formal-gates/internal/engine/definition"
	"formal-gates/internal/engine/facade"
	"formal-gates/internal/engine/protocol"
	"formal-gates/internal/engine/testkit"
	"formal-gates/internal/engine/vcs"
	"formal-gates/internal/harness"
	"formal-gates/internal/validate"
)

var dshFixtureStartedAt = time.Now().Unix()

func init() {
	if os.Getenv("FORMAL_GATES_DSH_CONTROL_SERVICE") == "1" && len(os.Args) > 1 && (os.Args[1] == "workflow" || os.Args[1] == "hook") {
		code := Run("formal-gates", os.Args[1:], IO{Stdin: os.Stdin, Stdout: os.Stdout, Stderr: os.Stderr})
		os.Exit(code)
	}
}

// The installed SDK executes the plugin's actual registered tools. Both service
// processes run the public CLI; only the SDK's policy/UI answerer is a fixture.
func TestWorkflowDSHConversationControlUsesOriginalRuntimeAndReceipt(t *testing.T) {
	testWorkflowDSHNativeOperation(t, false)
}

func TestWorkflowDSHNativeAnswerUsesOriginalRuntimeAndReceipt(t *testing.T) {
	testWorkflowDSHNativeOperation(t, true)
}

func TestWorkflowDSHNativeReplySurvivesCommunicationRecovery(t *testing.T) {
	if testkit.RunNativePackageTest(t) {
		return
	}
	for _, mode := range []string{"cancel", "missing-reason"} {
		t.Run(mode, func(t *testing.T) { testWorkflowDSHNativeReply(t, mode) })
	}
}

func testWorkflowDSHNativeReply(t *testing.T, mode string) {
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
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	t.Setenv("LOCALAPPDATA", filepath.Join(home, "AppData", "Local"))
	t.Setenv("APPDATA", filepath.Join(home, "AppData", "Roaming"))
	root, f, _, verification := terminalReviewSourceFixture(t, false, true, func(t *testing.T, root string) *facade.Facade {
		t.Helper()
		target := installConfirmationHost(t, root, "dsh", true)
		admission, err := validate.ResolveEngineAdmission(root, target)
		if err != nil {
			t.Fatal(err)
		}
		receipt := writerIntakeReceipt(t, root)
		cliStartRepo(t, root)
		base := strings.TrimSpace(cliGit(t, root, "rev-parse", "HEAD"))
		started, _, err := facade.Start(facade.StartOptions{Root: root, ArtifactRoot: root, VCSRunner: vcs.ExecRunner{}, Request: facade.StartRequest{RunID: "native-reply", BaseSnapshot: base, Provider: admission.Provider, DefinitionSource: facade.DefaultDefinitionSource, DefinitionDigest: definition.WorkflowDefinitionDigest, IntakeConfirmationReceipt: receipt}, Admission: &facade.Admission{RegistryPath: admission.RegistryPath, Target: admission.Target, Provider: admission.Provider, PackageDigest: admission.PackageDigest, InstalledTargetIdentity: admission.RecordID, Generation: admission.Generation, Lease: admission.Lease, Token: admission.Token}})
		if err != nil {
			t.Fatal(err)
		}
		return started
	})
	_, before, err := f.SubmitControl(verification)
	if err != nil || len(before.PendingAsks) != 1 {
		t.Fatal("original review question is unavailable", err)
	}
	binary := os.Args[0]
	if relative, err := filepath.Rel(os.Getenv("HOME"), binary); err != nil || relative == ".." || strings.HasPrefix(relative, ".."+string(filepath.Separator)) {
		t.Fatal("fixture binary is outside the isolated home", binary, err)
	}
	if err := os.MkdirAll(filepath.Dir(binary), 0700); err != nil {
		t.Fatal(err)
	}
	body, err := os.ReadFile(executable)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(binary, body, 0700); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	command := exec.CommandContext(ctx, node, filepath.Join("..", "validate", "testdata", "dsh_workflow_reply_sdk.test.mjs"), sdk, root, mode)
	command.Env = append(os.Environ(), "FORMAL_GATES_DSH_CONTROL_SERVICE=1")
	output, err := command.CombinedOutput()
	if err != nil {
		t.Fatalf("actual SDK reply chain: %v\n%s", err, output)
	}
	after, err := f.Show()
	decisions, decisionErr := f.RecordedUserDecisions(before.PendingAsks[0].RequestID)
	if err != nil || decisionErr != nil || after.Revision != before.Revision+1 || len(after.PendingAsks) != 0 || len(decisions) != 1 || decisions[0].UserInput == nil || decisions[0].UserInput.Text != "The actual explicit disposition" || after.Review.Actions[0].Candidates[0].Findings[0].EffectiveDecision != "DEFER" {
		t.Fatal("only the later explicit native choice may decide the original finding", after.Revision, decisions, err, decisionErr)
	}
	t.Log(string(output))
}

func testWorkflowDSHNativeOperation(t *testing.T, native bool) {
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
	for _, mode := range []string{"allow", "accept", "reject", "cancel"} {
		t.Run(mode, func(t *testing.T) {
			root := t.TempDir()
			home := t.TempDir()
			t.Setenv("HOME", home)
			t.Setenv("USERPROFILE", home)
			t.Setenv("LOCALAPPDATA", filepath.Join(home, "AppData", "Local"))
			t.Setenv("APPDATA", filepath.Join(home, "AppData", "Roaming"))
			target := installConfirmationHost(t, root, "dsh", true)
			binary := os.Args[0]
			admission, err := validate.ResolveEngineAdmission(root, target)
			if err != nil {
				t.Fatal(err)
			}
			fixtureHome := os.Getenv("HOME")
			for _, path := range []string{binary, admission.RegistryPath, os.Getenv("LOCALAPPDATA"), os.Getenv("APPDATA")} {
				relative, err := filepath.Rel(fixtureHome, path)
				if err != nil || relative == ".." || strings.HasPrefix(relative, ".."+string(filepath.Separator)) {
					t.Fatalf("fixture path escaped its isolated home: %s", path)
				}
			}
			receipt := writerIntakeReceipt(t, root)
			cliStartRepo(t, root)
			base := strings.TrimSpace(cliGit(t, root, "rev-parse", "HEAD"))
			f, _, err := facade.Start(facade.StartOptions{Root: root, ArtifactRoot: root, VCSRunner: vcs.ExecRunner{}, Request: facade.StartRequest{RunID: "native-control", BaseSnapshot: base, Provider: admission.Provider, DefinitionSource: facade.DefaultDefinitionSource, DefinitionDigest: definition.WorkflowDefinitionDigest, IntakeConfirmationReceipt: receipt}, Admission: &facade.Admission{RegistryPath: admission.RegistryPath, Target: admission.Target, Provider: admission.Provider, PackageDigest: admission.PackageDigest, InstalledTargetIdentity: admission.RecordID, Generation: admission.Generation, Lease: admission.Lease, Token: admission.Token}})
			if err != nil {
				t.Fatal(err)
			}
			workflowTopologyFixture(t, f, root, &protocol.TopologyDecision{Decision: "no-split", Note: "Original reviewed responsibilities stay together"})
			if _, err := f.RequestWorkflowChoice(); err != nil {
				t.Fatal(err)
			}
			original, err := f.Show()
			if err != nil {
				t.Fatal(err)
			}
			candidate, err := f.PrepareControl(facade.ControlInput{Ask: 1, Choice: "approve", Reason: "Confirm the current saved configuration and reviewed development plan."})
			if err != nil {
				t.Fatal(err)
			}
			if !native {
				position, err := facade.SaveOriginalCandidate(workflowPayloadDirectory(root, original.RunID, "control"), candidate)
				if err != nil || position != 1 {
					t.Fatal("original conversation candidate was not published", position, err)
				}
			}
			var nativeCandidate harness.NativeAnswerCandidate
			var nativePending []byte
			if native {
				job := filepath.Join(root, facade.EngineNamespace, original.RunID, "jobs", "interaction")
				mustWriteCLI(t, filepath.Join(job, "interaction-pending.json"), `[{"connection":1,"request_id":"original-sdk-permission","method":"session/request_permission","status":"pending","summary":"Original isolated native tool operation","options":[{"optionId":"original-allow","kind":"allow_once"},{"optionId":"original-deny","kind":"reject_once"}]}]`)
				facts, _ := json.Marshal(map[string]any{"pid": os.Getpid(), "started_at": dshFixtureStartedAt})
				mustWriteCLI(t, filepath.Join(job, "process.json"), string(facts))
				if !harness.NativeJobAlive(job) {
					t.Fatal("isolated real fixture process identity was not accepted by the native owner")
				}
				var output, diagnostics bytes.Buffer
				if code := Run("formal-gates", []string{"native", "respond", "--root", root, "--run", "1", "--question", "1", "--choice", "1"}, IO{Stdout: &output, Stderr: &diagnostics}); code != 0 {
					t.Fatal("original native candidate preparation failed", diagnostics.String())
				}
				paths, err := filepath.Glob(filepath.Join(job, "input-payloads", "*", "decisions", "payload-*"))
				if err != nil || len(paths) != 1 {
					t.Fatal(paths, err)
				}
				nativeCandidate, err = harness.ReadNativeAnswerCandidate(paths[0])
				if err != nil {
					t.Fatal(err)
				}
				nativePending, err = os.ReadFile(filepath.Join(job, "interaction-pending.json"))
				if err != nil {
					t.Fatal(err)
				}
			}
			if err := os.MkdirAll(filepath.Dir(binary), 0700); err != nil {
				t.Fatal(err)
			}
			body, err := os.ReadFile(executable)
			if err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(binary, body, 0700); err != nil {
				t.Fatal(err)
			}
			ctx, cancel := context.WithTimeout(context.Background(), 12*time.Second)
			defer cancel()
			kind := "conversation"
			if native {
				kind = "native"
			}
			command := exec.CommandContext(ctx, node, filepath.Join("..", "validate", "testdata", "dsh_control_sdk.test.mjs"), sdk, root, mode, kind)
			command.Env = append(os.Environ(), "FORMAL_GATES_DSH_CONTROL_SERVICE=1")
			output, err := command.CombinedOutput()
			if err != nil {
				t.Fatalf("actual SDK control chain: %v\n%s", err, output)
			}
			after, err := f.Show()
			if err != nil {
				t.Fatal(err)
			}
			want := mode == "allow" || mode == "accept"
			if native {
				receipt, recorded, err := harness.RecordedNativeAnswer(nativeCandidate)
				if err != nil || recorded != want || want && receipt.Status != "queued" {
					t.Fatal("original native Submit receipt mismatch", recorded, receipt, err)
				}
				pending, err := os.ReadFile(filepath.Join(nativeCandidate.Directory, "interaction-pending.json"))
				if err != nil || !bytes.Equal(pending, nativePending) {
					t.Fatal("SDK fixture changed original native pending", err)
				}
				if !want {
					if _, err := os.Stat(filepath.Join(nativeCandidate.Directory, "interaction-answer.json")); !os.IsNotExist(err) {
						t.Fatal("refused native operation wrote an answer", err)
					}
				}
			} else {
				accepted, recorded, err := f.RecordedControl(candidate)
				if err != nil {
					t.Fatal(err)
				}
				if recorded != want || want && (accepted.Status != "ACCEPTED" || after.Revision <= original.Revision) || !want && (after.Revision != original.Revision || !reflect.DeepEqual(after.PendingAsks, original.PendingAsks)) {
					t.Fatalf("original receipt/state mismatch: recorded=%t acceptance=%+v revision=%d/%d", recorded, accepted, after.Revision, original.Revision)
				}
			}
			t.Log(string(output))
		})
	}
}
