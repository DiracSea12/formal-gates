package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"

	"formal-gates/internal/engine/definition"
	"formal-gates/internal/engine/facade"
	"formal-gates/internal/engine/protocol"
	"formal-gates/internal/engine/testkit"
	"formal-gates/internal/engine/vcs"
	"formal-gates/internal/engine/worker"
	"formal-gates/internal/harness"
	"formal-gates/internal/host"
	"formal-gates/internal/lifecycle"
	"formal-gates/internal/settings"
	"formal-gates/internal/validate"
)

func TestWorkflowNativeOperationRequiresItsOriginalAnswerReceipt(t *testing.T) {
	if testkit.RunNativePackageTest(t) {
		return
	}
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	t.Setenv("LOCALAPPDATA", filepath.Join(home, "AppData", "Local"))
	t.Setenv("APPDATA", filepath.Join(home, "AppData", "Roaming"))
	root := t.TempDir()
	f := startAdmittedEngineRun(t, root)
	run, err := f.Show()
	if err != nil {
		t.Fatal(err)
	}
	job := filepath.Join(root, facade.EngineNamespace, run.RunID, "jobs", "original-permission")
	mustWriteCLI(t, filepath.Join(job, "interaction-pending.json"), `[{"connection":1,"request_id":"original-permission","method":"session/request_permission","status":"pending","options":[{"optionId":"original-allow","kind":"allow_once"},{"optionId":"original-deny","kind":"reject_once"}]}]`)
	facts, _ := json.Marshal(map[string]any{"pid": os.Getpid(), "started_at": dshFixtureStartedAt})
	mustWriteCLI(t, filepath.Join(job, "process.json"), string(facts))
	var output, diagnostics bytes.Buffer
	if code := Run("formal-gates", []string{"native", "respond", "--root", root, "--run", "1", "--question", "1", "--choice", "1"}, IO{Stdout: &output, Stderr: &diagnostics}); code != 0 {
		t.Fatal(diagnostics.String())
	}
	paths, err := filepath.Glob(filepath.Join(job, "input-payloads", "*", "decisions", "payload-*"))
	if err != nil || len(paths) != 1 {
		t.Fatal(paths, err)
	}
	candidate, err := harness.ReadNativeAnswerCandidate(paths[0])
	if err != nil {
		t.Fatal(err)
	}
	original, err := os.ReadFile(filepath.Join(job, "interaction-pending.json"))
	if err != nil {
		t.Fatal(err)
	}
	calls := 0
	streams := IO{Context: context.Background(), nativeControl: func(_ context.Context, request any) (json.RawMessage, error) {
		calls++
		arguments := request.(map[string]any)
		material, ok := arguments["material"].(string)
		actual, readErr := harness.ReadNativeAnswerCandidate(material)
		if arguments["root"] != root || arguments["run"] != 1 || !ok || readErr != nil || !reflect.DeepEqual(actual, candidate) {
			t.Error("operation lost original saved decision identity", arguments)
		}
		return json.RawMessage(`{"isError":false,"accepted":true}`), nil
	}}
	receipt, err := executeWorkflowNativeAnswer(streams, root, run, candidate)
	if err == nil || !strings.Contains(err.Error(), "NATIVE_ANSWER_UNACCEPTED") || calls != 1 || receipt.Status != "" {
		t.Fatal("unrecorded host success became an answer", calls, receipt, err)
	}
	after, err := os.ReadFile(filepath.Join(job, "interaction-pending.json"))
	if err != nil || !bytes.Equal(original, after) {
		t.Fatal("unrecorded success changed original pending", err)
	}
	if _, err := os.Stat(filepath.Join(job, "interaction-answer.json")); !os.IsNotExist(err) {
		t.Fatal("unrecorded success wrote an answer", err)
	}
}

