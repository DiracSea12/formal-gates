package harness

import (
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"os"
	"strconv"
	"strings"
	"testing"
	"time"

	"formal-gates/internal/coordination"
	"formal-gates/internal/host"
	"formal-gates/internal/jsondoc"
	"formal-gates/internal/mcp"
)

func TestRelayNativeFormActionsRespectOriginalRequest(t *testing.T) {
	for _, method := range []string{"mcpServer/elicitation/request", zcodeUserInputMethod, "item/tool/requestUserInput"} {
		for _, action := range []string{"decline", "cancel"} {
			for _, partial := range []bool{false, true} {
				t.Run(method+"/"+action+"/partial="+strconv.FormatBool(partial), func(t *testing.T) {
					record := map[string]any{"method": method, "questions": []any{
						map[string]any{"id": "first", "question": "First?"},
						map[string]any{"id": "second", "question": "Second?"},
						map[string]any{"id": "third", "question": "Third?"},
					}}
					var spec nativeInteractionSpec
					provider := "codex"
					if method == zcodeUserInputMethod {
						provider = "zcode"
						spec = zcodeUserInputInteraction
					} else {
						for _, original := range codexInteractionSpecs("thread", new(string)) {
							if original.method == method {
								spec = original
							}
						}
					}
					if method == "mcpServer/elicitation/request" {
						record["options"] = nativeDecisionOptions([]any{"accept", "decline", "cancel"})
						record["requestedSchema"] = map[string]any{"properties": map[string]any{
							"first": map[string]any{"type": "string"}, "second": map[string]any{"type": "string"}, "third": map[string]any{"type": "string"},
						}, "required": []any{"first", "second", "third"}}
					}
					run, directory := nativeRelayFixture(t, provider, record)
					original := readCLIFile(t, nativePendingPath(directory))
					calls := 0
					changed, err := RelayNativeInteractions(run, "original-host", nil, func(value any) error {
						form := value.(*mcp.Form)
						calls++
						response := `{"action":"` + action + `","content":{"unexpected":"must not be parsed"}}`
						if method == "mcpServer/elicitation/request" {
							fields := jsondoc.Object(form.RequestedSchema["properties"])
							if len(fields) != 3 || fields["first"] == nil || fields["second"] == nil || fields["third"] == nil {
								t.Fatal("original fields were split into separate requests", fields)
							}
							if partial {
								response = `{"action":"` + action + `","content":{"first":"first answer"}}`
							}
						} else if partial {
							response = `{"action":"` + action + `","content":{"text_1":"first answer"}}`
						}
						return answerForm(t, form, json.RawMessage(response))
					}, nil)
					if calls != 1 {
						t.Fatalf("asked %d times for one original form with action %s", calls, action)
					}
					if action == "cancel" || method == "item/tool/requestUserInput" {
						if changed || err == nil || !strings.Contains(err.Error(), action) || readCLIFile(t, nativePendingPath(directory)) != original {
							t.Fatal("unaccepted host response changed the original request", changed, err)
						}
						if _, err := os.Stat(nativeAnswerPath(directory)); !os.IsNotExist(err) {
							t.Fatal("unaccepted host response wrote an answer", err)
						}
						return
					}
					if !changed || err != nil {
						t.Fatal("original action was not submitted", changed, err)
					}
					answer, err := readJSONFile(nativeAnswerPath(directory))
					if err != nil || jsondoc.Get(answer, "request_id") != "original-request" || jsondoc.Text(jsondoc.Get(answer, "connection")) != "1" || jsondoc.Get(answer, "answers") != nil {
						t.Fatal("action lost its binding or retained accepted fields", answer, err)
					}
					changed, err = RelayNativeInteractions(run, "original-host", nil, func(any) error {
						t.Fatal("unconsumed answer prompted again")
						return nil
					}, nil)
					if changed || err != nil {
						t.Fatal(changed, err)
					}
					hold := &nativePendingHold{requestID: "original-request", method: method, frameID: "original-frame", params: record, spec: &spec, status: "pending"}
					var wire bytes.Buffer
					client := &nativeClient{directory: directory, generation: 1, holdings: []*nativePendingHold{hold}, stdin: immediateReplyWriter{write: wire.Write}}
					if !client.deliverOneAnswer() || hold.status != "delivered" {
						t.Fatal("original transport did not consume the action", hold.status)
					}
					want := map[string]any{"id": "original-frame", "result": map[string]any{"action": action}}
					if strings.TrimSpace(wire.String()) != mustCanonical(t, want) || client.deliverOneAnswer() {
						t.Fatal("wrong or repeated original protocol reply", wire.String())
					}
				})
			}
		}
	}
}

