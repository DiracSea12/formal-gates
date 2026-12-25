package cli

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"formal-gates/internal/installation"
	"os"
	"path/filepath"
	"reflect"
	"regexp"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"testing"
	"unicode/utf8"

	"formal-gates/internal/app"
	"formal-gates/internal/engine/testkit"
	"formal-gates/internal/engine/vcs"
	"formal-gates/internal/engine/workflow"
	"formal-gates/internal/harness"
	"formal-gates/internal/host"
	"formal-gates/internal/prompts"
	"formal-gates/internal/settings"
	"formal-gates/internal/validate/nativefixture"
)

// confirmationCall is a protocol fixture. It verifies the actual displayed
// request before responding; it does not stand in for a real host UI test.
func confirmationCall(t *testing.T, name string, arguments any, capability bool, action string, display func(map[string]any), metadata ...any) map[string]any {
	t.Helper()
	return serveConfirmationCall(t, nil, name, arguments, capability, action, display, nil, metadata...)
}

func startedToolRunID(t *testing.T, result map[string]any) string {
	t.Helper()
	if result["isError"] != false {
		t.Fatal("startup failed", result)
	}
	return repliedRun(t, replyText(t, result))
}

// serveConfirmationCall is confirmationCall bound to explicit serve flags
// (an installed --package-root selects the serving host). When elicitations
// is non-nil it counts the service's elicitation requests: a permission-gate
// host confirms before the call arrives and must emit none.
func serveConfirmationCall(t *testing.T, serveArgs []string, name string, arguments any, capability bool, action string, display func(map[string]any), elicitations *int, metadata ...any) map[string]any {
	t.Helper()
	return serveToolCall(t, serveArgs, name, arguments, capability, func(id any, params map[string]any) (any, map[string]any) {
		if elicitations != nil {
			*elicitations++
		}
		message := params["message"].(string)
		if utf8.RuneCountInString(message) > 800 || strings.Count(message, "\n")+1 > 12 {
			t.Fatal("confirmation exceeded its display budget")
		}
		schema := params["requestedSchema"].(map[string]any)
		if params["mode"] != "form" || len(schema["properties"].(map[string]any)) != 0 || schema["required"] != nil {
			t.Fatal("confirmation must leave the approval decision to the host", params)
		}
		if message == "" || strings.Contains(message, "\n") || strings.Contains(message, "{") {
			t.Fatal("confirmation included operation details", message)
		}
		if display != nil {
			display(map[string]any{"title": message})
		}
		reply := action
		if reply == "wrong identity" {
			id, reply = "different-confirmation", "accept"
		}
		return id, map[string]any{"action": reply, "content": map[string]any{}}
	}, metadata...)
}

// userDecisionFormCall answers each user decision form of one tools/call with
// the given host action and content, after checking that the form displays a
// short current operation and offers an explicit decision with an optional note.
func userDecisionFormCall(t *testing.T, serveArgs []string, name string, arguments any, capability bool, action string, content map[string]any, forms *int, metadata ...any) map[string]any {
	t.Helper()
	return serveToolCall(t, serveArgs, name, arguments, capability, func(id any, params map[string]any) (any, map[string]any) {
		*forms++
		message := params["message"].(string)
		if utf8.RuneCountInString(message) > 800 || strings.Count(message, "\n")+1 > 12 {
			t.Fatal("user decision form exceeded its display budget", message)
		}
		schema := params["requestedSchema"].(map[string]any)
		properties := schema["properties"].(map[string]any)
		if _, ok := properties["reason"]; params["mode"] != "form" || !ok || message == "" {
			t.Fatal("user decision form has no visible operation or optional note", params)
		}
		assertStandardConfirmationSchema(t, schema)
		if action == "wrong identity" {
			return "different-confirmation", map[string]any{"action": "accept", "content": map[string]any{}}
		}
		return id, map[string]any{"action": action, "content": content}
	}, metadata...)
}

// serveToolCall sends one tools/call to a fresh workflow serve and answers
// each elicitation request with the identity and result returned by respond.
func serveToolCall(t *testing.T, serveArgs []string, name string, arguments any, capability bool, respond func(id any, params map[string]any) (any, map[string]any), metadata ...any) map[string]any {
	t.Helper()
	call, close := serveToolConnection(t, serveArgs, capability, respond)
	defer close()
	return call(name, arguments, metadata...)
}

func serveToolConnection(t *testing.T, serveArgs []string, capability bool, respond func(id any, params map[string]any) (any, map[string]any), initialization ...map[string]any) (func(string, any, ...any) map[string]any, func()) {
	t.Helper()
	in, client, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		in.Close()
		client.Close()
	})
	host, out, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		host.Close()
		out.Close()
	})
	var stderr bytes.Buffer
	done := make(chan int, 1)
	dependencies := testDependencies()
	dependencies.NativeConfigRoot = harness.NativeConfigRoot
	go func() {
		code := Run("formal-gates", append([]string{"workflow", "serve"}, serveArgs...), IO{Application: dependencies, Services: testExecutionServices(), Stdin: in, Stdout: out, Stderr: &stderr})
		out.Close()
		done <- code
	}()
	encoder, decoder := json.NewEncoder(client), json.NewDecoder(host)
	capabilities := map[string]any{}
	if capability {
		capabilities["elicitation"] = map[string]any{"form": map[string]any{}}
	}
	params := map[string]any{"protocolVersion": "2025-11-25", "capabilities": capabilities}
	if len(initialization) > 0 {
		params = initialization[0]
	}
	if err := encoder.Encode(map[string]any{"id": "initialize", "method": "initialize", "params": params}); err != nil {
		t.Fatal(err)
	}
	var initialized any
	if err := decoder.Decode(&initialized); err != nil {
		t.Fatal(err)
	}
	requestNumber := 0
	call := func(name string, arguments any, metadata ...any) map[string]any {
		t.Helper()
		requestNumber++
		requestID := fmt.Sprintf("original-tool-call-%d", requestNumber)
		params := map[string]any{"name": name, "arguments": arguments}
		if len(metadata) != 0 {
			params["_meta"] = metadata[0]
		}
		if err := encoder.Encode(map[string]any{"id": requestID, "method": "tools/call", "params": params}); err != nil {
			t.Fatal(err)
		}
		for {
			var frame map[string]any
			if err := decoder.Decode(&frame); err != nil {
				t.Fatal(err)
			}
			if frame["method"] == nil {
				if frame["id"] != requestID {
					t.Fatal("tool response lost the original request identity", frame)
				}
				return frame["result"].(map[string]any)
			}
			if frame["method"] != "elicitation/create" || frame["id"] == nil || !capability {
				t.Fatal("unexpected host request", frame)
			}
			id, reply := respond(frame["id"], frame["params"].(map[string]any))
			if err := encoder.Encode(map[string]any{"id": id, "result": reply}); err != nil {
				t.Fatal(err)
			}
		}
	}
	return call, func() {
		client.Close()
		if code := <-done; code != 0 || stderr.Len() != 0 {
			t.Fatal(code, stderr.String())
		}
	}
}

// explainedControl checks that a control call only asked the conversation to
// show its current operation, and returns what the conversation read.
func explainedControl(t *testing.T, result map[string]any, candidate app.ControlCandidate) string {
	t.Helper()
	text := replyText(t, result)
	if result["isError"] != false || result["structuredContent"] != nil || quotedText(text) != workflowControlFeedbackText(candidate, false) {
		t.Fatal("control did not return its current operation for explanation in chat", result)
	}
	return text
}

func TestHostConfirmationPreservesCompleteJSONFrames(t *testing.T) {
	arguments := []string{"workflow", "control", "--root", ""}
	request := map[string]any{"id": 2, "method": "tools/call", "params": map[string]any{"name": "invoke", "arguments": arguments}}
	body, err := json.Marshal(request)
	if err != nil {
		t.Fatal(err)
	}
	arguments[3] = strings.Repeat("x", 1535-len(body))
	body, err = json.Marshal(request)
	if err != nil || len(body) != 1535 {
		t.Fatal("request does not end at the JSON read boundary", len(body), err)
	}
	candidate := map[string]any{"operation": "confirm exact original", "text": strings.Repeat("原始确认内容\n", 1024)}
	confirmed := false
	var confirmationErr error
	withHostConfirmation(t, arguments, func(confirm func(any) error) {
		confirmationErr = confirm(candidate)
		confirmed = confirmationErr == nil
	})
	if !confirmed || confirmationErr != nil {
		t.Fatal("host did not confirm the complete original frame", confirmationErr)
	}
}

func TestWorkflowConfirmationStartPreservesCurrentHostOwner(t *testing.T) {
	if testkit.RunNativePackageTest(t) {
		return
	}
	root := t.TempDir()
	targets := installConfirmationHosts(t, root, false, "dsh", "zcode", "codex")
	writeWriterRequirement(t, root)
	saveReviewOnlyConfiguration(t, root)
	cliStartRepo(t, root)
	transcript := filepath.Join(t.TempDir(), "owner.jsonl")
	mustWriteCLI(t, transcript, `{"sessionId":"dsh-owner","event":{"type":"assistant/message","seq":1,"data":{"usage":{"inputTokens":100,"outputTokens":10,"cacheReadTokens":50}}}}`+"\n")
	policy := filepath.Join(filepath.Dir(transcript), "policy.json")
	mustWriteCLI(t, policy, string(mustJSON(t, map[string]any{"session": "dsh-owner", "transcript": transcript, "mode": "danger-full-access", "pid": os.Getpid()})))
	home, err := os.UserHomeDir()
	if err != nil {
		t.Fatal(err)
	}
	for _, session := range []string{"aaaaaaaa-1111-4111-8111-111111111111", "bbbbbbbb-1111-4111-8111-111111111111", "cccccccc-1111-4111-8111-111111111111"} {
		writeStartControllerRollout(t, filepath.Join(home, ".codex"), host.Call{Session: session, Turn: "original-turn"})
	}
	owner := app.OwnerBinding{Session: "dsh-owner", Transcript: transcript, Provider: "deepseek-harness"}
	for _, test := range []struct {
		target   string
		metadata any
		owner    app.OwnerBinding
	}{
		{targets["dsh"], map[string]any{"formal-gates/owner": owner, "formal-gates/native-command-source": map[string]string{"policy": policy}}, owner},
		{targets["zcode"], map[string]any{"session_id": "zcode-owner", "turn_id": "original-turn", "com.zcode/request-context": map[string]any{"session_id": "zcode-owner", "turn_id": "original-turn", "workspace_path": root, "runtime_scope": "main"}}, app.OwnerBinding{Session: "zcode-owner"}},
		{targets["codex"], map[string]any{"x-codex-turn-metadata": map[string]any{"thread_id": "aaaaaaaa-1111-4111-8111-111111111111", "turn_id": "original-turn"}}, app.OwnerBinding{Session: "aaaaaaaa-1111-4111-8111-111111111111"}},
		{targets["codex"], map[string]any{"x-codex-turn-metadata": `{"thread_id":"bbbbbbbb-1111-4111-8111-111111111111","turn_id":"original-turn"}`}, app.OwnerBinding{Session: "bbbbbbbb-1111-4111-8111-111111111111"}},
		{targets["codex"], map[string]any{"thread_id": "cccccccc-1111-4111-8111-111111111111", "threadId": "cccccccc-1111-4111-8111-111111111111"}, app.OwnerBinding{Session: "cccccccc-1111-4111-8111-111111111111"}},
	} {
		preview, err := prepareCLIIntakeChoice(t, root, "requirements.md", "", nil, true)
		if err != nil {
			t.Fatal(err)
		}
		_, position, err := app.SaveOriginalPayload(workflowPayloadDirectory(root, "", "intake"), mustJSON(t, preview.IntakeCandidate))
		if err != nil {
			t.Fatal(err)
		}
		result := serveConfirmationCall(t, []string{"--root", root, "--package-root", test.target}, "select_intake", map[string]any{"root": root, "intake": position, "configuration": "仅评审"}, true, "accept", func(value map[string]any) {
			t.Fatal("startup requested a native confirmation", value)
		}, nil, test.metadata)
		if result["isError"] != false {
			t.Fatal("the host owner could not reach the original start owner", result)
		}
		runID := startedToolRunID(t, result)
		var saved struct {
			Content workflow.State `json:"content"`
		}
		data, err := os.ReadFile(filepath.Join(root, app.EngineNamespace, runID, "state.json"))
		if err != nil {
			t.Fatal(err)
		}
		if err := json.Unmarshal(data, &saved); err != nil {
			t.Fatal(err)
		}
		state := saved.Content
		if state.OwnerSession != test.owner.Session || state.OwnerTranscript != test.owner.Transcript || state.OwnerProvider != test.owner.Provider {
			t.Fatal("the current host owner changed across the MCP start boundary", state.OwnerSession, state.OwnerTranscript, state.OwnerProvider)
		}
		if test.owner.Transcript == "" {
			if state.OwnerBaseline != nil || state.OwnerStartedAt != "" {
				t.Fatal("session-only host identity fabricated a metering source", state.OwnerBaseline, state.OwnerStartedAt)
			}
		} else if state.OwnerBaseline == nil || state.OwnerStartedAt == "" || state.OwnerBaseline.Usage.InputCacheMissTokens != 100 || state.OwnerBaseline.Usage.OutputTokens != 10 || state.OwnerBaseline.Usage.InputCacheHitTokens != 50 {
			t.Fatal("the original host transcript lost its metering baseline", state.OwnerBaseline, state.OwnerStartedAt)
		}
	}
	preview, err := prepareCLIIntakeChoice(t, root, "requirements.md", "", nil, true)
	if err != nil {
		t.Fatal(err)
	}
	_, position, err := app.SaveOriginalPayload(workflowPayloadDirectory(root, "", "intake"), mustJSON(t, preview.IntakeCandidate))
	if err != nil {
		t.Fatal(err)
	}
	result := serveConfirmationCall(t, []string{"--root", root, "--package-root", targets["dsh"]}, "select_intake", map[string]any{"root": root, "intake": position, "configuration": "仅评审", "owner": owner}, true, "accept", func(map[string]any) {
		t.Fatal("model-authored owner reached confirmation")
	}, nil)
	if result["isError"] != true {
		t.Fatal("model arguments supplied a host owner", result)
	}
}

