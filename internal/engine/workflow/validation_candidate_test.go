package workflow

import (
	"bytes"
	"encoding/json"
	"fmt"
	"maps"
	"reflect"
	"testing"

	"formal-gates/internal/engine/definition"
	developmentplan "formal-gates/internal/engine/plan"
	"formal-gates/internal/engine/qa"
	"formal-gates/internal/engine/vcs"
)

func TestCandidateFileIdentitiesUseOnlyTheAcceptedDelivery(t *testing.T) {
	t.Parallel()
	state := &State{PendingHostActions: map[string]HostActionIntent{}, HostActionReceipts: map[string]HostActionReceipt{}, ReconciledEffects: map[string]ReconciledEffect{}}
	bound := qa.ValidationCandidate{Identity: "candidate", Digest: "candidate-tree"}
	record := func(id, stage string, revision uint64, candidate qa.ValidationCandidate, object, status string) {
		t.Helper()
		paths := []string{"app.go", "removed.go"}
		params, err := normalizeHostActionParams(CandidateParameters{Stage: stage, Finalize: true, Paths: paths})
		if err != nil {
			t.Fatal(err)
		}
		intent := HostActionIntent{ActionID: id, Revision: revision, PayloadDigest: "signed-" + id, Adapter: &AdapterHostAction{Operation: "op.candidate", Params: params}}
		evidence := CandidateEvidence{ParametersDigest: intent.PayloadDigest, Identity: candidate.Identity, Digest: candidate.Digest, Paths: paths, Changes: []vcs.Change{
			{Path: "app.go", Object: object, Kind: "M"},
			{Path: "removed.go", Object: "old", Kind: "D"},
			{Path: "undeclared.go", Object: "unapproved", Kind: "M"},
		}}
		values, err := normalizeHostActionParams(evidence)
		if err != nil {
			t.Fatal(err)
		}
		state.HostActionReceipts[id] = HostActionReceipt{ActionID: id, AdapterOperation: "op.candidate", Status: HostActionStatusExecuted, AdapterEvidence: &AdapterEvidence{Values: values}}
		if status == "" {
			state.PendingHostActions[id] = intent
		} else {
			state.ReconciledEffects[id] = ReconciledEffect{Intent: &intent, Status: status}
		}
	}
	record("candidate", candidateStageReviewReady, 1, bound, "approved-object", "FULFILLED")
	record("same-identity-other-tree", candidateStageReviewReady, 2, qa.ValidationCandidate{Identity: bound.Identity, Digest: "wrong-tree"}, "wrong-tree-object", "")
	record("same-tree-other-identity", candidateStageReviewReady, 3, qa.ValidationCandidate{Identity: "wrong-candidate", Digest: bound.Digest}, "wrong-candidate-object", "")
	record("other-role", candidateStageQAArtifact, 4, bound, "other-role-object", "")
	record("withdrawn", candidateStageReviewReady, 5, bound, "withdrawn-object", "WITHDRAWN")
	record("superseded", candidateStageReviewReady, 6, bound, "superseded-object", "SUPERSEDED")
	if got := state.finalizedDelivery(bound).fileIdentities(); !reflect.DeepEqual(got, map[string]string{"app.go": "approved-object"}) {
		t.Fatalf("projection did not preserve the authorized candidate file identities: %v", got)
	}
	if got := state.finalizedDelivery(qa.ValidationCandidate{Identity: bound.Identity}).fileIdentities(); got != nil {
		t.Fatal("a bare identity provided evidence without its frozen tree digest")
	}
}

