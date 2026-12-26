package harness

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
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

	proofcodec "formal-gates/internal/harness/proof"
	"formal-gates/internal/jsondoc"
	"formal-gates/internal/mcp"
)

// Exercise receipts from actual held requests and the unique native answer sender.
type answerReceiptFixture struct {
	t        *testing.T
	run, job string
	client   *nativeClient
	sent     bytes.Buffer
}

func newAnswerReceiptFixture(t *testing.T, provider string, ids ...int) *answerReceiptFixture {
	t.Helper()
	root := t.TempDir()
	// Establish isolated homes before any native path or candidate computation.
	for _, key := range []string{"HOME", "USERPROFILE", "LOCALAPPDATA", "APPDATA"} {
		t.Setenv(key, root)
	}
	f := &answerReceiptFixture{t: t, run: filepath.Join(root, "run")}
	f.job = filepath.Join(f.run, "jobs", "original")
	if err := os.MkdirAll(f.job, 0700); err != nil {
		t.Fatal(err)
	}
	created, ok := proofcodec.ProcessCreationTime(os.Getpid())
	if !ok {
		t.Fatal("cannot observe fixture process")
	}
	if err := writeAtomicJSON(filepath.Join(f.job, "process.json"), map[string]any{"pid": os.Getpid(), "started_at": created.Unix()}); err != nil {
		t.Fatal(err)
	}
	writeNativeTestRequest(t, f.job, provider)
	f.client = &nativeClient{directory: f.job, generation: 7, messages: newNativeQueue(), stdin: immediateReplyWriter{write: f.sent.Write}}
	// Invoke the same poller owner explicitly so each persistent boundary is inspectable.
	f.client.answerPoller.Do(func() {})
	for _, id := range ids {
		params := map[string]any{"sessionId": "receipt-session", "toolCall": map[string]any{"toolCallId": fmt.Sprintf("tool-%d", id), "title": fmt.Sprintf("Operation %d", id)}, "options": []any{map[string]any{"optionId": "allow-once", "name": "Allow once", "kind": "allow_once"}, map[string]any{"optionId": "reject-once", "name": "Reject once", "kind": "reject_once"}}}
		if err := f.client.holdInteraction(&acpPermissionInteraction, map[string]any{"id": id, "method": "session/request_permission"}, params); err != nil {
			t.Fatal(err)
		}
	}
	return f
}

func (f *answerReceiptFixture) prepare(question, choice, ordinal int) (string, NativeAnswerCandidate) {
	f.t.Helper()
	directory, err := NativeRequestPayloadDirectory(f.run, question)
	if err != nil {
		f.t.Fatal(err)
	}
	directory = filepath.Join(directory, "decisions")
	if err := os.MkdirAll(directory, 0700); err != nil {
		f.t.Fatal(err)
	}
	path := filepath.Join(directory, fmt.Sprintf("payload-%09d", ordinal))
	var stderr bytes.Buffer
	args := []string{"--run", f.run, "--question", fmt.Sprint(question), "--choice", fmt.Sprint(choice), "--save-decision", path}
	if code := runNativeRespondFlags(args, &stderr, "", nil); code != 0 {
		f.t.Fatalf("prepare exit=%d: %s", code, stderr.String())
	}
	decision, err := ReadNativeDecisionMaterial(path)
	if err != nil {
		f.t.Fatal(err)
	}
	return path, decision.NativeAnswerCandidate
}

func (f *answerReceiptFixture) submit(path string, want NativeAnswerCandidate) {
	f.t.Helper()
	saved, err := ReadNativeDecisionMaterial(path)
	if err != nil || !reflect.DeepEqual(saved.NativeAnswerCandidate, want) {
		f.t.Fatal("saved decision differs from the original candidate", saved, err)
	}
	var stderr bytes.Buffer
	calls := 0
	code := runNativeRespondFlags([]string{"--decision-file", path}, &stderr, "isolated-receipt-fixture", func(value any) error {
		calls++
		original, ok := value.(NativeAnswerCandidate)
		if !ok || !reflect.DeepEqual(original, want) {
			return fmt.Errorf("confirmation changed original candidate: %v", value)
		}
		return nil
	})
	if code != 0 || calls != 1 {
		f.t.Fatalf("submit exit=%d confirmations=%d: %s", code, calls, stderr.String())
	}
}

