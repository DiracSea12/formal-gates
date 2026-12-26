package mcp

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"strings"
	"sync"
	"testing"
	"time"

	"formal-gates/internal/engine/testkit"
	"formal-gates/internal/host"
	"formal-gates/internal/jsondoc"
)

func TestNativeDisplayNegotiationBindsPrivateCallbackToHost(t *testing.T) {
	channel := &HostChannel{}
	server := &server{channel: channel}
	for _, test := range []struct {
		provider      string
		version, want int
	}{
		{host.DeepSeek, 1, 1},
		{host.DeepSeek, 2, 2},
		{host.DeepSeek, 3, 0},
		{"dsh", 2, 0},
		{host.Codex, 2, 0},
	} {
		raw := fmt.Sprintf(`{"capabilities":{"experimental":{"formal-gates/confirmation-display":{"provider":%q,"version":%d}}}}`, test.provider, test.version)
		if _, err := server.initialize(json.RawMessage(raw)); err != nil {
			t.Fatal(err)
		}
		if version := channel.NativeConfirmationDisplayVersion(test.provider); version != test.want ||
			channel.NativeConfirmationDisplayVersion(host.Claude) != 0 || channel.SupportsConfirmationDisplay() != (test.want != 0) || channel.SupportsMCPApp() {
			t.Fatal("the connection negotiated a different host or display contract", test, version)
		}
		callback := inboundFrame{Method: "tools/call", Params: json.RawMessage(`{"name":"record_confirmation_display","_meta":{"formal-gates/owner":{"provider":"deepseek-harness","session":"parent"}}}`)}
		if server.slotFreeCall(callback) != (test.want == 2) {
			t.Fatal("only the negotiated reverse-display callback can overlap the original tool", test)
		}
	}
}

func TestNativeConfirmationKeepsRoutedResponseWhenTransportEnds(t *testing.T) {
	for _, timing := range []string{"buffered", "during-request"} {
		for _, ending := range []string{"eof", "cancel"} {
			t.Run(timing+"/"+ending, func(t *testing.T) {
				ctx, stop := context.WithCancelCause(context.Background())
				defer stop(context.Canceled)
				call := &ToolCall{scope: "original-run", cancel: stop, earlyReplies: map[string]inboundFrame{}}
				s := &server{ctx: context.Background(), errout: io.Discard,
					formSupported: true, active: call, pendingConfirm: map[string]chan inboundFrame{}, pendingOutbound: map[string]outboundCall{}}
				response := inboundFrame{ID: json.RawMessage(`"formal-gates-confirmation-1"`), Result: json.RawMessage(`{"action":"accept","content":{}}`)}
				if timing == "buffered" {
					s.routeResponse(response)
				}
				s.encoder = json.NewEncoder(writerFunc(func(body []byte) (int, error) {
					if bytes.Contains(body, []byte(`"method":"elicitation/create"`)) {
						if timing == "during-request" {
							s.routeResponse(response)
						}
						if ending == "eof" {
							s.closeTransport()
						} else {
							stop(context.Canceled)
						}
					}
					return len(body), nil
				}))
				form := &Form{Message: "original operation", RequestedSchema: map[string]any{"type": "object"}}
				done := make(chan error, 1)
				go func() { done <- s.confirmation(context.WithValue(ctx, ToolCallKey{}, call))(form) }()
				select {
				case err := <-done:
					if ending == "cancel" {
						if err == nil || form.Content != nil {
							t.Fatalf("cancelled operation accepted the response: %+v, %v", form, err)
						}
					} else if err != nil || form.Action != "accept" || string(form.Content) != "{}" {
						t.Fatalf("exact response lost at EOF: %+v, %v", form, err)
					}
				case <-time.After(10 * time.Second):
					t.Fatal("routed response did not settle after the transport ended")
				}
			})
		}
	}
}

