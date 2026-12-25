package workflow

import (
	"testing"

	"formal-gates/internal/engine/definition"
	developmentplan "formal-gates/internal/engine/plan"
	"formal-gates/internal/engine/qa"
	"formal-gates/internal/engine/review"
)

func TestDevelopmentStartExcludesSpikeSnapshot(t *testing.T) {
	s := &State{InitialSnapshot: "admitted", Validation: &Validation{}, NativeResources: map[string]NativeResource{
		"main": {Borrowed: true, Source: "admitted", Identity: "spike"},
	}}
	if s.AcceptedNativeSnapshot() != "spike" || s.developmentStart() != "admitted" {
		t.Fatal("physical workspace and delivery start were conflated")
	}
	addAssembly(t, s, 1, "implementation")
	if s.developmentStart() != "implementation" {
		t.Fatal("development start lost the accepted implementation")
	}
}

// A redone batch starts where the batch it replaces started. The wave frozen
// from the replaced batch is not an accepted start; an earlier batch's wave is.
func TestDevelopmentStartSkipsWavesOfReplacedWork(t *testing.T) {
	first := TaskKey{Node: "validation", Step: "development.worker", Scope: "first"}
	second := TaskKey{Node: "validation", Step: "development.worker", Scope: "second"}
	s := &State{InitialSnapshot: "admitted", Validation: &Validation{Waves: []ValidationWave{
		{ID: "first", Candidate: qa.ValidationCandidate{Identity: "first-candidate"}, SourceTasks: []TaskKey{first}},
		{ID: "second", Candidate: qa.ValidationCandidate{Identity: "second-candidate"}, SourceTasks: []TaskKey{second}},
	}}}
	if got := s.developmentStart(); got != "second-candidate" {
		t.Fatalf("accepted wave is not the start: %s", got)
	}
	redo := func(revision uint64, task TaskKey) {
		s.RequirementRevisions = append(s.RequirementRevisions, ConfirmedRevision{Revision: "changed", StateRevision: revision, WorkDecisions: []RequirementWorkDecision{{Work: RequirementWork{Task: task}, Disposition: RequirementWorkRedo}}})
	}
	redo(2, second)
	if got := s.developmentStart(); got != "first-candidate" {
		t.Fatalf("replacement did not start where the replaced batch did: %s", got)
	}
	redo(3, first)
	if got := s.developmentStart(); got != "admitted" {
		t.Fatalf("replacement of the first batch did not start at the admitted delivery: %s", got)
	}
}