func TestRelayNativeTransportFailureDoesNotBecomeUserAction(t *testing.T) {
	for _, action := range []string{"", "accept", "decline", "cancel"} {
		t.Run(action, func(t *testing.T) {
			run, directory := nativeRelayFixture(t, "codex", map[string]any{"method": "mcpServer/elicitation/request", "options": nativeDecisionOptions([]any{"accept", "decline", "cancel"}), "requestedSchema": map[string]any{"properties": map[string]any{}}})
			changed, err := RelayNativeInteractions(run, "original-host", nil, func(value any) error {
				// A cancelled wait may retain a reply as evidence without accepting it.
				form := value.(*mcp.Form)
				form.Action = action
				form.UnacceptedContent = json.RawMessage(`{"reason":"retained"}`)
				return io.ErrClosedPipe
			}, nil)
			if changed || !errors.Is(err, io.ErrClosedPipe) {
				t.Fatal("transport failure became a user decision", changed, err)
			}
			if _, err := os.Stat(nativeAnswerPath(directory)); !os.IsNotExist(err) {
				t.Fatal("transport failure wrote a response", err)
			}
			changed, err = RelayNativeInteractions(run, "reconnected-host", nil, func(value any) error {
				return answerForm(t, value.(*mcp.Form), json.RawMessage(`{"action":"accept","content":{}}`))
			}, nil)
			if !changed || err != nil {
				t.Fatal("transport failure suppressed first valid presentation", changed, err)
			}
		})
	}
}

func TestRelayNativeMultipleChoiceDeclineAndCancelKeepOriginalRequest(t *testing.T) {
	for _, action := range []string{"decline", "cancel"} {
		t.Run(action, func(t *testing.T) {
			options := []any{}
			for i := range 8 {
				options = append(options, map[string]any{"label": "Option " + strconv.Itoa(i), "value": strconv.Itoa(i)})
			}
			run, directory := nativeRelayFixture(t, "zcode", map[string]any{"method": zcodeUserInputMethod, "questions": []any{map[string]any{"question": "Select?", "multiSelect": true, "options": options}}})
			original := readCLIFile(t, nativePendingPath(directory))
			calls := 0
			changed, err := RelayNativeInteractions(run, "original-host", nil, func(value any) error {
				calls++
				form := value.(*mcp.Form)
				if len(jsondoc.Object(form.RequestedSchema["properties"])) != len(options) {
					t.Fatal("native form omitted original options")
				}
				response := `{"action":"` + action + `"}`
				return answerForm(t, form, json.RawMessage(response))
			}, nil)
			if calls != 1 {
				t.Fatal("native question did not use one request", action, calls)
			}
			answer, readErr := readJSONFile(nativeAnswerPath(directory))
			if action == "cancel" {
				if changed || !errors.Is(err, mcp.FormActionError("cancel")) || !os.IsNotExist(readErr) || readCLIFile(t, nativePendingPath(directory)) != original {
					t.Fatal("cancellation did not leave the original question pending", changed, answer, err, readErr)
				}
				return
			}
			if !changed || err != nil || readErr != nil || jsondoc.Get(answer, "request_id") != "original-request" || jsondoc.Get(answer, "decline") != true || jsondoc.Get(answer, "answers") != nil {
				t.Fatal("decline did not preserve the original request and action", changed, answer, err, readErr)
			}
		})
	}
}

