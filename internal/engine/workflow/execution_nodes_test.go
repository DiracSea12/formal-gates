package workflow

import (
	"encoding/json"
	"reflect"
	"strings"
	"testing"

	"formal-gates/internal/engine/definition"
	developmentplan "formal-gates/internal/engine/plan"
	"formal-gates/internal/engine/qa"
	"formal-gates/internal/settings"
)

func TestExecutionNodeProjectionFollowsLiveDevelopmentContinuation(t *testing.T) {
	for _, role := range []string{"engine.development.batch.v6", "engine.repair.v7"} {
		for _, source := range []string{"original-state", "reread-state"} {
			t.Run(role+"/"+source, func(t *testing.T) {
				e, state, pending := unfinishedDevelopmentState(t, role)
				partial := WorkerResultPayload{ActionID: pending.ActionID, Provider: "host", Outcome: OutcomePass, PayloadDigest: "partial-output", Validation: &ValidationResult{Binding: state.DispatchBindings[pending.ActionID], Status: "CONTINUE", Development: &DevelopmentEvidence{Summary: "Read the contract", RemainingWork: "Implement app.txt"}}}
				partial.Execution, _ = state.ExecutionRef(pending.Task)
				accepted, _, err := e.admitWorkerResultRecord(state, pending.ActionID, &partial, "partial-result", "", 1, 2, Observation{})
				if err != nil || accepted.Status != "ACCEPTED" || !state.developmentContinuation(pending.ActionID, e.cfg.Definition) {
					t.Fatalf("continuation fixture was not accepted: %+v %v", accepted, err)
				}
				if source == "reread-state" {
					body, err := json.Marshal(state)
					if err != nil {
						t.Fatal(err)
					}
					var restored State
					if err := json.Unmarshal(body, &restored); err != nil {
						t.Fatal(err)
					}
					state = &restored
				}
				node := state.ExecutionNode(pending.Task, e.cfg.Definition)
				project := func(wantRunning bool) {
					t.Helper()
					before, _ := json.Marshal(state)
					nodes, err := e.executionNodeStatesFor(state, state.AppliedConfiguration())
					if err != nil {
						t.Fatal(err)
					}
					view := executionNodeState(t, nodes, node)
					if view.Running != wantRunning || view.Running && (view.Waiting || view.WaitingReason != "") {
						t.Fatalf("live continuation projected %+v, want running=%v", view, wantRunning)
					}
					after, _ := json.Marshal(state)
					if string(before) != string(after) {
						t.Fatal("node projection changed workflow facts")
					}
				}
				project(true)
				state.RequirementRevisions = append(state.RequirementRevisions, ConfirmedRevision{Revision: "revised", StateRevision: 3, WorkDecisions: []RequirementWorkDecision{{Work: RequirementWork{ActionID: pending.ActionID, Task: pending.Task, RequirementRevision: "req"}, Disposition: RequirementWorkCarry}}})
				state.Validation.RequirementRevision = "revised"
				project(true)
				body, err := json.Marshal(state)
				if err != nil {
					t.Fatal(err)
				}
				var reopened State
				if err := json.Unmarshal(body, &reopened); err != nil {
					t.Fatal(err)
				}
				state = &reopened
				project(true)
				finishExecutionFixture(t, state, partial.Execution, ExecutionCompleted)
				project(false)
				result := state.Results[pending.ActionID]
				result.Validation.Status = "PASS"
				state.Results[pending.ActionID] = result
				project(false)
			})
		}
	}
}

func TestExecutionNodeProjectionDoesNotInventNativeActivity(t *testing.T) {
	e, state, pending := unfinishedDevelopmentState(t, "engine.development.batch.v6")
	attempt, _ := state.AttemptForAction(pending.ActionID)
	original := attempt.Executions
	attempt.Executions = nil
	state.Attempts[attempt.ID] = attempt
	nodes, err := e.executionNodeStatesFor(state, state.AppliedConfiguration())
	if err != nil || executionNodeState(t, nodes, "development").Running {
		t.Fatal("an unclaimed task was shown running", nodes, err)
	}
	attempt.Executions = original
	state.Attempts[attempt.ID] = attempt
	ref, _ := state.ExecutionRef(pending.Task)
	execution := original[len(original)-1]
	fact := ExecutionObservation{Ref: ref, RequestDigest: execution.RequestDigest, EventID: "unknown-native", Source: "original-observation-error", Kind: ExecutionUnobservable, Reason: "native execution observation failed"}
	acceptExecutionFact(t, e, state, fact)
	_, execution, err = state.Execution(ref)
	if err != nil || execution.Observed.Reason != fact.Reason || execution.Termination() != nil {
		t.Fatal("native observation failure was hidden or treated as termination", execution, err)
	}
}

