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

	"formal-gates/internal/atomicfile"
	"formal-gates/internal/engine/facade"
	"formal-gates/internal/engine/testkit"
	"formal-gates/internal/harness"
	"formal-gates/internal/host"
	"formal-gates/internal/prompts"
	"formal-gates/internal/settings"
	"formal-gates/internal/validate"
)

func TestWorkflowConsumerDispatchesOriginalNativeResultToReviewVerification(t *testing.T) {
	root, home := t.TempDir(), t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	testkit.ConfigureNativePaths(t, root, "dsh")
	saveReviewOnlyConfiguration(t, root)
	if _, err := settings.EditConfiguration(root, home, "project", "仅评审", nil, func(c *settings.Configuration) error {
		c.Execution = map[string]settings.ExecutionChoice{"product-review": {Provider: "dsh", Model: `["provider","model"]`, ReasoningEffort: "high"}}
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
	f, _, err := facade.Start(facade.StartOptions{Root: root, ArtifactRoot: root, VCSRunner: frozenGitRunner{}, Owner: facade.OwnerBinding{Session: parent}, Request: facade.StartRequest{RunID: "native-consumer", Provider: "dsh", BaseSnapshot: frozenSnapshot, IntakeConfirmationReceipt: receipt}, Admission: &facade.Admission{RegistryPath: registry, Target: target, Root: root, Provider: "dsh", PackageDigest: "sha256:package", InstalledTargetIdentity: "native-child-runtime", Generation: generation, Lease: lease, Token: token}})
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	starts := 0
	var issued facade.WorkerMaterial
	streams := IO{Context: ctx, owner: &facade.OwnerBinding{Session: parent}, nativeChildAvailable: func(provider string) bool { return provider == host.DeepSeek }}
	streams.nativeChild = func(_ context.Context, request any) (json.RawMessage, error) {
		body, err := json.Marshal(request)
		if err != nil {
			return nil, err
		}
		var input struct {
			Operation, Directory, Prompt, Workspace, Model, ReasoningEffort string
			Reference                                                       host.Invocation
		}
		if err := json.Unmarshal(body, &input); err != nil {
			return nil, err
		}
		if input.Operation != "start" {
			return nil, fmt.Errorf("unexpected original native operation %s", input.Operation)
		}
		starts++
		if input.Reference.Parent != parent || input.Model != `["provider","model"]` || input.ReasoningEffort != "high" || input.Workspace != root {
			return nil, fmt.Errorf("original parent/selection/workspace was lost")
		}
		var original struct {
			Engine struct {
				Material facade.WorkerMaterial `json:"workerMaterial"`
			} `json:"engine"`
		}
		requestBody, err := os.ReadFile(filepath.Join(input.Directory, "native-request.json"))
		if err != nil {
			return nil, err
		}
		if err := json.Unmarshal(requestBody, &original); err != nil {
			return nil, err
		}
		if input.Prompt != facade.HostWorkerDispatchPrompt(original.Engine.Material, "") {
			return nil, fmt.Errorf("issued material prompt changed")
		}
		issued = original.Engine.Material
		var source bytes.Buffer
		write := func(v any) { body, _ := json.Marshal(v); source.Write(body); source.WriteByte('\n') }
		write(map[string]any{"header": map[string]any{"id": input.Reference.Session, "parentSession": parent, "cwd": home, "origin": "subagent", "isSeeded": false}, "inheritedEventCount": 0})
		seq := 0
		event := func(kind string, data any) {
			write(map[string]any{"sessionId": input.Reference.Session, "event": map[string]any{"seq": seq, "type": kind, "data": data}})
			seq++
		}
		event("turn/start", map[string]any{"turn": 0})
		event("subagent/descriptor", map[string]any{"version": 3, "mode": "continuable"})
		event("working-directory/change", map[string]any{"cwd": root})
		event("user/message", map[string]any{"id": "actual-native-input", "role": "user", "content": []any{map[string]any{"type": "text", "text": input.Prompt}}})
		event("request/header", map[string]any{"header": map[string]any{"config": map[string]any{"provider": "provider", "model": "model", "reasoningEffort": "high"}}})
		// The production hook must retain the managed boundary before first claim,
		// including after a cold native restore loses its local tool restriction.
		for _, tool := range []struct{ Name, Want string }{{"shell", "deny"}, {"worker", "allow"}} {
			payload, _ := json.Marshal(map[string]any{"session_id": input.Reference.Session, "agent_id": input.Reference.Session, "parent_session_id": parent, "cwd": home, "tool_name": tool.Name, "tool_input": map[string]any{"command": "echo business"}})
			decision, err := validate.Hook(payload, "dsh")
			if err != nil || decision.PermissionDecision != tool.Want {
				return nil, fmt.Errorf("native managed hook %s: %+v %v", tool.Name, decision, err)
			}
		}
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
		if err := publish(input.Reference.Transcript, source.Bytes()); err != nil {
			return nil, err
		}
		if _, err := f.ClaimHostWorker(original.Engine.Material, "", input.Reference.Session, "", ""); err != nil {
			return nil, err
		}
		if _, err := harness.InvokeHostWorkerTool(input.Directory, "submit", input.Reference.Session, json.RawMessage(`{"findings":[]}`), harness.ExecutionServices{Admit: facade.AdmitExecution}); err != nil {
			return nil, err
		}
		usage := map[string]any{"turn": 0, "step": 0, "usage": map[string]any{"inputTokens": 12, "cacheReadTokens": 5, "outputTokens": 3}}
		event("assistant/message", usage)
		metered, _ := json.Marshal(map[string]any{"sessionId": input.Reference.Session, "event": map[string]any{"seq": seq - 1, "type": "assistant/message", "data": usage}})
		if err := publish(input.Reference.UsageTranscript, append(metered, '\n')); err != nil {
			return nil, err
		}
		event("turn/end", map[string]any{"turn": 0, "reason": map[string]any{"kind": "completed"}})
		if err := publish(input.Reference.Transcript, source.Bytes()); err != nil {
			return nil, err
		}
		return json.RawMessage(`{"found":true,"accepted":true,"terminal":true}`), nil
	}
	result, err := consumeWorkflow(streams, f, root, "native-consumer")
	// The original review contract retains independent verification after raw
	// result admission; native dispatch cannot silently discharge that boundary.
	if err != nil || len(result.Blocked) != 0 || result.Boundary != "BLOCKED" || result.Run.Next.Operator == nil || starts != 1 || len(result.Run.ReviewVerifications) != 1 {
		t.Fatalf("native consumer lost original review verification: starts=%d boundary=%s blocked=%v status=%s next=%+v pending=%v asks=%v err=%v", starts, result.Boundary, result.Blocked, result.Run.Status, result.Run.Next, result.Run.PendingActions, result.Run.PendingAsks, err)
	}
	observed := result.Run.ReviewVerifications[0]
	if observed.ActionID != issued.ActionID || observed.Provider != host.DeepSeek || observed.Outcome != "PASS" || observed.Digest == "" || observed.Review == nil || len(observed.Review.Findings) != 0 {
		t.Fatalf("original native review identity/body was not admitted: %+v", observed)
	}
}
