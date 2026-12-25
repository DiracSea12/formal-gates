package workflow

import (
	"bytes"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"regexp"
	"strings"
	"testing"
	"time"

	"formal-gates/internal/engine/definition"
	"formal-gates/internal/engine/persistence"
	"formal-gates/internal/engine/review"
	"formal-gates/internal/requirement"
)

// The fixture starts from one confirmed review obligation. Native facts are
// supplied explicitly; every execution is reserved, claimed and submitted
// through the production entry points and recovered from the actual Store.
func executionEngine(t *testing.T) (*fixtureEngine, string, string, WorkerMaterial) {
	t.Helper()
	registry := definition.NewRegistry()
	for _, id := range []definition.CodecID{"codec.any.in", "codec.any.out"} {
		if err := registry.RegisterCodec(id); err != nil {
			t.Fatal(err)
		}
	}
	if err := registry.RegisterHandler(definition.HandlerReviewWorker, definition.RunnerAgentWorker); err != nil {
		t.Fatal(err)
	}
	if err := registry.RegisterPredicate(reviewResultPredicate); err != nil {
		t.Fatal(err)
	}
	step, err := definition.NewAgentStep(definition.Header{ID: "work.agent", NodeID: "work", DefinitionVersion: "test"}, definition.IO{InputCodec: WorkerInputCodec, OutputCodec: "codec.any.out", Postconditions: []definition.PredicateRef{{ID: reviewResultPredicate}}}, definition.AgentSpec{Handler: definition.HandlerReviewWorker, Reason: definition.ReasonIndependentReview, ReviewSeries: definition.ReviewSeriesProductReview, Timeout: time.Minute})
	if err != nil {
		t.Fatal(err)
	}
	compiled, err := definition.Compile(&definition.Definition{Version: "test", EntryNode: "work", Steps: []definition.Step{step}}, registry)
	if err != nil {
		t.Fatal(err)
	}
	directory := t.TempDir()
	store, err := persistence.NewStore(directory, persistence.Config{PackageDigest: "sha256:execution-package"})
	if err != nil {
		t.Fatal(err)
	}
	e, err := newFixtureEngine(store, Config{Definition: compiled, Registry: registry, Capacity: 1})
	if err != nil {
		t.Fatal(err)
	}
	view, err := NewPlanningState("test", PhaseIntakeRegistered)
	if err != nil {
		t.Fatal(err)
	}
	if err := e.InitWithMetadata(view, "native", fixtureObservation{}, "execution-run", nil, "base", "base", nil); err != nil {
		t.Fatal(err)
	}
	snapshot, err := e.Load()
	if err != nil {
		t.Fatal(err)
	}
	snapshot.State.Validation = &Validation{Document: requirement.FrozenRequirementProjection{Content: "Perform the original review obligation"}}
	if _, err := e.seedState(snapshot.State, snapshot.Revision, fixtureObservation{}); err != nil {
		t.Fatal(err)
	}
	plan, _, err := e.Plan(fixtureObservation{})
	if err != nil {
		t.Fatal(err)
	}
	issued, _, err := e.IssueFromPlan(plan, Admission{Capacity: 1}, fixtureObservation{})
	if err != nil || len(issued) != 1 {
		t.Fatal("one review obligation was not issued", issued, err)
	}
	snapshot, err = e.Load()
	if err != nil {
		t.Fatal(err)
	}
	attempt, _ := snapshot.State.CurrentAttempt(issued[0].Task)
	materialPath := filepath.Join(directory, "original-material.json")
	materialBytes := []byte(`{"requirement":"Perform the original review obligation"}`)
	if err := os.WriteFile(materialPath, materialBytes, 0600); err != nil {
		t.Fatal(err)
	}
	material := WorkerMaterial{ActionID: attempt.ActionID, AttemptID: attempt.ID, Path: materialPath, Digest: definition.Digest(materialBytes), ReadOnly: true}
	return e, directory, attempt.ActionID, material
}

