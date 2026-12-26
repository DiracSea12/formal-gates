package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"formal-gates/internal/installation"
	"formal-gates/internal/mcp"
	"io"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"formal-gates/internal/app"
	"formal-gates/internal/engine/review"
	"formal-gates/internal/engine/testkit"
	"formal-gates/internal/engine/workflow"
	"formal-gates/internal/harness"
	"formal-gates/internal/host"
	"formal-gates/internal/prompts"
	"formal-gates/internal/settings"
)

const feedbackParent = "01900000-0000-7000-8000-000000000007"

func startReviewCodeModeRun(t *testing.T, root string) *app.Application {
	t.Helper()
	return startReviewRunForHost(t, root, host.Codex)
}

func startReviewRunForHost(t *testing.T, root, provider string) *app.Application {
	t.Helper()
	return startReviewRunFrom(t, root, provider, testkit.WithVCSRunner(root, frozenGitRunner{}), frozenSnapshot)
}

// startReviewRunFrom starts the run from the base snapshot of the workspace.
func startReviewRunFrom(t *testing.T, root, provider, workspace, base string) *app.Application {
	t.Helper()
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	descriptor, err := host.Lookup(provider)
	if err != nil {
		t.Fatal(err)
	}
	testkit.ConfigureNativePaths(t, root, descriptor.InstallName)
	registry, target, generation, lease, token := testkit.Installation(t, root, "review-runtime", "sha256:package", descriptor.InstallName)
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
	f, _, err := testDependencies().Start(app.StartOptions{Root: workspace, ArtifactRoot: root, Owner: controllerBinding(root, provider, feedbackParent), Request: app.StartRequest{RunID: "review-consumer", Provider: provider, BaseSnapshot: base, IntakeConfirmationReceipt: writerIntakeReceipt(t, root)}, Admission: &app.Admission{RegistryPath: registry, Target: target, Root: root, Provider: provider, PackageDigest: "sha256:package", InstalledTargetIdentity: "review-runtime", Generation: generation, Lease: lease, Token: token}})
	if err != nil {
		t.Fatal(err)
	}
	return f
}

// The fixture writes actual protocol-shaped caller and output records. It does
// not stand in for the stock client's form UI or a user's reading decision.
func reviewCodeModeCaller(t *testing.T, run app.Run, outputs ...string) IO {
	t.Helper()
	const turn, item, call = "review-turn", "review-item", "review-call"
	var records []string
	record := func(kind string, value any) {
		body, err := json.Marshal(map[string]any{"type": kind, "payload": value})
		if err != nil {
			t.Fatal(err)
		}
		records = append(records, string(body))
	}
	record("session_meta", map[string]any{"id": feedbackParent, "source": "cli"})
	record("event_msg", map[string]any{"type": "task_started", "turn_id": turn})
	record("turn_context", map[string]any{"turn_id": turn, "model": "controller-model", "effort": "high", "approval_policy": "never", "permission_profile": map[string]string{"type": "disabled"}})
	record("response_item", map[string]any{"type": "custom_tool_call", "id": item, "call_id": call, "name": "exec", "input": "original fixed driver", "internal_chat_message_metadata_passthrough": map[string]string{"turn_id": turn}})
	for _, text := range outputs {
		record("response_item", map[string]any{"type": "custom_tool_call_output", "call_id": call, "output": []any{map[string]string{"type": "input_text", "text": text}}, "internal_chat_message_metadata_passthrough": map[string]string{"turn_id": turn}})
	}
	nativeRoot := run.Settings.Values.Native["codexConfigRoot"]
	if nativeRoot == "" {
		t.Fatal("review fixture has no frozen Codex root")
	}
	mustWriteCLI(t, filepath.Join(nativeRoot, "sessions", "2026", "10", "25", "rollout-feedback-"+feedbackParent+".jsonl"), strings.Join(records, "\n")+"\n")
	metadata, _ := json.Marshal(map[string]any{"itemId": item, "callId": "nested-mcp-call", "x-codex-turn-metadata": map[string]string{"thread_id": feedbackParent, "turn_id": turn}})
	return IO{Application: testDependencies(), Services: testExecutionServices(), Context: context.Background(), Stdout: io.Discard, Stderr: io.Discard, owner: &app.OwnerBinding{Session: feedbackParent, Provider: host.Codex}, nativeCall: &host.Call{Provider: host.Codex, Session: feedbackParent, Turn: turn}, nativeSource: &workflowNativeSource{Session: feedbackParent, Transport: "codex-code-mode"}, nativeMetadata: metadata, confirmationChannel: host.ConfirmationHostPermission}
}