func TestNativeConfirmationDoesNotSendKnownRejections(t *testing.T) {
	for _, failure := range []string{"foreign", "eof"} {
		for _, kind := range []string{"ordinary", "standard", "extended"} {
			t.Run(failure+"/"+kind, func(t *testing.T) {
				var out bytes.Buffer
				call := &ToolCall{scope: "original-run", cancel: func(error) {}, earlyReplies: map[string]inboundFrame{}}
				s := &server{ctx: context.Background(), encoder: json.NewEncoder(&out), errout: io.Discard,
					formSupported: kind != "extended", extendedFormSupported: kind == "extended", active: call,
					pendingConfirm: map[string]chan inboundFrame{}, pendingOutbound: map[string]outboundCall{}}
				problem := "another request"
				if failure == "foreign" {
					s.routeResponse(inboundFrame{ID: json.RawMessage(`"foreign"`), Result: json.RawMessage(`{"action":"accept"}`)})
				} else {
					s.closeTransport()
					problem = "transport closed"
				}
				var value any = operationConfirmation("original operation")
				if kind != "ordinary" {
					value = &Form{Message: "original operation", RequestedSchema: map[string]any{"type": "object"}}
				}
				err := s.confirmation(context.WithValue(context.Background(), ToolCallKey{}, call))(value)
				if err == nil || !strings.Contains(err.Error(), problem) {
					t.Fatalf("known rejection was lost: %v", err)
				}
				if out.Len() != 0 || len(s.pendingConfirm) != 0 || call.confirming != nil {
					t.Fatalf("known rejection left a host form or owned waiter: %s %+v", out.String(), call)
				}
			})
		}
	}
}

func TestNativeControlPermissionError(t *testing.T) {
	for _, code := range []string{"HOST_PERMISSION_REJECTED", "APPROVAL_CANCELLED", "APPROVAL_UNAVAILABLE", "ABORTED_BEFORE_DISPATCH", "AUTO_REVIEW_DENIED"} {
		t.Run(code, func(t *testing.T) {
			params := map[string]any{"root": "project", "run": 1, "material": "original", "summary": "permission"}
			wantParams, err := json.Marshal(params)
			if err != nil {
				t.Fatal(err)
			}
			failure := json.RawMessage(fmt.Sprintf(`{"code":-32000,"message":"original host detail","data":{"code":%q}}`, code))
			var server *server
			peer := writerFunc(func(body []byte) (int, error) {
				var request inboundFrame
				if err := json.Unmarshal(body, &request); err != nil || request.Method != "formal-gates/nativeControl" ||
					string(request.ID) != `"formal-gates-request-1"` || !bytes.Equal(request.Params, wantParams) {
					t.Fatal("wrong control request", string(body), err)
				}
				server.routeResponse(inboundFrame{ID: request.ID, Error: failure})
				return len(body), nil
			})
			server = newServer(t.Context(), peer, io.Discard, nil, nil, nil, false, nil)
			_, err = server.outboundRequest(t.Context(), nativeControlMethod, params)
			if err == nil || err.Error() != "host formal-gates/nativeControl failed: "+string(failure) ||
				errors.Is(err, ErrHostPermissionRejected) != (code == "HOST_PERMISSION_REJECTED") {
				t.Fatal("host decision or error text changed", err)
			}
		})
	}
}

func TestNativeControlKeepsRoutedResponseWhenTransportEnds(t *testing.T) {
	for _, ending := range []string{"eof", "cancel", "server-cancel"} {
		t.Run(ending, func(t *testing.T) {
			ctx, stop := context.WithCancelCause(context.Background())
			defer stop(context.Canceled)
			serverCtx, stopServer := context.WithCancel(context.Background())
			defer stopServer()
			call := &ToolCall{scope: "original-run", cancel: stop, earlyReplies: map[string]inboundFrame{}}
			s := &server{ctx: serverCtx, errout: io.Discard, active: call,
				pendingConfirm: map[string]chan inboundFrame{}, pendingOutbound: map[string]outboundCall{}}
			var sent []inboundFrame
			s.encoder = json.NewEncoder(writerFunc(func(body []byte) (int, error) {
				var request inboundFrame
				if err := json.Unmarshal(body, &request); err != nil {
					t.Fatal(err)
				}
				sent = append(sent, request)
				if request.Method == "formal-gates/nativeControl" {
					if string(request.ID) != `"formal-gates-request-1"` || !bytes.Contains(request.Params, []byte(`"operation":"original"`)) {
						t.Fatalf("unexpected host request: %s", body)
					}
					s.routeResponse(inboundFrame{ID: request.ID, Result: json.RawMessage(`{"accepted":true,"owner":"original"}`)})
					switch ending {
					case "eof":
						s.closeTransport()
					case "cancel":
						stop(context.Canceled)
					case "server-cancel":
						stopServer()
					}
				}
				return len(body), nil
			}))
			reply, err := s.outboundRequest(context.WithValue(ctx, ToolCallKey{}, call), "formal-gates/nativeControl", map[string]any{"operation": "original"})
			if ending == "eof" {
				if err != nil || string(reply) != `{"accepted":true,"owner":"original"}` || len(sent) != 1 {
					t.Fatalf("exact routed response lost at EOF: %s %v %+v", reply, err, sent)
				}
			} else if err == nil || len(reply) != 0 {
				t.Fatalf("cancelled control accepted a response: %s %v", reply, err)
			}
			if ending == "cancel" {
				if len(sent) != 2 || sent[1].Method != "notifications/cancelled" || string(sent[1].Params) != `{"requestId":"formal-gates-request-1"}` {
					t.Fatalf("request cancellation lost its original host identity: %+v", sent)
				}
			} else if len(sent) != 1 {
				t.Fatalf("control emitted an unrelated cancellation: %+v", sent)
			}
			if len(s.pendingOutbound) != 0 || call.confirming != nil {
				t.Fatal("settled control retained its waiter or scope")
			}
		})
	}
}

