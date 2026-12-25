package workflow

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"path/filepath"
	"reflect"
	"slices"
	"testing"

	"formal-gates/internal/engine/definition"
	"formal-gates/internal/engine/qa"
	"formal-gates/internal/engine/review"
	commandfixture "formal-gates/internal/engine/testkit/command"
	"formal-gates/internal/settings"
)

func qaOperationState(t *testing.T) (*State, *definition.CompiledDefinition, *ValidationTarget) {
	t.Helper()
	cd := compiledCanonicalWorkflow(t)
	binding := qa.SourceBinding{RunID: "run", RequirementRevision: "req", SolutionRevision: "req"}
	manifestBinding := qa.ManifestBinding{SourceBinding: binding, ReviewKind: qa.ReviewBlackbox, RouteScope: "route", TopologyScope: "topology"}
	manifest := qa.AcceptanceManifest{Binding: manifestBinding, Sources: []string{"source"}, Points: []qa.AcceptancePoint{{PointID: "point", ObservableBehavior: "reject invalid input", Oracle: "exit 7"}, {PointID: "other", ObservableBehavior: "same rejection path", Oracle: "exit 7"}}, SharedSteps: []qa.SharedStep{{ID: "setup", Procedure: "prepare isolated case", Operations: []qa.Operation{{Kind: qa.OperationShell, Command: commandfixture.Shell("printf ready", "[Console]::Write('ready')")}}}}, Cases: []qa.AcceptanceCase{{CaseID: "case", Scenario: "FAILURE", PublicEntry: "./app", Preconditions: "ready", Steps: "invalid input", Oracle: "exit 7", SharedSteps: []string{"setup"}, Operations: []qa.Operation{{Kind: qa.OperationArgv, Argv: []string{"./app", ""}, Stdin: "input"}}}, {CaseID: "complement", Scenario: "FAILURE", PublicEntry: "./app other", Preconditions: "ready", Steps: "other input", Oracle: "rejected", Operations: []qa.Operation{{Kind: qa.OperationShell, Command: "./app other"}}}}, Edges: []qa.CoverageEdge{{ReviewKind: qa.ReviewBlackbox, SourceID: "source", PointID: "point", CaseID: "case"}, {ReviewKind: qa.ReviewBlackbox, SourceID: "source", PointID: "other", CaseID: "case"}, {ReviewKind: qa.ReviewBlackbox, SourceID: "source", PointID: "point", CaseID: "complement"}}}
	review := qa.ReviewResult{Binding: manifestBinding, Scope: qa.ScopeFull, SourceDecisions: []qa.ReviewDecision{{ID: "source", Status: qa.StatusPass}}, PointDecisions: []qa.ReviewDecision{{ID: "point", Status: qa.StatusPass}, {ID: "other", Status: qa.StatusPass}}, CaseDecisions: []qa.ReviewDecision{{ID: "case", Status: qa.StatusPass}, {ID: "complement", Status: qa.StatusPass}}, SharedStepDecisions: []qa.ReviewDecision{{ID: "setup", Status: qa.StatusPass}}, SetStatus: qa.StatusPass}
	candidate := qa.ValidationCandidate{Identity: "frozen-candidate", Digest: "frozen-tree"}
	target := &ValidationTarget{Kind: "QA", Mode: qa.ReviewBlackbox, Status: "PENDING", RequiredCases: []string{"case"}, Task: pipelineTask(cd, "engine.qa.execution.v4", "wave:BLACKBOX")}
	s := &State{RunID: "run", NativeRoot: t.TempDir(), RouteConfirmed: true, SelectedGates: []string{"blackbox"}, RequirementRevisions: []ConfirmedRevision{{Revision: "req", Source: RequirementSourceIntake, Classification: RequirementClassificationIntake, StateRevision: 1}}, Validation: &Validation{RequirementRevision: "req", Generation: 0, Candidate: &candidate, Sets: map[qa.ReviewKind]*CaseSet{qa.ReviewBlackbox: {Version: "version", Manifest: manifest}}}, NativeResources: map[string]NativeResource{}, PendingHostActions: map[string]HostActionIntent{}, HostActionReceipts: map[string]HostActionReceipt{}, DispatchBindings: map[string]WorkBinding{}}
	wave := ValidationWave{ID: "wave", Candidate: candidate, RequirementRevision: "req", Generation: 0, RouteDigest: s.validationRouteDigest(s.RouteConfirmed), Scope: qa.ScopeAffected, Status: "COLLECTING", Coverage: qa.CoverageContract{RequiredSources: qa.RequiredSources{Binding: binding, Sources: []qa.RequiredSource{{SourceID: "source", Category: qa.ProductRequirement, Applicability: qa.QAApplicability}}}, SelectedKinds: []qa.ReviewKind{qa.ReviewBlackbox}, Candidate: &candidate, Manifests: []qa.AcceptanceManifest{manifest}}, Reviews: []qa.ReviewResult{review}, Targets: map[string]*ValidationTarget{target.Task.String(): target}}
	s.Validation.Waves = []ValidationWave{wave}
	resource := s.taskResource(target.Task, cd)
	resource.Status, resource.Identity = "READY", candidate.Identity
	s.NativeResources[resource.ID] = resource
	if _, _, err := s.executionContract(target.Mode, s.currentValidationWave()); err != nil {
		t.Fatal(err)
	}
	return s, cd, target
}

func (s *State) qaExecutionFacts(target *ValidationTarget, cd *definition.CompiledDefinition) []ExecutionFact {
	return s.qaExecutionInput(target, cd).ExecutionFacts
}

func nextQACheck(s *State, task TaskKey, cd *definition.CompiledDefinition) (CheckParameters, bool) {
	ready := s.readyQAChecks(task, cd)
	if len(ready) == 0 {
		return CheckParameters{}, false
	}
	return ready[0], true
}

func (s *State) qaCommandPlans(target *ValidationTarget, cd *definition.CompiledDefinition) []CheckParameters {
	plans, _ := s.qaCheckPlans(target, cd)
	return missingQACommands(plans)
}

func addQAOperationReceipt(t *testing.T, s *State, p CheckParameters, stdout string, exit int) HostActionIntent {
	t.Helper()
	params, _ := normalizeHostActionParams(p)
	id := "qa-operation:" + digestOfCanonical(p)
	intent := s.latestNativeIntent("check:" + digestOfCanonical(p))
	if intent.ActionID != "" {
		id = intent.ActionID
	} else {
		intent = HostActionIntent{ActionID: id, Operation: HostActionExecuteAdapterOperation, PayloadDigest: digestOfCanonical(p), Adapter: &AdapterHostAction{Operation: "op.check", Schema: "schema.check", Params: params}, Correlation: "check:" + digestOfCanonical(p)}
	}
	proof := func(value string) CheckStreamProof {
		sum := sha256.Sum256([]byte(value))
		return CheckStreamProof{SHA256: hex.EncodeToString(sum[:]), Size: len(value)}
	}
	evidence := CheckEvidence{ParametersDigest: intent.PayloadDigest, SourceIdentity: p.SourceIdentity, SourceDigest: p.SourceDigest, WorkspaceID: p.WorkspaceID, RequestDigest: "request:" + id, Directory: "evidence:" + id, ExitCode: exit, Stdout: proof(stdout), Stderr: proof(""), StdoutText: stdout, Tool: "actual-tool", Environment: "actual-environment"}
	argv := p.QA.Operation.Argv
	if p.QA.Operation.Kind == qa.OperationShell {
		argv = commandfixture.Invocation(p.QA.Operation.Command)
	}
	invocation, err := json.Marshal(argv)
	if err != nil {
		t.Fatal(err)
	}
	evidence.Invocation = string(invocation)
	evidence.WorkingDirectory = filepath.Join(p.QA.WorkspaceRoot, p.QA.Directory)
	values, _ := normalizeHostActionParams(evidence)
	s.PendingHostActions[id] = intent
	s.HostActionReceipts[id] = HostActionReceipt{ActionID: id, AdapterOperation: "op.check", Status: HostActionStatusExecuted, AdapterEvidence: &AdapterEvidence{Values: values}}
	return intent
}