// Completed AgentMessage items are the native conversation output contract.
func reviewConversationCaller(t *testing.T, run app.Run, messages ...string) IO {
	t.Helper()
	sources := workflowReviewFeedbackSources(run)
	return reviewSourceConversationCaller(t, run, sources, messages...)
}

func reviewRequirementConversationCaller(t *testing.T, candidate app.ControlCandidate, messages ...string) IO {
	t.Helper()
	sources := append(workflowReviewFeedbackSources(candidate.Run), workflowControlFeedbackSource(candidate, false))
	return reviewSourceConversationCaller(t, candidate.Run, sources, messages...)
}

func reviewSourceConversationCaller(t *testing.T, run app.Run, sources []map[string]string, messages ...string) IO {
	t.Helper()
	caller := reviewCodeModeCaller(t, run)
	path := filepath.Join(run.Settings.Values.Native["codexConfigRoot"], "sessions", "2026", "10", "25", "rollout-feedback-"+feedbackParent+".jsonl")
	body, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	lines := strings.Split(strings.TrimSuffix(string(body), "\n"), "\n")
	var records []string
	record := func(kind string, payload any) {
		encoded, err := json.Marshal(map[string]any{"type": kind, "payload": payload})
		if err != nil {
			t.Fatal(err)
		}
		records = append(records, string(encoded))
	}
	record("response_item", map[string]any{"type": "custom_tool_call", "id": "feedback-source-item", "call_id": "feedback-source-call", "name": "exec", "input": "original installed workflow driver", "internal_chat_message_metadata_passthrough": map[string]string{"turn_id": "review-turn"}})
	record("response_item", map[string]any{"type": "custom_tool_call_output", "call_id": "feedback-source-call", "output": []any{map[string]string{"type": "input_text", "text": string(mustJSON(t, map[string]any{"isError": false, "structuredContent": map[string]any{"boundary": workflowHostFeedback, "feedbackSources": sources}, "content": []any{map[string]string{"type": "text", "text": "Original current feedback"}}}))}}, "internal_chat_message_metadata_passthrough": map[string]string{"turn_id": "review-turn"}})
	for index, text := range messages {
		record("event_msg", map[string]any{"type": "item_completed", "thread_id": feedbackParent, "turn_id": "review-turn", "item": map[string]any{"type": "AgentMessage", "id": fmt.Sprintf("message-%d", index), "phase": "commentary", "content": []any{map[string]string{"type": "Text", "text": text + "\n"}}}})
	}
	call := lines[len(lines)-1]
	lines = append(append(lines[:len(lines)-1], records...), call)
	mustWriteCLI(t, path, strings.Join(lines, "\n")+"\n")
	return caller
}

// Transport fixtures explicitly declare and complete a concrete explanation;
// raw conversation fixtures do not acquire presentation evidence implicitly.
func reviewPresentedSourceCaller(t *testing.T, run app.Run, sources []map[string]string, messages ...string) IO {
	t.Helper()
	const problem = "The command documentation omits its cancellation example."
	const fix = "Add the missing command example and cancellation description."
	texts := append([]string(nil), messages...)
	_, reports := workflowReviewDecisionText(run)
	for _, report := range reports {
		if report.NeedsPresentation {
			texts = append(texts, report.text())
		}
	}
	if len(texts) == 0 {
		texts = []string{problem + "\n\n" + fix}
	} else {
		texts[0] += "\n\n" + problem + "\n\n" + fix
	}
	caller := reviewSourceConversationCaller(t, run, sources, texts...)
	caller.presentation.Fixes = slices.Repeat([]string{fix}, len(sources))
	return caller
}

func reviewPresentedCaller(t *testing.T, run app.Run, messages ...string) IO {
	t.Helper()
	return reviewPresentedSourceCaller(t, run, workflowReviewFeedbackSources(run), messages...)
}

func reviewPresentedRequirementCaller(t *testing.T, candidate app.ControlCandidate, messages ...string) IO {
	t.Helper()
	return reviewPresentedSourceCaller(t, candidate.Run, append(workflowReviewFeedbackSources(candidate.Run), workflowControlFeedbackSource(candidate, false)), messages...)
}

