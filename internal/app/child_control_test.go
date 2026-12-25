package app

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"formal-gates/internal/engine/testkit"
	"formal-gates/internal/host"
	"os"
	"path/filepath"
	"reflect"
	goruntime "runtime"
	"slices"
	"strings"
	"testing"

	"formal-gates/internal/app/runstate"
	developmentplan "formal-gates/internal/engine/plan"
	"formal-gates/internal/engine/review"
	"formal-gates/internal/engine/vcs"
	"formal-gates/internal/engine/workflow"
)

// Control tests use actual engine-created children and the normal app entry
// points. Worker payloads bind the exact signed workspace and requirement.
func controlChildren(t *testing.T) (*validationDriver, *validationDriver) {
	t.Helper()
	master := splitMaster(t)
	master.drive()
	s := driverState(t, master)
	f, err := testDependencies().Open(master.f.root, s.SliceChildren["lane-core"])
	if err != nil {
		t.Fatal(err)
	}
	run, err := f.Show()
	if err != nil {
		t.Fatal(err)
	}
	child := &validationDriver{t: t, f: f, run: run, revision: master.revision, git: f.vcs}
	child.drive()
	return master, child
}
func resetControl(t *testing.T, d *validationDriver) workflow.Event {
	t.Helper()
	request := testkit.RequestEvent(d.eventID(), workflow.ControlReset, workflow.AskOption{ID: "proceed", Label: "Reset with preview"})
	d.submit(request)
	state := driverState(t, d)
	ask := state.PendingAsks[string(request.ID)]
	if ask.Reset == nil || ask.Reset.Digest == "" || len(ask.Reset.Preserve) == 0 || len(ask.Reset.Clear) == 0 {
		t.Fatal("reset omitted preservation/cleanup preview")
	}
	return approveReset(t, d)
}

// approveReset accepts the open reset as displayed. The submission leaves the
// displayed event unchanged, so the same event replays its acceptance.
func approveReset(t *testing.T, d *validationDriver) workflow.Event {
	t.Helper()
	candidate, err := d.f.PrepareControl(ControlInput{Ask: askPosition(t, d.run, workflow.ControlReset), Choice: "proceed", Reason: "explicitly reset the flow and preserve development"})
	if err != nil {
		t.Fatal(err)
	}
	original, err := candidate.Event.CanonicalBytes()
	if err != nil {
		t.Fatal(err)
	}
	accepted, run, _, err := d.f.admitControl(candidate, controlUser, func(any) error { return nil })
	if err != nil || accepted.Status != "ACCEPTED" {
		t.Fatal("the displayed reset was not accepted", accepted, err)
	}
	d.run = run
	submitted, err := candidate.Event.CanonicalBytes()
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(original, submitted) {
		t.Fatalf("submit changed the caller's reset event:\noriginal %s\nsubmitted %s", original, submitted)
	}
	return candidate.Event
}
func confirmResetControl(t *testing.T, d *validationDriver) {
	t.Helper()
	d.drive()
	ask := d.run.PendingRequirementAsk
	if ask == nil {
		t.Fatal("reset omitted complete document re-confirmation")
	}
	pkg := ask.Package
	d.submit(workflow.Event{Kind: workflow.KindDecide, Decide: &workflow.DecidePayload{Request: workflow.RequestID(ask.RequestID), Token: ask.Token, Choice: "proceed", Requirement: &workflow.RequirementDecisionPayload{RequirementDecisionPackage: workflow.RequirementDecisionPackage{Intake: pkg.Intake, Coverage: pkg.Coverage, CandidateRevision: pkg.CandidateRevision, DeltaDigest: pkg.DeltaDigest, ImpactDigest: pkg.ImpactDigest, Source: pkg.Source, Classification: pkg.Classification, WorkDecisions: pkg.WorkDecisions, RedoProductReview: pkg.RedoProductReview, RedoStartReadiness: pkg.RedoStartReadiness, ResetRequestID: pkg.ResetRequestID}, BaseRevision: ask.BaseRevision, Reason: "confirm the complete registered requirement and solution"}}})
	state := driverState(t, d)
	if state.Validation != nil {
		generation := state.RequirementRevisions[len(state.RequirementRevisions)-1].StateRevision
		if state.Validation.Generation != generation {
			retainResetState(t, d, "confirmation-mismatch")
			t.Fatalf("reset inventory does not belong to its accepted local confirmation: validation=%+v requirement=%+v", state.Validation, state.RequirementRevisions[len(state.RequirementRevisions)-1])
		}
		for id, intent := range state.PendingHostActions {
			if intent.Adapter == nil || intent.Adapter.Operation != "op.workspace" && intent.Adapter.Operation != "op.candidate" {
				continue
			}
			raw, err := json.Marshal(intent.Adapter.Params)
			if err != nil {
				t.Fatal(err)
			}
			var params struct {
				Generation uint64 `json:"generation"`
			}
			if err := json.Unmarshal(raw, &params); err != nil {
				t.Fatal(err)
			}
			if params.Generation != generation {
				t.Fatalf("confirmed reset issued stale native work: action=%s intent=%d confirmation=%d", id, params.Generation, generation)
			}
		}
	}
	retainResetState(t, d, "confirmed")
}

// Preserve exact confirmation-boundary states as well as the final scenario.
// The existing test evidence sink has no effect on production behavior.
func retainResetState(t *testing.T, d *validationDriver, authority string) {
	t.Helper()
	destination := os.Getenv("FORMAL_GATES_TEST_EVIDENCE")
	if destination == "" {
		return
	}
	raw, err := os.ReadFile(filepath.Join(d.f.stateDir, "state.json"))
	if err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(destination, t.Name(), "reset-authority", authority+"-state.json")
	if err := os.MkdirAll(filepath.Dir(path), 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, raw, 0600); err != nil {
		t.Fatal(err)
	}
}

func assertPreservedTool(t *testing.T, native *vcs.Provider) {
	t.Helper()
	path := filepath.Join(native.Root(), "tool")
	tool, err := os.ReadFile(path)
	if err != nil || string(tool) != "#!/bin/sh\nexit 0\n" {
		t.Fatalf("accepted executable content changed: %q (%v)", tool, err)
	}
	info, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	if goruntime.GOOS != "windows" && info.Mode().Perm() != 0755 {
		t.Fatalf("accepted executable permissions changed: %o", info.Mode().Perm())
	}
	entry, err := native.Entry("HEAD", "tool")
	if err != nil || !strings.HasPrefix(entry, "100755 ") {
		t.Fatalf("accepted executable snapshot mode changed: %q (%v)", entry, err)
	}
	entries, err := native.IndexEntries()
	if err != nil {
		t.Fatal(err)
	}
	if !slices.ContainsFunc(entries, func(e vcs.IndexEntry) bool {
		return e.Path == "tool" && e.Mode == "100755" && e.Stage == 0
	}) {
		t.Fatal("accepted executable index mode changed", entries)
	}
}

// completeFixtureCleanup records that every resource of the pending cleanup was removed.
func completeFixtureCleanup(t *testing.T, d *validationDriver) {
	t.Helper()
	for id, intent := range driverState(t, d).PendingHostActions {
		var p workflow.CleanupParameters
		if intent.Adapter == nil || intent.Adapter.Operation != "op.cleanup" || decodeNativeParams(intent, &p) != nil {
			continue
		}
		for i := range p.Resources {
			p.Resources[i].Status = "CLEANED"
		}
		values, err := evidenceFields(workflow.WorkspaceCleanupReceipt{ParametersDigest: intent.PayloadDigest, Resources: p.Resources})
		if err != nil {
			t.Fatal(err)
		}
		receipt, err := workflow.NewAdapterHostActionReceiptEvent(d.eventID(), id, intent.Adapter.Operation, d.host(), intent.Correlation, intent.PayloadDigest, workflow.HostActionStatusExecuted, "", "", values)
		if err != nil {
			t.Fatal(err)
		}
		d.submit(receipt)
	}
}

// Accepting a reset needs no explanation; the program owns the reasons of the
// work decisions it re-registers.
func TestResetAcceptsWithoutReason(t *testing.T) {
	t.Parallel()
	d := newValidationDriver(t, "quality")
	request := testkit.RequestEvent(d.eventID(), workflow.ControlReset, workflow.AskOption{ID: "proceed", Label: "Reset with preview"})
	d.submit(request)
	ask := driverState(t, d).PendingAsks[string(request.ID)]
	token, err := d.f.Freshness(ask.RequestID)
	if err != nil {
		t.Fatal(err)
	}
	if accepted := d.submit(workflow.Event{Kind: workflow.KindDecide, Decide: &workflow.DecidePayload{Request: workflow.RequestID(ask.RequestID), Token: token, Choice: "proceed", Reset: &workflow.ResetDecision{PreviewDigest: ask.Reset.Digest}}}); accepted.Status != "ACCEPTED" {
		t.Fatalf("reset without a reason was rejected: %+v", accepted)
	}
	completeFixtureCleanup(t, d)
	d.drive()
	confirm := d.run.PendingRequirementAsk
	if confirm == nil || len(confirm.Package.WorkDecisions) == 0 {
		t.Fatal("reset omitted its work re-confirmation")
	}
	pkg := confirm.Package
	if accepted := d.submit(workflow.Event{Kind: workflow.KindDecide, Decide: &workflow.DecidePayload{Request: workflow.RequestID(confirm.RequestID), Token: confirm.Token, Choice: "proceed", Requirement: &workflow.RequirementDecisionPayload{RequirementDecisionPackage: workflow.RequirementDecisionPackage{Intake: pkg.Intake, Coverage: pkg.Coverage, CandidateRevision: pkg.CandidateRevision, DeltaDigest: pkg.DeltaDigest, ImpactDigest: pkg.ImpactDigest, Source: pkg.Source, Classification: pkg.Classification, WorkDecisions: pkg.WorkDecisions, RedoProductReview: pkg.RedoProductReview, RedoStartReadiness: pkg.RedoStartReadiness, ResetRequestID: pkg.ResetRequestID}, BaseRevision: confirm.BaseRevision}}}); accepted.Status != "ACCEPTED" {
		t.Fatalf("reset re-confirmation without a reason was rejected: %+v", accepted)
	}
	if revisions := driverState(t, d).RequirementRevisions; revisions[len(revisions)-1].ResetRequestID != ask.RequestID {
		t.Fatal("reset re-confirmation was not registered")
	}
}

