package app

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"formal-gates/internal/engine/testkit"
	"formal-gates/internal/engine/vcs"
	"formal-gates/internal/engine/workflow"
	"formal-gates/internal/harness"
	"formal-gates/internal/host"
	"formal-gates/internal/settings"
)

const codexShellThread = "019a0000-0000-7000-8000-00000000c0de"

// codexShellCaller records the Codex main session's running turn with the
// given permission profile under the configuration root the run froze, and
// returns the caller a process started through that session's shell
// identifies from its environment: no lent sandbox. The shell's own HOME and
// CODEX_HOME name another root.
func codexShellCaller(t *testing.T, f *Application, profile string) host.Call {
	t.Helper()
	f.dependencies.NativeConfigRoot = harness.NativeConfigRoot
	snapshot, err := f.engine.Load()
	if err != nil {
		t.Fatal(err)
	}
	home, err := harness.NativeConfigRoot(host.Codex, stateSettings(snapshot.State).Values)
	if err != nil {
		t.Fatal(err)
	}
	elsewhere := t.TempDir()
	t.Setenv("HOME", elsewhere)
	t.Setenv("USERPROFILE", elsewhere)
	t.Setenv("CODEX_HOME", filepath.Join(elsewhere, ".codex"))
	if environment, err := harness.NativeConfigRoot(host.Codex, settings.Values{}); err != nil || vcs.SamePath(environment, home) {
		t.Fatalf("the shell environment names the run's configuration root %s: %v", home, err)
	}
	directory := filepath.Join(home, "sessions", "2026", "12", "10")
	if err := os.MkdirAll(directory, 0700); err != nil {
		t.Fatal(err)
	}
	var rollout strings.Builder
	for _, record := range []map[string]any{
		{"type": "session_meta", "payload": map[string]any{"id": codexShellThread, "session_id": codexShellThread, "source": "vscode"}},
		{"type": "event_msg", "payload": map[string]any{"type": "task_started", "turn_id": "shell-turn"}},
		{"type": "turn_context", "payload": map[string]any{"turn_id": "shell-turn", "model": "original-model", "approval_policy": "on-request", "permission_profile": json.RawMessage(profile)}},
	} {
		body, err := json.Marshal(record)
		if err != nil {
			t.Fatal(err)
		}
		rollout.Write(append(body, '\n'))
	}
	if err := os.WriteFile(filepath.Join(directory, "rollout-2026-12-10T08-00-00-"+codexShellThread+".jsonl"), []byte(rollout.String()), 0600); err != nil {
		t.Fatal(err)
	}
	return host.Call{Provider: host.Codex, Session: codexShellThread, Shell: true}
}

// codexWorkspaceWrite is the Codex workspace-write sandbox: writes only
// beneath the project, network off.
func codexWorkspaceWrite(root string) string {
	body, _ := json.Marshal(map[string]any{"type": "managed", "network": "restricted", "file_system": map[string]any{"type": "restricted", "entries": []any{
		map[string]any{"path": map[string]any{"type": "special", "value": map[string]string{"kind": "root"}}, "access": "read"},
		map[string]any{"path": map[string]any{"type": "path", "path": root}, "access": "write"},
	}}})
	return string(body)
}

