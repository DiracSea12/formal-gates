package harness

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"testing"
	"time"

	"formal-gates/internal/engine/workflow"
	proofcodec "formal-gates/internal/harness/proof"
	"formal-gates/internal/host"
)

func TestNativeStopTransportPreservesDispatchBoundary(t *testing.T) {
	const method = "formal-gates/nativeChild"
	operation := workflow.ExecutionOperation{
		Ref: workflow.ExecutionRef{RunID: "original-run", Task: workflow.TaskKey{Node: "development", Step: "worker"},
			Generation: 1, AttemptID: "original-attempt", ExecutionID: "original-execution"},
		Kind: workflow.ExecutionStop, Parent: "original-parent", Provider: host.DeepSeek, RequestDigest: "original-request-digest",
		Locator: "original-child", ControlRequestID: "original-stop", StopDelivery: 27, Reason: "original user authorization",
		Reference: workflow.NativeHandle{Provider: host.DeepSeek, Payload: json.RawMessage(
			`{"provider":"deepseek-harness","session":"original-child","parent":"original-parent","runId":"original-activation"}`)},
	}
	for _, boundary := range []string{"cancelled-before-write", "eof-before-write", "eof-after-write", "partial-write"} {
		t.Run(boundary, func(t *testing.T) {
			operation := operation
			operation.Directory = t.TempDir()
			var output bytes.Buffer
			var writer io.Writer = &output
			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			var receive *io.PipeReader
			if boundary == "eof-after-write" {
				var pipe *io.PipeWriter
				receive, pipe = io.Pipe()
				t.Cleanup(func() { _ = receive.Close(); _ = pipe.Close() })
				writer = io.MultiWriter(&output, pipe)
			}
			if boundary == "partial-write" {
				writer = partialNativeStopWriter{&output}
			}
			server := newMCPServer(context.Background(), writer, io.Discard, nil, nil, nil, false, nil)
			unsent := boundary == "cancelled-before-write" || boundary == "eof-before-write"
			if boundary == "cancelled-before-write" {
				cancel()
			}
			if boundary == "eof-before-write" {
				server.closeTransport()
			}
			result := make(chan error, 1)
			go func() {
				_, err := server.outboundRequest(ctx, method, operation)
				result <- err
			}()
			if receive != nil {
				var frame struct {
					Method string
					Params workflow.ExecutionOperation
				}
				if err := json.NewDecoder(receive).Decode(&frame); err != nil {
					t.Fatal(err)
				}
				if frame.Method != method || frame.Params.ControlRequestID != operation.ControlRequestID ||
					frame.Params.StopDelivery != operation.StopDelivery || frame.Params.Parent != operation.Parent ||
					frame.Params.Locator != operation.Locator || frame.Params.Kind != operation.Kind ||
					frame.Params.Ref != operation.Ref || frame.Params.RequestDigest != operation.RequestDigest ||
					frame.Params.Reason != operation.Reason || !bytes.Equal(frame.Params.Reference.Payload, operation.Reference.Payload) {
					t.Fatal("transport sent a different native stop", frame)
				}
				server.closeTransport()
			}
			err := <-result
			if err == nil {
				t.Fatal("transport unexpectedly acknowledged stop")
			}
			fact := ExecutionOperationErrorFact(operation, err)
			if fact.StopNotSent != unsent || (output.Len() == 0) != unsent || fact.ControlRequestID != operation.ControlRequestID ||
				fact.StopDelivery != operation.StopDelivery || fact.Operation != workflow.ExecutionStop {
				t.Fatalf("stop evidence does not match transport outcome: %+v, bytes=%d", fact, output.Len())
			}
			caller := host.Call{Provider: operation.Provider, Session: operation.Parent}
			verified, err := VerifyExecutionObservation(operation, fact, caller, ExecutionServices{})
			if err != nil {
				t.Fatal(err)
			}
			operation.Kind = workflow.ExecutionObserve
			before, err := os.Stat(verified.Source)
			if err != nil {
				t.Fatal(err)
			}
			recovered, err := VerifyExecutionObservation(operation, workflow.ExecutionObservation{}, caller, ExecutionServices{})
			if unsent {
				if err != nil || !recovered.StopNotSent || recovered.EventID != verified.EventID || recovered.Source != verified.Source {
					t.Fatal("original unwritten evidence was lost before admission", recovered, err)
				}
				if after, err := os.Stat(recovered.Source); err != nil || !os.SameFile(before, after) {
					t.Fatal("recovery replaced the original stop evidence", err)
				}
			} else if !errors.Is(err, host.ErrInvocationPending) {
				t.Fatal("uncertain transport acquired unwritten-stop recovery evidence", recovered, err)
			}
		})
	}
}

