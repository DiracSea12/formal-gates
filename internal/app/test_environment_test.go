package app

import (
	"formal-gates/internal/engine/testkit"
	"formal-gates/internal/engine/vcs"
	"formal-gates/internal/engine/workflow"
	"formal-gates/internal/harness"
	"formal-gates/internal/host"
	"os"
	"path/filepath"
	"testing"
)

func TestMain(m *testing.M) {
	testkit.IsolateHostEnvironment()
	os.Exit(testkit.RunWithIsolatedHome(m.Run))
}

// originalParentSession is the conversation that owns the execution fixtures' runs.
const originalParentSession = "88888888-8888-4888-8888-888888888888"

// currentParentSession is a conversation that does not control the run.
const currentParentSession = "99999999-9999-4999-8999-999999999999"

// Independent validation cases use private processes because fixtures set global host state.
var validationCaseSlots = make(chan struct{}, 4)

func testDependencies() Dependencies {
	return Dependencies{
		NativeVCSRunner: testkit.VCSRunner,
		ResolveInstallation: func(a Admission) (Admission, vcs.RuntimeFiles, error) {
			current, files, err := testkit.FixtureInstallation(a)
			if err != nil {
				return current, files, err
			}
			return current, files, verifyAdmissionSnapshot(current)
		},
		NativeConfigRoot:    harness.NativeConfigRoot,
		VerifyController:    harness.VerifyController,
		NativeUsageSource:   harness.NativeUsageSource,
		WorkerTools:         harness.WorkerToolDeclarations,
		NativeStartVerifier: harness.VerifyNativeStart,
		NativeJobAlive:      harness.NativeJobAlive,
	}
}

// controllerBinding names the conversation that owns a run; DSH identifies it
// by the transcript its permission record belongs to.
func controllerBinding(t *testing.T, provider, session string) OwnerBinding {
	t.Helper()
	if provider != host.DeepSeek {
		return OwnerBinding{Session: session}
	}
	transcript := filepath.Join(t.TempDir(), "controller.jsonl")
	if err := os.WriteFile(transcript, nil, 0600); err != nil {
		t.Fatal(err)
	}
	return OwnerBinding{Provider: provider, Session: session, Transcript: transcript}
}

// controlledBy is session called by its parent, the conversation that owns f's
// run, with the full-access permission its host records for the turn in progress.
func controlledBy(t *testing.T, f *Application, session Session) Session {
	t.Helper()
	snapshot, err := f.engine.Load()
	if err != nil {
		t.Fatal(err)
	}
	return controlledByState(t, snapshot.State, session)
}

// controlledByState is controlledBy for a run state the caller has already read.
func controlledByState(t *testing.T, state *workflow.State, session Session) Session {
	t.Helper()
	session.Caller = testkit.ControllerCall(t, state, session.Parent)
	return session
}