func requireAnswerReceipt(t *testing.T, candidate NativeAnswerCandidate, status string) {
	t.Helper()
	receipt, ok, err := RecordedNativeAnswer(candidate)
	if err != nil || !ok || receipt.Status != status {
		t.Fatalf("receipt = %+v, %v, %v; want exact %s", receipt, ok, err, status)
	}
	t.Logf("request=%v choice=%d exact receipt=%s", candidate.Pending["request_id"], candidate.Selection.Choice, status)
}

func rejectAnswerReceipt(t *testing.T, candidate NativeAnswerCandidate, reason string) {
	t.Helper()
	receipt, ok, err := RecordedNativeAnswer(candidate)
	if ok || receipt.Status == "queued" || receipt.Status == "delivered" {
		t.Fatalf("%s gained accepted receipt: %+v %v %v", reason, receipt, ok, err)
	}
	t.Logf("%s refused: receipt=%+v exact=%v error=%v", reason, receipt, ok, err)
}

func cloneAnswerReceiptCandidate(t *testing.T, candidate NativeAnswerCandidate) NativeAnswerCandidate {
	t.Helper()
	body, err := json.Marshal(candidate)
	if err != nil {
		t.Fatal(err)
	}
	var copy NativeAnswerCandidate
	if err := jsondoc.StrictDecode(body, &copy); err != nil {
		t.Fatal(err)
	}
	return copy
}

func readAnswerReceiptRecords(t *testing.T, job string) []map[string]any {
	t.Helper()
	body, err := os.ReadFile(filepath.Join(job, "interaction-pending.json"))
	if err != nil {
		t.Fatal(err)
	}
	var records []map[string]any
	if err := json.Unmarshal(body, &records); err != nil {
		t.Fatal(err)
	}
	t.Logf("persistent pending=%s", body)
	return records
}

func consumedAnswerPath(t *testing.T, candidate NativeAnswerCandidate) string {
	t.Helper()
	path, err := proofcodec.NativeConsumedAnswerPath(candidate.Directory, candidate.Pending)
	if err != nil {
		t.Fatal(err)
	}
	return path
}

