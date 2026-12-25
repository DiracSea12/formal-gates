package app

import (
	"bytes"
	"encoding/json"
	"formal-gates/internal/host"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"sync"
	"testing"

	"formal-gates/internal/engine/vcs"
	"formal-gates/internal/engine/workflow"
)

func TestBorrowedWorkspaceUsesPersistedWritersForAllCandidateInputs(t *testing.T) {
	requireEndToEnd(t)
	t.Parallel()
	root := t.TempDir()
	base := snapshotRepoCommits(t, root)[0]
	d := plannedValidationDriverAtVCS(t, root, fixtureProvider, nil, base, nil, commandPlan(), "quality")
	action, input := d.action("engine.development.batch.v6")
	for _, path := range []string{"owner.go", "guide.csv", "NOTES"} {
		if err := os.WriteFile(filepath.Join(root, path), []byte("observed writer\n"), 0600); err != nil {
			t.Fatal(err)
		}
	}
	owner := workflow.WorkspaceWriter{Session: "owner"}
	developer := workflow.WorkspaceWriter{Session: "developer", Developer: true}
	if err := d.f.RecordWorkspaceWrites(owner, []string{filepath.Join(root, "owner.go"), filepath.Join(root, "guide.csv")}); err != nil {
		t.Fatal(err)
	}
	if err := d.f.RecordWorkspaceWrites(developer, []string{filepath.Join(root, "guide.csv")}); err != nil {
		t.Fatal(err)
	}
	d.reopen()
	native := d.f.resourceWorkspace(driverState(t, d), *input.Workspace)
	changes, err := native.ChangedPaths()
	if err != nil || slices.Contains(changes, "owner.go") || !slices.Contains(changes, "guide.csv") || !slices.Contains(changes, "NOTES") {
		t.Fatalf("writer-based inputs = %v, %v", changes, err)
	}
	operation, err := fixtureExecution(t, d.f, action)
	if err != nil {
		t.Fatal(err)
	}
	material := operation.Material
	request := map[string]any{"workspace": input.Workspace.Path, "engine": nativeWorkerBinding{Root: root, RunID: d.f.runID, WorkerMaterial: &material, Execution: operation.Ref}}
	for range 2 {
		paths, err := testDependencies().WorkerWorkspacePaths(request)
		if err != nil || !slices.Equal(paths, changes) {
			t.Fatalf("native capture and candidate inputs differ: %v, %v; candidate %v", paths, err, changes)
		}
	}
	if _, _, err := native.WithDeliveryPaths([]string{"guide.csv"}).ValidateDeclaredChanges(base, []string{"guide.csv"}); err == nil {
		t.Fatal("unobserved undeclared input was exempted")
	}
}

func TestWriteHookRecordsEveryControllingConversation(t *testing.T) {
	f, session := ownedExecutionApplication(t, "starting-session", host.Claude, host.Claude)
	run, err := f.Drive()
	if err != nil || len(run.PendingActions) != 1 {
		t.Fatal("missing product review", err)
	}
	session.Parent = "succeeding-session"
	session.Caller.Session = session.Parent
	for action := range run.PendingActions {
		operation, err := f.prepareExecution(t.Context(), action, session)
		if err != nil || operation == nil || operation.Parent != session.Parent {
			t.Fatal("the succeeding conversation could not dispatch the review", err)
		}
	}
	for _, writer := range []string{"starting-session", "succeeding-session", "unrelated-session"} {
		payload, err := json.Marshal(map[string]any{"tool_name": "Write", "tool_input": map[string]any{"file_path": filepath.Join(f.root, writer+".csv")}, "cwd": f.root, "session_id": writer})
		if err != nil {
			t.Fatal(err)
		}
		if decision, err := Hook(f.dependencies, payload); err != nil || decision.PermissionDecision != "allow" {
			t.Fatal("an ordinary document write was refused", writer, decision, err)
		}
	}
	snapshot, err := f.engine.Load()
	if err != nil {
		t.Fatal(err)
	}
	if got := snapshot.State.WorkspaceRecords(f.root); !slices.Equal(got, []string{"starting-session.csv", "succeeding-session.csv"}) {
		t.Fatal("conversation records differ from the controlling conversations", got)
	}
}

