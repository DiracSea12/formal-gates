package app

import (
	"bytes"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"testing"

	"formal-gates/internal/app/runstate"
	"formal-gates/internal/engine/persistence"
	"formal-gates/internal/engine/workflow"
	"formal-gates/internal/settings"
)

func TestParentSampleReadsCurrentVerifiedRevision(t *testing.T) {
	d := startValidationDriver(t, nil)
	f := d.f
	sample := f.dependencies.runSources(f.root, f.admission, f.runtimeFiles).Parent
	initial, err := sample(f.runID)
	if err != nil || initial.State == nil || initial.State.RunID != f.runID {
		t.Fatal("could not sample the original parent", err)
	}
	path := filepath.Join(f.root, "parent-note.md")
	if err := os.WriteFile(path, []byte("parent workspace note"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := f.engine.RecordWorkspaceWrites(workflow.WorkspaceWriter{Session: "owner"}, []string{path}); err != nil {
		t.Fatal(err)
	}
	updated, err := sample(f.runID)
	if err != nil || updated.State == nil || updated.Revision != initial.Revision+1 || updated.State == initial.State || reflect.DeepEqual(updated.State.WorkspaceWrites, initial.State.WorkspaceWrites) {
		t.Fatal("new sampling did not read the newly committed parent", updated.Revision, err)
	}
	statePath := filepath.Join(f.stateDir, "state.json")
	original, err := os.ReadFile(statePath)
	if err != nil {
		t.Fatal(err)
	}
	var document map[string]json.RawMessage
	if err := json.Unmarshal(original, &document); err != nil {
		t.Fatal(err)
	}
	document["contentDigest"] = json.RawMessage(`"bad-digest"`)
	damaged, err := json.Marshal(document)
	if err != nil {
		t.Fatal(err)
	}
	if err := writeFileAtomic(statePath, damaged, 0600); err != nil {
		t.Fatal(err)
	}
	var mismatch *persistence.IntegrityMismatchError
	if value, err := sample(f.runID); value.State != nil || !errors.As(err, &mismatch) {
		t.Fatal("parent sample accepted a damaged content digest", err)
	}
	if err := writeFileAtomic(statePath, original, 0600); err != nil {
		t.Fatal(err)
	}
	restored, err := sample(f.runID)
	if err != nil || restored.Revision != updated.Revision || !reflect.DeepEqual(restored.State, updated.State) {
		t.Fatal("restoring the original parent did not recover the exact snapshot", err)
	}
	invalid := *restored.State
	invalid.Phase = "UNSUPPORTED_PHASE"
	fingerprint, _ := (workflow.Facts{}).Digest()
	if _, err := f.store.Save(persistence.Transaction{ExpectedRevision: restored.Revision, ExpectedFingerprint: fingerprint, CollectFingerprint: (workflow.Facts{}).Digest, Content: &invalid}); err != nil {
		t.Fatal(err)
	}
	if value, err := sample(f.runID); value.State != nil || err == nil || !bytes.Contains([]byte(err.Error()), []byte("unsupported run phase")) {
		t.Fatal("parent sample skipped domain validation on correctly hashed content", err)
	}
}

func TestChildProjectionUsesOneBoundParentWithoutChangingSnapshot(t *testing.T) {
	requireEndToEnd(t)
	master := splitMaster(t)
	child, _, err := createdSliceFacade(t, master.f, "lane-core", OwnerBinding{})
	if err != nil {
		t.Fatal(err)
	}
	snapshot, err := child.engine.Load()
	if err != nil {
		t.Fatal(err)
	}
	original, err := workflow.EncodeState(snapshot.State)
	if err != nil {
		t.Fatal(err)
	}
	file := filepath.Join(child.stateDir, "state.json")
	durable, err := os.ReadFile(file)
	if err != nil {
		t.Fatal(err)
	}
	sources := child.dependencies.runSources(child.root, child.admission, child.runtimeFiles)
	configuration, gates, parent := sources.Configuration, sources.RouteGates, sources.Parent
	var configurationReads, gateReads, parentReads int
	var sampled workflow.Snapshot
	sources.Configuration = func(name string) (settings.Configuration, error) {
		configurationReads++
		if name != snapshot.State.ConfigurationName() {
			t.Fatalf("configuration identity %q", name)
		}
		return configuration(name)
	}
	sources.RouteGates = func() ([]string, error) {
		gateReads++
		return gates()
	}
	sources.Parent = func(id string) (workflow.Snapshot, error) {
		parentReads++
		if id != master.f.runID {
			t.Fatalf("parent identity %q", id)
		}
		var err error
		sampled, err = parent(id)
		return sampled, err
	}
	run, err := loadOriginalRun(child.root, child.runID)
	if err != nil {
		t.Fatal(err)
	}
	loaded, err := run.loadState(workflow.Config{}, child.admission.acquire, sources)
	if err != nil {
		t.Fatal(err)
	}
	child.engine = loaded.engine
	var first workflow.Projection
	for _, existing := range []bool{false, true} {
		configurationReads, gateReads, parentReads = 0, 0, 0
		var projection workflow.Projection
		if existing {
			projection, err = child.engine.ProjectSnapshot(snapshot, runstate.Observation{})
		} else {
			projection, err = child.engine.Project(runstate.Observation{})
		}
		if err != nil || configurationReads != 1 || gateReads != 1 || parentReads != 1 {
			t.Fatalf("snapshot=%t reads=%d/%d/%d error=%v", existing, configurationReads, gateReads, parentReads, err)
		}
		if projection.Parent.State != sampled.State || projection.Parent.Revision != sampled.Revision || sampled.State.RunID != master.f.runID {
			t.Fatal("projection lost its exact sampled parent")
		}
		for _, node := range projection.ExecutionNodes {
			if node.Bypassed != sampled.State.SliceEnteredMainline(child.runID) {
				t.Fatal("execution nodes did not use the projected parent")
			}
		}
		if existing {
			if projection.Snapshot.State != snapshot.State || !reflect.DeepEqual(first.ExecutionNodes, projection.ExecutionNodes) || !reflect.DeepEqual(first.FlowProgress, projection.FlowProgress) {
				t.Fatal("validated snapshot projection changed its values or copied its state")
			}
		} else {
			first = projection
		}
	}
	view, err := child.project(&snapshot)
	if err != nil || view.MasterRunID != master.f.runID || view.SliceID != "lane-core" {
		t.Fatal("application lost its bound parent or slice", view.MasterRunID, view.SliceID, err)
	}
	after, err := workflow.EncodeState(snapshot.State)
	if err != nil || !bytes.Equal(original, after) {
		t.Fatal("projection changed its validated snapshot", err)
	}
	after, err = os.ReadFile(file)
	if err != nil || !bytes.Equal(durable, after) {
		t.Fatal("projection changed durable child state", err)
	}
}

func TestChildContinuationReusesBoundParentWithinEachOperation(t *testing.T) {
	requireEndToEnd(t)
	master := splitMaster(t)
	child, _, err := createdSliceFacade(t, master.f, "lane-core", OwnerBinding{})
	if err != nil {
		t.Fatal(err)
	}
	sources := child.dependencies.runSources(child.root, child.admission, child.runtimeFiles)
	parent := sources.Parent
	parentReads := 0
	sources.Parent = func(id string) (workflow.Snapshot, error) {
		parentReads++
		if id != master.f.runID {
			t.Fatalf("parent identity %q", id)
		}
		return parent(id)
	}
	reopen := func() {
		t.Helper()
		original, err := loadOriginalRun(child.root, child.runID)
		if err != nil {
			t.Fatal(err)
		}
		loaded, err := original.loadState(workflow.Config{}, child.admission.acquire, sources)
		if err != nil {
			t.Fatal(err)
		}
		child.engine = loaded.engine
		parentReads = 0
	}
	stateBytes := func() []byte {
		t.Helper()
		content, err := os.ReadFile(filepath.Join(child.stateDir, "state.json"))
		if err != nil {
			t.Fatal(err)
		}
		return content
	}
	reopen()
	before := stateBytes()
	preview, err := child.engine.NodeContinuationPreview("route")
	if err != nil || parentReads != 1 || preview.ParentRunID != master.f.runID || !bytes.Equal(before, stateBytes()) {
		t.Fatalf("preview reads=%d parent=%q error=%v", parentReads, preview.ParentRunID, err)
	}
	request := workflow.Event{ID: "continue-route", Kind: workflow.KindRequestControl, Request: &workflow.RequestPayload{
		Control: workflow.ControlContinueNode, Options: []workflow.AskOption{{ID: "approve", Label: "Continue"}},
		Continuation: &workflow.NodeContinuationRequest{Target: preview.To.ID},
	}}
	path := filepath.Join(master.f.root, "parent-note.md")
	if err := os.WriteFile(path, []byte("parent workspace note"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := master.f.engine.RecordWorkspaceWrites(workflow.WorkspaceWriter{Session: "owner"}, []string{path}); err != nil {
		t.Fatal(err)
	}
	reopen()
	preview, err = child.engine.NodeContinuationPreview("route")
	if err != nil || parentReads != 1 {
		t.Fatalf("refresh reads=%d error=%v", parentReads, err)
	}
	submit := func(event workflow.Event) {
		t.Helper()
		reopen()
		accepted, err := child.engine.Submit(event, runstate.Observation{UserConfirmed: true})
		if err != nil || parentReads != 1 || accepted.Status != "ACCEPTED" {
			t.Fatalf("event=%s parent reads=%d acceptance=%+v error=%v", event.ID, parentReads, accepted, err)
		}
		reopen()
		before := stateBytes()
		replayed, err := child.engine.Submit(event, runstate.Observation{})
		if err != nil || parentReads != 0 || !reflect.DeepEqual(replayed, accepted) || !bytes.Equal(before, stateBytes()) {
			t.Fatalf("replay sampled a parent or changed state: reads=%d error=%v", parentReads, err)
		}
	}
	submit(request)
	snapshot, err := child.engine.Load()
	if err != nil {
		t.Fatal(err)
	}
	ask := snapshot.State.PendingAsks[string(request.ID)]
	if !reflect.DeepEqual(ask.Continuation, &preview) {
		t.Fatal("saved continuation lost its sampled parent preview")
	}
	token, err := snapshot.Freshness(workflow.RequestID(request.ID))
	if err != nil {
		t.Fatal(err)
	}
	submit(workflow.Event{ID: "approve-route", Kind: workflow.KindDecide, Decide: &workflow.DecidePayload{
		Request: workflow.RequestID(request.ID), Token: token, Choice: "approve",
		Continuation: &workflow.NodeContinuationDecision{PreviewDigest: preview.Digest, FreshnessToken: token, Work: preview.Work, Reason: "Continue the current route"},
	}})
}