func TestExecutionNodeWaitingReasonNamesActualDevelopmentDependency(t *testing.T) {
	s, batch, task := developmentCheckState(t)
	cd := compiledCanonicalWorkflow(t)
	e := &Engine{cfg: Config{Definition: cd}}
	s.NativeRoot = ""
	s.Topology = &TopologyBinding{Decision: developmentplan.TopologyNoSplit}
	s.RouteConfirmed = true
	s.SelectedGates = []string{"quality"}
	project := func(fragment string) {
		t.Helper()
		nodes, err := e.executionNodeStatesFor(s, s.AppliedConfiguration())
		if err != nil {
			t.Fatal(err)
		}
		development := executionNodeState(t, nodes, "development")
		if !development.Waiting || development.Running || !strings.Contains(development.WaitingReason, fragment) {
			t.Fatal("dependency wait lost its actual unit and prerequisite", development)
		}
	}
	project("consumer 等待 source 完成开发与检查")
	addDevelopmentSource(t, s)
	for range batch.Checks {
		call, ready := s.nextCheckParameters("edit-action")
		if !ready {
			t.Fatal("approved check was not ready")
		}
		addCheckReceipt(t, s, call, 0)
	}
	if s.developmentResult(task) == nil {
		t.Fatal("check results did not complete the source development")
	}
	project("consumer 等待 source 通过门")
}

func executionNodeState(t *testing.T, nodes []ExecutionNodeState, id string) ExecutionNodeState {
	t.Helper()
	for _, node := range nodes {
		if node.Node == id {
			return node
		}
	}
	t.Fatal("missing execution node", id)
	return ExecutionNodeState{}
}

func TestMergeValidationNodeProjectionUsesSavedQAModeAndFrozenCompletion(t *testing.T) {
	cd := compiledCanonicalWorkflow(t)
	view, err := NewPlanningState(definition.Version, PhaseDevelopmentParallel)
	if err != nil {
		t.Fatal(err)
	}
	for _, status := range []string{"PENDING", "PASS"} {
		t.Run(status, func(t *testing.T) {
			state := NewState(*view)
			state.RunID, state.RouteConfirmed = "master", true
			state.Topology = &TopologyBinding{Decision: developmentplan.TopologySplit}
			state.SelectedGates = mergeRouteGates()
			task := pipelineTask(cd, "engine.qa.execution.v4", "wave:"+string(qa.ReviewMerge))
			state.Validation = &Validation{Sets: map[qa.ReviewKind]*CaseSet{qa.ReviewMerge: {Status: "FROZEN"}}, Waves: []ValidationWave{{ID: "wave", Status: "COLLECTING", Targets: map[string]*ValidationTarget{
				task.String(): {Task: task, Kind: "QA", Mode: qa.ReviewMerge, Status: status},
				"merge-gate":  {Kind: "GATE", Gate: settings.MergeGateID, Status: "PASS"},
			}}}}
			state.AppliedConfigurations = []AppliedConfiguration{{Configuration: settings.Configuration{QAModes: []string{"blackbox"}}}}

			saved := settings.Configuration{QAModes: []string{"whitebox"}}
			e := &Engine{cfg: Config{Definition: cd}}
			nodes, err := e.executionNodeStatesFor(state, saved)
			if err != nil {
				t.Fatal(err)
			}
			white := executionNodeState(t, nodes, "qa-whitebox")
			if status == "PENDING" {
				if !white.Owed || !white.Dispatchable || !white.Editable || white.Completed {
					t.Fatal("saved merge QA lost its pending duty", white)
				}
			} else if !white.Completed || white.Owed || white.Editable || white.Dispatchable {
				t.Fatal("completed merge QA invented another obligation", white)
			}
			if gate := executionNodeState(t, nodes, "gate"); gate.Owed || !gate.Completed || gate.Editable {
				t.Fatal("passing merge gate was reopened", gate)
			}
			if development := executionNodeState(t, nodes, "development"); development.Owed || !development.Completed {
				t.Fatal("mainline validation invented development work", development)
			}
			if !reflect.DeepEqual(state.AppliedConfiguration().QAModes, []string{"blackbox"}) || state.Validation.Waves[0].Targets[task.String()].Status != status {
				t.Fatal("projection mutated the applied configuration or frozen result")
			}
		})
	}
}