func TestEmptyCandidatePathsPreserveIdentityAndAllowanceAfterReload(t *testing.T) {
	t.Parallel()
	set := CaseSet{Paths: []string{}}
	data, err := json.Marshal(set)
	if err != nil {
		t.Fatal(err)
	}
	var restored CaseSet
	if err := json.Unmarshal(data, &restored); err != nil {
		t.Fatal(err)
	}
	if restored.Paths != nil {
		t.Fatal("saved empty case paths did not exercise the nil reload boundary")
	}
	original := CandidateParameters{Stage: "QA_ARTIFACT", Base: "development-source", Paths: set.Paths, RouteScope: "issued-route", DesignTasks: map[qa.ReviewKind]TaskKey{qa.ReviewWhitebox: {Node: "validation", Step: "qa.design", Scope: "whitebox"}}}
	raw, err := json.Marshal(original)
	if err != nil {
		t.Fatal(err)
	}
	correlation := candidateCorrelation(original)
	after, err := json.Marshal(original)
	if err != nil || !bytes.Equal(raw, after) || original.Paths == nil {
		t.Fatal("semantic identity changed the original protocol parameters")
	}
	current := original
	current.Paths, current.RouteScope = restored.Paths, "current-route"
	state := &State{RunID: "delivery", NativeRoot: t.TempDir(), HostActionFailures: map[string][]HostActionReceipt{}, ReconciledEffects: map[string]ReconciledEffect{}}
	issuedResource := state.resource("candidate", original.Base, "ownership:"+correlation)
	if candidateCorrelation(current) != correlation || state.resource("candidate", current.Base, "ownership:"+candidateCorrelation(current)) != issuedResource {
		t.Fatal("state reload or route context replaced the same empty-path responsibility")
	}
	for i, id := range []string{"first-call", "second-call"} {
		state.HostActionFailures[id] = []HostActionReceipt{{ActionID: id, AdapterOperation: "op.candidate", Correlation: correlation, Status: HostActionStatusFailed, FailureClass: definition.FailureTransientEngine}}
		state.ReconciledEffects[id] = ReconciledEffect{Intent: &HostActionIntent{ActionID: id, Revision: uint64(i + 1)}}
	}
	intent := HostActionIntent{Correlation: candidateCorrelation(current)}
	_, used, max := state.candidateFailureRoute(intent)
	if used != 2 || max != 2 || state.admitNativeSigning(intent) == nil {
		t.Fatal("empty-path reload or route context reset the exhausted native allowance")
	}
	for _, changed := range []CandidateParameters{
		{Stage: original.Stage, Base: original.Base, Paths: []string{"app_test.go"}, DesignTasks: original.DesignTasks},
		{Stage: original.Stage, Base: "different-source", DesignTasks: original.DesignTasks},
	} {
		changedCorrelation := candidateCorrelation(changed)
		changedIntent := HostActionIntent{Correlation: changedCorrelation}
		_, used, max := state.candidateFailureRoute(changedIntent)
		if changedCorrelation == correlation || used != 0 || max != 2 || state.admitNativeSigning(changedIntent) != nil {
			t.Fatal("different paths or source inherited an unrelated responsibility")
		}
	}
	current.Paths = []string{"app_test.go"}
	changed := current
	changed.Paths = []string{"other_test.go"}
	if candidateCorrelation(current) == candidateCorrelation(changed) {
		t.Fatal("nonempty path differences lost their effect identity")
	}
}

func TestCandidateSourcePathsRetainsTheFormalInput(t *testing.T) {
	t.Parallel()
	state := &State{NativeRoot: t.TempDir(), IntakeConfirmationReceipt: &IntakeConfirmationReceipt{RequirementSource: "docs/contract.md", Artifacts: []IntakeArtifact{{Path: "docs/contract.md"}}}}
	manifest := []string{"app.go"}
	want := []string{"app.go", "docs/contract.md"}
	if actual := state.candidateSourcePaths(manifest); !reflect.DeepEqual(actual, want) || !reflect.DeepEqual(manifest, []string{"app.go"}) {
		t.Fatalf("native source lost its formal input or changed the worker manifest: %v", actual)
	}
	if actual := state.candidateSourcePaths(want); !reflect.DeepEqual(actual, want) {
		t.Fatalf("already declared formal input changed: %v", actual)
	}
	state.NativeRoot = ""
	if actual := state.candidateSourcePaths(manifest); !reflect.DeepEqual(actual, manifest) {
		t.Fatalf("non-native source invented a physical input: %v", actual)
	}
}

