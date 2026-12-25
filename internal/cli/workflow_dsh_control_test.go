package cli

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"formal-gates/internal/app"
	"formal-gates/internal/engine/definition"
	"formal-gates/internal/engine/plan"
	"formal-gates/internal/engine/review"
	"formal-gates/internal/engine/testkit"
	"formal-gates/internal/engine/vcs"
	"formal-gates/internal/harness"
	"formal-gates/internal/host"
	"formal-gates/internal/installation"
)

func init() {
	if os.Getenv("FORMAL_GATES_DSH_CONTROL_SERVICE") == "1" && len(os.Args) > 1 && (os.Args[1] == "workflow" || os.Args[1] == "hook") {
		code := Run("formal-gates", os.Args[1:], IO{Application: testDependencies(), Services: testExecutionServices(), Stdin: os.Stdin, Stdout: os.Stdout, Stderr: os.Stderr})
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
	for _, mode := range []string{"cancel", "decline"} {
		t.Run(mode, func(t *testing.T) { testWorkflowDSHNativeReply(t, mode) })
	}
}

// Start the SDK before admitting the run so the first execution and the
// eventual decision belong to the same live session.
func startDSHReviewSDK(t *testing.T, session string, timeout time.Duration, args ...string) (app.OwnerBinding, func(string) string) {
	t.Helper()
	binary := os.Args[0]
	if relative, err := filepath.Rel(os.Getenv("HOME"), binary); err != nil || relative == ".." || strings.HasPrefix(relative, ".."+string(filepath.Separator)) {
		t.Fatal("fixture binary is outside the isolated home", binary, err)
	}
	executable, err := os.Executable()
	if err != nil {
		t.Fatal(err)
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
	ctx, cancel := context.WithTimeout(t.Context(), timeout)
	command := exec.CommandContext(ctx, dshTestRuntime(t), args...)
	command.Env = append(os.Environ(), "FORMAL_GATES_DSH_CONTROL_SERVICE=1", "FORMAL_GATES_TEST_DSH_LAUNCHER="+binary)
	t.Cleanup(func() {
		cancel()
		if command.Process != nil && command.ProcessState == nil {
			_ = command.Wait()
		}
	})
	var diagnostics bytes.Buffer
	command.Stderr = &diagnostics
	input, err := command.StdinPipe()
	if err != nil {
		t.Fatal(err)
	}
	output, err := command.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	if err := command.Start(); err != nil {
		t.Fatal(err)
	}
	reader := bufio.NewReader(output)
	line, err := reader.ReadBytes('\n')
	if err != nil {
		t.Fatalf("SDK session: %v, %v\n%s", err, command.Wait(), diagnostics.String())
	}
	var owner app.OwnerBinding
	if err := json.Unmarshal(line, &owner); err != nil || owner.Session != session || owner.Provider != host.DeepSeek || !filepath.IsAbs(owner.Transcript) {
		t.Fatalf("unexpected SDK owner: %q, %v", line, err)
	}
	return owner, func(requestID string) string {
		t.Helper()
		if _, err := io.WriteString(input, requestID+"\n"); err != nil {
			t.Fatal(err)
		}
		if err := input.Close(); err != nil {
			t.Fatal(err)
		}
		result, err := io.ReadAll(reader)
		if waitErr := command.Wait(); err != nil || waitErr != nil {
			t.Fatalf("actual SDK reply chain: %v %v (context: %v)\n%s\n%s", err, waitErr, ctx.Err(), result, diagnostics.String())
		}
		return string(result)
	}
}

func testWorkflowDSHNativeReply(t *testing.T, mode string) {
	sdk := os.Getenv("FORMAL_GATES_DSH_SDK_ROOT")
	if sdk == "" {
		t.Skip("installed DSH SDK root not supplied")
	}
	var complete func(string) string
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	t.Setenv("LOCALAPPDATA", filepath.Join(home, "AppData", "Local"))
	t.Setenv("APPDATA", filepath.Join(home, "AppData", "Roaming"))
	_, f, _, verification := terminalReviewSourceFixture(t, false, false, func(t *testing.T, root string) *app.Application {
		t.Helper()
		target := installConfirmationHost(t, root, "dsh", true)
		admission, err := installation.ResolveEngineAdmission(root, target)
		if err != nil {
			t.Fatal(err)
		}
		receipt := writerIntakeReceipt(t, root)
		cliStartRepo(t, root)
		base := strings.TrimSpace(cliGit(t, root, "rev-parse", "HEAD"))
		var owner app.OwnerBinding
		owner, complete = startDSHReviewSDK(t, "original-dsh-review", 20*time.Second, filepath.Join("..", "validate", "testdata", "dsh_workflow_reply_sdk.test.mjs"), sdk, root, mode)
		started, _, err := testDependencies().Start(app.StartOptions{Root: testkit.WithVCSRunner(root, vcs.ExecRunner{}), ArtifactRoot: root, Owner: owner, Request: app.StartRequest{RunID: "native-reply", BaseSnapshot: base, Provider: admission.Provider, DefinitionSource: app.DefaultDefinitionSource, DefinitionDigest: definition.WorkflowDefinitionDigest, IntakeConfirmationReceipt: receipt}, Admission: &app.Admission{LauncherPath: admission.LauncherPath, RegistryPath: admission.RegistryPath, Target: admission.Target, Provider: admission.Provider, PackageDigest: admission.PackageDigest, InstalledTargetIdentity: admission.RecordID, Generation: admission.Generation, Lease: admission.Lease, Token: admission.Token}})
		if err != nil {
			t.Fatal(err)
		}
		return started
	})
	_, before, err := f.SubmitControl(host.Call{}, verification, nil)
	if err != nil || len(before.PendingAsks) != 1 {
		t.Fatal("original review question is unavailable", err)
	}
	output := complete(before.PendingAsks[0].RequestID)
	after, err := f.Show()
	decision, decisionErr := recordedUserDecision(f, before.PendingAsks[0].RequestID)
	if err != nil || decisionErr != nil || decision == nil || decision.UserInput == nil || decision.Revision != before.Revision+1 || decision.UserInput.Text != map[string]string{"cancel": "The actual explicit disposition", "decline": ""}[mode] || after.Review.Actions[0].Candidates[0].Findings[0].EffectiveDecision != "DISMISS" {
		t.Fatal("only the explicit native choice may decide the original finding", "before", before.Revision, "after", after.Revision, "decision", decision, err, decisionErr)
	}
	originalDSHReviewAnswer(t, f.Root(), before, decision, mode == "cancel")
	if after.Status != "ACTIVE" || len(after.PendingAsks) != 0 || len(after.PendingActions) != 1 {
		t.Fatal("the original decision did not continue to the next review", after.Status, after.PendingAsks, after.PendingActions)
	}
	for _, action := range after.PendingActions {
		if action.ReviewSeries != review.StartReadiness {
			t.Fatal("the original decision changed the next review", action)
		}
	}
	t.Log(output)
}

func testWorkflowDSHNativeOperation(t *testing.T, native bool) {
	if testkit.RunNativePackageTest(t) {
		return
	}
	sdk := os.Getenv("FORMAL_GATES_DSH_SDK_ROOT")
	if sdk == "" {
		t.Skip("installed DSH SDK root not supplied")
	}
	node := dshTestRuntime(t)
	executable, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	modes := []string{"allow", "accept", "reject", "cancel"}
	if native {
		modes = append(modes, "unavailable", "never", "rule")
	}
	for _, mode := range modes {
		t.Run(mode, func(t *testing.T) {
			root := testkit.ShortRoot(t)
			home := t.TempDir()
			t.Setenv("HOME", home)
			t.Setenv("USERPROFILE", home)
			t.Setenv("LOCALAPPDATA", filepath.Join(home, "AppData", "Local"))
			t.Setenv("APPDATA", filepath.Join(home, "AppData", "Roaming"))
			target := installConfirmationHost(t, root, "dsh", true)
			binary := os.Args[0]
			admission, err := installation.ResolveEngineAdmission(root, target)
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
			ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
			defer cancel()
			kind := "conversation"
			if native {
				kind = "native"
			}
			fixture, err := filepath.Abs(filepath.Join("..", "validate", "testdata", "dsh_control_sdk.test.mjs"))
			if err != nil {
				t.Fatal(err)
			}
			command := exec.CommandContext(ctx, node, "--expose-internals", fixture, sdk, root, mode, kind)
			command.Dir = root
			command.Env = append(os.Environ(), "ELECTRON_RUN_AS_NODE=1", "FORMAL_GATES_DSH_CONTROL_SERVICE=1", "FORMAL_GATES_TEST_DSH_LAUNCHER="+binary)
			var diagnostics bytes.Buffer
			command.Stderr = &diagnostics
			request, err := command.StdinPipe()
			if err != nil {
				t.Fatal(err)
			}
			output, err := command.StdoutPipe()
			if err != nil {
				t.Fatal(err)
			}
			if err := command.Start(); err != nil {
				t.Fatal(err)
			}
			waited := false
			defer func() {
				if !waited {
					cancel()
					_ = command.Wait()
				}
			}()
			reader := bufio.NewReader(output)
			line, err := reader.ReadBytes('\n')
			var owner app.OwnerBinding
			if err != nil {
				waitErr := command.Wait()
				waited = true
				t.Fatalf("original DSH session did not start: %v %v\n%s", err, waitErr, diagnostics.String())
			}
			if err := json.Unmarshal(line, &owner); err != nil || owner.Session != "isolated-native-control" || owner.Provider != host.DeepSeek || !filepath.IsAbs(owner.Transcript) {
				t.Fatalf("DSH did not identify its original persisted session: %q, %v", line, err)
			}
			f, _, err := testDependencies().Start(app.StartOptions{Root: testkit.WithVCSRunner(root, vcs.ExecRunner{}), ArtifactRoot: root, Owner: owner, Request: app.StartRequest{RunID: "native-control", BaseSnapshot: base, Provider: admission.Provider, DefinitionSource: app.DefaultDefinitionSource, DefinitionDigest: definition.WorkflowDefinitionDigest, IntakeConfirmationReceipt: receipt}, Admission: &app.Admission{LauncherPath: admission.LauncherPath, RegistryPath: admission.RegistryPath, Target: admission.Target, Provider: admission.Provider, PackageDigest: admission.PackageDigest, InstalledTargetIdentity: admission.RecordID, Generation: admission.Generation, Lease: admission.Lease, Token: admission.Token}})
			if err != nil {
				t.Fatal(err)
			}
			workflowTopologyFixture(t, f, root, &plan.TopologyDecision{Decision: "no-split", Note: "Original reviewed responsibilities stay together"})
			if _, err := f.RequestWorkflowChoice(); err != nil {
				t.Fatal(err)
			}
			original, err := f.Show()
			if err != nil {
				t.Fatal(err)
			}
			candidate := workflowPlanDecisionFixture(t, f)
			if err != nil {
				t.Fatal(err)
			}
			if !native {
				if _, recorded, err := f.RecordedControl(candidate); err != nil || recorded {
					t.Fatal("prepared control must remain pending before the native response", recorded, err)
				}
				_, position, err := app.SaveOriginalCandidate(workflowPayloadDirectory(root, original.RunID, "control"), candidate)
				if err != nil || position != 1 {
					t.Fatal("original conversation candidate was not published", position, err)
				}
			}
			var nativeCandidate harness.NativeAnswerCandidate
			var nativePending []byte
			if native {
				job := filepath.Join(root, app.EngineNamespace, original.RunID, "jobs", "interaction")
				writeLiveNativePendingCLI(t, "dsh", filepath.Join(job, "interaction-pending.json"), `[{"connection":1,"request_id":"original-sdk-permission","method":"session/request_permission","status":"pending","summary":"Original isolated native tool operation","options":[{"optionId":"original-allow","kind":"allow_once"},{"optionId":"original-deny","kind":"reject_once"}]}]`)
				if !harness.NativeJobAlive(job) {
					t.Fatal("isolated real fixture process identity was not accepted by the native owner")
				}
				var output, diagnostics bytes.Buffer
				if code := Run("formal-gates", []string{"native", "respond", "--root", root, "--run", "1", "--question", "1", "--choice", "1"}, IO{Application: testDependencies(), Services: testExecutionServices(), Stdout: &output, Stderr: &diagnostics}); code != 0 {
					t.Fatal("original native candidate preparation failed", diagnostics.String())
				}
				paths, err := filepath.Glob(filepath.Join(job, "input-payloads", "*", "decisions", "payload-*"))
				if err != nil || len(paths) != 1 {
					t.Fatal(paths, err)
				}
				decision, err := harness.ReadNativeDecisionMaterial(paths[0])
				if err != nil {
					t.Fatal(err)
				}
				nativeCandidate = decision.NativeAnswerCandidate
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
			if _, err := io.WriteString(request, "ready\n"); err != nil {
				t.Fatal(err)
			}
			if err := request.Close(); err != nil {
				t.Fatal(err)
			}
			body, readErr := io.ReadAll(reader)
			waitErr := command.Wait()
			waited = true
			if readErr != nil || waitErr != nil {
				t.Fatalf("actual SDK control chain: %v %v\n%s\n%s", readErr, waitErr, body, diagnostics.String())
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
					var result struct{ NestedInfo struct{ Name, Code string } }
					if err := json.NewDecoder(bytes.NewReader(body)).Decode(&result); err != nil {
						t.Fatal("missing original SDK outcome", err)
					}
					path := filepath.Join(nativeCandidate.Directory, "interaction-answer.json")
					if result.NestedInfo.Name == "ApprovalError" && result.NestedInfo.Code == "APPROVAL_REJECTED" {
						var answer map[string]any
						if err := readJSONFileInto(path, &answer); err != nil || answer["request_id"] != "original-sdk-permission" || answer["connection"] != float64(1) ||
							answer["option"] != "original-deny" || answer["cancel"] != false || answer["confirmation"] != "host-permission" {
							t.Fatal("host rejection did not reach the original permission", answer, err)
						}
					} else if _, err := os.Stat(path); !os.IsNotExist(err) {
						t.Fatal("undecided native operation wrote an answer", err)
					}
				}
			} else {
				recordedControl, recorded, err := f.RecordedControl(candidate)
				if err != nil || recorded != want || want && (recordedControl.Status != "ACCEPTED" || recordedControl.Revision != original.Revision+1) {
					t.Fatal("original control receipt differs from the native response", recorded, recordedControl, err)
				}
				if !want && (after.Revision != original.Revision || !reflect.DeepEqual(after.PendingAsks, original.PendingAsks)) {
					t.Fatalf("refused proposal changed original revision/Asks: %d/%d", after.Revision, original.Revision)
				}
				for _, originalDecision := range candidate.Event.ControlDecisions() {
					request := string(originalDecision.Request)
					actual, err := recordedUserDecision(f, request)
					if err != nil || (actual != nil) != want {
						t.Fatalf("original request %s receipt: %+v err=%v", request, actual, err)
					}
					if !want {
						continue
					}
					if actual.EventID == "" || actual.EventID != recordedControl.EventID || actual.RequestID != request || actual.Choice != originalDecision.Choice || !reflect.DeepEqual(actual.Review, originalDecision.Review) ||
						actual.Revision != original.Revision+1 || actual.UserInput.Session != "isolated-native-control" || actual.UserInput.Action != "accept" ||
						actual.UserInput.Choice != "review-findings" || actual.UserInput.Text != "" || actual.UserInput.ContentDigest == "" {
						t.Fatalf("original request %s exact native receipt: %+v user=%+v", request, actual, actual.UserInput)
					}
					t.Logf("original request %s native receipt event=%s revision=%d session=%s choice=%s", request, actual.EventID, actual.Revision, actual.UserInput.Session, actual.Choice)
				}
				if want && after.Revision <= original.Revision {
					t.Fatalf("accepted grouped response did not advance: %d/%d", after.Revision, original.Revision)
				}
			}
			t.Log(string(body))
		})
	}
}
