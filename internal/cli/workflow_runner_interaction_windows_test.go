package cli

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"formal-gates/internal/engine/testkit"
	"formal-gates/internal/engine/workflow"
	"formal-gates/internal/harness"
	"formal-gates/internal/host"
)

// A runner's original protocol question retains its response while another
// native operation fails; cancelling that response leaves the question active.
func TestRunnerQuestionRetainsResponseDuringIndependentFailure(t *testing.T) {
	if testkit.RunNativePackageTest(t) {
		return
	}
	checkRunnerQuestionIndependentFailure(t, false)
}

func TestRunnerQuestionSurvivesForegroundCancellationAndIndependentFailure(t *testing.T) {
	if testkit.RunNativePackageTest(t) {
		return
	}
	checkRunnerQuestionIndependentFailure(t, true)
}

func checkRunnerQuestionIndependentFailure(t *testing.T, detach bool) {
	t.Helper()
	f, root, streams := workflowHostBoundaryFixture(t, true)
	t.Setenv("WORKFLOW_PENDING_NATIVE_QUESTION", "1")
	operation := workflowBoundaryStart(t, f, host.Devin)
	workflowBoundaryWait(t, func() bool {
		_, err := os.Stat(filepath.Join(operation.Directory, "interaction-pending.json"))
		return err == nil
	}, "original runner question")
	run, err := f.Show()
	if err != nil || len(run.PendingAsks) != 0 {
		t.Fatal("runner protocol question became an engine Ask", run.PendingAsks, err)
	}
	service, stop := context.WithCancel(context.Background())
	request, cancel := context.WithCancel(context.Background())
	defer cancel()
	var consumers sync.WaitGroup
	t.Cleanup(func() { stop(); consumers.Wait() })
	streams.Context, streams.consumerContext, streams.consumerWaits = request, service, &consumers
	streams.consumerRuns = &sync.Map{}
	streams.nativeCall = &host.Call{Provider: host.Codex, Session: os.Getenv("CODEX_THREAD_ID")}
	streams.nativeChildAvailable = func(provider string) bool { return provider == host.Codex }
	opened, answer := make(chan struct{}), make(chan struct{})
	failures := make(chan string, 8)
	streams.nativeChild = func(ctx context.Context, value any) (json.RawMessage, error) {
		current, ok := value.(workflow.ExecutionOperation)
		if !ok || current.Ref.Validate() != nil || current.Ref.RunID != run.RunID || current.Provider != host.Codex || current.Parent != streams.nativeCall.Session || current.RequestDigest == "" || current.Directory == "" {
			return nil, errors.New("original native operation identity differs")
		}
		select {
		case <-opened:
			err := fmt.Errorf("independent native %s unavailable for execution %s and request %s", current.Kind, current.Ref.ExecutionID, current.RequestDigest)
			select {
			case failures <- err.Error():
			default:
			}
			return nil, err
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}
	streams.confirmationChannel = host.ConfirmationElicitation
	streams.nativeConfirmation = func(ctx context.Context, scope string, value any) error {
		candidate, ok := value.(harness.NativeAnswerCandidate)
		if !ok || scope != f.Root()+"\x00"+run.RunID || candidate.Directory != operation.Directory || candidate.Pending["request_id"] != "peer-permission" {
			return errors.New("original question identity differs")
		}
		select {
		case <-opened:
			return errors.New("original question was repeated")
		default:
			close(opened)
		}
		select {
		case <-answer:
			return nil
		case <-ctx.Done():
			return ctx.Err()
		}
	}
	done := make(chan workflowOutcome, 1)
	go func() {
		value, err := consumeWorkflow(streams, f, root, run.RunID)
		done <- workflowOutcome{value, err}
	}()
	var failure string
	select {
	case failure = <-failures:
	case <-time.After(5 * time.Second):
		t.Fatal("independent native operation did not fail during the original question")
	}
	select {
	case returned := <-done:
		t.Fatal("independent error delivered an unanswered original question", returned.result.Boundary, returned.result.Blocked, returned.err)
	case <-time.After(1500 * time.Millisecond):
	}
	if detach {
		cancel()
		select {
		case returned := <-done:
			if !errors.Is(returned.err, context.Canceled) || returned.result.Boundary != workflowInterrupted {
				t.Fatal("foreground cancellation changed its boundary", returned.result.Boundary, returned.err)
			}
		case <-time.After(5 * time.Second):
			t.Fatal("foreground cancellation waited for the connection's question")
		}
	}
	close(answer)
	workflowBoundaryWait(t, func() bool {
		var consumed map[string]any
		return readJSONFileInto(filepath.Join(operation.Directory, "peer-answer-consumed.json"), &consumed) == nil && consumed["request_id"] == "peer-permission" && consumed["option"] == "allow-once"
	}, "original permission consumption")
	if detach {
		retry, stopRetry := context.WithTimeout(context.Background(), 5*time.Second)
		defer stopRetry()
		streams.Context = retry
		go func() {
			value, err := consumeWorkflow(streams, f, root, run.RunID)
			done <- workflowOutcome{value, err}
		}()
	}
	select {
	case returned := <-done:
		originalFailures := map[string]bool{failure: true}
		for len(failures) != 0 {
			originalFailures[<-failures] = true
		}
		found := false
		for _, reason := range returned.result.Blocked {
			found = found || originalFailures[reason]
		}
		alive := harness.NativeJobAlive(operation.Directory)
		if returned.err != nil || returned.result.Boundary != workflowBlocked || !found || service.Err() != nil || !alive {
			t.Fatal("answered question lost independent diagnosis or execution", returned.result.Boundary, returned.result.Blocked, returned.err, service.Err(), originalFailures, alive)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("original answer did not release its response")
	}
}
