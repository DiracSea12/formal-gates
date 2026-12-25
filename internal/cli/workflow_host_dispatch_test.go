package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"testing"
	"time"

	"formal-gates/internal/app"
	"formal-gates/internal/atomicfile"
	"formal-gates/internal/engine/definition"
	"formal-gates/internal/engine/testkit"
	"formal-gates/internal/engine/worker"
	"formal-gates/internal/engine/workflow"
	"formal-gates/internal/harness/proof"
	"formal-gates/internal/harness/workertest"
	"formal-gates/internal/host"
	"formal-gates/internal/prompts"
	"formal-gates/internal/settings"
)

func TestWorkflowHostRequestProjectsOriginalExecutionCapability(t *testing.T) {
	for handler, want := range map[string]bool{definition.HandlerDevelopmentBatch: true, definition.HandlerGate: false} {
		if worker.NativeCommands(handler) != want {
			t.Fatal("issued role changed native command capability", handler)
		}
	}
	f, root, streams := claudeConsumer(t)
	view, err := consumeWorkflow(streams, f, root, "native-consumer")
	if err != nil {
		t.Fatal(err)
	}
	op := nativeConsumerOperation(t, view)
	path := filepath.Join(op.Directory, "native-request.json")
	original := readNativeConsumerFile(t, path)
	var request struct {
		Prompt         string
		ReadOnly       bool `json:"read_only"`
		NativeCommands bool
		Engine         struct {
			Execution workflow.ExecutionRef
			Material  workflow.WorkerMaterial `json:"workerMaterial"`
		}
	}
	if err := json.Unmarshal(original, &request); err != nil {
		t.Fatal(err)
	}
	frozen := readNativeConsumerFile(t, op.Material.Path)
	var issued worker.Material
	if err := json.Unmarshal(frozen, &issued); err != nil {
		t.Fatal(err)
	}
	tools, err := streams.Application.WorkerTools(op.Request, issued)
	if err != nil {
		t.Fatal(err)
	}
	if op.Kind != workflow.ExecutionStart || request.NativeCommands || !request.ReadOnly || !issued.ReadOnly ||
		request.Engine.Execution != op.Ref || request.Engine.Material != op.Material ||
		issued.Input.Pending.ActionID != op.Material.ActionID || issued.Input.Pending.AttemptID != op.Ref.AttemptID ||
		len(issued.Input.SourceRefs) != 0 || request.Prompt != issued.ExecutionPrompt(tools) ||
		!bytes.Equal(original, op.Request) || definition.Digest(original) != op.RequestDigest || definition.Digest(frozen) != op.Material.Digest {
		t.Fatal("native request lost its issued role, material or execution")
	}

	ref := nativeConsumerSource(t, op, "native-child", "native-turn")
	fact := nativeConsumerFact(t, op, ref, workflow.ExecutionRunning, "")
	nativeConsumerObserve(t, streams, root, op, fact)
	current := issued.Input
	current.SourceRefs = []workflow.WorkerSourceRef{{
		Execution: op.Ref, Directory: op.Directory, RequestDigest: op.RequestDigest, Reference: fact.Reference,
	}}
	expected, err := issued.Render(current)
	if err != nil {
		t.Fatal(err)
	}
	if expected.ExecutionPrompt(tools) != request.Prompt {
		t.Fatal("registering a source changed the issued role instructions")
	}
	statePath := filepath.Join(root, app.EngineNamespace, op.Ref.RunID, "state.json")
	state := readNativeConsumerFile(t, statePath)
	projected, err := streams.Services.Context(op.Directory)
	if err != nil || len(projected.SourceRefs) != 1 {
		t.Fatal("current context did not carry exactly the newly registered execution", err)
	}
	source := projected.SourceRefs[0]
	var invocation host.Invocation
	err = json.Unmarshal(source.Reference.Payload, &invocation)
	if err != nil || source.Execution != op.Ref || source.Directory != op.Directory || source.RequestDigest != op.RequestDigest ||
		source.Reference.Provider != op.Provider || invocation != ref || source.ToolCalls {
		t.Fatal("current context changed the original native source or review capability", source.Execution, invocation, err)
	}
	for range 2 {
		page, err := workertest.Tool(op.Directory, "workspace", ref.Session, json.RawMessage(`{"action":"context"}`), streams.Services)
		if err != nil {
			t.Fatal(err)
		}
		if listing, _ := page.(map[string]any); !proof.ValuesEqual(listing["onDemand"], []string{"inputs"}) {
			t.Fatal("registered source is missing from the records read on demand", page)
		}
		if !bytes.Equal(original, readNativeConsumerFile(t, path)) ||
			!bytes.Equal(frozen, readNativeConsumerFile(t, op.Material.Path)) ||
			!bytes.Equal(state, readNativeConsumerFile(t, statePath)) {
			t.Fatal("reading the context rewrote the original request, material or state")
		}
	}
	changed := append(append([]byte{}, original...), byte('\n'))
	if bytes.Equal(changed, original) {
		t.Fatal("request corruption fixture did not change bytes")
	}
	mustWriteCLI(t, path, string(changed))
	if _, err := f.ExecutionOperation(op.Ref); err == nil || err.Error() != "execution original input differs from its signed request" {
		t.Fatal("operation did not reject the changed signed request", err)
	}
	mustWriteCLI(t, path, string(original))
}

