package harness

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"strings"
	"testing"
	"time"
)

type replyPresentation struct {
	UserReply string `json:"userReply"`
	Invalid   any    `json:"invalid,omitempty"`
}

func (replyPresentation) String() string { return "当前选择已处理。" }

func TestServePresentedFailureKeepsOriginalStructuredReply(t *testing.T) {
	for _, scenario := range []string{"success", "presented error", "ordinary error", "unencodable presentation"} {
		t.Run(scenario, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			input, feed := io.Pipe()
			defer input.Close()
			defer feed.Close()
			var output, diagnostics panelWaitBuffer
			done := make(chan int, 1)
			original := replyPresentation{UserReply: "就这一次\r\n保留原文字  "}
			go func() {
				done <- ServeToolsWithContext(ctx, input, &output, &diagnostics, nil, func(context.Context, string, json.RawMessage, func(any) error, json.RawMessage) (any, error) {
					switch scenario {
					case "success":
						return original, nil
					case "presented error":
						return original, errors.New("actual cancellation")
					case "ordinary error":
						return map[string]string{"ignored": "ordinary value"}, errors.New("ordinary failure")
					default:
						return replyPresentation{Invalid: make(chan int)}, errors.New("actual cancellation")
					}
				}, nil, nil)
			}()
			fmt.Fprintln(feed, `{"id":"original","method":"tools/call","params":{"name":"reply","arguments":{}}}`)
			waitPanelOutput(t, &output, `"id":"original","jsonrpc":"2.0"`)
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
			if scenario == "unencodable presentation" {
				if frame.Error == nil || !strings.Contains(frame.Error.Message, "actual cancellation") || !strings.Contains(frame.Error.Message, "unsupported type") || len(frame.Result.StructuredContent) != 0 {
					t.Fatal("unencodable value became structured evidence", output.String())
				}
				return
			}
			if frame.Error != nil || len(frame.Result.Content) != 1 {
				t.Fatal("original MCP tool result missing", output.String())
			}
			if scenario == "ordinary error" {
				if !frame.Result.IsError || frame.Result.Content[0].Text != "ordinary failure" || len(frame.Result.StructuredContent) != 0 {
					t.Fatal("ordinary failure changed", output.String())
				}
				return
			}
			var actual replyPresentation
			if err := json.Unmarshal(frame.Result.StructuredContent, &actual); err != nil || actual.UserReply != original.UserReply {
				t.Fatal("original user reply was not returned structurally", err, output.String())
			}
			text := original.String()
			if scenario == "presented error" {
				text = "actual cancellation"
			}
			if frame.Result.IsError != (scenario == "presented error") || frame.Result.Content[0].Text != text {
				t.Fatal("actual success/error content was replaced by reply JSON", output.String())
			}
		})
	}
}