func TestNativeAnswerReceiptRetainsActualOriginalSelection(t *testing.T) {
	f := newAnswerReceiptFixture(t, "dsh", 41, 42)
	firstPath, first := f.prepare(1, 1, 1)
	_, otherSelection := f.prepare(1, 2, 2)
	secondPath, second := f.prepare(2, 2, 1)
	f.submit(firstPath, first)
	requireAnswerReceipt(t, first, "queued")
	rejectAnswerReceipt(t, otherSelection, "unsent original alternate selection")
	awaitingSeen := false
	f.client.stdin = immediateReplyWriter{write: func(frame []byte) (int, error) {
		receipt, exact, err := RecordedNativeAnswer(first)
		if err != nil || exact || receipt.Status != "awaiting-delivery" {
			t.Fatalf("rename-to-send boundary gained accepted delivery: %+v %v %v", receipt, exact, err)
		}
		awaitingSeen = true
		return f.sent.Write(frame)
	}}
	if !f.client.deliverOneAnswer() {
		t.Fatal("original answer not consumed")
	}
	if !awaitingSeen {
		t.Fatal("actual send boundary was not exercised")
	}
	f.client.stdin = immediateReplyWriter{write: f.sent.Write}
	requireAnswerReceipt(t, first, "delivered")
	if got, want := f.sent.String(), "{\"id\":41,\"result\":{\"outcome\":{\"optionId\":\"allow-once\",\"outcome\":\"selected\"}}}\n"; got != want {
		t.Fatalf("actual first frame=%q want=%q", got, want)
	}
	rejectAnswerReceipt(t, otherSelection, "different selection after actual delivery")
	moved, err := NativeRequestPayloadDirectory(f.run, 1)
	if err != nil {
		t.Fatal(err)
	}
	original, err := NativeAnswerPayloadDirectory(second)
	if err != nil || moved != original {
		t.Fatalf("remaining request original binding moved incorrectly: %s %s %v", moved, original, err)
	}
	// The exact saved second candidate remains valid after its displayed position moves.
	f.submit(secondPath, second)
	requireAnswerReceipt(t, second, "queued")
	requireAnswerReceipt(t, first, "delivered")
	if !f.client.deliverOneAnswer() {
		t.Fatal("second original answer not consumed")
	}
	requireAnswerReceipt(t, first, "delivered")
	requireAnswerReceipt(t, second, "delivered")
	var consumed map[string]any
	body, err := os.ReadFile(consumedAnswerPath(t, second))
	if err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(body, &consumed); err != nil || consumed["request_id"] != "42" || consumed["option"] != "reject-once" {
		t.Fatalf("consumed is not actual second answer: %s %v", body, err)
	}
	records := readAnswerReceiptRecords(t, f.job)
	if len(records) != 2 {
		t.Fatal(records)
	}
	sum := sha256.Sum256([]byte(`{"cancel":false,"option":"allow-once","request_id":"41"}`))
	if got, want := records[0]["actualAnswerDigest"], hex.EncodeToString(sum[:]); got != want {
		t.Fatalf("persisted sender digest=%v want independently hashed actual answer=%s", got, want)
	}
	if records[0]["actualAnswerDigest"] == records[1]["actualAnswerDigest"] {
		t.Fatal("distinct actual answers share persisted digest")
	}
	wrongConnection := cloneAnswerReceiptCandidate(t, first)
	wrongConnection.Pending["connection"] = 8
	rejectAnswerReceipt(t, wrongConnection, "another original connection")
	wrongOperation := cloneAnswerReceiptCandidate(t, first)
	wrongOperation.Pending["toolCall"].(map[string]any)["title"] = "Another operation"
	rejectAnswerReceipt(t, wrongOperation, "changed original operation body")
	wrongOptions := cloneAnswerReceiptCandidate(t, first)
	wrongOptions.Pending["options"].([]any)[0].(map[string]any)["name"] = "Another original option"
	rejectAnswerReceipt(t, wrongOptions, "changed original options")
	// Subsequent messages leave the delivered answer receipt intact.
	f.client.messages.put(map[string]any{"id": 99, "result": map[string]any{}})
	_, ok := f.client.messages.get(nil)
	if !ok {
		t.Fatal("host continuation absent")
	}
	requireAnswerReceipt(t, first, "delivered")
	requireAnswerReceipt(t, second, "delivered")
	after := readAnswerReceiptRecords(t, f.job)
	if after[0]["actualAnswerDigest"] != records[0]["actualAnswerDigest"] || after[1]["actualAnswerDigest"] != records[1]["actualAnswerDigest"] {
		t.Fatal("continuation changed actual delivered selection")
	}
	if err := os.WriteFile(filepath.Join(f.job, "exit.json"), []byte(`{"exit_code":0}`), 0600); err != nil {
		t.Fatal(err)
	}
	reopened, err := ReadNativeDecisionMaterial(firstPath)
	if err != nil {
		t.Fatal(err)
	}
	// Fresh disk reads after job completion must not require process liveness.
	requireAnswerReceipt(t, reopened.NativeAnswerCandidate, "delivered")
	wantFrames := "{\"id\":41,\"result\":{\"outcome\":{\"optionId\":\"allow-once\",\"outcome\":\"selected\"}}}\n{\"id\":42,\"result\":{\"outcome\":{\"optionId\":\"reject-once\",\"outcome\":\"selected\"}}}\n"
	if f.sent.String() != wantFrames {
		t.Fatalf("actual sender frames=%q want=%q", f.sent.String(), wantFrames)
	}
}