func TestWorkflowConsumerDispatchesOriginalNativeResultToReviewVerification(t *testing.T) {
	root, home := t.TempDir(), t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	testkit.ConfigureNativePaths(t, root, "dsh")
	saveReviewOnlyConfiguration(t, root)
	if _, err := settings.EditConfiguration(root, home, "project", "仅评审", nil, func(c *settings.Configuration) error {
		c.Execution = map[string]settings.ExecutionChoice{"product-review": {Provider: host.DeepSeek, Model: `["provider","model"]`, ReasoningEffort: "high"}}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	receipt := writerIntakeReceipt(t, root)
	registry, target, generation, lease, token := testkit.Installation(t, root, "native-child-runtime", "sha256:package", "dsh")
	for _, suffix := range []string{"", ".bootstrap.json"} {
		body, err := os.ReadFile(registry + suffix)
		if err != nil {
			t.Fatal(err)
		}
		mustWriteCLI(t, filepath.Join(home, ".formal-gates", "registry.json"+suffix), string(body))
	}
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
	const parent = "actual-owning-host"
	f, _, err := testDependencies().Start(app.StartOptions{Root: testkit.WithVCSRunner(root, frozenGitRunner{}), ArtifactRoot: root, Owner: controllerBinding(root, host.DeepSeek, parent), Request: app.StartRequest{RunID: "native-consumer", Provider: host.DeepSeek, BaseSnapshot: frozenSnapshot, IntakeConfirmationReceipt: receipt}, Admission: &app.Admission{RegistryPath: registry, Target: target, Root: root, Provider: host.DeepSeek, PackageDigest: "sha256:package", InstalledTargetIdentity: "native-child-runtime", Generation: generation, Lease: lease, Token: token}})
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	starts := 0
	var issued workflow.WorkerMaterial
	var issuedOperation workflow.ExecutionOperation
	call := runController(t, f)
	streams := IO{Application: testDependencies(), Services: testExecutionServices(), Context: ctx, owner: &app.OwnerBinding{Session: parent}, nativeCall: &call, nativeSource: &workflowNativeSource{Session: parent}, nativeChildAvailable: func(provider string) bool {
		return provider == host.DeepSeek
	}, nativeChildStart: func() bool { return true }}
	streams.nativeChild = func(_ context.Context, operationValue any) (json.RawMessage, error) {
		body, err := json.Marshal(operationValue)
		if err != nil {
			return nil, err
		}
		var input workflow.ExecutionOperation
		if err := json.Unmarshal(body, &input); err != nil {
			return nil, err
		}
		if input.Kind != workflow.ExecutionStart {
			return nil, fmt.Errorf("unexpected original native operation %s", input.Kind)
		}
		starts++
		if input.Parent != parent || input.Choice.Model != `["provider","model"]` || input.Choice.ReasoningEffort != "high" || input.Workspace != root {
			return nil, fmt.Errorf("original parent/selection/workspace was lost")
		}
		requestBody, err := os.ReadFile(filepath.Join(input.Directory, "native-request.json"))
		if err != nil {
			return nil, err
		}
		if !bytes.Equal(requestBody, input.Request) || definition.Digest(requestBody) != input.RequestDigest {
			return nil, fmt.Errorf("original signed request changed")
		}
		var request struct {
			Prompt         string
			NativeCommands bool
			Engine         struct {
				Execution workflow.ExecutionRef
				Material  workflow.WorkerMaterial `json:"workerMaterial"`
			}
		}
		if err := json.Unmarshal(input.Request, &request); err != nil {
			return nil, err
		}
		if request.Engine.Execution != input.Ref || request.Engine.Material != input.Material || request.Prompt == "" || request.NativeCommands {
			return nil, fmt.Errorf("issued review material or capability changed")
		}
		issued, issuedOperation = input.Material, input
		reference := host.Invocation{Provider: input.Provider, Parent: input.Parent, Session: input.Locator, RunID: "native-activation", Transcript: filepath.Join(input.Directory, "native-session.jsonl"), UsageTranscript: filepath.Join(input.Directory, "native-events.jsonl")}
		fact := func(kind workflow.ExecutionObservationKind, cause workflow.ExecutionEndCause) workflow.ExecutionObservation {
			handle, _ := json.Marshal(reference)
			value := workflow.ExecutionObservation{Ref: input.Ref, RequestDigest: input.RequestDigest, Reference: workflow.NativeHandle{Provider: input.Provider, Payload: handle}, Kind: kind, Cause: cause, Source: filepath.Join(input.Directory, "native-observation-"+string(kind)+".json")}
			native := map[string]any{"id": reference.Session, "runId": reference.RunID}
			if kind == workflow.ExecutionEnded {
				native["stopReason"] = "completed"
			}
			body, err := json.Marshal(struct {
				workflow.ExecutionObservation
				Native any `json:"native"`
			}{value, native})
			if err != nil {
				t.Fatal(err)
			}
			mustWriteCLI(t, value.Source, string(body))
			return value
		}
		var source bytes.Buffer
		write := func(v any) {
			body, _ := json.Marshal(v)
			source.Write(body)
			source.WriteByte('\n')
		}
		write(map[string]any{"header": map[string]any{"id": reference.Session, "parentSession": parent, "cwd": home, "origin": "subagent", "isSeeded": false}, "inheritedEventCount": 0})
		seq := 0
		event := func(kind string, data any) {
			write(map[string]any{"sessionId": reference.Session, "event": map[string]any{"seq": seq, "type": kind, "data": data}})
			seq++
		}
		event("turn/start", map[string]any{"turn": 0})
		event("subagent/descriptor", map[string]any{"version": 3, "mode": "continuable"})
		event("working-directory/change", map[string]any{"cwd": root})
		event("user/message", map[string]any{"id": "actual-native-input", "role": "user", "content": []any{map[string]any{"type": "text", "text": request.Prompt}}})
		event("request/header", map[string]any{"header": map[string]any{"config": map[string]any{"provider": "provider", "model": "model", "reasoningEffort": "high"}}})
		publish := func(path string, data []byte) error {
			temporary, err := os.CreateTemp(filepath.Dir(path), ".native-source-*.tmp")
			if err != nil {
				return err
			}
			defer os.Remove(temporary.Name())
			if _, err := temporary.Write(data); err != nil {
				_ = temporary.Close()
				return err
			}
			if err := temporary.Close(); err != nil {
				return err
			}
			return atomicfile.Replace(temporary.Name(), path)
		}
		if err := publish(reference.Transcript, source.Bytes()); err != nil {
			return nil, err
		}
		if err := publish(reference.UsageTranscript, nil); err != nil {
			return nil, err
		}
		if _, err := f.ObserveExecution(ctx, app.Session{ObserveOnly: true}, input.Ref, fact(workflow.ExecutionStarted, ""), host.Call{Provider: host.DeepSeek, Session: parent}); err != nil {
			return nil, err
		}
		reopened, err := testDependencies().Open(root, input.Ref.RunID)
		if err != nil {
			return nil, err
		}
		registered, err := reopened.ExecutionOperation(input.Ref)
		if err != nil || registered.Kind != workflow.ExecutionObserve || registered.Ref != input.Ref {
			return nil, fmt.Errorf("registered original child missing after reopen: %v", err)
		}
		// The registered child retains its managed boundary after reopening.
		for _, tool := range []struct{ Name, Want string }{{"shell", "deny"}, {"worker", "allow"}} {
			payload, _ := json.Marshal(map[string]any{"session_id": reference.Session, "agent_id": reference.Session, "parent_session_id": parent, "cwd": root, "tool_name": tool.Name, "tool_input": map[string]any{"command": "echo business"}})
			decision, err := app.Hook(testDependencies(), payload, "dsh")
			if err != nil || decision.PermissionDecision != tool.Want {
				return nil, fmt.Errorf("native managed hook %s: %+v %v", tool.Name, decision, err)
			}
		}
		if _, err := workertest.Tool(input.Directory, "submit", reference.Session, json.RawMessage(`{"findings":[]}`), streams.Services); err != nil {
			return nil, err
		}
		usage := map[string]any{"turn": 0, "step": 0, "usage": map[string]any{"inputTokens": 12, "cacheReadTokens": 5, "outputTokens": 3}}
		event("assistant/message", usage)
		metered, _ := json.Marshal(map[string]any{"sessionId": reference.Session, "event": map[string]any{"seq": seq - 1, "type": "assistant/message", "data": usage}})
		if err := publish(reference.UsageTranscript, append(metered, '\n')); err != nil {
			return nil, err
		}
		event("turn/end", map[string]any{"turn": 0, "reason": map[string]any{"kind": "completed"}})
		if err := publish(reference.Transcript, source.Bytes()); err != nil {
			return nil, err
		}
		return json.Marshal(fact(workflow.ExecutionEnded, workflow.ExecutionCompleted))
	}
	result, err := consumeWorkflow(streams, f, root, "native-consumer")
	// The original review contract retains independent verification after raw
	// result admission; native dispatch cannot silently discharge that boundary.
	if err != nil || len(result.Blocked) != 0 || result.Boundary != workflowBlocked || result.Run.Next.Operator == nil || starts != 1 || len(result.Run.ReviewVerifications) != 1 {
		t.Fatalf("native consumer lost original review verification: starts=%d boundary=%s blocked=%v status=%s next=%+v pending=%v asks=%v err=%v", starts, result.Boundary, result.Blocked, result.Run.Status, result.Run.Next, result.Run.PendingActions, result.Run.PendingAsks, err)
	}
	archiveNativeConsumer(t, root, issuedOperation)
	observed := result.Run.ReviewVerifications[0]
	if observed.ActionID != issued.ActionID || observed.Provider != host.DeepSeek || observed.Outcome != "PASS" || observed.Digest == "" || observed.Review == nil || len(observed.Review.Findings) != 0 {
		t.Fatalf("original native review identity/body was not admitted: %+v", observed)
	}
}
