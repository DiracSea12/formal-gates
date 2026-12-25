package workflow

import (
	"bytes"
	"encoding/json"
	"reflect"
	"slices"
	"strings"
	"testing"

	developmentplan "formal-gates/internal/engine/plan"
	"formal-gates/internal/engine/review"
)

func clonePlan(t *testing.T, plan *developmentplan.GranularityReview) *developmentplan.GranularityReview {
	t.Helper()
	body, err := json.Marshal(plan)
	if err != nil {
		t.Fatal(err)
	}
	var clone developmentplan.GranularityReview
	if err := json.Unmarshal(body, &clone); err != nil {
		t.Fatal(err)
	}
	return &clone
}

func planProposalForTest(t *testing.T, e *fixtureEngine) *PlanProposal {
	t.Helper()
	projection, err := e.Project(fixtureObservation{})
	if err != nil {
		t.Fatal(err)
	}
	return projection.PlanProposal
}

func TestReplanKeepsConfirmedSplitTopology(t *testing.T) {
	t.Parallel()
	plan := ownedDevelopmentPlan()
	plan.Batches[0].RequirementPoints = []string{"AC-001"}
	plan.Batches[1].RequirementPoints = []string{"AC-002"}
	plan.Batches[2].RequirementPoints = []string{"solution"}
	state := pointResponsibilityState()
	var err error
	state.Topology, err = state.adoptedPlanTopology(plan)
	if err != nil {
		t.Fatal(err)
	}
	state.RequirementRevisions = []ConfirmedRevision{{DecidedScope: []string{"route"}}}
	plan.Batches[1].Deliverable += "; report input diagnostics"
	if got, err := state.adoptedPlanTopology(plan); err != nil || got != state.Topology {
		t.Fatal("route replan did not reuse the confirmed split", err)
	}
	plan.Batches[1].Owner = "diagnostics"
	if _, err := state.adoptedPlanTopology(plan); err == nil || !strings.Contains(err.Error(), "必须保留已确认的拓扑和分片责任") {
		t.Fatal("route replan altered split ownership without topology authorization", err)
	}
	state.RequirementRevisions[0].DecidedScope = []string{"topology"}
	if got, err := state.adoptedPlanTopology(plan); err != nil || !slices.Contains(got.Slices, "diagnostics") {
		t.Fatal("authorized topology revision did not replace the slice owner", err)
	}
}

// proposePlan prepares a development plan for a requirement whose document
// holds the draft, and returns the action that proposed it.
func proposePlan(t *testing.T, draft, proposal *developmentplan.GranularityReview) (*fixtureEngine, string) {
	t.Helper()
	e, _ := developmentPreparationEngine(t, draft)
	if _, _, err := e.Drive(fixtureObservation{}); err != nil {
		t.Fatal(err)
	}
	action := pendingActionByStep(t, e, "development.plan")
	input, _ := e.LoadMustSucceed(t).State.WorkerInput(action, e.cfg.Definition)
	if _, err := e.Submit(executionStartedEvent(t, e, "prepare-spawn", action, "original-worker"), fixtureObservation{}); err != nil {
		t.Fatal(err)
	}
	result := Event{ID: "prepare-result", Kind: KindWorkerResult, Result: &WorkerResultPayload{ActionID: action, Provider: testProvider, Outcome: OutcomePass, PayloadDigest: "sha256:proposal", Validation: &ValidationResult{Binding: input.Validation.Binding, Status: OutcomePass, GranularityReview: proposal}}}
	if accepted, err := e.Submit(result, completedResultObservation(t, e, &result)); err != nil || accepted.Status != "ACCEPTED" {
		t.Fatal("proposal was not accepted", accepted, err)
	}
	return e, action
}

func routeDraftForTest() *developmentplan.GranularityReview {
	draft := plannedReviewEvidence(review.StartReadiness, "draft", "", "PASS", "draft", nil).GranularityReview
	draft.Batches[0].RequirementPoints = []string{"AC-001"}
	for i := range draft.Batches[0].Checks {
		check := &draft.Batches[0].Checks[i]
		check.Command, check.Goal = "", "Prepare "+check.Purpose+" invocation"
	}
	return draft
}

