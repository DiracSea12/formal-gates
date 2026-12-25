package workflow

import (
	"slices"
	"testing"

	"formal-gates/internal/engine/definition"
	developmentplan "formal-gates/internal/engine/plan"
	"formal-gates/internal/engine/review"
)

// Carrying out review findings the user adopted in the window is not asked
// again whatever their severity, including a changed meaning, the redo the
// rules require for it and work that has not started; any further redo,
// discarded work or unadopted finding is. Opening the revision to carry them
// out decides nothing.
func TestAdoptedFindingRevisionNeedsNoFurtherConfirmation(t *testing.T) {
	t.Parallel()
	request := func(pkg RequirementDecisionPackage) Event {
		return Event{Kind: KindRequestControl, Request: &RequestPayload{Control: ControlRequestRequirementChange, Package: &pkg}}
	}
	open := Event{Kind: KindRequestControl, Request: &RequestPayload{Control: ControlRequestRequirementChange}}
	for _, severity := range []string{"P2", "P1"} {
		cd, reg := reviewStepsFixture(t, "product.review", "start.readiness")
		engine, _ := reviewEngine(t, cd, reg)
		product := issueReady(t, engine)[0]
		submitVerifiedReviewResult(t, engine, "result-product-1", product, reviewEvidence(review.ProductReview, "dispatch-product-1", "", "FAIL", "review concern", []review.Finding{
			{Severity: severity, Message: "wording is ambiguous"},
		}))
		raw := engine.LoadMustSucceed(t).State.ReviewSeries.ProductReview.RawCandidates[0]
		adopted := RequirementDecisionPackage{Source: RequirementSourceReviewFindingP2, Classification: RequirementClassificationPreserved, FindingDigests: []string{raw.Findings[0].Digest}}
		if severity == "P1" {
			adopted.Source, adopted.Classification, adopted.RedoProductReview = RequirementSourceReviewFindingP1, RequirementClassificationChanged, true
		}
		if !engine.LoadMustSucceed(t).State.UserControlRequired(request(adopted)) {
			t.Fatal("a revision bound to an unadopted finding skipped the user's decision", severity)
		}
		if !engine.LoadMustSucceed(t).State.UserControlRequired(open) {
			t.Fatal("an ordinary requirement change opened without the user's decision", severity)
		}
		if engine.LoadMustSucceed(t).State.ReviewRevisionDue(cd) {
			t.Fatal("an undecided finding already owed a revision", severity)
		}
		confirm := findingOption(t, engine, review.ProductReview, 0, "confirm")
		askAndDecide(t, engine, ControlReviewFindingDecision, "req-adopt", []AskOption{confirm}, confirm.ID, &ReviewDecisionPayload{Correction: &review.CorrectionInput{
			Action: review.ProductReview, DispatchID: raw.DispatchID, RequirementRevision: "rev-1",
			ResultDigest: raw.ResultDigest, FindingID: raw.Findings[0].ID,
			Decision: "CONFIRM", Reason: "adopt the suggested wording", ExpectedEffectiveRevision: 1,
		}})
		state := engine.LoadMustSucceed(t).State
		if !state.ReviewRevisionDue(cd) {
			t.Fatal("the adopted finding owed no revision", severity)
		}
		if state.UserControlRequired(request(adopted)) {
			t.Fatal("carrying out an adopted finding asked the user again", severity)
		}
		if state.UserControlRequired(open) {
			t.Fatal("opening the revision of an adopted finding asked the user again", severity)
		}
		changed, queued := adopted, adopted
		changed.Classification = RequirementClassificationChanged
		queued.WorkDecisions = []RequirementWorkDecision{{Disposition: RequirementWorkRedo}}
		queued.Children = []ChildRequirementDecision{{WorkDecisions: queued.WorkDecisions, RouteDisposition: RequirementWorkRedo}}
		for name, pkg := range map[string]RequirementDecisionPackage{"changed meaning": changed, "work not started": queued} {
			if state.UserControlRequired(request(pkg)) {
				t.Fatalf("%s carrying out an adopted finding with %s asked the user again", severity, name)
			}
		}
		redo, work, child, user := adopted, adopted, adopted, adopted
		redo.RedoRoute = true
		work.WorkDecisions = []RequirementWorkDecision{{Work: RequirementWork{IssuedRevision: 1}, Disposition: RequirementWorkRedo}}
		child.Children = []ChildRequirementDecision{{WorkDecisions: work.WorkDecisions}}
		user.Source, user.FindingDigests = RequirementSourceUserInitiated, nil
		for name, pkg := range map[string]RequirementDecisionPackage{"further redo": redo, "discarded work": work, "discarded child work": child, "user initiated": user} {
			if !state.UserControlRequired(request(pkg)) {
				t.Fatalf("%s %s skipped the user's decision", severity, name)
			}
		}
	}
}

