package app

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"

	"formal-gates/internal/app/runstate"
	developmentplan "formal-gates/internal/engine/plan"
	"formal-gates/internal/engine/review"
	"formal-gates/internal/engine/testkit"
	"formal-gates/internal/engine/vcs"
	"formal-gates/internal/engine/worker"
	"formal-gates/internal/engine/workflow"
)

func planDocument(t *testing.T, plan *developmentplan.GranularityReview) string {
	t.Helper()
	body, err := json.Marshal(plan)
	if err != nil {
		t.Fatal(err)
	}
	return validationDocument + "\n## 方案\n\n```formal-gates-plan\n" + string(body) + "\n```\n"
}

// draftedRepository commits a requirement whose document holds the draft and
// returns the workspace, its revision and the document.
func draftedRepository(t *testing.T, draft *developmentplan.GranularityReview) (root, base, document string) {
	t.Helper()
	root = t.TempDir()
	snapshotRepoCommits(t, root)
	configureFlowNodes(t, root, "qa", "gate", "repair")
	document = planDocument(t, draft)
	if err := os.WriteFile(filepath.Join(root, "requirements.md"), []byte(document), 0600); err != nil {
		t.Fatal(err)
	}
	git := vcs.New(root, nil)
	if err := git.Track([]string{"requirements.md"}); err != nil {
		t.Fatal(err)
	}
	if err := git.Commit("Confirm the route draft", "HEAD"); err != nil {
		t.Fatal(err)
	}
	base, err := git.Resolve()
	if err != nil {
		t.Fatal(err)
	}
	return root, base, document
}

// startDraftedRun starts a run whose requirement document holds the draft and
// returns that document.
func startDraftedRun(t *testing.T, draft *developmentplan.GranularityReview, disabled ...string) (*validationDriver, string) {
	t.Helper()
	root, base, document := draftedRepository(t, draft)
	if len(disabled) != 0 {
		configureFlowNodes(t, root, disabled...)
	}
	intake, err := prepareIdentifiedIntake(t, root, "requirements.md", "", nil, true)
	if err != nil {
		t.Fatal(err)
	}
	f, run, err := startWithSelectedIntake(t, StartOptions{Root: root, ArtifactRoot: root, Request: StartRequest{RunID: "technical-plan-remedy", BaseSnapshot: base, IntakeConfirmationReceipt: intake.IntakeCandidate}, Admission: testAdmission(t, root, "candidate", "sha256:package", fixtureProvider)})
	if err != nil {
		t.Fatal(err)
	}
	d := &validationDriver{t: t, f: f, run: run, revision: intake.Revision, provider: fixtureProvider, git: vcs.New(root, nil)}
	d.drive()
	return d, document
}

func startTechnicalPlanReview(t *testing.T, draft *developmentplan.GranularityReview) (*validationDriver, string, string) {
	t.Helper()
	d, initial := startDraftedRun(t, draft)
	passPreDevelopmentReviews(t, d, nil, review.ProductReview)
	var action string
	for id, pending := range d.run.PendingActions {
		if pending.ReviewSeries == review.StartReadiness {
			action = id
		}
	}
	if action == "" {
		t.Fatal("missing technical review action")
	}
	d.receipt(action)
	return d, action, initial
}

