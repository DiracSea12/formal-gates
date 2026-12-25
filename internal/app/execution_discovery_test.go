package app

import (
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"formal-gates/internal/engine/vcs"
	"formal-gates/internal/host"
)

func TestParentDiscoveryKeepsAvailableSiblingRuns(t *testing.T) {
	f, session := executionApplication(t, host.Codex)
	request, err := f.request()
	if err != nil {
		t.Fatal(err)
	}
	start := func(id, parent string, admission *Admission) *Application {
		t.Helper()
		source := id + ".md"
		body, err := os.ReadFile(filepath.Join(f.root, request.IntakeConfirmationReceipt.RequirementSource))
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(f.root, source), body, 0600); err != nil {
			t.Fatal(err)
		}
		for _, args := range [][]string{
			{"add", "--", source},
			{"-c", "user.name=Fixture", "-c", "user.email=fixture@example.invalid", "commit", "-qm", "Add requirement for " + id},
		} {
			if out, err := (vcs.ExecRunner{}).RunRaw(f.root, "git", nil, args...); err != nil {
				t.Fatalf("git %v: %v %s", args, err, out)
			}
		}
		preview, err := prepareIdentifiedIntake(t, f.root, source, "", nil, true)
		if err != nil {
			t.Fatal(err)
		}
		sibling, _, err := startWithSelectedIntake(t, StartOptions{
			Root: f.root, Admission: admission, Owner: OwnerBinding{Session: parent},
			Request: StartRequest{RunID: id, Provider: request.Provider, VCS: request.VCS, BaseSnapshot: request.BaseSnapshot, IntakeConfirmationReceipt: preview.IntakeCandidate},
		}, f.dependencies)
		if err != nil {
			t.Fatal(err)
		}
		return sibling
	}
	other := start("available-sibling", session.Parent, &f.admission)
	old := start("previous-installation", session.Parent, testAdmission(t, f.root, "previous-target", "sha256:previous", host.Codex))
	unrelated := start("unrelated-run", "different-parent", testAdmission(t, f.root, "unrelated-target", "sha256:unrelated", host.Codex))
	want := []string{
		onlyExecution(t, executionAdvance(t, other, session)).Ref.RunID,
		onlyExecution(t, executionAdvance(t, f, session)).Ref.RunID,
	}
	dependencies := f.dependencies
	prior := dependencies.ResolveInstallation
	upgrade := errors.New("the selected installation requires an upgrade")
	var opened []string
	dependencies.ResolveInstallation = func(original Admission) (Admission, vcs.RuntimeFiles, error) {
		opened = append(opened, original.InstalledTargetIdentity)
		if original.InstalledTargetIdentity == old.admission.InstalledTargetIdentity {
			return Admission{}, vcs.RuntimeFiles{}, upgrade
		}
		return prior(original)
	}
	runs, err := dependencies.ParentRuns(f.root, session.Parent, f.runID)
	if err != nil || len(runs) != 1 || runs[0].RunID != f.runID || runs[0].Owner == nil ||
		!slices.Equal(opened, []string{f.admission.InstalledTargetIdentity}) {
		t.Fatalf("exact target admitted different runs: runs=%+v opened=%v err=%v", runs, opened, err)
	}
	opened = nil
	operations, err := dependencies.parentOperations([]string{f.root}, "", session.Parent, ParentRun{})
	var got []string
	for _, operation := range operations {
		got = append(got, operation.Ref.RunID)
	}
	if !slices.Equal(got, want) || !errors.Is(err, upgrade) || slices.Contains(opened, unrelated.admission.InstalledTargetIdentity) {
		t.Fatalf("same-parent upgrade blocked a sibling or opened unrelated work: runs=%v opened=%v err=%v", got, opened, err)
	}
	if _, err := dependencies.ParentRuns(f.root, session.Parent, old.runID); !errors.Is(err, upgrade) {
		t.Fatal("selecting the previous run lost its own error", err)
	}
	if _, err := dependencies.ParentRuns(f.root, session.Parent, unrelated.runID); err == nil || !strings.Contains(err.Error(), "not bound to the original calling parent") {
		t.Fatal("explicit selection acquired another parent's run", err)
	}
}

func TestParentDiscoveryUsesReleasedSliceMembership(t *testing.T) {
	requireEndToEnd(t)
	root := vcs.CanonicalPath(t.TempDir())
	base := snapshotRepoCommits(t, root)[0]
	d := startValidationDriverAtVCS(t, root, fixtureProvider, nil, base, nil)
	parent := driverState(t, d).OwnerSession
	if parent == "" {
		t.Fatal("fixture needs the actual controlling parent")
	}
	passPreDevelopmentReviews(t, d, splitCommandPlan())
	adoptPlanBeforeChildren(t, d)
	prepared := prepareChildFrontier(t, d)
	activation := d.f.dependencies
	runs, err := activation.ParentRuns(root, parent, "")
	if err != nil || len(runs) != 1 || runs[0].RunID != d.f.runID {
		t.Fatalf("unreleased child entered implicit discovery: %+v, %v", runs, err)
	}
	for _, plan := range prepared.ChildCreation.Children {
		if _, err := activation.ParentRuns(root, parent, plan.RunID); err == nil || !strings.Contains(err.Error(), "not bound to the original calling parent") {
			t.Fatal("unreleased child entered explicit discovery", err)
		}
	}
	d.drive()
	released := driverState(t, d).SliceChildren
	runs, err = activation.ParentRuns(root, parent, "")
	if err != nil || len(runs) != 1+len(released) || len(released) != 2 {
		t.Fatalf("released children were lost: %+v, %v", runs, err)
	}
	for slice, child := range released {
		runs, err := activation.ParentRuns(root, parent, child)
		if err != nil || len(runs) != 1 || runs[0].RunID != child || runs[0].Owner == nil {
			t.Fatalf("explicit child %q was unavailable: %+v, %v", slice, runs, err)
		}
		view, err := runs[0].Owner.Show()
		if err != nil || view.RunID != child || view.MasterRunID != d.f.runID {
			t.Fatalf("child %q lost its original master: %+v, %v", slice, view, err)
		}
	}
}
