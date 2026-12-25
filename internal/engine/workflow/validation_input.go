package workflow

import (
	"slices"

	"formal-gates/internal/engine/definition"
	"formal-gates/internal/engine/qa"
	"formal-gates/internal/requirement"
)

// ValidationInput is a read-only projection of the exact issued obligation.
// It supplies contract values rather than asking the host to reconstruct them.
type ValidationInput struct {
	// SourceResult identifies the accepted checkpoint behind the current context.
	SourceResult        string                 `json:"sourceResult,omitempty"`
	CommandCases        []string               `json:"commandCases,omitempty"`
	CommandSources      []string               `json:"commandSources,omitempty"`
	CommandIssue        string                 `json:"commandIssue,omitempty"`
	CommandIssueEntry   int                    `json:"commandIssueEntry,omitempty"`
	RevisionInstruction *QARevisionInstruction `json:"revisionInstruction,omitempty"`
	Observation         *ObservationInput      `json:"observation,omitempty"`
	ReviewBase          string                 `json:"reviewBase,omitempty"`
	ReviewArtifact      *CandidateEvidence     `json:"reviewArtifact,omitempty"`
	ExecutionFacts      []ExecutionFact        `json:"executionFacts,omitempty"`
	ReviewScope         qa.ScopeMode           `json:"reviewScope,omitempty"`
	AffectedCases       []string               `json:"affectedCases,omitempty"`
	// RequirementDocument is included only when projecting an obligation on its own.
	RequirementDocument  *requirement.FrozenRequirementProjection `json:"requirementDocument,omitempty"`
	Workspace            *NativeResource                          `json:"workspace,omitempty"`
	Interruption         *RecoveryRecord                          `json:"interruption,omitempty"`
	Gate                 *GateInput                               `json:"gate,omitempty"`
	Repair               *RepairInput                             `json:"repair,omitempty"`
	Development          *DevelopmentInput                        `json:"development,omitempty"`
	RequiredCases        []string                                 `json:"requiredCases,omitempty"`
	Inherited            []qa.ExecutionRecord                     `json:"inherited,omitempty"`
	SourcePoints         []SourcePoint                            `json:"sourcePoints,omitempty"`
	Binding              WorkBinding                              `json:"binding"`
	Handler              string                                   `json:"handler"`
	Manifest             qa.AcceptanceManifest                    `json:"manifest"`
	ReviewedDesignDigest string                                   `json:"reviewedDesignDigest,omitempty"`
	Contract             *qa.CoverageContract                     `json:"contract,omitempty"`
	Whitelist            *qa.ApprovedWhitelist                    `json:"whitelist,omitempty"`
	Execution            *qa.ExecutionBinding                     `json:"execution,omitempty"`
	Completed            []qa.ExecutionRecord                     `json:"completed,omitempty"`
	// CarriedReview holds the conclusions a case-set review takes over.
	CarriedReview *qa.ReviewResult             `json:"carriedReview,omitempty"`
	PendingCases  []string                     `json:"pendingCases,omitempty"`
	Exchanges     map[string][]qa.CaseExchange `json:"exchanges,omitempty"`
	Reassigned    map[string][]qa.CaseRuling   `json:"reassigned,omitempty"`
	Conflict      *ConflictInput               `json:"conflict,omitempty"`
}

// ExecutionCaseIDs lists pending approved comparisons and reportable command
// issues in the original receipt order. Completed cases retain their evidence.
func (input ValidationInput) ExecutionCaseIDs() []string {
	ids := []string{}
	for _, fact := range input.ExecutionFacts {
		if slices.Contains(input.RequiredCases, fact.CaseID) && slices.Contains(input.PendingCases, fact.CaseID) && !slices.Contains(ids, fact.CaseID) {
			ids = append(ids, fact.CaseID)
		}
	}
	return ids
}

func (input ValidationInput) qaExecutionReady() bool {
	return len(input.CommandCases) != 0 || len(input.ExecutionCaseIDs()) != 0
}

func (s *State) ValidationInputs(cd *definition.CompiledDefinition) map[string]ValidationInput {
	values := map[string]ValidationInput{}
	if s.Validation == nil || s.abortRequested() {
		return values
	}
	for id, pending := range s.PendingActions() {
		if input, ok := s.issuedValidationInput(id, pending, cd); ok {
			document := s.Validation.Document
			input.RequirementDocument = &document
			values[id] = input
		}
	}
	return values
}

