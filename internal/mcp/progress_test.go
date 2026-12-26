package mcp

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"formal-gates/internal/engine/testkit"
)

// serveFixture runs the workflow serve over a pipe with one tool callback.
type serveFixture struct {
	feed     *io.PipeWriter
	out      testkit.OutputBuffer
	done     chan int
	interval time.Duration
}

func startServeFixture(t *testing.T, call func(context.Context, string, json.RawMessage, func(any) error, json.RawMessage) (any, error)) *serveFixture {
	t.Helper()
	in, feed := io.Pipe()
	f := &serveFixture{feed: feed, done: make(chan int, 1)}
	var stderr testkit.OutputBuffer
	ctx, cancel := context.WithCancel(context.Background())
	s := newServer(ctx, &f.out, &stderr, nil, call, nil, false, nil)
	s.progressInterval = 20 * time.Millisecond
	f.interval = s.progressInterval
	go func() {
		defer cancel()
		go s.readFrames(in)
		go s.resolveScopes()
		f.done <- s.serve()
	}()
	t.Cleanup(func() {
		feed.Close()
		select {
		case <-f.done:
		case <-time.After(10 * time.Second):
			t.Error("serve did not finish")
		}
		in.Close()
	})
	f.send(`{"id":1,"method":"initialize","params":{"protocolVersion":"2025-11-25","capabilities":{"elicitation":{"form":{}}}}}`)
	return f
}

func (f *serveFixture) send(line string) { fmt.Fprintln(f.feed, line) }

func TestServeDefaultProgressInterval(t *testing.T) {
	s := newServer(context.Background(), io.Discard, io.Discard, nil, nil, nil, false, nil)
	if s.progressInterval != time.Minute {
		t.Fatalf("default progress interval = %s, want one minute", s.progressInterval)
	}
}

// A long call keeps a host that asked for progress informed: elapsed time and
// the duty the call is waiting on.
func TestServeReportsProgressForALongCall(t *testing.T) {
	t.Parallel()
	for _, tool := range []string{"drive", "confirm_control", "confirm_conversation", "confirm_native", "configure", "configure_conversation", "select_intake"} {
		t.Run(tool, func(t *testing.T) {
			t.Parallel()
			release := make(chan struct{})
			var releaseOnce sync.Once
			stop := func() { releaseOnce.Do(func() { close(release) }) }
			defer stop()
			f := startServeFixture(t, func(ctx context.Context, name string, _ json.RawMessage, _ func(any) error, _ json.RawMessage) (any, error) {
				NoteDuty(ctx, "development.worker batch-1")
				<-release
				return map[string]any{"boundary": "COMPLETE"}, nil
			})
			started := time.Now()
			f.send(`{"id":2,"method":"tools/call","params":{"name":"` + tool + `","arguments":{},"_meta":{"progressToken":"wait-progress"}}}`)
			timer := time.NewTimer(f.interval + 10*time.Second)
			defer timer.Stop()
			poll := time.NewTicker(10 * time.Millisecond)
			defer poll.Stop()
			for !strings.Contains(f.out.String(), `"method":"notifications/progress"`) {
				select {
				case <-poll.C:
				case <-timer.C:
					t.Fatal("long call did not send its interval progress", f.out.String())
				}
			}
			if time.Since(started) < f.interval {
				t.Fatal("progress arrived before its interval", f.out.String())
			}
			testkit.WaitOutput(t, &f.out, `"method":"notifications/progress","params":{"message":"`+tool+` has been running for 0s`)
			testkit.WaitOutput(t, &f.out, `"progress":1,"progressToken":"wait-progress"`)
			// Progress runs beside the call, so the first ones can precede its duty.
			testkit.WaitOutput(t, &f.out, `; current duty: development.worker batch-1","progress":`)
			stop()
			testkit.WaitOutput(t, &f.out, `COMPLETE`)
		})
	}
}

