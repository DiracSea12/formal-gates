package mcp

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"formal-gates/internal/engine/testkit"
)

func TestConnectionFormUsesOriginalRequestWithoutToolCall(t *testing.T) {
	for _, ending := range []string{"accept", "client-cancel", "server-cancel", "eof", "multiple-choice"} {
		t.Run(ending, func(t *testing.T) {
			input, feed := io.Pipe()
			var output, diagnostics testkit.OutputBuffer
			var calls atomic.Int32
			channel := &HostChannel{}
			ctx, stop := context.WithCancel(context.Background())
			served := make(chan int, 1)
			go func() {
				served <- ServeToolsWithContext(ctx, input, &output, &diagnostics, nil, func(context.Context, string, json.RawMessage, func(any) error, json.RawMessage) (any, error) {
					calls.Add(1)
					return nil, fmt.Errorf("unexpected tools/call")
				}, nil, channel)
			}()
			t.Cleanup(func() {
				stop()
				feed.Close()
				input.Close()
				select {
				case <-served:
				case <-time.After(3 * time.Second):
					t.Error("connection did not close")
				}
			})
			capabilities := `{"elicitation":{"form":{}}}`
			method := "elicitation/create"
			if ending == "multiple-choice" {
				capabilities = `{"extensions":{"openai/elicitation":{"form":{}}}}`
				method = "openai/elicitation/create"
			}
			fmt.Fprintln(feed, `{"id":1,"method":"initialize","params":{"protocolVersion":"2025-11-25","capabilities":`+capabilities+`}}`)
			testkit.WaitOutput(t, &output, `"id":1`)
			form := Form{Message: "Original decision", RequestedSchema: map[string]any{
				"type": "object", "properties": map[string]any{"choice": map[string]any{"type": "string", "enum": []string{"first", "second"}}},
				"required": []string{"choice"}, "additionalProperties": false,
			}}
			if ending == "multiple-choice" {
				form = *choiceTextForm()
			}
			waiting := make(chan error, 1)
			go func() { waiting <- channel.Confirm(ctx, "original-run", &form) }()
			testkit.WaitOutput(t, &output, `"id":"formal-gates-confirmation-1","jsonrpc":"2.0","method":"`+method+`"`)
			switch ending {
			case "accept":
				fmt.Fprintln(feed, `{"id":"formal-gates-confirmation-1","result":{"action":"accept","content":{"choice":"second"}}}`)
			case "client-cancel":
				fmt.Fprintln(feed, `{"method":"notifications/cancelled","params":{"requestId":"formal-gates-confirmation-1"}}`)
			case "server-cancel":
				stop()
			case "eof":
				feed.Close()
			case "multiple-choice":
				content := nativeChoiceTextWire(t, &form, `{"choice":["@1","@2"]}`)
				fmt.Fprintln(feed, `{"id":"formal-gates-confirmation-1","result":{"action":"accept","content":`+content+`}}`)
			}
			select {
			case err := <-waiting:
				if ending == "accept" {
					if err != nil || form.Action != "accept" || string(form.Content) != `{"choice":"second"}` {
						t.Fatalf("original reply=%+v %v", form, err)
					}
				} else if err == nil || ending != "multiple-choice" && len(form.Content) != 0 || ending == "multiple-choice" && string(form.Content) != `{}` {
					t.Fatalf("unaccepted reply became a decision: %+v %v", form, err)
				}
			case <-time.After(3 * time.Second):
				t.Fatal("native form did not settle")
			}
			if calls.Load() != 0 || !strings.Contains(output.String(), `"message":"Original decision"`) {
				t.Fatal("connection form required a tools/call or changed the original card", output.String())
			}
			if ending == "client-cancel" {
				form.Content, form.Action = nil, ""
				go func() { waiting <- channel.Confirm(ctx, "original-run", &form) }()
				testkit.WaitOutput(t, &output, `"id":"formal-gates-confirmation-2"`)
				fmt.Fprintln(feed, `{"id":"formal-gates-confirmation-1","result":{"action":"accept","content":{"choice":"first"}}}`)
				fmt.Fprintln(feed, `{"id":"formal-gates-confirmation-2","result":{"action":"accept","content":{"choice":"second"}}}`)
				select {
				case err := <-waiting:
					if err != nil || string(form.Content) != `{"choice":"second"}` {
						t.Fatalf("late original response escaped its cancelled request: %+v %v", form, err)
					}
				case <-time.After(3 * time.Second):
					t.Fatal("next original form did not settle")
				}
			}
		})
	}
}
