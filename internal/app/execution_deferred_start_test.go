package app

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"

	"formal-gates/internal/engine/testkit"
	"formal-gates/internal/engine/workflow"
	"formal-gates/internal/host"
)

func deferredStartFact(operation workflow.ExecutionOperation) workflow.ExecutionObservation {
	return workflow.ExecutionObservation{Ref: operation.Ref, RequestDigest: operation.RequestDigest,
		Kind: workflow.ExecutionStartDeferred, Operation: workflow.ExecutionStart, StartDelivery: operation.StartDelivery,
		Reason: "subagent limit reached (active child limit: 2)", EventID: fmt.Sprintf("%s:deferred:%d", operation.Ref.ExecutionID, operation.StartDelivery),
		Source: filepath.Join(operation.Directory, fmt.Sprintf("native-observation-start-%d.json", operation.StartDelivery))}
}

func TestDeferredStartReusesOriginalClaimAndSupersedesOldRefusal(t *testing.T) {
	f, session := executionApplication(t, host.DeepSeek, host.DeepSeek)
	original := onlyExecution(t, executionAdvance(t, f, session))
	if original.Kind != workflow.ExecutionStart || original.StartDelivery == 0 {
		t.Fatal("original native operation was not claimed", original)
	}
	oldEvent := executionEvent(t, deferredStartFact(original))
	if _, err := f.AdmitAndAdvance(context.Background(), Session{ObserveOnly: true}, oldEvent); err != nil {
		t.Fatal(err)
	}
	var available atomic.Bool
	var starts atomic.Int32
	started := make(chan workflow.ExecutionOperation, 1)
	session.Subscribe = true
	session.Perform = func(_ context.Context, next workflow.ExecutionOperation) (workflow.ExecutionObservation, error) {
		if next.Kind == workflow.ExecutionObserve {
			return executionStarted(t, original), nil
		}
		if next.Kind != workflow.ExecutionStart || next.Ref != original.Ref || next.Parent != original.Parent || next.Locator != original.Locator ||
			next.RequestDigest != original.RequestDigest || next.Material != original.Material || next.StartDelivery <= original.StartDelivery || !bytes.Equal(next.Request, original.Request) {
			return workflow.ExecutionObservation{}, fmt.Errorf("changed the original signed delivery: %+v", next)
		}
		starts.Add(1)
		if !available.Load() {
			return deferredStartFact(next), nil
		}
		started <- next
		return executionStarted(t, next), nil
	}
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	done := make(chan error, 1)
	go func() { _, err := f.AdmitAndAdvance(ctx, session); done <- err }()
	t.Cleanup(func() {
		cancel()
		if err := <-done; !errors.Is(err, context.Canceled) {
			t.Error("hosted consumer did not retain the original connection", err)
		}
	})
	var before workflow.Snapshot
	for {
		state, err := f.engine.Load()
		if err != nil {
			t.Fatal(err)
		}
		_, execution, err := state.State.Execution(original.Ref)
		if err != nil {
			t.Fatal(err)
		}
		if execution.Observed != nil && execution.Observed.Kind == workflow.ExecutionStartDeferred && execution.StartDelivery > original.StartDelivery {
			before = state
			break
		}
		select {
		case <-time.After(20 * time.Millisecond):
		case <-ctx.Done():
			t.Fatal("the reopened receiver did not reach the original capacity boundary", ctx.Err())
		}
	}
	const fullFor = 3 * time.Second
	time.Sleep(fullFor)
	full, err := f.engine.Load()
	if err != nil {
		t.Fatal(err)
	}
	t.Logf("capacity full for %s after the verified refusal: %d total Start operations and %d additional state revisions", fullFor, starts.Load(), full.Revision-before.Revision)
	if starts.Load() != 1 || full.Revision != before.Revision {
		t.Fatal("the hosted observer repeatedly claimed the known-full native start", starts.Load(), full.Revision-before.Revision)
	}
	available.Store(true)
	var next workflow.ExecutionOperation
	select {
	case next = <-started:
	case <-ctx.Done():
		t.Fatal("original capacity release did not allow its pending Start", ctx.Err())
	}
	for {
		state, err := f.engine.Load()
		if err != nil {
			t.Fatal(err)
		}
		attempt, execution, err := state.State.Execution(original.Ref)
		if err != nil {
			t.Fatal(err)
		}
		if execution.Reference.Provider != "" {
			if len(attempt.Executions) != 1 || attempt.BusinessFailures != 0 || execution.ClaimRevision != original.StartDelivery || execution.StartDelivery != next.StartDelivery {
				t.Fatal("capacity recovery changed the original attempt or claim", attempt, execution)
			}
			break
		}
		select {
		case <-time.After(20 * time.Millisecond):
		case <-ctx.Done():
			t.Fatal(ctx.Err())
		}
	}
	if _, _, changed, err := f.submit(oldEvent, "", false); err != nil || changed {
		t.Fatal("old authentic refusal did not replay without changing the current start", changed, err)
	}
	if saved, err := os.ReadFile(filepath.Join(original.Directory, "native-request.json")); err != nil || !bytes.Equal(saved, original.Request) {
		t.Fatal("original signed request changed", err)
	}
}