// reviewReplyRetryCaller preserves the native conversation across a reply and
// its next call. It appends no new opinion body: retries must use the original
// visible message and publication facts already in that same conversation.
func reviewReplyRetryCaller(t *testing.T, run app.Run, response string) IO {
	t.Helper()
	caller := replyRetryCaller(t, run)
	thread, err := host.FindCodexThread(run.Settings.Values.Native["codexConfigRoot"], feedbackParent)
	if err != nil {
		t.Fatal(err)
	}
	original, err := os.ReadFile(thread.Path)
	if err != nil {
		t.Fatal(err)
	}
	previous := thread.Turns[len(thread.Turns)-1]
	previousCall := previous.Tools[len(previous.Tools)-1]
	turn := fmt.Sprintf("review-retry-turn-%d", len(thread.Turns))
	item, call := "item-"+turn, "call-"+turn
	var appended []byte
	record := func(kind string, payload any) {
		appended = append(appended, mustJSON(t, map[string]any{"type": kind, "payload": payload})...)
		appended = append(appended, '\n')
	}
	if response != "" {
		record("response_item", map[string]any{
			"type": previousCall.Type + "_output", "call_id": previousCall.CallID,
			"output": []any{map[string]any{"type": "input_text", "text": response}},
			"internal_chat_message_metadata_passthrough": map[string]string{"turn_id": previous.ID},
		})
	}
	record("event_msg", map[string]any{"type": "task_complete", "turn_id": previous.ID})
	record("event_msg", map[string]any{"type": "task_started", "turn_id": turn})
	record("response_item", map[string]any{
		"type": "custom_tool_call", "id": item, "call_id": call, "name": "exec", "input": "original installed workflow driver",
		"internal_chat_message_metadata_passthrough": map[string]string{"turn_id": turn},
	})
	file, err := os.OpenFile(thread.Path, os.O_APPEND|os.O_WRONLY, 0600)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := file.Write(appended); err != nil {
		file.Close()
		t.Fatal(err)
	}
	if err := file.Close(); err != nil {
		t.Fatal(err)
	}
	after, err := os.ReadFile(thread.Path)
	if err != nil || !bytes.HasPrefix(after, original) {
		t.Fatal("retry did not preserve original native conversation", err)
	}
	caller.nativeMetadata = mustJSON(t, map[string]any{"itemId": item, "callId": call, "x-codex-turn-metadata": map[string]string{"thread_id": feedbackParent, "turn_id": turn}})
	return caller
}

func TestWorkflowReviewRequiresOriginalOutputBeforeNativeForm(t *testing.T) {
	if testkit.RunNativePackageTest(t) {
		return
	}
	root, f, _, verification := terminalReviewSourceFixture(t, false, false, startReviewCodeModeRun)
	_, run, err := f.SubmitControl(host.Call{}, verification, nil)
	if err != nil {
		t.Fatal(err)
	}
	streams := reviewConversationCaller(t, run)
	forms := 0
	streams.nativeForm = func(any) error {
		forms++
		return errors.New("form opened before original feedback output")
	}
	consumed, err := consumeWorkflow(streams, f, root, run.RunID)
	if err != nil || consumed.Boundary != workflowHostFeedback || forms != 0 {
		t.Fatalf("full feedback did not precede native form: boundary=%s forms=%d err=%v", consumed.Boundary, forms, err)
	}
	if workflowReviewConversationText(consumed.Run) != workflowReviewConversationText(run) {
		t.Fatal("feedback boundary changed original report")
	}
	after, err := f.Show()
	if err != nil || after.Revision != run.Revision || after.PendingAsks[0].RequestID != run.PendingAsks[0].RequestID {
		t.Fatal("unshown feedback changed original finding", err)
	}
}

func reviewControllerCaller(t *testing.T, root, runID string) (*app.Application, IO) {
	t.Helper()
	streams := testIO()
	streams.Application.NativeConfigRoot = harness.NativeConfigRoot
	f, err := streams.Application.Open(root, runID)
	if err != nil {
		t.Fatal(err)
	}
	call := codexControllerCall(t, f, feedbackParent)
	streams.Context = context.Background()
	streams.owner = &app.OwnerBinding{Session: call.Session, Provider: call.Provider}
	streams.nativeSource, streams.nativeCall = &call.Source, &call
	return f, streams
}

func TestWorkflowReviewPassContinuesWithoutReadConfirmation(t *testing.T) {
	if testkit.RunNativePackageTest(t) {
		return
	}
	root, f, _, verification := terminalReviewSourceFixture(t, true, false, startReviewCodeModeRun)
	_, run, err := f.SubmitControl(host.Call{}, verification, nil)
	if err != nil {
		t.Fatal(err)
	}
	f, streams := reviewControllerCaller(t, root, run.RunID)
	forms := 0
	streams.nativeForm = func(any) error {
		forms++
		return errors.New("unexpected read confirmation")
	}
	consumed, err := consumeWorkflow(streams, f, root, run.RunID)
	if err != nil || consumed.Boundary == workflowHostFeedback || forms != 0 || len(consumed.Operations) == 0 {
		t.Fatal("zero-finding PASS introduced a read or user-confirmation stop", consumed.Boundary, forms, err, consumed.Blocked)
	}
}