// The revision that carries out the adopted findings also carries out what the
// user wrote about the plan: the edited draft becomes the whole plan, without
// another review or question.
func TestFindingRevisionAlsoRevisesThePlan(t *testing.T) {
	requireEndToEnd(t)
	for _, proposed := range []bool{false, true} {
		t.Run(map[bool]string{false: "review keeps the draft", true: "note on the proposed plan"}[proposed], func(t *testing.T) {
			draft := splitCommandPlan()
			draft.Batches = draft.Batches[:2]
			for i := range draft.Batches {
				batch := &draft.Batches[i]
				batch.RequirementPoints = []string{"AC-001"}
				batch.Checks[0].Command = "go build app.go"
			}
			d, action, initial := startTechnicalPlanReview(t, draft)
			path := filepath.Join(d.f.root, "requirements.md")
			proposal, err := workflow.ParseDevelopmentPlan(initial)
			if err != nil {
				t.Fatal(err)
			}
			if proposed {
				proposal.Batches[0].Deliverable = "Show the validated command response"
				proposal.Batches[0].Risk = "Missed validation changes the response"
				proposal.Batches[1].DoD[0].Description = "Record the output in the developer log"
			}
			event, err := testkit.NewReviewWorkerResultEvent(d.eventID(), action, d.host(), "technical-plan-review", workflow.ReviewResultEvidence{
				GranularityReview: proposal, Action: review.StartReadiness, DispatchID: action, RequirementRevision: d.revision, Status: "PASS",
				Findings: []review.Finding{
					{Severity: "P2", Category: "acceptance-entry", Title: "分片检查缺少完整构建", Message: "The slice checks should run the full project build", NormalPath: "Build in each owned workspace", ActualError: "Each owner compiles only one file", DeferralImpact: "The slice can miss cross-package failures", SuggestedChange: "Run the full build for each slice"},
					{Severity: "P2", Category: "responsibility-dependency", Title: "主线缺少集成检查", Message: "The master workspace should verify integrated contributions", NormalPath: "Combine both slice results", ActualError: "No unit verifies the combined workspace", DeferralImpact: "Integration failures can escape the assigned checks", SuggestedChange: "Add a master verification unit"},
				},
			})
			if err != nil {
				t.Fatal(err)
			}
			d.submit(event)
			verifyReviewFixture(t, d, event)
			items := 2
			if proposed {
				items++
			}
			if (d.run.Review.PlanProposal != nil) != proposed || len(d.run.PendingAsks) != items {
				t.Fatalf("the findings and the plan were not offered together: %+v", d.run.PendingAsks)
			}
			var choices []ControlInput
			for index := range d.run.PendingAsks {
				choices = append(choices, ControlInput{Ask: index + 1, Choice: "confirm", Reason: "主线再加一个集成检查单元"})
			}
			disposition, err := d.f.PrepareControlDecisions(d.run, choices)
			if err != nil {
				t.Fatal(err)
			}
			if _, d.run, err = submitControlWithHost(t, d.f, disposition); err != nil {
				t.Fatal(err)
			}
			if len(d.run.ReviewCorrections) != 2 || d.run.FlowProgress.PlanConfirmed {
				t.Fatal("development started before the adopted findings were carried out")
			}
			current, err := workflow.ParseDevelopmentPlan(initial)
			if err != nil {
				t.Fatal(err)
			}
			for i := range current.Batches {
				current.Batches[i].Checks[0].Command = "go build ./..."
			}
			merge := splitCommandPlan().Batches[2]
			merge.ID = "merged-checks"
			merge.RequirementPoints = []string{"AC-001"}
			merge.DependsOn = []string{current.Batches[0].ID, current.Batches[1].ID}
			current.Batches = append(current.Batches, merge)
			if proposed {
				current.Batches[0].Risk = "The combined build can expose incompatible interfaces"
			}
			if err := os.WriteFile(path, []byte(planDocument(t, current)), 0600); err != nil {
				t.Fatal(err)
			}
			answer, planChanged := findingRevision(d.run, false), true
			answer.Revisions[len(answer.Revisions)-1] = RevisionStatement{Change: "增加集成检查单元", PlanChanged: &planChanged}
			remedy, err := d.f.PrepareControl(ControlInput{Request: workflow.ControlRequestRequirementChange, Ask: askPosition(t, d.run, workflow.ControlRequestRequirementChange), Requirement: answer})
			if err != nil {
				t.Fatal(err)
			}
			accepted, confirmed, err := submitControlWithHost(t, d.f, remedy)
			if err != nil {
				t.Fatal(err)
			}
			check := func(run Run) {
				t.Helper()
				if !run.Review.RouteConfirmed || !run.FlowProgress.PlanConfirmed || len(run.PendingAsks) != 0 || len(run.ReviewCorrections) != 0 || run.Review.Actions[1].Completed != 1 {
					t.Fatalf("the revision was reviewed or asked again: route=%v asks=%+v corrections=%+v", run.Review.RouteConfirmed, run.PendingAsks, run.ReviewCorrections)
				}
				actual := run.FlowProgress.DevelopmentBatches
				if len(actual) != len(current.Batches) {
					t.Fatalf("confirmed %d units, want %d", len(actual), len(current.Batches))
				}
				for i, want := range current.Batches {
					if !reflect.DeepEqual(actual[i].DevelopmentBatch, want) {
						t.Fatalf("confirmed unit %d = %+v, want %+v", i+1, actual[i].DevelopmentBatch, want)
					}
				}
			}
			check(confirmed)
			original := driverState(t, d)
			if original.AcceptedPlan == nil || original.AcceptedPlan.Current == "" || !reflect.DeepEqual(original.Events[accepted.EventID].Acceptance, accepted) {
				t.Fatal("the original requirement decision did not bind an accepted plan")
			}
			d.run = confirmed
			d.reopen()
			replayed, reopened, err := submitControlWithHost(t, d.f, remedy)
			if err != nil || !reflect.DeepEqual(replayed, accepted) || reopened.Revision != confirmed.Revision {
				t.Fatal("replaying the confirmed remedy changed its adoption", err)
			}
			check(reopened)
			for range 2 {
				if _, _, err := d.f.engine.Drive(runstate.Observation{}); err != nil {
					t.Fatal(err)
				}
			}
			state := driverState(t, d)
			if !reflect.DeepEqual(state.AcceptedPlan, original.AcceptedPlan) || !reflect.DeepEqual(state.Decisions, original.Decisions) ||
				!reflect.DeepEqual(state.Events[accepted.EventID], original.Events[accepted.EventID]) {
				t.Fatal("recovery changed the accepted plan or original user decision")
			}
		})
	}
}

