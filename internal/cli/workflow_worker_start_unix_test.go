//go:build !windows

package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"reflect"
	"strings"
	"syscall"
	"testing"
	"time"

	"formal-gates/internal/app"
	"formal-gates/internal/atomicfile"
	"formal-gates/internal/engine/definition"
	developmentplan "formal-gates/internal/engine/plan"
	"formal-gates/internal/engine/testkit"
	"formal-gates/internal/engine/vcs"
	"formal-gates/internal/engine/worker"
	"formal-gates/internal/engine/workflow"
	"formal-gates/internal/harness"
	proofcodec "formal-gates/internal/harness/proof"
	"formal-gates/internal/host"
	"formal-gates/internal/prompts"
	"formal-gates/internal/settings"
	"formal-gates/internal/validate/nativefixture"
)

func workflowSupervisorDependencies() (app.Dependencies, harness.ExecutionServices) {
	dependencies := testDependencies()
	services := testExecutionServices()
	dependencies.PerformExecution = func(ctx context.Context, operation workflow.ExecutionOperation) (workflow.ExecutionObservation, error) {
		return harness.PerformExecution(ctx, operation, services)
	}
	services.Observed = dependencies.ExecutionObserved
	services.TurnBoundary = dependencies.ExecutionTurnBoundary
	return dependencies, services
}

func recordWorkflowPeerCall(path, value string) error {
	calls, err := os.OpenFile(path, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0600)
	if err != nil {
		return err
	}
	_, err = fmt.Fprintln(calls, value)
	return errors.Join(err, calls.Close())
}

// The peer supplies the host's native protocol records. The signed supervisor,
// subprocess ownership and cancellation use the real harness.
func workflowSupervisorPeer() int {
	if len(os.Args) == 5 && os.Args[1] == "--profile" && os.Args[2] == "acp" && os.Args[3] == "--patch" {
		if err := workflowDSHTurnPeer(os.Args[4]); err != nil {
			fmt.Fprintln(os.Stderr, err)
			return 91
		}
		return 0
	}
	if len(os.Args) == 2 && os.Args[1] == "--help" {
		fmt.Println("--resume --session-id stream-json --mcp-config --tools --permission-mode dontAsk")
		return 0
	}
	if len(os.Args) != 4 || os.Args[1] != "harness" {
		return 91
	}
	directory := os.Args[3]
	switch os.Args[2] {
	case "supervise":
		if err := recordWorkflowPeerCall(os.Getenv("WORKFLOW_SUPERVISOR_CALLS"), directory); err != nil {
			fmt.Fprintln(os.Stderr, err)
			return 92
		}
		_, services := workflowSupervisorDependencies()
		observe := services.Observed
		services.Observed = func(ctx context.Context, directory string, sources ...string) error {
			if _, err := os.Stat(filepath.Join(directory, "disconnect-completion")); err == nil {
				if _, err := os.Stat(filepath.Join(directory, "exit.json")); err == nil {
					return errors.New("controlled completion connection closed")
				}
			}
			return observe(ctx, directory, sources...)
		}
		code := harness.Supervise(directory, services)
		if err := recordWorkflowPeerCall(filepath.Join(directory, "supervisor-exits"), fmt.Sprint(code)); err != nil {
			fmt.Fprintln(os.Stderr, err)
			return 92
		}
		return code
	case "native":
		var request map[string]any
		if err := readJSONFileInto(filepath.Join(directory, "native-request.json"), &request); err != nil {
			fmt.Fprintln(os.Stderr, "unexpected native runner request", request, err)
			return 93
		}
		workspace, _ := request["workspace"].(string)
		if workspace == "" {
			fmt.Fprintln(os.Stderr, "native runner request lacks its workspace")
			return 93
		}
		const identity = "controlled-session"
		var acknowledgement map[string]any
		switch request["provider"] {
		case "dsh":
			if err := recordWorkflowPeerCall(filepath.Join(directory, "native-calls"), directory); err != nil {
				fmt.Fprintln(os.Stderr, err)
				return 94
			}
			_, services := workflowSupervisorDependencies()
			return harness.RunNative(directory, os.Stderr, services)
		case "devin":
			acknowledgement = map[string]any{"sessionId": identity}
		case "workbuddy":
			acknowledgement = map[string]any{"type": "system", "subtype": "init", "session_id": identity, "cwd": workspace}
		default:
			fmt.Fprintln(os.Stderr, "unexpected native runner provider", request["provider"])
			return 93
		}
		if err := recordWorkflowPeerCall(filepath.Join(directory, "native-calls"), directory); err != nil {
			fmt.Fprintln(os.Stderr, err)
			return 94
		}
		body, err := json.Marshal(map[string]any{"identity": identity, "workspace": workspace, "acknowledgement": acknowledgement})
		if err != nil {
			fmt.Fprintln(os.Stderr, err)
			return 94
		}
		stopped := make(chan os.Signal, 1)
		signal.Notify(stopped, syscall.SIGTERM, os.Interrupt)
		defer signal.Stop(stopped)
		if err := atomicfile.Publish(filepath.Join(directory, "identity.json"), body, 0600, false); err != nil {
			fmt.Fprintln(os.Stderr, err)
			return 94
		}
		poll := time.NewTicker(10 * time.Millisecond)
		defer poll.Stop()
		for {
			select {
			case <-stopped:
				return 0
			case <-poll.C:
				if _, err := os.Stat(filepath.Join(directory, "release")); err == nil {
					return 0
				} else if !os.IsNotExist(err) {
					fmt.Fprintln(os.Stderr, err)
					return 94
				}
			}
		}
	default:
		return 91
	}
}

const workflowDSHSession = "controlled-dsh-session"

func workflowDSHTurnPeer(profilePath string) error {
	directory := filepath.Dir(profilePath)
	if profilePath != filepath.Join(directory, "profile.json") {
		return fmt.Errorf("unexpected DSH ACP profile %s", profilePath)
	}
	var profile []struct {
		Insert []struct {
			ID     string
			Config struct {
				Directory    string
				ManagedTools bool `json:"managed_tools"`
				ReadOnly     bool `json:"read_only"`
			}
		}
	}
	body, err := os.ReadFile(profilePath)
	if err != nil {
		return err
	}
	if err := json.Unmarshal(body, &profile); err != nil {
		return err
	}
	mounted := false
	for _, patch := range profile {
		for _, entry := range patch.Insert {
			if entry.ID == "harness-native" {
				mounted = entry.Config.Directory == directory && entry.Config.ManagedTools && entry.Config.ReadOnly
			}
		}
	}
	if !mounted {
		return errors.New("DSH profile did not mount the original read-only worker tools")
	}
	const model = "local-dsh-peer"
	selection, err := json.Marshal(map[string]any{"provider": "fixture", "model": model})
	if err != nil {
		return err
	}
	if err := atomicfile.Publish(filepath.Join(directory, "native-default-selection.json"), selection, 0600, false); err != nil {
		return err
	}
	var request struct {
		Provider  string
		Workspace string
		Prompt    string
	}
	body, err = os.ReadFile(filepath.Join(directory, "native-request.json"))
	if err != nil {
		return err
	}
	if err := json.Unmarshal(body, &request); err != nil {
		return err
	}
	cwd, err := os.Getwd()
	if err != nil || request.Provider != "dsh" || !vcs.SamePath(cwd, request.Workspace) || request.Prompt == "" {
		return fmt.Errorf("DSH peer is outside its signed workspace: %s %v", cwd, err)
	}
	events, err := os.OpenFile(filepath.Join(directory, "session-events.jsonl"), os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0600)
	if err != nil {
		return err
	}
	defer events.Close()
	event := func(kind string, data map[string]any) error {
		return json.NewEncoder(events).Encode(map[string]any{"sessionId": workflowDSHSession, "event": map[string]any{"type": kind, "data": data}})
	}
	decoder, encoder := json.NewDecoder(os.Stdin), json.NewEncoder(os.Stdout)
	turn := 0
	wantPrompt := request.Prompt
	for {
		var frame struct {
			ID     json.RawMessage
			Method string
			Params map[string]any
		}
		if err := decoder.Decode(&frame); errors.Is(err, io.EOF) {
			return nil
		} else if err != nil {
			return err
		}
		if err := recordWorkflowPeerCall(filepath.Join(directory, "acp-calls"), frame.Method); err != nil {
			return err
		}
		reply := map[string]any{"jsonrpc": "2.0", "id": frame.ID}
		switch frame.Method {
		case "initialize":
			if !proofcodec.ValuesEqual(frame.Params["protocolVersion"], 1) {
				return errors.New("DSH ACP initialization lost its protocol version")
			}
			reply["result"] = map[string]any{"protocolVersion": 1, "agentCapabilities": map[string]any{"sessionCapabilities": map[string]any{"close": map[string]any{}}}}
		case "session/new":
			if !proofcodec.ValuesEqual(frame.Params, map[string]any{"cwd": request.Workspace, "mcpServers": []any{}}) {
				return errors.New("DSH session creation lost its original workspace")
			}
			reply["result"] = map[string]any{"sessionId": workflowDSHSession, "configOptions": []any{map[string]any{"id": "model", "currentValue": model, "options": []any{map[string]any{"value": model}}}}}
		case "session/prompt":
			turn++
			content := []any{map[string]any{"type": "text", "text": wantPrompt}}
			if !proofcodec.ValuesEqual(frame.Params, map[string]any{"sessionId": workflowDSHSession, "prompt": content}) {
				return fmt.Errorf("DSH turn %d received a different prompt or session", turn)
			}
			claim := map[string]any{"sessionId": workflowDSHSession, "turn": turn, "inputId": fmt.Sprint("input-", turn), "content": content}
			if err := event("agent/inbox/claimed", claim); err != nil {
				return err
			}
			body, err := json.Marshal(claim)
			if err != nil {
				return err
			}
			if err := atomicfile.Publish(filepath.Join(directory, "native-source.json"), body, 0600, false); err != nil {
				return err
			}
			if turn > 1 {
				update := map[string]any{"sessionUpdate": "agent_message_chunk", "content": map[string]any{"type": "text", "text": "Original native checkpoint"}}
				if err := encoder.Encode(map[string]any{"jsonrpc": "2.0", "method": "session/update", "params": map[string]any{"sessionId": workflowDSHSession, "update": update}}); err != nil {
					return err
				}
			}
			external := os.Getenv("WORKFLOW_DSH_EXTERNAL_FAILURE") == "1"
			if external || turn <= definition.BusinessAttemptLimit {
				message, code := fmt.Sprintf("Original malformed response %d", turn), "MALFORMED_RESPONSE"
				reason := "ModelOutput: DSH_OUTPUT: " + message
				if external {
					message, code = "Original service connection lost", "TRANSPORT"
					reason = "RuntimeBlocked: DSH_RESULT: " + message
				}
				if err := event("turn/end", map[string]any{"turn": turn, "reason": map[string]any{"kind": "error", "error": map[string]any{"code": code, "message": message}}}); err != nil {
					return err
				}
				reply["error"] = map[string]any{"code": -32603, "message": "Internal error: turn failed: " + message}
				wantPrompt = fmt.Sprintf("Continue the original task from its current progress. If its context has a ruling section, follow it. DSH turn %d failed with this original error:\n%s", turn, reason)
				break
			}
			for {
				if _, err := os.Stat(filepath.Join(directory, "release")); err == nil {
					break
				} else if !os.IsNotExist(err) {
					return err
				}
				time.Sleep(10 * time.Millisecond)
			}
			if err := event("assistant/message", map[string]any{"turn": turn, "step": 1, "usage": map[string]any{"inputTokens": 100, "cacheReadTokens": 20, "outputTokens": 30}}); err != nil {
				return err
			}
			if err := event("turn/end", map[string]any{"turn": turn, "reason": map[string]any{"kind": "completed"}}); err != nil {
				return err
			}
			reply["result"] = map[string]any{"stopReason": "end_turn"}
		case "session/close":
			if !proofcodec.ValuesEqual(frame.Params, map[string]any{"sessionId": workflowDSHSession}) {
				return errors.New("DSH closed a different native session")
			}
			reply["result"] = map[string]any{}
		default:
			return fmt.Errorf("unexpected DSH ACP method %q", frame.Method)
		}
		if err := encoder.Encode(reply); err != nil {
			return err
		}
	}
}
func workflowSupervisorFixture(t *testing.T) (*app.Application, string, workflow.WorkerMaterial, IO) {
	t.Helper()
	f, root, streams := workflowSupervisorRun(t, host.Devin, false, func(configuration *settings.Configuration) {
		configuration.Execution = map[string]settings.ExecutionChoice{"product-review": {Provider: host.Devin}}
	})
	run, err := f.Drive()
	if err != nil || len(run.WorkerMaterials) != 1 {
		t.Fatal("original worker material was not issued", err, run)
	}
	if operations, err := nativeConsumerOperations(f); err != nil || len(operations) != 0 {
		t.Fatal("test setup claimed a native execution", operations, err)
	}
	var material workflow.WorkerMaterial
	for _, issued := range run.WorkerMaterials {
		material = issued
	}
	return f, root, material, streams
}

