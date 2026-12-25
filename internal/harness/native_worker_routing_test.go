package harness

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"reflect"
	"sync"
	"testing"
	"time"

	"formal-gates/internal/host"
)

func TestNativeWorkerWithoutCopiedBindingRunsBesideParent(t *testing.T) {
	for _, provider := range []string{host.Codex, host.Claude, host.DeepSeek} {
		t.Run(provider, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
			defer cancel()
			input, feed := io.Pipe()
			output, writer := io.Pipe()
			defer input.Close()
			defer feed.Close()
			defer output.Close()
			parentStarted := make(chan struct{})
			asked, answer := make(chan struct{}, 2), make(chan string)
			var mu sync.Mutex
			scopes := map[string]string{}
			channel := &HostChannel{WorkflowScope: func(name string, raw json.RawMessage, caller host.Call) string {
				if name == "worker" {
					mu.Lock()
					scopes[caller.CallID] = caller.Session
					mu.Unlock()
					return "/project\x00run-" + caller.Session
				}
				return "/project\x00parent-run"
			}}
			done := make(chan int, 1)
			go func() {
				defer writer.Close()
				done <- ServeToolsWithContext(ctx, input, writer, io.Discard, nil, func(callCtx context.Context, name string, raw json.RawMessage, confirm func(any) error, _ json.RawMessage) (any, error) {
					if name == "drive" {
						close(parentStarted)
						<-callCtx.Done()
						return nil, callCtx.Err()
					}
					caller, _ := NativeCall(callCtx)
					var arguments map[string]any
					if err := json.Unmarshal(raw, &arguments); err != nil {
						return nil, err
					}
					for _, key := range []string{"root", "runId", "execution"} {
						if _, exists := arguments[key]; exists {
							return nil, fmt.Errorf("transport rewrote original arguments: %s", raw)
						}
					}
					if arguments["operation"] == "input" {
						asked <- struct{}{}
						select {
						case <-callCtx.Done():
							return nil, callCtx.Err()
						case text := <-answer:
							return map[string]any{"child": caller.Session, "answer": text}, nil
						}
					}
					return map[string]any{"child": caller.Session, "operation": arguments["operation"]}, nil
				}, nil, channel)
			}()
			encoder, decoder := json.NewEncoder(feed), json.NewDecoder(output)
			send := func(value any) {
				t.Helper()
				if err := encoder.Encode(value); err != nil {
					t.Fatal(err)
				}
			}
			read := func() map[string]any {
				t.Helper()
				var frame map[string]any
				if err := decoder.Decode(&frame); err != nil {
					t.Fatal(err)
				}
				return frame
			}
			call := func(id, name, session, operation string) {
				arguments := map[string]any{"operation": operation}
				metadata := map[string]any{"callId": id, "x-codex-turn-metadata": map[string]string{"thread_id": session, "turn_id": "turn-" + session}}
				if provider == host.Claude {
					metadata = map[string]any{"claudecode/toolUseId": id}
					arguments["source"] = map[string]string{"session": "parent", "agent": session}
				} else if provider == host.DeepSeek {
					metadata = map[string]any{"formal-gates/owner": map[string]string{"provider": provider, "session": session, "parent": "parent"}, "formal-gates/call-id": id}
				}
				send(map[string]any{"id": id, "method": "tools/call", "params": map[string]any{"name": name, "arguments": arguments, "_meta": metadata}})
			}
			send(map[string]any{"id": "initialize", "method": "initialize", "params": map[string]any{"protocolVersion": "2025-11-25", "capabilities": map[string]any{"elicitation": map[string]any{"form": map[string]any{}}}}})
			read()
			call("parent", "drive", "parent", "")
			select {
			case <-parentStarted:
			case <-ctx.Done():
				t.Fatal("parent did not start")
			}
			call("question", "worker", "first-child", "input")
			<-asked
			call("sibling", "worker", "sibling-child", "workspace")
			sibling := read()
			if sibling["id"] != "sibling" || sibling["result"].(map[string]any)["isError"] != false {
				t.Fatal("native child without copied binding blocked behind its parent or sibling question", sibling)
			}
			send(map[string]any{"method": "notifications/cancelled", "params": map[string]any{"requestId": "question"}})
			if cancelled := read(); cancelled["id"] != "question" || cancelled["result"].(map[string]any)["isError"] != true {
				t.Fatal("child cancellation changed another call", cancelled)
			}
			call("reconnected-question", "worker", "first-child", "input")
			<-asked
			answer <- "actual original answer"
			answered := read()
			if answered["id"] != "reconnected-question" || answered["result"].(map[string]any)["isError"] != false {
				t.Fatal("original answer returned to a different child", answered)
			}
			mu.Lock()
			if !reflect.DeepEqual(scopes, map[string]string{"question": "first-child", "sibling": "sibling-child", "reconnected-question": "first-child"}) {
				t.Error("scope lookup lost actual native callers", scopes)
			}
			mu.Unlock()
			feed.Close()
			io.Copy(io.Discard, output)
			if code := <-done; code != 0 {
				t.Fatal(code)
			}
		})
	}
}