func TestNativeFailureRetainsOriginalClassificationAcrossStoreReopen(t *testing.T) {
	for _, class := range []definition.FailureClass{"", definition.FailureUserActionRequired, definition.FailureAgentRecoverable, definition.FailureInvariantViolation} {
		t.Run(string(class), func(t *testing.T) {
			e, directory, action, material := executionEngine(t)
			operation := claimExecution(t, e, action, directory, material)
			submitExecution(t, e, operation, ExecutionStarted, "")
			fact := executionFact(operation.Ref, ExecutionEnded, ExecutionFailed)
			fact.RequestDigest, fact.FailureClass, fact.Reason = operation.RequestDigest, class, "original native error with its refusal detail"
			event, err := NewExecutionObservationEvent(fact)
			if err != nil {
				t.Fatal(err)
			}
			accepted, err := e.Submit(event, fixtureObservation{})
			if err != nil {
				t.Fatal(err)
			}
			snapshot, err := e.Load()
			if err != nil {
				t.Fatal(err)
			}
			attempt, execution, err := snapshot.State.Execution(operation.Ref)
			if err != nil || !reflect.DeepEqual(execution.Termination(), &fact) {
				t.Fatal("native termination lost its original classification or error", execution, err)
			}
			wantClass := class
			if wantClass == "" {
				wantClass = definition.FailureUserActionRequired
			}
			var result WorkerResult
			switch wantClass {
			case definition.FailureAgentRecoverable:
				result = snapshot.State.RejectedResults[action].Payload
				if attempt.BusinessFailures != 1 {
					t.Fatal("classified semantic failure did not consume one business attempt", attempt)
				}
			case definition.FailureInvariantViolation:
				result = snapshot.State.Results[action]
				if attempt.BusinessFailures != 0 || snapshot.State.TaskStatusOf(attempt.Task) != TaskTerminal {
					t.Fatal("invariant failure did not retain its terminal route", attempt)
				}
			default:
				results := snapshot.State.RecoverableResults[action]
				if len(results) != 1 || attempt.BusinessFailures != 0 || len(snapshot.State.PendingAsks) != 1 {
					t.Fatal("native failure did not retain its user disposition without business failure", results, attempt)
				}
				result = results[0]
			}
			if result.Execution != operation.Ref || result.FailureClass != wantClass || result.InterruptionReason != fact.Reason || result.PayloadDigest != digestOfCanonical(&fact) {
				t.Fatal("common failure admission lost its exact original source", result)
			}
			original, err := os.ReadFile(filepath.Join(directory, "state.json"))
			if err != nil {
				t.Fatal(err)
			}
			store, err := persistence.NewStore(directory, persistence.Config{PackageDigest: "sha256:execution-package"})
			if err != nil {
				t.Fatal(err)
			}
			e, err = newFixtureEngine(store, e.cfg)
			if err != nil {
				t.Fatal(err)
			}
			if repeated, err := e.Submit(event, fixtureObservation{}); err != nil || !reflect.DeepEqual(repeated, accepted) {
				t.Fatal("reopened native failure changed its original acceptance", repeated, err)
			}
			actual, err := os.ReadFile(filepath.Join(directory, "state.json"))
			if err != nil || !bytes.Equal(original, actual) {
				t.Fatal("native failure replay changed persisted result or budget", err)
			}
		})
	}
}

func claimExecution(t *testing.T, e *fixtureEngine, action, directory string, material WorkerMaterial) ExecutionOperation {
	t.Helper()
	return claimExecutionUnder(t, e, action, "native-parent", directory, material)
}

// claimExecutionUnder issues a child of parent, or an independent runner
// without one.
func claimExecutionUnder(t *testing.T, e *fixtureEngine, action, parent, directory string, material WorkerMaterial) ExecutionOperation {
	t.Helper()
	ref, _, err := e.ReserveExecution(action, parent, fixtureObservation{})
	if err != nil {
		t.Fatal(err)
	}
	snapshot, err := e.Load()
	if err != nil {
		t.Fatal(err)
	}
	attempt, execution, err := snapshot.State.Execution(ref)
	if err != nil {
		t.Fatal(err)
	}
	choice, _ := snapshot.State.ActionExecutionChoice(attempt.ActionID)
	request, err := json.Marshal(struct {
		Execution ExecutionRef   `json:"execution"`
		Material  WorkerMaterial `json:"material"`
	}{ref, material})
	if err != nil {
		t.Fatal(err)
	}
	job := filepath.Join(directory, execution.Locator)
	if err := os.Mkdir(job, 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(job, "native-request.json"), request, 0600); err != nil {
		t.Fatal(err)
	}
	operation := ExecutionOperation{Ref: ref, Kind: ExecutionStart, RequestDigest: definition.Digest(request), SourceResult: execution.SourceResult, Provider: choice.Provider, Parent: execution.Parent, Locator: execution.Locator, Directory: job, Material: material, Choice: choice, Workspace: directory, ReadOnly: material.ReadOnly, Request: request}
	claimed, _, err := e.ClaimExecution(operation, fixtureObservation{})
	if err != nil || !claimed {
		t.Fatal("original start was not claimed", claimed, err)
	}
	if claimed, _, err := e.ClaimExecution(operation, fixtureObservation{}); err != nil || claimed {
		t.Fatal("repeated entry was granted another Start", claimed, err)
	}
	return operation
}

