package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"

	"formal-gates/internal/engine/facade"
	"formal-gates/internal/engine/testkit"
	"formal-gates/internal/harness"
	"formal-gates/internal/prompts"
	"formal-gates/internal/settings"
)

func claudeConsumer(t *testing.T) (*facade.Facade, string, IO) {
	t.Helper()
	root, home := t.TempDir(), t.TempDir()
	for _, key := range []string{"HOME", "USERPROFILE", "LOCALAPPDATA", "APPDATA", "PROGRAMDATA", "TEMP", "TMP", "CLAUDE_CONFIG_DIR", "CODEX_HOME"} {
		t.Setenv(key, home)
	}
	testkit.ConfigureNativePaths(t, root, "claude")
	saveReviewOnlyConfiguration(t, root)
	if _, err := settings.EditConfiguration(root, home, "project", "仅评审", nil, func(c *settings.Configuration) error {
		c.Execution = map[string]settings.ExecutionChoice{"product-review": {Provider: "claude", Model: "opus", ReasoningEffort: "max"}}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	receipt := writerIntakeReceipt(t, root)
	registry, target, generation, lease, token := testkit.Installation(t, root, "native-runtime", "sha256:package", "claude")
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
	owner := facade.OwnerBinding{Session: "native-parent"}
	f, _, err := facade.Start(facade.StartOptions{Root: root, ArtifactRoot: root, VCSRunner: frozenGitRunner{}, Owner: owner, Request: facade.StartRequest{RunID: "native-consumer", Provider: "claude", BaseSnapshot: frozenSnapshot, IntakeConfirmationReceipt: receipt}, Admission: &facade.Admission{RegistryPath: registry, Target: target, Root: root, Provider: "claude", PackageDigest: "sha256:package", InstalledTargetIdentity: "native-runtime", Generation: generation, Lease: lease, Token: token}})
	if err != nil {
		t.Fatal(err)
	}
	return f, root, IO{Context: context.Background(), owner: &owner, nativeSource: &workflowNativeSource{Session: owner.Session}}
}

func TestClaudeConsumerStartsThenWaitsWithoutRedispatch(t *testing.T) {
	f, root, streams := claudeConsumer(t)
	startCtx, cancelStart := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancelStart()
	streams.Context = startCtx
	first, err := consumeWorkflow(streams, f, root, "native-consumer")
	if err != nil || first.Boundary != "HOST_WORKER" || len(first.HostWorkers) != 1 {
		t.Fatal("first native start was not returned promptly", first, err)
	}
	var issued workflowHostWorker
	for _, worker := range first.HostWorkers {
		issued = worker
	}
	if issued.Native["operation"] != "start" {
		t.Fatal("first reservation did not issue native start", issued)
	}
	requestPath := filepath.Join(issued.directory, "native-request.json")
	before, err := os.ReadFile(requestPath)
	if err != nil {
		t.Fatal(err)
	}
	for range 2 {
		ctx, cancel := context.WithTimeout(context.Background(), 150*time.Millisecond)
		streams.Context = ctx
		observed, err := consumeWorkflow(streams, f, root, "native-consumer")
		cancel()
		if !errors.Is(err, context.DeadlineExceeded) || observed.Boundary != "INTERRUPTED" || len(observed.HostWorkers) != 0 {
			t.Fatal("unknown execution returned a stale host action instead of waiting", observed, err)
		}
	}
	after, err := os.ReadFile(requestPath)
	if err != nil || !bytes.Equal(before, after) {
		t.Fatal("cancel/reentry changed the original UNKNOWN reservation", err)
	}
}

func TestClaudeConsumerAdmitsCompletionAfterLongNativeTurn(t *testing.T) {
	f, root, streams := claudeConsumer(t)
	first, err := consumeWorkflow(streams, f, root, "native-consumer")
	if err != nil || len(first.HostWorkers) != 1 {
		t.Fatal(first, err)
	}
	var issued workflowHostWorker
	for _, worker := range first.HostWorkers {
		issued = worker
	}
	nativeHome := first.Run.Settings.Values.Native["claudeConfigRoot"]
	path := filepath.Join(nativeHome, "projects", "workspace", "native-parent", "subagents", "agent-native-child.jsonl")
	var source, events bytes.Buffer
	appendRow := func(buffer *bytes.Buffer, value any) {
		t.Helper()
		body, err := json.Marshal(value)
		if err != nil {
			t.Fatal(err)
		}
		buffer.Write(body)
		buffer.WriteByte('\n')
	}
	input := facade.HostWorkerDispatchPrompt(issued.Material, "")
	appendRow(&source, map[string]any{"type": "user", "uuid": "native-input", "sessionId": "native-parent", "agentId": "native-child", "isSidechain": true, "cwd": root, "message": map[string]any{"content": input}})
	appendRow(&source, map[string]any{"type": "api-request", "id": "native-request", "sessionId": "native-parent", "agentId": "native-child", "params": map[string]any{"model": "claude-opus-model", "output_config": map[string]any{"effort": "max"}}})
	appendRow(&events, map[string]any{"type": "session.append", "event": map[string]any{"uuid": "native-input", "agentId": "native-child", "message": map[string]any{"type": "user", "content": []any{map[string]any{"type": "text", "text": input}}}}})
	appendRow(&events, map[string]any{"type": "turn.step", "event": map[string]any{"turnId": "native-turn", "agentId": "native-child", "index": 0, "model": "claude-opus-model", "effort": "max"}})
	mustWriteCLI(t, path, source.String())
	mustWriteCLI(t, filepath.Join(issued.directory, "native-events.jsonl"), events.String())
	if _, err := f.ClaimHostWorker(issued.Material, "", "native-child", nativeHome, ""); err != nil {
		t.Fatal(err)
	}
	if _, err := harness.InvokeHostWorkerTool(issued.directory, "submit", "native-child", json.RawMessage(`{"findings":[]}`), harness.ExecutionServices{Admit: facade.AdmitExecution}); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	streams.Context = ctx
	type outcome struct {
		view workflowConsumption
		err  error
	}
	done := make(chan outcome, 1)
	go func() { view, err := consumeWorkflow(streams, f, root, "native-consumer"); done <- outcome{view, err} }()
	select {
	case result := <-done:
		t.Fatal("running native turn was returned before its real terminal event", result)
	case <-time.After(10200 * time.Millisecond):
	}
	appendRow(&source, map[string]any{"type": "assistant", "uuid": "native-response", "sessionId": "native-parent", "agentId": "native-child", "isSidechain": true, "requestRef": "native-request", "message": map[string]any{"model": "claude-opus-model", "content": []any{map[string]any{"type": "text", "text": "complete"}}, "stop_reason": "end_turn", "usage": map[string]any{"input_tokens": 11, "output_tokens": 3, "cache_read_input_tokens": 2}}})
	mustWriteCLI(t, path, source.String())
	appendRow(&events, map[string]any{"type": "turn.complete", "event": map[string]any{"turnId": "native-turn", "agentId": "native-child", "reason": "answer", "usage": map[string]any{"model": "claude-opus-model", "input_tokens": 11, "output_tokens": 3, "cache_read_input_tokens": 2}}})
	mustWriteCLI(t, filepath.Join(issued.directory, "native-events.jsonl"), events.String())
	select {
	case result := <-done:
		if result.err != nil || result.view.Boundary != "BLOCKED" || len(result.view.Run.ReviewVerifications) != 1 || result.view.Run.ReviewVerifications[0].ActionID != issued.Material.ActionID || len(result.view.HostWorkers) != 0 {
			t.Fatal("long native result did not reach its original verification boundary", result.view, result.err)
		}
	case <-ctx.Done():
		t.Fatal("real terminal event did not release the original drive", ctx.Err())
	}
}

func TestClaudeSourceWaitPreservesOriginalInputAndCancellation(t *testing.T) {
	home := t.TempDir()
	t.Setenv("CLAUDE_CONFIG_DIR", home)
	raw := json.RawMessage(`{"root":"original-root","source":{"session":"native-parent"}}`)
	metadata := json.RawMessage(`{"claudecode/toolUseId":"original-call"}`)
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	done := make(chan error, 1)
	go func() {
		body, source, owner, err := awaitWorkflowClaudeSource(ctx, "drive", raw, metadata)
		if err == nil && (string(body) != `{"root":"original-root"}` || source.Session != "native-parent" || owner.Session != "native-parent") {
			err = errors.New("original native input or owner changed while waiting")
		}
		done <- err
	}()
	select {
	case err := <-done:
		t.Fatal("source wait ended without its native evidence", err)
	case <-time.After(10200 * time.Millisecond):
	}
	mustWriteCLI(t, filepath.Join(home, "projects", "workspace", "native-parent.jsonl"), `{"type":"user","sessionId":"native-parent","cwd":"original-root","message":{"content":"original"}}`+"\n")
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	if string(raw) != `{"root":"original-root","source":{"session":"native-parent"}}` || string(metadata) != `{"claudecode/toolUseId":"original-call"}` {
		t.Fatal("native source wait rewrote the original envelope")
	}
	cancelled, stop := context.WithCancel(context.Background())
	stop()
	if _, _, _, err := awaitWorkflowClaudeSource(cancelled, "drive", raw, metadata); !errors.Is(err, context.Canceled) {
		t.Fatal("cancelled native tool could still execute", err)
	}
}
