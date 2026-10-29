package protocol

import (
	"slices"

	"formal-gates/internal/engine/authoring"
	"formal-gates/internal/engine/compiler"
	"formal-gates/internal/engine/coverage"
	"formal-gates/internal/requirement"
)

// ValidationInput is a read-only projection of the exact issued obligation.
// It supplies contract values rather than asking the host to reconstruct them.
type ValidationInput struct {
	CommandCases        []string               `json:"commandCases,omitempty"`
	CommandSources      []string               `json:"commandSources,omitempty"`
	RevisionInstruction *QARevisionInstruction `json:"revisionInstruction,omitempty"`
	Observation         *ObservationInput      `json:"observation,omitempty"`
	ReviewBase          string                 `json:"reviewBase,omitempty"`
	ReviewArtifact      *CandidateEvidence     `json:"reviewArtifact,omitempty"`
	ExecutionFacts      []ExecutionFact        `json:"executionFacts,omitempty"`
	ReviewScope         coverage.ScopeMode     `json:"reviewScope,omitempty"`
	AcceptedSuggestions []QASuggestion         `json:"acceptedSuggestions,omitempty"`
	AffectedCases       []string               `json:"affectedCases,omitempty"`
	// RequirementDocument supplies the current confirmed context alongside
	// the original issued work binding, including explicitly carried work.
	RequirementDocument      requirement.FrozenRequirementProjection `json:"requirementDocument"`
	Workspace                *NativeResource                         `json:"workspace,omitempty"`
	Interruption             *RecoveryRecord                         `json:"interruption,omitempty"`
	Gate                     *GateInput                              `json:"gate,omitempty"`
	InheritableSharedReviews []coverage.ReviewDecision               `json:"inheritableSharedReviews,omitempty"`
	Repair                   *RepairInput                            `json:"repair,omitempty"`
	Development              *DevelopmentInput                       `json:"development,omitempty"`
	RequiredCases            []string                                `json:"requiredCases,omitempty"`
	Inherited                []coverage.ExecutionRecord              `json:"inherited,omitempty"`
	SourcePoints             []SourcePoint                           `json:"sourcePoints,omitempty"`
	Binding                  WorkBinding                             `json:"binding"`
	Handler                  string                                  `json:"handler"`
	Manifest                 coverage.AcceptanceManifest             `json:"manifest"`
	Contract                 *coverage.CoverageContract              `json:"contract,omitempty"`
	Whitelist                *coverage.ApprovedWhitelist             `json:"whitelist,omitempty"`
	Execution                *coverage.ExecutionBinding              `json:"execution,omitempty"`
	Completed                []coverage.ExecutionRecord              `json:"completed,omitempty"`
	InheritableReviews       []coverage.ReviewDecision               `json:"inheritableReviews,omitempty"`
	PendingCases             []string                                `json:"pendingCases,omitempty"`
	Conflict                 *ConflictInput                          `json:"conflict,omitempty"`
}

// QARevisionInstruction carries the original accepted reopening and its bound
// request. Decisions and PendingAsks remain the sole stored authority.
type QARevisionInstruction struct {
	Decision RecordedDecision  `json:"decision"`
	Request  ValidationRequest `json:"request"`
}

func (s *State) qaRevisionInstruction(mode coverage.ReviewKind, binding WorkBinding) *QARevisionInstruction {
	set := s.Validation.Sets[mode]
	if s.ResetPending() || set == nil || len(set.AffectedCases) == 0 {
		return nil
	}
	id, _ := s.designReopening(mode)
	decision, ok := s.Decisions[id]
	if !ok || decision.Validation == nil {
		return nil
	}
	request := s.PendingAsks[id].Validation
	if request == nil || request.Binding.Generation != binding.Generation || request.Binding.RequirementRevision != binding.RequirementRevision {
		return nil
	}
	originalRequest := *request
	originalRequest.Summary = nil
	return &QARevisionInstruction{Decision: decision, Request: originalRequest}
}

func (s *State) ValidationInputs(cd *compiler.CompiledDefinition) map[string]ValidationInput {
	values := map[string]ValidationInput{}
	if s.Validation == nil || s.abortRequested() {
		return values
	}
	for id, pending := range s.PendingActions {
		if input, ok := s.issuedValidationInput(id, pending, cd); ok {
			values[id] = input
		}
	}
	return values
}