// addCandidate records an accepted candidate effect at the state revision.
func addCandidate(t *testing.T, s *State, revision uint64, p CandidateParameters, evidence CandidateEvidence) {
	t.Helper()
	params, err := normalizeHostActionParams(p)
	if err != nil {
		t.Fatal(err)
	}
	id := fmt.Sprintf("candidate-%d", revision)
	evidence.ParametersDigest, evidence.WorkspaceID, evidence.Paths = id, p.WorkspaceID, p.Paths
	values, err := normalizeHostActionParams(evidence)
	if err != nil {
		t.Fatal(err)
	}
	if s.ReconciledEffects == nil {
		s.ReconciledEffects = map[string]ReconciledEffect{}
	}
	if s.HostActionReceipts == nil {
		s.HostActionReceipts = map[string]HostActionReceipt{}
	}
	intent := HostActionIntent{ActionID: id, Revision: revision, PayloadDigest: id, Adapter: &AdapterHostAction{Operation: "op.candidate", Params: params}}
	s.ReconciledEffects[id] = ReconciledEffect{Intent: &intent, Status: "FULFILLED"}
	s.HostActionReceipts[id] = HostActionReceipt{ActionID: id, AdapterOperation: "op.candidate", Status: HostActionStatusExecuted, AdapterEvidence: &AdapterEvidence{Values: values}}
}

func addAssembly(t *testing.T, s *State, revision uint64, identity string) {
	t.Helper()
	addCandidate(t, s, revision, CandidateParameters{Stage: candidateStageDevelopment}, CandidateEvidence{Identity: identity, Digest: identity + "-tree"})
}

// Development work that is ordered again after the assembly voids it; an
// assembly made after that order holds.
func TestAssembledContentFollowsTheOrderOfRepeatedWork(t *testing.T) {
	t.Parallel()
	repair := TaskKey{Step: definition.DevelopmentRepairStep, Scope: "wave"}
	for name, sample := range map[string]struct {
		ordered uint64
		task    TaskKey
		want    string
	}{
		"repeated before the assembly": {ordered: 1, task: repair, want: "assembled"},
		"repeated after the assembly":  {ordered: 3, task: repair},
		"gate repeated after it":       {ordered: 3, task: TaskKey{Step: "validation.gate"}, want: "assembled"},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			s := &State{Validation: &Validation{}, RequirementRevisions: []ConfirmedRevision{{StateRevision: sample.ordered, WorkDecisions: []RequirementWorkDecision{{Work: RequirementWork{Task: sample.task}, Disposition: RequirementWorkRedo}}}}}
			addAssembly(t, s, 2, "assembled")
			if got := s.DevelopmentSnapshot(); got != sample.want {
				t.Fatalf("assembled content = %q, want %q", got, sample.want)
			}
		})
	}
}

// A development workspace that starts over holds the main line under an
// identity of its own. Work on that identity still holds the merged slices.
func TestWorkInRestartedWorkspaceHoldsMergedSlices(t *testing.T) {
	t.Parallel()
	plan := ownedDevelopmentPlan()
	s := &State{Topology: &TopologyBinding{Decision: developmentplan.TopologySplit, Slices: []string{"core", "tooling"}}}
	deliverSlices(t, s, plan, "core", "tooling")
	merged := mergeSlices(t, s, "start", "core", "tooling")
	workspace := NativeResource{ID: "development", Role: "development", Source: "first source", Identity: "restarted"}
	params, err := normalizeHostActionParams(WorkspaceParameters{Resource: workspace, Start: merged})
	if err != nil {
		t.Fatal(err)
	}
	values, err := normalizeHostActionParams(WorkspaceEvidence{Resource: workspace})
	if err != nil {
		t.Fatal(err)
	}
	s.ReconciledEffects["restart"] = ReconciledEffect{Intent: &HostActionIntent{ActionID: "restart", Revision: 10, Adapter: &AdapterHostAction{Operation: "op.workspace", Params: params}}, Status: "FULFILLED"}
	s.HostActionReceipts["restart"] = HostActionReceipt{ActionID: "restart", AdapterOperation: "op.workspace", Status: HostActionStatusExecuted, AdapterEvidence: &AdapterEvidence{Values: values}}
	addCandidate(t, s, 11, CandidateParameters{Stage: candidateStageDevelopment, Base: "restarted", WorkspaceID: workspace.ID, RepairTask: &TaskKey{Node: "validation", Step: definition.DevelopmentRepairStep, Scope: "wave"}}, CandidateEvidence{Identity: "repaired", Digest: "repaired-tree"})
	if want := s.mergedDeliveries(merged); len(want) != 2 || !maps.Equal(s.mergedDeliveries("repaired"), want) {
		t.Fatalf("repaired content holds %v, want %v", s.mergedDeliveries("repaired"), want)
	}
	if tip := s.mainlineTip(); tip.evidence.Identity != "repaired" {
		t.Fatalf("main line ends at %q, want the repair", tip.evidence.Identity)
	}
}

