package cli

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"formal-gates/internal/engine/facade"
	"formal-gates/internal/engine/protocol"
	"formal-gates/internal/engine/testkit"
	"formal-gates/internal/host"
	"formal-gates/internal/prompts"
	"formal-gates/internal/settings"
)

func TestCodexProgramTransportUsesActualMCPIdentity(t *testing.T) {
	metadata := json.RawMessage(`{"itemId":"native-item","callId":"exec-native-call","x-codex-turn-metadata":{"thread_id":"actual-parent","turn_id":"actual-turn"}}`)
	body, source, owner, err := workflowClaudeSource("drive", json.RawMessage(`{"root":"original","source":{"transport":"codex-code-mode"}}`), metadata)
	if err != nil || source.Session != "actual-parent" || source.Transport != "codex-code-mode" || owner.Session != "actual-parent" || owner.Provider != host.Codex || string(body) != `{"root":"original"}` {
		t.Fatal("transport changed original host scope", string(body), source, owner, err)
	}
	for _, test := range []struct {
		name, input string
		meta        json.RawMessage
	}{
		{"drive", `{"source":{"transport":"codex-code-mode","session":"model-filled"}}`, metadata},
		{"drive", `{"source":{"transport":"codex-code-mode"}}`, nil},
		{"worker", `{"source":{"transport":"codex-code-mode"}}`, metadata},
	} {
		if _, _, _, err := workflowClaudeSource(test.name, json.RawMessage(test.input), test.meta); err == nil {
			t.Fatal("transport admitted model-supplied identity or missing original context", test)
		}
	}
}

