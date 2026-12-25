package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"path/filepath"
	"strconv"
	"strings"
	"testing"

	"formal-gates/internal/app"
	"formal-gates/internal/engine/definition"
	"formal-gates/internal/engine/review"
	"formal-gates/internal/engine/vcs"
	"formal-gates/internal/engine/worker"
	"formal-gates/internal/engine/workflow"
	"formal-gates/internal/harness"
	"formal-gates/internal/host"
	"formal-gates/internal/settings"
)

// enterCodexShell makes this process a shell the Codex main session started:
// only CODEX_THREAD_ID identifies the host, configRoot holds the session's
// running turn with the given permission profile, and the shell's own HOME
// and CODEX_HOME name another root.
func enterCodexShell(t *testing.T, configRoot, session, profile string) {
	t.Helper()
	for _, descriptor := range host.All() {
		for _, key := range descriptor.EnvironmentKeys {
			t.Setenv(key, "")
		}
	}
	elsewhere := t.TempDir()
	t.Setenv("HOME", elsewhere)
	t.Setenv("USERPROFILE", elsewhere)
	t.Setenv("CODEX_HOME", filepath.Join(elsewhere, ".codex"))
	t.Setenv("CODEX_THREAD_ID", session)
	if environment, err := harness.NativeConfigRoot(host.Codex, settings.Values{}); err != nil || vcs.SamePath(environment, configRoot) {
		t.Fatalf("the shell environment names the configured root %s: %v", configRoot, err)
	}
	var rollout strings.Builder
	for _, record := range []map[string]any{
		{"type": "session_meta", "payload": map[string]any{"id": session, "session_id": session, "source": "vscode"}},
		{"type": "event_msg", "payload": map[string]any{"type": "task_started", "turn_id": "shell-turn"}},
		{"type": "turn_context", "payload": map[string]any{"turn_id": "shell-turn", "model": "original-model", "approval_policy": "on-request", "permission_profile": json.RawMessage(profile)}},
	} {
		rollout.Write(append(mustJSON(t, record), '\n'))
	}
	mustWriteCLI(t, filepath.Join(configRoot, "sessions", "2026", "12", "10", "rollout-2026-12-10T08-00-00-"+session+".jsonl"), rollout.String())
}

// codexWorkspaceWriteProfile is the Codex workspace-write sandbox: writes
// only beneath root, network off.
func codexWorkspaceWriteProfile(t *testing.T, root string) string {
	return string(mustJSON(t, map[string]any{"type": "managed", "network": "restricted", "file_system": map[string]any{"type": "restricted", "entries": []any{
		map[string]any{"path": map[string]any{"type": "special", "value": map[string]string{"kind": "root"}}, "access": "read"},
		map[string]any{"path": map[string]any{"type": "path", "path": root}, "access": "write"},
	}}}))
}

const callbackOwnerSession = "77777777-7777-4777-8777-777777777777"

// frozenCodexRoot is the Codex configuration root the run froze.
func frozenCodexRoot(t *testing.T, f *app.Application) string {
	t.Helper()
	run, err := f.Show()
	if err != nil || run.Settings == nil {
		t.Fatal("the run froze no settings", err)
	}
	root, err := harness.NativeConfigRoot(host.Codex, run.Settings.Values)
	if err != nil {
		t.Fatal(err)
	}
	return root
}

func TestConfinedCodexShellDriveReturnsTheMCPEntry(t *testing.T) {
	f, _ := workerCallbackApplication(t, host.Codex, true)
	enterCodexShell(t, frozenCodexRoot(t, f), callbackOwnerSession, codexWorkspaceWriteProfile(t, f.Root()))
	before, err := f.Show()
	if err != nil {
		t.Fatal(err)
	}
	var output bytes.Buffer
	streams := IO{Application: f.Dependencies(), Context: context.Background(), Stdin: strings.NewReader(""), Stdout: &output, Stderr: io.Discard}
	code, err := runWorkflowDrive([]string{"--root", f.Root(), "--run-id", "execution-run", "--machine"}, streams)
	if code != 0 || err != nil {
		t.Fatalf("a confined shell drive failed instead of returning its boundary: %d %v %s", code, err, output.String())
	}
	var value workflowConsumption
	if err := json.Unmarshal(output.Bytes(), &value); err != nil {
		t.Fatal(err)
	}
	descriptor, _ := host.Lookup(host.Codex)
	if value.Boundary != workflowMCPEntryBoundary || !strings.HasPrefix(value.MCPEntry, "HOST_SANDBOX_CONFINED: ") ||
		!strings.HasSuffix(value.MCPEntry, ". "+descriptor.ParentEntry(f.Root(), "execution-run")) {
		t.Fatalf("the confined shell was not pointed at the Codex MCP entry: %s %q", value.Boundary, value.MCPEntry)
	}
	if len(value.Operations) != 0 || len(value.Blocked) != 0 || len(value.Run.PendingAsks) != 0 || value.Run.Revision != before.Revision {
		t.Fatalf("a confined shell drive executed work: operations=%+v blocked=%+v asks=%+v revision %d->%d", value.Operations, value.Blocked, value.Run.PendingAsks, before.Revision, value.Run.Revision)
	}

	output.Reset()
	code, err = runWorkflowDrive([]string{"--root", f.Root(), "--run-id", "execution-run", "--single-step", "--machine"}, streams)
	var step workflowConsumption
	if code != 0 || err != nil || json.Unmarshal(output.Bytes(), &step) != nil {
		t.Fatalf("a confined single-step drive failed instead of returning its boundary: %d %v %s", code, err, output.String())
	}
	after, err := f.Show()
	if err != nil || step.Boundary != workflowMCPEntryBoundary || step.MCPEntry != value.MCPEntry || after.Revision != before.Revision {
		t.Fatalf("a confined single-step drive did not stop at the MCP entry: %s %q revision %d->%d %v", step.Boundary, step.MCPEntry, before.Revision, after.Revision, err)
	}
}

