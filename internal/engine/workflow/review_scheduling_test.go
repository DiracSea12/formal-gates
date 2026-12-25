package workflow

import (
	"fmt"
	"testing"
	"time"

	"formal-gates/internal/engine/definition"
	"formal-gates/internal/engine/review"
	testWorkflow "formal-gates/internal/engine/testkit/workflow"
)

func TestReviewIssuanceRespectsZeroCapacity(t *testing.T) {
	t.Parallel()
	engine, _ := canonicalReviewEngine(t)
	plan, _, err := engine.Plan(fixtureObservation{})
	if err != nil {
		t.Fatal(err)
	}
	issued, _, err := engine.IssueFromPlan(plan, Admission{Capacity: 0}, fixtureObservation{})
	if err != nil {
		t.Fatal(err)
	}
	state := engine.LoadMustSucceed(t).State
	if len(issued) != 0 || len(state.PendingActions()) != 0 || state.ReviewSeries.ProductReview.Issued != 0 {
		t.Fatalf("zero capacity signed work: issued=%+v, pending=%+v", issued, state.PendingActions())
	}
}

func TestReviewPlanWaitsForItsWorkerDependency(t *testing.T) {
	t.Parallel()
	cd, reg := agentStepsDefinition(t, func(name string) definition.AgentSpec {
		spec := definition.AgentSpec{Handler: "engine.test.reviewer", Reason: definition.ReasonSemanticJudgment, Timeout: time.Minute}
		if name == "product.review" {
			spec.Reason = definition.ReasonIndependentReview
			spec.ReviewSeries = definition.ReviewSeriesProductReview
		}
		return spec
	}, "prepare.document", "product.review")
	engine, _ := reviewEngineCapacity(t, cd, reg, 1)
	plan, _, err := engine.Plan(fixtureObservation{})
	if err != nil {
		t.Fatal(err)
	}
	if plan.Next.Kind != KindReady || len(plan.Next.Ready.Tasks) != 1 || plan.Next.Ready.Tasks[0].Step != "prepare.document" {
		t.Fatalf("review escaped dependency in plan: %+v", plan.Next)
	}
	issued, _, err := engine.IssueFromPlan(plan, Admission{Capacity: 1}, fixtureObservation{})
	if err != nil {
		t.Fatal(err)
	}
	if len(issued) != 1 || issued[0].Task != plan.Next.Ready.Tasks[0].Task || issued[0].Step != "prepare.document" {
		t.Fatalf("issuance changed the eligible set: %+v", issued)
	}
	state := engine.LoadMustSucceed(t).State
	if len(state.PendingActions()) != 1 || state.ReviewSeries.ProductReview.Issued != 0 {
		t.Fatalf("ineligible review persisted: %+v", state.PendingActions())
	}
}

func TestReviewRedoRemainsInPlanUntilAccepted(t *testing.T) {
	t.Parallel()
	cd, reg := singleCarrierFixture(t)
	engine, _ := reviewEngine(t, cd, reg)
	first := issueReady(t, engine)[0]
	submitVerifiedReviewResult(t, engine, "initial-pass", first, reviewEvidenceAt(review.ProductReview, first, "rev-1", "PASS", "initial review", nil))
	redoProductReview(t, engine, "requirement-change")
	state := engine.LoadMustSucceed(t).State
	fresh := pendingActionID(t, engine)
	original, _ := state.AttemptForAction(first)
	if !state.ReviewSeries.ProductReview.FreshOwed || state.PendingActions()[fresh].Task == original.Task {
		t.Fatalf("redo did not retain its new work identity: %+v", state.PendingActions())
	}
	plan, _, err := engine.Plan(fixtureObservation{})
	if err != nil {
		t.Fatal(err)
	}
	if plan.Next.Kind != KindWait {
		t.Fatalf("pending redo plan = %s, want WAIT", plan.Next.Kind)
	}
	submitVerifiedReviewResult(t, engine, "fresh-pass", fresh, reviewEvidenceAt(review.ProductReview, fresh, state.RequirementRevision(), "PASS", "new revision reviewed", nil))
	plan, _, err = engine.Plan(fixtureObservation{})
	if err != nil {
		t.Fatal(err)
	}
	if plan.Next.Kind != KindComplete {
		t.Fatalf("settled redo plan = %s, want COMPLETE", plan.Next.Kind)
	}
}

