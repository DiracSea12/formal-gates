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
	"strings"
	"testing"
	"time"

	"formal-gates/internal/engine/facade"
	"formal-gates/internal/engine/protocol"
	"formal-gates/internal/engine/review"
	"formal-gates/internal/engine/testkit"
	"formal-gates/internal/harness"
	"formal-gates/internal/host"
	"formal-gates/internal/prompts"
	"formal-gates/internal/settings"
	"formal-gates/internal/validate"
)

const feedbackParent = "01900000-0000-7000-8000-000000000007"

func startReviewCodeModeRun(t *testing.T, root string) *facade.Facade {
	t.Helper()
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	testkit.ConfigureNativePaths(t, root, "codex")
	registry, target, generation, lease, token := testkit.Installation(t, root, "review-runtime", "sha256:package", "codex")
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
	f, _, err := facade.Start(facade.StartOptions{Root: root, ArtifactRoot: root, VCSRunner: frozenGitRunner{}, Owner: facade.OwnerBinding{Session: feedbackParent}, Request: facade.StartRequest{RunID: "review-consumer", Provider: "codex", BaseSnapshot: frozenSnapshot, IntakeConfirmationReceipt: writerIntakeReceipt(t, root)}, Admission: &facade.Admission{RegistryPath: registry, Target: target, Root: root, Provider: "codex", PackageDigest: "sha256:package", InstalledTargetIdentity: "review-runtime", Generation: generation, Lease: lease, Token: token}})
	if err != nil {
		t.Fatal(err)
	}
	return f
}

// The fixture writes actual protocol-shaped caller and output records. It does
// not stand in for the stock client's form UI or a user's reading decision.
func reviewCodeModeCaller(t *testing.T, run facade.Run, outputs ...string) IO {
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
	record("turn_context", map[string]any{"turn_id": turn, "model": "controller-model", "effort": "high"})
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
	return IO{Context: context.Background(), Stdout: io.Discard, Stderr: io.Discard, owner: &facade.OwnerBinding{Session: feedbackParent, Provider: host.Codex}, nativeSource: &workflowNativeSource{Session: feedbackParent, Transport: "codex-code-mode"}, nativeMetadata: metadata, nativeTurn: turn, confirmationChannel: host.ConfirmationHostPermission}
}

// Completed AgentMessage items are the native conversation output contract.
func reviewConversationCaller(t *testing.T, run facade.Run, messages ...string) IO {
	t.Helper()
	sources := workflowReviewFeedbackSources(run)
	return reviewSourceConversationCaller(t, run, sources, messages...)
}

func reviewRequirementConversationCaller(t *testing.T, candidate facade.ControlCandidate, messages ...string) IO {
	t.Helper()
	sources := append(workflowReviewFeedbackSources(candidate.Run), workflowControlFeedbackSource(candidate, false))
	return reviewSourceConversationCaller(t, candidate.Run, sources, messages...)
}