func TestResetPreservesNativeAndScopedAuthority(t *testing.T) {
	requireEndToEnd(t)
	t.Parallel()
	master, child, _, ready := deliveredChildCheckpoint(t, validationDocument)
	before := driverState(t, child)
	parentBefore := driverState(t, master)
	raw, err := os.ReadFile(filepath.Join(child.f.vcs.Root(), "requirements.md"))
	if err != nil {
		t.Fatal(err)
	}
	reset := resetControl(t, child)
	child.drive()
	pending := driverState(t, child)
	if !pending.ResetPending() || !pending.Decisions[string(reset.Decide.Request)].Reset.Applied {
		t.Fatal("reset did not preserve its pending confirmation authority")
	}
	retainResetState(t, child, "unconfirmed")
	unchanged, err := os.ReadFile(filepath.Join(child.f.stateDir, "state.json"))
	if err != nil {
		t.Fatal(err)
	}
	for range 2 {
		if err := child.f.engine.SyncParentRequirement(driverState(t, master), runstate.Observation{}); err != nil {
			t.Fatal(err)
		}
	}
	observation := workflow.Event{ID: workflow.EventID(child.eventID()), Kind: workflow.KindOperatorObservation, Observation: &workflow.OperatorObservationPayload{Subject: pending.RequirementRevision(), Validation: &workflow.ValidationObservation{Kind: "REQUIREMENT", RequirementRevision: pending.RequirementRevision(), Document: string(raw)}}}
	if _, _, err := child.f.Submit(observation); err == nil {
		t.Fatal("ordinary requirement observation bypassed reset re-confirmation")
	} else {
		var rejected *workflow.RejectedError
		if !errors.As(err, &rejected) || rejected.Code != workflow.CodeValidationEvidenceRejected {
			t.Fatal("pending reset did not reject through the requirement inventory owner", err)
		}
	}
	afterObservation, err := os.ReadFile(filepath.Join(child.f.stateDir, "state.json"))
	if err != nil || !bytes.Equal(unchanged, afterObservation) {
		t.Fatal("parent sync or rejected observation changed pending reset authority", err)
	}
	child.reopen()
	confirmResetControl(t, child)
	state := driverState(t, child)
	assertResetResourceOwnership(t, child, before, reset)
	after, err := os.ReadFile(filepath.Join(child.f.vcs.Root(), "requirements.md"))
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(raw, after) || state.BaseSnapshot != before.BaseSnapshot || state.InitialSnapshot != before.InitialSnapshot || state.DevelopmentSnapshot() != before.DevelopmentSnapshot() || state.AcceptedNativeSnapshot() != before.AcceptedNativeSnapshot() || state.RouteConfirmed != before.RouteConfirmed || !reflect.DeepEqual(state.SelectedGates, before.SelectedGates) || !reflect.DeepEqual(state.Topology, before.Topology) || state.SliceChild.RequirementRevision != before.SliceChild.RequirementRevision {
		t.Fatal("reset changed native content or child origin")
	}
	if !reflect.DeepEqual(driverState(t, master).ReviewSeries, parentBefore.ReviewSeries) || len(state.ReviewSeries.ProductReview.RawCandidates) != 0 {
		t.Fatal("child reset changed parent review authority")
	}
	parent := driverState(t, master)
	if parent.SliceReceipts[child.f.runID].Digest != ready.Digest || parent.SliceReceiptCurrent(ready) || parent.SliceResetAuthorities[child.f.runID].Decision.RequestID != string(reset.Decide.Request) {
		t.Fatal("child reset changed immutable evidence or retained its successful qualification")
	}
	assertPreservedTool(t, child.f.vcs)
	if _, _, err = child.f.Submit(reset); err != nil {
		t.Fatal("reset replay was not stable", err)
	}
	child.reopen()
	child.drive()
	fresh := driverState(t, child)
	if fresh.Validation.Generation <= before.Validation.Generation || len(fresh.Validation.Waves) != 1 || fresh.Validation.Waves[0].Status != "COLLECTING" {
		t.Fatal("reset did not rebuild the current validation obligations")
	}
	for _, target := range fresh.Validation.Waves[0].Targets {
		for _, old := range before.Validation.Waves {
			if old.Targets[target.Task.String()] != nil {
				t.Fatal("reset reused a retired validation task")
			}
		}
	}
	completeSliceGates(t, child)
	child.drive()
	current := driverState(t, master)
	receipt := current.SliceReceipts[child.f.runID]
	if receipt.Digest == ready.Digest || !current.SliceReceiptCurrent(receipt) || len(current.SliceReceiptHistory) != 1 || current.SliceReceiptHistory[0].Digest != ready.Digest || receipt.Receipt.ResetRequestID != string(reset.Decide.Request) {
		t.Fatal("reset did not replace the retired child qualification exactly once")
	}
	acceptedCost := current.Cost
	child.reopen()
	child.drive()
	master.reopen()
	master.drive()
	current = driverState(t, master)
	if current.SliceReceipts[child.f.runID].Digest != receipt.Digest || len(current.SliceReceiptHistory) != 1 || !reflect.DeepEqual(current.Cost, acceptedCost) {
		t.Fatal("reset receipt replay changed accepted evidence or cost")
	}
}

// Native cleanup proves ownership by registered resource identity. Every
// scratch path and ref in the accepted preview must disappear, while the
// actual development workspace and native target retain their original bytes.
func assertResetResourceOwnership(t *testing.T, d *validationDriver, before *workflow.State, reset workflow.Event) {
	t.Helper()
	state := driverState(t, d)
	preview := state.PendingAsks[string(reset.Decide.Request)].Reset
	var cleaned []workflow.NativeResource
	roles := map[string]bool{}
	for id, resource := range before.NativeResources {
		if resource.Status == "CLEANED" {
			continue
		}
		included := slices.ContainsFunc(preview.Resources, func(r workflow.NativeResource) bool { return r.ID == id })
		if resource.Role == "gate" || resource.Role == "candidate" {
			roles[resource.Role] = true
			if resource.Identity != before.DevelopmentSnapshot() || !included {
				t.Fatal("distinct equal-snapshot scratch was excluded from reset cleanup", resource)
			}
		}
		if included {
			want := resource
			want.Status = "CLEANED"
			if state.NativeResources[id] != want {
				t.Fatal("reset did not accept exact cleanup resource evidence", resource)
			}
			if _, err := os.Stat(resource.Path); !os.IsNotExist(err) {
				t.Fatal("reset left a registered scratch path", resource.Path, err)
			}
			if _, err := (vcs.ExecRunner{}).Run(d.f.vcs.Root(), "git", "show-ref", "--verify", resource.Ref); err == nil {
				t.Fatal("reset left a registered scratch ref", resource.Ref)
			}
		} else if resource.Role == "development" {
			if state.NativeResources[id] != resource {
				t.Fatal("reset changed retained development registration")
			}
			for _, root := range []string{resource.Path, d.f.vcs.Root()} {
				tree, err := vcs.New(root, nil).TreeDigest(before.DevelopmentSnapshot())
				if err != nil || tree != before.Validation.Candidate.Digest {
					t.Fatal("retained development/native target lost its complete candidate", root, tree, err)
				}
			}
		}
	}
	if !roles["gate"] || !roles["candidate"] {
		t.Fatal("reset fixture did not create both distinct equal-snapshot scratch roles")
	}
	for _, resource := range preview.Resources {
		resource.Status = "CLEANED"
		cleaned = append(cleaned, resource)
	}
	for _, receipt := range state.HostActionReceipts {
		if receipt.AdapterOperation != "op.cleanup" || receipt.Status != workflow.HostActionStatusExecuted {
			continue
		}
		var evidence workflow.WorkspaceCleanupReceipt
		raw, err := json.Marshal(receipt.AdapterEvidence.Values)
		if err != nil || json.Unmarshal(raw, &evidence) != nil || !reflect.DeepEqual(evidence.Resources, cleaned) || evidence.ParametersDigest != receipt.PayloadDigest {
			t.Fatal("durable reset cleanup receipt differs from the exact approved scope")
		}
		return
	}
	t.Fatal("reset omitted its durable cleanup receipt")
}

// A merged slice that is reset keeps its development. Its new delivery enters
// the main line again and the whole validation runs on it.
func TestResetSliceRejoinsMainline(t *testing.T) {
	requireEndToEnd(t)
	t.Parallel()
	r := mergedSlicesRun(t)
	r.reset("parser", "")
	r.assertDelivered(4, map[string]string{"parser.go": "package main\n", "command.go": "package main\n", "tooling.go": "package main\n"})
	if waves := r.state().Validation.Waves; len(waves) != 2 || waves[0].Status != "INVALIDATED" {
		t.Fatal("the validation of the replaced delivery was kept", len(waves), waves[0].Status)
	}
}

func TestMasterResetCascadesOneConfirmation(t *testing.T) {
	requireEndToEnd(t)
	t.Parallel()
	master, child := controlChildren(t)
	for id := range master.run.PendingActions {
		master.receipt(id)
	}
	resetControl(t, master)
	master.completeWorkerTerminations()
	child.drive()
	confirmResetControl(t, master)
	child.drive()
	state := driverState(t, child)
	if state.ResetPending() || state.SliceChild.ParentReset == nil || !state.SliceChild.ParentReset.Decision.Reset.Confirmed {
		t.Fatal("master reset required an independent child decision")
	}
	if driverState(t, master).ReviewSeries.ProductReview.Completed() != 0 || driverState(t, master).ReviewSeries.StartReadiness.Completed() != 0 {
		t.Fatal("explicit reset did not rebuild review quotas")
	}
}