// A revision that has the plan proposed again waits for that proposal, which is
// offered beside the plan the revision settled.
func TestRevisionThatRedoesThePlanOffersItsNewProposal(t *testing.T) {
	requireEndToEnd(t)
	for name, disabled := range map[string][]string{
		"reviewed": {"product-review", "qa", "gate", "repair"},
		"prepared": {"product-review", "start-readiness", "qa", "gate", "repair"},
	} {
		t.Run(name, func(t *testing.T) {
			draft := commandPlan()
			draft.Batches[0].RequirementPoints = []string{"AC-001"}
			d, _ := startDraftedRun(t, draft, disabled...)
			propose := func(deliverable string) {
				t.Helper()
				plan := commandPlan()
				plan.Batches[0].Deliverable = deliverable
				plan.Notes = []developmentplan.PlanNote{{Batch: plan.Batches[0].ID, Reason: "The command states its rejection"}}
				if name == "reviewed" {
					submitPreDevelopmentReview(t, d, plan, review.StartReadiness)
				} else {
					action, input := d.action("engine.development.plan.v1")
					d.business(action, workflow.ValidationResult{Binding: input.Binding, Status: "PASS", GranularityReview: plan})
				}
			}
			propose("Command explains why it rejects an input")
			decision := planDecision(t, d.run, "CONFIRM")
			decision.Reason = "空输入也要验收"
			disposition, err := d.f.PrepareControlDecisions(d.run, []ControlInput{decision})
			if err != nil {
				t.Fatal(err)
			}
			if _, d.run, err = submitControlWithHost(t, d.f, disposition); err != nil {
				t.Fatal(err)
			}

			revised := commandPlan()
			revised.Batches[0].Deliverable = "Command explains why it rejects an empty input"
			revised.Batches[0].RequirementPoints = []string{"AC-001", "AC-002"}
			document := strings.Replace(planDocument(t, revised), "错误输入拒绝。\n", "错误输入拒绝。\n- AC-002：空输入拒绝。\n", 1)
			if err := os.WriteFile(filepath.Join(d.f.root, "requirements.md"), []byte(document), 0600); err != nil {
				t.Fatal(err)
			}
			planChanged := true
			revision, err := d.f.PrepareControl(ControlInput{
				Request: workflow.ControlRequestRequirementChange, Ask: askPosition(t, d.run, workflow.ControlRequestRequirementChange),
				Requirement: &RequirementChangeInput{Revisions: []RevisionStatement{{Change: "命令单元负责 AC-002", PlanChanged: &planChanged}}},
			})
			if err != nil {
				t.Fatal(err)
			}
			if _, d.run, err = submitControlWithHost(t, d.f, revision); err != nil {
				t.Fatal(err)
			}
			d.revision = revision.Event.Request.Package.CandidateRevision
			d.drive()
			if d.run.Review.PlanProposal != nil || driverState(t, d).AcceptedPlan != nil {
				t.Fatal("the revision did not wait for the new proposal", d.run.Review.PlanProposal)
			}

			propose("Command reports every rejected input")
			proposal := d.run.Review.PlanProposal
			if proposal == nil || !reflect.DeepEqual(proposal.Current.Batches, revised.Batches) || proposal.Proposal.Batches[0].Deliverable != "Command reports every rejected input" {
				t.Fatal("the new proposal was not offered beside the revised plan", proposal)
			}
		})
	}
}

