package workflow

import (
	"bytes"
	"encoding/json"
	"reflect"
	"slices"
	"strings"
	"testing"

	"formal-gates/internal/engine/definition"
	developmentplan "formal-gates/internal/engine/plan"
	"formal-gates/internal/engine/qa"
	"formal-gates/internal/engine/review"
)

func ownedDevelopmentPlan() *developmentplan.GranularityReview {
	plan := plannedReviewEvidence(review.StartReadiness, "ready", "", "PASS", "complete", nil).GranularityReview
	first := plan.Batches[0]
	plan.Batches = nil
	for _, owner := range []string{"core", "tooling", developmentplan.MasterMergeOwner} {
		batch := first
		batch.ID, batch.Owner = owner, owner
		batch.Subtasks = []developmentplan.DevelopmentSubtask{{ID: owner, Description: "Deliver the confirmed responsibility of " + owner}}
		batch.Checks = []developmentplan.DevelopmentCheck{{ID: "build", Purpose: developmentplan.CheckFullBuild, Command: "build " + owner}, {ID: "test", Purpose: developmentplan.CheckFullTests, Command: "test " + owner}}
		plan.Batches = append(plan.Batches, batch)
	}
	return plan
}

func TestSliceOnlyMergeRetainsCompleteChecksAcrossRepairAndRecovery(t *testing.T) {
	t.Parallel()
	plan := ownedDevelopmentPlan()
	plan.Batches[2].Owner = "consumer"
	plan.Batches[2].DependsOn = []string{plan.Batches[0].ID, plan.Batches[1].ID}
	// Identical complete-project calls share an execution; distinct calls remain.
	plan.Batches[1].Checks = append(plan.Batches[1].Checks, plan.Batches[0].Checks[0])
	state := State{RouteConfirmed: true, Topology: &TopologyBinding{Decision: developmentplan.TopologySplit, Slices: []string{"core", "tooling", "consumer"}}, Results: map[string]WorkerResult{"ready": {WorkerResultPayload: WorkerResultPayload{Review: &ReviewResultEvidence{GranularityReview: plan}}}}}
	state.acceptDevelopmentPlan(plan, "ready")
	deliverSlices(t, &state, plan, "core", "tooling", "consumer")
	wave := ValidationWave{ID: "final", Candidate: qa.ValidationCandidate{Identity: mergeSlices(t, &state, "start", "core", "tooling", "consumer")}}
	state.Validation = &Validation{Waves: []ValidationWave{wave}}
	var original []developmentplan.DevelopmentCheck
	for range 2 {
		checks := state.projectChecks(&wave)
		if len(checks) != 6 {
			t.Fatalf("slice-only mainline lost complete project calls: %+v", checks)
		}
		for i, batch := range plan.Batches {
			for j, check := range batch.Checks[:2] {
				actual := checks[2*i+j]
				if actual.Purpose != check.Purpose || actual.Command != check.Command || !strings.HasPrefix(actual.ID, "project:") {
					t.Fatalf("integrated call differs from confirmed contract: %+v / %+v", actual, check)
				}
			}
		}
		if original != nil && !reflect.DeepEqual(original, checks) {
			t.Fatal("recovery changed original call identities")
		}
		original = checks
		repair := WorkerResult{WorkerResultPayload: WorkerResultPayload{Validation: &ValidationResult{Binding: WorkBinding{WaveID: "final", Task: TaskKey{Step: definition.DevelopmentRepairStep}}}}}
		if actual := state.editChecks(repair); !reflect.DeepEqual(actual, checks) {
			t.Fatal("mainline development repair lost complete checks", actual)
		}
		body, err := json.Marshal(state)
		if err != nil {
			t.Fatal(err)
		}
		if err := json.Unmarshal(body, &state); err != nil {
			t.Fatal(err)
		}
	}
}

// deliveredWave records a developer's delivery of every batch and returns the
// wave whose candidate holds them.
func deliveredWave(t *testing.T, s *State, plan *developmentplan.GranularityReview) ValidationWave {
	t.Helper()
	wave := ValidationWave{ID: "final"}
	for _, batch := range plan.Batches {
		task := s.currentPlanTask(compiledCanonicalWorkflow(t), plan, batch.ID)
		binding := WorkBinding{Task: task, BatchID: batch.ID, PlanRequest: s.AcceptedPlan.Current}
		s.Results["deliver-"+batch.ID] = WorkerResult{WorkerResultPayload: WorkerResultPayload{ActionID: "deliver-" + batch.ID, Outcome: OutcomePass, Validation: &ValidationResult{Binding: binding, Status: "PASS", Development: &DevelopmentEvidence{}}}}
		wave.SourceTasks = append(wave.SourceTasks, task)
	}
	return wave
}