// Repairs and judgements receive their work from QA and the gates, so having no
// work at the moment ends neither of them while a source can still hand it some.
func TestFedNodesEndOnlyAfterTheirSources(t *testing.T) {
	cd := compiledCanonicalWorkflow(t)
	e := &Engine{cfg: Config{Definition: cd}}
	saved := settings.Configuration{QAModes: []string{"whitebox"}}
	qaTask := pipelineTask(cd, "engine.qa.execution.v4", "wave:"+string(qa.ReviewMerge))
	for _, tc := range []struct {
		name, wave, qa, gate string
		ended                bool
	}{
		{name: "verification not started"},
		{name: "gate still running", wave: "COLLECTING", qa: "PASS", gate: "PENDING"},
		{name: "failure awaits its disposition", wave: "ADJUDICATING", qa: "PASS", gate: "FAIL"},
		{name: "repair awaits a new verification", wave: "REPAIRED", qa: "PASS", gate: "FAIL"},
		{name: "verification passed", wave: "COMPLETE", qa: "PASS", gate: "PASS", ended: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			view, err := NewPlanningState(definition.Version, PhaseDevelopmentParallel)
			if err != nil {
				t.Fatal(err)
			}
			state := NewState(*view)
			state.RunID, state.RouteConfirmed = "master", true
			state.Topology = &TopologyBinding{Decision: developmentplan.TopologySplit}
			state.SelectedGates = mergeRouteGates()
			state.AppliedConfigurations = []AppliedConfiguration{{Configuration: saved}}
			state.Validation = &Validation{Sets: map[qa.ReviewKind]*CaseSet{qa.ReviewMerge: {Status: "FROZEN"}}}
			if tc.wave != "" {
				state.Validation.Waves = []ValidationWave{{ID: "wave", Status: tc.wave, Targets: map[string]*ValidationTarget{
					qaTask.String(): {Task: qaTask, Kind: "QA", Mode: qa.ReviewMerge, Status: tc.qa},
					"merge-gate":    {Task: pipelineTask(cd, "engine.gate.v3", "wave:"+settings.MergeGateID), Kind: "GATE", Gate: settings.MergeGateID, Status: tc.gate},
				}}}
			}
			nodes, err := e.executionNodeStatesFor(state, saved)
			if err != nil {
				t.Fatal(err)
			}
			for _, id := range []string{"repair", "judgement"} {
				node := executionNodeState(t, nodes, id)
				if !node.Enabled || node.Owed || node.Running || node.Completed != tc.ended || node.Editable == tc.ended || node.Waiting == tc.ended {
					t.Errorf("%s: %+v, want ended=%t", id, node, tc.ended)
				}
				if !tc.ended && node.WaitingReason != "等待验证结果" {
					t.Errorf("%s waits for %q", id, node.WaitingReason)
				}
			}
		})
	}
}

func TestJudgementNodeFollowsItsRunningWorkAndSources(t *testing.T) {
	e, state, _ := unfinishedDevelopmentState(t, "engine.development.batch.v6")
	state.SelectedGates = []string{"quality"}
	task := pipelineTask(e.cfg.Definition, "engine.validation.observation.v3", "wave")
	if node := state.ExecutionNode(task, e.cfg.Definition); node != "judgement" {
		t.Fatalf("validation judgements run under %q", node)
	}
	nodes := e.executionNodeStatesForRunning(state, settings.Configuration{}, map[TaskKey]bool{task: true}, state.SelectedGates, nil)
	if node := executionNodeState(t, nodes, "judgement"); !node.Enabled || !node.Running || node.Editable || node.Completed || node.Waiting {
		t.Fatal("a running judgement was shown idle or ended", node)
	}
	off := settings.Configuration{FlowSelection: &FlowSelection{Disabled: []string{"gate"}}}
	nodes = e.executionNodeStatesForRunning(state, off, nil, state.SelectedGates, nil)
	if node := executionNodeState(t, nodes, "judgement"); node.Enabled || node.Completed || !node.Editable {
		t.Fatal("judgements stayed enabled without QA or gates", node)
	}
	if closed, _ := ConfigurationReductions(settings.Configuration{}, off, nil); !reflect.DeepEqual(closed, []string{"gate"}) {
		t.Fatal("closing the gates reported another switch", closed)
	}
}