func TestNativeControlAdmitsOnlyItsOriginalPendingTool(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	in, feed := io.Pipe()
	out, writer := io.Pipe()
	defer feed.Close()
	defer out.Close()
	go func() {
		<-ctx.Done()
		_ = feed.Close()
		_ = out.Close()
	}()
	channel := &HostChannel{}
	original := map[string]any{"root": "original-project", "run": 1, "material": "original decision", "summary": "original permission"}
	code := make(chan int, 1)
	go func() {
		defer writer.Close()
		code <- ServeToolsWithContext(ctx, in, writer, io.Discard, nil, func(ctx context.Context, name string, _ json.RawMessage, _ func(any) error, _ json.RawMessage) (any, error) {
			if name == "drive" {
				return channel.NativeControl(ctx, original)
			}
			return "exact original body", nil
		}, nil, channel)
	}()
	encoder, decoder := json.NewEncoder(feed), json.NewDecoder(out)
	send := func(value any) {
		t.Helper()
		if err := encoder.Encode(value); err != nil {
			t.Fatal(err)
		}
	}
	read := func() map[string]any {
		t.Helper()
		var frame map[string]any
		if err := decoder.Decode(&frame); err != nil {
			t.Fatal(err)
		}
		return frame
	}
	tool := func(id int, name string, args any, relation any) {
		send(map[string]any{"id": id, "method": "tools/call", "params": map[string]any{
			"name": name, "arguments": args, "_meta": map[string]any{relatedRequestKey: relation},
		}})
	}
	send(map[string]any{"id": 1, "method": "initialize", "params": map[string]any{"capabilities": map[string]any{
		"experimental": map[string]any{nativeControlMethod: map[string]any{"provider": "deepseek-harness", "version": 2}},
	}}})
	read()
	begin := func(id int) (any, any) {
		t.Helper()
		tool(id, "drive", original, id)
		frame := read()
		relation := jsondoc.Get(jsondoc.Get(frame["params"], "_meta"), relatedRequestKey)
		if frame["method"] != nativeControlMethod || jsondoc.Get(relation, "request") != float64(id) || jsondoc.Get(relation, "control") != frame["id"] {
			t.Fatal("permission request lost its origin", frame)
		}
		return frame["id"], relation
	}
	refusal := func(id int, message string) {
		t.Helper()
		frame := read()
		if frame["id"] != float64(id) || jsondoc.Get(frame["error"], "message") != message {
			t.Fatal("request left its original permission scope", frame)
		}
	}
	reverse, relation := begin(41)
	tool(51, "worker", map[string]any{"operation": "operations", "root": "original-project", "run": 1}, 51)
	refusal(51, busyConfirmation)
	tool(42, "confirm_native", original, 42)
	refusal(42, busyConfirmation)
	tool(43, "drive", original, 43)
	refusal(43, busyConfirmation)
	tool(44, "confirm_native", original, map[string]any{"request": 41, "control": "another permission"})
	refusal(44, errNativeControlRequestUnavailable.Error())
	changed := map[string]any{"root": "original-project", "run": 1, "material": "another decision", "summary": "original permission"}
	tool(45, "confirm_native", changed, relation)
	refusal(45, errNativeControlRequestUnavailable.Error())
	tool(46, "confirm_native", original, relation)
	if accepted := read(); accepted["id"] != float64(46) || jsondoc.Get(accepted["result"], "isError") != false || !strings.Contains(fmt.Sprint(accepted["result"]), "exact original body") {
		t.Fatal("original pending tool was not admitted", accepted)
	}
	tool(47, "confirm_native", original, relation)
	refusal(47, errNativeControlRequestUnavailable.Error())
	send(map[string]any{"id": reverse, "result": map[string]any{"accepted": true}})
	if original := read(); original["id"] != float64(41) || jsondoc.Get(original["result"], "isError") != false {
		t.Fatal("original request lost the accepted result", original)
	}
	cancelled, pending := begin(48)
	send(map[string]any{"method": "notifications/cancelled", "params": map[string]any{"requestId": 48}})
	if note := read(); note["method"] != "notifications/cancelled" || jsondoc.Get(note["params"], "requestId") != cancelled {
		t.Fatal("cancellation lost the original reverse request", note)
	}
	if result := read(); result["id"] != float64(48) || jsondoc.Get(result["result"], "isError") != true {
		t.Fatal("cancelled original request completed", result)
	}
	tool(49, "confirm_native", original, pending)
	refusal(49, errNativeControlRequestUnavailable.Error())
	_ = feed.Close()
	if result := <-code; result != 0 {
		t.Fatal(result)
	}
}