func TestServeSendsNoProgressWithoutAToken(t *testing.T) {
	t.Parallel()
	release := make(chan struct{})
	var releaseOnce sync.Once
	stop := func() { releaseOnce.Do(func() { close(release) }) }
	defer stop()
	f := startServeFixture(t, func(context.Context, string, json.RawMessage, func(any) error, json.RawMessage) (any, error) {
		<-release
		return map[string]any{"boundary": "COMPLETE"}, nil
	})
	f.send(`{"id":2,"method":"tools/call","params":{"name":"drive","arguments":{}}}`)
	time.Sleep(f.interval + 100*time.Millisecond)
	stop()
	testkit.WaitOutput(t, &f.out, `COMPLETE`)
	if strings.Contains(f.out.String(), "notifications/progress") {
		t.Fatalf("progress without a token: %s", f.out.String())
	}
}

// A busy refusal names its real cause; a newer observation from the same
// session takes over the older wait instead of being refused.
func TestServeBusyWordingAndObservationTakeover(t *testing.T) {
	var calls atomic.Int32
	f := startServeFixture(t, func(ctx context.Context, name string, _ json.RawMessage, _ func(any) error, _ json.RawMessage) (any, error) {
		if calls.Add(1) == 1 {
			<-ctx.Done()
			return nil, ctx.Err()
		}
		return map[string]any{"boundary": "OBSERVED-AGAIN"}, nil
	})
	f.send(`{"id":2,"method":"tools/call","params":{"name":"drive","arguments":{"root":"project","run":1},"_meta":{"threadId":"thread-1"}}}`)
	for calls.Load() == 0 {
		time.Sleep(time.Millisecond)
	}
	f.send(`{"id":3,"method":"tools/call","params":{"name":"ordinary_control","arguments":{},"_meta":{"threadId":"thread-1"}}}`)
	testkit.WaitOutput(t, &f.out, `{"error":{"code":-32000,"message":"the previous drive call is still waiting for its result; retry this request after it returns"},"id":3,`)
	f.send(`{"id":5,"method":"tools/call","params":{"name":"drive","arguments":{"root":"project","run":1},"_meta":{"threadId":"thread-1"}}}`)
	testkit.WaitOutput(t, &f.out, `"id":2,"jsonrpc":"2.0","result":{"content":[{"text":"`+errObservationTakenOver.Error())
	testkit.WaitOutput(t, &f.out, `OBSERVED-AGAIN`)
	if !strings.Contains(f.out.String(), `"id":5,"jsonrpc":"2.0","result"`) || calls.Load() != 2 {
		t.Fatalf("the newer observation did not run once: %d %s", calls.Load(), f.out.String())
	}
}

func TestServeDifferentWorkflowWaitsDoNotBlockOrTakeOver(t *testing.T) {
	started := make(chan string, 4)
	finished := make(chan string, 4)
	f := startServeFixture(t, func(ctx context.Context, name string, raw json.RawMessage, confirm func(any) error, _ json.RawMessage) (any, error) {
		var input struct{ Run int }
		if err := json.Unmarshal(raw, &input); err != nil {
			return nil, err
		}
		identity := fmt.Sprintf("%s:%d", name, input.Run)
		started <- identity
		defer func() { finished <- identity }()
		if name == "confirm_control" {
			form := &Form{Message: identity, RequestedSchema: map[string]any{"type": "object", "properties": map[string]any{}}}
			if err := confirm(form); err != nil {
				return nil, err
			}
			return identity + ":" + string(form.Content), nil
		}
		<-ctx.Done()
		return nil, ctx.Err()
	})
	f.send(`{"id":2,"method":"tools/call","params":{"name":"drive","arguments":{"root":"project","run":1},"_meta":{"threadId":"thread-1"}}}`)
	if got := <-started; got != "drive:1" {
		t.Fatal(got)
	}
	f.send(`{"id":3,"method":"tools/call","params":{"name":"drive","arguments":{"root":"project","run":2},"_meta":{"threadId":"thread-1"}}}`)
	if got := <-started; got != "drive:2" {
		t.Fatal(got)
	}
	f.send(`{"id":4,"method":"tools/call","params":{"name":"confirm_control","arguments":{"root":"project","run":2}}}`)
	if got := <-started; got != "confirm_control:2" {
		t.Fatal(got)
	}
	testkit.WaitOutput(t, &f.out, `"message":"confirm_control:2"`)
	f.send(`{"id":5,"method":"tools/call","params":{"name":"confirm_control","arguments":{"root":"project","run":3}}}`)
	if got := <-started; got != "confirm_control:3" {
		t.Fatal(got)
	}
	testkit.WaitOutput(t, &f.out, `"message":"confirm_control:3"`)
	f.send(`{"method":"notifications/cancelled","params":{"requestId":2}}`)
	if got := <-finished; got != "drive:1" {
		t.Fatal("cancellation reached another original call", got)
	}
	f.send(`{"id":"formal-gates-confirmation-2","result":{"action":"accept","content":{"value":"third"}}}`)
	testkit.WaitOutput(t, &f.out, `third`)
	if got := <-finished; got != "confirm_control:3" {
		t.Fatal(got)
	}
	f.send(`{"id":"formal-gates-confirmation-1","result":{"action":"accept","content":{"value":"second"}}}`)
	testkit.WaitOutput(t, &f.out, `second`)
	if got := <-finished; got != "confirm_control:2" {
		t.Fatal(got)
	}
	select {
	case got := <-finished:
		t.Fatal("independent observation was taken over or cancelled", got)
	default:
	}
	f.send(`{"method":"notifications/cancelled","params":{"requestId":3}}`)
	if got := <-finished; got != "drive:2" {
		t.Fatal(got)
	}
	testkit.WaitOutput(t, &f.out, `"id":3,"jsonrpc":"2.0","result"`)
	if strings.Contains(f.out.String(), `"code":-32000`) {
		t.Fatal("independent workflow was refused", f.out.String())
	}
}