func TestCommonPreparationWaitsForCompleteConsumerCase(t *testing.T) {
	t.Parallel()
	s, cd, target := qaOperationState(t)
	s.currentValidationWave().Scope = qa.ScopeFull
	manifest := &s.currentValidationWave().Coverage.Manifests[0]
	manifest.SharedSteps[0].Operations = []qa.Operation{{Kind: qa.OperationShell, Command: commandfixture.Shell("printf re > prepared", "[IO.File]::WriteAllText('prepared','re')")}, {Kind: qa.OperationShell, Command: commandfixture.Shell("printf ady >> prepared", "[IO.File]::AppendAllText('prepared','ady')")}}
	manifest.Cases[0].Operations = []qa.Operation{{Kind: qa.OperationShell, Command: commandfixture.Shell("cat prepared", "[Console]::Write([IO.File]::ReadAllText('prepared'))")}, {Kind: qa.OperationShell, Command: commandfixture.Shell("cat prepared; exit 7", "[Console]::Write([IO.File]::ReadAllText('prepared')); exit 7")}}
	manifest.Cases[1].SharedSteps = []string{"setup"}
	plans, err := s.qaCheckPlans(target, cd)
	if err != nil || len(plans) != 7 {
		t.Fatal("approved shared consumer plans", err)
	}
	e := &Engine{cfg: Config{Definition: cd}}
	first, err := e.prepareAdapterIntent(s, 1, "op.check", plans[0], "")
	if err != nil {
		t.Fatal(err)
	}
	s.PendingHostActions[first.ActionID] = first
	second, err := e.prepareAdapterIntent(s, 2, "op.check", plans[4], "")
	if err != nil {
		t.Fatal(err)
	}
	s.PendingHostActions[second.ActionID] = second
	assertBlocked := func(state *State) {
		t.Helper()
		if state.qaCheckExecutionReady(second, cd, nil) || state.NativeActionWritable(second, cd) || state.ExecutableHostActions(cd)[second.ActionID].ActionID != "" {
			t.Fatal("other recipe started before the complete consumer case ended")
		}
	}
	assertBlocked(s)
	for _, plan := range plans[:3] {
		addQAOperationReceipt(t, s, plan, "ready", 0)
		assertBlocked(s)
	}
	raw, _ := json.Marshal(s)
	var restored State
	if err := json.Unmarshal(raw, &restored); err != nil {
		t.Fatal(err)
	}
	assertBlocked(&restored)
	completed := addQAOperationReceipt(t, &restored, plans[3], "ready", 7)
	if !restored.NativeActionWritable(second, cd) || restored.ExecutableHostActions(cd)[second.ActionID].ActionID != second.ActionID {
		t.Fatal("complete negative-exit consumer retained the common environment")
	}
	restored.ReconciledEffects = map[string]ReconciledEffect{completed.ActionID: {Intent: &completed, Status: "FULFILLED"}}
	delete(restored.PendingHostActions, completed.ActionID)
	if !restored.qaCheckExecutionReady(second, cd, nil) {
		t.Fatal("reconciled consumer receipt did not release the common environment")
	}
	for _, plan := range plans[:4] {
		if _, done := restored.executionCheckReceipt(plan); !done {
			t.Fatal("released original operation lost its exact receipt")
		}
	}
	t.Run("repair", func(t *testing.T) {
		s, cd, target := qaOperationState(t)
		wave := s.currentValidationWave()
		wave.Scope = qa.ScopeFull
		wave.Coverage.Manifests[0].Cases[1].SharedSteps = []string{"setup"}
		wave.Repair = &ValidationRepair{Task: pipelineTask(cd, "engine.repair.v7", "original-repair")}
		originalBinding := WorkBinding{Task: wave.Repair.Task, WaveID: wave.ID, WorkspaceID: "repair-edit"}
		original := WorkerResult{WorkerResultPayload: WorkerResultPayload{ActionID: "repair-edit", Outcome: OutcomePass, Validation: &ValidationResult{Binding: originalBinding, Status: "PASS", Development: &DevelopmentEvidence{Paths: []string{"app"}, AffectedCases: []string{"case", "complement"}}}}}
		s.Results = map[string]WorkerResult{original.ActionID: original}
		s.DispatchBindings[original.ActionID] = originalBinding
		params, _ := normalizeHostActionParams(CandidateParameters{Stage: "CHECK_SOURCE", WorkspaceID: originalBinding.WorkspaceID, SourceTasks: []TaskKey{originalBinding.Task}, Paths: original.Validation.Development.Paths})
		freeze := HostActionIntent{ActionID: "repair-source", PayloadDigest: digestOfCanonical(params), Adapter: &AdapterHostAction{Operation: "op.candidate", Params: params}}
		proof := CandidateEvidence{ParametersDigest: freeze.PayloadDigest, WorkspaceID: originalBinding.WorkspaceID, Identity: "repaired-candidate", Digest: "repaired-tree", Paths: original.Validation.Development.Paths}
		values, _ := normalizeHostActionParams(proof)
		s.PendingHostActions[freeze.ActionID] = freeze
		s.HostActionReceipts[freeze.ActionID] = HostActionReceipt{ActionID: freeze.ActionID, AdapterOperation: "op.candidate", Status: HostActionStatusExecuted, AdapterEvidence: &AdapterEvidence{Values: values}}
		binding := s.validationBinding(target.Task, cd)
		binding.Task = pipelineTask(cd, "engine.repair.verify.v2", "approved-repair-comparison")
		binding.Candidate, binding.VerificationSource, binding.PureP2 = proof.Identity, original.ActionID, true
		resource := s.NativeResources[binding.WorkspaceID]
		resource.Source, resource.Identity = proof.Identity, proof.Identity
		s.NativeResources[resource.ID] = resource
		s.DispatchBindings["repair-comparison"] = binding
		s.RequirementRevisions[0].WorkDecisions = []RequirementWorkDecision{{Work: RequirementWork{Task: binding.Task}, Disposition: RequirementWorkCarry}}
		context := repairComparison{binding: binding, resource: resource, source: proof, wave: wave, originals: []WorkerResult{original}, paths: original.Validation.Development.Paths, affected: original.Validation.Development.AffectedCases}
		plans, err := s.repairComparisonPlans(context, cd)
		if err != nil || len(plans) != 4 {
			t.Fatal("repair approved shared consumer plans", err)
		}
		addQAOperationReceipt(t, s, plans[0], "ready", 0)
		raw, err := json.Marshal(s)
		if err != nil {
			t.Fatal(err)
		}
		var restored State
		if err := json.Unmarshal(raw, &restored); err != nil {
			t.Fatal(err)
		}
		s = &restored
		recovered, found := s.repairComparisonContext(binding.Task, cd)
		if !found || recovered.binding != binding || recovered.source.Identity != proof.Identity || !reflect.DeepEqual(recovered.affected, context.affected) {
			t.Fatal("original repair receipt did not reconstruct its precise comparison context")
		}
		restoredPlans, err := s.repairComparisonPlans(recovered, cd)
		if err != nil || !reflect.DeepEqual(restoredPlans, plans) {
			t.Fatal("repair recovery changed the original case environment or operation", err)
		}
		e := &Engine{cfg: Config{Definition: cd}}
		if _, err := e.prepareAdapterIntent(s, 1, "op.check", plans[2], ""); err == nil {
			t.Fatal("repair signing bypassed its original consumer receipt")
		}
		consumer, err := e.prepareAdapterIntent(s, 1, "op.check", plans[1], "")
		if err != nil || !s.qaCheckExecutionReady(consumer, cd, nil) {
			t.Fatal("original repair consumer was not executable", err)
		}
		s.PendingHostActions[consumer.ActionID] = consumer
		addQAOperationReceipt(t, s, plans[1], "ready", 7)
		second, err := e.prepareAdapterIntent(s, 2, "op.check", plans[2], "")
		if err != nil {
			t.Fatal("ended repair consumer did not release the signing frontier", err)
		}
		s.PendingHostActions[second.ActionID] = second
		for _, intent := range []HostActionIntent{consumer, second} {
			issued, err := checkParameters(intent)
			if err != nil || !reflect.DeepEqual(issued.QA.Execution.ExpectedCaseIDs, context.affected) {
				t.Fatal("signed repair operation lost its frozen case environment identity", err)
			}
		}
		if !s.qaCheckExecutionReady(second, cd, nil) || !s.NativeActionWritable(second, cd) || s.ExecutableHostActions(cd)[second.ActionID].ActionID == "" {
			t.Fatal("repair negative-exit consumer did not release its original common environment")
		}
	})
}

func TestActionsOfOneCommitKeepSeparateIDs(t *testing.T) {
	s, cd, target := qaOperationState(t)
	s.currentValidationWave().Scope = qa.ScopeFull
	manifest := &s.currentValidationWave().Coverage.Manifests[0]
	manifest.SharedSteps, s.currentValidationWave().Reviews[0].SharedStepDecisions = nil, nil
	for i := range manifest.Cases {
		manifest.Cases[i].SharedSteps = nil
		manifest.Cases[i].Operations = []qa.Operation{{Kind: qa.OperationShell, Command: "run-" + manifest.Cases[i].CaseID}}
	}
	plans, err := s.qaCheckPlans(target, cd)
	if err != nil || len(plans) != 2 {
		t.Fatal("independent case plans", plans, err)
	}
	e := &Engine{cfg: Config{Definition: cd}}
	for range plans {
		if changed, err := e.advanceQAOperations(s, 7); err != nil {
			t.Fatal(changed, err)
		}
	}
	issued := map[string]bool{}
	for id, intent := range s.PendingHostActions {
		if intent.Adapter == nil || intent.Adapter.Operation != "op.check" {
			continue
		}
		if intent.ActionID != id || intent.Revision != 7 {
			t.Fatalf("check is not registered under its own ID: %s %+v", id, intent)
		}
		issued[intent.Correlation] = true
	}
	for _, plan := range plans {
		if !issued["check:"+digestOfCanonical(plan)] {
			t.Fatalf("one commit lost the check of case %s: %v", plan.QA.CaseID, issued)
		}
	}
}