func (s *State) issuedValidationInput(id string, pending PendingAction, cd *compiler.CompiledDefinition) (ValidationInput, bool) {
	if s.Validation == nil || s.abortRequested() || s.validationDispatchBlocked(id) || !s.prewaveDispatchCurrent(id, cd) {
		return ValidationInput{}, false
	}
	if _, ok := s.DispatchBindings[id]; !ok {
		return ValidationInput{}, false
	}
	return s.validationInput(pending, cd), true
}

func (s *State) validationInput(pending PendingAction, cd *compiler.CompiledDefinition) ValidationInput {
	binding := s.DispatchBindings[pending.ActionID]
	mode := s.validationMode(pending.Task)
	role := s.validationRole(pending.Task, cd)
	input := ValidationInput{Binding: binding, Handler: role, RequirementDocument: s.Validation.Document}
	if r, ok := s.NativeResources[binding.WorkspaceID]; ok {
		input.Workspace = &r
	}
	for i := len(s.RecoveryRecords) - 1; i >= 0; i-- {
		record := s.RecoveryRecords[i]
		rejected := s.RejectedResults[record.ActionID]
		previousRejection := record.ActionID == s.Attempts[pending.Task].PreviousAction && record.AttemptID == rejected.AttemptID && rejected.Task == pending.Task && rejected.Status == "REJECTED_INVALID_RESULT" && s.DispatchBindings[record.ActionID] == binding
		if record.Task == pending.Task && (record.RequestID != "" || rejected.Payload.Outcome == OutcomeRuntimeError || previousRejection) {
			input.Interruption = &record
			break
		}
	}
	if role == authoring.HandlerDevelopmentPlan {
		return input
	}
	if role == authoring.HandlerQADesign && mode == coverage.ReviewWhitebox {
		input.ReviewBase = s.Validation.DevelopmentSnapshot
	}
	if role == authoring.HandlerQAReview && mode == coverage.ReviewWhitebox {
		input.ReviewBase = s.Validation.DevelopmentSnapshot
		if set := s.Validation.Sets[mode]; set != nil && set.Candidate != "" {
			for _, receipt := range s.HostActionReceipts {
				if receipt.AdapterOperation != "op.candidate" || receipt.Status != HostActionStatusExecuted && receipt.Status != HostActionStatusReconciled {
					continue
				}
				intent, known := s.hostIntent(receipt.ActionID)
				if !known {
					continue
				}
				params, proof, err := validateCandidateReceipt(s.NativeVCS(), intent, receipt)
				if err == nil && params.Stage == "QA_ARTIFACT" && proof.Identity == set.Candidate && s.candidateManifestCurrent(params, mode) {
					input.ReviewBase = params.Base
					input.ReviewArtifact = &proof
					break
				}
			}
		}
	}
	if role == authoring.HandlerMergeResolve {
		input.Conflict = s.conflictInput(pending.Task.Scope)
	}
	if role == authoring.HandlerValidationObservation {
		input.Observation = s.validationObservationInput()
		if input.Observation != nil {
			for i := range input.Observation.Suggestions {
				suggestion := &input.Observation.Suggestions[i]
				resource := s.taskResource(s.Validation.Sets[suggestion.Mode].DesignTask, cd)
				suggestion.Workspace = &resource
			}
		}
		return input
	}
	if role == authoring.HandlerGate {
		input.Gate = s.gateInput(binding, pending.Task)
	}
	if role == authoring.HandlerDevelopmentBatch {
		input.Development = s.developmentInput(pending.Task, cd)
	}
	c := s.coverageContract(s.Validation.Candidate)
	switch role {
	case authoring.HandlerQADesign, authoring.HandlerQAReview:
		source, current := s.issuedPrewaveSources(binding, cd)
		if !current {
			return input
		}
		c.RequiredSources.Binding = source
		contract := modeCoverageContract(c, mode)
		contract.Candidate = nil
		input.Contract = &contract
	case authoring.HandlerRepairVerify:
		input.Contract = &c
		if context, ok := s.repairComparisonContext(pending.Task, cd); ok {
			input.Repair = s.repairComparisonInput(context)
			input.ExecutionFacts = s.repairComparisonFacts(context, cd)
		}
	case authoring.HandlerRepair:
		input.Contract = &c
		input.Repair = s.repairInput(pending.Task)
		if work := s.repairMember(pending.Task); work != nil {
			input.Development = s.repairDevelopmentInput(*work)
		}
	}
	input.Manifest.Points, input.SourcePoints = s.coveragePoints()
	input.Manifest.Binding = coverage.ManifestBinding{SourceBinding: c.RequiredSources.Binding, ReviewKind: mode, RouteScope: s.validationRouteDigest(), TopologyScope: digestOfCanonical(s.Topology)}
	for _, src := range c.RequiredSources.Sources {
		if src.Applicability == coverage.QAApplicability {
			input.Manifest.Sources = append(input.Manifest.Sources, src.SourceID)
		}
	}
	if set := s.Validation.Sets[mode]; set != nil {
		input.Manifest = set.Manifest
		if (role == authoring.HandlerQADesign || role == authoring.HandlerQAReview) && len(set.AffectedCases) > 0 {
			input.AffectedCases = slices.Clone(set.AffectedCases)
			if s.prewaveDispatchCurrent(pending.ActionID, cd) {
				input.RevisionInstruction = s.qaRevisionInstruction(mode, binding)
			}
			for _, suggestion := range set.Suggestions {
				if suggestion.Decision == "ACCEPT" {
					input.AcceptedSuggestions = append(input.AcceptedSuggestions, suggestion)
				}
			}
		}
		if role == authoring.HandlerQAReview {
			input.ReviewScope = coverage.ScopeFull
			for _, prior := range set.ReviewHistory {
				if prior.Review.Scope == coverage.ScopeFull && prior.Manifest.Binding.ReviewKind == mode {
					input.ReviewScope = coverage.ScopeAffected
					break
				}
			}
		}
		input.InheritableReviews = s.inheritableReviews(set)
		input.InheritableSharedReviews = s.inheritableSharedReviews(set)
	}
	if role == authoring.HandlerQADesign || role == authoring.HandlerQAReview {
		input.Manifest.Binding.SourceBinding = c.RequiredSources.Binding
		if binding.RouteScope != "" {
			input.Manifest = manifestAtRoute(input.Manifest, binding.RouteScope)
		}
		for i := range input.Contract.Manifests {
			input.Contract.Manifests[i].Binding.SourceBinding = c.RequiredSources.Binding
			if binding.RouteScope != "" {
				input.Contract.Manifests[i] = manifestAtRoute(input.Contract.Manifests[i], binding.RouteScope)
			}
		}
	}
	if role == authoring.HandlerQAExecution {
		wave := s.validationWave(binding.WaveID)
		if wave == nil {
			return input
		}
		contract, whitelist, err := s.executionContract(mode, wave)
		if err == nil {
			input.Contract = &contract
			input.Whitelist = &whitelist
			input.Execution = &coverage.ExecutionBinding{RequiredSourcesDigest: whitelist.RequiredSourcesDigest, ManifestDigest: whitelist.ManifestDigest, MapDigest: whitelist.MapDigest, WhitelistDigest: whitelist.Digest, Candidate: wave.Candidate, Scope: wave.Scope}
			input.Execution.ExpectedCaseIDs = executionCaseIDs(whitelist)
			if target := wave.Targets[pending.Task.String()]; target != nil {
				input.RequiredCases = slices.Clone(requiredExecutionCases(wave, target, whitelist))
				input.ExecutionFacts = s.qaExecutionFacts(target, cd)
				for _, missing := range s.qaCommandPlans(target, cd) {
					input.CommandCases = append(input.CommandCases, missing.QA.CaseID)
					input.CommandSources = append(input.CommandSources, missing.QA.Source)
				}
				input.Inherited, _ = s.executionInheritance(wave, mode, whitelist, input.RequiredCases, target.ScopeReason)
				if target.Execution != nil {
					input.Completed = target.Execution.Records
				}
			}
			for _, edge := range whitelist.Entries {
				complete := slices.ContainsFunc(input.Completed, func(record coverage.ExecutionRecord) bool {
					return record.ReviewKind == edge.ReviewKind && record.SourceID == edge.SourceID && record.PointID == edge.PointID && record.CaseID == edge.CaseID
				})
				if !complete && !slices.Contains(input.PendingCases, edge.CaseID) {
					input.PendingCases = append(input.PendingCases, edge.CaseID)
				}
			}
			slices.Sort(input.PendingCases)
		}
	}
	return input
}