// Work is redone exactly when a point it is responsible for changes its
// meaning. Development owes its points whatever its progress; an accepted case
// design or gate conclusion stays with the version it examined.
func TestDerivedRequirementWorkFollowsChangedPoints(t *testing.T) {
	t.Parallel()
	cd := compiledCanonicalWorkflow(t)
	plan := &developmentplan.GranularityReview{Batches: []developmentplan.DevelopmentBatch{{ID: "one", RequirementPoints: []string{"AC-1"}}, {ID: "two", RequirementPoints: []string{"AC-2"}}}}
	s := &State{
		Results: map[string]WorkerResult{"readiness": {WorkerResultPayload: WorkerResultPayload{ActionID: "readiness", Outcome: OutcomePass, Review: &ReviewResultEvidence{Action: review.StartReadiness, GranularityReview: plan}}}},
	}
	s.acceptDevelopmentPlan(plan, "readiness")
	one := RequirementWork{ActionID: "one", Task: pipelineTask(cd, definition.HandlerDevelopmentBatch, planTaskScope(plan, "one"))}
	two := RequirementWork{ActionID: "two", Task: pipelineTask(cd, definition.HandlerDevelopmentBatch, planTaskScope(plan, "two"))}
	issued := func(id, handler string) RequirementWork {
		return RequirementWork{ActionID: id, Task: pipelineTask(cd, handler, id), IssuedRevision: 1}
	}
	s.Validation = &Validation{Waves: []ValidationWave{{ID: "batches", SourceTasks: []TaskKey{one.Task, two.Task}, Targets: map[string]*ValidationTarget{}}}}
	s.DispatchBindings = map[string]WorkBinding{}
	for _, batch := range []string{"one", "two"} {
		gate := issued("gate-"+batch, definition.HandlerGate)
		s.Validation.Waves[0].Targets[gate.Task.String()] = &ValidationTarget{Task: gate.Task, Kind: validationTargetGate, BatchID: batch}
		s.DispatchBindings[gate.ActionID] = WorkBinding{Task: gate.Task, WaveID: "batches", BatchID: batch}
	}
	for _, id := range []string{"accepted-design", "accepted-gate", "design-checkpoint"} {
		s.Results[id] = WorkerResult{WorkerResultPayload: WorkerResultPayload{ActionID: id, Outcome: OutcomePass, Validation: &ValidationResult{Status: OutcomePass, Checkpoint: id == "design-checkpoint"}}}
	}
	queued := issued("queued-design", definition.HandlerQADesign)
	queued.IssuedRevision = 0
	const none, first, second = "", "AC-1", "AC-2"
	for _, row := range []struct {
		work RequirementWork
		redo []string
	}{
		{one, []string{first}},
		{two, []string{second}},
		{issued("gate-one", definition.HandlerGate), []string{first}},
		{issued("gate-two", definition.HandlerGate), []string{second}},
		{issued("design", definition.HandlerQADesign), []string{first, second, "AC-added"}},
		{issued("design-checkpoint", definition.HandlerQADesign), []string{first, second, "AC-added"}},
		{issued("review", definition.HandlerQAReview), []string{first, second, "AC-added"}},
		{issued("execution", definition.HandlerQAExecution), []string{first, second, "AC-added"}},
		{issued("final-gate", definition.HandlerGate), []string{first, second, "AC-added"}},
		{issued("accepted-design", definition.HandlerQADesign), nil},
		{issued("accepted-gate", definition.HandlerGate), nil},
		{queued, nil},
		{issued("repair", definition.HandlerRepair), nil},
		{issued("observation", definition.HandlerValidationObservation), nil},
	} {
		for _, point := range []string{none, first, second, "AC-added"} {
			var changed []string
			if point != none {
				changed = []string{point}
			}
			want := RequirementWorkCarry
			if slices.Contains(row.redo, point) {
				want = RequirementWorkRedo
			}
			if got := s.DerivedRequirementWork([]RequirementWork{row.work}, changed, cd)[0].Disposition; got != want {
				t.Errorf("%s with changed point %q was derived as %s", row.work.ActionID, point, got)
			}
		}
	}
}

// Carried work advancing in parallel keeps the user's continuation decision;
// the work it redoes and the selected node's work must still be current.
func TestContinuationDecisionSurvivesCarriedWorkProgress(t *testing.T) {
	t.Parallel()
	engine, s, pending := unfinishedDevelopmentState(t, "engine.development.batch.v6")
	target := BusinessNode{Kind: "development"}
	var preview []RequirementWorkDecision
	for _, work := range s.RequirementWork(engine.cfg.Definition) {
		preview = append(preview, RequirementWorkDecision{Work: work, Disposition: RequirementWorkRedo})
	}
	carried := RequirementWorkDecision{Work: RequirementWork{ActionID: "finished-qa", Task: pending.Task}, Disposition: RequirementWorkCarry}
	if err := engine.validateContinuationWork(s, target, append(preview, carried)); err != nil {
		t.Fatal("carried work that advanced expired the decision", err)
	}
	if err := engine.validateContinuationWork(s, target, preview[:len(preview)-1]); err == nil {
		t.Fatal("work of the selected node appeared without a new decision")
	}
	stale := append([]RequirementWorkDecision{}, preview...)
	stale[0].Work.IssuedRevision++
	if err := engine.validateContinuationWork(s, target, stale); err == nil {
		t.Fatal("redo of changed work was accepted")
	}

	before := NodeContinuationPreview{To: target, StateRevision: 15, ParentRevision: 3, ParentRunID: "master", Work: append(preview, carried)}
	current := before
	current.StateRevision++
	current.ParentRevision++
	current.Work = engine.continuationWork(s, target)
	if err := before.ValidateEffect(current); err != nil {
		t.Fatal("independent revisions or carried work changed the decision", err)
	}
	changedWork := current
	changedWork.Work = stale
	if err := before.ValidateEffect(changedWork); err == nil {
		t.Fatal("a changed redo binding reused the original choice")
	}
	current.ParentClaims = []string{"signed-child-merge"}
	if err := before.ValidateEffect(current); err == nil {
		t.Fatal("a new parent integration claim reused the original choice")
	}
}