func (s *State) issuedValidationInput(id string, pending PendingAction, cd *definition.CompiledDefinition) (ValidationInput, bool) {
	if s.Validation == nil || s.abortRequested() || s.validationDispatchBlocked(id) {
		return ValidationInput{}, false
	}
	binding, ok := s.DispatchBindings[id]
	if !ok {
		return ValidationInput{}, false
	}
	var input ValidationInput
	current, sources, receipts := s.validationWorkApplicability(binding, cd, &input)
	if !current {
		return ValidationInput{}, false
	}
	input = s.validationInput(pending, cd, input, sources, receipts)
	return input, input.Handler != definition.HandlerQAExecution || input.qaExecutionReady()
}

func (s *State) validationAttemptProgress(attempt Attempt, binding WorkBinding, role string) (string, *RecoveryRecord) {
	return s.validationProgress(PendingAction{ActionID: attempt.ActionID, AttemptID: attempt.ID}, binding, role)
}

func (s *State) validationProgress(pending PendingAction, binding WorkBinding, role string) (string, *RecoveryRecord) {
	var source string
	if role == definition.HandlerQADesign || role == definition.HandlerQAExecution {
		source = s.latestValidationCheckpoint(pending.ActionID, binding).Digest
	}
	attempt := s.Attempts[pending.AttemptID]
	previous, exists := s.RejectedResults[attempt.PreviousAction]
	if !exists || previous.Task != binding.Task {
		return source, nil
	}
	original, known := s.Attempts[previous.AttemptID]
	if !known || original.ActionID != previous.ActionID || original.Task != previous.Task {
		return source, nil
	}
	sameWork := s.DispatchBindings[previous.ActionID] == binding
	if role == definition.HandlerQAExecution && (source != "" || !sameWork || original.Generation != attempt.Generation) {
		return source, nil
	}
	if previous.Payload.Outcome != OutcomeRuntimeError && !(previous.Status == "REJECTED_INVALID_RESULT" && sameWork) {
		return source, nil
	}
	return source, &RecoveryRecord{
		ActionID: previous.ActionID, AttemptID: previous.AttemptID, Task: previous.Task,
		Class: previous.Payload.FailureClass, Detail: previous.Reason,
		InterruptionReason: previous.Payload.InterruptionReason, BlockingFact: previous.Payload.BlockingFact,
	}
}

func (s *State) validationInput(pending PendingAction, cd *definition.CompiledDefinition, input ValidationInput, sources qa.SourceBinding, receipts []acceptedCandidateReceipt) ValidationInput {
	binding := s.DispatchBindings[pending.ActionID]
	mode := s.validationMode(pending.Task)
	role := s.validationRole(pending.Task, cd)
	input.Binding, input.Handler = binding, role
	if wave := s.validationWave(binding.WaveID); role == definition.HandlerQAExecution && wave != nil {
		target := wave.Targets[pending.Task.String()]
		issued := s.qaExecutionInput(target, cd)
		if issued.Binding != binding || issued.Whitelist == nil {
			return input
		}
		input = issued
		input.Handler = role
		baseline, original := s.executionBaseline(wave, mode)
		input.Inherited, _ = s.executionInheritance(wave, baseline, original, *input.Whitelist, input.RequiredCases, target.ScopeReason)
	} else {
		input.SourceResult, input.Interruption = s.validationProgress(pending, binding, role)
	}
	if r, ok := s.NativeResources[binding.WorkspaceID]; ok {
		input.Workspace = &r
	}

	if role == definition.HandlerDevelopmentPlan {
		return input
	}
	prewave := role == definition.HandlerQADesign || role == definition.HandlerQAReview
	if prewave && mode == qa.ReviewWhitebox {
		input.ReviewBase = s.authoringBase(s.NativeResources[binding.WorkspaceID])
	}
	set := s.Validation.Sets[mode]
	if binding.QACommandIssue != "" {
		return input
	}
	whiteboxReview := role == definition.HandlerQAReview && mode == qa.ReviewWhitebox
	if whiteboxReview && set != nil && set.Candidate != "" {
		if receipts == nil {
			receipts = s.acceptedCandidateReceipts()
		}
		for _, accepted := range receipts {
			if accepted.parameters.Stage != candidateStageQAArtifact || accepted.evidence.Identity != set.Candidate {
				continue
			}
			params, proof, err := validateCandidateReceipt(s.NativeVCS(), accepted.intent, s.HostActionReceipts[accepted.intent.ActionID])
			if err == nil && s.candidateManifestCurrent(params) {
				input.ReviewBase = params.Base
				input.ReviewArtifact = &proof
				break
			}
		}
	}
	if role == definition.HandlerValidationObservation {
		return input
	}
	if !prewave {
		sources = s.coverageBinding()
	}
	c := s.coverageContractFor(sources, s.Validation.Candidate)
	switch role {
	case definition.HandlerMergeResolve:
		input.Conflict = s.conflictInput(pending.Task.Scope)
	case definition.HandlerGate:
		input.Gate = s.gateInput(binding, pending.Task)
	case definition.HandlerDevelopmentBatch:
		input.Development = s.developmentInput(pending.Task, cd)
	case definition.HandlerQADesign, definition.HandlerQAReview:
		contract := modeCoverageContract(c, mode)
		contract.Candidate = nil
		input.Contract = &contract
	case definition.HandlerRepairVerify:
		input.Contract = &c
		if context, ok := s.repairComparisonContext(pending.Task, cd); ok {
			input.Repair = s.repairComparisonInput(context)
			input.ExecutionFacts, _ = s.repairComparisonFacts(context, cd)
		}
	case definition.HandlerRepair:
		input.Contract = &c
		input.Repair = s.repairInput(pending.Task)
		if work := s.repairMember(pending.Task); work != nil {
			input.Development = s.repairDevelopmentInput(*work)
		}
	}
	points, links := s.coveragePoints()
	input.SourcePoints = links
	if prewave {
		input.Reassigned = s.reassigned(mode)
	}
	if set == nil {
		input.Manifest.Points = points
		input.Manifest.Binding = s.manifestBinding(mode, c.RequiredSources.Binding)
		for _, src := range c.RequiredSources.Sources {
			if src.Applicability == qa.QAApplicability {
				input.Manifest.Sources = append(input.Manifest.Sources, src.SourceID)
			}
		}
	} else {
		input.Manifest = set.Manifest
		issued := s.DispatchIssueRevisions[pending.ActionID]
		if prewave {
			input.RevisionInstruction = s.qaRevisionInstruction(mode, binding, issued, role)
		}
		if role == definition.HandlerQADesign {
			_, affected := s.qaDesignScope(mode, set, input.RevisionInstruction.Review())
			input.AffectedCases = slices.Clone(affected)
		}
		if role == definition.HandlerQAReview {
			input.AffectedCases = slices.Clone(set.AffectedCases)
			input.ReviewScope = qa.ReviewScope(mode, set.ReviewHistory)
			input.CarriedReview = s.carriedCaseReview(mode)
		}
	}
	if prewave {
		input.Manifest.Binding.SourceBinding = c.RequiredSources.Binding
		input.Manifest = manifestAtRoute(input.Manifest, binding.RouteScope)
		if role == definition.HandlerQADesign {
			input.ReviewedDesignDigest = set.reviewedDesignDigest(input.Manifest.Binding)
		}
		if set != nil {
			input.Exchanges = s.caseExchanges(mode, input, role)
		}
		for i := range input.Contract.Manifests {
			input.Contract.Manifests[i] = input.Manifest
		}
	}
	return input
}

