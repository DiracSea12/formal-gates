package app

import (
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"formal-gates/internal/engine/definition"
	developmentplan "formal-gates/internal/engine/plan"
	"formal-gates/internal/engine/qa"
	"formal-gates/internal/engine/review"
	"formal-gates/internal/engine/testkit"
	"formal-gates/internal/engine/vcs"
	"formal-gates/internal/engine/workflow"
	"formal-gates/internal/host"
	"formal-gates/internal/settings"
)

type validationWorkspace struct {
	*testkit.FrozenGitRepo
}

func (repo validationWorkspace) Run(dir, command string, args ...string) (string, error) {
	if command == "git" && slices.Equal(args, []string{"show", "-s", "--format=%B", testkit.FrozenSnapshot}) {
		return "initial project", nil
	}
	return repo.FrozenGitRepo.Run(dir, command, args...)
}

func validationWorkStart(t *testing.T, admission Admission, root, base string) StartOptions {
	t.Helper()
	admission.Root = root
	testkit.ConfigureNativePaths(t, root, admission.Provider)
	preview, err := prepareIdentifiedIntake(t, root, "requirements.md", "", nil, true)
	if err != nil {
		t.Fatal(err)
	}
	return StartOptions{
		Owner: OwnerBinding{Session: originalParentSession}, Capacity: 16,
		Root: root, ArtifactRoot: root, Admission: &admission,
		Request: StartRequest{
			RunID: "validation", Provider: admission.Provider, BaseSnapshot: base,
			IntakeConfirmationReceipt: preview.IntakeCandidate,
		},
	}
}

func validationWorkDriver(t *testing.T, admission Admission, gates ...string) *validationDriver {
	t.Helper()
	root := t.TempDir()
	ensureEditableConfiguration(t, root)
	home, err := os.UserHomeDir()
	if err != nil {
		t.Fatal(err)
	}
	if _, err := settings.EditConfiguration(root, home, "project", "验证", nil, func(c *settings.Configuration) error {
		c.RoundLimits = map[string]int{"repair": 1}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "requirements.md"), []byte(validationDocument), 0600); err != nil {
		t.Fatal(err)
	}
	repo := testkit.NewFrozenGitRepo()
	options := validationWorkStart(t, admission, root, testkit.FrozenSnapshot)
	options.Root = testkit.WithVCSRunner(root, validationWorkspace{repo})
	f, run, err := semanticValidationFacade(t, options)
	if err != nil {
		t.Fatal(err)
	}
	d := &validationDriver{
		t: t, f: f, run: run, revision: options.Request.IntakeConfirmationReceipt.RequirementRevision,
		provider: admission.Provider, git: vcs.New(root, repo), frozen: repo, mockNative: true,
	}
	d.drive()
	d.submit(workflow.Event{
		Kind: workflow.KindOperatorObservation,
		Observation: &workflow.OperatorObservationPayload{
			Subject: d.revision,
			Validation: &workflow.ValidationObservation{
				Kind: "REQUIREMENT", RequirementRevision: d.revision, Document: validationDocument,
			},
		},
	})
	passPreDevelopmentReviews(t, d, commandPlan())
	d.confirmRoute(routeDecisionForGates(gates))
	d.drive()
	return d
}

func ValidationGateFindingFixture(t *testing.T, admission Admission) (*Application, func(string)) {
	t.Helper()
	requireEndToEnd(t)
	root := t.TempDir()
	base := snapshotRepoCommits(t, root)[0]
	ensureEditableConfiguration(t, root)
	options := validationWorkStart(t, admission, root, base)
	f, run, err := startWithSelectedIntake(t, options)
	if err != nil {
		t.Fatal(err)
	}
	d := &validationDriver{
		t: t, f: f, run: run, revision: options.Request.IntakeConfirmationReceipt.RequirementRevision,
		provider: admission.Provider, git: vcs.New(root, nil),
	}
	d.drive()
	passPreDevelopmentReviews(t, d, commandPlan())
	d.confirmRoute(routeDecisionForGates([]string{"blackbox", "quality"}))
	d.drive()
	validationWithGateFinding(t, d)
	return d.f, func(gate string) {
		t.Helper()
		d.reopen()
		id, input := d.gateAction(gate)
		d.business(id, workflow.ValidationResult{Binding: input.Binding, Status: "PASS"})
	}
}

