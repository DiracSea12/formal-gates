package harness

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"formal-gates/internal/jsondoc"
)

// The original host can accept an input and report only prompt_failed, without
// assigning a turn ID or sending a turn terminal event.
func TestZcodePromptFailureEndsAcceptedInput(t *testing.T) {
	frames := strings.Split(strings.TrimSpace(readTestFile(t, "testdata/zcode-prompt-failure.jsonl")), "\n")
	identity := jsondoc.Text(jsondoc.Get(jsondoc.Get(decodeTestJSON(t, frames[0]), "params"), "sessionId"))
	directory := t.TempDir()
	const inputID = "formal-gates-zcode"
	zcodeWriteEvidence(t, directory, mustCanonical(t, map[string]any{"sessionId": identity, "inputId": inputID, "selection": map[string]any{}}), nil)
	events, err := os.OpenFile(filepath.Join(directory, "native-events.jsonl"), os.O_APPEND|os.O_WRONLY, 0600)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { events.Close() })
	z := &zcodeClient{directory: directory, identity: identity}
	c := &nativeClient{directory: directory, counter: 4, eventsFile: events, messages: newNativeQueue(), hooks: nativeHooks{notification: z.notification, recordRequest: zcodeInputRequest}}
	z.client = c
	c.stdin = immediateReplyWriter{write: func(body []byte) (int, error) {
		request := decodeTestJSON(t, string(body))
		if jsondoc.Get(request, "method") != "session/send" || jsondoc.Get(request, "id") != "native-5" ||
			jsondoc.Get(jsondoc.Get(request, "params"), "sessionId") != identity || jsondoc.Get(jsondoc.Get(request, "params"), "inputId") != inputID ||
			jsondoc.Get(jsondoc.Get(request, "params"), "content") != "Review the requirement." {
			t.Fatalf("unexpected send: %s", body)
		}
		for _, frame := range frames {
			c.messages.put(decodeTestJSON(t, frame))
		}
		// A consumed sentinel proves that the failure was ignored, without a
		// test timeout or a production execution deadline.
		c.messages.put(c.closureMessage("fixture stream exhausted"))
		return len(body), nil
	}}
	session := &zcodeSession{client: z, directory: directory, identity: identity, inputID: inputID}
	if err := session.sendTurn(map[string]any{"prompt": "Review the requirement."}); err != nil {
		t.Fatal(err)
	}
	for _, path := range []struct {
		name    string
		observe func() error
	}{
		{"live", func() error { return session.awaitTurn(nil) }},
		{"materialize", func() error { _, err := zcodeObserve(directory, ExecutionServices{}); return err }},
		{"reconcile", func() error {
			_, err := zcodeNative.reconcile(directory, map[string]any{"exit_code": 0, "error": ""}, ExecutionServices{})
			return err
		}},
	} {
		t.Run(path.name, func(t *testing.T) {
			err := path.observe()
			failure, ok := err.(*blockedError)
			if !ok || !failure.host || failure.model || !strings.Contains(err.Error(), "prompt_failed") {
				t.Fatalf("accepted input failure = %v (%T), want host prompt_failed", err, err)
			}
			t.Log(err)
		})
	}
	binding, err := readJSONFile(filepath.Join(directory, "native-source.json"))
	if err != nil || mustCanonical(t, jsondoc.Get(binding, "sendAcknowledgement")) != mustCanonical(t, jsondoc.Get(decodeTestJSON(t, frames[1]), "result")) {
		t.Fatalf("original acceptance not retained: %v %v", binding, err)
	}
	for _, name := range []string{"source.json", "answer.json"} {
		if _, err := os.Stat(filepath.Join(directory, name)); !os.IsNotExist(err) {
			t.Fatalf("failed input fabricated %s", name)
		}
	}
}

