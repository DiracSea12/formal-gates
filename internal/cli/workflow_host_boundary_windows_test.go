//go:build windows

package cli

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"formal-gates/internal/engine/facade"
	"formal-gates/internal/engine/protocol"
	"formal-gates/internal/engine/testkit"
	"formal-gates/internal/engine/vcs"
	"formal-gates/internal/harness"
	"formal-gates/internal/host"
	"formal-gates/internal/lifecycle"
	"formal-gates/internal/panel"
	"formal-gates/internal/prompts"
	"formal-gates/internal/requirement"
	"formal-gates/internal/settings"
)

// The peer verifies the original supervisor protocol and holds its native job
// until the test releases it. No model or installed runtime is involved.
func workflowHostBoundaryPeer() int {
	if len(os.Args) == 3 && os.Args[1] == "harness" && os.Args[2] == "bridge" {
		return harness.Bridge(os.Stdin, os.Stdout)
	}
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
		if barrier := os.Getenv("WORKFLOW_HOST_BOUNDARY_START"); barrier != "" {
			if err := os.WriteFile(filepath.Join(barrier, "ready"), []byte(directory), 0600); err != nil {
				return 98
			}
			for {
				if _, err := os.Stat(filepath.Join(barrier, "release")); err == nil {
					break
				}
				time.Sleep(10 * time.Millisecond)
			}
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
	if os.Getenv("WORKFLOW_PENDING_NATIVE_QUESTION") == "1" {
		pending := []any{map[string]any{"connection": 1, "request_id": "peer-permission", "status": "pending", "method": "session/request_permission", "options": []any{map[string]any{"optionId": "allow-once", "kind": "allow_once"}}}}
		if err := write("interaction-pending.json", pending); err != nil {
			return 101
		}
		for {
			var answer map[string]any
			if err := readJSONFileInto(filepath.Join(directory, "interaction-answer.json"), &answer); err == nil {
				if answer["request_id"] != "peer-permission" || answer["option"] != "allow-once" {
					return 102
				}
				if err := write("peer-answer-consumed.json", answer); err != nil {
					return 103
				}
				break
			}
			if _, err := os.Stat(filepath.Join(directory, "release")); err == nil {
				break
			}
			time.Sleep(10 * time.Millisecond)
		}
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

func workflowHostBoundaryFixture(t *testing.T, rootHost bool, configurationScopes ...string) (*facade.Facade, string, IO) {
	t.Helper()
	scope := "project"
	if len(configurationScopes) > 0 {
		scope = configurationScopes[0]
	}
	root, home, nativeHome := testkit.ShortRoot(t), t.TempDir(), t.TempDir()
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
	if _, err := settings.SaveConfiguration(root, home, scope, "parallel", "", nil); err != nil {
		t.Fatal(err)
	}
	if _, err := settings.EditConfiguration(root, home, scope, "parallel", nil, func(c *settings.Configuration) error {
		c.Execution = map[string]settings.ExecutionChoice{"development": {Provider: "codex"}, "qa-blackbox": {Provider: "devin"}, "product-review": {Provider: "devin"}, "start-readiness": {Provider: "devin"}}
		c.QAModes = []string{"blackbox"}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := settings.UseConfiguration(root, home, scope, "parallel", nil); err != nil {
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
	f, _, err := facade.Start(facade.StartOptions{Root: root, ArtifactRoot: root, VCSRunner: runner, Admission: admission, Owner: facade.OwnerBinding{Session: session}, Request: facade.StartRequest{RunID: "consumer", BaseSnapshot: strings.TrimSpace(base), IntakeConfirmationReceipt: receipt}})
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

func TestWorkflowHostBoundaryDoesNotWaitForNativeStartup(t *testing.T) {
	if testkit.RunNativePackageTest(t) {
		return
	}
	f, root, streams := workflowHostBoundaryFixture(t, true)
	barrier := t.TempDir()
	t.Setenv("WORKFLOW_HOST_BOUNDARY_START", barrier)
	run, err := f.Show()
	if err != nil {
		t.Fatal(err)
	}
	for _, ref := range run.WorkerMaterials {
		directory := facade.WorkerExecutionDirectory(ref, "")
		t.Cleanup(func() { _ = harness.StopNativeJob(directory) })
	}
	t.Cleanup(func() { mustWriteCLI(t, filepath.Join(barrier, "release"), "release native startup\n") })
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	streams.Context = ctx
	consumed, err := consumeWorkflow(streams, f, root, run.RunID)
	if err != nil || ctx.Err() != nil || consumed.Boundary != "BLOCKED" || len(consumed.HostWorkers) != 0 || len(consumed.Blocked) == 0 {
		t.Fatal("host handoff waited for unrelated native startup", consumed.Boundary, consumed.Blocked, ctx.Err(), err)
	}
	deadline := time.Now().Add(10 * time.Second)
	var directory string
	for {
		body, err := os.ReadFile(filepath.Join(barrier, "ready"))
		if err == nil {
			directory = string(body)
			break
		}
		if !os.IsNotExist(err) || time.Now().After(deadline) {
			t.Fatal("original native supervisor did not reach its startup barrier", err)
		}
		time.Sleep(10 * time.Millisecond)
	}
	if _, err := os.Stat(filepath.Join(directory, "owner")); !os.IsNotExist(err) {
		t.Fatal("native startup crossed the unreleased barrier", err)
	}
	mustWriteCLI(t, filepath.Join(barrier, "release"), "release native startup\n")
	for {
		if harness.NativeJobAlive(directory) {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("host handoff canceled the original native startup")
		}
		time.Sleep(10 * time.Millisecond)
	}
	process, err := os.ReadFile(filepath.Join(directory, "process.json"))
	if err != nil {
		t.Fatal(err)
	}
	owner, err := facade.Open(root, run.RunID)
	if err != nil {
		t.Fatal(err)
	}
	resumeContext, resumeCancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer resumeCancel()
	streams.Context = resumeContext
	resumed, err := consumeWorkflow(streams, owner, root, run.RunID)
	if err != nil || resumed.Boundary != "BLOCKED" || len(resumed.Blocked) == 0 {
		t.Fatal("reentry did not retain the original host boundary", resumed.Boundary, resumed.Blocked, err)
	}
	current, err := os.ReadFile(filepath.Join(directory, "process.json"))
	if err != nil || !bytes.Equal(current, process) || !harness.NativeJobAlive(directory) {
		t.Fatal("reentry replaced the original native startup", err)
	}
	calls, err := os.ReadFile(filepath.Join(root, "supervisor-calls"))
	if err != nil || strings.Count(string(calls), "harness|supervise|"+directory+"\n") != 1 {
		t.Fatal("reentry repeated the original native launch", string(calls), err)
	}
}

func TestWorkflowWorkerRecordedClaimReturnsOriginalPromptAndTools(t *testing.T) {
	f, _, _ := workflowHostBoundaryFixture(t, true)
	run, err := f.Show()
	if err != nil {
		t.Fatal(err)
	}
	var ref facade.WorkerMaterial
	var request map[string]any
	for _, material := range run.WorkerMaterials {
		candidate, _, _, _, err := f.WorkerExecutionRequest(material, "")
		if err != nil {
			t.Fatal(err)
		}
		if candidate["provider"] == "codex" {
			var issued struct {
				Input protocol.WorkerInput `json:"input"`
			}
			body, err := os.ReadFile(material.Path)
			if err != nil || json.Unmarshal(body, &issued) != nil {
				t.Fatal("issued host material is unreadable", err)
			}
			if len(issued.Input.RequirementPoints) == 0 {
				continue
			}
			ref, request = material, candidate
			break
		}
	}
	if ref.Path == "" {
		t.Fatal("fixture did not issue a host worker")
	}
	parent, nativeHome := os.Getenv("CODEX_THREAD_ID"), run.Settings.Values.Native["codexConfigRoot"]
	const child = "33333333-3333-4333-8333-333333333333"
	const turn = "44444444-4444-4444-8444-444444444444"
	model, _ := request["model"].(string)
	if model == "" {
		model = "worker-model"
	}
	effort, _ := request["reasoning_effort"].(string)
	if effort == "" {
		effort = "high"
	}
	const agentPath = "/root/original-worker"
	dispatchPrompt := facade.HostWorkerDispatchPrompt(ref, "")
	var records bytes.Buffer
	for _, record := range []map[string]any{
		{"type": "session_meta", "payload": map[string]any{"id": child, "source": map[string]any{"subagent": map[string]any{"thread_spawn": map[string]any{"parent_thread_id": parent, "agent_path": agentPath}}}}},
		{"type": "event_msg", "payload": map[string]any{"type": "task_started", "turn_id": turn}},
		{"type": "turn_context", "payload": map[string]any{"turn_id": turn, "model": model, "effort": effort}},
		{"type": "response_item", "payload": map[string]any{"type": "agent_message", "id": "native-input-" + turn, "author": "/root", "recipient": agentPath, "content": []any{map[string]any{"type": "input_text", "text": "Message Type: NEW_TASK\nTask name: " + agentPath + "\nSender: /root\nPayload:\n" + dispatchPrompt}}, "internal_chat_message_metadata_passthrough": map[string]any{"turn_id": turn}}},
	} {
		body, err := json.Marshal(record)
		if err != nil {
			t.Fatal(err)
		}
		records.Write(body)
		records.WriteByte('\n')
	}
	mustWriteCLI(t, filepath.Join(nativeHome, "sessions", "2026", "10", "23", "rollout-local-"+child+".jsonl"), records.String())
	t.Setenv("CODEX_THREAD_ID", child)
	directory := facade.WorkerExecutionDirectory(ref, "")
	materialBody, err := os.ReadFile(ref.Path)
	if err != nil {
		t.Fatal(err)
	}
	var signed struct {
		Input protocol.WorkerInput `json:"input"`
	}
	if err := json.Unmarshal(materialBody, &signed); err != nil || len(signed.Input.RequirementPoints) == 0 {
		t.Fatal("fixture did not issue original requirement points", err)
	}
	// An unissued child cannot turn a transcript into a program dispatch.
	var deniedOut, deniedErr bytes.Buffer
	if code := Run("formal-gates", []string{"workflow", "worker", "--material", ref.Path, "--operation", "claim"}, IO{Stdout: &deniedOut, Stderr: &deniedErr}); code == 0 || !strings.Contains(deniedErr.String(), "HOST_SUBAGENT_UNAVAILABLE") || deniedOut.Len() != 0 {
		t.Fatal("unissued child claimed a program responsibility", deniedOut.String(), deniedErr.String())
	}
	controller, err := host.FindCodexThread(nativeHome, parent)
	if err != nil || len(controller.Turns) == 0 {
		t.Fatal("original controller is unavailable", err)
	}
	recorded := request
	recorded["controller"] = host.Invocation{Transcript: controller.Path, Session: controller.ID, Parent: controller.ParentThreadID, Turn: controller.Turns[len(controller.Turns)-1].ID}
	recorded["host"] = host.Invocation{Transcript: filepath.Join(nativeHome, "sessions", "2026", "10", "23", "rollout-local-"+child+".jsonl"), Session: child, Parent: parent, Turn: turn, InputDigest: fmt.Sprintf("sha256:%x", sha256.Sum256([]byte(dispatchPrompt)))}
	recordedBody, err := json.Marshal(recorded)
	if err != nil {
		t.Fatal(err)
	}
	mustWriteCLI(t, filepath.Join(directory, "native-request.json"), string(recordedBody))
	var originalRequest []byte
	for range 2 {
		var stdout, stderr bytes.Buffer
		if code := Run("formal-gates", []string{"workflow", "worker", "--material", ref.Path, "--operation", "claim"}, IO{Stdout: &stdout, Stderr: &stderr}); code != 0 {
			t.Fatal("original child could not claim its prompt", stderr.String())
		}
		var result map[string]any
		if err := json.Unmarshal(stdout.Bytes(), &result); err != nil {
			t.Fatal(err)
		}
		prompt, tools, err := harness.HostWorkerPromptAndToolSchemas(directory)
		if err != nil || prompt != request["prompt"] || result["prompt"] != prompt || result["claimed"] != true || len(result) != 5 {
			t.Fatal("claim did not return only the issued prompt, reference, tools and claim guidance", result, err)
		}
		var returnedRef facade.WorkerMaterial
		body, err := json.Marshal(result["material"])
		if err != nil || json.Unmarshal(body, &returnedRef) != nil || returnedRef != ref {
			t.Fatal("claim replaced the original material reference", result["material"], err)
		}
		wantTools, err := json.Marshal(tools)
		gotTools, encodeErr := json.Marshal(result["tools"])
		if err != nil || encodeErr != nil || !bytes.Equal(wantTools, gotTools) {
			t.Fatal("claim changed the original managed tools", err, encodeErr)
		}
		if _, exposed := result["input"]; exposed {
			t.Fatal("claim exposed internal input")
		}
		stdout.Reset()
		if code := Run("formal-gates", []string{"workflow", "worker", "--material", ref.Path, "--operation", "workspace", "--arguments", `{"action":"context","section":"points","entry":1}`}, IO{Stdout: &stdout, Stderr: &stderr}); code != 0 {
			t.Fatal("claimed original child could not read its business context", stderr.String())
		}
		var context struct {
			Read  int      `json:"read"`
			Lines []string `json:"lines"`
		}
		if err := json.Unmarshal(stdout.Bytes(), &context); err != nil || context.Read == 0 {
			t.Fatal("claimed context did not publish its original read", err)
		}
		var point requirement.Point
		if err := json.Unmarshal([]byte(strings.Join(context.Lines, "")), &point); err != nil || !reflect.DeepEqual(point, signed.Input.RequirementPoints[0]) {
			t.Fatal("claimed context differs from the original signed requirement point", err)
		}
		current, err := os.ReadFile(filepath.Join(directory, "native-request.json"))
		if err != nil {
			t.Fatal(err)
		}
		if originalRequest != nil && !bytes.Equal(current, originalRequest) {
			t.Fatal("repeated claim changed the original native request")
		}
		originalRequest = current
	}
	var changedRequest map[string]any
	if err := json.Unmarshal(originalRequest, &changedRequest); err != nil {
		t.Fatal(err)
	}
	changedRequest["prompt"] = "unissued prompt"
	changedBody, err := json.Marshal(changedRequest)
	if err != nil {
		t.Fatal(err)
	}
	for _, changed := range []struct {
		path           string
		body, original []byte
		reason         string
	}{
		{filepath.Join(directory, "native-request.json"), changedBody, originalRequest, "native worker invocation differs from its original run/material/request"},
		{ref.Path, append(append([]byte(nil), materialBody...), '\n'), materialBody, "worker material proof differs"},
	} {
		mustWriteCLI(t, changed.path, string(changed.body))
		var stdout, stderr bytes.Buffer
		code := Run("formal-gates", []string{"workflow", "worker", "--material", ref.Path, "--operation", "claim"}, IO{Stdout: &stdout, Stderr: &stderr})
		mustWriteCLI(t, changed.path, string(changed.original))
		if code == 0 || stdout.Len() != 0 || !strings.Contains(stderr.String(), changed.reason) {
			t.Fatal("claim returned a prompt after its original request or material digest changed", changed.path, stdout.String(), stderr.String())
		}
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
		_, _, _, _, err = startWorkflowWorker(ctx, ctx, f, ref, protocol.HostActionIntent{})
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
				if err != nil || consumed.Boundary != "BLOCKED" {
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
				if len(projection.HostWorkers) != 0 || len(projection.Blocked) == 0 {
					t.Fatal("missing host API did not block original work", projection)
				}
				for id, ref := range projection.Run.WorkerMaterials {
					if _, original := issued[id]; !original {
						continue
					}
					workerOwner, err := facade.Open(root, projection.Run.RunID)
					if err != nil {
						t.Fatal(err)
					}
					request, _, _, original, err := workerOwner.WorkerExecutionRequest(ref, "")
					if err != nil {
						t.Fatal(err)
					}
					if request["provider"] != "codex" {
						continue
					}
					if original != issued[id] {
						t.Fatal("capability boundary changed original identity", original, err)
					}
					if !strings.Contains(projection.Blocked[id], "HOST_SUBAGENT_UNAVAILABLE") {
						t.Fatal("missing capability refusal", projection.Blocked)
					}
					body, err := json.Marshal(request)
					if err != nil {
						t.Fatal(err)
					}
					if previous, exists := hostRequests[id]; exists && previous != string(body) {
						t.Fatal("reopen changed original execution request", id)
					}
					hostRequests[id] = string(body)
					if _, err := os.Stat(filepath.Join(facade.WorkerExecutionDirectory(ref, ""), "native-request.json")); !os.IsNotExist(err) {
						t.Fatal("missing API prepared a manual host handoff", err)
					}
				}

				view := workflowConsumptionView(projection, map[string]map[string]any{projection.Run.RunID: {}})
				if _, exists := view["hostInstruction"]; exists {
					t.Fatal("consumer exposed a model dispatch instruction")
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
			if err != nil || consumed.Boundary != "ASK" && consumed.Boundary != "BLOCKED" {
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

func TestSettingsBoundRunNodeSelectionRequiresUserInteraction(t *testing.T) {
	f, root, _ := workflowHostBoundaryFixture(t, true)
	run, err := f.Show()
	if err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(root, ".gates", "config.json")
	before, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	for _, selection := range [][]string{
		{"--flow-node", "gate", "--enabled", "false"},
		{"--flow-node", "qa", "--enabled", "false"},
		{"--qa-mode", "blackbox", "--enabled", "false"},
		{"--no-gates"},
	} {
		var stdout, stderr bytes.Buffer
		args := append([]string{"settings", "set", "--root", root, "--configuration", run.Configuration.Name}, selection...)
		code := Run("formal-gates", args, IO{Stdout: &stdout, Stderr: &stderr})
		if code == 0 {
			t.Fatal("ordinary model settings write disabled a live bound route without user interaction", selection)
		}
		if !strings.Contains(stderr.String(), "USER_CONTROL_REQUIRED") {
			t.Fatal("configuration refusal does not explain user control", stderr.String())
		}
		after, err := os.ReadFile(path)
		if err != nil || !bytes.Equal(before, after) {
			t.Fatal("refused edit changed the bound configuration", err)
		}
	}
	home := os.Getenv("HOME")
	if _, err := settings.SaveConfiguration(root, home, "project", "template", run.Configuration.Name, nil); err != nil {
		t.Fatal(err)
	}
	var stdout, stderr bytes.Buffer
	if code := Run("formal-gates", []string{"settings", "set", "--root", root, "--configuration", "template", "--flow-node", "gate", "--enabled", "false"}, IO{Stdout: &stdout, Stderr: &stderr}); code != 0 {
		t.Fatal("nonbound template was blocked", stderr.String())
	}
	if _, err := settings.EditConfiguration(root, home, "project", run.Configuration.Name, nil, func(value *settings.Configuration) error {
		choice := value.Execution["development"]
		choice.Model, choice.ReasoningEffort = "chosen-model", "high"
		value.Execution["development"] = choice
		return nil
	}, facade.ConfigurationWriteGuard(root, nil)); err != nil {
		t.Fatal("model and effort change was blocked", err)
	}
	_, options, err := settings.LoadConfigurations(root, home)
	if err != nil {
		t.Fatal(err)
	}
	selected, err := settings.SelectConfiguration(options, run.Configuration.Name)
	if err != nil || selected.Source != path || selected.Configuration.Execution["development"].Model != "chosen-model" {
		t.Fatal("model edit lost exact bound source", selected, err)
	}
	var preview facade.ConfigurationChange
	_, err = settings.EditConfiguration(root, home, "project", run.Configuration.Name, nil, func(value *settings.Configuration) error {
		value.SetFlowNodeEnabled("gate", false)
		return nil
	}, facade.ConfigurationWriteGuard(root, func(change facade.ConfigurationChange) error { preview = change; return nil }))
	if err != nil || preview.Name != run.Configuration.Name || len(preview.Effects) != 1 || preview.Effects[0].RunID != run.RunID || len(preview.Effects[0].Nodes) != 1 || preview.Effects[0].Nodes[0] != "gate" || preview.Digest == "" {
		t.Fatal("user route change lost exact original binding/effects", preview, err)
	}
	reopened, err := facade.Open(root, run.RunID)
	if err != nil {
		t.Fatal(err)
	}
	applied, err := reopened.Drive()
	if err != nil {
		t.Fatal(err)
	}
	found := false
	for _, node := range applied.NodeStates {
		if node.Node == "gate" {
			found = true
			if node.Enabled {
				t.Fatal("user close did not apply to the future node")
			}
		}
	}
	if !found {
		t.Fatal("gate projection is missing after the user route change")
	}
}

func TestWorkflowFullTestApprovalWaitConsumesIndependentNativeWork(t *testing.T) {
	if testkit.RunNativePackageTest(t) {
		return
	}
	f, root, streams := workflowHostBoundaryFixture(t, true)
	for _, pair := range [][]string{{"user.name", "Command Fixture"}, {"user.email", "command@example.invalid"}} {
		if _, err := (vcs.ExecRunner{}).Run(root, "git", append([]string{"config"}, pair...)...); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := settings.EditConfiguration(root, os.Getenv("HOME"), "project", "parallel", nil, func(c *settings.Configuration) error {
		c.Execution["development"] = settings.ExecutionChoice{Provider: "devin"}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	run, err := f.Drive()
	if err != nil {
		t.Fatal(err)
	}
	sequence := 0
	for id, input := range run.ValidationInputs {
		if input.Handler != "engine.development.batch.v6" {
			continue
		}
		batch := input.Development.Batch
		for _, path := range batch.Artifacts {
			mustWriteCLI(t, filepath.Join(input.Workspace.Path, filepath.FromSlash(path)), "package main\n")
		}
		completion := &protocol.DevelopmentCompletion{DoD: map[string]string{}, Handoff: "Isolated command fixture is ready for verification"}
		for _, dod := range batch.DoD {
			completion.DoD[dod.ID] = dod.Description + " verified"
		}
		for _, point := range batch.RequirementPoints {
			completion.RequirementResults = append(completion.RequirementResults, requirement.PointResult{PointID: point, Status: "PASS", Evidence: "The isolated command implements " + point})
		}
		material := run.WorkerMaterials[id]
		request, _, directory, _, err := f.WorkerExecutionRequest(material, "")
		if err != nil {
			t.Fatal(err)
		}
		identity := "local-development:" + id
		transcript := filepath.Join(t.TempDir(), "usage.jsonl")
		usage := []byte(`{"type":"assistant","uuid":"zero-usage","message":{"usage":{"input_tokens":0,"output_tokens":0,"cache_read_input_tokens":0}}}` + "\n")
		mustWriteCLI(t, transcript, string(usage))
		for name, value := range map[string]any{"native-request.json": request, "source.json": map[string]any{"provider": "devin", "identity": identity, "transcript": transcript, "sha256": fmt.Sprintf("%x", sha256.Sum256(usage))}} {
			body, err := json.Marshal(value)
			if err != nil {
				t.Fatal(err)
			}
			mustWriteCLI(t, filepath.Join(directory, name), string(body))
		}
		sequence++
		event, err := protocol.NewSpawnReceiptEvent(protocol.EventID(fmt.Sprintf("pending-suite-spawn-%d", sequence)), id, "devin", identity, protocol.SpawnStatusSpawned)
		if err != nil {
			t.Fatal(err)
		}
		if accepted, _, err := f.Submit(event); err != nil || accepted.Status != "ACCEPTED" {
			t.Fatal("original development receipt rejected", accepted, err)
		}
		if err := lifecycle.ObserveNativeCompletion(root, run.RunID, id, "devin", identity); err != nil {
			t.Fatal(err)
		}
		evidence := &protocol.DevelopmentEvidence{Completion: completion, Paths: batch.Artifacts, Summary: "Implemented isolated command component", Commands: []string{"echo built", "echo suite"}}
		if accepted, _, err := f.Submit(protocol.Event{ID: protocol.EventID(fmt.Sprintf("pending-suite-result-%d", sequence)), Kind: protocol.KindWorkerResult, Result: &protocol.WorkerResultPayload{ActionID: id, Provider: "devin", Outcome: protocol.OutcomePass, PayloadDigest: fmt.Sprintf("original-command-%d", sequence), Validation: &protocol.ValidationResult{Binding: input.Binding, Status: "PASS", Development: evidence}}}); err != nil || accepted.Status != "ACCEPTED" {
			t.Fatal("original development result rejected", accepted, err)
		}
	}
	if sequence == 0 {
		t.Fatal("fixture issued no original development work")
	}
	deadline := time.Now().Add(20 * time.Second)
	for {
		run, err = f.Drive()
		if err != nil {
			t.Fatal(err)
		}
		if len(run.FullTestApprovalRequired) > 0 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("original suite did not reach approval wait")
		}
		time.Sleep(10 * time.Millisecond)
	}
	var qaDirectories []string
	for _, material := range run.WorkerMaterials {
		request, _, directory, _, err := f.WorkerExecutionRequest(material, "")
		if err != nil {
			t.Fatal(err)
		}
		if request["provider"] == "devin" {
			qaDirectories = append(qaDirectories, directory)
			mustWriteCLI(t, filepath.Join(directory, "release"), "release the isolated native peer\n")
			t.Cleanup(func() { _ = harness.StopNativeJob(directory) })
		}
	}
	if len(qaDirectories) == 0 {
		t.Fatal("full approval fixture lost independent native QA work")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	streams.Context = ctx
	consumed, err := consumeWorkflow(streams, f, root, run.RunID)
	if err != nil || ctx.Err() != nil || consumed.Run.RunID != run.RunID || len(consumed.Run.FullTestApprovalRequired) == 0 {
		t.Fatal("local full approval wait prevented real consumer dispatch", consumed.Boundary, err, ctx.Err())
	}
	calls, err := os.ReadFile(os.Getenv("WORKFLOW_HOST_BOUNDARY_CALLS"))
	if err != nil {
		t.Fatal(err)
	}
	for _, directory := range qaDirectories {
		if bytes.Count(calls, []byte(directory)) != 1 {
			t.Fatal("consumer did not launch the independent original native call exactly once", directory, string(calls))
		}
	}
	for _, intent := range facade.FullTestChecks(consumed.Run) {
		directory := filepath.Join(root, facade.EngineNamespace, run.RunID, "checks", strings.ReplaceAll(intent.ActionID, ":", "-"))
		for _, name := range []string{"request.json", "owner", "process.json", "exit.json"} {
			if _, err := os.Stat(filepath.Join(directory, name)); !os.IsNotExist(err) {
				t.Fatal("consumer launched unapproved suite", name, err)
			}
		}
	}
	owner, err := facade.Open(root, run.RunID)
	if err != nil {
		t.Fatal(err)
	}
	if replay, err := consumeWorkflow(streams, owner, root, run.RunID); err != nil || replay.Run.RunID != run.RunID {
		t.Fatal("reopened consumer lost original waiting run", err)
	}
	replayed, err := os.ReadFile(os.Getenv("WORKFLOW_HOST_BOUNDARY_CALLS"))
	if err != nil || !bytes.Equal(calls, replayed) {
		t.Fatal("reopened consumer repeated an original native execution", err)
	}
	current, err := owner.Show()
	if err != nil {
		t.Fatal(err)
	}
	before := snapshotEngineRunTree(t, root, current.RunID)
	forms, permissions := 0, 0
	streams.Stderr = io.Discard
	streams.confirmation = func(any) error { permissions++; return nil }
	streams.nativeForm = func(any) error {
		forms++
		return fmt.Errorf("full-test authorization must be requested in conversation")
	}
	for range 2 {
		waiting, err := consumeWorkflow(streams, owner, root, current.RunID)
		if err != nil || (waiting.Boundary != "USER_CONTROL_REQUIRED" && waiting.Boundary != "ASK") || len(waiting.Run.FullTestApprovalRequired) == 0 || forms != 0 || permissions != 0 || !reflect.DeepEqual(before, snapshotEngineRunTree(t, root, current.RunID)) {
			t.Fatal("full tests did not remain pending for a conversational decision", waiting.Boundary, forms, permissions, err)
		}
	}
	candidate, err := owner.PrepareControl(facade.ControlInput{Request: protocol.ControlValidation, Validation: &facade.ValidationControlInput{Kind: protocol.CheckFullTests, Target: 1}})
	if err != nil || candidate.FullTestInvocation == nil || candidate.FullTestInvocation.Command != "echo suite" {
		t.Fatal("conversation did not expose the original full-test invocation", candidate.FullTestInvocation, err)
	}
}

func TestUserConfigurationReductionAcrossProjectsRequiresUserInteraction(t *testing.T) {
	for _, shadow := range []bool{false, true} {
		t.Run(fmt.Sprintf("projectOverride=%t", shadow), func(t *testing.T) {
			f, rootA, _ := workflowHostBoundaryFixture(t, true, "user")
			rootB := t.TempDir()
			run, err := f.Show()
			if err != nil {
				t.Fatal(err)
			}
			effective, options, err := settings.LoadConfigurations(rootA, os.Getenv("HOME"))
			if err != nil {
				t.Fatal(err)
			}
			selected, err := settings.SelectConfiguration(options, run.Configuration.Name)
			if err != nil || selected.Source != effective.Files[0] {
				t.Fatal("project A is not bound to the shared user configuration", selected, err)
			}
			if shadow {
				if _, err := settings.EditConfiguration(rootB, os.Getenv("HOME"), "project", run.Configuration.Name, nil, func(c *settings.Configuration) error { c.SetFlowNodeEnabled("repair", false); return nil }); err != nil {
					t.Fatal(err)
				}
				_, local, err := settings.LoadConfigurations(rootB, os.Getenv("HOME"))
				if err != nil {
					t.Fatal(err)
				}
				chosen, err := settings.SelectConfiguration(local, run.Configuration.Name)
				if err != nil || chosen.Source != filepath.Join(rootB, ".gates", "config.json") {
					t.Fatal("project override did not shadow the shared source", chosen, err)
				}
			}
			before, err := os.ReadFile(effective.Files[0])
			if err != nil {
				t.Fatal(err)
			}
			var stdout, stderr bytes.Buffer
			code := Run("formal-gates", []string{"settings", "set", "--root", rootB, "--scope", "user", "--configuration", run.Configuration.Name, "--flow-node", "gate", "--enabled", "false"}, IO{Stdout: &stdout, Stderr: &stderr})
			if code == 0 {
				changed, err := f.Drive()
				if err != nil {
					t.Fatal(err)
				}
				for _, node := range changed.NodeStates {
					if node.Node == "gate" {
						t.Logf("project B public user-scope edit changed active project A gate: enabled=%t owed=%t editable=%t", node.Enabled, node.Owed, node.Editable)
					}
				}
				t.Fatal("public settings write from another project disabled shared live workflow responsibilities without user interaction")
			}
			if !strings.Contains(stderr.String(), "USER_CONTROL_REQUIRED") {
				t.Fatal("shared configuration refusal did not describe the user boundary", stderr.String())
			}
			after, err := os.ReadFile(effective.Files[0])
			if err != nil || !bytes.Equal(before, after) {
				t.Fatal("rejected cross-project edit changed the shared user source", err)
			}
			// Deleting or renaming selects the value's source scope, which project
			// B's override owns when it shadows the shared name.
			removalRefusal := "USER_CONTROL_REQUIRED"
			if shadow {
				removalRefusal = "select its source scope"
			}
			for _, command := range [][]string{{"delete"}, {"rename", "--name", "shared-renamed"}} {
				operation := append([]string{command[0], "--root", rootB, "--scope", "user", "--configuration", run.Configuration.Name}, command[1:]...)
				var out, errout bytes.Buffer
				if code := Run("formal-gates", append([]string{"settings"}, operation...), IO{Stdout: &out, Stderr: &errout}); code == 0 || !strings.Contains(errout.String(), removalRefusal) {
					t.Fatal("shared removal escaped the user-only source write boundary", operation, errout.String())
				}
				if current, err := os.ReadFile(effective.Files[0]); err != nil || !bytes.Equal(before, current) {
					t.Fatal("rejected shared removal changed source bytes", err)
				}
			}
			projectPath := filepath.Join(rootA, ".gates", "config.json")
			projectBefore, readErr := os.ReadFile(projectPath)
			if readErr != nil && !os.IsNotExist(readErr) {
				t.Fatal(readErr)
			}
			stdout.Reset()
			stderr.Reset()
			if code := Run("formal-gates", []string{"settings", "set", "--root", rootA, "--scope", "project", "--configuration", run.Configuration.Name, "--flow-node", "gate", "--enabled", "false"}, IO{Stdout: &stdout, Stderr: &stderr}); code == 0 || !strings.Contains(stderr.String(), "USER_CONTROL_REQUIRED") {
				t.Fatal("same-name project override bypassed the original user-bound run", stderr.String())
			}
			projectAfter, readErr := os.ReadFile(projectPath)
			if readErr != nil && !os.IsNotExist(readErr) || !bytes.Equal(projectBefore, projectAfter) {
				t.Fatal("rejected project shadow edit changed its source", readErr)
			}
			if _, err := settings.EditConfiguration(rootB, os.Getenv("HOME"), "user", run.Configuration.Name, nil, func(c *settings.Configuration) error {
				choice := c.Execution["development"]
				choice.Model, choice.ReasoningEffort = "selected-model", "high"
				c.Execution["development"] = choice
				return nil
			}, facade.ConfigurationWriteGuard(rootB, nil)); err != nil {
				t.Fatal("shared model and effort edit was blocked", err)
			}
			_, userOptions, err := settings.LoadConfigurations(rootA, os.Getenv("HOME"))
			if err != nil {
				t.Fatal(err)
			}
			userSelection, err := settings.SelectConfiguration(userOptions, run.Configuration.Name)
			if err != nil || userSelection.Source != effective.Files[0] || userSelection.Configuration.Execution["development"].Model != "selected-model" || userSelection.Configuration.Execution["development"].ReasoningEffort != "high" || !reflect.DeepEqual(userSelection.Configuration.FlowSelection, selected.Configuration.FlowSelection) || !reflect.DeepEqual(userSelection.Configuration.QAModes, selected.Configuration.QAModes) {
				t.Fatal("scope edit copied project responsibilities into the shared source", userSelection, err)
			}
			args := []string{"set", "--root", rootB, "--scope", "user", "--configuration", run.Configuration.Name, "--flow-node", "gate", "--enabled", "false"}
			beforeCancel, err := os.ReadFile(effective.Files[0])
			if err != nil {
				t.Fatal(err)
			}
			cancelled := errors.New("fixture user cancelled")
			if _, err := runSettingsCommand(args, IO{}, func(facade.ConfigurationChange) error { return cancelled }, nil); !errors.Is(err, cancelled) {
				t.Fatal("shared configuration cancellation was not preserved", err)
			}
			if current, err := os.ReadFile(effective.Files[0]); err != nil || !bytes.Equal(current, beforeCancel) {
				t.Fatal("cancelled shared change wrote bytes", err)
			}
			_, err = runSettingsCommand(args, IO{}, nil, nil)
			var required *facade.ConfigurationUserControlRequired
			if !errors.As(err, &required) {
				t.Fatal("shared source did not produce its exact original preview", err)
			}
			if _, err := settings.EditConfiguration(rootB, os.Getenv("HOME"), "user", run.Configuration.Name, nil, func(c *settings.Configuration) error {
				choice := c.Execution["development"]
				choice.ReasoningEffort = "medium"
				c.Execution["development"] = choice
				return nil
			}, facade.ConfigurationWriteGuard(rootB, nil)); err != nil {
				t.Fatal(err)
			}
			beforeRetry, err := os.ReadFile(effective.Files[0])
			if err != nil {
				t.Fatal(err)
			}
			changed := errors.New("configuration effects changed after user confirmation; reload and retry")
			if _, err := runSettingsCommand(args, IO{}, func(actual facade.ConfigurationChange) error {
				if actual.Digest != required.Change.Digest {
					return changed
				}
				return nil
			}, nil); !errors.Is(err, changed) {
				t.Fatal("shared scope retry accepted a changed original source", err)
			}
			if current, err := os.ReadFile(effective.Files[0]); err != nil || !bytes.Equal(current, beforeRetry) {
				t.Fatal("stale shared confirmation changed bytes", err)
			}
			confirmations := 0
			if _, err := runSettingsCommand(args, IO{Stdout: &stdout, Stderr: &stderr}, func(actual facade.ConfigurationChange) error {
				confirmations++
				if actual.Scope != "user" || actual.Source != effective.Files[0] || actual.Name != run.Configuration.Name || len(actual.Effects) != 1 || actual.Effects[0].RunID != "" || !strings.Contains(actual.Preview(), "任何读取此用户配置库的项目") {
					return fmt.Errorf("shared preview falsely narrowed the global write scope")
				}
				return nil
			}, nil); err != nil || confirmations != 1 {
				t.Fatal("actual user could not save the shared route once", err, confirmations)
			}
			if _, err := settings.EditConfiguration(rootB, os.Getenv("HOME"), "user", run.Configuration.Name, nil, func(c *settings.Configuration) error { c.SetFlowNodeEnabled("gate", true); return nil }, facade.ConfigurationWriteGuard(rootB, nil)); err != nil {
				t.Fatal(err)
			}
			_, sharedOptions, err := settings.LoadConfigurations(rootA, os.Getenv("HOME"))
			if err != nil {
				t.Fatal(err)
			}
			shared, err := settings.SelectConfiguration(sharedOptions, run.Configuration.Name)
			if err != nil {
				t.Fatal(err)
			}
			shared.Configuration.SetFlowNodeEnabled("gate", false)
			backend := panel.Backend{Root: rootB, Home: os.Getenv("HOME")}
			_, err = backend.Save("user", run.Configuration.Name, shared.Configuration, true, nil, "")
			if shadow {
				// The panel overwrites a named value only in its source scope; the
				// user closes the shared route through the scoped edit instead.
				if err == nil || !strings.Contains(err.Error(), "not the user scope") {
					t.Fatal("panel overwrote the user value behind a project override", err)
				}
				if _, err := runSettingsCommand(args, IO{Stdout: &stdout, Stderr: &stderr}, func(facade.ConfigurationChange) error { return nil }, nil); err != nil {
					t.Fatal("actual user could not close the shared route behind a project override", err)
				}
			} else if err != nil {
				t.Fatal("actual panel could not save the shared user source", err)
			}
			owner, err := facade.Open(rootA, run.RunID)
			if err != nil {
				t.Fatal(err)
			}
			updated, err := owner.Drive()
			if err != nil {
				t.Fatal(err)
			}
			found := false
			for _, node := range updated.NodeStates {
				if node.Node == "gate" {
					found = true
					if node.Enabled {
						t.Fatal("project A did not read the user-approved shared close after reopen")
					}
				}
			}
			if !found {
				t.Fatal("project A lost its gate projection")
			}
			if shadow {
				_, local, err := settings.LoadConfigurations(rootB, os.Getenv("HOME"))
				if err != nil {
					t.Fatal(err)
				}
				chosen, err := settings.SelectConfiguration(local, run.Configuration.Name)
				if err != nil || chosen.Source != filepath.Join(rootB, ".gates", "config.json") || chosen.Configuration.FlowSelection != nil && slices.Contains(chosen.Configuration.FlowSelection.Disabled, "gate") {
					t.Fatal("shared save changed the unrelated project override", chosen, err)
				}
			}
			rename := []string{"rename", "--root", rootB, "--scope", "user", "--configuration", run.Configuration.Name, "--name", "shared-renamed"}
			if shadow {
				if _, err := runSettingsCommand(rename, IO{Stdout: &stdout, Stderr: &stderr}, func(facade.ConfigurationChange) error { return nil }, nil); err == nil || !strings.Contains(err.Error(), "select its source scope") {
					t.Fatal("rename reached the user value behind a project override", err)
				}
				return
			}
			var renameDigest string
			if _, err := runSettingsCommand(rename, IO{Stdout: &stdout, Stderr: &stderr}, func(change facade.ConfigurationChange) error {
				if !slices.Equal(change.Configurations, []string{run.Configuration.Name, "shared-renamed"}) {
					return fmt.Errorf("rename preview lost its complete source transition")
				}
				if renameDigest != "" && renameDigest != change.Digest {
					return fmt.Errorf("one user-approved rename acquired another scope digest")
				}
				renameDigest = change.Digest
				return nil
			}, nil); err != nil || renameDigest == "" {
				t.Fatal("user-approved shared rename could not complete as one source write", err)
			}

		})
	}
}

func TestWorkflowConsumerStopsWithdrawnNativeBeforeItsQuestion(t *testing.T) {
	if testkit.RunNativePackageTest(t) {
		return
	}
	f, root, streams := workflowHostBoundaryFixture(t, true)
	t.Setenv("WORKFLOW_PENDING_NATIVE_QUESTION", "1")
	run, err := f.Show()
	if err != nil {
		t.Fatal(err)
	}
	var directory, action string
	var nativeRef facade.WorkerMaterial
	for id, ref := range run.WorkerMaterials {
		request, _, _, _, err := f.WorkerExecutionRequest(ref, "")
		if err != nil {
			t.Fatal(err)
		}
		if request["provider"] != "devin" {
			continue
		}
		directory, action = facade.WorkerExecutionDirectory(ref, ""), id
		nativeRef = ref
		t.Cleanup(func() { _ = harness.StopNativeJob(directory) })
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		_, _, _, _, err = startWorkflowWorker(ctx, ctx, f, ref, protocol.HostActionIntent{})
		cancel()
		if err != nil {
			t.Fatal(err)
		}
		break
	}
	if directory == "" {
		t.Fatal("no native worker")
	}
	deadline := time.Now().Add(5 * time.Second)
	for {
		if _, err := os.Stat(filepath.Join(directory, "interaction-pending.json")); err == nil {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("peer emitted no question")
		}
		time.Sleep(10 * time.Millisecond)
	}
	if err := f.ObserveWorkerStart(nativeRef, directory, harness.NativeStartEvidence); err != nil {
		t.Fatal(err)
	}
	run, err = f.Drive()
	if err != nil {
		t.Fatal(err)
	}
	node := 0
	for i, item := range run.BusinessNodes {
		if item.ID == "qa-design:BLACKBOX" {
			node = i + 1
		}
	}
	if node == 0 {
		t.Fatalf("missing native responsibility: %+v", run.BusinessNodes)
	}
	request, err := f.PrepareControl(facade.ControlInput{Request: protocol.ControlContinueNode, Node: node})
	if err != nil {
		t.Fatal(err)
	}
	_, run, err = submitCLIControlWithHost(t, f, request)
	if err != nil {
		t.Fatal(err)
	}
	position := 0
	for i, ask := range run.PendingAsks {
		if ask.Control == protocol.ControlContinueNode {
			position = i + 1
		}
	}
	if position == 0 {
		t.Fatal("no original continuation request")
	}
	decision, err := f.PrepareControl(facade.ControlInput{Ask: position, Choice: "approve", Reason: "User explicitly restarts the original QA design responsibility"})
	if err != nil {
		t.Fatal(err)
	}
	_, run, err = submitCLIControlWithHost(t, f, decision)
	if err != nil {
		t.Fatal(err)
	}
	run, err = f.Drive()
	if err != nil {
		t.Fatal(err)
	}
	terminating := false
	for _, intent := range run.AdapterIntents {
		if intent.Terminate != nil && intent.Terminate.WorkerActionID == action {
			terminating = true
		}
	}
	if !terminating || !harness.NativeJobAlive(directory) {
		t.Fatalf("no original live termination precondition: terminating=%v alive=%v", terminating, harness.NativeJobAlive(directory))
		t.Logf("intents=%+v", run.AdapterIntents)
	}
	t.Logf("normal continuation accepted, original action=%s live=%v termination=%v directory=%s", action, harness.NativeJobAlive(directory), terminating, directory)
	if workflowReviewFeedback(run.Review) == "" {
		t.Fatal("original termination fixture has no review feedback")
	}
	parent := os.Getenv("CODEX_THREAD_ID")
	const turn = "22222222-2222-4222-8222-222222222222"
	rollout := filepath.Join(run.Settings.Values.Native["codexConfigRoot"], "sessions", "2026", "10", "23", "rollout-local-"+parent+".jsonl")
	original, err := os.ReadFile(rollout)
	if err != nil {
		t.Fatal(err)
	}
	call, _ := json.Marshal(map[string]any{"type": "response_item", "payload": map[string]any{"type": "custom_tool_call", "id": "termination-item", "call_id": "termination-call", "name": "exec", "input": "original consumer resume", "internal_chat_message_metadata_passthrough": map[string]string{"turn_id": turn}}})
	mustWriteCLI(t, rollout, string(original)+string(call)+"\n")
	streams.nativeSource = &workflowNativeSource{Session: parent, Transport: "codex-code-mode"}
	streams.nativeMetadata, _ = json.Marshal(map[string]any{"itemId": "termination-item", "callId": "nested-termination-drive", "x-codex-turn-metadata": map[string]string{"thread_id": parent, "turn_id": turn}})
	streams.nativeTurn = turn
	streams.owner = &facade.OwnerBinding{Session: parent}
	calls := 0
	denial := errors.New("outdated native question was presented before termination")
	streams.confirmation = func(any) error { calls++; return denial }
	streams.Stderr = io.Discard
	_, err = consumeWorkflow(streams, f, root, run.RunID)
	if calls != 0 {
		t.Fatalf("withdrawn original job prompted before its signed termination: calls=%d err=%v live=%v", calls, err, harness.NativeJobAlive(directory))
	}
	if harness.NativeJobAlive(directory) {
		t.Fatal("withdrawn original invocation remained alive after its signed termination")
	}
	for _, name := range []string{"interaction-answer.json", "peer-answer-consumed.json"} {
		if _, err := os.Stat(filepath.Join(directory, name)); !os.IsNotExist(err) {
			t.Fatal("withdrawn original question received an answer", name, err)
		}
	}
}

func TestWorkflowNativePermissionRequiresItsOwnHostResponse(t *testing.T) {
	if testkit.RunNativePackageTest(t) {
		return
	}
	f, root, streams := workflowHostBoundaryFixture(t, true)
	t.Setenv("WORKFLOW_PENDING_NATIVE_QUESTION", "1")
	run, err := f.Show()
	if err != nil {
		t.Fatal(err)
	}
	var directory string
	for _, ref := range run.WorkerMaterials {
		request, _, _, _, err := f.WorkerExecutionRequest(ref, "")
		if err != nil {
			t.Fatal(err)
		}
		if request["provider"] != "devin" {
			continue
		}
		directory = facade.WorkerExecutionDirectory(ref, "")
		t.Cleanup(func() { _ = harness.StopNativeJob(directory) })
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		_, _, _, _, err = startWorkflowWorker(ctx, ctx, f, ref, protocol.HostActionIntent{})
		cancel()
		if err != nil {
			t.Fatal(err)
		}
		break
	}
	if directory == "" {
		t.Fatal("no original native worker")
	}
	pending := filepath.Join(directory, "interaction-pending.json")
	deadline := time.Now().Add(5 * time.Second)
	for {
		if _, err := os.Stat(pending); err == nil {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("original peer did not publish permission")
		}
		time.Sleep(10 * time.Millisecond)
	}
	original, err := os.ReadFile(pending)
	if err != nil {
		t.Fatal(err)
	}
	gateCalls, permissionCalls, forms := 0, 0, 0
	refusal := errors.New("original native response was cancelled")
	streams.confirmation = func(any) error { gateCalls++; return nil }
	streams.nativeForm = func(value any) error {
		forms++
		if _, ok := value.(*harness.Form); !ok {
			t.Fatal("permission fallback did not use original host form")
		}
		return refusal
	}
	changed, err := relayWorkflowNativeInteractions(streams, root, run)
	if changed || err == nil || !strings.Contains(err.Error(), "HOST_PERMISSION_UNAVAILABLE") || gateCalls != 0 || forms != 0 {
		t.Fatal("containing drive permission replaced native user choice", changed, err, gateCalls, forms)
	}
	streams.nativePermission = func(any) error { permissionCalls++; return refusal }
	changed, err = relayWorkflowNativeInteractions(streams, root, run)
	if changed || !errors.Is(err, refusal) || gateCalls != 0 || forms != 0 || permissionCalls != 1 {
		t.Fatal("native request did not retain its specific host callback", changed, err, gateCalls, forms, permissionCalls)
	}
	after, err := os.ReadFile(pending)
	if err != nil || !bytes.Equal(original, after) {
		t.Fatal("refusal changed original pending request", err)
	}
	if _, err := os.Stat(filepath.Join(directory, "interaction-answer.json")); !os.IsNotExist(err) {
		t.Fatal("refusal wrote native answer", err)
	}
}

func TestWorkflowParentReviewPreservesChildSignedInterruption(t *testing.T) {
	if testkit.RunNativePackageTest(t) {
		return
	}
	master, root, _ := workflowHostBoundaryFixture(t, false)
	parentRun, err := master.Show()
	if err != nil {
		t.Fatal(err)
	}
	if workflowReviewFeedback(parentRun.Review) == "" || len(parentRun.SliceChildren) == 0 {
		t.Fatal("original parent review/children missing")
	}
	var selected string
	for _, id := range parentRun.SliceChildren {
		selected = id
		break
	}
	workerOwner, err := facade.Open(root, selected)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := workerOwner.RequestWorkflowChoice(); err != nil {
		t.Fatal(err)
	}
	childRun, err := workerOwner.Show()
	if err != nil {
		t.Fatal(err)
	}
	position := 0
	for i, ask := range childRun.PendingAsks {
		if ask.Control == protocol.ControlSelectRoute {
			position = i + 1
		}
	}
	if position != 0 {
		candidate, err := workerOwner.PrepareControl(facade.ControlInput{Ask: position, Choice: "approve", Reason: "User confirms this original child plan"})
		if err != nil {
			t.Fatal(err)
		}
		if _, _, err = submitCLIControlWithHost(t, workerOwner, candidate); err != nil {
			t.Fatal(err)
		}
	}
	childRun, err = workerOwner.Drive()
	if err != nil {
		t.Fatal(err)
	}
	parent := os.Getenv("CODEX_THREAD_ID")
	const parentTurn = "22222222-2222-4222-8222-222222222222"
	nativeRoot := parentRun.Settings.Values.Native["codexConfigRoot"]
	parentThread, err := host.FindCodexThread(nativeRoot, parent)
	if err != nil {
		t.Fatal(err)
	}
	appendRow := func(target *[]byte, kind string, payload any) {
		body, _ := json.Marshal(map[string]any{"type": kind, "payload": payload})
		*target = append(append(*target, body...), '\n')
	}
	parentRecords, err := os.ReadFile(parentThread.Path)
	if err != nil {
		t.Fatal(err)
	}
	appendRow(&parentRecords, "response_item", map[string]any{"type": "custom_tool_call", "id": "child-work-item", "call_id": "child-work-call", "name": "exec", "input": "original child consumer", "internal_chat_message_metadata_passthrough": map[string]string{"turn_id": parentTurn}})
	if feedback := workflowReviewFeedback(childRun.Review); feedback != "" {
		appendRow(&parentRecords, "response_item", map[string]any{"type": "custom_tool_call_output", "call_id": "child-work-call", "output": []any{map[string]string{"type": "input_text", "text": feedback}}, "internal_chat_message_metadata_passthrough": map[string]string{"turn_id": parentTurn}})
	}
	mustWriteCLI(t, parentThread.Path, string(parentRecords))
	streams := IO{Context: context.Background(), owner: &facade.OwnerBinding{Session: parent}, nativeSource: &workflowNativeSource{Session: parent, Transport: "codex-code-mode"}}
	streams.nativeMetadata, _ = json.Marshal(map[string]any{"itemId": "child-work-item", "callId": "nested-child-work", "x-codex-turn-metadata": map[string]string{"thread_id": parent, "turn_id": parentTurn}})
	consumed, err := consumeWorkflow(streams, workerOwner, root, selected)
	if err != nil || len(consumed.HostWorkers) != 1 {
		t.Fatalf("original child host worker missing: boundary=%s workers=%d blocked=%v err=%v", consumed.Boundary, len(consumed.HostWorkers), consumed.Blocked, err)
	}
	var issued workflowHostWorker
	for _, value := range consumed.HostWorkers {
		issued = value
	}
	const nativeChild = "01900000-0000-7000-8000-000000000009"
	const nativeTurn = "native-child-turn"
	model, effort := issued.Model, issued.ReasoningEffort
	if model == "" {
		model = "native-model"
	}
	if effort == "" {
		effort = "high"
	}
	childPath := filepath.Join(nativeRoot, "sessions", "2026", "10", "25", "rollout-native-"+nativeChild+".jsonl")
	var childRecords []byte
	appendRow(&childRecords, "session_meta", map[string]any{"id": nativeChild, "source": map[string]any{"subagent": map[string]any{"thread_spawn": map[string]string{"parent_thread_id": parent, "agent_path": "/root/" + issued.Native["taskName"].(string)}}}})
	appendRow(&childRecords, "event_msg", map[string]string{"type": "task_started", "turn_id": nativeTurn})
	appendRow(&childRecords, "turn_context", map[string]string{"turn_id": nativeTurn, "model": model, "effort": effort})
	childAgent := "/root/" + issued.Native["taskName"].(string)
	appendRow(&childRecords, "response_item", map[string]any{"type": "agent_message", "id": "native-input-" + nativeTurn, "author": "/root", "recipient": childAgent, "content": []any{map[string]any{"type": "input_text", "text": "Message Type: NEW_TASK\nTask name: " + childAgent + "\nSender: /root\nPayload:\n" + facade.HostWorkerDispatchPrompt(issued.Material, issued.ResumeActionID)}}, "internal_chat_message_metadata_passthrough": map[string]string{"turn_id": nativeTurn}})
	mustWriteCLI(t, childPath, string(childRecords))
	parentRecords, err = os.ReadFile(parentThread.Path)
	if err != nil {
		t.Fatal(err)
	}
	appendRow(&parentRecords, "event_msg", map[string]any{"type": "item_completed", "thread_id": parent, "turn_id": parentTurn, "item": map[string]any{"type": "SubAgentActivity", "agent_thread_id": nativeChild, "agent_path": "/root/" + issued.Native["taskName"].(string)}})
	mustWriteCLI(t, parentThread.Path, string(parentRecords))
	if _, err := workerOwner.ClaimHostWorker(issued.Material, "", nativeChild, nativeRoot, nativeTurn); err != nil {
		t.Fatal(err)
	}
	request, err := master.PrepareControl(facade.ControlInput{Request: protocol.ControlAbort})
	if err != nil {
		t.Fatal(err)
	}
	_, parentRun, err = submitCLIControlWithHost(t, master, request)
	if err != nil {
		t.Fatal(err)
	}
	position = 0
	for i, ask := range parentRun.PendingAsks {
		if ask.Control == protocol.ControlAbort {
			position = i + 1
		}
	}
	decision, err := master.PrepareControl(facade.ControlInput{Ask: position, Choice: "abort", Reason: "User cancels original parent and children"})
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err = submitCLIControlWithHost(t, master, decision); err != nil {
		t.Fatal(err)
	}
	parentRun, err = master.Drive()
	if err != nil {
		t.Fatal(err)
	}
	controlled, err := master.ControlRuns()
	if err != nil {
		t.Fatal(err)
	}
	childIntents := 0
	var signed protocol.HostActionIntent
	for _, run := range controlled {
		if run.RunID == parentRun.RunID {
			continue
		}
		for _, intent := range run.AdapterIntents {
			if intent.Terminate != nil && intent.Terminate.Identity == nativeChild {
				childIntents++
				signed = intent
				body, _ := json.Marshal(intent)
				t.Logf("original_child_signed_intent=%s", body)
			}
		}
	}
	if childIntents != 1 {
		t.Fatal("normal parent abort did not retain original child termination", childIntents)
	}
	appendRow(&parentRecords, "response_item", map[string]any{"type": "custom_tool_call", "id": "parent-resume-item", "call_id": "parent-resume-call", "name": "exec", "input": "original parent resume", "internal_chat_message_metadata_passthrough": map[string]string{"turn_id": parentTurn}})
	mustWriteCLI(t, parentThread.Path, string(parentRecords))
	streams.nativeMetadata, _ = json.Marshal(map[string]any{"itemId": "parent-resume-item", "callId": "nested-parent-resume", "x-codex-turn-metadata": map[string]string{"thread_id": parent, "turn_id": parentTurn}})
	questions := 0
	streams.nativeForm = func(any) error { questions++; return errors.New("old question preceded child signed interruption") }
	for range 2 {
		reopened, err := facade.Open(root, parentRun.RunID)
		if err != nil {
			t.Fatal(err)
		}
		result, err := consumeWorkflow(streams, reopened, root, parentRun.RunID)
		child := result.Children[selected]
		t.Logf("parent_intents=%d child_signed_terminations=%d consumer_boundary=%s child_interrupt_actions=%d err=%v", len(parentRun.AdapterIntents), childIntents, result.Boundary, len(child.HostActions), err)
		if err != nil || child.Run.RunID != selected || len(result.HostActions) != 0 || len(child.HostActions) != 1 || child.HostActions[0].ActionID != signed.ActionID || child.HostActions[0].PayloadDigest != signed.PayloadDigest || child.HostActions[0].Native["target"] != "/root/"+issued.Native["taskName"].(string) || len(result.HostWorkers) != 0 || len(child.HostWorkers) != 0 || questions != 0 {
			t.Fatal("unshown parent feedback hid or replaced original child signed interruption", result.Boundary, child, err)
		}
	}
	appendRow(&childRecords, "event_msg", map[string]string{"type": "turn_aborted", "turn_id": nativeTurn, "reason": "interrupted"})
	mustWriteCLI(t, childPath, string(childRecords))
	result, err := consumeWorkflow(streams, master, root, parentRun.RunID)
	if err != nil || len(result.HostActions) != 0 || len(result.Children[selected].HostActions) != 0 || result.Boundary != "ABORTED" || result.Run.Status != "ABORTED" || result.Feedback != "" || questions != 0 {
		t.Fatal("original terminal child retained interruption or the cancelled run still requested review feedback", result.Boundary, questions, err)
	}
}
