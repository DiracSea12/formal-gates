package cli

import (
	"bytes"
	"slices"
	"strings"
	"testing"

	"formal-gates/internal/engine/workflow"
)

func TestCodexCapacityRefusalDefersOriginalDelivery(t *testing.T) {
	const reason = "collab spawn failed: agent thread limit reached"
	f, root, streams := codexConsumer(t)
	first, err := consumeWorkflow(streams, f, root, "native-consumer")
	if err != nil {
		t.Fatal(err)
	}
	start := originalOperation(t, first.Operations, workflow.ExecutionStart)
	fact := workflow.ExecutionObservation{
		Ref: start.Ref, RequestDigest: start.RequestDigest, Operation: workflow.ExecutionStart, Reason: reason,
		Source: string(mustJSON(t, map[string]any{"operation": "start", "error": reason, "startDelivery": start.StartDelivery})),
	}
	deferred := nativeConsumerObserve(t, streams, root, start, fact)
	_, saved, err := nativeConsumerState(t, f).Execution(start.Ref)
	if err != nil || saved.Observed == nil || saved.Observed.Kind != workflow.ExecutionStartDeferred {
		t.Fatalf("original capacity refusal did not defer its launch: %+v, %v", saved.Observed, err)
	}
	if len(deferred.Operations) != 0 {
		t.Fatal("the original capacity refusal caused an immediate retry", deferred.Operations)
	}
	continuation := deferred.NativeContinuation
	if continuation == nil || continuation.Wait == nil || len(continuation.Wait.Executions) != 1 ||
		continuation.Wait.Executions[0] != start.Ref || continuation.Wait.StartDelayMillis <= 0 {
		t.Fatal("a parent with only deferred launches did not keep its original duty", continuation)
	}

	// A later consumer reconnects after capacity becomes available.
	next, err := consumeWorkflow(streams, f, root, "native-consumer")
	if err != nil {
		t.Fatal(err)
	}
	retry := originalOperation(t, next.Operations, workflow.ExecutionStart)
	if retry.Ref != start.Ref || retry.Material != start.Material || retry.StartDelivery <= start.StartDelivery ||
		retry.RequestDigest != start.RequestDigest || !bytes.Equal(retry.Request, start.Request) {
		t.Fatal("deferred start lost its original execution, material or signed input")
	}
	attempt, _, err := nativeConsumerState(t, f).Execution(start.Ref)
	if err != nil || len(attempt.Executions) != 1 || attempt.BusinessFailures != 0 {
		t.Fatal("verified capacity refusal spent a business attempt", err)
	}
	child := nativeConsumerSource(t, retry, "22222222-2222-4222-8222-222222222222", "child-turn")
	nativeConsumerObserve(t, streams, root, retry, nativeConsumerFact(t, retry, child, workflow.ExecutionRunning, ""))
	original := fact
	original.Kind = workflow.ExecutionStartUncertain
	event, err := f.ExecutionObservation(start.Ref, original, *streams.nativeCall)
	if err != nil || event.Execution.StartDelivery != start.StartDelivery || deferred.Acceptance != "ACCEPTED" ||
		string(event.ID) != saved.Observed.EventID {
		t.Fatal("a late original refusal did not retain its delivery", err)
	}
	original.Source = string(mustJSON(t, map[string]any{"operation": "start", "error": reason, "startDelivery": retry.StartDelivery}))
	if _, err := f.ExecutionObservation(retry.Ref, original, *streams.nativeCall); err == nil {
		t.Fatal("a capacity report could replace the registered child")
	}
}

func TestCodexCapacityRefusalRequiresOriginalProgramAndDelivery(t *testing.T) {
	const reason = "collab spawn failed: agent thread limit reached"
	for _, test := range []struct {
		name        string
		canonical   bool
		errorText   string
		delivery    int
		wantInvalid bool
	}{
		{name: "another cell", errorText: reason, delivery: 0},
		{name: "unknown start", canonical: true, errorText: "connection lost during start", delivery: 0},
		{name: "similar native error", canonical: true, errorText: reason + " elsewhere", delivery: 0},
		{name: "missing delivery", canonical: true, errorText: reason, delivery: -1},
		{name: "unissued delivery", canonical: true, errorText: reason, delivery: 1, wantInvalid: true},
	} {
		t.Run(test.name, func(t *testing.T) {
			f, root, streams := codexConsumer(t)
			first, err := consumeWorkflow(streams, f, root, "native-consumer")
			if err != nil {
				t.Fatal(err)
			}
			start := originalOperation(t, first.Operations, workflow.ExecutionStart)
			input := map[string]any{"operation": "start", "error": test.errorText}
			if test.delivery >= 0 {
				input["startDelivery"] = start.StartDelivery + uint64(test.delivery)
			}
			fact := workflow.ExecutionObservation{Kind: workflow.ExecutionStartUncertain,
				Ref: start.Ref, RequestDigest: start.RequestDigest, Operation: workflow.ExecutionStart,
				Reason: test.errorText, Source: string(mustJSON(t, input))}
			if test.wantInvalid {
				if _, err := f.ExecutionObservation(start.Ref, fact, *streams.nativeCall); err == nil || !strings.Contains(err.Error(), "original uncreated launch") {
					t.Fatal("an unissued delivery was accepted", err)
				}
				return
			}
			if !test.canonical {
				call := writeCodexControllerCell(t, f, streams.nativeCall.Session, "ordinary-callback", "text('ordinary tool call')")
				streams.nativeCall = &call
			}
			view := nativeConsumerObserve(t, streams, root, start, fact)
			attempt, saved, err := nativeConsumerState(t, f).Execution(start.Ref)
			if err != nil || saved.Observed == nil || saved.Observed.Kind != workflow.ExecutionStartUncertain ||
				attempt.BusinessFailures != 0 || slices.ContainsFunc(view.Operations, func(op workflowHostOperation) bool {
				return op.Kind != workflow.ExecutionObserve || op.Ref != start.Ref
			}) {
				t.Fatal("unknown start acquired authority to launch again", err)
			}
		})
	}
}
