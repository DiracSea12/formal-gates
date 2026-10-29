package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"testing"
	"time"

	"formal-gates/internal/engine/facade"
	"formal-gates/internal/engine/testkit"
	"formal-gates/internal/harness"
	"formal-gates/internal/host"
	"formal-gates/internal/prompts"
)

// The MCP peer routes the original feedback and cancels its native form.
func TestReviewNativeFeedbackContinuesWithoutOutputReceipt(t *testing.T) {
	home := t.TempDir()
	for _, key := range []string{"HOME", "USERPROFILE", "CLAUDE_CONFIG_DIR"} {
		t.Setenv(key, home)
	}
	if err := os.MkdirAll(filepath.Join(home, ".config", "formal-gates"), 0700); err != nil {
		t.Fatal(err)
	}
	const parent = "01900000-0000-7000-8000-000000000031"
	const callID = "toolu_original_sdk_feedback_drive"
	parentPath := filepath.Join(home, "projects", "original-workspace", parent+".jsonl")
	root, f, _, verification := terminalReviewSourceFixture(t, false, true, func(t *testing.T, root string) *facade.Facade {
		t.Helper()
		testkit.ConfigureNativePaths(t, root, "claude", "codex")
		identity, err := json.Marshal(map[string]any{"type": "user", "uuid": "original-controller-input", "sessionId": parent, "cwd": root, "message": map[string]any{"content": "Original controlling conversation input"}})
		if err != nil {
			t.Fatal(err)
		}
		mustWriteCLI(t, parentPath, string(identity)+"\n")
		registry, target, generation, lease, token := testkit.Installation(t, root, "review-native-output", "sha256:package", "claude")
		catalog, err := prompts.LoadPromptCatalog(filepath.Join("..", ".."))
		if err != nil {
			t.Fatal(err)
		}
		mustWriteCLI(t, filepath.Join(target, "prompts", "reviewer-base.md"), catalog.Base)
		for _, prompt := range catalog.Actions {
			mustWriteCLI(t, filepath.Join(target, "prompts", "actions", prompt.ID+".md"), prompt.Content)
		}
		for _, gate := range catalog.Gates {
			mustWriteCLI(t, filepath.Join(target, "gates", gate.ID+".md"), gate.Content)
		}
		f, _, err := facade.Start(facade.StartOptions{Root: root, ArtifactRoot: root, VCSRunner: frozenGitRunner{}, Owner: facade.OwnerBinding{Session: parent, Transcript: parentPath, Provider: host.Claude}, Request: facade.StartRequest{RunID: "review-consumer", Provider: "claude", BaseSnapshot: frozenSnapshot, IntakeConfirmationReceipt: writerIntakeReceipt(t, root)}, Admission: &facade.Admission{RegistryPath: registry, Target: target, Root: root, Provider: "claude", PackageDigest: "sha256:package", InstalledTargetIdentity: "review-native-output", Generation: generation, Lease: lease, Token: token}})
		if err != nil {
			t.Fatal(err)
		}
		return f
	})
	_, original, err := f.SubmitControl(verification)
	if err != nil {
		t.Fatal(err)
	}
	full := workflowReviewFeedback(original.Review)
	if full == "" || len(original.PendingAsks) != 1 {
		t.Fatal("fixture did not produce the original review finding")
	}
	source := map[string]any{"session": parent}
	diskBody, err := os.ReadFile(parentPath)
	if err != nil {
		t.Fatal(err)
	}
	encodedFull, err := json.Marshal(full)
	if err != nil {
		t.Fatal(err)
	}
	if bytes.Contains(diskBody, encodedFull) || bytes.Contains(diskBody, []byte(full)) {
		t.Fatal("fixture must not treat transcript text as permission to open the form")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	serverInput, hostOutput, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	hostInput, serverOutput, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	defer serverInput.Close()
	defer hostOutput.Close()
	defer hostInput.Close()
	defer serverOutput.Close()
	var diagnostics bytes.Buffer
	serverDone := make(chan int, 1)
	go func() {
		serverDone <- harness.ServeToolsWithContext(ctx, serverInput, serverOutput, &diagnostics, confirmationTools(), func(callCtx context.Context, name string, raw json.RawMessage, confirm func(any) error, metadata json.RawMessage) (any, error) {
			if name != "drive" {
				return nil, fmt.Errorf("unexpected original method %s", name)
			}
			var nativeMeta map[string]any
			if err := json.Unmarshal(metadata, &nativeMeta); err != nil || nativeMeta["claudecode/toolUseId"] != callID {
				return nil, fmt.Errorf("original SDK call identity was not preserved: %s", metadata)
			}
			body, nativeSource, owner, err := awaitWorkflowClaudeSource(callCtx, name, raw, metadata)
			if err != nil {
				return nil, err
			}
			var input struct {
				Root         string                 `json:"root"`
				Run          int                    `json:"run"`
				Presentation []workflowPresentation `json:"presentation"`
			}
			if err := harness.StrictDecode(body, &input); err != nil || input.Root != root || input.Run != 1 || owner.Session != parent || owner.Provider != host.Claude {
				return nil, fmt.Errorf("original root/controller identity changed: %s", body)
			}
			streams := IO{Context: callCtx, Stdout: &bytes.Buffer{}, Stderr: &bytes.Buffer{}, owner: owner, nativeSource: nativeSource, nativeMetadata: metadata, nativeForm: confirm, presentation: input.Presentation, nativeConfirmation: func(ctx context.Context) func(any) error { return harness.ConfirmationWithContext(ctx, confirm) }}
			consumed, err := consumeWorkflow(streams, f, root, original.RunID)
			return workflowToolPresentation(map[string]any{"boundary": consumed.Boundary, "blocked": consumed.Blocked, "run": workflowRunView(consumed.Run), "feedback": consumed.Feedback, "feedbackSources": consumed.FeedbackSources}), err
		}, nil, nil)
		serverOutput.Close()
	}()
	encoder, decoder := json.NewEncoder(hostOutput), json.NewDecoder(hostInput)
	write := func(frame any) {
		t.Helper()
		t.Logf("host -> server %s", mustJSON(t, frame))
		if err := encoder.Encode(frame); err != nil {
			t.Fatal(err)
		}
	}
	read := func() map[string]any {
		t.Helper()
		var frame map[string]any
		if err := decoder.Decode(&frame); err != nil {
			t.Fatal(err)
		}
		t.Logf("server -> host %s", mustJSON(t, frame))
		return frame
	}
	write(map[string]any{"jsonrpc": "2.0", "id": 1, "method": "initialize", "params": map[string]any{"protocolVersion": "2025-11-25", "capabilities": map[string]any{"elicitation": map[string]any{"form": map[string]any{}}}}})
	read()
	write(map[string]any{"jsonrpc": "2.0", "id": 2, "method": "tools/call", "params": map[string]any{"name": "drive", "arguments": map[string]any{"root": root, "run": 1, "source": source}, "_meta": map[string]any{"claudecode/toolUseId": callID}}})
	frame := read()
	first, ok := frame["result"].(map[string]any)
	if !ok {
		t.Fatal("feedback did not precede the original finding form", frame)
	}
	view, ok := first["structuredContent"].(map[string]any)
	if !ok || view["boundary"] != "REVIEW_FEEDBACK" || view["feedback"] != full {
		t.Fatal("original finding was not returned as feedback", frame)
	}
	var presentation []map[string]any
	for _, item := range view["feedbackSources"].([]any) {
		presentation = append(presentation, map[string]any{"source": item})
	}
	write(map[string]any{"jsonrpc": "2.0", "id": 3, "method": "tools/call", "params": map[string]any{"name": "drive", "arguments": map[string]any{"root": root, "run": 1, "source": source, "presentation": presentation}, "_meta": map[string]any{"claudecode/toolUseId": callID}}})
	frame = read()
	forms := 0
	if frame["method"] == "elicitation/create" {
		forms++
		params := frame["params"].(map[string]any)
		if params["mode"] != "form" {
			t.Error("original finding was not a native form", params)
		}
		write(map[string]any{"jsonrpc": "2.0", "id": frame["id"], "result": map[string]any{"action": "cancel"}})
		frame = read()
	}
	if forms != 1 {
		t.Error("the original feedback route did not reach its native finding form")
	}
	if frame["id"] != float64(3) {
		t.Error("original tool response identity changed", frame)
	}
	hostOutput.Close()
	if code := <-serverDone; code != 0 || diagnostics.Len() != 0 {
		t.Error("original native MCP server failed", code, diagnostics.String())
	}
	current, err := f.Show()
	if err != nil || current.Revision != original.Revision || !reflect.DeepEqual(current.PendingAsks, original.PendingAsks) || !reflect.DeepEqual(current.Review, original.Review) {
		t.Error("cancelled original form changed Ask, revision or reviewer evidence", err)
	}
	paths, err := facade.OriginalPayloadPaths(workflowPayloadDirectory(root, original.RunID, "native-replies"))
	if err != nil || len(paths) != 1 {
		t.Fatal("original Claude form cancellation has no response evidence", paths, err)
	}
	var evidence workflowNativeReplyEvidence
	if err := readJSONFileInto(paths[0], &evidence); err != nil || evidence.Provider != host.Claude || evidence.Session != parent || evidence.CallID != callID || evidence.RequestID != original.PendingAsks[0].RequestID || evidence.Action != "cancel" || evidence.Choice != "" {
		t.Fatal("Claude response evidence changed the original form or caller", evidence, err)
	}
	codexRoot := filepath.Join(home, ".codex")
	t.Setenv("CODEX_HOME", codexRoot)
	var callerRun facade.Run
	if err := json.Unmarshal(mustJSON(t, current), &callerRun); err != nil {
		t.Fatal(err)
	}
	callerRun.Settings.Values.Native["codexConfigRoot"] = codexRoot
	caller := replySessionCaller(t, callerRun)
	caller.nativeForm = func(any) error {
		t.Fatal("cross-host recovery opened the original Claude form again")
		return nil
	}
	before := snapshotEngineRunTree(t, root, current.RunID)
	consumed, err := consumeWorkflow(caller, f, root, current.RunID)
	reply := consumed.UserReply
	if err != nil || consumed.Boundary != "USER_REPLY" || reply == nil || reply.Delivery != "unknown" || reply.Accepted || reply.Action != "cancel" || reply.CallID != callID || reply.RequestID != evidence.RequestID || !reflect.DeepEqual(before, snapshotEngineRunTree(t, root, current.RunID)) {
		t.Fatal("cross-host recovery did not retain the original cancellation with unknown delivery", reply, err)
	}
	result := map[string]any{"isError": false, "structuredContent": map[string]any{"boundary": consumed.Boundary, "userReply": reply}}
	caller = continueReplySession(t, callerRun, caller, result)
	caller.userReply = &workflowUserReply{}
	recovered, err := recoverWorkflowUserReply(caller, f, root, evidence.RequestID)
	if err != nil || recovered || caller.userReply.RunID != "" {
		t.Fatal("the original Claude cancellation repeated after delivery to the current session", recovered, caller.userReply, err)
	}
}
