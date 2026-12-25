package app

import (
	"encoding/json"
	"reflect"
	"strings"
	"testing"

	"formal-gates/internal/engine/definition"
	"formal-gates/internal/engine/testkit"
	"formal-gates/internal/engine/workflow"
	"formal-gates/internal/harness/workertest"
	"formal-gates/internal/host"
)

// stoppingChild is one Claude child in its single host turn.
type stoppingChild struct {
	t         *testing.T
	f         *Application
	operation workflow.ExecutionOperation
	reference host.Invocation
}

func newStoppingChild(t *testing.T) *stoppingChild {
	t.Helper()
	f, operation := nativeChildApplication(t, "claude", "opus", "max")
	reference := claudeWorkerSource(t, operation, "native-child", "native-turn")
	admitNativeChild(t, f, operation, claudeNativeFact(t, operation, reference, workflow.ExecutionRunning, "", "running"))
	return &stoppingChild{t: t, f: f, operation: operation, reference: reference}
}

// stop asks the program what the host's stop hook asks before the child ends.
func (c *stoppingChild) stop() (workflow.ExecutionTurnDirective, error) {
	c.t.Helper()
	return c.f.dependencies.ContinueStoppingWorker(c.t.Context(), c.f.root,
		host.Call{Provider: c.operation.Provider, Session: c.reference.Session, Parent: c.operation.Parent})
}

func (c *stoppingChild) submit() {
	c.t.Helper()
	if _, err := workertest.Tool(c.operation.Directory, "submit", c.reference.Session, json.RawMessage(`{"findings":[]}`), hostWorkerServices(c.f)); err != nil {
		c.t.Fatal(err)
	}
}

// end completes the host turn and reports it as the parent does.
func (c *stoppingChild) end() {
	c.t.Helper()
	claudeNativeCompletion(c.t, c.reference)
	appendNativeRecord(c.t, c.reference.UsageTranscript, map[string]any{"type": "turn.complete", "event": map[string]any{"turnId": c.reference.Turn, "agentId": c.reference.Session, "reason": "answer", "usage": map[string]any{"model": "claude-opus-model", "input_tokens": 11, "output_tokens": 3}}})
	admitNativeChild(c.t, c.f, c.operation, claudeNativeFact(c.t, c.operation, c.reference, workflow.ExecutionEnded, workflow.ExecutionCompleted, "completed"))
}

func (c *stoppingChild) state() (*workflow.State, workflow.Attempt, workflow.Execution, uint64) {
	c.t.Helper()
	snapshot, err := c.f.currentOrTerminalState()
	if err != nil {
		c.t.Fatal(err)
	}
	attempt, execution, err := snapshot.State.Execution(c.operation.Ref)
	if err != nil {
		c.t.Fatal(err)
	}
	return snapshot.State, attempt, execution, snapshot.Revision
}

func TestStoppingChildContinuesInItsTurnUntilItSubmits(t *testing.T) {
	requireEndToEnd(t)
	c := newStoppingChild(t)
	directive, err := c.stop()
	if err != nil || directive.Disposition != workflow.ExecutionTurnResume || directive.RetryOf != "1" || !strings.Contains(directive.Reason, "没有被接纳的提交") {
		t.Fatalf("a child that submitted nothing was not continued: %+v %v", directive, err)
	}
	_, attempt, execution, _ := c.state()
	if attempt.BusinessFailures != 1 || attempt.Ended || len(attempt.Executions) != 1 || execution.Stopped() || execution.ChildTurn() != "2" {
		t.Fatalf("continuing changed more than one failed turn: %+v", attempt)
	}
	c.submit()
	_, _, _, before := c.state()
	directive, err = c.stop()
	if _, _, _, after := c.state(); err != nil || directive.Disposition != workflow.ExecutionTurnInactive || after != before {
		t.Fatalf("a child with an accepted submission was held: %+v %v", directive, err)
	}
	c.end()
	state, attempt, _, _ := c.state()
	accepted := state.Results[c.operation.Material.ActionID]
	if accepted.Execution != c.operation.Ref || accepted.Outcome != workflow.OutcomePass || attempt.BusinessFailures != 1 || len(attempt.Executions) != 1 {
		t.Fatalf("the continued child's submission was not accepted: %+v %+v", accepted, attempt)
	}
}

