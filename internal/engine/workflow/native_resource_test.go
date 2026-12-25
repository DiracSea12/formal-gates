package workflow

import (
	"crypto/sha256"
	"fmt"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"formal-gates/internal/engine/definition"
	developmentplan "formal-gates/internal/engine/plan"
	"formal-gates/internal/engine/qa"
	"formal-gates/internal/engine/review"
	"formal-gates/internal/engine/vcs"
)

func TestNativeResourcesShareProjectIsolation(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	master := &State{RunID: "validation", NativeRoot: root}
	target := master.resource("child-target", "source", "slice")
	pool := filepath.Join(root, ".gates", "qa-isolation")
	for _, nativeRoot := range []string{
		target.Path,
		filepath.Join(pool, master.RunID, target.ID),
	} {
		child := &State{RunID: "child-" + strings.Repeat("c", 64), NativeRoot: nativeRoot, SliceChild: &SliceChildBinding{MasterRunID: master.RunID, SliceID: "slice"}}
		resource := child.resource("development", "source", "scope")
		if filepath.Dir(target.Path) != pool || filepath.Dir(resource.Path) != pool {
			t.Fatalf("resource paths do not share one project isolation directory: target=%s resource=%s", target.Path, resource.Path)
		}
		if got := child.resource("development", "source", "scope"); got != resource {
			t.Fatal("repeated planning changed the resource identity or location")
		}
		other := *child
		other.RunID += "-other"
		separate := other.resource("development", "source", "scope")
		if separate.ID != resource.ID || separate.Ref == resource.Ref || separate.Path == resource.Path || resource.Path == target.Path {
			t.Fatalf("different owners do not retain independent native resources: %+v %+v", resource, separate)
		}
		if got := master.resource("development", "source", "scope"); got.ID != resource.ID {
			t.Fatal("native location changed the resource's complete business identity")
		}
		independent := *child
		independent.SliceChild = nil
		if got := independent.resource("development", "source", "scope"); filepath.Dir(got.Path) != filepath.Join(nativeRoot, ".gates", "qa-isolation") {
			t.Fatal("independent project lost its own native isolation root", got.Path)
		}
	}
}

func TestNativeResourcePlanningUsesRegisteredPath(t *testing.T) {
	t.Parallel()
	for _, name := range []string{"git", "svn", "p4"} {
		s := &State{RunID: "validation", VCSName: name, NativeRoot: t.TempDir(), NativeResources: map[string]NativeResource{}}
		resource := s.resource("candidate", "source", "scope")
		resource.Path = filepath.Join(s.NativeRoot, ".gates", "qa-isolation", s.RunID, resource.ID)
		s.NativeResources[resource.ID] = resource
		if got := s.resource("candidate", "source", "scope"); got != resource {
			t.Fatalf("resource planning replaced its registered path: %+v", got)
		}
	}
}

// Each superseded writer keeps its edits at one location: a run-owned ref in
// Git, else a directory of its own among the run's copies.
func TestSupersededEditsHaveTheirOwnLocation(t *testing.T) {
	t.Parallel()
	for _, name := range []string{"git", "svn", "p4"} {
		s := &State{RunID: "validation", VCSName: name, NativeRoot: t.TempDir()}
		location := s.supersededLocation("writer")
		if location != s.supersededLocation("writer") || location == s.supersededLocation("later writer") {
			t.Fatalf("%s: a location does not belong to one writer: %s", name, location)
		}
		copied := s.resource("development", "source", "scope")
		if name == "git" {
			if !strings.HasPrefix(location, vcs.ResourceRef(s.RunID, "")) || location == copied.Ref {
				t.Fatalf("the kept edits have no ref of their own: %s", location)
			}
		} else if filepath.Dir(location) != filepath.Dir(copied.Path) || location == copied.Path {
			t.Fatalf("%s: the kept edits have no directory of their own: %s", name, location)
		}
	}
}

