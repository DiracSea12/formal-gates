package workflow

import (
	"encoding/json"
	"reflect"
	"slices"
	"testing"

	"formal-gates/internal/engine/definition"
	"formal-gates/internal/engine/qa"
	"formal-gates/internal/engine/vcs"
)

func TestWorkerInputIncludesRegisteredQuestionSources(t *testing.T) {
	e, state, pending := unfinishedDevelopmentState(t, definition.HandlerDevelopmentBatch)
	attempt := state.Attempts[pending.AttemptID]
	attempt.Executions[0].Directory = t.TempDir()
	state.Attempts[attempt.ID] = attempt
	input, ok := state.WorkerInput(pending.ActionID, e.cfg.Definition)
	if !ok {
		t.Fatal("fixture has no issued worker input")
	}
	body, err := json.Marshal(input)
	if err != nil {
		t.Fatal(err)
	}
	var value map[string]json.RawMessage
	if err := json.Unmarshal(body, &value); err != nil {
		t.Fatal(err)
	}
	if len(value["sourceRefs"]) == 0 {
		t.Fatal("issued input omits the registered execution carrying this task's original questions")
	}
}

func TestWorkerSourcesFollowTypedResponsibilities(t *testing.T) {
	state, batch, sourceTask := developmentCheckState(t)
	cd := compiledCanonicalWorkflow(t)
	proof := addDevelopmentSource(t, state)
	for range batch.Checks {
		check, ready := state.nextCheckParameters("edit-action")
		if !ready {
			t.Fatal("fixture check has no approved source")
		}
		addCheckReceipt(t, state, check, 0)
	}
	register := func(task TaskKey, action, attemptID string, issued uint64) {
		t.Helper()
		binding := WorkBinding{Task: task, Generation: state.Validation.Generation, RequirementRevision: state.Validation.RequirementRevision}
		attempt := Attempt{ID: attemptID, Generation: 1, Work: &binding, IssuedAction: IssuedAction{ActionID: action, Task: task}, Executions: []Execution{{ID: "execution:" + attemptID, RequestDigest: "sha256:" + attemptID, Directory: t.TempDir(), Reference: NativeHandle{Provider: "host", Payload: json.RawMessage(`{"identity":"` + attemptID + `"}`)}}}}
		state.storeAttempt(attempt, true)
		if state.DispatchIssueRevisions == nil {
			state.DispatchIssueRevisions = map[string]uint64{}
		}
		state.DispatchIssueRevisions[action] = issued
	}
	register(sourceTask, "old-edit", "original-attempt", 1)
	register(sourceTask, "edit-action", "retry-attempt", 2)
	gateTask := pipelineTask(cd, definition.HandlerGate, "current-gate")
	qaTask := pipelineTask(cd, definition.HandlerQADesign, "independent-qa")
	peerTask := pipelineTask(cd, definition.HandlerDevelopmentBatch, "parallel-peer")
	register(gateTask, "gate-action", "gate-attempt", 3)
	register(qaTask, "qa-action", "qa-attempt", 4)
	register(peerTask, "peer-action", "peer-attempt", 5)
	state.Validation.Waves = []ValidationWave{{ID: "bound-wave", Candidate: coverageCandidate(proof), SourceTasks: []TaskKey{sourceTask}, Targets: map[string]*ValidationTarget{}}}
	result := state.Results["edit-action"]
	for _, test := range []struct {
		name   string
		input  WorkerInput
		want   []string
		calls  bool
		checks int
	}{
		{"gate", WorkerInput{Handler: definition.HandlerGate, Pending: PendingAction{Task: gateTask}, Validation: &ValidationInput{Binding: WorkBinding{WaveID: "bound-wave"}, Gate: &GateInput{Candidate: coverageCandidate(proof)}}}, []string{"original-attempt", "retry-attempt", "gate-attempt"}, true, len(batch.Checks)},
		{"development dependency", WorkerInput{Handler: definition.HandlerDevelopmentBatch, Pending: PendingAction{Task: peerTask}, Validation: &ValidationInput{Development: &DevelopmentInput{Dependencies: map[string]WorkerResult{"source": result}}}}, []string{"original-attempt", "retry-attempt", "peer-attempt"}, true, len(batch.Checks)},
		{"repair member", WorkerInput{Handler: definition.HandlerRepair, Pending: PendingAction{Task: peerTask}, Validation: &ValidationInput{Repair: &RepairInput{MemberResults: []WorkerResult{result}}}}, []string{"original-attempt", "retry-attempt", "peer-attempt"}, true, len(batch.Checks)},
		{"qa design", WorkerInput{Handler: definition.HandlerQADesign, Pending: PendingAction{Task: qaTask}, Validation: &ValidationInput{Binding: WorkBinding{WaveID: "bound-wave"}}}, []string{"qa-attempt"}, false, 0},
		{"qa review", WorkerInput{Handler: definition.HandlerQAReview, Pending: PendingAction{Task: qaTask}, Validation: &ValidationInput{Binding: WorkBinding{WaveID: "bound-wave"}}}, []string{"qa-attempt"}, false, 0},
		{"qa execution", WorkerInput{Handler: definition.HandlerQAExecution, Pending: PendingAction{Task: qaTask}, Validation: &ValidationInput{Binding: WorkBinding{WaveID: "bound-wave"}}}, []string{"original-attempt", "retry-attempt", "qa-attempt"}, false, 0},
		{"repair verify", WorkerInput{Handler: definition.HandlerRepairVerify, Pending: PendingAction{Task: qaTask}, Validation: &ValidationInput{Repair: &RepairInput{MemberResults: []WorkerResult{result}}}}, []string{"original-attempt", "retry-attempt", "qa-attempt"}, false, 0},
		{"observation", WorkerInput{Handler: definition.HandlerValidationObservation, Pending: PendingAction{Task: gateTask}, Validation: &ValidationInput{Observation: &ObservationInput{GateImpacts: []ObservationGateImpact{{Evidence: result}}}}}, []string{"original-attempt", "retry-attempt", "gate-attempt"}, false, 0},
	} {
		t.Run(test.name, func(t *testing.T) {
			refs, checks := state.workerSources(test.input, cd)
			var got []string
			for _, ref := range refs {
				got = append(got, ref.Execution.AttemptID)
				if ref.Execution.Task == sourceTask && ref.ToolCalls != test.calls || ref.Execution.Task == gateTask && ref.ToolCalls {
					t.Fatal("source tools crossed a role boundary", ref)
				}
			}
			if !reflect.DeepEqual(got, test.want) || len(checks) != test.checks {
				t.Fatal("typed source closure differs", got, checks)
			}
			body, _ := json.Marshal(state)
			var reopened State
			if err := json.Unmarshal(body, &reopened); err != nil {
				t.Fatal(err)
			}
			again, actual := reopened.workerSources(test.input, cd)
			if !reflect.DeepEqual(again, refs) || !reflect.DeepEqual(actual, checks) {
				t.Fatal("reopen changed original source identities")
			}
		})
	}
	gate := WorkerInput{Handler: definition.HandlerGate, Validation: &ValidationInput{Binding: WorkBinding{WaveID: "bound-wave"}, Gate: &GateInput{Candidate: coverageCandidate(proof)}}}
	before, _ := state.workerSources(gate, cd)
	register(peerTask, "late-peer-action", "late-peer-attempt", 6)
	after, _ := state.workerSources(gate, cd)
	if !reflect.DeepEqual(before, after) {
		t.Fatal("an unrelated late peer changed original entry identities")
	}
	gate.Validation.Gate.Candidate.Digest = "different-candidate"
	if _, checks := state.workerSources(gate, cd); len(checks) != 0 {
		t.Fatal("another candidate inherited a source check")
	}
	current := state.Tasks[sourceTask]
	current.Generation++
	state.Tasks[sourceTask] = current
	if refs, _ := state.workerSources(gate, cd); slices.ContainsFunc(refs, func(ref WorkerSourceRef) bool { return ref.Execution.Task == sourceTask }) {
		t.Fatal("changed work generation inherited old execution input")
	}
}

