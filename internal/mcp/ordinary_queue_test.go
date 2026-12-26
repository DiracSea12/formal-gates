package mcp

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"sync"
	"testing"

	"formal-gates/internal/engine/testkit"
)

func TestNativeEvidenceTransportPreservesOrdinaryQueue(t *testing.T) {
	for _, queued := range []bool{false, true} {
		t.Run(fmt.Sprint(queued), func(t *testing.T) {
			ctx, cancel := context.WithCancel(context.Background())
			input, feed := io.Pipe()
			output, sink := io.Pipe()
			started, release, recorded := make(chan struct{}), make(chan struct{}), make(chan struct{})
			var releaseOnce sync.Once
			unblock := func() { releaseOnce.Do(func() { close(release) }) }
			var diagnostics testkit.OutputBuffer
			done := make(chan int, 1)
			go func() {
				defer sink.Close()
				done <- ServeTools(ctx, input, sink, &diagnostics, nil, func(ctx context.Context, name string, raw json.RawMessage, _ func(any) error, _ json.RawMessage) (any, error) {
					if name == "drive" {
						close(started)
						select {
						case <-release:
							return "original-drive", nil
						case <-ctx.Done():
							return nil, ctx.Err()
						}
					}
					if name != "worker" || string(raw) != `{"operation":"record","arguments":{"read":"events"}}` {
						return nil, fmt.Errorf("original transport call changed: %s %s", name, raw)
					}
					close(recorded)
					return map[string]any{"source": "original-native-events.jsonl"}, nil
				}, nil, queued, nil)
			}()
			t.Cleanup(func() {
				unblock()
				feed.Close()
				code := <-done
				cancel()
				input.Close()
				output.Close()
				if code != 0 || diagnostics.String() != "" {
					t.Error("evidence transport server failed", code, diagnostics.String())
				}
			})
			send := func(body string) {
				if _, err := fmt.Fprintln(feed, body); err != nil {
					t.Fatal(err)
				}
			}
			decoder := json.NewDecoder(output)
			replies := map[string]map[string]any{}
			receive := func(id string) {
				for replies[id] == nil {
					var frame map[string]any
					if err := decoder.Decode(&frame); err != nil {
						t.Fatal(err)
					}
					key, ok := frame["id"].(string)
					if !ok || frame["error"] != nil || frame["result"] == nil {
						t.Fatal("original call lost its response", frame)
					}
					replies[key] = frame
				}
			}
			send(`{"id":"initialize","method":"initialize","params":{"protocolVersion":"2025-11-25"}}`)
			receive("initialize")
			send(`{"id":"original","method":"tools/call","params":{"name":"drive","arguments":{}}}`)
			<-started
			send(`{"id":"evidence","method":"tools/call","params":{"name":"worker","arguments":{"operation":"record","arguments":{"read":"events"}}}}`)
			send(`{"id":"ping","method":"ping"}`)
			receive("ping")
			if queued {
				select {
				case <-recorded:
					t.Fatal("evidence transport bypassed the original ordinary queue")
				default:
				}
			} else {
				receive("evidence")
				if replies["original"] != nil {
					t.Fatal("evidence transport ended the original drive")
				}
			}
			unblock()
			receive("original")
			receive("evidence")
			for _, id := range []string{"original", "evidence"} {
				if result := replies[id]["result"].(map[string]any); result["isError"] != false {
					t.Fatal("original call returned another response", id, result)
				}
			}
		})
	}
}
