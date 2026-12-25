package cli

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"
	"unicode/utf8"

	"formal-gates/internal/app"
	"formal-gates/internal/engine/testkit"
	"formal-gates/internal/engine/workflow"
	"formal-gates/internal/harness"
	"formal-gates/internal/host"
)

const claudeReadLimit = 4 * 1024 * 1024

func workflowResponseCaller(t *testing.T, provider string, raw json.RawMessage) host.Call {
	t.Helper()
	source, err := host.DecodeCallSource(raw)
	if err != nil {
		t.Fatal(err)
	}
	metadata := json.RawMessage(`{"claudecode/toolUseId":"original-call"}`)
	if provider == host.Codex {
		metadata = json.RawMessage(`{"x-codex-turn-metadata":{"thread_id":"parent","turn_id":"original-turn"},"callId":"original-call"}`)
	}
	caller, err := host.ReadCall(metadata, source)
	if err != nil || caller.Provider != provider {
		t.Fatalf("original caller was lost: %+v %v", caller, err)
	}
	return caller
}

// scriptCall is a call a host script makes beside the conversation.
var scriptCall = workflowProgramCall{Tool: host.WorkerTool, Arguments: json.RawMessage(`{"operation":"operations"}`)}

func savedResponse(t *testing.T, value any) (payload workflowNativePayload) {
	t.Helper()
	var body bytes.Buffer
	for _, path := range value.(workflowNativeResult).Payloads {
		part, err := os.ReadFile(path)
		if err != nil || len(part) > claudeReadLimit || !utf8.Valid(part) {
			t.Fatal("native read exceeds its byte or UTF-8 contract", len(part), err)
		}
		body.Write(part)
	}
	if err := json.Unmarshal(body.Bytes(), &payload); err != nil {
		t.Fatal(err)
	}
	return payload
}

func TestClaudeScriptReplyKeepsFactsTextAndFailure(t *testing.T) {
	root := t.TempDir()
	var responses workflowNativeResponses
	t.Cleanup(func() { _ = responses.close() })
	facts := workflowHostFacts{
		Operations:         []workflowHostOperation{{Request: workflowHostRequest{Prompt: strings.Repeat("原始派发内容\n", 20000)}}},
		FeedbackDeliveries: []workflowFeedbackDelivery{{Feedback: strings.Repeat("当前问题、影响和建议改法\n", 20000), ConfirmationMarker: "original-marker"}},
	}
	original := harness.MCPToolResult{Text: strings.Repeat("当前问题\n", 20000), Program: facts}
	want := mustJSON(t, facts)
	for _, callErr := range []error{nil, errors.New("original continuation failure")} {
		for _, inputRoot := range []string{"", ".", "child", root} {
			caller := workflowResponseCaller(t, host.Claude, json.RawMessage(`{"session":"original-parent"}`))
			caller.Workspace = inputRoot
			value, err := responses.present(original, callErr, scriptCall, caller)
			if err != nil {
				t.Fatal(err)
			}
			reference := value.(workflowNativeResult)
			if wire := mustJSON(t, value); len(wire) > 1024 || bytes.Contains(wire, []byte("operations")) || bytes.Contains(wire, []byte("当前问题")) {
				t.Fatal("the reference contains variable workflow payload", string(wire))
			}
			if filepath.Dir(reference.Payloads[0]) != responses.directory || !filepath.IsAbs(reference.Payloads[0]) {
				t.Fatal("response escaped its connection lifetime", reference.Payloads[0])
			}
			payload, failure := savedResponse(t, value), ""
			if callErr != nil {
				failure = callErr.Error()
			}
			if !bytes.Equal(payload.Result, want) || payload.Text != original.Text || payload.Error != failure {
				t.Fatal("the script lost its facts, the text or the failure", payload.Error)
			}
			repeated, err := responses.present(original, callErr, scriptCall, caller)
			if err != nil || !reflect.DeepEqual(repeated, value) {
				t.Fatal("unchanged response did not reuse its original payload", repeated, err)
			}
		}
	}
}