func TestDeferredStartPreservesOriginalParentAndConfirmedAbort(t *testing.T) {
	for _, inFlight := range []bool{false, true} {
		t.Run(fmt.Sprintf("start-delivered-%t", inFlight), func(t *testing.T) {
			ctx := context.Background()
			f, session := executionApplication(t, host.DeepSeek, host.DeepSeek)
			original := onlyExecution(t, executionAdvance(t, f, session))
			old := executionEvent(t, deferredStartFact(original))
			if _, err := f.AdmitAndAdvance(ctx, Session{ObserveOnly: true}, old); err != nil {
				t.Fatal(err)
			}
			wrong := session
			wrong.Parent = "sibling-parent"
			if result, err := f.AdmitAndAdvance(ctx, wrong); err != nil || len(result.Operations) != 0 {
				t.Fatal("a sibling received the original deferred start", result.Operations, err)
			}
			if inFlight {
				type reply struct {
					result AdvanceResult
					err    error
				}
				replies := make(chan reply, 2)
				for range 2 {
					reopened, err := f.dependencies.Open(f.Root(), f.runID)
					if err != nil {
						t.Fatal(err)
					}
					go func() {
						result, err := reopened.AdmitAndAdvance(ctx, session)
						replies <- reply{result, err}
					}()
				}
				starts := 0
				for range 2 {
					answer := <-replies
					if answer.err != nil {
						t.Fatal(answer.err)
					}
					for _, operation := range answer.result.Operations {
						if operation.Kind == workflow.ExecutionStart {
							starts++
							if operation.Ref != original.Ref || operation.StartDelivery <= original.StartDelivery || operation.RequestDigest != original.RequestDigest {
								t.Fatal("retry replaced the original signed duty", operation)
							}
						}
					}
				}
				if starts != 1 {
					t.Fatal("the same parent obtained more than one native Start delivery", starts)
				}
				if _, _, changed, err := f.submit(old, "", false); err != nil || changed {
					t.Fatal("original refusal replay reopened a start in flight", changed, err)
				}
			}
			ask := testkit.RequestEvent("capacity-abort", workflow.ControlAbort, workflow.AskOption{ID: "abort", Label: "Abort"})
			if _, _, _, err := f.submit(ask, "USER_INTERACTION", true); err != nil {
				t.Fatal(err)
			}
			freshness, err := f.Freshness(string(ask.ID))
			if err != nil {
				t.Fatal(err)
			}
			decision, err := workflow.NewDecideEvent("capacity-abort-confirmed", workflow.RequestID(ask.ID), freshness, "abort")
			if err != nil {
				t.Fatal(err)
			}
			if _, _, _, err := f.submit(decision, "USER_INTERACTION", true); err != nil {
				t.Fatal(err)
			}
			result, err := f.AdmitAndAdvance(ctx, session)
			if err != nil {
				t.Fatal(err)
			}
			stops := 0
			for _, operation := range result.Operations {
				if operation.Kind == workflow.ExecutionStart {
					t.Fatal("confirmed abort started the deferred execution", operation)
				}
				if operation.Kind == workflow.ExecutionStop && operation.Ref == original.Ref && operation.StopDelivery != 0 {
					stops++
				}
			}
			if inFlight && stops != 1 || !inFlight && (stops != 0 || result.Run.Status != "ABORTED") {
				t.Fatal("confirmed abort lost the actual native lifetime boundary", inFlight, stops, result.Run.Status, result.Blocked)
			}
		})
	}
}