// deliverSlices accepts the receipt of every listed slice with its batch's checks.
func deliverSlices(t *testing.T, s *State, plan *developmentplan.GranularityReview, owners ...string) {
	t.Helper()
	s.SliceChildren, s.SliceReceipts = map[string]string{}, map[string]SliceReceipt{}
	for _, batch := range plan.Batches {
		if !slices.Contains(owners, batch.Owner) {
			continue
		}
		child := "child-" + batch.Owner
		s.SliceChildren[batch.Owner] = child
		receipt, err := freezeReceipt(SliceTerminalReceipt{Status: PhaseSliceReady, MasterRunID: s.RunID, SliceID: batch.Owner, ChildRunID: child, RequirementRevision: s.RequirementRevision(), Topology: copyTopology(*s.Topology), DevelopmentChecks: map[string][]developmentplan.DevelopmentCheck{batch.ID: batch.Checks}})
		if err != nil {
			t.Fatal(err)
		}
		s.SliceReceipts[child] = *receipt
	}
}

// mergeSlices accepts merges of the deliveries in force, one after another onto
// the base, and returns the merged content.
func mergeSlices(t *testing.T, s *State, base string, owners ...string) string {
	t.Helper()
	for _, owner := range owners {
		receipt := s.SliceReceipts[s.SliceChildren[owner]]
		integration := IntegrationParameters{SliceID: owner, ChildRunID: receipt.Receipt.ChildRunID, ChildReceiptDigest: receipt.Digest, TopologyDigest: digestOfCanonical(s.Topology), MapDigest: s.integrationMapDigest()}
		merged := base + "+" + owner
		addCandidate(t, s, uint64(len(s.HostActionReceipts)+1), CandidateParameters{Stage: candidateStageMergeFinish, Base: base, Integration: &integration}, CandidateEvidence{Identity: merged, Digest: merged + "-tree"})
		base = merged
	}
	return base
}

// planGoals leaves the batches of the slices without calls, as planned before
// their delivery.
func planGoals(plan *developmentplan.GranularityReview, owners ...string) {
	for _, batch := range plan.Batches {
		for i := range batch.Checks {
			if check := &batch.Checks[i]; slices.Contains(owners, batch.Owner) {
				check.Goal, check.Command = "Complete "+check.Purpose+" for "+batch.Owner, ""
			}
		}
	}
}

func TestMergedChecksUseSliceBoundCalls(t *testing.T) {
	t.Parallel()
	s, _, _ := developmentCheckState(t)
	plan := ownedDevelopmentPlan()
	plan.Batches = plan.Batches[:2]
	result := s.Results["readiness"]
	result.Review.GranularityReview = plan
	s.Results["readiness"] = result
	s.Topology = &TopologyBinding{Decision: developmentplan.TopologySplit, Slices: []string{"core", "tooling"}}
	deliverSlices(t, s, plan, "core", "tooling")
	planGoals(plan, "core", "tooling")
	s.acceptDevelopmentPlan(s.Results["readiness"].Review.GranularityReview, "readiness")
	wave := &ValidationWave{Candidate: qa.ValidationCandidate{Identity: mergeSlices(t, s, "start", "core", "tooling")}}
	for range 2 {
		checks := s.projectChecks(wave)
		if len(checks) != 4 {
			t.Fatal("merged check goals were collapsed before their child calls were resolved", checks)
		}
		for i, want := range []string{"build core", "test core", "build tooling", "test tooling"} {
			if checks[i].Command != want {
				t.Fatal("merged check lost the original child-bound command", checks[i])
			}
		}
		data, err := json.Marshal(s)
		if err != nil {
			t.Fatal(err)
		}
		var recovered State
		if err := json.Unmarshal(data, &recovered); err != nil {
			t.Fatal(err)
		}
		s = &recovered
	}
	prior := s.SliceReceipts["child-core"]
	redelivered := prior.Receipt
	redelivered.DevelopmentChecks = map[string][]developmentplan.DevelopmentCheck{"core": {{ID: "build", Purpose: developmentplan.CheckFullBuild, Command: "rebuild core"}}}
	receipt, err := freezeReceipt(redelivered)
	if err != nil {
		t.Fatal(err)
	}
	s.SliceReceiptHistory = append(s.SliceReceiptHistory, prior)
	s.SliceReceipts["child-core"] = *receipt
	again := &ValidationWave{Candidate: qa.ValidationCandidate{Identity: mergeSlices(t, s, wave.Candidate.Identity, "core")}}
	for _, sample := range []struct {
		wave *ValidationWave
		want []string
	}{
		{wave, []string{"build core", "test core", "build tooling", "test tooling"}},
		{again, []string{"rebuild core", "build tooling", "test tooling"}},
	} {
		var commands []string
		for _, check := range s.projectChecks(sample.wave) {
			commands = append(commands, check.Command)
		}
		if !slices.Equal(commands, sample.want) {
			t.Fatalf("content %s runs %q, want the calls of the deliveries it holds %q", sample.wave.Candidate.Identity, commands, sample.want)
		}
	}
}