func TestReplyDeliversConfirmationsInOrder(t *testing.T) {
	first := nativeQuestionFeedback("a", "请选择港口")
	second := nativeQuestionFeedback("b", "请选择船期")
	original := workflowConsumption{Run: app.Run{RunID: "owner"}, Boundary: workflowHostFeedback,
		Feedback: "普通消息包含 confirmation: 字样", FeedbackSources: []map[string]string{{"kind": "native-reply", "runId": "owner"}},
		Children: map[string]workflowConsumption{"b": second, "a": first}}
	var confirmations []workflowFeedbackDelivery
	for _, item := range original.conversation(nil, "").deliveries {
		if item.ConfirmationMarker != "" {
			confirmations = append(confirmations, item)
		} else if item.Feedback != original.Feedback {
			t.Fatal("a confirmation lost its mark", item)
		}
	}
	if len(confirmations) != 2 {
		t.Fatalf("expected both child confirmations and no ordinary delivery, got %+v", confirmations)
	}
	for i, want := range []workflowConsumption{first, second} {
		if item := confirmations[i]; item.ConfirmationMarker != want.FeedbackSources[1][workflowPreparedConfirmation] || item.Feedback != want.Feedback ||
			!reflect.DeepEqual(item.FeedbackSources, want.FeedbackSources) {
			t.Fatal("the host did not receive the original ordered marker and body", i, item)
		}
	}
	original.Silent = true
	if silent := workflowRunsConversation(map[string]workflowConsumption{"owner": original}); silent.text() != "" || len(silent.deliveries) != 0 {
		t.Fatal("a silent report kept text for the parent", silent)
	}
}

func TestClaudeParentActivationStartsWorkWithoutInterruptingTheConversation(t *testing.T) {
	_, root, streams := claudeConsumer(t)
	caller, err := workflowCaller(streams)
	if err != nil {
		t.Fatal(err)
	}
	value, err := callWorkflowWorker(workflowWorkerInput{Root: root, Parent: caller.Session, Operation: "operations"}, streams)
	if err != nil {
		t.Fatal(err)
	}
	activation := value.(harness.MCPToolResult)
	issued := activation.Program.(workflowHostFacts)
	if len(issued.Operations) != 1 || issued.Operations[0].Request.Prompt == "" {
		t.Fatal("public activation must issue original work", issued)
	}
	var responses workflowNativeResponses
	t.Cleanup(func() { _ = responses.close() })
	caller = workflowResponseCaller(t, host.Claude, mustJSON(t, map[string]any{"session": caller.Session}))
	reference, err := responses.present(activation, nil, scriptCall, caller)
	if err != nil {
		t.Fatal(err)
	}
	payload := savedResponse(t, reference)
	if !bytes.Equal(payload.Result, mustJSON(t, issued)) {
		t.Fatal("public response did not preserve the issued work", string(payload.Result))
	}
	// The script wakes the conversation for any text it receives.
	if payload.Text != "" {
		t.Fatal("work the script starts by itself interrupted the conversation", payload.Text)
	}
}