func TestExecutionParentFreezesAtClaim(t *testing.T) {
	e, directory, action, material := executionEngine(t)
	ref, _, err := e.ReserveExecution(action, "original-parent", fixtureObservation{})
	if err != nil {
		t.Fatal(err)
	}
	snapshot, err := e.Load()
	if err != nil {
		t.Fatal(err)
	}
	_, reserved, err := snapshot.State.Execution(ref)
	if err != nil {
		t.Fatal(err)
	}
	if !regexp.MustCompile(`^[a-z0-9_]{1,64}$`).MatchString(reserved.Locator) {
		t.Fatalf("reserved locator is not a native child name: %q", reserved.Locator)
	}
	reopen := func() {
		t.Helper()
		store, err := persistence.NewStore(directory, persistence.Config{PackageDigest: "sha256:execution-package"})
		if err != nil {
			t.Fatal(err)
		}
		e, err = newFixtureEngine(store, e.cfg)
		if err != nil {
			t.Fatal(err)
		}
	}
	reopen()
	current, _, err := e.ReserveExecution(action, "", fixtureObservation{})
	if err != nil || current != ref {
		t.Fatal("unclaimed transport change replaced its reservation", current, err)
	}
	reopen()
	snapshot, err = e.Load()
	if err != nil {
		t.Fatal(err)
	}
	attempt, execution, err := snapshot.State.Execution(ref)
	if err != nil || execution.Parent != "" || execution.Locator != reserved.Locator || execution.ClaimRevision != 0 || attempt.Material != nil || attempt.Choice != nil {
		t.Fatal("unclaimed reservation froze physical selection", attempt, execution, err)
	}
	operation := claimExecution(t, e, action, directory, material)
	reopen()
	current, _, err = e.ReserveExecution(action, "different-parent", fixtureObservation{})
	if err != nil || current != ref {
		t.Fatal("claimed reservation changed identity", current, err)
	}
	snapshot, err = e.Load()
	if err != nil {
		t.Fatal(err)
	}
	_, execution, err = snapshot.State.Execution(ref)
	if err != nil || execution.Parent != operation.Parent || execution.Locator != reserved.Locator || execution.RequestDigest != operation.RequestDigest || execution.ClaimRevision == 0 {
		t.Fatal("claimed execution lost its original parent or request", execution, err)
	}
}

func TestDeferredStartCannotDuplicateAnObservedOrReclaimedChild(t *testing.T) {
	for _, order := range []string{"child before proof", "child before reclaim", "reclaim once"} {
		t.Run(order, func(t *testing.T) {
			e, directory, action, material := executionEngine(t)
			start := claimExecution(t, e, action, directory, material)
			snapshot, err := e.Load()
			if err != nil {
				t.Fatal(err)
			}
			_, original, err := snapshot.State.Execution(start.Ref)
			if err != nil {
				t.Fatal(err)
			}
			start.StartDelivery = original.StartDelivery
			proof := executionFact(start.Ref, ExecutionStartDeferred, "")
			proof.Reference = NativeHandle{}
			proof.Operation, proof.StartDelivery, proof.RequestDigest = ExecutionStart, start.StartDelivery, start.RequestDigest
			observeProof := func() error {
				t.Helper()
				event, err := NewExecutionObservationEvent(proof)
				if err != nil {
					t.Fatal(err)
				}
				_, err = e.Submit(event, fixtureObservation{})
				return err
			}
			if order == "child before proof" {
				submitExecution(t, e, start, ExecutionStarted, "")
				if err := observeProof(); err == nil {
					t.Fatal("a deferral could clear a registered native child")
				}
			} else if err := observeProof(); err != nil {
				t.Fatal(err)
			}
			if order == "child before reclaim" {
				submitExecution(t, e, start, ExecutionStarted, "")
				current, err := e.Load()
				if err != nil {
					t.Fatal(err)
				}
				_, child, err := current.State.Execution(start.Ref)
				if err != nil || child.Stopped() || child.Observed.Kind != ExecutionStarted {
					t.Fatalf("the native child did not supersede the deferral: %+v, %v", child, err)
				}
			}
			want := order == "reclaim once"
			if got, _, err := e.ClaimExecution(start, fixtureObservation{}); err != nil || got != want {
				t.Fatalf("expected re-claim %v, got %v, %v", want, got, err)
			}
			if want {
				proof.EventID += ":late"
				if err := observeProof(); err == nil {
					t.Fatal("an older deferral changed the latest start delivery")
				}
				if duplicate, _, err := e.ClaimExecution(start, fixtureObservation{}); err != nil || duplicate {
					t.Fatalf("a duplicate reclaimed the original native delivery: %v, %v", duplicate, err)
				}
			}
		})
	}
}

func submitExecution(t *testing.T, e *fixtureEngine, operation ExecutionOperation, kind ExecutionObservationKind, cause ExecutionEndCause) Event {
	t.Helper()
	fact := executionFact(operation.Ref, kind, cause)
	fact.RequestDigest = operation.RequestDigest
	event, err := NewExecutionObservationEvent(fact)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := e.Submit(event, fixtureObservation{}); err != nil {
		t.Fatal(err)
	}
	return event
}