// repairRerun lists the complete project calls that a repair of the wave runs
// again.
func repairRerun(t *testing.T, s *State, wave ValidationWave) []string {
	t.Helper()
	s.Validation.Waves = append(s.Validation.Waves, wave)
	defer func() { s.Validation.Waves = s.Validation.Waves[:len(s.Validation.Waves)-1] }()
	repair := WorkerResult{WorkerResultPayload: WorkerResultPayload{Validation: &ValidationResult{Binding: WorkBinding{WaveID: wave.ID, Task: TaskKey{Step: definition.DevelopmentRepairStep}}}}}
	var commands []string
	for _, check := range s.editChecks(repair) {
		commands = append(commands, check.Command)
	}
	return commands
}

// A repair verifies what its wave examined, with the calls those deliveries
// used. Batches planned, delivered or reopened after that wave do not change it.
func TestRepairRerunsTheCompleteChecksOfItsWave(t *testing.T) {
	t.Parallel()
	for name, planned := range map[string]developmentplan.DevelopmentCheck{
		"goal":    {ID: "build", Purpose: developmentplan.CheckFullBuild, Goal: "Build the consumer"},
		"command": {ID: "build", Purpose: developmentplan.CheckFullBuild, Command: "build consumer"},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			s, _, first := developmentCheckState(t, func(plan *developmentplan.GranularityReview) {
				plan.Batches[0].Checks = []developmentplan.DevelopmentCheck{{ID: "build", Purpose: developmentplan.CheckFullBuild, Goal: "Build the producer"}}
				plan.Batches[1].Checks = []developmentplan.DevelopmentCheck{planned}
			})
			s.Results["edit-action"].Validation.Development.Commands = []string{"build producer"}
			_, plan, _ := s.confirmedDevelopmentPlan()
			second := s.currentPlanTask(compiledCanonicalWorkflow(t), plan, "consumer")
			producer := ValidationWave{ID: "producer", CheckpointTasks: []TaskKey{first}, SourceTasks: []TaskKey{first}}
			final := ValidationWave{ID: "final", SourceTasks: []TaskKey{first, second}}
			expect := func(wave ValidationWave, want ...string) {
				t.Helper()
				if got := repairRerun(t, s, wave); !slices.Equal(got, want) {
					t.Fatalf("a repair of wave %s reruns %q, want %q", wave.ID, got, want)
				}
			}
			expect(producer, "build producer")
			approved := slices.ContainsFunc(s.approvedDevelopmentChecks(), func(check developmentplan.DevelopmentCheck) bool { return check.Command == "build consumer" })
			if approved != (planned.Command != "") {
				t.Fatalf("the undelivered batch's written command approved = %v", approved)
			}

			delivered := s.Results["edit-action"]
			delivered.ActionID = "consumer-edit"
			validation, evidence := *delivered.Validation, *delivered.Validation.Development
			validation.Binding.Task, validation.Binding.BatchID = second, "consumer"
			evidence.Commands = nil
			if planned.Command == "" {
				evidence.Commands = []string{"build consumer"}
			}
			validation.Development, delivered.Validation = &evidence, &validation
			s.Results[delivered.ActionID], s.DispatchBindings[delivered.ActionID] = delivered, validation.Binding
			expect(producer, "build producer")
			expect(ValidationWave{ID: "consumer", CheckpointTasks: []TaskKey{second}, SourceTasks: []TaskKey{second}}, "build consumer")
			expect(final, "build producer", "build consumer")

			redo := RequirementWork{ActionID: "edit-action", Task: first, RequirementRevision: "req"}
			s.RequirementRevisions = append(s.RequirementRevisions, ConfirmedRevision{Revision: "revised", StateRevision: 1, WorkDecisions: []RequirementWorkDecision{{Work: redo, Disposition: RequirementWorkRedo}}})
			if s.editResultCurrent(s.Results["edit-action"]) {
				t.Fatal("the fixture did not reopen the producer")
			}
			expect(producer, "build producer")
			expect(final, "build producer", "build consumer")
		})
	}
}