func TestReviewInvalidationOrderPreservesEvidenceAndNewWork(t *testing.T) {
	t.Parallel()
	for _, order := range [][]int{{0, 1}, {1, 0}, {0, 2, 1}} {
		t.Run(fmt.Sprint(order), func(t *testing.T) {
			cd, reg := singleCarrierFixture(t)
			engine, _ := reviewEngine(t, cd, reg)
			for i := 0; i < len(order); i++ {
				action := ""
				if i == 0 {
					action = issueReady(t, engine)[0]
				} else {
					redoProductReview(t, engine, fmt.Sprintf("revision-%d", i))
					action = pendingActionID(t, engine)
				}
				revision := engine.LoadMustSucceed(t).State.RequirementRevision()
				submitVerifiedReviewResult(t, engine, fmt.Sprintf("result-%d", i), action, reviewEvidenceAt(review.ProductReview, action, revision, "PASS", "review complete", nil))
			}
			candidates := engine.LoadMustSucceed(t).State.ReviewSeries.ProductReview.RawCandidates
			for _, i := range order {
				invalidateRoundOf(t, engine, fmt.Sprintf("invalidate-%d", i), candidates[i].DispatchID)
			}
			state := engine.LoadMustSucceed(t).State
			series := state.ReviewSeries.ProductReview
			if series.Completed() != 0 || series.Effective.Status != "PENDING" || series.Effective.ResultDigest != candidates[len(candidates)-1].ResultDigest || len(series.RawCandidates) != len(order) || len(series.Corrections) != len(order) {
				t.Fatalf("invalidation lost evidence or conclusion: %+v", series)
			}
			for _, candidate := range candidates {
				if !review.ResultExcluded(series, candidate.ResultDigest) {
					t.Fatalf("candidate remains effective: %+v", candidate)
				}
			}
			plan, _, err := engine.Plan(fixtureObservation{})
			if err != nil {
				t.Fatal(err)
			}
			if plan.Next.Kind == KindComplete {
				t.Fatal("invalidated review returned COMPLETE")
			}
			fresh := pendingActionID(t, engine)
			submitVerifiedReviewResult(t, engine, "replacement-pass", fresh, reviewEvidenceAt(review.ProductReview, fresh, state.RequirementRevision(), "PASS", "replacement review", nil))
			series = engine.LoadMustSucceed(t).State.ReviewSeries.ProductReview
			if series.Completed() != 1 || series.Effective.Status != "PASS" || len(series.RawCandidates) != len(order)+1 || len(series.Corrections) != len(order) {
				t.Fatalf("replacement did not preserve history: %+v", series)
			}
		})
	}
}

func TestReviewUsesEligibleSiblingCarrier(t *testing.T) {
	t.Parallel()
	cd, reg := productReviewDAGFixture(t,
		dagStep{name: "prepare.document", deps: []string{"prep.parse"}},
		dagStep{name: "review.a", deps: []string{"prepare.document"}},
		dagStep{name: "review.b", deps: []string{"prep.parse"}},
	)
	for i := range cd.Steps {
		if cd.Steps[i].Header.ID == "prepare.document" {
			payload := cd.Steps[i].Payload.(definition.CompiledAgentStep)
			payload.ReviewSeries = ""
			payload.Reason = definition.ReasonSemanticJudgment
			cd.Steps[i].Payload = payload
		}
	}
	engine, _ := reviewEngineCapacity(t, cd, reg, 2)
	plan, _, err := engine.Plan(fixtureObservation{})
	if err != nil {
		t.Fatal(err)
	}
	if plan.Next.Kind != KindReady || len(plan.Next.Ready.Tasks) != 2 || plan.Next.Ready.Tasks[0].Step != "prepare.document" || plan.Next.Ready.Tasks[1].Step != "review.b" {
		t.Fatalf("independent eligible carrier was suppressed: %+v", plan.Next)
	}
	issued, _, err := engine.IssueFromPlan(plan, Admission{Capacity: 2}, fixtureObservation{})
	if err != nil {
		t.Fatal(err)
	}
	if len(issued) != 2 || issued[0].Task != plan.Next.Ready.Tasks[0].Task || issued[1].Task != plan.Next.Ready.Tasks[1].Task {
		t.Fatalf("issued set differs from plan: %+v", issued)
	}
	state := engine.LoadMustSucceed(t).State
	if state.ReviewSeries.ProductReview.Issued != 1 || len(state.PendingActions()) != 2 {
		t.Fatalf("one series obligation was not preserved: %+v", state.PendingActions())
	}
}