func TestWorkflowConfirmationServiceKeepsAgentRequestsSeparateFromDecisions(t *testing.T) {
	if testkit.RunNativePackageTest(t) {
		return
	}
	root := t.TempDir()
	f := startAdmittedEngineRun(t, root)
	request, err := f.PrepareControl(app.ControlInput{Request: workflow.ControlAbort})
	if err != nil {
		t.Fatal(err)
	}
	request.Event.Request.Adoption = nil
	_, pending, err := submitCLIControlWithHost(t, f, request)
	if err != nil || len(pending.PendingAsks) != 1 {
		t.Fatal("request did not create its Ask", err)
	}
	candidate, err := f.PrepareControl(app.ControlInput{Ask: 1, Choice: "decline", Reason: "keep this specific run"})
	if err != nil {
		t.Fatal(err)
	}
	_, position, err := app.SaveOriginalPayload(workflowPayloadDirectory(root, pending.RunID, "control"), mustJSON(t, candidate))
	if err != nil {
		t.Fatal(err)
	}
	paths, err := app.OriginalPayloadPaths(workflowPayloadDirectory(root, pending.RunID, "control"))
	if err != nil {
		t.Fatal(err)
	}
	before := snapshotEngineRunTree(t, root, pending.RunID)
	for _, flags := range [][]string{{"--confirm"}, {"--confirmation-candidate", "1"}, {"--confirmation", paths[position-1]}} {
		var output, stderr bytes.Buffer
		args := append([]string{"workflow", "submit", "--root", root, "--single-step"}, flags...)
		if code := Run("formal-gates", args, IO{Application: testDependencies(), Services: testExecutionServices(), Stdout: &output, Stderr: &stderr}); code == 0 || !strings.Contains(stderr.String(), workflowUserControlRequired) || !reflect.DeepEqual(before, snapshotEngineRunTree(t, root, pending.RunID)) {
			t.Fatal("agent CLI approved its own decision", code, output.String(), stderr.String())
		}
	}
	arguments := map[string]any{"root": root, "candidate": position}
	caller := intakeFixtureCaller(t)
	metadata := map[string]any{"x-codex-turn-metadata": map[string]string{"thread_id": caller.Session, "turn_id": caller.Turn}}
	var prepared string
	for _, capability := range []bool{true, false} {
		result := confirmationCall(t, "confirm_control", arguments, capability, "accept", func(value map[string]any) {
			t.Fatal("control opened a host form before its operation was explained in chat", value)
		}, metadata)
		prepared = explainedControl(t, result, candidate)
		if !reflect.DeepEqual(before, snapshotEngineRunTree(t, root, pending.RunID)) {
			t.Fatal("returning the operation for explanation changed the run", capability)
		}
	}
	recordConfirmationProof(t, pending, *caller, "confirm_control", prepared)
	for _, test := range []struct {
		action  string
		cap     bool
		content map[string]any
	}{
		{"accept", false, nil},
		{"decline", true, map[string]any{}},
		{"cancel", true, map[string]any{}},
		{"accept", true, map[string]any{"choice": "reject"}},
		{"accept", true, map[string]any{"choice": "accept", "approved": true}},
		{"decline", true, map[string]any{"choice": "accept"}},
		{"wrong identity", true, nil},
	} {
		forms := 0
		result := userDecisionFormCall(t, nil, "confirm_control", arguments, test.cap, test.action, test.content, &forms, metadata)
		text := replyText(t, result)
		after := snapshotEngineRunTree(t, root, pending.RunID)
		for path, data := range after {
			if _, existing := before[path]; existing || !strings.HasPrefix(path, filepath.Join("native", workflowRepliesPayload)+string(os.PathSeparator)) {
				continue
			}
			var original workflowUserReply
			if json.Unmarshal([]byte(data), &original) != nil || original.Accepted || original.RequestID != pending.PendingAsks[0].RequestID || original.RunID != pending.RunID {
				t.Fatal("unaccepted frame archived a decision or another request", path, original)
			}
			delete(after, path)
		}
		if result["isError"] != true || forms > 1 || test.cap != (forms == 1) || !test.cap && !strings.Contains(text, "NATIVE_CONFIRMATION_UNAVAILABLE") || !reflect.DeepEqual(before, after) {
			t.Fatal("a host response other than the user's explicit confirmation changed the run", test.action, test.content, forms, result)
		}
	}
	forms := 0
	result := userDecisionFormCall(t, nil, "confirm_control", arguments, true, "accept", map[string]any{}, &forms, metadata)
	if result["isError"] != false || forms != 1 {
		t.Fatal("the user's explicit confirmation in the real form was not accepted", forms, result)
	}
	after, err := f.Show()
	if err != nil || len(after.PendingAsks) != 0 {
		t.Fatal("the user's confirmation did not settle the original Ask", err, after)
	}
	acceptance, recorded, err := f.RecordedControl(candidate)
	if err != nil || !recorded || acceptance.Status != "ACCEPTED" || acceptance.Revision != pending.Revision+1 || acceptance.Confirmation != "USER_INTERACTION" {
		t.Fatal("the accepted decision lost its original event or direct-user source", acceptance, recorded, err)
	}
	accepted := snapshotEngineRunTree(t, root, pending.RunID)
	replay := confirmationCall(t, "confirm_control", arguments, false, "", func(map[string]any) {
		t.Fatal("accepted replay requested another confirmation")
	})
	if replay["isError"] != false || !reflect.DeepEqual(accepted, snapshotEngineRunTree(t, root, pending.RunID)) {
		t.Fatal("accepted replay changed the original decision", replay)
	}
}

func TestCodexDeclineWithoutDecisionLeavesTheOriginalAskPending(t *testing.T) {
	if testkit.RunNativePackageTest(t) {
		return
	}
	root := t.TempDir()
	f := startAdmittedEngineRun(t, root)
	request, err := f.PrepareControl(app.ControlInput{Request: workflow.ControlAbort})
	if err != nil {
		t.Fatal(err)
	}
	request.Event.Request.Adoption = nil
	_, pending, err := submitCLIControlWithHost(t, f, request)
	if err != nil || len(pending.PendingAsks) != 1 {
		t.Fatal("the original operation did not create an Ask", pending.PendingAsks, err)
	}
	candidate, err := f.PrepareControl(app.ControlInput{Ask: 1, Choice: "abort"})
	if err != nil {
		t.Fatal(err)
	}
	_, position, err := app.SaveOriginalPayload(workflowPayloadDirectory(root, pending.RunID, "control"), mustJSON(t, candidate))
	if err != nil {
		t.Fatal(err)
	}
	initialization := map[string]any{
		"protocolVersion": "2025-06-18",
		"clientInfo":      map[string]any{"name": "codex-mcp-client", "title": "Codex", "version": "0.171.0-alpha.13.2"},
		"capabilities": map[string]any{
			"experimental": map[string]any{"codex/auth-change": map[string]any{}},
			"extensions": map[string]any{
				"openai/elicitation": map[string]any{"form": map[string]any{}},
				"openai/form":        map[string]any{},
			},
			"elicitation": map[string]any{"form": map[string]any{}, "url": map[string]any{}},
		},
	}
	forms := 0
	var lastForm any
	response := map[string]any{"action": "decline", "content": nil, "_meta": nil}
	expected, err := workflowControlForm(candidate)
	if err != nil {
		t.Fatal(err)
	}
	call, close := serveToolConnection(t, []string{"--root", root}, true, func(id any, params map[string]any) (any, map[string]any) {
		forms++
		if id == lastForm || params["message"] != expected.Message || params["mode"] != "form" {
			t.Fatal("request lost its form identity or operation", id, params)
		}
		lastForm = id
		assertStandardConfirmationSchema(t, params["requestedSchema"].(map[string]any))
		return id, response
	}, initialization)
	defer close()
	arguments := map[string]any{"root": root, "candidate": position}
	caller := intakeFixtureCaller(t)
	metadata := map[string]any{"x-codex-turn-metadata": map[string]string{"thread_id": caller.Session, "turn_id": caller.Turn}}
	recordConfirmationProof(t, pending, *caller, "confirm_control", explainedControl(t, call("confirm_control", arguments, metadata), candidate))
	before := snapshotEngineRunTree(t, root, pending.RunID)
	ask := pending.PendingAsks[0]
	readState := func() workflow.State {
		t.Helper()
		var state struct{ Content workflow.State }
		data, err := os.ReadFile(filepath.Join(root, app.EngineNamespace, pending.RunID, "state.json"))
		if err != nil {
			t.Fatal(err)
		}
		if err := json.Unmarshal(data, &state); err != nil {
			t.Fatal(err)
		}
		return state.Content
	}
	for attempt := 1; attempt <= 2; attempt++ {
		result := call("confirm_control", arguments, metadata)
		message := result["content"].([]any)[0].(map[string]any)["text"].(string)
		if forms != attempt || result["isError"] != true || !strings.HasSuffix(message, "宿主没有返回用户的选择，决定未提交，原待办保留。用原参数再次调用本工具，程序会重新打开表单。") {
			t.Fatal("a Codex decline without a decision was accepted", forms, message)
		}
		current, err := f.Show()
		decision, decided := readState().Decisions[ask.RequestID]
		if err != nil || decided || current.Revision != pending.Revision || !reflect.DeepEqual(current.PendingAsks, pending.PendingAsks) || !reflect.DeepEqual(before, snapshotEngineRunTree(t, root, pending.RunID)) {
			t.Fatal("a host decline changed the original Ask, decision or receipts", current.Revision, current.PendingAsks, decision, err)
		}
		response = map[string]any{"action": "decline"}
	}
	response = map[string]any{"action": "accept", "content": map[string]any{}}
	result := call("confirm_control", arguments, metadata)
	finished, err := f.Show()
	if forms != 3 || result["isError"] != false || err != nil || finished.Status != "ABORTED" || finished.SummaryPath == "" {
		t.Fatal("an original acceptance with an empty note did not abort the original run", forms, result["content"], finished.Status, err)
	}
	var summary app.TerminalSummary
	if err := readJSONFileInto(finished.SummaryPath, &summary); err != nil {
		t.Fatal(err)
	}
	if decision := summary.Termination.Decisions[ask.RequestID]; decision.Choice != "abort" || !summary.Termination.PendingAsks[ask.RequestID].Resolved {
		t.Fatal("the final record lost its original decision", decision)
	}
}