func TestPreparationDependenciesKeepIndependentCasesExecutable(t *testing.T) {
	t.Parallel()
	for _, relation := range []string{"no-preparation", "independent", "different-preparation", "same-content", "private-prefix", "independent-artifacts", "overlapping-artifacts", "disjoint-artifacts"} {
		t.Run(relation, func(t *testing.T) {
			s, cd, target := qaOperationState(t)
			s.currentValidationWave().Scope = qa.ScopeFull
			manifest := &s.currentValidationWave().Coverage.Manifests[0]
			manifest.Cases[1].SharedSteps = []string{"setup"}
			switch relation {
			case "no-preparation":
				manifest.Cases[1].SharedSteps = nil
			case "independent":
				manifest.SharedSteps[0].Independent = true
			case "independent-artifacts":
				manifest.SharedSteps[0].Independent = true
				manifest.SharedSteps[0].Artifacts = []string{"qa-evidence/native-events.jsonl"}
			case "different-preparation", "same-content", "private-prefix":
				other := manifest.SharedSteps[0]
				other.ID = "other-preparation"
				if relation == "different-preparation" {
					other.Operations = []qa.Operation{{Kind: qa.OperationShell, Command: commandfixture.Shell("printf other", "[Console]::Write('other')")}}
				}
				if relation == "private-prefix" {
					other.Independent = true
				}
				manifest.SharedSteps = append(manifest.SharedSteps, other)
				manifest.Cases[1].SharedSteps = []string{other.ID}
				if relation == "private-prefix" {
					manifest.Cases[1].SharedSteps = append(manifest.Cases[1].SharedSteps, "setup")
				}
				s.currentValidationWave().Reviews[0].SharedStepDecisions = append(s.currentValidationWave().Reviews[0].SharedStepDecisions, qa.ReviewDecision{ID: other.ID, Status: qa.StatusPass})
			case "overlapping-artifacts", "disjoint-artifacts":
				step := &manifest.SharedSteps[0]
				step.Artifacts = []string{"qa-evidence"}
				other := *step
				other.ID = "other-preparation"
				other.Artifacts = []string{"qa-evidence/native-events.jsonl"}
				if relation == "disjoint-artifacts" {
					other.Artifacts = []string{"qa-evidence-other/native-events.jsonl"}
				}
				manifest.SharedSteps = append(manifest.SharedSteps, other)
				manifest.Cases[1].SharedSteps = []string{other.ID}
				s.currentValidationWave().Reviews[0].SharedStepDecisions = append(s.currentValidationWave().Reviews[0].SharedStepDecisions, qa.ReviewDecision{ID: other.ID, Status: qa.StatusPass})
			}
			plans, err := s.qaCheckPlans(target, cd)
			if err != nil {
				t.Fatal(err)
			}
			e := &Engine{cfg: Config{Definition: cd}}
			var intents []HostActionIntent
			for _, plan := range []CheckParameters{plans[0], plans[2]} {
				intent, err := e.prepareAdapterIntent(s, uint64(len(intents)+1), "op.check", plan, "")
				if err != nil {
					t.Fatal(err)
				}
				intents = append(intents, intent)
				s.PendingHostActions[intent.ActionID] = intent
			}
			want := relation != "same-content" && relation != "overlapping-artifacts"
			if s.qaCheckExecutionReady(intents[1], cd, nil) != want || s.NativeActionWritable(intents[1], cd) != want || (s.ExecutableHostActions(cd)[intents[1].ActionID].ActionID != "") != want {
				t.Fatal("approved preparation relation did not determine launch dependency")
			}
			if relation == "private-prefix" {
				addQAOperationReceipt(t, s, plans[2], "private", 0)
				common, err := e.prepareAdapterIntent(s, 3, "op.check", plans[3], "")
				if err != nil || s.qaCheckExecutionReady(common, cd, nil) {
					t.Fatal("private prefix acquired the later common environment", err)
				}
			}
		})
	}
}

func TestFailedPreparationEndsItsCaseAsAFailure(t *testing.T) {
	t.Parallel()
	s, cd, target := qaOperationState(t)
	wave := s.currentValidationWave()
	wave.Scope = qa.ScopeFull
	manifest := &wave.Coverage.Manifests[0]
	step := &manifest.SharedSteps[0]
	step.Independent = true
	step.Artifacts = []string{"qa-evidence/native-events.jsonl"}
	manifest.Cases[1].SharedSteps = []string{step.ID}
	plans, err := s.qaCheckPlans(target, cd)
	if err != nil || len(plans) != 4 {
		t.Fatal("approved preparation and consumer commands", err)
	}
	addQAOperationReceipt(t, s, plans[0], "", 1)
	if next, ok := nextQACheck(s, target.Task, cd); !ok || next.QA.CaseID != plans[2].QA.CaseID {
		t.Error("failed preparation prevented the next case or scheduled its own consumer")
	}
	e := &Engine{cfg: Config{Definition: cd}}
	if _, err := e.prepareAdapterIntent(s, 2, "op.check", plans[1], ""); err == nil {
		t.Error("failed preparation allowed its own consumer to be signed")
	}
	addQAOperationReceipt(t, s, plans[1], "consumer cannot cure failed preparation", 7)
	addQAOperationReceipt(t, s, plans[2], "other preparation succeeded", 0)
	addQAOperationReceipt(t, s, plans[3], "expected rejection", 7)

	body, err := json.Marshal(s)
	if err != nil {
		t.Fatal(err)
	}
	var restored State
	if err := json.Unmarshal(body, &restored); err != nil {
		t.Fatal(err)
	}
	facts := restored.qaExecutionFacts(restored.currentValidationWave().Targets[target.Task.String()], cd)
	if len(facts) != 2 || len(facts[0].Operations) != 1 || !facts[0].Comparable() || facts[0].AllowsResult(qa.ExecutedPass) || !facts[0].AllowsResult(qa.ExecutedFail) {
		t.Error("the failed preparation did not leave its case to be judged as failed", facts)
	}
	if facts[1].CaseID != plans[2].QA.CaseID || !facts[1].AllowsResult(qa.ExecutedPass) || facts[1].Operations[1].Evidence.ExitCode != 7 {
		t.Error("recovery discarded a valid case exit")
	}
}

func TestCommonPreparationWaitsForUnknownAndReleasesExecutionError(t *testing.T) {
	t.Parallel()
	s, cd, target := qaOperationState(t)
	s.currentValidationWave().Scope = qa.ScopeFull
	s.currentValidationWave().Coverage.Manifests[0].Cases[1].SharedSteps = []string{"setup"}
	plans, err := s.qaCheckPlans(target, cd)
	if err != nil {
		t.Fatal(err)
	}
	e := &Engine{cfg: Config{Definition: cd}}
	original, err := e.prepareAdapterIntent(s, 1, "op.check", plans[0], "")
	if err != nil {
		t.Fatal(err)
	}
	s.PendingHostActions[original.ActionID] = original
	second, err := e.prepareAdapterIntent(s, 2, "op.check", plans[2], "")
	if err != nil {
		t.Fatal(err)
	}
	s.PendingHostActions[second.ActionID] = second
	first := addQAOperationReceipt(t, s, plans[0], "", 0)
	receipt := s.HostActionReceipts[first.ActionID]
	receipt.Status = HostActionStatusUnknown
	s.HostActionReceipts[first.ActionID] = receipt
	if s.qaCheckExecutionReady(second, cd, nil) {
		t.Fatal("unknown original execution released its common environment")
	}
	receipt.Status = HostActionStatusExecuted
	var evidence CheckEvidence
	if err := decodeAdapterValues(receipt, &evidence); err != nil {
		t.Fatal(err)
	}
	evidence.Error = "original process ended without complete execution"
	receipt.AdapterEvidence.Values, _ = normalizeHostActionParams(evidence)
	s.HostActionReceipts[first.ActionID] = receipt
	if !s.qaCheckExecutionReady(second, cd, nil) || !s.NativeActionWritable(second, cd) {
		t.Fatal("ended execution error blocked the other original case")
	}
	if _, err := e.prepareAdapterIntent(s, 3, "op.check", plans[1], ""); err == nil {
		t.Fatal("failed original case continued its consumer")
	}
}

// Until the wave is frozen again for a carried requirement, its cases have no
// check that could be signed or started.
func TestQAChecksWaitForTheWaveOfTheCurrentRequirement(t *testing.T) {
	t.Parallel()
	s, cd, target := qaOperationState(t)
	e := &Engine{cfg: Config{Definition: cd}}
	s.currentValidationWave().RequirementRevision = "earlier"
	if made, err := e.advanceQAOperations(s, 2); err != nil || made {
		t.Fatal("a check was signed for content its wave did not freeze", s.PendingHostActions, err)
	}
	s.currentValidationWave().RequirementRevision = s.Validation.RequirementRevision
	if made, err := e.advanceQAOperations(s, 3); err != nil || !made {
		t.Fatal("the frozen wave did not release its check", err)
	}
	for _, intent := range s.PendingHostActions {
		if !s.checkInputsCurrent(intent, cd, nil) {
			t.Fatal("a check was signed outside the plan", target.Task)
		}
	}
}