func TestExecutionPublicReplacementSurvivesStoreReopen(t *testing.T) {
	e, directory, action, material := executionEngine(t)
	originalBytes, err := os.ReadFile(material.Path)
	if err != nil {
		t.Fatal(err)
	}
	var previous ExecutionRef
	for i := 0; i < 5; i++ {
		operation := claimExecution(t, e, action, directory, material)
		if i > 0 && (operation.Ref.ExecutionID == previous.ExecutionID || operation.Ref.AttemptID != previous.AttemptID || operation.Ref.Generation != previous.Generation || operation.Ref.Task != previous.Task) {
			t.Fatal("replacement changed the business obligation or reused the physical writer", operation.Ref, previous)
		}
		submitExecution(t, e, operation, ExecutionStarted, "")
		termination := executionFact(operation.Ref, ExecutionEnded, ExecutionInterrupted)
		termination.RequestDigest = operation.RequestDigest
		if i%2 != 0 {
			termination.Cause = ExecutionFailed
			termination.FailureClass = definition.FailureTransientEngine
			termination.Reason = "original upstream connection failed during execution"
		}
		ended, err := NewExecutionObservationEvent(termination)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := e.Submit(ended, fixtureObservation{}); err != nil {
			t.Fatal(err)
		}
		store, err := persistence.NewStore(directory, persistence.Config{PackageDigest: "sha256:execution-package"})
		if err != nil {
			t.Fatal(err)
		}
		e, err = newFixtureEngine(store, e.cfg)
		if err != nil {
			t.Fatal(err)
		}
		before, err := e.Load()
		if err != nil {
			t.Fatal(err)
		}
		if _, err := e.Submit(ended, fixtureObservation{}); err != nil {
			t.Fatal(err)
		}
		after, err := e.Load()
		if err != nil || before.Revision != after.Revision {
			t.Fatal("replayed original stop changed durable state", err)
		}
		attempt, execution, err := after.State.Execution(operation.Ref)
		if err != nil || attempt.BusinessFailures != 0 || len(attempt.Executions) != i+1 || execution.RetiredReason == "" || !reflect.DeepEqual(execution.Termination(), &termination) || !reflect.DeepEqual(attempt.Material, &material) {
			t.Fatalf("reopened state lost execution or consumed business budget: %+v / %+v / %v", attempt, execution, err)
		}
		if _, err := after.State.WorkerExecutionIdentity(operation.Ref, e.cfg.Definition); err == nil {
			t.Fatal("stopped writer retained writing qualification")
		}
		previous = operation.Ref
	}
	operation := claimExecution(t, e, action, directory, material)
	submitExecution(t, e, operation, ExecutionStarted, "")
	submitExecution(t, e, operation, ExecutionUnobservable, "")
	ref, _, err := e.ReserveExecution(action, "native-parent", fixtureObservation{})
	if err != nil || ref != operation.Ref {
		t.Fatal("an unknown current writer was replaced", ref, err)
	}
	if bytes, err := os.ReadFile(material.Path); err != nil || string(bytes) != string(originalBytes) {
		t.Fatal("physical replacement changed the original material", err)
	}
	stale, err := NewWorkerResultEvent(EventID(fmt.Sprintf("late:%s", previous.ExecutionID)), action, "native", OutcomePass, "sha256:late-result", "")
	if err != nil {
		t.Fatal(err)
	}
	stale.Result.Execution = previous
	if accepted, err := e.Submit(stale, fixtureObservation{}); err != nil || accepted.Status != "OBSOLETE_EXECUTION" {
		t.Fatal("stopped writer's result obtained current qualification", accepted, err)
	}
}

