package workflow

import (
	"bytes"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"testing"

	"formal-gates/internal/engine/persistence"
)

func abortExecution(t *testing.T, e *fixtureEngine, operation ExecutionOperation) HostActionIntent {
	t.Helper()
	request := requestEvent("abort-original", ControlAbort, AskOption{ID: "abort", Label: "Abort original work"})
	if _, err := e.Submit(request, userConfirmation()); err != nil {
		t.Fatal(err)
	}
	token, err := e.Freshness(RequestID(request.ID))
	if err != nil {
		t.Fatal(err)
	}
	decision, err := NewDecideEvent("abort-confirmed", RequestID(request.ID), token, "abort")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := e.Submit(decision, userConfirmation()); err != nil {
		t.Fatal(err)
	}
	for _, intent := range e.LoadMustSucceed(t).State.PendingHostActions {
		if intent.Terminate != nil && intent.Terminate.Execution == operation.Ref {
			return intent
		}
	}
	return HostActionIntent{}
}

func TestStopDeliveryRetainsOriginalAuthorityAcrossReopen(t *testing.T) {
	e, directory, action, material := executionEngine(t)
	operation := claimExecution(t, e, action, directory, material)
	started := *submitExecution(t, e, operation, ExecutionStarted, "").Execution
	intent := abortExecution(t, e, operation)
	operation.Kind, operation.ControlRequestID, operation.Reference = ExecutionStop, intent.ActionID, started.Reference
	operation.Reason = intent.Terminate.Reason
	first, err := e.ClaimExecutionStop(operation)
	if err != nil || first == 0 {
		t.Fatal("original stop could not be claimed", first, err)
	}
	store, err := persistence.NewStore(directory, persistence.Config{PackageDigest: "sha256:execution-package"})
	if err != nil {
		t.Fatal(err)
	}
	e, err = newFixtureEngine(store, e.cfg)
	if err != nil {
		t.Fatal(err)
	}
	if duplicate, err := e.ClaimExecutionStop(operation); err != nil || duplicate != 0 {
		t.Fatal("stop without reply was redelivered after reopen", duplicate, err)
	}
	submit := func(fact ExecutionObservation) error {
		t.Helper()
		event, err := NewExecutionObservationEvent(fact)
		if err != nil {
			t.Fatal(err)
		}
		_, err = e.Submit(event, fixtureObservation{})
		return err
	}
	undelivered := started
	undelivered.Kind, undelivered.Operation, undelivered.ControlRequestID = ExecutionOperationError, ExecutionStop, intent.ActionID
	undelivered.EventID, undelivered.Source, undelivered.Reason = "transport-unwritten", "original pre-write error", "original pre-write failure"
	undelivered.StopDelivery, undelivered.StopNotSent = first, true
	if err := submit(undelivered); err != nil {
		t.Fatal(err)
	}
	again, err := e.ClaimExecutionStop(operation)
	if err != nil || again <= first {
		t.Fatal("definitely undelivered stop did not reopen", again, err)
	}
	late := undelivered
	late.StopNotSent, late.EventID, late.Source = false, "late-error", "delayed first error"
	if err := submit(late); err == nil {
		t.Fatal("first error overwrote the outstanding second stop")
	}
	accepted := started
	accepted.Kind, accepted.ControlRequestID, accepted.StopDelivery = ExecutionStopAccepted, intent.ActionID, first
	accepted.EventID, accepted.Source = "late-acceptance", "first interrupt result"
	if err := submit(accepted); err == nil {
		t.Fatal("first acknowledgement overwrote the outstanding second stop")
	}
	snapshot := e.LoadMustSucceed(t)
	if receipt := snapshot.State.HostActionReceipts[intent.ActionID]; receipt.StopDelivery != again || receipt.Status != HostActionStatusUnknown || receipt.Source != "" {
		t.Fatal("late facts changed the outstanding delivery", receipt)
	}
	accepted.StopDelivery, accepted.EventID, accepted.Source = again, "original-acceptance", "second interrupt result"
	if err := submit(accepted); err != nil {
		t.Fatal(err)
	}
	snapshot = e.LoadMustSucceed(t)
	attempt, execution, err := snapshot.State.Execution(operation.Ref)
	if err != nil || execution.Stopped() || snapshot.State.PendingHostActions[intent.ActionID].ActionID != intent.ActionID ||
		snapshot.State.HostActionReceipts[intent.ActionID].Status != HostActionStatusAccepted || attempt.BusinessFailures != 0 {
		t.Fatal("native acknowledgement changed writer lifetime or business budget", execution, err)
	}
	if duplicate, err := e.ClaimExecutionStop(operation); err != nil || duplicate != 0 {
		t.Fatal("accepted stop was redelivered", duplicate, err)
	}
	submitExecution(t, e, operation, ExecutionEnded, ExecutionInterrupted)
	snapshot = e.LoadMustSucceed(t)
	if snapshot.State.ReconciledEffects[intent.ActionID].Status != "FULFILLED" || snapshot.State.Phase != PhaseTerminal {
		t.Fatal("actual terminal did not fulfill the original stop")
	}
}

