package harness

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"testing"
	"time"

	"formal-gates/internal/host"
)

func TestNativeChildCancellationKeepsOriginalRequestAndLaterForm(t *testing.T) {
	input, feed := io.Pipe()
	output, writer := io.Pipe()
	t.Cleanup(func() { _ = feed.Close(); _ = input.Close(); _ = output.Close(); _ = writer.Close() })
	ctx, stop := context.WithTimeout(context.Background(), 10*time.Second)
	defer stop()
	var stderr bytes.Buffer
	channel := &HostChannel{}
	done := make(chan int, 1)
	go func() {
		done <- ServeToolsWithContext(ctx, input, writer, &stderr, nil, func(_ context.Context, name string, _ json.RawMessage, confirm func(any) error, _ json.RawMessage) (any, error) {
			if name != "confirm" {
				return nil, fmt.Errorf("unexpected control %s", name)
			}
			return "original-form", confirm(map[string]any{"operation": "original-form"})
		}, nil, channel)
	}()
	decoder := json.NewDecoder(output)
	send := func(value any) {
		t.Helper()
		body, err := json.Marshal(value)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := feed.Write(append(body, '\n')); err != nil {
			t.Fatal(err)
		}
	}
	read := func() map[string]any {
		t.Helper()
		var value map[string]any
		if err := decoder.Decode(&value); err != nil {
			t.Fatal(err)
		}
		return value
	}
	send(map[string]any{"id": 1, "method": "initialize", "params": map[string]any{"protocolVersion": "2025-06-18", "capabilities": map[string]any{"elicitation": map[string]any{"form": map[string]any{}}, "experimental": map[string]any{"formal-gates/nativeChild": map[string]any{"provider": host.DeepSeek, "version": 1}}}}})
	read()
	requestCtx, cancel := context.WithCancel(ctx)
	returned := make(chan error, 1)
	request := map[string]any{"operation": "start", "reference": map[string]any{"session": "original-child", "parent": "actual-parent"}}
	go func() { _, err := channel.NativeChild(requestCtx, request); returned <- err }()
	original := read()
	if original["method"] != "formal-gates/nativeChild" || !valuesEqual(original["params"], request) {
		t.Fatal("native request identity changed", original)
	}
	cancel()
	cancelled := read()
	if cancelled["method"] != "notifications/cancelled" || getOf(cancelled["params"], "requestId") != original["id"] {
		t.Fatal("native cancellation lost its original request", cancelled)
	}
	if err := <-returned; !errors.Is(err, context.Canceled) {
		t.Fatal("native cancellation did not return", err)
	}
	send(map[string]any{"id": original["id"], "result": map[string]any{"found": true, "accepted": true}})
	send(map[string]any{"id": 2, "method": "tools/call", "params": map[string]any{"name": "confirm", "arguments": map[string]any{}}})
	form := read()
	if form["method"] != "elicitation/create" {
		t.Fatal("later original form was poisoned by a late native reply", form)
	}
	send(map[string]any{"id": form["id"], "result": map[string]any{"action": "accept", "content": map[string]any{}}})
	reply := read()
	if getOf(reply["result"], "isError") == true || reply["error"] != nil {
		t.Fatal("later form did not finish", reply)
	}
	_ = feed.Close()
	if code := <-done; code != 0 || stderr.Len() != 0 {
		t.Fatalf("serve code=%d stderr=%s", code, stderr.String())
	}
	if channel.SupportsNativeChild(host.DeepSeek) {
		t.Fatal("closed connection retained native child capability")
	}
}

