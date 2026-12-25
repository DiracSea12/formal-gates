package app

import (
	"encoding/json"
	"fmt"
	"reflect"
	"testing"

	"formal-gates/internal/engine/definition"
	"formal-gates/internal/engine/persistence"
	"formal-gates/internal/engine/qa"
	"formal-gates/internal/engine/testkit"
	"formal-gates/internal/engine/workflow"
)

// attemptLimit is the business attempt limit every agent duty gets.
const attemptLimit = definition.BusinessAttemptLimit

func candidateAtStage(t *testing.T, stage string) (*validationDriver, workflow.HostActionIntent) {
	t.Helper()
	d := newValidationDriver(t, "whitebox", "quality")
	dev, di := d.action("engine.development.batch.v6")
	d.business(dev, workflow.ValidationResult{Binding: di.Binding, Status: "PASS", Development: &workflow.DevelopmentEvidence{Completion: commandCompletion(), Paths: []string{"app.go"}, Summary: "input validation"}})
	if stage != "DEVELOPMENT" {
		d.materialize()
	}
	if stage != "DEVELOPMENT" && stage != "AUTHORING" {
		d.materialize()
		id, in := d.action("engine.qa.design.v6")
		m := in.Manifest
		m.Cases = []qa.AcceptanceCase{{CaseID: "normal", Scenario: "SUCCESS", TestRef: "app_test.go::TestNormal", Oracle: "valid accepted"}, {CaseID: "invalid", Scenario: "FAILURE", TestRef: "app_test.go::TestInvalid", Oracle: "invalid rejected"}}
		for _, c := range m.Cases {
			m.Edges = append(m.Edges, qa.CoverageEdge{SourceID: "REQ-001", PointID: "AC-001", CaseID: c.CaseID})
		}
		d.business(id, workflow.ValidationResult{Binding: in.Binding, Status: "PASS", Manifest: &m, Development: &workflow.DevelopmentEvidence{Paths: []string{"app_test.go"}}})
		if stage == "REVIEW_READY" {
			d.materialize()
			id, in = d.action("engine.qa.review.rationale.v2")
			r := approvedReview(in.Manifest)
			d.business(id, workflow.ValidationResult{Binding: in.Binding, Status: "PASS", Review: &r})
		}
	}
	d.drive()
	return d, onlyCandidate(t, d, stage)
}
func assertCandidateStep(t *testing.T, d *validationDriver, intent workflow.HostActionIntent) {
	t.Helper()
	for _, step := range d.f.definition.Steps {
		if payload, ok := step.Payload.(definition.CompiledHostActionStep); ok && payload.Operation == intent.Adapter.Operation {
			if intent.Step != step.Header.ID {
				t.Fatalf("candidate intent lost compiled step: got %q want %q", intent.Step, step.Header.ID)
			}
			return
		}
	}
	t.Fatal("candidate operation has no compiled step")
}

func onlyCandidate(t *testing.T, d *validationDriver, stage string) workflow.HostActionIntent {
	t.Helper()
	if len(d.run.AdapterIntents) != 1 {
		t.Fatalf("one executable candidate required: %+v", d.run.AdapterIntents)
	}
	for _, intent := range d.run.AdapterIntents {
		if intent.Adapter == nil || intent.Adapter.Operation != "op.candidate" || intent.Adapter.Params["stage"] != stage {
			t.Fatalf("wrong typed candidate: %+v", intent)
		}
		assertCandidateStep(t, d, intent)
		return intent
	}
	panic("unreachable")
}
func candidateFailure(t *testing.T, d *validationDriver, intent workflow.HostActionIntent, class definition.FailureClass) workflow.Event {
	t.Helper()
	e, err := workflow.NewAdapterHostActionReceiptEvent(d.eventID(), intent.ActionID, "op.candidate", d.host(), intent.Correlation, intent.PayloadDigest, workflow.HostActionStatusFailed, class, "connection reset", map[string]any{})
	if err != nil {
		t.Fatal(err)
	}
	d.submit(e)
	return e
}
func candidateCompletion(t *testing.T, d *validationDriver, intent workflow.HostActionIntent) workflow.Event {
	t.Helper()
	data, _ := json.Marshal(intent.Adapter.Params)
	var p workflow.CandidateParameters
	if err := json.Unmarshal(data, &p); err != nil {
		t.Fatal(err)
	}
	return d.candidateReceipt(intent.ActionID, intent, p)
}
func holdRequirement(t *testing.T, d *validationDriver) workflow.Event {
	t.Helper()
	e := testkit.RequestEvent(d.eventID(), workflow.ControlRequestRequirementChange, workflow.AskOption{ID: "abort", Label: "Keep requirement"})
	d.submit(e)
	return e
}

