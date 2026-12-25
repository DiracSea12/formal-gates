package app

import (
	"testing"

	"formal-gates/internal/app/runstate"
	"formal-gates/internal/engine/definition"
	"formal-gates/internal/engine/persistence"
	"formal-gates/internal/engine/testkit"
	"formal-gates/internal/engine/workflow"
)

// interruptCommits lets fault end the process on either side of each commit f
// makes. Run the interrupted operation under testkit.UntilProcessLost.
func interruptCommits(t *testing.T, f *Application, fault func(testkit.FaultPoint) error) {
	t.Helper()
	store, err := persistence.NewStore(f.stateDir, runPersistenceConfig(persistence.Config{
		Envelope:         &f.envelope,
		AcquireAdmission: testkit.InterruptCommits(f.admission.acquire, fault),
	}))
	if err != nil {
		t.Fatal(err)
	}
	engine, err := runstate.New(store, workflow.Config{
		Definition: f.definition, Registry: definition.WorkflowRegistry(), Capacity: storedRunCapacity(t, f),
	}, f.dependencies.runSources(f.root, f.admission, f.runtimeFiles))
	if err != nil {
		t.Fatal(err)
	}
	f.store, f.engine = store, engine
}

// interruptNextCommit loses the process at point of the next commit f makes.
func interruptNextCommit(t *testing.T, f *Application, point testkit.FaultPoint) {
	t.Helper()
	once := false
	interruptCommits(t, f, func(at testkit.FaultPoint) error {
		if at != point || once {
			return nil
		}
		once = true
		return testkit.ErrProcessLost
	})
}
