package app

import (
	"encoding/json"
	"strings"
	"testing"

	"formal-gates/internal/engine/definition"
	"formal-gates/internal/engine/worker"
	"formal-gates/internal/engine/workflow"
)

func TestQACommandRetryKeepsUnavailableToolEvidence(t *testing.T) {
	t.Parallel()
	d := newValidationDriver(t, "blackbox")
	_, design := d.action(definition.HandlerQADesign)
	manifest := simpleManifest(design)
	manifest.Cases[0].Operations = nil
	d.reviewReadyWithManifest(manifest)
	compareQACase(t, d, "invalid", 2, "rejected invalid input")
	action, issued := d.action(definition.HandlerQAExecution)
	d.receipt(action)
	operation, err := fixtureExecution(t, d.f, action)
	if err != nil {
		t.Fatal(err)
	}
	input, err := d.f.dependencies.ExecutionContext(operation.Directory)
	if err != nil || len(input.Validation.CommandCases) != 1 {
		t.Fatal("missing the issued command duty", err)
	}
	command := []byte(`{"commands":[{"case":1,"operations":[{"kind":"ARGV","argv":["formal-gates-unavailable-qa-command"]}]}]}`)
	_, missing := d.f.checkSubmission(driverState(t, d), operation.Ref, input, command, nil)
	if missing == nil || !strings.Contains(missing.Error(), "is unavailable on PATH") {
		t.Fatal("missing executable did not produce its original feedback", missing)
	}
	report := interruptionReport{InterruptionReason: missing.Error(), BlockingFact: "TOOL_UNAVAILABLE"}
	answer, err := json.Marshal(report)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := worker.DecodeSubmission(input, answer, nil, nil); err != nil {
		t.Fatal(err)
	}
	event, err := worker.DecodeResultWithFacts(input, d.eventID(), answer, definition.Digest(answer), nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	event.Result.Execution = operation.Ref
	if acceptance := d.submit(event); acceptance.Status != "STAGED" {
		t.Fatal("the unavailable tool report did not await the original termination", acceptance)
	}
	d.reopen()
	d.submit(fixtureExecutionFact(t, d.f, operation, workflow.ExecutionEnded, workflow.ExecutionCompleted, string(d.eventID())))
	d.reopen()
	d.drive()
	sendBackStoppedWork(d)
	result := driverState(t, d).RejectedResults[action].Payload
	if result.FailureClass != definition.FailureAgentRecoverable || result.BlockingFact != report.BlockingFact || result.InterruptionReason != missing.Error() {
		t.Fatal("the unavailable tool lost its original evidence", result)
	}
	retry, next := d.action(definition.HandlerQAExecution)
	if retry == action || next.Binding != issued.Binding || next.Interruption == nil || next.Interruption.InterruptionReason != missing.Error() {
		t.Fatal("the original command duty did not receive the missing tool feedback", next.Interruption)
	}
}
