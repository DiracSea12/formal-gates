package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"runtime"
	"strings"
	"sync"
	"testing"

	"formal-gates/internal/app"
	"formal-gates/internal/engine/definition"
	"formal-gates/internal/engine/persistence"
	"formal-gates/internal/engine/testkit"
	"formal-gates/internal/engine/workflow"
	"formal-gates/internal/harness"
	"formal-gates/internal/host"
	"formal-gates/internal/prompts"
	"formal-gates/internal/settings"
)

func TestWorkflowWorkerSourceUsesOriginalProvider(t *testing.T) {
	for _, provider := range []string{"zcode", "deepseek", "claude-code", "unregistered-host"} {
		t.Run(provider, func(t *testing.T) {
			directory := t.TempDir()
			originalProvider := provider
			if descriptor, err := host.Lookup(provider); err == nil {
				originalProvider = descriptor.InstallName
			}
			source := map[string]any{"provider": "codex", "identity": "different-provider-session"}
			_, err := harness.NativeWorkerResultEvidence(originalProvider, directory, source, harness.ExecutionServices{})
			want := "NATIVE_BINDING: missing or different provider/identity"
			if provider == "unregistered-host" {
				want = "UNSUPPORTED_NATIVE_HOST: " + provider
			}
			if err == nil || !strings.Contains(err.Error(), want) {
				t.Fatalf("original material provider was not used by the native verifier: %v", err)
			}
		})
	}
}

// A terminal projection may retain the slice registry after active checkpoints
// have retired. The foreground boundary must consume terminal authority first.
func TestWorkflowConsumerReturnsTerminalBeforeChildLookup(t *testing.T) {
	isolateWorkflowConsumerHome(t)
	for _, status := range []string{"ABORTED"} {
		t.Run(status, func(t *testing.T) {
			root := t.TempDir()
			saveReviewOnlyConfiguration(t, root)
			f, _, err := testDependencies().Start(app.StartOptions{Root: testkit.WithVCSRunner(root, frozenGitRunner{}), Request: app.StartRequest{RunID: "terminal-consumer", BaseSnapshot: frozenSnapshot, DefinitionSource: app.DefaultDefinitionSource, DefinitionDigest: definition.WorkflowDefinitionDigest, IntakeConfirmationReceipt: writerIntakeReceipt(t, root)}, Admission: engineWriterAdmission(t, root)})
			if err != nil {
				t.Fatal(err)
			}
			{
				request, err := f.PrepareControl(app.ControlInput{Request: workflow.ControlAbort})
				if err != nil {
					t.Fatal(err)
				}
				request.Event.Request.Adoption = nil
				if _, _, err = submitCLIControlWithHost(t, f, request); err != nil {
					t.Fatal(err)
				}
				decision, err := f.PrepareControl(app.ControlInput{Ask: 1, Choice: "abort", Reason: "The user ends the isolated terminal checkpoint fixture."})
				if err != nil {
					t.Fatal(err)
				}
				if _, _, err = submitCLIControlWithHost(t, f, decision); err != nil {
					t.Fatal(err)
				}
			}
			directory := filepath.Join(root, app.EngineNamespace, "terminal-consumer")
			retainRetiredChildReference(t, root, "terminal-consumer")
			result, err := consumeWorkflow(IO{Application: testDependencies(), Services: testExecutionServices()}, f, root, "terminal-consumer")
			if err != nil {
				t.Fatal(err)
			}
			if result.Boundary != status || len(result.Children) != 0 {
				t.Fatalf("terminal boundary=%+v", result)
			}
			controls, err := f.ControlRuns()
			if err != nil || len(controls) != 1 || controls[0].Status != status {
				t.Fatal("terminal control projection looked up a retired child", err)
			}
			if _, err := os.Stat(filepath.Join(directory, "state.json")); !os.IsNotExist(err) {
				t.Fatal("terminal transition retained active state", err)
			}
			summaryPath := filepath.Join(directory, "terminal-summary.json")
			before, err := os.ReadFile(summaryPath)
			if err != nil {
				t.Fatal(err)
			}
			revision := result.Run.Revision
			result, err = consumeWorkflow(IO{Application: testDependencies(), Services: testExecutionServices()}, f, root, "terminal-consumer")
			if err != nil {
				t.Fatal(err)
			}
			after, err := os.ReadFile(summaryPath)
			if err != nil {
				t.Fatal(err)
			}
			if result.Boundary != status || result.Run.Revision != revision || string(before) != string(after) {
				t.Fatal("terminal replay changed evidence or boundary")
			}
		})
	}
}