func TestWriteHookPersistsConversationAndDeveloperPaths(t *testing.T) {
	requireEndToEnd(t)
	t.Parallel()
	root := t.TempDir()
	base := snapshotRepoCommits(t, root)[0]
	receipt := testReceipt()
	receipt.RequirementRevision = RequirementContentRevision([]byte(validationDocument))
	receipt.Artifacts[0].Revision = receipt.RequirementRevision
	f, run, err := semanticValidationFacade(t, StartOptions{Root: root, Capacity: 16, Owner: OwnerBinding{Session: "owner"}, Admission: testAdmission(t, root, "writer", "sha256:writer-package", fixtureProvider), Request: StartRequest{RunID: "writers", Provider: fixtureProvider, BaseSnapshot: base, IntakeConfirmationReceipt: receipt}})
	if err != nil {
		t.Fatal(err)
	}
	d := &validationDriver{t: t, f: f, run: run, revision: receipt.RequirementRevision, provider: fixtureProvider, git: vcs.New(root, nil), mockNative: true}
	d.drive()
	d.submit(workflow.Event{Kind: workflow.KindOperatorObservation, Observation: &workflow.OperatorObservationPayload{Subject: d.revision, Validation: &workflow.ValidationObservation{Kind: "REQUIREMENT", RequirementRevision: d.revision, Document: validationDocument}}})
	passPreDevelopmentReviews(t, d, commandPlan())
	d.confirmRoute(routeDecisionForGates([]string{"quality"}))
	d.drive()
	binary := publicHookBinary(t)
	for _, call := range []struct{ role, session, path, command string }{
		{"", "owner", "notes.csv", `python -c "open('notes.csv', encoding='utf-8', mode='a').write('record')"`},
		{"development-worker", "developer", "guide.csv", `python -c "open('guide.csv', encoding='utf-8', mode='a').write('development')"`},
		{"development-worker", "developer", "NOTES", ""},
	} {
		tool, input := "Write", map[string]any{"file_path": filepath.Join(root, call.path)}
		if call.command != "" {
			tool, input = "Bash", map[string]any{"command": call.command}
		}
		payload, err := json.Marshal(map[string]any{"tool_name": tool, "tool_input": input, "cwd": root, "agent_type": call.role, "session_id": call.session})
		if err != nil {
			t.Fatal(err)
		}
		command := exec.Command(binary, "hook", "decide")
		command.Stdin = bytes.NewReader(payload)
		if body, err := command.CombinedOutput(); err != nil {
			t.Fatalf("hook: %v %s", err, body)
		}
	}
	d.reopen()
	state := driverState(t, d)
	if !slices.Equal(state.WorkspaceRecords(root), []string{"notes.csv"}) {
		t.Fatal("hook did not distinguish conversation records from developer documents", state.WorkspaceWrites)
	}
	for _, path := range []string{"guide.csv", "NOTES"} {
		if !slices.Contains(state.WorkspaceWrites[vcs.CanonicalPath(filepath.Join(root, path))], workflow.WorkspaceWriter{Session: "developer", Developer: true}) {
			t.Fatal("native hook lost its developer session", path)
		}
	}
	candidate, err := d.f.PrepareControl(ControlInput{Request: workflow.ControlRequestRequirementChange})
	if err != nil {
		t.Fatal(err)
	}
	accepted, run, err := d.f.SubmitConversationControl(host.Call{}, candidate)
	if err != nil || accepted.Status != "ACCEPTED" || run.PendingRequirementAsk == nil || run.PendingRequirementAsk.RequestID != accepted.RequestID {
		t.Fatalf("request did not establish its original hold: %+v %v", accepted, err)
	}
	calls := []struct {
		tool  string
		input map[string]any
		block bool
	}{
		{"Bash", map[string]any{"command": "git add app.go"}, true},
		{"Write", map[string]any{"file_path": filepath.Join(root, "held.txt")}, true},
		{"Bash", map[string]any{"command": "git status --short"}, false},
		{"Write", map[string]any{"file_path": filepath.Join(t.TempDir(), "unrelated.txt")}, false},
	}
	for _, call := range calls {
		body, err := json.Marshal(map[string]any{"tool_name": call.tool, "tool_input": call.input, "cwd": root, "agent_type": "development-worker", "session_id": "developer"})
		if err != nil {
			t.Fatal(err)
		}
		command := exec.Command(binary, "hook", "decide", "--provider", "codex")
		command.Stdin = bytes.NewReader(body)
		output, err := command.CombinedOutput()
		if err != nil {
			t.Fatalf("Codex must receive a successful transport response for %s: %v %s", body, err, output)
		}
		if call.block {
			var decision struct{ Decision, Reason string }
			if err := json.Unmarshal(output, &decision); err != nil || decision.Decision != "block" ||
				!strings.Contains(decision.Reason, workflow.CodeChangeBarrierActive) {
				t.Fatalf("original barrier lost its Codex block decision for %s: %s %v", body, output, err)
			}
		} else if len(output) != 0 {
			t.Fatalf("unaffected action received a Codex decision for %s: %s", body, output)
		}
	}
	after, err := d.f.engine.Load()
	if err != nil {
		t.Fatal(err)
	}
	if after.Revision != run.Revision || !reflect.DeepEqual(after.State.WorkspaceWrites, state.WorkspaceWrites) {
		t.Fatal("the held hook calls changed the writer ledger")
	}
}