func TestWorkflowConsumerLeavesOriginalRouteForConversation(t *testing.T) {
	if testkit.RunNativePackageTest(t) {
		return
	}
	root := t.TempDir()
	f := startAdmittedEngineRun(t, root)
	workflowTopologyFixture(t, f, root, &protocol.TopologyDecision{Decision: "no-split", Note: "Keep the reviewed command responsibilities together"})
	if requested, err := f.RequestWorkflowChoice(); err != nil || !requested {
		t.Fatal("original route request was not published", requested, err)
	}
	original, err := f.Show()
	if err != nil || len(original.PendingAsks) != 1 || original.PendingAsks[0].Control != protocol.ControlSelectRoute {
		t.Fatal("fixture did not reach the original route Ask", err)
	}
	want, err := f.PrepareControl(facade.ControlInput{Ask: 1, Choice: "approve", Reason: "Confirm the current saved configuration and reviewed development plan."})
	if err != nil {
		t.Fatal(err)
	}
	denied := errors.New("current host declined the original plan")
	calls := 0
	streams := IO{Context: context.Background(), Stdout: io.Discard, Stderr: io.Discard, confirmation: func(value any) error {
		calls++
		candidate, ok := value.(facade.ControlCandidate)
		if !ok || candidate.Run.Revision != original.Revision || candidate.Event.Decide == nil || string(candidate.Event.Decide.Request) != original.PendingAsks[0].RequestID || !reflect.DeepEqual(candidate.DevelopmentPlan, want.DevelopmentPlan) || !reflect.DeepEqual(candidate.Event.Decide.Review.Route, want.Event.Decide.Review.Route) {
			t.Error("host received a different original route or development plan")
		}
		return denied
	}}
	result, err := consumeWorkflow(streams, f, root, original.RunID)
	if err != nil || calls != 0 || result.Boundary != "ASK" {
		t.Fatalf("consumer did not preserve the conversation choice: calls=%d boundary=%s err=%v", calls, result.Boundary, err)
	}
	after, err := f.Show()
	if err != nil || after.Revision != original.Revision || !reflect.DeepEqual(after.PendingAsks, original.PendingAsks) {
		t.Fatal("denied approval changed the original pending plan", err)
	}
}

func TestWorkflowDriveWithoutRequestPermissionKeepsOriginalControl(t *testing.T) {
	if testkit.RunNativePackageTest(t) {
		return
	}
	for _, descriptor := range host.All() {
		if !descriptor.Installable || descriptor.ID == host.Codex {
			continue
		}
		platform := descriptor.InstallName
		t.Run(platform, func(t *testing.T) {
			root := t.TempDir()
			target := installConfirmationHost(t, root, platform)
			admission, err := validate.ResolveEngineAdmission(root, target)
			if err != nil {
				t.Fatal(err)
			}
			receipt := writerIntakeReceipt(t, root)
			cliStartRepo(t, root)
			base := strings.TrimSpace(cliGit(t, root, "rev-parse", "HEAD"))
			f, _, err := facade.Start(facade.StartOptions{Root: root, ArtifactRoot: root, VCSRunner: vcs.ExecRunner{}, Request: facade.StartRequest{
				RunID: "native-control", BaseSnapshot: base, Provider: admission.Provider, DefinitionSource: facade.DefaultDefinitionSource, DefinitionDigest: definition.WorkflowDefinitionDigest, IntakeConfirmationReceipt: receipt,
			}, Admission: &facade.Admission{RegistryPath: admission.RegistryPath, Target: admission.Target, Provider: admission.Provider, PackageDigest: admission.PackageDigest, InstalledTargetIdentity: admission.RecordID, Generation: admission.Generation, Lease: admission.Lease, Token: admission.Token}})
			if err != nil {
				t.Fatal(err)
			}
			workflowTopologyFixture(t, f, root, &protocol.TopologyDecision{Decision: "no-split", Note: "Original reviewed responsibilities stay together"})
			if _, err := f.RequestWorkflowChoice(); err != nil {
				t.Fatal(err)
			}
			original, err := f.Show()
			if err != nil || len(original.PendingAsks) != 1 || original.PendingAsks[0].Control != protocol.ControlSelectRoute {
				t.Fatal("not at original route", err)
			}
			ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
			defer cancel()
			refusal := errors.New("host refused the later original candidate")
			calls := 0
			_, err = callConfirmationTool("drive", mustJSON(t, map[string]any{"root": root, "run": 1}), IO{Context: ctx}, func(value any) error {
				calls++
				candidate, ok := value.(facade.ControlCandidate)
				if !ok || candidate.Event.Decide == nil || string(candidate.Event.Decide.Request) != original.PendingAsks[0].RequestID {
					t.Error("callback did not receive original later candidate")
				}
				return refusal
			}, root, target)
			after, readErr := f.Show()
			if calls != 0 || err != nil || readErr != nil || after.Revision != original.Revision || !reflect.DeepEqual(after.PendingAsks, original.PendingAsks) {
				t.Fatalf("drive admission replaced later specific approval: calls=%d err=%v read=%v revision=%d/%d", calls, err, readErr, after.Revision, original.Revision)
			}
		})
	}
}