// A plan batch starts from the latest accepted delivery: a delivery batch's
// frozen source until an accepted wave holds that batch, then that wave's
// candidate. A spike's source and a replaced batch's source are never a start.
func TestDevelopmentStartFollowsAcceptedDeliveries(t *testing.T) {
	t.Parallel()
	cd, err := definition.Compile(definition.Workflow(), definition.WorkflowRegistry())
	if err != nil {
		t.Fatal(err)
	}
	batch := func(id string, dependsOn ...string) developmentplan.DevelopmentBatch {
		return developmentplan.DevelopmentBatch{
			ID: id, DependsOn: dependsOn,
			Subtasks:    []developmentplan.DevelopmentSubtask{{ID: id + "-body", Description: "Implement " + id}},
			Deliverable: "Command behavior", PublicEntry: "app", Artifacts: []string{id + ".go"},
			Interfaces: "Command arguments", StateBoundary: "No persistent state", Risk: "Invalid input",
			DoD:      []developmentplan.DevelopmentCriterion{{ID: "behavior", Description: "Input contract holds"}},
			Checks:   []developmentplan.DevelopmentCheck{{ID: "build", Purpose: developmentplan.CheckFullBuild, Command: "go build ./..."}, {ID: "tests", Purpose: developmentplan.CheckFullTests, Command: "go test ./..."}},
			Rollback: "Discard the change", Recovery: "Run the check again", Handoff: "Command behavior", ContextCost: "One package",
		}
	}
	investigate := batch("investigate")
	investigate.Spike = true
	plan := &developmentplan.GranularityReview{Reason: "Resolve uncertainty before implementation", VerificationTier: "FINAL", Batches: []developmentplan.DevelopmentBatch{investigate, batch("command", "investigate"), batch("extension", "command")}}
	if err := developmentplan.ValidateGranularity(plan); err != nil {
		t.Fatal(err)
	}
	s := &State{
		RunID: "delivery", NativeRoot: t.TempDir(), InitialSnapshot: "admitted",
		Validation:      &Validation{RequirementRevision: "rev-1", Generation: 1},
		NativeResources: map[string]NativeResource{}, DispatchBindings: map[string]WorkBinding{}, DispatchIssueRevisions: map[string]uint64{},
		Results: map[string]WorkerResult{"readiness": {WorkerResultPayload: WorkerResultPayload{ActionID: "readiness", Outcome: OutcomePass,
			Review: &ReviewResultEvidence{Action: review.StartReadiness, RequirementRevision: "rev-1", GranularityReview: plan}}}},
	}
	s.acceptDevelopmentPlan(plan, "readiness")
	accept := func(action string, b developmentplan.DevelopmentBatch) TaskKey {
		binding := WorkBinding{Task: pipelineTask(cd, definition.HandlerDevelopmentBatch, planTaskScope(plan, b.ID)), WorkspaceID: s.developmentResource("admitted").ID, RequirementRevision: "rev-1", Generation: 1, PlanRequest: developmentplan.ContractDigest(plan), BatchID: b.ID}
		s.DispatchBindings[action], s.DispatchIssueRevisions[action] = binding, uint64(len(s.DispatchBindings)+1)
		s.Results[action] = WorkerResult{WorkerResultPayload: WorkerResultPayload{ActionID: action, Outcome: OutcomePass,
			Validation: &ValidationResult{Binding: binding, Status: "PASS", Development: &DevelopmentEvidence{
				Paths: b.Artifacts, Summary: "Implemented " + b.ID,
				Completion: &developmentplan.DevelopmentCompletion{DoD: map[string]string{"behavior": "Input confirmed"}, Handoff: "Use " + b.ID},
			}}}}
		recordDevelopmentChecksFixture(t, s, action, b)
		return binding.Task
	}
	starts := func(want, reason string) {
		t.Helper()
		if got := s.developmentStart(); got != want {
			t.Fatalf("%s: start %s, want %s", reason, got, want)
		}
	}
	spike := accept("investigator", plan.Batches[0])
	starts("admitted", "a spike source became a delivery start")
	command := accept("implementer", plan.Batches[1])
	starts("verified-source:implementer", "the accepted delivery batch is not the start")
	s.Validation.Waves = []ValidationWave{{ID: "command", Candidate: qa.ValidationCandidate{Identity: "repaired-command"}, SourceTasks: []TaskKey{command}}}
	starts("repaired-command", "the wave holding the batch is not the start")
	extension := accept("extender", plan.Batches[2])
	starts("verified-source:extender", "the delivery accepted after the wave is not the start")

	s.RequirementRevisions = append(s.RequirementRevisions, ConfirmedRevision{Revision: "rev-2", StateRevision: 9, WorkDecisions: []RequirementWorkDecision{
		{Work: RequirementWork{Task: spike, RequirementRevision: "rev-1"}, Disposition: RequirementWorkCarry},
		{Work: RequirementWork{Task: command, RequirementRevision: "rev-1"}, Disposition: RequirementWorkCarry},
		{Work: RequirementWork{Task: extension, RequirementRevision: "rev-1"}, Disposition: RequirementWorkRedo},
	}})
	s.Validation.RequirementRevision, s.Validation.Generation = "rev-2", 2
	starts("repaired-command", "the replacement did not start where the replaced batch did")
}
