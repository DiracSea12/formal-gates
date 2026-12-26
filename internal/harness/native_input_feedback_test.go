package harness

import (
	"errors"
	"io"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"formal-gates/internal/engine/definition"
	"formal-gates/internal/jsondoc"
)

func TestNativeInputFeedbackOrdersReceiptAndOriginalFailure(t *testing.T) {
	for _, scenario := range []struct {
		name, action, failedCall string
		written, settled         bool
	}{
		{"decline", "decline", "original-question", true, true},
		{"cancel", "cancel", "original-question", true, true},
		{"accepted-but-failed", "accept", "original-question", true, false},
		{"write-failed", "decline", "original-question", false, false},
		{"other-original-question", "decline", "other-question", true, false},
	} {
		t.Run(scenario.name, func(t *testing.T) {
			f := newDevinQuestionFixture(t, definition.HandlerDevelopmentBatch, false)
			if err := writeAtomicJSON(filepath.Join(f.job, "native-source.json"), map[string]any{"sessionId": "original-session"}); err != nil {
				t.Fatal(err)
			}
			input := devinOriginalQuestion(scenario.failedCall, "Original?")
			appendNativeInputEvent(t, f.job, map[string]any{"method": "session/update", "params": map[string]any{
				"sessionId": "original-session", "update": map[string]any{"sessionUpdate": "tool_call", "toolCallId": scenario.failedCall,
					"_meta": map[string]any{"cognition.ai/inferenceToolName": "ask_user_question"}, "rawInput": input["tool_input"]},
			}})
			events, err := os.OpenFile(filepath.Join(f.job, "native-events.jsonl"), os.O_APPEND|os.O_WRONLY, 0600)
			if err != nil {
				t.Fatal(err)
			}
			defer events.Close()
			f.client.eventsFile = events
			admitted := make(chan struct{})
			f.client.hooks.received = func(message any) error {
				if jsondoc.Get(message, "method") == "session/update" && jsondoc.Get(jsondoc.Get(jsondoc.Get(message, "params"), "update"), "status") == "failed" {
					close(admitted)
					return verifyNativeInput(f.job)
				}
				return nil
			}
			notifications := make(chan any, 1)
			f.client.hooks.notification = func(message any) { notifications <- message }
			params := map[string]any{"sessionId": "original-session", "toolCallId": "original-question", "message": "Original?", "requestedSchema": map[string]any{
				"type": "object", "properties": map[string]any{"original-field": map[string]any{"type": "string"}}, "required": []any{"original-field"},
			}}
			if err := f.client.holdInteraction(&devinFormInteraction, map[string]any{"method": "elicitation/create", "id": "original-frame"}, params); err != nil {
				t.Fatal(err)
			}
			records, err := readNativePendings(f.job)
			if err != nil || len(records) != 1 {
				t.Fatal(records, err)
			}
			pending := jsondoc.Object(records[0])
			selection := nativeSelection{Choice: 1, Values: []any{"original-value"}}
			if scenario.action != "accept" {
				selection, err = nativeFormActionSelection(pending, nativeTestProjection(t, f.job, pending), scenario.action)
				if err != nil {
					t.Fatal(err)
				}
			}
			candidate, err := prepareNativeAnswerTest(t, nativeHeldQuestion{f.job, pending}, selection)
			if err != nil {
				t.Fatal(err)
			}
			if err := submitNativeAnswer(candidate, "original-host"); err != nil {
				t.Fatal(err)
			}
			writing, finishWrite := make(chan struct{}), make(chan struct{})
			var once sync.Once
			unblock := func() { once.Do(func() { close(finishWrite) }) }
			defer unblock()
			f.client.stdin = immediateReplyWriter{write: func(body []byte) (int, error) {
				n := 0
				var writeErr error
				if scenario.written {
					n, writeErr = f.sent.Write(body)
				}
				close(writing)
				<-finishWrite
				if !scenario.written {
					return 0, io.ErrClosedPipe
				}
				return n, writeErr
			}}
			delivered := make(chan bool, 1)
			go func() { delivered <- f.client.deliverOneAnswer() }()
			<-writing
			if scenario.written {
				reply := decodeTestJSON(t, f.sent.String())
				if jsondoc.Get(reply, "id") != "original-frame" || jsondoc.Get(jsondoc.Get(reply, "result"), "action") != scenario.action {
					t.Fatal("the original ACP frame or action changed", reply)
				}
			}
			received := make(chan error, 1)
			go func() { _, err := f.client.receive(nil); received <- err }()
			failed := devinInputUpdate("original-session", scenario.failedCall, "ask_user_question", "failed")
			f.client.messages.put(failed)
			<-admitted
			var receiveErr error
			select {
			case err := <-received:
				t.Fatal("live feedback preceded the native write transaction", err)
			case <-time.After(100 * time.Millisecond):
			}
			semantic := make(chan error, 1)
			go func() { semantic <- verifyNativeInput(f.job) }()
			unblock()
			if !<-delivered {
				t.Fatal("the original answer was not consumed")
			}
			select {
			case receiveErr = <-received:
			case <-time.After(5 * time.Second):
				t.Fatal("live feedback did not finish after its receipt")
			}
			select {
			case err := <-semantic:
				var blocked *blockedError
				if scenario.settled && err != nil || !scenario.settled && (!errors.As(err, &blocked) || !blocked.host) {
					t.Fatal("semantic admission differed from the original write and input facts", err)
				}
			case <-time.After(5 * time.Second):
				t.Fatal("semantic admission did not finish after the native write")
			}
			if scenario.settled {
				if receiveErr != nil {
					t.Fatal("the original delivered user action became a capability failure", receiveErr)
				}
				select {
				case actual := <-notifications:
					if jsondoc.Get(jsondoc.Get(jsondoc.Get(actual, "params"), "update"), "toolCallId") != scenario.failedCall {
						t.Fatal("the original notification identity changed", actual)
					}
				default:
					t.Fatal("settled feedback skipped the original notification callback")
				}
			} else {
				var blocked *blockedError
				if !errors.As(receiveErr, &blocked) || !blocked.host {
					t.Fatal("a genuine original failure was hidden by delivery", receiveErr)
				}
			}
			if scenario.written {
				requireAnswerReceipt(t, candidate, "delivered")
			} else {
				rejectAnswerReceipt(t, candidate, "the original ACP write failed")
			}
		})
	}
}