func TestUnconfinedCodexShellDiagnosticDriveAdvances(t *testing.T) {
	f, _ := workerCallbackApplication(t, host.Codex, true)
	enterCodexShell(t, frozenCodexRoot(t, f), callbackOwnerSession, `{"type":"disabled"}`)
	var output bytes.Buffer
	streams := IO{Application: f.Dependencies(), Context: context.Background(), Stdin: strings.NewReader(""), Stdout: &output, Stderr: io.Discard}
	code, err := runWorkflowDrive([]string{"--root", f.Root(), "--run-id", "execution-run", "--single-step", "--machine"}, streams)
	var run app.Run
	if code != 0 || err != nil || json.Unmarshal(output.Bytes(), &run) != nil || len(run.PendingActions) == 0 || len(run.WorkerMaterials) == 0 {
		t.Fatalf("an unconfined Codex shell did not advance the run: %d %v %s", code, err, output.String())
	}
}

func TestConfinedCodexShellPrecheckPointsToTheMCPTool(t *testing.T) {
	root := t.TempDir()
	commitWorkflowInputs(t, root)
	mustWriteCLI(t, filepath.Join(root, "requirements.md"), cliStructuredRequirement("Precheck the requirement through the MCP tool."))
	document := strconv.Itoa(publishedMaterialPositions(t, root)["requirements.md"])
	head := cliGit(t, root, "rev-parse", "HEAD")
	codexHome := t.TempDir()
	writeJSONFile(t, filepath.Join(root, ".gates", "config.json"), map[string]string{"codexHome": codexHome})
	precheck := func(profile string) error {
		enterCodexShell(t, filepath.Join(codexHome, ".codex"), callbackOwnerSession, profile)
		dependencies := testDependencies()
		dependencies.NativeConfigRoot = harness.NativeConfigRoot
		var out bytes.Buffer
		_, err := runWorkflowStart([]string{"--root", root, "--precheck", "--document", document}, IO{Application: dependencies, Services: testExecutionServices(), Stdout: &out, Stderr: io.Discard})
		return err
	}
	if err := precheck(codexWorkspaceWriteProfile(t, root)); err == nil || !strings.HasPrefix(err.Error(), "HOST_SANDBOX_CONFINED: ") || !strings.Contains(err.Error(), "precheck_intake") {
		t.Fatalf("a confined shell precheck was not pointed at precheck_intake: %v", err)
	}
	if current := cliGit(t, root, "rev-parse", "HEAD"); current != head {
		t.Fatal("a confined shell precheck committed the intake materials")
	}
	if err := precheck(`{"type":"disabled"}`); err != nil {
		t.Fatalf("an unconfined Codex shell could not precheck: %v", err)
	}
	if current := cliGit(t, root, "rev-parse", "HEAD"); current == head {
		t.Fatal("an unconfined Codex shell precheck did not commit its selected material")
	}
}

