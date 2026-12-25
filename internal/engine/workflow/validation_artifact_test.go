package workflow

import (
	"testing"

	"formal-gates/internal/engine/qa"
)

func TestArtifactRemediesRetireUnfinishedRepair(t *testing.T) {
	for _, kind := range []string{"THAW", "QA_ARTIFACT_REPAIR"} {
		t.Run(kind, func(t *testing.T) {
			task := TaskKey{Node: "repair", Step: "repair", Scope: "candidate"}
			set := &CaseSet{Status: "FROZEN", Manifest: qa.AcceptanceManifest{Cases: []qa.AcceptanceCase{{CaseID: "case"}}}}
			s := &State{PendingAsks: map[string]PendingAsk{}, Validation: &Validation{Sets: map[qa.ReviewKind]*CaseSet{qa.ReviewWhitebox: set}, Candidate: &qa.ValidationCandidate{Identity: "candidate"}, Waves: []ValidationWave{{ID: "wave", Status: "REPAIR", Repair: &ValidationRepair{Task: task}}}}}
			s.Tasks = map[TaskKey]Task{task: {Status: TaskQueued, Generation: 1}}
			request := ValidationRequest{Kind: kind, Mode: qa.ReviewWhitebox, Target: "wave", AffectedCases: []string{"case"}, StateRevision: 1}
			request = s.describeValidation(request)
			ask := PendingAsk{Control: ControlValidation, Validation: &request}
			payload := DecidePayload{Choice: "approve", Validation: &ValidationDecision{StateRevision: 1, Digest: request.Digest}}
			if err := (&Engine{}).acceptValidationDecision(s, ask, &payload, 2); err != nil {
				t.Fatal(err)
			}
			if s.TaskStatusOf(task) != TaskTerminal || set.Status != "THAWED" || s.Validation.Candidate != nil || s.currentValidationWave().Status != "INVALIDATED" {
				t.Fatalf("artifact remedy retained unfinished repair: task=%s set=%s wave=%s", s.TaskStatusOf(task), set.Status, s.currentValidationWave().Status)
			}
		})
	}
}
