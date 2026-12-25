package workflow

import (
	"bytes"
	"errors"
	"reflect"
	"testing"

	"formal-gates/internal/engine/persistence"
)

func TestPlanBindsAvailabilityObservationWithoutWritingState(t *testing.T) {
	e, directory, action, material := executionEngine(t)
	operation := claimExecution(t, e, action, directory, material)
	fact := executionFact(operation.Ref, ExecutionStartUncertain, "")
	fact.RequestDigest, fact.Reference = operation.RequestDigest, NativeHandle{}
	source := Facts{Facts: []Fact{{Source: SourceHost, Key: operation.Ref.ExecutionID, Value: digestOfCanonical(fact)}}}
	reads := 0
	input := fixtureObservation{Facts: source, Executions: []ExecutionObservation{fact}, Read: func() (Facts, error) { reads++; return source, nil }}
	before := e.LoadMustSucceed(t)
	raw := stateBytesOf(t, directory)
	expected, err := source.Digest()
	if err != nil {
		t.Fatal(err)
	}
	local := e.observing(input)
	for range 2 {
		plan, revision, err := local.Plan(input)
		if err != nil || revision != before.Revision || plan == nil || plan.ObservationDigest != expected {
			t.Fatal("plan lost its original source fingerprint", plan, revision, err)
		}
		if reads != 0 || e.observation != nil || !bytes.Equal(raw, stateBytesOf(t, directory)) {
			t.Fatal("read-only projection sampled again or changed state")
		}
	}
	if actual, err := input.Fingerprint(); err != nil || actual != expected || reads != 1 {
		t.Fatal("fingerprint did not reread original sources", actual, reads, err)
	}
}

func TestOperationObservationUsesOriginalTypedSamples(t *testing.T) {
	e, _, ref := executionState(t)
	sourceRef := CostSourceRef{Execution: ref, RunID: ref.RunID, ActionID: "action", Provider: "native"}
	fact := executionFact(ref, ExecutionStarted, "")
	usage := ResolvedCostSource{State: CostSourceReady, Usage: TokenUsage{OutputTokens: 3}}
	source := func() Facts {
		return Facts{Facts: []Fact{{Source: SourceHost, Key: ref.ExecutionID, Value: digestOfCanonical(fact)}, {Source: SourceHost, Key: "cost:" + ref.ExecutionID, Value: digestOfCanonical(usage)}}}
	}
	reads := 0
	input := fixtureObservation{Facts: source(), Executions: []ExecutionObservation{fact}, Costs: map[CostSourceRef]ResolvedCostSource{sourceRef: usage}, Read: func() (Facts, error) { reads++; return source(), nil }}
	local := e.observing(input)
	expected, err := input.Facts.Digest()
	if err != nil {
		t.Fatal(err)
	}
	usage.Usage.OutputTokens = 7
	fact.Kind, fact.Reason = ExecutionUnobservable, "original source became unavailable"
	if local.observation.Costs[sourceRef].Usage.OutputTokens != 3 || local.observation.Executions[0].Kind != ExecutionStarted || reads != 0 || e.observation != nil {
		t.Fatal("typed operation samples changed with their native source")
	}
	actual, err := input.Fingerprint()
	if err != nil || actual == expected || reads != 1 {
		t.Fatal("changed source was not rechecked", actual, err, reads)
	}
	if !reflect.DeepEqual(local.sourceFacts, input.Facts) {
		t.Fatal("fingerprint recheck rewrote original bindings")
	}
}

