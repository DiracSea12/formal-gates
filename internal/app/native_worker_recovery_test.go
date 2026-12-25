package app

import (
	"bytes"
	"encoding/json"
	"fmt"
	"formal-gates/internal/engine/workflow"
	"formal-gates/internal/harness/workertest"
	"os"
	"testing"
)

func TestLostNativeWorkerRedispatchesOriginalDuty(t *testing.T) {
	requireEndToEnd(t)
	f, root, material := hostWorkerFacade(t, messageParent)
	original, err := os.ReadFile(material.Path)
	if err != nil {
		t.Fatal(err)
	}
	var executions []workflow.ExecutionRef
	for index := range 4 {
		operation, err := fixtureExecution(t, f, material.ActionID)
		if err != nil {
			t.Fatal(err)
		}
		if operation.Kind != workflow.ExecutionStart || operation.Material != material || operation.Ref.AttemptID != material.AttemptID {
			t.Fatal("replacement lost original duty or material")
		}
		for _, prior := range executions {
			if prior == operation.Ref {
				t.Fatal("native replacement reused a prior execution")
			}
		}
		executions = append(executions, operation.Ref)
		child := fmt.Sprintf("22222222-bbbb-4222-8222-%012d", index)
		turn := fmt.Sprintf("turn-%d", index)
		reference := codexWorkerSource(t, operation, child, turn)
		recordedHostWorker(t, f, operation, reference)
		if index == 3 {
			if _, err := workertest.Tool(operation.Directory, "submit", child, json.RawMessage(`{"findings":[]}`), hostWorkerServices(f)); err != nil {
				t.Fatal(err)
			}
			appendHostWorkerRecord(t, reference.Transcript, "event_msg", map[string]any{"type": "task_complete", "turn_id": turn})
		} else {
			appendHostWorkerRecord(t, reference.Transcript, "event_msg", map[string]any{"type": "turn_aborted", "turn_id": turn, "reason": "host cancelled"})
		}
		recordedHostWorker(t, f, operation, reference)
		snapshot, err := f.engine.Load()
		if err != nil {
			t.Fatal(err)
		}
		attempt := snapshot.State.Attempts[material.AttemptID]
		if attempt.BusinessFailures != 0 || len(attempt.Executions) != index+1 {
			t.Fatal("native interruption consumed or duplicated business attempt")
		}
		for _, ref := range executions {
			if entry, ok := snapshot.State.Cost.Dispatches[ref.ExecutionID]; !ok || entry.Source != "transcript" {
				t.Fatal("original exact execution lost its native metering source", ref, entry)
			}
		}
		if index == 3 && snapshot.State.Results[material.ActionID].Execution != operation.Ref {
			t.Fatal("replacement did not use normal original result admission")
		}
		if body, err := os.ReadFile(material.Path); err != nil || !bytes.Equal(body, original) {
			t.Fatal("physical replacement rewrote immutable material", err)
		}
		f, err = f.dependencies.Open(root, f.runID)
		if err != nil {
			t.Fatal(err)
		}
	}
}