func TestQAOperationsPreservePartitionOrderAndReceipts(t *testing.T) {
	t.Parallel()
	s, cd, target := qaOperationState(t)
	if s.qaComparisonReady(target, cd) {
		t.Fatal("comparison ready before any approved operation ran")
	}
	plans, err := s.qaCheckPlans(target, cd)
	if err != nil || len(plans) != 2 || plans[0].QA.Source != "shared:setup" || plans[1].QA.Source != "case:case" || plans[1].QA.Operation.Argv[1] != "" || plans[1].QA.Operation.Stdin != "input" {
		t.Fatalf("case deduplication/shared prefix/partition: %#v %v", plans, err)
	}
	for ordinal, expected := range plans {
		actual, ready := nextQACheck(s, target.Task, cd)
		if !ready || !reflect.DeepEqual(actual, expected) || actual.QA.Ordinal != ordinal {
			t.Fatalf("approved sequential operation: %+v", actual)
		}
		exit := 0
		if ordinal == 1 {
			exit = 7
		}
		intent := addQAOperationReceipt(t, s, actual, "operation-output:"+actual.QA.Source, exit)
		if !s.checkInputsCurrent(intent, cd, nil) {
			t.Fatal("settled approved receipt became noncurrent")
		}
		if ordinal == 0 && s.qaComparisonReady(target, cd) {
			t.Fatal("partial operation prefix completed a case")
		}
	}
	if _, next := nextQACheck(s, target.Task, cd); next || !s.qaComparisonReady(target, cd) {
		t.Fatal("complete nonzero negative case was rerun or withheld from oracle comparison")
	}
	facts := s.qaExecutionFacts(target, cd)
	if len(facts) != 1 || len(facts[0].Operations) != 2 || facts[0].Operations[1].Evidence.ExitCode != 7 {
		t.Fatalf("original receipt projection: %+v", facts)
	}
	body, err := json.Marshal(s)
	if err != nil {
		t.Fatal(err)
	}
	var restored State
	if err := json.Unmarshal(body, &restored); err != nil {
		t.Fatal(err)
	}
	if _, next := nextQACheck(&restored, target.Task, cd); next || !reflect.DeepEqual(restored.qaExecutionFacts(restored.currentValidationWave().Targets[target.Task.String()], cd), facts) {
		t.Fatal("recovery repeated an executed prefix or changed original facts")
	}
	target.Execution = &qa.ExecutionReport{Records: []qa.ExecutionRecord{{ReviewKind: qa.ReviewBlackbox, SourceID: "source", PointID: "point", CaseID: "case", Result: qa.ExecutedPass}, {ReviewKind: qa.ReviewBlackbox, SourceID: "source", PointID: "other", CaseID: "case", Result: qa.ExecutedPass}}}
	if _, next := nextQACheck(s, target.Task, cd); next || s.qaComparisonReady(target, cd) {
		t.Fatal("completed case was resubmitted or reexecuted")
	}
	target.Execution = nil
	s.currentValidationWave().Coverage.Manifests[0].Cases[0].Operations[0].Stdin = "changed"
	if len(s.qaExecutionFacts(target, cd)) != 0 {
		t.Fatal("changed recipe reused an original receipt")
	}
}

func TestQACaseRecipeFailureCanBeReportedWithoutAnyComparison(t *testing.T) {
	t.Parallel()
	s, cd, target := qaOperationState(t)
	wave := s.currentValidationWave()
	wave.Scope = qa.ScopeFull
	item := &wave.Coverage.Manifests[0].Cases[0]
	item.SharedSteps, item.Operations = nil, nil
	operations := []qa.Operation{
		{Kind: qa.OperationArgv, Argv: []string{"./app", "prepare"}},
		{Kind: qa.OperationArgv, Argv: []string{"./missing"}},
		{Kind: qa.OperationArgv, Argv: []string{"./app", "compare"}},
	}
	addQACommandCheckpoint(s, ValidationResult{Binding: s.qaCheckBinding(target, cd), QACommands: []QACaseOperations{{CaseID: item.CaseID, Operations: operations}}})
	plans, err := s.qaCheckPlans(target, cd)
	if err != nil || len(plans) != 4 {
		t.Fatalf("approved case recipe and sibling: %v %v", plans, err)
	}
	first := addQAOperationReceipt(t, s, plans[0], "prepared", 0)
	if len(s.qaExecutionFacts(target, cd)) != 0 {
		t.Fatal("unfinished prefix is ready to compare")
	}
	failed := addQAOperationReceipt(t, s, plans[1], "", 127)
	receipt := s.HostActionReceipts[failed.ActionID]
	var evidence CheckEvidence
	if err := decodeAdapterValues(receipt, &evidence); err != nil {
		t.Fatal(err)
	}
	evidence.Error, evidence.Tool, evidence.Environment = "approved executable missing", "", ""
	receipt.AdapterEvidence.Values, _ = normalizeHostActionParams(evidence)
	s.HostActionReceipts[failed.ActionID] = receipt

	raw, err := json.Marshal(s)
	if err != nil {
		t.Fatal(err)
	}
	var restored State
	if err := json.Unmarshal(raw, &restored); err != nil {
		t.Fatal(err)
	}
	for _, state := range []*State{s, &restored} {
		current := state.currentValidationWave().Targets[target.Task.String()]
		facts := state.qaExecutionFacts(current, cd)
		if len(facts) != 1 || facts[0].Comparable() || len(facts[0].Operations) != 2 || facts[0].Operations[0].ActionID != first.ActionID || facts[0].Operations[1].ActionID != failed.ActionID {
			t.Fatalf("missing original failed operation and its completed prefix: %+v", facts)
		}
		if after, ready := nextQACheck(state, current.Task, cd); !ready || after.QA.CaseID != "complement" {
			t.Fatal("the failed case repeated its prefix, signed its suffix, or blocked its sibling")
		}
		result := ValidationResult{Checkpoint: true, Execution: &qa.ExecutionReport{Binding: plans[0].QA.Execution}, QACommandIssues: []QACommandIssue{{CaseID: item.CaseID, ActionID: failed.ActionID, Reason: evidence.Error}}}
		if err := state.acceptExecution(current, result, cd); err != nil || len(current.Execution.Records) != 0 {
			t.Fatal("command issue was not accepted as a checkpoint without a comparison verdict", err)
		}
	}
}

func TestBlackboxReopeningRequiresSameCandidateInputs(t *testing.T) {
	t.Parallel()
	s, cd, _ := qaOperationState(t)
	prior := *s.currentValidationWave()
	current := prior
	current.ID = "reopened"
	approveBlackboxReopening(t, s, &prior, &current, "case")
	if !s.onlyCasesRevised(&prior, &current) {
		t.Fatal("revised cases on the same candidate cannot retain its results")
	}
	for name, change := range map[string]func(*ValidationWave){
		"candidate":   func(w *ValidationWave) { w.Candidate = qa.ValidationCandidate{Identity: "new", Digest: "new-tree"} },
		"route":       func(w *ValidationWave) { w.RouteDigest = "different route" },
		"requirement": func(w *ValidationWave) { w.RequirementRevision = "different requirement" },
	} {
		changed := current
		change(&changed)
		if s.onlyCasesRevised(&prior, &changed) {
			t.Fatal("the original QA decision was reused on a different " + name)
		}
	}
	set := s.Validation.Sets[qa.ReviewBlackbox]
	s.RequirementRevisions[0].Coverage = &CoverageInventory{
		Sources: prior.Coverage.RequiredSources.Sources,
		Points:  set.Manifest.Points,
		Links:   []SourcePoint{{SourceID: "source", PointID: "point"}, {SourceID: "source", PointID: "other"}},
	}
	prior.Coverage = s.coverageContract(&prior.Candidate)
	prior.Status = validationInvalidated
	prior.Versions = map[qa.ReviewKind]string{qa.ReviewBlackbox: set.Version}
	gate := pipelineTask(cd, definition.HandlerGate, prior.ID+":quality")
	prior.Targets[gate.String()] = &ValidationTarget{Kind: validationTargetGate, Status: OutcomePass, Task: gate, Gate: "quality", ResultAction: "original-gate"}
	s.SelectedGates = append(s.SelectedGates, "quality")
	prior.RouteDigest = s.validationRouteDigest(s.RouteConfirmed)
	r := s.PendingAsks[current.AuthorizationRequest].Validation
	r.Kind, r.Binding = validationRequestQAArtifactRepair, WorkBinding{WaveID: prior.ID, CaseVersion: set.Version}
	s.Decisions[current.AuthorizationRequest] = RecordedDecision{Choice: "approve", Revision: 2, Validation: &ValidationDecision{}}
	s.Validation.Waves = []ValidationWave{prior}
	e := &Engine{cfg: Config{Definition: cd}}
	if !e.freezeValidationWave(s, qa.ScopeFull, "", nil) {
		t.Fatal("the revised cases could not freeze")
	}
	frozen := s.currentValidationWave()
	if frozen.AuthorizationRequest != current.AuthorizationRequest || frozen.Scope != qa.ScopeFull {
		t.Fatal("the revision replaced the original repair grant or implied a prior QA result", frozen.AuthorizationRequest, frozen.Scope)
	}
	gate = pipelineTask(cd, definition.HandlerGate, frozen.ID+":quality")
	if target := frozen.Targets[gate.String()]; target == nil || target.Status != OutcomePass || target.ResultAction != "original-gate" {
		t.Fatal("the unchanged gate lost its original PASS", target)
	}
	execution := pipelineTask(cd, definition.HandlerQAExecution, frozen.ID+":BLACKBOX")
	if target := frozen.Targets[execution.String()]; target == nil || target.Status != validationPending {
		t.Fatal("the revised cases lost QA or invented a missing QA result", target)
	}
}

