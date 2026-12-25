package workflow

import (
	"slices"
	"strings"

	"formal-gates/internal/engine/definition"
	"formal-gates/internal/engine/qa"
)

// ObservationInput projects the current finite semantic duties from their
// finding, target and original-result owners. It is not another workflow ledger.
type ObservationInput struct {
	WaveID      string                  `json:"waveId"`
	Candidate   qa.ValidationCandidate  `json:"candidate"`
	Scopes      []ObservationScope      `json:"scopes,omitempty"`
	GateImpacts []ObservationGateImpact `json:"gateImpacts,omitempty"`
}
type ObservationProblem struct {
	Candidate int `json:"candidate"`
	ValidationProblem
	Findings []ObservationFinding `json:"findings"`
}

// ObservationFinding's Candidate is the number SAME_AS selects it by. The
// target's merged execution report is shown once; FailedRecords point into its
// records (1-based).
type ObservationFinding struct {
	Candidate     int               `json:"candidate,omitempty"`
	Finding       ValidationFinding `json:"finding"`
	Target        ValidationTarget  `json:"target"`
	FailedRecords []int             `json:"failedRecords,omitempty"`
	// Run is what the failed case or check ran and returned.
	Run string `json:"run,omitempty"`
	// AtStart is what a failed complete check returned at the start of the run.
	AtStart *StartRun `json:"atStart,omitempty"`
}
type ObservationScope struct {
	Mode              qa.ReviewKind           `json:"mode"`
	Manifest          qa.AcceptanceManifest   `json:"manifest"`
	ApprovedCases     []string                `json:"approvedCases"`
	MustExecute       []string                `json:"mustExecute"`
	Baseline          *ValidationTarget       `json:"baseline,omitempty"`
	BaselineCandidate *qa.ValidationCandidate `json:"baselineCandidate,omitempty"`
}
type ObservationGateImpact struct {
	Gate     string                 `json:"gate"`
	Range    *GateInput             `json:"range"`
	Previous qa.ValidationCandidate `json:"previous"`
	Evidence WorkerResult           `json:"evidence"`
}

func (s *State) validationObservationInput() *ObservationInput {
	if s.Validation == nil || s.requirementChangePending() || s.abortRequested() {
		return nil
	}
	wave := s.currentValidationWave()
	if wave == nil {
		return nil
	}
	if wave.Generation != s.Validation.Generation || wave.RouteDigest != s.validationRouteDigest(s.RouteConfirmed) {
		return nil
	}
	input := &ObservationInput{WaveID: wave.ID, Candidate: wave.Candidate}
	if wave.Status == validationCollecting {
		for _, key := range sortedTargetKeys(wave) {
			target := wave.Targets[key]
			if target.Kind == validationTargetQA && wave.Scope == qa.ScopeAffected && target.Status == validationPending && len(target.RequiredCases) == 0 {
				contract, whitelist, err := s.executionContract(target.Mode, wave)
				if err != nil {
					continue
				}
				value := ObservationScope{Mode: target.Mode, ApprovedCases: whitelist.CaseIDs(), MustExecute: []string{}}
				for _, manifest := range contract.Manifests {
					if manifest.Binding.ReviewKind == target.Mode {
						value.Manifest = manifest
						break
					}
				}
				baseline, original := s.executionBaseline(wave, target.Mode)
				if baseline != nil {
					projected := *original
					projected.DispositionReason = ""
					value.Baseline = &projected
					candidate := baseline.Candidate
					value.BaselineCandidate = &candidate
				}
				for _, edge := range whitelist.Entries {
					if _, err := s.inheritedExecutionRecord(wave, baseline, original, edge, "", ""); err != nil && !slices.Contains(value.MustExecute, edge.CaseID) {
						value.MustExecute = append(value.MustExecute, edge.CaseID)
					}
				}
				slices.Sort(value.MustExecute)
				input.Scopes = append(input.Scopes, value)
			}
			if target.Kind == validationTargetGate && target.GateImpact != nil && target.GateImpact.Decision == "" {
				prior := s.validationWave(target.GateImpact.SourceWave)
				if prior == nil {
					continue
				}
				for _, source := range prior.Targets {
					if source.Gate == target.Gate && source.Status == OutcomePass {
						binding := WorkBinding{WaveID: wave.ID, Candidate: wave.Candidate.Identity}
						input.GateImpacts = append(input.GateImpacts, ObservationGateImpact{Gate: target.Gate, Range: s.gateInput(binding, target.Task), Previous: prior.Candidate, Evidence: s.Results[source.ResultAction]})
						break
					}
				}
			}
		}
	}
	if len(input.Scopes)+len(input.GateImpacts) == 0 {
		return nil
	}
	return input
}

