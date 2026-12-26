package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"formal-gates/internal/app"
	"formal-gates/internal/engine/workflow"
	"formal-gates/internal/harness/workertest"
	"formal-gates/internal/host"
	"formal-gates/internal/jsondoc"
	"formal-gates/internal/mcp"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

// A local native peer submits an actual semantic interruption, then records its
// independent terminal event. The application and CLI own the resulting Ask.
func workerRecoveryBoundaryFixture(t *testing.T, provider string) (*app.Application, IO, workflow.ExecutionOperation, hostReply) {
	t.Helper()
	var f *app.Application
	var root string
	var streams IO
	if provider == host.Codex {
		f, root, streams = codexConsumer(t)
	} else {
		f, root, streams = claudeConsumer(t)
	}
	first, err := consumeWorkflow(streams, f, root, "native-consumer")
	if err != nil {
		t.Fatal(err)
	}
	operation := nativeConsumerOperation(t, first)
	archiveNativeConsumer(t, root, operation)
	reference := nativeConsumerSource(t, operation, "22222222-2222-4222-8222-222222222222", "original-turn")
	nativeConsumerObserve(t, streams, root, operation, nativeConsumerFact(t, operation, reference, workflow.ExecutionRunning, ""))
	const reason = "Reading the review document failed: access denied"
	submission := mustJSON(t, map[string]string{"interruptionReason": reason, "blockingFact": workflow.BlockingHostPermissionDenied})
	if _, err := workertest.Tool(operation.Directory, "submit", reference.Session, submission, streams.Services); err != nil {
		t.Fatal(err)
	}
	if provider == host.Codex {
		nativeConsumerRecord(t, reference.Transcript, map[string]any{"type": "event_msg", "payload": map[string]any{"type": "task_complete", "turn_id": "original-turn"}})
	} else {
		nativeConsumerComplete(t, reference, "answer")
	}
	result := nativeConsumerObserve(t, streams, root, operation, nativeConsumerFact(t, operation, reference, workflow.ExecutionEnded, workflow.ExecutionCompleted))
	run := currentRun(t, f)
	if len(run.PendingAsks) != 1 || run.PendingAsks[0].Control != workflow.ControlRecovery {
		t.Fatal("native interruption did not reach recovery", run.PendingAsks)
	}
	if records := run.RecoveryRecords; len(records) != 1 || records[0].RequestID != run.PendingAsks[0].RequestID || records[0].BlockingFact != workflow.BlockingHostPermissionDenied || records[0].InterruptionReason != reason {
		t.Fatal("the recovery Ask lost the original denial", records)
	}
	return f, streams, operation, result
}

func TestWorkerRecoveryBoundaryExcludesEndedExecution(t *testing.T) {
	for _, provider := range []string{host.Codex, host.Claude} {
		t.Run(provider, func(t *testing.T) {
			f, streams, operation, result := workerRecoveryBoundaryFixture(t, provider)
			ask := currentRun(t, f).PendingAsks[0]
			for range 2 {
				issued, err := nativeConsumerOperations(f)
				if err != nil {
					t.Fatal(err)
				}
				writeWorkerBoundaryEvidence(t, "operations.json", map[string]any{"live": result, "readOnly": issued})
				if len(result.Operations) != 0 || len(issued) != 0 {
					t.Errorf("ended execution received operations: live=%d read-only=%d", len(result.Operations), len(issued))
				}
				run := currentRun(t, f)
				if len(run.PendingAsks) != 1 || run.PendingAsks[0].RequestID != ask.RequestID || len(run.RecoveryRecords) != 1 {
					t.Fatal("reentry changed the original recovery decision")
				}
				view := result.text
				if len(result.FeedbackDeliveries) != 1 {
					t.Fatal("the original recovery question needs one delivery", result.FeedbackDeliveries)
				}
				delivery := result.FeedbackDeliveries[0]
				if len(delivery.FeedbackSources) != 1 || delivery.FeedbackSources[0]["requestId"] != ask.RequestID || delivery.FeedbackSources[0]["runId"] != operation.Ref.RunID ||
					strings.Count(delivery.Feedback, "\n执行者原文："+run.RecoveryRecords[0].InterruptionReason+"\n") != 1 ||
					!strings.Contains(delivery.Feedback, "宿主的权限或沙箱阻止了必要操作") || !strings.Contains(delivery.Feedback, "\n- 开始新执行：") || !strings.Contains(delivery.Feedback, "\n- 终止流程：") {
					t.Fatal("recovery lost its original question, guidance or choices", view)
				}
				if work := replyWork(view); len(work) != 1 || work[0].kind != app.WorkDecision || !strings.Contains(view, "执行者原文："+run.RecoveryRecords[0].InterruptionReason) ||
					!strings.Contains(view, "choice = fresh，") || !strings.Contains(view, "choice = abort，") || strings.Contains(delivery.Feedback, "drive 的 reply") {
					t.Fatal("the main agent lacks the submission arguments or the user sees them", view)
				}
				f, err = streams.Application.Open(f.Root(), operation.Ref.RunID)
				if err != nil {
					t.Fatal(err)
				}
				_, execution, err := nativeConsumerState(t, f).Execution(operation.Ref)
				if err != nil {
					t.Fatal(err)
				}
				var reference host.Invocation
				if err := json.Unmarshal(execution.Reference.Payload, &reference); err != nil {
					t.Fatal(err)
				}
				result = nativeConsumerObserve(t, streams, f.Root(), operation, nativeConsumerFact(t, operation, reference, workflow.ExecutionEnded, workflow.ExecutionCompleted))
			}
		})
	}
}

