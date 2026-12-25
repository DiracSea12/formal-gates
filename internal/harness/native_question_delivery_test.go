package harness

import (
	"bytes"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	proofcodec "formal-gates/internal/harness/proof"
)

func TestNativeDecisionOwnershipSkipsOtherExecutionTransactions(t *testing.T) {
	f := newAnswerReceiptFixture(t, "dsh", 41)
	_, candidate := f.prepare(1, 1, 1)
	other := filepath.Join(f.run, "jobs", "other")
	writePendingsFile(t, other, "dsh", cliPendingPermission)
	unlock, err := lockNativeAnswer(other)
	if err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	go func() {
		belongs, err := NativeAnswerBelongsToRun(f.run, candidate)
		if err == nil && !belongs {
			err = errors.New("original decision lost its run")
		}
		done <- err
	}()
	select {
	case err := <-done:
		unlock()
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(5 * time.Second):
		unlock()
		t.Fatal("decision lookup waited for another execution", <-done)
	}
}

func TestNativeQuestionDisplayExcludesQueuedAnswerWithoutLosingOwnership(t *testing.T) {
	f := newAnswerReceiptFixture(t, "dsh", 41)
	path, candidate := f.prepare(1, 1, 1)
	if err := submitNativeAnswer(candidate, "original-host"); err != nil {
		t.Fatal(err)
	}
	belongs, err := NativeAnswerBelongsToRun(f.run, candidate)
	if err != nil || !belongs {
		t.Fatal("queued candidate lost original run ownership", belongs, err)
	}
	requireAnswerReceipt(t, candidate, "queued")
	var out, errout bytes.Buffer
	if code := NativeShow(f.run, &out, &errout); code != 0 || out.String() != "[]\n" {
		t.Fatal("queued answer was displayed as undecided", code, out.String(), errout.String())
	}
	if _, err := NativeRequestPayloadDirectory(f.run, 1); err == nil {
		t.Fatal("queued answer offered another displayed payload")
	}
	if code := runNativeRespondFlags([]string{"--run", f.run, "--choice", "2", "--save-decision", filepath.Join(f.run, "another-decision.json")}, &errout, "", nil); code == 0 {
		t.Fatal("queued answer offered another CLI decision")
	}
	if code := runNativeRespondFlags([]string{"--decision-file", path}, &errout, "original-host", func(any) error {
		t.Fatal("queued candidate opened another confirmation")
		return nil
	}); code == 0 {
		t.Fatal("queued candidate was submitted again")
	}
	changed, err := RelayNativeInteractions(f.run, "original-host", func(any) error {
		t.Fatal("queued answer asked its host again")
		return nil
	}, nil, nil)
	if err != nil || changed {
		t.Fatal(changed, err)
	}
	if !f.client.deliverOneAnswer() {
		t.Fatal("original answer was not delivered")
	}
	requireAnswerReceipt(t, candidate, "delivered")
}

func TestNativeQuestionRelayRechecksEachPendingInOneJob(t *testing.T) {
	f := newAnswerReceiptFixture(t, "dsh", 41, 42)
	calls := 0
	confirm := func(any) error { calls++; return nil }
	for want := 1; want <= 2; want++ {
		changed, err := RelayNativeInteractions(f.run, "original-host", confirm, nil, nil)
		if err != nil || !changed || calls != want {
			t.Fatal("pending snapshot asked beyond the current unanswered request", changed, calls, err)
		}
		if !f.client.deliverOneAnswer() {
			t.Fatal("accepted answer was not consumed")
		}
	}
	if pending, err := nativeRunQuestions(f.run); err != nil || len(pending) != 0 {
		t.Fatal("delivered requests remain actionable", pending, err)
	}
}