// submitReviewerAnswer completes the issued review with the reviewer's own answer.
func submitReviewerAnswer(t *testing.T, d *validationDriver, action, answer string) workflow.Acceptance {
	t.Helper()
	ref := claimGateWorker(t, d, d.issuedMaterial(action))
	operation, err := fixtureExecution(t, d.f, action)
	if err != nil {
		t.Fatal(err)
	}
	source := map[string]any{"session": action}
	verify := func(_, directory string, actual map[string]any) (worker.ResultSource, error) {
		if directory != operation.Directory || !reflect.DeepEqual(actual, source) {
			t.Fatal("the answer came from another review")
		}
		return worker.ResultSource{Answer: []byte(answer), Digest: "sha256:" + digestOf(answer), Identity: action}, nil
	}
	ended := fixtureExecutionFact(t, d.f, operation, workflow.ExecutionEnded, workflow.ExecutionCompleted, string(d.eventID()))
	accepted, run, _, err := d.f.submitWorkerResult(d.eventID(), ref, operation.Directory, source, verify, *ended.Execution)
	if err != nil {
		t.Fatal(err)
	}
	d.run = run
	return accepted
}

// A technical review that blocks still submits its plan. Declining the finding
// then continues into development with the draft or the adopted plan.
func TestDeclinedBlockingReviewContinuesWithItsPlan(t *testing.T) {
	requireEndToEnd(t)
	const changed = "Command reports the rejected input"
	for _, scenario := range []struct {
		name, plan, deliverable string
		proposed                bool
	}{
		{"draft retained", `{}`, commandPlan().Batches[0].Deliverable, false},
		{"plan change adopted", `{"batches":[{"reuse":1,"deliverable":"` + changed + `"}]}`, changed, true},
	} {
		t.Run(scenario.name, func(t *testing.T) {
			draft := commandPlan()
			draft.Batches[0].RequirementPoints = []string{"AC-001"}
			d, action, document := startTechnicalPlanReview(t, draft)
			finding := `"findings":[{"title":"Missing entry","severity":"P1","category":"acceptance-entry","severityRationale":"The delivery cannot be accepted","message":"The acceptance entry is missing","normalPath":"Run the documented command","actualError":"No command checks the delivery","deferralImpact":"The delivery cannot be checked","suggestedChange":"Name the command"}]`
			if accepted := submitReviewerAnswer(t, d, action, `{`+finding+`}`); accepted.Status != "REJECTED_INVALID_RESULT" {
				t.Fatal("a blocking review without its plan was accepted", accepted)
			}
			d.drive()
			action = ""
			for id, pending := range d.run.PendingActions {
				if pending.ReviewSeries == review.StartReadiness {
					action = id
				}
			}
			state := driverState(t, d)
			returned := state.RejectedResults[state.ActiveAttempts()[d.run.PendingActions[action].Task].PreviousAction]
			if !strings.Contains(returned.Reason, "granularityReview") {
				t.Fatal("the returned review does not name its missing plan", returned.Reason)
			}
			if accepted := submitReviewerAnswer(t, d, action, `{`+finding+`,"granularityReview":`+scenario.plan+`}`); accepted.Status != "ACCEPTED" {
				t.Fatal("a complete blocking review was not accepted", accepted)
			}
			result := driverState(t, d).Results[action].WorkerResultPayload
			if result.Review.Status != "FAIL" {
				t.Fatal("the review lost its blocking conclusion", result.Review.Status)
			}
			verifyReviewFindings(t, d, workflow.Event{Result: &result}, []workflow.ReviewFindingVerification{{Reason: "AC-001 names the command that checks the delivery"}})
			proposal := d.run.Review.PlanProposal
			var choices []ControlInput
			for index, ask := range d.run.PendingAsks {
				choice := "dismiss"
				if proposal != nil && ask.RequestID == proposal.Request {
					choice = "confirm"
				}
				choices = append(choices, ControlInput{Ask: index + 1, Choice: choice})
			}
			if (proposal != nil) != scenario.proposed || scenario.proposed && len(choices) != 2 || !scenario.proposed && len(choices) != 1 {
				t.Fatal("the finding and the proposed plan were not offered together", d.run.PendingAsks)
			}
			disposition, err := d.f.PrepareControlDecisions(d.run, choices)
			if err != nil {
				t.Fatal(err)
			}
			if _, d.run, err = submitControlWithHost(t, d.f, disposition); err != nil {
				t.Fatal(err)
			}
			d.drive()
			want, err := workflow.ParseDevelopmentPlan(document)
			if err != nil {
				t.Fatal(err)
			}
			want.Batches[0].Deliverable = scenario.deliverable
			accepted := driverState(t, d).AcceptedPlan
			if accepted == nil || accepted.SourceAction != action || !reflect.DeepEqual(accepted.Contracts[accepted.Current].Proposal.Batches, want.Batches) {
				t.Fatal("development did not start from the chosen plan", accepted)
			}
			if _, input := d.action("engine.development.batch.v6"); !d.run.Review.RouteConfirmed || input.Binding.BatchID != want.Batches[0].ID {
				t.Fatal("the declined finding did not continue into development", input.Binding)
			}
		})
	}
}