func TestNativeCommandUsesTheOriginalLiveToolAndCancelsItsReverseRequest(t *testing.T) {
	const related = `41`
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	source := host.DeepSeek
	channel := &HostChannel{}
	channel.commandProvider.Store(&source)
	active := &ToolCall{relatedRequestID: json.RawMessage(related), caller: host.Call{Provider: source, DirectCommands: true}, earlyReplies: map[string]inboundFrame{}}
	server := &server{ctx: context.Background(), errout: io.Discard, active: active, pendingOutbound: map[string]outboundCall{}}
	forward := server.outboundRequest
	channel.forward.Store(&forward)
	var requests []inboundFrame
	server.encoder = json.NewEncoder(writerFunc(func(body []byte) (int, error) {
		var frame inboundFrame
		if err := json.Unmarshal(body, &frame); err != nil {
			t.Fatal(err)
		}
		requests = append(requests, frame)
		if frame.Method == NativeCommandMethod {
			cancel()
		}
		return len(body), nil
	}))
	command := map[string]any{"command": "original command", "callId": "original-source-native-call"}
	foreign := &ToolCall{relatedRequestID: json.RawMessage(`42`), caller: host.Call{Provider: host.Codex, DirectCommands: true}}
	if _, err := channel.Forward(context.WithValue(ctx, ToolCallKey{}, foreign), NativeCommandMethod, command); err == nil || len(requests) != 0 {
		t.Fatalf("foreign tool reached the command source: %v %+v", err, requests)
	}
	if _, err := channel.Forward(context.WithValue(ctx, ToolCallKey{}, active), NativeCommandMethod, command); err == nil || len(requests) != 2 {
		t.Fatalf("cancelled command did not cancel exactly its reverse request: %v %+v", err, requests)
	}
	var params map[string]any
	if err := json.Unmarshal(requests[0].Params, &params); err != nil {
		t.Fatal(err)
	}
	var reverseID string
	if err := json.Unmarshal(requests[0].ID, &reverseID); err != nil {
		t.Fatal(err)
	}
	relation := jsondoc.Get(params["_meta"], relatedRequestKey)
	if requests[0].Method != NativeCommandMethod || jsondoc.Get(relation, "request") != float64(41) || jsondoc.Get(relation, "control") != reverseID ||
		params["command"] != command["command"] || params["callId"] != command["callId"] {
		t.Fatalf("native command lost its exact root and original request: %+v", params)
	}
	if requests[1].Method != "notifications/cancelled" || string(requests[1].Params) != `{"requestId":`+string(requests[0].ID)+`}` ||
		len(server.pendingOutbound) != 0 || active.confirming != nil {
		t.Fatalf("cancellation altered the business form or another request: %+v", requests)
	}
}

