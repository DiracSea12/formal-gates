package workflow

import (
	"cmp"
	"fmt"
	"formal-gates/internal/engine/definition"
	"formal-gates/internal/engine/plan"
	"formal-gates/internal/engine/qa"
	"formal-gates/internal/engine/review"
	"formal-gates/internal/engine/vcs"
	"formal-gates/internal/requirement"
	"maps"
	"slices"
	"strings"
)

// BindQACandidate freezes the delivered file identities that an execution compares.
func (s *State) BindQACandidate(input *WorkerInput) {
	v := input.Validation
	if input.Handler == definition.HandlerQAExecution && v != nil && v.Execution != nil {
		input.CandidateFiles = s.finalizedDelivery(v.Execution.Candidate).fileIdentities()
	}
}

// ExecutionObservationBinding describes the native hook after an accepted read.
type ExecutionObservationBinding struct {
	Reference NativeHandle `json:"reference"`
	Released  bool         `json:"released,omitempty"`
	Running   bool         `json:"running,omitempty"`
}

func (s *State) ExecutionBinding(ref ExecutionRef, kind ExecutionObservationKind, definition *definition.CompiledDefinition) (ExecutionObservationBinding, error) {
	_, execution, err := s.Execution(ref)
	if err != nil {
		return ExecutionObservationBinding{}, err
	}
	binding := ExecutionObservationBinding{Reference: execution.Reference, Released: execution.Stopped()}
	if kind == ExecutionRunning && execution.Observed != nil && execution.Observed.Kind == ExecutionRunning {
		_, err := s.WorkerExecutionIdentity(ref, definition)
		binding.Running = err == nil
	}
	return binding, nil
}

// WorkerExecutionIdentity verifies the exact registered execution before any
// workspace or semantic tool runs. Materials alone do not grant qualification.
func (s *State) WorkerExecutionIdentity(ref ExecutionRef, cd *definition.CompiledDefinition) (WorkerInput, error) {
	attempt, execution, err := s.Execution(ref)
	if err != nil {
		return WorkerInput{}, err
	}
	if !s.executionCurrent(ref) || execution.Reference.Provider == "" || execution.Termination() != nil || execution.StopRequestID != "" || s.ResetPending() || !s.parentReviewReady() {
		return WorkerInput{}, fmt.Errorf("worker execution has no current registered writing qualification")
	}
	project := s.workerInput
	if s.requirementChangePending() {
		project = s.issuedWorkerInput
	}
	input, current := project(s.PendingActions()[attempt.ActionID], cd)
	if !current || input.Pending.AttemptID != ref.AttemptID {
		return WorkerInput{}, fmt.Errorf("worker execution has no current issued business input")
	}

	return input, nil
}

// WorkerExecutionContext reads the current execution's business context,
// including an ended writer awaiting semantic admission. It grants no writes;
// historical executions use their original immutable material instead.
func (s *State) WorkerExecutionContext(ref ExecutionRef, cd *definition.CompiledDefinition) (WorkerInput, bool) {
	attempt, execution, err := s.Execution(ref)
	if err != nil {
		return WorkerInput{}, false
	}
	current, ok := s.CurrentAttempt(attempt.Task)
	latest, exists := current.CurrentExecution()
	if !ok || !exists || current.ID != attempt.ID || latest.ID != execution.ID {
		return WorkerInput{}, false
	}
	return s.issuedWorkerInput(s.PendingActions()[attempt.ActionID], cd)
}