// An intermediate merge covers the slices it integrates. The final merge covers
// every slice and the main line's own calls, which need no developer once written.
func TestMergeRepairRerunsTheCompleteChecksOfItsWave(t *testing.T) {
	t.Parallel()
	s, _, _ := developmentCheckState(t)
	plan := ownedDevelopmentPlan()
	s.Topology = &TopologyBinding{Decision: developmentplan.TopologySplit, Slices: []string{"core", "tooling"}}
	deliverSlices(t, s, plan, "core", "tooling")
	planGoals(plan, "core", "tooling")
	s.acceptDevelopmentPlan(plan, "readiness")
	first := qa.ValidationCandidate{Identity: mergeSlices(t, s, "start", "core")}
	second := qa.ValidationCandidate{Identity: mergeSlices(t, s, first.Identity, "tooling")}
	for _, sample := range []struct {
		wave ValidationWave
		want []string
	}{
		{ValidationWave{ID: "first-merge", IntegratedSlices: []string{"core"}, Candidate: first}, []string{"build core", "test core"}},
		{ValidationWave{ID: "second-merge", IntegratedSlices: []string{"core", "tooling"}, Candidate: second}, []string{"build core", "test core", "build tooling", "test tooling"}},
		{ValidationWave{ID: "final", Candidate: second}, []string{"build core", "test core", "build tooling", "test tooling", "build " + developmentplan.MasterMergeOwner, "test " + developmentplan.MasterMergeOwner}},
	} {
		if got := repairRerun(t, s, sample.wave); !slices.Equal(got, sample.want) {
			t.Fatalf("a repair of %s reruns %q, want %q", sample.wave.ID, got, sample.want)
		}
	}
}

func TestSplitPlansPreserveExplicitOwnersAndCompleteChecks(t *testing.T) {
	t.Parallel()
	plan := ownedDevelopmentPlan()
	state := State{RouteConfirmed: true, Topology: &TopologyBinding{Decision: developmentplan.TopologySplit, Slices: []string{"core", "tooling"}}, Results: map[string]WorkerResult{"accepted": {WorkerResultPayload: WorkerResultPayload{Review: &ReviewResultEvidence{GranularityReview: plan}}}, "unconfirmed": {WorkerResultPayload: WorkerResultPayload{Review: &ReviewResultEvidence{GranularityReview: ownedDevelopmentPlan()}}}}}
	state.acceptDevelopmentPlan(plan, "accepted")
	state.Results["unconfirmed"].Review.GranularityReview.Batches[0].Checks[1].Command = "unconfirmed command"
	if err := state.validateSplitPlan(plan); err != nil {
		t.Fatal(err)
	}
	projection, err := state.SliceDevelopmentPlan("core")
	if err != nil || len(projection.Batches) != 1 || !reflect.DeepEqual(projection.Batches[0], plan.Batches[0]) {
		t.Fatal("slice projection did not preserve the confirmed creator's exact contract", projection, err)
	}
	checks := state.projectChecks(&ValidationWave{})
	if len(checks) != 2 || checks[0].Command != plan.Batches[2].Checks[0].Command {
		t.Fatal("slices without a delivery contributed complete checks")
	}
	state.RouteConfirmed, state.Topology = true, &TopologyBinding{Decision: "no-split"}
	wave := deliveredWave(t, &state, plan)
	if len(state.projectChecks(&wave)) != 6 {
		t.Fatal("unsplit project lost approved commands because a proposal carried owners")
	}
}

func splitPlanRequirements(t *testing.T, change func(*developmentplan.GranularityReview)) error {
	t.Helper()
	plan := ownedDevelopmentPlan()
	state := State{Validation: &Validation{}, Topology: &TopologyBinding{Decision: developmentplan.TopologySplit, Slices: []string{"core", "tooling"}}}
	change(plan)
	if err := state.validateSplitPlan(plan); err != nil {
		return err
	}
	_, err := state.adoptedPlanTopology(plan)
	return err
}