func mustJSON(t *testing.T, value any) []byte {
	t.Helper()
	body, err := json.Marshal(value)
	if err != nil {
		t.Fatal(err)
	}
	return body
}

func TestNumberedControlCandidatePreservesOriginalDecisionWithoutProgressHistory(t *testing.T) {
	if testkit.RunNativePackageTest(t) {
		return
	}
	root := t.TempDir()
	f := startAdmittedEngineRun(t, root)
	run, err := f.Drive()
	if err != nil {
		t.Fatal(err)
	}
	if len(run.WorkerMaterials) != 1 {
		t.Fatal("fixture needs one issued worker", len(run.WorkerMaterials))
	}
	for action := range run.WorkerMaterials {
		op := workflowExecutionFixture(t, f, action)
		if _, _, err := f.Submit(workflowExecutionEvent(t, op, workflow.ExecutionStarted, "")); err != nil {
			t.Fatal(err)
		}
	}
	history := strings.Repeat("Original supplementary worker message.\n", 4000)
	message, err := f.QueueWorkerMessage(1, history)
	if err != nil {
		t.Fatal(err)
	}
	request, err := f.PrepareControl(app.ControlInput{Request: workflow.ControlAbort})
	if err != nil {
		t.Fatal(err)
	}
	request.Event.Request.Adoption = nil
	_, pending, err := submitCLIControlWithHost(t, f, request)
	if err != nil || len(pending.PendingAsks) != 1 {
		t.Fatal("request did not create its original Ask", err)
	}
	args := []string{"workflow", "next", "--root", root, "--run-id", pending.RunID, "--ask", "1", "--choice", "decline", "--reason", "Keep the original run"}
	invoke := func(extra ...string) []byte {
		t.Helper()
		var output, diagnostics bytes.Buffer
		streams := testIO()
		streams.Stdout, streams.Stderr = &output, &diagnostics
		if code := Run("formal-gates", append(args, extra...), streams); code != 0 {
			t.Fatal("could not prepare the original decision", code, diagnostics.String())
		}
		return output.Bytes()
	}
	legacy := filepath.Join(root, "candidate.json")
	invoke("--save-candidate", legacy)
	full, err := os.ReadFile(legacy)
	if err != nil {
		t.Fatal(err)
	}
	var original app.ControlCandidate
	if err := json.Unmarshal(full, &original); err != nil || original.Run.TaskMessages[message.ID].Text != history {
		t.Fatal("explicit export lost the complete original run projection", err)
	}
	if position := preparedCandidate(t, string(invoke())); position != 1 {
		t.Fatal("numbered candidate was not prepared", position)
	}
	directory := workflowPayloadDirectory(root, pending.RunID, "control")
	paths, err := app.OriginalPayloadPaths(directory)
	if err != nil || len(paths) != 1 {
		t.Fatal("control directory lost the original candidate", paths, err)
	}
	compact, err := os.ReadFile(paths[0])
	if err != nil || len(compact)*4 >= len(full) || bytes.Contains(compact, []byte(`"taskMessages"`)) {
		t.Fatalf("numbered candidate duplicated the progress history (%d of %d bytes): %v", len(compact), len(full), err)
	}
	t.Logf("numbered control candidate uses %d bytes; complete export uses %d bytes", len(compact), len(full))
	var saved app.ControlCandidate
	if err := json.Unmarshal(compact, &saved); err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(original.Event, saved.Event) || !reflect.DeepEqual(original.Input, saved.Input) ||
		!reflect.DeepEqual(original.Run.PendingAsks, saved.Run.PendingAsks) || !reflect.DeepEqual(original.Run.Configuration, saved.Run.Configuration) ||
		workflowControlFeedbackText(original, false) != workflowControlFeedbackText(saved, false) ||
		!reflect.DeepEqual(workflowControlFeedbackSource(original, false), workflowControlFeedbackSource(saved, false)) {
		t.Fatal("numbered candidate changed the original request binding or its display")
	}
	if position := preparedCandidate(t, string(invoke())); position != 1 {
		t.Fatal("repeating preparation lost the candidate number", position)
	}
	caller := intakeFixtureCaller(t)
	metadata := map[string]any{"x-codex-turn-metadata": map[string]string{"thread_id": caller.Session, "turn_id": caller.Turn}}
	prepared := replyText(t, serveToolCall(t, []string{"--root", root}, "workflow_next", map[string]any{
		"fields": []map[string]string{
			{"name": "ask", "value": "1"},
			{"name": "choice", "value": "decline"},
			{"name": "reason", "value": "Keep the original run"},
		},
	}, false, nil, metadata))
	if preparedCandidate(t, prepared) != 1 {
		t.Fatal("the host did not recover the same Ask answer", prepared)
	}
	_, legacyPosition, err := app.SaveOriginalPayload(directory, full)
	if err != nil || legacyPosition != 2 {
		t.Fatal("could not retain a complete candidate beside the compact candidate", legacyPosition, err)
	}
	arguments := map[string]any{"root": root, "candidate": 1}
	result := confirmationCall(t, "confirm_control", arguments, true, "", func(map[string]any) {
		t.Fatal("opened the form before the user could read the control feedback")
	}, metadata)
	recordConfirmationProof(t, pending, *caller, "confirm_control", explainedControl(t, result, original))
	forms := 0
	result = userDecisionFormCall(t, nil, "confirm_control", arguments, true, "accept", map[string]any{}, &forms, metadata)
	if result["isError"] != false || forms != 1 {
		t.Fatal("could not confirm the reopened candidate", forms, result)
	}
	acceptance, ok, err := f.RecordedControl(original)
	if err != nil || !ok || acceptance.Status != "ACCEPTED" || acceptance.Revision != pending.Revision+1 {
		t.Fatal("the original decision was not accepted", acceptance, ok, err)
	}
	// The first call continues the run after accepting the answer. Neither
	// representation may change the resulting state or its original receipt.
	continued := snapshotEngineRunTree(t, root, pending.RunID)
	for _, position := range []int{1, legacyPosition} {
		result = confirmationCall(t, "confirm_control", map[string]any{"root": root, "candidate": position}, false, "", func(map[string]any) {
			t.Fatal("accepted replay requested another confirmation")
		})
		if result["isError"] != false || !reflect.DeepEqual(continued, snapshotEngineRunTree(t, root, pending.RunID)) {
			t.Fatal("reopened candidate did not replay without changing the run", position, result)
		}
	}
	replayed, ok, err := f.RecordedControl(original)
	if err != nil || !ok || !reflect.DeepEqual(replayed, acceptance) {
		t.Fatal("replaying control changed the original acceptance", replayed, err)
	}
	current, err := f.Show()
	if err != nil || len(current.PendingAsks) != 0 || current.TaskMessages[message.ID].Text != history {
		t.Fatal("replaying control changed the pending Ask or original worker message", current.Revision, err)
	}
}