// An unresolved requirement Ask freezes new writes while the original cleanup
// intent and its exact resource receipt retain the native responsibility.
func TestCleanupAuthoritySurvivesRequirementBarrier(t *testing.T) {
	t.Parallel()
	cd, err := definition.Compile(definition.Workflow(), definition.WorkflowRegistry())
	if err != nil {
		t.Fatal(err)
	}
	resource := NativeResource{ID: "work", Owner: "delivery", Role: "development", Path: "/work/delivery", Ref: "refs/delivery", Source: "base", Identity: "candidate", Status: "READY"}
	values, err := normalizeHostActionParams(CleanupParameters{Resources: []NativeResource{resource}})
	if err != nil {
		t.Fatal(err)
	}
	intent := HostActionIntent{ActionID: "cleanup", Adapter: &AdapterHostAction{Operation: "op.cleanup", Params: values}, PayloadDigest: "parameters"}
	s := &State{PlanningState: PlanningState{Phase: PhaseFinalizingCleanup}, RunID: resource.Owner,
		NativeResources: map[string]NativeResource{resource.ID: resource}, PendingHostActions: map[string]HostActionIntent{intent.ActionID: intent},
		PendingAsks: map[string]PendingAsk{"change": {Control: ControlRequestRequirementChange}},
	}
	if s.CleanupEligible(cd) || s.nativeActionCurrent(intent, cd, nil) {
		t.Fatal("unresolved requirement Ask authorized a new cleanup write")
	}
	if !s.cleanupStarted(false) || !s.nativeEffectApplicable(intent, cd) || s.verifyPhaseAgainstLedgers() != nil {
		t.Fatal("requirement Ask discarded original cleanup authority")
	}
	resource.Status = "CLEANED"
	proof, err := normalizeHostActionParams(WorkspaceCleanupReceipt{ParametersDigest: intent.PayloadDigest, Resources: []NativeResource{resource}})
	if err != nil {
		t.Fatal(err)
	}
	receipt := HostActionReceipt{ActionID: intent.ActionID, AdapterOperation: "op.cleanup", Status: HostActionStatusExecuted, AdapterEvidence: &AdapterEvidence{Values: proof}}
	engine := &Engine{cfg: Config{Definition: cd}}
	if err := engine.applyResourceReceipt(s, intent, receipt); err != nil {
		t.Fatal(err)
	}
	delete(s.PendingHostActions, intent.ActionID)
	s.HostActionReceipts = map[string]HostActionReceipt{intent.ActionID: receipt}
	s.ReconciledEffects = map[string]ReconciledEffect{intent.ActionID: {Intent: &intent, Status: "FULFILLED"}}
	if !s.cleanupStarted(false) || !s.ResourcesCleaned() || s.verifyPhaseAgainstLedgers() != nil {
		t.Fatal("accepted receipt discarded original cleanup authority")
	}
	if err := engine.applyResourceReceipt(s, intent, receipt); err != nil || s.NativeResources[resource.ID] != resource {
		t.Fatal("replayed cleanup receipt changed the registered resource")
	}
	delete(s.ReconciledEffects, intent.ActionID)
	if s.cleanupStarted(false) || s.verifyPhaseAgainstLedgers() == nil {
		t.Fatal("cleanup phase passed without its original intent")
	}
}

