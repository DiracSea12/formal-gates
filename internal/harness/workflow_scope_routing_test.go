package harness

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"sync/atomic"
	"testing"
	"time"

	"formal-gates/internal/host"
)

func TestWorkflowScopeLookupDoesNotBlockTransportRouting(t *testing.T) {
	input, feed := io.Pipe()
	outR, outW := io.Pipe()
	entered, release := make(chan struct{}), make(chan struct{})
	channel := &HostChannel{WorkflowScope: func(string, json.RawMessage, host.Call) string { close(entered); <-release; return "original-run" }}
	var stderr bytes.Buffer
	done := make(chan int, 1)
	go func() {
		defer outW.Close()
		done <- ServeToolsWithContext(context.Background(), input, outW, &stderr, nil, func(context.Context, string, json.RawMessage, func(any) error, json.RawMessage) (any, error) {
			return "done", nil
		}, nil, channel)
	}()
	fmt.Fprintln(feed, `{"id":1,"method":"tools/call","params":{"name":"drive","arguments":{}}}`)
	<-entered
	fmt.Fprintln(feed, `{"id":2,"method":"ping"}`)
	frame := make(chan map[string]any, 1)
	go func() { var value map[string]any; json.NewDecoder(outR).Decode(&value); frame <- value }()
	select {
	case value := <-frame:
		if value["id"] != float64(2) {
			t.Error("ping reply lost identity", value)
		}
	case <-time.After(2 * time.Second):
		t.Error("scope I/O blocked host ping")
	}
	pinged := make(chan error, 1)
	go func() { pinged <- channel.Ping(context.Background()) }()
	var outbound map[string]any
	if err := json.NewDecoder(outR).Decode(&outbound); err != nil {
		t.Fatal(err)
	}
	response, _ := json.Marshal(map[string]any{"id": outbound["id"], "result": map[string]any{}})
	fmt.Fprintln(feed, string(response))
	select {
	case err := <-pinged:
		if err != nil {
			t.Error(err)
		}
	case <-time.After(2 * time.Second):
		t.Error("scope I/O blocked host response")
	}
	close(release)
	feed.Close()
	io.Copy(io.Discard, outR)
	if code := <-done; code != 0 {
		t.Fatal(code, stderr.String())
	}
}
func TestWorkflowScopePendingCallRespectsEOFAndCancellation(t *testing.T) {
	for _, cancelled := range []bool{false, true} {
		t.Run(fmt.Sprint(cancelled), func(t *testing.T) {
			input, feed := io.Pipe()
			entered, release := make(chan struct{}), make(chan struct{})
			outR, outW := io.Pipe()
			defer outR.Close()
			var calls atomic.Int32
			channel := &HostChannel{WorkflowScope: func(string, json.RawMessage, host.Call) string { close(entered); <-release; return "original-run" }}
			done := make(chan int, 1)
			go func() {
				defer outW.Close()
				done <- ServeToolsWithContext(context.Background(), input, outW, io.Discard, nil, func(ctx context.Context, _ string, _ json.RawMessage, _ func(any) error, _ json.RawMessage) (any, error) {
					calls.Add(1)
					<-ctx.Done()
					return nil, ctx.Err()
				}, nil, channel)
			}()
			fmt.Fprintln(feed, `{"id":1,"method":"tools/call","params":{"name":"drive","arguments":{}}}`)
			<-entered
			if cancelled {
				fmt.Fprintln(feed, `{"method":"notifications/cancelled","params":{"requestId":1}}`)
				fmt.Fprintln(feed, `{"id":2,"method":"ping"}`)
				var response map[string]any
				if err := json.NewDecoder(outR).Decode(&response); err != nil {
					t.Fatal(err)
				}
			}
			feed.Close()
			close(release)
			go io.Copy(io.Discard, outR)
			select {
			case code := <-done:
				if code != 0 {
					t.Fatal(code)
				}
			case <-time.After(2 * time.Second):
				t.Fatal("scope pending service did not close")
			}
			want := int32(1)
			if cancelled {
				want = 0
			}
			if calls.Load() != want {
				t.Fatal("pending original call execution", calls.Load(), want)
			}
		})
	}
}
