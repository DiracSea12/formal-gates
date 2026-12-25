package testkit

import (
	"encoding/json"
	"io"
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