func TestSplitPlansRejectIncompleteOwnerContracts(t *testing.T) {
	t.Parallel()
	for _, input := range []struct {
		name   string
		change func(*developmentplan.GranularityReview)
	}{
		{"missing-owner", func(p *developmentplan.GranularityReview) { p.Batches[0].Owner = "" }},
		{"unknown-owner", func(p *developmentplan.GranularityReview) { p.Batches[0].Owner = "other" }},
		{"missing-slice-regression-invocation", func(p *developmentplan.GranularityReview) {
			p.Batches[0].Checks[1].Purpose, p.Batches[0].Checks[1].Command = "", ""
		}},
		{"missing-slice-build", func(p *developmentplan.GranularityReview) { p.Batches[0].Checks[0].Purpose = "" }},
		{"missing-master-regression-invocation", func(p *developmentplan.GranularityReview) {
			p.Batches[2].Checks[1].Purpose, p.Batches[2].Checks[1].Command = "", ""
		}},
		{"missing-master-build", func(p *developmentplan.GranularityReview) { p.Batches[2].Checks[0].Purpose = "" }},
		{"insufficient-checkpoint-groups", func(p *developmentplan.GranularityReview) {
			p.VerificationTier, p.CheckpointReason = "CHECKPOINT", "independent deliveries"
			p.CheckpointGroups = [][]string{{"core", "tooling", developmentplan.MasterMergeOwner}}
		}},
		{"omitted-checkpoint-batch", func(p *developmentplan.GranularityReview) {
			p.VerificationTier, p.CheckpointReason = "CHECKPOINT", "independent deliveries"
			p.CheckpointGroups = [][]string{{"core"}, {"tooling"}}
		}},
		{"repeated-checkpoint-batch", func(p *developmentplan.GranularityReview) {
			p.VerificationTier, p.CheckpointReason = "CHECKPOINT", "independent deliveries"
			p.CheckpointGroups = [][]string{{"core", "tooling"}, {"core", developmentplan.MasterMergeOwner}}
		}},
	} {
		t.Run(input.name, func(t *testing.T) {
			if splitPlanRequirements(t, input.change) == nil {
				t.Fatal("incomplete owner contract accepted for split confirmation")
			}
		})
	}
	if err := splitPlanRequirements(t, func(*developmentplan.GranularityReview) {}); err != nil {
		t.Fatal("complete owner contract rejected for split confirmation", err)
	}
	plan := ownedDevelopmentPlan()
	for i := range plan.Batches {
		plan.Batches[i].Checks[1].Purpose = ""
	}
	state := State{Topology: &TopologyBinding{Decision: developmentplan.TopologySplit, Slices: []string{"core", "tooling"}}}
	if err := state.validateSplitPlan(plan); err != nil {
		t.Fatal("targeted regression required unrelated full-suite authorization", err)
	}
	for _, owner := range []string{"core", "tooling"} {
		projected, err := state.sliceDevelopmentPlan(plan, owner)
		if err != nil || len(projected.Batches) != 1 {
			t.Fatal("targeted split contract lost original owner", owner, err)
		}
		if got := projected.Batches[0].Checks; len(got) != 2 || got[0].Purpose != developmentplan.CheckFullBuild || got[0].Command != "build "+owner || got[1].Purpose != "" || got[1].Command != "test "+owner {
			t.Fatal("split projection altered original build/regression calls", got)
		}
	}
	master := developmentplan.MasterDevelopmentPlan(plan)
	if len(master.Batches) != 1 || !reflect.DeepEqual(master.Batches[0].Checks, plan.Batches[2].Checks) {
		t.Fatal("master lost its own complete build and targeted regression contract", master)
	}

}