func TestMasterResetPreservesPlannedAndPreparingChildren(t *testing.T) {
	requireEndToEnd(t)
	t.Parallel()
	for _, created := range []int{0, 1} {
		t.Run(fmt.Sprint(created), func(t *testing.T) {
			master := plannedSplitMaster(t)
			submit := func(event workflow.Event) {
				t.Helper()
				accepted, run, err := submitDirectUser(t, master.f, event)
				if err != nil || accepted.Status != "ACCEPTED" {
					t.Fatalf("submit prepared master control %s: %+v %v", event.Kind, accepted, err)
				}
				master.run = run
				t.Logf("accepted prepared master control: event=%s kind=%s revision=%d", event.ID, event.Kind, accepted.Revision)
			}
			unlock, err := master.f.acquireNativeWindow()
			if err != nil {
				t.Fatal(err)
			}
			err = func() error {
				defer unlock()
				state := driverState(t, master)
				digest, err := master.f.vcs.TreeDigest(state.AcceptedNativeSnapshot())
				if err != nil {
					return err
				}
				if err := master.f.engine.PrepareChildren(digest, runstate.Observation{}); err != nil {
					return err
				}
				return nil
			}()
			if err != nil {
				t.Fatal(err)
			}
			planned := driverState(t, master).ChildCreation
			if planned == nil || len(planned.Children) != 2 {
				t.Fatal("prepared master omitted its two planned children")
			}
			assertPrepared := func(establishedCount int) {
				t.Helper()
				state := driverState(t, master)
				if !reflect.DeepEqual(state.ChildCreation, planned) || len(state.SliceChildren) != 0 {
					t.Fatal("prepared master changed planned identities or released child authority")
				}
				for i, plan := range planned.Children {
					directory := filepath.Join(master.f.root, EngineNamespace, plan.RunID)
					established, err := runDirectoryEstablished(directory)
					if err != nil || established != (i < establishedCount) {
						t.Fatal("prepared child directory differs from the requested boundary", plan.RunID, established, err)
					}
					if i >= establishedCount {
						if _, err := os.Stat(directory); !errors.Is(err, os.ErrNotExist) {
							t.Fatal("unstarted planned child already has a directory", directory, err)
						}
					}
					resource := state.NativeResources[plan.ResourceID]
					if resource.Status != "PLANNED" {
						t.Fatal("prepared child workspace has already advanced", resource)
					}
					if _, err := os.Stat(resource.Path); !errors.Is(err, os.ErrNotExist) {
						t.Fatal("prepared child already has a workspace", resource.Path, err)
					}
					t.Logf("prepared child boundary: run=%s established=%t released=false resource=%s workspace=%s exists=false", plan.RunID, established, resource.Status, resource.Path)
				}
			}
			assertPrepared(0)
			var child *Application
			if created != 0 {
				child, err = master.f.prepareChild(driverState(t, master), planned.Children[0], OwnerBinding{})
				if err != nil {
					t.Fatal(err)
				}
				current, err := child.engine.Load()
				if err != nil {
					t.Fatal(err)
				}
				if current.State.Phase != workflow.PhasePreparing || current.State.InitialSnapshot != "" || current.State.SliceChild == nil || current.State.SliceChild.MasterRunID != master.f.runID {
					t.Fatal("bootstrapped child is not awaiting its original parent release")
				}
				t.Logf("bootstrapped child boundary: run=%s phase=%s initial=%q", child.runID, current.State.Phase, current.State.InitialSnapshot)
			}
			assertPrepared(created)
			retainResetState(t, master, "prepared")
			master.reopen()
			request := testkit.RequestEvent(master.eventID(), workflow.ControlReset, workflow.AskOption{ID: "proceed", Label: "Reset with preview"})
			submit(request)
			ask := driverState(t, master).PendingAsks[string(request.ID)]
			if ask.Reset == nil || ask.Reset.Digest == "" || len(ask.Reset.Preserve) == 0 || len(ask.Reset.Clear) == 0 {
				t.Fatal("reset omitted preservation/cleanup preview")
			}
			reset := approveReset(t, master)
			if child != nil {
				unlock, err := child.acquireWriteWindow()
				if err != nil {
					t.Fatal(err)
				}
				unlock()
			}
			retainResetState(t, master, "unconfirmed")
			state := driverState(t, master)
			preview := state.PendingAsks[string(reset.Decide.Request)].Reset
			var ids []string
			for _, plan := range planned.Children {
				ids = append(ids, plan.RunID)
			}
			if !reflect.DeepEqual(preview.Children, ids) || len(preview.ChildPreviews) != created || preview.Digest != preview.CanonicalDigest() {
				t.Fatal("reset preview confused planned members with established child scope")
			}
			if child != nil {
				approved := preview.ChildPreviews[0]
				if approved.RunID != child.runID || approved.Digest != approved.CanonicalDigest() {
					t.Fatal("reset omitted the exact preparing child scope")
				}
			}
			assertScope := func(confirmed bool) {
				state := driverState(t, master)
				if !reflect.DeepEqual(state.ChildCreation, planned) || len(state.SliceChildren) != 0 {
					t.Fatal("reset changed planned identities or released child authority")
				}
				for i, plan := range planned.Children {
					established, err := runDirectoryEstablished(filepath.Join(master.f.root, EngineNamespace, plan.RunID))
					if err != nil || !confirmed && established != (i < created) {
						t.Fatal("unconfirmed reset changed its established child scope", plan.RunID, err)
					}
					if established {
						prepared, err := master.f.dependencies.Open(master.f.root, plan.RunID)
						if err != nil {
							t.Fatal(err)
						}
						actual, err := prepared.engine.Load()
						if err != nil {
							t.Fatal(err)
						}
						expected, err := state.ChildStart(plan)
						if err != nil {
							t.Fatal(err)
						}
						binding := actual.State.SliceChild
						if actual.State.RunID != plan.RunID || actual.State.Phase != workflow.PhasePreparing || actual.State.InitialSnapshot != "" || len(actual.State.Attempts) != 0 || len(actual.State.PendingActions()) != 0 || binding == nil || binding.MasterRunID != expected.Binding.MasterRunID || binding.SliceID != expected.Binding.SliceID || binding.RequirementRevision != expected.Binding.RequirementRevision || binding.PlanID != expected.Binding.PlanID || !reflect.DeepEqual(actual.State.InheritedDevelopmentPlan(), expected.Plan) {
							t.Fatal("prepared metadata crossed its original identity or business execution boundary")
						}
					}
					resource := state.NativeResources[plan.ResourceID]
					if resource.Status != "PLANNED" {
						t.Fatal("pending parent review advanced child workspace authority", resource)
					}
					if _, err := os.Stat(resource.Path); !errors.Is(err, os.ErrNotExist) {
						t.Fatal("reset created an unstarted child workspace", resource.Path, err)
					}
				}
				if child == nil {
					return
				}
				current, err := child.engine.Load()
				if err != nil {
					t.Fatal(err)
				}
				authority := current.State.SliceChild.ParentReset
				local := current.State.Decisions[string(reset.Decide.Request)].Reset
				if current.State.Phase != workflow.PhasePreparing || authority == nil || !reflect.DeepEqual(authority.Preview, preview.ChildPreviews[0]) || local == nil || !local.Applied || local.Confirmed != confirmed || authority.Decision.Reset.Confirmed != confirmed {
					t.Fatal("preparing child did not retain the original parent reset scope and phase")
				}
			}
			assertScope(false)
			master.reopen()
			master.drive()
			assertScope(false)
			confirmResetControl(t, master)
			assertScope(true)
			if _, _, err := master.f.Submit(reset); err != nil {
				t.Fatal("reset decision replay lost its original acceptance", err)
			}
			master.reopen()
			assertScope(true)
			master.drive()
			assertScope(true)
			product := ""
			for id, pending := range master.run.PendingActions {
				if pending.ReviewSeries == review.ProductReview {
					product = id
				}
			}
			input, issued := driverState(t, master).WorkerInput(product, master.f.definition)
			if product == "" || !issued || input.Review == nil || input.Review.Action != review.ProductReview || input.Review.RequirementRevision != master.revision {
				t.Fatal("retained split did not dispatch its current parent product review")
			}
			passPreDevelopmentReviews(t, master, splitCommandPlan(), review.ProductReview)
			assertScope(true)
			passPreDevelopmentReviews(t, master, splitCommandPlan(), review.StartReadiness)
			master.drive()
			master.reopen()
			master.drive()
			state = driverState(t, master)
			if !reflect.DeepEqual(state.ChildCreation, planned) || !state.PreDevelopmentReviewsSatisfied() || len(state.SliceChildren) != len(planned.Children) {
				t.Fatal("reviewed parent did not release the original planned children")
			}
			for _, plan := range planned.Children {
				proof, found := state.ChildWorkspaceProof(plan)
				if !found || state.SliceChildren[plan.SliceID] != plan.RunID || proof.Resource != state.NativeResources[plan.ResourceID] {
					t.Fatal("released child lacks its original exact workspace proof")
				}
				digest, err := master.f.vcs.At(proof.Resource.Path, proof.Resource.Handle).TreeDigest(proof.Resource.Identity)
				if err != nil || digest != proof.Digest {
					t.Fatal("released child workspace differs from its durable proof", err)
				}
				active, err := master.f.dependencies.Open(master.f.root, plan.RunID)
				if err != nil {
					t.Fatal(err)
				}
				actual, err := active.engine.Load()
				if err != nil {
					t.Fatal(err)
				}
				if actual.State.RunID != plan.RunID || actual.State.Phase == workflow.PhasePreparing || actual.State.InitialSnapshot != proof.Resource.Identity || actual.State.SliceChild.PlanID != planned.PlanID || actual.State.SliceChild.ParentReviewPending {
					t.Fatal("reviewed child did not activate from its original release")
				}
			}
			if _, _, err := master.f.Submit(reset); err != nil {
				t.Fatal("completed reset replay lost its original acceptance", err)
			}
			master.reopen()
			if !reflect.DeepEqual(driverState(t, master).ChildCreation, planned) || len(driverState(t, master).SliceChildren) != len(planned.Children) {
				t.Fatal("reopening reset replay changed the released original identities")
			}
		})
	}
}