// reviewVerificationCandidate completes the first review through its original
// facts and result and saves the operator's verification candidate.
func reviewVerificationCandidate(t *testing.T, f *app.Application, session app.Session) string {
	t.Helper()
	first, err := f.AdmitAndAdvance(context.Background(), session)
	if err != nil || len(first.Operations) != 1 {
		t.Fatal("initial execution unavailable", first.Blocked, err)
	}
	op := first.Operations[0]
	handle := mustJSON(t, host.Invocation{Provider: op.Provider, Parent: op.Parent, Session: op.Ref.ExecutionID, Transcript: filepath.Join(op.Directory, "original-events.jsonl")})
	fact := workflow.ExecutionObservation{Ref: op.Ref, RequestDigest: op.RequestDigest, Reference: workflow.NativeHandle{Provider: op.Provider, Payload: handle}, Kind: workflow.ExecutionStarted, EventID: "original-start", Source: filepath.Join(op.Directory, "original-event.json")}
	submitFact := func() {
		t.Helper()
		mustWriteCLI(t, fact.Source, string(mustJSON(t, fact)))
		event, err := workflow.NewExecutionObservationEvent(fact)
		if err == nil {
			_, _, err = f.Submit(event)
		}
		if err != nil {
			t.Fatal(err)
		}
	}
	submitFact()
	answer := []byte(`{"findings":[]}`)
	source := map[string]any{"identity": op.Ref.ExecutionID, "answer": json.RawMessage(answer)}
	if _, _, err := f.SubmitWorkerResult(workflow.EventID("worker-result:"+op.Material.Digest), op.Material, op.Directory, source, func(provider, directory string, original map[string]any) (worker.ResultSource, error) {
		if provider != op.Provider || directory != op.Directory || original["identity"] != op.Ref.ExecutionID {
			return worker.ResultSource{}, errors.New("different original result")
		}
		return worker.ResultSource{Identity: op.Ref.ExecutionID, Answer: answer, Digest: definition.Digest(answer)}, nil
	}); err != nil {
		t.Fatal(err)
	}
	fact.Kind, fact.Cause, fact.EventID = workflow.ExecutionEnded, workflow.ExecutionCompleted, "original-end"
	submitFact()
	checks := review.RequiredVerificationChecks()
	verification := make([]string, len(checks))
	for i, check := range checks {
		verification[i] = "Checked original review: " + check
	}
	raw, err := f.Show()
	if err != nil {
		t.Fatal(err)
	}
	candidate, err := f.PrepareControl(app.ControlInput{ReviewVerification: &app.ReviewVerificationInput{Digest: raw.ReviewVerifications[0].Digest, Verification: verification}})
	if err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(t.TempDir(), "original-verification.json")
	mustWriteCLI(t, path, string(mustJSON(t, candidate)))
	return path
}

func TestConfinedCodexShellSubmitAdmitsTheVerificationAndReturnsTheMCPEntry(t *testing.T) {
	f, session := workerCallbackApplication(t, host.Codex, true)
	candidate := reviewVerificationCandidate(t, f, session)
	worktrees := cliGit(t, f.Root(), "worktree", "list", "--porcelain")
	profile := codexWorkspaceWriteProfile(t, f.Root())
	enterCodexShell(t, frozenCodexRoot(t, f), callbackOwnerSession, profile)
	var output bytes.Buffer
	streams := IO{Application: f.Dependencies(), Context: context.Background(), Stdin: strings.NewReader(""), Stdout: &output, Stderr: io.Discard}
	code, err := runWorkflowSubmit([]string{"--root", f.Root(), "--run-id", "execution-run", "--confirmation", candidate, "--machine"}, streams)
	var value workflowConsumption
	if code != 0 || err != nil || json.Unmarshal(output.Bytes(), &value) != nil {
		t.Fatalf("a confined shell submission failed instead of returning its boundary: %d %v %s", code, err, output.String())
	}
	if value.Acceptance == nil || value.Acceptance.Status != "ACCEPTED" || len(value.Run.ReviewVerifications) != 0 {
		t.Fatalf("the confined shell's verification was not admitted: %+v %+v", value.Acceptance, value.Run.ReviewVerifications)
	}
	if value.Boundary != workflowMCPEntryBoundary || !strings.HasPrefix(value.MCPEntry, "HOST_SANDBOX_CONFINED: ") {
		t.Fatalf("the accepted submission was not returned to the MCP entry: %s %q blocked=%v", value.Boundary, value.MCPEntry, value.Blocked)
	}
	current, err := f.Show()
	if err != nil {
		t.Fatal(err)
	}
	if len(value.Operations) != 0 || len(value.Blocked) != 0 || len(current.PendingAsks) != 0 || len(current.ExecutionOutages) != 0 ||
		current.Revision != value.Acceptance.Revision || cliGit(t, f.Root(), "worktree", "list", "--porcelain") != worktrees {
		t.Fatalf("a confined shell continued past its own input: operations=%+v blocked=%v asks=%+v revision %d->%d", value.Operations, value.Blocked, current.PendingAsks, value.Acceptance.Revision, current.Revision)
	}

	session.Caller, err = host.ReadCall(mustJSON(t, map[string]any{
		"x-codex-turn-metadata":  map[string]string{"thread_id": session.Parent, "turn_id": "shell-turn"},
		"codex/sandbox-state":    map[string]any{"permissionProfile": json.RawMessage(profile)},
		"codex/sandbox-launcher": map[string]string{"codexExecutable": filepath.Join(t.TempDir(), "codex.exe")},
	}), nil)
	if err != nil {
		t.Fatal(err)
	}
	continued, err := f.AdmitAndAdvance(context.Background(), session)
	if err != nil || continued.Run.Revision <= current.Revision {
		t.Fatalf("the MCP consumer did not continue the accepted verification: %v revision %d->%d", err, current.Revision, continued.Run.Revision)
	}
}
