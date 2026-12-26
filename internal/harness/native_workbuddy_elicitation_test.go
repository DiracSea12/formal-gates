package harness

import (
	"encoding/json"
	"errors"
	"os"
	"strings"
	"testing"

	"formal-gates/internal/host"
	"formal-gates/internal/jsondoc"
	"formal-gates/internal/mcp"
)

func workbuddyFormFrame(t *testing.T) map[string]any {
	t.Helper()
	var frame map[string]any
	err := json.Unmarshal([]byte(`{
		"type":"control_request","request_id":"elic_transport_1",
		"request":{"subtype":"elicitation_create","sessionId":"original-session","toolCallId":"original-call","mode":"form",
		"message":"Fixture asks for original details","requestedSchema":{"type":"object","title":"Specimen","properties":{
			"note":{"type":"string","title":"Original note"},"count":{"type":"integer","minimum":1},
			"confirmed":{"type":"boolean"},"choice":{"type":"string","enum":["first","second"]}},
			"required":["note","count","confirmed","choice"],"additionalProperties":false},
		"_meta":{"codebuddy.ai":{"elicitationId":"elic_logical_1","sessionId":"original-session","toolCallId":"original-call"}}},
		"_meta":{"traceparent":"original-trace","baggage":"codebuddy.session_id=original-session"}
	}`), &frame)
	if err != nil {
		t.Fatal(err)
	}
	return frame
}

func TestWorkBuddyStructuredFormUsesOriginalRelayAndReply(t *testing.T) {
	f := newAnswerReceiptFixture(t, "workbuddy")
	f.client.hooks = workbuddyStreamHooks(nil)
	frame := workbuddyFormFrame(t)
	if err := workbuddyHoldInteraction(f.client, frame); err != nil {
		t.Fatal(err)
	}
	path := nativePendingPath(f.job)
	original := readCLIFile(t, path)
	request := jsondoc.Object(frame["request"])
	pending := readAnswerReceiptRecords(t, f.job)[0]
	for _, field := range []string{"_meta", "sessionId", "toolCallId", "mode", "message", "requestedSchema"} {
		if got := pending[field]; mustCanonical(t, got) != mustCanonical(t, request[field]) {
			t.Fatalf("original %s = %v, want %v", field, got, request[field])
		}
	}
	ordinaryPermission := func(any) error {
		t.Fatal("structured form became ordinary permission")
		return nil
	}
	var first string
	changed, err := RelayNativeInteractions(f.run, "fixture-host", ordinaryPermission, func(value any) error {
		form := value.(*mcp.Form)
		if fields := jsondoc.Object(form.RequestedSchema["properties"]); len(fields) != 4 || fields["choice"] == nil || fields["confirmed"] == nil || fields["count"] == nil || fields["note"] == nil {
			t.Fatal("original WorkBuddy fields were split into separate requests", fields)
		}
		body, err := json.Marshal(form)
		if err != nil {
			return err
		}
		first = string(body)
		return answerForm(t, form, json.RawMessage(`{"action":"cancel"}`))
	}, nil)
	if changed || !errors.Is(err, mcp.FormActionError("cancel")) || readCLIFile(t, path) != original || f.sent.Len() != 0 {
		t.Fatal("closing the host form changed the original request", changed, err)
	}
	if _, err := os.Stat(nativeAnswerPath(f.job)); !os.IsNotExist(err) {
		t.Fatal("closing the host form wrote an answer", err)
	}
	changed, err = RelayNativeInteractions(f.run, "fixture-host-reconnected", ordinaryPermission, func(any) error {
		t.Fatal("reconnect automatically reopened the dismissed form")
		return nil
	}, nil)
	if changed || err != nil {
		t.Fatal("reconnect changed the dismissed original request", changed, err)
	}
	material, err := NativeRequestPayloadDirectory(f.run, 1)
	if err != nil {
		t.Fatal(err)
	}
	if err := ReopenNativeForm(material, host.Call{}); err != nil {
		t.Fatal(err)
	}
	calls := 0
	changed, err = RelayNativeInteractions(f.run, "fixture-host-reconnected", ordinaryPermission, func(value any) error {
		calls++
		form := value.(*mcp.Form)
		body, err := json.Marshal(form)
		if err != nil {
			t.Fatal(err)
		}
		if string(body) != first {
			t.Fatal("reconnect changed the original form")
		}
		return answerForm(t, form, json.RawMessage(`{"action":"accept","content":{"choice":"2","confirmed":false,"count":7,"note":"line 1\nline 2"}}`))
	}, nil)
	if !changed || err != nil || calls != 1 || !f.client.deliverOneAnswer() {
		t.Fatal("original form was not delivered", changed, err, calls)
	}
	want := map[string]any{"type": "control_response", "response": map[string]any{
		"subtype": "success", "request_id": frame["request_id"], "response": map[string]any{"action": "accept", "content": map[string]any{
			"choice": "second", "confirmed": false, "count": 7, "note": "line 1\nline 2",
		}},
	}}
	if strings.TrimSpace(f.sent.String()) != mustCanonical(t, want) || f.client.deliverOneAnswer() {
		t.Fatal("the original process received the wrong response or received it twice", f.sent.String())
	}
}