// Only a batch or an accepted repair continues development. The tests a
// whitebox design writes are frozen on the assembled content, not into it.
func TestAssembledContentStandsUntilDevelopmentContinues(t *testing.T) {
	t.Parallel()
	for name, sample := range map[string]struct {
		binding WorkBinding
		status  string
		want    string
	}{
		"whitebox design":   {binding: WorkBinding{Task: TaskKey{Step: "qa.design"}}, status: OutcomePass, want: "assembled"},
		"unfinished repair": {binding: WorkBinding{Task: TaskKey{Step: definition.DevelopmentRepairStep}, WaveID: "wave", BatchID: "core"}, status: validationContinue, want: "assembled"},
		"accepted repair":   {binding: WorkBinding{Task: TaskKey{Step: definition.DevelopmentRepairStep}, WaveID: "wave"}, status: OutcomePass},
		"unfinished batch":  {binding: WorkBinding{Task: TaskKey{Step: "development.worker"}, BatchID: "core"}, status: validationContinue},
		"accepted batch":    {binding: WorkBinding{Task: TaskKey{Step: "development.worker"}, BatchID: "core"}, status: OutcomePass},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			s := &State{Validation: &Validation{}, DispatchBindings: map[string]WorkBinding{"later": sample.binding}, DispatchIssueRevisions: map[string]uint64{"later": 3}}
			s.Results = map[string]WorkerResult{"later": {WorkerResultPayload: WorkerResultPayload{ActionID: "later", Outcome: OutcomePass, Validation: &ValidationResult{Binding: sample.binding, Status: sample.status, Development: &DevelopmentEvidence{Paths: []string{"app_test.go"}}}}}}
			addAssembly(t, s, 2, "assembled")
			if got := s.DevelopmentSnapshot(); got != sample.want {
				t.Fatalf("assembled content = %q, want %q", got, sample.want)
			}
		})
	}
}

