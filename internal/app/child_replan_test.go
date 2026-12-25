package app

import (
	"crypto/sha256"
	"errors"
	"fmt"
	"io/fs"
	"maps"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"testing"

	"formal-gates/internal/app/runstate"
	developmentplan "formal-gates/internal/engine/plan"
	"formal-gates/internal/engine/review"
	"formal-gates/internal/engine/testkit"
	"formal-gates/internal/engine/workflow"
)

func adoptReplacementPlan(t *testing.T, master *validationDriver, replacement *developmentplan.GranularityReview, retained ...string) {
	t.Helper()
	proposeReplacementPlan(t, master, replacement, retained...)
	master.adoptPlan()
}

// proposeReplacementPlan revises the requirement of a run whose plan is already
// adopted and has the technical review propose another plan.
func proposeReplacementPlan(t *testing.T, master *validationDriver, replacement *developmentplan.GranularityReview, retained ...string) {
	t.Helper()
	choices := requirementChildChoices(t, master)
	for i := range choices {
		change := &choices[i]
		if slices.Contains(retained, change.SliceID) {
			continue
		}
		change.ReceiptDisposition, change.CandidateDisposition, change.RouteDisposition = workflow.RequirementWorkRedo, workflow.RequirementWorkRedo, workflow.RequirementWorkRedo
		change.Reason = "The revised plan assigns this work to a different workspace."
		for j := range change.WorkDecisions {
			change.WorkDecisions[j].Disposition = workflow.RequirementWorkRedo
			change.WorkDecisions[j].Reason = change.Reason
		}
	}
	source := filepath.Join(master.f.root, "requirements.md")
	current, err := os.ReadFile(source)
	if err != nil {
		t.Fatal(err)
	}
	document := string(current) + "\n"
	if err := os.WriteFile(source, []byte(document), 0600); err != nil {
		t.Fatal(err)
	}
	revision := fmt.Sprintf("sha256:%x", sha256.Sum256([]byte(document)))
	intake, err := intakeFiles{}.prepareConfirmed(master.f.root, master.run.IntakeConfirmationReceipt, true)
	if err != nil {
		t.Fatal(err)
	}
	change := workflow.RequirementDecisionPackage{
		Intake: &intake.IntakeCandidate, CandidateRevision: revision,
		DeltaDigest: "sha256:workspace-ownership", ImpactDigest: "sha256:workspace-plan",
		Source: workflow.RequirementSourceUserInitiated, Classification: workflow.RequirementClassificationPreserved,
		RedoStartReadiness: true, RedoTopology: true, RedoRoute: true, Children: choices,
		Impact: &workflow.RequirementImpact{ChangedItems: []string{"workspace ownership"}, TransitiveImpacts: []string{"development scope"}},
	}
	for _, work := range master.run.RequirementWork {
		change.WorkDecisions = append(change.WorkDecisions, workflow.RequirementWorkDecision{Work: work, Disposition: workflow.RequirementWorkRedo, Reason: "Apply the revised workspace plan."})
	}
	request, err := testkit.NewRequirementRequestEvent(master.eventID(), change, workflow.AskOption{ID: "proceed", Label: "Confirm the workspace replacement"})
	if err != nil {
		t.Fatal(err)
	}
	master.submit(request)
	ask := master.run.PendingRequirementAsk
	master.submit(workflow.Event{Kind: workflow.KindDecide, Decide: &workflow.DecidePayload{
		Request: workflow.RequestID(ask.RequestID), Token: ask.Token, Choice: "proceed",
		Requirement: &workflow.RequirementDecisionPayload{RequirementDecisionPackage: change, BaseRevision: ask.BaseRevision, Reason: "Adopt the revised workspace scope."},
	}}.WithRequirementDocument(document))
	master.revision = revision
	advance := master.drive
	if master.mockNative {
		advance = func() {
			if _, _, err := master.f.engine.Drive(runstate.Observation{}); err != nil {
				t.Fatal(err)
			}
			run, err := master.f.Show()
			if err != nil {
				t.Fatal(err)
			}
			master.run = run
		}
	}
	advance()
	submitPreDevelopmentReview(t, master, replacement, review.StartReadiness)
	advance()
}