func TestNativeQuestionFailedSendAndWithdrawalRetainOriginalState(t *testing.T) {
	f := newAnswerReceiptFixture(t, "dsh", 41, 42)
	path, candidate := f.prepare(1, 1, 1)
	if err := submitNativeAnswer(candidate, "original-host"); err != nil {
		t.Fatal(err)
	}
	f.client.stdin = immediateReplyWriter{write: func([]byte) (int, error) { return 0, errors.New("original send failed") }}
	if !f.client.deliverOneAnswer() {
		t.Fatal("original answer was not attempted")
	}
	questions, err := nativeRunQuestions(f.run)
	if err != nil || len(questions) != 1 || questions[0].Record["request_id"] != "42" {
		t.Fatal("failed answer was asked again or hid an independent question", questions, err)
	}
	records := readAnswerReceiptRecords(t, f.job)
	if len(records) != 2 || !proofcodec.ValuesEqual(nativePendingBinding(records[0]), candidate.Pending) || records[0]["actualAnswerDigest"] != nil {
		t.Fatal("failed send changed the original pending body or claimed delivery", records)
	}
	body, err := os.ReadFile(consumedAnswerPath(t, candidate))
	if err != nil {
		t.Fatal(err)
	}
	actual, err := readNativeConsumedAnswer(f.job, candidate.Pending)
	if err != nil || actual["option"] != "allow-once" || !proofcodec.ValuesEqual(actual["connection"], candidate.Pending["connection"]) {
		t.Fatal("the original submitted payload was lost", actual, err)
	}
	belongs, err := NativeAnswerBelongsToRun(f.run, candidate)
	if err != nil || !belongs {
		t.Fatal("failed delivery lost original ownership", belongs, err)
	}
	checkFailure := func() {
		t.Helper()
		if receipt, exact, err := RecordedNativeAnswer(candidate); exact || receipt.Status == "delivered" || err == nil || !strings.Contains(err.Error(), "NATIVE_ANSWER_SEND_FAILED") || !strings.Contains(err.Error(), "original send failed") || !strings.Contains(err.Error(), consumedAnswerPath(t, candidate)) {
			t.Fatal("original delivery failure or payload location was lost", receipt, exact, err)
		}
	}
	checkFailure()
	var stderr bytes.Buffer
	if code := runNativeRespondFlags([]string{"--decision-file", path}, &stderr, "original-host", func(any) error {
		t.Fatal("an already answered request asked for confirmation again")
		return nil
	}); code == 0 {
		t.Fatal("failed original decision was submitted again")
	}
	f.client.invalidatePendings("41")
	questions, err = nativeRunQuestions(f.run)
	if err != nil || len(questions) != 1 || questions[0].Record["request_id"] != "42" {
		t.Fatal("withdrawal hid an independent request or offered the old request", questions, err)
	}
	belongs, err = NativeAnswerBelongsToRun(f.run, candidate)
	if err != nil || belongs {
		t.Fatal("withdrawn candidate retained pending ownership", belongs, err)
	}
	checkFailure()
	f.client.stdin = immediateReplyWriter{write: f.sent.Write}
	changed, err := RelayNativeInteractions(f.run, "original-host", func(any) error { return nil }, nil, nil)
	if !changed || err != nil || !f.client.deliverOneAnswer() {
		t.Fatal("original failure blocked independent delivery or was hidden", changed, err)
	}
	if err := NativeAnswerFailures(f.run); err == nil || !strings.Contains(err.Error(), "original send failed") {
		t.Fatal("retained sender failure was not available for host feedback", err)
	}
	if got, want := f.sent.String(), "{\"id\":42,\"result\":{\"outcome\":{\"optionId\":\"allow-once\",\"outcome\":\"selected\"}}}\n"; got != want {
		t.Fatal("an independent answer used the withdrawn request", got)
	}
	if current, err := os.ReadFile(consumedAnswerPath(t, candidate)); err != nil || !bytes.Equal(current, body) {
		t.Fatal("independent delivery replaced the original payload", err)
	}
	reopened, err := ReadNativeDecisionMaterial(path)
	if err != nil || submitNativeAnswer(reopened.NativeAnswerCandidate, "repeat") == nil {
		t.Fatal("reopening revived a withdrawn original answer", err)
	}
	checkFailure()
}