// Resource selection follows confirmed business work, including explicit carry
// and redo decisions. Native materialization is covered by installed tests.
func TestDevelopmentResourcesFollowConfirmedWork(t *testing.T) {
	t.Parallel()
	cd, err := definition.Compile(definition.Workflow(), definition.WorkflowRegistry())
	if err != nil {
		t.Fatal(err)
	}
	batch := developmentplan.DevelopmentBatch{
		ID: "investigate", Spike: true,
		Subtasks:    []developmentplan.DevelopmentSubtask{{ID: "input", Description: "Check the input boundary"}},
		Deliverable: "Input boundary conclusion", PublicEntry: "app", Artifacts: []string{"experiment.go"},
		Interfaces: "Command arguments", StateBoundary: "No persistent state", Risk: "Invalid input",
		DoD:      []developmentplan.DevelopmentCriterion{{ID: "behavior", Description: "Input contract holds"}},
		Checks:   []developmentplan.DevelopmentCheck{{ID: "build", Purpose: developmentplan.CheckFullBuild, Command: "go build ./..."}, {ID: "tests", Purpose: developmentplan.CheckFullTests, Command: "go test ./..."}},
		Rollback: "Discard experiment", Recovery: "Run the check again", Handoff: "Input conclusion", ContextCost: "One package",
	}
	command := batch
	command.ID, command.Spike, command.DependsOn, command.Artifacts = "command", false, []string{batch.ID}, []string{"app.go"}
	command.Subtasks = []developmentplan.DevelopmentSubtask{{ID: "validate", Description: "Implement the confirmed input boundary"}}
	extension := command
	extension.ID, extension.DependsOn, extension.Artifacts = "extension", []string{command.ID}, []string{"extension.go"}
	extension.Subtasks = []developmentplan.DevelopmentSubtask{{ID: "extend", Description: "Consume the implemented input boundary"}}
	plan := &developmentplan.GranularityReview{Reason: "Resolve uncertainty before implementation", VerificationTier: "FINAL", Batches: []developmentplan.DevelopmentBatch{batch, command, extension}}
	if err := developmentplan.ValidateGranularity(plan); err != nil {
		t.Fatal(err)
	}
	s := &State{
		RunID: "delivery", NativeRoot: t.TempDir(), BaseSnapshot: "base-identity", InitialSnapshot: "initial-identity",
		Validation:      &Validation{RequirementRevision: "rev-1", Generation: 1},
		NativeResources: map[string]NativeResource{}, DispatchBindings: map[string]WorkBinding{},
		Results: map[string]WorkerResult{"readiness": {WorkerResultPayload: WorkerResultPayload{ActionID: "readiness", Outcome: OutcomePass,
			Review: &ReviewResultEvidence{Action: review.StartReadiness, RequirementRevision: "rev-1", GranularityReview: plan}}}},
	}
	s.acceptDevelopmentPlan(plan, "readiness")
	spikeTask, commandTask, extensionTask := pipelineTask(cd, definition.HandlerDevelopmentBatch, planTaskScope(plan, batch.ID)), pipelineTask(cd, definition.HandlerDevelopmentBatch, planTaskScope(plan, command.ID)), pipelineTask(cd, definition.HandlerDevelopmentBatch, planTaskScope(plan, extension.ID))
	spike, delivery := s.taskResource(spikeTask, cd), s.taskResource(commandTask, cd)
	if spike != delivery || spike.Source != s.InitialSnapshot || spike.Owner != s.RunID || spike.Role != "development" {
		t.Fatalf("serial investigation and delivery do not share their run's resource: %+v %+v", spike, delivery)
	}
	if got := s.taskResource(extensionTask, cd); got != delivery {
		t.Fatalf("ordinary members lost their shared delivery resource: %+v %+v", got, delivery)
	}
	spike.Status, spike.Identity = "READY", "observed-spike-identity"
	delivery = spike
	s.NativeResources[spike.ID], s.NativeResources[delivery.ID] = spike, delivery
	if got := s.taskResource(spikeTask, cd); got != spike {
		t.Fatal("repeat selection replaced the registered native fact")
	}
	binding := WorkBinding{Task: spikeTask, WorkspaceID: spike.ID, RequirementRevision: "rev-1", Generation: 1, PlanRequest: developmentplan.ContractDigest(plan), BatchID: batch.ID}
	s.DispatchBindings["investigator"] = binding
	s.Validation.Candidate = &qa.ValidationCandidate{Identity: "candidate-identity", Digest: "candidate-tree"}
	if got := s.taskResource(spikeTask, cd); got != spike {
		t.Fatal("an issued binding changed resource after a candidate became available")
	}
	s.Results["investigator"] = WorkerResult{WorkerResultPayload: WorkerResultPayload{ActionID: "investigator", Outcome: OutcomePass,
		Validation: &ValidationResult{Binding: binding, Status: "PASS", Development: &DevelopmentEvidence{
			Paths: []string{"experiment.go"}, Summary: "Input uncertainty resolved",
			Completion: &developmentplan.DevelopmentCompletion{DoD: map[string]string{"behavior": "Input confirmed"}, Handoff: "Use the input conclusion"},
		}}}}
	recordDevelopmentChecksFixture(t, s, "investigator", batch)

	carry := ConfirmedRevision{Revision: "rev-2", StateRevision: 9}
	for _, task := range []TaskKey{spikeTask, commandTask, extensionTask} {
		carry.WorkDecisions = append(carry.WorkDecisions, RequirementWorkDecision{Work: RequirementWork{Task: task, RequirementRevision: "rev-1"}, Disposition: RequirementWorkCarry})
	}
	s.RequirementRevisions = append(s.RequirementRevisions, carry)
	s.Validation.RequirementRevision, s.Validation.Generation = carry.Revision, 2
	if s.currentPlanTask(cd, plan, batch.ID) != spikeTask || s.DispatchBindings["investigator"] != binding || !reflect.DeepEqual(s.developmentInput(commandTask, cd).Dependencies[batch.ID], s.Results["investigator"]) {
		t.Fatal("carry changed the original execution identity, workspace binding or conclusion")
	}
	redo := ConfirmedRevision{Revision: "rev-3", StateRevision: 12, WorkDecisions: []RequirementWorkDecision{
		{Work: RequirementWork{Task: spikeTask, RequirementRevision: "rev-1"}, Disposition: RequirementWorkRedo},
		{Work: RequirementWork{Task: commandTask, RequirementRevision: "rev-1"}, Disposition: RequirementWorkCarry},
		{Work: RequirementWork{Task: extensionTask, RequirementRevision: "rev-1"}, Disposition: RequirementWorkCarry},
	}}
	s.RequirementRevisions = append(s.RequirementRevisions, redo)
	s.Validation.RequirementRevision, s.Validation.Generation = redo.Revision, 3
	newSpikeTask := s.currentPlanTask(cd, plan, batch.ID)
	newSpike, newDelivery := s.taskResource(newSpikeTask, cd), s.taskResource(commandTask, cd)
	if newSpikeTask == spikeTask || newSpike != spike || newSpike != newDelivery || s.unitStart(newSpikeTask, cd) != s.Validation.Candidate.Identity || s.taskResource(extensionTask, cd) != newDelivery {
		t.Fatal("redo lost its new execution identity, accepted start or shared workspace")
	}
	if s.NativeResources[spike.ID] != spike || s.NativeResources[delivery.ID] != delivery {
		t.Fatal("requirement decisions discarded outstanding native resources")
	}
}

