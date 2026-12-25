package harness

// Pure-mechanics tests for the shared native transport: the decoded-value
// semantics the adapter relies on, the unbounded queue, the wait() budget
// rules, the universal-newline reader and the file-backed evidence helpers.
// The tests that spawn a host process live in native_transport_unix_test.go
// (and the execute sequence in native_dsh_unix_test.go), after the
// supervise_unix_test.go precedent of keeping POSIX-only machinery behind a
// build tag.

import (
	"bufio"
	"encoding/json"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	proofcodec "formal-gates/internal/harness/proof"

	"formal-gates/internal/engine/worker"
)

type immediateReplyWriter struct {
	write func([]byte) (int, error)
}

func (w immediateReplyWriter) Write(body []byte) (int, error) { return w.write(body) }
func (immediateReplyWriter) Close() error                     { return nil }

// mustCanonical is the canonical JSON text of value, for byte-shape asserts.
func mustCanonical(t *testing.T, value any) string {
	t.Helper()
	encoded, err := proofcodec.CanonicalJSON(value)
	if err != nil {
		t.Fatal(err)
	}
	return string(encoded)
}

// decodeTestJSON decodes one JSON document or fails the test.
func decodeTestJSON(t *testing.T, raw string) any {
	t.Helper()
	value, err := decodeNativeJSON([]byte(raw))
	if err != nil {
		t.Fatalf("decode %s: %v", raw, err)
	}
	return value
}

// TestNativeValueSemantics pins the decoded-value rules the adapter relies on:
// equality is value equality (numbers exactly, across this package's own ints
// and decoded literals; a bool never equals a number), and a turn is an
// integer literal.
func TestNativeValueSemantics(t *testing.T) {
	equals := []struct {
		a, b any
		want bool
	}{
		{json.Number("1"), json.Number("1.0"), true},
		{1, json.Number("1"), true}, // our counter meets the host's echoed literal
		{int64(3), json.Number("3"), true},
		{true, true, true},
		{true, json.Number("1"), false}, // a bool is never a number
		{false, json.Number("0"), false},
		{json.Number("1"), "1", false},
		{json.Number("2"), json.Number("2.0000000000000001"), false},
		{[]any{json.Number("1")}, []any{json.Number("1.0")}, true},
		{map[string]any{"a": json.Number("1"), "b": nil},
			map[string]any{"b": nil, "a": json.Number("1.0")}, true},
		{map[string]any{"a": 1}, map[string]any{"a": 1, "b": nil}, false},
		{nil, nil, true},
		{"s", "s", true},
	}
	for _, tc := range equals {
		if got := proofcodec.ValuesEqual(tc.a, tc.b); got != tc.want {
			t.Fatalf("proofcodec.ValuesEqual(%v, %v) = %v, want %v", tc.a, tc.b, got, tc.want)
		}
		if got := proofcodec.ValuesEqual(tc.b, tc.a); got != tc.want {
			t.Fatalf("proofcodec.ValuesEqual(%v, %v) = %v, want %v (symmetry)", tc.b, tc.a, got, tc.want)
		}
	}

	integers := map[any]bool{
		json.Number("1"): true, json.Number("-5"): true,
		json.Number("123456789012345678901234567890"): true,
		json.Number("1.0"):                            false, json.Number("1e2"): false,
		true: false, "1": false, nil: false,
	}
	for v, want := range integers {
		if got := isIntegerLiteral(v); got != want {
			t.Fatalf("isIntegerLiteral(%v) = %v, want %v", v, got, want)
		}
	}
}

// TestTextOf pins how a host-controlled value is rendered inside an error
// text: strings verbatim, every other value as canonical JSON.
func TestTextOf(t *testing.T) {
	cases := []struct {
		v    any
		want string
	}{
		{nil, "null"},
		{true, "true"},
		{"raw", "raw"},
		{json.Number("5"), "5"},
		{json.Number("1e2"), "100.0"},
		{map[string]any{"kind": "errored"}, `{"kind":"errored"}`},
		{[]any{nil, "s"}, `[null,"s"]`},
	}
	for _, tc := range cases {
		if got := textOf(tc.v); got != tc.want {
			t.Fatalf("textOf(%v) = %q, want %q", tc.v, got, tc.want)
		}
	}
}