func TestNativeAnswerReceiptRetainsDeclinedUserInput(t *testing.T) {
	f := newAnswerReceiptFixture(t, "zcode")
	params := map[string]any{"sessionId": "original-session", "requestId": "original-request", "questions": []any{map[string]any{"question": "Original question?"}}}
	if err := f.client.holdInteraction(&zcodeUserInputInteraction, map[string]any{"id": "original-frame", "method": zcodeUserInputMethod}, params); err != nil {
		t.Fatal(err)
	}
	questions, err := nativeRunQuestions(f.run)
	if err != nil || len(questions) != 1 {
		t.Fatal(questions, err)
	}
	candidate, err := prepareNativeAnswerTest(t, questions[0], nativeSelection{Decline: true})
	if err != nil {
		t.Fatal(err)
	}
	changed, err := RelayNativeInteractions(f.run, "original-host", nil, func(value any) error {
		return answerForm(t, value.(*mcp.Form), json.RawMessage(`{"action":"decline"}`))
	}, nil)
	if !changed || err != nil {
		t.Fatal(changed, err)
	}
	requireAnswerReceipt(t, candidate, "queued")
	if !f.client.deliverOneAnswer() {
		t.Fatal("original transport did not consume declined input")
	}
	requireAnswerReceipt(t, candidate, "delivered")
	other := cloneAnswerReceiptCandidate(t, candidate)
	other.Selection = nativeSelection{Cancel: true}
	rejectAnswerReceipt(t, other, "decline is not cancel")
	if f.sent.String() != "{\"id\":\"original-frame\",\"result\":{\"action\":\"decline\"}}\n" {
		t.Fatal("original decline frame changed", f.sent.String())
	}
	records := readAnswerReceiptRecords(t, f.job)
	want := sha256.Sum256([]byte(`{"cancel":false,"decline":true,"request_id":"original-request"}`))
	if len(records) != 1 || records[0]["actualAnswerDigest"] != hex.EncodeToString(want[:]) {
		t.Fatal("receipt omitted the actual decline action", records)
	}
}

func TestNativeAnswerReceiptRejectsFailedSend(t *testing.T) {
	f := newAnswerReceiptFixture(t, "dsh", 51)
	path, candidate := f.prepare(1, 1, 1)
	f.submit(path, candidate)
	requireAnswerReceipt(t, candidate, "queued")
	f.client.stdin = immediateReplyWriter{write: func([]byte) (int, error) { return 0, io.ErrClosedPipe }}
	if !f.client.deliverOneAnswer() {
		t.Fatal("failed-send answer not consumed")
	}
	receipt, ok, err := RecordedNativeAnswer(candidate)
	if ok || receipt.Status == "delivered" || err == nil || !strings.Contains(err.Error(), "NATIVE_ANSWER_SEND_FAILED") {
		t.Fatalf("failed send laundered: %+v %v %v", receipt, ok, err)
	}
	records := readAnswerReceiptRecords(t, f.job)
	if len(records) != 1 || records[0]["status"] != "pending" || records[0]["actualAnswerDigest"] != nil {
		t.Fatal("failed send persisted delivered fact", records)
	}
	if f.sent.Len() != 0 {
		t.Fatal("failed write produced protocol bytes")
	}
}