func TestProjectChecksReuseExactApprovedPurposes(t *testing.T) {
	t.Parallel()
	p := plannedReviewEvidence(review.StartReadiness, "ready", "", "PASS", "complete", nil).GranularityReview
	first := p.Batches[0]
	second := first
	second.ID = "second"
	second.Checks = append([]developmentplan.DevelopmentCheck(nil), first.Checks...)
	second.Checks = append(second.Checks, developmentplan.DevelopmentCheck{ID: "distinct", Purpose: developmentplan.CheckFullTests, Command: "printf 'distinct tests'"}, developmentplan.DevelopmentCheck{ID: "distinct-purpose", Purpose: developmentplan.CheckFullTests, Command: first.Checks[0].Command})
	p.Batches = []developmentplan.DevelopmentBatch{first, second}
	s := State{Results: map[string]WorkerResult{"ready": {WorkerResultPayload: WorkerResultPayload{Review: &ReviewResultEvidence{GranularityReview: p}}}}}
	s.acceptDevelopmentPlan(s.Results["ready"].Review.GranularityReview, "ready")
	wave := deliveredWave(t, &s, p)
	s.Validation = &Validation{Waves: []ValidationWave{wave}}
	checks := s.projectChecks(&wave)
	if len(checks) != 4 || checks[0].Command != first.Checks[0].Command || checks[1].Command != first.Checks[1].Command || checks[2].Command != "printf 'distinct tests'" || checks[3].Purpose != developmentplan.CheckFullTests || checks[3].Command != first.Checks[0].Command {
		t.Fatalf("approved purpose/order changed: %+v", checks)
	}
	r := WorkerResult{WorkerResultPayload: WorkerResultPayload{Validation: &ValidationResult{Binding: WorkBinding{WaveID: wave.ID, Task: TaskKey{Step: "development.repair"}}, GranularityReview: &developmentplan.GranularityReview{Batches: []developmentplan.DevelopmentBatch{first}}}}}
	combined := s.editChecks(r)
	if len(combined) != 4 || combined[0] != first.Checks[0] || combined[1] != first.Checks[1] {
		t.Fatalf("batch responsibility was changed or repeated: %+v", combined)
	}
}

func TestSplitMasterHasNoChildCheckpointTasks(t *testing.T) {
	t.Parallel()
	p := plannedReviewEvidence(review.StartReadiness, "ready", "", "PASS", "complete", nil).GranularityReview
	p.Batches[0].Owner = "first"
	first := p.Batches[0]
	second := first
	second.ID, second.Owner, second.Artifacts = "second", "second", []string{"second.go"}
	second.Subtasks = []developmentplan.DevelopmentSubtask{{ID: "second-body", Description: "Implement the second function contract"}}
	second.DoD = []developmentplan.DevelopmentCriterion{{ID: "second-outcome", Description: "Second function matches its contract"}}
	p.Batches = []developmentplan.DevelopmentBatch{first, second}
	p.VerificationTier = "CHECKPOINT"
	p.CheckpointGroups = [][]string{{first.ID}, {second.ID}}
	p.CheckpointReason = "independent functions have separate acceptance boundaries"
	if err := developmentplan.ValidateGranularity(p); err != nil {
		t.Fatal(err)
	}
	s := State{RouteConfirmed: true, Topology: &TopologyBinding{Decision: developmentplan.TopologySplit, SplitCount: 2, Slices: []string{"first", "second"}}, Results: map[string]WorkerResult{"ready": {WorkerResultPayload: WorkerResultPayload{Review: &ReviewResultEvidence{GranularityReview: p}}}}, Validation: &Validation{Waves: []ValidationWave{{ID: "merge", Status: "COMPLETE", Scope: qa.ScopeFull, Candidate: qa.ValidationCandidate{Identity: "integrated", Digest: "tree"}}}}}
	s.acceptDevelopmentPlan(s.Results["ready"].Review.GranularityReview, "ready")
	deliverSlices(t, &s, p, "first", "second")
	merged := ValidationWave{Candidate: qa.ValidationCandidate{Identity: mergeSlices(t, &s, "start", "first", "second")}}
	if len(s.projectChecks(&merged)) != 2 || len(s.planTasks(compiledCanonicalWorkflow(t))) != 0 {
		t.Fatal("master lost full project commands or took child development tasks")
	}
	tasks, checkpoint := s.planCheckpoint(compiledCanonicalWorkflow(t), p)
	if checkpoint || len(tasks) != 0 {
		t.Fatalf("master received child checkpoint tasks: %v %v", tasks, checkpoint)
	}
	w := &s.Validation.Waves[0]
	w.CheckpointTasks = tasks
	w.Counted = s.validationWaveCountable(w)
	if !w.Counted || s.completedValidationWaves() != 1 {
		t.Fatal("first integrated validation wave was omitted from repair authorization accounting")
	}
}