func TestZcodePromptFailureBinding(t *testing.T) {
	state := func(session, scope, reason string, revision int) any {
		return decodeTestJSON(t, fmt.Sprintf(`{"method":"state.updated","params":{"sessionId":%q,"scope":%q,"reason":%q,"revision":%d,"patch":{}}}`, session, scope, reason, revision))
	}
	var completed []any
	for _, event := range zcodeSuccessEvents() {
		completed = append(completed, map[string]any{"method": "session/event", "params": decodeTestJSON(t, event)})
	}
	failure := state("s-1", "session", "prompt_failed", 2)
	for _, tc := range []struct {
		name   string
		frames []any
		ack    string
		want   string
	}{
		{"accepted failure", []any{failure}, "", "failed"},
		{"duplicate failure", []any{failure, failure}, "", "failed"},
		{"failure after unrelated input", []any{decodeTestJSON(t, `{"method":"session/event","params":{"sessionId":"s-1","seq":1,"type":"turn.completed","turnId":"other-turn","payload":{"inputId":"other-input"}}}`), failure}, "", "failed"},
		{"old state", append([]any{state("s-1", "session", "prompt_failed", 0), state("s-1", "session", "prompt_failed", 1)}, completed...), "", "success"},
		{"other session", append([]any{state("child-1", "session", "prompt_failed", 2)}, completed...), "", "success"},
		{"other scope", append([]any{state("s-1", "server", "prompt_failed", 2)}, completed...), "", "success"},
		{"out of order state", append([]any{state("s-1", "session", "model_changed", 3), failure}, completed...), "", "success"},
		{"completed input", append(append([]any{}, completed...), failure), "", "success"},
		{"later prompt", []any{state("s-1", "session", "prompt_started", 2), state("s-1", "session", "prompt_failed", 3)}, "", "unknown"},
		{"completed prompt without turn", []any{state("s-1", "session", "prompt_completed", 2), state("s-1", "session", "prompt_failed", 3)}, "", "unknown"},
		{"acceptance without revision", []any{failure}, `{"sessionId":"s-1","accepted":true}`, "unknown"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			directory := nativeSemanticToolFixture(t)
			if tc.want == "success" {
				peerSubmitSemantics(directory, map[string]any{"status": "PASS", "summary": "observed"})
			}
			zcodeWriteEvidence(t, directory, `{"sessionId":"s-1","inputId":"in-1","selection":{}}`, nil)
			events, err := os.OpenFile(filepath.Join(directory, "native-events.jsonl"), os.O_APPEND|os.O_WRONLY, 0600)
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { events.Close() })
			z := &zcodeClient{directory: directory, identity: "s-1"}
			c := &nativeClient{directory: directory, eventsFile: events, messages: newNativeQueue(), hooks: nativeHooks{notification: z.notification, recordRequest: zcodeInputRequest}}
			z.client = c
			ack := tc.ack
			if ack == "" {
				ack = `{"sessionId":"s-1","accepted":true,"stateRevision":1}`
			}
			c.stdin = immediateReplyWriter{write: func(body []byte) (int, error) {
				request := decodeTestJSON(t, string(body))
				if jsondoc.Get(request, "method") != "session/send" || jsondoc.Get(jsondoc.Get(request, "params"), "sessionId") != "s-1" || jsondoc.Get(jsondoc.Get(request, "params"), "inputId") != "in-1" {
					t.Fatalf("unexpected send: %s", body)
				}
				c.messages.put(map[string]any{"id": jsondoc.Get(request, "id"), "result": decodeTestJSON(t, ack)})
				return len(body), nil
			}}
			session := &zcodeSession{client: z, directory: directory, identity: "s-1", inputID: "in-1"}
			if err := session.sendTurn(map[string]any{"prompt": "Review the requirement."}); err != nil {
				t.Fatal(err)
			}
			for _, frame := range tc.frames {
				c.messages.put(frame)
				if _, err := c.receive(nil); err != nil {
					t.Fatal(err)
				}
			}
			c.messages.put(c.closureMessage("fixture stream exhausted"))
			liveErr := session.awaitTurn(nil)
			source, recoveredErr := zcodeObserve(directory, ExecutionServices{})
			switch tc.want {
			case "failed":
				if liveErr == nil || recoveredErr == nil || liveErr.Error() != recoveredErr.Error() || !strings.Contains(liveErr.Error(), "prompt_failed") {
					t.Fatalf("failure diverged: live=%v recovered=%v", liveErr, recoveredErr)
				}
			case "unknown":
				if liveErr == nil || liveErr.Error() != "fixture stream exhausted" || recoveredErr == nil || recoveredErr.Error() != "ZCODE_RESULT: matching native completion is missing" {
					t.Fatalf("unbound failure was attributed: live=%v recovered=%v", liveErr, recoveredErr)
				}
			case "success":
				if liveErr != nil || recoveredErr != nil || source["native_turn"] != "t-1" || source["input_id"] != "in-1" {
					t.Fatalf("normal completion changed: source=%v live=%v recovered=%v", source, liveErr, recoveredErr)
				}
			}
			if tc.want != "success" {
				if _, err := os.Stat(filepath.Join(directory, "answer.json")); !os.IsNotExist(err) {
					t.Fatal("incomplete input produced an answer")
				}
			}
		})
	}
}