// A review issued before the user revised the draft, which left its own draft
// unchanged, proposes nothing against the revised one.
func TestCarriedTechnicalReviewKeepsTheRevisedDraft(t *testing.T) {
	requireEndToEnd(t)
	draft := commandPlan()
	draft.Batches[0].RequirementPoints = []string{"AC-001"}
	d, action, original := startTechnicalPlanReview(t, draft)
	current, err := workflow.ParseDevelopmentPlan(original)
	if err != nil {
		t.Fatal(err)
	}
	check := commandPlan().Batches[0]
	check.ID, check.DependsOn = "verify-command", []string{current.Batches[0].ID}
	check.Subtasks[0].ID = "verify-input"
	check.DoD[0].ID = "verified-input"
	check.RequirementPoints = []string{"AC-001"}
	current.Batches = append(current.Batches, check)
	if err := os.WriteFile(filepath.Join(d.f.root, "requirements.md"), []byte(planDocument(t, current)), 0600); err != nil {
		t.Fatal(err)
	}
	work := make([]WorkChoice, len(d.run.RequirementWork))
	for i := range work {
		work[i] = WorkChoice{Disposition: workflow.RequirementWorkCarry, Reason: "The acceptance behavior is unchanged"}
	}
	change, err := d.f.PrepareControl(ControlInput{Request: workflow.ControlRequestRequirementChange, Requirement: &RequirementChangeInput{
		Classification: workflow.RequirementClassificationPreserved, Work: work,
		Impact: workflow.RequirementImpact{ChangedItems: []string{"verification unit"}, CarryReasons: []string{"The command and accepted behavior stay the same"}},
	}})
	if err != nil {
		t.Fatal(err)
	}
	if _, d.run, err = submitControlWithHost(t, d.f, change); err != nil {
		t.Fatal(err)
	}
	if d.run.Review.RequirementRevision == d.revision || d.run.PendingActions[action].ActionID != action {
		t.Fatal("the confirmed change did not carry the issued review")
	}
	event, err := testkit.NewReviewWorkerResultEvent(d.eventID(), action, d.host(), "carried-technical-review", workflow.ReviewResultEvidence{
		GranularityReview: draft, Action: review.StartReadiness, DispatchID: action, RequirementRevision: d.revision, Status: "PASS", Findings: []review.Finding{},
	})
	if err != nil {
		t.Fatal(err)
	}
	if accepted := d.submit(event); accepted.Status != "ACCEPTED" {
		t.Fatalf("original candidate treated the new unit as a missing draft unit: %s", accepted.Status)
	}
	verifyReviewFixture(t, d, event)
	if !d.run.FlowProgress.PlanConfirmed || len(d.run.PendingAsks) != 0 || !reflect.DeepEqual(d.run.Review.ReadinessProposal, current) {
		t.Fatal("carried review did not adopt the latest confirmed draft")
	}
}

// A revised draft has to satisfy the plan contract while it is the plan in use.
// After the user adopted another plan, the draft plays no part in a revision.
func TestRequirementRevisionChecksTheDraftOnlyWhileItIsThePlan(t *testing.T) {
	requireEndToEnd(t)
	draft := commandPlan()
	draft.Batches[0].RequirementPoints = []string{"AC-001"}
	d, action, document := startTechnicalPlanReview(t, draft)
	incomplete, err := workflow.ParseDevelopmentPlan(document)
	if err != nil {
		t.Fatal(err)
	}
	incomplete.Batches[0].Checks = slices.DeleteFunc(incomplete.Batches[0].Checks, func(check developmentplan.DevelopmentCheck) bool {
		return check.Purpose == developmentplan.CheckFullBuild
	})
	source := filepath.Join(d.f.root, "requirements.md")
	revise := func() error {
		if err := os.WriteFile(source, []byte(planDocument(t, incomplete)), 0600); err != nil {
			t.Fatal(err)
		}
		work := make([]WorkChoice, len(d.run.RequirementWork))
		for i := range work {
			work[i] = WorkChoice{Disposition: workflow.RequirementWorkCarry, Reason: "The acceptance behavior is unchanged"}
		}
		_, err := d.f.PrepareControl(ControlInput{Request: workflow.ControlRequestRequirementChange, Requirement: &RequirementChangeInput{
			Classification: workflow.RequirementClassificationPreserved, Work: work,
			Impact: workflow.RequirementImpact{ChangedItems: []string{"route draft"}, CarryReasons: []string{"The command and accepted behavior stay the same"}},
		}})
		return err
	}
	if err := revise(); err == nil || !strings.Contains(err.Error(), "FULL_BUILD") {
		t.Fatal("a revision accepted a draft that development cannot use", err)
	}
	if err := os.WriteFile(source, []byte(document), 0600); err != nil {
		t.Fatal(err)
	}
	proposal, err := workflow.ParseDevelopmentPlan(document)
	if err != nil {
		t.Fatal(err)
	}
	proposal.Batches[0].Deliverable = "Command explains why it rejects an input"
	event, err := testkit.NewReviewWorkerResultEvent(d.eventID(), action, d.host(), "technical-review", workflow.ReviewResultEvidence{
		GranularityReview: proposal, Action: review.StartReadiness, DispatchID: action, RequirementRevision: d.revision, Status: "PASS", Findings: []review.Finding{},
	})
	if err != nil {
		t.Fatal(err)
	}
	d.submit(event)
	verifyReviewFixture(t, d, event)
	d.adoptPlan()
	d.drive()
	if err := revise(); err != nil {
		t.Fatal("a draft that is no longer the plan blocked the revision", err)
	}
}