func TestResetRebuildsStandaloneValidationFromRetainedDevelopment(t *testing.T) {
	requireEndToEnd(t)
	t.Parallel()
	for _, gates := range [][]string{{"quality", "security"}, {"blackbox", "security"}} {
		t.Run(fmt.Sprint(gates), func(t *testing.T) {
			d := nativeMasterDriver(t)
			passPreDevelopmentReviews(t, d, commandPlan())

			d.confirmRoute(routeDecisionForGates(gates))
			d.drive()
			id, input := planBatchAction(d, "command")
			if gates[0] == "quality" {
				d.receipt(id)
				invalid := workflow.ValidationResult{Binding: input.Binding, Status: "PASS", Development: &workflow.DevelopmentEvidence{Paths: []string{"app.go"}, Summary: "implementation without required completion evidence"}}
				acceptance := d.submit(workflow.Event{Kind: workflow.KindWorkerResult, Result: &workflow.WorkerResultPayload{ActionID: id, Provider: d.host(), Outcome: workflow.OutcomePass, PayloadDigest: "missing-completion", Validation: &invalid}})
				if acceptance.Status != "REJECTED_INVALID_RESULT" {
					t.Fatalf("missing completion was not rejected: %+v", acceptance)
				}
				d.drive()
				retry, current := planBatchAction(d, "command")
				if retry == id || current.Binding.Task != input.Binding.Task || driverState(t, d).Guard.UsedRetries != 1 {
					t.Fatal("retry lost original task or consumption")
				}
				id, input = retry, current
			}
			if err := os.WriteFile(filepath.Join(input.Workspace.Path, "app_test.go"), []byte("package main\n"), 0600); err != nil {
				t.Fatal(err)
			}
			evidence := batchEvidence(input)
			evidence.Paths = append(evidence.Paths, "app_test.go")
			d.business(id, workflow.ValidationResult{Binding: input.Binding, Status: "PASS", Development: evidence})
			d.drive()
			freezeCases := func() {
				if !slices.Contains(gates, "blackbox") {
					return
				}
				id, input := d.action("engine.qa.design.v6")
				manifest := simpleManifest(input)
				d.business(id, workflow.ValidationResult{Binding: input.Binding, Status: "PASS", Manifest: &manifest})
				d.drive()
				id, input = d.action("engine.qa.review.rationale.v2")
				review := approvedReview(manifest)
				d.business(id, workflow.ValidationResult{Binding: input.Binding, Status: "PASS", Review: &review})
				d.drive()
			}
			freezeCases()
			before := driverState(t, d)
			if gates[0] == "quality" && before.Guard.UsedRetries != 1 {
				t.Fatal("completed development lost retry consumption")
			}
			for id := range d.run.PendingActions {
				d.receipt(id)
			}
			reset := resetControl(t, d)
			d.completeWorkerTerminations()
			d.reopen()
			confirmResetControl(t, d)
			d.drive()
			passPreDevelopmentReviews(t, d, commandPlan())
			freezeCases()
			fresh := driverState(t, d)
			if gates[0] == "quality" && fresh.Guard.UsedRetries != 1 {
				t.Fatalf("reset lost retry consumption of retained completed development: before=%d after=%d", before.Guard.UsedRetries, fresh.Guard.UsedRetries)
			}
			if fresh.DevelopmentSnapshot() != before.DevelopmentSnapshot() || fresh.BaseSnapshot != before.BaseSnapshot || fresh.AcceptedNativeSnapshot() != before.AcceptedNativeSnapshot() || len(fresh.Validation.Waves) != 1 {
				t.Fatal("standalone reset changed retained development or failed to rebuild validation")
			}
			for _, target := range fresh.Validation.Waves[0].Targets {
				for _, old := range before.Validation.Waves {
					if old.Targets[target.Task.String()] != nil {
						t.Fatal("standalone reset reused a retired validation duty")
					}
				}
			}
			if slices.Contains(gates, "blackbox") {
				id, input := d.action("engine.qa.execution.v4")
				report := executionFor(input)
				tool, environment := workflow.ExecutionIdentities(input.ExecutionFacts)
				d.business(id, workflow.ValidationResult{Binding: input.Binding, Status: "PASS", Execution: &report, Tool: tool, Environment: environment})
			}
			for _, target := range fresh.Validation.Waves[0].Targets {
				if target.Kind == "GATE" {
					id, input := d.gateAction(target.Gate)
					d.business(id, workflow.ValidationResult{Binding: input.Binding, Status: "PASS"})
				}
			}
			d.drive()
			if d.run.Status != "COMPLETE" {
				t.Fatal("current standalone validation did not reach native delivery")
			}
			if _, _, err := d.f.Submit(reset); err != nil {
				t.Fatal("completed reset replay lost its original acceptance", err)
			}
		})
	}
}
func TestMasterRequirementBarrierProtectsChildWrites(t *testing.T) {
	requireEndToEnd(t)
	t.Parallel()
	master, child := controlChildren(t)
	child.drive()
	request := testkit.RequestEvent(master.eventID(), workflow.ControlRequestRequirementChange, workflow.AskOption{ID: "proceed", Label: "Revise"}, workflow.AskOption{ID: "abort", Label: "Keep"})
	master.submit(request)
	route := developmentplan.RouteDecision{Gates: []string{"quality"}, Selected: []string{"quality"}}
	child.configureRoute(&route)
	if err := controlError(t, child, workflow.ControlSelectRoute, "approve", workflow.ReviewDecisionPayload{Route: &route}); err == nil {
		t.Fatal("master barrier admitted child route")
	}
	if _, err := child.f.PrepareCandidate(""); err == nil {
		t.Fatal("master barrier admitted promotion")
	}
	state := driverState(t, child)
	if !state.RequirementBarrierActive() || state.SliceChild.ParentChange == nil {
		t.Fatal("child omitted exact parent authority")
	}
}

func TestChildDeveloperWriteFollowsParentRequirementHold(t *testing.T) {
	requireEndToEnd(t)
	t.Parallel()
	master, child := controlChildren(t)
	child.confirmRoute(routeDecisionForGates([]string{"quality"}))
	child.drive()
	action, _ := child.action("engine.development.batch.v6")
	operation, err := fixtureExecution(t, child.f, action)
	if err != nil || operation.ReadOnly {
		t.Fatalf("missing original writable child execution: %+v %v", operation, err)
	}
	child.submit(executionEvent(t, executionStarted(t, operation)))
	dependencies := child.f.dependencies
	dependencies.NativeStartVerifier = func(provider, directory string, _ workflow.NativeHandle, _ []byte) (string, error) {
		if directory != operation.Directory || provider != installProvider(operation.Provider) {
			t.Fatalf("write observer changed the issued child: %s %s", provider, directory)
		}
		return operation.Ref.ExecutionID, nil
	}
	request := fixtureNativeRequest(t, operation)
	write := func(name string) error {
		access, err := dependencies.AdmitWorkspaceExecution(operation.Directory, request)
		if err != nil {
			return err
		}
		defer access.Release()
		path := filepath.Join(operation.Workspace, name)
		if err := dependencies.RecordWorkerWrites(operation.Directory, request, []string{path}); err != nil {
			return err
		}
		return os.WriteFile(path, []byte(name), 0600)
	}
	if err := write("before-hold.txt"); err != nil {
		t.Fatal(err)
	}
	master.drive()
	change, err := master.f.PrepareControl(ControlInput{Request: workflow.ControlRequestRequirementChange})
	if err != nil {
		t.Fatal(err)
	}
	accepted, held, err := master.f.SubmitConversationControl(host.Call{}, change)
	if err != nil || accepted.Status != "ACCEPTED" || held.PendingRequirementAsk == nil || held.PendingRequirementAsk.RequestID != accepted.RequestID {
		t.Fatalf("parent did not open its original requirement hold: %+v %v", accepted, err)
	}
	const name = "during-hold.txt"
	var rejection *workflow.RejectedError
	if err := write(name); !errors.As(err, &rejection) || rejection.Code != workflow.CodeChangeBarrierActive {
		t.Fatalf("original child write did not receive the parent requirement barrier: %v", err)
	}
	if _, err := os.Stat(filepath.Join(operation.Workspace, name)); !os.IsNotExist(err) {
		t.Fatalf("blocked child edit changed its workspace: %v", err)
	}
	parentChange := driverState(t, child).SliceChild.ParentChange
	if parentChange == nil || !parentChange.Pending || parentChange.RequestID != accepted.RequestID {
		t.Fatalf("child lost the original parent request: %+v", parentChange)
	}
	keep, err := master.f.PrepareControl(ControlInput{Ask: askPosition(t, held, workflow.ControlRequestRequirementChange), Choice: "abort", Reason: "Keep the confirmed requirement and the original child work"})
	if err != nil {
		t.Fatal(err)
	}
	accepted, released, err := master.f.SubmitUserControl(host.Call{}, keep, func(value any) error {
		if !reflect.DeepEqual(value, keep) {
			t.Fatal("confirmation lost the original pending request")
		}
		return nil
	})
	if err != nil || accepted.Status != "ACCEPTED" || released.PendingRequirementAsk != nil {
		t.Fatalf("parent did not release its original requirement hold: %+v %v", accepted, err)
	}
	const resumed = "after-hold.txt"
	if err := write(resumed); err != nil {
		t.Fatal(err)
	}
	if body, err := os.ReadFile(filepath.Join(operation.Workspace, resumed)); err != nil || string(body) != resumed {
		t.Fatalf("original child write did not resume after the hold: %q %v", body, err)
	}
}

