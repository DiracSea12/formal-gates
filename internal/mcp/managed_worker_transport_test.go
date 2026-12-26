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
)

func TestServeManagedWorkerSharesParentDriveConnection(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	in, feed := io.Pipe()
	defer in.Close()
	defer feed.Close()
	var out, stderr testkit.OutputBuffer
	driving := make(chan struct{})
	claimed := make(chan struct{})
	done := make(chan int, 1)
	go func() {
		done <- ServeToolsWithContext(ctx, in, &out, &stderr, nil, func(callCtx context.Context, name string, raw json.RawMessage, confirm func(any) error, meta json.RawMessage) (any, error) {
			switch name {
			case "drive":
				close(driving)
				select {
				case <-claimed:
					return "original-drive-completed", nil
				case <-callCtx.Done():
					return nil, callCtx.Err()
				}
			case "worker":
				if string(raw) != `{"execution":{"runId":"run","task":"work/agent","generation":1,"attemptId":"attempt","executionId":"execution"},"operation":"workspace","source":{"session":"original-parent","agent":"original-child"}}` || string(meta) != `{"claudecode/toolUseId":"toolu_claim"}` {
					return nil, fmt.Errorf("original child arguments or metadata changed: %s %s", raw, meta)
				}
				if confirm(nil) == nil {
					return nil, fmt.Errorf("managed worker acquired the exclusive native confirmation channel")
				}
				close(claimed)
				return "original-child-claimed", nil
			default:
				return nil, fmt.Errorf("ordinary control executed during parent drive: %s", name)
			}
		}, nil, nil)
	}()
	fmt.Fprintln(feed, `{"id":"drive","method":"tools/call","params":{"name":"drive","arguments":{"source":{"session":"original-parent"}},"_meta":{"claudecode/toolUseId":"toolu_drive"}}}`)
	select {
	case <-driving:
	case <-ctx.Done():
		t.Fatal("original parent drive did not begin")
	}
	fmt.Fprintln(feed, `{"id":"control","method":"tools/call","params":{"name":"ordinary_control","arguments":{}}}`)
	testkit.WaitOutput(t, &out, `"id":"control","jsonrpc":"2.0"`)
	fmt.Fprintln(feed, `{"id":"claim","method":"tools/call","params":{"name":"worker","arguments":{"execution":{"runId":"run","task":"work/agent","generation":1,"attemptId":"attempt","executionId":"execution"},"operation":"workspace","source":{"session":"original-parent","agent":"original-child"}},"_meta":{"claudecode/toolUseId":"toolu_claim"}}}`)
	select {
	case <-claimed:
	case <-ctx.Done():
		t.Fatalf("original worker was blocked by its waiting parent on the same pipe: %s", out.String())
	}
	testkit.WaitOutput(t, &out, `original-child-claimed`)
	testkit.WaitOutput(t, &out, `original-drive-completed`)
	feed.Close()
	if code := <-done; code != 0 || stderr.String() != "" {
		t.Fatalf("serve: %d %s", code, stderr.String())
	}
	decoder := json.NewDecoder(strings.NewReader(out.String()))
	for {
		var frame struct {
			ID    string
			Error *struct{ Code int }
		}
		if err := decoder.Decode(&frame); err == io.EOF {
			break
		} else if err != nil {
			t.Fatal(err)
		}
		if frame.ID == "control" && (frame.Error == nil || frame.Error.Code != -32000) {
			t.Fatal("ordinary control bypassed the waiting parent", out.String())
		}
	}
}