func workflowSupervisorRun(t *testing.T, provider string, gitWorkspace bool, configure func(*settings.Configuration)) (*app.Application, string, IO) {
	t.Helper()
	root, err := filepath.EvalSymlinks(testkit.ShortRoot(t))
	if err != nil {
		t.Fatal(err)
	}
	t.Setenv("FORMAL_GATES_WORKFLOW_SUPERVISOR_PEER", "1")
	t.Setenv("WORKFLOW_SUPERVISOR_CALLS", filepath.Join(root, "supervisor-calls"))
	controller := host.Claude
	if gitWorkspace {
		controller = host.Codex
	}
	admission, _, err := testkit.FixtureInstallation(workflowStartAdmission(t, root, controller))
	if err != nil {
		t.Fatal(err)
	}
	if provider == host.WorkBuddy || provider == host.DeepSeek {
		native := testkit.NativeFixturePaths(t, provider, nativefixture.Options{Executable: admission.LauncherPath, Home: t.TempDir()})
		writeJSONFile(t, filepath.Join(root, ".gates", "config.json"), native)
	} else {
		testkit.ConfigureNativePaths(t, root, provider)
	}
	testkit.ConfigureNativePaths(t, root, controller)
	home, err := os.UserHomeDir()
	if err != nil {
		t.Fatal(err)
	}
	if _, err := settings.SaveConfiguration(root, home, "project", "执行", "", nil); err != nil {
		t.Fatal(err)
	}
	if _, err := settings.EditConfiguration(root, home, "project", "执行", nil, func(configuration *settings.Configuration) error {
		configure(configuration)
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := settings.UseConfiguration(root, home, "project", "执行", nil); err != nil {
		t.Fatal(err)
	}
	executable, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	payload, err := os.ReadFile(executable)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(admission.LauncherPath, payload, 0700); err != nil {
		t.Fatal(err)
	}
	base := frozenSnapshot
	workspace := root
	if gitWorkspace {
		writeWriterRequirement(t, root)
		mustWriteCLI(t, filepath.Join(root, "README.md"), "two independent command components\n")
		mustWriteCLI(t, filepath.Join(root, ".gitignore"), ".gates/\nsupervisor-calls\n")
		commitWorkflowInputs(t, root)
		base = strings.TrimSpace(cliGit(t, root, "rev-parse", "HEAD"))
	} else {
		workspace = testkit.WithVCSRunner(root, frozenGitRunner{})
	}
	dependencies, services := workflowSupervisorDependencies()
	f, _, err := dependencies.Start(app.StartOptions{
		Root: workspace, ArtifactRoot: root, Admission: &admission, Owner: controllerBinding(root, controller, feedbackParent),
		Request: app.StartRequest{RunID: "consumer", BaseSnapshot: base, IntakeConfirmationReceipt: writerIntakeReceipt(t, root)},
	})
	if err != nil {
		t.Fatal(err)
	}
	// A worker's grant is read from the conversation that controls the run.
	caller := runController(t, f)
	return f, root, IO{Application: dependencies, Services: services, nativeCall: &caller}
}

func workflowStartAdmission(t *testing.T, root, provider string) app.Admission {
	t.Helper()
	registry, target, generation, lease, token := testkit.Installation(t, root, "consumer-runtime", "sha256:package", provider)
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
	return app.Admission{RegistryPath: registry, Target: target, Root: root, Provider: provider, PackageDigest: "sha256:package", InstalledTargetIdentity: "consumer-runtime", Generation: generation, Lease: lease, Token: token}
}

func TestWorkflowPendingAskStartsOriginalWorkerAndReusesOwnership(t *testing.T) {
	if testkit.RunNativePackageTest(t) {
		return
	}
	f, root, material, streams := workflowSupervisorFixture(t)
	candidate, err := f.PrepareControl(app.ControlInput{Request: workflow.ControlAbort})
	if err != nil {
		t.Fatal(err)
	}
	candidate.Event.Request.Adoption = nil
	if _, _, err := submitCLIControlWithHost(t, f, candidate); err != nil {
		t.Fatal(err)
	}
	state := workflowStoredState(t, root)
	if state.RequirementBarrierActive() {
		t.Fatal("pending Ask introduced a requirement barrier")
	}
	if _, authorized := state.AbortDecision(); authorized {
		t.Fatal("pending Ask authorized abort")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	streams.Context = ctx
	var original workflow.ExecutionOperation
	var originalProcess []byte
	for iteration := range 2 {
		result, consumeErr := consumeWorkflow(streams, f, root, "consumer")
		operations, err := nativeConsumerOperations(f)
		if err != nil || len(operations) != 1 {
			t.Fatal("original worker did not get one signed execution", operations, err, result, consumeErr)
		}
		operation := operations[0]
		if iteration == 0 {
			original = operation
			t.Cleanup(func() { stopNativeRunner(t, operation, streams.Services) })
		}
		if consumeErr != nil || result.Boundary != workflowAsk || len(result.Run.PendingAsks) != 1 || len(result.Blocked) != 0 {
			t.Fatal("pending Ask lost the original worker or its boundary", result, consumeErr)
		}
		if operation.Material != material || operation.Provider != "devin" || operation.Parent != "" || operation.Ref.RunID != "consumer" {
			t.Fatal("launch changed the original material or execution route", operation.Ref, operation.Material, operation.Provider, operation.Parent)
		}
		var request struct {
			Engine struct {
				Root           string                  `json:"root"`
				RunID          string                  `json:"runId"`
				WorkerMaterial workflow.WorkerMaterial `json:"workerMaterial"`
				Execution      workflow.ExecutionRef   `json:"execution"`
			} `json:"engine"`
		}
		body, err := os.ReadFile(filepath.Join(operation.Directory, "native-request.json"))
		if err != nil {
			t.Fatal(err)
		}
		if err := json.Unmarshal(body, &request); err != nil {
			t.Fatal(err)
		}
		if !bytes.Equal(body, operation.Request) || request.Engine.Root != root || request.Engine.RunID != "consumer" ||
			request.Engine.WorkerMaterial != material || request.Engine.Execution != operation.Ref {
			t.Fatal("original request changed the signed workspace binding", request)
		}
		for {
			identity, err := harness.NativeStartEvidence(operation.Provider, operation.Directory, streams.Services)
			if identity == "controlled-session" && err == nil {
				break
			}
			if ctx.Err() != nil || !harness.NativeJobAlive(operation.Directory) {
				journal, _ := os.ReadFile(filepath.Join(operation.Directory, "supervisor.log"))
				stderr, _ := os.ReadFile(filepath.Join(operation.Directory, "stderr.log"))
				exit, _ := os.ReadFile(filepath.Join(operation.Directory, "exit.json"))
				t.Fatalf("original native acknowledgement missing: identity=%q error=%v context=%v\nsupervisor=%s\nstderr=%s\nexit=%s", identity, err, ctx.Err(), journal, stderr, exit)
			}
			time.Sleep(10 * time.Millisecond)
		}
		if !harness.NativeJobAlive(operation.Directory) {
			t.Fatal("owned supervisor is not alive")
		}
		process, err := os.ReadFile(filepath.Join(operation.Directory, "process.json"))
		if err != nil {
			t.Fatal(err)
		}
		if iteration == 0 {
			originalProcess = process
		} else if operation.Ref != original.Ref || operation.Directory != original.Directory || !bytes.Equal(operation.Request, original.Request) ||
			!bytes.Equal(process, originalProcess) {
			t.Fatal("repeated consumption replaced original request or process", operation.Ref, string(process))
		}
	}
	if calls, err := os.ReadFile(filepath.Join(root, "supervisor-calls")); err != nil || string(calls) != original.Directory+"\n" {
		t.Fatal("consumer repeated or changed the actual native start", string(calls), err)
	}
}

func TestWorkflowSelectedPlatformFreezesNewBindingAndRetainsClaimedBinding(t *testing.T) {
	if testkit.RunNativePackageTest(t) {
		return
	}
	peer := filepath.Join(t.TempDir(), installTestBinaryName())
	if out, err := exec.Command("go", "build", "-o", peer, filepath.Join("testdata", "native_paths_peer.go")).CombinedOutput(); err != nil {
		t.Fatalf("build native path peer: %v\n%s", err, out)
	}
	payload, err := os.ReadFile(peer)
	if err != nil {
		t.Fatal(err)
	}
	for _, provider := range []string{"claude", "codex", "cursor", "dsh", "zcode", "workbuddy"} {
		descriptor, err := host.Lookup(provider)
		if err != nil {
			t.Fatal(err)
		}
		invocations := []string{"cross-platform", "unavailable"}
		if descriptor.Children != nil {
			invocations = append(invocations, "controller")
		}
		for _, invocation := range invocations {
			t.Run(provider+"/"+invocation, func(t *testing.T) {
				root, err := filepath.EvalSymlinks(testkit.ShortRoot(t))
				if err != nil {
					t.Fatal(err)
				}
				executable, home := filepath.Join(root, installTestBinaryName()), filepath.Join(root, "native-home")
				if err := os.WriteFile(executable, payload, 0700); err != nil {
					t.Fatal(err)
				}
				if err := os.Mkdir(home, 0700); err != nil {
					t.Fatal(err)
				}
				t.Setenv("WORKFLOW_NATIVE_CALLS", filepath.Join(root, "native-probes"))
				native := testkit.NativeFixturePaths(t, provider, nativefixture.Options{Executable: executable, ScriptDir: root, Home: home})
				controller := host.Devin
				if invocation == "controller" {
					controller = descriptor.ID
				}
				writeJSONFile(t, filepath.Join(root, ".gates", "config.json"), native)
				if controller != descriptor.ID {
					testkit.ConfigureNativePaths(t, root, controller)
				}
				configurationHome, err := os.UserHomeDir()
				if err != nil {
					t.Fatal(err)
				}
				const configuration = "执行"
				if _, err := settings.SaveConfiguration(root, configurationHome, "project", configuration, "", nil); err != nil {
					t.Fatal(err)
				}
				if _, err := settings.EditConfiguration(root, configurationHome, "project", configuration, nil, func(value *settings.Configuration) error {
					value.Execution = map[string]settings.ExecutionChoice{}
					for _, node := range definition.ExecutionNodes() {
						value.Execution[node.ID] = settings.ExecutionChoice{Provider: descriptor.ID}
					}
					return nil
				}); err != nil {
					t.Fatal(err)
				}
				if _, err := settings.UseConfiguration(root, configurationHome, "project", configuration, nil); err != nil {
					t.Fatal(err)
				}
				admission, _, err := testkit.FixtureInstallation(workflowStartAdmission(t, root, controller))
				if err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(admission.LauncherPath, payload, 0700); err != nil {
					t.Fatal(err)
				}
				dependencies := testDependencies()
				var owner app.OwnerBinding
				if invocation == "controller" {
					owner = controllerBinding(root, controller, feedbackParent)
				}
				f, _, err := dependencies.Start(app.StartOptions{
					Root: testkit.WithVCSRunner(root, frozenGitRunner{}), ArtifactRoot: root, Admission: &admission, Owner: owner,
					Request: app.StartRequest{RunID: "consumer", BaseSnapshot: frozenSnapshot, IntakeConfirmationReceipt: writerIntakeReceipt(t, root)},
				})
				if err != nil {
					t.Fatal(err)
				}
				before, err := f.Drive()
				if err != nil || len(before.WorkerMaterials) != 1 {
					t.Fatal("original action was not ready for a selection", err, len(before.WorkerMaterials))
				}
				selection := settings.ExecutionChoice{Provider: descriptor.ID, Model: "target-model", ReasoningEffort: "high"}
				if _, err := settings.EditConfiguration(root, configurationHome, "project", configuration, nil, func(value *settings.Configuration) error {
					value.Execution = map[string]settings.ExecutionChoice{"product-review": selection}
					return nil
				}); err != nil {
					t.Fatal(err)
				}
				session := app.Session{ReceiveOperations: func() bool { return true }}
				var nativeBinding map[string]any
				if provider == "dsh" {
					home, err = filepath.EvalSymlinks(configurationHome)
					if err != nil {
						t.Fatal(err)
					}
				}
				if invocation == "controller" {
					nativeBinding, err = harness.NativeBinding(provider, before.Settings.Values)
					if err != nil {
						t.Fatal(err)
					}
					changedHome := t.TempDir()
					t.Setenv("HOME", changedHome)
					t.Setenv("USERPROFILE", changedHome)
					session.Provider, session.Parent, session.Caller = descriptor.ID, feedbackParent, runController(t, f)
					session.NativeStart = func() bool { return true }
				}
				if invocation == "unavailable" {
					if err := os.Remove(executable); err != nil {
						t.Fatal(err)
					}
				}
				issued, err := f.AdmitAndAdvance(context.Background(), session)
				if invocation == "unavailable" {
					if err != nil || len(issued.Operations) != 0 || len(issued.Blocked) != 1 {
						t.Fatal("missing selected executable changed its start boundary", issued.Blocked, len(issued.Operations), err)
					}
					for _, reason := range issued.Blocked {
						if !strings.Contains(reason, "UNAVAILABLE") || strings.Contains(reason, "frozen native paths required") {
							t.Fatalf("resolver did not explain missing executable: %s", reason)
						}
					}
					if operations, err := nativeConsumerOperations(f); err != nil || len(operations) != 0 {
						t.Fatal("unavailable selection claimed a native execution", operations, err)
					}
					return
				}
				if err != nil || len(issued.Blocked) != 0 || len(issued.Operations) != 1 {
					t.Fatal("selected platform did not issue its original execution", issued.Blocked, len(issued.Operations), err)
				}
				original := issued.Operations[0]
				material, wasIssued := before.WorkerMaterials[original.Material.ActionID]
				if !wasIssued || original.Material.AttemptID != material.AttemptID || original.Material != issued.Run.WorkerMaterials[material.ActionID] ||
					original.Kind != workflow.ExecutionStart || original.Provider != descriptor.ID || original.Parent != session.Parent {
					t.Fatal("selection changed the original action or route", original.Ref, original.Material, original.Provider, original.Parent)
				}
				var request struct {
					Provider string `json:"provider"`
					Model    string `json:"model"`
					Effort   string `json:"reasoning_effort"`
					Binding  struct {
						Launch      map[string]any
						Environment map[string]any
					} `json:"binding"`
				}
				if err := json.Unmarshal(original.Request, &request); err != nil {
					t.Fatal(err)
				}
				if request.Provider != provider || request.Model != selection.Model || request.Effort != selection.ReasoningEffort ||
					request.Binding.Launch["executable"] != executable || request.Binding.Environment["HOME"] != home {
					t.Fatal("new execution did not capture the original platform selection and native paths", request)
				}
				if nativeBinding != nil {
					var saved struct{ Binding map[string]any }
					if err := json.Unmarshal(original.Request, &saved); err != nil {
						t.Fatal(err)
					}
					// The signed binding carries the controller's grant when its host lends one.
					grant := saved.Binding[host.ExecutionGrantField]
					delete(saved.Binding, host.ExecutionGrantField)
					if (grant != nil) != (descriptor.LendsSandbox || descriptor.DirectCommandTurn != nil) || !proofcodec.ValuesEqual(saved.Binding, nativeBinding) {
						t.Fatal("controller execution recaptured native binding", saved.Binding, grant)
					}
				}
				body := readNativeConsumerFile(t, filepath.Join(original.Directory, "native-request.json"))
				if !bytes.Equal(body, original.Request) {
					t.Fatal("native binding was not persisted as its original signed request")
				}
				if err := os.Remove(executable); err != nil {
					t.Fatal(err)
				}
				f, err = dependencies.Open(root, "consumer")
				if err != nil {
					t.Fatal(err)
				}
				reused, err := f.AdmitAndAdvance(context.Background(), session)
				if err != nil || len(reused.Blocked) != 0 || len(reused.Operations) != 1 {
					t.Fatal("claimed execution recaptured unavailable native configuration", reused.Blocked, len(reused.Operations), err)
				}
				current := reused.Operations[0]
				if current.Ref != original.Ref || current.Directory != original.Directory || current.RequestDigest != original.RequestDigest || !bytes.Equal(current.Request, body) {
					t.Fatal("cold consumer replaced its original signed execution", current.Ref, current.RequestDigest)
				}
				if after, err := f.Show(); err != nil || !reflect.DeepEqual(before.Settings, after.Settings) {
					t.Fatal("temporary platform selection changed frozen run settings", err)
				}
			})
		}
	}
}
func TestWorkflowWorkerStartHonorsActualCancellationAndRequirementBarrier(t *testing.T) {
	if testkit.RunNativePackageTest(t) {
		return
	}
	for _, cause := range []string{"cancel", "requirement-barrier", "authorized-abort"} {
		t.Run(cause, func(t *testing.T) {
			f, root, material, streams := workflowSupervisorFixture(t)
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			streams.Context = ctx
			if cause == "cancel" {
				cancel()
			} else {
				request := workflow.ControlRequestRequirementChange
				if cause == "authorized-abort" {
					request = workflow.ControlAbort
				}
				candidate, err := f.PrepareControl(app.ControlInput{Request: request})
				if err != nil {
					t.Fatal(err)
				}
				if cause == "authorized-abort" {
					candidate.Event.Request.Adoption = nil
				}
				_, pending, err := submitCLIControlWithHost(t, f, candidate)
				if err != nil {
					t.Fatal(err)
				}
				if cause == "authorized-abort" {
					candidate, err := f.PrepareControl(app.ControlInput{Ask: askIndex(t, pending, workflow.ControlAbort), Choice: "abort"})
					if err != nil {
						t.Fatal(err)
					}
					if _, _, err := submitCLIControlWithHost(t, f, candidate); err != nil {
						t.Fatal(err)
					}
				}
			}
			result, err := consumeWorkflow(streams, f, root, "consumer")
			var state workflow.State
			if cause != "authorized-abort" {
				state = workflowStoredState(t, root)
			}
			switch cause {
			case "cancel":
				if !errors.Is(err, context.Canceled) || result.Run.WorkerMaterials[material.ActionID] != material {
					t.Fatal("foreground cancellation changed original issuance", result.Boundary, err)
				}
			case "requirement-barrier":
				if err != nil || result.Boundary != workflowAsk || !state.RequirementBarrierActive() {
					t.Fatal("requirement request lost its actual barrier", result.Boundary, err)
				}
			case "authorized-abort":
				if err != nil || result.Run.Status != "ABORTED" {
					t.Fatal("original abort decision was not accepted", result.Run.Status, err)
				}
			}
			if _, err := os.Stat(filepath.Join(root, "supervisor-calls")); !os.IsNotExist(err) {
				t.Fatal("blocked start launched a supervisor", err)
			}
			published, err := filepath.Glob(filepath.Join(root, app.EngineNamespace, "consumer", "native", "*", "*", "native-request.json"))
			if err != nil || len(published) != 0 {
				t.Fatal("blocked start published a native invocation", published, err)
			}
			attempt, _ := state.AttemptForAction(material.ActionID)
			for _, execution := range attempt.Executions {
				if execution.ClaimRevision != 0 {
					t.Fatal("blocked start claimed the original execution", execution.ID, execution.ClaimRevision)
				}
			}
		})
	}
}

// The current signed preparation starts after the old plan decision is retired.
func TestWorkflowConsumerStartsRequirementReplacementPreparation(t *testing.T) {
	if testkit.RunNativePackageTest(t) {
		return
	}
	ctx, cancel := context.WithTimeout(t.Context(), time.Minute)
	defer cancel()
	f, root, streams := workflowSupervisorRun(t, host.WorkBuddy, true, func(configuration *settings.Configuration) {
		configuration.FlowSelection = &workflow.FlowSelection{Disabled: []string{"product-review", "start-readiness", "qa", "gate", "repair"}}
		configuration.Execution = map[string]settings.ExecutionChoice{"development": {Provider: host.WorkBuddy}}
	})
	original := startWorkflowRunner(t, ctx, f, streams)
	var material worker.Material
	if err := readJSONFileInto(original.Material.Path, &material); err != nil {
		t.Fatal(err)
	}
	input := material.Input
	if input.Handler != definition.HandlerDevelopmentPlan || input.Validation == nil || input.Provider != host.WorkBuddy || input.Pending.ActionID != original.Material.ActionID {
		t.Fatal("preparation fixture has a different original protocol input", input)
	}
	var requirements []int
	for i := range input.RequirementPoints {
		requirements = append(requirements, i+1)
	}
	plan := &worker.Granularity{Reason: "Public engine entries share one run-binding contract", VerificationTier: "FINAL", Batches: []worker.Batch{{
		ExecutionRequirements: []string{"WORKSPACE", "NATIVE_COMMAND"},
		Requirements:          requirements, Subtasks: []worker.Subtask{{Description: "Implement the confirmed engine entry binding"}},
		Deliverable: "Engine entries retain the authoritative run and reject legacy writes", PublicEntry: "workflow", NewArtifacts: []string{"app.go"}, Interfaces: "Workflow commands", StateBoundary: "Authoritative run state", Risk: "Incorrect run selection",
		DoD: []worker.Criterion{{Description: "Public engine entries preserve the confirmed run binding"}}, Checks: []worker.Check{{Purpose: developmentplan.CheckFullBuild, Goal: "Build the project"}, {Purpose: developmentplan.CheckFullTests, Goal: "Run the public-entry suite"}},
		Rollback: "Revert the entry change", Recovery: "Continue from the confirmed run inputs", Handoff: "Document entry behavior and checks", ContextCost: "One entry contract fits one worker",
	}}}
	submitWorkflowRunnerSemantics(t, original, worker.DevelopmentPlan{GranularityReview: plan}, streams.Services)
	workflowRunnerResult(t, original)
	releaseWorkflowRunner(t, ctx, original)
	streams.Context = ctx
	before, err := consumeWorkflow(streams, f, root, original.Ref.RunID)
	if err != nil || before.Boundary != workflowAsk || askIndex(t, before.Run, workflow.ControlReviewFindingDecision) == 0 {
		t.Fatal("original plan did not reach its decision", before.Boundary, before.Blocked, before.Run.PendingAsks, err)
	}
	old := nativeConsumerState(t, f)
	oldPlan := old.Results[original.Material.ActionID]
	if oldPlan.Execution != original.Ref || oldPlan.Outcome != workflow.OutcomePass || oldPlan.Validation == nil || oldPlan.Validation.GranularityReview == nil {
		t.Fatal("original completed plan lost its signed result", oldPlan)
	}
	request, err := f.PrepareControl(app.ControlInput{Request: workflow.ControlRequestRequirementChange})
	if err != nil {
		t.Fatal(err)
	}
	_, run, err := submitCLIControlWithHost(t, f, request)
	if err != nil {
		t.Fatal(err)
	}
	document := strings.Replace(input.RequirementDocument.Content, "authoritative run binding", "current confirmed run binding", 1)
	if document == input.RequirementDocument.Content {
		t.Fatal("fixture did not change the original requirement")
	}
	mustWriteCLI(t, filepath.Join(root, filepath.FromSlash(input.RequirementDocument.Path)), document)
	choices := make([]app.WorkChoice, len(run.RequirementWork))
	for i := range choices {
		choices[i] = app.WorkChoice{Disposition: workflow.RequirementWorkRedo, Reason: "The changed run-binding requirement requires a current plan"}
	}
	request, err = f.PrepareControl(app.ControlInput{Request: workflow.ControlRequestRequirementChange, Ask: askIndex(t, run, workflow.ControlRequestRequirementChange), Requirement: &app.RequirementChangeInput{
		Classification: workflow.RequirementClassificationChanged, Redo: []string{"route"}, Work: choices,
		Impact: workflow.RequirementImpact{ChangedItems: []string{"current run binding"}, TransitiveImpacts: []string{"development plan"}},
	}})
	if err != nil {
		t.Fatal(err)
	}
	if accepted, changed, err := submitCLIControlWithHost(t, f, request); err != nil || accepted.Status != "ACCEPTED" || len(changed.PendingAsks) != 0 {
		t.Fatal("revision did not retire the previous plan decision", accepted, changed.PendingAsks, err)
	}
	f, err = streams.Application.Open(root, original.Ref.RunID)
	if err != nil {
		t.Fatal(err)
	}
	current := startWorkflowRunner(t, ctx, f, streams)
	var revised worker.Material
	if err := readJSONFileInto(current.Material.Path, &revised); err != nil {
		t.Fatal(err)
	}
	if current.Ref.Task == original.Ref.Task || current.Material.ActionID == original.Material.ActionID || current.Provider != original.Provider ||
		revised.Input.RequirementDocument.Content != document || revised.Input.Handler != definition.HandlerDevelopmentPlan || revised.Input.Validation == nil ||
		revised.Input.Validation.Binding.Generation <= input.Validation.Binding.Generation || revised.Input.Validation.Binding.RequirementRevision != request.Event.Request.Package.CandidateRevision {
		t.Fatal("replacement did not start its current signed preparation", current.Ref, current.Material.ActionID, revised.Input.Handler)
	}
	if calls := readNativeConsumerFile(t, filepath.Join(root, "supervisor-calls")); string(calls) != original.Directory+"\n"+current.Directory+"\n" {
		t.Fatal("replacement did not launch exactly the current original supervisor", string(calls))
	}
	state := nativeConsumerState(t, f)
	if !reflect.DeepEqual(state.ObsoleteResults[original.Material.ActionID], workflow.WorkerResultHistory{oldPlan}) {
		t.Fatal("replacement lost the obsolete plan's original result")
	}
	for id, ask := range old.PendingAsks {
		if !ask.Resolved && !state.PendingAsks[id].Resolved {
			t.Fatal("obsolete plan decision remained pending", id)
		}
	}
}
func TestWorkflowPendingAskStartsSignedChildrenAfterReopen(t *testing.T) {
	if testkit.RunNativePackageTest(t) {
		return
	}
	f, root, streams := workflowSupervisorRun(t, host.Devin, true, func(configuration *settings.Configuration) {
		configuration.QAModes = []string{"blackbox"}
		configuration.Execution = map[string]settings.ExecutionChoice{}
		for _, node := range definition.ExecutionNodes() {
			configuration.Execution[node.ID] = settings.ExecutionChoice{Provider: host.Devin}
		}
	})
	// An independent runner develops only inside the sandbox its controller
	// lends. This one passes every command through.
	launcher, err := exec.LookPath("env")
	if err != nil {
		t.Fatal(err)
	}
	streams.nativeCall.Sandbox = &host.Confinement{Argv: []string{launcher}}
	preparation, err := testDependencies().Open(root, "consumer")
	if err != nil {
		t.Fatal(err)
	}
	workflowSplitFixture(t, preparation, root)
	run, err := f.Show()
	if err != nil || len(run.SliceChildren) != 2 {
		t.Fatal("normal split did not retain its two children", run.SliceChildren, err)
	}
	materials := map[string]workflow.WorkerMaterial{}
	for _, id := range run.SliceChildren {
		child, err := streams.Application.Open(root, id)
		if err != nil {
			t.Fatal(err)
		}
		if requested, err := child.RequestWorkflowChoice(); err != nil || requested {
			t.Fatal("unchanged child did not retain its confirmed parent route", id, requested, err)
		}
		issued, err := child.Drive()
		if err != nil || !issued.FlowProgress.PlanConfirmed || askIndex(t, issued, workflow.ControlSelectRoute) != 0 || len(issued.WorkerMaterials) != 1 {
			t.Fatal("normal child did not issue its original worker", id, len(issued.WorkerMaterials), err)
		}
		for _, ref := range issued.WorkerMaterials {
			materials[id] = ref
		}
	}
	run, err = f.Show()
	if err != nil || len(run.WorkerMaterials) != 1 {
		t.Fatal("normal parent did not retain its signed integration worker", len(run.WorkerMaterials), err)
	}
	for _, ref := range run.WorkerMaterials {
		materials[run.RunID] = ref
	}
	candidate, err := f.PrepareControl(app.ControlInput{Request: workflow.ControlAbort})
	if err != nil {
		t.Fatal(err)
	}
	candidate.Event.Request.Adoption = nil
	if _, _, err := submitCLIControlWithHost(t, f, candidate); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Minute)
	defer cancel()
	streams.Context = ctx
	operations := map[string]workflow.ExecutionOperation{}
	processes := map[string][]byte{}
	for iteration := range 2 {
		f, err = streams.Application.Open(root, run.RunID)
		if err != nil {
			t.Fatal(err)
		}
		consumed, err := consumeWorkflow(streams, f, root, run.RunID)
		if err != nil || consumed.Boundary != workflowAsk || len(consumed.Blocked) != 0 || askIndex(t, consumed.Run, workflow.ControlAbort) == 0 {
			t.Fatal("parent Ask blocked signed child startup", consumed.Boundary, consumed.Blocked, err)
		}
		for id, ref := range materials {
			owner := f
			if id != run.RunID {
				child, shown := consumed.Children[id]
				if !shown || child.Run.RunID != id || len(child.Blocked) != 0 {
					t.Fatal("child launch did not preserve its original projection", id, child.Blocked)
				}
				owner, err = streams.Application.Open(root, id)
				if err != nil {
					t.Fatal(err)
				}
			}
			op := originalWorkflowRunner(t, owner, ref)
			if op.Ref.RunID != id || op.Provider != host.Devin {
				t.Fatal("worker started on another signed route", op.Ref, op.Provider)
			}
			if iteration == 0 {
				keepWorkflowRunner(t, ctx, op, streams.Services)
				operations[id] = op
				processes[id] = readNativeConsumerFile(t, filepath.Join(op.Directory, "process.json"))
			} else {
				original := operations[id]
				if op.Ref != original.Ref || op.Directory != original.Directory || op.RequestDigest != original.RequestDigest || !bytes.Equal(op.Request, original.Request) ||
					!bytes.Equal(processes[id], readNativeConsumerFile(t, filepath.Join(op.Directory, "process.json"))) || !harness.NativeJobAlive(op.Directory) {
					t.Fatal("reopened parent replaced a signed native execution", id, op.Ref)
				}
			}
		}
	}
	calls := strings.Split(strings.TrimSuffix(string(readNativeConsumerFile(t, filepath.Join(root, "supervisor-calls"))), "\n"), "\n")
	for _, op := range operations {
		count := 0
		for _, directory := range calls {
			if directory == op.Directory {
				count++
			}
		}
		native := readNativeConsumerFile(t, filepath.Join(op.Directory, "native-calls"))
		if count != 1 || string(native) != op.Directory+"\n" {
			t.Errorf("runner %s: supervisor invocations=%d; native invocations=%q", op.Ref.ExecutionID, count, native)
		}
		if count > 1 {
			path := filepath.Join(op.Directory, "supervisor-exits")
			deadline := time.Now().Add(5 * time.Second)
			for {
				exits, err := os.ReadFile(path)
				if bytes.Count(exits, []byte("\n")) >= count-1 || time.Now().After(deadline) {
					t.Logf("original runner %s: duplicate supervisor exits=%q owner still alive=%t read error=%v", op.Ref.ExecutionID, exits, harness.NativeJobAlive(op.Directory), err)
					break
				}
				time.Sleep(10 * time.Millisecond)
			}
		}
	}
	if len(calls) != len(operations) {
		t.Errorf("supervisor invoked %d times for %d signed runners", len(calls), len(operations))
	}
}

type workflowWarmRunner struct {
	owner     *app.Application
	streams   IO
	operation workflow.ExecutionOperation
	sources   map[string][]byte
}

func startWorkflowWarmRunner(t *testing.T, ctx context.Context, external bool) workflowWarmRunner {
	t.Helper()
	if external {
		t.Setenv("WORKFLOW_DSH_EXTERNAL_FAILURE", "1")
	}
	f, root, streams := workflowSupervisorRun(t, host.DeepSeek, false, func(configuration *settings.Configuration) {
		configuration.Execution = map[string]settings.ExecutionChoice{"product-review": {Provider: host.DeepSeek}}
	})
	streams.Context = ctx
	streams.Stdin, streams.Stdout, streams.Stderr = strings.NewReader(""), io.Discard, io.Discard
	op := startWorkflowRunner(t, ctx, f, streams)
	archiveNativeConsumer(t, root, op)
	sources := map[string][]byte{}
	for _, name := range []string{"native-request.json", "process.json", "native-process.json", "identity.json"} {
		sources[name] = readNativeConsumerFile(t, filepath.Join(op.Directory, name))
	}
	return workflowWarmRunner{owner: f, streams: streams, operation: op, sources: sources}
}

func (r workflowWarmRunner) show(t *testing.T) app.Run {
	t.Helper()
	run, err := r.owner.Show()
	if err != nil {
		t.Fatal(err)
	}
	return run
}

// workflowWarmStop is the work of the live execution that awaits its judgment.
func workflowWarmStop(run app.Run) *workflow.StoppedWork {
	if run.Adjudication == nil || len(run.Adjudication.Work) != 1 {
		return nil
	}
	return run.Adjudication.Work[0].Stopped
}

func (r workflowWarmRunner) waitForTurn(t *testing.T, ctx context.Context, ready func(workflow.ExecutionTurnRetry) bool) (workflow.Attempt, workflow.Execution) {
	t.Helper()
	for {
		state := nativeConsumerState(t, r.owner)
		attempt, execution, err := state.Execution(r.operation.Ref)
		if err != nil {
			t.Fatal(err)
		}
		if execution.TurnRetry != nil && ready(*execution.TurnRetry) {
			return attempt, execution
		}
		if ctx.Err() != nil || !harness.NativeJobAlive(r.operation.Directory) {
			log, _ := os.ReadFile(filepath.Join(r.operation.Directory, "supervisor.log"))
			stderr, _ := os.ReadFile(filepath.Join(r.operation.Directory, "stderr.log"))
			var failed, started string
			if retry := execution.TurnRetry; retry != nil {
				failed, started = retry.Failure.TurnID, retry.StartedTurn
			}
			t.Fatalf("original live turn did not arrive: failures=%d failed=%q started=%q context=%v\nsupervisor=%s\nstderr=%s", attempt.BusinessFailures, failed, started, ctx.Err(), log, stderr)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

func (r workflowWarmRunner) drive(t *testing.T) workflowConsumption {
	t.Helper()
	run, err := consumeWorkflow(r.streams, r.owner, r.owner.Root(), r.operation.Ref.RunID)
	if err != nil || len(run.Blocked) != 0 {
		t.Fatal("workflow lost its original live execution", run.Boundary, run.Blocked, err)
	}
	return run
}

func (r workflowWarmRunner) reopen(t *testing.T) workflowWarmRunner {
	t.Helper()
	owner, err := r.streams.Application.Open(r.owner.Root(), r.operation.Ref.RunID)
	if err != nil {
		t.Fatal(err)
	}
	r.owner = owner
	return r
}

func (r workflowWarmRunner) assertOriginal(t *testing.T, failures, prompts int) workflow.Execution {
	t.Helper()
	op := r.operation
	attempt, execution, err := nativeConsumerState(t, r.owner).Execution(op.Ref)
	if err != nil || len(attempt.Executions) != 1 || attempt.ID != op.Ref.AttemptID || attempt.ActionID != op.Material.ActionID ||
		attempt.Material == nil || *attempt.Material != op.Material || execution.RequestDigest != op.RequestDigest || execution.Directory != op.Directory ||
		attempt.BusinessFailures != failures {
		t.Fatalf("original execution or business budget changed: attempt=%s executions=%d failures=%d want=%d err=%v", attempt.ID, len(attempt.Executions), attempt.BusinessFailures, failures, err)
	}
	for name, original := range r.sources {
		if !bytes.Equal(original, readNativeConsumerFile(t, filepath.Join(op.Directory, name))) {
			t.Fatal("continuation replaced its original native evidence", name)
		}
	}
	if identity, err := harness.NativeStartEvidence("dsh", op.Directory, r.streams.Services); err != nil || identity != workflowDSHSession {
		t.Fatal("continuation replaced the acknowledged native session", identity, err)
	}
	for _, path := range []string{filepath.Join(r.owner.Root(), "supervisor-calls"), filepath.Join(op.Directory, "native-calls")} {
		if got := readNativeConsumerFile(t, path); string(got) != op.Directory+"\n" {
			t.Fatal("continuation launched another original runner", path, string(got))
		}
	}
	calls := readNativeConsumerFile(t, filepath.Join(op.Directory, "acp-calls"))
	if bytes.Count(calls, []byte("session/new\n")) != 1 || bytes.Count(calls, []byte("session/prompt\n")) != prompts {
		t.Fatal("unexpected actual native input count", string(calls), prompts)
	}
	return execution
}

func (r workflowWarmRunner) requestAbort(t *testing.T) app.Run {
	t.Helper()
	request, err := r.owner.PrepareControl(app.ControlInput{Request: workflow.ControlAbort})
	if err != nil {
		t.Fatal(err)
	}
	request.Event.Request.Adoption = nil
	accepted, run, err := submitCLIControlWithHost(t, r.owner, request)
	if err != nil || accepted.Status != "ACCEPTED" || askIndex(t, run, workflow.ControlAbort) == 0 {
		t.Fatal("workflow did not issue its original typed abort question", accepted, err)
	}
	return run
}

func (r workflowWarmRunner) sendBack(t *testing.T, ctx context.Context) workflow.ExecutionTurnRetry {
	t.Helper()
	candidate, err := r.owner.PrepareControl(app.ControlInput{Adjudication: &app.AdjudicationControl{Findings: []workflow.FindingJudgment{
		{Decision: workflow.FindingNew, Reason: "Do it once more in the original worker session"},
	}}})
	if err != nil {
		t.Fatal(err)
	}
	accepted, _, err := submitCLIControlWithHost(t, r.owner, candidate)
	if err != nil || accepted.Status != "ACCEPTED" {
		t.Fatal("the judgment was not accepted", accepted, err)
	}
	if replay, ok, err := r.owner.RecordedControl(candidate); err != nil || !ok || !reflect.DeepEqual(replay, accepted) {
		t.Fatal("the receipt of the judgment changed", replay, err)
	}
	attempt, execution := r.waitForTurn(t, ctx, func(retry workflow.ExecutionTurnRetry) bool { return retry.StartedTurn != "" })
	if attempt.MaxAttempts != definition.BusinessAttemptLimit+1 || execution.TurnRetry.StartedTurn != fmt.Sprint(definition.BusinessAttemptLimit+1) ||
		execution.TurnRetry.Failure.Ref != r.operation.Ref || execution.TurnRetry.Failure.RequestDigest != r.operation.RequestDigest {
		t.Fatal("the judgment did not authorize one continuation of the signed execution", execution.TurnRetry)
	}
	return *execution.TurnRetry
}

func (r workflowWarmRunner) finishRetry(t *testing.T, ctx context.Context, retry workflow.ExecutionTurnRetry) {
	t.Helper()
	metadata := map[string]any{"formal-gates/native-turn": map[string]any{"sessionId": workflowDSHSession, "inputId": "input-" + retry.StartedTurn, "turn": definition.BusinessAttemptLimit + 1}}
	submitWorkflowRunnerSemantics(t, r.operation, map[string]any{"findings": []any{}}, r.streams.Services, metadata)
	releaseWorkflowRunner(t, ctx, r.operation)
	r.drive(t)
	execution := r.assertOriginal(t, definition.BusinessAttemptLimit, definition.BusinessAttemptLimit+1)
	if terminal := execution.Termination(); terminal == nil || terminal.Cause != workflow.ExecutionCompleted ||
		terminal.Ref != r.operation.Ref || terminal.RequestDigest != r.operation.RequestDigest || terminal.Source != filepath.Join(r.operation.Directory, "exit.json") {
		t.Fatal("the sent back work did not finish in its original execution", terminal)
	}
	state := nativeConsumerState(t, r.owner)
	result := state.Results[r.operation.Material.ActionID]
	if result.Execution != r.operation.Ref || result.TurnID != retry.StartedTurn || result.Outcome != workflow.OutcomePass {
		t.Fatal("the sent back work did not admit its acknowledged turn's result", result)
	}
}

func TestWorkflowPendingAskStartsOriginalResumeAndReusesOwnership(t *testing.T) {
	if testkit.RunNativePackageTest(t) {
		return
	}
	ctx, cancel := context.WithTimeout(t.Context(), time.Minute)
	defer cancel()
	runner := startWorkflowWarmRunner(t, ctx, false)
	limit := definition.BusinessAttemptLimit
	_, execution := runner.waitForTurn(t, ctx, func(retry workflow.ExecutionTurnRetry) bool { return retry.Failure.TurnID == fmt.Sprint(limit) })
	failure := execution.TurnRetry.Failure
	if failure.FailureClass != definition.FailureAgentRecoverable || failure.Ref != runner.operation.Ref {
		t.Fatal("native failure lost the original signed turn", failure)
	}
	before := runner.requestAbort(t)
	stop := workflowWarmStop(before)
	if stop == nil || stop.Failures != limit || askIndex(t, before, workflow.ControlValidation) != 0 {
		t.Fatal("the spent attempts did not await their judgment", stop, before.PendingAsks)
	}
	for range 2 {
		runner = runner.reopen(t)
		view := runner.drive(t)
		if view.Boundary != workflowAsk || askIndex(t, view.Run, workflow.ControlAbort) == 0 || !reflect.DeepEqual(workflowWarmStop(view.Run), stop) {
			t.Fatal("reopen changed what awaits a decision", view.Boundary, view.Run.PendingAsks, workflowWarmStop(view.Run))
		}
		execution = runner.assertOriginal(t, limit, limit)
		if execution.Termination() != nil || execution.TurnRetry.StartedTurn != "" || !harness.NativeJobAlive(runner.operation.Directory) {
			t.Fatal("the awaited judgment replaced or sent input to the original owner", execution.TurnRetry)
		}
	}
	retry := runner.sendBack(t, ctx)
	for range 2 {
		runner = runner.reopen(t)
		view := runner.drive(t)
		execution = runner.assertOriginal(t, limit, limit+1)
		if view.Boundary != workflowAsk || askIndex(t, view.Run, workflow.ControlAbort) == 0 || workflowWarmStop(view.Run) != nil ||
			execution.Termination() != nil || execution.TurnRetry.StartedTurn != retry.StartedTurn || !harness.NativeJobAlive(runner.operation.Directory) {
			t.Fatal("pending unrelated decision changed the original continuation", view.Boundary, execution.TurnRetry)
		}
	}
	runner.finishRetry(t, ctx, retry)
}

func TestWorkflowAbortSettlesOriginalResume(t *testing.T) {
	if testkit.RunNativePackageTest(t) {
		return
	}
	for _, boundary := range []string{"awaiting judgment", "running", "exited", "external failure"} {
		t.Run(boundary, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(t.Context(), time.Minute)
			defer cancel()
			external := boundary == "external failure"
			runner := startWorkflowWarmRunner(t, ctx, external)
			business, prompts := definition.BusinessAttemptLimit, definition.BusinessAttemptLimit
			if external {
				business, prompts = 0, 1
			}
			_, execution := runner.waitForTurn(t, ctx, func(retry workflow.ExecutionTurnRetry) bool { return retry.Failure.TurnID == fmt.Sprint(prompts) })
			wantClass := definition.FailureAgentRecoverable
			if external {
				wantClass = definition.FailureTransientEngine
			}
			if execution.TurnRetry.Failure.FailureClass != wantClass {
				t.Fatal("original failure classification changed", execution.TurnRetry)
			}
			if stop := workflowWarmStop(runner.show(t)); (stop == nil) != external {
				t.Fatal("the wrong native failure awaits a judgment", stop)
			}
			if boundary == "running" || boundary == "exited" {
				retry := runner.sendBack(t, ctx)
				prompts++
				if boundary == "exited" {
					runner.finishRetry(t, ctx, retry)
				}
			}
			original := runner.assertOriginal(t, business, prompts)
			run := runner.requestAbort(t)
			if _, authorized := nativeConsumerState(t, runner.owner).AbortDecision(); authorized {
				t.Fatal("issuing the abort question authorized stopping its original execution")
			}
			if boundary != "exited" && !harness.NativeJobAlive(runner.operation.Directory) {
				t.Fatal("unanswered abort question stopped the original active runner")
			}
			confirmation, err := runner.owner.PrepareControl(app.ControlInput{Ask: askIndex(t, run, workflow.ControlAbort), Choice: "abort", Reason: "Stop the original signed native worker"})
			if err != nil {
				t.Fatal(err)
			}
			accepted, _, err := submitCLIControlWithHost(t, runner.owner, confirmation)
			if err != nil || accepted.Status != "ACCEPTED" {
				t.Fatal("original typed abort decision was rejected", accepted, err)
			}
			for {
				runner = runner.reopen(t)
				view := runner.drive(t)
				if view.Run.Status == "ABORTED" {
					break
				}
				if ctx.Err() != nil {
					t.Fatal("original native stop did not settle", view.Boundary, ctx.Err())
				}
				time.Sleep(10 * time.Millisecond)
			}
			summary := filepath.Join(runner.owner.Root(), app.EngineNamespace, runner.operation.Ref.RunID, "terminal-summary.json")
			originalSummary := readNativeConsumerFile(t, summary)
			runner = runner.reopen(t)
			if repeat := runner.drive(t); repeat.Run.Status != "ABORTED" || !bytes.Equal(originalSummary, readNativeConsumerFile(t, summary)) {
				t.Fatal("reopening repeated the original stop or lost its terminal snapshot")
			}
			if replay, _, err := submitCLIControlWithHost(t, runner.owner, confirmation); err != nil || !reflect.DeepEqual(replay, accepted) {
				t.Fatal("original typed abort did not replay its receipt", replay, err)
			}
			state := runner.show(t).Termination
			if state == nil || len(state.PendingActions()) != 0 || len(state.PendingHostActions) != 0 {
				t.Fatal("abort retained original active work", state)
			}
			// The supervisor reports its exit receipt before its own process ends.
			for !harness.NativeJobStopped(runner.operation.Directory) {
				if ctx.Err() != nil {
					t.Fatal("abort retained the original process", ctx.Err())
				}
				time.Sleep(10 * time.Millisecond)
			}
			if _, err := os.Stat(filepath.Join(runner.owner.Root(), app.EngineNamespace, runner.operation.Ref.RunID, "state.json")); !os.IsNotExist(err) {
				t.Fatal("abort did not retire active state", err)
			}
			execution = runner.assertOriginal(t, business, prompts)
			terminal := execution.Termination()
			if terminal == nil || terminal.Ref != runner.operation.Ref || terminal.RequestDigest != runner.operation.RequestDigest ||
				terminal.Source != filepath.Join(runner.operation.Directory, "exit.json") {
				t.Fatal("abort lost the original signed stopped receipt", terminal)
			}
			var receipt struct {
				ExitCode *int `json:"exit_code"`
				Error    string
			}
			body := readNativeConsumerFile(t, terminal.Source)
			if err := json.Unmarshal(body, &receipt); err != nil || receipt.ExitCode == nil {
				t.Fatal("original process exit receipt is invalid", string(body), err)
			}
			if boundary == "exited" {
				if *receipt.ExitCode != 0 || !reflect.DeepEqual(original.Termination(), terminal) || execution.StopRequestID != "" {
					t.Fatal("abort rewrote an already exited original worker", string(body), terminal, execution.StopRequestID)
				}
			} else {
				decision, authorized := state.AbortDecision()
				var stops int
				for _, effect := range state.ReconciledEffects {
					if effect.Intent != nil && effect.Intent.Terminate != nil && effect.Intent.Terminate.Execution == runner.operation.Ref {
						if effect.Status != "FULFILLED" || effect.Intent.Correlation != decision.RequestID {
							t.Fatal("original native stop settled a different user decision", effect, decision)
						}
						stops++
					}
				}
				stopped := *receipt.ExitCode == 130 && receipt.Error == "owned job was cancelled"
				if *receipt.ExitCode == 1 && (boundary == "awaiting judgment" || external) {
					failure := original.TurnRetry.Failure
					stopped = terminal.Cause == workflow.ExecutionFailed && terminal.FailureClass == failure.FailureClass &&
						terminal.TurnID == failure.TurnID && strings.Contains(terminal.Reason, failure.Reason)
				}
				if !stopped || !authorized || decision.EventID != string(confirmation.Event.ID) || stops != 1 {
					t.Fatal("original active runner did not settle its typed stop", string(body), stops, decision)
				}
			}
		})
	}
}
func originalWorkflowRunner(t *testing.T, f *app.Application, material workflow.WorkerMaterial) workflow.ExecutionOperation {
	t.Helper()
	operations, err := nativeConsumerOperations(f)
	if err != nil || len(operations) != 1 {
		t.Fatalf("expected one signed runner, operations=%d: %v", len(operations), err)
	}
	op := operations[0]
	var request struct {
		Engine struct {
			Root           string                  `json:"root"`
			RunID          string                  `json:"runId"`
			WorkerMaterial workflow.WorkerMaterial `json:"workerMaterial"`
			Execution      workflow.ExecutionRef   `json:"execution"`
		} `json:"engine"`
	}
	body, err := os.ReadFile(filepath.Join(op.Directory, "native-request.json"))
	if err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(body, &request); err != nil {
		t.Fatal(err)
	}
	if op.Parent != "" || op.Material != material || request.Engine.WorkerMaterial != material || request.Engine.Root != f.Root() ||
		request.Engine.RunID != op.Ref.RunID || request.Engine.Execution != op.Ref || !bytes.Equal(body, op.Request) || definition.Digest(body) != op.RequestDigest {
		t.Fatal("native request differs from its issued runner", op.Ref, material.ActionID, request.Engine)
	}
	return op
}

func keepWorkflowRunner(t *testing.T, ctx context.Context, op workflow.ExecutionOperation, services harness.ExecutionServices) {
	t.Helper()
	t.Cleanup(func() { stopNativeRunner(t, op, services) })
	descriptor, err := host.Lookup(op.Provider)
	if err != nil {
		t.Fatal(err)
	}
	wantIdentity := "controlled-session"
	if descriptor.ID == host.DeepSeek {
		wantIdentity = workflowDSHSession
	}
	for {
		identity, err := harness.NativeStartEvidence(descriptor.InstallName, op.Directory, services)
		if err == nil && identity == wantIdentity && harness.NativeJobAlive(op.Directory) {
			return
		}
		if ctx.Err() != nil || !harness.NativeJobAlive(op.Directory) {
			journal, _ := os.ReadFile(filepath.Join(op.Directory, "supervisor.log"))
			stderr, _ := os.ReadFile(filepath.Join(op.Directory, "stderr.log"))
			t.Fatalf("original runner has no live native acknowledgement: %q %v %v\nsupervisor=%s\nstderr=%s", identity, err, ctx.Err(), journal, stderr)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

// advanceWorkflowOnce performs the work that is ready now. A consumer would
// also wait for the workers it starts.
func advanceWorkflowOnce(t *testing.T, ctx context.Context, f *app.Application, streams IO) {
	t.Helper()
	advanced, err := f.AdmitAndAdvance(ctx, workflowSession(streams, f))
	if err != nil || len(advanced.Blocked) != 0 {
		t.Fatal("workflow did not perform its ready work", advanced.Blocked, err)
	}
}

func startWorkflowRunner(t *testing.T, ctx context.Context, f *app.Application, streams IO) workflow.ExecutionOperation {
	t.Helper()
	run, err := f.Drive()
	if err != nil || len(run.WorkerMaterials) != 1 {
		t.Fatalf("expected one ready worker, materials=%d: %v", len(run.WorkerMaterials), err)
	}
	advanceWorkflowOnce(t, ctx, f, streams)
	var material workflow.WorkerMaterial
	for _, ref := range run.WorkerMaterials {
		material = ref
	}
	op := originalWorkflowRunner(t, f, material)
	keepWorkflowRunner(t, ctx, op, streams.Services)
	return op
}

func submitWorkflowRunnerSemantics(t *testing.T, op workflow.ExecutionOperation, arguments any, services harness.ExecutionServices, metadata ...map[string]any) {
	t.Helper()
	params := map[string]any{"name": "submit_semantics", "arguments": arguments}
	if len(metadata) == 1 {
		params["_meta"] = metadata[0]
	}
	call := mustJSON(t, map[string]any{"jsonrpc": "2.0", "id": 1, "method": "tools/call", "params": params})
	var out, errout bytes.Buffer
	if code := harness.NativeTools(op.Directory, bytes.NewReader(call), &out, &errout, services); code != 0 {
		t.Fatal("native semantic call failed", code, errout.String())
	}
	var reply struct {
		ID     int
		Result *struct{ IsError bool }
		Error  any
	}
	if err := json.Unmarshal(out.Bytes(), &reply); err != nil || reply.ID != 1 || reply.Result == nil || reply.Result.IsError || reply.Error != nil {
		t.Fatal("original semantic call was rejected", out.String(), err)
	}
}

func workflowRunnerResult(t *testing.T, op workflow.ExecutionOperation) {
	t.Helper()
	var identity struct {
		Identity        string
		Workspace       string
		Acknowledgement map[string]any
	}
	if err := readJSONFileInto(filepath.Join(op.Directory, "identity.json"), &identity); err != nil || identity.Identity == "" || identity.Workspace != op.Workspace {
		t.Fatal("missing original result identity", identity, err)
	}
	var request struct {
		Binding struct {
			Environment map[string]string
		}
	}
	if err := json.Unmarshal(op.Request, &request); err != nil {
		t.Fatal(err)
	}
	store := request.Binding.Environment["CODEBUDDY_CONFIG_DIR"]
	if op.Provider != host.WorkBuddy || !filepath.IsAbs(store) {
		t.Fatal("metered runner has no original WorkBuddy store", op.Ref, store)
	}
	const responseID = "controlled-response"
	var events bytes.Buffer
	encoder := json.NewEncoder(&events)
	for _, frame := range []map[string]any{
		identity.Acknowledgement,
		{"type": "assistant", "session_id": identity.Identity, "uuid": responseID},
		{"type": "result", "subtype": "success", "uuid": "controlled-result", "session_id": identity.Identity, "is_error": false},
	} {
		if err := encoder.Encode(frame); err != nil {
			t.Fatal(err)
		}
	}
	mustWriteCLI(t, filepath.Join(op.Directory, "native-events.jsonl"), events.String())
	mustWriteCLI(t, filepath.Join(store, "projects", "runner", identity.Identity+".jsonl"), `{"id":"`+responseID+`","providerData":{"usage":{"inputTokens":120,"outputTokens":30,"inputTokensDetails":[{"cached_tokens":20}]}}}`+"\n")
	writeJSONFile(t, filepath.Join(op.Directory, "native-source.json"), map[string]any{
		"sessionId": identity.Identity, "workspace": identity.Workspace,
		"selection": map[string]any{"model": nil, "reasoning_effort": nil},
		"process":   map[string]any{"exit_code": 0, "error": ""},
	})
}

func releaseWorkflowRunner(t *testing.T, ctx context.Context, op workflow.ExecutionOperation) {
	t.Helper()
	mustWriteCLI(t, filepath.Join(op.Directory, "release"), "finish the original native peer\n")
	path := filepath.Join(op.Directory, "exit.json")
	for {
		body, err := os.ReadFile(path)
		if err == nil && harness.NativeJobStopped(op.Directory) {
			var receipt struct {
				ExitCode *int `json:"exit_code"`
				Error    string
			}
			if err := json.Unmarshal(body, &receipt); err != nil || receipt.ExitCode == nil || *receipt.ExitCode != 0 || receipt.Error != "" {
				t.Fatal("original process did not exit successfully", string(body), err)
			}
			return
		}
		if ctx.Err() != nil {
			t.Fatal("original process did not reach its verified exit", op.Ref, err, ctx.Err())
		}
		time.Sleep(10 * time.Millisecond)
	}
}

func meteredWorkflowRunner(t *testing.T, ctx context.Context) (*app.Application, IO, workflow.ExecutionOperation) {
	t.Helper()
	f, root, streams := workflowSupervisorRun(t, host.WorkBuddy, false, func(configuration *settings.Configuration) {
		configuration.Execution = map[string]settings.ExecutionChoice{"product-review": {Provider: host.WorkBuddy}}
	})
	op := startWorkflowRunner(t, ctx, f, streams)
	archiveNativeConsumer(t, root, op)
	submitWorkflowRunnerSemantics(t, op, map[string]any{"findings": []any{}}, streams.Services)
	workflowRunnerResult(t, op)
	return f, streams, op
}

func assertLiveWorkflowRunnerResult(t *testing.T, f *app.Application, op workflow.ExecutionOperation) {
	t.Helper()
	state := nativeConsumerState(t, f)
	attempt, execution, err := state.Execution(op.Ref)
	if err != nil || execution.Termination() != nil || execution.RequestDigest != op.RequestDigest || len(attempt.Executions) != 1 ||
		state.StagedResults[op.Ref.ExecutionID].Execution != op.Ref || state.StagedResults[op.Ref.ExecutionID].Outcome != workflow.OutcomePass ||
		state.Results[op.Material.ActionID].Outcome != "" || state.Cost != nil && len(state.Cost.Dispatches) != 0 || !harness.NativeJobAlive(op.Directory) {
		t.Fatal("live process did not hold the original result and its charge", execution.ID, state.StagedResults, state.Cost, err)
	}
	if _, err := os.Stat(filepath.Join(op.Directory, "exit.json")); !os.IsNotExist(err) {
		t.Fatal("live result already has its process exit receipt", err)
	}
	sources, err := filepath.Glob(filepath.Join(op.Directory, "source-*.json"))
	if err != nil || len(sources) != 1 {
		t.Fatal("original semantic submission proof missing", sources, err)
	}
	body := readNativeConsumerFile(t, sources[0])
	event := "result:" + op.Ref.ExecutionID + ":" + definition.Digest(body)
	if state.Events[event].Acceptance.Status != "STAGED" {
		t.Fatal("original semantic protocol did not stage its exact source", state.Events[event])
	}
}

func assertWorkflowResultAndCost(t *testing.T, f *app.Application, op workflow.ExecutionOperation) {
	t.Helper()
	s := nativeConsumerState(t, f)
	attempt, execution, err := s.Execution(op.Ref)
	if err != nil || len(attempt.Executions) != 1 || execution.Termination() == nil || execution.Termination().Ref != op.Ref ||
		execution.Termination().RequestDigest != op.RequestDigest || execution.Termination().Source != filepath.Join(op.Directory, "exit.json") ||
		execution.Termination().SourceResult != filepath.Join(op.Directory, "source.json") || execution.Termination().Cause != workflow.ExecutionCompleted ||
		s.Results[op.Material.ActionID].Execution != op.Ref || s.Results[op.Material.ActionID].Outcome != workflow.OutcomePass || s.StagedResults[op.Ref.ExecutionID].Outcome != "" {
		t.Fatal("result was not accepted from the original ended native execution", execution, s.Results[op.Material.ActionID], err)
	}
	if s.Cost == nil {
		t.Fatal("original cost is missing")
	}
	entry := s.Cost.Dispatches[op.Ref.ExecutionID]
	if len(s.Cost.Dispatches) != 1 || entry.Source != "transcript" || entry.TotalInputTokens != 120 || entry.InputCacheHitTokens != 20 || entry.InputCacheMissTokens != 100 || entry.OutputTokens != 30 || s.Cost.TotalInputTokens != 120 || s.Cost.OutputTokens != 30 {
		t.Fatal("original measured cost did not close exactly once", entry, s.Cost)
	}
	if calls := readNativeConsumerFile(t, filepath.Join(f.Root(), "supervisor-calls")); string(calls) != op.Directory+"\n" {
		t.Fatal("original invocation was repeated", string(calls), op.Ref)
	}
	if operations, err := nativeConsumerOperations(f); err != nil || len(operations) != 0 {
		t.Fatalf("completed result left an executable operation, count=%d: %v", len(operations), err)
	}
}

func TestWorkflowWorkerWaitsForOriginalExitAfterResult(t *testing.T) {
	if testkit.RunNativePackageTest(t) {
		return
	}
	ctx, cancel := context.WithTimeout(t.Context(), time.Minute)
	defer cancel()
	f, streams, op := meteredWorkflowRunner(t, ctx)
	assertLiveWorkflowRunnerResult(t, f, op)
	streams.Context = ctx
	advanceWorkflowOnce(t, ctx, f, streams)
	assertLiveWorkflowRunnerResult(t, f, op)
	releaseWorkflowRunner(t, ctx, op)
	if _, err := consumeWorkflow(streams, f, f.Root(), op.Ref.RunID); err != nil {
		t.Fatal(err)
	}
	assertWorkflowResultAndCost(t, f, op)
}

func TestWorkflowWorkerRecoversOriginalCostPendingResult(t *testing.T) {
	if testkit.RunNativePackageTest(t) {
		return
	}
	for _, reopen := range []bool{false, true} {
		t.Run(fmt.Sprint("reopen=", reopen), func(t *testing.T) {
			ctx, cancel := context.WithTimeout(t.Context(), time.Minute)
			defer cancel()
			f, streams, op := meteredWorkflowRunner(t, ctx)
			assertLiveWorkflowRunnerResult(t, f, op)
			mustWriteCLI(t, filepath.Join(op.Directory, "disconnect-completion"), "discard the original completion callback\n")
			releaseWorkflowRunner(t, ctx, op)
			state := nativeConsumerState(t, f)
			_, execution, err := state.Execution(op.Ref)
			if err != nil || execution.Termination() != nil || state.StagedResults[op.Ref.ExecutionID].Execution != op.Ref || state.Cost != nil && len(state.Cost.Dispatches) != 0 {
				t.Fatal("lost completion was already applied before re-observation", execution, state.Cost, err)
			}
			if _, err := os.Stat(filepath.Join(op.Directory, "source.json")); !os.IsNotExist(err) {
				t.Fatal("lost completion already reconstructed the native source", err)
			}
			if reopen {
				f, err = streams.Application.Open(f.Root(), op.Ref.RunID)
				if err != nil {
					t.Fatal(err)
				}
			}
			streams.Context = ctx
			for range 2 {
				if _, err := consumeWorkflow(streams, f, f.Root(), op.Ref.RunID); err != nil {
					t.Fatal(err)
				}
				assertWorkflowResultAndCost(t, f, op)
			}
		})
	}
}
func workflowStoredState(t *testing.T, root string) workflow.State {
	t.Helper()
	body, err := os.ReadFile(filepath.Join(root, app.EngineNamespace, "consumer", "state.json"))
	if err != nil {
		t.Fatal(err)
	}
	var stored struct {
		Content workflow.State `json:"content"`
	}
	if err := json.Unmarshal(body, &stored); err != nil {
		t.Fatal(err)
	}
	return stored.Content
}