func TestMasterRequirementConfirmationCarriesChildOrigin(t *testing.T) {
	requireEndToEnd(t)
	t.Parallel()
	master, child := controlChildren(t)
	master.reopen()
	origin := driverState(t, child).SliceChild.RequirementRevision
	intake := driverState(t, child).IntakeConfirmationReceipt
	document := validationDocument + "\n"
	priorPlan := driverState(t, master).ReadinessProposal()
	confirmValidationDocument(master, "", nil, document, false)
	refreshValidationPlan(master, priorPlan)
	master.drive()
	child.drive()
	state := driverState(t, child)
	if state.RequirementRevision() != driverState(t, master).RequirementRevision() || state.SliceChild.RequirementRevision != origin || !reflect.DeepEqual(state.IntakeConfirmationReceipt, intake) || state.SliceChild.ParentChange == nil || state.SliceChild.ParentChange.DecisionDigest == "" {
		t.Fatal("cascade changed origin or lost confirmation authority")
	}
	request := testkit.RequestEvent(child.eventID(), workflow.ControlRequestRequirementChange, workflow.AskOption{ID: "proceed", Label: "Independent child revision"})
	if _, _, err := child.f.Submit(request); err == nil {
		t.Fatal("child accepted independent requirement authority")
	}
}
func TestAbortedSliceSupersedesReadyReceipt(t *testing.T) {
	requireEndToEnd(t)
	t.Parallel()
	owner := filepath.Join(t.TempDir(), "owner.jsonl")
	writeTranscript(t, owner, []string{intervalBaseLine})
	master := receiptMaster(t, OwnerBinding{Session: "fixture-controller", Transcript: owner, Provider: meteredProvider})
	child := receiptChild(t, master, "core", "lane-core")
	writeTranscript(t, owner, []string{intervalBaseLine, intervalDuringLine})
	promoteReceiptChild(t, child)
	ready := publishReceiptChild(t, child)
	child.drive()
	if ready.Receipt.Cost.Owner == nil || *ready.Receipt.Cost.Owner != (workflow.OwnerCost{Source: workflow.CostTranscript, TotalInputTokens: 17, InputCacheHitTokens: 2, InputCacheMissTokens: 15, OutputTokens: 8}) {
		t.Fatal("successful receipt lacks its actual nonzero owner interval")
	}
	readyCost := driverState(t, master).Cost
	abortRun(t, child)
	child.drive()
	master.drive()
	s := driverState(t, master)
	accepted := s.SliceReceipts[child.f.runID]
	if accepted.Receipt.Status != "ABORTED" || accepted.Receipt.Abort == nil || accepted.Digest == ready.Digest {
		t.Fatal("abort did not replace successful receipt")
	}
	if !reflect.DeepEqual(accepted.Receipt.Cost.Owner, ready.Receipt.Cost.Owner) || !reflect.DeepEqual(s.Cost, readyCost) || len(s.SliceReceiptHistory) != 1 || s.SliceReceiptHistory[0].Digest != ready.Digest {
		t.Fatal("receipt replacement duplicated nonzero owner usage or lost original evidence")
	}
	if master.run.Next.Kind != workflow.KindAsk {
		t.Fatal("aborted member became a tasks-in-flight wait")
	}
	before := s.Cost
	if err := master.f.acceptSliceReceipt(accepted); err != nil {
		t.Fatal(err)
	}
	if err := master.f.acceptSliceReceipt(ready); err != nil {
		t.Fatal(err)
	}
	current := driverState(t, master)
	if current.SliceReceipts[child.f.runID].Digest != accepted.Digest || !reflect.DeepEqual(current.Cost, before) {
		t.Fatal("repeated/late receipt changed abort or cost")
	}
	child.reopen()
	master.reopen()
	master.drive()
	if driverState(t, master).SliceReceipts[child.f.runID].Digest != accepted.Digest {
		t.Fatal("terminal discovery lost aborted evidence")
	}
}