func TestSliceDisplaysOnlyItsInheritedReviewedAllocation(t *testing.T) {
	requireEndToEnd(t)
	t.Parallel()
	root := t.TempDir()
	snapshotRepoCommits(t, root)
	draft := splitCommandPlan()
	if err := os.WriteFile(filepath.Join(root, "requirements.md"), []byte(planDocument(t, draft)), 0600); err != nil {
		t.Fatal(err)
	}
	provider := vcs.New(root, nil)
	if err := provider.Track([]string{"requirements.md"}); err != nil {
		t.Fatal(err)
	}
	if err := provider.Commit("Requirement plan", "HEAD"); err != nil {
		t.Fatal(err)
	}
	base, err := provider.Resolve()
	if err != nil {
		t.Fatal(err)
	}
	intake, err := prepareIdentifiedIntake(t, root, "requirements.md", "", nil, true)
	if err != nil {
		t.Fatal(err)
	}
	ensureEditableConfiguration(t, root)
	f, run, err := startWithSelectedIntake(t, StartOptions{Root: root, ArtifactRoot: root, Admission: testAdmission(t, root, "candidate", "sha256:package", fixtureProvider), Request: StartRequest{RunID: "allocated-slices", BaseSnapshot: base, IntakeConfirmationReceipt: intake.IntakeCandidate}})
	if err != nil {
		t.Fatal(err)
	}
	retainNativeEvidence(t, f)
	d := &validationDriver{t: t, f: f, run: run, revision: intake.Revision, provider: f.admission.Provider, git: f.vcs}
	d.drive()
	reviewed := splitCommandPlan()
	reviewed.Batches[0].Deliverable = "Reviewed core command contract"
	extra := commandPlan().Batches[0]
	extra.ID, extra.Owner = "core-extension", "lane-core"
	extra.Subtasks = []developmentplan.DevelopmentSubtask{{ID: "extend-core", Description: "Extend the reviewed core command contract"}}
	extra.DependsOn = []string{"command"}
	reviewed.Batches = append(reviewed.Batches, extra)
	passPreDevelopmentReviews(t, d, reviewed)
	d.adoptPlan()
	child, childRun, err := createdSliceFacade(t, f, "lane-core", OwnerBinding{})
	if err != nil {
		t.Fatal(err)
	}
	childRun, err = child.Drive()
	if err != nil {
		t.Fatal(err)
	}
	allocated, err := driverState(t, d).SliceDevelopmentPlan("lane-core")
	if err != nil || !reflect.DeepEqual(allocated.Batches, []developmentplan.DevelopmentBatch{reviewed.Batches[0], reviewed.Batches[3]}) {
		t.Fatal("the slice does not receive its units of the adopted plan", allocated, err)
	}
	check := func(run Run) {
		t.Helper()
		flow := run.FlowProgress
		if !flow.PlanConfirmed || flow.PlanSource != "confirmed" || len(flow.DevelopmentBatches) != 2 || len(flow.RouteChanges) != 0 {
			t.Fatalf("child flow differs from its allocated scope: %+v", flow)
		}
		for i, batch := range flow.DevelopmentBatches {
			want := allocated.Batches[i]
			if batch.ID != want.ID || batch.Owner != "lane-core" || batch.Deliverable != want.Deliverable || !reflect.DeepEqual(batch.DependsOn, want.DependsOn) || !batch.Required {
				t.Fatalf("child displayed another scope's batch: %+v want %+v", batch, want)
			}
		}
		for _, ask := range run.PendingAsks {
			if ask.Control == workflow.ControlSelectRoute {
				t.Fatal("inherited allocation requested a duplicate local confirmation")
			}
		}
		for _, input := range run.ValidationInputs {
			if input.Development != nil {
				matched := false
				for _, batch := range allocated.Batches {
					matched = matched || reflect.DeepEqual(input.Development.Batch, batch)
				}
				if !matched {
					t.Fatal("child authorized development outside its inherited allocation")
				}
			}
		}
	}
	check(childRun)
	state, err := child.engine.Load()
	if err != nil || !reflect.DeepEqual(state.State.InheritedDevelopmentPlan(), allocated) || state.State.SliceChild.PlanID != driverState(t, d).ChildCreation.PlanID {
		t.Fatal("child allocation lost its exact parent confirmation", err)
	}
	for _, decision := range state.State.Decisions {
		if decision.Control == workflow.ControlSelectRoute {
			t.Fatal("child recorded a duplicate local plan decision")
		}
	}
	before, err := os.ReadFile(filepath.Join(child.stateDir, "state.json"))
	if err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 2; i++ {
		child, err = testDependencies().Open(root, child.runID)
		if err != nil {
			t.Fatal(err)
		}
		shown, err := child.Show()
		if err != nil {
			t.Fatal(err)
		}
		check(shown)
		if !reflect.DeepEqual(shown.FlowProgress, childRun.FlowProgress) {
			t.Fatal("reopening changed the inherited allocation")
		}
	}
	after, err := os.ReadFile(filepath.Join(child.stateDir, "state.json"))
	if err != nil || !bytes.Equal(before, after) {
		t.Fatal("show or reopen wrote a local plan confirmation", err)
	}
	confirmed, err := child.Show()
	if err != nil {
		t.Fatal(err)
	}
	check(confirmed)
	child, err = testDependencies().Open(root, child.runID)
	if err != nil {
		t.Fatal(err)
	}
	reopened, err := child.Show()
	if err != nil {
		t.Fatal(err)
	}
	check(reopened)
	if !reflect.DeepEqual(confirmed.FlowProgress, reopened.FlowProgress) {
		t.Fatal("reopening replaced the inherited confirmed plan")
	}
}