func TestRepairNodeProjectionRetainsWorkAndFutureValidationDuties(t *testing.T) {
	e, state, pending := unfinishedDevelopmentState(t, "engine.repair.v7")
	state.SelectedGates = []string{"quality"}
	state.AppliedConfigurations = []AppliedConfiguration{{Configuration: settings.Configuration{QAModes: []string{}}}}
	observed := Observation{Control: ControlFacts{Sources: ControlSources{RouteGates: true}, RouteGates: &RouteGatesRead{Gates: []string{"blackbox", "whitebox", "quality"}}}}
	rules := e.Begin(Snapshot{State: state}, observed)
	gates := []string{}
	saved := settings.Configuration{Gates: &gates, QAModes: []string{"whitebox"}}
	before := state.ActiveAttempts()[pending.Task]
	nodes, err := rules.executionNodeStatesFor(state, saved)
	if err != nil {
		t.Fatal(err)
	}
	repair := executionNodeState(t, nodes, "repair")
	white := executionNodeState(t, nodes, "qa-whitebox")
	if !repair.Owed || !repair.Running || repair.Editable || !white.Owed || !white.Dispatchable || white.Completed {
		t.Fatal("repair or its future validation was lost", repair, white)
	}
	if repair.Waiting || !white.Waiting {
		t.Fatal("future validation must wait on the running repair instead of running beside it", repair, white)
	}
	saved.FlowSelection = &FlowSelection{Disabled: []string{"development", "qa", "gate", "repair", "product-review", "start-readiness"}}
	nodes, err = rules.executionNodeStatesFor(state, saved)
	if err != nil {
		t.Fatal(err)
	}
	for _, node := range nodes {
		if node.Dispatchable {
			t.Fatal("closed duties bypassed the unavailable guard", node)
		}
	}
	if !executionNodeState(t, nodes, "repair").Owed || !reflect.DeepEqual(before, state.ActiveAttempts()[pending.Task]) {
		t.Fatal("closure erased or rewrote the actual repair duty")
	}
}

func TestConfigurationNodeStatesPreviewsCandidateWithoutWriting(t *testing.T) {
	e, dir := readyReviewEngine(t)
	library := bindLibrary(t, e, settings.DefaultConfiguration())

	missing, err := e.reopen(mustStore(t, t.TempDir()))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := missing.ConfigurationNodeStates(settings.DefaultConfiguration()); err == nil || rejectionCode(t, err) != CodeNotInitialized {
		t.Fatalf("a store without state did not report the not-initialized rejection: %v", err)
	}

	var before []byte
	var revision uint64
	var decisions, applied int
	snapshot := func() {
		before = stateBytesOf(t, dir)
		snap := e.LoadMustSucceed(t)
		revision, decisions, applied = snap.Revision, len(snap.State.Decisions), len(snap.State.AppliedConfigurations)
	}
	unchanged := func() {
		snap := e.LoadMustSucceed(t)
		if !reflect.DeepEqual(before, stateBytesOf(t, dir)) || snap.Revision != revision || len(snap.State.Decisions) != decisions || len(snap.State.AppliedConfigurations) != applied {
			t.Fatal("candidate projection changed persisted state, revision, decisions or applied history")
		}
	}

	snapshot()
	nodes, err := e.ConfigurationNodeStates(settings.Configuration{
		QAModes:       []string{},
		FlowSelection: &FlowSelection{Disabled: []string{"product-review"}},
	})
	if err != nil {
		t.Fatal(err)
	}
	if review := executionNodeState(t, nodes, "product-review"); !review.Owed || review.Enabled || review.Completed || review.Dispatchable || review.Running || !review.Editable {
		t.Fatal("a candidate-disabled node lost or closed its owed obligation", review)
	}
	if blackbox := executionNodeState(t, nodes, "qa-blackbox"); blackbox.Enabled || blackbox.Completed || blackbox.Owed || !blackbox.Editable {
		t.Fatal("a disabled node was projected as a completed verdict instead of staying editable", blackbox)
	}
	unchanged()

	action := issueReady(t, e)[0]
	if _, err := e.Submit(executionUnknownEvent(t, e, "claimed-node", action, "original-node"), fixtureObservation{}); err != nil {
		t.Fatal(err)
	}
	library.value.FlowSelection = &FlowSelection{Disabled: []string{"product-review"}}
	reconcile(t, e)

	snapshot()
	candidate := settings.Configuration{
		QAModes:       []string{},
		FlowSelection: &FlowSelection{Disabled: []string{"start-readiness"}},
	}
	preview := func(engine *fixtureEngine) {
		nodes, err := engine.ConfigurationNodeStates(candidate)
		if err != nil {
			t.Fatal(err)
		}
		if review := executionNodeState(t, nodes, "product-review"); !review.Running || !review.Closing || !review.Owed || review.Editable || review.Completed {
			t.Fatal("a claimed node lost its running close or outstanding duty under the candidate", review)
		}
		if readiness := executionNodeState(t, nodes, "start-readiness"); readiness.Enabled {
			t.Fatal("a candidate-disabled node stayed enabled", readiness)
		}
	}
	preview(e)
	reopened, err := e.reopen(mustStore(t, dir))
	if err != nil {
		t.Fatal(err)
	}
	preview(reopened)
	unchanged()
}