func TestCostObservationBeforeSaveRejectsChangeWithoutStateEffects(t *testing.T) {
	for _, changed := range []bool{false, true} {
		t.Run(map[bool]string{false: "unchanged", true: "changed"}[changed], func(t *testing.T) {
			e, directory, action, material := executionEngine(t)
			operation := claimExecution(t, e, action, directory, material)
			submitExecution(t, e, operation, ExecutionStarted, "")
			result, err := NewInvalidWorkerResultEvent("original-result", action, "native", "invalid-output", "original semantic output is invalid")
			if err != nil {
				t.Fatal(err)
			}
			result.Result.Execution = operation.Ref
			ended := executionFact(operation.Ref, ExecutionEnded, ExecutionCompleted)
			ended.RequestDigest = operation.RequestDigest
			usage := ResolvedCostSource{State: CostSourceReady, Usage: TokenUsage{OutputTokens: 5}}
			source := func() Facts {
				return Facts{Facts: []Fact{{Source: SourceHost, Key: operation.Ref.ExecutionID, Value: digestOfCanonical(usage)}}}
			}
			reads := 0
			input := fixtureObservation{Facts: source(), Executions: []ExecutionObservation{ended}, Costs: map[CostSourceRef]ResolvedCostSource{{Execution: operation.Ref, RunID: operation.Ref.RunID, ActionID: action, Provider: "native"}: usage}, Read: func() (Facts, error) { reads++; return source(), nil }}
			before := stateBytesOf(t, directory)
			original := e.LoadMustSucceed(t)
			store, err := persistence.NewStore(directory, persistence.Config{PackageDigest: "sha256:execution-package", AcquireAdmission: func() (func(), error) {
				if changed {
					usage.Usage.OutputTokens = 8
				}
				return func() {}, nil
			}})
			if err != nil {
				t.Fatal(err)
			}
			e.store = store
			acceptance, err := e.Submit(result, input)
			after := e.LoadMustSucceed(t)
			if changed {
				var drift *persistence.FingerprintChangedError
				if !errors.As(err, &drift) || drift.Committed || reads != 1 || !bytes.Equal(before, stateBytesOf(t, directory)) || after.Revision != original.Revision {
					t.Fatal("source change committed workflow effects", acceptance, err, reads)
				}
				return
			}
			if err != nil || reads != 2 || after.State.Cost.Dispatches[operation.Ref.ExecutionID].OutputTokens != 5 || after.State.Attempts[operation.Ref.AttemptID].BusinessFailures != 1 {
				t.Fatal("original result and exact cost did not settle", acceptance, err, reads, after.State.Cost)
			}
			replay, err := e.Submit(result, fixtureObservation{Read: func() (Facts, error) {
				t.Fatal("replay read external sources")
				return Facts{}, nil
			}})
			if err != nil || !reflect.DeepEqual(replay, acceptance) {
				t.Fatal("replay changed acceptance", replay, err)
			}
		})
	}
}

func TestWorkerExecutionChangeBeforeSaveRejectsResetWithoutStateEffects(t *testing.T) {
	e, directory, action, material := executionEngine(t)
	operation := claimExecution(t, e, action, directory, material)
	submitExecution(t, e, operation, ExecutionStarted, "")
	request := requestEvent("reset-original", ControlReset, AskOption{ID: "proceed", Label: "Reset run"})
	request = request.WithResetPreview(e.LoadMustSucceed(t).State.ResetPreview())
	if _, err := e.Submit(request, userConfirmation()); err != nil {
		t.Fatal(err)
	}
	token, err := e.Freshness(RequestID(request.ID))
	if err != nil {
		t.Fatal(err)
	}
	event, err := NewDecideEvent("reset-decision", RequestID(request.ID), token, "proceed")
	if err != nil {
		t.Fatal(err)
	}
	state := e.LoadMustSucceed(t).State
	event.Decide.Reset = &ResetDecision{PreviewDigest: state.PendingAsks[string(request.ID)].Reset.Digest, Reason: "Reset original worker"}
	native := executionFact(operation.Ref, ExecutionRunning, "")
	source := func() Facts {
		return Facts{Facts: []Fact{{Source: SourceHost, Key: operation.Ref.ExecutionID, Value: digestOfCanonical(native)}}}
	}
	reads := 0
	input := userConfirmation()
	input.Facts = source()
	input.Read = func() (Facts, error) { reads++; return source(), nil }
	before := stateBytesOf(t, directory)
	store, err := persistence.NewStore(directory, persistence.Config{PackageDigest: "sha256:execution-package", AcquireAdmission: func() (func(), error) {
		native.Kind, native.Cause = ExecutionEnded, ExecutionInterrupted
		return func() {}, nil
	}})
	if err != nil {
		t.Fatal(err)
	}
	e.store = store
	_, err = e.Submit(event, input)
	var drift *persistence.FingerprintChangedError
	if !errors.As(err, &drift) || drift.Committed || reads != 1 || !bytes.Equal(before, stateBytesOf(t, directory)) {
		t.Fatal("changed original execution committed reset", err, reads)
	}
	if e.observation != nil {
		t.Fatal("operation leaked samples to shared engine")
	}
}