func TestReplyGivesEachReaderItsPart(t *testing.T) {
	facts := workflowHostFacts{Acceptance: "ACCEPTED"}
	original := harness.MCPToolResult{Text: "current problem", Program: facts}
	failure := errors.New("original error")
	drive := workflowProgramCall{Tool: "drive", Arguments: json.RawMessage(`{}`)}
	for _, test := range []struct {
		name, provider, source string
		request                workflowProgramCall
		program                any
	}{
		{"host program", host.Codex, `{"session":"parent","transport":"codex-code-mode"}`, drive, facts},
		{"host script without reply files", host.Codex, `null`, scriptCall, facts},
		{"child conversation", host.Claude, `{"session":"parent","agent":"child"}`, drive, nil},
		{"conversation", host.Claude, `{"session":"parent"}`, drive, nil},
		{"conversation without a session", host.Claude, `null`, drive, nil},
	} {
		t.Run(test.name, func(t *testing.T) {
			var responses workflowNativeResponses
			caller := workflowResponseCaller(t, test.provider, json.RawMessage(test.source))
			value, err := responses.present(original, failure, test.request, caller)
			reply, ok := value.(harness.MCPToolResult)
			if !ok || !reflect.DeepEqual(reply.Program, test.program) || !errors.Is(err, failure) || reply.Text != original.Text {
				t.Fatal("a reader received another reader's part", value, err)
			}
			if responses.directory != "" {
				t.Fatal("the call wrote reply files its host does not read", responses.directory)
			}
		})
	}
}

// A script asks for the facts of the call its conversation just made. A call
// the host moved to the background is asked about before it ends.
func TestCallFactsReachOnlyTheScriptThatAsks(t *testing.T) {
	facts := workflowHostFacts{Acceptance: "ACCEPTED"}
	drive := workflowProgramCall{Tool: "drive", Arguments: json.RawMessage(`{}`)}
	caller := workflowResponseCaller(t, host.Claude, json.RawMessage(`{"session":"parent"}`))
	answer := func(responses *workflowNativeResponses) {
		t.Helper()
		if _, err := responses.present(harness.MCPToolResult{Text: "current problem", Program: facts}, nil, drive, caller); err != nil {
			t.Fatal(err)
		}
	}
	var finished workflowNativeResponses
	answer(&finished)
	if held := finished.meet(caller.CallID, nil); !reflect.DeepEqual(held, facts) || finished.meet(caller.CallID, nil) != nil {
		t.Fatal("the finished call did not hand its facts over once", held)
	}
	var background workflowNativeResponses
	if early := background.meet(caller.CallID, nil); early != nil {
		t.Fatal("an unfinished call already had facts", early)
	}
	answer(&background)
	if len(background.facts) != 0 {
		t.Fatal("the facts of an answered background call stayed behind", background.facts)
	}
}

func TestClaudeConcurrentResponsesReuseOriginalBytes(t *testing.T) {
	var responses workflowNativeResponses
	t.Cleanup(func() { _ = responses.close() })
	facts := json.RawMessage(`{"operations":[],"original":"unchanged bytes"}`)
	original := harness.MCPToolResult{Program: facts}
	caller := workflowResponseCaller(t, host.Claude, json.RawMessage(`{"session":"parent"}`))
	var waits sync.WaitGroup
	for i := 0; i < 8; i++ {
		waits.Add(1)
		go func() {
			defer waits.Done()
			if _, err := responses.present(original, nil, scriptCall, caller); err != nil {
				t.Error(err)
			}
		}()
	}
	waits.Wait()
	paths, err := filepath.Glob(filepath.Join(responses.directory, "*.json"))
	if err != nil || len(paths) != 1 {
		t.Fatal("parallel unchanged responses created duplicate originals", paths, err)
	}
	body, err := os.ReadFile(paths[0])
	var payload workflowNativePayload
	if err != nil || json.Unmarshal(body, &payload) != nil || !bytes.Equal(payload.Result, facts) || payload.Text != "" {
		t.Fatal("the facts were changed or duplicated as text", string(body), err)
	}
}