// The waves that check one candidate with the same cases share a repair plan.
// Cases revised in between can show other problems, so they get their own plan.
func TestRevisedCasesStartAnotherRepairPlan(t *testing.T) {
	t.Parallel()
	for _, test := range []struct {
		name   string
		change func(t *testing.T, s *State, prior, current *ValidationWave)
		first  string
	}{
		{"same cases", func(*testing.T, *State, *ValidationWave, *ValidationWave) {}, "original"},
		{"blackbox reopened", func(t *testing.T, s *State, prior, current *ValidationWave) {
			approveBlackboxReopening(t, s, prior, current, "case")
		}, "current"},
		{"merge cases revised", func(_ *testing.T, _ *State, _, current *ValidationWave) {
			current.Versions = map[qa.ReviewKind]string{qa.ReviewMerge: "revised"}
		}, "current"},
		{"candidate changed", func(_ *testing.T, _ *State, _, current *ValidationWave) {
			current.Candidate = qa.ValidationCandidate{Identity: "new", Digest: "new-tree"}
		}, "current"},
	} {
		t.Run(test.name, func(t *testing.T) {
			s, cd, _ := qaOperationState(t)
			prior := *s.currentValidationWave()
			prior.ID, prior.Repair = "original", &ValidationRepair{Task: pipelineTask(cd, definition.HandlerRepair, "original")}
			current := prior
			current.ID, current.Repair = "current", nil
			test.change(t, s, &prior, &current)
			s.Validation.Waves = []ValidationWave{prior, current}
			s.DispatchBindings = map[string]WorkBinding{"repair": {Task: prior.Repair.Task, WaveID: "original"}}
			s.DispatchIssueRevisions = map[string]uint64{"repair": 7}
			wave := s.currentValidationWave()
			if first := s.waveProjections(wave)[0].ID; first != test.first {
				t.Fatalf("the repair plan belongs to wave %s, want %s", first, test.first)
			}
			if signed := s.signedCandidateRepair(wave) != nil; signed != (test.first == "original") {
				t.Fatal("the signed repair plan does not follow the checked cases", signed)
			}
		})
	}
}

func TestBlackboxReopeningTracesOriginalPassAcrossCaseRevisions(t *testing.T) {
	t.Parallel()
	s, _, target := qaOperationState(t)
	initial := &s.Validation.Waves[0]
	_, whitelist, err := s.executionContract(target.Mode, initial)
	if err != nil {
		t.Fatal(err)
	}
	edge := whitelist.Entries[slices.IndexFunc(whitelist.Entries, func(e qa.WhitelistEntry) bool { return e.CaseID == "case" })]
	original := qa.ExecutionRecord{ReviewKind: edge.ReviewKind, SourceID: edge.SourceID, PointID: edge.PointID, CaseID: edge.CaseID, Result: qa.ExecutedPass, Provenance: qa.ProvenanceExecuted, Observation: "original native evidence"}
	target.Status, target.ResultAction = OutcomePass, "original-comparison"
	target.Execution = &qa.ExecutionReport{Binding: qa.ExecutionBinding{Candidate: initial.Candidate}, Records: []qa.ExecutionRecord{original}}
	s.Results = map[string]WorkerResult{target.ResultAction: {WorkerResultPayload: WorkerResultPayload{Outcome: OutcomePass, Validation: &ValidationResult{Execution: target.Execution}}}}
	for _, id := range []string{"first-reopening", "next-reopening"} {
		prior := s.currentValidationWave()
		current := *prior
		current.ID = id
		current.Coverage.Manifests = slices.Clone(prior.Coverage.Manifests)
		manifest := &current.Coverage.Manifests[0]
		manifest.Cases = slices.Clone(manifest.Cases)
		manifest.Cases[1].Steps = id
		current.Versions = map[qa.ReviewKind]string{qa.ReviewBlackbox: manifest.Version()}
		approveBlackboxReopening(t, s, prior, &current, "complement")
		projected := *target
		projected.ResultAction = id + "-comparison"
		report := qa.ExecutionReport{Binding: qa.ExecutionBinding{Candidate: current.Candidate}, Records: []qa.ExecutionRecord{original.Inherited(initial.Candidate.Identity, "unchanged approved case")}}
		projected.Execution = &report
		current.Targets = map[string]*ValidationTarget{target.Task.String(): &projected}
		s.Validation.Waves = append(s.Validation.Waves, current)
		wave := s.currentValidationWave()
		baseline, authority := s.executionBaseline(wave, target.Mode)
		row, err := s.inheritedExecutionRecord(wave, baseline, authority, edge, "", "approved unchanged case")
		if err != nil || row.InheritedFromCandidate != initial.Candidate.Identity || row.Observation != original.Observation {
			t.Fatal("case revision lost the original executed PASS", row, err)
		}
		s.Results[projected.ResultAction] = WorkerResult{WorkerResultPayload: WorkerResultPayload{Outcome: OutcomePass, Validation: &ValidationResult{Execution: &report}}}
	}
	current := s.currentValidationWave()
	baseline, authority := s.executionBaseline(current, target.Mode)
	manifest := &current.Coverage.Manifests[0]
	manifest.SharedSteps = slices.Clone(manifest.SharedSteps)
	procedure := manifest.SharedSteps[0].Procedure
	manifest.SharedSteps[0].Procedure = "different setup used by the supposedly unchanged case"
	if _, err := s.inheritedExecutionRecord(current, baseline, authority, edge, "", "approved unchanged case"); err == nil {
		t.Fatal("a changed shared step retained the PASS for its affected case")
	}
	manifest.SharedSteps[0].Procedure = procedure
	manifest.Edges = slices.DeleteFunc(slices.Clone(manifest.Edges), func(e qa.CoverageEdge) bool { return e.CaseID == edge.CaseID && e.PointID != edge.PointID })
	if _, err := s.inheritedExecutionRecord(current, baseline, authority, edge, "", "approved unchanged case"); err == nil {
		t.Fatal("changed coverage retained PASS for an affected case")
	}
}

func approveBlackboxReopening(t *testing.T, s *State, prior, current *ValidationWave, affected string) {
	t.Helper()
	if s.PendingAsks == nil {
		s.PendingAsks = map[string]PendingAsk{}
		s.Decisions = map[string]RecordedDecision{}
	}
	summary, err := json.Marshal(validationSummary[QAReopenImpact]{Detail: QAReopenImpact{WaveID: prior.ID}})
	if err != nil {
		t.Fatal(err)
	}
	current.AuthorizationRequest = current.ID + "-approval"
	s.PendingAsks[current.AuthorizationRequest] = PendingAsk{Validation: &ValidationRequest{Kind: validationRequestThaw, Mode: qa.ReviewBlackbox, AffectedCases: []string{affected}, Summary: summary}}
	s.Decisions[current.AuthorizationRequest] = RecordedDecision{Choice: "approve", Validation: &ValidationDecision{}}
}