// A carried artifact needs a complete original version witness and unchanged
// source-to-case content. A reworded point leaves its cases as they are, and
// independent QA progress does not change its inputs.
func TestCarriedCandidateReceiptVerifiesFullManifest(t *testing.T) {
	t.Parallel()
	for _, change := range []string{"route", "requirement", "source", "reworded point", "edge", "test-reference", "missing-witness"} {
		t.Run(change, func(t *testing.T) {
			original := qa.AcceptanceManifest{
				Binding: qa.ManifestBinding{SourceBinding: qa.SourceBinding{RunID: "run", RequirementRevision: "signed-requirement", SolutionRevision: "signed-solution"}, ReviewKind: qa.ReviewWhitebox, RouteScope: "signed-route", TopologyScope: "signed-topology"},
				Sources: []string{"requirement"},
				Points:  []qa.AcceptancePoint{{PointID: "behavior", ObservableBehavior: "valid input is accepted", Oracle: "accepted"}},
				Cases:   []qa.AcceptanceCase{{CaseID: "valid", TestRef: "app_test.go::TestValid", Oracle: "accepted"}},
				Edges:   []qa.CoverageEdge{{SourceID: "requirement", PointID: "behavior", CaseID: "valid"}},
			}
			development := TaskKey{Node: "validation", Step: "development.worker", Scope: "plan:command"}
			design := TaskKey{Node: "validation", Step: "qa.design", Scope: "1:WHITEBOX"}
			binding := WorkBinding{Task: design, RequirementRevision: "signed-requirement", Generation: 1, RouteScope: "signed-route", Candidate: "development"}
			params := CandidateParameters{
				Stage: "QA_ARTIFACT", Base: "development", RequirementRevision: "signed-requirement", Generation: 1, RouteScope: "signed-route",
				Paths: []string{"app_test.go"}, SourceTasks: []TaskKey{development},
				DesignTasks:  map[qa.ReviewKind]TaskKey{qa.ReviewWhitebox: design},
				CaseVersions: map[qa.ReviewKind]string{qa.ReviewWhitebox: digestOfCanonical(original)},
			}
			data, err := json.Marshal(original)
			if err != nil {
				t.Fatal(err)
			}
			var current qa.AcceptanceManifest
			if err := json.Unmarshal(data, &current); err != nil {
				t.Fatal(err)
			}
			current.Binding.RouteScope = "added-gate-route"
			generation := uint64(1)
			revision := "signed-requirement"
			if change != "route" {
				generation, revision = 2, "confirmed-requirement"
				current.Binding.RequirementRevision = revision
			}
			switch change {
			case "source":
				current.Sources[0] = "different-requirement"
			case "reworded point":
				current.Points[0].Oracle = "different-outcome"
			case "edge":
				current.Edges[0].PointID = "different-behavior"
			case "test-reference":
				current.Cases[0].TestRef = "app_test.go::TestDifferent"
			}
			result := &ValidationResult{Binding: binding, Status: "PASS", Manifest: &original}
			state := &State{
				Validation: &Validation{
					RequirementRevision: revision, Generation: generation,
					Sets: map[qa.ReviewKind]*CaseSet{qa.ReviewWhitebox: {DesignTask: design, Status: "REVIEW", Manifest: current, Version: digestOfCanonical(current)}},
				},
				DispatchBindings: map[string]WorkBinding{"design": binding},
				Results:          map[string]WorkerResult{"design": {WorkerResultPayload: WorkerResultPayload{ActionID: "design", Outcome: OutcomePass, Validation: result}, Digest: digestOfCanonical(result)}},
				RequirementRevisions: []ConfirmedRevision{{Revision: revision, WorkDecisions: []RequirementWorkDecision{
					{Work: RequirementWork{ActionID: "development", Task: development, IssuedRevision: 1, RequirementRevision: "signed-requirement"}, Disposition: RequirementWorkCarry, Reason: "retain unchanged development"},
					{Work: RequirementWork{ActionID: "design", Task: design, IssuedRevision: 2, RequirementRevision: "signed-requirement"}, Disposition: RequirementWorkCarry, Reason: "retain unchanged design"},
				}}},
			}
			addAssembly(t, state, 1, "development")
			if change == "missing-witness" {
				state.Results = nil
			}
			raw, err := json.Marshal(params)
			if err != nil {
				t.Fatal(err)
			}
			var fields map[string]any
			if err := json.Unmarshal(raw, &fields); err != nil {
				t.Fatal(err)
			}
			intent := HostActionIntent{PayloadDigest: "signed-parameters", Adapter: &AdapterHostAction{Operation: "op.candidate", Params: fields}}
			receipt := HostActionReceipt{AdapterEvidence: &AdapterEvidence{Values: map[string]any{"parametersDigest": "signed-parameters", "identity": "qa-artifact", "digest": "artifact-content", "paths": params.Paths, "testOnly": true, "productionViewEqual": true}}}
			engine := &Engine{}
			if err := engine.applyCandidateReceipt(state, intent, receipt); err != nil {
				t.Fatal(err)
			}
			want := ""
			if change == "route" || change == "requirement" || change == "reworded point" {
				want = "qa-artifact"
			}
			if got := state.Validation.Sets[qa.ReviewWhitebox].Candidate; got != want {
				t.Fatalf("artifact projection = %q, want %q", got, want)
			}
			if !reflect.DeepEqual(state.Validation.Sets[qa.ReviewWhitebox].Manifest, current) || change != "missing-witness" && !reflect.DeepEqual(*state.Results["design"].Validation.Manifest, original) {
				t.Fatal("receipt changed its original or current manifest evidence")
			}
		})
	}
}

