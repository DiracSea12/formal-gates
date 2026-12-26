package harness

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"strings"
	"testing"

	"formal-gates/internal/jsondoc"
)

func TestNativeConfirmationAcceptsOnlyCurrentHostResponse(t *testing.T) {
	directory := t.TempDir()
	writeNativeTestRequest(t, directory, "dsh")
	permission := jsondoc.Object(decodeTestJSON(t, cliPendingPermission))
	permission["toolCall"] = map[string]any{
		"toolCallId": "call-9", "title": "pwsh",
		"rawInput": map[string]any{"command": "git status", "description": "private material"},
	}
	for _, test := range []struct {
		name, capabilities, response, problem string
		accepted                              bool
	}{
		{"accept", `{"elicitation":{"form":{}}}`, `{"id":"formal-gates-confirmation-1","result":{"action":"accept","content":{}}}`, "", true},
		{"legacy form capability", `{"elicitation":{}}`, `{"id":"formal-gates-confirmation-1","result":{"action":"accept","content":{}}}`, "", true},
		{"decline", `{"elicitation":{"form":{}}}`, `{"id":"formal-gates-confirmation-1","result":{"action":"decline"}}`, "not executed", false},
		{"cancel", `{"elicitation":{"form":{}}}`, `{"id":"formal-gates-confirmation-1","result":{"action":"cancel"}}`, "not executed", false},
		{"missing capability", `{}`, "", "NATIVE_CONFIRMATION_UNAVAILABLE", false},
		{"url only", `{"elicitation":{"url":{}}}`, "", "NATIVE_CONFIRMATION_UNAVAILABLE", false},
		{"another identity", `{"elicitation":{"form":{}}}`, `{"id":"another-request","result":{"action":"accept","content":{}}}`, "another request", false},
		{"request cannot answer", `{"elicitation":{"form":{}}}`, `{"id":"formal-gates-confirmation-1","method":"tools/call","result":{"action":"accept","content":{}}}`, "not received", false},
		{"disconnect", `{"elicitation":{"form":{}}}`, "", "not received", false},
		{"host policy acceptance", `{"elicitation":{"form":{}}}`, `{"id":"formal-gates-confirmation-1","result":{"action":"accept","content":{}}}`, "", true},
		{"missing action", `{"elicitation":{"form":{}}}`, `{"id":"formal-gates-confirmation-1","result":{"content":{}}}`, "supported host action", false},
		{"cancelled original call", `{"elicitation":{"form":{}}}`, `{"method":"notifications/cancelled","params":{"requestId":2}}` + "\n" + `{"id":"formal-gates-confirmation-1","result":{"action":"accept","content":{}}}`, "not executed", false},
		{"another cancellation", `{"elicitation":{"form":{}}}`, `{"method":"notifications/cancelled","params":{"requestId":99}}` + "\n" + `{"id":"formal-gates-confirmation-1","result":{"action":"accept","content":{}}}`, "", true},
		{"host ping", `{"elicitation":{"form":{}}}`, `{"id":"host-ping","method":"ping"}` + "\n" + `{"id":"formal-gates-confirmation-1","result":{"action":"accept","content":{}}}`, "", true},
	} {
		t.Run(test.name, func(t *testing.T) {
			wire := `{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"2025-11-25","capabilities":` + test.capabilities + `}}` + "\n" +
				`{"jsonrpc":"2.0","id":2,"method":"tools/call","params":{"name":"confirm","arguments":{}}}` + "\n"
			var out, errors bytes.Buffer
			input, feed := io.Pipe()
			defer input.Close()
			delivered := make(chan struct{})
			output := immediateReplyWriter{write: func(body []byte) (int, error) {
				count, err := out.Write(body)
				if bytes.Contains(body, []byte(`"method":"elicitation/create"`)) {
					close(delivered)
				}
				return count, err
			}}
			go func() {
				defer feed.Close()
				fmt.Fprint(feed, wire)
				if test.name != "missing capability" && test.name != "url only" {
					<-delivered
				}
				fmt.Fprintln(feed, test.response)
			}()
			executed := false
			code := serveContextTools(input, output, &errors, nil, func(name string, arguments json.RawMessage, confirm func(any) error, _ json.RawMessage) (any, error) {
				if name != "confirm" || string(arguments) != "{}" {
					err := fmt.Errorf("unexpected original call: %s %s", name, arguments)
					t.Error(err)
					return nil, err
				}
				if err := confirm(NativeAnswerCandidate{Directory: directory, Pending: permission, Selection: nativeSelection{Choice: 1}}); err != nil {
					return nil, err
				}
				executed = true
				return map[string]any{"executed": true}, nil
			}, nil)
			if code != 0 || executed != test.accepted || errors.Len() != 0 {
				t.Fatalf("code=%d executed=%v stderr=%s stdout=%s", code, executed, errors.String(), out.String())
			}
			if test.problem != "" && !strings.Contains(out.String(), test.problem) {
				t.Fatal("missing rejection evidence", out.String())
			}
			if test.name == "host ping" && !strings.Contains(out.String(), `"id":"host-ping","jsonrpc":"2.0","result":{}`) {
				t.Fatal("host ping was not answered while waiting", out.String())
			}
			if test.name != "missing capability" && test.name != "url only" {
				var requests []map[string]any
				decoder := json.NewDecoder(&out)
				for decoder.More() {
					var message map[string]any
					if err := decoder.Decode(&message); err != nil {
						t.Fatal(err)
					}
					if message["method"] == "elicitation/create" {
						requests = append(requests, message)
					}
				}
				if len(requests) != 1 || requests[0]["id"] != "formal-gates-confirmation-1" || jsondoc.Get(jsondoc.Get(requests[0], "params"), "mode") != "form" {
					t.Fatal("confirmation did not use its original MCP request", requests)
				}
				schema := jsondoc.Get(jsondoc.Get(requests[0], "params"), "requestedSchema").(map[string]any)
				properties, ok := schema["properties"].(map[string]any)
				if !ok || len(properties) != 0 || schema["required"] != nil || schema["type"] != "object" || schema["additionalProperties"] != false {
					t.Fatal("operation confirmation asked the host to collect an extra answer", schema)
				}
				message := jsondoc.Text(jsondoc.Get(jsondoc.Get(requests[0], "params"), "message"))
				if message != "提交权限决定「Allow once」（请求 41） · pwsh · git status" {
					t.Fatal("host window did not show the requested operation", message)
				}
			}
		})
	}
}