func TestConfinedShellAdmitsInputAndLeavesExecutionToTheMCPEntry(t *testing.T) {
	f, session := ownedExecutionApplication(t, codexShellThread, host.Codex)
	shell := session
	shell.Caller = codexShellCaller(t, f, codexWorkspaceWrite(f.root))
	mcp := session
	mcp.Caller = shell.Caller
	mcp.Caller.Shell = false
	mcp.Caller.Sandbox = codexLentShell(`{"permissionProfile":{"type":"managed","network":"restricted"}}`, filepath.Join(t.TempDir(), "codex.exe"))
	original := onlyExecution(t, executionAdvance(t, f, mcp))

	result, err := f.AdmitAndAdvance(context.Background(), shell, executionEvent(t, executionStarted(t, original)))
	var confined ShellConfinement
	if !errors.As(err, &confined) || confined != (ShellConfinement{Provider: host.Codex, Root: f.root, RunID: f.runID}) {
		t.Fatalf("a confined Codex shell was not returned to the MCP entry: %v", err)
	}
	descriptor, _ := host.Lookup(host.Codex)
	if !strings.HasPrefix(err.Error(), "HOST_SANDBOX_CONFINED: ") || !strings.HasSuffix(err.Error(), ". "+descriptor.ParentEntry(f.root, f.runID)) {
		t.Fatalf("the boundary does not name the Codex parent entry for the original run: %q", err)
	}
	if !result.Admitted || result.Acceptance == nil || result.Acceptance.Status != "ACCEPTED" || result.Run.RunID != f.runID {
		t.Fatalf("the confined shell's own input was not admitted: %+v %+v", result.Acceptance, result.Run.RunID)
	}
	if len(result.Operations) != 0 || len(result.Blocked) != 0 || len(result.Run.PendingAsks) != 0 || len(result.Run.ExecutionOutages) != 0 {
		t.Fatalf("a confined shell dispatched work or recorded a failure: operations=%+v blocked=%+v asks=%+v outages=%+v", result.Operations, result.Blocked, result.Run.PendingAsks, result.Run.ExecutionOutages)
	}
	after, err := f.Show()
	if err != nil {
		t.Fatal(err)
	}
	if after.Revision != result.Acceptance.Revision || len(after.PendingAsks) != 0 {
		t.Fatalf("a confined shell advanced the run beyond its own input: accepted=%d after=%d", result.Acceptance.Revision, after.Revision)
	}
	repeated, err := f.AdmitAndAdvance(context.Background(), shell)
	if !errors.As(err, &confined) || repeated.Run.Revision != after.Revision || len(repeated.Operations) != 0 {
		t.Fatalf("a confined shell drive advanced the run: %v %+v", err, repeated.Operations)
	}

	metadataCall := shell.Caller
	metadataCall.Shell = false
	if err := f.ConfinedShell(metadataCall); err != nil {
		t.Fatalf("a tool call from the same restricted session was treated as its shell: %v", err)
	}
	if observed := onlyExecution(t, executionAdvance(t, f, mcp)); observed.Kind != workflow.ExecutionObserve || observed.Ref != original.Ref {
		t.Fatalf("the MCP call holding the lent sandbox did not continue the original work: %+v", observed)
	}
}

func TestUnconfinedShellContinuesTheRun(t *testing.T) {
	f, session := ownedExecutionApplication(t, codexShellThread, host.Codex)
	session.Caller = codexShellCaller(t, f, `{"type":"disabled"}`)
	if start := onlyExecution(t, executionAdvance(t, f, session)); start.Kind != workflow.ExecutionStart {
		t.Fatalf("an unconfined Codex shell did not continue the run: %+v", start)
	}
}

func TestShellOfAHostThatLendsNoSandboxContinuesTheRun(t *testing.T) {
	f, session := executionApplication(t, host.Claude, host.Claude)
	session.Caller = host.Call{Provider: host.Claude, Session: originalParentSession, Shell: true}
	f.dependencies.NativeConfigRoot = func(string, settings.Values) (string, error) {
		t.Error("a host that lends no sandbox had its grant read")
		return "", nil
	}
	if start := onlyExecution(t, executionAdvance(t, f, session)); start.Kind != workflow.ExecutionStart {
		t.Fatalf("a Claude shell did not continue the run: %+v", start)
	}
}

func TestShellReadsRetiredRunButCannotFinishPendingCleanup(t *testing.T) {
	d := startValidationDriver(t, nil)
	abortRun(t, d)
	d.drive()
	if _, err := d.f.Drive(); err != nil {
		t.Fatal(err)
	}
	f := d.f
	home := t.TempDir()
	reads := 0
	f.dependencies.NativeConfigRoot = func(string, settings.Values) (string, error) {
		reads++
		return home, nil
	}
	caller := host.Call{Provider: host.Codex, Session: codexShellThread, Shell: true}
	before := installationFiles(t, f.stateDir)
	var responses int
	result, err := f.AdmitAndAdvance(t.Context(), Session{Caller: caller, Subscribe: true, Respond: func(result AdvanceResult, err error) {
		responses++
		if err != nil || result.Run.Status != "ABORTED" || result.Run.Revision != d.run.Revision {
			t.Fatal("subscription lost the original terminal response", err, result.Run.Status)
		}
	}})
	if err != nil || result.Run.Status != "ABORTED" || responses != 1 || reads != 0 || len(result.Operations) != 0 {
		t.Fatal("reading retired evidence required a shell grant", err, result.Run.Status, responses, reads)
	}
	if !reflect.DeepEqual(before, installationFiles(t, f.stateDir)) {
		t.Fatal("terminal read changed the original files")
	}
	summary, err := os.ReadFile(terminalSummaryPath(f.stateDir))
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(terminalIntentPath(f.stateDir), summary, 0600); err != nil {
		t.Fatal(err)
	}
	before = installationFiles(t, f.stateDir)
	if _, err := f.DriveAs(caller); err == nil || !strings.Contains(err.Error(), "HOST_PERMISSION_UNAVAILABLE") || reads != 1 {
		t.Fatal("pending cleanup bypassed the shell grant", err, reads)
	}
	if !reflect.DeepEqual(before, installationFiles(t, f.stateDir)) {
		t.Fatal("a denied shell changed pending cleanup")
	}
}

