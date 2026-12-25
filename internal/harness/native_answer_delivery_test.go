package harness

import (
	"bytes"
	"encoding/json"
	"net"
	"os"
	"strings"
	"sync"
	"testing"

	"formal-gates/internal/engine/definition"
)

func TestNativeAnswerDeliveryKeepsParallelQuestionAndOriginalDecision(t *testing.T) {
	f := newDevinQuestionFixture(t, definition.HandlerGate, true)
	entered, release := make(chan struct{}), make(chan struct{})
	var once sync.Once
	unblock := func() { once.Do(func() { close(release) }) }
	defer unblock()
	var firstOutput bytes.Buffer
	firstHook := f.start(devinOriginalQuestion("first-tool", "First?"), immediateReplyWriter{write: func(body []byte) (int, error) {
		n, err := firstOutput.Write(body)
		close(entered)
		<-release
		return n, err
	}})
	firstRecord := f.pending("first-tool", "pending")
	secondHook := f.start(devinOriginalQuestion("second-tool", "Second?"), nil)
	f.pending("second-tool", "pending")
	first, err := prepareNativeAnswerTest(t, nativeHeldQuestion{f.job, firstRecord}, nativeSelection{Responses: []nativeQuestionResponse{{Choices: []int{1}}, {Choices: []int{1}}}})
	if err != nil || submitNativeAnswer(first, "original-host") != nil {
		t.Fatal("first original decision could not be submitted", err)
	}
	delivered := make(chan bool, 1)
	go func() { delivered <- f.client.deliverOneAnswer() }()
	<-entered
	if err := submitNativeAnswer(first, "repeat"); err == nil {
		t.Fatal("a consumed original decision accepted another answer")
	}
	questions, err := nativeRunQuestions(f.run)
	if err != nil || len(questions) != 1 || questions[0].Record["tool_use_id"] != "second-tool" {
		t.Fatal("a consumed question was displayed again or hid a different question", questions, err)
	}
	second, err := prepareNativeAnswerTest(t, questions[0], nativeSelection{Responses: []nativeQuestionResponse{{Choices: []int{2}}, {Choices: []int{1}}}})
	if err != nil || submitNativeAnswer(second, "original-host") != nil {
		t.Fatal("second original decision could not be submitted", err)
	}
	if receipt, exact, err := RecordedNativeAnswer(first); err != nil || exact || receipt.Status != "awaiting-delivery" {
		t.Fatal("the in-flight decision became an accepted delivery", receipt, exact, err)
	}
	if !f.client.deliverOneAnswer() || f.client.deliverOneAnswer() {
		t.Fatal("independent delivery could not finish while the first hook was writing")
	}
	secondResult := awaitDevinHook(t, secondHook)
	requireAnswerReceipt(t, second, "delivered")
	if receipt, exact, err := RecordedNativeAnswer(first); err != nil || exact || receipt.Status != "awaiting-delivery" {
		t.Fatal("parallel delivery replaced the first hook's in-flight answer", receipt, exact, err)
	}
	unblock()
	if !<-delivered || awaitDevinHook(t, firstHook).code != 0 {
		t.Fatal("first original hook did not finish delivery")
	}
	requireAnswerReceipt(t, first, "delivered")
	if secondResult.code != 0 || !strings.Contains(firstOutput.String(), `"First?":{"selected":["North, dock"]}`) || !strings.Contains(secondResult.out, `"Second?":{"selected":["Blue box"]}`) || f.sent.Len() != 0 {
		t.Fatal("original decisions crossed native requests or became ACP frames", firstOutput.String(), secondResult)
	}
	requireAnswerReceipt(t, first, "delivered")
	requireAnswerReceipt(t, second, "delivered")
}

