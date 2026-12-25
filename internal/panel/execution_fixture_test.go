package panel

import (
	"context"
	"encoding/json"
	"testing"

	"formal-gates/internal/app"
	"formal-gates/internal/engine/workflow"
	"formal-gates/internal/host"
)

func panelExecution(t *testing.T, f *app.Application, action string) workflow.ExecutionOperation {
	t.Helper()
	result, err := f.AdmitAndAdvance(context.Background(), app.Session{
		Provider: host.Claude, Parent: "panel-parent", ReceiveOperations: func() bool { return true },
	})
	if err != nil {
		t.Fatal(err)
	}
	for _, operation := range result.Operations {
		if action != "" && operation.Material.ActionID != action {
			continue
		}
		payload, _ := json.Marshal(map[string]string{"session": operation.Ref.ExecutionID})
		fact := workflow.ExecutionObservation{Ref: operation.Ref, RequestDigest: operation.RequestDigest, EventID: operation.Ref.ExecutionID + ":started", Kind: workflow.ExecutionStarted, Source: "panel-native-create", Reference: workflow.NativeHandle{Provider: operation.Provider, Payload: payload}}
		event, err := workflow.NewExecutionObservationEvent(fact)
		if err != nil {
			t.Fatal(err)
		}
		if _, _, err = f.Submit(event); err != nil {
			t.Fatal(err)
		}
		operation.Reference = fact.Reference
		return operation
	}
	t.Fatalf("no issued execution: %s %+v", action, result.Blocked)
	return workflow.ExecutionOperation{}
}
func panelExecutionEnded(t *testing.T, f *app.Application, operation workflow.ExecutionOperation) app.Run {
	t.Helper()
	fact := workflow.ExecutionObservation{Ref: operation.Ref, RequestDigest: operation.RequestDigest, EventID: operation.Ref.ExecutionID + ":ended", Kind: workflow.ExecutionEnded, Cause: workflow.ExecutionCompleted, Source: "panel-native-completion", Reference: operation.Reference}
	event, err := workflow.NewExecutionObservationEvent(fact)
	if err != nil {
		t.Fatal(err)
	}
	_, run, err := f.Submit(event)
	if err != nil {
		t.Fatal(err)
	}
	return run
}
