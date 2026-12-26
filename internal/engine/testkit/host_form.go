package testkit

import (
	"encoding/json"
	"io"
	"strings"
	"testing"
)

// HostForms plays the MCP host of one tool call and answers every form the
// server asks for while the call runs. serve runs the server on the given
// streams; respond returns the elicitation result for the request parameters.
func HostForms(t *testing.T, client string, capabilities map[string]any, serve func(io.Reader, io.Writer), respond func(method string, params map[string]any) map[string]any) {
	t.Helper()
	input, feed := io.Pipe()
	reader, output := io.Pipe()
	done := make(chan struct{})
	go func() {
		defer close(done)
		serve(input, output)
		output.Close()
	}()
	encoder, decoder := json.NewEncoder(feed), json.NewDecoder(reader)
	write := func(frame map[string]any) {
		t.Helper()
		if err := encoder.Encode(frame); err != nil {
			t.Fatal(err)
		}
	}
	read := func() (frame map[string]any) {
		t.Helper()
		if err := decoder.Decode(&frame); err != nil {
			t.Fatal(err)
		}
		return frame
	}
	write(map[string]any{"id": 1, "method": "initialize", "params": map[string]any{
		"protocolVersion": "2025-11-25", "capabilities": capabilities, "clientInfo": map[string]any{"name": client},
	}})
	read()
	write(map[string]any{"id": 2, "method": "tools/call", "params": map[string]any{"name": "original", "arguments": map[string]any{}}})
	for frame := read(); frame["method"] != nil; frame = read() {
		write(map[string]any{"id": frame["id"], "result": respond(frame["method"].(string), frame["params"].(map[string]any))})
	}
	feed.Close()
	<-done
}

// FormPeer sends one initialize and one tool call, and answers the form request
// with the frame respond returns for it; an empty frame disconnects while the
// form is pending. Otherwise EOF follows the tool result. It returns what serve
// returned.
func FormPeer(t *testing.T, initialize, request string, serve func(io.Reader, io.Writer) int, respond func(map[string]any) string) int {
	t.Helper()
	input, feed := io.Pipe()
	reader, writer := io.Pipe()
	t.Cleanup(func() {
		input.Close()
		feed.Close()
		reader.Close()
		writer.Close()
	})
	done := make(chan int, 1)
	go func() {
		code := serve(input, writer)
		writer.Close()
		done <- code
	}()
	write := func(frame string) {
		t.Helper()
		if _, err := io.WriteString(feed, frame+"\n"); err != nil {
			t.Fatal(err)
		}
	}
	decoder := json.NewDecoder(reader)
	read := func() map[string]any {
		t.Helper()
		var frame map[string]any
		if err := decoder.Decode(&frame); err != nil {
			t.Fatal(err)
		}
		return frame
	}
	write(initialize)
	if frame := read(); frame["id"] != float64(1) || frame["result"] == nil {
		t.Fatal("initialization response changed", frame)
	}
	write(request)
	for {
		frame := read()
		if frame["method"] == nil {
			if frame["id"] != float64(2) {
				t.Fatal("result belongs to another original call", frame)
			}
			break
		}
		if frame["method"] == "notifications/cancelled" {
			if params, _ := frame["params"].(map[string]any); params["requestId"] != "formal-gates-confirmation-1" {
				t.Fatal("cancellation belongs to another form", frame)
			}
			continue
		}
		if (frame["method"] != "elicitation/create" && frame["method"] != "openai/elicitation/create") || frame["id"] != "formal-gates-confirmation-1" {
			t.Fatal("unexpected form request", frame)
		}
		reply := respond(frame)
		if strings.TrimSpace(reply) == "" {
			feed.Close()
		} else {
			write(reply)
		}
	}
	feed.Close()
	return <-done
}
