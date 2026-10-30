package harness

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
)

// Exercise receipts from actual held requests and the unique native answer sender.
type answerReceiptFixture struct {
	t        *testing.T
	run, job string
	client   *nativeClient
	sent     bytes.Buffer
}

func newAnswerReceiptFixture(t *testing.T, ids ...int) *answerReceiptFixture {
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
	f.client = &nativeClient{directory: f.job, generation: 7, messages: newNativeQueue(), stdin: immediateReplyWriter{write: f.sent.Write}, hooks: nativeHooks{observes: acpObservesDelivered}}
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
	if code := NativeRespond(args, &stderr); code != 0 {
		f.t.Fatalf("prepare exit=%d: %s", code, stderr.String())
	}
	candidate, err := ReadNativeAnswerCandidate(path)
	if err != nil {
		f.t.Fatal(err)
	}
	return path, candidate
}

func (f *answerReceiptFixture) submit(path string, want NativeAnswerCandidate) {
	f.t.Helper()
	var stderr bytes.Buffer
	calls := 0
	code := NativeRespondWithConfirmation([]string{"--decision-file", path}, &stderr, "isolated-receipt-fixture", func(value any) error {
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
	if ok || receipt.Status == "queued" || receipt.Status == "delivered" || receipt.Status == "observed" {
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
	if err := StrictDecode(body, &copy); err != nil {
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

func TestNativeAnswerReceiptRetainsActualOriginalSelection(t *testing.T) {
	f := newAnswerReceiptFixture(t, 41, 42)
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
	body, err := os.ReadFile(filepath.Join(f.job, "interaction-answer.consumed.json"))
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
	// The host attribution rule sees a genuinely later queue arrival.
	f.client.messages.put(map[string]any{"id": 99, "result": map[string]any{}})
	value, arrival, ok := f.client.messages.get(nil)
	if !ok {
		t.Fatal("host continuation absent")
	}
	f.client.observePendings(value.(map[string]any), arrival)
	requireAnswerReceipt(t, first, "observed")
	requireAnswerReceipt(t, second, "observed")
	after := readAnswerReceiptRecords(t, f.job)
	if after[0]["actualAnswerDigest"] != records[0]["actualAnswerDigest"] || after[1]["actualAnswerDigest"] != records[1]["actualAnswerDigest"] {
		t.Fatal("observed lost actual delivered selection")
	}
	if err := os.WriteFile(filepath.Join(f.job, "exit.json"), []byte(`{"exit_code":0}`), 0600); err != nil {
		t.Fatal(err)
	}
	reopened, err := ReadNativeAnswerCandidate(firstPath)
	if err != nil {
		t.Fatal(err)
	}
	// Fresh disk reads after job completion must not require process liveness.
	requireAnswerReceipt(t, reopened, "observed")
	wantFrames := "{\"id\":41,\"result\":{\"outcome\":{\"optionId\":\"allow-once\",\"outcome\":\"selected\"}}}\n{\"id\":42,\"result\":{\"outcome\":{\"optionId\":\"reject-once\",\"outcome\":\"selected\"}}}\n"
	if f.sent.String() != wantFrames {
		t.Fatalf("actual sender frames=%q want=%q", f.sent.String(), wantFrames)
	}
}

func TestNativeAnswerReceiptRejectsFailedSend(t *testing.T) {
	f := newAnswerReceiptFixture(t, 51)
	path, candidate := f.prepare(1, 1, 1)
	f.submit(path, candidate)
	requireAnswerReceipt(t, candidate, "queued")
	f.client.stdin = immediateReplyWriter{write: func([]byte) (int, error) { return 0, io.ErrClosedPipe }}
	if !f.client.deliverOneAnswer() {
		t.Fatal("failed-send answer not consumed")
	}
	receipt, ok, err := RecordedNativeAnswer(candidate)
	if ok || receipt.Status == "delivered" || receipt.Status == "observed" || err == nil || !strings.Contains(err.Error(), "NATIVE_ANSWER_SEND_FAILED") {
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

func TestNativeAnswerReceiptDoesNotInferLegacySelection(t *testing.T) {
	f := newAnswerReceiptFixture(t, 61)
	path, candidate := f.prepare(1, 1, 1)
	f.submit(path, candidate)
	if !f.client.deliverOneAnswer() {
		t.Fatal("original answer not consumed")
	}
	requireAnswerReceipt(t, candidate, "delivered")
	records := readAnswerReceiptRecords(t, f.job)
	// Project the actual successful sender record into the supported no-digest disk format.
	delete(records[0], "actualAnswerDigest")
	body, err := json.Marshal(records)
	if err != nil {
		t.Fatal(err)
	}
	pendingPath := filepath.Join(f.job, "interaction-pending.json")
	if err := os.WriteFile(pendingPath, body, 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(f.job, "exit.json"), []byte(`{"exit_code":0}`), 0600); err != nil {
		t.Fatal(err)
	}
	beforeSent := f.sent.String()
	for range 2 {
		reopened, err := ReadNativeAnswerCandidate(path)
		if err != nil {
			t.Fatal(err)
		}
		receipt, ok, err := RecordedNativeAnswer(reopened)
		if ok || receipt.Status != "" || err == nil || !strings.Contains(err.Error(), "NATIVE_ANSWER_RECEIPT_UNAVAILABLE") {
			t.Fatalf("legacy inferred exact selection: %+v %v %v", receipt, ok, err)
		}
	}
	after, err := os.ReadFile(pendingPath)
	if err != nil || !bytes.Equal(body, after) {
		t.Fatalf("readonly legacy receipt changed original: %v", err)
	}
	if f.sent.String() != beforeSent {
		t.Fatal("receipt re-submitted an old answer")
	}
	if _, err := os.Stat(filepath.Join(f.job, "interaction-answer.json")); !os.IsNotExist(err) {
		t.Fatal("receipt created an answer slot", err)
	}
}

// A fresh native transport retains prior pending evidence but must not inherit
// an earlier connection's consumed answer when ACP frame IDs restart.
func TestNativeAnswerReceiptSeparatesReconnectedTransport(t *testing.T) {
	f := newAnswerReceiptFixture(t, 71)
	oldPath, oldCandidate := f.prepare(1, 1, 1)
	f.submit(oldPath, oldCandidate)
	if !f.client.deliverOneAnswer() {
		t.Fatal("original connection answer not consumed")
	}
	requireAnswerReceipt(t, oldCandidate, "delivered")
	oldConsumed, err := os.ReadFile(filepath.Join(f.job, "interaction-answer.consumed.json"))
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
	f.client = &nativeClient{directory: f.job, generation: oldClient.generation + 1, messages: newNativeQueue(), stdin: immediateReplyWriter{write: f.sent.Write}, hooks: nativeHooks{observes: acpObservesDelivered}}
	f.client.answerPoller.Do(func() {})
	// holdInteraction reads old records itself; no synthetic pending file is written.
	params := oldClient.holdings[0].params
	if err := f.client.holdInteraction(&acpPermissionInteraction, map[string]any{"id": 71, "method": "session/request_permission"}, params); err != nil {
		t.Fatal(err)
	}
	newPath, newCandidate := f.prepare(1, 1, 1)
	if valuesEqual(oldCandidate.Pending["connection"], newCandidate.Pending["connection"]) {
		t.Fatal("transport fixture did not advance actual pending connection")
	}
	if len(f.client.priorPendings) != 1 {
		t.Fatalf("fresh transport did not read original persisted evidence: %v", f.client.priorPendings)
	}
	requireAnswerReceipt(t, oldCandidate, "delivered")
	receipt, exact, err := RecordedNativeAnswer(newCandidate)
	if err != nil || exact || receipt.Status != "" {
		t.Fatalf("prior connection consumed answer blocked a fresh permission operation: receipt=%+v exact=%v error=%v", receipt, exact, err)
	}
	unchanged, err := os.ReadFile(filepath.Join(f.job, "interaction-answer.consumed.json"))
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
	reopened, err := ReadNativeAnswerCandidate(oldPath)
	if err != nil {
		t.Fatal(err)
	}
	requireAnswerReceipt(t, reopened, "delivered")
}