func TestSliceCheckpointTierFollowsItsFilteredGroups(t *testing.T) {
	t.Parallel()
	for _, multiple := range []bool{false, true} {
		t.Run(map[bool]string{false: "single-group", true: "multiple-groups"}[multiple], func(t *testing.T) {
			plan := ownedDevelopmentPlan()
			plan.VerificationTier = "CHECKPOINT"
			plan.CheckpointReason = "Confirm independent child boundaries before master integration"
			plan.CheckpointGroups = [][]string{{"core", "tooling"}, {developmentplan.MasterMergeOwner}}
			if multiple {
				next := plan.Batches[0]
				next.ID = "core-consumer"
				next.DependsOn = []string{"core"}
				next.Subtasks = []developmentplan.DevelopmentSubtask{{ID: "consumer", Description: "consume the confirmed core interface"}}
				plan.Batches = append(plan.Batches, next)
				plan.CheckpointGroups = [][]string{{"core", "tooling"}, {"core-consumer", developmentplan.MasterMergeOwner}}
			}
			if err := developmentplan.ValidateGranularity(plan); err != nil {
				t.Fatal(err)
			}
			before, _ := json.Marshal(plan)
			state := &State{Topology: &TopologyBinding{Decision: developmentplan.TopologySplit, Slices: []string{"core", "tooling"}}}
			child, err := state.sliceDevelopmentPlan(plan, "core")
			if err != nil {
				t.Fatal(err)
			}
			if multiple {
				if child.VerificationTier != "CHECKPOINT" || child.CheckpointReason != plan.CheckpointReason || !reflect.DeepEqual(child.CheckpointGroups, [][]string{{"core"}, {"core-consumer"}}) {
					t.Fatal("multi-group child lost original boundaries")
				}
			} else if child.VerificationTier != "FINAL" || child.CheckpointGroups != nil || child.CheckpointReason != "" {
				t.Fatal("single child group retained inapplicable checkpoints")
			}
			for i, batch := range child.Batches {
				original := plan.Batches[0]
				if i == 1 {
					original = plan.Batches[3]
				}
				if !reflect.DeepEqual(batch, original) {
					t.Fatal("projection changed owner, dependency, interface, DoD or FULL checks")
				}
			}
			other, err := state.sliceDevelopmentPlan(plan, "tooling")
			if err != nil || other.VerificationTier != "FINAL" {
				t.Fatal("mixed master groups did not derive child final", err)
			}
			after, _ := json.Marshal(plan)
			if !bytes.Equal(before, after) {
				t.Fatal("projection modified the original master proposal")
			}
			empty := *plan
			empty.Batches = []developmentplan.DevelopmentBatch{plan.Batches[2]}
			if _, err := state.sliceDevelopmentPlan(&empty, "core"); err == nil {
				t.Fatal("empty filtered slice acquired a valid plan")
			}
		})
	}
}

func TestSplitMasterMissingCallsUseConfirmedTaskIdentity(t *testing.T) {
	t.Parallel()
	cd := compiledCanonicalWorkflow(t)
	plan := ownedDevelopmentPlan()
	existing := plan.Batches[2]
	missing := existing
	missing.ID = "missing-integration-calls"
	missing.DependsOn = []string{existing.ID}
	missing.Checks = []developmentplan.DevelopmentCheck{{ID: "build", Purpose: developmentplan.CheckFullBuild, Goal: "Build the integrated project"}, {ID: "tests", Purpose: developmentplan.CheckFullTests, Goal: "Test all integrated behavior"}}
	plan.Batches = append(plan.Batches, missing)
	s := State{RouteConfirmed: true, Topology: &TopologyBinding{Decision: developmentplan.TopologySplit, Slices: []string{"core", "tooling"}}, Results: map[string]WorkerResult{"ready": {WorkerResultPayload: WorkerResultPayload{Review: &ReviewResultEvidence{GranularityReview: plan}}}}}
	s.acceptDevelopmentPlan(s.Results["ready"].Review.GranularityReview, "ready")
	tasks := s.planTasks(cd)
	if len(tasks) != 1 || tasks[0] != pipelineTask(cd, definition.HandlerDevelopmentBatch, planTaskScope(plan, missing.ID)) {
		t.Fatalf("master invented a plan identity or dispatched an existing call: %+v", tasks)
	}
	_, projected, batch, ok := s.developmentBatch(tasks[0], cd)
	if !ok || projected != plan || !reflect.DeepEqual(batch, missing) {
		t.Fatal("master lost the confirmed plan's ownership")
	}
	if s.developmentBatchRequired(existing) || s.developmentBatchRequired(plan.Batches[0]) {
		t.Fatal("existing or child calls caused extra master development")
	}
}