// WorkerInput is a projection of an issued action, not another work ledger.
// Review and Validation carry their existing owners' exact business context.
type WorkerInput struct {
	BaseSnapshot             string                                  `json:"baseSnapshot,omitempty"`
	ImplementationBase       string                                  `json:"implementationBase,omitempty"`
	ImplementationChanges    []vcs.Change                            `json:"implementationChanges,omitempty"`
	CandidateFiles           map[string]string                       `json:"candidateFiles,omitempty"`
	Execution                ExecutionChoice                         `json:"execution"`
	DevelopmentDisabled      bool                                    `json:"developmentDisabled,omitempty"`
	RequirementPoints        []requirement.Point                     `json:"requirementPoints"`
	Intake                   *IntakeConfirmationReceipt              `json:"intake,omitempty"`
	Materials                []IntakeMaterial                        `json:"materials,omitempty"`
	SourceRefs               []WorkerSourceRef                       `json:"sourceRefs,omitempty"`
	CheckResults             []WorkerCheckResult                     `json:"checkResults,omitempty"`
	AvailableRouteCandidates []string                                `json:"availableRouteCandidates,omitempty"`
	RunID                    string                                  `json:"runId"`
	Provider                 string                                  `json:"provider"`
	VCS                      string                                  `json:"vcs"`
	Pending                  PendingAction                           `json:"pending"`
	Handler                  string                                  `json:"handler"`
	InputCodec               definition.CodecID                      `json:"inputCodec"`
	OutputCodec              definition.CodecID                      `json:"outputCodec"`
	RequirementDocument      requirement.FrozenRequirementProjection `json:"requirementDocument"`
	Scope                    *WorkerScope                            `json:"scope,omitempty"`
	PlanRedo                 *PlanRedo                               `json:"planRedo,omitempty"`
	ApprovedPlan             *plan.GranularityReview                 `json:"approvedPlan,omitempty"`
	RouteDraft               *plan.GranularityReview                 `json:"routeDraft,omitempty"`
	ApprovedChecks           []plan.DevelopmentCheck                 `json:"approvedChecks,omitempty"`
	RepairChecks             []plan.DevelopmentCheck                 `json:"repairChecks,omitempty"`
	Review                   *WorkerReviewInput                      `json:"review,omitempty"`
	Validation               *ValidationInput                        `json:"validation,omitempty"`
	DecisionNotes            *DecisionNotes                          `json:"decisionNotes,omitempty"`
	SentBack                 []SentBackWork                          `json:"sentBack,omitempty"`
}

const WorkerInputCodec definition.CodecID = "codec.any.in"

// WorkerScope carries confirmed child responsibilities without narrowing the
// complete requirement or the review of regressions caused by its changes.
type WorkerScope struct {
	Owner            string            `json:"owner"`
	AcceptanceOwners map[string]string `json:"acceptanceOwners"`
}

type WorkerReviewInput struct {
	Action              review.Action           `json:"action"`
	RequirementRevision string                  `json:"requirementRevision"`
	AuthorizationID     string                  `json:"authorizationId,omitempty"`
	SettledFindings     []review.SettledFinding `json:"settledFindings,omitempty"`
}

// PlanRedo projects the previous non-blocking proposal and its confirmed changes
// for every plan authoring role.
type PlanRedo struct {
	UnresolvedReferences *plan.ProposalReferences `json:"unresolvedReferences,omitempty"`
	Revision             string                   `json:"revision"`
	Reason               string                   `json:"reason,omitempty"`
	// DispatchID names the proposal invocation; the application derives Material
	// from its frozen materials and the current ones.
	DispatchID string           `json:"dispatchId"`
	Changes    []RedoChange     `json:"changes,omitempty"`
	Material   []MaterialChange `json:"material,omitempty"`
}

// RedoChange is one requirement confirmation after the previous proposal.
type RedoChange struct {
	Source         string `json:"source"`
	Classification string `json:"classification"`
}

// MaterialChange is the text difference of one confirmed material.
type MaterialChange struct {
	Path  string                 `json:"path"`
	Hunks []requirement.TextHunk `json:"hunks"`
}

func (s *State) WorkerInputs(cd *definition.CompiledDefinition) map[string]WorkerInput {
	values := map[string]WorkerInput{}
	for id, pending := range s.PendingActions() {
		if input, ok := s.workerInput(pending, cd); ok {
			values[id] = input
		}
	}
	return values
}

// WorkerInput projects one action through the same issuance owner as
// WorkerInputs. A pending requirement change holds new execution. An exhausted
// budget or unconfirmed plan holds replacements without revoking a live writer.
func (s *State) WorkerInput(id string, cd *definition.CompiledDefinition) (WorkerInput, bool) {
	return s.workerInput(s.PendingActions()[id], cd)
}

