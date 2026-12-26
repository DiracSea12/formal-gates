package app

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"sync/atomic"
	"testing"
	"time"

	"formal-gates/internal/atomicfile"
	"formal-gates/internal/engine/definition"
	developmentplan "formal-gates/internal/engine/plan"
	"formal-gates/internal/engine/review"
	"formal-gates/internal/engine/testkit"
	commandfixture "formal-gates/internal/engine/testkit/command"
	"formal-gates/internal/engine/workflow"
	"formal-gates/internal/host"
	"formal-gates/internal/settings"
)

func TestIdleSubscriberWaitsForOriginalInput(t *testing.T) {
	f, session := executionApplication(t, host.Codex)
	question := testkit.RequestEvent("external-user-question", workflow.ControlAbort, testkit.AbortOrKeepRunningOptions()...)
	if _, _, _, err := f.submit(question, "USER_INTERACTION", true); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(t.Context())
	advances, responses := make(chan struct{}, 1), make(chan AdvanceResult, 1)
	updated := make(chan Run, 1)
	replyDir := filepath.Join(t.TempDir(), "native-replies")
	replies := make(chan string, 1)
	session.Subscribe, session.ObserveOnly = true, true
	session.Caller.Session = "independent observer"
	session.InteractionInput = func(string, string) string { return replyDir }
	f.dependencies.VerifyController = func(call host.Call, _ settings.Values) (bool, error) {
		if call != session.Caller {
			t.Errorf("advance used another controller: %+v", call)
		}
		select {
		case advances <- struct{}{}:
		default:
		}
		return false, nil
	}
	session.Respond = func(result AdvanceResult, _ error) { responses <- result }
	session.Interact = func(_ context.Context, _ *Application, run Run, _ func()) (bool, error) {
		if len(run.PendingAsks) == 0 {
			select {
			case updated <- run:
			default:
			}
		}
		paths, err := OriginalPayloadPaths(replyDir)
		if err != nil {
			return false, err
		}
		if len(paths) == 1 {
			body, err := atomicfile.ReadFile(paths[0])
			if err != nil {
				return false, err
			}
			select {
			case replies <- string(body):
			default:
			}
		}
		return false, nil
	}
	done := make(chan struct{})
	go func() { defer close(done); _, _ = f.AdmitAndAdvance(ctx, session) }()
	defer func() { cancel(); <-done }()
	select {
	case first := <-responses:
		if len(first.Run.PendingAsks) != 1 {
			t.Fatal("subscriber did not read the original question", first.Run.PendingAsks)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("initial subscription did not respond")
	}
	<-advances
	// The first advance may commit setup facts; let its publication settle.
	time.Sleep(350 * time.Millisecond)
	select {
	case <-advances:
	default:
	}
	select {
	case <-advances:
		t.Fatal("idle subscription advanced an unchanged run")
	case <-time.After(750 * time.Millisecond):
	}
	other, _, err := f.openRelated(f.runID)
	if err != nil {
		t.Fatal(err)
	}
	candidate, err := other.PrepareControl(ControlInput{Ask: 1, Choice: "decline"})
	if err != nil {
		t.Fatal(err)
	}
	accepted, current, err := other.SubmitUserControl(host.Call{}, candidate, func(any) error { return nil })
	if err != nil || accepted.Status != "ACCEPTED" || len(current.PendingAsks) != 0 {
		t.Fatal("other application did not accept the original question", accepted, current.PendingAsks, err)
	}
	select {
	case run := <-updated:
		if run.Revision < current.Revision || len(run.PendingAsks) != 0 {
			t.Fatal("subscription did not consume the original accepted decision", run.Revision, run.PendingAsks)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("original durable change did not wake its subscriber")
	}
	const reply = `{"original":"reply saved before submission"}`
	if _, _, err := SaveOriginalPayload(replyDir, []byte(reply)); err != nil {
		t.Fatal(err)
	}
	select {
	case received := <-replies:
		if received != reply {
			t.Fatal("subscriber did not receive the original reply", received)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("publication of an original reply did not wake its subscriber")
	}
}

func TestSubscriberIgnoresRepliesItsInteractionRecorded(t *testing.T) {
	t.Run("settled", func(t *testing.T) {
		checkSubscriberReplies(t, nil)
	})
	t.Run("pending", func(t *testing.T) {
		checkSubscriberReplies(t, errors.New("original reply needs interpretation"))
	})
}

func checkSubscriberReplies(t *testing.T, interactionErr error) {
	f, session := executionApplication(t, host.Codex)
	if interactionErr != nil {
		operation := onlyExecution(t, executionAdvance(t, f, session))
		executionAdvance(t, f, session, executionEvent(t, executionStarted(t, operation)))
	}
	question := testkit.RequestEvent("external-user-question", workflow.ControlAbort, testkit.AbortOrKeepRunningOptions()...)
	if _, _, _, err := f.submit(question, "USER_INTERACTION", true); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(t.Context())
	replyDir := filepath.Join(t.TempDir(), "native-replies")
	recorded, external := make(chan uint64, 1), make(chan string, 1)
	session.Subscribe, session.ObserveOnly = true, interactionErr == nil
	session.InteractionInput = func(string, string) string { return replyDir }
	session.Respond = func(result AdvanceResult, err error) {
		if err != nil || result.InteractionErrors[f.runID] != interactionErr {
			t.Error("subscriber lost the original interaction result", result.InteractionErrors, err)
		}
	}
	var interactions atomic.Int32
	var recordedRevision atomic.Uint64
	// The directory already changes while another process stages its reply.
	var replying atomic.Bool
	session.Interact = func(_ context.Context, _ *Application, run Run, _ func()) (bool, error) {
		paths, err := OriginalPayloadPaths(replyDir)
		if err != nil {
			return false, err
		}
		if interactions.Add(1) == 1 {
			if _, _, err := SaveOriginalPayload(replyDir, []byte(`{"original":"cancelled form"}`)); err != nil {
				return false, err
			}
			recordedRevision.Store(run.Revision)
			recorded <- run.Revision
			return false, interactionErr
		}
		switch {
		case len(paths) == 2:
			body, err := atomicfile.ReadFile(paths[1])
			if err != nil {
				return false, err
			}
			select {
			case external <- string(body):
			default:
			}
		case !replying.Load() && run.Revision == recordedRevision.Load():
			t.Error("subscriber interacted again for the reply its own interaction recorded")
		}
		return false, nil
	}
	done := make(chan struct{})
	go func() { defer close(done); _, _ = f.AdmitAndAdvance(ctx, session) }()
	defer func() { cancel(); <-done }()
	select {
	case <-recorded:
	case <-time.After(5 * time.Second):
		t.Fatal("subscriber did not present the original question")
	}
	// Several polling intervals pass without any input from another process.
	time.Sleep(time.Second)
	const reply = `{"original":"reply from another host"}`
	replying.Store(true)
	if _, _, err := SaveOriginalPayload(replyDir, []byte(reply)); err != nil {
		t.Fatal(err)
	}
	select {
	case received := <-external:
		if received != reply {
			t.Fatal("subscriber did not read the original reply", received)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("reply from another process did not wake its subscriber")
	}
}

func TestSubscriptionDetectsAtomicReplacementWithUnchangedSizeAndTime(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "original.json")
	staged := filepath.Join(dir, "staged.json")
	stamp := time.Unix(1700000000, 0)
	for path, body := range map[string]string{path: "first", staged: "other"} {
		if err := os.WriteFile(path, []byte(body), 0600); err != nil {
			t.Fatal(err)
		}
		if err := os.Chtimes(path, stamp, stamp); err != nil {
			t.Fatal(err)
		}
	}
	files := subscriptionFiles{}
	if files.changed(path) || files.changed(path) {
		t.Fatal("original file produced a change before replacement")
	}
	before := files[path]
	if err := atomicfile.Replace(staged, path); err != nil {
		t.Fatal(err)
	}
	if !files.changed(path) || files.changed(path) {
		t.Fatal("atomic replacement did not produce exactly one wake")
	}
	after := files[path]
	if before.Size() != after.Size() || !before.ModTime().Equal(after.ModTime()) {
		t.Fatal("replacement did not retain size and timestamp")
	}
}

func TestConnectionReportsDutiesToOriginalRequests(t *testing.T) {
	f, native := executionApplication(t, host.Codex)
	operation := onlyExecution(t, executionAdvance(t, f, native))
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	requests := make(chan AdvanceRequest)
	newRequest := func() (Session, chan []string, chan AdvanceResult) {
		duties, response := make(chan []string, 2), make(chan AdvanceResult, 1)
		return Session{ObserveOnly: true,
			ReportDuties: func(_ string, names []string) { duties <- names },
			Respond:      func(result AdvanceResult, _ error) { response <- result },
		}, duties, response
	}
	first, initial, initialResponse := newRequest()
	first.Subscribe, first.Requests = true, requests
	done := make(chan struct{})
	go func() { defer close(done); _, _ = f.AdmitAndAdvance(ctx, first) }()
	defer func() { cancel(); <-done }()
	check := func(duties <-chan []string, response <-chan AdvanceResult) {
		t.Helper()
		select {
		case run := <-response:
			select {
			case got := <-duties:
				if !reflect.DeepEqual(got, []string{"产品审"}) || run.Run.RunID != operation.Ref.RunID {
					t.Fatal("progress changed the issued duty or request scope", got, run.Run.RunID)
				}
			default:
				t.Fatal("original request received no duties before its response")
			}
		case <-ctx.Done():
			t.Fatal("original request did not return", ctx.Err())
		}
	}
	check(initial, initialResponse)
	later, resumed, resumedResponse := newRequest()
	select {
	case requests <- AdvanceRequest{Owner: f, Session: later}:
	case <-ctx.Done():
		t.Fatal("original connection did not accept the later request", ctx.Err())
	}
	check(resumed, resumedResponse)
	select {
	case got := <-initial:
		t.Fatal("later request rewrote completed request's duties", got)
	default:
	}
}

func TestConnectionResponseWaitsForItsChecksAndActualInputs(t *testing.T) {
	for _, nativeInput := range []bool{false, true} {
		t.Run(map[bool]string{false: "periodic-check", true: "native-input"}[nativeInput], func(t *testing.T) {
			f, session := executionApplication(t, host.Codex)
			operation := onlyExecution(t, executionAdvance(t, f, session))
			started := executionStarted(t, operation)
			executionAdvance(t, f, session, executionEvent(t, started))
			ctx, cancel := context.WithCancel(t.Context())
			responses := make(chan AdvanceResult, 1)
			rechecking, answer := make(chan struct{}), make(chan struct{})
			releaseFailure, observedAgain := make(chan struct{}), make(chan struct{})
			var checks, observations atomic.Int32
			var checkedRevision uint64
			session.Subscribe = true
			session.Perform = func(ctx context.Context, input workflow.ExecutionOperation) (workflow.ExecutionObservation, error) {
				expected := operation
				expected.Kind, expected.Reference = workflow.ExecutionObserve, started.Reference
				if !reflect.DeepEqual(input, expected) {
					t.Error("connection changed its original execution observation", input)
				}
				if observations.Add(1) == 1 {
					select {
					case <-releaseFailure:
						return workflow.ExecutionObservation{}, errors.New("original execution cannot be observed")
					case <-ctx.Done():
						return workflow.ExecutionObservation{}, ctx.Err()
					}
				}
				close(observedAgain)
				<-ctx.Done()
				return workflow.ExecutionObservation{}, ctx.Err()
			}
			session.Interact = func(interaction context.Context, _ *Application, current Run, hold func()) (bool, error) {
				if current.RunID != operation.Ref.RunID {
					t.Error("interaction changed its original owner", current.RunID)
				}
				if checks.Add(1) == 1 {
					checkedRevision = current.Revision
					return false, nil
				}
				if current.Revision != checkedRevision {
					t.Error("periodic check did not retain the original workflow revision", checkedRevision, current.Revision)
				}
				if nativeInput {
					hold()
				}
				close(rechecking)
				select {
				case <-answer:
					return false, errors.New("original late input requires interpretation")
				case <-interaction.Done():
					return false, interaction.Err()
				}
			}
			session.Respond = func(result AdvanceResult, _ error) {
				responses <- result
			}
			done := make(chan struct{})
			go func() { defer close(done); _, _ = f.AdmitAndAdvance(ctx, session) }()
			t.Cleanup(func() { cancel(); <-done })
			select {
			case <-rechecking:
			case <-time.After(5 * time.Second):
				t.Fatal("same-revision periodic check did not follow the original completed check")
			}
			close(releaseFailure)
			select {
			case <-observedAgain:
			case <-time.After(5 * time.Second):
				t.Fatal("periodic interaction blocked the next observation after the original failure")
			}
			if !nativeInput {
				select {
				case result := <-responses:
					if result.Blocked[operation.Ref.ExecutionID] != "original execution cannot be observed" {
						t.Fatal("original response changed its execution failure", result.Blocked)
					}
				case <-time.After(5 * time.Second):
					t.Fatal("completed original check was reopened by a later periodic check")
				}
				return
			}
			select {
			case result := <-responses:
				t.Fatal("original response returned before its actual native input", result)
			default:
			}
			close(answer)
			select {
			case result := <-responses:
				if err := result.InteractionErrors[f.runID]; err == nil || err.Error() != "original late input requires interpretation" || result.Blocked[operation.Ref.ExecutionID] != "original execution cannot be observed" {
					t.Fatal("original response lost its input or execution diagnostic", result.InteractionErrors, result.Blocked)
				}
			case <-time.After(5 * time.Second):
				t.Fatal("original response did not follow its native input completion")
			}

		})
	}
}

func TestConnectionReturnsOriginalBatchAndRetainsQuestion(t *testing.T) {
	f, session := executionApplication(t, host.Codex)
	operation := onlyExecution(t, executionAdvance(t, f, session))
	executionAdvance(t, f, session, executionEvent(t, executionStarted(t, operation)))
	message, err := f.QueueWorkerMessage(1, "Keep the original task context")
	if err != nil {
		t.Fatal(err)
	}
	question := testkit.RequestEvent("original-user-question", workflow.ControlAbort, testkit.AbortOrKeepRunningOptions()...)
	if _, _, _, err := f.submit(question, "USER_INTERACTION", true); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	requests := make(chan AdvanceRequest)
	responses := make(chan AdvanceResult, 2)
	opened, answer, accepted := make(chan struct{}), make(chan struct{}), make(chan error, 1)
	var forms atomic.Int32
	session.Subscribe, session.Requests = true, requests
	session.Respond = func(result AdvanceResult, _ error) { responses <- result }
	session.Interact = func(interaction context.Context, owner *Application, current Run, hold func()) (bool, error) {
		if len(current.PendingAsks) == 0 {
			return false, nil
		}
		if len(current.PendingAsks) != 1 || current.PendingAsks[0].RequestID != "original-user-question" || forms.Add(1) != 1 {
			return false, errors.New("interaction changed or repeated the original question")
		}
		hold()
		close(opened)
		select {
		case <-answer:
		case <-interaction.Done():
			accepted <- interaction.Err()
			return false, interaction.Err()
		}
		candidate, err := owner.PrepareControl(ControlInput{Ask: 1, Choice: "decline"})
		if err == nil {
			_, _, err = owner.SubmitUserControl(host.Call{}, candidate, func(any) error { return nil })
		}
		accepted <- err
		return err == nil, err
	}
	done := make(chan struct{})
	go func() { defer close(done); _, _ = f.AdmitAndAdvance(ctx, session) }()
	t.Cleanup(func() { cancel(); <-done })
	select {
	case <-opened:
	case <-time.After(5 * time.Second):
		t.Fatal("original question did not open")
	}
	select {
	case result := <-responses:
		if len(result.Operations) != 2 || len(result.Run.PendingAsks) != 1 || result.Run.PendingAsks[0].RequestID != "original-user-question" {
			t.Fatal("operation batch changed its original question or lost part of its responsibility", result.Operations, result.Run.PendingAsks)
		}
		seen := map[workflow.ExecutionOperationKind]bool{}
		for _, item := range result.Operations {
			if item.Ref != operation.Ref || item.RequestDigest != operation.RequestDigest || item.Material != operation.Material || seen[item.Kind] {
				t.Fatal("operation batch changed its original execution or repeated an operation", item)
			}
			seen[item.Kind] = true
			if item.Kind == workflow.ExecutionSend && (item.MessageID != message.ID || item.Message != message.Text) {
				t.Fatal("operation batch changed the original supplementary message", item)
			}
		}
		if !seen[workflow.ExecutionObserve] || !seen[workflow.ExecutionSend] {
			t.Fatal("operation batch omitted an original operation", seen)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("the original question withheld an owned operation batch")
	}
	select {
	case err := <-accepted:
		t.Fatal("returning an operation batch ended its unanswered original question", err)
	default:
	}
	close(answer)
	select {
	case err := <-accepted:
		if err != nil {
			t.Fatal("original connection could not accept the original answer", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("original answer did not reach the application")
	}
	requests <- AdvanceRequest{Owner: f, Session: Session{ObserveOnly: true, Respond: func(result AdvanceResult, _ error) { responses <- result }}}
	select {
	case result := <-responses:
		if len(result.Run.PendingAsks) != 0 || len(result.Operations) != 0 || forms.Load() != 1 {
			t.Fatal("subsequent observation repeated the original question or operation batch", result.Run.PendingAsks, result.Operations, forms.Load())
		}
	case <-time.After(5 * time.Second):
		t.Fatal("original connection did not observe its accepted answer")
	}
}

func TestConnectionWithdrawnReceiverLeavesStartForNextRequest(t *testing.T) {
	f, session := executionApplication(t, host.Codex)
	ctx, cancel := context.WithCancel(context.Background())
	requests := make(chan AdvanceRequest)
	opened := make(chan struct{})
	originalResponse := make(chan AdvanceResult, 1)
	var declines atomic.Int32
	session.Subscribe, session.Requests = true, requests
	session.ReceiveOperations = func() bool { declines.Add(1); return false }
	session.Respond = func(result AdvanceResult, _ error) { originalResponse <- result }
	session.Interact = func(interaction context.Context, _ *Application, _ Run, hold func()) (bool, error) {
		hold()
		close(opened)
		<-interaction.Done()
		return false, interaction.Err()
	}
	done := make(chan struct{})
	go func() { defer close(done); _, _ = f.AdmitAndAdvance(ctx, session) }()
	t.Cleanup(func() { cancel(); <-done })
	select {
	case <-opened:
	case <-time.After(5 * time.Second):
		t.Fatal("original connection did not retain its question after receiver withdrawal")
	}
	if declines.Load() == 0 {
		t.Fatal("original request did not decline operation responsibility")
	}
	before, err := f.Show()
	if err != nil {
		t.Fatal(err)
	}
	var reserved workflow.ExecutionRef
	for _, attempt := range before.Attempts {
		for _, execution := range attempt.Executions {
			if execution.ClaimRevision != 0 {
				t.Fatal("withdrawn receiver claimed native Start")
			}
			reserved = workflow.ExecutionRef{RunID: before.RunID, Task: attempt.Task, Generation: attempt.Generation, AttemptID: attempt.ID, ExecutionID: execution.ID}
		}
	}
	responses := make(chan AdvanceResult, 1)
	requests <- AdvanceRequest{Owner: f, Session: Session{Provider: session.Provider, Parent: session.Parent, Caller: session.Caller, ReceiveOperations: func() bool { return true }, Respond: func(result AdvanceResult, _ error) { responses <- result }}}
	select {
	case result := <-responses:
		if len(result.Operations) != 1 || result.Operations[0].Kind != workflow.ExecutionStart || result.Operations[0].Ref != reserved {
			t.Fatal("withdrawn receiver withheld the original Start from its next receiver", result.Operations, reserved)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("next receiver could not receive the reserved original Start")
	}
	if declines.Load() != 1 {
		t.Fatal("connection retried a withdrawn operation receiver", declines.Load())
	}
	select {
	case result := <-originalResponse:
		t.Fatal("next operation receiver ended the original unanswered question", result)
	default:
	}
}

func TestConnectionRequestsKeepOriginalInputsWhileFormWaits(t *testing.T) {
	f, session := executionApplication(t, host.Codex)
	operation := onlyExecution(t, executionAdvance(t, f, session))
	started := executionStarted(t, operation)
	executionAdvance(t, f, session, executionEvent(t, started))
	ctx, cancel := context.WithCancel(context.Background())
	requests := make(chan AdvanceRequest)
	opened, release := make(chan struct{}), make(chan struct{})
	contexts := make(chan string, 2)
	latest := make(chan string, 8)
	session.Subscribe, session.Requests = true, requests
	session.Perform = func(context.Context, workflow.ExecutionOperation) (workflow.ExecutionObservation, error) {
		fact := started
		fact.Kind, fact.EventID = workflow.ExecutionRunning, "observed-running"
		return fact, nil
	}
	session.Interact = func(ctx context.Context, _ *Application, _ Run, hold func()) (bool, error) {
		hold()
		close(opened)
		select {
		case <-release:
			return false, errors.New("original form cancelled")
		case <-ctx.Done():
			return false, ctx.Err()
		}
	}
	session.Respond = func(result AdvanceResult, _ error) {
		if err := result.InteractionErrors[f.runID]; err != nil {
			select {
			case latest <- err.Error():
			default:
			}
		}
	}
	done := make(chan error, 1)
	go func() { _, err := f.AdmitAndAdvance(ctx, session); done <- err }()
	defer func() { cancel(); <-done }()
	select {
	case <-opened:
	case <-time.After(5 * time.Second):
		t.Fatal("original form did not open")
	}
	for _, id := range []string{"first-input", "second-input"} {
		fact := started
		fact.Kind, fact.EventID = workflow.ExecutionRunning, id
		// The program still reads the log of the observation in progress.
		fact.Source = filepath.Join(filepath.Dir(started.Source), id+".jsonl")
		event := executionEvent(t, fact)
		current := session
		current.ClaimOnly = true
		current.Interact = func(context.Context, *Application, Run, func()) (bool, error) {
			contexts <- id
			return false, errors.New(id)
		}
		reply := make(chan AdvanceResult, 1)
		current.Respond = func(result AdvanceResult, err error) {
			if err != nil {
				t.Error(err)
			}
			reply <- result
		}
		requests <- AdvanceRequest{Owner: f, Session: current, Events: []workflow.Event{event}}
		select {
		case result := <-reply:
			if result.Run.RunID != f.runID || result.Acceptance == nil || result.Acceptance.EventID != string(event.ID) || result.Acceptance.Status != "ACCEPTED" {
				t.Fatal("request lost its original target or acceptance", result.Acceptance)
			}
		case <-time.After(5 * time.Second):
			t.Fatal("original form blocked a native event's admission")
		}
	}
	select {
	case id := <-contexts:
		t.Fatal("new input replaced the original in-flight form", id)
	default:
	}
	close(release)
	for _, want := range []string{"first-input", "second-input"} {
		select {
		case got := <-contexts:
			if got != want {
				t.Fatal("original call contexts were overwritten", got, want)
			}
		case <-time.After(5 * time.Second):
			t.Fatal("original input was not consumed", want)
		}
	}
	for {
		select {
		case reason := <-latest:
			if reason == "second-input" {
				return
			}
		case <-time.After(5 * time.Second):
			t.Fatal("old form error replaced the current input's feedback")
		}
	}
}

func TestConnectionObserverKeepsWaitingRequestInteractionResult(t *testing.T) {
	f, session := executionApplication(t, host.Codex)
	operation := onlyExecution(t, executionAdvance(t, f, session))
	executionAdvance(t, f, session, executionEvent(t, executionStarted(t, operation)))
	ctx, cancel := context.WithCancel(context.Background())
	requests := make(chan AdvanceRequest)
	opened, release := make(chan struct{}), make(chan struct{})
	session.Subscribe, session.Requests = true, requests
	session.Perform = func(ctx context.Context, _ workflow.ExecutionOperation) (workflow.ExecutionObservation, error) {
		<-ctx.Done()
		return workflow.ExecutionObservation{}, ctx.Err()
	}
	session.Interact = func(ctx context.Context, _ *Application, _ Run, _ func()) (bool, error) {
		close(opened)
		select {
		case <-release:
			return false, errors.New("original form cancelled")
		case <-ctx.Done():
			return false, ctx.Err()
		}
	}
	responses := make(chan AdvanceResult, 1)
	session.Respond = func(result AdvanceResult, _ error) { responses <- result }
	done := make(chan error, 1)
	go func() { _, err := f.AdmitAndAdvance(ctx, session); done <- err }()
	defer func() { cancel(); <-done }()
	select {
	case <-opened:
	case <-time.After(5 * time.Second):
		t.Fatal("original form did not open")
	}

	// An observer queued behind the waiting request is answered at once and
	// cannot serve the run after the original interaction settles.
	snapshot := make(chan AdvanceResult, 1)
	requests <- AdvanceRequest{Owner: f, Session: Session{ObserveOnly: true, Respond: func(result AdvanceResult, _ error) { snapshot <- result }}}
	select {
	case <-snapshot:
	case <-time.After(5 * time.Second):
		t.Fatal("original form delayed a snapshot request")
	}
	select {
	case result := <-responses:
		t.Fatal("original request returned before its interaction settled", result.InteractionErrors)
	default:
	}

	close(release)
	select {
	case result := <-responses:
		if err := result.InteractionErrors[f.runID]; err == nil || err.Error() != "original form cancelled" {
			t.Fatal("original request lost its own interaction result", result.InteractionErrors)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("observer erased the waiting request's interaction result")
	}
}

func TestConnectionLastReportWaitsForRecoveryCheck(t *testing.T) {
	for _, waiting := range []bool{false, true} {
		t.Run(map[bool]string{false: "checking", true: "waiting-for-user"}[waiting], func(t *testing.T) {
			f, session := executionApplication(t, host.Codex)
			op := onlyExecution(t, executionAdvance(t, f, session))
			started := executionStarted(t, op)
			executionAdvance(t, f, session, executionEvent(t, started))
			ctx, cancel := context.WithCancel(t.Context())
			requests := make(chan AdvanceRequest)
			checking, release := make(chan struct{}), make(chan struct{})
			session.Subscribe, session.Requests, session.ClaimOnly = true, requests, true
			session.Respond = func(AdvanceResult, error) {}
			session.Interact = func(ctx context.Context, _ *Application, _ Run, hold func()) (bool, error) {
				if waiting {
					hold()
				}
				close(checking)
				select {
				case <-release:
					return false, nil
				case <-ctx.Done():
					return false, ctx.Err()
				}
			}
			done := make(chan struct{})
			go func() {
				defer close(done)
				_, _ = f.AdmitAndAdvance(ctx, session)
			}()
			defer func() {
				cancel()
				<-done
			}()
			<-checking

			ended := started
			ended.Kind, ended.Cause, ended.EventID = workflow.ExecutionEnded, workflow.ExecutionFailed, "failed"
			ended.FailureClass, ended.Reason = definition.FailureUserActionRequired, "Choose how to recover this worker"
			feedback := errors.New(ended.Reason)
			replies := make(chan AdvanceResult, 1)
			report := session
			report.Interact = func(_ context.Context, _ *Application, run Run, _ func()) (bool, error) {
				if len(run.RecoveryRecords) != 1 || run.RecoveryRecords[0].AttemptID != op.Ref.AttemptID {
					return false, errors.New("recovery check lost the failed execution")
				}
				return false, feedback
			}
			report.Respond = func(result AdvanceResult, _ error) { replies <- result }
			requests <- AdvanceRequest{Owner: f, Session: report, Events: []workflow.Event{executionEvent(t, ended)}}

			// The observer runs after the consumer has tried to answer the report.
			snapshot := make(chan AdvanceResult, 1)
			observer := Session{ObserveOnly: true}
			observer.Respond = func(result AdvanceResult, _ error) { snapshot <- result }
			requests <- AdvanceRequest{Owner: f, Session: observer}
			if current := <-snapshot; current.Boundary() != "ASK" || len(current.Run.PendingAsks) != 1 {
				t.Fatal("failure did not reach the recovery question", current.Boundary())
			}
			select {
			case result := <-replies:
				t.Fatal("report returned before its recovery check", result.Boundary(), result.InteractionErrors)
			default:
			}
			close(release)
			result := <-replies
			if result.Acceptance == nil || result.Acceptance.Status != "ACCEPTED" || result.Boundary() != "ASK" || result.InteractionErrors[f.runID] != feedback {
				t.Fatal("report lost its recovery feedback", result.Boundary(), result.InteractionErrors)
			}
			if result.Silent {
				t.Fatal("the only caller withheld the recovery question from its parent")
			}
		})
	}
}

// The previous caller is still checking the parent when both children
// receive input. Only the two new calls can deliver the parent's next question.
func TestConnectionDeliversParentDecisionToBothChildRequests(t *testing.T) {
	requireEndToEnd(t)
	parent := plannedSplitMaster(t).f
	ctx, cancel := context.WithCancel(t.Context())
	requests := make(chan AdvanceRequest)
	initial := make(chan AdvanceResult, 1)
	checking, release := make(chan struct{}), make(chan struct{})
	previous := Session{Subscribe: true, Requests: requests, ClaimOnly: true}
	previous.Respond = func(result AdvanceResult, _ error) { initial <- result }
	previous.Interact = func(ctx context.Context, _ *Application, run Run, _ func()) (bool, error) {
		if run.RunID == parent.runID && len(run.PendingAsks) == 0 {
			close(checking)
			select {
			case <-release:
			case <-ctx.Done():
			}
		}
		return false, nil
	}
	done := make(chan struct{})
	go func() {
		defer close(done)
		_, _ = parent.AdmitAndAdvance(ctx, previous)
	}()
	defer func() { cancel(); <-done }()
	start := <-initial
	if len(start.Children) != 2 || len(start.Run.PendingAsks) != 0 {
		t.Fatal("expected two children and no parent question", start.Run.PendingAsks, start.Blocked)
	}
	<-checking

	feedback := errors.New("display the parent's original question")
	answered := make(chan struct{})
	replies := make(chan AdvanceResult, 2)
	for id := range start.Children {
		child, err := testDependencies().Open(parent.root, id)
		if err != nil {
			t.Fatal(err)
		}
		opened := make(chan struct{})
		call := Session{InteractionRun: id}
		call.Respond = func(result AdvanceResult, _ error) { replies <- result }
		call.Interact = func(ctx context.Context, _ *Application, run Run, hold func()) (bool, error) {
			switch run.RunID {
			case id:
				hold()
				close(opened)
				select {
				case <-answered:
				case <-ctx.Done():
				}
			case parent.runID:
				if len(run.PendingAsks) == 1 && run.PendingAsks[0].Control == workflow.ControlAbort {
					return false, feedback
				}
			}
			return false, nil
		}
		requests <- AdvanceRequest{Owner: child, Session: call}
		select {
		case <-opened:
		case reply := <-replies:
			t.Fatal("drive returned before the child's input", reply.Boundary())
		}
	}
	question := testkit.RequestEvent("parent-question", workflow.ControlAbort, testkit.AbortOrKeepRunningOptions()...)
	if _, _, _, err := parent.submit(question, "USER_INTERACTION", true); err != nil {
		t.Fatal(err)
	}
	snapshot := make(chan AdvanceResult, 1)
	observer := Session{ObserveOnly: true, Respond: func(result AdvanceResult, _ error) { snapshot <- result }}
	requests <- AdvanceRequest{Owner: parent, Session: observer}
	current := <-snapshot
	if len(current.Run.PendingAsks) != 1 || current.Run.PendingAsks[0].Control != workflow.ControlAbort {
		t.Fatal("parent question was not issued during the check", current.Run.PendingAsks)
	}
	close(release)
	close(answered)
	for range start.Children {
		result := <-replies
		if len(result.Run.PendingAsks) != 1 || result.Run.PendingAsks[0].RequestID != current.Run.PendingAsks[0].RequestID ||
			result.InteractionErrors[parent.runID] != feedback {
			t.Error("child request lost the parent question's display", result.Boundary(), result.InteractionErrors)
		}
	}
}

func TestConnectionDisplayCallbackWaitsToServeItsOwnInteraction(t *testing.T) {
	f, session := executionApplication(t, host.Codex)
	operation := onlyExecution(t, executionAdvance(t, f, session))
	executionAdvance(t, f, session, executionEvent(t, executionStarted(t, operation)))
	ctx, cancel := context.WithCancel(context.Background())
	requests := make(chan AdvanceRequest)
	preparing, release := make(chan struct{}), make(chan struct{})
	session.Subscribe, session.Requests = true, requests
	session.Perform = func(ctx context.Context, _ workflow.ExecutionOperation) (workflow.ExecutionObservation, error) {
		<-ctx.Done()
		return workflow.ExecutionObservation{}, ctx.Err()
	}
	session.Interact = func(ctx context.Context, _ *Application, _ Run, _ func()) (bool, error) {
		close(preparing)
		select {
		case <-release:
			return false, errors.New("display delivered by the original connection")
		case <-ctx.Done():
			return false, ctx.Err()
		}
	}
	session.Respond = func(AdvanceResult, error) {}
	done := make(chan error, 1)
	go func() { _, err := f.AdmitAndAdvance(ctx, session); done <- err }()
	defer func() { cancel(); <-done }()
	select {
	case <-preparing:
	case <-time.After(5 * time.Second):
		t.Fatal("background interaction did not start preparing its display")
	}

	callback := session
	callback.InteractionRun = f.RunID()
	interacted := make(chan Run, 1)
	callback.Interact = func(_ context.Context, _ *Application, current Run, _ func()) (bool, error) {
		interacted <- current
		return false, errors.New("original form cancelled")
	}
	replies := make(chan AdvanceResult, 1)
	callback.Respond = func(result AdvanceResult, _ error) { replies <- result }
	requests <- AdvanceRequest{Owner: f, Session: callback}

	// A snapshot request is admitted only once the consumer has answered
	// everything the callback's arrival made answerable.
	snapshot := make(chan AdvanceResult, 1)
	requests <- AdvanceRequest{Owner: f, Session: Session{ObserveOnly: true, Respond: func(result AdvanceResult, _ error) { snapshot <- result }}}
	select {
	case result := <-snapshot:
		if result.Run.RunID != f.runID {
			t.Fatal("snapshot request lost its original run", result.Run.RunID)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("running interaction delayed a snapshot request")
	}
	select {
	case result := <-replies:
		t.Fatal("display callback returned before its own interaction", result.InteractionErrors)
	case <-interacted:
		t.Fatal("display callback interacted while another interaction held its run")
	default:
	}

	close(release)
	select {
	case current := <-interacted:
		if current.RunID != f.runID {
			t.Fatal("display callback interacted with another run", current.RunID)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("display callback did not serve its run after the background interaction")
	}
	select {
	case result := <-replies:
		if err := result.InteractionErrors[f.runID]; err == nil || err.Error() != "original form cancelled" {
			t.Fatal("display callback did not return its own interaction", result.InteractionErrors)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("display callback was not answered after its own interaction")
	}
}

func TestConnectionKeepsOriginalFormResponseAcrossObservationFailure(t *testing.T) {
	f, session := executionApplication(t, host.Codex)
	operation := onlyExecution(t, executionAdvance(t, f, session))
	executionAdvance(t, f, session, executionEvent(t, executionStarted(t, operation)))
	question := testkit.RequestEvent("original-user-question", workflow.ControlAbort, testkit.AbortOrKeepRunningOptions()...)
	if _, _, _, err := f.submit(question, "USER_INTERACTION", true); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	opened, release, failed, retried := make(chan struct{}), make(chan struct{}), make(chan struct{}), make(chan struct{})
	responses := make(chan AdvanceResult, 1)
	session.Subscribe = true
	session.Perform = func(ctx context.Context, _ workflow.ExecutionOperation) (workflow.ExecutionObservation, error) {
		select {
		case <-opened:
		case <-ctx.Done():
			return workflow.ExecutionObservation{}, ctx.Err()
		}
		select {
		case <-failed:
			close(retried)
			<-ctx.Done()
			return workflow.ExecutionObservation{}, ctx.Err()
		default:
			close(failed)
		}
		return workflow.ExecutionObservation{}, errors.New("original observation unavailable")
	}
	session.Interact = func(ctx context.Context, _ *Application, _ Run, hold func()) (bool, error) {
		close(opened)
		select {
		case <-release:
			return false, errors.New("original form reply needs interpretation")
		case <-ctx.Done():
			return false, ctx.Err()
		}
	}
	session.Respond = func(result AdvanceResult, _ error) { responses <- result }
	done := make(chan struct{})
	go func() { defer close(done); _, _ = f.AdmitAndAdvance(ctx, session) }()
	defer func() { cancel(); <-done }()
	select {
	case <-retried:
	case <-time.After(5 * time.Second):
		t.Fatal("pending form blocked observation of the original execution")
	}
	select {
	case result := <-responses:
		t.Fatalf("original form owner returned before its reply: %+v", result.InteractionErrors)
	default:
	}
	close(release)
	select {
	case result := <-responses:
		if err := result.InteractionErrors[f.runID]; err == nil || err.Error() != "original form reply needs interpretation" {
			t.Fatal("original form response lost its continuation", result.InteractionErrors)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("original form owner did not receive the response")
	}
}

func TestConnectionRetiresInteractionErrorWhenRecheckingAcceptedDecision(t *testing.T) {
	f, session := executionApplication(t, host.Codex)
	operation := onlyExecution(t, executionAdvance(t, f, session))
	executionAdvance(t, f, session, executionEvent(t, executionStarted(t, operation)))
	question := testkit.RequestEvent("original-user-question", workflow.ControlAbort, testkit.AbortOrKeepRunningOptions()...)
	if _, _, _, err := f.submit(question, "USER_INTERACTION", true); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	requests := make(chan AdvanceRequest)
	responses := make(chan AdvanceResult, 1)
	rechecking := make(chan struct{})
	originalError := errors.New("original reply needs interpretation")
	session.Subscribe, session.Requests = true, requests
	session.Perform = func(ctx context.Context, _ workflow.ExecutionOperation) (workflow.ExecutionObservation, error) {
		<-ctx.Done()
		return workflow.ExecutionObservation{}, ctx.Err()
	}
	session.Interact = func(ctx context.Context, _ *Application, run Run, hold func()) (bool, error) {
		if len(run.PendingAsks) != 0 {
			return false, originalError
		}
		close(rechecking)
		<-ctx.Done()
		return false, ctx.Err()
	}
	session.Respond = func(result AdvanceResult, _ error) { responses <- result }
	done := make(chan struct{})
	go func() { defer close(done); _, _ = f.AdmitAndAdvance(ctx, session) }()
	defer func() { cancel(); <-done }()
	var original AdvanceResult
	select {
	case original = <-responses:
		if original.InteractionErrors[f.runID] != originalError || len(original.Run.PendingAsks) != 1 {
			t.Fatal("unresolved original question lost its own diagnostic", original.InteractionErrors)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("original question did not return its interaction result")
	}
	candidate, err := f.PrepareControl(ControlInput{Ask: 1, Choice: "decline"})
	if err != nil {
		t.Fatal(err)
	}
	accepted, current, err := f.SubmitUserControl(host.Call{}, candidate, func(any) error { return nil })
	if err != nil || accepted.Status != "ACCEPTED" || len(current.PendingAsks) != 0 || current.Revision <= original.Run.Revision {
		t.Fatal("fixture did not accept the original decision", accepted, current.PendingAsks, err)
	}
	select {
	case <-rechecking:
	case <-time.After(5 * time.Second):
		t.Fatal("consumer did not evaluate the run after the accepted decision")
	}
	requests <- AdvanceRequest{Owner: f, Session: Session{ObserveOnly: true, Respond: func(result AdvanceResult, _ error) { responses <- result }}}
	select {
	case result := <-responses:
		if result.Run.Revision < current.Revision || len(result.Run.PendingAsks) != 0 {
			t.Fatal("observation did not include the accepted decision", result.Run.Revision, result.Run.PendingAsks)
		}
		if err := result.InteractionErrors[f.runID]; err != nil {
			t.Fatalf("accepted decision retained a previous interaction's diagnostic at revision %d: %v", result.Run.Revision, err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("current interaction blocked an independent observation")
	}
}

func TestConnectionDeliversTheCompleteDecisionGroup(t *testing.T) {
	f, session := executionApplication(t, host.Codex)
	session.ReceiveOperations = nil
	question := testkit.RequestEvent("abort-question", workflow.ControlAbort, testkit.AbortOrKeepRunningOptions()...)
	if _, _, _, err := f.submit(question, "USER_INTERACTION", true); err != nil {
		t.Fatal(err)
	}
	checking, release := make(chan struct{}), make(chan struct{})
	feedback := errors.New("display both questions")
	session.Interact = func(ctx context.Context, _ *Application, run Run, _ func()) (bool, error) {
		if len(run.PendingAsks) == 1 && run.PendingAsks[0].RequestID == "abort-question" {
			close(checking)
			select {
			case <-release:
				return false, errors.New("display the abort question alone")
			case <-ctx.Done():
				return false, ctx.Err()
			}
		}
		if len(run.PendingAsks) != 2 {
			return false, errors.New("unexpected question group")
		}
		return false, feedback
	}
	replies := make(chan AdvanceResult, 1)
	session.Respond = func(result AdvanceResult, _ error) { replies <- result }
	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan struct{})
	go func() {
		defer close(done)
		_, _ = f.AdmitAndAdvance(ctx, session)
	}()
	defer func() { cancel(); <-done }()
	<-checking
	reset := testkit.RequestEvent("reset-question", workflow.ControlReset, workflow.AskOption{ID: "proceed", Label: "Reset"})
	if _, current, _, err := f.submit(reset, "USER_INTERACTION", true); err != nil || len(current.PendingAsks) != 2 {
		t.Fatal("the second question did not join the first", err, current.PendingAsks)
	}
	close(release)
	result := <-replies
	askPosition(t, result.Run, workflow.ControlAbort)
	askPosition(t, result.Run, workflow.ControlReset)
	if len(result.Run.PendingAsks) != 2 || result.InteractionErrors[f.runID] != feedback {
		t.Fatal("reply did not deliver the current group", result.Boundary(), result.InteractionErrors)
	}
}

func TestConnectionDiscardsLateDiagnosticForResolvedQuestion(t *testing.T) {
	f, session := executionApplication(t, host.Codex)
	question := testkit.RequestEvent("original-user-question", workflow.ControlAbort, testkit.AbortOrKeepRunningOptions()...)
	if _, _, _, err := f.submit(question, "USER_INTERACTION", true); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	responses := make(chan AdvanceResult, 1)
	opened, release, resolved := make(chan struct{}), make(chan struct{}), make(chan struct{})
	session.Subscribe = true
	session.ReceiveOperations = nil
	session.Interact = func(interactionCtx context.Context, _ *Application, _ Run, hold func()) (bool, error) {
		close(opened)
		// The native answer has arrived; its application callback can still be
		// scheduled after another caller consumes the original question.
		<-interactionCtx.Done()
		close(resolved)
		select {
		case <-release:
			return false, errors.New("original reply needs interpretation")
		case <-ctx.Done():
			return false, ctx.Err()
		}
	}
	session.Respond = func(result AdvanceResult, _ error) { responses <- result }
	done := make(chan struct{})
	go func() { defer close(done); _, _ = f.AdmitAndAdvance(ctx, session) }()
	defer func() { cancel(); <-done }()
	<-opened
	candidate, err := f.PrepareControl(ControlInput{Ask: 1, Choice: "abort"})
	if err != nil {
		t.Fatal(err)
	}
	accepted, _, err := f.SubmitUserControl(host.Call{}, candidate, func(any) error { return nil })
	if err != nil || accepted.Status != "ACCEPTED" {
		t.Fatal("fixture did not accept the original decision", accepted, err)
	}
	select {
	case <-resolved:
		current, err := f.Show()
		if err != nil || current.Status != "ABORTED" || len(current.PendingAsks) != 0 {
			t.Fatal("original question was not resolved before the callback", current.Status, current.PendingAsks, err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("consumer did not observe the resolved original question")
	}
	close(release)
	select {
	case result := <-responses:
		if result.Run.Status != "ABORTED" || len(result.InteractionErrors) != 0 {
			t.Fatal("late callback restored a resolved question's diagnostic", result.Run.Status, result.InteractionErrors)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("original response did not reach the terminal boundary")
	}
}

// gatedSlicesMaster starts two independent slices that each pass the security gate.
func gatedSlicesMaster(t *testing.T) *validationDriver {
	t.Helper()
	root := t.TempDir()
	base := snapshotRepoCommits(t, root)[0]
	master := startValidationDriverAtVCS(t, root, meteredProvider, nil, base, nil)
	saveVerificationRoute(t, master, "security")
	passPreDevelopmentReviews(t, master, splitCommandPlan())
	master.adoptPlan()
	master.drive()
	return master
}

// endedReport returns the operation of an issued duty and the events that
// report its result and its end.
func endedReport(t *testing.T, d *validationDriver, action string, value workflow.ValidationResult) (workflow.ExecutionOperation, []workflow.Event) {
	t.Helper()
	result := d.businessEvent(action, value)
	operation, err := fixtureExecution(t, d.f, action)
	if err != nil {
		t.Fatal(err)
	}
	result.ID, result.Result.Execution = d.eventID(), operation.Ref
	ended := fixtureExecutionFact(t, d.f, operation, workflow.ExecutionEnded, workflow.ExecutionCompleted, string(d.eventID()))
	return operation, []workflow.Event{result, ended}
}

// One slice's finding waits for the main agent while its sibling starts. The
// report that carries both still returns the main agent's duty.
func TestSliceFindingReachesParentWithSiblingStart(t *testing.T) {
	requireEndToEnd(t)
	master := gatedSlicesMaster(t)
	core := receiptChild(t, master, "core", "lane-core")
	action, input := core.gateAction("security")
	operation, events := endedReport(t, core, action, workflow.ValidationResult{Binding: input.Binding, Status: "FAIL", Findings: []review.Finding{gateFinding("P1")}})

	ctx, cancel := context.WithTimeout(t.Context(), 60*time.Second)
	defer cancel()
	var reply AdvanceResult
	session := Session{
		Provider: operation.Provider, Parent: operation.Parent, ClaimOnly: true,
		ReceiveOperations: func() bool { return true },
		Respond: func(result AdvanceResult, err error) {
			if err != nil {
				t.Error(err)
			}
			reply = result
		},
	}
	if _, err := core.f.AdmitAndAdvance(ctx, session, events...); err != nil {
		t.Fatal(err)
	}
	if reply.Children[core.f.runID].Adjudication == nil {
		t.Fatal("the report did not raise the slice's finding", reply.Run.RunID)
	}
	sibling := driverState(t, master).SliceChildren["lane-tooling"]
	if len(reply.Operations) != 1 || reply.Operations[0].Kind != workflow.ExecutionStart || reply.Operations[0].Ref.RunID != sibling {
		t.Fatal("the report did not carry the sibling's start", reply.Operations)
	}
	if reply.Boundary() != BoundaryBlocked || reply.Silent {
		t.Fatal("the sibling's start hid the main agent's duty", reply.Boundary(), reply.Silent)
	}
}

func TestLastSliceEndContinuesMasterMerge(t *testing.T) {
	requireEndToEnd(t)
	master := gatedSlicesMaster(t)
	core := receiptChild(t, master, "core", "lane-core")
	promoteReceiptChild(t, core)
	first := publishReceiptChild(t, core)
	last := receiptChild(t, master, "tooling", "lane-tooling")
	action, input := last.gateAction("security")
	operation, events := endedReport(t, last, action, workflow.ValidationResult{Binding: input.Binding, Status: "PASS"})

	ctx, cancel := context.WithTimeout(t.Context(), 60*time.Second)
	defer cancel()
	var received string
	session := Session{
		Provider: operation.Provider, Parent: operation.Parent, ClaimOnly: true,
		ReceiveOperations: func() bool { return true },
		Respond: func(reply AdvanceResult, err error) {
			if err != nil {
				t.Error(err)
			}
			received = reply.Run.RunID
		},
	}
	if _, err := last.f.AdmitAndAdvance(ctx, session, events...); err != nil {
		t.Fatal(err)
	}
	if received != master.f.runID {
		t.Fatal("last claim did not deliver the master response", received)
	}
	state := driverState(t, master)
	if !reflect.DeepEqual(state.SliceReceipts[core.f.runID], first) || !reflect.DeepEqual(state.SliceReceipts[last.f.runID], readSliceReceipt(t, last)) {
		t.Fatal("master did not consume both original receipts")
	}
	if state.Validation.Candidate == nil {
		t.Fatal("last claim returned before the master integrated both slices")
	}
}

// The last developer's end leaves only the program's own checks. Its caller is
// what tells an idle controller the outcome, so it waits for the completion.
func TestLastExecutionEndReturnsCompletionAfterChecks(t *testing.T) {
	requireEndToEnd(t)
	root := t.TempDir()
	base := snapshotRepoCommits(t, root)[0]
	d := nativeMasterAt(t, root, base, nil)
	plan := commandPlan()
	slow := commandfixture.Shell("sleep 2", "Start-Sleep -Seconds 2")
	plan.Batches[0].Checks = []developmentplan.DevelopmentCheck{{ID: "build", Purpose: developmentplan.CheckFullBuild, Command: slow}, {ID: "suite", Purpose: developmentplan.CheckFullTests, Command: slow}}
	d.reviewPass(plan)
	d.confirmRoute(routeDecisionForGates(nil))
	d.drive()
	action, input := planBatchAction(d, "command")
	if err := os.WriteFile(filepath.Join(input.Workspace.Path, "app.go"), []byte("package main // delivered input\n"), 0600); err != nil {
		t.Fatal(err)
	}
	operation, events := endedReport(t, d, action, workflow.ValidationResult{Binding: input.Binding, Status: "PASS", Development: batchEvidence(input)})

	ctx, cancel := context.WithTimeout(t.Context(), 90*time.Second)
	requests := make(chan AdvanceRequest)
	checking, release := make(chan struct{}), make(chan struct{})
	var interactions atomic.Int32
	session := Session{Provider: operation.Provider, Parent: operation.Parent, ReceiveOperations: func() bool { return true }}
	request := func() (Session, <-chan AdvanceResult) {
		current, replies := session, make(chan AdvanceResult, 1)
		current.Interact = func(ctx context.Context, _ *Application, _ Run, _ func()) (bool, error) {
			// The connection rechecks the live run's native replies between calls.
			if interactions.Add(1) == 2 {
				close(checking)
				select {
				case <-release:
				case <-ctx.Done():
				}
			}
			return false, nil
		}
		current.Respond = func(result AdvanceResult, err error) {
			if err != nil {
				t.Error(err)
			}
			replies <- result
		}
		return current, replies
	}
	first, answered := request()
	first.Subscribe, first.Requests, first.ClaimOnly = true, requests, true
	done := make(chan struct{})
	go func() { defer close(done); _, _ = d.f.AdmitAndAdvance(ctx, first) }()
	defer func() { cancel(); <-done }()
	wait := func(replies <-chan AdvanceResult, missing string) AdvanceResult {
		t.Helper()
		select {
		case result := <-replies:
			return result
		case <-ctx.Done():
			t.Fatal(missing)
			return AdvanceResult{}
		}
	}
	if running := wait(answered, "the running developer's caller was not answered"); running.Run.driveSettled() {
		t.Fatal("the run settled before its developer ended", running.Run.Status)
	} else if running.Boundary() != string(workflow.KindHostAction) || !running.Silent {
		t.Fatal("a report of continuing work needs nothing from its parent", running.Boundary())
	}
	select {
	case <-checking:
	case <-ctx.Done():
		t.Fatal("the connection did not recheck its live run")
	}
	withdrawn, _ := request()
	withdrawn.ResponsePending = func() bool { return false }
	select {
	case requests <- AdvanceRequest{Owner: d.f, Session: withdrawn}:
	case <-ctx.Done():
		t.Fatal("the connection did not admit the cancelled drive")
	}
	last, completed := request()
	last.ClaimOnly = true
	select {
	case requests <- AdvanceRequest{Owner: d.f, Session: last, Events: events}:
	case <-ctx.Done():
		t.Fatal("the connection did not accept the developer's end")
	}
	// An upgrade takes its snapshot without taking over the waiting calls.
	upgrade, snapshot := request()
	upgrade.ClaimOnly = true
	select {
	case requests <- AdvanceRequest{Owner: d.f, Session: upgrade}:
	case <-ctx.Done():
		t.Fatal("the connection did not accept an operation pull")
	}
	if current := wait(snapshot, "the pull waited for another caller's checks"); current.Run.driveSettled() || len(current.Operations) != 0 {
		t.Fatal("the pull did not return the original checking run", current.Run.Status, current.Operations)
	}
	// A call made while the checks run also waits for their outcome.
	repeated, repeatedReply := request()
	select {
	case requests <- AdvanceRequest{Owner: d.f, Session: repeated}:
	case <-ctx.Done():
		t.Fatal("the connection did not accept the repeated call")
	}
	close(release)
	for replies, silent := range map[<-chan AdvanceResult]bool{completed: true, repeatedReply: false} {
		final := wait(replies, "the run's completion reached no caller")
		if final.Run.Status != "COMPLETE" {
			t.Fatal("a caller was answered while the program's checks still ran", final.Run.Status, final.Run.Next, final.Blocked)
		}
		if final.Silent != silent {
			t.Fatal("only the waiting drive returns the completion to the parent", silent)
		}
	}
}