func TestChildPlanRetainsItsOriginalParentProjection(t *testing.T) {
	plan := ownedDevelopmentPlan()
	topology := TopologyBinding{Decision: developmentplan.TopologySplit, Slices: []string{"core", "tooling"}}
	parent := &State{RunID: "parent", Topology: &topology, Results: map[string]WorkerResult{"accepted": {WorkerResultPayload: WorkerResultPayload{Review: &ReviewResultEvidence{GranularityReview: plan}}}}, ChildCreation: &ChildCreation{PlanID: developmentplan.ContractDigest(plan), RequirementRevision: "req", Topology: topology}}
	parent.acceptDevelopmentPlan(plan, "accepted")
	start, err := parent.ChildStart(ChildPreparation{SliceID: "core"})
	if err != nil {
		t.Fatal(err)
	}
	expected, err := parent.SliceDevelopmentPlan("core")
	if err != nil {
		t.Fatal(err)
	}
	child := &State{SliceChild: &start.Binding}
	child.acceptDevelopmentPlan(start.Plan, "")
	parent.Topology = &TopologyBinding{Decision: developmentplan.TopologySplit, Slices: []string{"replacement", "tooling"}}
	replayed, err := parent.ChildStart(ChildPreparation{SliceID: "core"})
	if err != nil || !reflect.DeepEqual(replayed, start) || parent.Topology.Slices[0] != "replacement" {
		t.Fatal("a new topology changed the frozen child creation contract", replayed, err)
	}
	request, inherited, revision := child.confirmedDevelopmentPlan()
	if request != developmentplan.ContractDigest(expected) || revision != "req" || !reflect.DeepEqual(inherited, expected) || !child.topologyRouteConfirmed() || !child.developmentPlanCurrent(inherited) {
		t.Fatal("child did not retain the original confirmed projection", request, inherited, revision)
	}
	changed := *expected
	changed.Batches = append([]developmentplan.DevelopmentBatch{}, expected.Batches...)
	changed.Batches[0].Deliverable += " changed"
	child.acceptDevelopmentPlan(&changed, "")
	request, inherited, _ = child.confirmedDevelopmentPlan()
	if request != developmentplan.ContractDigest(&changed) || inherited.Batches[0].Deliverable != changed.Batches[0].Deliverable || !reflect.DeepEqual(child.InheritedDevelopmentPlan(), expected) {
		t.Fatal("confirmed local change did not replace the inherited contract")
	}
}

func TestSliceOnlyTopologyUsesCompleteProjectChecks(t *testing.T) {
	t.Parallel()
	for _, test := range []struct {
		name    string
		missing int
	}{
		{name: "complete", missing: -1},
		{name: "missing-first-build", missing: 0},
		{name: "missing-second-build", missing: 1},
		{name: "missing-dependent-build", missing: 2},
	} {
		t.Run(test.name, func(t *testing.T) {
			plan := ownedDevelopmentPlan()
			for i, owner := range []string{"slice-1", "slice-2", "slice-3"} {
				plan.Batches[i].Owner = owner
				plan.Batches[i].RequirementPoints = nil
			}
			plan.Batches[2].DependsOn = []string{plan.Batches[0].ID, plan.Batches[1].ID}
			if test.missing >= 0 {
				plan.Batches[test.missing].Checks[0].Purpose = ""
			}
			state := &State{Validation: &Validation{}}
			work := new(Engine).observing(Observation{Executables: map[string]error{"build": nil, "test": nil}})
			preparedErr := work.validatePreparedPlan(state, state.routeDraft(), plan, "", nil)
			before, err := json.Marshal(state)
			if err != nil {
				t.Fatal(err)
			}
			binding, confirmErr := state.adoptedPlanTopology(plan)
			if test.missing >= 0 {
				for _, rejected := range []error{preparedErr, confirmErr} {
					if rejected == nil || !strings.Contains(rejected.Error(), plan.Batches[test.missing].ID) || !strings.Contains(rejected.Error(), developmentplan.CheckFullBuild) {
						t.Fatalf("proposal and confirmation must reject the unit missing FULL_BUILD: %v", rejected)
					}
				}
			} else {
				if preparedErr != nil || confirmErr != nil {
					t.Fatalf("complete slice-only proposal or confirmation rejected: %v / %v", preparedErr, confirmErr)
				}
				if binding == nil || binding.Decision != developmentplan.TopologySplit || !slices.Equal(binding.Slices, []string{"slice-1", "slice-2", "slice-3"}) {
					t.Fatal("accepted plan lost its complete slice-only topology")
				}

			}
			after, err := json.Marshal(state)
			if err != nil || !bytes.Equal(before, after) {
				t.Fatal("proposal or confirmation validation changed workflow state", err)
			}
		})
	}
}
