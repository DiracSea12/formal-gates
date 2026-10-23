//go:build windows

package cli

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"formal-gates/internal/engine/facade"
	"formal-gates/internal/engine/protocol"
	"formal-gates/internal/engine/testkit"
	"formal-gates/internal/engine/vcs"
	"formal-gates/internal/harness"
	"formal-gates/internal/prompts"
	"formal-gates/internal/settings"
)

// The peer verifies the original supervisor protocol and holds its native job
// until the test releases it. No model or installed runtime is involved.
func workflowHostBoundaryPeer() int {
	if len(os.Args) != 4 || os.Args[1] != "harness" {
		return 91
	}
	directory := os.Args[3]
	if os.Args[2] == "supervise" {
		facade.NativeStartVerifier = harness.NativeStartEvidence
		facade.NativeJobAlive = harness.NativeJobAlive
		facade.NativeJobStopped = harness.NativeJobStopped
		log, err := os.OpenFile(os.Getenv("WORKFLOW_HOST_BOUNDARY_CALLS"), os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0600)
		if err != nil {
			return 92
		}
		_, err = fmt.Fprintln(log, strings.Join(os.Args[1:], "|"))
		log.Close()
		if err != nil {
			return 93
		}
		return harness.Supervise(directory, harness.ExecutionServices{Admit: facade.AdmitExecution})
	}
	if os.Args[2] != "native" {
		return 94
	}
	var request map[string]any
	if err := readJSONFileInto(filepath.Join(directory, "native-request.json"), &request); err != nil || request["provider"] != "devin" {
		return 95
	}
	write := func(name string, value any) error {
		body, err := json.Marshal(value)
		if err != nil {
			return err
		}
		return os.WriteFile(filepath.Join(directory, name), body, 0600)
	}
	if err := write("identity.json", map[string]any{"identity": "boundary-native", "workspace": request["workspace"], "acknowledgement": map[string]any{"sessionId": "boundary-native"}}); err != nil {
		return 96
	}
	for {
		if _, err := os.Stat(filepath.Join(directory, "release")); err == nil {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	if err := write("native-error.json", map[string]any{"invoked": true, "failure_class": "USER_ACTION_REQUIRED", "error": "controlled native failure"}); err != nil {
		return 97
	}
	return 1
}

func workflowHostBoundaryFixture(t *testing.T, rootHost bool) (*facade.Facade, string, IO) {
	t.Helper()
	root, home, nativeHome := t.TempDir(), t.TempDir(), t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	t.Setenv("WORKFLOW_HOST_BOUNDARY_PEER", "1")
	t.Setenv("WORKFLOW_HOST_BOUNDARY_CALLS", filepath.Join(root, "supervisor-calls"))
	t.Setenv("CODEX_HOME", nativeHome)
	const session = "11111111-1111-4111-8111-111111111111"
	t.Setenv("CODEX_THREAD_ID", session)
	rollout := filepath.Join(nativeHome, "sessions", "2026", "10", "23", "rollout-local-"+session+".jsonl")
	var records strings.Builder
	for _, record := range []any{
		map[string]any{"type": "session_meta", "payload": map[string]any{"id": session, "source": "vscode"}},
		map[string]any{"type": "event_msg", "payload": map[string]any{"type": "task_started", "turn_id": "22222222-2222-4222-8222-222222222222"}},
		map[string]any{"type": "turn_context", "payload": map[string]any{"turn_id": "22222222-2222-4222-8222-222222222222", "model": "controller-model", "effort": "high"}},
	} {
		body, _ := json.Marshal(record)
		records.Write(body)
		records.WriteByte('\n')
	}
	mustWriteCLI(t, rollout, records.String())
	writerIntakeReceipt(t, root)
	mustWriteCLI(t, filepath.Join(root, "README.md"), "two independent command components\n")
	mustWriteCLI(t, filepath.Join(root, ".gitignore"), ".gates/\n.formal-gates-resources/\n")
	runner := vcs.ExecRunner{}
	for _, args := range [][]string{{"init", "-q"}, {"add", "."}, {"-c", "user.name=Consumer Test", "-c", "user.email=consumer@example.invalid", "commit", "-qm", "command inputs"}} {
		if _, err := runner.Run(root, "git", args...); err != nil {
			t.Fatal(err)
		}
	}
	base, err := runner.Run(root, "git", "rev-parse", "HEAD")
	if err != nil {
		t.Fatal(err)
	}
	testkit.ConfigureNativePaths(t, root, "codex", "devin")
	if _, err := settings.SaveConfiguration(root, home, "project", "parallel", "", nil); err != nil {
		t.Fatal(err)
	}
	if _, err := settings.EditConfiguration(root, home, "project", "parallel", nil, func(c *settings.Configuration) error {
		c.Execution = map[string]settings.ExecutionChoice{"development": {Provider: "codex"}, "qa-blackbox": {Provider: "devin"}, "product-review": {Provider: "devin"}, "start-readiness": {Provider: "devin"}}
		c.QAModes = []string{"blackbox"}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := settings.UseConfiguration(root, home, "project", "parallel", nil); err != nil {
		t.Fatal(err)
	}
	receipt := writerIntakeReceipt(t, root)
	registry, target, generation, lease, token := testkit.Installation(t, root, "boundary-runtime", "sha256:package", "codex")
	catalog, err := prompts.LoadPromptCatalog(filepath.Join("..", ".."))
	if err != nil {
		t.Fatal(err)
	}
	mustWriteCLI(t, filepath.Join(target, "prompts", "reviewer-base.md"), catalog.Base)
	for _, p := range catalog.Actions {
		mustWriteCLI(t, filepath.Join(target, "prompts", "actions", p.ID+".md"), p.Content)
	}
	for _, p := range catalog.RoleRules {
		mustWriteCLI(t, filepath.Join(target, "prompts", "roles", p.ID+".md"), p.Content)
	}
	for _, p := range catalog.Gates {
		mustWriteCLI(t, filepath.Join(target, "gates", p.ID+".md"), p.Content)
	}
	executable, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	payload, err := os.ReadFile(executable)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(target, "bin"), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(target, "bin", "formal-gates.exe"), payload, 0700); err != nil {
		t.Fatal(err)
	}
	admission := &facade.Admission{RegistryPath: registry, Target: target, Root: root, Provider: "codex", PackageDigest: "sha256:package", InstalledTargetIdentity: "boundary-runtime", Generation: generation, Lease: lease, Token: token}
	f, _, err := facade.Start(facade.StartOptions{Root: root, ArtifactRoot: root, VCSRunner: runner, Admission: admission, Request: facade.StartRequest{RunID: "consumer", BaseSnapshot: strings.TrimSpace(base), IntakeConfirmationReceipt: receipt}})
	if err != nil {
		t.Fatal(err)
	}
	run, err := f.Show()
	if err != nil {
		t.Fatal(err)
	}
	mustWriteCLI(t, filepath.Join(run.Settings.Values.Native["codexConfigRoot"], "sessions", "2026", "10", "23", "rollout-local-"+session+".jsonl"), records.String())
	if rootHost {
		workflowTopologyFixture(t, f, root, &protocol.TopologyDecision{Decision: "no-split", Note: "Exercise independent component work in one native workspace"})
		if requested, err := f.RequestWorkflowChoice(); err != nil || !requested {
			t.Fatal("root route missing", requested, err)
		}
		candidate, err := f.PrepareControl(facade.ControlInput{Ask: 1, Choice: "approve", Reason: "Validate the complete original responsibility"})
		if err != nil {
			t.Fatal(err)
		}
		if accepted, _, err := submitCLIControlWithHost(t, f, candidate); err != nil || accepted.Status != "ACCEPTED" {
			t.Fatal("root route rejected", accepted, err)
		}
		if _, err := f.Drive(); err != nil {
			t.Fatal(err)
		}
	} else {
		workflowSplitFixture(t, f, root)
	}
	return f, root, IO{}
}

func TestWorkflowHostBoundaryPreservesParallelNativeJob(t *testing.T) {
	if testkit.RunNativePackageTest(t) {
		return
	}
	for _, rootHost := range []bool{false, true} {
		t.Run(fmt.Sprintf("rootHost=%t", rootHost), func(t *testing.T) { assertWorkflowHostBoundary(t, rootHost) })
	}
}

func assertWorkflowHostBoundary(t *testing.T, rootHost bool) {
	t.Helper()
	f, root, streams := workflowHostBoundaryFixture(t, rootHost)
	run, err := f.Show()
	if err != nil {
		t.Fatal(err)
	}
	var selected string
	issued := map[string]facade.WorkerMaterial{}
	for id, ref := range run.WorkerMaterials {
		issued[id] = ref
	}
	for _, id := range run.SliceChildren {
		child, err := facade.Open(root, id)
		if err != nil {
			t.Fatal(err)
		}
		if requested, err := child.RequestWorkflowChoice(); err != nil || !requested {
			t.Fatal("child route missing", requested, err)
		}
		candidate, err := child.PrepareControl(facade.ControlInput{Ask: 1, Choice: "approve", Reason: "Validate the complete original child responsibility"})
		if err != nil {
			t.Fatal(err)
		}
		if accepted, _, err := submitCLIControlWithHost(t, child, candidate); err != nil || accepted.Status != "ACCEPTED" {
			t.Fatal("child route rejected", accepted, err)
		}
		current, err := child.Drive()
		if err != nil {
			t.Fatal(err)
		}
		for action, ref := range current.WorkerMaterials {
			issued[action] = ref
		}
		selected = id
	}
	nativeProcesses, nativeRequests := map[string]string{}, map[string]string{}
	for _, ref := range run.WorkerMaterials {
		request, _, _, _, err := f.WorkerExecutionRequest(ref, "")
		if err != nil {
			t.Fatal(err)
		}
		if request["provider"] == "codex" {
			continue
		}
		directory := facade.WorkerExecutionDirectory(ref, "")
		t.Cleanup(func() { _ = harness.StopNativeJob(directory) })
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		_, _, _, _, err = startWorkflowWorker(ctx, f, ref, protocol.HostActionIntent{})
		cancel()
		if err != nil {
			t.Fatal("original native job did not start", err)
		}
		for name, facts := range map[string]map[string]string{"process.json": nativeProcesses, "native-request.json": nativeRequests} {
			body, err := os.ReadFile(filepath.Join(directory, name))
			if err != nil {
				t.Fatal(err)
			}
			facts[directory] = string(body)
		}
	}
	if len(nativeProcesses) == 0 {
		t.Fatal("parallel native job was not issued")
	}
	hostRequests := map[string]string{}
	runIDs := []string{run.RunID}
	if selected != "" {
		runIDs = append([]string{selected}, runIDs...)
	}
	for _, runID := range runIDs {
		t.Run(runID, func(t *testing.T) {
			for iteration := range 2 {
				owner, err := facade.Open(root, runID)
				if err != nil {
					t.Fatal(err)
				}
				ctx, cancel := context.WithTimeout(context.Background(), 4*time.Second)
				streams.Context = ctx
				consumed, err := consumeWorkflow(streams, owner, root, runID)
				cancel()
				if err != nil || consumed.Boundary != "HOST_WORKER" || len(consumed.Blocked) != 0 {
					for _, ref := range consumed.Run.WorkerMaterials {
						journal, _ := os.ReadFile(filepath.Join(facade.WorkerExecutionDirectory(ref, ""), "supervisor.log"))
						t.Logf("supervisor %s: %s", ref.ActionID, journal)
					}
					t.Fatalf("host boundary waited for unrelated native job: boundary=%s blocked=%v err=%v", consumed.Boundary, consumed.Blocked, err)
				}
				projection := consumed
				if runID == run.RunID && !rootHost {
					projection = consumed.Children[selected]
				}
				if len(projection.HostWorkers) == 0 {
					t.Fatal("original child host material omitted", projection)
				}
				for id, worker := range projection.HostWorkers {
					if worker.Material != issued[id] || worker.Provider != "codex" || worker.Workspace == "" {
						t.Fatal("host projection changed issued identity", worker)
					}
					directory := facade.WorkerExecutionDirectory(worker.Material, "")
					body, err := os.ReadFile(filepath.Join(directory, "native-request.json"))
					if err != nil {
						t.Fatal(err)
					}
					if original, exists := hostRequests[id]; exists && string(body) != original {
						t.Fatal("reopen replaced original host request", id)
					}
					hostRequests[id] = string(body)
				}
				t.Logf("iteration=%d boundary=%s original_host_workers=%d", iteration, consumed.Boundary, len(projection.HostWorkers))
			}
		})
	}

	// Every original native job remains owned after both foreground boundaries.
	for _, id := range runIDs {
		owner, _ := facade.Open(root, id)
		current, err := owner.Show()
		if err != nil {
			t.Fatal(err)
		}
		for _, ref := range current.WorkerMaterials {
			directory := facade.WorkerExecutionDirectory(ref, "")
			if _, err := os.Stat(filepath.Join(directory, "owner")); os.IsNotExist(err) {
				continue
			}
			t.Cleanup(func() { _ = harness.StopNativeJob(directory) })
			if !harness.NativeJobAlive(directory) {
				t.Fatal("host return stopped original native job", directory)
			}
			for name, facts := range map[string]map[string]string{"process.json": nativeProcesses, "native-request.json": nativeRequests} {
				body, err := os.ReadFile(filepath.Join(directory, name))
				if err != nil || string(body) != facts[directory] {
					t.Fatal("reopen replaced original native execution", name, err)
				}
			}
			var request struct {
				Engine struct {
					Root, RunID    string
					WorkerMaterial facade.WorkerMaterial
				}
			}
			body, err := os.ReadFile(filepath.Join(directory, "native-request.json"))
			if err == nil {
				err = json.Unmarshal(body, &request)
			}
			if err != nil || request.Engine.Root != root || request.Engine.RunID != id || request.Engine.WorkerMaterial != ref {
				t.Fatal("native request lost original issuance", request, err)
			}
			calls, err := os.ReadFile(filepath.Join(root, "supervisor-calls"))
			if err != nil || strings.Count(string(calls), "harness|supervise|"+directory+"\n") != 1 {
				t.Fatal("original native job did not start exactly once", string(calls), err)
			}
		}
	}
	// Completion uses the original consumer acceptance path after reopening.
	for _, ref := range run.WorkerMaterials {
		directory := facade.WorkerExecutionDirectory(ref, "")
		if _, err := os.Stat(filepath.Join(directory, "owner")); os.IsNotExist(err) {
			continue
		}
		mustWriteCLI(t, filepath.Join(directory, "release"), "release original native job\n")
		deadline := time.Now().Add(5 * time.Second)
		for {
			if _, err := os.Stat(filepath.Join(directory, "exit.json")); err == nil {
				break
			}
			if time.Now().After(deadline) {
				t.Fatal("original native completion was not recorded")
			}
			time.Sleep(10 * time.Millisecond)
		}
		var originalReceipt protocol.EventRecord
		for iteration := range 2 {
			owner, err := facade.Open(root, run.RunID)
			if err != nil {
				t.Fatal(err)
			}
			ctx, cancel := context.WithTimeout(context.Background(), 4*time.Second)
			consumed, err := consumeWorkflow(IO{Context: ctx}, owner, root, run.RunID)
			cancel()
			if err != nil || consumed.Boundary != "ASK" || len(consumed.Blocked) != 0 {
				t.Fatal("original completion was not accepted through the consumer", consumed.Boundary, consumed.Blocked, err)
			}
			var snapshot struct {
				Content protocol.State `json:"content"`
			}
			body, err := os.ReadFile(filepath.Join(root, facade.EngineNamespace, run.RunID, "state.json"))
			if err != nil || json.Unmarshal(body, &snapshot) != nil {
				t.Fatal("original state unreadable", err)
			}
			receipt := snapshot.Content.Events[string(facade.WorkerFailureEventID(ref, ""))]
			if receipt.Acceptance.Status != "ACCEPTED" || receipt.Digest == "" {
				t.Fatal("original native result missing from acceptance ledger", receipt)
			}
			if iteration == 0 {
				originalReceipt = receipt
			} else if !reflect.DeepEqual(receipt, originalReceipt) {
				t.Fatal("reopen replaced original result receipt", receipt)
			}
			matched := 0
			for _, recovery := range consumed.Run.RecoveryRecords {
				if recovery.ActionID == ref.ActionID && recovery.AttemptID == ref.AttemptID && recovery.InterruptionReason == "controlled native failure" {
					matched++
				}
			}
			if matched != 1 {
				t.Fatal("original native failure was not accepted exactly once", consumed.Run.RecoveryRecords)
			}
			calls, err := os.ReadFile(filepath.Join(root, "supervisor-calls"))
			if err != nil || strings.Count(string(calls), "harness|supervise|"+directory+"\n") != 1 {
				t.Fatal("reopen repeated original native start", string(calls), err)
			}
		}
	}
}
