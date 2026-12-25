package app

import (
	"context"
	"errors"
	"sync"
	"testing"
	"time"

	"formal-gates/internal/engine/workflow"
	"formal-gates/internal/host"
)

func TestExecutionReceiverClaimsOnlyIssuedOperations(t *testing.T) {
	f, session := executionApplication(t, host.Codex)
	original := onlyExecution(t, executionAdvance(t, f, session))
	executionAdvance(t, f, session, executionEvent(t, executionStarted(t, original)))

	receipts := 0
	session.ReceiveOperations = func() bool {
		receipts++
		return true
	}
	advanceSession := func(current Session) AdvanceResult {
		t.Helper()
		result, err := f.AdmitAndAdvance(context.Background(), current)
		if err != nil {
			t.Fatal(err)
		}
		return result
	}
	advance := func(want int) []workflow.ExecutionOperation {
		t.Helper()
		receipts = 0
		operations := advanceSession(session).Operations
		if receipts != want || len(operations) != want {
			t.Fatalf("the original receiver owns %d replies for %d operations, expected %d", receipts, len(operations), want)
		}
		for _, operation := range operations {
			if operation.Ref != original.Ref || operation.Parent != original.Parent {
				t.Fatal("response changed original operation identity", operation)
			}
		}
		return operations
	}
	assertObserve := func() {
		t.Helper()
		if got := advance(1)[0]; got.Kind != workflow.ExecutionObserve {
			t.Fatal("expected original native observation", got.Kind)
		}
	}
	assertObserve()

	withdrawn, err := f.QueueWorkerMessage(1, "Original text withdrawn before delivery")
	if err != nil {
		t.Fatal(err)
	}
	if err := f.WithdrawWorkerMessages(1, []int{1}, "User withdrew this pending text"); err != nil {
		t.Fatal(err)
	}
	assertObserve()

	pending, err := f.QueueWorkerMessage(1, "Original text for the registered worker")
	if err != nil {
		t.Fatal(err)
	}
	withdrawnSession := session
	withdrawnSession.ReceiveOperations = func() bool { return false }
	if result := advanceSession(withdrawnSession); len(result.Operations) != 0 {
		t.Fatal("a withdrawn receiver got operations", result.Operations)
	}
	current, err := f.engine.Load()
	if err != nil || current.State.TaskMessages[pending.ID].Status != "PENDING" {
		t.Fatal("an unavailable foreground response claimed the message", err)
	}

	sent := false
	for _, operation := range advance(2) {
		switch operation.Kind {
		case workflow.ExecutionObserve:
		case workflow.ExecutionSend:
			if operation.MessageID != pending.ID || operation.Message != pending.Text {
				t.Fatal("send changed the original message", operation)
			}
			sent = true
		default:
			t.Fatal("unexpected native operation", operation.Kind)
		}
	}
	if !sent {
		t.Fatal("no matching native send after the original receiver accepted the call")
	}

	assertObserve()
	current, err = f.engine.Load()
	if err != nil {
		t.Fatal(err)
	}
	unknown := current.State.TaskMessages[pending.ID]
	retained := current.State.TaskMessages[withdrawn.ID]
	if unknown.Status != "UNKNOWN" || unknown.Read || unknown.Execution != original.Ref || unknown.Text != pending.Text ||
		retained.Status != "WITHDRAWN" || retained.Text != withdrawn.Text {
		t.Fatal("native acknowledgement loss or explicit withdrawal changed original message facts", unknown, retained)
	}
}

func TestObservationJoinsTheInteractionResultOfItsRequest(t *testing.T) {
	for _, urgent := range []bool{false, true} {
		t.Run(map[bool]string{false: "observe", true: "send"}[urgent], func(t *testing.T) {
			f, session := executionApplication(t, host.Codex)
			original := onlyExecution(t, executionAdvance(t, f, session))
			executionAdvance(t, f, session, executionEvent(t, executionStarted(t, original)))
			if urgent {
				if _, err := f.QueueWorkerMessage(1, "Original text for the registered worker"); err != nil {
					t.Fatal(err)
				}
			}
			question := errors.New("original question needs its body shown")
			received, released := make(chan struct{}), make(chan struct{})
			answered := make(chan AdvanceResult, 1)
			var receive sync.Once
			session.Subscribe, session.Requests = true, make(chan AdvanceRequest)
			session.ReceiveOperations = func() bool {
				receive.Do(func() { close(received) })
				return true
			}
			session.Interact = func(ctx context.Context, _ *Application, _ Run, _ func()) (bool, error) {
				select {
				case <-released:
					return false, question
				case <-ctx.Done():
					return false, ctx.Err()
				}
			}
			session.Respond = func(result AdvanceResult, _ error) { answered <- result }
			ctx, cancel := context.WithCancel(t.Context())
			done := make(chan struct{})
			go func() { defer close(done); _, _ = f.AdmitAndAdvance(ctx, session) }()
			t.Cleanup(func() { cancel(); <-done })
			<-received

			var result AdvanceResult
			select {
			case result = <-answered:
				if !urgent {
					t.Fatal("an observation answered the request before its question was checked", len(result.Operations))
				}
			case <-time.After(time.Second):
				if urgent {
					t.Fatal("a pending question withheld the original message")
				}
				close(released)
				result = <-answered
				if !errors.Is(result.InteractionErrors[f.runID], question) {
					t.Fatal("the reply lost the question it waited for", result.InteractionErrors)
				}
			}
			kinds := map[workflow.ExecutionOperationKind]int{}
			for _, operation := range result.Operations {
				kinds[operation.Kind]++
			}
			if kinds[workflow.ExecutionObserve] != 1 || (kinds[workflow.ExecutionSend] == 1) != urgent {
				t.Fatal("the reply lost its original operations", kinds)
			}
		})
	}
}