// Declining the plan proposed after a revision keeps the adopted plan whole,
// not the requirement file's draft and not a mixture with the proposal.
func TestDeclinedReplacementKeepsTheAdoptedPlan(t *testing.T) {
	requireEndToEnd(t)
	t.Parallel()
	draft := commandPlan()
	draft.Batches[0].RequirementPoints = []string{"AC-001"}
	root, base, _ := draftedRepository(t, draft)
	d := nativeMasterAt(t, root, base, nil)
	adopted := commandPlan()
	adopted.Batches[0].Deliverable = "Command accepts valid input and explains rejected input"
	passPreDevelopmentReviews(t, d, adopted)
	d.adoptPlan()
	d.drive()
	replacement := commandPlan()
	replacement.Batches[0].Deliverable = "Command writes a report"
	replacement.Batches[0].Interfaces = "A new report parameter"
	replacement.Notes = []developmentplan.PlanNote{{Batch: replacement.Batches[0].ID, Reason: "The revised scope delivers a report."}}
	proposeReplacementPlan(t, d, replacement)
	if proposal := d.run.Review.PlanProposal; proposal == nil || !reflect.DeepEqual(proposal.Current.Batches, adopted.Batches) {
		t.Fatal("the new proposal was not compared with the adopted plan", proposal)
	}
	candidate, err := d.f.prepareReviewDecisions([]ControlInput{planDecision(t, d.run, "DISMISS")})
	if err != nil {
		t.Fatal(err)
	}
	d.submit(candidate.Event)
	d.drive()
	state := driverState(t, d)
	if plan := state.AcceptedPlan; plan == nil || len(d.run.PendingAsks) != 0 || !reflect.DeepEqual(plan.Contracts[plan.Current].Proposal.Batches, adopted.Batches) {
		t.Fatal("development did not continue from the adopted plan", state.AcceptedPlan, d.run.PendingAsks)
	}
}

func TestSingleWorkspacePlanRetiresChildTargets(t *testing.T) {
	requireEndToEnd(t)
	t.Parallel()
	for _, boundary := range []string{"reserved", "workspace-prefix", "released"} {
		t.Run(boundary, func(t *testing.T) {
			master := plannedSplitMaster(t)
			var completedIntent string
			switch boundary {
			case "reserved":
				original := driverState(t, master)
				digest, err := master.f.vcs.TreeDigest(original.AcceptedNativeSnapshot())
				if err != nil {
					t.Fatal(err)
				}
				if err := master.f.engine.PrepareChildren(digest, runstate.Observation{}); err != nil {
					t.Fatal(err)
				}
			case "workspace-prefix":
				before := prepareChildFrontier(t, master)
				for id, intent := range before.PendingHostActions {
					if intent.Step == "children.workspace" {
						_, complete, err := master.f.nativeEvidence(before, intent, true)
						if err != nil || !complete {
							t.Fatal("original workspace effect did not become observable", err)
						}
						completedIntent = id
						break
					}
				}
				if completedIntent == "" {
					t.Fatal("fixture signed no native workspace effect")
				}
			case "released":
				master.drive()
			}
			original := driverState(t, master)
			if original.ChildCreation == nil || len(original.ChildCreation.Children) != 2 ||
				(len(original.SliceChildren) == 2) != (boundary == "released") {
				t.Fatal("fixture did not reach the requested child boundary", original.ChildCreation, original.SliceChildren)
			}
			plan := commandPlan()
			plan.Notes = []developmentplan.PlanNote{
				{Batch: "command", Reason: "One workspace owns the command and the two previous duties."},
				{Batch: "lane-tooling", Removed: true, Reason: "The command unit owns these changes."},
				{Batch: "master-merge", Removed: true, Reason: "The workspace no longer needs a merge."},
			}
			master.mockNative = true
			adoptReplacementPlan(t, master, plan)
			master.mockNative = false
			master.reopen()
			master.drive()
			after := driverState(t, master)
			if after.Topology.Decision != "no-split" || after.ChildCreation.Previous == nil || !after.ChildCreationPublished() ||
				after.RebuildingChildren() || len(master.run.SliceChildren) != 0 || len(after.SliceChildren) != 0 {
				t.Fatal("published single-workspace membership retained old children", after.SliceChildren)
			}
			for _, child := range original.ChildCreation.Children {
				resource := after.NativeResources[child.ResourceID]
				if resource.Status != "CLEANED" {
					t.Fatal("old target did not receive its cleanup receipt", resource.ID, resource.Status)
				}
				if _, err := os.Stat(resource.Path); !errors.Is(err, fs.ErrNotExist) {
					t.Fatal("old native target remains on disk", resource.Path, err)
				}
				dir := filepath.Join(master.f.root, EngineNamespace, child.RunID)
				if boundary == "reserved" {
					// A delayed caller may still hold the discarded reservation.
					if _, err := master.f.prepareChild(original, child, OwnerBinding{}); err == nil {
						t.Fatal("a stale owner started a discarded child")
					}
					if _, err := os.Stat(dir); !errors.Is(err, fs.ErrNotExist) {
						t.Fatal("unstarted reservation acquired child state", child.RunID, err)
					}
				} else {
					old, err := master.f.dependencies.Open(master.f.root, child.RunID)
					if err != nil {
						t.Fatal(err)
					}
					view, err := old.Show()
					if err != nil || view.Status != "ABORTED" || view.Termination == nil || !view.Termination.ResourcesCleaned() {
						t.Fatal("original child was not retired", child.RunID, view.Status, err)
					}
				}
			}
			if boundary == "workspace-prefix" {
				for id, intent := range original.PendingHostActions {
					if intent.Step != "children.workspace" {
						continue
					}
					if id == completedIntent {
						if proof := after.HostActionReceipts[id]; proof.Status != workflow.HostActionStatusExecuted || proof.PayloadDigest != intent.PayloadDigest {
							t.Fatal("lost completed effect was not admitted through its original receipt", id, proof)
						}
					} else if effect := after.ReconciledEffects[id]; effect.Status != "WITHDRAWN" || effect.Resource == nil || effect.Resource.WorktreeExists {
						t.Fatal("unstarted workspace was not withdrawn without a write", id, effect)
					}
				}
			}
			master.reopen()
			master.drive()
			if state := driverState(t, master); !state.ChildCreationPublished() || len(state.SliceChildren) != 0 {
				t.Fatal("recovery republished retired children", state.SliceChildren)
			}
		})
	}
}