// A child works on in a run that cannot go on: its turns and its submissions
// are answered for themselves.
func TestChildIsAnsweredForItsOwnWorkWhenTheRunCannotGoOn(t *testing.T) {
	requireEndToEnd(t)
	c := newStoppingChild(t)
	stopped := stopRun(t, c.f)
	directive, err := c.stop()
	if err != nil || directive.Disposition != workflow.ExecutionTurnResume || !strings.Contains(directive.Reason, "没有被接纳的提交") {
		t.Fatalf("the run's failure took the child's own turn: %+v %v", directive, err)
	}
	if _, err := workertest.Tool(c.operation.Directory, "submit", c.reference.Session, json.RawMessage(`{"findings":[{}]}`), hostWorkerServices(c.f)); err == nil || strings.Contains(err.Error(), stopped) {
		t.Fatal("an unqualified submission was not answered with its own problem", err)
	}
	c.submit()
	state, _, _, _ := c.state()
	if !recordedExecutionResult(state, c.operation.Material.ActionID, c.operation.Ref) {
		t.Fatal("the accepted submission was not retained")
	}
}

func TestStoppingChildUsesTheWorkAllowanceThenIsJudged(t *testing.T) {
	requireEndToEnd(t)
	c := newStoppingChild(t)
	for stops := 1; stops <= definition.BusinessAttemptLimit; stops++ {
		want := workflow.ExecutionTurnResume
		if stops == definition.BusinessAttemptLimit {
			want = workflow.ExecutionTurnWait
		}
		directive, err := c.stop()
		state, attempt, _, _ := c.state()
		if err != nil || directive.Disposition != want || attempt.BusinessFailures != stops || len(state.PendingAsks) != 0 {
			t.Fatalf("stop %d: %+v %v, failures %d, questions %d", stops, directive, err, attempt.BusinessFailures, len(state.PendingAsks))
		}
	}
	c.end()
	run, err := c.f.Show()
	if err != nil {
		t.Fatal(err)
	}
	_, attempt, _, _ := c.state()
	if !attempt.Ended || attempt.BusinessFailures != definition.BusinessAttemptLimit || len(run.PendingAsks) != 0 || run.Adjudication == nil || len(run.Adjudication.Work) != 1 {
		t.Fatalf("the released child was counted again or not judged once: %+v %+v", attempt, run.Adjudication)
	}
}

func TestStoppingChildIsNotRevivedAfterItsWorkIsWithdrawn(t *testing.T) {
	requireEndToEnd(t)
	for _, test := range []struct {
		name     string
		withdraw func(*stoppingChild)
	}{
		{"abort", func(c *stoppingChild) { abortHostWorker(c.t, c.f) }},
		{"reset", func(c *stoppingChild) { controlHostWorker(c.t, c.f, workflow.ControlReset, "proceed") }},
		{"undecided requirement change", func(c *stoppingChild) {
			change, err := c.f.PrepareControl(ControlInput{Request: workflow.ControlRequestRequirementChange})
			if err != nil {
				c.t.Fatal(err)
			}
			if _, _, err := c.f.SubmitConversationControl(host.Call{}, change); err != nil {
				c.t.Fatal(err)
			}
		}},
	} {
		t.Run(test.name, func(t *testing.T) {
			c := newStoppingChild(t)
			test.withdraw(c)
			directive, _ := c.stop()
			_, _, execution, _ := c.state()
			if directive.Disposition == workflow.ExecutionTurnResume || execution.TurnRetry != nil && execution.TurnRetry.DeliveryRevision != 0 {
				t.Fatalf("withdrawn work went on: %+v %+v", directive, execution.TurnRetry)
			}
		})
	}
}

