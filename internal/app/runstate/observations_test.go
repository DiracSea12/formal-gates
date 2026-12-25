package runstate

import (
	"errors"
	"slices"
	"testing"

	"formal-gates/internal/engine/definition"
	"formal-gates/internal/engine/review"
	"formal-gates/internal/engine/workflow"
	"formal-gates/internal/settings"
)

func observationEvaluator(t *testing.T, sources Sources) (*Control, *workflow.State) {
	t.Helper()
	registry := definition.WorkflowRegistry()
	compiled, err := definition.Compile(definition.Workflow(), registry)
	if err != nil {
		t.Fatal(err)
	}
	rules, err := workflow.New(workflow.Config{Definition: compiled, Registry: registry})
	if err != nil {
		t.Fatal(err)
	}
	state := workflow.NewState(workflow.PlanningState{DefinitionVersion: compiled.Version, Phase: workflow.PhaseIntakeRegistered})
	state.Settings.ConfigurationName = settings.DefaultConfigurationName
	state.AppliedConfigurations = []workflow.AppliedConfiguration{{Revision: 1, Configuration: settings.DefaultConfiguration(),
		Preview: &workflow.NodeContinuationPreview{StateRevision: 1}, Effect: &workflow.NodeContinuationDecision{AppliedRevision: 1}}}
	state.ReviewSeries = review.NewSetWithLimits(settings.DefaultRoundLimit, settings.DefaultRoundLimit, 1)
	return &Control{rules: rules, sources: sources}, state
}

func TestChangedSnapshotIsRestoredBeforeCollectingNextFact(t *testing.T) {
	routeErr := errors.New("route source failed")
	var reads []string
	control, state := observationEvaluator(t, Sources{
		Configuration: func(name string) (settings.Configuration, error) {
			reads = append(reads, "configuration:"+name)
			return settings.DefaultConfiguration(), nil
		},
		RouteGates: func() ([]string, error) {
			reads = append(reads, "route")
			return nil, routeErr
		},
	})
	content, err := workflow.EncodeState(state)
	if err != nil {
		t.Fatal(err)
	}
	values := control.values(Observation{})
	evaluations := 0
	const revision = uint64(7)
	const path = "original.txt"
	writer := workflow.WorkspaceWriter{Session: "writer"}
	work, err := control.evaluate(control.rules, workflow.Snapshot{Revision: revision, State: state}, content, &values, func(work *workflow.Evaluation) error {
		evaluations++
		original, _, err := work.WorkspaceWriteAuthority(writer.Developer)
		if err != nil || len(original.WorkspaceWrites) != 0 {
			t.Fatal("retry retained a provisional workspace write", err)
		}
		if original.ConfigurationReadFailure() != nil {
			t.Fatal("retry retained a provisional configuration failure")
		}
		err = work.RecordWorkspaceWrites(writer, "", []string{path})
		if fact := work.RequiredFact(); fact.Kind != 0 && (fact.SnapshotUnchanged || work.Candidate() != nil) {
			t.Fatalf("a changed snapshot waiting for a fact could be reused or committed: %+v", fact)
		}
		return err
	})
	if err != nil || evaluations != 3 || !slices.Equal(reads, []string{"configuration:" + settings.DefaultConfigurationName, "route"}) {
		t.Fatalf("evaluations=%d reads=%v error=%v", evaluations, reads, err)
	}
	candidate := work.Candidate()
	if candidate == nil || candidate.ExpectedRevision != revision {
		t.Fatalf("workspace write did not use original revision %d: %+v", revision, candidate)
	}
	writes := candidate.State.WorkspaceWrites
	if len(writes) != 1 || !slices.Equal(writes[path], []workflow.WorkspaceWriter{writer}) {
		t.Fatalf("final candidate did not retain exactly the original workspace write: %v", writes)
	}
	want := workflow.ConfigurationReadProblem{Detail: routeErr.Error(), Revision: revision + 1}
	if got := candidate.State.ConfigurationReadFailure(); got == nil || *got != want {
		t.Fatalf("final candidate lost the original configuration error and revision: got %+v, want %+v", got, want)
	}
}