func TestWorkflowPendingBusinessChoiceDoesNotConsumeHostApproval(t *testing.T) {
	if testkit.RunNativePackageTest(t) {
		return
	}
	for _, semantic := range []bool{false, true} {
		t.Run(fmt.Sprintf("semantic=%t", semantic), func(t *testing.T) {
			root := t.TempDir()
			f := startAdmittedEngineRun(t, root)
			if semantic {
				request, err := f.PrepareControl(facade.ControlInput{Request: protocol.ControlAbort})
				if err != nil {
					t.Fatal(err)
				}
				if _, _, err := f.SubmitUserControl(request, func(any) error { return nil }); err != nil {
					t.Fatal(err)
				}
			} else {
				workflowTopologyFixture(t, f, root, &protocol.TopologyDecision{Decision: "no-split", Note: "Keep the reviewed responsibilities together"})
				if _, err := f.RequestWorkflowChoice(); err != nil {
					t.Fatal(err)
				}
			}
			original, err := f.Show()
			if err != nil || len(original.PendingAsks) != 1 {
				t.Fatal("original control was not published", err)
			}
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			streams := IO{Context: ctx, Stderr: io.Discard}
			calls := 0
			if semantic {
				streams.nativeForm = func(value any) error {
					calls++
					value.(*harness.Form).Content = json.RawMessage(`{"choice":"abort","reason":"Original user response arrived after cancellation"}`)
					cancel()
					return nil
				}
			} else {
				streams.confirmation = func(any) error { calls++; cancel(); return nil }
			}
			if changed, err := confirmWorkflowPendingAsk(streams, f, root, original); changed || err != nil || calls != 0 {
				t.Fatal("host permission was consumed for an undecided chat choice", changed, calls, err)
			}
			after, err := f.Show()
			if err != nil || after.Revision != original.Revision || !reflect.DeepEqual(after.PendingAsks, original.PendingAsks) {
				t.Fatal("late approval changed the original control", err)
			}
		})
	}
}