func TestUserControlKeepsCompleteLongReasonWithoutHostForm(t *testing.T) {
	if testkit.RunNativePackageTest(t) {
		return
	}
	root := t.TempDir()
	f := startAdmittedEngineRun(t, root)
	request, err := f.PrepareControl(app.ControlInput{Request: workflow.ControlAbort})
	if err != nil {
		t.Fatal(err)
	}
	request.Event.Request.Adoption = nil
	_, run, err := submitCLIControlWithHost(t, f, request)
	if err != nil {
		t.Fatal(err)
	}
	reason := strings.Repeat("保留原始长理由\n", 2000)
	candidate, err := f.PrepareControl(app.ControlInput{Ask: 1, Choice: "decline", Reason: reason})
	if err != nil {
		t.Fatal(err)
	}
	_, position, err := app.SaveOriginalPayload(workflowPayloadDirectory(root, run.RunID, "control"), mustJSON(t, candidate))
	if err != nil {
		t.Fatal(err)
	}
	before := snapshotEngineRunTree(t, root, run.RunID)
	result := confirmationCall(t, "confirm_control", map[string]any{"root": root, "candidate": position}, true, "accept", func(view map[string]any) {
		t.Fatal("protected long candidate opened a host form", view)
	})
	explainedControl(t, result, candidate)
	if !reflect.DeepEqual(before, snapshotEngineRunTree(t, root, run.RunID)) {
		t.Fatal("host response changed protected control before the user's decision", result)
	}
	if _, _, err := f.SubmitUserControl(host.Call{}, candidate, func(value any) error {
		original := value.(app.ControlCandidate)
		if !bytes.Equal(mustJSON(t, original), mustJSON(t, candidate)) {
			t.Fatal("confirmation lost the original candidate")
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	reopened, err := testDependencies().Open(root, run.RunID)
	if err != nil {
		t.Fatal(err)
	}
	current, err := reopened.Show()
	if err != nil || len(current.PendingAsks) != 0 || current.Revision != run.Revision+1 {
		t.Fatal("user display changed control acceptance", current.Revision, err)
	}
	var state struct {
		Content workflow.State `json:"content"`
	}
	stateBody, err := os.ReadFile(filepath.Join(root, app.EngineNamespace, run.RunID, "state.json"))
	if err != nil || json.Unmarshal(stateBody, &state) != nil {
		t.Fatal("could not read the original accepted state", err)
	}
	digest, err := candidate.Event.Digest()
	if err != nil || state.Content.Events[string(candidate.Event.ID)].Digest != digest {
		t.Fatal("user display changed the accepted original event including its full reason", err)
	}
}

func TestWorkflowConfirmationRejectsChangedCandidateAndAcceptsUnrelatedProgress(t *testing.T) {
	if testkit.RunNativePackageTest(t) {
		return
	}
	root := t.TempDir()
	f := startAdmittedEngineRun(t, root)
	request, err := f.PrepareControl(app.ControlInput{Request: workflow.ControlAbort})
	if err != nil {
		t.Fatal(err)
	}
	request.Event.Request.Adoption = nil
	_, run, err := submitCLIControlWithHost(t, f, request)
	if err != nil {
		t.Fatal(err)
	}
	candidate, err := f.PrepareControl(app.ControlInput{Ask: 1, Choice: "decline"})
	if err != nil {
		t.Fatal(err)
	}
	path, _, err := app.SaveOriginalPayload(workflowPayloadDirectory(root, run.RunID, "control"), mustJSON(t, candidate))
	if err != nil {
		t.Fatal(err)
	}
	statePath := filepath.Join(root, app.EngineNamespace, run.RunID, "state.json")
	readState := func() workflow.State {
		var saved struct{ Content workflow.State }
		data, err := os.ReadFile(statePath)
		if err != nil {
			t.Fatal(err)
		}
		if err := json.Unmarshal(data, &saved); err != nil {
			t.Fatal(err)
		}
		return saved.Content
	}
	before, err := os.ReadFile(statePath)
	if err != nil {
		t.Fatal(err)
	}
	original := mustJSON(t, candidate)
	confirm, err := confirmSavedFile(path, func(any) error {
		mustWriteCLI(t, path, string(original)+"\n")
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	_, _, confirmationErr := f.SubmitUserControl(host.Call{}, candidate, confirm)
	after, err := os.ReadFile(statePath)
	if err != nil || confirmationErr == nil || !strings.Contains(confirmationErr.Error(), "changed while") || !bytes.Equal(before, after) {
		t.Fatal("changed candidate reused its original approval", confirmationErr, err)
	}
	mustWriteCLI(t, path, string(original))
	abortID := string(candidate.Event.Decide.Request)
	var reset workflow.PendingAsk
	var otherDecision app.ControlCandidate
	confirm, err = confirmSavedFile(path, func(any) error {
		other, err := f.PrepareControl(app.ControlInput{Request: workflow.ControlReset})
		if err != nil {
			return err
		}
		opened, pending, err := submitCLIControlWithHost(t, f, other)
		if err != nil {
			return err
		}
		reset = readState().PendingAsks[opened.RequestID]
		if reset.Control != workflow.ControlReset || reset.RequestID == abortID || reset.Resolved || len(pending.PendingAsks) != 2 {
			t.Fatal("the unrelated request did not leave both controls pending", opened, pending.PendingAsks)
		}
		for i, ask := range pending.PendingAsks {
			if ask.RequestID == abortID {
				otherDecision, err = f.PrepareControl(app.ControlInput{Ask: i + 1, Choice: "decline"})
				return err
			}
		}
		return fmt.Errorf("the original Abort request is no longer pending")
	})
	if err != nil {
		t.Fatal(err)
	}
	accepted, current, err := f.SubmitUserControl(host.Call{}, candidate, confirm)
	if err != nil || accepted.Status != "ACCEPTED" || accepted.Confirmation != "USER_INTERACTION" || accepted.EventID != string(candidate.Event.ID) || accepted.RequestID != abortID ||
		len(current.PendingAsks) != 1 || current.PendingAsks[0].RequestID != reset.RequestID {
		t.Fatal("unrelated progress did not settle exactly the original Abort request", accepted, current.PendingAsks, err)
	}
	state := readState()
	decision := state.Decisions[abortID]
	_, resetDecided := state.Decisions[reset.RequestID]
	if decision.Choice != "decline" || decision.EventID != accepted.EventID || !state.PendingAsks[abortID].Resolved ||
		!reflect.DeepEqual(state.PendingAsks[reset.RequestID], reset) || resetDecided {
		t.Fatal("the original decline changed the unrelated Reset request", decision, state.PendingAsks[reset.RequestID])
	}
	settled := snapshotEngineRunTree(t, root, run.RunID)
	noConfirmation := func(any) error {
		t.Fatal("replay or a settled request opened another confirmation")
		return nil
	}
	replayed, _, err := f.SubmitUserControl(host.Call{}, candidate, noConfirmation)
	if err != nil || !reflect.DeepEqual(replayed, accepted) || !reflect.DeepEqual(settled, snapshotEngineRunTree(t, root, run.RunID)) {
		t.Fatal("replay changed the accepted request or the run", replayed, err)
	}
	if otherDecision.Event.ID == candidate.Event.ID || string(otherDecision.Event.Decide.Request) != abortID {
		t.Fatal("the second candidate did not target the same Abort at a different revision", otherDecision.Event)
	}
	_, _, err = f.SubmitUserControl(host.Call{}, otherDecision, noConfirmation)
	if err == nil || !strings.Contains(err.Error(), workflow.CodeRequestResolved) || !reflect.DeepEqual(settled, snapshotEngineRunTree(t, root, run.RunID)) {
		t.Fatal("an already settled request accepted a second decision", err)
	}
}

func TestCLIStartGeneratesTheRunIDItReports(t *testing.T) {
	if testkit.RunNativePackageTest(t) {
		return
	}
	root := t.TempDir()
	startAdmittedEngineRun(t, root)
	position := hostPermissionProject(t, root)
	intake, _ := savedIntake(t, root)
	var output, stderr bytes.Buffer
	if code := Run("formal-gates", []string{"workflow", "start", "--root", root, "--intake", strconv.Itoa(position)}, IO{Application: testDependencies(), Services: testExecutionServices(), Stdout: &output, Stderr: &stderr}); code != 0 {
		t.Fatal("start without a run id failed", code, stderr.String())
	}
	runID := repliedRun(t, output.String())
	var request app.StartRequest
	if err := readJSONFileInto(filepath.Join(root, app.EngineNamespace, runID, "request.json"), &request); err != nil {
		t.Fatal(err)
	}
	selection := request.IntakeSelection
	if !regexp.MustCompile(`^run-[0-9a-f]{32}$`).MatchString(runID) || request.RunID != runID || selection == nil || selection.IntakeID != intake.IntakeCandidate.IntakeID || selection.Configuration != "仅评审" {
		t.Fatalf("start did not create the reported run from the selected intake: %q %+v", runID, request)
	}
}

func TestConversationStartUsesOnlyTheDisplayedCompleteMaterial(t *testing.T) {
	if testkit.RunNativePackageTest(t) {
		return
	}
	root := t.TempDir()
	startAdmittedEngineRun(t, root)
	saveReviewOnlyConfiguration(t, root)
	cliStartRepo(t, root)
	preview, err := prepareCLIIntakeChoice(t, root, "requirements.md", "", nil, true)
	if err != nil {
		t.Fatal(err)
	}
	_, position, err := app.SaveOriginalPayload(workflowPayloadDirectory(root, "", "intake"), mustJSON(t, preview.IntakeCandidate))
	if err != nil {
		t.Fatal(err)
	}
	var output, stderr bytes.Buffer
	if code := Run("formal-gates", []string{"workflow", "start", "--root", root, "--run-id", "conversation-cli", "--configuration", "仅评审", "--intake", "1"}, IO{Application: testDependencies(), Services: testExecutionServices(), Stdout: &output, Stderr: &stderr}); code != 0 {
		t.Fatal("conversation-authorized CLI startup failed", code, stderr.String())
	}
	var cliRequest app.StartRequest
	if err := readJSONFileInto(filepath.Join(root, app.EngineNamespace, "conversation-cli", "request.json"), &cliRequest); err != nil || cliRequest.IntakeConfirmationReceipt.Confirmation != "conversation" || cliRequest.IntakeConfirmationReceipt.Digest != preview.IntakeCandidate.Digest {
		t.Fatal("CLI startup lost its exact intake or conversation provenance", cliRequest, err)
	}
	preview, err = prepareCLIIntakeChoice(t, root, "requirements.md", "", nil, true)
	if err != nil {
		t.Fatal(err)
	}
	if preview.IntakeCandidate.IntakeID == cliRequest.IntakeConfirmationReceipt.IntakeID {
		t.Fatal("independent startup reused the CLI intake")
	}
	_, position, err = app.SaveOriginalPayload(workflowPayloadDirectory(root, "", "intake"), mustJSON(t, preview.IntakeCandidate))
	if err != nil {
		t.Fatal(err)
	}
	arguments := map[string]any{"root": root, "intake": position, "configuration": "仅评审"}
	before, err := filepath.Glob(filepath.Join(root, app.EngineNamespace, "*", "state.json"))
	if err != nil {
		t.Fatal(err)
	}
	mustWriteCLI(t, filepath.Join(root, "requirements.md"), preview.Content+"\nchanged after display\n")
	result := confirmationCall(t, "select_intake", arguments, false, "cancel", nil)
	after, err := filepath.Glob(filepath.Join(root, app.EngineNamespace, "*", "state.json"))
	if err != nil || result["isError"] != true || !reflect.DeepEqual(before, after) {
		t.Fatal("changed displayed material created a run", result, err)
	}
	mustWriteCLI(t, filepath.Join(root, "requirements.md"), preview.Content)
	elicitations := 0
	result = serveConfirmationCall(t, nil, "select_intake", arguments, true, "cancel", nil, &elicitations)
	runID := startedToolRunID(t, result)
	if elicitations != 0 {
		t.Fatal("startup requested a native form", elicitations)
	}
	var request app.StartRequest
	body, err := os.ReadFile(filepath.Join(root, app.EngineNamespace, runID, "request.json"))
	if err != nil || json.Unmarshal(body, &request) != nil || request.RunID != runID || request.FlowSelection == nil || request.IntakeConfirmationReceipt.Digest != preview.IntakeCandidate.Digest || request.IntakeConfirmationReceipt.Confirmation != "conversation" {
		t.Fatal("started run lost its exact displayed inputs or provenance", request, err)
	}
}

func TestWorkflowConfirmationStartsBindIndependentRunIdentities(t *testing.T) {
	if testkit.RunNativePackageTest(t) {
		return
	}
	root := t.TempDir()
	startAdmittedEngineRun(t, root)
	saveReviewOnlyConfiguration(t, root)
	cliStartRepo(t, root)
	var starts [2]struct {
		id        string
		intake    app.IntakeConfirmationReceipt
		arguments []byte
		err       error
	}
	for i := range starts {
		preview, err := prepareCLIIntakeChoice(t, root, "requirements.md", "", nil, true)
		if err != nil {
			t.Fatal(err)
		}
		_, position, err := app.SaveOriginalPayload(workflowPayloadDirectory(root, "", "intake"), mustJSON(t, preview.IntakeCandidate))
		if err != nil {
			t.Fatal(err)
		}
		starts[i].intake = preview.IntakeCandidate
		starts[i].arguments = mustJSON(t, map[string]any{"root": root, "intake": position, "configuration": "仅评审"})
	}
	if starts[0].intake.IntakeID == starts[1].intake.IntakeID || starts[0].intake.Digest != starts[1].intake.Digest {
		t.Fatal("independent intakes did not preserve the same displayed materials")
	}
	ready := make(chan struct{})
	var workers sync.WaitGroup
	for i := range starts {
		workers.Add(1)
		go func(i int) {
			defer workers.Done()
			<-ready
			result, err := callConfirmationTool("select_intake", starts[i].arguments, IO{Application: testDependencies(), Services: testExecutionServices()}, func(any) error {
				return fmt.Errorf("startup requested a native form")
			}, "", "")
			if err == nil {
				starts[i].id = repliedRun(t, result.(harness.MCPToolResult).Text)
			}
			starts[i].err = err
		}(i)
	}
	close(ready)
	workers.Wait()
	if starts[0].id == "" || starts[1].id == "" || starts[0].id == starts[1].id {
		t.Fatalf("independent confirmations did not bind independent run identities: %+v", starts)
	}
	for _, start := range starts {
		if start.err != nil {
			t.Fatal("independent confirmation could not start its displayed run", start.err)
		}
		var request app.StartRequest
		if err := readJSONFileInto(filepath.Join(root, app.EngineNamespace, start.id, "request.json"), &request); err != nil {
			t.Fatal(err)
		}
		if request.RunID != start.id || request.FlowSelection == nil || request.IntakeConfirmationReceipt.Digest != start.intake.Digest || request.IntakeConfirmationReceipt.IntakeID != start.intake.IntakeID {
			t.Fatal("started run lost its exact displayed identity or intake", request, start.id)
		}
	}
}

func TestWorkflowStartPreservesInstallationAdmissionBeforeRunCreation(t *testing.T) {
	if testkit.RunNativePackageTest(t) {
		return
	}
	root := t.TempDir()
	startAdmittedEngineRun(t, root)
	saveReviewOnlyConfiguration(t, root)
	cliStartRepo(t, root)
	preview, err := prepareCLIIntakeChoice(t, root, "requirements.md", "", nil, true)
	if err != nil {
		t.Fatal(err)
	}
	_, position, err := app.SaveOriginalPayload(workflowPayloadDirectory(root, "", "intake"), mustJSON(t, preview.IntakeCandidate))
	if err != nil {
		t.Fatal(err)
	}
	for _, test := range []struct {
		name, executable, wantError string
	}{
		{name: "registered launcher conversational startup", executable: os.Args[0]},
		{name: "unregistered candidate", executable: filepath.Join(t.TempDir(), "formal-gates"), wantError: "UNREGISTERED_INSTALL"},
	} {
		t.Run(test.name, func(t *testing.T) {
			original := os.Args[0]
			os.Args[0] = test.executable
			t.Cleanup(func() {
				os.Args[0] = original
			})
			before := snapshotEngineRunTree(t, root, "writer-exclusive")
			var output, stderr bytes.Buffer
			startID := "rejected-start"
			if test.wantError == "" {
				startID = "conversation-cli"
			}
			code := Run("formal-gates", []string{"workflow", "start", "--root", root, "--run-id", startID, "--configuration", "仅评审", "--intake", strconv.Itoa(position)}, IO{Application: testDependencies(), Services: testExecutionServices(), Stdout: &output, Stderr: &stderr})
			if test.wantError == "" {
				if code != 0 {
					t.Fatal("registered CLI startup failed", code, stderr.String())
				}
				var request app.StartRequest
				if err := readJSONFileInto(filepath.Join(root, app.EngineNamespace, startID, "request.json"), &request); err != nil || request.IntakeConfirmationReceipt.Confirmation != "conversation" || request.IntakeConfirmationReceipt.Digest != preview.IntakeCandidate.Digest {
					t.Fatal("CLI startup changed the intake binding", request, err)
				}
				return
			}
			if code == 0 || output.Len() != 0 || !strings.Contains(stderr.String(), test.wantError) || !reflect.DeepEqual(before, snapshotEngineRunTree(t, root, "writer-exclusive")) {
				t.Fatal("start lost its original pre-state rejection", code, output.String(), stderr.String())
			}
			if _, err := os.Stat(filepath.Join(root, app.EngineNamespace, "rejected-start")); !os.IsNotExist(err) {
				t.Fatal("rejected start created a run directory", err)
			}
			if test.wantError == "UNREGISTERED_INSTALL" {
				before, err := filepath.Glob(filepath.Join(root, app.EngineNamespace, "*"))
				if err != nil {
					t.Fatal(err)
				}
				result := confirmationCall(t, "select_intake", map[string]any{"root": root, "intake": position, "configuration": "仅评审"}, true, "accept", func(map[string]any) {
					t.Fatal("unregistered candidate opened a confirmation")
				})
				message := result["content"].([]any)[0].(map[string]any)["text"].(string)
				if result["isError"] != true || !strings.Contains(message, "UNREGISTERED_INSTALL") {
					t.Fatal("native capability bypassed installation admission", result)
				}
				after, err := filepath.Glob(filepath.Join(root, app.EngineNamespace, "*"))
				if err != nil || !reflect.DeepEqual(before, after) {
					t.Fatal("unregistered native candidate created a run", after, err)
				}
			}
		})
	}
}

func TestWorkflowConfirmationStartUsesOriginalNativeBaseSelection(t *testing.T) {
	if testkit.RunNativePackageTest(t) {
		return
	}
	root := t.TempDir()
	startAdmittedEngineRun(t, root)
	testkit.WithVCSRunner(root, vcs.ExecRunner{})
	saveReviewOnlyConfiguration(t, root)
	cliGit(t, root, "init", "-q")
	cliGit(t, root, "config", "user.email", "test@example.test")
	cliGit(t, root, "config", "user.name", "Test User")
	cliGit(t, root, "add", "requirements.md")
	cliGit(t, root, "commit", "-q", "-m", "base")
	base := cliGit(t, root, "rev-parse", "HEAD")
	mustWriteCLI(t, filepath.Join(root, "work.txt"), "current work\n")
	cliGit(t, root, "add", "work.txt")
	cliGit(t, root, "commit", "-q", "-m", "current")
	head := cliGit(t, root, "rev-parse", "HEAD")
	cliGit(t, root, "checkout", "-q", "--detach", base)
	mustWriteCLI(t, filepath.Join(root, "other.txt"), "divergent work\n")
	cliGit(t, root, "add", "other.txt")
	cliGit(t, root, "commit", "-q", "-m", "divergent")
	divergent := cliGit(t, root, "rev-parse", "HEAD")
	cliGit(t, root, "checkout", "-q", "--detach", head)
	for _, test := range []struct {
		name, configuration, base, vcs, wantBase, wantVCS, wantInitial, wantError string
	}{
		{name: "current native snapshot", configuration: settings.DefaultConfigurationName, wantBase: head, wantVCS: "git", wantInitial: head},
		{name: "explicit ancestor", configuration: settings.DefaultConfigurationName, base: strings.ToUpper(base), vcs: "GIT", wantBase: base, wantVCS: "git", wantInitial: head},
		{name: "restricted selection still binds base", configuration: "仅评审", base: "not-a-native-identity", vcs: "git", wantError: "invalid git snapshot identity"},
		{name: "invalid native identity", configuration: settings.DefaultConfigurationName, base: "not-a-native-identity", vcs: "git", wantError: "invalid git snapshot identity"},
		{name: "divergent native identity", configuration: settings.DefaultConfigurationName, base: divergent, vcs: "git", wantError: "is not an ancestor of the current snapshot"},
		{name: "unsupported native vcs", configuration: settings.DefaultConfigurationName, base: base, vcs: "unsupported-vcs", wantError: `unsupported VCS "unsupported-vcs"`},
	} {
		t.Run(test.name, func(t *testing.T) {
			before, err := filepath.Glob(filepath.Join(root, app.EngineNamespace, "*", "state.json"))
			if err != nil {
				t.Fatal(err)
			}
			arguments := map[string]any{"root": root, "clarificationComplete": true}
			if test.base != "" {
				arguments["baseSnapshot"] = test.base
			}
			if test.vcs != "" {
				arguments["vcs"] = test.vcs
			}
			result := confirmationCall(t, "precheck_intake", arguments, false, "cancel", nil)
			if test.wantError != "" {
				message := result["content"].([]any)[0].(map[string]any)["text"].(string)
				if result["isError"] != true || !strings.Contains(message, test.wantError) {
					t.Fatal("native selection lost its original error", result, test.wantError)
				}
				after, err := filepath.Glob(filepath.Join(root, app.EngineNamespace, "*", "state.json"))
				if err != nil || !reflect.DeepEqual(before, after) {
					t.Fatal("invalid native selection created a run", after, err)
				}
				return
			}
			intake, position := repliedIntake(t, root, replyText(t, result))
			if shown := strings.Contains(replyText(t, result), "起始版本："+base[:12]); shown != (test.base != "") {
				t.Fatal("the precheck does not show the baseline the user named", replyText(t, result))
			}
			chooseCLIIntake(t, root, &intake.IntakeCandidate, test.configuration)
			if test.base != "" {
				for _, other := range [][]string{{"--base-snapshot", head}, {"--vcs", "svn"}} {
					args := append([]string{"--root", root, "--intake", strconv.Itoa(position), "--run-id", "other-source"}, other...)
					if _, err := runWorkflowStart(args, testIO()); err == nil || !strings.Contains(err.Error(), "precheck again") {
						t.Fatal("startup replaced the source the user selected", other, err)
					}
				}
			}
			result = confirmationCall(t, "select_intake", map[string]any{"root": root, "intake": position}, false, "cancel", nil)
			runID := startedToolRunID(t, result)
			var request app.StartRequest
			if err := readJSONFileInto(filepath.Join(root, app.EngineNamespace, runID, "request.json"), &request); err != nil {
				t.Fatal(err)
			}
			var saved struct {
				Content workflow.State `json:"content"`
			}
			data, err := os.ReadFile(filepath.Join(root, app.EngineNamespace, runID, "state.json"))
			if err != nil || json.Unmarshal(data, &saved) != nil {
				t.Fatal("the original start did not persist its native selection", err)
			}
			if request.BaseSnapshot != test.wantBase || request.VCS != test.wantVCS || saved.Content.BaseSnapshot != test.wantBase || saved.Content.InitialSnapshot != test.wantInitial {
				t.Fatal("the native selection changed between confirmation and its authoritative start", request, saved.Content.BaseSnapshot, saved.Content.InitialSnapshot)
			}
		})
	}
}

func TestWorkflowConfirmationDeliversOnlyTheOriginalPendingNativeAnswer(t *testing.T) {
	if testkit.RunNativePackageTest(t) {
		return
	}
	// Codex applies its own permission policy to the confirmation form, so
	// the form response decides whether the saved answer is delivered.
	root := t.TempDir()
	installed := installConfirmationHosts(t, root, false, "claude", "codex")
	claude, codex := installed["claude"], installed["codex"]
	serve := []string{"--package-root", claude}
	metadata := map[string]any{"x-codex-turn-metadata": map[string]string{"thread_id": "original-controller", "turn_id": "original-turn"}}
	started := serveConfirmationCall(t, serve, "select_intake", map[string]any{"root": root, "intake": hostPermissionProject(t, root), "configuration": "仅评审"}, true, "accept", func(value map[string]any) {
		t.Fatal("startup requested a native confirmation", value)
	}, nil)
	runDirectory := filepath.Join(root, app.EngineNamespace, startedToolRunID(t, started))
	requestPath := filepath.Join(runDirectory, "request.json")
	requestBefore, err := os.ReadFile(requestPath)
	var start app.StartRequest
	if err != nil || json.Unmarshal(requestBefore, &start) != nil || !vcs.SamePath(start.AdmissionTarget, claude) || start.Provider != host.Claude {
		t.Fatal("the fixture did not start from the original Claude installation", start, err)
	}
	for _, tool := range []string{"confirm_control", "confirm_native"} {
		caller := host.Call{Provider: host.Claude, Session: "original-controller"}
		call, _, err := newToolCall(tool, json.RawMessage(`{}`), IO{nativeCall: &caller}, nil, root, codex)
		if err != nil || call.confirmationChannel != host.ConfirmationHostPermission {
			t.Errorf("%s did not use the caller's tool permission with a sibling package: %v", tool, err)
		}
	}
	job := filepath.Join(runDirectory, "jobs", "permission")
	pending := `[{"connection":1,"request_id":"original-permission","status":"pending","method":"session/request_permission","summary":"permission for original operation","toolCall":{"toolCallId":"original-tool","title":"pwsh","rawInput":{"command":"node --check label.mjs","description":"unrelated permission details"}},"options":[{"optionId":"allow-once","name":"Allow once","kind":"allow_once"}]}]`
	writeLiveNativePendingCLI(t, "dsh", filepath.Join(job, "interaction-pending.json"), pending)
	material := prepareNativePermission(t, root, "original-permission")
	var output, stderr bytes.Buffer
	args := []string{"native", "respond", "--decision-file", material}
	code := Run("formal-gates", args, IO{Application: testDependencies(), Services: testExecutionServices(), Stdout: &output, Stderr: &stderr})
	if code == 0 || !strings.Contains(stderr.String(), "NATIVE_CONFIRMATION_UNAVAILABLE") {
		t.Fatal("native CLI approved its own saved answer", args, code, stderr.String())
	}
	arguments := map[string]any{"root": root, "material": material}
	check := func(value map[string]any) {
		var original struct {
			Directory string
			Pending   map[string]any
			Selection struct{ Choice int }
		}
		if err := readJSONFileInto(material, &original); err != nil || original.Pending["request_id"] != "original-permission" || original.Selection.Choice != 1 {
			t.Fatal("native confirmation lost original candidate", original, err)
		}
		if value["title"] != "提交权限决定「Allow once」（请求 original-permission） · pwsh · node --check label.mjs" {
			t.Fatal("native confirmation did not show the bounded original operation", value)
		}
	}
	forms := 0
	result := serveConfirmationCall(t, []string{"--package-root", codex}, "confirm_native", arguments, true, "cancel", check, &forms)
	if result["isError"] != true {
		t.Fatal("cancelled native answer was not stopped", result)
	}
	result = serveConfirmationCall(t, serve, "confirm_native", arguments, true, "accept", func(value map[string]any) {
		check(value)
		writeLiveNativePendingCLI(t, "dsh", filepath.Join(job, "interaction-pending.json"), strings.ReplaceAll(pending, "original-permission", "replacement-permission"))
	}, &forms, metadata)
	if result["isError"] != true {
		t.Fatal("changed pending question reused approval", result)
	}
	if _, err := os.Stat(filepath.Join(job, "interaction-answer.json")); !os.IsNotExist(err) {
		t.Fatal("unconfirmed or replaced native question received an answer", err)
	}
	writeLiveNativePendingCLI(t, "dsh", filepath.Join(job, "interaction-pending.json"), pending)
	result = serveConfirmationCall(t, nil, "confirm_native", arguments, true, "accept", check, &forms, metadata)
	if result["isError"] != false || forms != 3 {
		t.Fatal("native host could not directly deliver its confirmed answer", result, forms)
	}
	var answer map[string]any
	body, err := os.ReadFile(filepath.Join(job, "interaction-answer.json"))
	if err != nil || json.Unmarshal(body, &answer) != nil || answer["request_id"] != "original-permission" || answer["option"] != "allow-once" {
		t.Fatal("native answer changed its original request or choice", answer, err)
	}
	if after, err := os.ReadFile(requestPath); err != nil || !bytes.Equal(after, requestBefore) {
		t.Fatal("confirming through the current host changed the original run registration", err)
	}
	t.Logf("%d actual confirmation forms retained request %s and the run's %s registration", forms, answer["request_id"], start.Provider)
}

func TestWorkflowConfirmationReopensOriginalDismissedForm(t *testing.T) {
	if testkit.RunNativePackageTest(t) {
		return
	}
	root := t.TempDir()
	serve := []string{"--root", root, "--package-root", installConfirmationHost(t, root, "dsh")}
	transcript := filepath.Join(t.TempDir(), "original.jsonl")
	mustWriteCLI(t, transcript, "{}\n")
	policy := filepath.Join(filepath.Dir(transcript), "policy.json")
	mustWriteCLI(t, policy, string(mustJSON(t, map[string]any{"session": "dsh-owner", "transcript": transcript, "mode": "danger-full-access", "pid": os.Getpid()})))
	parent := map[string]any{
		"formal-gates/owner":                 app.OwnerBinding{Provider: host.DeepSeek, Session: "dsh-owner", Transcript: transcript},
		"formal-gates/native-command-source": map[string]string{"policy": policy},
	}
	started := serveConfirmationCall(t, serve, "select_intake", map[string]any{
		"root": root, "intake": hostPermissionProject(t, root), "configuration": "仅评审",
	}, false, "", nil, nil, parent)
	run := filepath.Join(root, app.EngineNamespace, startedToolRunID(t, started))
	pending := map[string]string{}
	for _, id := range []string{"a", "b"} {
		path := filepath.Join(run, "jobs", id, "interaction-pending.json")
		body := fmt.Sprintf(`[{"connection":7,"request_id":%q,"method":"item/tool/requestUserInput","status":"pending","questions":[{"id":"label","question":%q,"options":[{"label":"North dock"},{"label":"Blue box"}],"isOther":true}]}]`, id, "Choose for "+id)
		writeLiveNativePendingCLI(t, "codex", path, body)
		pending[path] = body
	}
	presented := []string{}
	if changed, err := harness.RelayNativeInteractions(run, "original-host", nil, func(value any) error {
		form := value.(*harness.Form)
		presented = append(presented, form.Message)
		form.Action, form.HostAction = "cancel", "cancel"
		return nil
	}, nil); changed || !errors.Is(err, harness.ErrNativeFormDismissed) || !reflect.DeepEqual(presented, []string{"Choose for a", "Choose for b"}) {
		t.Fatal("closing one question blocked or replaced the other original question", changed, err, presented)
	}
	checkQuestions := func(ids ...string) {
		t.Helper()
		var output, diagnostics bytes.Buffer
		if code := harness.NativeShow(run, &output, &diagnostics); code != 0 {
			t.Fatal("list dismissed questions", code, diagnostics.String())
		}
		if strings.Contains(output.String(), `"dismissed":`) || strings.Contains(output.String(), `"material":`) {
			t.Fatal("native show exposed reopening data")
		}
		var views []struct {
			Question  int
			Questions []struct{ Text string }
		}
		if err := json.Unmarshal(output.Bytes(), &views); err != nil || len(views) != len(ids) {
			t.Fatal("read original questions", err, output.String())
		}
		for i, id := range ids {
			if views[i].Question != i+1 || len(views[i].Questions) != 1 || views[i].Questions[0].Text != "Choose for "+id {
				t.Fatal("the displayed position did not follow the original question", id, views)
			}
		}
	}
	ids := []string{"a", "b"}
	var secondItem string
	note := "  本人备注\nsecond line  "
	next := map[string]any{"root": root}
	for index, id := range ids {
		checkQuestions(ids[index:]...)
		closed := serveToolCall(t, serve, "drive", next, true, func(request any, params map[string]any) (any, map[string]any) {
			t.Fatal("ordinary drive reopened a dismissed question", params)
			return nil, nil
		}, parent)
		waiting := replyText(t, closed)
		work := replyWork(waiting)
		if len(work) != len(ids)-index {
			t.Fatal("lost a dismissed question", work)
		}
		reply := reopenDecisionReply(t, waiting, "")
		if index == 0 {
			secondItem = work[1].item
			if secondItem == "" || secondItem == reply["item"] {
				t.Fatal("dismissed questions need separate items", work)
			}
		} else if reply["item"] != secondItem {
			t.Fatal("renumbering changed the second question's identity", reply)
		}
		drive := map[string]any{"root": root, "reply": reply}
		shown := serveToolCall(t, serve, "drive", drive, true, func(_ any, params map[string]any) (any, map[string]any) {
			t.Fatal("the form opened before its question was shown", params)
			return nil, nil
		}, parent)
		var statuses []map[string]any
		if err := readJSONFileInto(filepath.Join(run, "jobs", id, "interaction-status.json"), &statuses); err != nil || !reflect.DeepEqual(statuses, []map[string]any{
			{"connection": float64(7), "request_id": id, "method": "item/tool/requestUserInput", "status": "form-dismissed"},
			{"connection": float64(7), "request_id": id, "method": "item/tool/requestUserInput", "status": "form-reopened"},
		}) {
			t.Fatal("reopening lost original interaction history", statuses, err)
		}
		repeated := serveToolCall(t, serve, "drive", drive, false, nil, parent)
		if !strings.Contains(replyText(t, repeated), "这项工作已处理或依据已变化，答复未提交") {
			t.Fatal("accepted a form that was no longer dismissed", repeated)
		}
		task := showTask(t, replyText(t, shown))
		if !strings.Contains(task.text, "Choose for "+id) {
			t.Fatal("the wrong native question was shown", shown)
		}
		drive["reply"] = map[string]any{"item": task.item}
		result := serveToolCall(t, serve, "drive", drive, true, func(request any, params map[string]any) (any, map[string]any) {
			if params["message"] != workerInputFormTitle {
				t.Fatal("the form carried the question body", params)
			}
			properties := params["requestedSchema"].(map[string]any)["properties"].(map[string]any)
			choices := properties["choice"].(map[string]any)["enum"]
			if !reflect.DeepEqual(choices, []any{"1", "2"}) || properties["choice-text"] == nil {
				t.Fatal("original choice and note fields were not presented together", params)
			}
			return request, map[string]any{"action": "accept", "content": map[string]any{"choice": "2", "choice-text": note}}
		}, parent)
		var answer map[string]any
		path := filepath.Join(run, "jobs", id, "interaction-answer.json")
		if err := readJSONFileInto(path, &answer); err != nil || result["isError"] != false || answer["request_id"] != id || answer["connection"] != float64(7) ||
			!reflect.DeepEqual(answer["answers"], map[string]any{"label": map[string]any{"answers": []any{"Blue box", note}}}) {
			t.Fatal("original answer binding, option or note changed", result, answer, err)
		}
		next["reply"] = map[string]any{"item": showTask(t, replyText(t, result)).item}
	}
	for path, expected := range pending {
		if body, err := os.ReadFile(path); err != nil || string(body) != expected {
			t.Fatal("native form presentation changed the original pending bytes", path, string(body), err)
		}
	}
}

func TestManualNativeAnswersRejectBusinessQuestions(t *testing.T) {
	if testkit.RunNativePackageTest(t) {
		return
	}
	root := t.TempDir()
	serve := []string{"--package-root", installConfirmationHost(t, root, "dsh")}
	started := serveConfirmationCall(t, serve, "select_intake", map[string]any{
		"root": root, "intake": hostPermissionProject(t, root), "configuration": "仅评审",
	}, false, "", nil, nil)
	run := filepath.Join(root, app.EngineNamespace, startedToolRunID(t, started))
	job := filepath.Join(run, "jobs", "business-question")
	pendingPath := filepath.Join(job, "interaction-pending.json")
	const pending = `[{"connection":7,"request_id":"demo-question","method":"item/tool/requestUserInput","status":"pending","questions":[{"id":"label","question":"Choose the demonstration label","isOther":true,"options":[{"label":"North dock"},{"label":"Blue box"}]}]}]`
	writeLiveNativePendingCLI(t, "codex", pendingPath, pending)
	directory, err := harness.NativeRequestPayloadDirectory(run, 1)
	if err != nil {
		t.Fatal(err)
	}
	decisions := filepath.Join(directory, "decisions")
	answerPath := filepath.Join(job, "interaction-answer.json")
	const rejection = "only accepts permission requests"
	save := filepath.Join(root, "decision.json")
	for _, selection := range [][]string{{"--cancel", "--save-decision", save}, {"--choice", "2"}} {
		args := append([]string{"native", "respond", "--root", root, "--question", "1"}, selection...)
		var output, stderr bytes.Buffer
		code := Run("formal-gates", args, IO{Application: testDependencies(), Services: testExecutionServices(), Stdout: &output, Stderr: &stderr})
		if code == 0 || !strings.Contains(stderr.String(), rejection) {
			t.Error("business question accepted a manual answer", args, code, stderr.String())
		}
	}
	if _, err := os.Stat(save); !os.IsNotExist(err) {
		t.Error("manual preparation wrote an exact decision file", err)
	}
	if paths, err := app.OriginalPayloadPaths(decisions); err != nil || len(paths) != 0 {
		t.Fatal("manual preparation saved a business decision", paths, err)
	}
	var records []map[string]any
	if err := readJSONFileInto(pendingPath, &records); err != nil {
		t.Fatal(err)
	}
	candidate := map[string]any{
		"directory": job, "pending": records[0],
		"selection": map[string]any{"responses": []any{map[string]any{"choices": []int{2}, "text": "Original note"}}},
	}
	material, _, err := app.SaveOriginalCandidate(decisions, candidate)
	if err != nil {
		t.Fatal(err)
	}
	requireRejectedNativeDecision(t, serve, root, filepath.Base(run), material, rejection)
	if _, err := os.Stat(answerPath); !os.IsNotExist(err) {
		t.Fatal("manual answer reached the worker", err)
	}
	if current, err := os.ReadFile(pendingPath); err != nil || string(current) != pending {
		t.Fatal("manual answer changed the original pending question", err)
	}
}

func TestNativePermissionRequiresOfferedChoiceAtSubmission(t *testing.T) {
	if testkit.RunNativePackageTest(t) {
		return
	}
	root := t.TempDir()
	startAdmittedEngineRun(t, root)
	const run = "writer-exclusive"
	material := permissionScopeMaterial(t, root, run)
	decision, err := harness.ReadNativeDecisionMaterial(material)
	if err != nil {
		t.Fatal(err)
	}
	decision.Selection.Choice = 2
	unoffered, _, err := app.SaveOriginalCandidate(filepath.Dir(material), decision.NativeAnswerCandidate)
	if err != nil {
		t.Fatal(err)
	}
	requireRejectedNativeDecision(t, nil, root, run, unoffered, "select an original displayed option")
	if _, err := os.Stat(filepath.Join(decision.Directory, "interaction-answer.json")); !os.IsNotExist(err) {
		t.Fatal("unoffered permission choice reached the worker", err)
	}
}

func requireRejectedNativeDecision(t *testing.T, serve []string, root, run, material, rejection string) {
	t.Helper()
	arguments := map[string]any{"root": root, "run": 1, "material": material}
	var output, stderr bytes.Buffer
	streams := IO{Application: testDependencies(), Services: testExecutionServices(), Stdout: &output, Stderr: &stderr}
	call := &toolCall{serveRoot: root, IO: streams}
	if scope := call.scope("confirm_native", mustJSON(t, arguments), host.Call{}); !strings.HasSuffix(scope, "\x00"+run) {
		t.Fatal("request routing consumed the answer before submission", scope, run)
	}
	result := serveToolCall(t, serve, "confirm_native", arguments, true, func(id any, params map[string]any) (any, map[string]any) {
		t.Fatal("invalid decision triggered a confirmation", params)
		return nil, nil
	})
	if result["isError"] != true || !strings.Contains(fmt.Sprint(result["content"]), rejection) {
		t.Fatal("MCP did not reject the saved decision", result)
	}
	streams.confirmation = func(value any) error {
		t.Fatal("invalid decision triggered a CLI confirmation", value)
		return nil
	}
	if code := Run("formal-gates", []string{"native", "respond", "--decision-file", material}, streams); code == 0 || !strings.Contains(stderr.String(), rejection) {
		t.Fatal("CLI did not reject the saved decision", code, stderr.String())
	}
}

func TestStartPackageRootSelectsRegisteredHost(t *testing.T) {
	if testkit.RunNativePackageTest(t) {
		return
	}
	clearHostEnv(t)
	root := t.TempDir()
	source := writeInstallSource(t, "source")
	if err := os.Remove(filepath.Join(source, "prompts", "actions", "sample-action.md")); err != nil {
		t.Fatal(err)
	}
	for _, id := range prompts.RequiredActionIDs {
		mustWriteCLI(t, filepath.Join(source, "prompts", "actions", id+".md"), id+" instructions\n")
	}
	for _, platform := range []string{"claude", "codex"} {
		var stdout, stderr bytes.Buffer
		if code := runInstalledFixture(t, []string{"install", "--source", source, "--host", platform, "--scope", "global", "--force"}, IO{Application: testDependencies(), Services: testExecutionServices(), Stdout: &stdout, Stderr: &stderr}); code != 0 {
			t.Fatalf("install %s failed (rc=%d): %s%s", platform, code, stdout.String(), stderr.String())
		}
		stdout.Reset()
		stderr.Reset()
		if code := runInstalledFixture(t, []string{"install", "--source", source, "--host", platform, "--scope", "global", "--bootstrap"}, IO{Application: testDependencies(), Services: testExecutionServices(), Stdout: &stdout, Stderr: &stderr}); code != 0 {
			t.Fatalf("bootstrap %s failed (rc=%d): %s%s", platform, code, stdout.String(), stderr.String())
		}
	}
	home, err := os.UserHomeDir()
	if err != nil {
		t.Fatal(err)
	}
	original := os.Args[0]
	os.Args[0] = filepath.Join(home, ".local", "bin", installTestBinaryName())
	t.Cleanup(func() {
		os.Args[0] = original
	})
	codexTarget := filepath.Join(home, ".codex", "skills", "formal-gates")
	saveReviewOnlyConfiguration(t, root)
	cliStartRepo(t, root)
	mustWriteCLI(t, filepath.Join(root, "requirements.md"), cliStructuredRequirement("Engine admission selects the installed package root.")+"\n## 方案\n\nUse the installed package root.\n")
	preview, err := prepareCLIIntakeChoice(t, root, "requirements.md", "", nil, true)
	if err != nil {
		t.Fatal(err)
	}
	_, position, err := app.SaveOriginalPayload(workflowPayloadDirectory(root, "", "intake"), mustJSON(t, preview.IntakeCandidate))
	if err != nil {
		t.Fatal(err)
	}
	arguments := mustJSON(t, map[string]any{"root": root, "intake": position, "configuration": "仅评审"})
	confirm := func(any) error {
		return nil
	}
	if _, err := callConfirmationTool("select_intake", arguments, IO{Application: testDependencies(), Services: testExecutionServices()}, confirm, "", ""); err == nil || !strings.Contains(err.Error(), "conflicting active registry records") {
		t.Fatalf("shared launcher admission did not conflict: %v", err)
	}
	admission, err := installation.ResolveEngineAdmission(root, codexTarget)
	if err != nil || admission.Provider != "codex" {
		t.Fatalf("package root did not select the codex record: %+v %v", admission, err)
	}
	// Without a package root the calling host's own identity selects its record.
	var codexKeys []string
	for _, descriptor := range host.All() {
		if descriptor.ID == host.Codex {
			codexKeys = descriptor.EnvironmentKeys
		}
	}
	if len(codexKeys) == 0 {
		t.Fatal("codex declares no environment identity keys")
	}
	for _, key := range codexKeys {
		t.Setenv(key, "1")
	}
	if admission, err := installation.ResolveEngineAdmission(root, ""); err != nil || admission.Provider != "codex" {
		t.Fatalf("calling host did not select its own record: %+v %v", admission, err)
	}
	clearHostEnv(t)
	if _, err := callConfirmationTool("select_intake", arguments, IO{Application: testDependencies(), Services: testExecutionServices()}, confirm, "", codexTarget); err != nil && strings.Contains(err.Error(), "conflicting active registry records") {
		t.Fatalf("package root admission still conflicts: %v", err)
	}
	newRoot := t.TempDir()
	testkit.ConfigureNativePaths(t, newRoot, "codex")
	metadata := map[string]any{"x-codex-turn-metadata": map[string]string{"thread_id": "aaaaaaaa-1111-4111-8111-111111111111", "turn_id": "original-turn"}}
	configured, err := settings.Load(newRoot, home)
	if err != nil {
		t.Fatal(err)
	}
	codexHome, err := harness.NativeConfigRoot(host.Codex, configured.Values)
	if err != nil {
		t.Fatal(err)
	}
	writeStartControllerRollout(t, codexHome, host.Call{Session: "aaaaaaaa-1111-4111-8111-111111111111", Turn: "original-turn"})
	started := serveConfirmationCall(t, nil, "select_intake", map[string]any{"root": newRoot, "intake": hostPermissionProject(t, newRoot), "configuration": "仅评审"}, false, "", nil, nil, metadata)
	runID := startedToolRunID(t, started)
	var request app.StartRequest
	if err := readJSONFileInto(filepath.Join(newRoot, app.EngineNamespace, runID, "request.json"), &request); err != nil || request.Provider != host.Codex || request.InstalledTargetIdentity != admission.RecordID || !vcs.SamePath(request.AdmissionTarget, codexTarget) {
		t.Fatal("startup without package flags did not persist the current host's exact installation", request, err)
	}
	t.Logf("startup without package flags admitted %s using the caller's %s registration", runID, request.Provider)
}

// installConfirmationHost installs the named host at project scope the way its
// launcher registers it and returns the installed package target; the fixture
// keeps the registered launcher as the process identity for later engine opens.
func installConfirmationHost(t *testing.T, root, hostName string, nativeLauncher ...bool) string {
	t.Helper()
	return installConfirmationHosts(t, root, len(nativeLauncher) != 0 && nativeLauncher[0], hostName)[hostName]
}

func installConfirmationHosts(t *testing.T, root string, nativeLauncher bool, hostNames ...string) map[string]string {
	t.Helper()
	clearHostEnv(t)
	source := writeInstallSource(t, "Host permission fixture")
	if err := os.Remove(filepath.Join(source, "prompts", "actions", "sample-action.md")); err != nil {
		t.Fatal(err)
	}
	for _, id := range prompts.RequiredActionIDs {
		mustWriteCLI(t, filepath.Join(source, "prompts", "actions", id+".md"), id+" instructions\n")
	}
	home, err := os.UserHomeDir()
	if err != nil {
		t.Fatal(err)
	}
	t.Setenv("LOCALAPPDATA", filepath.Join(home, "AppData", "Local"))
	t.Setenv("APPDATA", filepath.Join(home, "AppData", "Roaming"))
	executable, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	original := os.Args[0]
	os.Args[0] = filepath.Join(home, ".local", "bin", installTestBinaryName())
	if nativeLauncher && runtime.GOOS == "windows" {
		os.Args[0] = filepath.Join(os.Getenv("LOCALAPPDATA"), "formal-gates", "bin", "formal-gates.exe")
	}
	t.Cleanup(func() {
		os.Args[0] = original
	})
	path := filepath.Join(root, ".gates", "config.json")
	values := map[string]any{}
	if data, err := os.ReadFile(path); err == nil {
		if err := json.Unmarshal(data, &values); err != nil {
			t.Fatal(err)
		}
	} else if !os.IsNotExist(err) {
		t.Fatal(err)
	}
	targets := make(map[string]string, len(hostNames))
	for _, hostName := range hostNames {
		option := installation.InstallOptions{Source: source, Host: hostName, Scope: "project", Project: root, BinaryTarget: os.Args[0], Force: true}
		report, err := installation.Install(option)
		if err != nil {
			t.Fatal(err)
		}
		targets[hostName] = report.Targets[0].TargetPath
		option.Bootstrap = true
		if _, err := installation.Install(option); err != nil {
			t.Fatal(err)
		}
		// Freeze native paths inside the test installation.
		native := testkit.NativeFixturePaths(t, hostName, nativefixture.Options{Executable: executable, Home: home, ScriptDir: filepath.Dir(path)})
		for field, value := range native {
			values[field] = value
		}
	}
	data, err := json.Marshal(values)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, data, 0o600); err != nil {
		t.Fatal(err)
	}
	return targets
}

// hostPermissionProject returns a project whose saved intake already has the
// user's choice of a startable configuration.
func hostPermissionProject(t *testing.T, root string) (position int) {
	t.Helper()
	position = unselectedIntake(t, root)
	intake, _ := savedIntake(t, root)
	chooseCLIIntake(t, root, &intake.IntakeCandidate, "")
	return position
}

// unselectedIntake returns a committed project with a startable configuration
// and a saved intake the user has not chosen a configuration for.
func unselectedIntake(t *testing.T, root string) (position int) {
	t.Helper()
	saveReviewOnlyConfiguration(t, root)
	mustWriteCLI(t, filepath.Join(root, "requirements.md"), cliStructuredRequirement("Confirm through the host permission gate.")+"\n## 方案\n\nRecord the confirming channel with the run.\n")
	cliStartRepo(t, root)
	preview, err := app.PrepareIntake(root, "requirements.md", "", nil, true)
	if err != nil {
		t.Fatal(err)
	}
	if err := app.CompleteIntakeClarification(&preview.IntakeCandidate); err != nil {
		t.Fatal(err)
	}
	if err := app.IdentifyIntake(&preview.IntakeCandidate); err != nil {
		t.Fatal(err)
	}
	_, position, err = app.SaveOriginalPayload(workflowPayloadDirectory(root, "", "intake"), mustJSON(t, preview.IntakeCandidate))
	if err != nil {
		t.Fatal(err)
	}
	return position
}

// Startup on a permission-gate host uses the same conversation provenance
// regardless of whether the connection advertises forms.
func TestConversationStartOnPermissionHostSkipsElicitation(t *testing.T) {
	if testkit.RunNativePackageTest(t) {
		return
	}
	for _, capability := range []bool{false, true} {
		root := t.TempDir()
		target := installConfirmationHost(t, root, "devin")
		position := hostPermissionProject(t, root)
		elicitation := 0
		result := serveConfirmationCall(t, []string{"--package-root", target}, "select_intake", map[string]any{"root": root, "intake": position, "configuration": "仅评审"}, capability, "accept", nil, &elicitation)
		if result["isError"] != false {
			t.Fatalf("permission-gate start failed with capability=%v: %v", capability, result)
		}
		if elicitation != 0 {
			t.Fatalf("permission-gate start emitted %d elicitation requests with capability=%v", elicitation, capability)
		}
		runID := repliedRun(t, replyText(t, result))
		var request app.StartRequest
		if err := readJSONFileInto(filepath.Join(root, app.EngineNamespace, runID, "request.json"), &request); err != nil || request.IntakeConfirmationReceipt.Confirmation != "conversation" {
			t.Fatalf("start request lost the conversation source: %+v %v", request, err)
		}
		f, err := testDependencies().Open(root, runID)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := f.Drive(); err != nil {
			t.Fatal(err)
		}
		var state struct {
			Content workflow.State `json:"content"`
		}
		body, err := os.ReadFile(filepath.Join(root, app.EngineNamespace, runID, "state.json"))
		if err != nil || json.Unmarshal(body, &state) != nil || state.Content.IntakeReceipt == nil || state.Content.IntakeReceipt.Confirmation.Confirmation != "conversation" {
			t.Fatalf("run state lost the conversation intake source: %+v %v", state.Content.IntakeReceipt, err)
		}
	}
}

// Native answers retain host permission behavior. Protected workflow controls
// require a direct user action independently of that ordinary permission mode.
func TestHostPermissionConfirmControlAndNativeAnswer(t *testing.T) {
	if testkit.RunNativePackageTest(t) {
		return
	}
	for _, platform := range []string{"devin", "dsh"} {
		t.Run(platform, func(t *testing.T) {
			checkHostPermissionConfirmControlAndNativeAnswer(t, platform)
		})
	}
}

func TestHostPermissionContractsPreserveNativeAnswerAndProtectedControls(t *testing.T) {
	if testkit.RunNativePackageTest(t) {
		return
	}
	for _, platform := range []string{"claude", "cursor", "zcode", "workbuddy"} {
		t.Run(platform, func(t *testing.T) {
			checkHostPermissionConfirmControlAndNativeAnswer(t, platform)
		})
	}
}

func checkHostPermissionConfirmControlAndNativeAnswer(t *testing.T, platform string) {
	t.Helper()
	root := t.TempDir()
	target := installConfirmationHost(t, root, platform)
	position := hostPermissionProject(t, root)
	elicitation := 0
	result := serveConfirmationCall(t, []string{"--package-root", target}, "select_intake", map[string]any{"root": root, "intake": position, "configuration": "仅评审"}, false, "accept", nil, &elicitation)
	if result["isError"] != false {
		t.Fatalf("permission-gate start failed: %v", result)
	}
	runID := repliedRun(t, replyText(t, result))
	f, err := testDependencies().Open(root, runID)
	if err != nil {
		t.Fatal(err)
	}
	directory := filepath.Join(root, app.EngineNamespace, runID)
	job := filepath.Join(directory, "jobs", "interaction")
	if err := os.MkdirAll(job, 0o700); err != nil {
		t.Fatal(err)
	}
	writeLiveNativePendingCLI(t, "dsh", filepath.Join(job, "interaction-pending.json"), `[{"connection":1,"method":"session/request_permission","options":[{"optionId":"allow-once","name":"Allow once","kind":"allow_once"}],"request_id":"41","status":"pending"}]`)
	material := prepareNativePermission(t, root, "41")
	result = serveConfirmationCall(t, []string{"--package-root", target}, "confirm_native", map[string]any{"root": root, "run": 1, "material": material}, false, "accept", nil, &elicitation)
	if result["isError"] != false {
		t.Fatalf("permission-gate native answer failed: %v", result)
	}
	var answer map[string]any
	if err := readJSONFileInto(filepath.Join(job, "interaction-answer.json"), &answer); err != nil || answer["request_id"] != "41" || answer["option"] != "allow-once" || answer["confirmation"] != "host-permission" {
		t.Fatalf("delivered native answer lost the host-permission source: %v %v", answer, err)
	}
	request, err := f.PrepareControl(app.ControlInput{Request: workflow.ControlAbort})
	if err != nil {
		t.Fatal(err)
	}
	request.Event.Request.Adoption = nil
	if _, pending, err := submitCLIControlWithHost(t, f, request); err != nil || len(pending.PendingAsks) != 1 {
		t.Fatal("control request did not create its Ask", pending, err)
	}
	candidate, err := f.PrepareControl(app.ControlInput{Ask: 1, Choice: "decline"})
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err := app.SaveOriginalPayload(workflowPayloadDirectory(root, runID, "control"), mustJSON(t, candidate)); err != nil {
		t.Fatal(err)
	}
	arguments := map[string]any{"root": root, "run": 1, "candidate": 1}
	beforeRequest := snapshotEngineRunTree(t, root, runID)
	result = serveConfirmationCall(t, []string{"--package-root", target}, "confirm_control", arguments, false, "accept", nil, &elicitation)
	explainedControl(t, result, candidate)
	if !reflect.DeepEqual(beforeRequest, snapshotEngineRunTree(t, root, runID)) {
		t.Fatalf("host permission changed protected control before its explanation: %v", result)
	}
	// After the explanation, the permitted call still needs the user's own
	// decision in a real form; a connection without one cannot decide it.
	result = serveConfirmationCall(t, []string{"--package-root", target}, "confirm_control", arguments, false, "accept", nil, &elicitation)
	if text := replyText(t, result); !strings.Contains(text, "主对话的原生会话身份") || !reflect.DeepEqual(beforeRequest, snapshotEngineRunTree(t, root, runID)) {
		t.Fatalf("host permission approved protected control: %v", result)
	}
	if _, _, err := submitCLIControlWithHost(t, f, candidate); err != nil {
		t.Fatal("direct user could not decide the original protected control", err)
	}
	var state struct {
		Content workflow.State `json:"content"`
	}
	body, err := os.ReadFile(filepath.Join(directory, "state.json"))
	if err != nil || json.Unmarshal(body, &state) != nil {
		t.Fatal(err)
	}
	confirmed := 0
	for _, record := range state.Content.Events {
		if record.Acceptance.Confirmation == "USER_INTERACTION" {
			confirmed++
		}
		if record.Acceptance.Confirmation == "host-permission" {
			t.Fatal("ordinary host permission was recorded as protected user approval")
		}
	}
	if confirmed != 1 {
		t.Fatalf("control decision lost its direct-user source: %d acceptances", confirmed)
	}
	before := snapshotEngineRunTree(t, root, runID)
	result = serveConfirmationCall(t, []string{"--package-root", target}, "confirm_control", arguments, false, "accept", nil, &elicitation)
	if result["isError"] != false {
		t.Fatalf("replayed control submit failed: %v", result)
	}
	if after := snapshotEngineRunTree(t, root, runID); !reflect.DeepEqual(before, after) {
		t.Fatal("replayed host-permission control changed the run")
	}
	if elicitation != 0 {
		t.Fatalf("permission-gate tools emitted %d elicitation requests", elicitation)
	}
}

// Conversational startup does not depend on a host form capability. The
// persisted receipt records its source without asserting native approval.
func TestConversationStartDoesNotRequestNativeConfirmation(t *testing.T) {
	if testkit.RunNativePackageTest(t) {
		return
	}
	root := t.TempDir()
	target := installConfirmationHost(t, root, "codex")
	position := hostPermissionProject(t, root)
	elicitations := 0
	result := serveConfirmationCall(t, []string{"--package-root", target}, "select_intake", map[string]any{"root": root, "intake": position, "configuration": "仅评审"}, false, "cancel", nil, &elicitations)
	if result["isError"] != false || elicitations != 0 {
		t.Fatalf("conversation-authorized startup requested a native confirmation: %v forms=%d", result, elicitations)
	}
	runID := repliedRun(t, replyText(t, result))
	var request app.StartRequest
	if err := readJSONFileInto(filepath.Join(root, app.EngineNamespace, runID, "request.json"), &request); err != nil || request.IntakeConfirmationReceipt.Confirmation != "conversation" {
		t.Fatal("start receipt must record conversation provenance", request, err)
	}
}

// A serve started with -root owns that project directory: a confirmation call
// that omits its own root still displays and starts the serve's project.
func TestWorkflowServeRootSuppliesOmittedProjectRoot(t *testing.T) {
	if testkit.RunNativePackageTest(t) {
		return
	}
	root := t.TempDir()
	startAdmittedEngineRun(t, root)
	saveReviewOnlyConfiguration(t, root)
	cliStartRepo(t, root)
	preview, err := prepareCLIIntakeChoice(t, root, "requirements.md", "", nil, true)
	if err != nil {
		t.Fatal(err)
	}
	_, position, err := app.SaveOriginalPayload(workflowPayloadDirectory(root, "", "intake"), mustJSON(t, preview.IntakeCandidate))
	if err != nil {
		t.Fatal(err)
	}
	result := serveConfirmationCall(t, []string{"--root", root}, "select_intake", map[string]any{"intake": position, "configuration": "仅评审"}, false, "cancel", nil, nil)
	runID := startedToolRunID(t, result)
	var request app.StartRequest
	if err := readJSONFileInto(filepath.Join(root, app.EngineNamespace, runID, "request.json"), &request); err != nil || request.RunID != runID {
		t.Fatal("omitted call root did not persist the run in the serve's project", request, err)
	}
	if _, err := os.Stat(filepath.Join(root, app.EngineNamespace, runID, "state.json")); err != nil {
		t.Fatal("the serve's project did not receive its run", err)
	}
}