func TestNativeResponsesRetireOnlyClosedAndLostConnections(t *testing.T) {
	const peer = "FORMAL_GATES_RESPONSE_OWNER_PEER"
	caller := workflowResponseCaller(t, host.Claude, json.RawMessage(`{"session":"parent"}`))
	makeResponse := func(responses *workflowNativeResponses, content string) string {
		t.Helper()
		value, err := responses.present(harness.MCPToolResult{Program: json.RawMessage(content)}, nil, scriptCall, caller)
		if err != nil {
			t.Fatal(err)
		}
		return value.(workflowNativeResult).Payloads[0]
	}
	if os.Getenv(peer) == "1" {
		var responses workflowNativeResponses
		path := makeResponse(&responses, `{"result":"original child connection"}`)
		fmt.Fprintln(os.Stdout, path)
		_, _ = io.Copy(io.Discard, os.Stdin)
		return
	}
	tmp := t.TempDir()
	t.Setenv("TMPDIR", tmp)
	t.Setenv("TEMP", tmp)
	t.Setenv("TMP", tmp)
	live, reopened := new(workflowNativeResponses), new(workflowNativeResponses)
	t.Cleanup(func() { _ = live.close(); _ = reopened.close() })
	livePath := makeResponse(live, `{"result":"original live connection"}`)
	liveBytes := readNativeConsumerFile(t, livePath)
	responseRoot, err := host.NativeResponseRoot()
	if err != nil {
		t.Fatal(err)
	}
	unowned := filepath.Join(responseRoot, host.NativeResponseConnection+"unrelated", "original.txt")
	mustWriteCLI(t, unowned, "keep exact unrelated bytes")

	executable, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, executable, "-test.run=^TestNativeResponsesRetireOnlyClosedAndLostConnections$")
	cmd.Env = append(os.Environ(), peer+"=1")
	input, err := cmd.StdinPipe()
	if err != nil {
		t.Fatal(err)
	}
	output, err := cmd.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	cmd.Stderr = os.Stderr
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = input.Close(); _ = cmd.Process.Kill(); _ = cmd.Wait() })
	reader := bufio.NewScanner(output)
	if !reader.Scan() {
		t.Fatal("response owner did not publish its original payload", reader.Err())
	}
	lostPath := reader.Text()
	lostBytes := readNativeConsumerFile(t, lostPath)
	if bytes.Equal(liveBytes, lostBytes) || livePath == lostPath {
		t.Fatal("different connection responses acquired one output")
	}
	var closed workflowNativeResponses
	closedPath := makeResponse(&closed, `{"result":"closed normally"}`)
	if !bytes.Equal(lostBytes, readNativeConsumerFile(t, lostPath)) {
		t.Fatal("another connection removed an actively held response")
	}
	if err := closed.close(); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Dir(closedPath)); !os.IsNotExist(err) {
		t.Fatal("normal close retained its response directory", err)
	}
	if err := cmd.Process.Kill(); err != nil {
		t.Fatal(err)
	}
	if err := cmd.Wait(); err == nil {
		t.Fatal("peer did not exit abnormally")
	}
	if _, err := os.Stat(lostPath); err != nil {
		t.Fatal("terminated peer did not leave original on-disk evidence", err)
	}
	reopenedPath := makeResponse(reopened, `{"result":"opened after peer loss"}`)
	if _, err := os.Stat(filepath.Dir(lostPath)); !os.IsNotExist(err) {
		t.Fatal("original peer's dead connection was not retired", err)
	}
	if !bytes.Equal(liveBytes, readNativeConsumerFile(t, livePath)) ||
		string(readNativeConsumerFile(t, unowned)) != "keep exact unrelated bytes" || livePath == reopenedPath {
		t.Fatal("recovery changed another active or unrelated resource")
	}
}