func TestWorkflowReviewAdvisoryReportContinuesWithoutConfirmation(t *testing.T) {
	if testkit.RunNativePackageTest(t) {
		return
	}
	findings := []review.Finding{{Severity: "P3", Message: "Use the full name in an optional example"}}
	root, f, _, verification := terminalReviewSource(t, false, false, startReviewCodeModeRun, findings)
	_, run, err := f.SubmitControl(host.Call{}, verification, nil)
	if err != nil {
		t.Fatal(err)
	}
	f, streams := reviewControllerCaller(t, root, run.RunID)
	streams.nativeForm = func(any) error { t.Fatal("advisory-only report opened a user form"); return nil }
	consumed, err := consumeWorkflow(streams, f, root, run.RunID)
	if err != nil || consumed.Boundary == workflowHostFeedback || len(consumed.Operations) == 0 {
		t.Fatal("advisory-only report interrupted progression", consumed.Boundary, err, consumed.Blocked)
	}
	if len(consumed.Run.ReviewCorrections) != 0 || len(consumed.Run.PendingAsks) != 0 || !strings.Contains(string(mustJSON(t, consumed.Run.Review)), findings[0].Message) {
		t.Fatal("the original advisory was lost or left work pending", consumed.Run.Review)
	}
}

func TestWorkflowReviewRechecksEachOriginalFindingAndRetainsUserChoices(t *testing.T) {
	if testkit.RunNativePackageTest(t) {
		return
	}
	findings := []review.Finding{{Severity: "P2", Message: "Document the first command", NormalPath: "documented invocation", ActualError: "missing command detail", DeferralImpact: "first command needs explanation", Locations: []string{"requirements.md"}}, {Severity: "P3", Message: "Document the second command", NormalPath: "documented invocation", ActualError: "missing command detail", DeferralImpact: "second command needs explanation", Locations: []string{"requirements.md"}}}
	root, f, _, verification := terminalReviewSource(t, false, false, startReviewCodeModeRun, findings)
	_, run, err := f.SubmitControl(host.Call{}, verification, nil)
	if err != nil {
		t.Fatal(err)
	}
	streams := reviewConversationCaller(t, run)
	forms := 0
	streams.nativeForm = func(value any) error {
		forms++
		form := value.(*mcp.Form)
		if len(form.RequestedSchema["properties"].(map[string]any)) != 1+len(findings) {
			t.Fatal("original findings were not grouped", form)
		}
		form.Action = "accept"
		form.Content = json.RawMessage(`{}`)
		return nil
	}
	for index, fix := range []string{"Describe the first command.", "Document the second example.", ""} {
		feedback, err := consumeWorkflow(streams, f, root, run.RunID)
		if err != nil || forms != 0 || len(feedback.Work) != 1 || feedback.Work[0].Kind != app.WorkShow {
			t.Fatal("缺少待补改法的意见或完整正文", feedback.Work, forms, err)
		}
		task := feedback.Work[0]
		if fix != "" {
			if !strings.Contains(task.Message, "reply.fix") || !strings.Contains(task.Text, findings[index].DeferralImpact) {
				t.Fatal("补改法前应先交出缺少改法的意见", task)
			}
		} else if text := task.Text; strings.Count(text, "Describe the first command.") != 1 || strings.Count(text, "Document the second example.") != 1 {
			t.Fatal("完整正文必须包含两条意见各自的改法", text)
		}
		streams.show = workflowReplyInput{Item: task.Item, Fix: fix}
	}
	consumed, err := consumeWorkflow(streams, f, root, run.RunID)
	if err != nil {
		t.Fatal(err)
	}
	if consumed.Boundary == workflowUserReplyBoundary || !settledAt(consumed.Run, run.Revision+1) || forms != 1 {
		t.Fatal("silent group acceptance must settle in one submission", consumed.Boundary, forms)
	}
	for _, finding := range consumed.Run.Review.Actions[0].Candidates[0].Findings {
		if finding.EffectiveDecision != "CONFIRM" || finding.DecisionReason != "" {
			t.Fatal("original decision changed", finding)
		}
	}
}

