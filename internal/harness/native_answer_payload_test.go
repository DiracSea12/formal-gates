package harness

import (
	"bytes"
	"encoding/json"
	"net"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"formal-gates/internal/engine/definition"
	"formal-gates/internal/jsondoc"
	"formal-gates/internal/mcp"
)

// Actual relay answers remain readable after a failed original stdout and an
// independent delivery, including actions which carry no answer text.
func TestNativeAnswerPayloadRetainsFailedHookAndIndependentDelivery(t *testing.T) {
	for _, scenario := range []struct {
		name, action, content string
		selection             nativeSelection
	}{
		{"choice-and-note", "accept", `{"choice_1":"1","choice_1-text_1":"  原备注，🌊\n原文  ","choice_2":"1","choice_2-text_2":""}`, nativeSelection{Responses: []nativeQuestionResponse{{Choices: []int{1}, Text: "  原备注，🌊\n原文  "}, {Choices: []int{1}}}}},
		{"text", "accept", `{"choice_1-text_1":"纯文字 🐳","choice_2":"1","choice_2-text_2":""}`, nativeSelection{Responses: []nativeQuestionResponse{{Text: "纯文字 🐳"}, {Choices: []int{1}}}}},
		{"decline", "decline", `{}`, nativeSelection{Decline: true}},
		{"cancel", "cancel", `{}`, nativeSelection{Cancel: true}},
	} {
		t.Run(scenario.name, func(t *testing.T) {
			f := newDevinQuestionFixture(t, definition.HandlerDevelopmentBatch, false)
			read, write, err := os.Pipe()
			if err != nil {
				t.Fatal(err)
			}
			read.Close()
			defer write.Close()
			firstHook := f.start(devinOriginalQuestion("original-question", "Original?"), write)
			original := f.pending("original-question", "pending")
			first, err := prepareNativeAnswerTest(t, nativeHeldQuestion{f.job, original}, scenario.selection)
			if err != nil {
				t.Fatal(err)
			}
			secondHook := f.start(devinOriginalQuestion("independent-question", "Independent?"), nil)
			f.pending("independent-question", "pending")
			calls := 0
			answer := func(value any) error {
				calls++
				form := value.(*mcp.Form)
				action, content := "accept", `{"choice_1":"1","choice_1-text_1":"","choice_2":"1","choice_2-text_2":""}`
				if strings.Contains(form.Message, "Original?") {
					action, content = scenario.action, scenario.content
				}
				return answerForm(t, form, json.RawMessage(`{"action":"`+action+`","content":`+content+`}`))
			}
			if scenario.selection.Cancel {
				if err := submitNativeAnswer(first, "original-host"); err != nil {
					t.Fatal(err)
				}
			} else if changed, err := RelayNativeInteractions(f.run, "original-host", nil, answer, nil); err != nil || !changed {
				t.Fatal("first public answer was not queued for its original sender", changed, err)
			}
			if !f.client.deliverOneAnswer() {
				t.Fatal("first public answer did not reach its original sender")
			}
			result := awaitDevinHook(t, firstHook)
			f.pending("original-question", "invalidated")
			if result.code != 2 || !strings.Contains(result.err, "write") {
				t.Fatal("closed stdout was reported as delivery", result)
			}
			retained, err := os.ReadFile(consumedAnswerPath(t, first))
			if err != nil {
				t.Fatal(err)
			}
			before := calls
			if changed, err := RelayNativeInteractions(f.run, "original-host", nil, answer, nil); err != nil || !changed || !f.client.deliverOneAnswer() {
				t.Fatal("original failure blocked another question", changed, err)
			}
			second := awaitDevinHook(t, secondHook)
			if second.code != 0 || !strings.Contains(second.out, `"Independent?":{"selected":["North, dock"]}`) || calls-before != 1 {
				t.Fatal("independent answer repeated the failed question or crossed its original channel", second, calls-before)
			}
			want, err := assembleNativeAnswerFromDirectory(first.Directory, first.Pending, first.Selection)
			if err != nil {
				t.Fatal(err)
			}
			want["connection"] = first.Pending["connection"]
			want["confirmation"] = "original-host"
			for range 2 {
				value, err := workerNativeInputs(f.job, "devin", 1)
				actual := jsondoc.Object(jsondoc.Get(value, "answer"))
				if err != nil || !jsondoc.ValuesEqual(nativeAnswerRequestBinding(jsondoc.Object(jsondoc.Get(value, "request"))), nativeAnswerRequestBinding(first.Pending)) || jsondoc.Get(jsondoc.Get(value, "request"), "status") != "invalidated" {
					t.Fatal("source changed the original request", value, err)
				}
				want["written_at"] = actual["written_at"]
				if actual["written_at"] == nil || !jsondoc.ValuesEqual(actual, want) || !strings.Contains(jsondoc.Text(jsondoc.Get(value, "deliveryError")), "NATIVE_ANSWER_SEND_FAILED") {
					t.Fatal("source lost the actual decision or its original failure", value, want)
				}
				if body, err := os.ReadFile(consumedAnswerPath(t, first)); err != nil || !bytes.Equal(body, retained) {
					t.Fatal("later delivery or fresh source read replaced the original answer", err)
				}
			}
			if _, err := os.Stat(filepath.Join(filepath.Dir(consumedAnswerPath(t, first)), "decisions")); !os.IsNotExist(err) {
				t.Fatal("source required a separate CLI candidate", err)
			}
			if _, err := os.Stat(filepath.Join(f.job, "interaction-answer.consumed.json")); !os.IsNotExist(err) {
				t.Fatal("sender retained a parallel single-slot answer owner", err)
			}
			if receipt, exact, err := RecordedNativeAnswer(first); exact || receipt.Status == "delivered" || err == nil || !strings.Contains(err.Error(), "NATIVE_ANSWER_SEND_FAILED") || submitNativeAnswer(first, "repeat") == nil {
				t.Fatal("withdrawn original answer gained delivery or submission", receipt, exact, err)
			}
			before = calls
			if changed, err := RelayNativeInteractions(f.run, "original-host", nil, answer, nil); changed || err != nil || calls != before {
				t.Fatal("retained failure became another question or blocking relay error", changed, err, calls)
			}
		})
	}
}