// restoreRequirementAsk prepares a persisted multiple-Ask recovery fixture.
func restoreRequirementAsk(t *testing.T, d *validationDriver, source workflow.Event) workflow.Event {
	t.Helper()
	snapshot, err := d.f.engine.Load()
	if err != nil {
		t.Fatal(err)
	}
	ask, ok := snapshot.State.PendingAsks[string(source.ID)]
	if !ok || ask.Control != workflow.ControlRequestRequirementChange || ask.Resolved {
		t.Fatal("recovery fixture requires an unbound pending requirement Ask")
	}
	for _, pending := range snapshot.State.PendingAsks {
		if !pending.Resolved && pending.Validation != nil {
			t.Fatal("recovery fixture has a validation Ask requiring revision rebinding")
		}
	}
	event := testkit.RequestEvent(d.eventID(), ask.Control, ask.Options...)
	ask.RequestID = string(event.ID)
	snapshot.State.PendingAsks[ask.RequestID] = ask
	digest, err := event.Digest()
	if err != nil {
		t.Fatal(err)
	}
	revision := snapshot.Revision + 1
	token, err := (workflow.Snapshot{Revision: revision, State: snapshot.State}).Freshness(workflow.RequestID(event.ID))
	if err != nil {
		t.Fatal(err)
	}
	snapshot.State.Events[string(event.ID)] = workflow.EventRecord{Digest: digest, Acceptance: workflow.Acceptance{
		EventID: string(event.ID), Kind: string(event.Kind), Status: "ACCEPTED", Revision: revision,
		RequestID: string(event.ID), FreshnessToken: token,
	}}
	fingerprint, err := (workflow.Facts{}).Digest()
	if err != nil {
		t.Fatal(err)
	}
	if _, err := d.f.store.Save(persistence.Transaction{ExpectedRevision: snapshot.Revision, ExpectedFingerprint: fingerprint, CollectFingerprint: (workflow.Facts{}).Digest, Content: snapshot.State}); err != nil {
		t.Fatal(err)
	}
	d.reopen()
	restored, err := d.f.engine.Load()
	if err != nil {
		t.Fatal(err)
	}
	if restored.Revision != revision || !reflect.DeepEqual(restored.State, snapshot.State) {
		t.Fatal("recovery fixture did not preserve its complete persisted state")
	}
	return event
}

func releaseRequirement(t *testing.T, d *validationDriver, request workflow.Event) {
	t.Helper()
	ask := d.run.PendingRequirementAsk
	if ask == nil || ask.RequestID != string(request.ID) {
		t.Fatal("missing held requirement")
	}
	d.submit(workflow.Event{Kind: workflow.KindDecide, Decide: &workflow.DecidePayload{Request: workflow.RequestID(request.ID), Token: ask.Token, Choice: "abort"}})
}