// One failed turn followed by a submission leaves the same record whether the
// host continues its own child or the program continues its own session.
func TestChildAndIndependentRunnerRecordOneContinuationAlike(t *testing.T) {
	requireEndToEnd(t)
	type record struct {
		Failures, Allowance, Executions int
		Kind                            workflow.ExecutionObservationKind
		Class                           definition.FailureClass
		Delivered, Started, Passed      bool
	}
	recorded := func(state *workflow.State, attempt workflow.Attempt, execution workflow.Execution) record {
		retry := execution.TurnRetry
		return record{attempt.BusinessFailures, attempt.MaxAttempts, len(attempt.Executions), retry.Failure.Kind, retry.Failure.FailureClass,
			retry.DeliveryRevision != 0, retry.StartedTurn != "", state.Results[attempt.ActionID].Outcome == workflow.OutcomePass}
	}
	c := newStoppingChild(t)
	if _, err := c.stop(); err != nil {
		t.Fatal(err)
	}
	c.submit()
	c.end()
	state, attempt, execution, _ := c.state()
	child := recorded(state, attempt, execution)

	f, session := executionApplication(t, "zcode")
	operation := onlyExecution(t, executionAdvance(t, f, session))
	started := executionStarted(t, operation)
	executionAdvance(t, f, session, executionEvent(t, started))
	dependencies := f.dependencies
	dependencies.VerifyExecutionObservation = func(_ workflow.ExecutionOperation, fact workflow.ExecutionObservation, _ host.Call) (workflow.ExecutionObservation, error) {
		fact.Reference, fact.Source = started.Reference, started.Source
		if fact.Kind == workflow.ExecutionTurnFailed {
			fact.FailureClass, fact.Reason = definition.FailureAgentRecoverable, "no submission"
		}
		return fact, nil
	}
	claim, err := dependencies.ExecutionTurnBoundary(t.Context(), operation.Directory, workflow.ExecutionObservation{Kind: workflow.ExecutionTurnFailed, TurnID: "first"})
	if err != nil {
		t.Fatal(err)
	}
	if directive, err := claim(); err != nil || directive.Disposition != workflow.ExecutionTurnResume {
		t.Fatalf("the independent turn was not continued: %+v %v", directive, err)
	}
	if _, err := dependencies.ExecutionTurnBoundary(t.Context(), operation.Directory, workflow.ExecutionObservation{Kind: workflow.ExecutionTurnStarted, TurnID: "second", RetryOf: "first"}); err != nil {
		t.Fatal(err)
	}
	current, err := f.engine.Load()
	if err != nil {
		t.Fatal(err)
	}
	result, err := testkit.NewReviewWorkerResultEvent("second-turn-result", operation.Material.ActionID, operation.Provider, "sha256:second-turn-result",
		workflow.ReviewResultEvidence{Action: "product-review", DispatchID: operation.Material.ActionID, RequirementRevision: current.State.RequirementRevision(), Status: "PASS"})
	if err != nil {
		t.Fatal(err)
	}
	result.Result.Execution, result.Result.TurnID = operation.Ref, "second"
	ended := started
	ended.Kind, ended.Cause, ended.EventID, ended.TurnID = workflow.ExecutionEnded, workflow.ExecutionCompleted, "independent-end", "second"
	executionAdvance(t, f, session, result, executionEvent(t, ended))
	current, err = f.engine.Load()
	if err != nil {
		t.Fatal(err)
	}
	attempt, execution, err = current.State.Execution(operation.Ref)
	if err != nil {
		t.Fatal(err)
	}
	if independent := recorded(current.State, attempt, execution); !reflect.DeepEqual(child, independent) || !child.Passed {
		t.Fatalf("records differ:\nchild       %+v\nindependent %+v", child, independent)
	}
}