func TestNativeAdvertisementUsesRegisteredProvider(t *testing.T) {
	for _, provider := range host.InstallableIDs() {
		for _, capability := range []string{"formal-gates/nativeChild", "formal-gates/nativeControl"} {
			t.Run(provider+"/"+capability, func(t *testing.T) {
				input, feed := io.Pipe()
				output, writer := io.Pipe()
				ctx, stop := context.WithTimeout(context.Background(), 5*time.Second)
				t.Cleanup(func() { stop(); _ = feed.Close(); _ = input.Close(); _ = output.Close(); _ = writer.Close() })
				go func() { <-ctx.Done(); _ = feed.Close(); _ = output.Close() }()
				var stderr bytes.Buffer
				channel := &HostChannel{}
				done := make(chan int, 1)
				go func() {
					done <- ServeToolsWithContext(ctx, input, writer, &stderr, nil, func(_ context.Context, name string, _ json.RawMessage, confirm func(any) error, _ json.RawMessage) (any, error) {
						if name != "confirm" {
							return nil, fmt.Errorf("unexpected control %s", name)
						}
						return "original-form", confirm(map[string]any{"operation": "original-form"})
					}, nil, channel)
				}()
				decoder := json.NewDecoder(output)
				send := func(value any) {
					t.Helper()
					body, err := json.Marshal(value)
					if err != nil {
						t.Fatal(err)
					}
					if _, err := feed.Write(append(body, '\n')); err != nil {
						t.Fatal(err)
					}
				}
				read := func() map[string]any {
					t.Helper()
					var value map[string]any
					if err := decoder.Decode(&value); err != nil {
						t.Fatal(err)
					}
					return value
				}
				send(map[string]any{"id": 1, "method": "initialize", "params": map[string]any{"protocolVersion": "2025-06-18", "capabilities": map[string]any{"elicitation": map[string]any{"form": map[string]any{}}, "experimental": map[string]any{capability: map[string]any{"provider": provider, "version": 1}}}}})
				read()
				if capability == "formal-gates/nativeChild" {
					if !channel.SupportsNativeChild(provider) {
						t.Fatalf("canonical advertised provider %q was rejected", provider)
					}
					for _, other := range host.InstallableIDs() {
						if other != provider && channel.SupportsNativeChild(other) {
							t.Fatalf("advertisement leaked to %s", other)
						}
					}
					if channel.controlProvider.Load() != nil {
						t.Fatal("child advertisement enabled native control")
					}
				} else {
					actual := channel.controlProvider.Load()
					if actual == nil || *actual != provider {
						t.Fatalf("canonical advertised native control provider %q was rejected", provider)
					}
					if channel.childProvider.Load() != nil {
						t.Fatal("control advertisement enabled native child")
					}
				}
				invoke := func(requestCtx context.Context, request any) (json.RawMessage, error) {
					if capability == "formal-gates/nativeChild" {
						return channel.NativeChild(requestCtx, request)
					}
					return channel.NativeControl(requestCtx, request)
				}
				request := map[string]any{"operation": "observe", "reference": map[string]any{"session": "original-child", "parent": "actual-parent", "provider": provider}}
				type response struct {
					body json.RawMessage
					err  error
				}
				returned := make(chan response, 1)
				go func() { body, err := invoke(ctx, request); returned <- response{body, err} }()
				original := read()
				if original["method"] != capability || !valuesEqual(original["params"], request) || original["id"] == nil {
					t.Fatal("original native request changed", original)
				}
				send(map[string]any{"id": original["id"], "result": map[string]any{"session": "original-child", "parent": "actual-parent", "provider": provider}})
				reply := <-returned
				var result map[string]any
				if reply.err != nil || json.Unmarshal(reply.body, &result) != nil || result["provider"] != provider || result["session"] != "original-child" {
					t.Fatalf("native response lost original identity: %s %v", reply.body, reply.err)
				}
				requestCtx, cancel := context.WithCancel(ctx)
				go func() { body, err := invoke(requestCtx, request); returned <- response{body, err} }()
				pending := read()
				if pending["id"] == original["id"] || pending["method"] != capability || !valuesEqual(pending["params"], request) {
					t.Fatal("new native request lost identity", pending)
				}
				cancel()
				cancelled := read()
				if cancelled["method"] != "notifications/cancelled" || getOf(cancelled["params"], "requestId") != pending["id"] {
					t.Fatal("native cancellation lost original request ID", cancelled)
				}
				if reply := <-returned; !errors.Is(reply.err, context.Canceled) {
					t.Fatal("native cancellation did not return", reply.err)
				}
				send(map[string]any{"id": pending["id"], "result": map[string]any{"accepted": true}})
				send(map[string]any{"id": 2, "method": "tools/call", "params": map[string]any{"name": "confirm", "arguments": map[string]any{}}})
				form := read()
				if form["method"] != "elicitation/create" {
					t.Fatal("late native reply poisoned original form", form)
				}
				send(map[string]any{"id": form["id"], "result": map[string]any{"action": "accept", "content": map[string]any{}}})
				final := read()
				if getOf(final["result"], "isError") == true || final["error"] != nil {
					t.Fatal("original form failed", final)
				}
				_ = feed.Close()
				if code := <-done; code != 0 || stderr.Len() != 0 {
					t.Fatalf("serve code=%d stderr=%s", code, stderr.String())
				}
				if channel.childProvider.Load() != nil || channel.controlProvider.Load() != nil {
					t.Fatal("connection close retained native capability")
				}
				if _, err := invoke(context.Background(), request); err == nil {
					t.Fatal("closed connection accepted native invocation")
				}
			})
		}
	}
}

func TestNativeAdvertisementRejectsUnregisteredCapabilities(t *testing.T) {
	cases := []struct {
		name, provider string
		version        int
	}{
		{"absent", "", 0}, {"unknown", "unknown-native-provider", 1}, {"guide-only", "gemini", 1},
		{"default", host.Default, 1}, {"alias", "dsh", 1}, {"noncanonical-case", "CODEX", 1},
		{"noncanonical-space", " codex ", 1}, {"wrong-version", host.DeepSeek, 2}, {"missing-version", host.DeepSeek, 0},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var wire, out, stderr bytes.Buffer
			capabilities := map[string]any{}
			if tc.name != "absent" {
				capabilities["experimental"] = map[string]any{"formal-gates/nativeChild": map[string]any{"provider": tc.provider, "version": tc.version}, "formal-gates/nativeControl": map[string]any{"provider": tc.provider, "version": tc.version}}
			}
			encoder := json.NewEncoder(&wire)
			// The callback sees the post-initialize binding before EOF clears it.
			_ = encoder.Encode(map[string]any{"id": 1, "method": "initialize", "params": map[string]any{"capabilities": capabilities}})
			_ = encoder.Encode(map[string]any{"id": 2, "method": "tools/call", "params": map[string]any{"name": "probe", "arguments": map[string]any{}}})
			channel := &HostChannel{}
			executed := false
			code := ServeToolsWithContext(context.Background(), &wire, &out, &stderr, nil, func(ctx context.Context, _ string, _ json.RawMessage, _ func(any) error, _ json.RawMessage) (any, error) {
				executed = true
				if channel.childProvider.Load() != nil || channel.controlProvider.Load() != nil {
					t.Error("unsupported advertisement enabled native capability")
				}
				if _, err := channel.NativeChild(ctx, nil); err == nil {
					t.Error("unavailable native child succeeded")
				}
				if _, err := channel.NativeControl(ctx, nil); err == nil {
					t.Error("unavailable native control succeeded")
				}
				return "unavailable", nil
			}, nil, channel)
			if !executed || code != 0 || stderr.Len() != 0 {
				t.Fatalf("executed=%v code=%d stderr=%s", executed, code, stderr.String())
			}
		})
	}
}