func TestStagedReviewSettlesAfterExternalFailure(t *testing.T) {
	for _, name := range []string{"valid", "missing review evidence"} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			e, directory, action, material := executionEngine(t)
			operation := claimExecution(t, e, action, directory, material)
			submitExecution(t, e, operation, ExecutionStarted, "")
			var result Event
			var err error
			if name == "valid" {
				revision := e.LoadMustSucceed(t).State.RequirementRevision()
				evidence := reviewEvidenceAt(review.ProductReview, action, revision, "PASS", "original review", nil)
				result, err = NewReviewWorkerResultEvent("original-review", action, operation.Provider, "sha256:original", evidence)
			} else {
				result, err = NewWorkerResultEvent("original-review", action, operation.Provider, OutcomePass, "sha256:original", "")
			}
			if err != nil {
				t.Fatal(err)
			}
			result.Result.Execution = operation.Ref
			if accepted, err := e.Submit(result, fixtureObservation{}); err != nil || accepted.Status != "STAGED" {
				t.Fatalf("review settled while its writer was still active: %+v, %v", accepted, err)
			}
			if ref, _, err := e.ReserveExecution(action, operation.Parent, fixtureObservation{}); err != nil || ref != operation.Ref {
				t.Fatal("still-active writer was replaced", ref, err)
			}

			termination := executionFact(operation.Ref, ExecutionEnded, ExecutionFailed)
			termination.RequestDigest = operation.RequestDigest
			termination.FailureClass = definition.FailureTransientEngine
			termination.Reason = "original upstream connection failed after review submission"
			ended, err := NewExecutionObservationEvent(termination)
			if err != nil {
				t.Fatal(err)
			}
			if _, err := e.Submit(ended, fixtureObservation{}); err != nil {
				t.Fatal(err)
			}
			state := e.LoadMustSucceed(t).State
			attempt, execution, err := state.Execution(operation.Ref)
			if err != nil || attempt.BusinessFailures != 0 || !reflect.DeepEqual(execution.Termination(), &termination) || len(state.StagedResults) != 0 {
				t.Fatalf("external failure changed the business budget or lost original evidence: %+v, %+v, %v", attempt, execution, err)
			}
			original := workerResultRecord(result.Result)
			if name == "valid" {
				if !reflect.DeepEqual(state.Results[action], original) || len(state.PendingActions()) != 0 {
					t.Fatalf("valid original review did not complete the duty: %+v", state.Results[action])
				}
				return
			}
			if len(state.ObsoleteResults[action]) != 1 || !reflect.DeepEqual(state.ObsoleteResults[action][0], original) {
				t.Fatalf("incomplete original review was not retained as evidence: %+v", state.ObsoleteResults[action])
			}
			replacement := claimExecution(t, e, action, directory, material)
			if replacement.Ref.AttemptID != operation.Ref.AttemptID || replacement.Ref.ExecutionID == operation.Ref.ExecutionID {
				t.Fatal("invalid staged review did not continue the original duty", replacement.Ref, operation.Ref)
			}
		})
	}
}