func TestNativeAnswerDeliveryRetainsConcurrentConnectionEvidence(t *testing.T) {
	for _, written := range []bool{false, true} {
		name := "failed"
		if written {
			name = "written"
		}
		t.Run(name, func(t *testing.T) {
			f := newDevinQuestionFixture(t, definition.HandlerGate, true)
			connection, err := net.Dial("tcp", f.endpoint)
			if err != nil {
				t.Fatal(err)
			}
			defer connection.Close()
			if err := json.NewEncoder(connection).Encode(devinOriginalQuestion("original-tool", "Original?")); err != nil {
				t.Fatal(err)
			}
			firstRecord := f.pending("original-tool", "pending")
			first, err := prepareNativeAnswerTest(t, nativeHeldQuestion{f.job, firstRecord}, nativeSelection{Responses: []nativeQuestionResponse{{Choices: []int{1}}, {Choices: []int{1}}}})
			if err != nil || submitNativeAnswer(first, "original-host") != nil {
				t.Fatal("original decision could not be submitted", err)
			}
			old := f.client
			entered, release := make(chan struct{}), make(chan struct{})
			var once sync.Once
			unblock := func() { once.Do(func() { close(release) }) }
			defer unblock()
			old.stateMu.Lock()
			hold := old.holdings[0]
			send := hold.send
			hold.send = func(payload map[string]any) (func(error), error) {
				finish, err := send(payload)
				close(entered)
				<-release
				return finish, err
			}
			old.stateMu.Unlock()
			delivered := make(chan bool, 1)
			go func() { delivered <- old.deliverOneAnswer() }()
			var response nativeInteractionDelivery
			if err := json.NewDecoder(connection).Decode(&response); err != nil || response.Payload == nil {
				t.Fatal("original hook did not receive its response", response, err)
			}
			var stdout bytes.Buffer
			if written {
				if err := json.NewEncoder(&stdout).Encode(response.Payload); err != nil {
					t.Fatal(err)
				}
			}
			if err := json.NewEncoder(connection).Encode(nativeInteractionDelivery{Written: written, Error: "original write failed"}); err != nil {
				t.Fatal(err)
			}
			<-entered
			f.stop.Do(func() { close(old.answerStop) })
			old.invalidatePendings("")
			next := &nativeClient{directory: f.job, generation: old.generation + 1, messages: newNativeQueue(), stdin: immediateReplyWriter{write: f.sent.Write}}
			next.answerPoller.Do(func() {})
			params := map[string]any{"sessionId": "original-session", "toolCallId": "next-question", "message": "Next?", "requestedSchema": map[string]any{"type": "object", "properties": map[string]any{}}}
			if err := next.holdInteraction(&devinFormInteraction, map[string]any{"id": "next-frame", "method": "elicitation/create"}, params); err != nil {
				t.Fatal(err)
			}
			second, err := prepareHeldTest(t, f.job, 1, nativeSelection{Choice: 2})
			if err != nil {
				t.Fatal(err)
			}
			if err := submitNativeAnswer(second, "original-host"); err != nil {
				t.Fatal(err)
			}
			queued, err := os.ReadFile(nativeAnswerPath(f.job))
			if err != nil || old.deliverOneAnswer() {
				t.Fatal("ended connection consumed a fresh connection's answer", err)
			}
			unblock()
			if !<-delivered {
				t.Fatal("original answer was not consumed")
			}
			if written {
				if !strings.Contains(stdout.String(), `"Original?":{"selected":["North, dock"]}`) {
					t.Fatal("original hook stdout changed", stdout.String())
				}
				requireAnswerReceipt(t, first, "delivered")
			} else {
				rejectAnswerReceipt(t, first, "original connection failed before its write")
			}
			requireAnswerReceipt(t, second, "queued")
			if current, err := os.ReadFile(nativeAnswerPath(f.job)); err != nil || !bytes.Equal(current, queued) {
				t.Fatal("prior delivery changed the fresh connection's queued decision", err)
			}
			if !next.deliverOneAnswer() || next.deliverOneAnswer() {
				t.Fatal("fresh connection did not consume its own answer once")
			}
			requireAnswerReceipt(t, second, "delivered")
			if records := readAnswerReceiptRecords(t, f.job); len(records) != 2 {
				t.Fatal("concurrent delivery lost a connection's original record", records)
			}
		})
	}
}