// Starts and requirement revisions keep the same run-owned editing workspace.
func TestDevelopmentWorkspacePersistsAcrossRequirementRevisions(t *testing.T) {
	t.Parallel()
	s := &State{RunID: "delivery", NativeRoot: t.TempDir(), Validation: &Validation{RequirementRevision: "rev-1", Generation: 1}}
	first, later := s.developmentResource("initial"), s.developmentResource("checkpoint-candidate")
	if first.ID != later.ID || first.Path != later.Path || first.Ref != later.Ref || later.Source != "checkpoint-candidate" {
		t.Fatalf("a later start opened another workspace: %+v %+v", first, later)
	}
	first.Status, first.Identity = "READY", "batch-candidate"
	s.NativeResources = map[string]NativeResource{first.ID: first}
	s.Validation.RequirementRevision, s.Validation.Generation = "rev-2", 2
	if got := s.developmentResource("checkpoint-candidate"); got != first {
		t.Fatal("requirement revision replaced the run's workspace", got)
	}
	child := *s
	child.RunID = "child"
	child.NativeResources = nil
	if got := child.developmentResource("initial"); got.Path != s.NativeRoot || !got.Borrowed || got.Ref != "" {
		t.Fatal("ordinary development must borrow the project workspace", got)
	}
}

// The new unit's selected accepted source owns its initial values, and the
// workspace's latest preparation must hold the current confirmed requirement.
func TestDevelopmentWorkspaceStartUsesAcceptedSource(t *testing.T) {
	t.Parallel()
	w := NativeResource{ID: "work", Role: "development", Status: "READY", Source: "initial", Identity: "development"}
	prepared := HostActionIntent{ActionID: "prepare", Revision: 1, Adapter: &AdapterHostAction{Operation: "op.workspace", Params: map[string]any{"resource": w, "requirementRevision": "rev-1"}}}
	s := &State{
		Validation:         &Validation{RequirementRevision: "rev-1"},
		ReconciledEffects:  map[string]ReconciledEffect{"prepare": {Intent: &prepared}},
		HostActionReceipts: map[string]HostActionReceipt{"prepare": {ActionID: "prepare", AdapterOperation: "op.workspace", Status: HostActionStatusExecuted, AdapterEvidence: &AdapterEvidence{Values: map[string]any{"resource": w}}}},
	}
	for _, start := range []string{"reviewed", "revised"} {
		if got := s.workspaceStart(w, start, s.Validation.RequirementRevision); got != start {
			t.Fatalf("accepted start %s was not taken: %q", start, got)
		}
	}
	for _, start := range []string{"development", ""} {
		if got := s.workspaceStart(w, start, s.Validation.RequirementRevision); got != "" {
			t.Fatalf("start %s needed a native operation", start)
		}
	}
	s.Validation.RequirementRevision = "rev-2"
	if got := s.workspaceStart(w, "development", "rev-1"); got != "" {
		t.Fatal("carried work repeated preparation of its original bound requirement", got)
	}
	if got := s.workspaceStart(w, "development", s.Validation.RequirementRevision); got != "development" {
		t.Fatal("a confirmed requirement revision did not prepare the shared workspace", got)
	}
}