func TestExecutionAndBatchWaitingReasonsNameChildRuns(t *testing.T) {
	s, _, _ := developmentCheckState(t)
	cd := compiledCanonicalWorkflow(t)
	s.Topology, s.RouteConfirmed = &TopologyBinding{Decision: developmentplan.TopologySplit, Slices: []string{"core"}}, true
	s.SliceChildren = map[string]string{"core": "run-core"}
	_, plan, _ := s.confirmedDevelopmentPlan()
	batch := plan.Batches[1]
	batch.Owner = developmentplan.MasterMergeOwner
	for _, node := range []string{"development", "qa-whitebox", "gate"} {
		if reason := s.executionNodeWaitingReason(node, cd); !strings.Contains(reason, "等待子运行 run-core") {
			t.Fatalf("%s wait = %q", node, reason)
		}
	}
	if reason := s.developmentBatchWaitingReason(plan, batch, cd); !strings.Contains(reason, "等待子运行 run-core") {
		t.Fatalf("batch wait = %q", reason)
	}
	s.ChildCreation = &ChildCreation{Source: "start"}
	receipt := SliceReceipt{Receipt: SliceTerminalReceipt{SliceID: "core", ChildRunID: "run-core", MasterRunID: s.RunID, Status: PhaseSliceReady, RequirementRevision: s.RequirementRevision(), Topology: *s.Topology}, Digest: "delivery"}
	s.SliceReceipts = map[string]SliceReceipt{"run-core": receipt}
	merge := IntegrationParameters{SliceID: "core", ChildRunID: "run-core", ChildReceiptDigest: receipt.Digest, TopologyDigest: digestOfCanonical(s.Topology), MapDigest: s.integrationMapDigest()}
	addCandidate(t, s, 1, CandidateParameters{Stage: candidateStageMergeFinish, Base: "start", Integration: &merge}, CandidateEvidence{Identity: "merged"})
	addCandidate(t, s, 2, CandidateParameters{Stage: candidateStageDevelopment, Base: "merged"}, CandidateEvidence{Identity: "integrated"})
	if reason := s.executionNodeWaitingReason("gate", cd); strings.Contains(reason, "run-core") {
		t.Fatalf("integrated child still waited on: %s", reason)
	}
}

func TestNonDevelopmentWaitingReasonsFollowPrerequisites(t *testing.T) {
	cd := compiledCanonicalWorkflow(t)
	s := &State{}
	if reason := s.executionNodeWaitingReason("gate", cd); reason != "等待开发拓扑与路线确认" {
		t.Fatal(reason)
	}
	s.Topology, s.RouteConfirmed = &TopologyBinding{Decision: developmentplan.TopologyNoSplit}, true
	if reason := s.executionNodeWaitingReason("gate", cd); reason != "等待当前确认需求材料" {
		t.Fatal(reason)
	}
	s.Validation = &Validation{Generation: s.requirementGeneration(), Sets: map[qa.ReviewKind]*CaseSet{}}
	s.SelectedGates = []string{"blackbox"}
	if reason := s.executionNodeWaitingReason("qa-blackbox", cd); reason != "等待用例设计" {
		t.Fatal(reason)
	}
	s.Validation.Sets[qa.ReviewBlackbox] = &CaseSet{Status: "REVIEW"}
	if reason := s.executionNodeWaitingReason("qa-blackbox", cd); reason != "等待用例审查" {
		t.Fatal(reason)
	}
}