func TestConcurrentWorkspaceWritersRetainTheirOriginalSources(t *testing.T) {
	requireEndToEnd(t)
	t.Parallel()
	root := t.TempDir()
	base := snapshotRepoCommits(t, root)[0]
	d := plannedValidationDriverAtVCS(t, root, fixtureProvider, nil, base, nil, commandPlan(), "quality")
	writers := []workflow.WorkspaceWriter{{Session: "owner"}, {Session: "developer", Developer: true}}
	path := filepath.Join(root, "guide.csv")
	errors := make(chan error, len(writers))
	var pending sync.WaitGroup
	for _, writer := range writers {
		pending.Add(1)
		go func(writer workflow.WorkspaceWriter) {
			defer pending.Done()
			f, err := testDependencies().Open(root, d.f.runID)
			if err == nil {
				err = f.RecordWorkspaceWrites(writer, []string{path})
			}
			errors <- err
		}(writer)
	}
	pending.Wait()
	for range writers {
		if err := <-errors; err != nil {
			t.Fatal(err)
		}
	}
	d.reopen()
	state := driverState(t, d)
	for _, writer := range writers {
		if !slices.Contains(state.WorkspaceWrites[vcs.CanonicalPath(path)], writer) {
			t.Fatal("concurrent hook lost its source", writer)
		}
	}
	if slices.Contains(state.WorkspaceRecords(root), "guide.csv") {
		t.Fatal("concurrent owner write exempted developer input")
	}
}