func TestCandidateFailureRoutesKeepTheirOriginalEffect(t *testing.T) {
	if testkit.RunNativePackageTest(t) {
		return
	}
	for _, stage := range []string{"DEVELOPMENT", "AUTHORING", "QA_ARTIFACT", "REVIEW_READY"} {
		for _, class := range []definition.FailureClass{definition.FailureBlockedBug, definition.FailureInvariantViolation, definition.FailureBusinessReject, definition.FailureUserActionRequired, definition.FailureSideEffectUnknown} {
			for _, held := range []bool{false, true} {
				t.Run(fmt.Sprintf("%s/%s/held=%t", stage, class, held), func(t *testing.T) {
					d, intent := candidateAtStage(t, stage)
					var request workflow.Event
					if held {
						request = holdRequirement(t, d)
					}
					ev := candidateFailure(t, d, intent, class)
					if held {
						releaseRequirement(t, d, request)
					}
					d.reopen()
					d.drive()
					if len(d.run.AdapterIntents) != 0 {
						t.Fatal("failed or unknown effect was executable again")
					}
					snap, err := d.f.engine.Load()
					if err != nil {
						t.Fatal(err)
					}
					if !reflect.DeepEqual(snap.State.PendingHostActions[intent.ActionID], intent) || len(snap.State.HostActionFailures[intent.ActionID]) != 1 {
						t.Fatal("original intent or wire failure lost")
					}
					raw := snap.State.HostActionFailures[intent.ActionID][0]
					if raw.Correlation != intent.Correlation || raw.Step != intent.Step || raw.PayloadDigest != intent.PayloadDigest || raw.FailureClass != class {
						t.Fatal("raw failure changed")
					}
					accepted := d.submit(ev)
					before := d.run.Revision
					d.reopen()
					d.drive()
					if d.run.Revision != before {
						t.Fatal("failed effect recovery changed state repeatedly")
					}
					// Receipt transport identity cannot replace the original failed obligation.
					beforeSnapshot, err := d.f.engine.Load()
					if err != nil {
						t.Fatal(err)
					}
					conflicting := ev
					payload := *ev.HostAction
					payload.Correlation = "different-transport"
					conflicting.HostAction = &payload
					conflicting.ID = d.eventID()
					if _, _, err := d.f.Submit(conflicting); err == nil {
						t.Fatal("receipt correlation bypassed existing failed obligation")
					}
					afterSnapshot, err := d.f.engine.Load()
					if err != nil {
						t.Fatal(err)
					}
					if !reflect.DeepEqual(beforeSnapshot, afterSnapshot) {
						t.Fatal("rejected receipt correlation changed original state or revision")
					}
					if replay := d.submit(ev); !reflect.DeepEqual(accepted, replay) {
						t.Fatal("original failure replay changed acceptance")
					}
					replayed, err := d.f.engine.Load()
					if err != nil || !reflect.DeepEqual(afterSnapshot, replayed) {
						t.Fatalf("original failure replay changed durable state: %v", err)
					}

				})
			}
		}
	}
}

func TestCandidateTransientAttemptsRequireOneBoundExtra(t *testing.T) {
	t.Parallel()
	for _, stage := range []string{"DEVELOPMENT", "AUTHORING", "QA_ARTIFACT", "REVIEW_READY"} {
		t.Run(stage, func(t *testing.T) {
			d, intent := candidateAtStage(t, stage)
			original := intent
			first := candidateFailure(t, d, intent, definition.FailureTransientEngine)
			second := onlyCandidate(t, d, stage)
			if second.ActionID == intent.ActionID || second.Correlation != intent.Correlation {
				t.Fatal("retry lost its logical responsibility")
			}
			d.submit(first)
			if onlyCandidate(t, d, stage).ActionID != second.ActionID {
				t.Fatal("duplicate failure repeated execution")
			}
			before := driverState(t, d)
			for i := 0; i < 3; i++ {
				d.drive()
				d.reopen()
				if onlyCandidate(t, d, stage).ActionID != second.ActionID {
					t.Fatal("unfailed retry was signed again by drive or recovery")
				}
			}
			after := driverState(t, d)
			if !reflect.DeepEqual(before.PendingHostActions, after.PendingHostActions) || !reflect.DeepEqual(before.HostActionFailures, after.HostActionFailures) {
				t.Fatal("observation consumed or reset the finite native allowance")
			}
			candidateFailure(t, d, second, definition.FailureTransientEngine)
			d.reopen()
			d.drive()
			if len(d.run.AdapterIntents) != 0 {
				t.Fatal("exhaustion repeated candidate")
			}
			ask := d.validationAsk("RETRY")
			decideValidation(d, ask, "approve")
			third := onlyCandidate(t, d, stage)
			if third.Correlation != original.Correlation || third.ActionID == second.ActionID {
				t.Fatal("extra attempt changed obligation")
			}
			candidateFailure(t, d, third, definition.FailureTransientEngine)
			d.reopen()
			d.drive()
			ask = d.validationAsk("RETRY")
			for _, o := range ask.Options {
				if o.ID == "approve" {
					t.Fatal("candidate received a second extra attempt")
				}
			}
			if len(d.run.AdapterIntents) != 0 {
				t.Fatal("third failure silently retried")
			}
			snap, err := d.f.engine.Load()
			if err != nil {
				t.Fatal(err)
			}
			count := 0
			for _, records := range snap.State.HostActionFailures {
				for _, r := range records {
					if r.Correlation == original.Correlation {
						count++
					}
				}
			}
			if count != 3 {
				t.Fatalf("wire failures=%d, want three", count)
			}
		})
	}
}