func TestZcodePromptFailureRecoveryNeedsAcceptanceBinding(t *testing.T) {
	frames := strings.Split(strings.TrimSpace(readTestFile(t, "testdata/zcode-prompt-failure.jsonl")), "\n")
	identity := jsondoc.Get(jsondoc.Get(decodeTestJSON(t, frames[0]), "params"), "sessionId")
	directory := t.TempDir()
	binding := map[string]any{"sessionId": identity, "inputId": "formal-gates-zcode", "selection": map[string]any{}}
	if err := writeAtomicJSON(filepath.Join(directory, "native-source.json"), binding); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(directory, "native-events.jsonl"), []byte(strings.Join(frames, "\n")+"\n"), 0600); err != nil {
		t.Fatal(err)
	}
	// An inbound ACK alone does not name an input. Recovery must not guess
	// which input a session-level failure belongs to.
	_, err := zcodeObserve(directory, ExecutionServices{})
	if err == nil || err.Error() != "ZCODE_BINDING: original input request is missing" {
		t.Fatalf("unbound acceptance attributed a failure: %v", err)
	}
	request := jsondoc.Object(zcodeInputFrames(identity, "formal-gates-zcode")[0])
	jsondoc.Object(request["request"])["id"] = jsondoc.Get(decodeTestJSON(t, frames[1]), "id")
	frames = append([]string{mustCanonical(t, request)}, frames...)
	if err := os.WriteFile(filepath.Join(directory, "native-events.jsonl"), []byte(strings.Join(frames, "\n")+"\n"), 0600); err != nil {
		t.Fatal(err)
	}
	_, err = zcodeNative.reconcile(directory, map[string]any{"exit_code": 0, "error": ""}, ExecutionServices{})
	if err == nil || !strings.Contains(err.Error(), "prompt_failed") {
		t.Fatalf("bound acceptance lost failure: %v", err)
	}
	if got := readTestFile(t, filepath.Join(directory, "native-events.jsonl")); got != strings.Join(frames, "\n")+"\n" {
		t.Fatal("recovery changed original event evidence")
	}
}

