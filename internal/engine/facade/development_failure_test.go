package facade

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"formal-gates/internal/engine/authoring"
	"formal-gates/internal/engine/protocol"
	"formal-gates/internal/engine/worker"
)

func TestDevelopmentNativeFailureRetainsFrozenPredecessor(t *testing.T) {
	requireEndToEnd(t)
	for _, status := range []string{"CONTINUE", "PASS"} {
		t.Run(status, func(t *testing.T) {
			d := nativeMasterDriver(t)
			plan := commandPlan()
			check := nativeFixtureCommand("grep -q '^// ready$' app.go", "if (-not ([IO.File]::ReadAllLines('app.go') -ccontains '// ready')) { exit 1 }")
			plan.Batches[0].Checks = []protocol.DevelopmentCheck{
				{ID: "build", Purpose: protocol.CheckFullBuild, Command: check},
				{ID: "tests", Purpose: protocol.CheckFullTests, Command: check},
			}
			passPreDevelopmentReviews(t, d, plan)
			d.control(protocol.ControlConfirmTopology, "no-split", protocol.ReviewDecisionPayload{Topology: &protocol.TopologyDecision{Decision: "no-split", Note: "one command delivery"}})
			d.confirmRoute(routeDecisionForGates([]string{"quality"}))
			d.drive()
			action, input := d.action("engine.development.batch.v6")
			progress := &protocol.DevelopmentEvidence{Summary: "Read the declared command contract", RemainingWork: "Deliver its required behavior"}
			if status == "PASS" {
				if err := os.WriteFile(filepath.Join(input.Workspace.Path, "app.go"), []byte("package main\n// unfinished\n"), 0600); err != nil {
					t.Fatal(err)
				}
				progress = batchEvidence(input)
			}
			d.business(action, protocol.ValidationResult{Binding: input.Binding, Status: status, Development: progress})
			d.drive()
			before := driverState(t, d)
			prior := before.Results[action]
			material, err := readWorkerMaterial(d.run.WorkerMaterials[action])
			if err != nil || material.Input.Validation.Development.Result == nil || material.Input.Validation.Development.Result.Digest != prior.Digest {
				t.Fatal("continuation lost its frozen predecessor", err)
			}
			if status == "PASS" && (len(material.Input.Validation.Development.Checks) == 0 || material.Input.Validation.Development.Checks[0].ExitCode != 1) {
				t.Fatal("candidate continuation lacks a real failed approved check")
			}
			failure, err := worker.FailureResult(material.Input, d.eventID(), "completed-native-failure-proof", authoring.FailureUserActionRequired, "native invocation ended without a semantic result")
			if err != nil || failure.Result.SourceResult != prior.Digest {
				t.Fatal("native failure lost the originally issued predecessor", err)
			}
			for _, wrong := range []string{"", "another-predecessor"} {
				invalid := failure
				payload := *failure.Result
				invalid.ID, invalid.Result = d.eventID(), &payload
				invalid.Result.SourceResult = wrong
				saved, err := json.Marshal(driverState(t, d))
				if err != nil {
					t.Fatal(err)
				}
				if _, _, err := d.f.Submit(invalid); err == nil || !strings.Contains(err.Error(), "RECEIPT_CONFLICT") {
					t.Fatal("missing or wrong predecessor replaced the original result", err)
				}
				after, err := json.Marshal(driverState(t, d))
				if err != nil || !bytes.Equal(saved, after) {
					t.Fatal("rejected predecessor changed persisted business facts", err)
				}
			}
			d.reopen()
			accepted := d.submit(failure)
			if accepted.Status != "ACCEPTED" {
				t.Fatal("reopened original input did not admit its native failure", accepted)
			}
			after := driverState(t, d)
			if !reflect.DeepEqual(after.Results[action], prior) || !reflect.DeepEqual(after.SpawnReceipts[action], before.SpawnReceipts[action]) || !reflect.DeepEqual(after.PendingActions[action], before.PendingActions[action]) || !reflect.DeepEqual(after.Attempts[input.Binding.Task], before.Attempts[input.Binding.Task]) || len(after.RecoverableResults[action]) != 1 {
				t.Fatal("native failure replaced the prior result or original execution identity")
			}
			recorded := after.RecoverableResults[action][0]
			if recorded.SourceResult != prior.Digest || recorded.PayloadDigest != failure.Result.PayloadDigest || recorded.InterruptionReason != failure.Result.InterruptionReason {
				t.Fatal("recovery lost the original failure proof or predecessor", recorded)
			}
			recoveryCount, checkCount := len(after.RecoveryRecords), len(after.HostActionReceipts)
			failure.ID = d.eventID()
			if repeated := d.submit(failure); repeated.Status != "DUPLICATE" {
				t.Fatal("repeated native failure was not idempotent", repeated)
			}
			d.reopen()
			if repeated := d.submit(failure); repeated.Status != "DUPLICATE" {
				t.Fatal("reopened failure did not retain its original receipt", repeated)
			}
			replayed := driverState(t, d)
			if len(replayed.RecoveryRecords) != recoveryCount || len(replayed.HostActionReceipts) != checkCount || !reflect.DeepEqual(replayed.RecoverableResults[action], after.RecoverableResults[action]) || !reflect.DeepEqual(replayed.Results[action], prior) {
				t.Fatal("duplicate or reopen repeated recovery or an approved check")
			}
		})
	}
}