func TestUnstartedExecutionSettlesAbortInEitherOrder(t *testing.T) {
	for _, kind := range []ExecutionObservationKind{ExecutionStartFailed, ExecutionNotStarted} {
		for _, beforeControl := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/before-control=%t", kind, beforeControl), func(t *testing.T) {
				e, directory, action, material := executionEngine(t)
				operation := claimExecution(t, e, action, directory, material)
				fact := executionFact(operation.Ref, kind, "")
				fact.RequestDigest, fact.Reference = operation.RequestDigest, NativeHandle{Payload: json.RawMessage("null")}
				event, err := NewExecutionObservationEvent(fact)
				if err != nil {
					t.Fatal(err)
				}
				if beforeControl {
					if _, err := e.Submit(event, fixtureObservation{}); err != nil {
						t.Fatal(err)
					}
				}
				intent := abortExecution(t, e, operation)
				if (intent.ActionID == "") != beforeControl {
					t.Fatal("stop obligation differs from the known native lifetime", intent)
				}
				if _, err := e.Submit(event, fixtureObservation{}); err != nil {
					t.Fatal(err)
				}
				state := e.LoadMustSucceed(t).State
				attempt, execution, err := state.Execution(operation.Ref)
				if err != nil || state.Phase != PhaseTerminal || len(state.PendingHostActions) != 0 || !reflect.DeepEqual(execution.Observed, &fact) || execution.Termination() != nil || len(attempt.Executions) != 1 || attempt.BusinessFailures != 0 {
					t.Fatal("unstarted execution did not close cancellation with its original fact", execution, err)
				}
				if !beforeControl {
					effect := state.ReconciledEffects[intent.ActionID]
					if !reflect.DeepEqual(effect.Intent, &intent) || effect.ObservationDigest != digestOfCanonical(fact) {
						t.Fatal("cancellation lost its original stop intent or evidence", effect)
					}
				}
				original := stateBytesOf(t, directory)
				store, err := persistence.NewStore(directory, persistence.Config{PackageDigest: "sha256:execution-package"})
				if err != nil {
					t.Fatal(err)
				}
				e, err = newFixtureEngine(store, e.cfg)
				if err != nil {
					t.Fatal(err)
				}
				if _, err := e.Submit(event, fixtureObservation{}); err != nil {
					t.Fatal(err)
				}
				if _, _, err := e.Drive(fixtureObservation{}); err != nil {
					t.Fatal(err)
				}
				if !bytes.Equal(original, stateBytesOf(t, directory)) {
					t.Fatal("replayed native refusal changed settled cancellation")
				}
			})
		}
	}
}