func TestServeWorkflowNextPreparesControlDuringDrive(t *testing.T) {
	const selection = `{"root":"project","run":1}`
	const abort = `{"root":"project","run":1,"fields":[{"name":"request","value":"ABORT"}]}`
	started := make(chan struct{})
	release := make(chan struct{})
	f := startServeFixture(t, func(ctx context.Context, name string, raw json.RawMessage, _ func(any) error, _ json.RawMessage) (any, error) {
		switch {
		case name == "drive" && string(raw) == selection:
			close(started)
			select {
			case <-release:
				return "original-drive-complete", nil
			case <-ctx.Done():
				return nil, ctx.Err()
			}
		case name == "workflow_next" && string(raw) == abort:
			return "original-abort-candidate", nil
		}
		return nil, fmt.Errorf("unexpected workflow call %s %s", name, raw)
	})
	f.send(`{"id":2,"method":"tools/call","params":{"name":"drive","arguments":` + selection + `}}`)
	select {
	case <-started:
	case <-time.After(time.Second):
		t.Fatal("original drive did not start")
	}
	f.send(`{"id":3,"method":"tools/call","params":{"name":"workflow_next","arguments":` + abort + `}}`)
	testkit.WaitOutput(t, &f.out, `"id":3,`)
	if !strings.Contains(f.out.String(), "original-abort-candidate") || strings.Contains(f.out.String(), `"id":2,`) {
		t.Fatal("candidate preparation blocked or replaced drive", f.out.String())
	}
	close(release)
	testkit.WaitOutput(t, &f.out, "original-drive-complete")
}

