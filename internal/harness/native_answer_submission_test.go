package harness

import (
	"encoding/json"
	"os"
	"os/exec"
	"testing"
	"time"

	"formal-gates/internal/jsondoc"
)

func TestNativeAnswerSubmissionPeer(t *testing.T) {
	path := os.Getenv("NATIVE_ANSWER_SUBMISSION_CANDIDATE")
	if path == "" {
		return
	}
	decision, err := ReadNativeDecisionMaterial(path)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path+".ready", nil, 0600); err != nil {
		t.Fatal(err)
	}
	err = submitNativeAnswer(decision.NativeAnswerCandidate, "original-host-repeat")
	if err := json.NewEncoder(os.Stdout).Encode(map[string]any{"accepted": err == nil}); err != nil {
		t.Fatal(err)
	}
	os.Exit(0)
}

// The second submit crosses a real process boundary while the original sender
// is paused after consuming its answer and before persisting delivery.
func TestNativeAnswerSubmissionRejectsRepeatDuringDelivery(t *testing.T) {
	f := newAnswerReceiptFixture(t, "dsh", 41)
	path, candidate := f.prepare(1, 1, 1)
	if err := submitNativeAnswer(candidate, "original-host"); err != nil {
		t.Fatal(err)
	}
	if err := submitNativeAnswer(candidate, "queued-repeat"); err == nil {
		t.Fatal("a queued answer was overwritten")
	}
	entered, release, delivered := make(chan struct{}), make(chan struct{}), make(chan bool, 1)
	f.client.stdin = immediateReplyWriter{write: func(frame []byte) (int, error) {
		close(entered)
		<-release
		return f.sent.Write(frame)
	}}
	go func() { delivered <- f.client.deliverOneAnswer() }()
	<-entered
	released := false
	defer func() {
		if !released {
			close(release)
		}
	}()
	consumed, err := readJSONFile(consumedAnswerPath(t, candidate))
	if err != nil || jsondoc.Get(consumed, "request_id") != "41" {
		t.Fatal("sender did not reach the original consume boundary", consumed, err)
	}
	executable, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	command := exec.Command(executable, "-test.run=^TestNativeAnswerSubmissionPeer$", "-test.timeout=10s")
	command.Env = append(os.Environ(), "NATIVE_ANSWER_SUBMISSION_CANDIDATE="+path)
	type peerResult struct {
		body []byte
		err  error
	}
	repeated := make(chan peerResult, 1)
	go func() { body, err := command.CombinedOutput(); repeated <- peerResult{body, err} }()
	deadline := time.After(5 * time.Second)
	for {
		if _, err := os.Stat(path + ".ready"); err == nil {
			break
		}
		select {
		case <-deadline:
			t.Fatal("repeat process never reached submission")
		case <-time.After(10 * time.Millisecond):
		}
	}
	var result peerResult
	returned := false
	select {
	case result = <-repeated:
		returned = true
	case <-time.After(200 * time.Millisecond):
	}
	close(release)
	released = true
	if !<-delivered {
		t.Fatal("original answer was not consumed")
	}
	if !returned {
		select {
		case result = <-repeated:
		case <-time.After(5 * time.Second):
			t.Fatal("repeat submission stayed blocked after original delivery")
		}
	}
	var reply map[string]any
	if result.err != nil || json.Unmarshal(result.body, &reply) != nil || reply["accepted"] != false {
		t.Fatalf("repeat was accepted during consumption: %s %v", result.body, result.err)
	}
	if _, err := os.Stat(nativeAnswerPath(f.job)); !os.IsNotExist(err) {
		t.Fatal("duplicate answer was queued after original delivery", err)
	}
	requireAnswerReceipt(t, candidate, "delivered")
	if f.client.deliverOneAnswer() || f.sent.String() != "{\"id\":41,\"result\":{\"outcome\":{\"optionId\":\"allow-once\",\"outcome\":\"selected\"}}}\n" {
		t.Fatal("original request was not delivered exactly once", f.sent.String())
	}
}

func TestNativeAnswerSubmissionKeepsOneConcurrentSelection(t *testing.T) {
	f := newAnswerReceiptFixture(t, "dsh", 41)
	_, first := f.prepare(1, 1, 1)
	_, second := f.prepare(1, 2, 2)
	candidates := []NativeAnswerCandidate{first, second}
	start := make(chan struct{})
	type result struct {
		position int
		err      error
	}
	results := make(chan result, len(candidates))
	for i, candidate := range candidates {
		go func() {
			<-start
			results <- result{i, submitNativeAnswer(candidate, "original-host")}
		}()
	}
	close(start)
	winner := -1
	for range candidates {
		result := <-results
		if result.err == nil {
			if winner != -1 {
				t.Fatal("concurrent answers were both accepted")
			}
			winner = result.position
		}
	}
	if winner == -1 {
		t.Fatal("neither original answer was accepted")
	}
	requireAnswerReceipt(t, candidates[winner], "queued")
	rejectAnswerReceipt(t, candidates[1-winner], "concurrent unaccepted selection")
	if !f.client.deliverOneAnswer() || f.client.deliverOneAnswer() {
		t.Fatal("concurrent answers did not deliver once")
	}
	requireAnswerReceipt(t, candidates[winner], "delivered")
	frame := decodeTestJSON(t, f.sent.String())
	option := []string{"allow-once", "reject-once"}[winner]
	if jsondoc.Get(jsondoc.Get(jsondoc.Get(frame, "result"), "outcome"), "optionId") != option {
		t.Fatal("concurrent answer replaced the accepted choice", frame)
	}
}