func TestInheritedReviewContextPreservesEvidenceAndRetryBudget(t *testing.T) {
	for _, verdictBeforeObservation := range []bool{true, false} {
		t.Run(fmt.Sprintf("verdict-before-observation=%t", verdictBeforeObservation), func(t *testing.T) {
			e, directory, action, material := executionEngine(t)
			operation := claimExecution(t, e, action, directory, material)
			submitExecution(t, e, operation, ExecutionStarted, "")
			revision := e.LoadMustSucceed(t).State.RequirementRevision()
			evidence := reviewEvidenceAt(review.ProductReview, action, revision, "PASS", "original review", nil)
			result, err := NewReviewWorkerResultEvent("inherited-review", action, operation.Provider, "sha256:inherited-review", evidence)
			if err != nil {
				t.Fatal(err)
			}
			result.Result.Execution = operation.Ref
			if verdictBeforeObservation {
				if accepted, err := e.Submit(result, fixtureObservation{}); err != nil || accepted.Status != "STAGED" {
					t.Fatalf("review was not staged before native observation: %+v, %v", accepted, err)
				}
			}

			fact := executionFact(operation.Ref, ExecutionRunning, "")
			fact.RequestDigest = operation.RequestDigest
			fact.InheritedReviewContext = true
			observed, err := NewExecutionObservationEvent(fact)
			if err != nil {
				t.Fatal(err)
			}
			if _, err := e.Submit(observed, fixtureObservation{}); err != nil {
				t.Fatal(err)
			}
			if state := e.LoadMustSucceed(t).State; len(state.PendingAsks) != 0 || len(state.Results) != 0 || len(state.StagedResults) != 0 {
				t.Fatal("an inherited launch supplied a verdict or changed the writer's lifetime")
			}

			// A later read can lose visibility without retracting the verified launch fact.
			submitExecution(t, e, operation, ExecutionUnobservable, "")
			end := executionFact(operation.Ref, ExecutionEnded, ExecutionCompleted)
			end.RequestDigest = operation.RequestDigest
			ended, err := NewExecutionObservationEvent(end)
			if err != nil {
				t.Fatal(err)
			}
			if _, err := e.Submit(ended, fixtureObservation{}); err != nil {
				t.Fatal(err)
			}
			if !verdictBeforeObservation {
				if accepted, err := e.Submit(result, fixtureObservation{}); err != nil || accepted.Status != "OBSOLETE_EXECUTION" {
					t.Fatalf("late review verdict obtained current qualification: %+v, %v", accepted, err)
				}
			}

			state := e.LoadMustSucceed(t).State
			attempt, execution, err := state.Execution(operation.Ref)
			if err != nil || !reflect.DeepEqual(execution.Termination(), &end) || attempt.BusinessFailures != 0 || attempt.Ended {
				t.Fatalf("context failure lost the native termination or counted as a business retry: %+v, %+v, %v", attempt, execution, err)
			}
			archived := state.ObsoleteResults[action]
			if len(state.Results) != 0 || len(archived) != 1 || archived[0].Digest != workerResultRecord(result.Result).Digest {
				t.Fatalf("context failure accepted a verdict or lost its evidence: %+v, %+v", state.Results, archived)
			}
			recoverable := state.RecoverableResults[action]
			if len(recoverable) != 1 || recoverable[0].FailureClass != definition.FailureUserActionRequired || len(state.PendingAsks) != 1 {
				t.Fatalf("context failure did not produce one host recovery: %+v, %+v", recoverable, state.PendingAsks)
			}
			var request RequestID
			for _, ask := range state.PendingAsks {
				if ask.Control != ControlRecovery || ask.Execution == nil || *ask.Execution != operation.Ref {
					t.Fatalf("recovery does not bind the failed native execution: %+v", ask)
				}
				request = RequestID(ask.RequestID)
			}
			if e.dispatchCapacity(state) != 1 {
				t.Fatal("a stopped review held the dispatch slot")
			}
			if _, err := e.Submit(ended, fixtureObservation{}); err != nil {
				t.Fatal(err)
			}
			state = e.LoadMustSucceed(t).State
			if len(state.PendingAsks) != 1 || len(state.RecoverableResults[action]) != 1 {
				t.Fatal("replaying the same end duplicated its recovery")
			}

			token, err := e.Freshness(request)
			if err != nil {
				t.Fatal(err)
			}
			decision, err := NewDecideEvent("fresh-review-context", request, token, "fresh")
			if err != nil {
				t.Fatal(err)
			}
			if _, err := e.Submit(decision, userConfirmation()); err != nil {
				t.Fatal(err)
			}
			if state := e.LoadMustSucceed(t).State; e.dispatchCapacity(state) != 0 {
				t.Fatal("the authorized replacement did not reserve its slot again")
			}
			replacement := claimExecution(t, e, action, directory, material)
			if replacement.Ref.AttemptID != operation.Ref.AttemptID || replacement.Ref.ExecutionID == operation.Ref.ExecutionID ||
				replacement.Material != operation.Material || !replacement.Choice.Equal(operation.Choice) {
				t.Fatal("fresh recovery changed the original review obligation")
			}
			submitExecution(t, e, replacement, ExecutionStarted, "")
			clean, err := NewReviewWorkerResultEvent("clean-review", action, replacement.Provider, "sha256:clean-review", evidence)
			if err != nil {
				t.Fatal(err)
			}
			clean.Result.Execution = replacement.Ref
			if _, err := e.Submit(clean, fixtureObservation{}); err != nil {
				t.Fatal(err)
			}
			submitExecution(t, e, replacement, ExecutionEnded, ExecutionCompleted)
			state = e.LoadMustSucceed(t).State
			recovered, _, err := state.Execution(replacement.Ref)
			if err != nil || recovered.BusinessFailures != 0 || state.Results[action].Digest != workerResultRecord(clean.Result).Digest {
				t.Fatalf("clean replacement did not fulfill the review without a retry charge: %+v, %v", recovered, err)
			}
		})
	}
}

func TestLateExecutionResultSurvivesReplacementSettlement(t *testing.T) {
	for _, order := range []string{"historical first", "current first"} {
		t.Run(order, func(t *testing.T) {
			e, directory, action, material := executionEngine(t)
			original := claimExecution(t, e, action, directory, material)
			submitExecution(t, e, original, ExecutionStarted, "")
			submitExecution(t, e, original, ExecutionEnded, ExecutionInterrupted)
			replacement := claimExecution(t, e, action, directory, material)
			submitExecution(t, e, replacement, ExecutionStarted, "")

			result := func(operation ExecutionOperation, name string) Event {
				t.Helper()
				revision := e.LoadMustSucceed(t).State.RequirementRevision()
				evidence := reviewEvidenceAt(review.ProductReview, action, revision, "PASS", name, nil)
				event, err := NewReviewWorkerResultEvent(EventID(name), action, operation.Provider, "sha256:"+name, evidence)
				if err != nil {
					t.Fatal(err)
				}
				event.Result.Execution = operation.Ref
				return event
			}
			late := result(original, "original-review")
			current := result(replacement, "replacement-review")
			admitLate := func(event Event) {
				t.Helper()
				accepted, err := e.Submit(event, fixtureObservation{})
				if err != nil || accepted.Status != "OBSOLETE_EXECUTION" {
					t.Fatalf("original review was not archived: %+v, %v", accepted, err)
				}
			}
			if order == "historical first" {
				admitLate(late)
			}
			ended := executionFact(replacement.Ref, ExecutionEnded, ExecutionCompleted)
			ended.RequestDigest = replacement.RequestDigest
			accepted, err := e.Submit(current, fixtureObservation{Executions: []ExecutionObservation{ended}})
			if err != nil || accepted.Status != "ACCEPTED" {
				t.Fatalf("replacement review was not accepted: %+v, %v", accepted, err)
			}
			store, err := persistence.NewStore(directory, persistence.Config{PackageDigest: "sha256:execution-package"})
			if err != nil {
				t.Fatal(err)
			}
			e, err = newFixtureEngine(store, e.cfg)
			if err != nil {
				t.Fatal(err)
			}
			if order == "current first" {
				admitLate(late)
			}
			late.ID = "original-review-replay"
			admitLate(late)
			state := e.LoadMustSucceed(t).State
			if history := state.ObsoleteResults[action]; len(history) != 1 || !reflect.DeepEqual(history[0], workerResultRecord(late.Result)) {
				t.Fatalf("archive does not contain exactly the original review: %+v", history)
			}
			if actual := state.Results[action]; !reflect.DeepEqual(actual, workerResultRecord(current.Result)) || len(state.StagedResults) != 0 {
				t.Fatalf("late review changed the accepted replacement or staging: %+v, %+v", actual, state.StagedResults)
			}
		})
	}
}

