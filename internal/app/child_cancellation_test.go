package app

import (
	"crypto/sha256"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"testing"

	developmentplan "formal-gates/internal/engine/plan"
	"formal-gates/internal/engine/review"
	"formal-gates/internal/engine/testkit"
	"formal-gates/internal/engine/workflow"
)

func TestParentAbortCancelsCurrentAndReplacedChildren(t *testing.T) {
	requireEndToEnd(t)
	t.Parallel()
	master, child, _, _ := deliveredChildCheckpoint(t, validationDocument)
	before := driverState(t, master)
	retiredRun := before.SliceChildren["lane-tooling"]
	retired, err := testDependencies().Open(master.f.root, retiredRun)
	if err != nil {
		t.Fatal(err)
	}
	view, err := retired.Show()
	if err != nil {
		t.Fatal(err)
	}
	oldChild := &validationDriver{t: t, f: retired, run: view, revision: master.revision, git: retired.vcs}
	action, input := planBatchAction(oldChild, "lane-tooling")
	operation, err := fixtureExecution(t, retired, action)
	if err != nil {
		t.Fatal(err)
	}
	oldChild.submit(fixtureExecutionFact(t, retired, operation, workflow.ExecutionStarted, "", string(oldChild.eventID())))
	lateResult := oldChild.businessEvent(action, workflow.ValidationResult{Binding: input.Binding, Status: "PASS", Development: batchEvidence(input)})
	lateResult.Result.Execution = operation.Ref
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
	pkg := workflow.RequirementDecisionPackage{Intake: &intake.IntakeCandidate, CandidateRevision: revision, DeltaDigest: "sha256:topology", ImpactDigest: "sha256:affected-slice", Source: workflow.RequirementSourceUserInitiated, Classification: workflow.RequirementClassificationPreserved, RedoStartReadiness: true, RedoTopology: true, Children: choices, Impact: &workflow.RequirementImpact{ChangedItems: []string{"affected slice boundary"}, TransitiveImpacts: []string{"replacement route"}, CarryReasons: []string{"core evidence and ownership unchanged"}}}
	for _, work := range master.run.RequirementWork {
		pkg.WorkDecisions = append(pkg.WorkDecisions, workflow.RequirementWorkDecision{Work: work, Disposition: workflow.RequirementWorkCarry, Reason: "unchanged master obligation"})
	}
	request, err := testkit.NewRequirementRequestEvent(master.eventID(), pkg, workflow.AskOption{ID: "proceed", Label: "Confirm complete topology impact"})
	if err != nil {
		t.Fatal(err)
	}
	master.submit(request)
	ask := master.run.PendingRequirementAsk
	master.submit(workflow.Event{Kind: workflow.KindDecide, Decide: &workflow.DecidePayload{Request: workflow.RequestID(ask.RequestID), Token: ask.Token, Choice: "proceed", Requirement: &workflow.RequirementDecisionPayload{RequirementDecisionPackage: workflow.RequirementDecisionPackage{Intake: pkg.Intake, CandidateRevision: revision, DeltaDigest: pkg.DeltaDigest, ImpactDigest: pkg.ImpactDigest, Source: pkg.Source, Classification: pkg.Classification, WorkDecisions: pkg.WorkDecisions, RedoStartReadiness: pkg.RedoStartReadiness, RedoTopology: true, Children: choices, Impact: pkg.Impact}, BaseRevision: ask.BaseRevision, Reason: "preserve exact core and replace affected route and its development plan"}}}.WithRequirementDocument(document))
	master.revision = revision
	master.drive()
	plan := splitCommandPlan("lane-core", "lane-io")
	plan.Notes = []developmentplan.PlanNote{{Batch: "lane-tooling", Removed: true, Reason: "Replace the affected tooling workspace with lane-io while preserving the core workspace contract."}}
	passPreDevelopmentReviews(t, master, plan, review.StartReadiness)
	current := driverState(t, master)
	if !reflect.DeepEqual(current.ReviewSeries.ProductReview, before.ReviewSeries.ProductReview) || current.ReviewSeries.StartReadiness.Completed() != before.ReviewSeries.StartReadiness.Completed()+1 {
		t.Fatal("owner plan revision reran product review or omitted the explicitly authorized fresh technical review")
	}
	master.adoptPlan()
	current = driverState(t, master)
	creation := current.ChildCreation
	if !current.RebuildingChildren() || creation == nil || !reflect.DeepEqual(creation.Previous, before.ChildCreation) || creation.RequestID != string(request.ID) {
		t.Fatal("rebuild did not freeze the original topology and requirement decision")
	}
	if len(creation.Children) != 2 || !slices.ContainsFunc(creation.Children, func(c workflow.ChildPreparation) bool {
		return c.SliceID == "lane-core" && c.RunID == child.f.runID && c.Carried
	}) || !slices.ContainsFunc(creation.Children, func(c workflow.ChildPreparation) bool {
		return c.SliceID == "lane-io" && c.RunID != retiredRun && !c.Carried
	}) {
		t.Fatal("rebuild did not carry the core and sign its replacement sibling", creation.Children)
	}

	master.run = decideAbort(t, master.f)
	master.reopen()
	master.drive()
	if master.run.Status != "ABORTING" {
		t.Fatal("parent abort did not wait for the replaced child to stop", master.run.Status)
	}
	oldChild.run, err = retired.Show()
	if err != nil {
		t.Fatal(err)
	}
	pendingStop := false
	for _, intent := range oldChild.run.AdapterIntents {
		pendingStop = pendingStop || intent.Terminate != nil && intent.Terminate.Execution == operation.Ref
	}
	if !pendingStop {
		t.Fatal("replaced child has no original worker to stop")
	}
	oldState := driverState(t, oldChild)
	if _, issued := oldState.WorkerInput(action, retired.definition); issued {
		t.Fatal("a canceled predecessor still qualifies for business execution")
	}
	late := oldChild.submit(lateResult)
	if late.Status == "ACCEPTED" || len(late.Refill) != 0 {
		t.Fatal("a canceled predecessor's late result advanced business work", late)
	}
	oldChild.completeWorkerTerminations()
	master.completeWorkerTerminations()
	master.drive()
	if master.run.Status != "ABORTED" || master.run.Termination == nil || !master.run.Termination.ResourcesCleaned() {
		t.Fatal("parent abort did not clean the frozen resource scope", master.run.Status)
	}
	terminal := master.run.Termination
	if !reflect.DeepEqual(terminal.ChildCreation, creation) {
		t.Fatal("abort publication lost its frozen current or predecessor topology")
	}
	currentChild, err := child.f.Show()
	if err != nil || currentChild.Status != "ABORTED" || currentChild.Termination == nil || !currentChild.Termination.ResourcesCleaned() {
		t.Fatal("carried current child did not settle under the parent abort", currentChild.Status, err)
	}
	abort, _ := terminal.AbortDecision()
	currentAuthority := currentChild.Termination.SliceChild.ParentAbort
	if currentAuthority == nil || !reflect.DeepEqual(currentAuthority.Decision, abort) || !reflect.DeepEqual(currentAuthority.Event, terminal.Events[abort.EventID]) {
		t.Fatal("carried current child lost the original parent abort authority")
	}
	for _, plan := range creation.Children {
		if _, err := os.Stat(terminal.NativeResources[plan.ResourceID].Path); !os.IsNotExist(err) {
			t.Fatal("current child target was not cleaned", plan.SliceID, err)
		}
	}
	for _, prior := range terminal.ChildCreation.Previous.Children {
		if slices.ContainsFunc(terminal.ChildCreation.Children, func(c workflow.ChildPreparation) bool { return c.RunID == prior.RunID }) {
			continue
		}
		old, err := testDependencies().Open(master.f.root, prior.RunID)
		if err != nil {
			t.Fatal(err)
		}
		run, err := old.Show()
		if err != nil || run.Status != "ABORTED" || run.Termination == nil || !run.Termination.ResourcesCleaned() {
			t.Fatal("previous-only child remained active", run.Status, err)
		}
		if _, applied := run.Termination.Results[action]; applied {
			t.Fatal("retired worker result became the current business result")
		}
		authority := run.Termination.SliceChild.ParentAbort
		if authority == nil || authority.Requirement == nil || authority.Decision.RequestID != terminal.ChildCreation.RequestID || !reflect.DeepEqual(authority.Event, terminal.Events[authority.Decision.EventID]) {
			t.Fatal("replaced child lost the original confirmed topology cancellation authority")
		}
		if _, err := os.Stat(filepath.Join(old.stateDir, "state.json")); !os.IsNotExist(err) {
			t.Fatal("canceled old child retained active workflow state", err)
		}
		if _, err := os.Stat(terminal.NativeResources[prior.ResourceID].Path); !os.IsNotExist(err) {
			t.Fatal("old child target was not cleaned", err)
		}
	}
	master.reopen()
	master.drive()
	if master.run.Status != "ABORTED" || !reflect.DeepEqual(master.run.Termination.ReconciledEffects, terminal.ReconciledEffects) || !reflect.DeepEqual(master.run.Termination.Cost, terminal.Cost) {
		t.Fatal("recovery repeated cancellation or changed cost")
	}
}