// Topology replacement retires only the previous membership's removed targets.
// Worker and native bindings keep the particular resources they still use live.
func TestTopologyCleanupFollowsRetiredResources(t *testing.T) {
	t.Parallel()
	cd, err := definition.Compile(definition.Workflow(), definition.WorkflowRegistry())
	if err != nil {
		t.Fatal(err)
	}
	retired := NativeResource{ID: "retired", Owner: "master", Role: "child-target", Path: "/targets/retired", Ref: "refs/retired", Source: "source", Identity: "source", Status: "READY"}
	carried := retired
	carried.ID, carried.Path, carried.Ref = "carried", "/targets/carried", "refs/carried"
	current := retired
	current.ID, current.Path, current.Ref, current.Status = "current", "/targets/current", "refs/current", "PLANNED"
	design := retired
	design.ID, design.Role, design.Path, design.Ref = "design", "merge-design", "/work/design", "refs/design"
	s := &State{RunID: "master", SliceChildren: map[string]string{"core": "core-run"},
		ChildCreation:      &ChildCreation{Previous: &ChildCreation{Children: []ChildPreparation{{RunID: "retired-run", ResourceID: retired.ID}, {RunID: "core-run", ResourceID: carried.ID}}}, Children: []ChildPreparation{{RunID: "core-run", ResourceID: carried.ID, Carried: true}, {RunID: "current-run", ResourceID: current.ID}}},
		NativeResources:    map[string]NativeResource{retired.ID: retired, carried.ID: carried, current.ID: current, design.ID: design},
		DispatchBindings:   map[string]WorkBinding{"designer": {WorkspaceID: design.ID}},
		PendingHostActions: map[string]HostActionIntent{}}
	s.setPendingFixture("designer", PendingAction{ActionID: "designer", Task: TaskKey{Node: "development", Step: "design"}})
	p := CleanupParameters{Resources: []NativeResource{retired}}
	if !s.cleanupAuthorized(p, cd, nil) || !s.cleanupParametersCurrent(p) || !reflect.DeepEqual(s.replacedTargetResources(), p.Resources) {
		t.Fatal("carried work blocked the exact retired-target debt")
	}
	for _, r := range []NativeResource{carried, current, design} {
		if s.cleanupParametersCurrent(CleanupParameters{Resources: []NativeResource{retired, r}}) {
			t.Fatal("cleanup admitted a current resource", r.ID)
		}
	}
	s.DispatchBindings["designer"] = WorkBinding{WorkspaceID: retired.ID}
	if s.cleanupAuthorized(p, cd, nil) {
		t.Fatal("cleanup admitted a target with an active worker")
	}
	s.removePendingFixture("designer")
	key := TaskKey{Step: "develop"}
	s.setAttemptFixture(key, Attempt{AwaitingResult: true, Work: &WorkBinding{WorkspaceID: retired.ID}}, true)
	if s.cleanupAuthorized(p, cd, nil) {
		t.Fatal("cleanup admitted a target awaiting its worker result")
	}
	s.releaseAttempt(key, true)
	for _, input := range []struct {
		operation string
		params    any
	}{
		{"op.workspace", WorkspaceParameters{Resource: retired}},
		{"op.candidate", CandidateParameters{WorkspaceID: retired.ID}},
		{"op.candidate", CandidateParameters{Promotion: &PromotionParameters{SourceWorkspace: design.ID, TargetRoot: retired.Path}}},
	} {
		values, err := normalizeHostActionParams(input.params)
		if err != nil {
			t.Fatal(err)
		}
		s.PendingHostActions["writer"] = HostActionIntent{Adapter: &AdapterHostAction{Operation: definition.OperationID(input.operation), Params: values}}
		if s.cleanupAuthorized(p, cd, nil) {
			t.Fatal("cleanup admitted a target with an unresolved native writer", input.operation)
		}
	}
	delete(s.PendingHostActions, "writer")
	values, err := normalizeHostActionParams(p)
	if err != nil {
		t.Fatal(err)
	}
	intent := HostActionIntent{ActionID: "cleanup", Adapter: &AdapterHostAction{Operation: "op.cleanup", Params: values}}
	s.PendingHostActions[intent.ActionID] = intent
	if !s.cleanupParametersCurrent(p) || !s.nativeActionCurrent(intent, cd, nil) || !s.nativeEffectApplicable(intent, cd) {
		t.Fatal("issued cleanup lost its shared execution and observation authority")
	}
	s.NativeResources[retired.ID] = NativeResource{ID: retired.ID, Owner: retired.Owner, Role: retired.Role, Path: retired.Path, Ref: retired.Ref, Source: retired.Source, Identity: retired.Identity, Status: "CLEANED"}
	delete(s.PendingHostActions, intent.ActionID)
	if len(s.replacedTargetResources()) != 0 || s.cleanupParametersCurrent(p) || s.NativeResources[carried.ID] != carried || s.NativeResources[current.ID] != current || s.NativeResources[design.ID] != design {
		t.Fatal("cleanup replay renewed debt or changed current resources")
	}
}