func TestWorkflowReviewOriginalMCPFormFollowsCompleteOutput(t *testing.T) {
	if testkit.RunNativePackageTest(t) {
		return
	}
	findings := []review.Finding{{Severity: "P2", Message: "Original terminal review suggestion", NormalPath: "documented command invocation", ActualError: "missing documentation detail", DeferralImpact: "The consequence remains in the original report", SuggestedChange: "Add the original command output to the documentation.", Locations: []string{"requirements.md"}}, {Severity: "P3", Message: "A second original suggestion", NormalPath: "another documented invocation", ActualError: "another missing detail", DeferralImpact: "The second consequence stays visible", SuggestedChange: "Describe cancellation in the second example.", Locations: []string{"requirements.md:2"}}}
	root, f, _, verification := terminalReviewSource(t, false, false, func(t *testing.T, root string) *app.Application {
		return startAdmittedEngineRunWithProviders(t, root, []string{"codex"})
	}, findings)
	_, run, err := f.SubmitControl(host.Call{}, verification, nil)
	if err != nil {
		t.Fatal(err)
	}
	caller := reviewConversationCaller(t, run)
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	input, client, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	output, server, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	defer input.Close()
	defer client.Close()
	defer output.Close()
	defer server.Close()
	var diagnostics bytes.Buffer
	admission, err := installation.ResolveEngineAdmission(root, "")
	if err != nil {
		t.Fatal(err)
	}
	done := make(chan int, 1)
	go func() {
		done <- Run("formal-gates", []string{"workflow", "serve", "--root", root, "--package-root", admission.Target}, IO{Application: testDependencies(), Services: testExecutionServices(), Context: ctx, Stdin: input, Stdout: server, Stderr: &diagnostics})
		server.Close()
	}()
	encoder, decoder := json.NewEncoder(client), json.NewDecoder(output)
	write := func(frame any) {
		t.Helper()
		t.Logf("isolated MCP client -> server %s", mustJSON(t, frame))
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
		t.Logf("isolated MCP server -> client %s", mustJSON(t, frame))
		return frame
	}
	write(map[string]any{"jsonrpc": "2.0", "id": "initialize", "method": "initialize", "params": map[string]any{"protocolVersion": "2025-11-25", "clientInfo": map[string]string{"name": "codex-mcp-client"}, "capabilities": map[string]any{"elicitation": map[string]any{"form": map[string]any{}}}}})
	read()
	var replyArgs map[string]string
	drive := func(id string) {
		args := map[string]any{"root": root, "source": map[string]string{"transport": "codex-code-mode"}}
		if replyArgs != nil {
			args["reply"] = replyArgs
		}
		write(map[string]any{"jsonrpc": "2.0", "id": id, "method": "tools/call", "params": map[string]any{"name": "drive", "arguments": args, "_meta": caller.nativeMetadata}})
	}
	drive("before-output")
	frame := read()
	if frame["id"] != "before-output" || frame["method"] != nil {
		t.Fatal("real MCP form preceded original output", frame)
	}
	result := frame["result"].(map[string]any)
	shown := showTask(t, replyText(t, result))
	if result["isError"] != false || !strings.Contains(shown.text, findings[0].SuggestedChange) || !strings.Contains(shown.text, findings[1].SuggestedChange) {
		t.Fatal("original MCP response lost complete feedback", shown)
	}
	drive("repeat-output")
	repeated := read()
	if repeated["id"] != "repeat-output" || showTask(t, replyText(t, repeated["result"].(map[string]any))) != shown {
		t.Fatal("正文未收悉时应原样再次交付", repeated)
	}
	replyArgs = map[string]string{"item": shown.item}
	drive("after-output")
	frame = read()
	if frame["method"] != "elicitation/create" || frame["id"] == nil {
		t.Fatal("shown original feedback did not reach native form", frame)
	}
	params := frame["params"].(map[string]any)
	schema := params["requestedSchema"].(map[string]any)
	fields := schema["properties"].(map[string]any)
	if params["mode"] != "form" || len(fields) != 3 || fields[workflowReviewGroupNote] == nil || strings.Contains(params["message"].(string), "missing documentation detail") || len(schema["required"].([]any)) != 0 {
		t.Fatal("original grouped semantic form changed", frame)
	}
	if entry := fields[workflowReviewField(0)].(map[string]any); entry["type"] != "boolean" || entry["default"] != true || !strings.HasPrefix(entry["title"].(string), "第1项：") {
		t.Fatal("each finding must be preselected under its number", fields)
	}
	statePath := filepath.Join(root, app.EngineNamespace, run.RunID, "state.json")
	before, err := os.ReadFile(statePath)
	if err != nil {
		t.Fatal(err)
	}
	var beforeDecision struct{ Revision uint64 }
	if err := json.Unmarshal(before, &beforeDecision); err != nil {
		t.Fatal(err)
	}
	ordered, err := reviewFindingsInReportOrder(run)
	if err != nil {
		t.Fatal(err)
	}
	originalFirstAsk := run.PendingAsks[ordered[0].ask].RequestID
	for _, attempt := range []string{"cancel-group", "invalid-content", "retry-group"} {
		if attempt != "cancel-group" {
			drive(attempt)
			frame = read()
			if frame["method"] != "elicitation/create" {
				t.Fatal("retry lost the original grouped form", frame)
			}
		}
		response := map[string]any{"action": "cancel"}
		if attempt == "invalid-content" {
			response = map[string]any{"action": "accept", "content": map[string]string{"adopt-000001": "unoffered"}}
		}
		if attempt == "retry-group" {
			response = map[string]any{"action": "accept", "content": map[string]bool{"adopt-000001": false, "adopt-000002": false}}
		}
		write(map[string]any{"jsonrpc": "2.0", "id": frame["id"], "result": response})
		frame = read()
		expectedCall := attempt
		if attempt == "cancel-group" {
			expectedCall = "after-output"
		}
		if frame["id"] != expectedCall {
			t.Fatal("response crossed original tool identity", frame)
		}
		if attempt != "retry-group" {
			after, err := os.ReadFile(statePath)
			if err != nil || !bytes.Equal(before, after) {
				t.Fatal("cancelled or incomplete group changed original state", attempt, frame, err)
			}
			result := frame["result"].(map[string]any)
			told := replyText(t, result)
			if attempt == "cancel-group" {
				replyArgs = reopenDecisionReply(t, told, "")
				if result["isError"] != false || !strings.Contains(told, "流程正在等待决定。") || len(replyWork(told)) != 1 {
					t.Fatal("closing a group without text must retain only its decision", told)
				}
				continue
			}
			replyArgs = nil
			if result["isError"] != false || !strings.Contains(told, "整组未提交") {
				t.Fatal("unaccepted group lost its response boundary", attempt, frame)
			}
			replies := recordedUserReplies(t, f)
			reply := replies[len(replies)-1]
			content := ""
			if response["content"] != nil {
				content = string(mustJSON(t, response["content"]))
			}
			if reply.Accepted || reply.EventID != "" || reply.RunID != run.RunID || reply.RequestID != originalFirstAsk || reply.Revision != beforeDecision.Revision || reply.Action != response["action"] || reply.Choice != "review-findings" || reply.Content != content {
				t.Fatal("unaccepted group changed its original reply", attempt, reply)
			}
			if attempt == "invalid-content" {
				drive("correct-choice")
				offer := read()
				retry := showTask(t, replyText(t, offer["result"].(map[string]any)))
				if retry.text != shown.text || reply.SubmissionError == "" {
					t.Fatal("错误回复未重问原题", reply, retry)
				}
				replyArgs = map[string]string{"item": retry.item}
			}
		} else if frame["result"].(map[string]any)["isError"] != false {
			t.Fatal("valid original group was not accepted", frame)
		}
	}
	current, err := f.Show()
	if err != nil {
		t.Fatal(err)
	}
	var decisionEvent string
	for _, ask := range run.PendingAsks {
		decision, err := recordedUserDecision(f, ask.RequestID)
		if err != nil || decision == nil || decision.EventID == "" || decision.Revision != beforeDecision.Revision+1 || decisionEvent != "" && decisionEvent != decision.EventID {
			t.Fatal("group did not accept the original decisions in one commit", decision, err)
		}
		decisionEvent = decision.EventID
	}
	for index, finding := range current.Review.Actions[0].Candidates[0].Findings {
		if finding.EffectiveDecision != "DISMISS" || finding.DecisionReason != "" || !reflect.DeepEqual(finding.Evidence, run.Review.Actions[0].Candidates[0].Findings[index].Evidence) {
			t.Fatal("original finding evidence or actual choice changed", finding)
		}
	}
	if quotedText(replyText(t, frame["result"].(map[string]any))) != "" {
		t.Fatal("settled group demanded repeated presentation", frame)
	}
	client.Close()
	if code := <-done; code != 0 {
		t.Fatal("MCP service failed", code, diagnostics.String())
	}
}