func TestRequirementPlanTravelsThroughIntakeReviewAndConfirmation(t *testing.T) {
	requireEndToEnd(t)
	for _, technicalReview := range []bool{true, false} {
		t.Run(map[bool]string{true: "reviewed", false: "prepared"}[technicalReview], func(t *testing.T) {
			root := t.TempDir()
			snapshotRepoCommits(t, root)
			disabled := []string{"qa", "gate", "repair"}
			if !technicalReview {
				disabled = append(disabled, "product-review", "start-readiness")
			}
			configureFlowNodes(t, root, disabled...)
			draft := commandPlan()
			document := planDocument(t, draft)
			if err := os.WriteFile(filepath.Join(root, "requirements.md"), []byte(document), 0600); err != nil {
				t.Fatal(err)
			}
			runner := vcs.ExecRunner{}
			if _, err := runner.Run(root, "git", "add", "requirements.md"); err != nil {
				t.Fatal(err)
			}
			if _, err := runner.Run(root, "git", "commit", "-m", "Requirement plan"); err != nil {
				t.Fatal(err)
			}
			base, err := vcs.New(root, nil).Resolve()
			if err != nil {
				t.Fatal(err)
			}
			intake, err := prepareIdentifiedIntake(t, root, "requirements.md", "", nil, true)
			if err != nil || intake.Flow.PlanSource != "draft" || intake.Flow.PlanConfirmed || len(intake.Flow.DevelopmentBatches) != 1 || intake.Flow.DevelopmentBatches[0].ID != "command" {
				t.Fatalf("intake did not project the original plan: %+v %v", intake.Flow, err)
			}
			f, run, err := startWithSelectedIntake(t, StartOptions{Root: root, ArtifactRoot: root, Request: StartRequest{RunID: "planned-command", BaseSnapshot: base, IntakeConfirmationReceipt: intake.IntakeCandidate}, Admission: testAdmission(t, root, "target", "sha256:package", fixtureProvider)})
			if err != nil {
				t.Fatal(err)
			}
			d := &validationDriver{t: t, f: f, run: run, revision: intake.Revision}
			d.drive()
			assertUnconfirmed := func(source string, count int) {
				t.Helper()
				if d.run.FlowProgress.PlanSource != source || d.run.FlowProgress.PlanConfirmed || len(d.run.FlowProgress.DevelopmentBatches) != count {
					t.Fatalf("unexpected non-authorizing plan: %+v", d.run.FlowProgress)
				}
				for _, input := range d.run.ValidationInputs {
					if input.Development != nil {
						t.Fatal("displayed proposal issued development before confirmation")
					}
				}
			}
			assertUnconfirmed("draft", 1)
			checkMaterial := func(action review.Action) {
				t.Helper()
				seen := false
				for id, pending := range d.run.PendingActions {
					if pending.ReviewSeries != action {
						continue
					}
					var material worker.Material
					body, err := os.ReadFile(d.run.WorkerMaterials[id].Path)
					if err != nil || json.Unmarshal(body, &material) != nil || material.Input.RequirementDocument.Content != document || material.Input.Intake.RequirementRevision != intake.Revision {
						t.Fatalf("%s did not receive the original bound document: %v", action, err)
					}
					seen = true
				}
				if !seen {
					t.Fatalf("missing %s material", action)
				}
			}
			final := commandPlan()
			second := commandPlan().Batches[0]
			second.ID, second.Subtasks[0].ID = "extension", "extend-command"
			second.DependsOn = []string{"command"}
			final.Batches = append(final.Batches, second)
			if technicalReview {
				checkMaterial(review.ProductReview)
				passPreDevelopmentReviews(t, d, final, review.ProductReview)
				checkMaterial(review.StartReadiness)
				passPreDevelopmentReviews(t, d, final, review.StartReadiness)
			} else {
				action, input := d.action("engine.development.plan.v1")
				d.business(action, workflow.ValidationResult{Binding: input.Binding, Status: "PASS", GranularityReview: final})
				d.drive()
			}
			assertUnconfirmed("proposal", 2)
			if !reflect.DeepEqual(d.run.FlowProgress.RouteChanges, []string{"开发批次由 1 个调整为 2 个"}) || d.run.FlowProgress.PlanRevision == intake.Flow.PlanRevision {
				t.Fatalf("reviewed structure did not report actual change: %+v", d.run.FlowProgress)
			}

			d.confirmRoute(routeDecisionForGates(nil))
			d.drive()
			if !d.run.FlowProgress.PlanConfirmed || d.run.FlowProgress.PlanSource != "confirmed" || len(d.run.FlowProgress.DevelopmentBatches) != 2 || !reflect.DeepEqual(d.run.FlowProgress.DevelopmentBatches[1].DependsOn, []string{"command"}) {
				t.Fatalf("confirmed flow lost the reviewed plan: %+v", d.run.FlowProgress)
			}
			before := d.run.FlowProgress
			reopened, err := testDependencies().Open(root, run.RunID)
			if err != nil {
				t.Fatal(err)
			}
			after, err := reopened.Show()
			if err != nil || !reflect.DeepEqual(before, after.FlowProgress) {
				t.Fatalf("reopening changed current route: %+v %v", after.FlowProgress, err)
			}
			for _, node := range []string{"qa", "gate", "repair"} {
				if driverState(t, d).FlowNodeEnabled(node) {
					t.Fatalf("route adjustment enabled %s", node)
				}
			}
		})
	}
}