func TestServeIndependentFormAllowsOriginalRunControl(t *testing.T) {
	started := make(chan struct{})
	f := startServeFixture(t, func(ctx context.Context, name string, raw json.RawMessage, confirm func(any) error, _ json.RawMessage) (any, error) {
		var input struct{ Run int }
		if err := json.Unmarshal(raw, &input); err != nil {
			return nil, err
		}
		if name == "drive" {
			close(started)
			<-ctx.Done()
			return nil, ctx.Err()
		}
		if input.Run == 2 {
			form := &Form{Message: "run-two-form", RequestedSchema: map[string]any{"type": "object", "properties": map[string]any{}}}
			if err := confirm(form); err != nil {
				return nil, err
			}
			return "run-two-accepted:" + string(form.Content), nil
		}
		return "original-run-control-accepted", nil
	})
	f.send(`{"id":2,"method":"tools/call","params":{"name":"drive","arguments":{"root":"project","run":1}}}`)
	select {
	case <-started:
	case <-time.After(time.Second):
		t.Fatal("original observer did not start")
	}
	f.send(`{"id":3,"method":"tools/call","params":{"name":"confirm_control","arguments":{"root":"project","run":2}}}`)
	testkit.WaitOutput(t, &f.out, `"message":"run-two-form"`)
	f.send(`{"id":7,"method":"tools/call","params":{"name":"ordinary_control","arguments":{"root":"project","run":1}}}`)
	testkit.WaitOutput(t, &f.out, `"id":7,`)
	if !strings.Contains(f.out.String(), `"message":"the previous drive call is still waiting for its result; retry this request after it returns"},"id":7,`) {
		t.Fatalf("another run's form was reported as this wait's cause: %s", f.out.String())
	}
	f.send(`{"id":4,"method":"tools/call","params":{"name":"confirm_conversation","arguments":{"root":"project","run":1}}}`)
	testkit.WaitOutput(t, &f.out, `"id":4,`)
	if !strings.Contains(f.out.String(), `original-run-control-accepted`) {
		t.Fatalf("independent form blocked the original run control: %s", f.out.String())
	}
	if strings.Contains(f.out.String(), `"id":3,"jsonrpc":"2.0","result"`) {
		t.Fatalf("another run's control answered the original form: %s", f.out.String())
	}
	f.send(`{"id":5,"method":"tools/call","params":{"name":"confirm_control","arguments":{"root":"project","run":2}}}`)
	testkit.WaitOutput(t, &f.out, `"id":5,`)
	if !strings.Contains(f.out.String(), `"error":{"code":-32000,"message":"`+busyConfirmation+`"},"id":5,`) || strings.Count(f.out.String(), `"message":"run-two-form"`) != 1 {
		t.Fatalf("same-run native confirmation was not kept exclusive: %s", f.out.String())
	}
	f.send(`{"id":"formal-gates-confirmation-1","result":{"action":"accept","content":{"value":"run-two-choice"}}}`)
	testkit.WaitOutput(t, &f.out, `"id":3,"jsonrpc":"2.0","result"`)
	if !strings.Contains(f.out.String(), `run-two-accepted:`) || !strings.Contains(f.out.String(), `run-two-choice`) {
		t.Fatalf("original form did not receive its own response: %s", f.out.String())
	}
}

// A takeover the host cancels while the older wait is still unwinding never
// starts: workflow consumption is not restarted for a call nobody awaits.
func TestServeCancelledTakeoverDoesNotStart(t *testing.T) {
	var calls atomic.Int32
	unwind := make(chan struct{})
	f := startServeFixture(t, func(ctx context.Context, name string, _ json.RawMessage, _ func(any) error, _ json.RawMessage) (any, error) {
		calls.Add(1)
		<-ctx.Done()
		<-unwind
		return nil, ctx.Err()
	})
	f.send(`{"id":2,"method":"tools/call","params":{"name":"drive","arguments":{}}}`)
	for calls.Load() == 0 {
		time.Sleep(time.Millisecond)
	}
	f.send(`{"id":5,"method":"tools/call","params":{"name":"drive","arguments":{}}}`)
	f.send(`{"method":"notifications/cancelled","params":{"requestId":5}}`)
	f.send(`{"id":6,"method":"ping"}`)
	testkit.WaitOutput(t, &f.out, `"id":6`)
	close(unwind)
	testkit.WaitOutput(t, &f.out, `"id":2,"jsonrpc":"2.0","result"`)
	f.send(`{"id":7,"method":"ping"}`)
	testkit.WaitOutput(t, &f.out, `"id":7`)
	if calls.Load() != 1 || strings.Contains(f.out.String(), `"id":5`) {
		t.Fatalf("a cancelled takeover started: calls=%d %s", calls.Load(), f.out.String())
	}
}