// caseExchanges gives a reviewer every earlier round on a place. A designer
// receives only the places it still has to answer, the cases rejected along with
// a shared step they use, and the places a judgment left to other verification.
func (s *State) caseExchanges(mode qa.ReviewKind, input ValidationInput, role string) map[string][]qa.CaseExchange {
	set := s.Validation.Sets[mode]
	last := set.lastReview()
	open := input.RevisionInstruction.Review().Findings()
	exchanges := map[string][]qa.CaseExchange{}
	for _, group := range qa.ReviewGroups() {
		for _, id := range input.Manifest.ReviewIDs(group) {
			rounds := qa.Exchange(set.ReviewHistory, group, id)
			answerable := slices.ContainsFunc(open, func(finding qa.ReviewFinding) bool { return finding.Group == group && finding.ID == id })
			latest, _ := last.Review.Decision(group, id)
			undecided := latest.Status == qa.StatusFail && !concludes(last, group, id)
			settled := s.settledRuling(mode, group, id)
			excluded := settled != nil && settled.Decision != FindingDismissed
			if len(rounds) != 0 && (role == definition.HandlerQAReview || answerable || undecided || excluded) {
				exchanges[string(group)+":"+id] = rounds
			}
		}
	}
	return exchanges
}

func (s *State) bindQACommandRepair(input *ValidationInput, repair qaCommandRepair) {
	set := s.Validation.Sets[s.validationMode(repair.binding.Task)]
	if set == nil {
		return
	}
	input.Manifest = set.Manifest
	input.CommandCases = []string{repair.issue.CaseID}
	input.CommandIssue = repair.issue.Reason
	input.ExecutionFacts = []ExecutionFact{{CaseID: repair.issue.CaseID, Operations: []ExecutionOperationFact{repair.fact}}}
	// Preparation ordinals precede the case recipe.
	p := repair.fact.Parameters
	_, plans, err := s.qaOperations(p.Binding)
	if err != nil {
		return
	}
	for _, plan := range plans {
		if plan.QA.Source == p.QA.Source {
			input.CommandIssueEntry = p.QA.Ordinal - plan.QA.Ordinal + 1
			break
		}
	}
}