type confirmationWaitContext struct {
	context.Context
	waiting chan struct{}
	once    sync.Once
}

func (c *confirmationWaitContext) Done() <-chan struct{} {
	c.once.Do(func() { close(c.waiting) })
	return c.Context.Done()
}

func TestNativeFormsWaitForTheirScope(t *testing.T) {
	for _, scenario := range []struct{ ending, method string }{
		{"answer", "form"}, {"cancel", "form"}, {"disconnect", "form"},
		{"answer", "nativeControl"}, {"cancel", "nativeControl"}, {"disconnect", "nativeControl"},
	} {
		t.Run(scenario.method+"/"+scenario.ending, func(t *testing.T) {
			ending := scenario.ending
			ctx, stop := context.WithCancelCause(context.Background())
			defer stop(context.Canceled)
			var out testkit.OutputBuffer
			call := &ToolCall{scope: "project-run", cancel: stop, earlyReplies: map[string]inboundFrame{}}
			s := &server{ctx: context.Background(), encoder: json.NewEncoder(&out), errout: io.Discard,
				formSupported: true, active: call, pendingConfirm: map[string]chan inboundFrame{}, pendingOutbound: map[string]outboundCall{}}
			ctx = context.WithValue(ctx, ToolCallKey{}, call)
			first := make(chan error, 1)
			go func() {
				first <- s.confirmation(ctx)(&Form{Message: "first", RequestedSchema: map[string]any{"type": "object"}})
			}()
			testkit.WaitOutput(t, &out, `"message":"first"`)
			secondCtx, cancelSecond := context.WithCancel(ctx)
			defer cancelSecond()
			queued := &confirmationWaitContext{Context: secondCtx, waiting: make(chan struct{})}
			second := make(chan error, 1)
			token := `"message":"second"`
			if scenario.method == "nativeControl" {
				token = `"operation":"second"`
				go func() {
					_, err := s.outboundRequest(queued, "formal-gates/nativeControl", map[string]any{"operation": "second"})
					second <- err
				}()
			} else {
				go func() {
					second <- s.confirmation(queued)(&Form{Message: "second", RequestedSchema: map[string]any{"type": "object"}})
				}()
			}
			select {
			case <-queued.waiting:
			case err := <-second:
				t.Fatal("second form did not wait for its scope", err)
			case <-time.After(10 * time.Second):
				t.Fatal("second form did not begin waiting")
			}
			switch ending {
			case "answer":
				s.routeResponse(inboundFrame{ID: json.RawMessage(`"formal-gates-confirmation-1"`), Result: json.RawMessage(`{"action":"accept","content":{}}`)})
				if err := <-first; err != nil {
					t.Fatal(err)
				}
				testkit.WaitOutput(t, &out, token)
				id := json.RawMessage(`"formal-gates-confirmation-2"`)
				if scenario.method == "nativeControl" {
					id = json.RawMessage(`"formal-gates-request-1"`)
				}
				s.routeResponse(inboundFrame{ID: id, Result: json.RawMessage(`{"action":"accept","content":{}}`)})
			case "cancel":
				cancelSecond()
			case "disconnect":
				s.closeTransport()
			}
			select {
			case err := <-second:
				if ending == "answer" && err != nil || ending != "answer" && (err == nil || strings.Contains(err.Error(), busyConfirmation)) {
					t.Fatalf("queued form %s: %v", ending, err)
				}
			case <-time.After(10 * time.Second):
				t.Fatal("queued form did not settle")
			}
			if ending != "answer" {
				if strings.Contains(out.String(), token) {
					t.Fatal("cancelled queued form reached the host", out.String())
				}
				if ending == "cancel" {
					s.routeResponse(inboundFrame{ID: json.RawMessage(`"formal-gates-confirmation-1"`), Result: json.RawMessage(`{"action":"accept","content":{}}`)})
				}
				select {
				case err := <-first:
					if ending == "cancel" && err != nil || ending == "disconnect" && err == nil {
						t.Fatalf("original form %s: %v", ending, err)
					}
				case <-time.After(10 * time.Second):
					t.Fatal("original form did not settle")
				}
			}
		})
	}
}

