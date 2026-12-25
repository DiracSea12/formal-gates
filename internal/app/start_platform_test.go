package app

import (
	"context"
	"os"
	"strings"
	"testing"

	"formal-gates/internal/engine/definition"
	"formal-gates/internal/engine/workflow"
	"formal-gates/internal/host"
	"formal-gates/internal/settings"
)

// startOnDefaultExecutors starts a run whose configuration names no executor,
// so every duty falls to the controller's own platform.
func startOnDefaultExecutors(t *testing.T, provider string) (*Application, Session) {
	t.Helper()
	f, session := executionApplication(t, provider, provider)
	home, err := os.UserHomeDir()
	if err != nil {
		t.Fatal(err)
	}
	if _, err := settings.EditConfiguration(f.root, home, "project", "execution", nil, func(config *settings.Configuration) error {
		config.Execution = nil
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	return f, session
}

func TestControllerWithoutChildrenRunsItsOwnDutiesInIndependentSessions(t *testing.T) {
	for _, provider := range []string{host.Cursor, host.ZCode, host.WorkBuddy, host.Devin} {
		t.Run(provider, func(t *testing.T) {
			f, session := startOnDefaultExecutors(t, provider)
			session.ReceiveOperations = func() bool {
				t.Error("an independent session was handed to the controlling conversation")
				return false
			}
			var performed []workflow.ExecutionOperation
			f.dependencies.PerformExecution = func(_ context.Context, op workflow.ExecutionOperation) (workflow.ExecutionObservation, error) {
				performed = append(performed, op)
				return executionStarted(t, op), nil
			}
			// advance returns the operation that opened the runner's work.
			advance := func(f *Application, events ...workflow.Event) workflow.ExecutionOperation {
				t.Helper()
				performed = nil
				executionAdvance(t, f, session, events...)
				if len(performed) == 0 {
					t.Fatal("the duty was not dispatched")
				}
				for _, op := range performed {
					if op.Provider != provider || op.Parent != "" || op.Ref != performed[0].Ref {
						t.Fatalf("%s left the duty's own session: provider=%s parent=%q %s", op.Kind, op.Provider, op.Parent, op.Ref.ExecutionID)
					}
				}
				return performed[0]
			}

			start := advance(f)
			request := fixtureNativeRequest(t, start)
			if grant := signedRequestGrant(request); start.Kind != workflow.ExecutionStart || grant != nil || request["nativeCommands"] != false {
				t.Fatal("the review did not start without the controller's permissions", start.Kind, grant)
			}
			state, err := f.engine.Load()
			if err != nil {
				t.Fatal(err)
			}
			if owners := controllers(state.State); len(owners) != 1 || owners[0].session != session.Parent {
				t.Fatal("the independent session was recorded as a controlling conversation", owners)
			}

			reopened, err := f.dependencies.Open(f.root, f.runID)
			if err != nil {
				t.Fatal(err)
			}
			if recovered := advance(reopened); recovered.Kind != workflow.ExecutionObserve || recovered.Ref != start.Ref {
				t.Fatal("recovery left the original execution", recovered.Kind, recovered.Ref)
			}
			ended := executionStarted(t, start)
			ended.Kind, ended.Cause, ended.EventID = workflow.ExecutionEnded, workflow.ExecutionInterrupted, start.Ref.ExecutionID+":interrupted"
			if replacement := advance(reopened, executionEvent(t, ended)); replacement.Kind != workflow.ExecutionStart ||
				replacement.Ref.AttemptID != start.Ref.AttemptID || replacement.Ref.ExecutionID == start.Ref.ExecutionID {
				t.Fatal("the interrupted duty did not restart", replacement.Kind, replacement.Ref)
			}
		})
	}
}

func TestControllerWithChildrenRunsItsOwnDutiesInTheControllingConversation(t *testing.T) {
	for _, provider := range []string{host.Claude, host.Codex, host.DeepSeek} {
		t.Run(provider, func(t *testing.T) {
			f, session := startOnDefaultExecutors(t, provider)
			f.dependencies.PerformExecution = func(_ context.Context, op workflow.ExecutionOperation) (workflow.ExecutionObservation, error) {
				t.Error("a child left its controlling conversation", op.Ref)
				return executionStarted(t, op), nil
			}
			start := onlyExecution(t, executionAdvance(t, f, session))
			if start.Kind != workflow.ExecutionStart || start.Provider != provider || start.Parent != session.Parent {
				t.Fatalf("the duty did not start as a child of the controlling conversation: %s %s parent=%q", start.Kind, start.Provider, start.Parent)
			}
			if repeated := onlyExecution(t, executionAdvance(t, f, session)); repeated.Kind != workflow.ExecutionObserve || repeated.Ref != start.Ref || repeated.Parent != start.Parent {
				t.Fatalf("recovery left the original child: %s %s parent=%q", repeated.Kind, repeated.Ref.ExecutionID, repeated.Parent)
			}
		})
	}
}

// A session of its own receives only what the permission rules carry to a
// runner, also on the controller's platform.
func TestIndependentSessionOnTheControllersPlatformInheritsNoPermissions(t *testing.T) {
	read := func(host.Descriptor) (host.Grant, error) {
		t.Fatal("the platform declares no permission record to read")
		return host.Grant{}, nil
	}
	for _, provider := range []string{host.Cursor, host.ZCode, host.WorkBuddy, host.Devin} {
		caller := host.Call{Provider: provider, Session: "controller"}
		for _, handler := range []string{definition.HandlerDevelopmentBatch, definition.HandlerRepair, definition.HandlerMergeResolve} {
			grant, err := testDependencies().chooseExecutionGrant(provider, workflow.WorkerInput{Handler: handler, Provider: provider, Validation: &workflow.ValidationInput{}}, caller, read)
			if grant != nil || err == nil || !strings.Contains(err.Error(), "HOST_PERMISSION_UNAVAILABLE") {
				t.Error("a command duty bypassed the permission rules on the controller's platform", provider, handler, grant, err)
			}
		}
		for _, handler := range []string{
			definition.HandlerReviewWorker, definition.HandlerReadinessPlan, definition.HandlerDevelopmentPlan, definition.HandlerQADesign, definition.HandlerQAReview,
			definition.HandlerQAExecution, definition.HandlerValidationObservation, definition.HandlerGate, definition.HandlerRepairVerify,
		} {
			grant, err := testDependencies().chooseExecutionGrant(provider, workflow.WorkerInput{Handler: handler, Provider: provider, Validation: &workflow.ValidationInput{}}, caller, read)
			if grant != nil || err != nil {
				t.Error("a duty with managed tools needed the controller's permissions", provider, handler, grant, err)
			}
		}
	}
}