// Queued workspace replacement uses the confirmed task and original resource
// inputs even when no worker dispatch has supplied a workspace binding.
func TestQueuedWorkspaceReplacementRequiresExactAuthorization(t *testing.T) {
	t.Parallel()
	cd, err := definition.Compile(definition.Workflow(), definition.WorkflowRegistry())
	if err != nil {
		t.Fatal(err)
	}
	batch := developmentplan.DevelopmentBatch{
		ID: "investigate", Spike: true,
		Subtasks:    []developmentplan.DevelopmentSubtask{{ID: "input", Description: "Check the input boundary"}},
		Deliverable: "Input boundary conclusion", PublicEntry: "app", Artifacts: []string{"experiment.go"},
		Interfaces: "Command arguments", StateBoundary: "No persistent state", Risk: "Invalid input",
		DoD:      []developmentplan.DevelopmentCriterion{{ID: "behavior", Description: "Input contract holds"}},
		Checks:   []developmentplan.DevelopmentCheck{{ID: "build", Purpose: developmentplan.CheckFullBuild, Command: "go build ./..."}, {ID: "tests", Purpose: developmentplan.CheckFullTests, Command: "go test ./..."}},
		Rollback: "Discard experiment", Recovery: "Run the check again", Handoff: "Input conclusion", ContextCost: "One package",
	}
	plan := &developmentplan.GranularityReview{Reason: "Resolve uncertainty before implementation", VerificationTier: "FINAL", Batches: []developmentplan.DevelopmentBatch{batch}}
	if err := developmentplan.ValidateGranularity(plan); err != nil {
		t.Fatal(err)
	}
	s := &State{
		RunID: "delivery", NativeRoot: t.TempDir(), BaseSnapshot: "base-identity", InitialSnapshot: "initial-identity",
		Validation:      &Validation{RequirementRevision: "rev-1", Generation: 1},
		NativeResources: map[string]NativeResource{},
		Results: map[string]WorkerResult{"readiness": {WorkerResultPayload: WorkerResultPayload{ActionID: "readiness", Outcome: OutcomePass,
			Review: &ReviewResultEvidence{Action: review.StartReadiness, RequirementRevision: "rev-1", GranularityReview: plan}}}},
	}
	s.acceptDevelopmentPlan(plan, "readiness")
	spikeTask := pipelineTask(cd, definition.HandlerDevelopmentBatch, planTaskScope(plan, batch.ID))
	spike := s.taskResource(spikeTask, cd)
	s.NativeResources[spike.ID] = spike
	s.Validation.Candidate = &qa.ValidationCandidate{Identity: "candidate-identity", Digest: "candidate-tree"}
	s.RequirementRevisions = []ConfirmedRevision{{Revision: "rev-2", StateRevision: 12, WorkDecisions: []RequirementWorkDecision{{
		Work: RequirementWork{Task: spikeTask, RequirementRevision: "rev-1"}, Disposition: RequirementWorkRedo,
	}}}}
	s.Validation.RequirementRevision, s.Validation.Generation = "rev-2", 2
	newSpikeTask := s.currentPlanTask(cd, plan, batch.ID)
	newSpike := s.taskResource(newSpikeTask, cd)

	intentFor := func(id string, revision uint64, task TaskKey, resource NativeResource) HostActionIntent {
		values, err := normalizeHostActionParams(WorkspaceParameters{Task: &task, Resource: resource})
		if err != nil {
			t.Fatal(err)
		}
		return HostActionIntent{ActionID: id, Revision: revision, Correlation: resource.ID, PayloadDigest: digestOfCanonical(values), Adapter: &AdapterHostAction{Operation: "op.workspace", Params: values}}
	}
	original := intentFor("original", 8, spikeTask, spike)
	replacement := intentFor("replacement", 13, newSpikeTask, newSpike)
	if !s.nativeReplacementAuthorized(original, replacement, cd) {
		t.Fatal("confirmed queued REDO cannot settle the original responsibility")
	}
	otherTask := newSpikeTask
	otherTask.Scope += ":other"
	if s.nativeReplacementAuthorized(original, intentFor("other", 13, otherTask, newSpike), cd) {
		t.Fatal("the same resource authorized a different task")
	}
	changedSource := newSpike
	changedSource.Source = "different-source"
	if s.nativeReplacementAuthorized(original, intentFor("different-source", 13, newSpikeTask, changedSource), cd) {
		t.Fatal("replacement accepted a different source")
	}
	if s.nativeReplacementAuthorized(original, intentFor("earlier", 8, newSpikeTask, newSpike), cd) {
		t.Fatal("replacement ignored original revision chronology")
	}
	s.RequirementRevisions = s.RequirementRevisions[:len(s.RequirementRevisions)-1]
	if s.nativeReplacementAuthorized(original, replacement, cd) {
		t.Fatal("replacement was authorized without REDO")
	}
}

func recordDevelopmentChecksFixture(t *testing.T, s *State, action string, batch developmentplan.DevelopmentBatch) {
	t.Helper()
	raw := s.Results[action]
	binding := raw.Validation.Binding
	sourceParams := CandidateParameters{Stage: "CHECK_SOURCE", SourceTasks: []TaskKey{binding.Task}, WorkspaceID: binding.WorkspaceID, Paths: raw.Validation.Development.Paths, RequirementRevision: binding.RequirementRevision, Generation: binding.Generation}
	params, err := normalizeHostActionParams(sourceParams)
	if err != nil {
		t.Fatal(err)
	}
	sourceID := action + ":source"
	intent := HostActionIntent{ActionID: sourceID, PayloadDigest: digestOfCanonical(params), Adapter: &AdapterHostAction{Operation: "op.candidate", Params: params}}
	proof := CandidateEvidence{ParametersDigest: intent.PayloadDigest, WorkspaceID: binding.WorkspaceID, Identity: "verified-source:" + action, Digest: "verified-tree:" + action, Paths: raw.Validation.Development.Paths}
	values, err := normalizeHostActionParams(proof)
	if err != nil {
		t.Fatal(err)
	}
	if s.PendingHostActions == nil {
		s.PendingHostActions = map[string]HostActionIntent{}
	}
	if s.HostActionReceipts == nil {
		s.HostActionReceipts = map[string]HostActionReceipt{}
	}
	s.PendingHostActions[sourceID] = intent
	s.HostActionReceipts[sourceID] = HostActionReceipt{ActionID: sourceID, AdapterOperation: "op.candidate", Status: HostActionStatusExecuted, AdapterEvidence: &AdapterEvidence{Values: values}}
	if s.NativeResources == nil {
		s.NativeResources = map[string]NativeResource{}
	}
	resource := s.checkResource(action, proof)
	resource.Status, resource.Identity = "READY", proof.Identity
	s.NativeResources[resource.ID] = resource
	for _, check := range batch.Checks {
		p := CheckParameters{SourceActionID: action, Binding: binding, Check: check, SourceIdentity: proof.Identity, SourceDigest: proof.Digest, WorkspaceID: resource.ID}
		params, err := normalizeHostActionParams(p)
		if err != nil {
			t.Fatal(err)
		}
		id := action + ":check:" + check.ID
		call := HostActionIntent{ActionID: id, PayloadDigest: digestOfCanonical(params), Adapter: &AdapterHostAction{Operation: "op.check", Params: params}}
		evidence := CheckEvidence{ParametersDigest: call.PayloadDigest, SourceActionID: action, SourceIdentity: proof.Identity, SourceDigest: proof.Digest, WorkspaceID: resource.ID, RequestDigest: digestOfCanonical(p), Directory: resource.Path, Stdout: CheckStreamProof{SHA256: fmt.Sprintf("%x", sha256.Sum256(nil))}, Stderr: CheckStreamProof{SHA256: fmt.Sprintf("%x", sha256.Sum256(nil))}}
		values, err := normalizeHostActionParams(evidence)
		if err != nil {
			t.Fatal(err)
		}
		s.PendingHostActions[id] = call
		s.HostActionReceipts[id] = HostActionReceipt{ActionID: id, AdapterOperation: "op.check", Status: HostActionStatusExecuted, AdapterEvidence: &AdapterEvidence{Values: values}}
	}
}