func (s *State) workerInput(pending PendingAction, cd *definition.CompiledDefinition) (WorkerInput, bool) {
	if pending.ActionID == "" || s.requirementChangePending() {
		return WorkerInput{}, false
	}
	if attempt := s.Attempts[pending.AttemptID]; attempt.BudgetExhausted() || s.recoveryHeld(pending.Task) {
		execution, issued := attempt.CurrentExecution()
		if !issued || execution.ClaimRevision == 0 || execution.Termination() != nil || execution.RetiredReason != "" {
			return WorkerInput{}, false
		}
	}
	return s.issuedWorkerInput(pending, cd)
}

func (s *State) issuedWorkerInput(pending PendingAction, cd *definition.CompiledDefinition) (WorkerInput, bool) {
	id := pending.ActionID
	if id == "" || s.Validation == nil || s.Validation.Document.Content == "" || s.abortRequested() || s.Attempts[pending.AttemptID].AwaitingResult {
		return WorkerInput{}, false
	}
	if _, obsolete := s.ObsoleteActions[id]; obsolete {
		return WorkerInput{}, false
	}
	if _, rejected := s.RejectedResults[id]; rejected {
		return WorkerInput{}, false
	}
	index := slices.IndexFunc(cd.Steps, func(step definition.CompiledStep) bool { return step.Header.ID == pending.Task.Step })
	if index < 0 || cd.Steps[index].IO.InputCodec != WorkerInputCodec {
		return WorkerInput{}, false
	}
	step := &cd.Steps[index]
	payload, ok := step.Payload.(definition.CompiledAgentStep)
	if !ok {
		return WorkerInput{}, false
	}
	if result, delivered := s.Results[id]; delivered && result.Validation != nil && (payload.Handler == definition.HandlerDevelopmentBatch || payload.Handler == definition.HandlerRepair) && !s.developmentContinuation(id, cd) {
		return WorkerInput{}, false
	}
	execution, _ := s.ActionExecutionChoice(id)
	input := WorkerInput{BaseSnapshot: s.BaseSnapshot, Execution: execution, Intake: s.CurrentIntakeConfirmation(), RunID: s.RunID, Provider: execution.Provider, VCS: s.VCSName, Pending: pending, Handler: string(payload.Handler), InputCodec: step.IO.InputCodec, OutputCodec: step.IO.OutputCodec, RequirementDocument: s.Validation.Document}

	if pending.ReviewSeries == review.StartReadiness {
		input.DevelopmentDisabled = !s.FlowNodeEnabled("development")
	}
	if s.SliceChild != nil {
		input.Scope = &WorkerScope{Owner: s.SliceChild.SliceID, AcceptanceOwners: maps.Clone(s.Topology.ACOwners)}
	}
	if value, ok := s.issuedValidationInput(id, pending, cd); ok {
		input.Validation = &value
	} else if pending.ReviewSeries != "" {
		series, ok := s.ReviewSeries.Series(pending.ReviewSeries)
		if !ok {
			return WorkerInput{}, false
		}
		// The result binds the revision of the requirement document it receives.
		input.Review = &WorkerReviewInput{Action: pending.ReviewSeries, RequirementRevision: s.Validation.RequirementRevision, AuthorizationID: review.AuthorizationOfDispatch(series, id), SettledFindings: review.SettledFindings(s.ReviewSeries)}
	} else {
		return WorkerInput{}, false
	}
	if input.Handler == definition.HandlerRepair || input.Handler == definition.HandlerDevelopmentPlan || input.Review != nil && input.Review.Action == review.StartReadiness && !input.DevelopmentDisabled {
		input.ApprovedChecks = s.approvedDevelopmentChecks()
		if input.Handler == definition.HandlerRepair {
			_, input.ApprovedPlan, _ = s.confirmedDevelopmentPlan()
			input.RepairChecks = s.repairChecks(s.validationWave(input.Validation.Binding.WaveID))
		} else {
			input.ApprovedPlan, input.PlanRedo = s.planBase(id)
		}
	}
	if input.Review != nil || input.Handler == definition.HandlerDevelopmentPlan {
		input.RouteDraft = s.routeDraft()
	}
	switch input.Handler {
	case definition.HandlerDevelopmentBatch, definition.HandlerRepair, definition.HandlerMergeResolve, definition.HandlerGate:
		input.ImplementationBase = s.BaseSnapshot
	case definition.HandlerQADesign, definition.HandlerQAReview, definition.HandlerQAExecution:
		if input.Validation.Manifest.Binding.ReviewKind != qa.ReviewWhitebox {
			input.ApprovedPlan = s.currentPlan()
		} else if input.Handler != definition.HandlerQAExecution {
			input.ImplementationBase, input.ApprovedChecks = s.BaseSnapshot, s.approvedDevelopmentChecks()
		}
	}
	input.RequirementPoints = s.workerRequirementPoints(input)
	input.SourceRefs, input.CheckResults = s.workerSources(input, cd)
	input.DecisionNotes = s.workNotes(input)
	input.SentBack = s.sentBackWork(id)
	return input, true
}