func TestUnreadableShellGrantReturnsTheOriginalError(t *testing.T) {
	f, session := ownedExecutionApplication(t, codexShellThread, host.Codex)
	session.Caller = host.Call{Provider: host.Codex, Session: codexShellThread, Shell: true}
	home := t.TempDir()
	f.dependencies.NativeConfigRoot = func(string, settings.Values) (string, error) { return home, nil }
	result, err := f.AdmitAndAdvance(context.Background(), session)
	var confined ShellConfinement
	if err == nil || errors.As(err, &confined) || !strings.Contains(err.Error(), "HOST_PERMISSION_UNAVAILABLE: the original controller has no current workspace permission") || len(result.Operations) != 0 {
		t.Fatalf("an unreadable shell grant was not reported as itself: %v %+v", err, result.Operations)
	}
}

// The advance after an accepted control runs as the submitting caller: a
// confined shell's adoption of a split plan creates neither the child runs
// nor their native workspaces, which the MCP entry's own advance creates.
func TestConfinedShellControlSubmissionLeavesNativeWorkspacesToTheMCPEntry(t *testing.T) {
	requireEndToEnd(t)
	submit := func(d *validationDriver, caller host.Call) (workflow.Acceptance, Run, error) {
		passPreDevelopmentReviews(t, d, splitCommandPlan())
		candidate, pending := d.planAdoption()
		if !pending {
			t.Fatal("the split plan has no pending adoption")
		}
		return d.f.SubmitUserControl(caller, candidate, func(any) error { return nil })
	}
	worktrees := func(d *validationDriver) string {
		out, err := (vcs.ExecRunner{}).RunRaw(d.f.root, "git", nil, "worktree", "list", "--porcelain")
		if err != nil {
			t.Fatal(err)
		}
		return string(out)
	}

	open := nativeMasterDriver(t)
	if _, _, err := submit(open, host.Call{}); err != nil || len(driverState(t, open).SliceChildren) == 0 {
		t.Fatalf("the adoption does not release child workspace creation: %v", err)
	}

	root := t.TempDir()
	testkit.ConfigureNativePaths(t, root, host.Codex)
	d := nativeMasterOn(t, root, snapshotRepoCommits(t, root)[0], OwnerBinding{Session: codexShellThread}, nil)
	passPreDevelopmentReviews(t, d, splitCommandPlan())
	candidate, _ := d.planAdoption()
	before := worktrees(d)
	shell := codexShellCaller(t, d.f, codexWorkspaceWrite(d.f.root))
	accepted, run, err := d.f.SubmitUserControl(shell, candidate, func(any) error { return nil })
	if err != nil || accepted.Status != "ACCEPTED" {
		t.Fatalf("the confined shell's decision was not accepted: %+v %v", accepted, err)
	}
	if after := worktrees(d); after != before || run.Revision != accepted.Revision || len(driverState(t, d).SliceChildren) != 0 {
		t.Fatalf("a confined shell continued past its own decision: revision %d->%d\n%s", accepted.Revision, run.Revision, after)
	}
	if _, err := d.f.DriveAs(host.Call{}); err != nil || len(driverState(t, d).SliceChildren) == 0 || worktrees(d) == before {
		t.Fatalf("the MCP entry did not create the children the shell left: %v", err)
	}
}