func writeWorkerBoundaryEvidence(t *testing.T, name string, value any) {
	t.Helper()
	if directory := os.Getenv("FORMAL_GATES_BOUNDARY_EVIDENCE"); directory != "" {
		directory = filepath.Join(directory, filepath.FromSlash(t.Name()))
		if err := os.MkdirAll(directory, 0700); err != nil {
			t.Fatal(err)
		}
		body, err := json.MarshalIndent(value, "", "  ")
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(directory, name), body, 0600); err != nil {
			t.Fatal(err)
		}
	}
}

func TestCodexWorkerReturnsOriginalRecoveryBoundary(t *testing.T) {
	node, err := exec.LookPath("node")
	if err != nil {
		t.Skip("Node.js is unavailable")
	}
	f, streams, operation, initial := workerRecoveryBoundaryFixture(t, host.Codex)
	before := readNativeConsumerFile(t, filepath.Join(f.Root(), app.EngineNamespace, operation.Ref.RunID, "state.json"))
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	input, feed := io.Pipe()
	output, wire := io.Pipe()
	defer input.Close()
	defer feed.Close()
	defer output.Close()
	defer wire.Close()
	var diagnostics bytes.Buffer
	streams.Context, streams.Stdin, streams.Stdout, streams.Stderr = ctx, input, wire, &diagnostics
	served := make(chan error, 1)
	go func() {
		defer wire.Close()
		code := mcp.ServeToolsWithContext(ctx, input, wire, &diagnostics, confirmationTools(), func(callCtx context.Context, name string, raw json.RawMessage, confirm func(any) error, metadata json.RawMessage) (any, error) {
			body, source, owner, err := workflowRequestSource(callCtx, name, raw, metadata)
			if err != nil {
				return nil, err
			}
			current := streams
			caller, _ := mcp.NativeCall(callCtx)
			current.Context, current.nativeCall, current.nativeSource, current.owner = callCtx, &caller, source, owner
			if name == "drive" {
				var selection struct {
					Root string `json:"root"`
				}
				if err := jsondoc.StrictDecode(body, &selection); err != nil {
					return nil, err
				}
				if selection.Root != f.Root() {
					return nil, fmt.Errorf("driver selected a different original fixture root")
				}
				value, err := consumeWorkflow(current, f, selection.Root, operation.Ref.RunID)
				var text bytes.Buffer
				var facts workflowHostFacts
				current.Stdout, current.nativeTool, current.hostFacts = &text, name, &facts
				if _, printErr := printCurrentWorkflowConsumption(current, f, value, false, nil); printErr != nil {
					return nil, printErr
				}
				return mcp.ToolResult{Text: text.String(), Program: facts}, err
			}
			return callConfirmationTool(name, body, current, confirm, f.Root(), "")
		}, nil, nil)
		if code != 0 {
			served <- fmt.Errorf("MCP service exit %d", code)
		} else {
			served <- nil
		}
	}()
	decoder := json.NewDecoder(output)
	encoder := json.NewEncoder(feed)
	var serial sync.Mutex
	var exchanges []json.RawMessage
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		serial.Lock()
		defer serial.Unlock()
		var request struct {
			Name      string          `json:"name"`
			Arguments json.RawMessage `json:"arguments"`
		}
		if err := json.NewDecoder(r.Body).Decode(&request); err != nil {
			http.Error(w, err.Error(), 400)
			return
		}
		frame := map[string]any{"id": len(exchanges) + 1, "method": "tools/call", "params": map[string]any{"name": request.Name, "arguments": request.Arguments, "_meta": map[string]any{"itemId": "original-driver-item", "callId": "original-driver-call", "x-codex-turn-metadata": map[string]string{"thread_id": operation.Parent, "turn_id": "parent-turn"}}}}
		if err := encoder.Encode(frame); err != nil {
			http.Error(w, err.Error(), 500)
			return
		}
		var reply json.RawMessage
		if err := decoder.Decode(&reply); err != nil {
			http.Error(w, err.Error(), 500)
			return
		}
		exchanges = append(exchanges, append(json.RawMessage(nil), reply...))
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write(reply)
	}))
	defer server.Close()
	command := exec.CommandContext(ctx, node, "testdata/codex_worker_recovery.test.mjs", server.URL, f.Root())
	var stdout, stderr bytes.Buffer
	command.Stdout, command.Stderr = &stdout, &stderr
	commandErr := command.Run()
	feed.Close()
	serviceErr := <-served
	writeWorkerBoundaryEvidence(t, "driver.json", map[string]any{"initial": initial, "exchanges": exchanges, "stdout": stdout.String(), "stderr": stderr.String(), "serviceDiagnostics": diagnostics.String()})
	if serviceErr != nil {
		t.Fatal("actual MCP service failed", serviceErr, diagnostics.String())
	}
	if commandErr != nil {
		t.Fatalf("original served driver: %v\nstdout=%s\nstderr=%s", commandErr, stdout.String(), stderr.String())
	}
	after := readNativeConsumerFile(t, filepath.Join(f.Root(), app.EngineNamespace, operation.Ref.RunID, "state.json"))
	if !bytes.Equal(before, after) {
		t.Fatal("returning a pending recovery decision changed its original state")
	}
}