func TestWorkerWorkspacePathsUseIssuedQADesignBase(t *testing.T) {
	requireEndToEnd(t)
	t.Parallel()
	root := t.TempDir()
	base := snapshotRepoCommits(t, root)[0]
	d := plannedValidationDriverAtVCS(t, root, fixtureProvider, nil, base, nil, commandPlan(), "whitebox", "quality")
	dev, input := d.action("engine.development.batch.v6")
	if err := os.WriteFile(filepath.Join(input.Workspace.Path, "app.go"), []byte("package command\n"), 0600); err != nil {
		t.Fatal(err)
	}
	d.business(dev, workflow.ValidationResult{Binding: input.Binding, Status: "PASS", Development: batchEvidence(input)})
	d.drive()
	if state := driverState(t, d); state.Results[dev].Validation == nil {
		t.Fatalf("development result pending: staged=%+v rejected=%+v", state.StagedResults, state.RejectedResults[dev])
	}
	design, input := d.action("engine.qa.design.v6")
	if err := os.WriteFile(filepath.Join(input.Workspace.Path, "app_test.go"), []byte("package command\n"), 0600); err != nil {
		t.Fatal(err)
	}
	operation, err := fixtureExecution(t, d.f, design)
	if err != nil {
		t.Fatal(err)
	}
	material := operation.Material
	request := map[string]any{"workspace": input.Workspace.Path, "engine": nativeWorkerBinding{Root: root, RunID: d.f.runID, WorkerMaterial: &material, Execution: operation.Ref}}
	paths, err := testDependencies().WorkerWorkspacePaths(request)
	if err != nil || !slices.Equal(paths, []string{"app_test.go"}) {
		t.Fatalf("QA paths from development base = %v, %v", paths, err)
	}
	native := d.f.resourceWorkspace(driverState(t, d), *input.Workspace)
	if err := native.Track([]string{"app_test.go"}); err != nil {
		t.Fatal(err)
	}
	if err := native.Commit("QA materials", input.Workspace.Source); err != nil {
		t.Fatal(err)
	}
	d.reopen()
	paths, err = testDependencies().WorkerWorkspacePaths(request)
	if err != nil || !slices.Equal(paths, []string{"app_test.go"}) {
		t.Fatalf("reopened QA query lost committed materials = %v, %v", paths, err)
	}
	if err := os.Remove(filepath.Join(input.Workspace.Path, "app_test.go")); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(input.Workspace.Path, "replacement_test.go"), []byte("package command\n"), 0600); err != nil {
		t.Fatal(err)
	}
	paths, err = testDependencies().WorkerWorkspacePaths(request)
	if err != nil || !slices.Equal(paths, []string{"replacement_test.go"}) {
		t.Fatalf("QA base query retained removed materials = %v, %v", paths, err)
	}
}

func TestWorkerWorkspacePathsRejectRetiredExecution(t *testing.T) {
	requireEndToEnd(t)
	t.Parallel()
	root := t.TempDir()
	base := snapshotRepoCommits(t, root)[0]
	d := plannedValidationDriverAtVCS(t, root, fixtureProvider, nil, base, nil, commandPlan(), "quality")
	action, input := d.action("engine.development.batch.v6")
	d.receipt(action)
	original, err := fixtureExecution(t, d.f, action)
	if err != nil {
		t.Fatal(err)
	}
	request := fixtureNativeRequest(t, original)
	if err := os.WriteFile(filepath.Join(input.Workspace.Path, "original.go"), []byte("package original\n"), 0600); err != nil {
		t.Fatal(err)
	}
	paths, err := d.f.dependencies.WorkerWorkspacePaths(request)
	if err != nil || !slices.Contains(paths, "original.go") {
		t.Fatal("current execution could not capture its own paths", paths, err)
	}
	d.submit(fixtureExecutionFact(t, d.f, original, workflow.ExecutionEnded, workflow.ExecutionInterrupted, string(d.eventID())))
	replacement, err := fixtureExecution(t, d.f, action)
	if err != nil || replacement.Ref.ExecutionID == original.Ref.ExecutionID {
		t.Fatal("replacement was not issued", err)
	}
	if err := os.WriteFile(filepath.Join(input.Workspace.Path, "replacement.go"), []byte("package replacement\n"), 0600); err != nil {
		t.Fatal(err)
	}
	for range 2 {
		d.reopen()
		if paths, err := d.f.dependencies.WorkerWorkspacePaths(request); err == nil {
			t.Fatal("retired execution captured successor paths", paths)
		}
		paths, err := d.f.dependencies.WorkerWorkspacePaths(fixtureNativeRequest(t, replacement))
		if err != nil || !slices.Contains(paths, "replacement.go") {
			t.Fatal("current replacement lost its own workspace", paths, err)
		}
	}
}
