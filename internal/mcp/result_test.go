package mcp

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"strings"
	"testing"
	"time"

	"formal-gates/internal/engine/testkit"
)

type programFacts struct {
	Marker string `json:"marker"`
}

func TestServedReplySeparatesItsTextFromProgramFacts(t *testing.T) {
	const text = "当前选择已处理。"
	for _, scenario := range []string{"success", "failure with a reply", "failure alone", "text alone", "unencodable facts"} {
		t.Run(scenario, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			input, feed := io.Pipe()
			defer input.Close()
			defer feed.Close()
			var output, diagnostics testkit.OutputBuffer
			done := make(chan int, 1)
			facts := programFacts{Marker: "就这一次\r\n保留原文字  "}
			go func() {
				done <- ServeToolsWithContext(ctx, input, &output, &diagnostics, nil, func(context.Context, string, json.RawMessage, func(any) error, json.RawMessage) (any, error) {
					switch scenario {
					case "success":
						return ToolResult{Text: text, Program: facts}, nil
					case "failure with a reply":
						return ToolResult{Text: text, Program: facts}, errors.New("actual cancellation")
					case "failure alone":
						return map[string]string{"ignored": "ordinary value"}, errors.New("ordinary failure")
					case "text alone":
						return ToolResult{Text: text}, nil
					default:
						return ToolResult{Program: make(chan int)}, errors.New("actual cancellation")
					}
				}, nil, nil)
			}()
			fmt.Fprintln(feed, `{"id":"original","method":"tools/call","params":{"name":"reply","arguments":{}}}`)
			testkit.WaitOutput(t, &output, `"id":"original","jsonrpc":"2.0"`)
			feed.Close()
			if code := <-done; code != 0 || diagnostics.String() != "" {
				t.Fatal("actual MCP response failed", code, diagnostics.String())
			}
			var frame struct {
				Result struct {
					IsError           bool `json:"isError"`
					Content           []struct{ Text string }
					StructuredContent json.RawMessage `json:"structuredContent"`
				}
				Error *struct{ Message string }
			}
			if err := json.Unmarshal([]byte(output.String()), &frame); err != nil {
				t.Fatal(err)
			}
			if scenario == "unencodable facts" {
				if frame.Error == nil || !strings.Contains(frame.Error.Message, "actual cancellation") || !strings.Contains(frame.Error.Message, "unsupported type") {
					t.Fatal("unencodable facts became a reply", output.String())
				}
				return
			}
			expected := map[string]struct {
				text   string
				failed bool
				facts  bool
			}{
				"success":              {text: text, facts: true},
				"failure with a reply": {text: text + "\n\nactual cancellation", failed: true, facts: true},
				"failure alone":        {text: "ordinary failure", failed: true},
				"text alone":           {text: text},
			}[scenario]
			if frame.Error != nil || len(frame.Result.Content) != 1 || frame.Result.Content[0].Text != expected.text || frame.Result.IsError != expected.failed {
				t.Fatal("the reader lost part of the reply", output.String())
			}
			var actual programFacts
			if len(frame.Result.StructuredContent) != 0 {
				if err := json.Unmarshal(frame.Result.StructuredContent, &actual); err != nil {
					t.Fatal(err)
				}
			}
			if expected.facts && actual != facts || !expected.facts && len(frame.Result.StructuredContent) != 0 {
				t.Fatal("program facts do not match the reply", output.String())
			}
		})
	}
}