func TestSharedPreparationReceiptsRetainOriginalExecutionFacts(t *testing.T) {
	t.Parallel()
	s, cd, target := qaOperationState(t)
	s.currentValidationWave().Scope = qa.ScopeFull
	s.currentValidationWave().Coverage.Manifests[0].Cases[1].SharedSteps = []string{"setup"}
	plans, err := s.qaCheckPlans(target, cd)
	if err != nil || len(plans) != 4 {
		t.Fatal("approved shared preparation plans", err)
	}
	original := addQAOperationReceipt(t, s, plans[0], "ready", 0)
	originalParameters, err := checkParameters(original)
	if err != nil {
		t.Fatal(err)
	}
	recorded := s.HostActionReceipts[original.ActionID]
	var actual CheckEvidence
	if err := decodeAdapterValues(recorded, &actual); err != nil {
		t.Fatal(err)
	}
	actual.PreparationInput = "original-input"
	actual.PreparationArtifacts = map[string]string{"prepared": "original-artifact"}
	recorded.AdapterEvidence.Values, _ = normalizeHostActionParams(actual)
	s.HostActionReceipts[original.ActionID] = recorded
	shared := addQAOperationReceipt(t, s, plans[2], "ready", 0)
	reused := actual
	reused.PreparationSourceAction = original.ActionID
	receipt := s.HostActionReceipts[shared.ActionID]
	receipt.AdapterEvidence.Values, _ = normalizeHostActionParams(reused)
	s.HostActionReceipts[shared.ActionID] = receipt
	body, err := json.Marshal(s)
	if err != nil {
		t.Fatal(err)
	}
	var restored State
	if err := json.Unmarshal(body, &restored); err != nil {
		t.Fatal(err)
	}
	for _, state := range []*State{s, &restored} {
		before, _ := json.Marshal(state.HostActionReceipts)
		e := &Engine{cfg: Config{Definition: cd}}
		if err := e.applyNativeReceipt(state, shared, receipt); err != nil {
			t.Fatal("shared receipt lost its original execution", err)
		}
		fact, done := state.executionCheckReceipt(plans[2])
		if !done || fact.ActionID != original.ActionID || !reflect.DeepEqual(fact.Parameters, originalParameters) || !reflect.DeepEqual(fact.Evidence, reused) {
			t.Fatalf("shared receipt changed original parameters or evidence: %+v", fact)
		}
		changed := reused
		changed.RequestDigest = "another-execution"
		altered := receipt
		values, _ := normalizeHostActionParams(changed)
		altered.AdapterEvidence = &AdapterEvidence{Values: values}
		if err := e.applyNativeReceipt(state, shared, altered); err == nil {
			t.Fatal("shared receipt admitted changed original execution facts")
		}
		after, _ := json.Marshal(state.HostActionReceipts)
		if string(after) != string(before) {
			t.Fatal("receipt validation or lookup mutated recorded execution evidence")
		}
	}

	// A recovered reuse receipt can point to a completed process that failed.
	failed := actual
	failed.ExitCode = 1
	values, _ := normalizeHostActionParams(failed)
	recorded.AdapterEvidence = &AdapterEvidence{Values: values}
	restored.HostActionReceipts[original.ActionID] = recorded
	failed.PreparationSourceAction = original.ActionID
	values, _ = normalizeHostActionParams(failed)
	receipt.AdapterEvidence = &AdapterEvidence{Values: values}
	restored.HostActionReceipts[shared.ActionID] = receipt
	fact, done := restored.executionCheckReceipt(plans[2])
	if !done || fact.ActionID != original.ActionID || fact.Evidence.ExitCode != 1 || !fact.endsCase() {
		t.Fatal("recovery did not retain the original failed preparation as settled evidence")
	}
}

func TestQACoreRejectsTextOnlyAndChangedNativeFacts(t *testing.T) {
	t.Parallel()
	s, cd, target := qaOperationState(t)
	s.currentValidationWave().Scope = qa.ScopeFull
	// The second case belongs to the same approved full obligation.
	for {
		p, ready := nextQACheck(s, target.Task, cd)
		if !ready {
			break
		}
		addQAOperationReceipt(t, s, p, "actual:"+p.QA.Source, 0)
	}
	facts := s.qaExecutionFacts(target, cd)
	_, whitelist, err := s.executionContract(target.Mode, s.currentValidationWave())
	if err != nil {
		t.Fatal(err)
	}
	report := qa.ExecutionReport{Binding: facts[0].Operations[0].Parameters.QA.Execution}
	for _, fact := range facts {
		procedure, observation, err := fact.Render()
		if err != nil {
			t.Fatal(err)
		}
		for _, edge := range whitelist.Entries {
			if edge.CaseID == fact.CaseID {
				report.Records = append(report.Records, qa.ExecutionRecord{ReviewKind: edge.ReviewKind, SourceID: edge.SourceID, PointID: edge.PointID, CaseID: fact.CaseID, Procedure: procedure, Observation: observation, Comparison: "actual output matched the approved oracle", Result: qa.ExecutedPass, Provenance: qa.ProvenanceExecuted})
			}
		}
		report.Binding.ActualCaseIDs = append(report.Binding.ActualCaseIDs, fact.CaseID)
	}
	tool, environment := ExecutionIdentities(facts)
	changed := report
	changed.Records = append([]qa.ExecutionRecord(nil), report.Records...)
	changed.Records[0].Observation = "claimed PASS"
	result := ValidationResult{Execution: &changed, Tool: tool, Environment: environment}
	if s.acceptExecution(target, result, cd) == nil {
		t.Fatal("model text replaced original native facts")
	}
	result.Execution = &report
	if err := s.acceptExecution(target, result, cd); err != nil {
		t.Fatal(err)
	}
	if len(target.Execution.Records) != 3 {
		t.Fatal("once-run case lost a source/point edge")
	}
	if s.acceptExecution(target, result, cd) == nil {
		t.Fatal("completed evidence was resubmitted")
	}
}

func TestQACheckPlansNeverReadGoSource(t *testing.T) {
	t.Parallel()
	s, cd, target := qaOperationState(t)
	manifest := &s.currentValidationWave().Coverage.Manifests[0]
	manifest.Cases[0].Operations = nil
	manifest.Binding.ReviewKind = qa.ReviewWhitebox
	// Use the whitebox contract, with an absent frozen-file path. Core planning
	// must carry the approved ref; the native adapter owns file parsing.
	manifest.Binding.ReviewKind = qa.ReviewWhitebox
	manifest.Cases[0].PublicEntry, manifest.Cases[0].Preconditions, manifest.Cases[0].Steps = "", "", ""
	manifest.Cases[0].TestRef = "missing/app_test.go::TestActual"
	manifest.Cases = manifest.Cases[:1]
	manifest.Edges = manifest.Edges[:2]
	for i := range manifest.Edges {
		manifest.Edges[i].ReviewKind = qa.ReviewWhitebox
	}
	target.Mode = qa.ReviewWhitebox
	target.Task = TaskKey{Node: target.Task.Node, Step: target.Task.Step, Scope: "wave:WHITEBOX"}
	wave := s.currentValidationWave()
	wave.Targets = map[string]*ValidationTarget{target.Task.String(): target}
	wave.Coverage.SelectedKinds = []qa.ReviewKind{qa.ReviewWhitebox}
	wave.Reviews[0].Binding = manifest.Binding
	wave.Reviews[0].CaseDecisions = wave.Reviews[0].CaseDecisions[:1]
	resource := s.taskResource(target.Task, cd)
	resource.Status, resource.Identity = "READY", wave.Candidate.Identity
	s.NativeResources[resource.ID] = resource
	plans, err := s.qaCheckPlans(target, cd)
	if err != nil || len(plans) != 2 || plans[1].QA.GoTestRef != "missing/app_test.go::TestActual" || plans[1].QA.Operation.Kind != "" {
		t.Fatalf("core read or reconstructed Go source: %+v %v", plans, err)
	}
}

func TestQACarriedDutyPreservesNativeRecipesAndReceipts(t *testing.T) {
	t.Parallel()
	s, cd, target := qaOperationState(t)
	s.Validation.Sets[target.Mode].Status = validationFrozen
	plans, err := s.qaCheckPlans(target, cd)
	if err != nil {
		t.Fatal(err)
	}
	binding := plans[0].Binding
	s.setAttemptsFixture(map[TaskKey]Attempt{target.Task: {Work: &binding}}, false)
	for _, p := range plans {
		addQAOperationReceipt(t, s, p, "original:"+p.QA.Source, 7)
	}
	facts := s.qaExecutionFacts(target, cd)
	raw, err := json.Marshal(s.currentValidationWave())
	if err != nil {
		t.Fatal(err)
	}
	var current ValidationWave
	if err := json.Unmarshal(raw, &current); err != nil {
		t.Fatal(err)
	}
	s.Validation.Waves[0].Status = "INVALIDATED"
	current.ID, current.Generation, current.RequirementRevision = "carried-wave", 2, "new-req"
	// Candidate rebuilding suspends execution without discarding the carried
	// exhausted duty that the next frozen wave must retain.
	s.RequirementRevisions = append(s.RequirementRevisions, ConfirmedRevision{Revision: "new-req", StateRevision: 2, WorkDecisions: []RequirementWorkDecision{{Work: RequirementWork{Task: target.Task}, Disposition: RequirementWorkCarry}}})
	s.Validation.Generation, s.Validation.RequirementRevision = 2, "new-req"
	if !s.validationWorkOwed(binding, cd) || len(s.qaExecutionFacts(target, cd)) != 0 {
		t.Fatal("candidate rebuilding lost carried duty or allowed premature execution")
	}
	s.Validation.Waves = append(s.Validation.Waves, current)
	target = s.currentValidationWave().Targets[target.Task.String()]
	assertCarried := func(state *State) {
		t.Helper()
		if !state.validationWorkOwed(binding, cd) {
			t.Fatal("confirmed carried duty is not owed")
		}
		got, err := state.qaCheckPlans(target, cd)
		if err != nil || !reflect.DeepEqual(got, plans) {
			t.Fatalf("carried recipes changed: %+v %v", got, err)
		}
		if !reflect.DeepEqual(state.qaExecutionFacts(target, cd), facts) {
			t.Fatal("carried receipts changed")
		}
		if _, ready := nextQACheck(state, target.Task, cd); ready {
			t.Fatal("carried executed operation was reissued")
		}
		for _, p := range plans {
			if !state.qaCheckInputsCurrent(p, nil) {
				t.Fatal("original native check lost its carried authority")
			}
		}
	}
	assertCarried(s)
	raw, err = json.Marshal(s)
	if err != nil {
		t.Fatal(err)
	}
	var reopened State
	if err := json.Unmarshal(raw, &reopened); err != nil {
		t.Fatal(err)
	}
	assertCarried(&reopened)
	for _, change := range []string{"redo", "candidate", "scope", "cases", "ended"} {
		t.Run(change, func(t *testing.T) {
			var changed State
			if err := json.Unmarshal(raw, &changed); err != nil {
				t.Fatal(err)
			}
			wave := changed.currentValidationWave()
			switch change {
			case "redo":
				changed.RequirementRevisions[1].WorkDecisions[0].Disposition = RequirementWorkRedo
			case "candidate":
				wave.Candidate.Digest = "different-tree"
			case "scope":
				wave.Scope = qa.ScopeFull
			case "cases":
				wave.Versions = map[qa.ReviewKind]string{qa.ReviewBlackbox: "different-cases"}
				wave.Coverage.Manifests[0].Cases[0].Operations[0].Stdin = "different-input"
			case "ended":
				wave.Status = "COMPLETE"
			}
			if changed.validationWorkOwed(binding, cd) || len(changed.qaExecutionFacts(target, cd)) != 0 {
				t.Fatal("changed or unconfirmed duty reused native receipts")
			}
			for _, p := range plans {
				if changed.qaCheckInputsCurrent(p, nil) {
					t.Fatal("original native check remained authorized for changed duty")
				}
			}
		})
	}
}