// observationFinding projects a finding with its target, whose execution report
// is shown apart from the finding; FailedRecords point into that report.
func (s *State) observationFinding(f *ValidationFinding, failures failedRecords) (ObservationFinding, *ValidationTarget) {
	target := s.validationFindingTarget(s.validationWave(f.WaveID), f)
	projected := *target
	projected.DispositionReason = ""
	projected.Execution = nil
	value := ObservationFinding{Finding: *f, Target: projected}
	_, value.FailedRecords = failures.of(s, f)
	if f.ExecutionFailure != nil {
		_, value.Run = s.failureEvidence(f)
	}
	if target.Kind == validationTargetCheck {
		value.AtStart = s.checkAtStart(target, f.ExecutionFailure.Cases[0])
	}
	return value, target
}

// findingResult is the original result that holds the evidence of a finding's
// target.
func (s *State) findingResult(f *ValidationFinding, target *ValidationTarget) WorkerResult {
	if result, current := s.Results[target.ResultAction]; current {
		return result
	}
	for _, original := range s.ObsoleteResults[target.ResultAction] {
		if original.ActionID == target.ResultAction && original.Outcome == OutcomePass && original.Validation != nil && !original.Validation.Checkpoint && original.Validation.Binding.WaveID == f.WaveID && original.Validation.Binding.Task.String() == f.Target {
			return original
		}
	}
	return WorkerResult{}
}

func observationTask(cd *definition.CompiledDefinition, input *ObservationInput) TaskKey {
	return pipelineTask(cd, definition.HandlerValidationObservation, input.WaveID+":"+strings.TrimPrefix(digestOfCanonical(input), "sha256:"))
}

func (e *Engine) acceptWorkerObservations(s *State, record WorkerResult, nextRevision uint64) error {
	input := s.validationObservationInput()
	if input == nil || s.sourceValidationTask(record.Validation.Binding.Task) != observationTask(e.cfg.Definition, input) {
		return validationError("semantic observation differs from the current frozen duties")
	}
	expected := len(input.Scopes) + len(input.GateImpacts)
	observations := record.Validation.Observations
	if len(observations) != expected {
		return validationError("semantic result must cover exactly the issued observation duties")
	}
	seen := map[string]bool{}
	for _, payload := range observations {
		o := payload.Validation
		if payload.Subject != input.WaveID || o == nil {
			return validationError("semantic observation differs from its issued wave")
		}
		key := o.Kind
		switch o.Kind {
		case "EXECUTION_SCOPE":
			key += ":" + string(o.Mode)
			if !slices.ContainsFunc(input.Scopes, func(v ObservationScope) bool { return v.Mode == o.Mode }) {
				return validationError("execution scope was not issued")
			}
		case "GATE_IMPACT":
			key += ":" + o.Gate
			if !slices.ContainsFunc(input.GateImpacts, func(v ObservationGateImpact) bool { return v.Gate == o.Gate }) {
				return validationError("gate impact was not issued")
			}
		default:
			return validationError("semantic worker cannot authorize this observation kind")
		}
		if seen[key] {
			return validationError("semantic duty is duplicated")
		}
		seen[key] = true
	}
	// Freshness is checked once for the whole package. Each original validator
	// mutates its own domain; all mutations are accepted in the same transaction.
	for i := range observations {
		if err := e.acceptValidationObservation(s, &observations[i], nextRevision); err != nil {
			return err
		}
	}
	return nil
}

func (s *State) RouteConfirmationDue(_ *definition.CompiledDefinition) bool {
	return s.SliceChild != nil && s.FlowNodeEnabled("development") && s.Topology != nil && !s.RouteConfirmed &&
		s.Phase != PhasePreparing && s.Phase != PhaseSliceReady && s.Phase != PhaseTerminal && s.parentReviewReady() &&
		s.PreDevelopmentReviewsSatisfied() && s.readinessPreparationReady() && !s.requirementChangePending() && !s.abortRequested() && !s.resetPending()
}

// FindingProblemID is the original adjudication owner's deterministic NEW identity.
func FindingProblemID(f ValidationFinding) string {
	return digestOfCanonical(struct {
		Finding  string
		Revision int
	}{f.ID, len(f.History) + 1})
}
