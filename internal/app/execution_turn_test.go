package app

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"testing"

	"formal-gates/internal/engine/definition"
	"formal-gates/internal/engine/review"
	"formal-gates/internal/engine/testkit"
	"formal-gates/internal/engine/workflow"
	"formal-gates/internal/host"
)

func TestExecutionTurnRetryRetainsItsWriterAndBusinessBudget(t *testing.T) {
	for name, abort := range map[string]bool{"sent back": false, "aborted": true} {
		t.Run(name, func(t *testing.T) { exerciseLiveTurnRetry(t, abort) })
	}
}

func exerciseLiveTurnRetry(t *testing.T, abort bool) {
	t.Helper()
	f, session := executionApplication(t, "zcode")
	ctx := context.Background()
	operation := onlyExecution(t, executionAdvance(t, f, session))
	if operation.Parent != "" {
		t.Fatal("turn callback fixture requires its independent runner")
	}
	started := executionStarted(t, operation)
	executionAdvance(t, f, session, executionEvent(t, started))
	dependencies := f.dependencies
	sourceReads := map[string]int{}
	dependencies.VerifyExecutionObservation = func(original workflow.ExecutionOperation, lookup workflow.ExecutionObservation, caller host.Call) (workflow.ExecutionObservation, error) {
		if original.Ref != operation.Ref || original.RequestDigest != operation.RequestDigest ||
			!bytes.Equal(original.Request, operation.Request) || !reflect.DeepEqual(original.Reference, started.Reference) || caller != (host.Call{}) {
			return workflow.ExecutionObservation{}, errors.New("turn source read lost the original live runner")
		}
		body, err := os.ReadFile(lookup.Source)
		if err != nil {
			return workflow.ExecutionObservation{}, err
		}
		var fact workflow.ExecutionObservation
		if err := json.Unmarshal(body, &fact); err != nil {
			return workflow.ExecutionObservation{}, err
		}
		if fact.Kind != lookup.Kind || fact.TurnID != lookup.TurnID || fact.RetryOf != lookup.RetryOf {
			return workflow.ExecutionObservation{}, errors.New("original turn source differs")
		}
		sourceReads[lookup.Source]++
		return fact, nil
	}
	admitted := map[string]workflow.ExecutionTurnClaim{}
	boundary := func(fact workflow.ExecutionObservation, want workflow.ExecutionTurnDisposition) {
		t.Helper()
		claim, ok := admitted[fact.Source]
		if !ok {
			var err error
			claim, err = dependencies.ExecutionTurnBoundary(ctx, operation.Directory, fact)
			if err != nil || sourceReads[fact.Source] != 1 || (claim != nil) != (fact.Kind == workflow.ExecutionTurnFailed) {
				t.Fatalf("turn %s was not read and admitted exactly once: %v", fact.TurnID, err)
			}
			admitted[fact.Source] = claim
		}
		if claim == nil {
			return
		}
		directive, err := claim()
		if err != nil || directive.Disposition != want {
			t.Fatalf("turn %s returned %+v, %v, want %s", fact.TurnID, directive, err, want)
		}
		if want == workflow.ExecutionTurnResume && (directive.RetryOf != fact.TurnID || directive.Reason != fact.Reason) {
			t.Fatalf("continuation lost its original error: %+v", directive)
		}
	}
	verifyState := func(failures int) (workflow.Attempt, uint64) {
		t.Helper()
		snapshot, err := f.engine.Load()
		if err != nil {
			t.Fatal(err)
		}
		attempt, execution, err := snapshot.State.Execution(operation.Ref)
		if err != nil || attempt.BusinessFailures != failures || attempt.Ended || len(attempt.Executions) != 1 ||
			attempt.Material == nil || *attempt.Material != operation.Material || !reflect.DeepEqual(execution.Observed, &started) {
			t.Fatalf("turn changed physical writer, signed material, or business budget: %+v %+v %v", attempt, execution, err)
		}
		return attempt, snapshot.Revision
	}
	writeTurn := func(kind workflow.ExecutionObservationKind, turn, retryOf string, class definition.FailureClass, reason string) workflow.ExecutionObservation {
		t.Helper()
		fact := workflow.ExecutionObservation{
			Ref: operation.Ref, RequestDigest: operation.RequestDigest, Reference: started.Reference,
			Kind: kind, TurnID: turn, RetryOf: retryOf, FailureClass: class, Reason: reason,
			Source: filepath.Join(operation.Directory, fmt.Sprintf("native-%s-%s.json", kind, turn)),
		}
		body, err := json.Marshal(fact)
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(fact.Source, body, 0600); err != nil {
			t.Fatal(err)
		}
		return fact
	}

	before, err := f.engine.Load()
	if err != nil {
		t.Fatal(err)
	}
	action := operation.Material.ActionID
	staged, err := testkit.NewReviewWorkerResultEvent("original-turn-semantics", action, operation.Provider, "sha256:original-turn-semantics",
		workflow.ReviewResultEvidence{Action: review.ProductReview, DispatchID: action, RequirementRevision: before.State.RequirementRevision(), Status: "PASS"})
	if err != nil {
		t.Fatal(err)
	}
	staged.Result.Execution = operation.Ref
	staged.Result.TurnID = "external"
	if result := executionAdvance(t, f, session, staged); result.Acceptance == nil || result.Acceptance.Status != "STAGED" {
		t.Fatal("original live review did not stage pending completion", result.Acceptance)
	}
	temporary := writeTurn(workflow.ExecutionTurnFailed, "external", "", definition.FailureTransientEngine, "provider service temporarily unavailable")
	change, err := f.PrepareControl(ControlInput{Request: workflow.ControlRequestRequirementChange})
	if err != nil {
		t.Fatal(err)
	}
	_, held, err := f.SubmitConversationControl(host.Call{}, change)
	if err != nil || held.PendingRequirementAsk == nil {
		t.Fatal("original requirement barrier was not installed", held.PendingRequirementAsk, err)
	}
	boundary(temporary, workflow.ExecutionTurnWait)
	_, waiting := verifyState(0)
	if err := os.Remove(temporary.Source); err != nil {
		t.Fatal(err)
	}
	boundary(temporary, workflow.ExecutionTurnWait)
	if _, replay := verifyState(0); replay != waiting || sourceReads[temporary.Source] != 1 {
		t.Fatal("an admitted failure was revalidated within the same continuation wait")
	}
	if claim, err := dependencies.ExecutionTurnBoundary(ctx, operation.Directory, temporary); !errors.Is(err, os.ErrNotExist) || claim != nil {
		t.Fatal("a fresh original-source callback bypassed source verification", err)
	}
	if !abort {
		if err := CheckInstallationUpgrade(f.root, f.runID); err != nil {
			t.Fatal(err)
		}
		next := advanceInstallation(t, f.admission)
		files, _, err := InstallationRebinding(InstallationRun{Root: f.root, RunID: f.runID}, []Admission{next})
		if err != nil {
			t.Fatal(err)
		}
		for path, body := range files {
			if err := os.WriteFile(path, body, 0600); err != nil {
				t.Fatal(err)
			}
		}
		if err := verifyAdmissionSnapshot(f.admission); !errors.Is(err, errStaleFencingToken) {
			t.Fatal("upgrade did not replace the previous write fence", err)
		}
		boundary(temporary, workflow.ExecutionTurnWait)
		f, err = dependencies.Open(f.root, f.runID)
		if err != nil || f.admission != next || sourceReads[temporary.Source] != 1 {
			t.Fatal("continuation did not retain the verified turn through the compatible rebound", err)
		}
	}
	keep, err := f.PrepareControl(ControlInput{Ask: askPosition(t, held, workflow.ControlRequestRequirementChange), Choice: "abort", Reason: "Keep the confirmed requirement"})
	if err != nil {
		t.Fatal(err)
	}
	if _, released, err := f.SubmitUserControl(host.Call{}, keep, func(value any) error {
		if !reflect.DeepEqual(value, keep) {
			t.Fatal("requirement confirmation lost its original request")
		}
		return nil
	}); err != nil || released.PendingRequirementAsk != nil {
		t.Fatal("original requirement barrier was not released", released.PendingRequirementAsk, err)
	}
	type claim struct {
		directive workflow.ExecutionTurnDirective
		err       error
	}
	claims := make(chan claim, 2)
	continuation := admitted[temporary.Source]
	for range 2 {
		go func() {
			next, err := continuation()
			claims <- claim{directive: next, err: err}
		}()
	}
	dispositions := map[workflow.ExecutionTurnDisposition]int{}
	for range 2 {
		result := <-claims
		if result.err != nil {
			t.Fatal(result.err)
		}
		dispositions[result.directive.Disposition]++
		if result.directive.Disposition == workflow.ExecutionTurnResume &&
			(result.directive.RetryOf != temporary.TurnID || result.directive.Reason != temporary.Reason) {
			t.Fatal("authorized external continuation lost its original error", result.directive)
		}
	}
	if dispositions[workflow.ExecutionTurnResume] != 1 || dispositions[workflow.ExecutionTurnAwaitReceipt] != 1 {
		t.Fatal("concurrent reads did not share one actual delivery", dispositions)
	}
	staged.ID = "stale-semantics-before-continuation-ack"
	if result := executionAdvance(t, f, session, staged); result.Acceptance == nil || result.Acceptance.Status != "OBSOLETE_RESULT" {
		t.Fatal("uncertain continuation admitted another result from its failed turn", result.Acceptance)
	}
	for failures := 1; failures <= definition.BusinessAttemptLimit; failures++ {
		next := fmt.Sprintf("business-%d", failures)
		boundary(writeTurn(workflow.ExecutionTurnStarted, next, temporary.TurnID, "", ""), "")
		boundary(temporary, workflow.ExecutionTurnAcknowledged)
		if failures == 1 {
			verifyState(0)
			staged.ID = "late-original-turn-semantics"
			if result := executionAdvance(t, f, session, staged); result.Acceptance == nil || result.Acceptance.Status != "OBSOLETE_RESULT" {
				t.Fatal("the failed turn's staged semantics were eligible after a new turn began", result.Acceptance)
			}
			nextResult := *staged.Result
			nextResult.TurnID = next
			fresh := workflow.Event{ID: "continuation-turn-semantics", Kind: workflow.KindWorkerResult, Result: &nextResult}
			if result := executionAdvance(t, f, session, fresh); result.Acceptance == nil || result.Acceptance.Status != "STAGED" {
				t.Fatal("identical semantics from the acknowledged new turn did not stage", result.Acceptance)
			}
		}
		temporary = writeTurn(workflow.ExecutionTurnFailed, next, "", definition.FailureAgentRecoverable, "native response schema invalid")
		want := workflow.ExecutionTurnResume
		if failures == definition.BusinessAttemptLimit {
			want = workflow.ExecutionTurnWait
		}
		boundary(temporary, want)
		verifyState(failures)
	}

	reopened, err := dependencies.Open(f.root, f.runID)
	if err != nil {
		t.Fatal(err)
	}
	f = reopened
	run, err := f.Show()
	if err != nil || len(run.PendingAsks) != 0 || run.Adjudication == nil || len(run.Adjudication.Work) != 1 || run.Adjudication.Work[0].Stopped.Reason != temporary.Reason {
		t.Fatal("live execution did not hand its failure to the main agent", run.PendingAsks, run.Adjudication, err)
	}
	boundary(temporary, workflow.ExecutionTurnWait)
	if _, rev := verifyState(definition.BusinessAttemptLimit); rev != run.Revision {
		t.Fatal("rereading the pending judgment changed state")
	}
	if abort {
		candidate, err := f.PrepareControl(ControlInput{Request: workflow.ControlAbort})
		if err != nil {
			t.Fatal(err)
		}
		if accepted, _, err := f.SubmitUserControl(host.Call{}, candidate, func(any) error { return nil }); err != nil || accepted.Status != "ACCEPTED" {
			t.Fatal("the user could not end the run while the judgment is pending", accepted, err)
		}
		var stops int
		for _, pending := range executionAdvance(t, f, session).Operations {
			if pending.Kind == workflow.ExecutionStop && pending.Ref == operation.Ref && pending.ControlRequestID != "" {
				stops++
			} else if pending.Kind != workflow.ExecutionObserve || pending.Ref != operation.Ref {
				t.Fatalf("abort dispatched %s for %s", pending.Kind, pending.Ref.ExecutionID)
			}
		}
		if stops != 1 {
			t.Fatal("abort did not target the original live writer once", stops)
		}
		boundary(temporary, workflow.ExecutionTurnInactive)
		verifyState(definition.BusinessAttemptLimit)
		return
	}
	judged, err := f.PrepareControl(ControlInput{Adjudication: &AdjudicationControl{Findings: []workflow.FindingJudgment{rule(workflow.FindingNew, "one additional turn in the original session")}}})
	if err != nil {
		t.Fatal(err)
	}
	for _, pending := range executionAdvance(t, f, session, judged.Event).Operations {
		if pending.Kind != workflow.ExecutionObserve || pending.Ref != operation.Ref {
			t.Fatalf("the judgment dispatched %s for %s", pending.Kind, pending.Ref.ExecutionID)
		}
	}
	boundary(temporary, workflow.ExecutionTurnResume)
	boundary(temporary, workflow.ExecutionTurnAwaitReceipt)
	if got, _ := verifyState(definition.BusinessAttemptLimit); got.MaxAttempts != definition.BusinessAttemptLimit+1 {
		t.Fatal("the judgment did not authorize one additional business turn", got.MaxAttempts)
	}
	terminal := started
	terminal.EventID, terminal.Source = "original-terminal", filepath.Join(operation.Directory, "original-terminal.json")
	terminal.Kind, terminal.Cause, terminal.TurnID = workflow.ExecutionEnded, workflow.ExecutionFailed, temporary.TurnID
	terminal.FailureClass, terminal.Reason = temporary.FailureClass, temporary.Reason
	executionAdvance(t, f, session, executionEvent(t, terminal))
	after, err := f.engine.Load()
	if err != nil {
		t.Fatal(err)
	}
	attempt, _, err := after.State.Execution(operation.Ref)
	if err != nil || !attempt.Ended || attempt.BusinessFailures != definition.BusinessAttemptLimit {
		t.Fatal("retiring an already counted native failure consumed the next allowance", attempt.BusinessFailures, err)
	}
}