func TestClaudeResponseRetainsCompleteUTF8AcrossHostReads(t *testing.T) {
	var responses workflowNativeResponses
	t.Cleanup(func() { _ = responses.close() })
	facts := workflowHostFacts{
		Operations: []workflowHostOperation{{ExecutionOperation: workflow.ExecutionOperation{Ref: workflow.ExecutionRef{RunID: "original-run", ExecutionID: "original-issued-execution"}},
			Request: workflowHostRequest{Prompt: strings.Repeat("原始材料😀", 400000)}}},
		FeedbackDeliveries: []workflowFeedbackDelivery{{Feedback: strings.Repeat("当前问题与建议🎯", 200000), FeedbackSources: []map[string]string{{"runId": "original-run"}}}},
	}
	original := harness.MCPToolResult{Text: strings.Repeat("当前问题🎯", 1000), Program: facts}
	caller := workflowResponseCaller(t, host.Claude, json.RawMessage(`{"session":"parent"}`))
	value, err := responses.present(original, errors.New("original error"), scriptCall, caller)
	if err != nil {
		t.Fatal(err)
	}
	reference := value.(workflowNativeResult)
	if len(reference.Payloads) < 3 {
		t.Fatal("fixture did not cross multiple native reads", len(reference.Payloads))
	}
	if payload := savedResponse(t, value); !bytes.Equal(payload.Result, mustJSON(t, facts)) || payload.Text != original.Text || payload.Error != "original error" {
		t.Fatal("parts changed the original facts, text or error", payload.Error)
	}
	repeated, err := responses.present(original, errors.New("original error"), scriptCall, caller)
	if err != nil || !reflect.DeepEqual(repeated, value) {
		t.Fatal("unchanged multipart response did not reuse original bytes", err)
	}
	if err := responses.close(); err != nil {
		t.Fatal(err)
	}
	for _, path := range reference.Payloads {
		if _, err := os.Stat(path); !os.IsNotExist(err) {
			t.Fatal("closed connection retained a response part", err)
		}
	}
}

func TestClaudeResponseSurvivesTerminalCleanup(t *testing.T) {
	if testkit.RunNativePackageTest(t) {
		return
	}
	root := t.TempDir()
	startAdmittedEngineRun(t, root)
	call := func(arguments ...string) string {
		t.Helper()
		var output, diagnostics bytes.Buffer
		arguments = append(append([]string{"workflow"}, arguments...), "--root", root)
		if code := runWithHostConfirmation(t, arguments, IO{Application: testDependencies(), Services: testExecutionServices(), Stdout: &output, Stderr: &diagnostics}); code != 0 {
			t.Fatal("original terminal command failed", arguments, code, diagnostics.String())
		}
		return output.String()
	}
	position := preparedCandidate(t, call("next", "--request", "ABORT"))
	call("submit", "--confirmation-candidate", strconv.Itoa(position), "--conversation", "--single-step")
	original := harness.MCPToolResult{Text: call("drive", "--run-id", "writer-exclusive"), Program: workflowHostFacts{}}
	var responses workflowNativeResponses
	t.Cleanup(func() { _ = responses.close() })
	directory := filepath.Join(root, app.EngineNamespace, "writer-exclusive")
	if _, err := os.Stat(filepath.Join(directory, "terminal-summary.json")); err != nil {
		t.Fatal("original run has no terminal summary", err)
	}
	caller := workflowResponseCaller(t, host.Claude, json.RawMessage(`{"session":"parent"}`))
	value, err := responses.present(original, nil, scriptCall, caller)
	if err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 3; i++ {
		actual, err := responses.present(original, nil, scriptCall, caller)
		if err != nil || !reflect.DeepEqual(actual, value) {
			t.Fatal("terminal replay changed original response", err)
		}
	}
	if payload := savedResponse(t, value); payload.Text != original.Text {
		t.Fatal("terminal output disappeared before native receipt", payload.Text)
	}
	for _, name := range []string{"state.json", "payloads"} {
		if _, err := os.Stat(filepath.Join(directory, name)); !os.IsNotExist(err) {
			t.Fatal("terminal response recreated run content", name, err)
		}
	}
	paths, _ := filepath.Glob(filepath.Join(responses.directory, "*.json"))
	if len(paths) != 1 {
		t.Fatal("unchanged terminal queries accumulated response copies", paths)
	}
	if err := responses.close(); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(value.(workflowNativeResult).Payloads[0]); !os.IsNotExist(err) {
		t.Fatal("closed connection retained transport payloads", err)
	}
}

