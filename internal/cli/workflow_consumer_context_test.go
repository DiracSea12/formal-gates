package cli

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"formal-gates/internal/app"
	"formal-gates/internal/harness"
	"formal-gates/internal/host"
	"formal-gates/internal/mcp"
)

func TestCancelledHostedCallLeavesOriginalRunnerUnclaimed(t *testing.T) {
	f, _ := workerCallbackApplication(t, host.ZCode)
	original, err := f.Drive()
	if err != nil || len(original.WorkerMaterials) != 1 {
		t.Fatal("original runner material was not issued", original.WorkerMaterials, err)
	}
	request, cancel := context.WithCancel(t.Context())
	cancel()
	service, stop := context.WithCancel(t.Context())
	var consumers sync.WaitGroup
	defer func() { stop(); consumers.Wait() }()
	streams := IO{Context: request, consumerContext: service, consumerWaits: &consumers, consumerRuns: &sync.Map{}}
	result, err := consumeWorkflow(streams, f, f.Root(), original.RunID)
	if !errors.Is(err, context.Canceled) || !reflect.DeepEqual(result.Run.WorkerMaterials, original.WorkerMaterials) {
		t.Fatal("cancelled host request lost its original duty", result.Run.WorkerMaterials, err)
	}
	finished := make(chan struct{})
	go func() { consumers.Wait(); close(finished) }()
	select {
	case <-finished:
	case <-time.After(5 * time.Second):
		t.Fatal("already cancelled request retained a serving consumer")
	}
	operations, err := nativeConsumerOperations(f)
	if err != nil || len(operations) != 0 {
		t.Fatal("cancelled host request claimed its original runner", operations, err)
	}
	requests, err := filepath.Glob(filepath.Join(f.Root(), app.EngineNamespace, original.RunID, "native", "*", "*", "*request.json"))
	if err != nil || len(requests) != 0 {
		t.Fatal("cancelled host request published its original runner", requests, err)
	}
}

