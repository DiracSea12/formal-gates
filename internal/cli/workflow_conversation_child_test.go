package cli

import (
	"bytes"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"testing"

	"formal-gates/internal/app"
	"formal-gates/internal/engine/workflow"
	"formal-gates/internal/host"
)

// An undecided conversation preserves the original child and its write
// qualification. Reading that boundary neither starts nor stops another writer.
func TestWorkflowConversationWaitRetainsCreatedNativeChild(t *testing.T) {
	for _, before := range []bool{false, true} {
		t.Run(fmt.Sprintf("pendingBeforeStart=%t", before), func(t *testing.T) {
			f, root, streams := claudeConsumer(t)
			requestAbort := func() app.Run {
				t.Helper()
				candidate, err := f.PrepareControl(app.ControlInput{Request: workflow.ControlAbort})
				if err != nil {
					t.Fatal(err)
				}
				candidate.Event.Request.Adoption = nil
				accepted, run, err := f.SubmitConversationControl(host.Call{}, candidate)
				if err != nil || accepted.Status != "ACCEPTED" {
					t.Fatal(accepted, err)
				}
				return run
			}
			var pending app.Run
			if before {
				pending = requestAbort()
			}
			view, err := consumeWorkflow(streams, f, root, "native-consumer")
			if err != nil {
				t.Fatal(err)
			}
			operation := nativeConsumerOperation(t, view)
			if operation.Kind != workflow.ExecutionStart || operation.Parent != streams.nativeCall.Session || operation.Choice.Model != "opus" || operation.Choice.ReasoningEffort != "max" {
				t.Fatal("original start lost identity or selection", operation.Ref, operation.Choice)
			}
			reference := nativeConsumerSource(t, operation, "native-child", "native-turn")
			nativeConsumerObserve(t, streams, root, operation, nativeConsumerFact(t, operation, reference, workflow.ExecutionRunning, ""))
			if !before {
				pending = requestAbort()
			}
			original := map[string][]byte{}
			for _, path := range []string{reference.Transcript, reference.UsageTranscript, filepath.Join(operation.Directory, "native-request.json")} {
				original[path] = readNativeConsumerFile(t, path)
			}
			for range 2 {
				reopened, err := streams.Application.Open(root, pending.RunID)
				if err != nil {
					t.Fatal(err)
				}
				result, err := consumeWorkflow(streams, reopened, root, pending.RunID)
				if err != nil || result.Boundary != workflowAsk || len(result.Run.PendingAsks) != 1 || result.Run.PendingAsks[0].RequestID != pending.PendingAsks[0].RequestID || result.Run.PendingAsks[0].Control != pending.PendingAsks[0].Control || !reflect.DeepEqual(result.Run.PendingAsks[0].Options, pending.PendingAsks[0].Options) {
					t.Fatal("conversation wait changed its original decision", result.Boundary, err)
				}
				for _, next := range result.Operations {
					if next.Kind != workflow.ExecutionObserve || next.Ref != operation.Ref {
						t.Fatal("conversation wait started or stopped a writer", next.Kind, next.Ref)
					}
				}
				for _, intent := range result.Run.AdapterIntents {
					if intent.Terminate != nil {
						t.Fatal("undecided conversation stopped original child")
					}
				}
				current, err := reopened.WorkerExecution(operation.Ref, host.Call{Provider: host.Claude, Session: reference.Session, Parent: reference.Parent})
				if err != nil || current.Ref != operation.Ref || current.Material != operation.Material {
					t.Fatal("conversation wait removed original worker qualification", err)
				}
				for path, body := range original {
					after, err := os.ReadFile(path)
					if err != nil || !bytes.Equal(body, after) {
						t.Fatal("conversation wait rewrote original native evidence", path, err)
					}
				}
			}
		})
	}
}
