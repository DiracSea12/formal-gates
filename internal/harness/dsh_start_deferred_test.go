package harness

import (
	"encoding/json"
	"os"
	"path/filepath"
	"testing"

	"formal-gates/internal/engine/workflow"
	"formal-gates/internal/host"
)

func TestDSHDeferredStartRequiresOriginalDeliveryAndNativeProof(t *testing.T) {
	op := fixtureOperation(t.TempDir())
	op.Kind, op.Provider, op.Parent, op.Locator, op.StartDelivery = workflow.ExecutionStart, host.DeepSeek, "original-parent", "original-child", 17
	fact := workflow.ExecutionObservation{Ref: op.Ref, RequestDigest: op.RequestDigest, Kind: workflow.ExecutionStartDeferred, Operation: workflow.ExecutionStart,
		StartDelivery: op.StartDelivery, Reason: "original SDK capacity refusal", Source: filepath.Join(op.Directory, "native-observation-start-17.json")}
	caller := host.Call{Provider: op.Provider, Session: op.Parent}
	native := map[string]string{"code": "ACTIVATION_LIMIT_REACHED", "message": fact.Reason, "locator": op.Locator, "parent": op.Parent}
	write := func(source workflow.ExecutionObservation, native any) {
		t.Helper()
		body, err := json.Marshal(native)
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(source.Source, mustJSON(t, nativeEventRecord{ExecutionObservation: source, Native: body}), 0600); err != nil {
			t.Fatal(err)
		}
	}
	write(fact, native)
	verified, err := VerifyExecutionObservation(op, fact, caller, ExecutionServices{})
	if err != nil || verified.EventID == "" || verified.StartDelivery != 17 || verified.Source != fact.Source || verified.Reference.Provider != "" {
		t.Fatal("original SDK refusal did not sustain the exact pending native delivery", verified, err)
	}
	op.Kind = workflow.ExecutionObserve
	if cold, err := VerifyExecutionObservation(op, fact, caller, ExecutionServices{}); err != nil || cold.EventID != verified.EventID {
		t.Fatal("cold read changed the original refusal", cold, err)
	}
	newer := op
	newer.StartDelivery++
	newer.Reference = workflow.NativeHandle{Provider: op.Provider, Payload: mustJSON(t, host.Invocation{Provider: op.Provider, Parent: op.Parent, Session: op.Locator})}
	if historical, err := VerifyExecutionObservation(newer, fact, caller, ExecutionServices{}); err != nil || historical.EventID != verified.EventID {
		t.Fatal("a verified original refusal could no longer replay after the next activation", historical, err)
	}
	if _, err := VerifyExecutionObservation(op, fact, host.Call{Provider: op.Provider, Session: "sibling-parent"}, ExecutionServices{}); err == nil {
		t.Fatal("a sibling replaced the original parent")
	}
	wrong := fact
	wrong.StartDelivery++
	wrong.Source = filepath.Join(op.Directory, "native-observation-start-18.json")
	write(wrong, native)
	if _, err := VerifyExecutionObservation(op, wrong, caller, ExecutionServices{}); err == nil {
		t.Fatal("a never issued delivery supplied a refusal")
	}
	write(fact, map[string]string{"code": "DUPLICATE_CHILD", "message": fact.Reason, "locator": op.Locator, "parent": op.Parent})
	if _, err := VerifyExecutionObservation(op, fact, caller, ExecutionServices{}); err == nil {
		t.Fatal("a non-capacity SDK error became a proven refusal")
	}
}