func TestWorkflowSignedNativeInterruptionPrecedesReviewAcrossReentry(t *testing.T) {
	if testkit.RunNativePackageTest(t) {
		return
	}
	root, f, _, verification := terminalReviewSourceFixture(t, true, false, startReviewCodeModeRun)
	_, run, err := f.SubmitControl(host.Call{}, verification, nil)
	if err != nil {
		t.Fatal(err)
	}
	f, streams := reviewControllerCaller(t, root, run.RunID)
	first, err := consumeWorkflow(streams, f, root, run.RunID)
	if err != nil {
		t.Fatal(err)
	}
	issued := nativeConsumerOperation(t, first)
	const child, turn = "01900000-0000-7000-8000-000000000008", "native-turn"
	reference := nativeConsumerSource(t, issued, child, turn)
	nativeConsumerObserve(t, streams, root, issued, nativeConsumerFact(t, issued, reference, workflow.ExecutionRunning, ""))
	request, err := f.PrepareControl(app.ControlInput{Request: workflow.ControlAbort})
	if err != nil {
		t.Fatal(err)
	}
	request.Event.Request.Adoption = nil
	_, run, err = submitCLIControlWithHost(t, f, request)
	if err != nil {
		t.Fatal(err)
	}
	position := 0
	for index, ask := range run.PendingAsks {
		if ask.Control == workflow.ControlAbort {
			position = index + 1
		}
	}
	decision, err := f.PrepareControl(app.ControlInput{Ask: position, Choice: "abort", Reason: "User stops the original native responsibility"})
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
	var signed workflow.HostActionIntent
	for _, intent := range run.AdapterIntents {
		if intent.Terminate != nil && intent.Terminate.Execution == issued.Ref {
			signed = intent
		}
	}
	if signed.ActionID == "" || workflowReviewConversationText(run) == "" {
		t.Fatal("original signed interruption and review were not both present")
	}
	questions := 0
	streams.nativeForm = func(any) error {
		questions++
		return errors.New("old question preceded signed interruption")
	}
	var stopDelivery uint64
	for entry := range 2 {
		reopened, err := streams.Application.Open(root, run.RunID)
		if err != nil {
			t.Fatal(err)
		}
		result, err := consumeWorkflow(streams, reopened, root, run.RunID)
		if err != nil {
			t.Fatal(err)
		}
		observe := originalOperation(t, result.Operations, workflow.ExecutionObserve)
		if entry == 0 {
			stop := originalOperation(t, result.Operations, workflow.ExecutionStop)
			if len(result.Operations) != 2 || stop.StopDelivery == 0 {
				t.Fatal("expected one observation and one signed stop delivery", result.Operations)
			}
			stopDelivery = stop.StopDelivery
		} else if len(result.Operations) != 1 || observe.StopDelivery != stopDelivery {
			t.Fatal("reconnection must only observe the original unacknowledged stop", stopDelivery, result.Operations)
		}
		for _, operation := range result.Operations {
			if operation.Ref != issued.Ref || operation.RequestDigest != issued.RequestDigest || operation.ControlRequestID != signed.ActionID || operation.Reference.Provider != host.Codex {
				t.Fatal("feedback replaced original interruption", operation.Ref, operation.ControlRequestID)
			}
			var handle host.Invocation
			if json.Unmarshal(operation.Reference.Payload, &handle) != nil || handle.Session != child || handle.AgentPath != reference.AgentPath {
				t.Fatal("interruption lost original native child")
			}
		}
		if questions != 0 || len(result.HostConfirmations) != 0 {
			t.Fatal("feedback hid original interruption", entry+1, questions, result.Boundary, result.Blocked)
		}
	}
	nativeConsumerRecord(t, reference.Transcript, map[string]any{"type": "event_msg", "payload": map[string]string{"type": "turn_aborted", "turn_id": turn, "reason": "interrupted"}})
	result := nativeConsumerObserve(t, streams, root, issued, nativeConsumerFact(t, issued, reference, workflow.ExecutionEnded, workflow.ExecutionInterrupted))
	if status := currentRun(t, f).Status; status != "ABORTED" || len(result.FeedbackDeliveries) != 0 || questions != 0 || len(result.Operations) != 0 {
		t.Fatal("terminal child repeated action, question or report", status, questions, result.text)
	}

}