func TestWorkflowRecoveryKeepsItsOriginalConversationChoice(t *testing.T) {
	if testkit.RunNativePackageTest(t) {
		return
	}
	root := t.TempDir()
	f := startAdmittedEngineRun(t, root)
	run, err := f.Drive()
	if err != nil || len(run.WorkerMaterials) != 1 {
		t.Fatal("original worker was not issued", err)
	}
	var action, provider string
	for id, reference := range run.WorkerMaterials {
		action = id
		var material worker.Material
		if err := readJSONFileInto(reference.Path, &material); err != nil {
			t.Fatal(err)
		}
		provider = material.Input.Provider
	}
	spawn, err := protocol.NewSpawnReceiptEvent("interrupted-native-review", action, provider, "interrupted-original-session", protocol.SpawnStatusSpawned)
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err := f.Submit(spawn); err != nil {
		t.Fatal(err)
	}
	failure, err := protocol.NewWorkerResultEvent("interrupted-original-result", action, provider, protocol.OutcomeRuntimeError, "original-interruption-evidence", "USER_ACTION_REQUIRED")
	if err != nil {
		t.Fatal(err)
	}
	failure.Result.InterruptionReason = "Original native interaction needs a recovery choice."
	_, original, err := f.Submit(failure)
	if err != nil {
		t.Fatal(err)
	}
	if err := lifecycle.ObserveNativeCompletion(root, original.RunID, action, provider, "interrupted-original-session"); err != nil {
		t.Fatal(err)
	}
	for _, edge := range []string{protocol.LifecycleStart, protocol.LifecycleStop} {
		event, err := protocol.NewLifecycleEventEvent(protocol.EventID("interrupted:"+edge), provider, "interrupted-original-session", edge)
		if err != nil {
			t.Fatal(err)
		}
		if _, original, err = f.Submit(event); err != nil {
			t.Fatal(err)
		}
	}
	if err != nil || len(original.PendingAsks) != 1 || original.PendingAsks[0].Control != protocol.ControlRecovery {
		t.Fatal("original interruption did not publish its recovery obligation", err, original.PendingAsks, original.RecoveryRecords)
	}
	requested, err := f.PendingUserControlRequest(original.PendingAsks[0].RequestID)
	if err != nil || requested {
		t.Fatal("automatic recovery was mistaken for a direct user request", requested, err)
	}
	cancelled := errors.New("user cancelled original recovery choices")
	calls := 0
	streams := IO{Context: context.Background(), Stderr: io.Discard, nativeForm: func(value any) error {
		calls++
		form := value.(*harness.Form)
		choice := form.RequestedSchema["properties"].(map[string]any)["choice"].(map[string]any)["enum"].([]string)
		if !reflect.DeepEqual(choice, []string{"resume", "fresh"}) {
			return errors.New("automatic recovery proactively offered protected operations")
		}
		return cancelled
	}}
	feedback, err := consumeWorkflow(streams, f, root, original.RunID)
	if err != nil || feedback.Boundary != "ASK" || calls != 0 {
		t.Fatal("recovery did not preserve the original chat choice", feedback.Boundary, calls, err)
	}
	_, err = consumeWorkflow(streams, f, root, original.RunID)
	if err != nil || calls != 0 {
		t.Fatal("consumer reopened a native form before the user chose an effect", calls, err)
	}
	after, err := f.Show()
	if err != nil || after.Revision != original.Revision || !reflect.DeepEqual(after.PendingAsks, original.PendingAsks) {
		t.Fatal("cancelled recovery changed the original obligation", err)
	}
}

func TestWorkflowFullTestPromptRetainsCompleteInvocation(t *testing.T) {
	invocation := facade.CheckInvocationFace{Tool: "command-shell", Arguments: []string{"-c", "echo 'sample input'"}, Command: "echo 'sample input'", WorkingDirectory: "project workspace", Environment: map[string]any{"LANG": "en UTF-8", "MODE": "explicit value"}, SourceIdentity: "original source", SourceDigest: "original source digest"}
	message, err := workflowFullTestMessage(invocation)
	if err != nil || !strings.Contains(message, `"-c" "echo 'sample input'"`) || !strings.Contains(message, "命令："+invocation.Command) || !strings.Contains(message, "执行工具："+invocation.Tool) || !strings.Contains(message, "工作目录："+invocation.WorkingDirectory) || strings.Contains(message, invocation.SourceIdentity) || strings.Contains(message, invocation.SourceDigest) || !strings.Contains(message, `LANG="en UTF-8"`) || !strings.Contains(message, `MODE="explicit value"`) || strings.Index(message, "LANG=") > strings.Index(message, "MODE=") || strings.Contains(message, "…") {
		t.Fatal("full-test prompt did not show its exact original executable request", message, err)
	}
	for _, command := range []string{strings.Repeat("complete command argument", 100), strings.Repeat("echo part\n", 20)} {
		invocation.Command = command
		message, err = workflowFullTestMessage(invocation)
		if err != nil || !strings.Contains(message, command) || strings.Contains(message, "…") {
			t.Fatal("chat presentation truncated the original full-test invocation", message, err)
		}
	}
}