func TestExecutionObservationRetainsOriginalOutageAcrossRecovery(t *testing.T) {
	e, directory, action, material := executionEngine(t)
	operation := claimExecution(t, e, action, directory, material)
	started := submitExecution(t, e, operation, ExecutionStarted, "")
	original := executionFact(operation.Ref, ExecutionUnobservable, "")
	original.RequestDigest, original.Reason = operation.RequestDigest, "temporary original observation channel failure"
	observe := func(fact ExecutionObservation) Acceptance {
		t.Helper()
		event, err := NewExecutionObservationEvent(fact)
		if err != nil {
			t.Fatal(err)
		}
		accepted, err := e.Submit(event, fixtureObservation{})
		if err != nil {
			t.Fatal(err)
		}
		return accepted
	}
	first := observe(original)
	_, firstOutage, err := e.LoadMustSucceed(t).State.Execution(operation.Ref)
	if err != nil || firstOutage.ObservationOutage == nil || firstOutage.ObservationOutage.Since.IsZero() || firstOutage.ObservationOutage.LastConfirmed != ExecutionStarted {
		t.Fatal("first observation outage lost the original confirmed state or start", firstOutage.ObservationOutage, err)
	}
	if replay := observe(original); !reflect.DeepEqual(replay, first) {
		t.Fatalf("exact observation replay changed acceptance: %+v", replay)
	}
	poll := original
	poll.EventID += ":poll"
	poll.Source += ":poll"
	if _, _, err := e.Drive(fixtureObservation{Executions: []ExecutionObservation{poll}}); err != nil {
		t.Fatal(err)
	}
	_, repeated, err := e.LoadMustSucceed(t).State.Execution(operation.Ref)
	if err != nil || !reflect.DeepEqual(repeated.ObservationOutage, firstOutage.ObservationOutage) || !reflect.DeepEqual(repeated.Observed, &poll) {
		t.Fatal("continued observation error rewrote the outage start or original fact", repeated, err)
	}
	if _, err := e.Submit(started, fixtureObservation{}); err != nil {
		t.Fatal(err)
	}
	current := e.LoadMustSucceed(t)
	_, afterReplay, err := current.State.Execution(operation.Ref)
	if err != nil || !reflect.DeepEqual(afterReplay.ObservationOutage, firstOutage.ObservationOutage) {
		t.Fatal("raw historical start replay cleared the current outage", afterReplay, err)
	}
	if _, err := e.Submit(started.WithExecutionRead(current.Revision), fixtureObservation{}); err != nil {
		t.Fatal(err)
	}
	_, recoveredStart, err := e.LoadMustSucceed(t).State.Execution(operation.Ref)
	if err != nil || recoveredStart.ObservationOutage != nil || !reflect.DeepEqual(recoveredStart.Observed, started.Execution) {
		t.Fatal("fresher read of the original started state did not clear the outage", recoveredStart, err)
	}
	submitExecution(t, e, operation, ExecutionRunning, "")
	store, err := persistence.NewStore(directory, persistence.Config{PackageDigest: "sha256:execution-package"})
	if err != nil {
		t.Fatal(err)
	}
	e, err = newFixtureEngine(store, e.cfg)
	if err != nil {
		t.Fatal(err)
	}
	retained := e.LoadMustSucceed(t).State
	_, execution, err := retained.Execution(operation.Ref)
	if err != nil || execution.Observed == nil || execution.Observed.Kind != ExecutionRunning || execution.ObservationOutage != nil {
		t.Fatal("original observation did not recover", execution, err)
	}
	assertOutage := func(record RecoveryRecord, fact ExecutionObservation, revision uint64) {
		t.Helper()
		if record.Revision != revision || record.ActionID != action || record.Task != operation.Ref.Task || record.AttemptID != operation.Ref.AttemptID || record.InterruptionReason != fact.Reason || !strings.Contains(record.Detail, fact.Ref.ExecutionID) || !strings.Contains(record.Detail, fact.EventID) || !strings.Contains(record.Detail, fact.Source) {
			t.Fatalf("recovery record lost the original outage: %+v", record)
		}
	}
	if len(retained.RecoveryRecords) != 1 {
		t.Fatalf("one outage and repeated polling produced %+v", retained.RecoveryRecords)
	}
	assertOutage(retained.RecoveryRecords[0], original, first.Revision)

	newOutage := original
	newOutage.EventID += ":later"
	newOutage.Source += ":later"
	second := observe(newOutage)
	_, secondOutage, err := e.LoadMustSucceed(t).State.Execution(operation.Ref)
	if err != nil || secondOutage.ObservationOutage == nil || !secondOutage.ObservationOutage.Since.After(firstOutage.ObservationOutage.Since) || secondOutage.ObservationOutage.LastConfirmed != ExecutionRunning {
		t.Fatal("new outage reused the earlier observation", secondOutage.ObservationOutage, err)
	}
	submitExecution(t, e, operation, ExecutionEnded, ExecutionInterrupted)
	delayed := original
	delayed.EventID += ":after-stop"
	delayed.Reason = "native observation arrived after the original stop"
	if accepted := observe(delayed); accepted.Status != "HISTORICAL_EXECUTION" {
		t.Fatalf("delayed observation reacquired current authority: %+v", accepted)
	}
	state := e.LoadMustSucceed(t).State
	if len(state.RecoveryRecords) != 2 {
		t.Fatalf("new outage and delayed observation produced %+v", state.RecoveryRecords)
	}
	assertOutage(state.RecoveryRecords[1], newOutage, second.Revision)
}