func TestZcodeExecutePromptFailureClosesSession(t *testing.T) {
	frames := strings.Split(strings.TrimSpace(readTestFile(t, "testdata/zcode-prompt-failure.jsonl")), "\n")
	identity := jsondoc.Text(jsondoc.Get(jsondoc.Get(decodeTestJSON(t, frames[0]), "params"), "sessionId"))
	directory, workspace := resolveNativePath(t.TempDir()), resolveNativePath(t.TempDir())
	inputID := "formal-gates-" + filepath.Base(directory)
	settings := `{"model":{"current":{"providerId":"provider","modelId":"native-model"},"available":[{"ref":{"providerId":"provider","modelId":"native-model"}}]}}`
	executable, echo := startPeer(t, peerScript{Workspace: workspace, Steps: []peerStep{
		{On: `"method":"session/create"`, Send: fmt.Sprintf(`{"id":"@ID@","result":{"protocol":{"name":"ZCode Protocol","version":1},"session":{"sessionId":%q},"settings":%s}}`, identity, settings)},
		{On: `"method":"session/subscribe"`, Send: fmt.Sprintf(`{"id":"@ID@","result":{"sessionId":%q}}`, identity)},
		{On: `"method":"session/send"`, Params: map[string]any{"sessionId": identity, "inputId": inputID, "content": "Review the requirement.", "toolDenylist": zcodeTestDeniedTools}, Send: frames[0]},
		{On: `"method":"session/send"`, Send: fmt.Sprintf(`{"id":"@ID@","result":{"accepted":true,"sessionId":%q,"stateRevision":1}}`, identity)},
		{On: `"method":"session/send"`, Send: frames[2]},
		{On: `"method":"session/close"`, Params: map[string]any{"sessionId": identity}, Send: `{"id":"@ID@","result":{}}`},
	}})
	request := map[string]any{"binding": map[string]any{"launch": map[string]any{"executable": executable}}, "workspace": workspace, "read_only": true, "prompt": "Review the requirement."}
	source, err := zcodeNative.run(request, directory, ExecutionServices{})
	failure, ok := err.(*blockedError)
	if !ok || !failure.host || failure.model || !strings.Contains(err.Error(), "prompt_failed") || source != nil {
		t.Fatalf("execution result = %v %v", source, err)
	}
	requests := readTestFile(t, echo)
	if strings.Count(requests, `"method":"session/send"`) != 1 || strings.Count(requests, `"method":"session/close"`) != 1 {
		t.Fatalf("input was replayed or session was not closed: %s", requests)
	}
	for _, name := range []string{"source.json", "answer.json"} {
		if _, err := os.Stat(filepath.Join(directory, name)); !os.IsNotExist(err) {
			t.Fatalf("failed execution produced %s", name)
		}
	}
}