func coverageCandidate(source CandidateEvidence) qa.ValidationCandidate {
	return qa.ValidationCandidate{Identity: source.Identity, Digest: source.Digest}
}

func TestGateReadsOriginalChecksAcrossIndependentQAAssembly(t *testing.T) {
	state, batch, sourceTask := developmentCheckState(t)
	cd := compiledCanonicalWorkflow(t)
	original := addDevelopmentSource(t, state)
	var want []WorkerCheckResult
	for _, check := range batch.Checks {
		p, ready := state.nextCheckParameters("edit-action")
		if !ready || p.Check != check {
			t.Fatal("missing issued development check", check)
		}
		issued := addCheckReceipt(t, state, p, 0)
		evidence, err := state.validateNativeCheckReceipt(issued, p, state.HostActionReceipts[issued.ActionID])
		if err != nil {
			t.Fatal(err)
		}
		want = append(want, WorkerCheckResult{Check: check, Evidence: evidence})
	}
	state.BaseSnapshot = "base"
	addAssembly(t, state, 1, original.Identity)
	const path = "app_test.go"
	params := CandidateParameters{
		Stage: candidateStageReviewReady, Finalize: true, Base: original.Identity, ReviewBase: state.BaseSnapshot,
		Generation: state.Validation.Generation, RequirementRevision: state.Validation.RequirementRevision,
		SourceTasks: []TaskKey{sourceTask}, Paths: []string{"app.txt", path},
		QAArtifacts: map[qa.ReviewKind]CandidateArtifact{qa.ReviewWhitebox: {Identity: "tests", Paths: []string{path}}},
	}
	final := CandidateEvidence{
		Identity: "review", Digest: "review-tree", Paths: params.Paths,
		TestOnly: true, ProductionViewEqual: true, GateView: &GateReviewView{TestOwnedPaths: []string{path}},
		Changes: []vcs.Change{{Path: "app.txt", Kind: "A", Mode: "100644", Object: "production"}, {Path: path, Kind: "A", Mode: "100644", Object: "test"}},
	}
	gateTask := pipelineTask(cd, definition.HandlerGate, "quality")
	binding := WorkBinding{Task: gateTask, WaveID: "review-wave", Candidate: final.Identity}
	state.Validation.Waves = []ValidationWave{{
		ID: binding.WaveID, Candidate: coverageCandidate(final), SourceTasks: params.SourceTasks,
		Targets: map[string]*ValidationTarget{gateTask.String(): {Task: gateTask, Kind: validationTargetGate, Gate: "quality"}},
	}}
	for _, test := range []struct {
		name   string
		change func(*CandidateParameters, *CandidateEvidence)
	}{
		{"only independent tests", nil},
		{"different development snapshot", func(p *CandidateParameters, _ *CandidateEvidence) { p.Base = "other" }},
		{"unverified production", func(_ *CandidateParameters, e *CandidateEvidence) { e.ProductionViewEqual = false }},
		{"unverified test ownership", func(_ *CandidateParameters, e *CandidateEvidence) { e.TestOnly = false }},
		{"artifact in review scope", func(_ *CandidateParameters, e *CandidateEvidence) {
			e.GateView = &GateReviewView{TestOwnedPaths: []string{"other_test.go"}}
			e.InputOwnership = map[string]bool{path: false}
		}},
	} {
		t.Run(test.name, func(t *testing.T) {
			p, proof := params, final
			if test.change != nil {
				test.change(&p, &proof)
			}
			raw, err := normalizeHostActionParams(p)
			if err != nil {
				t.Fatal(err)
			}
			proof.ParametersDigest = digestOfCanonical(raw)
			values, err := normalizeHostActionParams(proof)
			if err != nil {
				t.Fatal(err)
			}
			issued := HostActionIntent{ActionID: "assemble", Revision: 4, Adapter: &AdapterHostAction{Operation: "op.candidate", Params: raw}, PayloadDigest: proof.ParametersDigest}
			state.PendingHostActions[issued.ActionID] = issued
			state.HostActionReceipts[issued.ActionID] = HostActionReceipt{ActionID: issued.ActionID, AdapterOperation: "op.candidate", Status: HostActionStatusExecuted, AdapterEvidence: &AdapterEvidence{Values: values}}
			input := WorkerInput{Handler: definition.HandlerGate, Pending: PendingAction{Task: gateTask}, Validation: &ValidationInput{Binding: binding, Gate: state.gateInput(binding, gateTask)}}
			if input.Validation.Gate == nil || input.Validation.Gate.Candidate != coverageCandidate(final) {
				t.Fatal("missing final review candidate")
			}
			_, got := state.workerSources(input, cd)
			if test.change != nil {
				if len(got) != 0 {
					t.Fatalf("unrelated check evidence reached the gate: %+v", got)
				}
				return
			}
			if !reflect.DeepEqual(got, want) {
				t.Fatalf("gate received %d checks, want the %d original development receipts", len(got), len(want))
			}
			if _, ok := state.checkReceipt("edit-action", batch.Checks[0].ID, &final); ok {
				t.Fatal("original check was credited as execution on the final candidate")
			}
			reopened, err := cloneState(state)
			if err != nil {
				t.Fatal(err)
			}
			input.Validation.Gate = reopened.gateInput(binding, gateTask)
			if _, again := reopened.workerSources(input, cd); !reflect.DeepEqual(again, want) {
				t.Fatal("reissuing the gate changed the source receipts")
			}
			route := State{RouteConfirmed: true, Topology: &TopologyBinding{Decision: "split"}}
			terminal := SliceTerminalReceipt{
				Status: PhaseSliceReady, ChildRunID: reopened.RunID, MasterRunID: "master", SliceID: "core",
				Snapshot: final.Identity, Tree: final.Digest, Digest: final.Digest, RequirementRevision: p.RequirementRevision,
				RouteConfirmed: true, Topology: *route.Topology,
				Validation: SliceValidationReceipt{WaveID: binding.WaveID, Candidate: coverageCandidate(final), Status: validationComplete, RequirementRevision: p.RequirementRevision, RouteDigest: route.validationRouteDigest(true)},
			}
			reopened.SliceReceipt = &SliceReceipt{Receipt: terminal, Digest: terminal.CanonicalDigest()}
			if _, child, err := reopened.SliceWorkerSources(*reopened.SliceReceipt, true, cd); err != nil || !reflect.DeepEqual(child, want) {
				t.Fatal("child checkpoint lost the original source receipts", err)
			}
			if _, child, err := reopened.SliceWorkerSources(*reopened.SliceReceipt, false, cd); err != nil || len(child) != 0 {
				t.Fatal("independent QA inherited child development checks", err)
			}
			reopened.ObsoleteActions = map[string]ObsoleteAction{batch.Checks[0].ID: {}}
			if _, stale := reopened.workerSources(input, cd); len(stale) != 0 {
				t.Fatal("obsolete development checks reached the gate")
			}
		})
	}
}