func TestWorkBuddyStructuredFormWithdrawalUsesOriginalSession(t *testing.T) {
	f := newAnswerReceiptFixture(t, "workbuddy")
	for _, session := range []string{"original-session", "child-session"} {
		frame := workbuddyFormFrame(t)
		frame["request_id"] = "elic_transport_" + session
		request := jsondoc.Object(frame["request"])
		request["sessionId"] = session
		jsondoc.Object(jsondoc.Get(request["_meta"], "codebuddy.ai"))["sessionId"] = session
		if err := workbuddyHoldInteraction(f.client, frame); err != nil {
			t.Fatal(err)
		}
	}
	first := readAnswerReceiptRecords(t, f.job)[0]
	candidate, err := prepareNativeAnswerTest(t, nativeHeldQuestion{f.job, first}, nativeSelection{Cancel: true})
	if err != nil || submitNativeAnswer(candidate, "fixture-host") != nil {
		t.Fatal("could not queue fixture response", err)
	}
	notification := func(session string) {
		t.Helper()
		if err := workbuddyHoldInteraction(f.client, map[string]any{"type": "control_notification", "channel": "elicitation", "data": map[string]any{
			"elicitationId": "elic_logical_1", "_meta": map[string]any{"codebuddy.ai": map[string]any{"sessionId": session}},
		}}); err != nil {
			t.Fatal(err)
		}
	}
	notification("other-session")
	if got := readAnswerReceiptRecords(t, f.job)[0]["status"]; got != "pending" {
		t.Fatal("unrelated session withdrew original form", got)
	}
	notification("original-session")
	records := readAnswerReceiptRecords(t, f.job)
	if records[0]["status"] != "invalidated" || records[1]["status"] != "pending" || !f.client.deliverOneAnswer() || f.sent.Len() != 0 {
		t.Fatal("withdrawal sent a reply or changed an unrelated form", records, f.sent.String())
	}
	if err := submitNativeAnswer(candidate, "late-host"); err == nil {
		t.Fatal("withdrawn request accepted another reply")
	}
}

func TestWorkBuddySpecialCardsDoNotBecomeOrdinaryForms(t *testing.T) {
	for _, card := range []string{"weixinpay", "a2aApproval", "a2aAuthRequired"} {
		t.Run(card, func(t *testing.T) {
			f := newAnswerReceiptFixture(t, "workbuddy")
			frame := workbuddyFormFrame(t)
			request := jsondoc.Object(frame["request"])
			jsondoc.Object(jsondoc.Get(request["_meta"], "codebuddy.ai"))[card] = map[string]any{"native": "card data"}
			err := workbuddyHoldInteraction(f.client, frame)
			if err == nil || !strings.Contains(err.Error(), "WORKBUDDY_INTERACTION_UNAVAILABLE") || f.sent.Len() != 0 {
				t.Fatal("special card became ordinary form or sent an answer", err, f.sent.String())
			}
			if _, err := os.Stat(nativePendingPath(f.job)); !os.IsNotExist(err) {
				t.Fatal("special card was staged as an ordinary form", err)
			}
		})
	}
}
