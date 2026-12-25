package workflow

import (
	"reflect"
	"strings"
	"testing"

	"formal-gates/internal/engine/definition"
	"formal-gates/internal/engine/review"
)

func TestGateAdmissionRequiresEvidenceForFinalFindings(t *testing.T) {
	t.Parallel()
	cd := compiledCanonicalWorkflow(t)
	e := &Engine{cfg: Config{Definition: cd}}
	s := pointResponsibilityState()
	s.Validation.Generation = 1
	task := pipelineTask(cd, definition.HandlerGate, "wave:quality")
	target := &ValidationTarget{Task: task, Kind: "GATE", Gate: "quality", Status: "PENDING"}
	s.Validation.Waves = []ValidationWave{{ID: "wave", Generation: 1, Status: validationCollecting, Targets: map[string]*ValidationTarget{task.String(): target}}}
	s.Validation.Findings = map[string]*ValidationFinding{}
	binding := WorkBinding{Task: task, WaveID: "wave", Generation: 1}
	s.DispatchBindings = map[string]WorkBinding{"gate-result": binding}
	p := &ValidationResult{Binding: binding, Status: OutcomeFail, Findings: []review.Finding{{
		Severity: "P1", Message: "Valid input was only queued", SeverityRationale: "Normal input no longer reaches the result",
		Requirement: "AC-001", NormalPath: "Submit valid input", ActualError: "The command only queues valid input", DeferralImpact: "Users cannot obtain the result",
	}}, RequirementResults: []RequirementDecision{
		{PointID: "AC-001", Status: OutcomeFail, Evidence: "The command only queued valid input", FindingIndexes: []int{0}},
		{PointID: "AC-002", Status: OutcomePass, Evidence: "Other input returned the expected error"},
		{PointID: "solution", Status: OutcomePass, Evidence: "The documented public command was available"},
	}}
	record := WorkerResult{WorkerResultPayload: WorkerResultPayload{ActionID: "gate-result", Outcome: OutcomePass, Validation: p}}
	if _, err := e.prepareValidationResult(s, record, 2); err == nil || rejectionCode(t, err) != CodeValidationEvidenceRejected || !strings.Contains(err.Error(), "还缺 locations。") {
		t.Fatalf("direct final result missing a finding location must reject: %v", err)
	}
	p.Checkpoint = true
	if _, err := e.prepareValidationResult(s, record, 2); err == nil || rejectionCode(t, err) != CodeValidationEvidenceRejected || !strings.Contains(err.Error(), "only QA design and execution can record a checkpoint") {
		t.Fatalf("direct gate result with a checkpoint must reject: %v", err)
	}
	if len(s.Validation.Findings) != 0 || target.Status != "PENDING" || target.ResultAction != "" {
		t.Fatalf("rejected result published a finding or settled its target: %+v", target)
	}
	p.Checkpoint = false
	p.Findings[0].Locations = []string{"result.txt:2"}
	next, err := e.prepareValidationResult(s, record, 2)
	if err != nil {
		t.Fatal(err)
	}
	id := validationFindingID(binding.WaveID, task.String(), 0, p.Findings[0])
	finding := next.Findings[id]
	settled := next.Waves[0].Targets[task.String()]
	if len(next.Findings) != 1 || finding == nil || finding.WaveID != binding.WaveID || finding.Target != task.String() || !reflect.DeepEqual(finding.Raw, &p.Findings[0]) || settled.ResultAction != record.ActionID || settled.Status != OutcomeFail {
		t.Fatalf("corrected result lost its original evidence or settlement: %+v %+v", finding, settled)
	}
}

func TestFinalFindingEvidenceDependsOnValidationRole(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name       string
		role       string
		checkpoint bool
		wantError  bool
	}{
		{name: "gate checkpoint flag", role: definition.HandlerGate, checkpoint: true, wantError: true},
		{name: "QA execution final", role: definition.HandlerQAExecution, wantError: true},
		{name: "QA execution checkpoint", role: definition.HandlerQAExecution, checkpoint: true},
		{name: "QA review", role: definition.HandlerQAReview},
	} {
		t.Run(tc.name, func(t *testing.T) {
			result := ValidationResult{Checkpoint: tc.checkpoint, Findings: []review.Finding{{
				Severity: "P1", Message: "Valid input was only queued", SeverityRationale: "Normal input no longer reaches the result",
				Requirement: "AC-001", NormalPath: "Submit valid input", ActualError: "The command only queues valid input", DeferralImpact: "Users cannot obtain the result",
			}}}
			err := result.validateFinalFindings(tc.role)
			if tc.wantError {
				if err == nil || rejectionCode(t, err) != CodeValidationEvidenceRejected || !strings.Contains(err.Error(), "还缺 locations。") {
					t.Fatalf("missing finding location must reject: %v", err)
				}
			} else if err != nil {
				t.Fatalf("role does not settle final findings: %v", err)
			}
		})
	}
}