func requirementChildChoices(t *testing.T, d *validationDriver) []workflow.ChildRequirementDecision {
	t.Helper()
	// A child receipt can update the master independently of its last Drive.
	// Build the confirmation package from the current public projection.
	var err error
	d.run, err = d.f.Show()
	if err != nil {
		t.Fatal(err)
	}
	choices, err := d.f.requirementChildren(nil, nil, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	for i := range choices {
		c := &choices[i]
		c.ReceiptDisposition, c.CandidateDisposition, c.RouteDisposition = workflow.RequirementWorkCarry, workflow.RequirementWorkCarry, workflow.RequirementWorkCarry
		c.Reason = "explicitly preserve unaffected child responsibilities"
		for j := range c.WorkDecisions {
			c.WorkDecisions[j].Disposition = workflow.RequirementWorkCarry
			c.WorkDecisions[j].Reason = c.Reason
		}
	}
	return choices
}

func TestResetRetainsResponsibilityUntilWorkerStop(t *testing.T) {
	requireEndToEnd(t)
	t.Parallel()
	master := nativeMasterDriver(t)
	plan := splitCommandPlan()
	dependent := plan.Batches[0]
	dependent.ID = "output"
	dependent.Subtasks = []developmentplan.DevelopmentSubtask{{ID: "format-output", Description: "Render the validated command outcome"}}
	dependent.Artifacts = []string{"output.go"}
	dependent.DependsOn = []string{"command"}
	plan.Batches = append(plan.Batches, dependent)
	passPreDevelopmentReviews(t, master, plan)
	master.adoptPlan()
	f, run, err := createdSliceFacade(t, master.f, "lane-core", OwnerBinding{})
	if err != nil {
		t.Fatal(err)
	}
	child := &validationDriver{t: t, f: f, run: run, revision: master.revision, git: f.vcs}
	child.confirmSliceRoute(developmentplan.RouteDecision{Gates: []string{"quality"}, Selected: []string{"quality"}}, plan)

	child.drive()
	id, input := planBatchAction(child, "command")
	if len(child.run.RequirementWork) != 2 {
		t.Fatal("reset fixture omitted the queued dependent development duty")
	}
	child.receipt(id)
	operation, err := fixtureExecution(t, child.f, id)
	if err != nil {
		t.Fatal(err)
	}
	reset := resetControl(t, child)
	state := driverState(t, child)
	if _, pending := state.PendingActions()[id]; !pending {
		t.Fatal("reset dropped the active worker responsibility")
	}
	if err := os.WriteFile(filepath.Join(input.Workspace.Path, "app_test.go"), []byte("package main\n"), 0600); err != nil {
		t.Fatal(err)
	}
	result := workflow.ValidationResult{Binding: input.Binding, Status: "PASS", Development: batchEvidence(input)}
	child.submit(workflow.Event{Kind: workflow.KindWorkerResult, Result: &workflow.WorkerResultPayload{ActionID: id, Execution: operation.Ref, Provider: child.host(), Outcome: workflow.OutcomePass, PayloadDigest: "completed-before-stop", Validation: &result}})
	child.reopen()
	child.drive()
	var terminated bool
	for _, intent := range child.run.AdapterIntents {
		if intent.Terminate == nil || intent.Terminate.Execution != operation.Ref {
			continue
		}
		terminated = true
		child.submit(fixtureExecutionFact(t, child.f, operation, workflow.ExecutionEnded, workflow.ExecutionInterrupted, string(child.eventID())))
	}
	if !terminated {
		t.Fatal("reset omitted original termination intent")
	}
	child.drive()
	if ask := child.run.PendingRequirementAsk; ask == nil || len(ask.Package.WorkDecisions) != 2 || !slices.ContainsFunc(ask.Package.WorkDecisions, func(c workflow.RequirementWorkDecision) bool {
		return c.Work.ActionID == id && c.Work.Task == input.Binding.Task && c.Disposition == workflow.RequirementWorkRedo
	}) || !slices.ContainsFunc(ask.Package.WorkDecisions, func(c workflow.RequirementWorkDecision) bool {
		return c.Work.IssuedRevision == 0 && c.Disposition == workflow.RequirementWorkRedo
	}) {
		t.Fatal("reset lost the original stopped or queued development obligation")
	}
	confirmResetControl(t, child)
	child.drive()
	state = driverState(t, child)
	if _, accepted := state.Results[id]; accepted {
		t.Fatal("pre-reset result requalified after reset")
	}
	if state.ResetPending() || len(state.PendingHostActions) != 0 {
		t.Fatal("reset did not settle the original responsibilities")
	}
	_, replacement := planBatchAction(child, "command")
	if replacement.Binding.Task == input.Binding.Task || replacement.Binding.Generation <= input.Binding.Generation || len(child.run.RequirementWork) != 2 {
		t.Fatal("reset did not rebuild the stopped and queued development responsibilities")
	}
	if _, _, err := child.f.Submit(reset); err != nil {
		t.Fatal(err)
	}
}

func TestTerminalMaterialsFinishBeforeSeal(t *testing.T) {
	requireEndToEnd(t)
	t.Parallel()
	master, _ := mainlineChildren(t, "")
	for len(master.run.ValidationInputs) > 0 {
		if len(master.run.ValidationInputs) == 1 {
			for action, input := range master.run.ValidationInputs {
				admitValidationCompletion(t, master, action, mainlineResult(input))
			}
			break
		}
		submitMainlineTarget(t, master)
		if master.run.Validation.Waves[len(master.run.Validation.Waves)-1].Status == "COMPLETE" {
			break
		}
		master.drive()
	}
	beforeHandler := driverState(t, master)
	if beforeHandler.Phase == workflow.PhaseTerminal || !beforeHandler.FinalValidationComplete(master.f.definition) {
		t.Fatal("terminal fixture did not stop at the completed validation boundary")
	}
	path := filepath.Join(master.f.stateDir, "terminal-summary.json")
	if err := os.Mkdir(path, 0700); err != nil {
		t.Fatal(err)
	}
	if _, err := master.f.Drive(); err == nil {
		t.Fatal("terminal material failure was hidden")
	}
	snap, err := master.f.engine.Load()
	if err != nil || snap.State.Phase == workflow.PhaseTerminal {
		t.Fatal("failed terminal material left SEALED", err)
	}
	if err := os.Remove(path); err != nil {
		t.Fatal(err)
	}
	master.reopen()
	master.drive()
	if master.run.Status != "COMPLETE" {
		t.Fatal("same terminal handler did not recover")
	}
	summary, err := master.f.readSummary()
	if err != nil || summary.SliceGuarantee == nil || len(summary.Termination.ValidationExceptions().NotGuaranteed) != 0 {
		t.Fatal("active guarantee was omitted", err)
	}
	data, err := os.ReadFile(summary.SliceGuarantee.Path)
	if err != nil || !bytes.Contains(data, []byte("activation")) || !bytes.Contains(data, []byte("receipts")) || !bytes.Contains(data, []byte("validation")) {
		t.Fatal("guarantee sidecar omitted required content", err)
	}
	var material struct {
		RunID      string                        `json:"runId"`
		Activation *workflow.GuaranteeActivation `json:"activation"`
		Receipts   []workflow.SliceReceipt       `json:"receipts"`
		Validation *workflow.Validation          `json:"validation"`
	}
	if err := json.Unmarshal(data, &material); err != nil {
		t.Fatal(err)
	}
	var receipts []workflow.SliceReceipt
	for _, slice := range summary.Termination.Topology.Slices {
		receipts = append(receipts, summary.Termination.SliceReceipts[summary.Termination.SliceChildren[slice]])
	}
	digest := sha256.Sum256(data)
	if material.RunID != master.f.runID || !reflect.DeepEqual(material.Activation, summary.Termination.RequirementGuarantee) || !reflect.DeepEqual(material.Receipts, receipts) || !reflect.DeepEqual(material.Validation, summary.Termination.Validation) || summary.SliceGuarantee.Digest != hex.EncodeToString(digest[:]) {
		t.Fatal("guarantee material differs from the concluded activation, claims or final FULL evidence")
	}
	before, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	master.reopen()
	master.drive()
	after, err := os.ReadFile(path)
	if err != nil || !bytes.Equal(before, after) {
		t.Fatal("repeated terminal drive changed immutable summary bytes", err)
	}
}

func TestTopologyRebuildPreservesCarriedChildOrigin(t *testing.T) {
	requireEndToEnd(t)
	t.Parallel()
	master, child, _, ready := deliveredChildCheckpoint(t, validationDocument)
	before := driverState(t, master)
	choices := requirementChildChoices(t, master)
	for i := range choices {
		if choices[i].ChildRunID != child.f.runID {
			choices[i].RouteDisposition = workflow.RequirementWorkRedo
			choices[i].Reason = "replace the affected slice route"
			for j := range choices[i].WorkDecisions {
				choices[i].WorkDecisions[j].Disposition = workflow.RequirementWorkRedo
			}
		}
	}
	document := validationDocument + "\n"
	if err := os.WriteFile(filepath.Join(master.f.root, "requirements.md"), []byte(document), 0600); err != nil {
		t.Fatal(err)
	}
	revision := fmt.Sprintf("sha256:%x", sha256.Sum256([]byte(document)))
	intake, err := intakeFiles{}.prepareConfirmed(master.f.root, master.run.IntakeConfirmationReceipt, true)
	if err != nil {
		t.Fatal(err)
	}
	pkg := workflow.RequirementDecisionPackage{Intake: &intake.IntakeCandidate, CandidateRevision: revision, DeltaDigest: "sha256:topology", ImpactDigest: "sha256:affected-slice", Source: workflow.RequirementSourceUserInitiated, Classification: workflow.RequirementClassificationPreserved, RedoStartReadiness: true, RedoTopology: true, RedoRoute: true, Children: choices, Impact: &workflow.RequirementImpact{ChangedItems: []string{"affected slice boundary"}, TransitiveImpacts: []string{"replacement route"}, CarryReasons: []string{"core evidence and ownership unchanged"}}}
	for _, work := range master.run.RequirementWork {
		pkg.WorkDecisions = append(pkg.WorkDecisions, workflow.RequirementWorkDecision{Work: work, Disposition: workflow.RequirementWorkCarry, Reason: "unchanged master obligation"})
	}
	request, err := testkit.NewRequirementRequestEvent(master.eventID(), pkg, workflow.AskOption{ID: "proceed", Label: "Confirm complete topology impact"})
	if err != nil {
		t.Fatal(err)
	}
	master.submit(request)
	ask := master.run.PendingRequirementAsk
	master.submit(workflow.Event{Kind: workflow.KindDecide, Decide: &workflow.DecidePayload{Request: workflow.RequestID(ask.RequestID), Token: ask.Token, Choice: "proceed", Requirement: &workflow.RequirementDecisionPayload{RequirementDecisionPackage: workflow.RequirementDecisionPackage{Intake: pkg.Intake, CandidateRevision: revision, DeltaDigest: pkg.DeltaDigest, ImpactDigest: pkg.ImpactDigest, Source: pkg.Source, Classification: pkg.Classification, WorkDecisions: pkg.WorkDecisions, RedoStartReadiness: pkg.RedoStartReadiness, RedoTopology: true, RedoRoute: pkg.RedoRoute, Children: choices, Impact: pkg.Impact}, BaseRevision: ask.BaseRevision, Reason: "preserve exact core and replace affected route and its development plan"}}}.WithRequirementDocument(document))
	master.revision = revision
	master.drive()
	revised := splitCommandPlan("lane-core", "lane-io")
	revised.Notes = []developmentplan.PlanNote{{Batch: "lane-tooling", Removed: true, Reason: "Replace the affected tooling workspace contract with lane-io; preserve the carried core workspace."}}
	passPreDevelopmentReviews(t, master, revised, review.StartReadiness)
	current := driverState(t, master)
	if !reflect.DeepEqual(current.ReviewSeries.ProductReview, before.ReviewSeries.ProductReview) || current.ReviewSeries.StartReadiness.Completed() != before.ReviewSeries.StartReadiness.Completed()+1 {
		t.Fatal("owner plan revision reran product review or omitted the explicitly authorized fresh technical review")
	}
	master.adoptPlan()
	master.reopen()
	master.drive()
	state := driverState(t, master)
	if state.SliceChildren["lane-core"] != child.f.runID || state.SliceReceipts[child.f.runID].Digest != ready.Digest || state.SliceChildren["lane-io"] == before.SliceChildren["lane-tooling"] || state.SliceChildren["lane-io"] == "" || state.SliceChildren["lane-tooling"] != "" || state.ChildCreation.Previous == nil {
		t.Fatal("topology rebuild discarded carried origin or reused the affected child")
	}
	for _, old := range before.ChildCreation.Children {
		resource := state.NativeResources[old.ResourceID]
		if old.RunID == child.f.runID {
			if resource != before.NativeResources[old.ResourceID] {
				t.Fatal("topology cleanup changed the carried target registry")
			}
			if _, err := (vcs.ExecRunner{}).Run(master.f.root, "git", "show-ref", "--verify", resource.Ref); err != nil {
				t.Fatal("topology cleanup removed the carried target ref", err)
			}
		} else {
			if resource.Status != "CLEANED" {
				t.Fatal("topology cleanup retained retired target debt")
			}
			if _, err := os.Stat(resource.Path); !os.IsNotExist(err) {
				t.Fatal("topology cleanup retained the retired worktree", err)
			}
			if _, err := (vcs.ExecRunner{}).Run(master.f.root, "git", "show-ref", "--verify", resource.Ref); err == nil {
				t.Fatal("topology cleanup retained the retired target ref")
			}
		}
	}
	assertPreservedTool(t, child.f.vcs)
	carried := driverState(t, child)
	if carried.SliceChild.RequirementRevision != ready.Receipt.RequirementRevision || carried.SliceReceipt.Digest != ready.Digest {
		t.Fatal("topology carry rewrote frozen child evidence")
	}
}

func TestMasterRequirementCarryRetainsOriginalNativePrefix(t *testing.T) {
	requireEndToEnd(t)
	t.Parallel()
	master, children := mainlineReady(t, "", false)
	runner := &mergeInterruption{Runner: vcs.ExecRunner{}, point: "later-commit"}
	testkit.WithVCSRunner(master.f.root, runner)
	master.f.vcs = vcs.New(master.f.root, runner)
	func() {
		defer func() {
			if recover() == nil {
				t.Fatal("native commit response loss was not reached")
			}
		}()
		_, _ = master.f.Drive()
	}()
	original := driverState(t, master)
	var workspace string
	for _, intent := range original.PendingHostActions {
		if intent.Adapter != nil && intent.Adapter.Operation == "op.candidate" {
			var p workflow.CandidateParameters
			if err := decodeNativeParams(intent, &p); err != nil {
				t.Fatal(err)
			}
			if p.Integration != nil {
				workspace = p.WorkspaceID
			}
		}
	}
	if workspace == "" {
		t.Fatal("fixture omitted the original merge responsibility")
	}
	document := validationDocument + "\n"
	master.run, _ = master.f.Show()
	priorPlan := driverState(t, master).ReadinessProposal()
	confirmValidationDocument(master, "", nil, document, false)
	refreshValidationPlan(master, priorPlan)
	master.reopen()
	testkit.WithVCSRunner(master.f.root, runner)
	master.f.vcs = vcs.New(master.f.root, runner)
	master.drive()
	state := driverState(t, master)
	if runner.merges != 3 || runner.commits != 3 || state.Validation.Candidate == nil {
		t.Fatalf("requirement CARRY repeated or lost native prefix: merges=%d commits=%d topology before=%+v after=%+v", runner.merges, runner.commits, original.Topology, state.Topology)
	}
	for _, intent := range state.ReconciledEffects {
		if intent.Intent == nil || intent.Intent.Adapter == nil || intent.Intent.Adapter.Operation != "op.candidate" {
			continue
		}
		var p workflow.CandidateParameters
		if err := decodeNativeParams(*intent.Intent, &p); err != nil {
			t.Fatal(err)
		}
		if p.Integration != nil && p.WorkspaceID != workspace {
			t.Fatal("carried native prefix changed its registered workspace")
		}
	}
	for _, child := range children {
		if readSliceReceipt(t, child).Digest != original.SliceReceipts[child.f.runID].Digest {
			t.Fatal("master carry rewrote child checkpoint bytes")
		}
	}
}

func TestParentRequirementRedoRequalifiesChildReceipt(t *testing.T) {
	requireEndToEnd(t)
	t.Parallel()
	master, child, _, ready := deliveredChildCheckpoint(t, validationDocument)
	physical := driverState(t, child)
	plan := driverState(t, master).ReadinessProposal()
	origin := physical.SliceChild.RequirementRevision
	document := validationDocument + "\n"
	if err := os.WriteFile(filepath.Join(master.f.root, "requirements.md"), []byte(document), 0600); err != nil {
		t.Fatal(err)
	}
	revision := fmt.Sprintf("sha256:%x", sha256.Sum256([]byte(document)))
	children := requirementChildChoices(t, master)
	for i := range children {
		if children[i].ChildRunID != child.f.runID {
			continue
		}
		children[i].ReceiptDisposition, children[i].CandidateDisposition = workflow.RequirementWorkRedo, workflow.RequirementWorkRedo
		for j := range children[i].WorkDecisions {
			if children[i].WorkDecisions[j].Work.Task.Step == "validation.gate" {
				children[i].WorkDecisions[j].Disposition = workflow.RequirementWorkRedo
			}
		}
	}
	intake, err := intakeFiles{}.prepareConfirmed(master.f.root, master.run.IntakeConfirmationReceipt, true)
	if err != nil {
		t.Fatal(err)
	}
	pkg := workflow.RequirementDecisionPackage{Intake: &intake.IntakeCandidate, CandidateRevision: revision, DeltaDigest: "sha256:confirmed-document", ImpactDigest: "sha256:child-revalidation", Source: workflow.RequirementSourceUserInitiated, Classification: workflow.RequirementClassificationPreserved, RedoStartReadiness: true, RedoTopology: true, RedoRoute: true, Children: children, Impact: &workflow.RequirementImpact{ChangedItems: []string{"confirmed document"}, TransitiveImpacts: []string{"fresh child gates"}, CarryReasons: []string{"development and route remain unchanged"}}}
	for _, work := range master.run.RequirementWork {
		pkg.WorkDecisions = append(pkg.WorkDecisions, workflow.RequirementWorkDecision{Work: work, Disposition: workflow.RequirementWorkCarry, Reason: "unchanged master inputs"})
	}
	request, err := testkit.NewRequirementRequestEvent(master.eventID(), pkg, workflow.AskOption{ID: "proceed", Label: "Confirm child revalidation"})
	if err != nil {
		t.Fatal(err)
	}
	master.submit(request)
	ask := master.run.PendingRequirementAsk
	master.submit(workflow.Event{Kind: workflow.KindDecide, Decide: &workflow.DecidePayload{Request: workflow.RequestID(ask.RequestID), Token: ask.Token, Choice: "proceed", Requirement: &workflow.RequirementDecisionPayload{RequirementDecisionPackage: workflow.RequirementDecisionPackage{Intake: pkg.Intake, CandidateRevision: revision, DeltaDigest: pkg.DeltaDigest, ImpactDigest: pkg.ImpactDigest, Source: pkg.Source, Classification: pkg.Classification, RedoStartReadiness: pkg.RedoStartReadiness, RedoTopology: pkg.RedoTopology, RedoRoute: pkg.RedoRoute, WorkDecisions: pkg.WorkDecisions, Children: children, Impact: pkg.Impact}, BaseRevision: ask.BaseRevision, Reason: "confirm the complete changed and carried inventory"}}}.WithRequirementDocument(document))
	master.revision = revision
	master.drive()
	passPreDevelopmentReviews(t, master, plan, review.StartReadiness)
	master.adoptPlan()
	if driverState(t, master).SliceReceiptQualified(ready) || driverState(t, master).SliceReceipts[child.f.runID].Digest != ready.Digest {
		t.Fatal("redo lost frozen evidence or retained its successful qualification")
	}
	redo := driverState(t, child)
	if redo.AcceptedNativeSnapshot() != physical.AcceptedNativeSnapshot() || !reflect.DeepEqual(redo.CandidatePromotion, physical.CandidatePromotion) || redo.PromotedSnapshot() != physical.PromotedSnapshot() || redo.PromotedDigest() != physical.PromotedDigest() || redo.FinalValidationComplete(child.f.definition) || redo.DeliveryComplete(child.f.definition) || redo.SliceReceipt != nil {
		t.Fatal("child redo confused accepted physical facts with current validation qualification")
	}
	if redo.ResetPreview().Current != physical.AcceptedNativeSnapshot() {
		t.Fatal("child redo reset preview lost its accepted target")
	}
	if observed, err := child.f.vcs.Resolve(); err != nil || observed != physical.AcceptedNativeSnapshot() {
		t.Fatal("child redo changed accepted native identity", observed, err)
	}
	assertPreservedTool(t, child.f.vcs)
	child.reopen()
	child.drive()
	completeSliceGates(t, child)
	child.drive()
	current := driverState(t, master)
	receipt := current.SliceReceipts[child.f.runID]
	if receipt.Digest == ready.Digest || receipt.Receipt.RequirementRevision != revision || receipt.Receipt.OriginRequirementRevision != origin || !current.SliceReceiptCurrent(receipt) || len(current.SliceReceiptHistory) != 1 || current.SliceReceiptHistory[0].Digest != ready.Digest {
		t.Fatal("parent redo failed same-owner receipt replacement with the original child origin")
	}
	before, err := os.ReadFile(filepath.Join(master.f.stateDir, "state.json"))
	if err != nil {
		t.Fatal(err)
	}
	child.reopen()
	child.drive()
	master.reopen()
	master.drive()
	after, err := os.ReadFile(filepath.Join(master.f.stateDir, "state.json"))
	if err != nil || !bytes.Equal(before, after) {
		t.Fatal("receipt replacement replay changed accepted evidence or cost", err)
	}
}

// Redoing only the work of a delivered slice replaces the delivery made from it.
func TestChildWorkRedoDevelopsDeliveredSliceAgain(t *testing.T) {
	requireEndToEnd(t)
	t.Parallel()
	master, child, _, ready := deliveredChildCheckpoint(t, validationDocument)
	intake, err := intakeFiles{}.capture(master.f.root, driverState(t, master).CurrentIntakeConfirmation())
	if err != nil {
		t.Fatal(err)
	}
	if err := saveIntake(master.f.stateDir, intake); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(master.f.root, "requirements.md"), []byte(validationDocument+"\n"), 0600); err != nil {
		t.Fatal(err)
	}
	run, err := master.f.Show()
	if err != nil {
		t.Fatal(err)
	}
	input := RequirementChangeInput{Classification: workflow.RequirementClassificationPreserved, Impact: workflow.RequirementImpact{ChangedItems: []string{"document formatting"}}, Children: make([]ChildChoice, len(run.RequirementChildren))}
	position := slices.IndexFunc(run.RequirementChildren, func(choice workflow.ChildRequirementDecision) bool { return choice.ChildRunID == child.f.runID })
	for _, work := range run.RequirementChildren[position].WorkDecisions {
		choice := WorkChoice{}
		if work.Work.Task.Step == "development.worker" {
			choice = WorkChoice{Disposition: workflow.RequirementWorkRedo, Reason: "用户要求重写该分片"}
		}
		input.Children[position].Work = append(input.Children[position].Work, choice)
	}
	candidate, err := master.f.PrepareControl(ControlInput{Request: workflow.ControlRequestRequirementChange, Requirement: &input})
	if err != nil {
		t.Fatal(err)
	}
	for i, choice := range candidate.Event.Request.Package.Children {
		want := workflow.RequirementWorkCarry
		if i == position {
			want = workflow.RequirementWorkRedo
		}
		if choice.RouteDisposition != want || choice.ReceiptDigest != "" && choice.ReceiptDisposition != want || choice.CandidateDigest != "" && choice.CandidateDisposition != want || strings.Contains(choice.Reason, "用户要求重写该分片") != (i == position) {
			t.Fatal("the slice's delivery does not follow its work", choice)
		}
	}
	kept := input
	kept.Children = slices.Clone(input.Children)
	kept.Children[position].Route, kept.Children[position].Reason = workflow.RequirementWorkCarry, "路线不变"
	explicit, err := master.f.PrepareControl(ControlInput{Request: workflow.ControlRequestRequirementChange, Requirement: &kept})
	if err != nil {
		t.Fatal(err)
	}
	if choice := explicit.Event.Request.Package.Children[position]; choice.RouteDisposition != workflow.RequirementWorkCarry || choice.ReceiptDisposition != workflow.RequirementWorkRedo {
		t.Fatal("the user's own route choice was not kept", choice)
	}
	if _, _, err := master.f.SubmitUserControl(host.Call{}, candidate, func(any) error { return nil }); err != nil {
		t.Fatal(err)
	}
	master.drive()
	child.reopen()
	child.drive()
	if state := driverState(t, child); state.SliceReceipt != nil || driverState(t, master).SliceReceiptQualified(ready) {
		t.Fatal("the replaced delivery can still be merged", state.Phase)
	}
	planBatchAction(child, "command")
}

