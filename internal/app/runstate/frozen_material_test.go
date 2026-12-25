package runstate_test

import (
	"bytes"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"formal-gates/internal/app/runstate"
	"formal-gates/internal/engine/persistence"
	"formal-gates/internal/engine/testkit"
	"formal-gates/internal/engine/vcs"
	"formal-gates/internal/engine/workflow"
)

func TestFrozenMaterialWriteScopeAndRevisionBoundary(t *testing.T) {
	root := t.TempDir()
	state := &workflow.State{RunID: "material", IntakeConfirmationReceipt: &workflow.IntakeConfirmationReceipt{Artifacts: []workflow.IntakeArtifact{{Path: "docs/requirements.md", Revision: "original"}}}}
	for _, target := range []string{"docs/requirements.md", "docs", "."} {
		for range 2 {
			if err := runstate.CheckFrozenMaterialWrites(state, root, []string{filepath.Join(root, target)}, false); err == nil {
				t.Errorf("frozen scope allowed %s", target)
			}
		}
	}
	for _, target := range []string{"docs-other", "docs/notes.md", "../outside"} {
		if err := runstate.CheckFrozenMaterialWrites(state, root, []string{filepath.Join(root, target)}, false); err != nil {
			t.Errorf("unrelated target %s: %v", target, err)
		}
	}
	t.Run("linked-directory", func(t *testing.T) {
		docs := filepath.Join(root, "docs")
		if err := os.Mkdir(docs, 0700); err != nil {
			t.Fatal(err)
		}
		alias := filepath.Join(root, "linked")
		if err := os.Symlink(docs, alias); err != nil {
			t.Skipf("directory symlink unavailable: %v", err)
		}
		if err := runstate.CheckFrozenMaterialWrites(state, root, []string{filepath.Join(alias, "requirements.md")}, false); err == nil {
			t.Fatal("a write through a linked directory bypassed the frozen material")
		}
	})
	state.PendingAsks = map[string]workflow.PendingAsk{"change": {Control: workflow.ControlRequestRequirementChange}}
	if err := runstate.CheckFrozenMaterialWrites(state, root, []string{filepath.Join(root, "docs")}, false); err != nil {
		t.Fatal("open revision blocked", err)
	}
	state.PendingAsks = nil
	state.Phase = workflow.PhaseTerminal
	if err := runstate.CheckFrozenMaterialWrites(state, root, []string{root}, false); err != nil {
		t.Fatal("terminal materials frozen", err)
	}
}

func TestChildWorkspaceWritesUseCurrentParentMaterialAuthority(t *testing.T) {
	fixture, err := testkit.NewProtocolFixture(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	if _, err := fixture.PrepareReady(); err != nil {
		t.Fatal(err)
	}
	snap, err := fixture.Engine.Load()
	if err != nil {
		t.Fatal(err)
	}
	snap.State.SliceChild = &workflow.SliceChildBinding{MasterRunID: "master", SliceID: "part"}
	fingerprint, err := (workflow.Facts{}).Digest()
	if err != nil {
		t.Fatal(err)
	}
	if _, err := fixture.Store.Save(persistence.Transaction{ExpectedRevision: snap.Revision, ExpectedFingerprint: fingerprint, CollectFingerprint: (workflow.Facts{}).Digest, Content: snap.State}); err != nil {
		t.Fatal(err)
	}
	stateBytes := func() []byte {
		body, err := os.ReadFile(filepath.Join(fixture.Root, "engine-state", "state.json"))
		if err != nil {
			t.Fatal(err)
		}
		return body
	}
	parent := &workflow.State{RunID: "master", NativeRoot: t.TempDir(), IntakeConfirmationReceipt: &workflow.IntakeConfirmationReceipt{Artifacts: []workflow.IntakeArtifact{{Path: "requirements.md", Revision: "confirmed"}}}}
	sources := runstate.Sources{Parent: func(id string) (workflow.Snapshot, error) {
		if id != "master" {
			t.Fatalf("parent identity=%s", id)
		}
		return workflow.Snapshot{State: parent}, nil
	}}
	engine, err := runstate.New(fixture.Store, workflow.Config{Definition: fixture.Definition, Registry: fixture.Registry, Capacity: 4, InternalSteps: testkit.InternalSteps()}, sources)
	if err != nil {
		t.Fatal(err)
	}
	before := stateBytes()
	for _, path := range []string{parent.NativeRoot, filepath.Join(parent.NativeRoot, "requirements.md")} {
		for range 2 {
			if err := engine.RecordWorkspaceWrites(workflow.WorkspaceWriter{Session: "child", Developer: true}, []string{path}); err == nil {
				t.Fatal("child bypassed parent material protection")
			}
		}
	}
	if err := engine.RecordWorkspaceWrites(workflow.WorkspaceWriter{Session: "child", Developer: true}, []string{"notes.md"}); err == nil || !strings.Contains(err.Error(), "absolute path") {
		t.Fatal("relative input became an admissible canonical target", err)
	}
	if !bytes.Equal(before, stateBytes()) {
		t.Fatal("rejected child write changed state")
	}
	t.Run("linked-directory", func(t *testing.T) {
		alias := filepath.Join(t.TempDir(), "materials")
		if err := os.Symlink(parent.NativeRoot, alias); err != nil {
			t.Skipf("directory symlink unavailable: %v", err)
		}
		writer := workflow.WorkspaceWriter{Session: "child", Developer: true}
		if err := engine.RecordWorkspaceWrites(writer, []string{filepath.Join(alias, "requirements.md")}); err == nil {
			t.Fatal("linked target bypassed parent material protection")
		}
		if !bytes.Equal(before, stateBytes()) {
			t.Fatal("rejected linked write changed state")
		}
		path := filepath.Join(alias, "notes.md")
		if err := os.WriteFile(path, []byte("workspace note"), 0600); err != nil {
			t.Fatal(err)
		}
		if err := engine.RecordWorkspaceWrites(writer, []string{path}); err != nil {
			t.Fatal("legal linked target rejected", err)
		}
		saved, err := engine.Load()
		if err != nil {
			t.Fatal(err)
		}
		if writers := saved.State.WorkspaceWrites[vcs.CanonicalPath(filepath.Join(parent.NativeRoot, "notes.md"))]; len(writers) != 1 || writers[0] != writer {
			t.Fatalf("linked target was not recorded under its canonical identity: %v", writers)
		}
	})
	parent.PendingAsks = map[string]workflow.PendingAsk{"change": {Control: workflow.ControlRequestRequirementChange}}
	if err := engine.RecordWorkspaceWrites(workflow.WorkspaceWriter{Session: "child", Developer: true}, []string{filepath.Join(parent.NativeRoot, "requirements.md")}); err != nil {
		t.Fatal("current parent revision authority ignored", err)
	}
	saved, err := engine.Load()
	if err != nil {
		t.Fatal(err)
	}
	path := vcs.CanonicalPath(filepath.Join(parent.NativeRoot, "requirements.md"))
	if writers := saved.State.WorkspaceWrites[path]; len(writers) != 1 || writers[0] != (workflow.WorkspaceWriter{Session: "child", Developer: true}) {
		t.Fatalf("recorded path lost its canonical authority: %v", writers)
	}
}