type partialNativeStopWriter struct{ output *bytes.Buffer }

func (writer partialNativeStopWriter) Write(body []byte) (int, error) {
	written, _ := writer.output.Write(body[:len(body)/2])
	return written, io.ErrShortWrite
}

func TestNativeChildCancellationKeepsOriginalRequestAndLaterForm(t *testing.T) {
	input, feed := io.Pipe()
	output, writer := io.Pipe()
	t.Cleanup(func() {
		_ = feed.Close()
		_ = input.Close()
		_ = output.Close()
		_ = writer.Close()
	})
	ctx, stop := context.WithTimeout(context.Background(), 10*time.Second)
	defer stop()
	var stderr bytes.Buffer
	channel := &HostChannel{}
	done := make(chan int, 1)
	go func() {
		done <- ServeToolsWithContext(ctx, input, writer, &stderr, nil, func(_ context.Context, name string, _ json.RawMessage, confirm func(any) error, _ json.RawMessage) (any, error) {
			if name != "confirm" {
				return nil, fmt.Errorf("unexpected control %s", name)
			}
			return "original-form", confirm(NativeAnswerCandidate{Pending: map[string]any{"request_id": "41", "operation": "original-form"}})
		}, nil, channel)
	}()
	decoder := json.NewDecoder(output)
	send := func(value any) {
		t.Helper()
		body, err := json.Marshal(value)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := feed.Write(append(body, '\n')); err != nil {
			t.Fatal(err)
		}
	}
	read := func() map[string]any {
		t.Helper()
		var value map[string]any
		if err := decoder.Decode(&value); err != nil {
			t.Fatal(err)
		}
		return value
	}
	send(map[string]any{"id": 1, "method": "initialize", "params": map[string]any{"protocolVersion": "2025-06-18", "capabilities": map[string]any{"elicitation": map[string]any{"form": map[string]any{}}, "experimental": map[string]any{"formal-gates/nativeChild": map[string]any{"provider": host.DeepSeek, "version": 1}}}}})
	read()
	requestCtx, cancel := context.WithCancel(ctx)
	returned := make(chan error, 1)
	request := map[string]any{"operation": "start", "reference": map[string]any{"session": "original-child", "parent": "actual-parent"}}
	go func() {
		_, err := channel.NativeChild(requestCtx, request)
		returned <- err
	}()
	original := read()
	if original["method"] != "formal-gates/nativeChild" || !proofcodec.ValuesEqual(original["params"], request) {
		t.Fatal("native request identity changed", original)
	}
	cancel()
	cancelled := read()
	if cancelled["method"] != "notifications/cancelled" || getOf(cancelled["params"], "requestId") != original["id"] {
		t.Fatal("native cancellation lost its original request", cancelled)
	}
	if err := <-returned; !errors.Is(err, context.Canceled) {
		t.Fatal("native cancellation did not return", err)
	}
	send(map[string]any{"id": original["id"], "result": map[string]any{"found": true, "accepted": true}})
	send(map[string]any{"id": 2, "method": "tools/call", "params": map[string]any{"name": "confirm", "arguments": map[string]any{}}})
	form := read()
	if form["method"] != "elicitation/create" {
		t.Fatal("later original form was poisoned by a late native reply", form)
	}
	send(map[string]any{"id": form["id"], "result": map[string]any{"action": "accept", "content": map[string]any{}}})
	reply := read()
	if getOf(reply["result"], "isError") == true || reply["error"] != nil {
		t.Fatal("later form did not finish", reply)
	}
	_ = feed.Close()
	if code := <-done; code != 0 || stderr.Len() != 0 {
		t.Fatalf("serve code=%d stderr=%s", code, stderr.String())
	}
	if channel.SupportsNativeChild(host.DeepSeek) {
		t.Fatal("closed connection retained native child capability")
	}
}