func TestRequirementPlanHasOneRevisionBoundSource(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	write := func(name, content string) {
		t.Helper()
		if err := os.WriteFile(filepath.Join(root, name), []byte(content), 0600); err != nil {
			t.Fatal(err)
		}
	}
	write("requirements.md", planDocument(t, commandPlan()))
	write("solution.md", "# Solution\n\nUse the documented command.\n")
	preview, err := prepareIdentifiedIntake(t, root, "requirements.md", "solution.md", nil, true)
	if err != nil || len(preview.Flow.DevelopmentBatches) != 1 {
		t.Fatal("separate solution hid the requirement-owned route", err)
	}
	write("requirements.md", validationDocument)
	if _, err := CheckIntakeCandidate(root, preview.IntakeCandidate, true); err == nil {
		t.Fatal("changed requirement reused the old draft revision")
	}
	fresh, err := prepareIdentifiedIntake(t, root, "requirements.md", "solution.md", nil, true)
	if err != nil || fresh.Flow.PlanRevision != "" || len(fresh.Flow.DevelopmentBatches) != 0 {
		t.Fatal("unplanned material invented or retained a route", err)
	}
	write("solution.md", planDocument(t, commandPlan()))
	if _, err := prepareIdentifiedIntake(t, root, "requirements.md", "solution.md", nil, true); err == nil || !strings.Contains(err.Error(), "belongs in the requirement document") {
		t.Fatal("separate solution became another draft authority", err)
	}
}