// DecisionNotes hands the user's own words on past decisions to whoever carries
// them out, apart from every task requirement.
type DecisionNotes struct {
	Message string   `json:"message"`
	Notes   []string `json:"notes"`
}

// note is what the user wrote with the decision: a window keeps it with the
// original answer, a conversation or terminal in the reason of the decision.
func (d RecordedDecision) note() string {
	switch {
	case d.UserInput != nil:
		return d.UserInput.Text
	case d.Validation != nil:
		return d.Validation.Reason
	case d.Review != nil && d.Review.Correction != nil:
		return d.Review.Correction.Reason
	case d.Review != nil && d.Review.RoundGrant != nil:
		return d.Review.RoundGrant.Reason
	}
	return ""
}

// decisionNotes lists the notes of the matching decisions in decision order.
// One answer to a group of decisions carries one note. A reset starts the work
// over, so earlier decisions no longer concern it. What the user wrote when
// asking for a requirement revision is the request itself, not a note.
func (s *State) decisionNotes(concerns func(RecordedDecision) bool) *DecisionNotes {
	reset, _ := s.resetDecision()
	decisions := slices.DeleteFunc(slices.Collect(maps.Values(s.Decisions)), func(d RecordedDecision) bool {
		return d.Revision < reset.Revision || strings.TrimSpace(d.note()) == "" || d.revisesRequirement() || !concerns(d)
	})
	slices.SortFunc(decisions, func(a, b RecordedDecision) int {
		return cmp.Or(cmp.Compare(a.Revision, b.Revision), strings.Compare(a.RequestID, b.RequestID))
	})
	var notes []string
	for _, d := range decisions {
		if note := strings.TrimSpace(d.note()); !slices.Contains(notes, note) {
			notes = append(notes, note)
		}
	}
	if len(notes) == 0 {
		return nil
	}
	return &DecisionNotes{Message: "用户作决定时写的说明，仅供参考，不改变任务要求。", Notes: notes}
}

// workNotes lists the notes of the decisions about this work: those answering
// for its task, validation batch or case review, those its batch or revision
// came from, and for a review the dispositions the settled findings show.
func (s *State) workNotes(input WorkerInput) *DecisionNotes {
	task := input.Pending.Task
	targets, origins := []string{task.String()}, []string{}
	if v := input.Validation; v != nil {
		if wave := s.validationWave(v.Binding.WaveID); wave != nil {
			targets, origins = append(targets, wave.ID), append(origins, wave.AuthorizationRequest)
		}
		if revision := v.RevisionInstruction; revision != nil && revision.Decision != nil {
			origins = append(origins, revision.Decision.RequestID)
		}
	}
	return s.decisionNotes(func(d RecordedDecision) bool {
		ask := s.PendingAsks[d.RequestID]
		var target string
		if ask.Validation != nil {
			target = ask.Validation.Target
		} else if ask.Execution != nil {
			target = s.Attempts[ask.Execution.AttemptID].Task.String()
		}
		return slices.Contains(targets, target) || slices.Contains(origins, d.RequestID) || input.Review != nil && d.Review != nil
	})
}

// RevisionNotes lists the notes of the review and plan decisions a pending
// requirement revision carries out.
func (s *State) RevisionNotes() *DecisionNotes {
	proposal, _ := s.unsettledProposal()
	return s.decisionNotes(func(d RecordedDecision) bool {
		return d.RequestID == planAdoptionPrefix+proposal || d.Review != nil && d.Review.Correction != nil && d.Review.Correction.RequirementRevision == s.RequirementRevision()
	})
}