// TestReadNativeLine pins the stdout reader: universal newlines, buffer
// refills on very long lines, and a final unterminated line still yielded
// (with io.EOF, which collect treats as end-of-stream, not as a line).
func TestReadNativeLine(t *testing.T) {
	long := strings.Repeat("x", 200_000)
	reader := bufio.NewReader(strings.NewReader("a\r\nb\rc\n" + long))
	for _, want := range []string{"a", "b", "c", long} {
		got, err := readNativeLine(reader)
		if got != want {
			t.Fatalf("readNativeLine = %q (len %d), want %q (len %d)", got, len(got), want, len(want))
		}
		if want == long && err == nil {
			t.Fatal("the final unterminated line must report io.EOF")
		}
	}
	if _, err := readNativeLine(reader); err == nil {
		t.Fatal("expected EOF after the last line")
	}
}

// TestNativeQueueUnbounded pins the queue mechanics: producers never block,
// consumers time out or block forever (合同：无界消息队列，mutex＋切片＋通知
// channel，不用有界 channel), and every item carries its arrival sequence.
func TestNativeQueueUnbounded(t *testing.T) {
	queue := newNativeQueue()
	for _, wait := range []time.Duration{30 * time.Millisecond, 0} {
		for i := range 100 {
			queue.put(i)
		}
		for i := range 100 {
			if value, ok := queue.get(&wait); !ok || value != i {
				t.Fatalf("get %d with wait %v = %v %v", i, wait, value, ok)
			}
		}
		if _, ok := queue.get(&wait); ok {
			t.Fatalf("empty queue must time out with wait %v", wait)
		}
	}
	// A nil wait blocks until a producer arrives.
	arrived := make(chan any, 1)
	go func() {
		value, _ := queue.get(nil)
		arrived <- value
	}()
	select {
	case <-arrived:
		t.Fatal("blocking get must not return before a put")
	case <-time.After(50 * time.Millisecond):
	}
	queue.put("late")
	select {
	case value := <-arrived:
		if value != "late" {
			t.Fatalf("got %v", value)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("blocking get never woke")
	}
}

// TestNativeHeldAnswerDelivery pins answer delivery's arrival
// boundary. Messages already queued before the answer cannot acknowledge it,
// while a continuation emitted synchronously from the answer write can.
func TestNativeHeldAnswerDelivery(t *testing.T) {
	newHold := func() *nativePendingHold {
		return &nativePendingHold{
			requestID: "reply-1",
			method:    "session/request_permission",
			frameID:   "frame-1",
			params:    map[string]any{},
			spec: &nativeInteractionSpec{
				reply: func(map[string]any, nativeAnswerChoice) (map[string]any, error) {
					return map[string]any{"result": map[string]any{"outcome": "selected"}}, nil
				},
			},
			status: "pending",
		}
	}
	writeAnswer := func(t *testing.T, directory string) {
		t.Helper()
		body := []byte(`{"request_id":"reply-1","option":"allow","cancel":false,"connection":0}`)
		if err := os.WriteFile(filepath.Join(directory, "interaction-answer.json"), body, 0o644); err != nil {
			t.Fatal(err)
		}
	}

	t.Run("answer remains delivered", func(t *testing.T) {
		directory := t.TempDir()
		queue := newNativeQueue()
		hold := newHold()
		var replyChoice nativeAnswerChoice
		hold.spec.reply = func(_ map[string]any, choice nativeAnswerChoice) (map[string]any, error) {
			replyChoice = choice
			return map[string]any{"result": map[string]any{"outcome": "selected"}}, nil
		}
		client := &nativeClient{
			directory: directory,
			messages:  queue,
			holdings:  []*nativePendingHold{hold},
		}
		queue.put(map[string]any{"kind": "before-answer"})
		var sent []byte
		client.stdin = immediateReplyWriter{write: func(body []byte) (int, error) {
			sent = append(sent, body...)
			queue.put(map[string]any{"kind": "immediate-continuation"})
			return len(body), nil
		}}
		writeAnswer(t, directory)

		if !client.deliverOneAnswer() {
			t.Fatal("answer file was not consumed")
		}
		if hold.status != "delivered" {
			t.Fatalf("after delivery: status = %q, want delivered", hold.status)
		}
		wantFrame := mustCanonical(t, map[string]any{
			"id": "frame-1", "result": map[string]any{"outcome": "selected"},
		}) + "\n"
		if string(sent) != wantFrame {
			t.Fatalf("answer frame = %q, want %q", sent, wantFrame)
		}
		if replyChoice.OptionID != "allow" || replyChoice.Cancel {
			t.Fatalf("reply choice = %+v, want option allow without cancel", replyChoice)
		}

		pending, err := readJSONFile(filepath.Join(directory, "interaction-pending.json"))
		if err != nil {
			t.Fatal(err)
		}
		records := listOf(pending)
		if len(records) != 1 {
			t.Fatalf("pending records = %v, want one", pending)
		}
		record := objectOrEmpty(records[0])
		if textOf(record["request_id"]) != "reply-1" || textOf(record["status"]) != "delivered" {
			t.Fatalf("pending record = %v, want reply-1 delivered", record)
		}
	})

	t.Run("failed send remains pending", func(t *testing.T) {
		directory := t.TempDir()
		hold := newHold()
		client := &nativeClient{
			directory: directory,
			messages:  newNativeQueue(),
			holdings:  []*nativePendingHold{hold},
			stdin: immediateReplyWriter{write: func([]byte) (int, error) {
				return 0, io.ErrClosedPipe
			}},
		}
		writeAnswer(t, directory)

		if !client.deliverOneAnswer() {
			t.Fatal("answer file was not consumed")
		}
		if hold.status != "pending" {
			t.Fatalf("failed send: status = %q, want pending", hold.status)
		}
	})
}

// TestNativeWaitDuration pins wait(): per-message budget without a deadline,
// unlimited for UNBOUNDED, and the 0.1s floor against a passing deadline.
func TestNativeWaitDuration(t *testing.T) {
	if got := nativeWaitDuration(40*time.Second, time.Time{}, false); got == nil || *got != 40*time.Second {
		t.Fatalf("wait(40, None) = %v, want 40s", got)
	}
	if got := nativeWaitDuration(nativeUnbounded, time.Time{}, false); got != nil {
		t.Fatalf("wait(UNBOUNDED, None) = %v, want nil", got)
	}
	deadline := time.Now().Add(-5 * time.Second) // already passed
	if got := nativeWaitDuration(40*time.Second, deadline, true); got == nil || *got < 100*time.Millisecond {
		t.Fatalf("floor = %v, want >= 0.1s", got)
	}
}

// A per-message timeout permits a request to exceed its budget while messages
// remain available; a bounded request must stop at its total deadline.
func TestTransportPerMessageWaitHasNoTotalDeadline(t *testing.T) {
	t.Parallel()
	const budget = 800 * time.Millisecond
	for _, tc := range []struct {
		name    string
		bounded bool
	}{
		{name: "per message"},
		{name: "total deadline", bounded: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			client := &nativeClient{
				messages: newNativeQueue(),
				hooks: nativeHooks{
					requestPrefix:  "DSH_NATIVE",
					defaultTimeout: budget,
					bounded:        tc.bounded,
				},
			}
			var received []any
			client.hooks.received = func(message any) error {
				received = append(received, message)
				if len(received) == 1 {
					time.Sleep(budget)
				}
				return nil
			}
			client.stdin = immediateReplyWriter{write: func(body []byte) (int, error) {
				frame := decodeTestJSON(t, string(body))
				if getOf(frame, "method") != "initialize" || !proofcodec.ValuesEqual(getOf(frame, "params"), map[string]any{}) {
					t.Fatalf("request frame = %s", body)
				}
				for i := 0; i < 12; i++ {
					client.messages.put(map[string]any{"method": "session/event"})
				}
				client.messages.put(map[string]any{"id": getOf(frame, "id"), "result": map[string]any{"ok": true}})
				return len(body), nil
			}}

			start := time.Now()
			result, err := client.request("initialize", map[string]any{})
			if time.Since(start) < budget {
				t.Fatal("the exchange must outlast the request budget")
			}
			if tc.bounded {
				blocked, ok := err.(*blockedError)
				if !ok || blocked.message != "DSH_NATIVE_TIMEOUT: initialize" || len(received) != 1 {
					t.Fatalf("bounded request: result=%v err=%v received=%v", result, err, received)
				}
			} else if err != nil || objectOrEmpty(result)["ok"] != true || len(received) != 13 {
				t.Fatalf("per-message request must accept the late response: result=%v err=%v received=%v", result, err, received)
			}
		})
	}
}