// The user decides the proposed plan as one item: development starts from the
// whole proposal or from the whole current plan, never from a mixture.
func TestPlanDecisionStartsFromOneWholePlan(t *testing.T) {
	t.Parallel()
	draft := routeDraftForTest()
	proposal := clonePlan(t, draft)
	proposal.Reason = "Validate input in the same unit"
	proposal.Batches[0].Deliverable = "Working public command with input validation"
	proposal.Batches[0].Risk = "Revised input validation risk"
	proposal.Batches[0].DoD = []developmentplan.DevelopmentCriterion{{ID: "outcome", Description: "Invalid input exits with status 2"}}
	for _, test := range []struct {
		name, choice string
		want         *developmentplan.GranularityReview
	}{{"adopted", "CONFIRM", proposal}, {"declined", "DISMISS", draft}} {
		t.Run(test.name, func(t *testing.T) {
			e, action := proposePlan(t, draft, clonePlan(t, proposal))
			before := e.LoadMustSucceed(t).State
			if offered := planProposalForTest(t, e); before.RouteConfirmed || offered == nil || len(offered.Differences) != 2 || len(offered.Descriptions) != 2 || !reflect.DeepEqual(offered.Current, draft) || !reflect.DeepEqual(offered.Proposal, proposal) {
				t.Fatal("the proposal was not offered beside the current plan", offered)
			}
			if _, err := decidePlan(t, e, "decide-plan", test.choice, ""); err != nil {
				t.Fatal(err)
			}
			state := e.LoadMustSucceed(t).State
			id, plan, _ := state.confirmedDevelopmentPlan()
			if !reflect.DeepEqual(plan, test.want) {
				t.Fatalf("development does not start from the chosen plan: %+v", plan)
			}
			if state.Topology == nil || !state.RouteConfirmed || !state.developmentPlanConfirmed() || state.AcceptedPlan.SourceAction != action || id != developmentplan.ContractDigest(plan) || planProposalForTest(t, e) != nil || state.SettledPlan != nil {
				t.Fatal("the decision did not release the plan", state.AcceptedPlan)
			}
		})
	}
}

// A choice whose plan cannot be used is refused with the reason, and the
// proposal stays open for another choice.
func TestPlanDecisionRefusesAPlanThatMissesTheRequirement(t *testing.T) {
	t.Parallel()
	draft := routeDraftForTest()
	draft.Batches[0].RequirementPoints = nil
	proposal := clonePlan(t, draft)
	proposal.Batches[0].RequirementPoints = []string{"AC-001"}
	e, _ := proposePlan(t, draft, proposal)
	before := e.LoadMustSucceed(t)
	if _, err := decidePlan(t, e, "decline-coverage", "DISMISS", ""); err == nil || !strings.Contains(err.Error(), "AC-001") {
		t.Fatal("a plan that omits an acceptance condition was accepted", err)
	}
	if after := e.LoadMustSucceed(t); after.Revision != before.Revision {
		t.Fatal("a refused decision changed the run")
	}
	if _, err := decidePlan(t, e, "adopt-coverage", "CONFIRM", ""); err != nil {
		t.Fatal(err)
	}
}

func TestReadinessAdvisoriesLeaveOnlyThePlanForDecision(t *testing.T) {
	e, _ := canonicalReviewEngine(t)
	product := issueReady(t, e)[0]
	submitVerifiedReviewResult(t, e, "product-pass", product, plannedReviewEvidence(review.ProductReview, product, "", "PASS", "Ready", nil))
	readiness := pendingActionByStep(t, e, "review.readiness")
	accepted := submitVerifiedReviewResult(t, e, "readiness-advisory", readiness, plannedReviewEvidence(review.StartReadiness, readiness, "", "PASS", "Ready", []review.Finding{
		{Severity: "P3", Category: "implementation-detail", Message: "Use the full name in an optional example"},
	}))
	state := e.LoadMustSucceed(t).State
	if accepted.Status != "ACCEPTED" {
		t.Fatalf("review rejected: %+v %s", accepted, state.RejectedResults[readiness].Reason)
	}
	proposal := planProposalForTest(t, e)
	if len(state.ReviewSeries.StartReadiness.Effective.AdvisoryFindingIDs) != 1 || proposal == nil {
		t.Fatal("review did not retain its advisory and offer its plan")
	}
	for request, ask := range state.PendingAsks {
		if !ask.Resolved && request != proposal.Request {
			t.Fatal("the P3 was added to the plan decision", ask)
		}
	}
	if _, err := decidePlan(t, e, "confirm-plan", "CONFIRM", ""); err != nil {
		t.Fatal(err)
	}
	state = e.LoadMustSucceed(t).State
	if state.Topology == nil || !state.RouteConfirmed || len(state.ReviewSeries.StartReadiness.Adjudications) != 0 {
		t.Fatal("the plan could not advance independently of the advisory", state.PendingAsks)
	}
}