func TestClaudeServeWireReturnsOnlyOriginalReference(t *testing.T) {
	facts := map[string]any{"feedbackDeliveries": strings.Repeat("original feedback", 20000), "operations": []any{map[string]any{"operation": "start"}}}
	var responses workflowNativeResponses
	t.Cleanup(func() { _ = responses.close() })
	reader, writer := io.Pipe()
	output, sink := io.Pipe()
	done := make(chan int, 1)
	go func() {
		defer sink.Close()
		done <- harness.ServeToolsWithContext(context.Background(), reader, sink, io.Discard, []any{map[string]any{"name": host.WorkerTool, "inputSchema": map[string]any{"type": "object"}}}, func(ctx context.Context, name string, arguments json.RawMessage, _ func(any) error, _ json.RawMessage) (any, error) {
			caller, _ := harness.NativeCall(ctx)
			return responses.present(harness.MCPToolResult{Program: facts}, errors.New("original failure alongside issued operations"), workflowProgramCall{Tool: name, Arguments: arguments}, caller)
		}, nil, nil)
	}()
	encoder, decoder := json.NewEncoder(writer), json.NewDecoder(output)
	if err := encoder.Encode(map[string]any{"jsonrpc": "2.0", "id": 1, "method": "tools/call", "params": map[string]any{"name": host.WorkerTool, "arguments": map[string]any{"operation": "operations", "source": map[string]any{"session": "parent"}}, "_meta": map[string]any{"claudecode/toolUseId": "original-call"}}}); err != nil {
		t.Fatal(err)
	}
	var reply struct {
		Result struct {
			Content    []struct{ Text string } `json:"content"`
			Structured json.RawMessage         `json:"structuredContent"`
			IsError    bool                    `json:"isError"`
		}
	}
	if err := decoder.Decode(&reply); err != nil {
		t.Fatal(err)
	}
	writer.Close()
	if code := <-done; code != 0 {
		t.Fatal("serve failed", code)
	}
	if reply.Result.IsError || len(reply.Result.Content) != 1 || len(reply.Result.Content[0].Text) > 1024 || len(reply.Result.Structured) != 0 {
		t.Fatal("host presentation still contains a variable response", reply)
	}
	var reference workflowNativeResult
	if err := json.Unmarshal([]byte(reply.Result.Content[0].Text), &reference); err != nil {
		t.Fatal(err)
	}
	if payload := savedResponse(t, reference); !bytes.Equal(payload.Result, mustJSON(t, facts)) || payload.Error != "original failure alongside issued operations" {
		t.Fatal("original error or issued operation was dropped", payload.Error)
	}
}

func TestNativeReceiverReturnsWithoutStaleUnavailableFailure(t *testing.T) {
	f, root, streams := claudeConsumer(t)
	connection, cancel := context.WithCancel(context.Background())
	waits := new(sync.WaitGroup)
	defer func() { cancel(); waits.Wait() }()
	streams.Context, streams.consumerContext = connection, connection
	streams.consumerRuns, streams.consumerWaits = new(sync.Map), waits
	first, err := consumeWorkflow(streams, f, root, "native-consumer")
	if err != nil || len(first.Operations) != 1 || len(first.Blocked) != 0 || first.Operations[0].Kind != workflow.ExecutionStart {
		t.Fatal("original receiver did not receive its first start", first.Boundary, first.Blocked, err)
	}
	time.Sleep(800 * time.Millisecond)
	second := claimWorkerOperations(t, streams, root, f.RunID())
	if len(second.Operations) != 1 || len(currentRun(t, f).Blocked) != 0 || second.Operations[0].Kind != workflow.ExecutionObserve {
		t.Fatal("active original receiver inherited a disconnected request failure", second.text)
	}
	if first.Operations[0].Ref != second.Operations[0].Ref || first.Operations[0].RequestDigest != second.Operations[0].RequestDigest {
		t.Fatal("receiver recovery replaced the issued execution or request")
	}
}