func TestNativeConcurrentRepliesKeepTheirRequestIdentity(t *testing.T) {
	for _, scenario := range []string{"buffered", "pending", "one-pending"} {
		t.Run(scenario, func(t *testing.T) {
			var out testkit.OutputBuffer
			a := &ToolCall{scope: "first-run", earlyReplies: map[string]inboundFrame{}}
			b := &ToolCall{scope: "second-run", earlyReplies: map[string]inboundFrame{}}
			s := &server{ctx: context.Background(), encoder: json.NewEncoder(&out), errout: io.Discard,
				formSupported: true, active: a, independentCalls: map[string]*ToolCall{"b": b}, pendingConfirm: map[string]chan inboundFrame{}, pendingOutbound: map[string]outboundCall{}}
			if scenario != "buffered" {
				first, second := make(chan inboundFrame, 1), make(chan inboundFrame, 1)
				s.pendingConfirm["formal-gates-confirmation-1"] = first
				if scenario == "pending" {
					s.pendingConfirm["formal-gates-confirmation-2"] = second
				}
				s.routeResponse(inboundFrame{ID: json.RawMessage(`"foreign"`), Result: json.RawMessage(`{"action":"accept"}`)})
				s.routeResponse(inboundFrame{ID: json.RawMessage(`"formal-gates-confirmation-1"`), Result: json.RawMessage(`{"owner":"first"}`)})
				if got := <-first; string(got.Result) != `{"owner":"first"}` {
					t.Fatal("foreign reply replaced the first response", got)
				}
				if scenario == "pending" {
					s.routeResponse(inboundFrame{ID: json.RawMessage(`"formal-gates-confirmation-2"`), Result: json.RawMessage(`{"owner":"second"}`)})
					if got := <-second; string(got.Result) != `{"owner":"second"}` {
						t.Fatal("foreign reply replaced the second response", got)
					}
				}
				return
			}
			s.routeResponse(inboundFrame{ID: json.RawMessage(`"foreign"`), Result: json.RawMessage(`{"action":"accept"}`)})
			s.routeResponse(inboundFrame{ID: json.RawMessage(`"formal-gates-confirmation-1"`), Result: json.RawMessage(`{"action":"accept","content":{}}`)})
			ctx, cancel := context.WithTimeout(context.WithValue(context.Background(), ToolCallKey{}, b), 10*time.Second)
			defer cancel()
			if err := s.confirmation(ctx)(&Form{Message: "second-run", RequestedSchema: map[string]any{"type": "object"}}); err != nil {
				t.Fatal("exact buffered reply lost its confirmation", err)
			}
		})
	}
}

func TestNativeBufferedReplyEndsWithItsOriginalCalls(t *testing.T) {
	var out testkit.OutputBuffer
	a := &ToolCall{id: json.RawMessage(`2`), scope: "first-run", earlyReplies: map[string]inboundFrame{}}
	b := &ToolCall{id: json.RawMessage(`3`), scope: "second-run", earlyReplies: map[string]inboundFrame{}}
	s := &server{ctx: context.Background(), encoder: json.NewEncoder(&out), errout: io.Discard,
		formSupported: true, active: a, independentCalls: map[string]*ToolCall{"3": b}, pendingConfirm: map[string]chan inboundFrame{}}
	s.routeResponse(inboundFrame{ID: json.RawMessage(`"formal-gates-confirmation-1"`), Result: json.RawMessage(`{"action":"accept","content":{}}`)})
	result, err := toolResult("done", nil)
	if err != nil {
		t.Fatal(err)
	}
	for _, id := range []string{"2", "3"} {
		if code := s.finishCall(toolCallResult{id: json.RawMessage(id), result: result}); code != -1 {
			t.Fatalf("call %s did not end: %d", id, code)
		}
	}
	current := &ToolCall{scope: "later-run", earlyReplies: map[string]inboundFrame{}}
	s.active, s.transportEOF = current, true
	err = s.confirmation(context.WithValue(context.Background(), ToolCallKey{}, current))(&Form{Message: "later", RequestedSchema: map[string]any{"type": "object"}})
	if err == nil || !strings.Contains(err.Error(), "not received") {
		t.Fatal("reply from finished calls answered a later call", err)
	}
}