func TestNativeAdvertisementUsesRegisteredProvider(t *testing.T) {
	for _, provider := range host.InstallableIDs() {
		for _, capability := range []string{"formal-gates/nativeChild", "formal-gates/nativeControl"} {
			t.Run(provider+"/"+capability, func(t *testing.T) {
				input, feed := io.Pipe()
				output, writer := io.Pipe()
				ctx, stop := context.WithTimeout(context.Background(), 5*time.Second)
				t.Cleanup(func() {
					stop()
					_ = feed.Close()
					_ = input.Close()
					_ = output.Close()
					_ = writer.Close()
				})
				go func() {
					<-ctx.Done()
					_ = feed.Close()
					_ = output.Close()
				}()
				var stderr bytes.Buffer
				channel := &HostChannel{}
				done := make(chan int, 1)
				go func() {
					done <- ServeToolsWithContext(ctx, input, writer, &stderr, nil, func(_ context.Context, name string, _ json.RawMessage, confirm func(any) error, _ json.RawMessage) (any, error) {
						if name != "confirm" {
							return nil, fmt.Errorf("unexpected control %s", name)
						}
						return "original-form", confirm(NativeAnswerCandidate{Pending: map[string]any{"request_id": "41", "operation": "original-form"}})
					}, nil, channel)
				}()
				decoder := json.NewDecoder(output)
				send := func(value any) {
					t.Helper()
					body, err := json.Marshal(value)
					if err != nil {
						t.Fatal(err)
					}
					if _, err := feed.Write(append(body, '\n')); err != nil {
						t.Fatal(err)
					}
				}
				read := func() map[string]any {
					t.Helper()
					var value map[string]any
					if err := decoder.Decode(&value); err != nil {
						t.Fatal(err)
					}
					return value
				}
				version := 1
				if capability == nativeControlMethod {
					version = 2
				}
				send(map[string]any{"id": 1, "method": "initialize", "params": map[string]any{"protocolVersion": "2025-06-18", "capabilities": map[string]any{"elicitation": map[string]any{"form": map[string]any{}}, "experimental": map[string]any{capability: map[string]any{"provider": provider, "version": version}}}}})
				read()
				if capability == "formal-gates/nativeChild" {
					if !channel.SupportsNativeChild(provider) {
						t.Fatalf("canonical advertised provider %q was rejected", provider)
					}
					for _, other := range host.InstallableIDs() {
						if other != provider && channel.SupportsNativeChild(other) {
							t.Fatalf("advertisement leaked to %s", other)
						}
					}
					if channel.controlProvider.Load() != nil {
						t.Fatal("child advertisement enabled native control")
					}
				} else {
					actual := channel.controlProvider.Load()
					if actual == nil || *actual != provider {
						t.Fatalf("canonical advertised native control provider %q was rejected", provider)
					}
					if channel.childProvider.Load() != nil {
						t.Fatal("control advertisement enabled native child")
					}
				}
				invoke := func(requestCtx context.Context, request any) (json.RawMessage, error) {
					if capability == "formal-gates/nativeChild" {
						return channel.NativeChild(requestCtx, request)
					}
					requestCtx = context.WithValue(requestCtx, dutyKey{}, &toolCall{relatedRequestID: json.RawMessage("41")})
					return channel.NativeControl(requestCtx, request)
				}
				request := map[string]any{"operation": "observe", "reference": map[string]any{"session": "original-child", "parent": "actual-parent", "provider": provider}}
				wantParams := func(id any) map[string]any {
					return request
				}
				if capability == nativeControlMethod {
					wantParams = func(id any) map[string]any {
						return map[string]any{"operation": request["operation"], "reference": request["reference"], "_meta": map[string]any{
							relatedRequestKey: map[string]any{"request": float64(41), "control": id},
						}}
					}
				}
				type response struct {
					body json.RawMessage
					err  error
				}
				returned := make(chan response, 1)
				go func() {
					body, err := invoke(ctx, request)
					returned <- response{body, err}
				}()
				original := read()
				if original["method"] != capability || !proofcodec.ValuesEqual(original["params"], wantParams(original["id"])) || original["id"] == nil {
					t.Fatal("original native request changed", original)
				}
				send(map[string]any{"id": original["id"], "result": map[string]any{"session": "original-child", "parent": "actual-parent", "provider": provider}})
				reply := <-returned
				var result map[string]any
				if reply.err != nil || json.Unmarshal(reply.body, &result) != nil || result["provider"] != provider || result["session"] != "original-child" {
					t.Fatalf("native response lost original identity: %s %v", reply.body, reply.err)
				}
				requestCtx, cancel := context.WithCancel(ctx)
				go func() {
					body, err := invoke(requestCtx, request)
					returned <- response{body, err}
				}()
				pending := read()
				if pending["id"] == original["id"] || pending["method"] != capability || !proofcodec.ValuesEqual(pending["params"], wantParams(pending["id"])) {
					t.Fatal("new native request lost identity", pending)
				}
				cancel()
				cancelled := read()
				if cancelled["method"] != "notifications/cancelled" || getOf(cancelled["params"], "requestId") != pending["id"] {
					t.Fatal("native cancellation lost original request ID", cancelled)
				}
				if reply := <-returned; !errors.Is(reply.err, context.Canceled) {
					t.Fatal("native cancellation did not return", reply.err)
				}
				send(map[string]any{"id": pending["id"], "result": map[string]any{"accepted": true}})
				send(map[string]any{"id": 2, "method": "tools/call", "params": map[string]any{"name": "confirm", "arguments": map[string]any{}}})
				form := read()
				if form["method"] != "elicitation/create" {
					t.Fatal("late native reply poisoned original form", form)
				}
				send(map[string]any{"id": form["id"], "result": map[string]any{"action": "accept", "content": map[string]any{}}})
				final := read()
				if getOf(final["result"], "isError") == true || final["error"] != nil {
					t.Fatal("original form failed", final)
				}
				_ = feed.Close()
				if code := <-done; code != 0 || stderr.Len() != 0 {
					t.Fatalf("serve code=%d stderr=%s", code, stderr.String())
				}
				if channel.childProvider.Load() != nil || channel.controlProvider.Load() != nil {
					t.Fatal("connection close retained native capability")
				}
				if _, err := invoke(context.Background(), request); err == nil {
					t.Fatal("closed connection accepted native invocation")
				}
			})
		}
	}
}