func TestWhiteboxAuthoringReusesOnlyCurrentDevelopmentSource(t *testing.T) {
	t.Parallel()
	cd, err := definition.Compile(definition.Workflow(), definition.WorkflowRegistry())
	if err != nil {
		t.Fatal(err)
	}
	original := pipelineTask(cd, "engine.qa.design.v6", "3:WHITEBOX:1:")
	revised := pipelineTask(cd, "engine.qa.design.v6", "3:WHITEBOX:2:clarify")
	resource := NativeResource{ID: "authoring", Owner: "run", Role: "whitebox-authoring", Path: "/run/authoring", Source: "development", Identity: "test-candidate", Status: "READY"}
	s := &State{RunID: "run", NativeRoot: "/run", SelectedGates: []string{"whitebox"}, Validation: &Validation{RequirementRevision: "confirmed", Generation: 3, Sets: map[qa.ReviewKind]*CaseSet{qa.ReviewWhitebox: {DesignTask: original, Status: "DRAFT"}}}, NativeResources: map[string]NativeResource{resource.ID: resource}, DispatchBindings: map[string]WorkBinding{"original": {Task: original, WorkspaceID: resource.ID}}}
	addAssembly(t, s, 1, "development")
	if actual := s.taskResource(revised, cd); actual != resource {
		t.Fatal("reopened design did not retain original material owner", actual)
	}
	addAssembly(t, s, 2, "changed-development")
	actual := s.taskResource(revised, cd)
	if actual.ID == resource.ID || actual.Source != "changed-development" || actual.Role != "whitebox-authoring" {
		t.Fatal("changed implementation reused obsolete production source", actual)
	}
}