func TestLateDeliveryReceiptPreservesReplacementRead(t *testing.T) {
	e, directory, action, material := executionEngine(t)
	first := claimExecution(t, e, action, directory, material)
	submitExecution(t, e, first, ExecutionStarted, "")
	snapshot, err := e.Load()
	if err != nil {
		t.Fatal(err)
	}
	message, err := e.QueueTaskMessage(action, "original supplementary text", snapshot.Revision, fixtureObservation{})
	if err != nil {
		t.Fatal(err)
	}
	original, err := e.ClaimTaskMessage(first.Ref, message.ID)
	if err != nil || original == nil {
		t.Fatal("original send was not claimed", err)
	}
	submitExecution(t, e, first, ExecutionEnded, ExecutionInterrupted)
	replacement := claimExecution(t, e, action, directory, material)
	submitExecution(t, e, replacement, ExecutionStarted, "")
	if claimed, err := e.ClaimTaskMessage(replacement.Ref, message.ID); err != nil || claimed == nil {
		t.Fatal("replacement did not receive unread original text", err)
	}
	if err := e.ConfirmTaskMessageRead(replacement.Ref, message.ID, fixtureObservation{}); err != nil {
		t.Fatal(err)
	}
	original.Status, original.Source, original.DeliveryID = taskMessageAccepted, "original native acceptance", "original-delivery"
	if err := e.RecordTaskMessage(*original, fixtureObservation{}); err != nil {
		t.Fatal("late original send receipt was not retained", err)
	}
	snapshot, err = e.Load()
	if err != nil {
		t.Fatal(err)
	}
	current := snapshot.State.TaskMessages[message.ID]
	history, found := current.Delivery(first.Ref)
	if !found || history.Status != taskMessageAccepted || history.Source != original.Source || history.Read || current.Execution != replacement.Ref || !current.Read {
		t.Fatal("late send changed the current recipient or fabricated its read", current, history)
	}
	before, err := os.ReadFile(filepath.Join(directory, "state.json"))
	if err != nil {
		t.Fatal(err)
	}
	store, err := persistence.NewStore(directory, persistence.Config{PackageDigest: "sha256:execution-package"})
	if err != nil {
		t.Fatal(err)
	}
	e, err = newFixtureEngine(store, e.cfg)
	if err != nil {
		t.Fatal(err)
	}
	if err := e.RecordTaskMessage(*original, fixtureObservation{}); err != nil {
		t.Fatal(err)
	}
	original.Status, original.Reason = taskMessageFailed, "later original invocation error"
	if err := e.RecordTaskMessage(*original, fixtureObservation{}); err != nil {
		t.Fatal(err)
	}
	after, err := os.ReadFile(filepath.Join(directory, "state.json"))
	if err != nil || !bytes.Equal(before, after) {
		t.Fatal("replayed or failed original delivery changed persisted message facts", err)
	}
}