func TestCandidateUnknownCompletionUsesTypedEvidence(t *testing.T) {
	t.Parallel()
	for _, stage := range []string{"DEVELOPMENT", "AUTHORING", "QA_ARTIFACT", "REVIEW_READY"} {
		for _, held := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/held=%t", stage, held), func(t *testing.T) {
				d, intent := candidateAtStage(t, stage)
				unknown, err := workflow.NewAdapterHostActionReceiptEvent(d.eventID(), intent.ActionID, "op.candidate", d.host(), intent.Correlation, intent.PayloadDigest, workflow.HostActionStatusUnknown, "", "", map[string]any{})
				if err != nil {
					t.Fatal(err)
				}
				d.submit(unknown)
				if len(d.run.AdapterIntents) != 0 {
					t.Fatal("unknown effect exposed for reexecution")
				}
				good := candidateCompletion(t, d, intent)
				bad := good
				payload := *good.HostAction
				values := map[string]any{}
				for k, v := range payload.AdapterEvidence.Values {
					values[k] = v
				}
				values["parametersDigest"] = "wrong"
				payload.AdapterEvidence = &workflow.AdapterEvidence{Values: values}
				bad.HostAction = &payload
				bad.ID = d.eventID()
				before, _ := d.f.engine.Load()
				if _, _, err := d.f.Submit(bad); err == nil {
					t.Fatal("unknown completion admitted wrong intent proof")
				}
				after, _ := d.f.engine.Load()
				if !reflect.DeepEqual(before.State, after.State) {
					t.Fatal("invalid completion changed state")
				}
				var request workflow.Event
				if held {
					request = holdRequirement(t, d)
				}
				d.submit(good)
				if held {
					releaseRequirement(t, d, request)
				}
				d.reopen()
				d.drive()
				snap, err := d.f.engine.Load()
				if err != nil {
					t.Fatal(err)
				}
				if _, pending := snap.State.PendingHostActions[intent.ActionID]; pending {
					t.Fatal("typed observed effect did not settle")
				}
				fact := snap.State.ReconciledEffects[intent.ActionID]
				if fact.UnknownReceipt == nil || fact.UnknownReceipt.Status != workflow.HostActionStatusUnknown || fact.UnknownReceipt.PayloadDigest != intent.PayloadDigest {
					t.Fatal("original unknown receipt not preserved")
				}
				raw := snap.State.HostActionReceipts[intent.ActionID]
				if raw.Step != intent.Step {
					t.Fatal("reconciled candidate receipt lost original step")
				}
				if raw.AdapterEvidence.Values["identity"] != good.HostAction.AdapterEvidence.Values["identity"] {
					t.Fatal("typed completed content not retained")
				}
				d.submit(good)
				d.submit(unknown)
				revision := d.run.Revision
				d.reopen()
				d.drive()
				if d.run.Revision != revision {
					t.Fatal("completion replay repeated side effects")
				}
				conflicting := candidateCompletion(t, d, intent)
				conflicting.ID = d.eventID()
				conflicting.HostAction.AdapterEvidence.Values["identity"] = "different-completion"
				if _, _, err := d.f.Submit(conflicting); err == nil {
					t.Fatal("conflicting completed fact accepted")
				}
			})
		}
	}
}