func TestNativeAdvertisementRejectsUnregisteredCapabilities(t *testing.T) {
	cases := []struct {
		name, provider string
		version        int
	}{
		{"absent", "", 0}, {"unknown", "unknown-native-provider", 1}, {"guide-only", "gemini", 1},
		{"default", host.Default, 1}, {"alias", "dsh", 1}, {"noncanonical-case", "CODEX", 1},
		{"noncanonical-space", " codex ", 1}, {"wrong-version", host.DeepSeek, 3}, {"missing-version", host.DeepSeek, 0},
		{"unbound-control", host.DeepSeek, 1},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var wire, out, stderr bytes.Buffer
			capabilities := map[string]any{}
			if tc.name != "absent" {
				experimental := map[string]any{nativeControlMethod: map[string]any{"provider": tc.provider, "version": tc.version}}
				if tc.name != "unbound-control" {
					experimental["formal-gates/nativeChild"] = map[string]any{"provider": tc.provider, "version": tc.version}
				}
				capabilities["experimental"] = experimental
			}
			encoder := json.NewEncoder(&wire)
			// The callback sees the post-initialize binding before EOF clears it.
			_ = encoder.Encode(map[string]any{"id": 1, "method": "initialize", "params": map[string]any{"capabilities": capabilities}})
			_ = encoder.Encode(map[string]any{"id": 2, "method": "tools/call", "params": map[string]any{"name": "probe", "arguments": map[string]any{}}})
			channel := &HostChannel{}
			executed := false
			code := ServeToolsWithContext(context.Background(), &wire, &out, &stderr, nil, func(ctx context.Context, _ string, _ json.RawMessage, _ func(any) error, _ json.RawMessage) (any, error) {
				executed = true
				if channel.childProvider.Load() != nil || channel.controlProvider.Load() != nil {
					t.Error("unsupported advertisement enabled native capability")
				}
				if _, err := channel.NativeChild(ctx, nil); err == nil {
					t.Error("unavailable native child succeeded")
				}
				if _, err := channel.NativeControl(ctx, nil); err == nil {
					t.Error("unavailable native control succeeded")
				}
				if _, err := channel.Forward(ctx, nativeControlMethod, nil); !errors.Is(err, errNativeControlUnavailable) {
					t.Errorf("unavailable native control forwarded: %v", err)
				}
				return "unavailable", nil
			}, nil, channel)
			if !executed || code != 0 || stderr.Len() != 0 {
				t.Fatalf("executed=%v code=%d stderr=%s", executed, code, stderr.String())
			}
		})
	}
}
