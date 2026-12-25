package app

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"formal-gates/internal/engine/definition"
	"formal-gates/internal/engine/plan"
	"formal-gates/internal/engine/review"
	"formal-gates/internal/engine/testkit"
	"formal-gates/internal/engine/vcs"
	"formal-gates/internal/engine/workflow"
	"formal-gates/internal/harness"
	"formal-gates/internal/host"
	"formal-gates/internal/settings"
)

func dshCommandAuthority(t *testing.T, editChecks bool) (OwnerBinding, host.Call) {
	t.Helper()
	transcript := filepath.Join(t.TempDir(), "controller.jsonl")
	if err := os.WriteFile(transcript, nil, 0600); err != nil {
		t.Fatal(err)
	}
	owner := OwnerBinding{Session: "controller-session", Transcript: transcript, Provider: host.DeepSeek}
	policy := filepath.Join(filepath.Dir(transcript), "permissions.json")
	if err := writeJSONAtomic(policy, map[string]any{"session": owner.Session, "transcript": transcript, "mode": "danger-full-access", "pid": os.Getpid()}); err != nil {
		t.Fatal(err)
	}
	caller := host.Call{Provider: owner.Provider, Session: owner.Session, Turn: "controller-turn", CallID: "controller-dispatch", DirectCommands: true, DirectEditChecks: editChecks,
		Owner: host.CallOwner{Transcript: transcript}, NativeCommandPolicy: policy}
	return owner, caller
}

func controllerCommandRunner(t *testing.T, work *plan.GranularityReview, editChecks bool) (*validationDriver, host.Call, workflow.ExecutionOperation) {
	t.Helper()
	d, owner, caller := dshControlledDevelopment(t, work, editChecks)
	action, _ := d.action(definition.HandlerDevelopmentBatch)
	operation, err := d.f.prepareExecution(t.Context(), action, Session{Provider: owner.Provider, Parent: owner.Session, Caller: caller})
	if err != nil || operation == nil {
		t.Fatalf("could not dispatch the cross-host runner: %+v %v", operation, err)
	}
	d.submit(executionEvent(t, executionStarted(t, *operation)))
	return d, caller, *operation
}

