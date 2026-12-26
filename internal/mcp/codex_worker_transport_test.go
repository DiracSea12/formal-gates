package mcp

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"strings"
	"testing"
	"time"

	"formal-gates/internal/engine/testkit"
	"formal-gates/internal/engine/workflow"
	"formal-gates/internal/host"
)

func TestCodexManagedMaterialAndSubmitShareWaitingDriveConnection(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	in, feed := io.Pipe()
	defer in.Close()
	defer feed.Close()
	var out, stderr testkit.OutputBuffer
	driving, submitted := make(chan struct{}), make(chan struct{})
	done := make(chan int, 1)
	go func() {
		done <- ServeToolsWithContext(ctx, in, &out, &stderr, nil, func(callCtx context.Context, name string, raw json.RawMessage, confirm func(any) error, metadata json.RawMessage) (any, error) {
			if name == "drive" {
				close(driving)
				select {
				case <-submitted:
					return "original-drive-completed", nil
				case <-callCtx.Done():
					return nil, callCtx.Err()
				}
			}
			if name != "worker" {
				return nil, fmt.Errorf("ordinary control bypassed waiting drive")
			}
			var input struct {
				Execution workflow.ExecutionRef
				Operation string
			}
			if err := json.Unmarshal(raw, &input); err != nil {
				return nil, err
			}
			if input.Execution.Validate() != nil || confirm(nil) == nil {
				return nil, fmt.Errorf("worker changed execution or acquired native control")
			}
			caller, err := host.ReadCall(metadata, nil)
			session := caller.Session
			if err != nil || session != "11111111-1111-4111-8111-111111111111" {
				return nil, fmt.Errorf("original metadata changed: %s", metadata)
			}
			if input.Operation == "submit" {
				close(submitted)
			}
			return "original-child-" + input.Operation, nil
		}, nil, nil)
	}()
	fmt.Fprintln(feed, `{"id":"drive","method":"tools/call","params":{"name":"drive","arguments":{}}}`)
	select {
	case <-driving:
	case <-ctx.Done():
		t.Fatal("parent drive did not start")
	}
	fmt.Fprintln(feed, `{"id":"control","method":"tools/call","params":{"name":"ordinary_control","arguments":{}}}`)
	testkit.WaitOutput(t, &out, `"id":"control","jsonrpc":"2.0"`)
	for _, operation := range []string{"workspace", "submit"} {
		fmt.Fprintf(feed, `{"id":%q,"method":"tools/call","params":{"name":"worker","arguments":{"execution":{"runId":"run","task":"work/agent","generation":1,"attemptId":"attempt","executionId":"execution"},"operation":%q},"_meta":{"callId":%q,"x-codex-turn-metadata":{"thread_id":"11111111-1111-4111-8111-111111111111","turn_id":"native-turn","parent_thread_id":"22222222-2222-4222-8222-222222222222"}}}}`+"\n", operation, operation, "exec-"+operation)
		testkit.WaitOutput(t, &out, "original-child-"+operation)
	}
	testkit.WaitOutput(t, &out, "original-drive-completed")
	feed.Close()
	if code := <-done; code != 0 || stderr.String() != "" {
		t.Fatal("serve failed", code, stderr.String())
	}
	if !strings.Contains(out.String(), `"code":-32000`) {
		t.Fatal("ordinary control lost its exclusive parent boundary", out.String())
	}
}