func TestZcodeRootCompletionIgnoresChildFramesAcrossRecovery(t *testing.T) {
	directory := nativeSemanticToolFixture(t)
	peerSubmitSemantics(directory, map[string]any{"status": "PASS", "summary": "observed"})
	if err := writeAtomicJSON(filepath.Join(directory, "native-source.json"), map[string]any{"sessionId": "s-1", "inputId": "in-1", "selection": map[string]any{"model": "ref", "reasoning_effort": "low"}}); err != nil {
		t.Fatal(err)
	}
	events, err := os.OpenFile(filepath.Join(directory, "native-events.jsonl"), os.O_CREATE|os.O_WRONLY, 0600)
	if err != nil {
		t.Fatal(err)
	}
	defer events.Close()
	root := &zcodeClient{directory: directory, identity: "s-1"}
	client := &nativeClient{directory: directory, eventsFile: events, messages: newNativeQueue(), hooks: nativeHooks{notification: root.notification}}
	for _, frame := range zcodeInputFrames("s-1", "in-1") {
		if _, err := fmt.Fprintln(events, mustCanonical(t, frame)); err != nil {
			t.Fatal(err)
		}
	}
	frames := []any{}
	for index, event := range zcodeSuccessEvents() {
		frames = append(frames, map[string]any{"method": "session/event", "params": decodeTestJSON(t, event)})
		if index == 0 {
			frames = append(frames, map[string]any{"method": "session/event", "params": map[string]any{"sessionId": "child-1", "seq": 100, "type": "turn.completed", "payload": map[string]any{"inputId": "child-input"}}})
		}
	}
	for _, frame := range frames {
		client.messages.put(frame)
		if _, err := client.receive(nil); err != nil {
			t.Fatal(err)
		}
	}
	if len(root.events) != len(zcodeSuccessEvents()) {
		t.Fatal("live root consumed child event", root.events)
	}
	body, err := os.ReadFile(filepath.Join(directory, "native-events.jsonl"))
	if err != nil {
		t.Fatal(err)
	}
	var childRecorded bool
	if err := forEachNativeEvent(directory, func(frame any) error {
		childRecorded = childRecorded || jsondoc.Get(jsondoc.Get(frame, "params"), "sessionId") == "child-1"
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if !childRecorded {
		t.Fatal("transport omitted original child frame", string(body))
	}
	observed, err := zcodeObserve(directory, ExecutionServices{})
	if err != nil {
		t.Fatal(err)
	}
	if observed["identity"] != "s-1" || observed["native_turn"] != "t-1" {
		t.Fatal(observed)
	}
	if err := writeAtomicJSON(filepath.Join(directory, "source.json"), observed); err != nil {
		t.Fatal(err)
	}
	recovered, err := NativeJobSource("zcode", directory, ExecutionServices{})
	if err != nil {
		t.Fatal(err)
	}
	before, err := json.Marshal(observed)
	if err != nil {
		t.Fatal(err)
	}
	after, err := json.Marshal(recovered)
	if err != nil {
		t.Fatal(err)
	}
	if string(before) != string(after) {
		t.Fatal("recovery changed original root source", string(after))
	}
}

func TestZcodeSessionKeepsTaskToolsBesideProjectControlServer(t *testing.T) {
	directory, workspace := resolveNativePath(t.TempDir()), resolveNativePath(t.TempDir())
	if err := os.MkdirAll(filepath.Join(workspace, ".zcode"), 0700); err != nil {
		t.Fatal(err)
	}
	control := map[string]any{"type": "stdio", "command": "C:/stable/formal-gates.exe", "args": []any{"workflow", "serve", "--package-root", "C:/project/.zcode/skills/formal-gates"}}
	if err := writeAtomicJSON(filepath.Join(workspace, ".zcode", "config.json"), map[string]any{"mcp": map[string]any{"servers": map[string]any{"formal-gates": control}}}); err != nil {
		t.Fatal(err)
	}
	input := "formal-gates-" + filepath.Base(directory)
	event := func(seq int, kind string, payload map[string]any) string {
		return mustCanonical(t, map[string]any{"method": "session/event", "params": map[string]any{
			"sessionId": "s-1", "seq": seq, "type": kind, "turnId": "t-1", "payload": payload,
		}})
	}
	executable, _ := startPeer(t, peerScript{Workspace: workspace, ZCodeTrust: true, Steps: []peerStep{
		zcodeLegacyPermissionCapabilities,
		{On: `"method":"session/create"`, Send: `{"id":"@ID@","result":` + mustCanonical(t, decodeTestJSON(t, zcodeTestSnapshot)) + `}`},
		{On: `"method":"session/subscribe"`, Send: `{"id":"@ID@","result":{"sessionId":"s-1"}}`},
		{On: `"method":"session/send"`, Send: `{"id":"@ID@","result":{"sessionId":"s-1","accepted":true}}` + "\n" + event(1, "turn.started", map[string]any{"inputId": input})},
		{On: `"method":"session/send"`, Semantics: map[string]any{"status": "PASS"},
			Send: event(2, "turn.completed", map[string]any{"inputId": input, "resultType": "success", "response": "submitted"})},
		{On: `"method":"session/close"`, Send: `{"id":"@ID@","result":{}}`},
	}})
	request := map[string]any{"provider": "zcode", "binding": map[string]any{"launch": map[string]any{"executable": executable}}, "workspace": workspace, "read_only": true, "prompt": "Review the requirement."}
	if err := writeAtomicJSON(filepath.Join(directory, "native-request.json"), request); err != nil {
		t.Fatal(err)
	}
	if _, err := zcodeNative.run(request, directory, ExecutionServices{}); err != nil {
		t.Fatal("the worker could not submit through its task tools", err)
	}
	answer, err := readJSONFile(filepath.Join(directory, "answer.json"))
	if err != nil || jsondoc.Get(answer, "status") != "PASS" {
		t.Fatal("the submitted answer was not delivered", answer, err)
	}
}