func TestRequirementBarrierPreservesQAReceiptsAndFreezesExecution(t *testing.T) {
	t.Parallel()
	for _, executed := range []bool{false, true} {
		t.Run(map[bool]string{false: "awaiting-operation", true: "completed-operation"}[executed], func(t *testing.T) {
			s, cd, target := qaOperationState(t)
			plans, err := s.qaCheckPlans(target, cd)
			if err != nil {
				t.Fatal(err)
			}
			var intent HostActionIntent
			if executed {
				for _, p := range plans {
					intent = addQAOperationReceipt(t, s, p, "actual output", 0)
				}
			} else {
				p, ready := nextQACheck(s, target.Task, cd)
				if !ready {
					t.Fatal("approved operation was not eligible before the requirement barrier")
				}
				e := &Engine{cfg: Config{Definition: cd}}
				intent, err = e.prepareAdapterIntent(s, 1, "op.check", p, "")
				if err != nil {
					t.Fatal(err)
				}
				s.PendingHostActions[intent.ActionID] = intent
				if !s.NativeActionWritable(intent, cd) {
					t.Fatal("issued QA operation was not writable before the requirement barrier")
				}
			}
			facts := s.qaExecutionFacts(target, cd)
			receipts, err := json.Marshal(s.HostActionReceipts)
			if err != nil {
				t.Fatal(err)
			}
			s.PendingAsks = map[string]PendingAsk{"requirement": {RequestID: "requirement", Control: ControlRequestRequirementChange}}
			got, err := s.qaCheckPlans(target, cd)
			if err != nil || !reflect.DeepEqual(got, plans) {
				t.Fatalf("requirement barrier changed the original frozen recipe: %+v %v", got, err)
			}
			if !reflect.DeepEqual(s.qaExecutionFacts(target, cd), facts) {
				t.Fatal("requirement barrier changed completed execution facts")
			}
			if _, ready := nextQACheck(s, target.Task, cd); ready {
				t.Fatal("requirement barrier allowed a new native QA execution")
			}
			if s.NativeActionWritable(intent, cd) {
				t.Fatal("requirement barrier allowed an issued native QA writer")
			}
			after, err := json.Marshal(s.HostActionReceipts)
			if err != nil || string(after) != string(receipts) {
				t.Fatal("read-only QA projection changed native receipts")
			}
		})
	}
}

func TestRepairComparisonStopsAfterGoTestDidNotExecute(t *testing.T) {
	for _, exitCode := range []int{0, 1} {
		t.Run(fmt.Sprint(exitCode), func(t *testing.T) {
			s, cd, target := qaOperationState(t)
			wave := s.currentValidationWave()
			wave.Scope = qa.ScopeFull
			manifest := &wave.Coverage.Manifests[0]
			manifest.Binding.ReviewKind = qa.ReviewWhitebox
			manifest.SharedSteps = nil
			for i := range manifest.Cases {
				manifest.Cases[i].SharedSteps = nil
			}
			manifest.Cases[0].Operations = nil
			manifest.Cases[0].TestRef = "app_test.go::TestActual"
			for i := range manifest.Edges {
				manifest.Edges[i].ReviewKind = qa.ReviewWhitebox
			}
			wave.Coverage.SelectedKinds = []qa.ReviewKind{qa.ReviewWhitebox}
			wave.Reviews[0].Binding = manifest.Binding
			wave.Repair = &ValidationRepair{Task: pipelineTask(cd, "engine.repair.v7", "original-repair")}
			originalBinding := WorkBinding{Task: wave.Repair.Task, WaveID: wave.ID, WorkspaceID: "repair-edit"}
			original := WorkerResult{WorkerResultPayload: WorkerResultPayload{ActionID: "repair-edit", Outcome: OutcomePass, Validation: &ValidationResult{Binding: originalBinding, Status: "PASS", Development: &DevelopmentEvidence{Paths: []string{"app"}, AffectedCases: []string{"case", "complement"}}}}}
			s.Results = map[string]WorkerResult{original.ActionID: original}
			s.DispatchBindings[original.ActionID] = originalBinding
			params, _ := normalizeHostActionParams(CandidateParameters{Stage: "CHECK_SOURCE", WorkspaceID: originalBinding.WorkspaceID, SourceTasks: []TaskKey{originalBinding.Task}, Paths: original.Validation.Development.Paths})
			freeze := HostActionIntent{ActionID: "repair-source", PayloadDigest: digestOfCanonical(params), Adapter: &AdapterHostAction{Operation: "op.candidate", Params: params}}
			proof := CandidateEvidence{ParametersDigest: freeze.PayloadDigest, WorkspaceID: originalBinding.WorkspaceID, Identity: "repaired-candidate", Digest: "repaired-tree", Paths: original.Validation.Development.Paths}
			values, _ := normalizeHostActionParams(proof)
			s.PendingHostActions[freeze.ActionID] = freeze
			s.HostActionReceipts[freeze.ActionID] = HostActionReceipt{ActionID: freeze.ActionID, AdapterOperation: "op.candidate", Status: HostActionStatusExecuted, AdapterEvidence: &AdapterEvidence{Values: values}}
			binding := s.validationBinding(target.Task, cd)
			binding.Task = pipelineTask(cd, "engine.repair.verify.v2", "approved-repair-comparison")
			binding.Candidate, binding.VerificationSource, binding.PureP2 = proof.Identity, original.ActionID, true
			resource := s.NativeResources[binding.WorkspaceID]
			resource.Source, resource.Identity = proof.Identity, proof.Identity
			s.NativeResources[resource.ID] = resource
			s.DispatchBindings["repair-comparison"] = binding
			s.RequirementRevisions[0].WorkDecisions = []RequirementWorkDecision{{Work: RequirementWork{Task: binding.Task}, Disposition: RequirementWorkCarry}}
			context := repairComparison{binding: binding, resource: resource, source: proof, wave: wave, originals: []WorkerResult{original}, paths: original.Validation.Development.Paths, affected: original.Validation.Development.AffectedCases}

			plans, err := s.repairComparisonPlans(context, cd)
			if err != nil || len(plans) != 2 || plans[0].QA.GoTestRef == "" {
				t.Fatalf("plans: %+v %v", plans, err)
			}
			intent := addQAOperationReceipt(t, s, plans[0], "", exitCode)
			receipt := s.HostActionReceipts[intent.ActionID]
			var evidence CheckEvidence
			if err := decodeAdapterValues(receipt, &evidence); err != nil {
				t.Fatal(err)
			}
			operation, err := qa.GoTestOperation(plans[0].QA.GoTestRef)
			if err != nil {
				t.Fatal(err)
			}
			invocation, _ := json.Marshal(operation.Operation.Argv)
			evidence.Invocation, evidence.GoTestName, evidence.GoResult = string(invocation), operation.GoTestName, "not-executed"
			receipt.AdapterEvidence.Values, _ = normalizeHostActionParams(evidence)
			s.HostActionReceipts[intent.ActionID] = receipt
			if _, ok := s.executionCheckReceipt(plans[0]); !ok {
				t.Fatal("original Go receipt was not accepted")
			}
			e := &Engine{cfg: Config{Definition: cd}}
			for _, restored := range []bool{false, true} {
				if restored {
					raw, _ := json.Marshal(s)
					var state State
					if err := json.Unmarshal(raw, &state); err != nil {
						t.Fatal(err)
					}
					s = &state
				}
				if changed, err := e.advanceRepairComparisons(s, 2); err != nil || changed {
					t.Fatalf("not-executed must stop signing and report failure: changed=%v err=%v", changed, err)
				}
				if failure := s.repairVerificationFailure(cd); failure == nil {
					t.Fatal("not-executed lost repair failure routing")
				}
			}
			view, err := NewPlanningState(cd.Version, PhaseDevelopmentParallel)
			if err != nil {
				t.Fatal(err)
			}
			s.PlanningState = *view
			s.Completed = append(s.Completed, "entry.registered", "development.plan")
			s.currentValidationWave().Targets[target.Task.String()].Status = "PASS"
			s.RunProvider = testProvider
			s.Topology = &TopologyBinding{Decision: "single"}
			s.FlowSelection = &FlowSelection{Disabled: []string{"product-review", "start-readiness"}}
			confirmation := reviewConfirmation()
			confirmation.RequirementRevision = "req"
			s.IntakeConfirmationReceipt = confirmation
			s.IntakeReceipt = &IntakeReceipt{Revision: 1, Confirmation: *confirmation}
			for _, set := range s.Validation.Sets {
				set.LimitHistory = []review.LimitInterval{{Value: 3, Revision: 1}}
			}
			for i := range s.Validation.Waves {
				s.Validation.Waves[i].LimitHistory = []review.LimitInterval{{Value: 3, Revision: 1}}
			}
			edit := s.Results[original.ActionID]
			edit.Validation.Binding.RoundExecution.Revision = 1
			s.Results[original.ActionID] = edit
			s.DispatchBindings[original.ActionID] = edit.Validation.Binding

			s.AppliedConfigurations = []AppliedConfiguration{appliedAt(1, settings.DefaultConfiguration())}
			s.ReviewSeries = review.NewSetWithLimits(settings.DefaultRoundLimit, settings.DefaultRoundLimit, 1)
			s.normalizeCollections()
			store := mustStore(t, t.TempDir())
			engine, err := newFixtureEngine(store, Config{Definition: cd, Registry: definition.WorkflowRegistry()})
			if err != nil {
				t.Fatal(err)
			}
			for id, intent := range s.PendingHostActions {
				intent.Operation = HostActionExecuteAdapterOperation
				intent.Adapter.Schema, err = engine.schemaForOperation(intent.Adapter.Operation)
				if err != nil {
					t.Fatal(err)
				}
				s.PendingHostActions[id] = intent
			}
			delete(s.HostActionReceipts, intent.ActionID)
			if _, err := engine.seedState(s, 0, fixtureObservation{}); err != nil {
				t.Fatal(err)
			}
			event, err := NewAdapterHostActionReceiptEvent("not-executed-receipt", intent.ActionID, "op.check", testProvider, intent.Correlation, intent.PayloadDigest, HostActionStatusExecuted, "", "", receipt.AdapterEvidence.Values)
			if err != nil {
				t.Fatal(err)
			}
			if _, err := engine.Submit(event, fixtureObservation{}); err != nil {
				t.Fatalf("Submit must accept not-executed evidence and return repair failure instead of signing another check: %v", err)
			}
			accepted := engine.LoadMustSucceed(t)
			for repeat := 0; repeat < 2; repeat++ {
				plan, _, err := engine.Plan(fixtureObservation{})
				if err != nil {
					t.Fatal(err)
				}
				loaded := engine.LoadMustSucceed(t).State
				failure := loaded.repairVerificationFailure(cd)
				view := loaded.decisionView(cd)
				if plan == nil || failure == nil || !slices.ContainsFunc(view.OperatorFacts, func(f Fact) bool { return f.Key == intent.ActionID && f.Value == failure.Value }) || loaded.latestNativeIntent("check:"+digestOfCanonical(plans[1])).ActionID != "" {
					t.Fatalf("failed verification lost its exact failure projection: %+v", plan)
				}
				if _, err := engine.Submit(event, fixtureObservation{}); err != nil {
					t.Fatal(err)
				}
				replayed := engine.LoadMustSucceed(t)
				if replayed.Revision != accepted.Revision || len(replayed.State.HostActionReceipts) != len(accepted.State.HostActionReceipts) {
					t.Fatal("receipt replay repeated the accepted failure transaction")
				}
			}

		})
	}
}