func TestWorkflowConsumptionRetainsObservedChildProjection(t *testing.T) {
	isolateWorkflowConsumerHome(t)
	f, root, statePath := startEngineRunForWriterTest(t)
	// The user cancels the whole run in chat; the host submits the program's
	// original abort candidates through the conversation control path.
	request, err := f.PrepareControl(app.ControlInput{Request: workflow.ControlAbort})
	if err != nil {
		t.Fatal(err)
	}
	request.Event.Request.Adoption = nil
	if _, _, err = f.SubmitConversationControl(host.Call{}, request); err != nil {
		t.Fatal(err)
	}
	decision, err := f.PrepareControl(app.ControlInput{Ask: 1, Choice: "abort", Reason: "The user cancels the run with observed children."})
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err = f.SubmitConversationControl(host.Call{}, decision); err != nil {
		t.Fatal(err)
	}
	retainRetiredChildReference(t, root, "writer-exclusive")
	run, err := f.Drive()
	if err != nil || run.Status != "ABORTED" {
		t.Fatal("original abort did not publish terminal cleanup", run.Status, err)
	}
	if _, err := os.Stat(statePath); !os.IsNotExist(err) {
		t.Fatal("terminal abort retained active state", err)
	}
	observed := workflowConsumption{Run: app.Run{RunID: "retired-child", Status: "SLICE_READY", Revision: 7}, Boundary: "SLICE_READY"}
	for _, status := range []string{run.Status, "COMPLETE", "SLICE_READY", "RUNNING"} {
		t.Run(status, func(t *testing.T) {
			result := workflowConsumption{Run: run, Children: map[string]workflowConsumption{"retired-child": observed}}
			result.Run.Status = status
			result = workflowConsumptionFrom(app.AdvanceResult{Run: result.Run, Children: map[string]app.Run{"retired-child": observed.Run}})
			if !reflect.DeepEqual(result.Children["retired-child"], observed) {
				t.Fatal("refresh changed the historical child projection")
			}
		})
	}
}

func TestWorkflowConsumerPreservesNonterminalChildError(t *testing.T) {
	isolateWorkflowConsumerHome(t)
	f, root, statePath := startEngineRunForWriterTest(t)
	retainRetiredChildReference(t, root, "writer-exclusive")
	result, err := consumeWorkflow(IO{Application: testDependencies(), Services: testExecutionServices()}, f, root, "writer-exclusive")
	if err == nil && len(result.Blocked) == 0 || result.Run.Status == "COMPLETE" || result.Run.Status == "ABORTED" {
		t.Fatal("nonterminal child error was hidden", err)
	}
	if _, err := os.Stat(statePath); err != nil {
		t.Fatal("nonterminal error removed active state", err)
	}
	if _, err := os.Stat(filepath.Join(root, app.EngineNamespace, "writer-exclusive", "terminal-summary.json")); !os.IsNotExist(err) {
		t.Fatal("nonterminal error published terminal", err)
	}
}