// Ordinary findings and the proposed plan are one atomic user response. The
// review ledger keeps the finding; the plan follows the same response.
func TestReadinessFindingAndPlanShareOneDecision(t *testing.T) {
	e, dir := canonicalReviewEngine(t)
	product := issueReady(t, e)[0]
	submitVerifiedReviewResult(t, e, "product-clean", product, plannedReviewEvidence(review.ProductReview, product, "", "PASS", "Ready", nil))
	readiness := pendingActionByStep(t, e, "review.readiness")
	accepted := submitVerifiedReviewResult(t, e, "readiness-with-suggestion", readiness, plannedReviewEvidence(review.StartReadiness, readiness, "", "FAIL", "Ready", []review.Finding{{ID: "wording", Category: "acceptance-entry", Severity: "P1", Message: "Clarify the command example", ActualError: "The example omits its output", DeferralImpact: "Readers must infer the output", SuggestedChange: "Show the expected output"}}))
	if accepted.Status != "ACCEPTED" {
		t.Fatalf("review rejected: %+v %s", accepted, e.LoadMustSucceed(t).State.RejectedResults[readiness].Reason)
	}
	snap := e.LoadMustSucceed(t)
	proposal := planProposalForTest(t, e)
	if proposal == nil {
		t.Fatalf("missing the plan beside the finding: asks=%+v", snap.State.PendingAsks)
	}
	respond := func(id EventID, planChoice, findingChoice string) Event {
		var decisions []DecidePayload
		for request, ask := range snap.State.PendingAsks {
			if ask.Resolved || ask.Control != ControlReviewFindingDecision {
				continue
			}
			binding, ok := snap.State.ReviewFindingBinding(request)
			if !ok {
				t.Fatal("missing original binding")
			}
			binding.Decision = findingChoice
			if request == proposal.Request {
				binding.Decision = planChoice
			}
			decisions = append(decisions, DecidePayload{Request: RequestID(request), Token: freshnessToken(snap.Revision, RequestID(request)), Choice: AskOptionID(strings.ToLower(binding.Decision) + ":" + binding.FindingID), Review: &ReviewDecisionPayload{Correction: &binding}})
		}
		if len(decisions) != 2 {
			t.Fatal("the finding and the plan are not two items", decisions)
		}
		decisions[0].Additional = decisions[1:]
		return Event{ID: id, Kind: KindDecide, Decide: &decisions[0]}
	}
	beforeInvalid := stateBytesOf(t, dir)
	if _, err := e.Submit(respond("plan-without-draft", "DISMISS", "CONFIRM"), userConfirmation()); err == nil ||
		!strings.Contains(err.Error(), "没有开发计划草案") || !bytes.Equal(beforeInvalid, stateBytesOf(t, dir)) {
		t.Fatal("a response that leaves no plan was accepted or consumed a decision", err)
	}
	event := respond("combined-disposition", "CONFIRM", "DISMISS")
	if _, err := e.Submit(event, userConfirmation()); err != nil {
		t.Fatal(err)
	}
	after := e.LoadMustSucceed(t)
	if after.Revision != snap.Revision+1 || after.State.Topology == nil || !after.State.RouteConfirmed || planProposalForTest(t, e) != nil {
		t.Fatalf("one disposition did not release the plan: rev=%d/%d topo=%+v route=%v", after.Revision, snap.Revision, after.State.Topology, after.State.RouteConfirmed)
	}
	for request := range snap.State.PendingAsks {
		if ask := snap.State.PendingAsks[request]; !ask.Resolved && ask.Control == ControlReviewFindingDecision && after.State.Decisions[request].Revision != after.Revision {
			t.Fatal("group was not recorded atomically")
		}
	}
	before := digestOfCanonical(after.State)
	if _, err := e.Submit(event, userConfirmation()); err != nil {
		t.Fatal(err)
	}
	if digestOfCanonical(e.LoadMustSucceed(t).State) != before {
		t.Fatal("replayed disposition changed the plan")
	}
}

// A note written beside the plan decision may ask for another plan, so
// development waits until the note is answered.
func TestPlanDecisionWithANoteWaitsForItsAnswer(t *testing.T) {
	t.Parallel()
	draft := routeDraftForTest()
	proposal := clonePlan(t, draft)
	proposal.Batches[0].Deliverable = "Working public command with input validation"
	e, _ := proposePlan(t, draft, proposal)
	if _, err := decidePlan(t, e, "decide-with-note", "CONFIRM", "保留两步，先做共用规则"); err != nil {
		t.Fatal(err)
	}
	state := e.LoadMustSucceed(t).State
	projection, err := e.Project(fixtureObservation{})
	if err != nil {
		t.Fatal(err)
	}
	if state.RouteConfirmed || state.developmentPlanConfirmed() || projection.PlanProposal != nil {
		t.Fatal("development started, or the plan was offered again, before the note was answered")
	}
	if revision := projection.PlanRevision; revision == nil || !reflect.DeepEqual(revision.Adopted, proposal) || !reflect.DeepEqual(revision.Declined, draft) {
		t.Fatal("the revision that answers the note did not receive both plans", revision)
	}
	for _, ask := range state.PendingAsks {
		if !ask.Resolved && ask.Control == ControlReviewFindingDecision {
			t.Fatal("the decided plan was asked again", ask)
		}
	}
}