func TestRepairComparisonRequiresCompleteCaseUnion(t *testing.T) {
	s, cd, target := qaOperationState(t)
	wave := s.currentValidationWave()
	wave.Scope = qa.ScopeFull
	manifest := &wave.Coverage.Manifests[0]
	manifest.Binding.ReviewKind = qa.ReviewWhitebox
	manifest.SharedSteps = nil
	for i := range manifest.Cases {
		manifest.Cases[i].SharedSteps = nil
	}
	manifest.Cases[0].Operations = nil
	manifest.Cases[0].TestRef = "app_test.go::TestActual"
	for i := range manifest.Edges {
		manifest.Edges[i].ReviewKind = qa.ReviewWhitebox
	}
	wave.Coverage.SelectedKinds = []qa.ReviewKind{qa.ReviewWhitebox}
	wave.Reviews[0].Binding = manifest.Binding
	wave.Repair = &ValidationRepair{Task: pipelineTask(cd, "engine.repair.v7", "original-repair")}
	originalBinding := WorkBinding{Task: wave.Repair.Task, WaveID: wave.ID, WorkspaceID: "repair-edit"}
	original := WorkerResult{WorkerResultPayload: WorkerResultPayload{ActionID: "repair-edit", Outcome: OutcomePass, Validation: &ValidationResult{Binding: originalBinding, Status: "PASS", Development: &DevelopmentEvidence{Paths: []string{"app"}, AffectedCases: []string{"case", "complement"}}}}}
	s.Results = map[string]WorkerResult{original.ActionID: original}
	s.DispatchBindings[original.ActionID] = originalBinding
	params, _ := normalizeHostActionParams(CandidateParameters{Stage: "CHECK_SOURCE", WorkspaceID: originalBinding.WorkspaceID, SourceTasks: []TaskKey{originalBinding.Task}, Paths: original.Validation.Development.Paths})
	freeze := HostActionIntent{ActionID: "repair-source", PayloadDigest: digestOfCanonical(params), Adapter: &AdapterHostAction{Operation: "op.candidate", Params: params}}
	proof := CandidateEvidence{ParametersDigest: freeze.PayloadDigest, WorkspaceID: originalBinding.WorkspaceID, Identity: "repaired-candidate", Digest: "repaired-tree", Paths: original.Validation.Development.Paths}
	values, _ := normalizeHostActionParams(proof)
	s.PendingHostActions[freeze.ActionID] = freeze
	s.HostActionReceipts[freeze.ActionID] = HostActionReceipt{ActionID: freeze.ActionID, AdapterOperation: "op.candidate", Status: HostActionStatusExecuted, AdapterEvidence: &AdapterEvidence{Values: values}}
	binding := s.validationBinding(target.Task, cd)
	binding.Task = pipelineTask(cd, "engine.repair.verify.v2", "approved-repair-comparison")
	binding.Candidate, binding.VerificationSource, binding.PureP2 = proof.Identity, original.ActionID, true
	resource := s.NativeResources[binding.WorkspaceID]
	resource.Source, resource.Identity = proof.Identity, proof.Identity
	s.NativeResources[resource.ID] = resource
	s.DispatchBindings["repair-comparison"] = binding
	s.RequirementRevisions[0].WorkDecisions = []RequirementWorkDecision{{Work: RequirementWork{Task: binding.Task}, Disposition: RequirementWorkCarry}}
	context := repairComparison{binding: binding, resource: resource, source: proof, wave: wave, originals: []WorkerResult{original}, paths: original.Validation.Development.Paths, affected: original.Validation.Development.AffectedCases}

	manifest.Cases[0].TestRef = ""
	manifest.Cases[0].Operations = []qa.Operation{{Kind: qa.OperationShell, Command: "run-test"}}
	plans, err := s.repairComparisonPlans(context, cd)
	if err != nil {
		t.Fatal(err)
	}
	for _, plan := range plans {
		addQAOperationReceipt(t, s, plan, "passed", 0)
	}
	facts, complete := s.repairComparisonFacts(context, cd)
	if !complete {
		t.Fatal("native verification incomplete")
	}
	d := DevelopmentEvidence{Paths: context.paths, AffectedCases: context.affected}
	for _, fact := range facts {
		procedure, observation, err := fact.Render()
		if err != nil {
			t.Fatal(err)
		}
		d.CaseRuns = append(d.CaseRuns, RepairCaseEvidence{Mode: qa.ReviewWhitebox, CaseID: fact.CaseID, Result: qa.ExecutedPass, Procedure: procedure, Observation: observation, Comparison: "matches the approved oracle"})
	}
	record := WorkerResult{WorkerResultPayload: WorkerResultPayload{Outcome: OutcomePass, Validation: &ValidationResult{Binding: binding, Status: OutcomePass, Development: &d}}}
	if err := s.acceptRepairComparison(record, cd); err != nil {
		t.Fatal(err)
	}
	for _, change := range []string{"paths", "cases", "runs"} {
		bad := d
		switch change {
		case "paths":
			bad.Paths = nil
		case "cases":
			bad.AffectedCases = bad.AffectedCases[:1]
		case "runs":
			bad.CaseRuns = bad.CaseRuns[:1]
		}
		record.Validation.Development = &bad
		if err := s.acceptRepairComparison(record, cd); err == nil {
			t.Fatalf("accepted incomplete %s", change)
		}
	}
}