func TestNativeStartFailurePreservesOriginalTaskAllowance(t *testing.T) {
	t.Parallel()
	for _, held := range []bool{false, true} {
		for _, firstWorker := range []bool{false, true} {
			t.Run(fmt.Sprintf("held=%t/worker-first=%t", held, firstWorker), func(t *testing.T) {
				d := newValidationDriver(t, "blackbox", "quality")
				id, input := d.action("engine.development.batch.v6")
				key := input.Binding.Task
				if firstWorker {
					d.receipt(id)
					d.submit(workflow.Event{Kind: workflow.KindWorkerResult, Result: &workflow.WorkerResultPayload{ActionID: id, Provider: d.host(), Outcome: workflow.OutcomeRuntimeError, FailureClass: definition.FailureTransientEngine, PayloadDigest: "worker-environment-unavailable", InterruptionReason: "worker environment unavailable"}})
					id, input = d.action("engine.development.batch.v6")
					if input.Binding.Task != key {
						t.Fatal("worker retry replaced original task")
					}
				}
				operation, err := fixtureExecution(t, d.f, id)
				if err != nil {
					t.Fatal(err)
				}
				original, _, err := driverState(t, d).Execution(operation.Ref)
				if err != nil {
					t.Fatal(err)
				}
				fact := executionStarted(t, operation)
				fact.Kind, fact.Reference, fact.Reason = workflow.ExecutionStartFailed, workflow.NativeHandle{}, "original native creation was rejected before a worker existed"
				fact.EventID = string(d.eventID())
				event := executionEvent(t, fact)
				var request workflow.Event
				if held {
					request = holdRequirement(t, d)
				}
				d.submit(event)
				if held {
					releaseRequirement(t, d, request)
				}
				before := driverState(t, d)
				for range attemptLimit + 1 {
					d.submit(event)
					d.reopen()
					d.drive()
					state := driverState(t, d)
					current, execution, err := state.Execution(operation.Ref)
					if err != nil || current.ID != original.ID || current.BusinessFailures != original.BusinessFailures || current.MaxAttempts != original.MaxAttempts || current.Ended || len(current.Executions) != 1 || execution.Observed.Kind != workflow.ExecutionStartFailed || execution.Observed.Reason != fact.Reason || execution.Reference.Provider != "" {
						t.Fatal("creation failure changed original duty, allowance or native evidence", current, execution, err)
					}
					repeated, err := fixtureExecution(t, d.f, id)
					if err != nil || repeated.Ref != operation.Ref || repeated.Kind != workflow.ExecutionObserve {
						t.Fatal("reentry repeated failed native creation", repeated, err)
					}
					if !reflect.DeepEqual(before, state) {
						t.Fatal("replayed failed Start changed durable state")
					}
					for _, ask := range d.run.PendingAsks {
						if ask.Control == workflow.ControlRecovery || ask.Validation != nil && ask.Validation.Kind == workflow.KindDispatchBudgetDisposition {
							t.Fatal("creation failure fabricated a business retry or recovery decision", ask)
						}
					}
				}
				wantRejected := 0
				if firstWorker {
					wantRejected = 1
				}
				if len(driverState(t, d).RejectedResults) != wantRejected {
					t.Fatal("native creation failure fabricated a model result")
				}
			})
		}
	}
}

