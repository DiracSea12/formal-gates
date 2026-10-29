package worker

import (
	"encoding/json"
	"testing"

	"formal-gates/internal/engine/authoring"
	"formal-gates/internal/engine/protocol"
)

func TestFailureResultPreservesIssuedPredecessor(t *testing.T) {
	for _, role := range []string{"engine.development.batch.v6", "engine.repair.v7"} {
		for _, status := range []string{"CONTINUE", "PASS"} {
			t.Run(role+"/"+status, func(t *testing.T) {
				input := protocol.WorkerInput{Handler: role, Provider: "codex", Pending: protocol.PendingAction{ActionID: "original-action", AttemptID: "original-attempt"}, Validation: &protocol.ValidationInput{
					Development: &protocol.DevelopmentInput{Result: &protocol.WorkerResult{Digest: "development-predecessor", Validation: &protocol.ValidationResult{Status: status}}},
					Repair:      &protocol.RepairInput{Result: &protocol.WorkerResult{Digest: "repair-predecessor", Validation: &protocol.ValidationResult{Status: status}}},
				}}
				before, err := json.Marshal(input)
				if err != nil {
					t.Fatal(err)
				}
				var frozen protocol.WorkerInput
				if err := json.Unmarshal(before, &frozen); err != nil {
					t.Fatal(err)
				}
				event, err := FailureResult(frozen, "original-failure", "original-failure-proof", authoring.FailureUserActionRequired, "native invocation completed without a semantic result")
				if err != nil {
					t.Fatal(err)
				}
				want := "development-predecessor"
				if role == "engine.repair.v7" {
					want = "repair-predecessor"
				}
				result := event.Result
				if event.ID != "original-failure" || result.ActionID != input.Pending.ActionID || result.Provider != input.Provider || result.SourceResult != want || result.PayloadDigest != "original-failure-proof" || result.Outcome != protocol.OutcomeRuntimeError || result.FailureClass != authoring.FailureUserActionRequired || result.InterruptionReason != "native invocation completed without a semantic result" || result.Validation != nil || result.Review != nil {
					t.Fatalf("native failure changed its original identity, source or evidence: %+v", event)
				}
				after, err := json.Marshal(frozen)
				if err != nil || string(after) != string(before) {
					t.Fatal("failure construction changed its frozen input", err)
				}
			})
		}
	}
}

func TestFailureResultWithoutPredecessorKeepsOriginalFailure(t *testing.T) {
	for _, role := range []string{"engine.development.batch.v6", "engine.repair.v7", "engine.gate.v3"} {
		input := protocol.WorkerInput{Handler: role, Provider: "devin", Pending: protocol.PendingAction{ActionID: "original-action"}}
		event, err := FailureResult(input, "original-failure", "native-proof", authoring.FailureUserActionRequired, "native failure")
		if err != nil || event.Result.SourceResult != "" || event.Result.Provider != "devin" || event.Result.PayloadDigest != "native-proof" || event.Result.InterruptionReason != "native failure" {
			t.Fatal("initial failure invented a predecessor or changed native evidence", event, err)
		}
	}
	input := protocol.WorkerInput{Provider: "codex", Pending: protocol.PendingAction{ActionID: "original-action"}}
	if _, err := FailureResult(input, "failure", "", authoring.FailureUserActionRequired, "native failure"); err == nil {
		t.Fatal("failure without its original native proof was accepted")
	}
	for _, class := range authoring.FailureClasses() {
		event, err := FailureResult(input, "failure", "native-proof", class, "original native reason")
		if err != nil || event.Result.FailureClass != class || event.Result.InterruptionReason != "original native reason" {
			t.Fatal("failure changed its original native class or reason", class, event, err)
		}
	}
	if _, err := FailureResult(input, "failure", "native-proof", "invalid-class", "native failure"); err == nil {
		t.Fatal("invalid native failure class was accepted")
	}
}