func TestNativeAnswerPayloadPreservesSameLabelEnum(t *testing.T) {
	f := newAnswerReceiptFixture(t, "devin")
	params := map[string]any{"sessionId": "original-session", "toolCallId": "enum-question", "message": "Original?", "requestedSchema": map[string]any{
		"type": "object", "properties": map[string]any{"标记": map[string]any{"type": "string", "oneOf": []any{
			map[string]any{"const": "北, dock", "title": "相同"}, map[string]any{"const": "蓝 🐳", "title": "相同"},
		}}}, "required": []any{"标记"},
	}}
	if err := f.client.holdInteraction(&devinFormInteraction, map[string]any{"id": "enum-frame", "method": "elicitation/create"}, params); err != nil {
		t.Fatal(err)
	}
	if changed, err := RelayNativeInteractions(f.run, "original-host", nil, func(value any) error {
		return answerForm(t, value.(*mcp.Form), json.RawMessage(`{"action":"accept","content":{"标记":"2"}}`))
	}, nil); err != nil || !changed || !f.client.deliverOneAnswer() {
		t.Fatal("original enum selection was not sent", changed, err)
	}
	frame := decodeTestJSON(t, f.sent.String())
	if jsondoc.Get(frame, "id") != "enum-frame" || jsondoc.Get(jsondoc.Get(jsondoc.Get(frame, "result"), "content"), "标记") != "蓝 🐳" {
		t.Fatal("same labels changed the selected protocol value", frame)
	}
	for range 2 {
		value, err := workerNativeInputs(f.job, "devin", 1)
		if err != nil || jsondoc.Get(jsondoc.Get(jsondoc.Get(value, "answer"), "answers"), "标记") != "蓝 🐳" {
			t.Fatal("source lost the exact same-label enum answer", value, err)
		}
	}
}