// A missing file keeps the OS error text; a malformed
// document is an invalid-JSON error, and trailing data after the document is
// refused.
func TestReadJSONFileSemantics(t *testing.T) {
	directory := t.TempDir()

	var err error
	var path string
	absent := filepath.Join(directory, "absent.json")
	_, err = readJSONFile(absent)
	pathErr, ok := err.(*os.PathError)
	if !ok || pathErr.Op != "open" || pathErr.Path != absent || !os.IsNotExist(pathErr.Err) {
		t.Fatalf("missing file: %v", err)
	}

	path = filepath.Join(directory, "malformed.json")
	if err := os.WriteFile(path, []byte("not json"), 0o644); err != nil {
		t.Fatal(err)
	}
	_, err = readJSONFile(path)
	if err == nil || !strings.HasPrefix(err.Error(), "invalid JSON in "+path+": ") {
		t.Fatalf("malformed file: %v", err)
	}

	path = filepath.Join(directory, "trailing.json")
	if err := os.WriteFile(path, []byte(`{"z": 1, "a": 2}`), 0o644); err != nil {
		t.Fatal(err)
	}
	value, err := readJSONFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if !proofcodec.ValuesEqual(value, map[string]any{"z": json.Number("1"), "a": json.Number("2")}) {
		t.Fatalf("value = %v", value)
	}
	if id, ok := value.(map[string]any); !ok {
		t.Fatalf("decoded object = %T", value)
	} else if _, present := id["z"]; !present {
		t.Fatal("decoded object lost a key")
	}

	for name, raw := range map[string]string{
		"extra data": `{"a": 1} {"b": 2}`,
		"junk tail":  `{"a": 1} xx`,
	} {
		path := filepath.Join(directory, name+".json")
		if err := os.WriteFile(path, []byte(raw), 0o644); err != nil {
			t.Fatal(err)
		}
		if _, err := readJSONFile(path); err == nil {
			t.Fatalf("%s must be refused", name)
		}
	}
}