func reviewDependencyDefinition(t *testing.T, steps ...dagStep) (*definition.CompiledDefinition, *definition.Registry) {
	t.Helper()
	reg := definition.NewRegistry()
	must := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatalf("fixture: %v", err)
		}
	}
	must(reg.RegisterHandler("engine.test.prep", definition.RunnerEngineLocal))
	must(reg.RegisterHandler("engine.test.reviewer", definition.RunnerAgentWorker))
	must(reg.RegisterCodec("codec.any.in"))
	must(reg.RegisterCodec("codec.any.out"))
	must(reg.RegisterPredicate(reviewResultPredicate))
	header := func(id string, deps ...string) definition.Header {
		ds := make([]definition.StepID, 0, len(deps))
		for _, d := range deps {
			ds = append(ds, definition.StepID(d))
		}
		return definition.Header{ID: definition.StepID(id), NodeID: "review", Dependencies: ds, DefinitionVersion: testWorkflow.Version}
	}
	io := definition.IO{InputCodec: "codec.any.in", OutputCodec: "codec.any.out"}
	reviewStep := func(name string, deps ...string) definition.Step {
		stepIO := io
		stepIO.Postconditions = []definition.PredicateRef{{ID: reviewResultPredicate}}
		spec := definition.AgentSpec{Handler: "engine.test.reviewer", Reason: definition.ReasonIndependentReview, ReviewSeries: definition.ReviewSeriesProductReview, Timeout: time.Minute}
		if name == "consume.review" {
			spec.ReviewSeries = ""
			spec.Reason = definition.ReasonSemanticJudgment
		}
		step, err := definition.NewAgentStep(header(name, deps...), stepIO, spec)
		must(err)
		return step
	}
	prep, err := definition.NewLocalStep(header("prep.parse"), io, definition.LocalSpec{Handler: "engine.test.prep"})
	must(err)
	definitionSteps := []definition.Step{prep}
	for _, step := range steps {
		definitionSteps = append(definitionSteps, reviewStep(step.name, step.deps...))
	}
	cd, err := definition.Compile(&definition.Definition{Version: testWorkflow.Version, EntryNode: "review", Steps: definitionSteps}, reg)
	must(err)
	return cd, reg
}

func TestSharedReviewObligationHoldsSiblingDependents(t *testing.T) {
	t.Parallel()
	cd, reg := reviewDependencyDefinition(t,
		dagStep{name: "review.a", deps: []string{"prep.parse"}},
		dagStep{name: "review.b", deps: []string{"prep.parse"}},
		dagStep{name: "consume.review", deps: []string{"review.b"}},
	)
	e, _ := reviewEngineCapacity(t, cd, reg, 0)
	plan, _, err := e.Plan(fixtureObservation{})
	if err != nil {
		t.Fatal(err)
	}
	issued, _, err := e.IssueFromPlan(plan, Admission{Capacity: 1}, fixtureObservation{})
	if err != nil {
		t.Fatal(err)
	}
	if len(issued) != 1 {
		t.Fatalf("bad initial frontier: %+v", issued)
	}
	id := issued[0].ActionID
	submitVerifiedReviewResult(t, e, "first-pass", id, reviewEvidenceAt(review.ProductReview, id, "rev-1", "PASS", "complete", nil))
	redoProductReview(t, e, "review-updated")
	plan, _, err = e.Plan(fixtureObservation{})
	if err != nil {
		t.Fatal(err)
	}
	t.Logf("plan=%+v required=%+v", plan.Next.Ready, e.LoadMustSucceed(t).State.decisionView(cd).RequiredTasks)
	issued, _, err = e.IssueFromPlan(plan, Admission{Capacity: 2}, fixtureObservation{})
	if err != nil {
		t.Fatal(err)
	}
	t.Logf("issued=%+v", issued)
	for _, task := range issued {
		if task.Step == "consume.review" {
			t.Fatal("downstream issued while its review series owes a fresh result")
		}
	}
}