func TestServeManagedWorkerCancellationKeepsOtherRequests(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	in, feed := io.Pipe()
	defer in.Close()
	defer feed.Close()
	var out, stderr testkit.OutputBuffer
	started := make(chan string, 3)
	finished := make(chan string, 3)
	release := make(chan struct{})
	done := make(chan int, 1)
	go func() {
		done <- ServeToolsWithContext(ctx, in, &out, &stderr, nil, func(callCtx context.Context, name string, raw json.RawMessage, _ func(any) error, _ json.RawMessage) (any, error) {
			identity := name
			if name == "worker" {
				var input struct {
					Source struct{ Session, Agent string }
				}
				if err := json.Unmarshal(raw, &input); err != nil {
					return nil, err
				}
				identity = input.Source.Agent
			}
			started <- identity
			defer func() { finished <- identity }()
			select {
			case <-callCtx.Done():
				return nil, fmt.Errorf("cancelled-%s", identity)
			case <-release:
				return identity, nil
			}
		}, nil, nil)
	}()
	fmt.Fprintln(feed, `{"id":"parent","method":"tools/call","params":{"name":"drive","arguments":{}}}`)
	if got := <-started; got != "drive" {
		t.Fatal(got)
	}
	for _, child := range []string{"child-one", "child-two"} {
		fmt.Fprintf(feed, `{"id":%q,"method":"tools/call","params":{"name":"worker","arguments":{"execution":{"runId":"run","task":"work/agent","generation":1,"attemptId":"attempt","executionId":"execution"},"operation":"workspace","source":{"session":"parent","agent":%q}},"_meta":{"claudecode/toolUseId":%q}}}`+"\n", child, child, "toolu_"+child)
		select {
		case got := <-started:
			if got != child {
				t.Fatal(got)
			}
		case <-ctx.Done():
			t.Fatal("managed child did not run concurrently", out.String())
		}
	}
	fmt.Fprintln(feed, `{"method":"notifications/cancelled","params":{"requestId":"child-one"}}`)
	if got := <-finished; got != "child-one" {
		t.Fatal("cancellation reached another native call", got)
	}
	testkit.WaitOutput(t, &out, `cancelled-child-one`)
	for _, request := range []string{
		`{"id":"control","method":"tools/call","params":{"name":"ordinary_control","arguments":{}}}`,
		`{"id":"missing-meta","method":"tools/call","params":{"name":"worker","arguments":{"execution":{"runId":"run","task":"work/agent","generation":1,"attemptId":"attempt","executionId":"execution"},"source":{"session":"parent","agent":"child"}}}}`,
	} {
		fmt.Fprintln(feed, request)
	}
	testkit.WaitOutput(t, &out, `"id":"control","jsonrpc":"2.0"`)
	testkit.WaitOutput(t, &out, `"id":"missing-meta","jsonrpc":"2.0"`)
	select {
	case got := <-started:
		t.Fatal("ordinary control or unqualified child bypassed the active drive", got)
	case got := <-finished:
		t.Fatal("child cancellation ended another native request", got)
	default:
	}
	fmt.Fprintln(feed, `{"method":"notifications/cancelled","params":{"requestId":"parent"}}`)
	if got := <-finished; got != "drive" {
		t.Fatal("parent cancellation reached another native call", got)
	}
	testkit.WaitOutput(t, &out, `cancelled-drive`)
	close(release)
	if got := <-finished; got != "child-two" {
		t.Fatal(got)
	}
	testkit.WaitOutput(t, &out, `"text":"\"child-two\""`)
	feed.Close()
	if code := <-done; code != 0 || stderr.String() != "" {
		t.Fatal(code, stderr.String())
	}
}

func TestManagedWorkerDoesNotClaimOrdinaryControlSlot(t *testing.T) {
	started := make(chan struct{})
	f := startServeFixture(t, func(ctx context.Context, name string, _ json.RawMessage, _ func(any) error, _ json.RawMessage) (any, error) {
		if name == "worker" {
			close(started)
			<-ctx.Done()
			return nil, ctx.Err()
		}
		return "ordinary-completed", nil
	})
	f.send(`{"id":2,"method":"tools/call","params":{"name":"worker","arguments":{"execution":{"runId":"run","task":"work/agent","generation":1,"attemptId":"attempt","executionId":"execution"},"source":{"session":"parent","agent":"child"}},"_meta":{"claudecode/toolUseId":"toolu_claim"}}}`)
	<-started
	f.send(`{"id":3,"method":"tools/call","params":{"name":"ordinary_control","arguments":{}}}`)
	testkit.WaitOutput(t, &f.out, `"id":3,`)
	if !strings.Contains(f.out.String(), "ordinary-completed") {
		t.Fatal("managed worker occupied ordinary slot", f.out.String())
	}
}

func TestOrdinaryWorkerRetainsControlSlot(t *testing.T) {
	started := make(chan struct{})
	f := startServeFixture(t, func(ctx context.Context, name string, _ json.RawMessage, _ func(any) error, _ json.RawMessage) (any, error) {
		if name != "worker" {
			return "ordinary-completed", nil
		}
		close(started)
		<-ctx.Done()
		return nil, ctx.Err()
	})
	f.send(`{"id":2,"method":"tools/call","params":{"name":"worker","arguments":{"execution":{"runId":"run","task":"work/agent","generation":1,"attemptId":"attempt","executionId":"execution"},"source":{"session":"parent","agent":"child"}}}}`)
	<-started
	f.send(`{"id":3,"method":"tools/call","params":{"name":"ordinary_control","arguments":{}}}`)
	testkit.WaitOutput(t, &f.out, `"id":3,`)
	if !strings.Contains(f.out.String(), `"message":"the previous worker call is still waiting for its result; retry this request after it returns"},"id":3,`) || strings.Contains(f.out.String(), "ordinary-completed") {
		t.Fatal("ordinary worker lost its control slot", f.out.String())
	}
}
