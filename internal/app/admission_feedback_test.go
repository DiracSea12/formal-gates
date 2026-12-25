package app

import (
	"bytes"
	"context"
	"fmt"

	"formal-gates/internal/engine/definition"
	"formal-gates/internal/engine/vcs"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"formal-gates/internal/engine/workflow"
)

// supportingMaterialRun starts a run whose requirement and reference.md are
// confirmed and committed.
func supportingMaterialRun(t *testing.T, root string) (*Application, Run) {
	t.Helper()
	base := snapshotRepoCommits(t, root)[0]
	path := filepath.Join(root, "reference.md")
	if err := os.WriteFile(path, []byte("Original supporting material.\n"), 0600); err != nil {
		t.Fatal(err)
	}
	for _, args := range [][]string{{"add", "reference.md"}, {"commit", "-m", "Selected supporting material"}} {
		if _, err := (vcs.ExecRunner{}).Run(root, "git", args...); err != nil {
			t.Fatal(err)
		}
	}
	base, err := vcs.New(root, nil).Resolve()
	if err != nil {
		t.Fatal(err)
	}
	initial, err := prepareIdentifiedIntake(t, root, "requirements.md", "", []string{"reference.md"}, true)
	if err != nil {
		t.Fatal(err)
	}
	f, run, err := startWithSelectedIntake(t, StartOptions{Root: root, ArtifactRoot: root, Request: StartRequest{RunID: "material-feedback", VCS: "git", BaseSnapshot: base, DefinitionSource: DefaultDefinitionSource, DefinitionDigest: definition.WorkflowDefinitionDigest, IntakeConfirmationReceipt: initial.IntakeCandidate}, Admission: testAdmission(t, root, "material-feedback-runtime", "sha256:package", fixtureProvider)})
	if err != nil {
		t.Fatal(err)
	}
	return f, run
}

func changedSupportingMaterial(t *testing.T) *Application {
	t.Helper()
	root := t.TempDir()
	f, _ := supportingMaterialRun(t, root)
	if err := os.WriteFile(filepath.Join(root, "reference.md"), []byte("Changed supporting material.\n"), 0600); err != nil {
		t.Fatal(err)
	}
	return f
}

func TestAcceptedControlRetainsAdvanceFailureAndOriginalAsk(t *testing.T) {
	requireEndToEnd(t)
	f := changedSupportingMaterial(t)
	run, err := f.Drive()
	if err == nil || !strings.Contains(err.Error(), "FROZEN_MATERIAL_CHANGED") || run.RunID != f.runID || run.Blocked[f.runID] != err.Error() || len(run.PendingAsks) != 0 {
		t.Fatalf("standalone advancement lost its original error: run=%s asks=%d blocked=%v err=%v", run.RunID, len(run.PendingAsks), run.Blocked, err)
	}
	candidate, err := f.PrepareControl(ControlInput{Request: workflow.ControlReset})
	if err != nil {
		t.Fatal(err)
	}
	accepted, run, err := submitControlWithHost(t, f, candidate)
	if err != nil || accepted.Status != "ACCEPTED" || !strings.Contains(run.Blocked[f.runID], "FROZEN_MATERIAL_CHANGED") || len(run.PendingAsks) != 1 || run.PendingAsks[0].Control != workflow.ControlReset {
		t.Fatalf("accepted input lost its receipt, original Ask or advance diagnostic: acceptance=%+v run=%s asks=%v blocked=%v err=%v", accepted, run.RunID, run.PendingAsks, run.Blocked, err)
	}
	before, err := os.ReadFile(filepath.Join(f.stateDir, "state.json"))
	if err != nil {
		t.Fatal(err)
	}
	reopened, err := f.dependencies.Open(f.root, f.runID)
	if err != nil {
		t.Fatal(err)
	}
	replay, current, err := submitControlWithHost(t, reopened, candidate)
	if err != nil || !reflect.DeepEqual(replay, accepted) || !reflect.DeepEqual(current.PendingAsks, run.PendingAsks) {
		t.Fatal("exact accepted replay lost its original receipt or Ask", err)
	}
	after, err := os.ReadFile(filepath.Join(f.stateDir, "state.json"))
	if err != nil || !bytes.Equal(before, after) {
		t.Fatal("exact accepted replay repeated advancement", err)
	}
}

func TestAdvanceFailurePublishesOriginalAsk(t *testing.T) {
	requireEndToEnd(t)
	f := changedSupportingMaterial(t)
	candidate, err := f.PrepareControl(ControlInput{Request: workflow.ControlReset})
	if err != nil {
		t.Fatal(err)
	}
	_, original, err := submitControlWithHost(t, f, candidate)
	if err != nil || len(original.PendingAsks) != 1 || original.PendingAsks[0].Control != workflow.ControlReset {
		t.Fatal("expected the original reset request", original.PendingAsks, err)
	}
	check := func(t *testing.T, session Session) {
		t.Helper()
		published := 0
		session.Respond = func(value AdvanceResult, err error) {
			if value.Run.RunID != f.runID || !reflect.DeepEqual(value.Run.PendingAsks, original.PendingAsks) ||
				!reflect.DeepEqual(value.Run.Blocked, value.Blocked) || !strings.Contains(value.Blocked[f.runID], "FROZEN_MATERIAL_CHANGED") ||
				err != nil || value.Failures[f.runID].Error() != value.Blocked[f.runID] {
				t.Error("publication lost the original Ask or advance diagnostic", value.Run.PendingAsks, value.Blocked, err)
			}
			published++
		}
		result, err := f.AdmitAndAdvance(context.Background(), session)
		if err != nil || !strings.Contains(result.Blocked[f.runID], "FROZEN_MATERIAL_CHANGED") || published != 1 ||
			!reflect.DeepEqual(result.Run.PendingAsks, original.PendingAsks) || len(result.InteractionErrors) != 0 {
			t.Fatalf("original failure hid the pending Ask: published=%d result=%+v err=%v", published, result.Blocked, err)
		}
	}
	t.Run("snapshot", func(t *testing.T) {
		check(t, Session{ObserveOnly: true})
	})
	t.Run("drive", func(t *testing.T) {
		asked := 0
		session := Session{}
		session.Interact = func(_ context.Context, _ *Application, run Run, hold func()) (bool, error) {
			if !reflect.DeepEqual(run.PendingAsks, original.PendingAsks) {
				return false, fmt.Errorf("original Ask was not available")
			}
			asked++
			return false, nil
		}
		check(t, session)
		if asked != 1 {
			t.Fatal("expected one interaction with the original Ask", asked)
		}
	})
}