// Workspace qualification uses the Controller's required task frontier and
// exact resource/material inputs; route context does not create another effect.
func TestWorkspaceQualificationUsesCurrentPhysicalInputs(t *testing.T) {
	t.Parallel()
	cd, err := definition.Compile(definition.Workflow(), definition.WorkflowRegistry())
	if err != nil {
		t.Fatal(err)
	}
	for _, withTask := range []bool{false, true} {
		t.Run(fmt.Sprintf("task-bound=%t", withTask), func(t *testing.T) {
			key := pipelineTask(cd, "engine.development.batch.v6", "plan:command")
			resource := NativeResource{ID: "implementation", Owner: "run", Role: "development", Path: "/work/implementation", Ref: "refs/implementation", Source: "source", Status: "PLANNED"}
			s := &State{RunID: "run", NativeRoot: "/work", RouteConfirmed: true, SelectedGates: []string{"quality"}, Validation: &Validation{RequirementRevision: "confirmed", Generation: 1}, NativeResources: map[string]NativeResource{resource.ID: resource}, DispatchBindings: map[string]WorkBinding{"developer": {Task: key, WorkspaceID: resource.ID, RequirementRevision: "confirmed", Generation: 1}}}
			required := map[definition.StepID][]RequiredTask{key.Step: {{Task: key}}}
			p := WorkspaceParameters{Resource: resource, RequirementRevision: "confirmed", Generation: 1, RouteScope: s.validationRouteDigest(s.RouteConfirmed)}
			if withTask {
				p.Task = &key
			}
			s.SelectedGates = []string{"quality", "security"}
			if p.RouteScope == s.validationRouteDigest(s.RouteConfirmed) || !s.workspaceParametersCurrent(p, cd, required) {
				t.Fatal("unchanged physical preparation lost qualification after route selection")
			}
			for _, change := range []string{"source", "path", "requirement", "generation", "task", "removed-task", "cleanup"} {
				t.Run(change, func(t *testing.T) {
					changed := p
					frontier := required
					switch change {
					case "source":
						changed.Resource.Source = "other-source"
					case "path":
						changed.Resource.Path = "/work/other"
					case "requirement":
						changed.RequirementRevision = "other-requirement"
					case "generation":
						changed.Generation++
					case "task":
						other := key
						other.Scope = "other-work"
						changed.Task = &other
					case "removed-task":
						frontier = map[definition.StepID][]RequiredTask{}
					case "cleanup":
						values, err := normalizeHostActionParams(CleanupParameters{Resources: []NativeResource{resource}})
						if err != nil {
							t.Fatal(err)
						}
						s.PendingHostActions = map[string]HostActionIntent{"cleanup": {Adapter: &AdapterHostAction{Operation: "op.cleanup", Params: values}}}
						defer func() { s.PendingHostActions = nil }()
					}
					if s.workspaceParametersCurrent(changed, cd, frontier) {
						t.Fatal("route context admitted different or unavailable workspace inputs")
					}
				})
			}
		})
	}

	t.Run("child target", func(t *testing.T) {
		topology := TopologyBinding{Decision: "split"}
		resource := NativeResource{ID: "child", Owner: "master", Role: "child-target", Path: "/targets/child", Source: "source", Status: "PLANNED"}
		s := &State{RunID: "master", Topology: &topology, ChildCreation: &ChildCreation{Topology: topology, RequirementRevision: "confirmed", Source: "source", Children: []ChildPreparation{{SliceID: "core", RunID: "master-core", ResourceID: resource.ID}}}, NativeResources: map[string]NativeResource{resource.ID: resource}}
		p := WorkspaceParameters{Resource: resource, RequirementRevision: "confirmed"}
		if !s.workspaceParametersCurrent(p, cd, nil) {
			t.Fatal("exact child preparation lost qualification")
		}
		for _, change := range []string{"source", "generation", "requirement", "route"} {
			changed := p
			switch change {
			case "source":
				changed.Resource.Source = "other-source"
			case "generation":
				changed.Generation = 1
			case "requirement":
				changed.RequirementRevision = "other-requirement"
			case "route":
				changed.RouteScope = "nonempty-route"
			}
			if s.workspaceParametersCurrent(changed, cd, nil) {
				t.Fatal("different child preparation received execution authority", change)
			}
		}
	})

	t.Run("merge workspace", func(t *testing.T) {
		s := &State{RunID: "master", NativeRoot: "/work", RouteConfirmed: true, Topology: &TopologyBinding{Decision: "split"}, ChildCreation: &ChildCreation{Source: "source"}, Validation: &Validation{RequirementRevision: "confirmed", Generation: 1}, NativeResources: map[string]NativeResource{}}
		r := s.integrationResource()
		s.NativeResources[r.ID] = r
		p := WorkspaceParameters{Resource: r, RequirementRevision: "confirmed", Generation: 1, RouteScope: "signed-context"}
		if !s.workspaceParametersCurrent(p, cd, nil) {
			t.Fatal("exact merge preparation lost qualification through route context")
		}
		p.Generation++
		if s.workspaceParametersCurrent(p, cd, nil) {
			t.Fatal("different merge generation received execution authority")
		}
	})
}

// Workspace receipts initialize creation facts without replacing a later
// candidate identity.
func TestWorkspaceReceiptPreservesCurrentResourceFacts(t *testing.T) {
	t.Parallel()
	cd, err := definition.Compile(definition.Workflow(), definition.WorkflowRegistry())
	if err != nil {
		t.Fatal(err)
	}
	resource := NativeResource{ID: "design", Owner: "run", Role: "blackbox-design", Path: "/work/design", Ref: "refs/design", Source: "source", Status: "PLANNED"}
	registered := resource
	registered.Identity, registered.Status = "candidate", "READY"
	s := &State{RunID: resource.Owner, NativeResources: map[string]NativeResource{resource.ID: registered}, Validation: &Validation{RequirementRevision: "confirmed", Generation: 1}}
	engine := &Engine{cfg: Config{Definition: cd}}
	params, err := normalizeHostActionParams(WorkspaceParameters{Resource: resource, RequirementRevision: "confirmed", Generation: 1})
	if err != nil {
		t.Fatal(err)
	}
	intent := HostActionIntent{Adapter: &AdapterHostAction{Operation: "op.workspace", Params: params}, PayloadDigest: "original-input"}
	proof := resource
	proof.Identity, proof.Status = resource.Source, "READY"
	values, err := normalizeHostActionParams(WorkspaceEvidence{ParametersDigest: intent.PayloadDigest, Resource: proof, Digest: "source-values", SourceDigest: "source-values"})
	if err != nil {
		t.Fatal(err)
	}
	receipt := HostActionReceipt{Status: HostActionStatusExecuted, AdapterEvidence: &AdapterEvidence{Values: values}}
	if err := engine.applyResourceReceipt(s, intent, receipt); err != nil || s.NativeResources[resource.ID] != registered {
		t.Fatal("original creation replaced later accepted native facts", err)
	}
}