func TestRelayNativeEmptyFormActionKeepsOriginalBinding(t *testing.T) {
	for _, action := range []string{"decline", "cancel"} {
		t.Run(action, func(t *testing.T) {
			record := map[string]any{"method": "mcpServer/elicitation/request", "options": nativeDecisionOptions([]any{"accept", "decline", "cancel"}), "requestedSchema": map[string]any{"properties": map[string]any{}}}
			run, directory := nativeRelayFixture(t, "codex", record)
			original := readCLIFile(t, nativePendingPath(directory))
			changed, err := RelayNativeInteractions(run, "original-host", nil, func(value any) error {
				return answerForm(t, value.(*mcp.Form), json.RawMessage(`{"action":"`+action+`"}`))
			}, nil)
			answer, readErr := readJSONFile(nativeAnswerPath(directory))
			if action == "cancel" {
				if changed || !errors.Is(err, mcp.FormActionError("cancel")) || !os.IsNotExist(readErr) || readCLIFile(t, nativePendingPath(directory)) != original {
					t.Fatal("dismissed empty form changed the original question", changed, answer, err, readErr)
				}
				return
			}
			if !changed || err != nil || readErr != nil || jsondoc.Get(answer, "request_id") != "original-request" || jsondoc.Get(answer, "answers") != nil {
				t.Fatal("empty form action was not preserved", changed, answer, err, readErr)
			}
			if jsondoc.Get(answer, "option") != action {
				t.Fatal("empty form action changed", answer)
			}
		})
	}
}

func TestRelayNativeDeclineCannotAnswerWithdrawnRequest(t *testing.T) {
	f := newAnswerReceiptFixture(t, "zcode")
	params := map[string]any{"requestId": "original-request", "sessionId": "original-session", "questions": []any{map[string]any{"question": "Original?"}}}
	if err := f.client.holdInteraction(&zcodeUserInputInteraction, map[string]any{"id": "original-frame", "method": zcodeUserInputMethod}, params); err != nil {
		t.Fatal(err)
	}
	changed, err := RelayNativeInteractions(f.run, "original-host", nil, func(value any) error {
		f.client.invalidatePendings("original-request")
		return answerForm(t, value.(*mcp.Form), json.RawMessage(`{"action":"decline"}`))
	}, nil)
	if changed || err == nil || !strings.Contains(err.Error(), "no longer pending") {
		t.Fatal("withdrawn request accepted an action", changed, err)
	}
	if _, err := os.Stat(nativeAnswerPath(f.job)); !os.IsNotExist(err) {
		t.Fatal("withdrawn request received an answer", err)
	}
}

func TestNativeFormReopenRequiresAnIdleCurrentRequest(t *testing.T) {
	f := newAnswerReceiptFixture(t, "workbuddy")
	frame := workbuddyFormFrame(t)
	if err := workbuddyHoldInteraction(f.client, frame); err != nil {
		t.Fatal(err)
	}
	var material string
	_, err := RelayNativeInteractions(f.run, "original-host", nil, func(value any) error {
		form := value.(*mcp.Form)
		material = form.RequestMaterial
		form.Action = "cancel"
		return nil
	}, nil)
	if !errors.Is(err, ErrNativeFormDismissed) {
		t.Fatal("the original form was not dismissed", err)
	}
	unlock, err := lockFormPresentation(material)
	if err != nil {
		t.Fatal(err)
	}
	err = ReopenNativeForm(material, host.Call{})
	unlock()
	var busy *coordination.LockHeldError
	if !errors.As(err, &busy) {
		t.Fatal("reopening concealed the occupied presentation lock", err)
	}
	f.client.invalidatePendings(frame["request_id"].(string))
	if err := ReopenNativeForm(material, host.Call{}); err == nil {
		t.Fatal("reopened a withdrawn request")
	}
	records, err := nativeInteractionStatus(f.job)
	if err != nil || len(records) != 1 || jsondoc.Get(records[0], "status") != dismissedNativeForm || jsondoc.Get(records[0], "request_id") != frame["request_id"] {
		t.Fatal("a failed reopen changed the original dismissal", records, err)
	}
}

