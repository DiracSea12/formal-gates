//go:build windows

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
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"formal-gates/internal/app"
	"formal-gates/internal/engine/persistence"
	developmentplan "formal-gates/internal/engine/plan"
	"formal-gates/internal/engine/testkit"
	commandfixture "formal-gates/internal/engine/testkit/command"
	"formal-gates/internal/engine/vcs"
	"formal-gates/internal/engine/worker"
	"formal-gates/internal/engine/workflow"
	"formal-gates/internal/harness"
	proofcodec "formal-gates/internal/harness/proof"
	"formal-gates/internal/host"
	"formal-gates/internal/panel"
	"formal-gates/internal/prompts"
	"formal-gates/internal/requirement"
	"formal-gates/internal/settings"
)

// The peer verifies the original supervisor protocol and holds its native job
// until the test releases it. No model or installed runtime is involved.
func workflowHostBoundaryPeer() int {
	_, services := nativePeerDependencies()
	if len(os.Args) != 4 || os.Args[1] != "harness" {
		return 91
	}
	directory := os.Args[3]
	if os.Args[2] == "supervise" {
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
		return harness.Supervise(directory, services)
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
		pending := []any{map[string]any{
			"connection": 1, "request_id": "peer-permission", "status": "pending", "method": "session/request_permission",
			"options": []any{
				map[string]any{"optionId": "allow-once", "kind": "allow_once"},
				map[string]any{"optionId": "reject-once", "kind": "reject_once"},
			},
		}}
		if err := write("interaction-pending.json", pending); err != nil {
			return 101
		}
		for {
			var answer map[string]any
			if err := readJSONFileInto(filepath.Join(directory, "interaction-answer.json"), &answer); err == nil {
				if answer["request_id"] != "peer-permission" || answer["connection"] != float64(1) ||
					answer["option"] != "allow-once" && answer["option"] != "reject-once" {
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

const workflowHostBoundaryTurn = "22222222-2222-4222-8222-222222222222"

func workflowHostBoundaryFixture(t *testing.T, rootHost bool, configurationScopes ...string) (*app.Application, string, IO) {
	return workflowHostBoundaryPlanFixture(t, rootHost, nil, configurationScopes...)
}

func workflowHostBoundaryPlanFixture(t *testing.T, rootHost bool, plan *developmentplan.GranularityReview, configurationScopes ...string) (*app.Application, string, IO) {
	dependencies := testDependencies()
	t.Helper()
	scope := "project"
	if len(configurationScopes) > 0 {
		scope = configurationScopes[0]
	}
	root, home, nativeHome := testkit.ShortRoot(t), t.TempDir(), t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	t.Setenv("WORKFLOW_HOST_BOUNDARY_PEER", "1")
	t.Setenv("WORKFLOW_HOST_BOUNDARY_CALLS", filepath.Join(root, ".gates", "supervisor-calls"))
	t.Setenv("CODEX_HOME", nativeHome)
	const session = "11111111-1111-4111-8111-111111111111"
	t.Setenv("CODEX_THREAD_ID", session)
	rollout := filepath.Join(nativeHome, "sessions", "2026", "10", "23", "rollout-local-"+session+".jsonl")
	var records strings.Builder
	for _, record := range []any{
		map[string]any{"type": "session_meta", "payload": map[string]any{"id": session, "source": "vscode"}},
		map[string]any{"type": "event_msg", "payload": map[string]any{"type": "task_started", "turn_id": workflowHostBoundaryTurn}},
		map[string]any{"type": "turn_context", "payload": map[string]any{"turn_id": workflowHostBoundaryTurn, "model": "controller-model", "effort": "high", "approval_policy": "never", "sandbox_policy": map[string]string{"type": "danger-full-access"}}},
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
		c.Execution = map[string]settings.ExecutionChoice{"development": {Provider: "codex"}, "qa-blackbox": {Provider: "devin"}, "product-review": {Provider: "codex"}, "start-readiness": {Provider: "codex"}}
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
	if err := os.WriteFile(filepath.Join(filepath.Dir(registry), "launcher.exe"), payload, 0700); err != nil {
		t.Fatal(err)
	}
	admission := &app.Admission{RegistryPath: registry, Target: target, Root: root, Provider: "codex", PackageDigest: "sha256:package", InstalledTargetIdentity: "boundary-runtime", Generation: generation, Lease: lease, Token: token}
	f, _, err := dependencies.Start(app.StartOptions{Root: testkit.WithVCSRunner(root, runner), ArtifactRoot: root, Admission: admission, Owner: app.OwnerBinding{Session: session}, Request: app.StartRequest{RunID: "consumer", BaseSnapshot: strings.TrimSpace(base), IntakeConfirmationReceipt: receipt}})
	if err != nil {
		t.Fatal(err)
	}
	run, err := f.Show()
	if err != nil {
		t.Fatal(err)
	}
	mustWriteCLI(t, filepath.Join(run.Settings.Values.Native["codexConfigRoot"], "sessions", "2026", "10", "23", "rollout-local-"+session+".jsonl"), records.String())
	if rootHost {
		workflowTopologyFixture(t, f, root, &developmentplan.TopologyDecision{Decision: "no-split", Note: "Exercise independent component work in one native workspace"})
		if requested, err := f.RequestWorkflowChoice(); err != nil || requested {
			t.Fatal("root route missing", requested, err)
		}
		candidate := workflowPlanDecisionFixture(t, f)
		if err != nil {
			t.Fatal(err)
		}
		if accepted, _, err := submitCLIControlWithHost(t, f, candidate); err != nil || accepted.Status != "ACCEPTED" {
			t.Fatal("root route rejected", accepted, err)
		}
		if _, err := f.Drive(); err != nil {
			t.Fatal(err)
		}
	} else if plan != nil {
		workflowTopologyPlanFixture(t, f, root, &developmentplan.TopologyDecision{Decision: "split", Slices: []string{"core", "tooling"}, SplitCount: 2, Parallel: "two independent components", ACOwners: []developmentplan.ACOwner{{AC: "AC-001", Owner: "master-merge"}}}, plan)
	} else {
		workflowSplitFixture(t, f, root)
	}
	dependencies, services := nativePeerDependencies()
	dependencies.NativeConfigRoot = harness.NativeConfigRoot
	f, err = dependencies.Open(root, run.RunID)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		owners := []string{run.RunID}
		if current, err := f.Show(); err == nil {
			for _, child := range current.SliceChildren {
				owners = append(owners, child)
			}
		}
		for _, id := range owners {
			owner, err := dependencies.Open(root, id)
			if err != nil {
				continue
			}
			operations, err := nativeConsumerOperations(owner)
			if err != nil {
				continue
			}
			for _, op := range operations {
				if op.Parent == "" {
					stopNativeRunner(t, op, services)
				}
			}
		}
	})
	return f, root, IO{Application: dependencies, Services: services}
}

func TestWorkflowHostBoundaryPreservesParallelNativeJob(t *testing.T) {
	if testkit.RunNativePackageTest(t) {
		return
	}
	for _, rootHost := range []bool{false, true} {
		t.Run(fmt.Sprintf("rootHost=%t", rootHost), func(t *testing.T) {
			assertWorkflowHostBoundary(t, rootHost)
		})
	}
}

func TestWorkflowWaitingDriveReturnsFailureAndPreservesParallelNativeJob(t *testing.T) {
	f, root, streams := workflowHostBoundaryFixture(t, true)
	run, err := f.Show()
	if err != nil {
		t.Fatal(err)
	}
	started, fail := make(chan struct{}), make(chan struct{})
	var startedOnce sync.Once
	const failure = "native worker owner differs from its original action/attempt"
	caller := host.Call{Provider: host.Codex, Session: os.Getenv("CODEX_THREAD_ID")}
	streams.nativeCall = &caller
	streams.nativeChildAvailable = func(provider string) bool { return provider == host.Codex }
	streams.nativeChild = func(ctx context.Context, _ any) (json.RawMessage, error) {
		startedOnce.Do(func() { close(started) })
		select {
		case <-fail:
			return nil, errors.New(failure)
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	streams.Context = ctx
	type outcome struct {
		result workflowConsumption
		err    error
	}
	done := make(chan outcome, 1)
	go func() { result, err := consumeWorkflow(streams, f, root, run.RunID); done <- outcome{result, err} }()
	select {
	case <-started:
	case value := <-done:
		t.Fatal("drive returned before native failure", value.err, value.result.Blocked)
	case <-ctx.Done():
		t.Fatal("host dispatch did not start")
	}
	op := workflowBoundaryRunning(t, f, host.Devin)
	process := readNativeConsumerFile(t, filepath.Join(op.Directory, "process.json"))
	request := readNativeConsumerFile(t, filepath.Join(op.Directory, "native-request.json"))
	select {
	case value := <-done:
		t.Fatal("drive did not wait for original failure", value.err)
	case <-time.After(100 * time.Millisecond):
	}
	close(fail)
	select {
	case value := <-done:
		if value.err != nil || value.result.Boundary != workflowBlocked || ctx.Err() != nil {
			t.Fatal("waiting drive did not return original failure", value.result.Boundary, value.err)
		}
		text := workflowConsumptionText(value.result)
		if !strings.Contains(text, "「开发：") || !strings.Contains(text, "的启动没有得到确认，执行可能还没有开始") || strings.Contains(text, "失去联系") ||
			!strings.Contains(text, "重新领取同一执行的观察操作") || strings.Count(text, failure) != 1 {
			t.Fatal("missing original cause/responsibility/next step", text)
		}
	case <-ctx.Done():
		t.Fatal("parallel native work hid original dispatch failure")
	}
	workflowBoundaryPreservesProcess(t, op.Directory, process, readNativeConsumerFile(t, filepath.Join(op.Directory, "process.json")))
	if !bytes.Equal(request, readNativeConsumerFile(t, filepath.Join(op.Directory, "native-request.json"))) {
		t.Fatal("failure return replaced original native request")
	}
	workflowBoundarySingleLaunch(t, root, op)
	if !harness.NativeJobAlive(op.Directory) {
		t.Fatal("failure return cancelled independent native work")
	}
}

func TestWorkflowHostBoundaryDoesNotWaitForNativeStartup(t *testing.T) {
	f, root, streams := workflowHostBoundaryFixture(t, true)
	barrier := t.TempDir()
	t.Setenv("WORKFLOW_HOST_BOUNDARY_START", barrier)
	t.Cleanup(func() { mustWriteCLI(t, filepath.Join(barrier, "release"), "release original startup\n") })
	run, err := f.Show()
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	service, stopService := context.WithCancel(context.Background())
	var consumers sync.WaitGroup
	defer func() { stopService(); consumers.Wait() }()
	streams.Context, streams.consumerContext, streams.consumerWaits = ctx, service, &consumers
	streams.consumerRuns = &sync.Map{}
	consumed, err := consumeWorkflow(streams, f, root, run.RunID)
	if err != nil || ctx.Err() != nil || consumed.Boundary != workflowBlocked || len(consumed.Blocked) == 0 {
		t.Fatal("host boundary waited for unrelated startup", consumed.Boundary, consumed.Blocked, err)
	}
	var directory string
	workflowBoundaryWait(t, func() bool {
		body, err := os.ReadFile(filepath.Join(barrier, "ready"))
		directory = string(body)
		return err == nil
	}, "supervisor startup barrier")
	if _, err := os.Stat(filepath.Join(directory, "process.json")); !os.IsNotExist(err) {
		t.Fatal("startup crossed unreleased barrier", err)
	}
	mustWriteCLI(t, filepath.Join(barrier, "release"), "release original startup\n")
	op := workflowBoundaryRunning(t, f, host.Devin)
	original := readNativeConsumerFile(t, filepath.Join(op.Directory, "process.json"))
	owner, err := streams.Application.Open(root, run.RunID)
	if err != nil {
		t.Fatal(err)
	}
	done := make(chan workflowOutcome, 1)
	go func() {
		resumed, err := consumeWorkflow(streams, owner, root, run.RunID)
		done <- workflowOutcome{resumed, err}
	}()
	select {
	case result := <-done:
		t.Fatal("the same failure interrupted the next drive", result.result.Boundary, result.result.Blocked, result.err)
	case <-time.After(750 * time.Millisecond):
	}
	workflowBoundaryPreservesProcess(t, op.Directory, original, readNativeConsumerFile(t, filepath.Join(op.Directory, "process.json")))
	if !harness.NativeJobAlive(op.Directory) {
		t.Fatal("reopen replaced original startup")
	}
	workflowBoundarySingleLaunch(t, root, op)
	mustWriteCLI(t, filepath.Join(op.Directory, "release"), "finish the original execution\n")
	reply := <-done
	if reply.err != nil || reply.result.Boundary != workflowAsk || askIndex(t, reply.result.Run, workflow.ControlRecovery) == 0 {
		t.Fatal("drive lost the independent execution's recovery", reply.result.Boundary, reply.result.Blocked, reply.err)
	}
	for source, reason := range consumed.Blocked {
		if reply.result.Blocked[source] != reason {
			t.Fatal("recovery hid the original blocked source", source, reply.result.Blocked)
		}
	}
}

func TestWorkerCommandReadsOnlyTheRegisteredChildsContext(t *testing.T) {
	base, root, _ := workflowHostBoundaryFixture(t, true)
	controller := host.Call{Provider: host.Codex, Session: os.Getenv("CODEX_THREAD_ID"), Turn: workflowHostBoundaryTurn}
	issued, err := base.AdmitAndAdvance(context.Background(), app.Session{Provider: controller.Provider, Parent: controller.Session, Caller: controller, ReceiveOperations: func() bool { return true }})
	if err != nil {
		t.Fatal(err)
	}
	var op workflow.ExecutionOperation
	for _, value := range issued.Operations {
		if value.Provider == host.Codex {
			op = value
			break
		}
	}
	if op.Ref.ExecutionID == "" {
		t.Fatal("no original child operation", issued.Blocked)
	}
	original := readNativeConsumerFile(t, filepath.Join(op.Directory, "native-request.json"))
	material := readNativeConsumerFile(t, op.Material.Path)
	caller := host.Call{Provider: host.Codex, Session: "33333333-3333-4333-8333-333333333333", Parent: op.Parent}
	input := workflowWorkerInput{Root: root, Execution: op.Ref, Operation: "workspace", Arguments: json.RawMessage(`{"action":"context","section":"development"}`)}
	streams := testIO()
	streams.nativeCall = &caller
	if _, err := callWorkflowWorker(input, streams); err == nil {
		t.Fatal("unregistered child read the issued context")
	}
	native := nativeConsumerSource(t, op, caller.Session, "44444444-4444-4444-8444-444444444444")
	fact := nativeConsumerFact(t, op, native, workflow.ExecutionRunning, "")
	event, err := base.ExecutionObservation(op.Ref, fact, host.Call{Provider: host.Codex, Session: op.Parent})
	if err != nil {
		t.Fatal(err)
	}
	if accepted, _, err := base.Submit(event); err != nil || accepted.Status != "ACCEPTED" {
		t.Fatal(accepted, err)
	}
	wrong := caller
	wrong.Session = "55555555-5555-4555-8555-555555555555"
	denied := streams
	denied.nativeCall = &wrong
	if _, err := callWorkflowWorker(input, denied); err == nil {
		t.Fatal("another child read the registered context")
	}
	var signed worker.Material
	if err := json.Unmarshal(material, &signed); err != nil {
		t.Fatal(err)
	}
	sections, err := worker.ContextSections(signed.Input)
	if err != nil || len(sections["development"]) == 0 {
		t.Fatal("original development contract missing", err)
	}
	want, err := worker.RenderContext("development", sections["development"])
	if err != nil {
		t.Fatal(err)
	}
	t.Setenv("CODEX_THREAD_ID", caller.Session)
	execution, _ := json.Marshal(op.Ref)
	for range 2 {
		var stdout, stderr bytes.Buffer
		args := []string{"workflow", "worker", "--root", root, "--execution-json", string(execution), "--operation", input.Operation, "--arguments", string(input.Arguments)}
		if code := Run("formal-gates", args, IO{Application: testDependencies(), Services: testExecutionServices(), Stdout: &stdout, Stderr: &stderr}); code != 0 {
			t.Fatal(stderr.String())
		}
		var page struct{ Lines []string }
		if err := json.Unmarshal(stdout.Bytes(), &page); err != nil || strings.Join(page.Lines, "") != want {
			t.Fatal("original business context changed", stdout.String(), err)
		}
		if !bytes.Equal(original, readNativeConsumerFile(t, filepath.Join(op.Directory, "native-request.json"))) || !bytes.Equal(material, readNativeConsumerFile(t, op.Material.Path)) {
			t.Fatal("reading the context changed immutable original bytes")
		}
	}
}

func assertWorkflowHostBoundary(t *testing.T, rootHost bool) {
	t.Helper()
	f, root, streams := workflowHostBoundaryFixture(t, rootHost)
	if !rootHost {
		reviseWorkflowSliceDeliverables(t, f, root)
	}
	run, err := f.Show()
	if err != nil {
		t.Fatal(err)
	}
	ids := []string{run.RunID}
	for _, id := range run.SliceChildren {
		child, err := testDependencies().Open(root, id)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := child.RequestWorkflowChoice(); err != nil {
			t.Fatal(err)
		}
		current, err := child.Show()
		if err != nil || len(current.PendingAsks) != 1 || current.PendingAsks[0].Control != workflow.ControlSelectRoute {
			t.Fatal("original child route missing or duplicated", current.PendingAsks, err)
		}
		candidate, err := child.PrepareControl(app.ControlInput{Ask: 1, Choice: "approve", Reason: "Validate original child responsibility"})
		if err != nil {
			t.Fatal(err)
		}
		if accepted, _, err := submitCLIControlWithHost(t, child, candidate); err != nil || accepted.Status != "ACCEPTED" {
			t.Fatal(accepted, err)
		}
		ids = append(ids, id)
	}
	type evidence struct {
		operation        workflow.ExecutionOperation
		process, request []byte
	}
	originals := map[string]evidence{}
	materials := map[string]workflow.WorkerMaterial{}
	for range 2 {
		for _, id := range ids {
			owner, err := streams.Application.Open(root, id)
			if err != nil {
				t.Fatal(err)
			}
			// The consumer returns at the missing channel's boundary on its own.
			streams.Context = testWaitContext(t, t.Context())
			consumed, err := consumeWorkflow(streams, owner, root, id)
			if err != nil || consumed.Boundary != workflowBlocked {
				t.Fatal("missing child channel waited for unrelated work", id, consumed.Boundary, consumed.Blocked, err)
			}
			projections := []workflowConsumption{consumed}
			for _, child := range consumed.Children {
				projections = append(projections, child)
			}
			blocked := false
			for _, view := range projections {
				for action, ref := range view.Run.WorkerMaterials {
					if previous, ok := materials[view.Run.RunID+":"+action]; ok && previous != ref {
						t.Fatal("reopen changed original material", action)
					}
					materials[view.Run.RunID+":"+action] = ref
					if strings.Contains(view.Blocked[action], "HOST_SUBAGENT_UNAVAILABLE") {
						blocked = true
					}
				}
				child, err := streams.Application.Open(root, view.Run.RunID)
				if err != nil {
					t.Fatal(err)
				}
				ops, err := nativeConsumerOperations(child)
				if err != nil {
					t.Fatal(err)
				}
				for _, op := range ops {
					if op.Parent != "" {
						t.Fatal("unavailable child channel claimed original work", op.Ref)
					}
					archiveNativeConsumer(t, root, op)
					t.Logf("original runner run=%s action=%s directory=%s", op.Ref.RunID, op.Material.ActionID, op.Directory)
					workflowBoundaryWait(t, func() bool { return harness.NativeJobAlive(op.Directory) }, "independent native writer")
					current := evidence{op, readNativeConsumerFile(t, filepath.Join(op.Directory, "process.json")), readNativeConsumerFile(t, filepath.Join(op.Directory, "native-request.json"))}
					if previous, ok := originals[op.Ref.ExecutionID]; ok {
						workflowBoundaryPreservesProcess(t, op.Directory, previous.process, current.process)
						if previous.operation.Ref != op.Ref || previous.operation.Material != op.Material || !bytes.Equal(previous.request, current.request) {
							t.Fatal("reentry replaced original native execution or request")
						}
					}
					originals[op.Ref.ExecutionID] = current
					workflowBoundarySingleLaunch(t, root, op)
				}
			}
			if !blocked {
				t.Fatal("original capability refusal missing", consumed.Blocked)
			}
		}
	}
	if len(originals) == 0 {
		t.Fatal("parallel native work was not started")
	}
	for _, original := range originals {
		op := original.operation
		if !harness.NativeJobAlive(op.Directory) {
			t.Fatal("foreground return stopped independent writer")
		}
		var request struct {
			Engine struct {
				Root, RunID    string
				Execution      workflow.ExecutionRef
				WorkerMaterial workflow.WorkerMaterial
			}
		}
		if json.Unmarshal(original.request, &request) != nil || request.Engine.Root != root || request.Engine.RunID != op.Ref.RunID || request.Engine.Execution != op.Ref || request.Engine.WorkerMaterial != op.Material {
			t.Fatal("request lost exact original issuance")
		}
		mustWriteCLI(t, filepath.Join(op.Directory, "release"), "release native peer\n")
		workflowBoundaryWait(t, func() bool { _, err := os.Stat(filepath.Join(op.Directory, "exit.json")); return err == nil }, "native completion receipt")
		var receipt *workflow.ExecutionObservation
		for range 2 {
			owner, err := streams.Application.Open(root, op.Ref.RunID)
			if err != nil {
				t.Fatal(err)
			}
			streams.Context = testWaitContext(t, t.Context())
			consumed, err := consumeWorkflow(streams, owner, root, op.Ref.RunID)
			if err != nil || consumed.Boundary != workflowAsk && consumed.Boundary != workflowBlocked {
				t.Fatal("completion did not use original consumer", consumed.Boundary, err)
			}
			attempt, execution, err := nativeConsumerState(t, owner).Execution(op.Ref)
			if err != nil || execution.Termination() == nil || execution.Termination().Cause != workflow.ExecutionFailed || !strings.Contains(execution.Termination().Reason, "controlled native failure") || attempt.BusinessFailures != 0 {
				t.Fatal("failed native source lost original cause/budget", execution, err)
			}
			if receipt != nil && !reflect.DeepEqual(receipt, execution.Observed) {
				t.Fatal("reopen changed original native terminal receipt")
			}
			receipt = execution.Observed
			matched := 0
			for _, recovery := range consumed.Run.RecoveryRecords {
				if recovery.ActionID == op.Material.ActionID && recovery.AttemptID == op.Ref.AttemptID && strings.Contains(recovery.InterruptionReason, "controlled native failure") {
					matched++
				}
			}
			if matched != 1 {
				t.Fatal("original failure did not retain one recovery", consumed.Run.RecoveryRecords)
			}
			workflowBoundarySingleLaunch(t, root, op)
		}
	}
}

func workflowBoundaryWait(t *testing.T, ready func() bool, reason string) {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for !ready() {
		if time.Now().After(deadline) {
			t.Fatal("timed out waiting for", reason)
		}
		time.Sleep(10 * time.Millisecond)
	}
}
func workflowBoundaryRunning(t *testing.T, f *app.Application, provider string) workflow.ExecutionOperation {
	t.Helper()
	var found workflow.ExecutionOperation
	workflowBoundaryWait(t, func() bool {
		ops, err := nativeConsumerOperations(f)
		if err != nil {
			return false
		}
		for _, op := range ops {
			if op.Provider == provider && harness.NativeJobAlive(op.Directory) {
				found = op
				return true
			}
		}
		return false
	}, "original running native operation")
	return found
}
func workflowBoundarySingleLaunch(t *testing.T, root string, op workflow.ExecutionOperation) {
	t.Helper()
	workflowBoundaryWait(t, func() bool {
		_, err := os.Stat(filepath.Join(op.Directory, "identity.json"))
		return err == nil
	}, "original native child entry")
	var process struct {
		ChildStartAttempted *bool `json:"child_start_attempted"`
	}
	if err := json.Unmarshal(readNativeConsumerFile(t, filepath.Join(op.Directory, "process.json")), &process); err != nil || process.ChildStartAttempted == nil || !*process.ChildStartAttempted {
		t.Fatal("native child crossed an unrecorded start boundary", process, err)
	}
	calls := readNativeConsumerFile(t, filepath.Join(root, ".gates", "supervisor-calls"))
	if strings.Count(string(calls), "harness|supervise|"+op.Directory+"\n") != 1 {
		t.Fatal("original native invocation was restarted", string(calls))
	}
}

func workflowBoundaryPreservesProcess(t *testing.T, directory string, before, after []byte) {
	t.Helper()
	var original, current map[string]json.RawMessage
	if json.Unmarshal(before, &original) != nil || json.Unmarshal(after, &current) != nil {
		t.Fatal("original process evidence is not structured", string(before), string(after))
	}
	var wasAttempted, isAttempted *bool
	if json.Unmarshal(original["child_start_attempted"], &wasAttempted) != nil || json.Unmarshal(current["child_start_attempted"], &isAttempted) != nil || wasAttempted == nil || isAttempted == nil || *wasAttempted && !*isAttempted {
		t.Fatal("child start boundary is missing or moved backwards", string(before), string(after))
	}
	delete(original, "child_start_attempted")
	delete(current, "child_start_attempted")
	if len(original) != 4 || !reflect.DeepEqual(original, current) {
		t.Fatal("original process identity changed", string(before), string(after))
	}
	var identity struct {
		PID, PGID     int
		StartedAt     float64 `json:"started_at"`
		RequestDigest string  `json:"request_digest"`
	}
	if err := json.Unmarshal(before, &identity); err != nil || identity.PID <= 0 || identity.PGID <= 0 || identity.StartedAt <= 0 {
		t.Fatal("original process identity is incomplete", identity, err)
	}
	var request any
	decoder := json.NewDecoder(bytes.NewReader(readNativeConsumerFile(t, filepath.Join(directory, "request.json"))))
	decoder.UseNumber()
	if err := decoder.Decode(&request); err != nil {
		t.Fatal(err)
	}
	digest, err := proofcodec.CanonicalDigest(request)
	if err != nil || identity.RequestDigest != digest {
		t.Fatal("original process lost its request binding", identity, digest, err)
	}
}
func workflowBoundaryStart(t *testing.T, f *app.Application, provider string) workflow.ExecutionOperation {
	t.Helper()
	run, err := f.Show()
	if err != nil {
		t.Fatal(err)
	}
	base, err := testDependencies().Open(f.Root(), run.RunID)
	if err != nil {
		t.Fatal(err)
	}
	issued, err := base.AdmitAndAdvance(context.Background(), app.Session{Caller: runController(t, base)})
	if err != nil {
		t.Fatal(err)
	}
	for _, op := range issued.Operations {
		if op.Provider == provider {
			_, services := nativePeerDependencies()
			fact, err := harness.PerformExecution(context.Background(), op, services)
			if err != nil {
				t.Fatal(err)
			}
			event, err := workflow.NewExecutionObservationEvent(fact)
			if err != nil {
				t.Fatal(err)
			}
			if accepted, _, err := base.Submit(event); err != nil || accepted.Status != "ACCEPTED" {
				t.Fatal(accepted, err)
			}
			t.Cleanup(func() { stopNativeRunner(t, op, services) })
			return op
		}
	}
	t.Fatal("no original runner operation", issued.Blocked)
	return workflow.ExecutionOperation{}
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
		code := Run("formal-gates", args, IO{Application: testDependencies(), Services: testExecutionServices(), Stdout: &stdout, Stderr: &stderr})
		if code == 0 {
			t.Fatal("ordinary model settings write disabled a live bound route without user interaction", selection)
		}
		if !strings.Contains(stderr.String(), workflowUserControlRequired) {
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
	if code := Run("formal-gates", []string{"settings", "set", "--root", root, "--configuration", "template", "--flow-node", "gate", "--enabled", "false"}, IO{Application: testDependencies(), Services: testExecutionServices(), Stdout: &stdout, Stderr: &stderr}); code != 0 {
		t.Fatal("nonbound template was blocked", stderr.String())
	}
	if _, err := settings.EditConfiguration(root, home, "project", run.Configuration.Name, nil, func(value *settings.Configuration) error {
		choice := value.Execution["development"]
		choice.Model, choice.ReasoningEffort = "chosen-model", "high"
		value.Execution["development"] = choice
		return nil
	}, testDependencies().ConfigurationWriteGuard(root, nil)); err != nil {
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
	var preview app.ConfigurationChange
	_, err = settings.EditConfiguration(root, home, "project", run.Configuration.Name, nil, func(value *settings.Configuration) error {
		value.SetFlowNodeEnabled("gate", false)
		return nil
	}, testDependencies().ConfigurationWriteGuard(root, func(change app.ConfigurationChange) error {
		preview = change
		return nil
	}))
	if err != nil || preview.Name != run.Configuration.Name || len(preview.Effects) != 1 || preview.Effects[0].RunID != run.RunID || len(preview.Effects[0].Nodes) != 1 || preview.Effects[0].Nodes[0] != "gate" || preview.Digest == "" {
		t.Fatal("user route change lost exact original binding/effects", preview, err)
	}
	reopened, err := testDependencies().Open(root, run.RunID)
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

func TestWorkflowFullTestExecutionConsumesIndependentNativeWork(t *testing.T) {
	if testkit.RunNativePackageTest(t) {
		return
	}
	f, root, streams := workflowHostBoundaryFixture(t, true)
	for _, pair := range [][]string{{"user.name", "Command Fixture"}, {"user.email", "command@example.invalid"}} {
		if _, err := (vcs.ExecRunner{}).Run(root, "git", append([]string{"config"}, pair...)...); err != nil {
			t.Fatal(err)
		}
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
		completion := &developmentplan.DevelopmentCompletion{DoD: map[string]string{}, Handoff: "Isolated command fixture is ready for verification"}
		for _, dod := range batch.DoD {
			completion.DoD[dod.ID] = dod.Description + " verified"
		}
		for _, point := range batch.RequirementPoints {
			completion.RequirementResults = append(completion.RequirementResults, requirement.PointResult{PointID: point, Status: "PASS", Evidence: "The isolated command implements " + point})
		}
		operation := workflowExecutionFixture(t, f, id)
		archiveNativeConsumer(t, root, operation)
		for _, event := range []workflow.Event{workflowExecutionEvent(t, operation, workflow.ExecutionStarted, "")} {
			if accepted, _, err := f.Submit(event); err != nil || accepted.Status != "ACCEPTED" {
				t.Fatal("original development lifecycle rejected", accepted, err)
			}
		}
		current, err := streams.Application.ExecutionContext(operation.Directory)
		if err != nil {
			t.Fatal(err)
		}
		readOnly, err := worker.ReadOnly(current)
		if err != nil {
			t.Fatal(err)
		}
		if readOnly {
			commands := []string{commandfixture.Shell("printf built", "[Console]::WriteLine('built')"), commandfixture.Shell("printf suite", "[Console]::WriteLine('suite')")}
			prepareBody, err := json.Marshal(worker.DevelopmentContinuation{Commands: commands, Summary: "Prepared original complete component checks", RemainingWork: "Implement the confirmed component"})
			if err != nil {
				t.Fatal(err)
			}
			prepare, err := worker.DecodeResultWithFacts(current, workflow.EventID("prepare:"+operation.Ref.ExecutionID), prepareBody, "prepared:"+operation.Ref.ExecutionID, nil, nil)
			if err != nil {
				t.Fatal(err)
			}
			prepare.Result.Execution = operation.Ref
			if accepted, _, err := f.Submit(prepare); err != nil || accepted.Status != "ACCEPTED" {
				t.Fatal("original development preparation rejected", accepted, err)
			}
			current, err = streams.Application.ExecutionContext(operation.Directory)
			if err != nil {
				t.Fatal(err)
			}
		}
		for _, path := range batch.Artifacts {
			mustWriteCLI(t, filepath.Join(input.Workspace.Path, filepath.FromSlash(path)), "package main\n")
		}
		sequence++
		evidence := &workflow.DevelopmentEvidence{Completion: completion, Paths: batch.Artifacts, Summary: "Implemented isolated command component", Commands: []string{commandfixture.Shell("printf built", "[Console]::WriteLine('built')"), commandfixture.Shell("printf suite", "[Console]::WriteLine('suite')")}}
		if accepted, _, err := f.Submit(workflow.Event{ID: workflow.EventID(fmt.Sprintf("pending-suite-result-%d", sequence)), Kind: workflow.KindWorkerResult, Result: &workflow.WorkerResultPayload{Execution: operation.Ref, SourceResult: worker.SubmissionSource(current), ActionID: id, Provider: operation.Provider, Outcome: workflow.OutcomePass, PayloadDigest: fmt.Sprintf("original-command-%d", sequence), Validation: &workflow.ValidationResult{Binding: input.Binding, Status: "PASS", Development: evidence}}}); err != nil || accepted.Status != "STAGED" {
			t.Fatal("original development result rejected", accepted, err)
		}
		if accepted, _, err := f.Submit(workflowExecutionEvent(t, operation, workflow.ExecutionEnded, workflow.ExecutionCompleted)); err != nil || accepted.Status != "ACCEPTED" {
			t.Fatal("original development completion rejected", accepted, err)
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
		if len(app.FullTestChecks(run)) > 0 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("original complete check was not issued", run.PendingAsks, run.PendingActions, run.RecoveryRecords)
		}
		time.Sleep(10 * time.Millisecond)
	}
	var qaDirectories []string
	baseOwner, err := testDependencies().Open(root, run.RunID)
	if err != nil {
		t.Fatal(err)
	}
	pending, err := baseOwner.AdmitAndAdvance(context.Background(), app.Session{})
	if err != nil {
		t.Fatal(err)
	}
	_, services := nativePeerDependencies()
	for _, operation := range pending.Operations {
		if operation.Provider != host.Devin {
			continue
		}
		directory := operation.Directory
		qaDirectories = append(qaDirectories, directory)
		mustWriteCLI(t, filepath.Join(directory, "release"), "release isolated native peer\n")
		fact, err := harness.PerformExecution(context.Background(), operation, services)
		if err != nil {
			t.Fatal(err)
		}
		event, err := workflow.NewExecutionObservationEvent(fact)
		if err != nil {
			t.Fatal(err)
		}
		if _, _, err := f.Submit(event); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { stopNativeRunner(t, operation, services) })
	}
	if len(qaDirectories) == 0 {
		t.Fatal("complete check fixture lost independent native QA work")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	streams.Context = ctx
	var consumed workflowConsumption
	for {
		consumed, err = consumeWorkflow(streams, f, root, run.RunID)
		var changed *persistence.FingerprintChangedError
		if !errors.As(err, &changed) || ctx.Err() != nil {
			break
		}
		t.Log("native completion changed the observed facts; re-observing the original run")
	}
	if err != nil || ctx.Err() != nil || consumed.Run.RunID != run.RunID {
		t.Fatal("complete check prevented real consumer dispatch", consumed.Boundary, err, ctx.Err())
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
	owner, err := testDependencies().Open(root, run.RunID)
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
				if _, err := settings.EditConfiguration(rootB, os.Getenv("HOME"), "project", run.Configuration.Name, nil, func(c *settings.Configuration) error {
					c.SetFlowNodeEnabled("repair", false)
					return nil
				}); err != nil {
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
			code := Run("formal-gates", []string{"settings", "set", "--root", rootB, "--scope", "user", "--configuration", run.Configuration.Name, "--flow-node", "gate", "--enabled", "false"}, IO{Application: testDependencies(), Services: testExecutionServices(), Stdout: &stdout, Stderr: &stderr})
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
			refusal := workflowUserControlRequired
			if shadow {
				refusal = "not the user scope; select its source scope"
			}
			if !strings.Contains(stderr.String(), refusal) {
				t.Fatal("shared configuration refusal did not describe the user boundary", stderr.String())
			}
			after, err := os.ReadFile(effective.Files[0])
			if err != nil || !bytes.Equal(before, after) {
				t.Fatal("rejected cross-project edit changed the shared user source", err)
			}
			// Deleting or renaming selects the value's source scope, which project
			// B's override owns when it shadows the shared name.
			removalRefusal := workflowUserControlRequired
			if shadow {
				removalRefusal = "select its source scope"
			}
			for _, command := range [][]string{{"delete"}, {"rename", "--name", "shared-renamed"}} {
				operation := append([]string{command[0], "--root", rootB, "--scope", "user", "--configuration", run.Configuration.Name}, command[1:]...)
				var out, errout bytes.Buffer
				if code := Run("formal-gates", append([]string{"settings"}, operation...), IO{Application: testDependencies(), Services: testExecutionServices(), Stdout: &out, Stderr: &errout}); code == 0 || !strings.Contains(errout.String(), removalRefusal) {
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
			if code := Run("formal-gates", []string{"settings", "set", "--root", rootA, "--scope", "project", "--configuration", run.Configuration.Name, "--flow-node", "gate", "--enabled", "false"}, IO{Application: testDependencies(), Services: testExecutionServices(), Stdout: &stdout, Stderr: &stderr}); code == 0 || !strings.Contains(stderr.String(), workflowUserControlRequired) {
				t.Fatal("same-name project override bypassed the original user-bound run", stderr.String())
			}
			projectAfter, readErr := os.ReadFile(projectPath)
			if readErr != nil && !os.IsNotExist(readErr) || !bytes.Equal(projectBefore, projectAfter) {
				t.Fatal("rejected project shadow edit changed its source", readErr)
			}
			// User edits select a context where the user source is effective.
			configurationRoot := rootB
			if shadow {
				configurationRoot = rootA
			}
			if _, err := settings.EditConfiguration(configurationRoot, os.Getenv("HOME"), "user", run.Configuration.Name, nil, func(c *settings.Configuration) error {
				choice := c.Execution["development"]
				choice.Model, choice.ReasoningEffort = "selected-model", "high"
				c.Execution["development"] = choice
				return nil
			}, testDependencies().ConfigurationWriteGuard(configurationRoot, nil)); err != nil {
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
			args := []string{"set", "--root", configurationRoot, "--scope", "user", "--configuration", run.Configuration.Name, "--flow-node", "gate", "--enabled", "false"}
			beforeCancel, err := os.ReadFile(effective.Files[0])
			if err != nil {
				t.Fatal(err)
			}
			cancelled := errors.New("fixture user cancelled")
			if _, err := runSettingsCommand(args, IO{Application: testDependencies(), Services: testExecutionServices()}, func(app.ConfigurationChange) error {
				return cancelled
			}, nil); !errors.Is(err, cancelled) {
				t.Fatal("shared configuration cancellation was not preserved", err)
			}
			if current, err := os.ReadFile(effective.Files[0]); err != nil || !bytes.Equal(current, beforeCancel) {
				t.Fatal("cancelled shared change wrote bytes", err)
			}
			_, err = runSettingsCommand(args, IO{Application: testDependencies(), Services: testExecutionServices()}, nil, nil)
			var required *app.ConfigurationUserControlRequired
			if !errors.As(err, &required) {
				t.Fatal("shared source did not produce its exact original preview", err)
			}
			if _, err := settings.EditConfiguration(configurationRoot, os.Getenv("HOME"), "user", run.Configuration.Name, nil, func(c *settings.Configuration) error {
				choice := c.Execution["development"]
				choice.ReasoningEffort = "medium"
				c.Execution["development"] = choice
				return nil
			}, testDependencies().ConfigurationWriteGuard(configurationRoot, nil)); err != nil {
				t.Fatal(err)
			}
			beforeRetry, err := os.ReadFile(effective.Files[0])
			if err != nil {
				t.Fatal(err)
			}
			changed := errors.New("configuration effects changed after user confirmation; reload and retry")
			if _, err := runSettingsCommand(args, IO{Application: testDependencies(), Services: testExecutionServices()}, func(actual app.ConfigurationChange) error {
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
			if _, err := runSettingsCommand(args, IO{Application: testDependencies(), Services: testExecutionServices(), Stdout: &stdout, Stderr: &stderr}, func(actual app.ConfigurationChange) error {
				confirmations++
				if actual.Scope != "user" || actual.Source != effective.Files[0] || actual.Name != run.Configuration.Name || len(actual.Effects) != 1 || actual.Effects[0].RunID != "" || !strings.Contains(actual.Preview(), "任何读取此用户配置库的项目") {
					return fmt.Errorf("shared preview falsely narrowed the global write scope")
				}
				return nil
			}, nil); err != nil || confirmations != 1 {
				t.Fatal("actual user could not save the shared route once", err, confirmations)
			}
			if _, err := settings.EditConfiguration(configurationRoot, os.Getenv("HOME"), "user", run.Configuration.Name, nil, func(c *settings.Configuration) error {
				c.SetFlowNodeEnabled("gate", true)
				return nil
			}, testDependencies().ConfigurationWriteGuard(configurationRoot, nil)); err != nil {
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
			backend := panel.Backend{Application: testDependencies(), Root: rootB, Home: os.Getenv("HOME")}
			_, err = backend.Save("user", run.Configuration.Name, shared.Configuration, true, nil)
			if shadow {
				// The panel overwrites a named value only in its source scope; the
				// user closes the shared route through the scoped edit instead.
				if err == nil || !strings.Contains(err.Error(), "not the user scope") {
					t.Fatal("panel overwrote the user value behind a project override", err)
				}
				if _, err := runSettingsCommand(args, IO{Application: testDependencies(), Services: testExecutionServices(), Stdout: &stdout, Stderr: &stderr}, func(app.ConfigurationChange) error {
					return nil
				}, nil); err != nil {
					t.Fatal("actual user could not close the shared route behind a project override", err)
				}
			} else if err != nil {
				t.Fatal("actual panel could not save the shared user source", err)
			}
			owner, err := testDependencies().Open(rootA, run.RunID)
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
				if _, err := runSettingsCommand(rename, IO{Application: testDependencies(), Services: testExecutionServices(), Stdout: &stdout, Stderr: &stderr}, func(app.ConfigurationChange) error {
					return nil
				}, nil); err == nil || !strings.Contains(err.Error(), "select its source scope") {
					t.Fatal("rename reached the user value behind a project override", err)
				}
				return
			}
			var renameDigest string
			if _, err := runSettingsCommand(rename, IO{Application: testDependencies(), Services: testExecutionServices(), Stdout: &stdout, Stderr: &stderr}, func(change app.ConfigurationChange) error {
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
	op := workflowBoundaryStart(t, f, host.Devin)
	directory := op.Directory
	action := op.Material.ActionID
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
	request, err := f.PrepareControl(app.ControlInput{Request: workflow.ControlContinueNode, Node: node})
	if err != nil {
		t.Fatal(err)
	}
	request.Event.Request.Adoption = nil
	_, run, err = submitCLIControlWithHost(t, f, request)
	if err != nil {
		t.Fatal(err)
	}
	position := 0
	for i, ask := range run.PendingAsks {
		if ask.Control == workflow.ControlContinueNode {
			position = i + 1
		}
	}
	if position == 0 {
		t.Fatal("no original continuation request")
	}
	decision, err := f.PrepareControl(app.ControlInput{Ask: position, Choice: "approve", Reason: "User explicitly restarts the original QA design responsibility"})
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
		if intent.Terminate != nil && intent.Terminate.Execution == op.Ref {
			terminating = true
		}
	}
	if !terminating || !harness.NativeJobAlive(directory) {
		t.Fatalf("no original live termination precondition: terminating=%v alive=%v", terminating, harness.NativeJobAlive(directory))
		t.Logf("intents=%+v", run.AdapterIntents)
	}
	t.Logf("normal continuation accepted, original action=%s live=%v termination=%v directory=%s", action, harness.NativeJobAlive(directory), terminating, directory)
	if workflowReviewConversationText(run) == "" {
		t.Fatal("original termination fixture has no review feedback")
	}
	caller := host.Call{Provider: host.Codex, Session: os.Getenv("CODEX_THREAD_ID")}
	streams.nativeCall = &caller
	calls := 0
	denial := errors.New("outdated native question was presented before termination")
	streams.confirmation = func(any) error {
		calls++
		return denial
	}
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
	op := workflowBoundaryStart(t, f, host.Devin)
	directory := op.Directory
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
	streams.confirmationChannel = host.ConfirmationHostPermission
	streams.confirmation = func(any) error {
		gateCalls++
		return nil
	}
	streams.nativeForm = func(value any) error {
		forms++
		if _, ok := value.(*harness.Form); !ok {
			t.Fatal("permission fallback did not use original host form")
		}
		return refusal
	}
	run, err = f.Show()
	if err != nil {
		t.Fatal(err)
	}
	changed, err := relayWorkflowNativeInteractions(streams, root, run)
	if changed || err == nil || !strings.Contains(err.Error(), "HOST_PERMISSION_UNAVAILABLE") || gateCalls != 0 || forms != 0 {
		t.Fatal("containing drive permission replaced native user choice", changed, err, gateCalls, forms)
	}
	streams.confirmationChannel = host.ConfirmationElicitation
	streams.nativeForm = func(any) error {
		permissionCalls++
		return refusal
	}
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

func TestWorkflowNativeControlRejectionReachesWorker(t *testing.T) {
	if testkit.RunNativePackageTest(t) {
		return
	}
	f, root, streams := workflowHostBoundaryFixture(t, true)
	t.Setenv("WORKFLOW_PENDING_NATIVE_QUESTION", "1")
	operation := workflowBoundaryStart(t, f, host.Devin)
	workflowBoundaryWait(t, func() bool {
		_, err := os.Stat(filepath.Join(operation.Directory, "interaction-pending.json"))
		return err == nil
	}, "original worker permission")
	run, err := f.Show()
	if err != nil {
		t.Fatal(err)
	}
	streams.confirmationChannel = host.ConfirmationHostPermission
	calls := 0
	streams.nativeControl = func(_ context.Context, request any) (json.RawMessage, error) {
		calls++
		args := request.(map[string]any)
		candidate, err := harness.ReadNativeDecisionMaterial(args["material"].(string))
		if args["root"] != root || args["run"] != 1 || err != nil || candidate.Directory != operation.Directory ||
			candidate.Pending["request_id"] != "peer-permission" || candidate.Selection.Choice != 1 {
			t.Fatal("native control lost original worker identity or operation", args, candidate, err)
		}
		return nil, fmt.Errorf("original permission: %w", harness.ErrHostPermissionRejected)
	}
	changed, err := relayWorkflowNativeInteractions(streams, root, run)
	if err != nil || !changed || calls != 1 {
		t.Fatal("worker permission did not receive the single host decision", changed, calls, err)
	}
	var answer map[string]any
	workflowBoundaryWait(t, func() bool {
		return readJSONFileInto(filepath.Join(operation.Directory, "peer-answer-consumed.json"), &answer) == nil
	}, "worker receipt of the original rejection")
	if answer["request_id"] != "peer-permission" || answer["option"] != "reject-once" || answer["confirmation"] != "host-permission" || answer["cancel"] != false {
		t.Fatal("worker consumed a different decision", answer)
	}
}

func TestWorkflowParentReviewPreservesChildSignedInterruption(t *testing.T) {
	master, root, streams := workflowHostBoundaryFixture(t, false)
	parentRun, err := master.Show()
	if err != nil {
		t.Fatal(err)
	}
	if workflowReviewConversationText(parentRun) == "" || len(parentRun.SliceChildren) == 0 {
		t.Fatal("original parent review and child responsibilities missing")
	}
	var selected string
	for _, id := range parentRun.SliceChildren {
		selected = id
		break
	}
	streams.Application.NativeConfigRoot = harness.NativeConfigRoot
	child, err := streams.Application.Open(root, selected)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := child.RequestWorkflowChoice(); err != nil {
		t.Fatal(err)
	}
	childRun, err := child.Show()
	if err != nil {
		t.Fatal(err)
	}
	position := askIndex(t, childRun, workflow.ControlSelectRoute)
	if position != 0 {
		candidate, err := child.PrepareControl(app.ControlInput{Ask: position, Choice: "approve", Reason: "User confirms original child plan"})
		if err != nil {
			t.Fatal(err)
		}
		if _, _, err := submitCLIControlWithHost(t, child, candidate); err != nil {
			t.Fatal(err)
		}
	}
	caller := codexControllerCall(t, child, os.Getenv("CODEX_THREAD_ID"))
	streams.nativeCall = &caller
	streams.nativeSource = &caller.Source
	receiver := streams
	receiver.consumerClaimOnly = true
	first, err := consumeWorkflow(receiver, child, root, selected)
	if err != nil {
		t.Fatal(err)
	}
	var op workflow.ExecutionOperation
	for _, value := range first.Operations {
		if value.Provider == host.Codex && value.Kind == workflow.ExecutionStart {
			op = value
		}
	}
	if op.Ref.ExecutionID == "" || op.Ref.RunID != selected || len(first.Operations) != 1 {
		t.Fatal("original child native Start missing", first.Blocked)
	}
	native := nativeConsumerSource(t, op, "01900000-0000-7000-8000-000000000009", "native-child-turn")
	fact := nativeConsumerFact(t, op, native, workflow.ExecutionRunning, "")
	event, err := child.ExecutionObservation(op.Ref, fact, caller)
	if err != nil {
		t.Fatal(err)
	}
	if accepted, _, err := child.Submit(event); err != nil || accepted.Status != "ACCEPTED" {
		t.Fatal("original child registration rejected", accepted, err)
	}
	parentRun = abortNativeConsumer(t, master)
	questions := 0
	streams.nativeForm = func(any) error { questions++; return errors.New("old question preceded original child stop") }
	var delivered workflow.ExecutionOperation
	for _, wantStops := range []int{1, 0} {
		reopened, err := streams.Application.Open(root, parentRun.RunID)
		if err != nil {
			t.Fatal(err)
		}
		result, err := consumeWorkflow(streams, reopened, root, parentRun.RunID)
		if err != nil || questions != 0 || result.Children[selected].Run.RunID != selected {
			t.Fatal("parent feedback hid child stop", result.Boundary, err, questions)
		}
		var signed workflow.HostActionIntent
		count := 0
		state := nativeConsumerState(t, child)
		for _, intent := range state.PendingHostActions {
			if intent.Terminate != nil && intent.Terminate.Execution == op.Ref {
				signed = intent
				count++
			}
		}
		if count != 1 {
			t.Fatal("parent abort lost exact child stop intent", count)
		}
		stops, observations := 0, 0
		for _, operation := range result.Operations {
			if operation.Kind == workflow.ExecutionStart {
				t.Fatal("abort created new native work", operation.Ref)
			}
			if operation.Kind == workflow.ExecutionObserve && operation.Ref == op.Ref {
				if operation.RequestDigest != op.RequestDigest || !bytes.Equal(operation.Reference.Payload, fact.Reference.Payload) {
					t.Fatal("parent observation changed the original child", operation)
				}
				observations++
			}
			if operation.Kind != workflow.ExecutionStop {
				continue
			}
			if operation.Ref != op.Ref || operation.ControlRequestID != signed.ActionID || !bytes.Equal(operation.Reference.Payload, fact.Reference.Payload) {
				t.Fatal("parent projection changed original child stop", operation)
			}
			if wantStops == 1 {
				delivered = operation
			}
			stops++
		}
		if stops != wantStops || observations != 1 {
			t.Fatalf("parent returned %d stops and %d observations, want %d stops and one observation: %v", stops, observations, wantStops, result.Blocked)
		}
		receipt := state.HostActionReceipts[signed.ActionID]
		if signed.ActionID != delivered.ControlRequestID || delivered.StopDelivery == 0 || receipt.StopDelivery != delivered.StopDelivery || receipt.Status != workflow.HostActionStatusUnknown {
			t.Fatal("parent lost the original unacknowledged child stop", receipt)
		}
	}
	nativeConsumerRecord(t, native.Transcript, map[string]any{"type": "event_msg", "payload": map[string]string{"type": "turn_aborted", "turn_id": "native-child-turn", "reason": "interrupted"}})
	event, err = child.ExecutionObservation(op.Ref, fact, caller)
	if err != nil {
		t.Fatal(err)
	}
	if accepted, _, err := child.Submit(event); err != nil || accepted.Status != "ACCEPTED" {
		t.Fatal(accepted, err)
	}
	result, err := consumeWorkflow(streams, master, root, parentRun.RunID)
	if err != nil || result.Run.Status != "ABORTED" || result.Boundary != "ABORTED" || result.Feedback != "" || questions != 0 {
		t.Fatal("original terminal child retained cancelled obligations", result.Boundary, result.Run.Status, result.Blocked, questions, err)
	}
	for _, operation := range result.Operations {
		if operation.Kind == workflow.ExecutionStop {
			t.Fatal("terminal child retained original Stop")
		}
	}
}

func TestWorkflowPendingDecisionKeepsConsumingRunningWork(t *testing.T) {
	if testkit.RunNativePackageTest(t) {
		return
	}
	f, root, streams := workflowHostBoundaryFixture(t, true)
	run, err := f.Show()
	if err != nil {
		t.Fatal(err)
	}
	running := workflowBoundaryStart(t, f, host.Devin).Directory
	for id, input := range run.ValidationInputs {
		if input.Handler == "engine.development.batch.v6" {
			run = requestWorkflowHandoff(t, f, id)
			break
		}
	}
	if running == "" || askIndex(t, run, workflow.ControlRecovery) == 0 {
		t.Fatal("fixture needs an explicit developer handoff beside running native work", run.PendingAsks)
	}
	// The foreground of a hosted call receives the decision at once; its
	// consumer keeps the original execution for the running work.
	service, stopService := context.WithCancel(context.Background())
	defer stopService()
	var consumers sync.WaitGroup
	hosted := streams
	hosted.Context, hosted.consumerContext, hosted.consumerWaits = context.Background(), service, &consumers
	hosted.consumerRuns = &sync.Map{}
	delivered, err := consumeWorkflow(hosted, f, root, run.RunID)
	if err != nil || delivered.Boundary != workflowAsk || askIndex(t, delivered.Run, workflow.ControlRecovery) == 0 {
		t.Fatal("pending decision was not delivered to the foreground", delivered.Boundary, err)
	}
	for !harness.NativeJobAlive(running) {
		time.Sleep(10 * time.Millisecond)
	}
	key := f.Root() + "\x00" + run.RunID
	token, owned := hosted.consumerRuns.Load(key)
	if !owned {
		t.Fatal("pending decision released its original connection consumer")
	}
	repeated, err := consumeWorkflow(hosted, f, root, run.RunID)
	if err != nil || repeated.Run.RunID != run.RunID {
		t.Fatal("reentry lost pending decision", err)
	}
	if current, ok := hosted.consumerRuns.Load(key); !ok || current != token {
		t.Fatal("reentry replaced the original connection consumer")
	}
	if !harness.NativeJobAlive(running) {
		t.Fatal("delivering the decision stopped the running native work")
	}
	stopService()
	consumers.Wait()
	if _, owned := hosted.consumerRuns.Load(key); owned {
		t.Fatal("closed connection retained consumer ownership")
	}
	if !harness.NativeJobAlive(running) {
		t.Fatal("MCP disconnect cancelled independent native work")
	}
}