// ValidationWorkFixture prepares signed QA and gate reports for the public drive command.
func ValidationWorkFixture(t *testing.T, admission Admission, gates ...string) *Application {
	t.Helper()
	d := validationWorkDriver(t, admission, gates...)
	switch {
	case slices.Contains(gates, "whitebox"):
		prepareBothQAModes(d)
		d.reportQAExecution(qa.ReviewBlackbox, false)
		d.reportQAExecution(qa.ReviewWhitebox, false)
		d.reportQualityFailure()
		return d.f
	case slices.Contains(gates, "quality"):
		failedOracleCase(t, d)
	default:
		d.fixtureQAResults = map[string]workflow.CheckEvidence{"invalid": {ExitCode: 0, StdoutText: "invalid input accepted"}}
		d.reviewReady()
		d.reportQAExecution(qa.ReviewBlackbox, false)
	}
	// The borrowed workspace must reflect its accepted development commit.
	if err := d.git.FastForward(driverState(t, d).AcceptedNativeSnapshot()); err != nil {
		t.Fatal(err)
	}
	return d.f
}

// ValidationRetryFixture retains the original worker channel across drive calls.
func ValidationRetryFixture(t *testing.T, admission Admission) (*Application, func(qa.ReviewKind)) {
	t.Helper()
	d := validationWorkDriver(t, admission, "blackbox", "whitebox", "quality")
	prepareBothQAModes(d)
	d.reportQAExecution(qa.ReviewBlackbox, true)
	d.reportQAExecution(qa.ReviewWhitebox, false)
	d.reportQualityFailure()
	return d.f, func(mode qa.ReviewKind) {
		t.Helper()
		d.reopen()
		pending := d.run.AdapterIntents
		if d.run.Next.Kind != workflow.KindHostAction || len(pending) != 1 {
			t.Fatal("retry did not issue a workspace operation", d.run.Next.Kind, len(pending))
		}
		d.drive()
		state := driverState(t, d)
		for id, intent := range pending {
			receipt := state.HostActionReceipts[id]
			if receipt.AdapterOperation != "op.workspace" || receipt.Status != workflow.HostActionStatusExecuted || receipt.PayloadDigest != intent.PayloadDigest {
				t.Fatal("retry did not complete the original operation", id, receipt.Status)
			}
		}
		d.reportQAExecution(mode, mode == qa.ReviewBlackbox)
	}
}

// draftedReviewDriver starts a run whose requirement file holds the draft, up to
// its product review.
func draftedReviewDriver(t *testing.T, admission Admission) *validationDriver {
	t.Helper()
	requireEndToEnd(t)
	draft := commandPlan()
	draft.Batches[0].RequirementPoints = []string{"AC-001"}
	root, base, _ := draftedRepository(t, draft)
	options := validationWorkStart(t, admission, root, base)
	f, run, err := startWithSelectedIntake(t, options)
	if err != nil {
		t.Fatal(err)
	}
	d := &validationDriver{
		t: t, f: f, run: run, revision: options.Request.IntakeConfirmationReceipt.RequirementRevision,
		provider: admission.Provider, git: vcs.New(root, nil),
	}
	d.drive()
	return d
}

// PlanDecisionFixture leaves the plan a technical review proposed for the draft
// awaiting the user's decision. It returns the draft and the proposal as admitted.
func PlanDecisionFixture(t *testing.T, admission Admission) (f *Application, draft, proposal *developmentplan.GranularityReview) {
	t.Helper()
	d := draftedReviewDriver(t, admission)
	proposal = commandPlan()
	proposal.Batches[0].Deliverable = "Command explains why it rejects an input"
	passPreDevelopmentReviews(t, d, proposal)
	if d.run.Review.PlanProposal == nil {
		t.Fatal("the proposed plan does not await the user")
	}
	return d.f, d.run.Review.PlanProposal.Current, d.run.Review.PlanProposal.Proposal
}