// TestNativeErrorTexts pins the family-prefixed rendering the error file
// records, and that a plain Go error
// is recorded as its own text.
func TestNativeErrorTexts(t *testing.T) {
	cases := []struct {
		err  error
		want string
	}{
		{&blockedError{message: "DSH_STOP: aborted"}, "RuntimeBlocked: DSH_STOP: aborted"},
		{&bindingError{message: "HOST_BINDING: provider differs"}, "HarnessError: HOST_BINDING: provider differs"},
		{io.EOF, "EOF"},
	}
	for _, tc := range cases {
		if got := nativeErrorText(tc.err); got != tc.want {
			t.Fatalf("nativeErrorText = %q, want %q", got, tc.want)
		}
	}
}

// TestForEachSessionEvent pins the shared evidence scan: mixed-session
// evidence is refused, a malformed line is an invalid-JSON error, and every
// record of the session is streamed to the handler in file order.
func TestForEachSessionEvent(t *testing.T) {
	directory := t.TempDir()
	path := filepath.Join(directory, "session-events.jsonl")
	if err := os.WriteFile(path, []byte("{\"event\":{},\"sessionId\": \"s-1\"}\n{\"event\":{},\"sessionId\": \"s-2\"}\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	err := forEachSessionEvent(directory, "s-1", func(map[string]any) error { return nil })
	if err == nil || err.Error() != "BINDING: mixed session evidence" {
		t.Fatalf("mixed sessions: %v", err)
	}

	if err := os.WriteFile(path, []byte("not json\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	err = forEachSessionEvent(directory, "s-1", func(map[string]any) error { return nil })
	if err == nil || !strings.HasPrefix(err.Error(), "invalid JSON in "+path+": ") {
		t.Fatalf("malformed line: %v", err)
	}

	if err := os.WriteFile(path, []byte("{\"event\":{},\"sessionId\": \"s-1\", \"n\": 1}\n{\"event\":{},\"sessionId\": \"s-1\", \"n\": 2}\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	var seen []any
	if err := forEachSessionEvent(directory, "s-1", func(record map[string]any) error {
		seen = append(seen, record["n"])
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if len(seen) != 2 || seen[0] != json.Number("1") || seen[1] != json.Number("2") {
		t.Fatalf("records = %v", seen)
	}

	if err := os.WriteFile(path, []byte("{\"event\":{},\"sessionId\": \"s-1\"}\r\n{\"event\":{},\"sessionId\": \"s-1\"}\r"), 0o644); err != nil {
		t.Fatal(err)
	}
	count := 0
	if err := forEachSessionEvent(directory, "s-1", func(map[string]any) error {
		count++
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if count != 2 {
		t.Fatalf("CRLF and lone-CR terminators must both split lines: %d", count)
	}
}

func TestNativeEventStreamPreservesProtocolFrames(t *testing.T) {
	directory := t.TempDir()
	long := strings.Repeat("x", 200_000)
	body := "{\"session_id\":\"stream\",\"n\":9007199254740993}\r\n" +
		"{\"id\":4,\"result\":{\"threadId\":\"rpc\"}}\r" +
		"{\"sessionId\":\"acp\"}\n\"" + long + "\"\nnull"
	if err := os.WriteFile(filepath.Join(directory, "native-events.jsonl"), []byte(body), 0o644); err != nil {
		t.Fatal(err)
	}
	var seen []any
	if err := forEachNativeEvent(directory, func(value any) error {
		seen = append(seen, value)
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	want := []any{
		map[string]any{"session_id": "stream", "n": json.Number("9007199254740993")},
		map[string]any{"id": json.Number("4"), "result": map[string]any{"threadId": "rpc"}},
		map[string]any{"sessionId": "acp"}, long, nil,
	}
	if !proofcodec.ValuesEqual(seen, want) {
		t.Fatal("event order, JSON values or native protocol fields changed")
	}
}

func TestNativeTransportPreservesTypedDiagnosticsUntilTerminalResult(t *testing.T) {
	const peer = "FORMAL_GATES_NATIVE_DIAGNOSTIC_PEER"
	const diagnostics = "original native stderr\n"
	frames := []string{
		`{"type":"system","subtype":"api_retry","error":"unknown","session_id":"session"}`,
		`{"type":"assistant","error":"server_error","session_id":"session","user_message_uuid":"input"}`,
		`{"type":"result","subtype":"success","is_error":true,"terminal_reason":"api_error","result":"Original API connection failure","session_id":"session","user_message_uuid":"input"}`,
	}
	if os.Getenv(peer) == "1" {
		if _, err := os.Stdout.WriteString(strings.Join(frames, "\n") + "\n"); err != nil {
			os.Exit(2)
		}
		if _, err := os.Stderr.WriteString(diagnostics); err != nil {
			os.Exit(2)
		}
		os.Exit(0)
	}

	executable, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	directory := t.TempDir()
	client, err := newNativeClientWithEnv(nativeHooks{requestPrefix: "NATIVE_RPC"},
		[]string{executable, "-test.run=^TestNativeTransportPreservesTypedDiagnosticsUntilTerminalResult$"},
		directory, directory, map[string]string{peer: "1"})
	if err != nil {
		t.Fatal(err)
	}
	defer client.close()

	var want []any
	for _, frame := range frames {
		expected := decodeTestJSON(t, frame)
		want = append(want, expected)
		got, err := client.receive(nil)
		if err != nil || !proofcodec.ValuesEqual(got, expected) {
			t.Fatalf("native frame changed: got %v, error %v, want %s", got, err, frame)
		}
	}
	// A closed output is the host's failure, so a start that meets it is retried.
	_, err = client.receive(nil)
	if blocked := (*blockedError)(nil); !errors.Is(err, errNativeOutputClosed) || !errors.As(err, &blocked) || !blocked.host {
		t.Fatalf("native stdout closure was not reported as a host failure: %v", err)
	}
	if err := client.close(); err != nil {
		t.Fatal(err)
	}
	var saved []any
	if err := forEachNativeEvent(directory, func(value any) error {
		saved = append(saved, value)
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if !proofcodec.ValuesEqual(saved, want) {
		t.Fatalf("native evidence lost original diagnostics or terminal order: %v", saved)
	}
	if body, err := os.ReadFile(filepath.Join(directory, "host.stderr")); err != nil || string(body) != diagnostics {
		t.Fatalf("native stderr = %q, %v", body, err)
	}
}

func TestNativeTransportRoutesProtocolErrors(t *testing.T) {
	for _, tc := range []struct {
		name, frame, wantError string
	}{
		{"explicit stream error", `{"type":"error","error":{"message":"native refusal"}}`, "native refusal"},
		{"untyped error", `{"error":{"message":"unaddressed refusal"}}`, "unaddressed refusal"},
		{"JSON-RPC error", `{"jsonrpc":"2.0","id":null,"error":{"code":-32000,"message":"RPC refusal"}}`, "RPC refusal"},
		{"typed JSON-RPC error", `{"jsonrpc":"2.0","id":null,"type":"response","error":{"message":"typed RPC refusal"}}`, "typed RPC refusal"},
		{"method error", `{"method":"error","params":{"error":{"message":"original method failure"},"willRetry":false}}`, "original method failure"},
		{"retryable method diagnostic", `{"method":"error","params":{"error":{"message":"original retry"},"willRetry":true}}`, ""},
		{"addressed error reply", `{"jsonrpc":"2.0","id":7,"error":{"message":"original request refusal"}}`, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			frame := decodeTestJSON(t, tc.frame)
			c := &nativeClient{hooks: nativeHooks{requestPrefix: "NATIVE_RPC"}, messages: newNativeQueue()}
			c.messages.put(frame)
			got, err := c.receive(nil)
			if tc.wantError != "" {
				if got != nil || err == nil || !strings.Contains(err.Error(), tc.wantError) {
					t.Fatalf("receive = %v, %v, want original error %q", got, err, tc.wantError)
				}
				return
			}
			if err != nil || !proofcodec.ValuesEqual(got, frame) {
				t.Fatalf("receive = %v, %v, want original frame %s", got, err, tc.frame)
			}
		})
	}
}

// TestEvidenceSourceShape pins the receipt: provider, identity, the caller's
// extra keys, then proofs for the original evidence files; usage_evidence is null when
// empty.
func evidenceSource(directory, provider string, identity any, extra map[string]any) (map[string]any, error) {
	submission, err := submittedToolFacts(directory, "", ExecutionServices{})
	if err != nil {
		return nil, err
	}
	return submission.evidenceSource(directory, provider, identity, extra, ExecutionServices{})
}

func TestEvidenceSourceShape(t *testing.T) {
	directory := nativeSemanticToolFixture(t)
	peerSubmitSemantics(directory, map[string]any{"status": "PASS"})
	if err := writeAtomicJSON(filepath.Join(directory, "native-source.json"), map[string]any{"sessionId": "s-1", "turn": 1}); err != nil {
		t.Fatal(err)
	}
	events := peerEvent("s-1", "turn/end", map[string]any{"turn": 1, "reason": map[string]any{"kind": "completed"}}) + "\n"
	if err := os.WriteFile(filepath.Join(directory, "native-events.jsonl"), []byte(events), 0600); err != nil {
		t.Fatal(err)
	}
	if _, err := writeSubmittedAnswer(directory, "", ExecutionServices{}); err != nil {
		t.Fatal(err)
	}
	receipt, err := evidenceSource(directory, "dsh", "s-1", map[string]any{
		"native_turn":    json.Number("1"),
		"transcript":     "/t/transcript.jsonl",
		"usage_evidence": nil,
	})
	if err != nil {
		t.Fatal(err)
	}
	want := map[string]any{
		"provider": "dsh", "identity": "s-1",
		"native_turn": json.Number("1"), "transcript": "/t/transcript.jsonl",
		"usage_evidence": nil,
		"files":          proofsOf(t, directory, append(append([]string{}, nativeSourceFiles...), worker.ToolCallsFile, nativeToolContextFile)),
	}
	if !proofcodec.ValuesEqual(receipt, want) {
		t.Fatalf("receipt = %s", mustCanonical(t, receipt))
	}
}

func TestNativeSourceRejectsToolWorkspaceMismatch(t *testing.T) {
	directory := nativeSemanticToolFixture(t)
	peerSubmitSemantics(directory, map[string]any{"status": "PASS"}, openDSHTurn(t, directory, "s-1"))
	completeDSHTurn(t, directory, "s-1")
	if _, err := writeSubmittedAnswer(directory, "1", ExecutionServices{}); err != nil {
		t.Fatal(err)
	}
	source, err := evidenceSource(directory, "dsh", "s-1", nil)
	if err != nil {
		t.Fatal(err)
	}
	contextPath := filepath.Join(directory, nativeToolContextFile)
	context, err := readJSONFile(contextPath)
	if err != nil {
		t.Fatal(err)
	}
	objectOrEmpty(context)["workspace"] = t.TempDir()
	if err := writeAtomicJSON(contextPath, context); err != nil {
		t.Fatal(err)
	}
	if _, err := evidenceSource(directory, "dsh", "s-1", nil); err == nil || err.Error() != "native tool context differs from original workspace" {
		t.Fatalf("source capture accepted different tool workspace: %v", err)
	}
	// Keep the file proof valid so semantic validation owns the refusal.
	proof, err := fileProofOf(contextPath)
	if err != nil {
		t.Fatal(err)
	}
	objectOrEmpty(source["files"])[nativeToolContextFile] = proof
	if _, err := verifyNativeSource(directory, source, "dsh", ExecutionServices{}); err == nil || err.Error() != "native tool context differs from original workspace" {
		t.Fatalf("source verification accepted different tool workspace: %v", err)
	}
}

// proofsOf builds {name: proof} for the given evidence files.
func proofsOf(t *testing.T, directory string, names []string) map[string]any {
	t.Helper()
	out := map[string]any{}
	for _, name := range names {
		proof, err := fileProofOf(filepath.Join(directory, name))
		if err != nil {
			t.Fatal(err)
		}
		out[name] = proof
	}
	return out
}

func TestResolveNativePath(t *testing.T) {
	directory := t.TempDir()
	real := filepath.Join(directory, "real")
	if err := os.Mkdir(real, 0o755); err != nil {
		t.Fatal(err)
	}
	link := filepath.Join(directory, "link")
	if err := os.Symlink(real, link); err != nil {
		t.Skipf("symlinks unavailable: %v", err)
	}
	resolvedReal := resolveNativePath(real)
	if got := resolveNativePath(link); got != resolvedReal {
		t.Fatalf("resolveNativePath(%q) = %q, want %q", link, got, resolvedReal)
	}
	if got := resolveNativePath(filepath.Join(link, "child")); got != filepath.Join(resolvedReal, "child") {
		t.Fatalf("resolveNativePath = %q, want %q", got, filepath.Join(resolvedReal, "child"))
	}
	missing := filepath.Join(link, "nested", "child", "leaf")
	want := filepath.Join(resolvedReal, "nested", "child", "leaf")
	if got := resolveNativePath(missing); got != want {
		t.Fatalf("multi-level missing path = %q, want %q", got, want)
	}
	if err := os.MkdirAll(missing, 0755); err != nil {
		t.Fatal(err)
	}
	if got := resolveNativePath(missing); got != want {
		t.Fatalf("created path identity changed = %q, want %q", got, want)
	}
}

// The PATH-anchored install form derives a bundled file from the launcher's
// own directory: an anchor with its payload binds the resolved path, a
// missing payload or a missing anchor is simply not that install form.
func TestNativeAnchorLaunch(t *testing.T) {
	writeLauncher := func(dir, name string) {
		t.Helper()
		for _, file := range []string{name, name + ".exe"} {
			if err := os.WriteFile(filepath.Join(dir, file), []byte("launcher"), 0o700); err != nil {
				t.Fatal(err)
			}
		}
	}
	first, second := resolveNativePath(t.TempDir()), resolveNativePath(t.TempDir())
	writeLauncher(first, "Anchor")
	writeLauncher(second, "Other")
	payload := filepath.Join(second, "resources", "pkg", "tool.cjs")
	if err := os.MkdirAll(filepath.Dir(payload), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(payload, []byte("payload"), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", first+string(os.PathListSeparator)+second)
	t.Setenv("PATHEXT", ".EXE")

	path, source, ok := nativeAnchorLaunch([]string{"Anchor", "Other"}, "resources", "pkg", "tool.cjs")
	if !ok || path != payload || source != "PATH" {
		t.Fatalf("anchor launch = %q %q %v, want %q PATH true", path, source, ok, payload)
	}
	if _, _, ok := nativeAnchorLaunch([]string{"Anchor"}, "resources", "pkg", "tool.cjs"); ok {
		t.Fatal("an anchor without its payload resolved as a hit")
	}
	if _, _, ok := nativeAnchorLaunch([]string{"Absent"}, "resources", "pkg", "tool.cjs"); ok {
		t.Fatal("a missing anchor resolved as a hit")
	}
}

// The fixed-candidate form probes bounded paths and globs: a glob match picks
// the last sorted version directory, and only a regular file is a hit.
func TestNativeFixedLaunch(t *testing.T) {
	root := resolveNativePath(t.TempDir())
	for _, version := range []string{"896a0166b774037a", "ce4759538b7f2f1a"} {
		tool := filepath.Join(root, "versions", version, "tool.exe")
		if err := os.MkdirAll(filepath.Dir(tool), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(tool, []byte(version), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	// A sorted-last miss does not stop the probe at the candidate level: the
	// earlier literal candidate still wins by list order.
	literal := filepath.Join(root, "fixed", "tool")
	if err := os.MkdirAll(filepath.Dir(literal), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(literal, []byte("literal"), 0o600); err != nil {
		t.Fatal(err)
	}

	path, source, ok := nativeFixedLaunch(filepath.Join(root, "versions", "*", "tool.exe"))
	want := filepath.Join(root, "versions", "ce4759538b7f2f1a", "tool.exe")
	if !ok || path != want || source != "bundle" {
		t.Fatalf("glob launch = %q %q %v, want %q bundle true", path, source, ok, want)
	}
	path, _, ok = nativeFixedLaunch(literal, filepath.Join(root, "versions", "*", "tool.exe"))
	if !ok || path != literal {
		t.Fatalf("list order = %q %v, want the literal candidate first", path, ok)
	}
	if _, _, ok := nativeFixedLaunch(filepath.Join(root, "versions", "*", "absent.exe")); ok {
		t.Fatal("no regular file resolved as a hit")
	}
	if _, _, ok := nativeFixedLaunch(filepath.Join(root, "absent")); ok {
		t.Fatal("a missing path resolved as a hit")
	}
}