func TestNativeAnswerPayloadKeepsUnacknowledgedHook(t *testing.T) {
	f := newDevinQuestionFixture(t, definition.HandlerGate, true)
	connection, err := net.Dial("tcp", f.endpoint)
	if err != nil {
		t.Fatal(err)
	}
	defer connection.Close()
	if err := json.NewEncoder(connection).Encode(devinOriginalQuestion("unacknowledged-question", "Original?")); err != nil {
		t.Fatal(err)
	}
	original := f.pending("unacknowledged-question", "pending")
	candidate, err := prepareNativeAnswerTest(t, nativeHeldQuestion{f.job, original}, nativeSelection{Responses: []nativeQuestionResponse{{Choices: []int{2}, Text: "exact original note"}, {Choices: []int{1}}}})
	if err != nil || submitNativeAnswer(candidate, "original-host") != nil {
		t.Fatal(err)
	}
	done := make(chan bool, 1)
	go func() { done <- f.client.deliverOneAnswer() }()
	var response nativeInteractionDelivery
	if err := json.NewDecoder(connection).Decode(&response); err != nil || response.Payload == nil {
		t.Fatal("original reply never reached the hook connection", response, err)
	}
	connection.Close()
	if !<-done {
		t.Fatal("sender never consumed its original answer")
	}
	f.pending("unacknowledged-question", "invalidated")
	if receipt, exact, err := RecordedNativeAnswer(candidate); exact || receipt.Status == "delivered" || err == nil || !strings.Contains(err.Error(), "NATIVE_ANSWER_SEND_FAILED") {
		t.Fatal("missing stdout acknowledgement gained delivery", receipt, exact, err)
	}
	value, err := workerNativeInputs(f.job, "devin", 1)
	if err != nil || !strings.Contains(mustCanonical(t, value), "exact original note") || !strings.Contains(jsondoc.Text(jsondoc.Get(value, "deliveryError")), "EOF") {
		t.Fatal("unacknowledged original payload or error was lost", value, err)
	}
}

func TestNativeAnswerPayloadReleasesWithdrawnConnectionQueue(t *testing.T) {
	f := newAnswerReceiptFixture(t, "dsh", 41)
	_, original := f.prepare(1, 1, 1)
	if err := submitNativeAnswer(original, "original-host"); err != nil {
		t.Fatal(err)
	}
	f.client.invalidatePendings("")
	next := &nativeClient{directory: f.job, generation: f.client.generation + 1, messages: newNativeQueue(), stdin: immediateReplyWriter{write: f.sent.Write}}
	next.answerPoller.Do(func() {})
	if err := next.holdInteraction(&acpPermissionInteraction, map[string]any{"id": 41, "method": "session/request_permission"}, f.client.holdings[0].params); err != nil {
		t.Fatal(err)
	}
	if !next.deliverOneAnswer() || f.sent.Len() != 0 {
		t.Fatal("withdrawn queued answer was replayed to a new connection")
	}
	if answer, err := readNativeConsumedAnswer(f.job, original.Pending); err != nil || answer["option"] != "allow-once" {
		t.Fatal("withdrawn queued answer was discarded", answer, err)
	}
	questions, err := nativeRunQuestions(f.run)
	if err != nil || len(questions) != 1 || !jsondoc.ValuesEqual(questions[0].Record["connection"], next.generation) {
		t.Fatal("withdrawn queue hid a fresh original request", questions, err)
	}
	fresh, err := prepareNativeAnswerTest(t, questions[0], nativeSelection{Choice: 2})
	if err != nil || submitNativeAnswer(fresh, "original-host") != nil || !next.deliverOneAnswer() {
		t.Fatal("fresh original answer could not continue", err)
	}
	requireAnswerReceipt(t, fresh, "delivered")
	rejectAnswerReceipt(t, original, "withdrawn queued connection")
	if !strings.Contains(f.sent.String(), `"optionId":"reject-once"`) || strings.Contains(f.sent.String(), `"optionId":"allow-once"`) {
		t.Fatal("fresh connection did not retain its independent answer", f.sent.String())
	}
}

func TestNativeAnswerStaysWithItsOriginalLiveConnection(t *testing.T) {
	f := newAnswerReceiptFixture(t, "dsh", 41)
	_, original := f.prepare(1, 1, 1)
	other := &nativeClient{directory: f.job, generation: f.client.generation + 1}
	other.answerPoller.Do(func() {})
	if err := other.holdInteraction(&acpPermissionInteraction, map[string]any{"id": 42, "method": "session/request_permission"}, f.client.holdings[0].params); err != nil {
		t.Fatal(err)
	}
	if err := submitNativeAnswer(original, "original-host"); err != nil {
		t.Fatal(err)
	}
	if other.deliverOneAnswer() || !f.client.deliverOneAnswer() || f.sent.String() != "{\"id\":41,\"result\":{\"outcome\":{\"optionId\":\"allow-once\",\"outcome\":\"selected\"}}}\n" {
		t.Fatal("another live connection consumed the original answer", f.sent.String())
	}
	requireAnswerReceipt(t, original, "delivered")
}
