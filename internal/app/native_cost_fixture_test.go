package app

import (
	"fmt"
	"formal-gates/internal/engine/review"
	"formal-gates/internal/engine/workflow"
	"testing"
)

// Metered fixtures provide the original file for an exact issued execution;
// application sampling and the platform usage parser perform the accounting.
func bindMeteredSource(t *testing.T, f *Application, operation workflow.ExecutionOperation, transcript string) {
	t.Helper()
	prior := f.dependencies.NativeUsageSource
	f.dependencies.NativeUsageSource = func(provider, directory string, handle workflow.NativeHandle, request []byte) (string, error) {
		if directory == operation.Directory && provider == installProvider(operation.Provider) {
			return transcript, nil
		}
		if prior == nil {
			return "", fmt.Errorf("fixture has no original usage source")
		}
		return prior(provider, directory, handle, request)
	}
}

func actionCost(t *testing.T, state *workflow.State, action string) workflow.DispatchCost {
	t.Helper()
	attempt, exists := state.AttemptForAction(action)
	execution, started := attempt.CurrentExecution()
	if !exists || !started || state.Cost == nil {
		t.Fatal("cost assertion requires its original issued execution")
	}
	return state.Cost.Dispatches[execution.ID]
}

func meteredReview(t *testing.T) (*validationDriver, workflow.ExecutionOperation) {
	t.Helper()
	d := startValidationDriverAt(t, t.TempDir(), meteredProvider, nil)
	for action, pending := range driverState(t, d).PendingActions() {
		if pending.ReviewSeries != review.ProductReview {
			continue
		}
		operation, err := fixtureExecution(t, d.f, action)
		if err != nil {
			t.Fatal(err)
		}
		return d, operation
	}
	t.Fatal("original product review was not issued")
	return nil, workflow.ExecutionOperation{}
}