func TestMergeQAConfigurationPreviewUsesCandidateExecutionNode(t *testing.T) {
	s, cd, target := qaOperationState(t)
	view, err := NewPlanningState(definition.Version, PhaseDevelopmentParallel)
	if err != nil {
		t.Fatal(err)
	}
	s.PlanningState = *view
	s.Topology = &TopologyBinding{Decision: developmentplan.TopologySplit}
	s.SelectedGates = mergeRouteGates()
	s.FlowSelection = &FlowSelection{Disabled: []string{"product-review", "start-readiness"}}
	wave := s.currentValidationWave()
	wave.Scope = qa.ScopeFull
	s.ChildCreation = &ChildCreation{Source: wave.Candidate.Identity, Digest: wave.Candidate.Digest}
	addAssembly(t, s, 1, wave.Candidate.Identity)
	target.Mode = qa.ReviewMerge
	delete(wave.Targets, target.Task.String())
	target.Task = pipelineTask(cd, "engine.qa.execution.v4", "wave:"+string(qa.ReviewMerge))
	wave.Targets[target.Task.String()] = target
	set := s.Validation.Sets[qa.ReviewBlackbox]
	delete(s.Validation.Sets, qa.ReviewBlackbox)
	s.Validation.Sets[qa.ReviewMerge] = set
	set.Status = "FROZEN"
	set.Manifest.Binding.ReviewKind = qa.ReviewMerge
	wave.Coverage.Manifests[0] = set.Manifest
	wave.Coverage.SelectedKinds = []qa.ReviewKind{qa.ReviewMerge}
	wave.Reviews[0].Binding.ReviewKind = qa.ReviewMerge
	for i := range set.Manifest.Edges {
		set.Manifest.Edges[i].ReviewKind = qa.ReviewMerge
	}
	wave.Coverage.Manifests[0] = set.Manifest
	wave.RouteDigest = s.validationRouteDigest(s.RouteConfirmed)
	resource := s.taskResource(target.Task, cd)
	resource.Status, resource.Identity = "READY", wave.Candidate.Identity
	s.NativeResources[resource.ID] = resource
	plans, err := s.qaCheckPlans(target, cd)
	if err != nil {
		t.Fatal(err)
	}
	for _, p := range plans {
		intent := addQAOperationReceipt(t, s, p, "actual:"+p.QA.Source, 0)
		if _, err := s.validateNativeCheckReceipt(intent, p, s.HostActionReceipts[intent.ActionID]); err != nil {
			t.Fatal(err)
		}
	}
	if !s.qaComparisonReady(target, cd) {
		t.Fatal("QA native facts must be ready before preview")
	}
	config := settings.Configuration{QAModes: []string{"blackbox"}, FlowSelection: &FlowSelection{Disabled: []string{"product-review", "start-readiness"}}}
	s.AppliedConfigurations = []AppliedConfiguration{{Configuration: config}}
	config.QAModes = []string{"whitebox"}
	projected := *s
	projected.selectConfiguration(config, s.SelectedGates)
	if !projected.validationExecutionReady() {
		t.Fatal("validation input not ready")
	}
	if !projected.qaComparisonReady(target, cd) {
		t.Fatal("candidate configuration changed native QA readiness")
	}
	if !projected.workspaceReady(target.Task, cd) {
		t.Fatal("candidate workspace not ready", projected.taskResource(target.Task, cd))
	}
	e := &Engine{cfg: Config{Definition: cd}}
	nodes, err := e.executionNodeStatesFor(s, config)
	if err != nil {
		t.Fatal(err)
	}
	white := executionNodeState(t, nodes, "qa-whitebox")
	if !white.Owed || !white.Dispatchable || white.Waiting {
		t.Fatal("ready merge QA must be startable at candidate mode", white)
	}
}