// The boundary fixture retains the parent's slice reference and child's intake
// metadata after the child's active checkpoint has retired.
func retainRetiredChildReference(t *testing.T, root, runID string) {
	t.Helper()
	directory := filepath.Join(root, app.EngineNamespace, runID)
	requestRaw, err := os.ReadFile(filepath.Join(directory, "request.json"))
	if err != nil {
		t.Fatal(err)
	}
	childDirectory := filepath.Join(root, app.EngineNamespace, "retired-child")
	if err := os.MkdirAll(childDirectory, 0700); err != nil {
		t.Fatal(err)
	}
	var request app.StartRequest
	if err = json.Unmarshal(requestRaw, &request); err != nil {
		t.Fatal(err)
	}
	childRequest := request
	childRequest.RunID = "retired-child"
	childRaw, err := json.Marshal(childRequest)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(childDirectory, "request.json"), childRaw, 0600); err != nil {
		t.Fatal(err)
	}
	store, err := persistence.NewStore(directory, persistence.Config{PackageDigest: request.PackageDigest, DefinitionSource: request.DefinitionSource, InstalledTargetIdentity: request.InstalledTargetIdentity})
	if err != nil {
		t.Fatal(err)
	}
	snapshot, err := store.Load()
	if err != nil {
		path := filepath.Join(directory, "terminal-summary.json")
		body, readErr := os.ReadFile(path)
		if readErr != nil {
			t.Fatal(err, readErr)
		}
		var summary app.TerminalSummary
		if err := json.Unmarshal(body, &summary); err != nil || summary.Termination == nil {
			t.Fatal("terminal fixture has no retained state", err)
		}
		summary.Termination.SliceChildren = map[string]string{"slice": "retired-child"}
		body, err = json.Marshal(summary)
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, body, 0600); err != nil {
			t.Fatal(err)
		}
		return
	}
	var state workflow.State
	if err = json.Unmarshal(snapshot.Content, &state); err != nil {
		t.Fatal(err)
	}
	state.SliceChildren = map[string]string{"slice": "retired-child"}
	if _, err = store.Save(persistence.Transaction{ExpectedRevision: snapshot.Revision, ExpectedFingerprint: "fixture", CollectFingerprint: func() (string, error) {
		return "fixture", nil
	}, Content: &state}); err != nil {
		t.Fatal(err)
	}
}