// dshControlledDevelopment is a run controlled by a full-access DSH parent
// whose development duty, configured for a Codex runner, is ready to issue.
func dshControlledDevelopment(t *testing.T, work *plan.GranularityReview, editChecks bool, gates ...string) (*validationDriver, OwnerBinding, host.Call) {
	t.Helper()
	requireEndToEnd(t)
	root := testkit.ShortRoot(t)
	testkit.ConfigureNativePaths(t, root, host.DeepSeek, host.Codex)
	base := snapshotRepoCommits(t, root)[0]
	owner, caller := dshCommandAuthority(t, editChecks)
	intake, err := prepareIdentifiedIntake(t, root, "requirements.md", "", nil, true)
	if err != nil {
		t.Fatal(err)
	}
	ensureEditableConfiguration(t, root)
	f, run, err := startWithSelectedIntake(t, StartOptions{
		Root: root, ArtifactRoot: root, Capacity: 16, Owner: owner,
		Admission: testAdmission(t, root, "candidate", "sha256:package", host.DeepSeek),
		Request:   StartRequest{RunID: "controller-writes", Provider: host.DeepSeek, BaseSnapshot: base, IntakeConfirmationReceipt: intake.IntakeCandidate},
	})
	if err != nil {
		t.Fatal(err)
	}
	d := &validationDriver{t: t, f: f, run: run, revision: intake.Revision, provider: host.DeepSeek, git: f.vcs}
	f.dependencies.NativeExecutionBinding = harness.NativeBinding
	d.drive()
	for _, stage := range []review.Action{review.ProductReview, review.StartReadiness} {
		for action, pending := range d.run.PendingActions {
			if pending.ReviewSeries == stage {
				session := Session{Provider: owner.Provider, Parent: owner.Session, Caller: caller, NativeStart: func() bool { return true }, ReceiveOperations: func() bool { return true }}
				if op, err := f.prepareExecution(t.Context(), action, session); err != nil || op == nil {
					t.Fatalf("could not dispatch the review fixture's original task: %+v %v", op, err)
				}
			}
		}
		submitPreDevelopmentReview(t, d, work, stage)
		d.drive()
	}
	d.confirmRoute(routeDecisionForGates(append([]string{"quality"}, gates...)))
	d.drive()
	home, err := os.UserHomeDir()
	if err != nil {
		t.Fatal(err)
	}
	if _, err := settings.EditConfiguration(root, home, "project", driverState(t, d).ConfigurationName(), nil, func(config *settings.Configuration) error {
		config.Execution = map[string]settings.ExecutionChoice{"development": {Provider: host.Codex}, "qa-blackbox": {Provider: host.Codex}}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	d.reopen()
	f = d.f
	d.drive()
	f.dependencies.NativeConfigRoot = func(string, settings.Values) (string, error) { return home, nil }
	f.dependencies.NativeExecutionBinding = harness.NativeBinding
	return d, owner, caller
}

func TestControllerCommandHookUsesClaimedWorkerWriteAuthority(t *testing.T) {
	d, caller, operation := controllerCommandRunner(t, commandPlan(), false)
	f, root := d.f, d.f.root
	owner := OwnerBinding{Session: caller.Session, Transcript: caller.Owner.Transcript, Provider: caller.Provider}
	transcript := owner.Transcript
	action := operation.Material.ActionID
	request := fixtureNativeRequest(t, operation)
	deps := f.dependencies
	const developer = "original-runner-session"
	deps.NativeStartVerifier = func(provider, directory string, _ workflow.NativeHandle, _ []byte) (string, error) {
		if provider != installProvider(operation.Provider) || !vcs.SamePath(directory, operation.Directory) {
			return "", fmt.Errorf("another worker supplied the write identity: %s %s", provider, directory)
		}
		return developer, nil
	}

	claim := func(workerCall, command string) workflow.HostActionIntent {
		t.Helper()
		access, err := deps.AdmitWorkspaceExecution(operation.Directory, request)
		if err != nil || access.NativeCommand == nil {
			t.Fatalf("signed runner cannot issue its original command: %v", err)
		}
		_, err = access.NativeCommand(workerCall, command)
		access.Release()
		if err != nil {
			t.Fatal(err)
		}
		for _, intent := range driverState(t, d).NativeCommandIntents(owner.Provider, owner.Session) {
			if intent.NativeCommand.WorkerCall != workerCall {
				continue
			}
			claimed, err := f.ClaimNativeCommand(intent.ActionID, caller)
			if err != nil || claimed == nil || *claimed.NativeCommand != *intent.NativeCommand || claimed.Delivery.NativeCall != caller.CallID+":"+intent.ActionID {
				t.Fatalf("claimed a different command: %+v %v", claimed, err)
			}
			return *claimed
		}
		t.Fatal("original native command has no pending intent")
		return workflow.HostActionIntent{}
	}
	check := func(name, provider string, intent workflow.HostActionIntent, overrides map[string]any, want, reason string) {
		t.Helper()
		payload := map[string]any{"cwd": operation.Workspace, "native_command_root": root, "session_id": owner.Session,
			"transcript_path": transcript, "tool_use_id": intent.Delivery.NativeCall, "tool_name": "pwsh",
			"tool_input": map[string]any{"command": intent.NativeCommand.Command, "workdir": operation.Workspace}}
		for key, value := range overrides {
			payload[key] = value
		}
		body, err := json.Marshal(payload)
		if err != nil {
			t.Fatal(err)
		}
		decision, err := Hook(deps, body, provider)
		if err != nil || decision.PermissionDecision != want || !strings.Contains(decision.PermissionDecisionReason, reason) {
			t.Fatalf("%s: wanted %s %q, got %+v %v", name, want, reason, decision, err)
		}
	}
	const write = "echo edited > app.go"
	edit := claim("edit", write)
	workspace := operation.Workspace
	check("same shell command under another call ID", host.DeepSeek, edit, map[string]any{"tool_use_id": "manual-edit"}, "deny", "main agent")
	check("no native call ID", host.Codex, edit, map[string]any{"tool_use_id": ""}, "deny", "main agent")
	check("different source session", host.DeepSeek, edit, map[string]any{"session_id": "other-session"}, "deny", "main agent")
	check("missing source transcript", host.DeepSeek, edit, map[string]any{"transcript_path": ""}, "deny", "main agent")
	wrongDirectory := t.TempDir()
	check("changed workdir", host.DeepSeek, edit, map[string]any{"tool_input": map[string]any{"command": write, "workdir": wrongDirectory}}, "deny", "original command or workspace")
	check("changed cwd", host.DeepSeek, edit, map[string]any{"cwd": wrongDirectory}, "deny", "original command or workspace")
	check("changed command", host.DeepSeek, edit, map[string]any{"tool_input": map[string]any{"command": "echo edited > other.go", "workdir": workspace}}, "deny", "original command or workspace")
	frozen := claim("frozen", "echo edited > requirements.md")
	check("frozen requirement", host.DeepSeek, frozen, nil, "deny", "FROZEN_MATERIAL")
	otherRoot := t.TempDir()
	writeCurrentHookFixture(t, otherRoot, "other-run", true, true, transcript, owner.Session)
	other := claim("other-workspace", fmt.Sprintf("echo edited > '%s'", filepath.Join(otherRoot, "app.go")))
	check("another active workspace", host.DeepSeek, other, nil, "deny", "main agent")
	temp := claim("scratch-file", fmt.Sprintf("echo edited > '%s'", filepath.Join(wrongDirectory, "scratch.txt")))
	check("ordinary temporary file", host.DeepSeek, temp, nil, "allow", "")
	requestPath := filepath.Join(operation.Directory, "native-request.json")
	if err := os.WriteFile(requestPath, append(slices.Clone(operation.Request), '\n'), 0600); err != nil {
		t.Fatal(err)
	}
	check("changed request digest", host.DeepSeek, edit, nil, "deny", "original execution request")
	if err := os.WriteFile(requestPath, operation.Request, 0600); err != nil {
		t.Fatal(err)
	}
	for range 2 {
		check("claimed developer write", host.DeepSeek, edit, nil, "allow", "issued developer")
	}
	state := driverState(t, d)
	key := vcs.CanonicalPath(filepath.Join(workspace, "app.go"))
	if want := (workflow.WorkspaceWriter{ActionID: action, Session: developer, Developer: true}); !slices.Equal(state.WorkspaceWrites[key], []workflow.WorkspaceWriter{want}) {
		t.Fatalf("write was not recorded exactly once for the issued worker: %+v", state.WorkspaceWrites)
	}
	if changed, err := f.engine.CompleteNativeCommand(edit, "source-result", json.RawMessage(`{}`)); err != nil || !changed {
		t.Fatalf("original command did not complete: %v %v", changed, err)
	}
	check("completed command", host.DeepSeek, edit, nil, "deny", "main agent")
	stale := claim("stopped", write)
	decideAbort(t, f)
	check("claimed command after cancellation", host.DeepSeek, stale, nil, "deny", "no current claimed writing authority")
}