func reviewSourceConversationCaller(t *testing.T, run facade.Run, sources []map[string]string, messages ...string) IO {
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
	record("response_item", map[string]any{"type": "custom_tool_call_output", "call_id": "feedback-source-call", "output": []any{map[string]string{"type": "input_text", "text": string(mustJSON(t, map[string]any{"isError": false, "structuredContent": map[string]any{"boundary": "HOST_FEEDBACK", "feedbackSources": sources}, "content": []any{map[string]string{"type": "text", "text": "Original current feedback"}}}))}}, "internal_chat_message_metadata_passthrough": map[string]string{"turn_id": "review-turn"}})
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
func reviewPresentedSourceCaller(t *testing.T, run facade.Run, sources []map[string]string, messages ...string) IO {
	t.Helper()
	const problem = "The command documentation omits its cancellation example."
	const fix = "Add the missing command example and cancellation description."
	texts := append([]string(nil), messages...)
	if len(texts) == 0 {
		texts = []string{problem + "\n\n" + fix}
	} else {
		texts[0] += "\n\n" + problem + "\n\n" + fix
	}
	caller := reviewSourceConversationCaller(t, run, sources, texts...)
	for _, source := range sources {
		caller.presentation = append(caller.presentation, workflowPresentation{Source: source, Problem: problem, Fix: fix})
	}
	return caller
}

func reviewPresentedCaller(t *testing.T, run facade.Run, messages ...string) IO {
	t.Helper()
	return reviewPresentedSourceCaller(t, run, workflowReviewFeedbackSources(run), messages...)
}

func reviewPresentedRequirementCaller(t *testing.T, candidate facade.ControlCandidate, messages ...string) IO {
	t.Helper()
	return reviewPresentedSourceCaller(t, candidate.Run, append(workflowReviewFeedbackSources(candidate.Run), workflowControlFeedbackSource(candidate, false)), messages...)
}

func TestWorkflowReviewRequiresOriginalOutputBeforeNativeForm(t *testing.T) {
	if testkit.RunNativePackageTest(t) {
		return
	}
	root, f, _, verification := terminalReviewSourceFixture(t, false, false, startReviewCodeModeRun)
	_, run, err := f.SubmitControl(verification, nil)
	if err != nil {
		t.Fatal(err)
	}
	streams := reviewConversationCaller(t, run)
	forms := 0
	streams.nativeForm = func(any) error { forms++; return errors.New("form opened before original feedback output") }
	consumed, err := consumeWorkflow(streams, f, root, run.RunID)
	if err != nil || consumed.Boundary != "REVIEW_FEEDBACK" || forms != 0 {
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

func TestWorkflowReviewRoutingDoesNotDependOnCallerTranscript(t *testing.T) {
	if testkit.RunNativePackageTest(t) {
		return
	}
	_, f, _, verification := terminalReviewSourceFixture(t, false, false, startReviewCodeModeRun)
	_, run, err := f.SubmitControl(verification, nil)
	if err != nil {
		t.Fatal(err)
	}
	feedback := workflowReviewConversationText(run)
	for _, outputs := range [][]string{{feedback, "another child's feedback", "driver completed"}, {"unrelated", feedback}} {
		streams := reviewPresentedCaller(t, run, outputs...)
		if err := requireWorkflowReviewFeedback(streams, run); err != nil {
			t.Fatal("later output hid an original complete display", err)
		}
	}
	for _, text := range []string{"", " \n "} {
		streams := reviewConversationCaller(t, run, text)
		var pending *workflowReviewFeedbackRequired
		if err := requireWorkflowReviewFeedback(streams, run); !errors.As(err, &pending) {
			t.Fatal("empty completed message established feedback", err)
		}
	}
	streams := reviewPresentedCaller(t, run, feedback)
	for _, metadata := range []json.RawMessage{nil, json.RawMessage(`{"itemId":"another-item","callId":"nested","x-codex-turn-metadata":{"thread_id":"` + feedbackParent + `","turn_id":"review-turn"}}`), json.RawMessage(`{"itemId":"review-item","callId":"nested","x-codex-turn-metadata":{"thread_id":"` + feedbackParent + `","turn_id":"other-turn"}}`)} {
		streams.nativeMetadata = metadata
		if err := requireWorkflowReviewFeedback(streams, run); err != nil {
			t.Fatal("display routing incorrectly depended on host metadata", err)
		}
	}
	streams = reviewConversationCaller(t, run)
	path := filepath.Join(run.Settings.Values.Native["codexConfigRoot"], "sessions", "2026", "10", "25", "rollout-feedback-"+feedbackParent+".jsonl")
	body, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	originalInput, _ := json.Marshal("original fixed driver")
	inputFeedback, _ := json.Marshal(feedback)
	body = []byte(strings.Replace(string(body), string(originalInput), string(inputFeedback), 1))
	mustWriteCLI(t, path, string(body))
	var pending *workflowReviewFeedbackRequired
	if err := requireWorkflowReviewFeedback(streams, run); !errors.As(err, &pending) {
		t.Fatal("input source text became original output")
	}
}

func TestWorkflowReviewPassContinuesWithoutReadConfirmation(t *testing.T) {
	if testkit.RunNativePackageTest(t) {
		return
	}
	root, f, _, verification := terminalReviewSourceFixture(t, true, false, startReviewCodeModeRun)
	_, run, err := f.SubmitControl(verification, nil)
	if err != nil {
		t.Fatal(err)
	}
	streams := reviewConversationCaller(t, run)
	forms := 0
	streams.nativeForm = func(any) error { forms++; return errors.New("unexpected read confirmation") }
	consumed, err := consumeWorkflow(streams, f, root, run.RunID)
	if err != nil || consumed.Boundary == "REVIEW_FEEDBACK" || forms != 0 || len(consumed.HostWorkers) == 0 {
		t.Fatal("zero-finding PASS introduced a read or user-confirmation stop", consumed.Boundary, forms, err, consumed.Blocked)
	}
}

func TestWorkflowReviewRechecksEachOriginalFindingAndRetainsUserChoices(t *testing.T) {
	if testkit.RunNativePackageTest(t) {
		return
	}
	findings := []review.Finding{{Severity: "P3", Message: "Document the first command", NormalPath: "documented invocation", ActualError: "missing command detail", DeferralImpact: "first command needs explanation", Locations: []string{"requirements.md"}}, {Severity: "P3", Message: "Document the second command", NormalPath: "documented invocation", ActualError: "missing command detail", DeferralImpact: "second command needs explanation", Locations: []string{"requirements.md"}}}
	root, f, _, verification := terminalReviewSource(t, false, false, startReviewCodeModeRun, findings)
	_, run, err := f.SubmitControl(verification, nil)
	if err != nil {
		t.Fatal(err)
	}
	streams := reviewPresentedCaller(t, run, workflowReviewConversationText(run))
	forms := 0
	decided := map[string]string{}
	streams.nativeForm = func(value any) error {
		forms++
		current, err := f.Show()
		if err != nil {
			t.Fatal(err)
		}
		_, finding, err := pendingReviewFinding(current)
		if err != nil {
			t.Fatal(err)
		}
		form := value.(*harness.Form)
		if form.Message != workflowReviewFindingPrompt(current, finding) || decided[finding.ID] != "" {
			t.Fatal("form lost current original finding", form.Message)
		}
		reason := "Accept current original finding"
		if forms == 1 {
			form.Content = json.RawMessage(`{"choice":"CONFIRM"}`)
			reason = facade.AcceptedReviewWithoutComment
		} else {
			form.Content = mustJSON(t, map[string]string{"choice": "CONFIRM", "reason": reason})
		}
		decided[finding.ID] = reason
		return nil
	}
	var consumed workflowConsumption
	for range findings {
		consumed, err = consumeWorkflow(streams, f, root, run.RunID)
		if err != nil || consumed.Boundary != "USER_REPLY" || consumed.UserReply == nil || !consumed.UserReply.Accepted || consumed.Run.Revision != run.Revision+uint64(forms) {
			t.Fatal("current finding reply did not return before the next decision", consumed.Boundary, forms, err)
		}
		next := replyRetryCaller(t, consumed.Run, map[string]any{"structuredContent": map[string]any{"boundary": "USER_REPLY", "userReply": consumed.UserReply}}, "exec")
		next.nativeForm, next.presentation = streams.nativeForm, append(streams.presentation, next.presentation...)
		streams = next
	}
	if forms != len(findings) || len(consumed.Run.PendingAsks) != 0 {
		t.Fatal("separate native replies lost the original pending findings", forms, consumed.Run.PendingAsks)
	}
	for _, finding := range consumed.Run.Review.Actions[0].Candidates[0].Findings {
		if finding.EffectiveDecision != "CONFIRM" || finding.DecisionReason != decided[finding.ID] {
			t.Fatal("original decision changed", finding)
		}
	}
}

func TestWorkflowReviewOriginalMCPFormFollowsCompleteOutput(t *testing.T) {
	if testkit.RunNativePackageTest(t) {
		return
	}
	findings := []review.Finding{{Severity: "P3", Message: "Original terminal review suggestion", NormalPath: "documented command invocation", ActualError: "missing documentation detail", DeferralImpact: "The consequence remains in the original report", Locations: []string{"requirements.md"}}, {Severity: "P3", Message: "A second original suggestion", NormalPath: "another documented invocation", ActualError: "another missing detail", DeferralImpact: "The second consequence stays visible", Locations: []string{"requirements.md:2"}}}
	root, f, _, verification := terminalReviewSource(t, false, false, func(t *testing.T, root string) *facade.Facade {
		return startAdmittedEngineRunWithProviders(t, root, []string{"codex"})
	}, findings)
	_, run, err := f.SubmitControl(verification, nil)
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
	admission, err := validate.ResolveEngineAdmission(root, "")
	if err != nil {
		t.Fatal(err)
	}
	done := make(chan int, 1)
	go func() {
		done <- Run("formal-gates", []string{"workflow", "serve", "--root", root, "--package-root", admission.Target}, IO{Context: ctx, Stdin: input, Stdout: server, Stderr: &diagnostics})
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
	write(map[string]any{"jsonrpc": "2.0", "id": "initialize", "method": "initialize", "params": map[string]any{"protocolVersion": "2025-11-25", "capabilities": map[string]any{"elicitation": map[string]any{"form": map[string]any{}}}}})
	read()
	drive := func(id string) {
		write(map[string]any{"jsonrpc": "2.0", "id": id, "method": "tools/call", "params": map[string]any{"name": "drive", "arguments": map[string]any{"root": root, "run": 1, "presentation": caller.presentation, "source": map[string]string{"transport": "codex-code-mode"}}, "_meta": caller.nativeMetadata}})
	}
	drive("before-output")
	frame := read()
	if frame["id"] != "before-output" || frame["method"] != nil {
		t.Fatal("real MCP form preceded original output", frame)
	}
	result := frame["result"].(map[string]any)
	if result["isError"] != false || result["structuredContent"].(map[string]any)["boundary"] != "REVIEW_FEEDBACK" || result["content"].([]any)[0].(map[string]any)["text"] != workflowReviewConversationText(run) {
		t.Fatal("original MCP response lost complete feedback", frame)
	}
	caller = reviewPresentedCaller(t, run, workflowReviewConversationText(run))
	drive("after-output")
	frame = read()
	if frame["method"] != "elicitation/create" || frame["id"] == nil {
		t.Fatal("shown original feedback did not reach native form", frame)
	}
	params := frame["params"].(map[string]any)
	schema := params["requestedSchema"].(map[string]any)
	choice := schema["properties"].(map[string]any)["choice"].(map[string]any)
	if params["mode"] != "form" || len(schema["properties"].(map[string]any)) != 2 || strings.Contains(params["message"].(string), "Original terminal review suggestion") || !strings.Contains(params["message"].(string), "产品审 · 报告 1 · 意见 ") || strings.Contains(params["message"].(string), "\n") || !reflect.DeepEqual(choice["enum"], []any{"CONFIRM", "DISMISS", "DEFER"}) || !reflect.DeepEqual(choice["enumNames"], []any{"采纳，准备修订材料", "驳回这条意见", "暂缓处理，保留问题"}) || choice["default"] != nil || !reflect.DeepEqual(schema["required"], []any{"choice"}) {
		t.Fatal("original semantic form changed", frame)
	}
	_, first, err := pendingReviewFinding(run)
	if err != nil {
		t.Fatal(err)
	}
	write(map[string]any{"jsonrpc": "2.0", "id": frame["id"], "result": map[string]any{"action": "accept", "content": map[string]string{"choice": "CONFIRM"}}})
	frame = read()
	if frame["id"] != "after-output" || frame["method"] != nil || frame["result"].(map[string]any)["structuredContent"].(map[string]any)["boundary"] != "USER_REPLY" {
		t.Fatal("first actual reply did not return before another native decision", frame)
	}
	current, err := f.Show()
	if err != nil || current.Revision != run.Revision+1 || len(current.PendingAsks) != 1 {
		t.Fatal("first decision was not retained before next form", err)
	}
	next := replyRetryCaller(t, current, frame["result"].(map[string]any), "exec")
	next.presentation = append(caller.presentation, next.presentation...)
	caller = next
	statePath := filepath.Join(root, facade.EngineNamespace, run.RunID, "state.json")
	before, err := os.ReadFile(statePath)
	if err != nil {
		t.Fatal(err)
	}
	drive("second-finding")
	frame = read()
	if frame["method"] != "elicitation/create" {
		t.Fatal("explicit continuation did not resume the second original finding", frame)
	}
	write(map[string]any{"jsonrpc": "2.0", "id": frame["id"], "result": map[string]any{"action": "cancel"}})
	frame = read()
	if frame["id"] != "second-finding" || frame["result"].(map[string]any)["isError"] != true {
		t.Fatal("cancellation did not return the actual calling tool", frame)
	}
	shown := caller.presentation
	caller = replyRetryCaller(t, current, frame["result"].(map[string]any), "exec")
	caller.presentation = append(shown, caller.presentation...)
	for _, attempt := range []string{"cancel-second", "missing-reason", "retry-second"} {
		drive(attempt)
		form := read()
		if form["method"] != "elicitation/create" {
			t.Fatal("unchanged report requested again before next original finding", form)
		}
		_, pending, err := pendingReviewFinding(current)
		if err != nil {
			t.Fatal(err)
		}
		if form["params"].(map[string]any)["message"] != workflowReviewFindingPrompt(current, pending) || pending.ID == first.ID {
			t.Fatal("form lost exact pending finding identity", form)
		}
		response := map[string]any{"action": "accept", "content": map[string]string{"choice": "DEFER", "reason": "Keep the second original consequence visible"}}
		if attempt == "cancel-second" {
			response = map[string]any{"action": "cancel"}
		}
		if attempt == "missing-reason" {
			response = map[string]any{"action": "accept", "content": map[string]string{"choice": "DISMISS"}}
		}
		write(map[string]any{"jsonrpc": "2.0", "id": form["id"], "result": response})
		frame = read()
		if frame["id"] != attempt {
			t.Fatal("response crossed tool call identity", frame)
		}
		if attempt != "retry-second" {
			after, err := os.ReadFile(statePath)
			if err != nil || !bytes.Equal(before, after) || frame["result"].(map[string]any)["isError"] != true {
				t.Fatal("unsubmitted second decision changed accepted first fact", attempt, frame, err)
			}
			text := fmt.Sprint(frame["result"].(map[string]any)["content"])
			if attempt == "cancel-second" && !strings.Contains(text, "先前已接纳") || attempt == "missing-reason" && !strings.Contains(text, "必须说明理由") {
				t.Fatal("retry explanation lost its actual submission boundary", text)
			}
			shown := caller.presentation
			caller = replyRetryCaller(t, current, frame["result"].(map[string]any), "exec")
			caller.presentation = append(shown, caller.presentation...)
			continue
		}
		if frame["result"].(map[string]any)["isError"] != false {
			t.Fatal("valid explicit retry was not accepted", frame)
		}
	}
	current, err = f.Show()
	if err != nil || current.Revision != run.Revision+2 || len(current.PendingAsks) != 0 {
		t.Fatal("continuous review did not accept exactly two original decisions", current.Revision, err)
	}
	for _, finding := range current.Review.Actions[0].Candidates[0].Findings {
		if finding.ID == first.ID {
			if finding.EffectiveDecision != "CONFIRM" || finding.DecisionReason != facade.AcceptedReviewWithoutComment {
				t.Fatal("first accepted fact was overwritten", finding)
			}
		} else if finding.EffectiveDecision != "DEFER" || finding.DecisionReason != "Keep the second original consequence visible" {
			t.Fatal("retry altered actual second choice", finding)
		}
	}
	if frame["result"].(map[string]any)["structuredContent"].(map[string]any)["boundary"] == "REVIEW_FEEDBACK" {
		t.Fatal("settled opinions demanded a new progress presentation", frame)
	}
	if strings.Contains(fmt.Sprint(frame["result"].(map[string]any)["content"]), "Original terminal review conclusion") {
		t.Fatal("next boundary repeated settled report")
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
	_, run, err := f.SubmitControl(verification, nil)
	if err != nil {
		t.Fatal(err)
	}
	streams := reviewPresentedCaller(t, run, workflowReviewConversationText(run))
	first, err := consumeWorkflow(streams, f, root, run.RunID)
	if err != nil || len(first.HostWorkers) != 1 {
		t.Fatal("original native worker was not published", first.Boundary, err)
	}
	var issued workflowHostWorker
	for _, worker := range first.HostWorkers {
		issued = worker
	}
	const child, turn = "01900000-0000-7000-8000-000000000008", "native-turn"
	model, effort := issued.Model, issued.ReasoningEffort
	if model == "" {
		model = "native-model"
	}
	if effort == "" {
		effort = "high"
	}
	nativeRoot := first.Run.Settings.Values.Native["codexConfigRoot"]
	childPath := filepath.Join(nativeRoot, "sessions", "2026", "10", "25", "rollout-native-"+child+".jsonl")
	var childRecords []byte
	appendRecord := func(target *[]byte, kind string, value any) {
		body, _ := json.Marshal(map[string]any{"type": kind, "payload": value})
		*target = append(append(*target, body...), '\n')
	}
	appendRecord(&childRecords, "session_meta", map[string]any{"id": child, "source": map[string]any{"subagent": map[string]any{"thread_spawn": map[string]string{"parent_thread_id": feedbackParent, "agent_path": "/root/" + issued.Native["taskName"].(string)}}}})
	appendRecord(&childRecords, "event_msg", map[string]string{"type": "task_started", "turn_id": turn})
	appendRecord(&childRecords, "turn_context", map[string]string{"turn_id": turn, "model": model, "effort": effort})
	childAgent := "/root/" + issued.Native["taskName"].(string)
	appendRecord(&childRecords, "response_item", map[string]any{"type": "agent_message", "id": "native-input-" + turn, "author": "/root", "recipient": childAgent, "content": []any{map[string]any{"type": "input_text", "text": "Message Type: NEW_TASK\nTask name: " + childAgent + "\nSender: /root\nPayload:\n" + facade.HostWorkerDispatchPrompt(issued.Material, issued.ResumeActionID)}}, "internal_chat_message_metadata_passthrough": map[string]string{"turn_id": turn}})
	mustWriteCLI(t, childPath, string(childRecords))
	parentPath := filepath.Join(nativeRoot, "sessions", "2026", "10", "25", "rollout-feedback-"+feedbackParent+".jsonl")
	parentRecords, err := os.ReadFile(parentPath)
	if err != nil {
		t.Fatal(err)
	}
	appendRecord(&parentRecords, "event_msg", map[string]any{"type": "item_completed", "thread_id": feedbackParent, "turn_id": "review-turn", "item": map[string]any{"type": "SubAgentActivity", "agent_thread_id": child, "agent_path": "/root/" + issued.Native["taskName"].(string)}})
	mustWriteCLI(t, parentPath, string(parentRecords))
	if _, err := f.ClaimHostWorker(issued.Material, "", child, nativeRoot, turn); err != nil {
		t.Fatal("original native child could not claim its issued material", err)
	}
	request, err := f.PrepareControl(facade.ControlInput{Request: protocol.ControlAbort})
	if err != nil {
		t.Fatal(err)
	}
	_, run, err = submitCLIControlWithHost(t, f, request)
	if err != nil {
		t.Fatal(err)
	}
	position := 0
	for index, ask := range run.PendingAsks {
		if ask.Control == protocol.ControlAbort {
			position = index + 1
		}
	}
	decision, err := f.PrepareControl(facade.ControlInput{Ask: position, Choice: "abort", Reason: "User stops the original native responsibility"})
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
	var signed protocol.HostActionIntent
	for _, intent := range run.AdapterIntents {
		if intent.Terminate != nil && intent.Terminate.Identity == child {
			signed = intent
		}
	}
	if signed.ActionID == "" || workflowReviewConversationText(run) == "" {
		t.Fatal("original signed interruption and review were not both present")
	}
	parentRecords, err = os.ReadFile(parentPath)
	if err != nil {
		t.Fatal(err)
	}
	appendRecord(&parentRecords, "response_item", map[string]any{"type": "custom_tool_call", "id": "resume-item", "call_id": "resume-call", "name": "exec", "input": "original consumer resume", "internal_chat_message_metadata_passthrough": map[string]string{"turn_id": "review-turn"}})
	mustWriteCLI(t, parentPath, string(parentRecords))
	streams.nativeMetadata = json.RawMessage(`{"itemId":"resume-item","callId":"nested-resume","x-codex-turn-metadata":{"thread_id":"` + feedbackParent + `","turn_id":"review-turn"}}`)
	questions := 0
	streams.nativeForm = func(any) error { questions++; return errors.New("old question preceded signed interruption") }
	for range 2 {
		reopened, err := facade.Open(root, run.RunID)
		if err != nil {
			t.Fatal(err)
		}
		result, err := consumeWorkflow(streams, reopened, root, run.RunID)
		if err != nil || len(result.HostActions) != 1 || result.HostActions[0].ActionID != signed.ActionID || result.HostActions[0].PayloadDigest != signed.PayloadDigest || result.HostActions[0].Native["operation"] != "interrupt" || result.HostActions[0].Native["target"] != "/root/"+issued.Native["taskName"].(string) || questions != 0 || len(result.HostWorkers) != 0 || len(result.HostConfirmations) != 0 {
			t.Fatal("feedback hid or replaced original native interruption", result.Boundary, result.HostActions, questions, err)
		}
	}
	appendRecord(&childRecords, "event_msg", map[string]string{"type": "turn_aborted", "turn_id": turn, "reason": "interrupted"})
	mustWriteCLI(t, childPath, string(childRecords))
	result, err := consumeWorkflow(streams, f, root, run.RunID)
	if err != nil || len(result.HostActions) != 0 || result.Boundary != "ABORTED" || result.Run.Status != "ABORTED" || result.Feedback != "" || questions != 0 || len(result.HostWorkers) != 0 || len(result.HostConfirmations) != 0 {
		t.Fatal("terminal original child repeated an action, question or already presented report", result.Boundary, questions, err)
	}
}

func TestTechnicalReviewPresentsAdmittedFindingsOnceAcrossVerificationAndRecovery(t *testing.T) {
	if testkit.RunNativePackageTest(t) {
		return
	}
	nativeReviewHome(t)
	findings := []review.Finding{{Severity: "P3", Category: "implementation-detail", Message: "Explain how to resume the original command", NormalPath: "documented resume entry", ActualError: "the command lacks its continuation option", DeferralImpact: "a user needs the missing option", Locations: []string{"requirements.md"}}, {Severity: "P3", Category: "implementation-detail", Message: "Explain how to inspect the current run", NormalPath: "documented inspection entry", ActualError: "the inspection command lacks the run selector", DeferralImpact: "a user must locate the current run", Locations: []string{"requirements.md"}}}
	root, f, pending, verification := terminalReviewSource(t, false, false, func(t *testing.T, root string) *facade.Facade {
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
	body := workflowReviewConversationText(pending)
	// The unverified result is not yet a finding the user disposes of; it is
	// presented once its admission establishes the original candidate.
	streams := reviewConversationCaller(t, pending)
	if err := requireWorkflowReviewFeedback(streams, pending); err != nil {
		t.Fatal("unverified technical findings requested a chat presentation before admission", err)
	}
	_, run, err := f.SubmitControl(verification, nil)
	if err != nil {
		t.Fatal(err)
	}
	if workflowReviewConversationText(run) != body {
		t.Fatal("operator verification changed current problem wording")
	}
	var required *workflowReviewFeedbackRequired
	if err := requireWorkflowReviewFeedback(streams, run); !errors.As(err, &required) || required.feedback != body || !reflect.DeepEqual(required.sources, workflowReviewFeedbackSources(run)) {
		t.Fatal("admitted technical findings were not presented before their disposition", err)
	}
	// A presentation names the exact source it explains; the unverified
	// result's sources do not stand in for the admitted candidate.
	stale := reviewPresentedSourceCaller(t, run, workflowReviewFeedbackSources(pending), body)
	if err := requireWorkflowReviewFeedback(stale, run); !errors.As(err, &required) || !reflect.DeepEqual(required.sources, workflowReviewFeedbackSources(run)) {
		t.Fatal("the unverified result's presentation stood in for the admitted candidate", err)
	}
	streams = reviewPresentedCaller(t, run, body)
	if err := requireWorkflowReviewFeedback(streams, run); err != nil {
		t.Fatal("presented admitted technical findings were not accepted", err)
	}
	forms := 0
	streams.nativeForm = func(value any) error {
		forms++
		current, err := f.Show()
		if err != nil {
			t.Fatal(err)
		}
		_, finding, err := pendingReviewFinding(current)
		if err != nil {
			t.Fatal(err)
		}
		form := value.(*harness.Form)
		if form.Message != workflowReviewFindingPrompt(current, finding) || !strings.HasPrefix(form.Message, "技术审") {
			t.Fatal("form lost current technical finding source", form.Message)
		}
		if forms == 1 {
			form.Content = json.RawMessage(`{"choice":"CONFIRM"}`)
			return nil
		}
		return errors.New("Actual user cancelled current form")
	}
	changed, err := confirmWorkflowReviewFindings(streams, f, run)
	if !changed || err == nil || forms != 2 {
		t.Fatal("technical opinions were gated by intermediate progress", changed, forms, err)
	}
	accepted, err := f.Show()
	if err != nil || accepted.Revision != run.Revision+1 || len(accepted.PendingAsks) != 1 {
		t.Fatal("cancelled second form lost first real decision", err)
	}
	reopened, err := facade.Open(root, run.RunID)
	if err != nil {
		t.Fatal(err)
	}
	streams.nativeForm = func(value any) error {
		forms++
		value.(*harness.Form).Content = json.RawMessage(`{"choice":"DEFER","reason":"Retain the second concrete documentation improvement"}`)
		return nil
	}
	changed, err = confirmWorkflowReviewFindings(streams, reopened, accepted)
	if !changed || err != nil || forms != 3 {
		t.Fatal("recovery demanded reprinting shown technical opinions", changed, forms, err)
	}
	current, err := reopened.Show()
	if err != nil || current.Revision != run.Revision+2 || len(current.PendingAsks) != 0 {
		t.Fatal("recovery did not accept exactly the second original finding", err)
	}
	original := run.Review.Actions[1].Candidates[0]
	final := current.Review.Actions[1].Candidates[0]
	if final.DispatchID != original.DispatchID || final.ResultDigest != original.ResultDigest || final.RequirementRevision != original.RequirementRevision || len(final.Findings) != len(findings) {
		t.Fatal("original technical report identity changed")
	}
	for index, finding := range final.Findings {
		expected := []string{"CONFIRM", "DEFER"}[index]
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
func workflowReviewFeedbackSources(run facade.Run) []map[string]string {
	_, reports := workflowReviewDecisionText(run)
	var sources []map[string]string
	for _, report := range reports {
		sources = append(sources, report.Source)
	}
	return sources
}