func TestParentAbortAfterUnconfirmedResetCleansBothChildren(t *testing.T) {
	requireEndToEnd(t)
	t.Parallel()
	master, _ := controlChildren(t)
	parent := driverState(t, master)
	if len(parent.ChildCreation.Children) != 2 {
		t.Fatal("fixture must have two original children")
	}
	var children []*validationDriver
	developmentResources := map[string]workflow.NativeResource{}
	for _, plan := range parent.ChildCreation.Children {
		f, err := testDependencies().Open(master.f.root, plan.RunID)
		if err != nil {
			t.Fatal(err)
		}
		run, err := f.Show()
		if err != nil {
			t.Fatal(err)
		}
		child := &validationDriver{t: t, f: f, run: run, revision: master.revision, git: f.vcs}
		development, err := parent.SliceDevelopmentPlan(plan.SliceID)
		if err != nil {
			t.Fatal(err)
		}
		child.drive()
		id, input := planBatchAction(child, development.Batches[0].ID)
		if err := os.WriteFile(filepath.Join(input.Workspace.Path, development.Batches[0].Artifacts[0]), []byte("package main\nfunc main() {}\n"), 0600); err != nil {
			t.Fatal(err)
		}
		child.business(id, workflow.ValidationResult{Binding: input.Binding, Status: "PASS", Development: batchEvidence(input)})
		child.drive()
		state := driverState(t, child)
		if state.Validation == nil || state.DevelopmentSnapshot() == "" {
			t.Fatal("child development must pass its approved checks and freeze before reset")
		}
		resource := state.NativeResources[input.Binding.WorkspaceID]
		if resource.Role != "development" || resource.Status != "READY" || resource.Identity != state.DevelopmentSnapshot() {
			t.Fatal("accepted development lost its signed workspace", resource)
		}
		developmentResources[child.f.runID] = resource
		for id := range child.run.PendingActions {
			child.receipt(id)
		}
		retainResetState(t, child, plan.SliceID+"-development-complete")
		children = append(children, child)
	}
	for id := range master.run.PendingActions {
		master.receipt(id)
	}
	reset := resetControl(t, master)
	master.completeWorkerTerminations()
	master.drive()
	for _, child := range children {
		child.drive()
		child.completeWorkerTerminations()
		child.drive()
	}
	master.drive()
	before := driverState(t, master)
	if !before.ResetPending() || !before.Decisions[string(reset.Decide.Request)].Reset.Applied {
		t.Fatal("reset was not applied with confirmation still pending")
	}
	for _, child := range children {
		state := driverState(t, child)
		retainResetState(t, child, state.SliceChild.SliceID+"-reset-applied")
		if state.SliceChild.ParentReset == nil || !state.ResetPending() || state.SliceChild.ParentChange == nil || !state.SliceChild.ParentChange.Pending {
			t.Fatal("original child did not retain its unconfirmed parent reset")
		}
		original := developmentResources[child.f.runID]
		if !reflect.DeepEqual(state.NativeResources[original.ID], original) {
			t.Fatal("unconfirmed reset changed the original development resource", original, state.NativeResources[original.ID])
		}
		retainedDevelopment := false
		for _, resource := range state.NativeResources {
			retainedDevelopment = retainedDevelopment || resource.Role == "development" && resource.Status == "READY"
		}
		if !retainedDevelopment {
			t.Fatal("reset fixture has no retained original development resource")
		}
	}
	abortRun(t, master)
	master.reopen()
	master.drive()
	if master.run.Status != "ABORTED" || master.run.Termination == nil || !master.run.Termination.ResourcesCleaned() {
		t.Fatal("unconfirmed reset prevented parent abort cleanup", master.run.Status)
	}
	terminal := master.run.Termination
	if terminal.Decisions[string(reset.Decide.Request)].Reset == nil || terminal.Decisions[string(reset.Decide.Request)].Reset.Confirmed {
		t.Fatal("abort invented a reset confirmation or discarded original audit")
	}
	for _, child := range children {
		run, err := child.f.Show()
		if err != nil || run.Status != "ABORTED" || run.Termination == nil || !run.Termination.ResourcesCleaned() {
			t.Fatal("parent abort did not finish original child cleanup", run.Status, err)
		}
		state := run.Termination
		if state.SliceChild.ParentAbort == nil || !reflect.DeepEqual(state.SliceChild.ParentAbort.Decision, terminal.Decisions[state.SliceChild.ParentAbort.Decision.RequestID]) {
			t.Fatal("child abort lost original parent authority")
		}
		for _, decision := range state.Decisions {
			if decision.Control == workflow.ControlAbort {
				t.Fatal("cascade invented a child user abort")
			}
		}
		for _, resource := range state.NativeResources {
			if _, err := os.Stat(resource.Path); !os.IsNotExist(err) {
				t.Fatal("abort retained child resource", resource.ID, err)
			}
		}
	}
	summaryPath := filepath.Join(master.f.stateDir, "terminal-summary.json")
	summaryBefore, err := os.ReadFile(summaryPath)
	if err != nil {
		t.Fatal(err)
	}
	originalState, err := json.Marshal(terminal)
	if err != nil {
		t.Fatal(err)
	}
	replayed, replayRun, err := master.f.Submit(reset)
	if err != nil {
		t.Fatal("original reset confirmation could not replay after abort", err)
	}
	replayedState, err := json.Marshal(replayRun.Termination)
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(replayed, terminal.Events[string(reset.ID)].Acceptance) || !bytes.Equal(originalState, replayedState) {
		t.Fatal("terminal replay changed the original acceptance or abort summary")
	}
	summaryAfter, err := os.ReadFile(summaryPath)
	if err != nil || !bytes.Equal(summaryBefore, summaryAfter) {
		t.Fatal("terminal replay rewrote the original summary bytes", err)
	}
	master.reopen()
	master.drive()
	if master.run.Status != "ABORTED" || !reflect.DeepEqual(master.run.Termination.ReconciledEffects, terminal.ReconciledEffects) || !reflect.DeepEqual(master.run.Termination.Cost, terminal.Cost) {
		t.Fatal("repeat recovery changed abort cleanup or cumulative costs")
	}
}