// AdoptedPlanFindingFixture leaves a P2 finding of a technical review that kept
// the draft adopted by the user and not yet carried out. A replanned run reviews
// the plan again because its user changed the requirement during development.
func AdoptedPlanFindingFixture(t *testing.T, admission Admission, replanned bool) *Application {
	t.Helper()
	d := draftedReviewDriver(t, admission)
	draft := commandPlan()
	draft.Batches[0].RequirementPoints = []string{"AC-001"}
	if replanned {
		passPreDevelopmentReviews(t, d, draft)
		d.drive()
		d.action(definition.HandlerDevelopmentBatch)
		document, err := os.ReadFile(filepath.Join(d.f.root, "requirements.md"))
		if err != nil {
			t.Fatal(err)
		}
		reviseRequirement(t, d, strings.Replace(string(document), "正常输入成功", "正常输入输出 ready", 1), workflow.RequirementClassificationChanged)
		d.completeWorkerTerminations()
		d.drive()
	} else {
		passPreDevelopmentReviews(t, d, nil, review.ProductReview)
	}
	submitPreDevelopmentReview(t, d, draft, review.StartReadiness, review.Finding{
		Severity: "P2", Category: "acceptance-entry", Title: "缺少空输入的验收条件", Message: "The requirement does not state the outcome of an empty input",
		NormalPath: "Run the command without input", ActualError: "No acceptance condition covers an empty input",
		DeferralImpact: "The outcome of an empty input stays undecided", SuggestedChange: "Add an acceptance condition for an empty input",
	})
	candidate, err := d.f.PrepareControlDecisions(d.run, []ControlInput{{Ask: 1, Choice: "confirm"}})
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err := submitControlWithHost(t, d.f, candidate); err != nil {
		t.Fatal(err)
	}
	return d.f
}

// SplitRevisionFixture asks for a requirement revision while the slice that
// implements AC-001 is already in the mainline and its sibling is unfinished.
func SplitRevisionFixture(t *testing.T, admission Admission) *Application {
	t.Helper()
	requireEndToEnd(t)
	root := t.TempDir()
	base := snapshotRepoCommits(t, root)[0]
	ensureEditableConfiguration(t, root)
	home, err := os.UserHomeDir()
	if err != nil {
		t.Fatal(err)
	}
	if _, err := settings.EditConfiguration(root, home, "project", "验证", nil, func(c *settings.Configuration) error {
		c.FlowSelection = &settings.FlowSelection{Disabled: []string{"qa", "gate"}}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	options := validationWorkStart(t, admission, root, base)
	f, run, err := startWithSelectedIntake(t, options)
	if err != nil {
		t.Fatal(err)
	}
	master := &validationDriver{
		t: t, f: f, run: run, revision: options.Request.IntakeConfirmationReceipt.RequirementRevision,
		provider: admission.Provider, git: vcs.New(root, nil),
	}
	master.drive()
	adoptDependencyPlan(t, master, map[string][]string{"core": {"AC-001"}, "slow": {}, "dependent": {}})
	finishDependencyChild(t, openDependencyChild(t, master, "core"))
	openDependencyChild(t, master, "slow")
	master.drive()
	state := driverState(t, master)
	if !state.SliceEnteredMainline(state.SliceChildren["core"]) {
		t.Fatal("the finished slice did not enter the mainline")
	}
	request, err := master.f.PrepareControl(ControlInput{Request: workflow.ControlRequestRequirementChange})
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err := master.f.SubmitConversationControl(host.Call{}, request); err != nil {
		t.Fatal(err)
	}
	return master.f
}

func (d *validationDriver) reportQAExecution(mode qa.ReviewKind, wrongOracle bool) {
	d.t.Helper()
	id, in := qaModeAction(d, "engine.qa.execution.v4", mode)
	report := executionFor(in)
	status := "PASS"
	for i := range report.Records {
		row := &report.Records[i]
		if row.CaseID != "invalid" {
			continue
		}
		index := slices.IndexFunc(in.ExecutionFacts, func(fact workflow.ExecutionFact) bool {
			return fact.CaseID == row.CaseID
		})
		operations := in.ExecutionFacts[index].Operations
		exit := operations[len(operations)-1].Evidence.ExitCode
		switch {
		case wrongOracle:
			if exit != 2 {
				d.t.Fatal("missing exit 2 from the rejected input")
			}
			row.Comparison = "expected rejection with exit 1, observed rejection with exit 2"
		case exit == 0:
			row.Comparison = "expected rejection, observed exit 0"
		default:
			continue
		}
		row.Result = qa.ExecutedFail
		status = "FAIL"
	}
	d.business(id, nativeExecutionResult(in, workflow.ValidationResult{Binding: in.Binding, Status: status, Execution: &report}))
}

func (d *validationDriver) reportQualityFailure() {
	d.t.Helper()
	id, in := d.gateAction("quality")
	finding := review.Finding{
		Severity: "P1", Message: "normal input validation accepts malformed command",
		SeverityRationale: "accepting malformed command violates the core input contract with no workaround",
		Requirement:       "AC-001", NormalPath: "app run malformed-input",
		ActualError:    "exit status zero instead of input rejection",
		DeferralImpact: "invalid command remains accepted", Locations: []string{"app.go:1"},
	}
	d.business(id, workflow.ValidationResult{Binding: in.Binding, Status: "FAIL", Findings: []review.Finding{finding}})
}