func TestWorkflowColdExecutionConsumesClaimFrozenNativePaths(t *testing.T) {
	dependencies := testDependencies()
	if testkit.RunNativePackageTest(t) {
		return
	}
	dependencies.NativeExecutionBinding = harness.NativeBinding
	root := t.TempDir()
	receipt := writerIntakeReceipt(t, root)
	for _, args := range [][]string{{"init", "-q"}, {"config", "user.name", "Fixture"}, {"config", "user.email", "fixture@example.invalid"}, {"add", "requirements.md"}, {"commit", "-qm", "Confirmed input"}} {
		cliGit(t, root, args...)
	}
	base := strings.TrimSpace(cliGit(t, root, "rev-parse", "HEAD"))
	registry, target, generation, lease, token := testkit.Installation(t, root, "native-worker-runtime", "sha256:package", "codex")
	catalog, err := prompts.LoadPromptCatalog(filepath.Join("..", ".."))
	if err != nil {
		t.Fatal(err)
	}
	mustWriteCLI(t, filepath.Join(target, "prompts", "reviewer-base.md"), catalog.Base)
	for _, action := range catalog.Actions {
		mustWriteCLI(t, filepath.Join(target, "prompts", "actions", action.ID+".md"), action.Content)
	}
	for _, gate := range catalog.Gates {
		mustWriteCLI(t, filepath.Join(target, "gates", gate.ID+".md"), gate.Content)
	}
	admission, _, err := testkit.FixtureInstallation(app.Admission{RegistryPath: registry, Target: target, Root: root, Provider: "codex", PackageDigest: "sha256:package", InstalledTargetIdentity: "native-worker-runtime", Generation: generation, Lease: lease, Token: token})
	if err != nil {
		t.Fatal(err)
	}
	homeA, homeB, configA, configB, binA, binB := t.TempDir(), t.TempDir(), t.TempDir(), t.TempDir(), t.TempDir(), t.TempDir()
	for _, path := range []*string{&homeA, &homeB, &configA, &configB, &binA, &binB} {
		*path, err = filepath.EvalSymlinks(*path)
		if err != nil {
			t.Fatal(err)
		}
	}
	calls := filepath.Join(t.TempDir(), "help-calls")
	supervisorCalls := filepath.Join(t.TempDir(), "supervisor-calls")
	peerName := "codebuddy"
	if runtime.GOOS == "windows" {
		peerName += ".exe"
	}
	peerPath := filepath.Join(binA, peerName)
	build := exec.Command("go", "build", "-o", peerPath, filepath.Join("testdata", "native_paths_peer.go"))
	if output, err := build.CombinedOutput(); err != nil {
		t.Fatalf("build native path peer: %v\n%s", err, output)
	}
	peer, err := os.ReadFile(peerPath)
	if err != nil {
		t.Fatal(err)
	}
	for _, path := range []string{filepath.Join(binB, peerName), admission.LauncherPath} {
		if err := os.WriteFile(path, peer, 0700); err != nil {
			t.Fatal(err)
		}
	}
	product := filepath.Join(configA, "cache", "acc-product-config-v3.json")
	mustWriteCLI(t, product, `{}`)
	originalPath := os.Getenv("PATH")
	t.Setenv("HOME", homeA)
	t.Setenv("USERPROFILE", homeA)
	t.Setenv("PATH", binA+string(os.PathListSeparator)+originalPath)
	t.Setenv("CODEBUDDY_CONFIG_DIR", configA)
	t.Setenv("ACC_PRODUCT_CONFIG_PATH", "")
	t.Setenv("WORKFLOW_NATIVE_CALLS", calls)
	t.Setenv("WORKFLOW_SUPERVISOR_CALLS", supervisorCalls)
	mustWriteCLI(t, filepath.Join(root, ".gates", "config.json"), `{"capacity":2,"qaCapacity":1,"model":"selected-model","reasoningEffort":"high","tokenCap":77}`)
	if _, err := settings.SaveConfiguration(root, homeA, "project", "cold-native", "", nil); err != nil {
		t.Fatal(err)
	}
	if _, err := settings.EditConfiguration(root, homeA, "project", "cold-native", nil, func(value *settings.Configuration) error {
		value.Execution = map[string]settings.ExecutionChoice{"product-review": {Provider: "workbuddy", Model: "selected-model", ReasoningEffort: "high"}}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := settings.UseConfiguration(root, homeA, "project", "cold-native", nil); err != nil {
		t.Fatal(err)
	}
	receipt = writerIntakeReceipt(t, root)
	f, _, err := dependencies.Start(app.StartOptions{Root: root, ArtifactRoot: root, Admission: &admission, Owner: controllerBinding(root, admission.Provider, feedbackParent), Request: app.StartRequest{RunID: "native-consumer", VCS: "git", BaseSnapshot: base, IntakeConfirmationReceipt: receipt}})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(calls); !os.IsNotExist(err) {
		t.Fatal("Start performed a native probe", err)
	}
	run, err := f.Drive()
	if err != nil || len(run.WorkerMaterials) != 1 {
		t.Fatal("normal Start did not issue original worker", err)
	}
	prepared, err := f.AdmitAndAdvance(context.Background(), app.Session{Caller: runController(t, f)})
	if err != nil || len(prepared.Operations) != 1 {
		t.Fatal("original runner was not claimed", prepared.Blocked, err)
	}
	operation := prepared.Operations[0]
	if operation.Kind != workflow.ExecutionStart || operation.Parent != "" || operation.Provider != "workbuddy" {
		t.Fatal("claimed operation changed native transport", operation)
	}
	run, err = f.Show()
	if err != nil {
		t.Fatal(err)
	}
	directory := operation.Directory
	originalRequest := readNativeConsumerFile(t, filepath.Join(directory, "native-request.json"))

	t.Setenv("HOME", homeB)
	t.Setenv("USERPROFILE", homeB)
	t.Setenv("PATH", binB+string(os.PathListSeparator)+originalPath)
	t.Setenv("CODEBUDDY_CONFIG_DIR", configB)
	mustWriteCLI(t, filepath.Join(root, ".gates", "config.json"), `invalid edit ignored by cold worker`)
	f, err = dependencies.Open(root, run.RunID)
	if err != nil {
		t.Fatal(err)
	}
	fact, err := harness.PerformExecution(context.Background(), operation, testExecutionServices())
	if err != nil || fact.Kind != workflow.ExecutionStartUncertain || !strings.Contains(fact.Reason, "supervisor ended before publishing its original process identity") {
		t.Fatal("cold runner did not preserve the original uncertain launch", fact, err)
	}
	for range 2 {
		current, err := f.ExecutionOperation(operation.Ref)
		if err != nil || current.Kind != workflow.ExecutionObserve || current.Ref != operation.Ref || current.RequestDigest != operation.RequestDigest || !bytes.Equal(current.Request, originalRequest) {
			t.Fatal("cold reentry replaced the claimed execution", current, err)
		}
		if _, err := harness.PerformExecution(context.Background(), current, testExecutionServices()); !os.IsNotExist(err) {
			t.Fatal("missing original process receipt became a new launch", err)
		}
		var request map[string]any
		if err := readJSONFileInto(filepath.Join(directory, "native-request.json"), &request); err != nil {
			t.Fatal(err)
		}
		binding := request["binding"].(map[string]any)
		environment := binding["environment"].(map[string]any)
		launch := binding["launch"].(map[string]any)
		if request["provider"] != "workbuddy" || request["model"] != "selected-model" || request["reasoning_effort"] != "high" || launch["executable"] != peerPath || environment["HOME"] != homeA || environment["CODEBUDDY_CONFIG_DIR"] != configA || environment["WORKBUDDY_CONFIG_DIR"] != "" || environment["ACC_PRODUCT_CONFIG_PATH"] != product {
			t.Fatalf("consumer discovered B instead of persisted A: %v", request)
		}
	}

	if _, err := os.Stat(calls); !os.IsNotExist(err) {
		t.Fatal("claiming or observing the execution started the native program", err)
	}
	body, err := os.ReadFile(supervisorCalls)
	if err != nil || string(body) != directory+"\n" {
		t.Fatalf("actual supervisor argv lost original directory: %q %v", body, err)
	}
	shown, err := f.Show()
	if err != nil || !reflect.DeepEqual(shown.Settings, run.Settings) || !reflect.DeepEqual(shown.Cost, run.Cost) || !reflect.DeepEqual(shown.GuardBudget, run.GuardBudget) {
		t.Fatal("cold consumer changed settings, cap, cost or grants", err)
	}
	if os.Getenv("HOME") != homeB || os.Getenv("USERPROFILE") != homeB || os.Getenv("CODEBUDDY_CONFIG_DIR") != configB {
		t.Fatal("consumer changed global environment")
	}
}

// A second call observes the accepted decision through its connection's owner.
func TestWorkflowConcurrentConsumerObservesOriginalDecision(t *testing.T) {
	isolateWorkflowConsumerHome(t)
	f, root, _ := startEngineRunForWriterTest(t)
	candidate, err := f.PrepareControl(app.ControlInput{Request: workflow.ControlAbort})
	if err != nil {
		t.Fatal(err)
	}
	candidate.Event.Request.Adoption = nil
	_, pending, err := f.SubmitConversationControl(host.Call{}, candidate)
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	var consumers sync.WaitGroup
	defer func() { cancel(); consumers.Wait() }()
	streams := IO{Application: testDependencies(), Services: testExecutionServices(), Context: ctx, consumerContext: ctx, consumerWaits: &consumers, consumerRuns: &sync.Map{}}
	first, err := consumeWorkflow(streams, f, root, pending.RunID)
	if err != nil || first.Boundary != workflowAsk {
		t.Fatal(first.Boundary, err)
	}
	key := f.Root() + "\x00" + pending.RunID
	owner, held := streams.consumerRuns.Load(key)
	if !held {
		t.Fatal("original connection did not retain its consumer")
	}
	if len(first.Run.PendingAsks) != 1 || first.Run.PendingAsks[0].RequestID != pending.PendingAsks[0].RequestID {
		t.Fatal("original consumer lost the pending decision", first.Run.PendingAsks)
	}
	// The original consumer keeps advancing other work; the observer sees its current decision.
	observed, err := consumeWorkflow(streams, f, root, pending.RunID)
	if err != nil || observed.Boundary != workflowAsk || !reflect.DeepEqual(observed.Run.PendingAsks, first.Run.PendingAsks) {
		t.Fatal("parallel observer replaced or blocked the original decision", observed, err)
	}
	if current, active := streams.consumerRuns.Load(key); !active || current != owner {
		t.Fatal("observation retired or replaced the original connection owner")
	}
}

func TestWorkflowConsumerRetainsAnswerFailureWithoutBlockingNewDecision(t *testing.T) {
	isolateWorkflowConsumerHome(t)
	f, root, _ := startEngineRunForWriterTest(t)
	request, err := f.PrepareControl(app.ControlInput{Request: workflow.ControlAbort})
	if err != nil {
		t.Fatal(err)
	}
	request.Event.Request.Adoption = nil
	_, run, err := f.SubmitConversationControl(host.Call{}, request)
	if err != nil {
		t.Fatal(err)
	}
	streams := IO{Application: testDependencies(), Services: testExecutionServices(), Stdout: io.Discard, Stderr: io.Discard}
	waiting, err := consumeWorkflow(streams, f, root, run.RunID)
	if err != nil || waiting.Boundary != workflowAsk || len(waiting.Run.PendingAsks) != 1 || len(run.PendingAsks) != 1 ||
		waiting.Run.PendingAsks[0].RequestID != run.PendingAsks[0].RequestID || !reflect.DeepEqual(waiting.Run.PendingAsks[0].Options, run.PendingAsks[0].Options) {
		t.Fatal("original control did not reach its decision boundary", waiting, err)
	}
	run = waiting.Run
	job := filepath.Join(root, app.EngineNamespace, run.RunID, "native", "original-worker", "original-invocation")
	if err := os.MkdirAll(job, 0700); err != nil {
		t.Fatal(err)
	}
	for name, value := range map[string]any{
		"interaction-pending.json": []any{map[string]any{"connection": 1, "request_id": "original-question", "method": "PreToolUse", "status": "invalidated"}},
		"interaction-status.json":  []any{map[string]any{"connection": 1, "request_id": "original-question", "method": "PreToolUse", "status": "answer-send-failed", "attemptedAnswerDigest": "original-answer-digest", "error": "original stdout closed"}},
	} {
		body, err := json.Marshal(value)
		if err != nil || os.WriteFile(filepath.Join(job, name), body, 0600) != nil {
			t.Fatal("could not establish original sender evidence", err)
		}
	}
	for range 2 {
		current, err := consumeWorkflow(streams, f, root, run.RunID)
		if err != nil || current.Boundary != workflowAsk || !reflect.DeepEqual(current.Run.PendingAsks, run.PendingAsks) || !strings.Contains(current.Feedback, "original stdout closed") || !strings.Contains(current.Feedback, "original-question") || !strings.Contains(current.Feedback, "answer.json") {
			t.Fatal("retained send failure hid the real new decision or its original diagnosis", current, err)
		}
	}
	candidate, err := f.PrepareControl(app.ControlInput{Ask: 1, Choice: "abort", Reason: "The user ends the isolated run."})
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err := f.SubmitConversationControl(host.Call{}, candidate); err != nil {
		t.Fatal("retained send failure blocked the original control acceptance", err)
	}
	current, err := consumeWorkflow(streams, f, root, run.RunID)
	if err != nil || current.Boundary != "ABORTED" || !strings.Contains(current.Feedback, "original stdout closed") {
		t.Fatal("retained failure prevented terminal continuation or erased diagnosis", current, err)
	}
}

func TestWorkflowHostedConsumerCarriesOriginalAcceptedReply(t *testing.T) {
	isolateWorkflowConsumerHome(t)
	f, root, _ := startEngineRunForWriterTest(t)
	run, err := f.Show()
	if err != nil {
		t.Fatal(err)
	}
	reply := workflowUserReply{RunID: run.RunID, RequestID: "original-native-reply", Revision: run.Revision, Choice: "accept", Reason: "original user text", Accepted: true}
	ctx, cancel := context.WithCancel(context.Background())
	var consumers sync.WaitGroup
	defer func() { cancel(); consumers.Wait() }()
	result, err := consumeWorkflow(IO{Application: testDependencies(), Services: testExecutionServices(), Context: ctx, consumerContext: ctx, consumerWaits: &consumers, userReply: &reply}, f, root, run.RunID)
	if err != nil {
		t.Fatal(err)
	}
	var output bytes.Buffer
	if code, err := printCurrentWorkflowConsumption(IO{Application: testDependencies(), Services: testExecutionServices(), Stdout: &output, Stderr: io.Discard, replyRoot: root, userReply: &reply}, f, result, true, nil); err != nil || code != 0 {
		t.Fatal(code, err)
	}
	if err := json.Unmarshal(output.Bytes(), &result); err != nil {
		t.Fatal(err)
	}
	if err != nil || result.Boundary == workflowUserReplyBoundary || result.UserReply == &reply || result.UserReply == nil || *result.UserReply != reply {
		t.Fatal("hosted boundary lost or aliased the original reply", result.Boundary, result.UserReply, err)
	}
}

func isolateWorkflowConsumerHome(t *testing.T) {
	t.Helper()
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
}