func TestCodexDispatchErrorBlocksOriginalConsumerAcrossReopen(t *testing.T) {
	root, home := t.TempDir(), t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	testkit.ConfigureNativePaths(t, root, "codex")
	saveReviewOnlyConfiguration(t, root)
	if _, err := settings.EditConfiguration(root, home, "project", "仅评审", nil, func(c *settings.Configuration) error {
		c.Execution = map[string]settings.ExecutionChoice{"product-review": {Provider: "codex", Model: "worker-model", ReasoningEffort: "high"}}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	registry, target, generation, lease, token := testkit.Installation(t, root, "native-child-runtime", "sha256:package", "codex")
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
	const parent = "11111111-1111-4111-8111-111111111111"
	f, _, err := facade.Start(facade.StartOptions{Root: root, ArtifactRoot: root, VCSRunner: frozenGitRunner{}, Owner: facade.OwnerBinding{Session: parent}, Request: facade.StartRequest{RunID: "native-consumer", Provider: "codex", BaseSnapshot: frozenSnapshot, IntakeConfirmationReceipt: writerIntakeReceipt(t, root)}, Admission: &facade.Admission{RegistryPath: registry, Target: target, Root: root, Provider: "codex", PackageDigest: "sha256:package", InstalledTargetIdentity: "native-child-runtime", Generation: generation, Lease: lease, Token: token}})
	if err != nil {
		t.Fatal(err)
	}
	run, err := f.Drive()
	if err != nil {
		t.Fatal(err)
	}
	nativeHome := run.Settings.Values.Native["codexConfigRoot"]
	parentPath := filepath.Join(nativeHome, "sessions", "2026", "10", "25", "rollout-original-"+parent+".jsonl")
	var records []string
	for _, record := range []any{
		map[string]any{"type": "session_meta", "payload": map[string]any{"id": parent, "source": "cli"}},
		map[string]any{"type": "event_msg", "payload": map[string]any{"type": "task_started", "turn_id": "parent-turn"}},
		map[string]any{"type": "turn_context", "payload": map[string]any{"turn_id": "parent-turn", "model": "controller-model", "effort": "high"}},
		map[string]any{"type": "response_item", "payload": map[string]any{"type": "custom_tool_call", "id": "ctc-parent", "call_id": "call-parent", "name": "exec", "input": "original driver cell", "internal_chat_message_metadata_passthrough": map[string]any{"turn_id": "parent-turn"}}},
	} {
		body, _ := json.Marshal(record)
		records = append(records, string(body))
	}
	mustWriteCLI(t, parentPath, strings.Join(records, "\n")+"\n")
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	streams := IO{Context: ctx, owner: &facade.OwnerBinding{Session: parent}, nativeSource: &workflowNativeSource{Session: parent, Transport: "codex-code-mode"}, nativeMetadata: json.RawMessage(`{"itemId":"ctc-parent","callId":"exec-actual-drive","x-codex-turn-metadata":{"thread_id":"` + parent + `","turn_id":"parent-turn"}}`)}
	first, err := consumeWorkflow(streams, f, root, "native-consumer")
	if err != nil || first.Boundary != "HOST_WORKER" || len(first.HostWorkers) != 1 {
		t.Fatal("original native start was not projected", first, err)
	}
	var issued workflowHostWorker
	for _, worker := range first.HostWorkers {
		issued = worker
	}
	requestPath := filepath.Join(issued.directory, "native-request.json")
	before, err := os.ReadFile(requestPath)
	if err != nil {
		t.Fatal(err)
	}
	interrupted, err := json.Marshal(map[string]any{"type": "event_msg", "payload": map[string]any{"type": "turn_aborted", "turn_id": "parent-turn", "reason": "interrupted"}})
	if err != nil {
		t.Fatal(err)
	}
	records = append(records, string(interrupted))
	mustWriteCLI(t, parentPath, strings.Join(records, "\n")+"\n")
	for range 2 {
		reopened, err := facade.Open(root, "native-consumer")
		if err != nil {
			t.Fatal(err)
		}
		view, err := consumeWorkflow(streams, reopened, root, "native-consumer")
		if err != nil || view.Boundary != "BLOCKED" || !strings.Contains(view.Blocked[issued.Material.ActionID], "HOST_DISPATCH_OUTCOME_UNKNOWN") {
			t.Fatal("interrupted original controller remained an indefinite native wait", view.Boundary, view.Blocked, err)
		}
		after, err := os.ReadFile(requestPath)
		if err != nil || string(after) != string(before) {
			t.Fatal("blocked reentry replaced the original reservation", err)
		}
	}
	input, _ := json.Marshal(map[string]any{"task_name": issued.Native["taskName"], "message": issued.Native["prompt"], "fork_turns": "none", "model": issued.Model, "reasoning_effort": issued.ReasoningEffort})
	report := facade.HostWorkerDispatchError{Material: issued.Material, Operation: "spawn_agent", Input: input, Error: "original native call error"}
	if err := f.RecordHostWorkerDispatchError(root, report, streams.nativeMetadata); err != nil {
		t.Fatal("original consumer did not accept actual error observation", err)
	}
	for range 2 {
		f, err = facade.Open(root, "native-consumer")
		if err != nil {
			t.Fatal(err)
		}
		view, err := consumeWorkflow(streams, f, root, "native-consumer")
		if err != nil || view.Boundary != "BLOCKED" || len(view.HostWorkers) != 0 || !strings.Contains(view.Blocked[issued.Material.ActionID], report.Error) || !strings.Contains(view.Blocked[issued.Material.ActionID], "HOST_DISPATCH_OUTCOME_UNKNOWN") {
			t.Fatal("unknown native effect hung or reissued a child", view, err)
		}
		if current := view.Run.WorkerMaterials[issued.Material.ActionID]; current != issued.Material {
			t.Fatal("unknown native error replaced its original task", current)
		}
	}
	if _, err := callConfirmationTool("drive", json.RawMessage(`{"dispatchErrors":[{"effect":"none"}]}`), streams, func(any) error { return nil }, root, target); err == nil {
		t.Fatal("caller supplied an unsupported failure/retry effect")
	}
	if _, err := os.Stat(filepath.Join(issued.directory, "native-error.json")); !os.IsNotExist(err) {
		t.Fatal("unknown error fabricated supervised terminal failure", err)
	}
}

func TestCodexWorkerCallerUsesFrozenNormalizedConfigRoot(t *testing.T) {
	const home = "original-normalized-config-root"
	run := facade.Run{Settings: &settings.Effective{Values: settings.Values{Native: map[string]string{"codexHome": "user-home", "codexConfigRoot": home}}}}
	session, actual, err := workflowWorkerCaller(IO{owner: &facade.OwnerBinding{Session: "actual-child", Provider: host.Codex}}, run)
	if err != nil || session != "actual-child" || actual != home {
		t.Fatal("caller replaced the original frozen native path", session, actual, err)
	}
}

func TestCodexConsumerReportsUnknownLegacyReservationWithoutController(t *testing.T) {
	root, home := t.TempDir(), t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	testkit.ConfigureNativePaths(t, root, "codex")
	saveReviewOnlyConfiguration(t, root)
	if _, err := settings.EditConfiguration(root, home, "project", "仅评审", nil, func(c *settings.Configuration) error {
		c.Execution = map[string]settings.ExecutionChoice{"product-review": {Provider: "codex", Model: "worker-model", ReasoningEffort: "high"}}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	registry, target, generation, lease, token := testkit.Installation(t, root, "native-child-runtime", "sha256:package", "codex")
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
	const parent = "11111111-1111-4111-8111-111111111111"
	f, _, err := facade.Start(facade.StartOptions{Root: root, ArtifactRoot: root, VCSRunner: frozenGitRunner{}, Owner: facade.OwnerBinding{Session: parent}, Request: facade.StartRequest{RunID: "legacy-native-consumer", Provider: "codex", BaseSnapshot: frozenSnapshot, IntakeConfirmationReceipt: writerIntakeReceipt(t, root)}, Admission: &facade.Admission{RegistryPath: registry, Target: target, Root: root, Provider: "codex", PackageDigest: "sha256:package", InstalledTargetIdentity: "native-child-runtime", Generation: generation, Lease: lease, Token: token}})
	if err != nil {
		t.Fatal(err)
	}
	run, err := f.Drive()
	if err != nil {
		t.Fatal(err)
	}
	var material facade.WorkerMaterial
	for _, original := range run.WorkerMaterials {
		material = original
	}
	reserved, err := f.PrepareHostWorker(material, "", parent, nil)
	if err != nil || reserved.Operation != "start" {
		t.Fatal("legacy-style original reservation was not issued", err)
	}
	requestPath := filepath.Join(reserved.Directory, "native-request.json")
	before, err := os.ReadFile(requestPath)
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	starts := 0
	streams := IO{Context: ctx, owner: &facade.OwnerBinding{Session: parent}, nativeSource: &workflowNativeSource{Session: parent, Transport: "codex-code-mode"}, nativeChildAvailable: func(string) bool { return true }, nativeChild: func(context.Context, any) (json.RawMessage, error) { starts++; return nil, nil }}
	for range 2 {
		f, err = facade.Open(root, "legacy-native-consumer")
		if err != nil {
			t.Fatal(err)
		}
		view, err := consumeWorkflow(streams, f, root, "legacy-native-consumer")
		if err != nil || view.Boundary != "BLOCKED" || !strings.Contains(view.Blocked[material.ActionID], "HOST_DISPATCH_OUTCOME_UNKNOWN") || starts != 0 {
			t.Fatal("unverifiable original controller was treated as a running call or dispatched again", view.Boundary, view.Blocked, starts, err)
		}
		after, err := os.ReadFile(requestPath)
		if err != nil || string(after) != string(before) {
			t.Fatal("unknown legacy reservation was replaced", err)
		}
	}
}

func TestCodexConsumerProjectsUnclaimedWorkFromAnotherConversation(t *testing.T) {
	root, home := t.TempDir(), t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	testkit.ConfigureNativePaths(t, root, "codex")
	saveReviewOnlyConfiguration(t, root)
	if _, err := settings.EditConfiguration(root, home, "project", "仅评审", nil, func(c *settings.Configuration) error {
		c.Execution = map[string]settings.ExecutionChoice{"product-review": {Provider: "codex", Model: "worker-model", ReasoningEffort: "high"}}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	registry, target, generation, lease, token := testkit.Installation(t, root, "native-child-runtime", "sha256:package", "codex")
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
	const original = "11111111-1111-4111-8111-111111111111"
	f, _, err := facade.Start(facade.StartOptions{Root: root, ArtifactRoot: root, VCSRunner: frozenGitRunner{}, Owner: facade.OwnerBinding{Session: original}, Request: facade.StartRequest{RunID: "native-consumer", Provider: "codex", BaseSnapshot: frozenSnapshot, IntakeConfirmationReceipt: writerIntakeReceipt(t, root)}, Admission: &facade.Admission{RegistryPath: registry, Target: target, Root: root, Provider: "codex", PackageDigest: "sha256:package", InstalledTargetIdentity: "native-child-runtime", Generation: generation, Lease: lease, Token: token}})
	if err != nil {
		t.Fatal(err)
	}
	run, err := f.Drive()
	if err != nil {
		t.Fatal(err)
	}
	var material facade.WorkerMaterial
	for _, issued := range run.WorkerMaterials {
		material = issued
	}
	if material.Path == "" {
		t.Fatal("original work was not issued")
	}
	streams := replySessionCaller(t, run)
	projected, err := workflowWorkerForHost(f, material, protocol.HostActionIntent{}, streams)
	if err != nil || projected == nil || projected.Native["operation"] != "start" {
		t.Fatalf("current consumer could not project original work: err=%v", err)
	}
	ref, ok := projected.Native["reference"].(host.Invocation)
	if !ok || ref.Parent != streams.owner.Session || ref.Session != "" {
		t.Fatal("native dispatch did not use the actual current conversation")
	}
	var request struct {
		Controller host.Invocation `json:"controller"`
	}
	body, err := os.ReadFile(filepath.Join(projected.directory, "native-request.json"))
	if err != nil || json.Unmarshal(body, &request) != nil || request.Controller.Session != streams.owner.Session {
		t.Fatal("actual controller was not retained with its original request", err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 300*time.Millisecond)
	defer cancel()
	streams.Context = ctx
	streams.nativeChildAvailable = func(provider string) bool { return provider == host.Codex }
	starts := 0
	streams.nativeChild = func(context.Context, any) (json.RawMessage, error) {
		starts++
		return json.RawMessage(`{}`), nil
	}
	observed, err := consumeWorkflow(streams, f, root, "native-consumer")
	if starts != 0 || !errors.Is(err, context.DeadlineExceeded) || observed.Boundary != "INTERRUPTED" {
		t.Fatal("consumer did not wait on the existing native reservation", starts, observed.Boundary, err)
	}
}

func replySessionCaller(t *testing.T, run facade.Run) IO {
	t.Helper()
	const session = "01900000-0000-7000-8000-000000000099"
	const turn, item = "another-controller-turn", "another-controller-item"
	records := []map[string]any{
		{"type": "session_meta", "payload": map[string]any{"id": session, "source": "vscode"}},
		{"type": "event_msg", "payload": map[string]any{"type": "task_started", "turn_id": turn}},
		{"type": "turn_context", "payload": map[string]any{"turn_id": turn, "model": "controller-model", "effort": "high"}},
		{"type": "response_item", "payload": map[string]any{"type": "custom_tool_call", "id": item, "call_id": "another-controller-call", "name": "exec", "input": "continue the original pending control", "internal_chat_message_metadata_passthrough": map[string]string{"turn_id": turn}}},
	}
	var body strings.Builder
	for _, record := range records {
		body.Write(mustJSON(t, record))
		body.WriteByte('\n')
	}
	mustWriteCLI(t, filepath.Join(run.Settings.Values.Native["codexConfigRoot"], "sessions", "2026", "10", "25", "rollout-controller-"+session+".jsonl"), body.String())
	return IO{Context: context.Background(), Stdout: io.Discard, Stderr: io.Discard, owner: &facade.OwnerBinding{Session: session, Provider: host.Codex}, nativeSource: &workflowNativeSource{Session: session, Transport: "codex-code-mode"}, nativeTurn: turn, nativeMetadata: mustJSON(t, map[string]any{"itemId": item, "callId": "nested-another-controller-call", "x-codex-turn-metadata": map[string]string{"thread_id": session, "turn_id": turn}})}
}