func TestWorkflowConversationDecisionRejectsChangedConfiguration(t *testing.T) {
	if testkit.RunNativePackageTest(t) {
		return
	}
	root := t.TempDir()
	f := startAdmittedEngineRun(t, root)
	request, err := f.PrepareControl(facade.ControlInput{Request: protocol.ControlAbort})
	if err != nil {
		t.Fatal(err)
	}
	_, original, err := f.SubmitConversationControl(request)
	if err != nil {
		t.Fatal(err)
	}
	candidate, err := f.PrepareControl(facade.ControlInput{Ask: 1, Choice: "abort", Reason: "The user cancelled this original run in chat."})
	if err != nil {
		t.Fatal(err)
	}
	home, err := os.UserHomeDir()
	if err != nil {
		t.Fatal(err)
	}
	before := snapshotEngineRunTree(t, root, original.RunID)
	if _, err := settings.EditConfiguration(root, home, "project", original.Configuration.Name, nil, func(configuration *settings.Configuration) error {
		configuration.SetQAMode("blackbox", !configuration.QAModeEnabled("blackbox"))
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if _, _, err := f.SubmitConversationControl(candidate); err == nil {
		t.Fatal("the stale conversation decision changed the original configuration")
	}
	after, err := f.Show()
	if err != nil || after.Revision != original.Revision || !reflect.DeepEqual(after.PendingAsks, original.PendingAsks) || !reflect.DeepEqual(before, snapshotEngineRunTree(t, root, original.RunID)) {
		t.Fatal("the stale decision changed the original run", err)
	}
}

func TestWorkflowConversationPlanAcceptsItsOriginalCandidateOnce(t *testing.T) {
	if testkit.RunNativePackageTest(t) {
		return
	}
	root := t.TempDir()
	f := startAdmittedEngineRun(t, root)
	workflowTopologyFixture(t, f, root, &protocol.TopologyDecision{Decision: "no-split", Note: "Keep the reviewed command responsibilities together"})
	if requested, err := f.RequestWorkflowChoice(); err != nil || !requested {
		t.Fatal("original route request was not published", requested, err)
	}
	original, err := f.Show()
	if err != nil {
		t.Fatal(err)
	}
	calls := 0
	streams := IO{Context: context.Background(), Stderr: io.Discard, confirmation: func(any) error { calls++; return nil }}
	if changed, err := confirmWorkflowPendingAsk(streams, f, root, original); err != nil || changed || calls != 0 {
		t.Fatal("an automatic host approval consumed the conversation choice", changed, calls, err)
	}
	candidate, err := f.PrepareControl(facade.ControlInput{Ask: 1, Choice: "approve", Reason: "The user confirmed this exact reviewed plan in chat."})
	if err != nil || candidate.DevelopmentPlan == nil || candidate.Event.Decide == nil || string(candidate.Event.Decide.Request) != original.PendingAsks[0].RequestID {
		t.Fatal("the original plan was not retained", err)
	}
	accepted, _, err := f.SubmitConversationControl(candidate)
	if err != nil || accepted.Confirmation != "conversation" {
		t.Fatal("conversation approval did not accept the original plan", accepted, err)
	}
	reopened, err := facade.Open(root, original.RunID)
	if err != nil {
		t.Fatal(err)
	}
	current, err := reopened.Show()
	if err != nil || len(current.PendingAsks) != 0 || !current.Review.RouteConfirmed || !current.FlowProgress.PlanConfirmed {
		t.Fatal("the original approved plan did not survive reopen", err)
	}
	before := snapshotEngineRunTree(t, root, current.RunID)
	replay, _, err := reopened.SubmitConversationControl(candidate)
	if err != nil || !reflect.DeepEqual(accepted, replay) || !reflect.DeepEqual(before, snapshotEngineRunTree(t, root, current.RunID)) || calls != 0 {
		t.Fatal("reentry repeated the original plan or requested a native form", calls, err)
	}
}

func TestWorkflowConversationPlanRejectsChangedConfiguration(t *testing.T) {
	if testkit.RunNativePackageTest(t) {
		return
	}
	root := t.TempDir()
	f := startAdmittedEngineRun(t, root)
	workflowTopologyFixture(t, f, root, &protocol.TopologyDecision{Decision: "no-split", Note: "Keep the reviewed command responsibilities together"})
	if requested, err := f.RequestWorkflowChoice(); err != nil || !requested {
		t.Fatal("original route request was not published", requested, err)
	}
	original, err := f.Show()
	if err != nil {
		t.Fatal(err)
	}
	candidate, err := f.PrepareControl(facade.ControlInput{Ask: 1, Choice: "approve", Reason: "The user confirmed this exact plan and configuration."})
	if err != nil || candidate.DevelopmentPlan == nil {
		t.Fatal("no exact displayed plan", err)
	}
	home, err := os.UserHomeDir()
	if err != nil {
		t.Fatal(err)
	}
	before := snapshotEngineRunTree(t, root, original.RunID)
	_, err = settings.EditConfiguration(root, home, "project", original.Configuration.Name, nil, func(configuration *settings.Configuration) error {
		configuration.SetQAMode("blackbox", !configuration.QAModeEnabled("blackbox"))
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err := f.SubmitConversationControl(candidate); err == nil {
		t.Fatal("the old candidate accepted a changed saved configuration")
	}
	saved, err := facade.StartConfiguration(root, original.Configuration.Name)
	if err != nil || reflect.DeepEqual(saved.Configuration, original.Configuration.Configuration) {
		t.Fatal("the concurrent configuration edit was not saved", err)
	}
	after, err := f.Show()
	if err != nil || after.Revision != original.Revision || !reflect.DeepEqual(after.PendingAsks, original.PendingAsks) || !reflect.DeepEqual(before, snapshotEngineRunTree(t, root, original.RunID)) {
		t.Fatal("stale approval changed the original pending plan", err)
	}
}

func TestWorkflowConsumerLeavesChildRouteForConversation(t *testing.T) {
	if testkit.RunNativePackageTest(t) {
		return
	}
	root := t.TempDir()
	mustWriteCLI(t, filepath.Join(root, "README.md"), "independent command components\n")
	runner := vcs.ExecRunner{}
	for _, args := range [][]string{{"init", "-q"}, {"add", "README.md"}, {"-c", "user.name=Command Test", "-c", "user.email=command@example.invalid", "commit", "-qm", "command contracts"}} {
		if _, err := runner.Run(root, "git", args...); err != nil {
			t.Fatal(err)
		}
	}
	base, err := runner.Run(root, "git", "rev-parse", "HEAD")
	if err != nil {
		t.Fatal(err)
	}
	f := startAdmittedEngineRun(t, root, strings.TrimSpace(base))
	workflowSplitFixture(t, f, root)
	parent, err := f.Show()
	if err != nil || len(parent.SliceChildren) != 2 {
		t.Fatal("original split did not create children", err)
	}
	children := map[string]facade.Run{}
	for _, id := range parent.SliceChildren {
		child, err := facade.Open(root, id)
		if err != nil {
			t.Fatal(err)
		}
		if requested, err := child.RequestWorkflowChoice(); err != nil || !requested {
			t.Fatal("original child route was not requested", requested, err)
		}
		if _, err := child.Drive(); err != nil {
			t.Fatal(err)
		}
		children[id], err = child.Show()
		if err != nil {
			t.Fatal(err)
		}
	}
	var mu sync.Mutex
	seen := map[string]bool{}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	streams := IO{Context: ctx, Stdin: strings.NewReader(""), Stdout: io.Discard, Stderr: io.Discard, confirmation: func(value any) error {
		candidate, ok := value.(facade.ControlCandidate)
		if !ok {
			return errors.New("host received no original candidate")
		}
		mu.Lock()
		defer mu.Unlock()
		original, exists := children[candidate.Run.RunID]
		if !exists || candidate.Run.Revision != original.Revision || candidate.Event.Decide == nil || string(candidate.Event.Decide.Request) != original.PendingAsks[0].RequestID || candidate.DevelopmentPlan == nil {
			t.Error("recursive consumer confused the parent and child control identities")
		}
		seen[candidate.Run.RunID] = true
		return errors.New("current host declined the child plan")
	}}
	result, err := consumeWorkflow(streams, f, root, parent.RunID)
	if err != nil || result.Boundary != "ASK" {
		t.Fatal("recursive consumer lost its actual pending child boundary", result.Boundary, err)
	}
	if len(seen) != 0 {
		t.Fatal("a child route consumed native approval before its conversation choice")
	}
	for id, original := range children {
		child, err := facade.Open(root, id)
		if err != nil {
			t.Fatal(err)
		}
		after, err := child.Show()
		if err != nil || after.Revision != original.Revision || !reflect.DeepEqual(after.PendingAsks, original.PendingAsks) {
			t.Fatal("child refusal changed its original plan", id, err)
		}
	}
}
