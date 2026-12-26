package harness

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"testing"

	"formal-gates/internal/engine/testkit"
	"formal-gates/internal/mcp"
)

// answerForm answers the form with result on its own MCP host connection.
func answerForm(t *testing.T, form *mcp.Form, result json.RawMessage) error {
	t.Helper()
	return answerDisplayedForm(t, form, false, func(map[string]any) json.RawMessage { return result })
}

// answerDisplayedForm answers from the schema the host was asked to show.
// extended hosts also accept grouped questions.
func answerDisplayedForm(t *testing.T, form *mcp.Form, extended bool, respond func(schema map[string]any) json.RawMessage) (err error) {
	t.Helper()
	capability := map[string]any{"form": map[string]any{}}
	capabilities := map[string]any{"elicitation": capability}
	if extended {
		capabilities["extensions"] = map[string]any{"openai/elicitation": capability}
	}
	testkit.HostForms(t, "test-host", capabilities, func(in io.Reader, out io.Writer) {
		mcp.ServeToolsWithContext(context.Background(), in, out, io.Discard, nil, func(_ context.Context, _ string, _ json.RawMessage, confirm func(any) error, _ json.RawMessage) (any, error) {
			err = confirm(form)
			return nil, err
		}, nil, nil)
	}, func(_ string, params map[string]any) map[string]any {
		var fields map[string]json.RawMessage
		if err := json.Unmarshal(respond(params["requestedSchema"].(map[string]any)), &fields); err != nil {
			t.Fatal(err)
		}
		reply := map[string]any{}
		for name, value := range fields {
			reply[name] = value
		}
		return reply
	})
	return err
}

// nativeFormRequestPeer runs one tool call on a host that answers its form.
func nativeFormRequestPeer(t *testing.T, initialize, request string, output, stderr *bytes.Buffer, call func(string, json.RawMessage, func(any) error, json.RawMessage) (any, error), respond func(map[string]any) string) int {
	t.Helper()
	return testkit.FormPeer(t, initialize, request, func(in io.Reader, out io.Writer) int {
		return serveContextTools(in, io.MultiWriter(output, out), stderr, nil, call, nil)
	}, respond)
}