// A completed candidate changes readiness in the same transaction; pure
// observation receipts are covered independently by the protocol tests.
func TestCandidateCompletionRefillsReadyWork(t *testing.T) {
	t.Parallel()
	for _, stage := range []string{"DEVELOPMENT", "AUTHORING", "QA_ARTIFACT", "REVIEW_READY"} {
		for _, held := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/held=%t", stage, held), func(t *testing.T) {
				d, intent := candidateAtStage(t, stage)
				var request workflow.Event
				if held {
					request = holdRequirement(t, d)
				}
				event := candidateCompletion(t, d, intent)
				accepted := d.submit(event)
				if held {
					snap, err := d.f.engine.Load()
					if err != nil {
						t.Fatal(err)
					}
					if len(snap.State.HeldHostSettles) != 1 || len(accepted.Refill) != 0 {
						t.Fatal("held completion advanced business")
					}
					d.reopen()
					releaseRequirement(t, d, request)
				}
				d.reopen()
				snap, err := d.f.engine.Load()
				if err != nil {
					t.Fatal(err)
				}
				if _, ok := snap.State.PendingHostActions[intent.ActionID]; ok || len(snap.State.HeldHostSettles) != 0 {
					t.Fatal("completed intent was not settled")
				}
				if raw := snap.State.HostActionReceipts[intent.ActionID]; raw.Step != intent.Step || raw.PayloadDigest != intent.PayloadDigest || raw.AdapterEvidence.Values["identity"] != event.HostAction.AdapterEvidence.Values["identity"] {
					t.Fatal("completion evidence changed")
				}
				expected := map[string]string{"AUTHORING": "engine.qa.design.v6", "QA_ARTIFACT": "engine.qa.review.rationale.v2", "REVIEW_READY": "engine.qa.execution.v4"}[stage]
				if stage == "DEVELOPMENT" {
					d.drive()
					onlyCandidate(t, d, "AUTHORING")
				} else {
					// These workers run in workspaces of their own.
					separate := stage != "AUTHORING"
					if separate {
						if len(accepted.Refill) != 0 || len(snap.State.PendingActions()) != 0 || d.run.Next.Kind != workflow.KindHostAction {
							t.Fatal("the candidate dispatched workers before their workspaces were ready")
						}
					}
					id, in := d.action(expected)
					issued := snap
					if separate {
						issued, err = d.f.engine.Load()
						if err != nil {
							t.Fatal(err)
						}
					}
					if issued.State.DispatchBindings[id] != in.Binding {
						t.Fatal("refill did not preserve signed input")
					}
					if !held && !separate && len(accepted.Refill) == 0 {
						t.Fatal("Submit omitted actual issued work")
					}
					if stage == "REVIEW_READY" {
						d.gateAction("quality")
						if len(d.run.ValidationInputs) != 2 {
							t.Fatal("QA and gate were not filled in parallel")
						}
					}
				}
				d.drive()
				before := d.run.Revision
				d.submit(event)
				d.reopen()
				d.drive()
				if d.run.Revision != before {
					t.Fatal("duplicate completion or recovery repeated work")
				}
			})
		}
	}
}

func TestInterruptedExecutionPreservesBusinessAllowanceAfterSuccess(t *testing.T) {
	t.Parallel()
	d := newValidationDriver(t, "blackbox", "quality")
	id, input := d.action("engine.development.batch.v6")
	d.receipt(id)
	original, err := fixtureExecution(t, d.f, id)
	if err != nil {
		t.Fatal(err)
	}
	allowance := driverState(t, d).Guard.UsedRetries
	replacement := replaceFixtureExecution(t, d, id)
	if replacement.Ref.AttemptID != original.Ref.AttemptID || replacement.Ref.ExecutionID == original.Ref.ExecutionID || driverState(t, d).Guard.UsedRetries != allowance {
		t.Fatal("physical replacement changed the business retry account")
	}
	d.business(id, workflow.ValidationResult{Binding: input.Binding, Status: "PASS", Development: batchEvidence(input)})
	d.drive()
	d.reopen()
	d.drive()
	state := driverState(t, d)
	attempt, _, err := state.Execution(original.Ref)
	if err != nil || !attempt.Ended || attempt.BusinessFailures != 0 || state.Guard.UsedRetries != allowance || state.ActiveAttempts()[input.Binding.Task].ID != "" {
		t.Fatal("successful replacement changed original attempt accounting", attempt, err)
	}
}
