package harness

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"os"
	"strings"
	"testing"
	"time"

	"formal-gates/internal/engine/workflow"
	"formal-gates/internal/host"
	"formal-gates/internal/mcp"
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
			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			var output bytes.Buffer
			input, disconnect := io.Pipe()
			closed := make(chan struct{})
			channel := &mcp.HostChannel{Closed: func() { close(closed) }}
			writer := immediateReplyWriter{write: func(body []byte) (int, error) {
				if !bytes.Contains(body, []byte(`"method":"`+method+`"`)) {
					return len(body), nil
				}
				if boundary == "partial-write" {
					written, _ := output.Write(body[:len(body)/2])
					return written, io.ErrShortWrite
				}
				if boundary == "eof-after-write" {
					disconnect.Close()
				}
				return output.Write(body)
			}}
			wire := `{"id":1,"method":"initialize","params":{"capabilities":{"experimental":{"` + method + `":{"provider":"deepseek-harness","version":1}}}}}` + "\n" +
				`{"id":2,"method":"tools/call","params":{"name":"stop","arguments":{}}}` + "\n"
			var err error
			mcp.ServeToolsWithContext(context.Background(), io.MultiReader(strings.NewReader(wire), input), writer, io.Discard, nil, func(context.Context, string, json.RawMessage, func(any) error, json.RawMessage) (any, error) {
				defer disconnect.Close()
				if boundary == "cancelled-before-write" {
					cancel()
				}
				if boundary == "eof-before-write" {
					disconnect.Close()
					<-closed
				}
				_, err = channel.NativeChild(ctx, operation)
				return nil, err
			}, nil, channel)
			if boundary == "eof-after-write" {
				var frame struct {
					Method string
					Params workflow.ExecutionOperation
				}
				if err := json.NewDecoder(bytes.NewReader(output.Bytes())).Decode(&frame); err != nil {
					t.Fatal(err)
				}
				if frame.Method != method || frame.Params.ControlRequestID != operation.ControlRequestID ||
					frame.Params.StopDelivery != operation.StopDelivery || frame.Params.Parent != operation.Parent ||
					frame.Params.Locator != operation.Locator || frame.Params.Kind != operation.Kind ||
					frame.Params.Ref != operation.Ref || frame.Params.RequestDigest != operation.RequestDigest ||
					frame.Params.Reason != operation.Reason || !bytes.Equal(frame.Params.Reference.Payload, operation.Reference.Payload) {
					t.Fatal("transport sent a different native stop", frame)
				}
			}
			unsent := boundary == "cancelled-before-write" || boundary == "eof-before-write"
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