// A completed artifact can project across route context changes; superseded
// case inputs settle without promoting the old artifact.
func TestCandidateReceiptRequiresIssuedCaseContent(t *testing.T) {
	t.Parallel()
	for _, changed := range []bool{false, true} {
		name := "route context only"
		if changed {
			name = "case content changed"
		}
		t.Run(name, func(t *testing.T) {
			manifest := qa.AcceptanceManifest{Binding: qa.ManifestBinding{ReviewKind: qa.ReviewWhitebox, RouteScope: "original-route"}, Cases: []qa.AcceptanceCase{{CaseID: "valid", TestRef: "app_test.go::TestValid", Oracle: "valid input accepted"}}}
			design := TaskKey{Node: "validation", Step: "qa.design", Scope: "design"}
			params := CandidateParameters{DesignTasks: map[qa.ReviewKind]TaskKey{qa.ReviewWhitebox: design}, Stage: "QA_ARTIFACT", RequirementRevision: "confirmed", Generation: 1, RouteScope: "original-route", CaseVersions: map[qa.ReviewKind]string{qa.ReviewWhitebox: digestOfCanonical(manifest)}, Paths: []string{"app_test.go"}}
			manifest.Binding.RouteScope = "added-ordinary-gate"
			if changed {
				manifest.Cases[0].TestRef = "app_test.go::TestDifferentBehavior"
			}
			s := &State{Validation: &Validation{RequirementRevision: "confirmed", Generation: 1, Sets: map[qa.ReviewKind]*CaseSet{qa.ReviewWhitebox: {DesignTask: design, Status: "REVIEW", Manifest: manifest, Version: digestOfCanonical(manifest)}}}}
			encoded, err := json.Marshal(params)
			if err != nil {
				t.Fatal(err)
			}
			fields := map[string]any{}
			if err := json.Unmarshal(encoded, &fields); err != nil {
				t.Fatal(err)
			}
			intent := HostActionIntent{PayloadDigest: "issued-parameters", Adapter: &AdapterHostAction{Operation: "op.candidate", Params: fields}}
			receipt := HostActionReceipt{AdapterEvidence: &AdapterEvidence{Values: map[string]any{"parametersDigest": "issued-parameters", "identity": "candidate-with-tests", "digest": "candidate-content", "paths": []string{"app_test.go"}, "testOnly": true, "productionViewEqual": true}}}
			engine := &Engine{}
			err = engine.applyCandidateReceipt(s, intent, receipt)
			if changed {
				if err != nil || s.Validation.Sets[qa.ReviewWhitebox].Candidate != "" {
					t.Fatal("changed case content accepted an old artifact receipt")
				}
			} else if err != nil || s.Validation.Sets[qa.ReviewWhitebox].Candidate != "candidate-with-tests" {
				t.Fatalf("route-only projection rejected exact artifact: %v", err)
			}
		})
	}
}

func TestCandidateFilesRequireOriginalManifestRelations(t *testing.T) {
	t.Parallel()
	design := TaskKey{Node: "validation", Step: "qa.design", Scope: "1:WHITEBOX"}
	manifest := qa.AcceptanceManifest{Binding: qa.ManifestBinding{ReviewKind: qa.ReviewWhitebox}, Cases: []qa.AcceptanceCase{{CaseID: "case", TestRef: "test_app.py::valid", Files: []string{"assertion.data"}, SharedSteps: []string{"setup"}}}, SharedSteps: []qa.SharedStep{{ID: "setup", Files: []string{"shared.data"}}, {ID: "unreferenced", Files: []string{"unrelated.data"}}}}
	set := &CaseSet{DesignTask: design, Manifest: manifest}
	s := &State{Validation: &Validation{Generation: 1, Sets: map[qa.ReviewKind]*CaseSet{qa.ReviewWhitebox: set}}}
	p := CandidateParameters{Generation: 1, DesignTasks: map[qa.ReviewKind]TaskKey{qa.ReviewWhitebox: design}, CaseVersions: map[qa.ReviewKind]string{qa.ReviewWhitebox: digestOfCanonical(manifest)}, TestFiles: []string{"assertion.data", "shared.data"}}
	if !s.candidateManifestCurrent(p) {
		t.Fatal("exact original file relation rejected")
	}
	p.TestFiles = append(p.TestFiles, "unrelated.data")
	if s.candidateManifestCurrent(p) {
		t.Fatal("unrelated shared material gained signed scope")
	}
	p.TestFiles = []string{"assertion.data", "shared.data"}
	set.Manifest.SharedSteps[0].Files = []string{"changed.data"}
	if s.candidateManifestCurrent(p) {
		t.Fatal("changed file relation reused original candidate identity")
	}
}