// A closed question stays listed while another process briefly holds its answer.
func TestDismissedFormsIncludeABusyQuestion(t *testing.T) {
	f := newAnswerReceiptFixture(t, "workbuddy")
	if err := workbuddyHoldInteraction(f.client, workbuddyFormFrame(t)); err != nil {
		t.Fatal(err)
	}
	var shown string
	if _, err := RelayNativeInteractions(f.run, "original-host", nil, func(value any) error {
		form := value.(*mcp.Form)
		shown, form.Action = form.Message, "cancel"
		return nil
	}, nil); !errors.Is(err, ErrNativeFormDismissed) {
		t.Fatal("the original form was not dismissed", err)
	}
	unlock, err := lockNativeAnswer(f.job)
	if err != nil {
		t.Fatal(err)
	}
	time.AfterFunc(200*time.Millisecond, unlock)
	forms, err := DismissedNativeForms(f.run)
	if err != nil || len(forms) != 1 || shown == "" || forms[0].Message != shown {
		t.Fatal("a busy question was reported as answered or lost its text", len(forms), shown, err)
	}
}

// One live request has one presentation even when foreground drives overlap.
func TestParallelNativeRelaySharesOriginalPresentation(t *testing.T) {
	run, directory := nativeRelayFixture(t, "codex", map[string]any{
		"method":    "item/tool/requestUserInput",
		"questions": []any{map[string]any{"id": "original-question", "question": "Original question?"}},
	})
	started, finish := make(chan struct{}), make(chan struct{})
	defer close(finish)
	done := make(chan error, 1)
	go func() {
		_, err := RelayNativeInteractions(run, "first-parent", nil, func(value any) error {
			form := value.(*mcp.Form)
			if form.Message != "Original question?" {
				t.Errorf("wrong original question: %q", form.Message)
			}
			close(started)
			<-finish
			return answerForm(t, form, json.RawMessage(`{"action":"cancel"}`))
		}, nil)
		done <- err
	}()
	select {
	case <-started:
	case err := <-done:
		t.Fatal("original question did not reach its host", err)
	case <-time.After(5 * time.Second):
		t.Fatal("original question did not reach its host")
	}
	changed, err := RelayNativeInteractions(run, "parallel-parent", nil, func(any) error {
		return errors.New("parallel drive presented the in-flight request")
	}, nil)
	if changed || err != nil {
		t.Fatal(changed, err)
	}
	// A native sender can publish diagnostics while the original form is open.
	client := &nativeClient{directory: directory}
	client.recordInteraction(map[string]any{"status": "native-sender-observed"})
	finish <- struct{}{}
	if err := <-done; !errors.Is(err, ErrNativeFormDismissed) {
		t.Fatal("original requester did not preserve the dismissal", err)
	}
	client.recordInteraction(map[string]any{"status": "native-sender-continued"})
	records, err := nativeInteractionStatus(directory)
	if err != nil || len(records) != 3 || jsondoc.Get(records[0], "status") != "native-sender-observed" ||
		jsondoc.Get(records[1], "status") != dismissedNativeForm || jsondoc.Get(records[1], "request_id") != "original-request" ||
		jsondoc.Get(records[2], "status") != "native-sender-continued" {
		t.Fatal("shared interaction evidence lost native or dismissal facts", records, err)
	}
	if _, err := os.Stat(nativeAnswerPath(directory)); !os.IsNotExist(err) {
		t.Fatal("dismissal delivered an answer", err)
	}
}