func TestSplitPlanPublishesOnlyCarriedChildren(t *testing.T) {
	requireEndToEnd(t)
	t.Parallel()
	plan := splitCommandPlan("parser", "command", "tooling")
	for i := range plan.Batches {
		plan.Batches[i].Checks[0].Command = "go build ."
		plan.Batches[i].Checks[1].Command = "go test -timeout=0 -count=1 ."
	}
	master, _ := mainlineReady(t, "", false, plan)
	before := driverState(t, master)
	expected := map[string]string{"parser": before.SliceChildren["parser"], "command": before.SliceChildren["command"]}
	for _, id := range before.SliceChildren {
		if receipt := before.SliceReceipts[id]; receipt.Receipt.Status != workflow.PhaseSliceReady {
			t.Fatal("original child checkpoint was not accepted", id, receipt)
		}
	}
	revised := *plan
	revised.Batches = slices.DeleteFunc(slices.Clone(plan.Batches), func(batch developmentplan.DevelopmentBatch) bool { return batch.Owner == "tooling" })
	revised.Notes = []developmentplan.PlanNote{{Batch: "tooling", Removed: true, Reason: "The revised plan no longer needs a tooling workspace."}}
	adoptReplacementPlan(t, master, &revised, "parser", "command")
	master.reopen()
	master.drive()
	after := driverState(t, master)
	if after.RebuildingChildren() || !after.ChildCreationPublished() || !maps.Equal(after.SliceChildren, expected) || !maps.Equal(master.run.SliceChildren, expected) {
		t.Fatal("published membership differs from the carried split plan", after.SliceChildren)
	}
	for _, id := range expected {
		if after.SliceReceipts[id].Digest != before.SliceReceipts[id].Digest {
			t.Fatal("publication changed a carried original receipt", id)
		}
	}
	retired, err := master.f.dependencies.Open(master.f.root, before.SliceChildren["tooling"])
	if err != nil {
		t.Fatal(err)
	}
	view, err := retired.Show()
	if err != nil || view.Status != "ABORTED" || view.Termination == nil || !view.Termination.ResourcesCleaned() {
		t.Fatal("removed child did not complete retirement", view.Status, err)
	}
	master.reopen()
	master.drive()
	if !maps.Equal(master.run.SliceChildren, expected) {
		t.Fatal("reopening changed the published claims", master.run.SliceChildren)
	}
}