func TestParentRequirementReferencedMaterialsReachChildWithoutTextChange(t *testing.T) {
	requireEndToEnd(t)
	t.Parallel()
	document := validationDocument + "\nReference: `reference.md`.\n"
	master, child, _, _ := deliveredChildCheckpoint(t, document)
	before := driverState(t, child)
	revision := driverState(t, master).RequirementRevision()
	if err := os.WriteFile(filepath.Join(master.f.root, "reference.md"), []byte("Current reference bytes\n"), 0600); err != nil {
		t.Fatal(err)
	}
	intake, err := intakeFiles{}.prepareConfirmed(master.f.root, driverState(t, master).CurrentIntakeConfirmation(), true)
	if err != nil {
		t.Fatal(err)
	}
	pkg := workflow.RequirementDecisionPackage{
		Intake: &intake.IntakeCandidate, CandidateRevision: revision,
		DeltaDigest: "sha256:reference-delta", ImpactDigest: "sha256:reference-impact",
		Source: workflow.RequirementSourceUserInitiated, Classification: workflow.RequirementClassificationPreserved,
		RedoStartReadiness: true, RedoTopology: true, Children: requirementChildChoices(t, master),
		Impact: &workflow.RequirementImpact{ChangedItems: []string{"reference.md"}, CarryReasons: []string{"implementation and child work remain valid"}},
	}
	for _, work := range master.run.RequirementWork {
		pkg.WorkDecisions = append(pkg.WorkDecisions, workflow.RequirementWorkDecision{Work: work, Disposition: workflow.RequirementWorkCarry, Reason: "unchanged implementation"})
	}
	request, err := testkit.NewRequirementRequestEvent(master.eventID(), pkg, workflow.AskOption{ID: "proceed", Label: "Confirm reference materials"})
	if err != nil {
		t.Fatal(err)
	}
	master.submit(request)
	ask := master.run.PendingRequirementAsk
	master.submit(workflow.Event{Kind: workflow.KindDecide, Decide: &workflow.DecidePayload{
		Request: workflow.RequestID(ask.RequestID), Token: ask.Token, Choice: "proceed",
		Requirement: &workflow.RequirementDecisionPayload{RequirementDecisionPackage: workflow.RequirementDecisionPackage{
			Intake: pkg.Intake, CandidateRevision: revision,
			DeltaDigest: pkg.DeltaDigest, ImpactDigest: pkg.ImpactDigest, Source: pkg.Source, Classification: pkg.Classification,
			RedoStartReadiness: pkg.RedoStartReadiness, RedoTopology: pkg.RedoTopology, RedoRoute: pkg.RedoRoute,
			WorkDecisions: pkg.WorkDecisions, Children: pkg.Children, Impact: pkg.Impact}, BaseRevision: ask.BaseRevision, Reason: "adopt the complete reference material change"},
	}}.WithRequirementDocument(document))
	after := driverState(t, child)
	if after.RequirementRevision() != before.RequirementRevision() || after.CurrentIntakeConfirmation().Digest != intake.IntakeCandidate.Digest || !reflect.DeepEqual(after.DispatchBindings, before.DispatchBindings) {
		t.Fatal("reference-only change lost its material confirmation or changed carried work identity")
	}
	generation := after.Validation.Generation
	child.reopen()
	child.drive()
	recovered := driverState(t, child)
	if recovered.CurrentIntakeConfirmation().Digest != intake.IntakeCandidate.Digest || recovered.Validation.Generation != generation {
		t.Fatal("recovery lost or repeated the same reference material adoption")
	}
}

// A carried split master confirms its current plan through topology and resumes
// child preparation after reopening the run.
func TestSplitRequirementCarryReconfirmsBoundTopology(t *testing.T) {
	requireEndToEnd(t)
	t.Parallel()
	master := splitMasterDriver(t)
	route := routeDecisionForGates([]string{"blackbox", "quality"})
	master.configureRoute(&route)
	master.adoptPlan()
	master.drive()
	master.run, _ = master.f.Show()
	before := driverState(t, master)
	plan := before.ReadinessProposal()
	work := master.run.RequirementWork
	if len(work) == 0 {
		t.Fatal("split fixture lacks original work to carry")
	}
	confirmValidationDocument(master, "", nil, validationDocument+"\n", false)
	pending := driverState(t, master)
	if pending.RouteConfirmed || !reflect.DeepEqual(pending.Topology, before.Topology) || !reflect.DeepEqual(pending.SliceChildren, before.SliceChildren) {
		t.Fatal("requirement change lost the bound split identity or retained plan approval")
	}
	for _, intent := range pending.ExecutableHostActions(master.f.definition) {
		if intent.Adapter != nil && intent.Adapter.Operation == "op.candidate" {
			t.Fatal("split master exposed candidate execution before topology reconfirmation")
		}
	}
	if pending.RouteConfirmationDue(master.f.definition) {
		t.Fatal("split master offered a route selection instead of topology confirmation")
	}
	master.reopen()
	refreshValidationPlan(master, plan)
	confirmed := driverState(t, master)
	if !confirmed.RouteConfirmed || !reflect.DeepEqual(confirmed.Topology, before.Topology) || !reflect.DeepEqual(confirmed.SliceChildren, before.SliceChildren) || !slices.Equal(confirmed.SelectedGates, before.SelectedGates) {
		t.Fatal("topology reconfirmation changed the bound topology or child identities")
	}
	for _, original := range work {
		if confirmed.DispatchBindings[original.ActionID] != before.DispatchBindings[original.ActionID] {
			t.Fatal("topology reconfirmation changed the original carried signature", original.ActionID)
		}
	}
	for id, receipt := range before.SliceReceipts {
		current := confirmed.SliceReceipts[id]
		if receipt.Digest != current.Digest || !reflect.DeepEqual(receipt.Receipt, current.Receipt) {
			t.Fatal("topology reconfirmation changed the carried frozen receipt", id)
		}
	}
	master.reopen()
	master.drive()
	progressed := driverState(t, master)
	if !progressed.ChildCreationCurrent() || len(progressed.SliceChildren) != len(before.Topology.Slices) {
		t.Fatalf("reconfirmed split master did not prepare its declared children: next=%+v", master.run.Next)
	}
	for _, owner := range before.Topology.Slices {
		child, err := testDependencies().Open(master.f.root, progressed.SliceChildren[owner])
		if err != nil {
			t.Fatal(err)
		}
		run, err := child.Drive()
		if err != nil || run.MasterRunID != master.f.runID {
			t.Fatal("reconfirmed split master did not release its original child ownership", owner, err)
		}
	}
}