func TestReopenedAbortUsesOriginalStopObservation(t *testing.T) {
	for _, kind := range []ExecutionObservationKind{ExecutionStartFailed, ExecutionNotStarted, ExecutionStartUncertain, ExecutionUnobservable, ExecutionRunning, ExecutionStopAccepted} {
		t.Run(string(kind), func(t *testing.T) {
			e, directory, action, material := executionEngine(t)
			operation := claimExecution(t, e, action, directory, material)
			if kind == ExecutionRunning || kind == ExecutionStopAccepted {
				submitExecution(t, e, operation, ExecutionStarted, "")
			}
			intent := abortExecution(t, e, operation)
			if intent.ActionID == "" {
				t.Fatal("control did not retain its exact original stop obligation")
			}
			fact := executionFact(operation.Ref, kind, "")
			fact.RequestDigest = operation.RequestDigest
			if kind != ExecutionRunning && kind != ExecutionStopAccepted {
				fact.Reference = NativeHandle{Payload: json.RawMessage("null")}
			}
			if kind == ExecutionStopAccepted {
				fact.ControlRequestID = intent.ActionID
			}
			stopped := kind == ExecutionStartFailed || kind == ExecutionNotStarted
			if stopped {
				// Keep the admitted native fact and original stop intent across reopen.
				input := fixtureObservation{Executions: []ExecutionObservation{fact}}
				local := e.observing(input)
				revision, pending, err := local.load()
				if err != nil {
					t.Fatal(err)
				}
				if _, err := local.admitObservedFacts(pending, revision+1); err != nil {
					t.Fatal(err)
				}
				body, err := canonicalJSON(pending)
				if err != nil {
					t.Fatal(err)
				}
				fingerprint, err := input.Fingerprint()
				if err != nil {
					t.Fatal(err)
				}
				if _, err := e.store.Save(persistence.Transaction{ExpectedRevision: revision, ExpectedFingerprint: fingerprint, CollectFingerprint: input.Fingerprint, Content: json.RawMessage(body)}); err != nil {
					t.Fatal(err)
				}
			} else {
				event, err := NewExecutionObservationEvent(fact)
				if err != nil {
					t.Fatal(err)
				}
				if _, err := e.Submit(event, fixtureObservation{}); err != nil {
					t.Fatal(err)
				}
			}
			store, err := persistence.NewStore(directory, persistence.Config{PackageDigest: "sha256:execution-package"})
			if err != nil {
				t.Fatal(err)
			}
			e, err = newFixtureEngine(store, e.cfg)
			if err != nil {
				t.Fatal(err)
			}
			before := e.LoadMustSucceed(t)
			_, revision, err := e.Drive(fixtureObservation{})
			if err != nil {
				t.Fatal(err)
			}
			after := e.LoadMustSucceed(t)
			attempt, execution, err := after.State.Execution(operation.Ref)
			if err != nil || attempt.BusinessFailures != 0 || len(attempt.Executions) != 1 || execution.Termination() != nil {
				t.Fatal("stop reconciliation invented an end or a retry", attempt, execution, err)
			}
			if !stopped {
				if revision != before.Revision || !reflect.DeepEqual(before, after) {
					t.Fatal("unproven stop changed the original responsibility", before, after)
				}
				return
			}
			effect := after.State.ReconciledEffects[intent.ActionID]
			if after.State.Phase != PhaseTerminal || len(after.State.PendingHostActions) != 0 || effect.Status != "FULFILLED" || !reflect.DeepEqual(effect.Intent, &intent) || effect.ObservationDigest != digestOfCanonical(fact) || !reflect.DeepEqual(execution.Observed, &fact) {
				t.Fatal("abort lost original intent or stopped source", effect, execution)
			}
			path := filepath.Join(directory, "state.json")
			original, err := os.ReadFile(path)
			if err != nil {
				t.Fatal(err)
			}
			for range 2 {
				_, replayRevision, err := e.Drive(fixtureObservation{})
				if err != nil || replayRevision != revision {
					t.Fatal("repeated drive changed original settlement", replayRevision, err)
				}
			}
			repeated, err := os.ReadFile(path)
			if err != nil || !bytes.Equal(original, repeated) {
				t.Fatal("replayed reconciliation rewrote durable evidence", err)
			}
		})
	}
}