func TestServeObservationKeepsAnOutboundNativeControl(t *testing.T) {
	ctx, cancel := context.WithCancelCause(context.Background())
	defer cancel(context.Canceled)
	var out testkit.OutputBuffer
	s := &server{ctx: context.Background(), encoder: json.NewEncoder(&out), errout: io.Discard,
		active:          &ToolCall{name: "drive", session: "thread-1", scope: "\x000", cancel: cancel},
		pendingOutbound: map[string]outboundCall{}, pendingConfirm: map[string]chan inboundFrame{},
		independentCalls: map[string]*ToolCall{}, callDone: make(chan toolCallResult, 1),
		call: func(context.Context, string, json.RawMessage, func(any) error, json.RawMessage) (any, error) {
			return "independent-control-accepted", nil
		}}
	ctx = context.WithValue(ctx, ToolCallKey{}, s.active)
	type controlResult struct {
		reply json.RawMessage
		err   error
	}
	finished := make(chan controlResult, 1)
	go func() {
		reply, err := s.outboundRequest(ctx, "formal-gates/nativeControl", map[string]any{"operation": "confirm"})
		finished <- controlResult{reply: reply, err: err}
	}()
	testkit.WaitOutput(t, &out, `"method":"formal-gates/nativeControl"`)
	var request struct {
		ID json.RawMessage `json:"id"`
	}
	if err := json.Unmarshal([]byte(strings.TrimSpace(out.String())), &request); err != nil {
		t.Fatal(err)
	}
	independent := inboundFrame{Method: "tools/call", ID: json.RawMessage(`6`), Params: json.RawMessage(`{"name":"confirm_conversation","arguments":{"root":"project","run":1}}`), Raw: json.RawMessage(`{"id":6}`)}
	if code := s.receive(independent); code != -1 {
		t.Fatalf("independent control returned %d", code)
	}
	select {
	case outcome := <-s.callDone:
		if outcome.err != nil || s.finishCall(outcome) != -1 {
			t.Fatalf("native control blocked an independent run: %+v", outcome)
		}
		testkit.WaitOutput(t, &out, "independent-control-accepted")
	case <-time.After(time.Second):
		t.Fatalf("native control blocked an independent run: %s", out.String())
	}
	second := make(chan controlResult, 1)
	go func() {
		reply, err := s.outboundRequest(ctx, "formal-gates/nativeControl", map[string]any{"operation": "other"})
		second <- controlResult{reply: reply, err: err}
	}()
	frame := inboundFrame{Method: "tools/call", ID: json.RawMessage(`5`), Params: json.RawMessage(`{"name":"drive","arguments":{},"_meta":{"threadId":"thread-1"}}`)}
	if code := s.receive(frame); code != -1 {
		t.Fatalf("receive returned %d", code)
	}
	if s.active.takeover != nil || context.Cause(ctx) != nil || !strings.Contains(out.String(), busyConfirmation) {
		t.Fatalf("native control did not retain its original observer: takeover=%v cause=%v output=%s", s.active.takeover, context.Cause(ctx), out.String())
	}
	s.routeResponse(inboundFrame{ID: request.ID, Result: json.RawMessage(`{"accepted":true}`)})
	select {
	case result := <-finished:
		if result.err != nil || string(result.reply) != `{"accepted":true}` {
			t.Fatalf("control lost its original reply: %s %v", result.reply, result.err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("original native control did not finish")
	}
	testkit.WaitOutput(t, &out, `"operation":"other"`)
	s.routeResponse(inboundFrame{ID: json.RawMessage(`"formal-gates-request-2"`), Result: json.RawMessage(`{"accepted":"other"}`)})
	select {
	case result := <-second:
		if result.err != nil || string(result.reply) != `{"accepted":"other"}` {
			t.Fatalf("queued native control lost its own reply: %s %v", result.reply, result.err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("queued native control did not finish")
	}
	s.receive(frame)
	if s.active.takeover == nil || !errors.Is(context.Cause(ctx), errObservationTakenOver) {
		t.Fatal("completed native control kept the observation occupied")
	}
}

func TestServeLivenessPingOmitsNullParams(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	var out testkit.OutputBuffer
	s := &server{ctx: ctx, encoder: json.NewEncoder(&out), errout: io.Discard,
		pendingOutbound: map[string]outboundCall{}, pendingConfirm: map[string]chan inboundFrame{}}
	finished := make(chan error, 1)
	go func() {
		_, err := s.outboundRequest(ctx, "ping", nil)
		finished <- err
	}()
	testkit.WaitOutput(t, &out, `"method":"ping"`)
	var request map[string]json.RawMessage
	if err := json.Unmarshal([]byte(strings.TrimSpace(out.String())), &request); err != nil {
		t.Fatal(err)
	}
	if _, present := request["params"]; present {
		t.Fatalf("parameterless ping carries params: %s", out.String())
	}
	s.routeResponse(inboundFrame{ID: request["id"], Result: json.RawMessage(`{}`)})
	select {
	case err := <-finished:
		if err != nil {
			t.Fatal(err)
		}
	case <-ctx.Done():
		t.Fatal("original ping did not accept its host response")
	}
}