func TestConsecutiveReplansKeepOriginalChildTerminationAuthority(t *testing.T) {
	requireEndToEnd(t)
	t.Parallel()
	master, _, _, _ := deliveredChildCheckpoint(t, validationDocument)
	initial := driverState(t, master)
	retiredID := initial.SliceChildren["lane-tooling"]
	retired, err := testDependencies().Open(master.f.root, retiredID)
	if err != nil {
		t.Fatal(err)
	}
	view, err := retired.Show()
	if err != nil {
		t.Fatal(err)
	}
	worker := &validationDriver{t: t, f: retired, run: view, revision: master.revision, git: retired.vcs}
	action, _ := planBatchAction(worker, "lane-tooling")
	operation, err := fixtureExecution(t, retired, action)
	if err != nil {
		t.Fatal(err)
	}
	worker.submit(fixtureExecutionFact(t, retired, operation, workflow.ExecutionStarted, "", string(worker.eventID())))

	split := splitCommandPlan("lane-core", "lane-io")
	split.Notes = []developmentplan.PlanNote{{Batch: "lane-tooling", Removed: true, Reason: "A distinct workspace now owns the scope."}}
	adoptReplacementPlan(t, master, split, "lane-core")
	first := driverState(t, master)
	if !first.RebuildingChildren() || first.ChildCreation.RequestID == "" {
		t.Fatal("fixture did not hold the first rebuild on its original worker")
	}
	worker.run, err = retired.Show()
	if err != nil {
		t.Fatal(err)
	}
	if !slices.ContainsFunc(slices.Collect(maps.Values(worker.run.AdapterIntents)), func(intent workflow.HostActionIntent) bool {
		return intent.Terminate != nil && intent.Terminate.Execution == operation.Ref
	}) {
		t.Fatal("the first scope did not request the exact original worker stop")
	}

	single := commandPlan()
	single.Notes = slices.Concat(split.Notes, []developmentplan.PlanNote{
		{Batch: "command", Reason: "One workspace now owns the command work."},
		{Batch: "lane-io", Removed: true, Reason: "This work is part of the same command workspace."},
		{Batch: "master-merge", Removed: true, Reason: "There is no separate merge."},
	})
	adoptReplacementPlan(t, master, single)
	master.reopen()
	master.drive()
	second := driverState(t, master)
	if second.ChildCreation.Previous == nil || second.ChildCreation.Previous.RequestID != first.ChildCreation.RequestID || second.ChildCreation.RequestID == first.ChildCreation.RequestID ||
		second.Topology.Decision != "no-split" {
		t.Fatal("the second scope lost its independently confirmed predecessor")
	}
	t.Logf("second scope admitted with original worker pending: first=%s second=%s, current=%v", first.ChildCreation.RequestID, second.ChildCreation.RequestID, second.SliceChildren)
	old, found := initial.CreationChildByRun(retiredID)
	if !found || !second.RebuildingChildren() || second.NativeResources[old.ResourceID].Status == "CLEANED" {
		t.Fatal("the second revision omitted an older unfinished child", retiredID)
	}
	worker.run, err = retired.Show()
	if err != nil {
		t.Fatal(err)
	}
	worker.completeWorkerTerminations()
	master.drive()
	finished := driverState(t, master)
	if finished.RebuildingChildren() || !finished.ChildCreationPublished() || len(finished.SliceChildren) != 0 {
		t.Fatal("the revised single workspace did not finish publishing", finished.SliceChildren)
	}
	worker.run, err = retired.Show()
	if err != nil || worker.run.Status != "ABORTED" || worker.run.Termination == nil {
		t.Fatal("the original replaced child did not finish retirement", worker.run.Status, err)
	}
	authority := worker.run.Termination.SliceChild.ParentAbort
	if authority == nil || authority.Decision.RequestID != first.ChildCreation.RequestID || !reflect.DeepEqual(authority.Event, finished.Events[authority.Decision.EventID]) {
		t.Fatal("original termination used a later scope's authority", authority)
	}
	if finished.NativeResources[old.ResourceID].Status != "CLEANED" {
		t.Fatal("original replaced child target was never cleaned", retiredID)
	}
}