func TestTechnicalReviewPresentsAdmittedFindingsOnceAcrossVerificationAndRecovery(t *testing.T) {
	if testkit.RunNativePackageTest(t) {
		return
	}
	nativeReviewHome(t)
	findings := []review.Finding{{Severity: "P2", Category: "implementation-detail", Message: "Explain how to resume the original command", NormalPath: "documented resume entry", ActualError: "the command lacks its continuation option", DeferralImpact: "a user needs the missing option", Locations: []string{"requirements.md"}}, {Severity: "P3", Category: "implementation-detail", Message: "Explain how to inspect the current run", NormalPath: "documented inspection entry", ActualError: "the inspection command lacks the run selector", DeferralImpact: "a user must locate the current run", Locations: []string{"requirements.md"}}}
	root, f, pending, verification := terminalReviewSource(t, false, false, func(t *testing.T, root string) *app.Application {
		saveReviewOnlyConfiguration(t, root)
		home, err := os.UserHomeDir()
		if err != nil {
			t.Fatal(err)
		}
		_, err = settings.EditConfiguration(root, home, "project", "仅评审", nil, func(configuration *settings.Configuration) error {
			configuration.FlowSelection = &settings.FlowSelection{Disabled: []string{"product-review", "development", "qa", "gate", "repair"}}
			return nil
		})
		if err != nil {
			t.Fatal(err)
		}
		return startReviewCodeModeRun(t, root)
	}, findings, review.StartReadiness)
	streams := reviewConversationCaller(t, pending)
	if changed, err := confirmPendingWorkflowDecisions(streams, f, pending); err != nil || changed {
		t.Fatal("unverified technical findings requested a chat presentation before admission", err)
	}
	_, run, err := f.SubmitControl(host.Call{}, verification, nil)
	if err != nil {
		t.Fatal(err)
	}
	for _, candidate := range run.Review.Actions[1].Candidates {
		for _, finding := range candidate.Findings {
			if !strings.Contains(workflowReviewConversationText(run), finding.Evidence.ActualError) || finding.Verification == nil || !strings.Contains(workflowReviewConversationText(run), finding.Verification.Reason) {
				t.Fatal("admitted feedback lost the problem or operator conclusion", finding)
			}
		}
	}
	streams = reviewPresentedCaller(t, run, workflowReviewConversationText(run))
	forms := 0
	streams.nativeForm = func(value any) error {
		forms++
		form := value.(*mcp.Form)
		if len(form.RequestedSchema["properties"].(map[string]any)) != 1+len(findings) {
			t.Fatal("technical opinions were not grouped", form)
		}
		form.Action = "cancel"
		return nil
	}
	displayed := displayReviewFixture(t, &streams, f, run)
	for _, finding := range findings {
		if strings.Count(displayed, finding.ActualError) != 1 {
			t.Fatal("protected confirmation did not present each original issue once", displayed)
		}
	}
	changed, err := confirmPendingWorkflowDecisions(streams, f, run)
	if changed || err == nil || forms != 1 {
		t.Fatal("cancelled technical group was partially accepted", changed, forms, err)
	}
	accepted, err := f.Show()
	if err != nil || accepted.Revision != run.Revision || len(accepted.PendingAsks) != 2 {
		t.Fatal("cancellation lost original pending findings", err)
	}
	reopened, err := testDependencies().Open(root, run.RunID)
	if err != nil {
		t.Fatal(err)
	}
	streams.nativeForm = func(value any) error {
		forms++
		form := value.(*mcp.Form)
		form.Action = "accept"
		form.Content = json.RawMessage(`{}`)
		return nil
	}
	if changed, err := confirmPendingWorkflowDecisions(streams, reopened, accepted); changed || err != nil || forms != 1 {
		t.Fatal("recovery reopened a closed technical group", changed, forms, err)
	}
	work, err := workflowRunWork(streams, reopened, accepted)
	if err != nil || len(work) != 1 {
		t.Fatal("missing original group", work, err)
	}
	if err := reopenWorkflowDecision(&streams, reopened, work[0].Item); err != nil {
		t.Fatal(err)
	}
	changed, err = confirmPendingWorkflowDecisions(streams, reopened, accepted)
	if !changed || err != nil || forms != 2 {
		t.Fatal("recovery did not resume the original group", changed, forms, err)
	}
	current, err := reopened.Show()
	if err != nil || !settledAt(current, run.Revision+1) {
		t.Fatal("recovery did not accept exactly the complete original group", err)
	}
	original := run.Review.Actions[1].Candidates[0]
	final := current.Review.Actions[1].Candidates[0]
	if final.DispatchID != original.DispatchID || final.ResultDigest != original.ResultDigest || final.RequirementRevision != original.RequirementRevision || len(final.Findings) != len(findings) {
		t.Fatal("original technical report identity changed")
	}
	for index, finding := range final.Findings {
		expected := "CONFIRM"
		if finding.Digest != original.Findings[index].Digest || !reflect.DeepEqual(finding.Evidence, original.Findings[index].Evidence) || finding.EffectiveDecision != expected {
			t.Fatal("original finding order, evidence or decision changed", index, finding)
		}
	}
	if workflowReviewConversationText(current) != "" {
		t.Fatal("settled technical history was requested as new feedback")
	}
	t.Logf("Original technical source preserved: dispatch=%s revision=%s; forms=%d; decisions=%s/%s; no repeated display", final.DispatchID, final.RequirementRevision, forms, final.Findings[0].EffectiveDecision, final.Findings[1].EffectiveDecision)
}

// workflowReviewFeedbackSources lists the sources of every review report in run.
func workflowReviewFeedbackSources(run app.Run) []map[string]string {
	_, reports := workflowReviewDecisionText(run)
	var sources []map[string]string
	for _, report := range reports {
		sources = append(sources, report.source)
	}
	return sources
}