func TestNativeAnswerReceiptPrecedesImmediateConnectionClosure(t *testing.T) {
	f := newAnswerReceiptFixture(t, "dsh", 41, 42)
	path, candidate := f.prepare(1, 1, 1)
	f.submit(path, candidate)
	closed := make(chan error, 1)
	f.client.stdin = immediateReplyWriter{write: func(frame []byte) (int, error) {
		f.client.messages.put(map[string]any{"closed": "Native output closed"})
		go func() {
			_, err := f.client.receive(nil)
			closed <- err
		}()
		return f.sent.Write(frame)
	}}
	if !f.client.deliverOneAnswer() {
		t.Fatal("original answer was not consumed")
	}
	select {
	case err := <-closed:
		if !errors.Is(err, errNativeOutputClosed) {
			t.Fatalf("immediate connection closure = %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("connection closure did not settle the original delivery")
	}
	requireAnswerReceipt(t, candidate, "delivered")
	records := readAnswerReceiptRecords(t, f.job)
	if len(records) != 2 || records[1]["status"] != "invalidated" || records[1]["actualAnswerDigest"] != nil {
		t.Fatal("connection closure changed the unanswered request into a delivery", records)
	}
	if f.client.deliverOneAnswer() || f.sent.String() != "{\"id\":41,\"result\":{\"outcome\":{\"optionId\":\"allow-once\",\"outcome\":\"selected\"}}}\n" {
		t.Fatal("connection closure changed the original one-time answer", f.sent.String())
	}
}

func TestNativeAnswerReceiptSeparatesReconnectedTransport(t *testing.T) {
	f := newAnswerReceiptFixture(t, "dsh", 71)
	oldPath, oldCandidate := f.prepare(1, 1, 1)
	f.submit(oldPath, oldCandidate)
	if !f.client.deliverOneAnswer() {
		t.Fatal("original connection answer not consumed")
	}
	requireAnswerReceipt(t, oldCandidate, "delivered")
	oldConsumed, err := os.ReadFile(consumedAnswerPath(t, oldCandidate))
	if err != nil {
		t.Fatal(err)
	}
	var oldAnswer map[string]any
	if err := json.Unmarshal(oldConsumed, &oldAnswer); err != nil {
		t.Fatal(err)
	}
	if oldAnswer["connection"] != float64(f.client.generation) {
		t.Fatalf("unique submit omitted original connection: %s", oldConsumed)
	}
	// Execute the same pending invalidation owner that closes the original transport.
	oldClient := f.client
	oldClient.invalidatePendings("")
	f.client = &nativeClient{directory: f.job, generation: oldClient.generation + 1, messages: newNativeQueue(), stdin: immediateReplyWriter{write: f.sent.Write}}
	f.client.answerPoller.Do(func() {})
	// holdInteraction reads old records itself; no synthetic pending file is written.
	params := oldClient.holdings[0].params
	if err := f.client.holdInteraction(&acpPermissionInteraction, map[string]any{"id": 71, "method": "session/request_permission"}, params); err != nil {
		t.Fatal(err)
	}
	newPath, newCandidate := f.prepare(1, 1, 1)
	if jsondoc.ValuesEqual(oldCandidate.Pending["connection"], newCandidate.Pending["connection"]) {
		t.Fatal("transport fixture did not advance actual pending connection")
	}
	prior := readAnswerReceiptRecords(t, f.job)
	if len(prior) != 2 || prior[0]["connection"] != float64(oldClient.generation) || prior[1]["connection"] != float64(f.client.generation) {
		t.Fatalf("fresh transport did not preserve original persisted evidence: %v", prior)
	}
	requireAnswerReceipt(t, oldCandidate, "delivered")
	receipt, exact, err := RecordedNativeAnswer(newCandidate)
	if err != nil || exact || receipt.Status != "" {
		t.Fatalf("prior connection consumed answer blocked a fresh permission operation: receipt=%+v exact=%v error=%v", receipt, exact, err)
	}
	unchanged, err := os.ReadFile(consumedAnswerPath(t, oldCandidate))
	if err != nil || !bytes.Equal(oldConsumed, unchanged) {
		t.Fatal("read-only receipt changed original consumed evidence", err)
	}
	beforeNewSend := f.sent.Len()
	f.submit(newPath, newCandidate)
	requireAnswerReceipt(t, newCandidate, "queued")
	if !f.client.deliverOneAnswer() {
		t.Fatal("reconnected original answer not consumed")
	}
	requireAnswerReceipt(t, oldCandidate, "delivered")
	requireAnswerReceipt(t, newCandidate, "delivered")
	if f.sent.Len() <= beforeNewSend {
		t.Fatal("new original permission never reached its actual sender")
	}
	records := readAnswerReceiptRecords(t, f.job)
	if len(records) != 2 || records[0]["connection"] != float64(oldClient.generation) || records[1]["connection"] != float64(f.client.generation) {
		t.Fatalf("reconnected records lost original generations: %v", records)
	}
	// Equal answer semantics across connections are expected; their record bindings isolate them.
	if records[0]["actualAnswerDigest"] != records[1]["actualAnswerDigest"] {
		t.Fatal("same ACP answer semantics changed digest across connections")
	}
	reopened, err := ReadNativeDecisionMaterial(oldPath)
	if err != nil {
		t.Fatal(err)
	}
	requireAnswerReceipt(t, reopened.NativeAnswerCandidate, "delivered")
}