func TestHostedConsumerRetainsOriginalNativeControlScope(t *testing.T) {
	isolateWorkflowConsumerHome(t)
	for _, ending := range []string{"cancel", "EOF"} {
		t.Run(ending, func(t *testing.T) {
			f, root, _ := startEngineRunForWriterTest(t)
			other, otherRoot, _ := startEngineRunForWriterTest(t)
			run, err := f.Show()
			if err != nil {
				t.Fatal(err)
			}
			job := filepath.Join(root, app.EngineNamespace, run.RunID, "jobs", "original-permission")
			pending := `[{"connection":1,"request_id":"original-permission","method":"session/request_permission","status":"pending","options":[{"optionId":"original-allow","kind":"allow_once"}]}]`
			writeLiveNativePendingCLI(t, "dsh", filepath.Join(job, "interaction-pending.json"), pending)
			serviceCtx, stopService := context.WithCancel(context.Background())
			in, feed := io.Pipe()
			var output, diagnostics lockedTestBuffer
			var consumers sync.WaitGroup
			var consumerRuns sync.Map
			channel := mcp.HostChannel{WorkflowScope: (&toolCall{serveRoot: root, IO: IO{Application: testDependencies()}}).scope, Closed: stopService}
			var calls atomic.Int32
			finished, code := make(chan struct{}), make(chan int, 1)
			go func() {
				defer close(finished)
				result := mcp.ServeToolsWithContext(serviceCtx, in, &output, &diagnostics, nil, func(callCtx context.Context, _ string, raw json.RawMessage, _ func(any) error, _ json.RawMessage) (any, error) {
					var arguments struct{ Root string }
					if err := json.Unmarshal(raw, &arguments); err != nil {
						return nil, err
					}
					if arguments.Root == otherRoot {
						return other.Show()
					}
					if arguments.Root != root {
						return nil, fmt.Errorf("request belongs to another run")
					}
					calls.Add(1)
					return consumeHostedWorkflow(IO{Application: testDependencies(), Services: testExecutionServices(), Context: callCtx, consumerContext: serviceCtx, consumerWaits: &consumers, consumerRuns: &consumerRuns, confirmationChannel: host.ConfirmationHostPermission, nativeControl: channel.NativeControl}, f, root, run.RunID)
				}, nil, &channel)
				stopService()
				consumers.Wait()
				code <- result
			}()
			t.Cleanup(func() {
				feed.Close()
				stopService()
				in.Close()
				select {
				case <-finished:
				case <-time.After(5 * time.Second):
					t.Error("original hosted consumer did not stop")
				}
			})
			write := func(frame any) {
				t.Helper()
				if err := json.NewEncoder(feed).Encode(frame); err != nil {
					t.Fatal(err)
				}
			}
			read := func(id float64, method string) map[string]any {
				t.Helper()
				deadline := time.Now().Add(10 * time.Second)
				for {
					for _, line := range strings.Split(output.String(), "\n") {
						var frame map[string]any
						if json.Unmarshal([]byte(line), &frame) == nil && (method != "" && frame["method"] == method || method == "" && frame["id"] == id) {
							return frame
						}
					}
					if time.Now().After(deadline) {
						t.Fatalf("missing original response id=%v method=%s: %s", id, method, output.String())
					}
					time.Sleep(time.Millisecond)
				}
			}
			write(map[string]any{"id": 1, "method": "initialize", "params": map[string]any{"protocolVersion": "2025-11-25", "capabilities": map[string]any{"experimental": map[string]any{"formal-gates/nativeControl": map[string]any{"provider": host.DeepSeek, "version": 2}}}}})
			read(1, "")
			write(map[string]any{"id": 2, "method": "tools/call", "params": map[string]any{"name": "drive", "arguments": map[string]any{"root": root, "run": 1}, "_meta": map[string]any{"formal-gates/related-request-id": 2}}})
			request := read(0, "formal-gates/nativeControl")
			arguments, ok := request["params"].(map[string]any)
			if !ok || arguments["root"] != root || arguments["run"] != float64(1) {
				t.Fatal("hosted native control lost its original run", request)
			}
			wantRelation := map[string]any{"request": float64(2), "control": request["id"]}
			if !reflect.DeepEqual(arguments["_meta"], map[string]any{"formal-gates/related-request-id": wantRelation}) {
				t.Fatal("hosted native control lost its original request", request)
			}
			material, ok := arguments["material"].(string)
			candidate, err := harness.ReadNativeDecisionMaterial(material)
			if !ok || err != nil || candidate.Directory != job {
				t.Fatal("hosted native control lost its original question", request, err)
			}
			write(map[string]any{"id": 3, "method": "tools/call", "params": map[string]any{"name": "drive", "arguments": map[string]any{"root": otherRoot, "run": 1}}})
			if response := read(3, ""); response["error"] != nil {
				t.Fatal("original native control stopped an independent run", response)
			}
			write(map[string]any{"id": 4, "method": "tools/call", "params": map[string]any{"name": "drive", "arguments": map[string]any{"root": root, "run": 1}}})
			response := read(4, "")
			problem, ok := response["error"].(map[string]any)
			if !ok || response["id"] != float64(4) || response["result"] != nil || problem["code"] != float64(-32000) || problem["message"] != "a native confirmation is pending in the host; answer or cancel it there, then retry this request" || calls.Load() != 1 {
				t.Fatal("same-run drive took over the original unanswered control", response, calls.Load())
			}
			assertOriginalControl := func() {
				t.Helper()
				count := 0
				for _, line := range strings.Split(output.String(), "\n") {
					var frame map[string]any
					if json.Unmarshal([]byte(line), &frame) == nil && frame["method"] == "formal-gates/nativeControl" {
						count++
						if !reflect.DeepEqual(frame, request) {
							t.Fatal("observation changed the original control request or candidate", frame, request)
						}
					}
				}
				if count != 1 {
					t.Fatal("observation repeated the original native control", count)
				}
			}
			assertOriginalControl()
			if ending == "cancel" {
				write(map[string]any{"method": "notifications/cancelled", "params": map[string]any{"requestId": 2}})
				read(2, "")
				if serviceCtx.Err() != nil {
					t.Fatal("foreground cancellation stopped its serving connection")
				}
				if _, retained := consumerRuns.Load(f.Root() + "\x00" + run.RunID); !retained {
					t.Fatal("foreground cancellation released the background consumer")
				}
				assertOriginalControl()
			}
			feed.Close()
			select {
			case <-finished:
				if result := <-code; result != 0 || diagnostics.String() != "" {
					t.Fatal(result, diagnostics.String())
				}
			case <-time.After(10 * time.Second):
				t.Fatal("EOF did not release the original hosted consumer")
			}
			assertOriginalControl()
			if _, retained := consumerRuns.Load(f.Root() + "\x00" + run.RunID); retained {
				t.Fatal("EOF retained the connection's original consumer")
			}
			if actual, err := os.ReadFile(filepath.Join(job, "interaction-pending.json")); err != nil || string(actual) != pending {
				t.Fatal("cancelled native control changed the original question", err)
			}
			if _, err := os.Stat(filepath.Join(job, "interaction-answer.json")); !os.IsNotExist(err) {
				t.Fatal("cancelled native control invented an answer", err)
			}
		})
	}
}
