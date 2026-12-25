package harness

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"os/exec"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"formal-gates/internal/engine/workflow"
	"formal-gates/internal/host"
	"formal-gates/internal/settings"
)

func TestRegisteredNativeCallRoutesWorkersAndObservers(t *testing.T) {
	if os.Getenv("FORMAL_GATES_NATIVE_CALL_PEER") == "" {
		command := exec.Command(os.Args[0], "-test.run=^TestRegisteredNativeCallRoutesWorkersAndObservers$", "-test.v")
		command.Env = append(os.Environ(), "FORMAL_GATES_NATIVE_CALL_PEER=1")
		output, err := command.CombinedOutput()
		if err != nil {
			t.Fatalf("registered native call: %v\n%s", err, output)
		}
		t.Log(string(output))
		return
	}
	var decoded atomic.Int32
	descriptor := &host.Descriptor{ID: "native-call-peer", InstallName: "native-call-peer", Aliases: []string{"native-call-alias"}, Children: &host.ChildWorkers{}}
	descriptor.ReadCall = func(metadata host.CallMetadata, _ *host.CallSource) (host.Call, error) {
		fields := metadata.Fields
		raw := fields["peer/call"]
		if len(raw) == 0 {
			return host.Call{}, nil
		}
		decoded.Add(1)
		var call host.Call
		if err := json.Unmarshal(raw, &call); err != nil {
			return host.Call{}, err
		}
		call.Provider = descriptor.ID
		call.ManagedChild = call.Agent != "" && call.Session != "" && call.Turn != "" && call.CallID != ""
		return call, nil
	}
	if err := registerNativePlatform(descriptor, nativeImplementation{configRoot: nativeSetting{name: "peer.root"}}); err != nil {
		t.Fatal(err)
	}
	for _, root := range []string{"first-root", "different-root"} {
		if got, err := NativeConfigRoot("native-call-alias", settings.Values{Native: map[string]string{"peer.root": root}}); err != nil || got != root {
			t.Fatal("registered configuration root did not retain its own input", got, root, err)
		}
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	input, feed := io.Pipe()
	defer input.Close()
	defer feed.Close()
	var output, diagnostics panelWaitBuffer
	started, finished := make(chan string, 5), make(chan string, 5)
	done := make(chan int, 1)
	go func() {
		done <- ServeToolsWithContext(ctx, input, &output, &diagnostics, nil, func(callCtx context.Context, name string, raw json.RawMessage, confirm func(any) error, metadata json.RawMessage) (any, error) {
			caller, known := NativeCall(callCtx)
			var expected struct {
				Call host.Call `json:"peer/call"`
			}
			if err := json.Unmarshal(metadata, &expected); err != nil {
				return nil, err
			}
			want := expected.Call
			want.Provider, want.ManagedChild = descriptor.ID, want.Agent != ""
			if !known || caller != want {
				return nil, fmt.Errorf("shared original call differs: %+v, want %+v", caller, want)
			}
			if name == "worker" {
				var arguments struct {
					Operation string
					Execution workflow.ExecutionRef
				}
				if err := json.Unmarshal(raw, &arguments); err != nil {
					return nil, err
				}
				if arguments.Execution != fixtureOperation("").Ref || confirm(nil) == nil {
					return nil, fmt.Errorf("worker lost original execution or obtained control permission")
				}
				return caller.CallID + "-" + arguments.Operation, nil
			}
			started <- caller.CallID
			<-callCtx.Done()
			finished <- caller.CallID
			return nil, callCtx.Err()
		}, nil, nil)
	}()
	encoder := json.NewEncoder(feed)
	send := func(id, name string, caller host.Call, arguments any) {
		t.Helper()
		if err := encoder.Encode(map[string]any{"id": id, "method": "tools/call", "params": map[string]any{"name": name, "arguments": arguments, "_meta": map[string]any{"peer/call": caller}}}); err != nil {
			t.Fatal(err)
		}
	}
	await := func(values <-chan string, want string) {
		t.Helper()
		select {
		case actual := <-values:
			if actual != want {
				t.Fatal(actual, want)
			}
		case <-ctx.Done():
			t.Fatal("native call did not reach expected boundary", want, output.String())
		}
	}
	for _, parent := range []string{"one", "two"} {
		send(parent, "drive", host.Call{Session: parent, Turn: "turn-" + parent, CallID: parent}, map[string]any{"root": "project", "run": 1})
		await(started, parent)
	}
	for _, operation := range []string{"workspace", "submit"} {
		send(operation, "worker", host.Call{Session: "one", Agent: "child", Turn: "child-turn", CallID: operation}, map[string]any{"execution": fixtureOperation("").Ref, "operation": operation})
		waitPanelOutput(t, &output, operation+"-"+operation)
	}
	send("new-one", "drive", host.Call{Session: "one", Turn: "new-turn", CallID: "new-one"}, map[string]any{"root": "project", "run": 1})
	await(finished, "one")
	await(started, "new-one")
	select {
	case other := <-finished:
		t.Fatal("different native session was taken over", other)
	default:
	}
	fmt.Fprintln(feed, `{"id":"generic-worker","method":"tools/call","params":{"name":"worker","arguments":{"material":"child-material"},"_meta":{"thread_id":"one","callId":"ordinary"}}}`)
	waitPanelOutput(t, &output, `"id":"generic-worker",`)
	if !strings.Contains(output.String(), `"code":-32000`) || decoded.Load() != 5 {
		t.Fatal("generic metadata gained a worker slot or native calls were decoded repeatedly", decoded.Load(), output.String())
	}
	feed.Close()
	if code := <-done; code != 0 || diagnostics.String() != "" {
		t.Fatal(code, diagnostics.String())
	}
}

func TestServeNativeMetadataErrorRetainsOriginalToolResponse(t *testing.T) {
	var called atomic.Bool
	fixture := startServeFixture(t, func(context.Context, string, json.RawMessage, func(any) error, json.RawMessage) (any, error) {
		called.Store(true)
		return "unexpected", nil
	})
	fixture.send(`{"id":"invalid-native-call","method":"tools/call","params":{"name":"worker","arguments":{},"_meta":{"thread_id":42}}}`)
	waitPanelOutput(t, &fixture.out, `"id":"invalid-native-call",`)
	output := fixture.out.String()
	if called.Load() || !strings.Contains(output, `"isError":true`) || !strings.Contains(output, "cannot unmarshal number") {
		t.Fatal("native decoding changed the original tool error contract", output)
	}
}
