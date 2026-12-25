package workflow

import (
	"cmp"
	"fmt"
	"testing"

	"formal-gates/internal/engine/definition"
)

// prepareWorkspace accepts the workspace the task is issued on.
func prepareWorkspace(t *testing.T, s *State, task TaskKey, cd *definition.CompiledDefinition) NativeResource {
	t.Helper()
	resource := s.taskResource(task, cd)
	if resource.ID == "" {
		t.Fatalf("task %s has no workspace to prepare", task)
	}
	start := s.unitStart(task, cd)
	resource.Status, resource.Identity = resourceReady, cmp.Or(start, resource.Source)
	if s.NativeResources == nil {
		s.NativeResources = map[string]NativeResource{}
	}
	s.NativeResources[resource.ID] = resource
	revision := uint64(len(s.HostActionReceipts) + 1)
	id := fmt.Sprintf("workspace-%d", revision)
	params, err := normalizeHostActionParams(WorkspaceParameters{Resource: resource, Task: &task, Start: start, RequirementRevision: s.Validation.RequirementRevision, Generation: s.Validation.Generation})
	if err != nil {
		t.Fatal(err)
	}
	values, err := normalizeHostActionParams(WorkspaceEvidence{ParametersDigest: id, Resource: resource})
	if err != nil {
		t.Fatal(err)
	}
	acceptNativeEffect(s, HostActionIntent{ActionID: id, Revision: revision, PayloadDigest: id, Adapter: &AdapterHostAction{Operation: "op.workspace", Params: params}}, values)
	return resource
}

// freezeRepair accepts the source a completed repair member was frozen at.
func freezeRepair(t *testing.T, s *State, task TaskKey) {
	t.Helper()
	revision := uint64(len(s.HostActionReceipts) + 1)
	identity := fmt.Sprintf("repair-source-%d", revision)
	addCandidate(t, s, revision, CandidateParameters{Stage: candidateStageDevelopment, RepairTask: &task, SourceTasks: []TaskKey{task}, RequirementRevision: s.Validation.RequirementRevision, Generation: s.Validation.Generation}, CandidateEvidence{Identity: identity, Digest: identity + "-tree", GateView: &GateReviewView{}})
}

// mergeRepair accepts the merge of a frozen repair member into the repaired
// content of its wave.
func mergeRepair(t *testing.T, s *State, member repairWork) {
	t.Helper()
	prefix := member.wave.Candidate.Identity
	for _, stage := range []string{"MERGE_START", "MERGE_FINISH"} {
		params, ready := s.repairMergeParameters(member, nil, prefix, s.repairAssemblyResource(member.wave), s.repairMembers(member.wave))
		if !ready || params.Stage != stage {
			t.Fatalf("repair member %s is not ready for %s: %+v", member.task, stage, params)
		}
		revision := uint64(len(s.HostActionReceipts) + 1)
		identity := prefix
		if stage == "MERGE_FINISH" {
			identity = fmt.Sprintf("merged-%d", revision)
		}
		addCandidate(t, s, revision, params, CandidateEvidence{Identity: identity, Digest: identity + "-tree", Integration: &IntegrationEvidence{Incoming: params.Integration.Incoming, Prefix: prefix}})
	}
}

// acceptNativeEffect records a fulfilled native effect with its evidence.
func acceptNativeEffect(s *State, intent HostActionIntent, values map[string]any) {
	if s.ReconciledEffects == nil {
		s.ReconciledEffects = map[string]ReconciledEffect{}
	}
	if s.HostActionReceipts == nil {
		s.HostActionReceipts = map[string]HostActionReceipt{}
	}
	s.ReconciledEffects[intent.ActionID] = ReconciledEffect{Intent: &intent, Status: "FULFILLED"}
	s.HostActionReceipts[intent.ActionID] = HostActionReceipt{ActionID: intent.ActionID, AdapterOperation: intent.Adapter.Operation, Status: HostActionStatusExecuted, AdapterEvidence: &AdapterEvidence{Values: values}}
}
