package workflow

import (
	"encoding/json"
	"fmt"
	"slices"
	"strings"
	"time"

	"formal-gates/internal/engine/definition"
)

// Execution records a physical carrier of an Attempt. Its immutable issuance
// and accepted native facts are independent of business outcome and task status.
type Execution struct {
	ID            string `json:"id"`
	RequestDigest string `json:"requestDigest"`
	SourceResult  string `json:"sourceResult,omitempty"`
	Directory     string `json:"directory"`
	Parent        string `json:"parent"`
	Locator       string `json:"locator"`
	// ClaimRevision is zero until Start is claimed, then retains that commit.
	ClaimRevision uint64 `json:"claimRevision"`
	// StartDelivery is the commit authorizing the current native start request.
	StartDelivery uint64       `json:"startDelivery,omitempty"`
	Reference     NativeHandle `json:"reference"`

	Observed          *ExecutionObservation `json:"observed,omitempty"`
	ObservationOutage *ObservationOutage    `json:"observationOutage,omitempty"`
	TurnRetry         *ExecutionTurnRetry   `json:"turnRetry,omitempty"`
	// InheritedReviewContext latches a verified native launch fact for this execution.
	InheritedReviewContext bool `json:"inheritedReviewContext,omitempty"`

	StopRequestID string `json:"stopRequestId,omitempty"`
	RetiredReason string `json:"retiredReason,omitempty"`
}

// ObservationOutage retains the beginning and last native confirmation for the
// current loss of visibility. Observed still carries the original error fact.
type ObservationOutage struct {
	Since         time.Time                `json:"since"`
	LastConfirmed ExecutionObservationKind `json:"lastConfirmed,omitempty"`
}

func (execution Execution) Termination() *ExecutionObservation {
	if execution.Observed != nil && execution.Observed.Kind == ExecutionEnded {
		return execution.Observed
	}
	return nil
}

// externallyInterrupted requires the original writer's confirmed termination.
func (execution Execution) externallyInterrupted() bool {
	termination := execution.Termination()
	return termination != nil && (termination.Cause == ExecutionInterrupted ||
		(termination.Cause == ExecutionFailed || termination.Cause == ExecutionCompleted) && termination.FailureClass == definition.FailureTransientEngine)
}

func (execution Execution) frozenWrite() *FrozenWrite {
	if terminal := execution.Termination(); terminal != nil {
		return terminal.FrozenWrite
	}
	return nil
}

func (execution Execution) Stopped() bool {
	return execution.Termination() != nil || execution.startDeferred() || execution.Withdrawn() ||
		execution.Observed != nil && (execution.Observed.Kind == ExecutionNotStarted || execution.Observed.Kind == ExecutionStartFailed)
}

// Withdrawn reports a claimed start retired before a process could start.
// A deferred creation confirms that the parent created no child.
func (execution Execution) Withdrawn() bool {
	return execution.ClaimRevision != 0 && execution.RetiredReason != "" && (execution.Observed == nil || execution.startDeferred())
}

func (execution Execution) startDeferred() bool {
	return execution.Reference.Provider == "" && execution.Observed != nil &&
		execution.Observed.Kind == ExecutionStartDeferred && execution.Observed.StartDelivery == execution.StartDelivery
}

func (a Attempt) CurrentExecution() (Execution, bool) {
	if len(a.Executions) == 0 {
		return Execution{}, false
	}
	return a.Executions[len(a.Executions)-1], true
}

func (s *State) Execution(ref ExecutionRef) (Attempt, Execution, error) {
	if err := ref.Validate(); err != nil {
		return Attempt{}, Execution{}, err
	}
	attempt, ok := s.Attempts[ref.AttemptID]
	if !ok || ref.RunID != s.RunID || attempt.Task != ref.Task || attempt.Generation != ref.Generation {
		return Attempt{}, Execution{}, fmt.Errorf("execution reference differs from its issued attempt")
	}
	for _, execution := range attempt.Executions {
		if execution.ID == ref.ExecutionID {
			return attempt, execution, nil
		}
	}
	return Attempt{}, Execution{}, fmt.Errorf("execution was not issued by this attempt")
}

func (s *State) ExecutionRef(task TaskKey) (ExecutionRef, bool) {
	attempt, ok := s.CurrentAttempt(task)
	if !ok {
		return ExecutionRef{}, false
	}
	execution, ok := attempt.CurrentExecution()
	if !ok {
		return ExecutionRef{}, false
	}
	return ExecutionRef{RunID: s.RunID, Task: task, Generation: attempt.Generation, AttemptID: attempt.ID, ExecutionID: execution.ID}, true
}

func (s *State) updateExecution(attempt Attempt, execution Execution) {
	index := slices.IndexFunc(attempt.Executions, func(value Execution) bool { return value.ID == execution.ID })
	attempt.Executions[index] = execution
	s.Attempts[attempt.ID] = attempt
}

// executionCurrent checks current qualification separately from native life.
// A retired writer may still report its terminal evidence and original usage.
func (s *State) executionCurrent(ref ExecutionRef) bool {
	attempt, ok := s.CurrentAttempt(ref.Task)
	if !ok || attempt.ID != ref.AttemptID || attempt.Generation != ref.Generation || attempt.Ended && !attempt.AwaitingResult {
		return false
	}
	execution, ok := attempt.CurrentExecution()
	return ok && execution.ID == ref.ExecutionID && execution.RetiredReason == ""
}

// RunnerStartPending permits a qualified start to be reconsidered before a
// supervisor claim or after the parent reported a deferred child creation.
func (s *State) RunnerStartPending(ref ExecutionRef) bool {
	_, execution, err := s.Execution(ref)
	return err == nil && execution.ClaimRevision != 0 && execution.Reference.Provider == "" &&
		(execution.Parent == "" && !execution.Stopped() || execution.startDeferred()) &&
		s.executionQualified(ref, execution) && !s.recoveryHeld(ref.Task)
}

// WithdrawRunnerStart retires an unsent runner start so ReserveExecution
// issues the same duty again. The caller holds the write window and has found
// no supervisor claim; supervisor admission takes the same window and refuses
// a retired execution. A start that is no longer pending stays unchanged.
func (e *Evaluation) WithdrawRunnerStart(ref ExecutionRef, reason string) error {
	revision, state := e.before.Revision, e.before.State
	if !state.RunnerStartPending(ref) {
		return nil
	}
	attempt, execution, err := state.Execution(ref)
	if err != nil {
		return err
	}
	execution.RetiredReason = reason
	state.updateExecution(attempt, execution)
	_, err = e.commit(state, revision)
	return err
}

// ReserveExecution signs a locator before a native create can occur. Selection
// and parent remain current until ClaimExecution; an existing reference never
// grants permission to Start.
func (e *Evaluation) ReserveExecution(actionID, parent string) (ExecutionRef, uint64, error) {
	revision, state := e.before.Revision, e.before.State
	observed, err := e.admitObservedFacts(state, revision+1)
	if err != nil {
		return ExecutionRef{}, revision, err
	}
	if err := state.errWriteBarrier("new execution reservation"); err != nil {
		return ExecutionRef{}, revision, err
	}
	worker, current := state.WorkerInput(actionID, e.cfg.Definition)
	if !current || state.ResetPending() || !state.parentReviewReady() {
		return ExecutionRef{}, revision, fmt.Errorf("execution requires a current unblocked worker obligation")
	}
	attempt, _ := state.CurrentAttempt(worker.Pending.Task)
	if execution, exists := attempt.CurrentExecution(); exists && execution.RetiredReason == "" {
		ref, _ := state.ExecutionRef(attempt.Task)
		if execution.ClaimRevision == 0 && execution.Parent != parent {
			execution.Parent = parent
			state.updateExecution(attempt, execution)
			observed = true
		}
		if observed {
			revision, err = e.commit(state, revision)
		}
		return ref, revision, err
	}
	if state.nativeCommandStillOwnsTask(attempt.Task) {
		return ExecutionRef{}, revision, fmt.Errorf("HOST_COMMAND_UNRESOLVED: the original controller command still owns this workspace")
	}
	if rejected, _ := e.guardTokenBudget(state, attempt, "", revision+1); rejected != nil {
		if _, err := e.commit(state, revision); err != nil {
			return ExecutionRef{}, revision, err
		}
		return ExecutionRef{}, revision + 1, rejected
	}
	ref := ExecutionRef{RunID: state.RunID, Task: attempt.Task, Generation: attempt.Generation, AttemptID: attempt.ID, ExecutionID: fmt.Sprintf("execution:%s:%d", attempt.ID, revision+1)}
	execution := Execution{ID: ref.ExecutionID, Parent: parent, Locator: strings.TrimPrefix(digestOfCanonical(ref), "sha256:")}
	if previous, exists := attempt.CurrentExecution(); exists {
		execution.SourceResult = previous.SourceResult
	}
	if prior, exists := state.Results[actionID]; exists {
		execution.SourceResult = prior.Digest
	}
	if worker.Validation != nil && worker.Validation.SourceResult != "" {
		execution.SourceResult = worker.Validation.SourceResult
	}
	attempt.Executions = append(attempt.Executions, execution)
	state.Attempts[attempt.ID] = attempt
	revision, err = e.commit(state, revision)
	return ref, revision, err
}

// ClaimExecution freezes the original selection and input. A verified
// deferred native delivery can be claimed again with that same identity.
func (e *Evaluation) ClaimExecution(operation ExecutionOperation) (bool, uint64, error) {
	revision, state := e.before.Revision, e.before.State
	observed, err := e.admitObservedFacts(state, revision+1)
	if err != nil {
		return false, revision, err
	}
	attempt, execution, err := state.Execution(operation.Ref)
	if err != nil {
		return false, revision, err
	}
	if !state.executionQualified(operation.Ref, execution) {
		return false, revision, fmt.Errorf("execution is not qualified to start")
	}
	retry := execution.startDeferred() && operation.StartDelivery == execution.StartDelivery
	if execution.ClaimRevision != 0 {
		if execution.RequestDigest != operation.RequestDigest {
			return false, revision, fmt.Errorf("execution was claimed with a different original request")
		}
		if !retry {
			if observed {
				revision, err = e.commit(state, revision)
			}
			return false, revision, err
		}
	}
	if state.recoveryHeld(attempt.Task) {
		return false, revision, fmt.Errorf("execution awaits its confirmed development plan")
	}
	deferredExecution := ""
	if retry {
		deferredExecution = execution.ID
	}
	if rejected, _ := e.guardTokenBudget(state, attempt, deferredExecution, revision+1); rejected != nil {
		if revision, err = e.commit(state, revision); err != nil {
			return false, revision, err
		}
		return false, revision, rejected
	}
	choice, _ := state.ActionExecutionChoice(attempt.ActionID)
	if operation.Kind != ExecutionStart || operation.SourceResult != execution.SourceResult || operation.Parent != execution.Parent || operation.Locator != execution.Locator || operation.Provider != choice.Provider || !operation.Choice.Equal(choice) || operation.Material.ActionID != attempt.ActionID || operation.Material.AttemptID != attempt.ID || operation.Material.Path == "" || operation.Material.Digest == "" || operation.Directory == "" || operation.Workspace == "" || !json.Valid(operation.Request) || operation.RequestDigest != definition.Digest(operation.Request) {
		return false, revision, fmt.Errorf("execution start differs from its signed locator, selection, or original input")
	}
	if attempt.Material != nil && *attempt.Material != operation.Material {
		return false, revision, fmt.Errorf("replacement execution must retain its attempt's original material")
	}
	if retry {
		if operation.Directory != execution.Directory || operation.Reference.Provider != "" || execution.Reference.Provider != "" {
			return false, revision, fmt.Errorf("deferred start differs from its original uncreated execution")
		}
		execution.Observed = nil
	} else {
		attempt.Material = &operation.Material
		frozen := choice.Clone()
		attempt.Choice = &frozen
		execution.ClaimRevision = revision + 1
		execution.RequestDigest, execution.Directory = operation.RequestDigest, operation.Directory
	}
	if operation.Parent != "" {
		execution.StartDelivery = revision + 1
	}
	state.updateExecution(attempt, execution)
	revision, err = e.commit(state, revision)
	return err == nil, revision, err
}

func (s *State) executionQualified(ref ExecutionRef, execution Execution) bool {
	return s.executionCurrent(ref) && !s.abortRequested() && !s.ResetPending() &&
		!s.requirementChangePending() && s.parentReviewReady() && execution.StopRequestID == ""
}

// DispatchCurrent rechecks a claim immediately before handing it to a native parent.
func (s *State) DispatchCurrent(op ExecutionOperation) bool {
	_, execution, err := s.Execution(op.Ref)
	if err != nil || execution.ClaimRevision == 0 || execution.Stopped() || execution.RequestDigest != op.RequestDigest {
		return false
	}
	if op.Kind == ExecutionStop {
		intent := s.PendingHostActions[op.ControlRequestID]
		receipt := s.HostActionReceipts[op.ControlRequestID]
		return intent.Terminate != nil && intent.Terminate.Execution == op.Ref && receipt.Status == HostActionStatusUnknown &&
			receipt.StopDelivery == op.StopDelivery && receipt.Source == ""
	}
	if !s.executionQualified(op.Ref, execution) || s.recoveryHeld(op.Ref.Task) || execution.StartDelivery != op.StartDelivery {
		return false
	}
	switch op.Kind {
	case ExecutionStart:
		return execution.Reference.Empty()
	case ExecutionObserve:
		return !op.Reference.Empty()
	case ExecutionSend:
		message := s.TaskMessages[op.MessageID]
		return message.Execution == op.Ref && !message.Read && awaitingMessageReceipt(message.Status, message.Source)
	}
	return false
}

func (s *State) stopDispatchable(intent HostActionIntent) bool {
	if receipt, recorded := s.HostActionReceipts[intent.ActionID]; recorded {
		return receipt.Status == HostActionStatusFailed && receipt.StopDelivery != 0
	}
	return len(s.HostActionFailures[intent.ActionID]) == 0
}

func stopReceipt(intent HostActionIntent, provider string, delivery uint64) HostActionReceipt {
	return HostActionReceipt{ActionID: intent.ActionID, Operation: intent.Operation, Provider: provider,
		Correlation: intent.Correlation, PayloadDigest: intent.PayloadDigest, StopDelivery: delivery}
}

// ClaimExecutionStop records the possible delivery before the operation leaves
// the state owner. Only evidence that this delivery was never sent reopens it.
func (e *Evaluation) ClaimExecutionStop(operation ExecutionOperation) (uint64, error) {
	revision, state := e.before.Revision, e.before.State
	intent, pending := state.PendingHostActions[operation.ControlRequestID]
	if !pending || intent.Terminate == nil || !state.stopDispatchable(intent) {
		return 0, nil
	}
	attempt, execution, err := state.Execution(intent.Terminate.Execution)
	if err != nil {
		return 0, err
	}
	if operation.Kind != ExecutionStop || operation.Ref != intent.Terminate.Execution ||
		attempt.Choice == nil || operation.Provider != attempt.Choice.Provider ||
		operation.Reason != intent.Terminate.Reason ||
		operation.RequestDigest != execution.RequestDigest || operation.Parent != execution.Parent ||
		operation.Locator != execution.Locator || operation.Directory != execution.Directory ||
		digestOfCanonical(operation.Reference) != digestOfCanonical(execution.Reference) {
		return 0, fmt.Errorf("native stop delivery differs from its original control request")
	}
	if execution.Stopped() {
		return 0, nil
	}
	if _, retry := state.HostActionReceipts[intent.ActionID]; retry && execution.Parent != "" && execution.Reference.Provider == "" {
		return 0, nil
	}
	receipt := stopReceipt(intent, attempt.Choice.Provider, revision+1)
	receipt.Status = HostActionStatusUnknown
	receipt.Digest = digestOfCanonical(receipt)
	state.HostActionReceipts[intent.ActionID] = receipt
	if _, err := e.commit(state, revision); err != nil {
		return 0, err
	}
	return receipt.StopDelivery, nil
}

// ExecutionStopSettled checks whether the original ending fulfilled this Stop
// delivery, independently of transport acceptance.
func (s *State) ExecutionStopSettled(operation ExecutionOperation, fact ExecutionObservation) bool {
	effect := s.ReconciledEffects[operation.ControlRequestID]
	receipt := s.HostActionReceipts[operation.ControlRequestID]
	if effect.Status != "FULFILLED" || effect.Intent == nil || effect.Intent.Terminate == nil || effect.Intent.Terminate.Execution != operation.Ref ||
		receipt.StopDelivery == 0 || receipt.StopDelivery != fact.StopDelivery || receipt.Provider != operation.Provider {
		return false
	}
	_, execution, err := s.Execution(operation.Ref)
	if err != nil || execution.RequestDigest != fact.RequestDigest || execution.Termination() == nil || effect.ObservationDigest != digestOfCanonical(execution.Observed) {
		return false
	}
	return fact.Reference.Provider == "" || fact.Reference.Provider == operation.Provider &&
		(execution.Reference.Provider == "" || digestOfCanonical(fact.Reference) == digestOfCanonical(execution.Reference))
}

func (e *Engine) admitExecutionObservation(event Event, state *State, revision uint64, at time.Time) (Acceptance, *State, bool, error) {
	fact := *event.Execution
	attempt, execution, err := state.Execution(fact.Ref)
	if err != nil {
		return Acceptance{}, nil, false, &RejectedError{Code: CodeStaleAttempt, Detail: err.Error()}
	}
	if execution.ClaimRevision == 0 || fact.RequestDigest != execution.RequestDigest {
		return Acceptance{}, nil, false, fmt.Errorf("native fact differs from the claimed execution request")
	}
	if (fact.Kind == ExecutionStartDeferred || fact.StartBlocked()) && (execution.Parent == "" || execution.StartDelivery != fact.StartDelivery || execution.Reference.Provider != "" || execution.Stopped()) {
		return Acceptance{}, nil, false, &RejectedError{Code: CodeEventNotCurrent, Detail: "refused start differs from its current native delivery"}
	}
	if fact.StartBlocked() && !state.executionCurrent(fact.Ref) {
		return Acceptance{}, nil, false, &RejectedError{Code: CodeEventNotCurrent, Detail: "blocked start is not current"}
	}
	if fact.Kind == ExecutionNotStarted && fact.StopDelivery != 0 {
		intent, exists := state.HostIntent(fact.ControlRequestID)
		if !exists || intent.Terminate == nil || intent.Terminate.Execution != fact.Ref ||
			state.HostActionReceipts[intent.ActionID].StopDelivery != fact.StopDelivery {
			return Acceptance{}, nil, false, fmt.Errorf("unstarted execution differs from its original stop delivery")
		}
	}
	if fact.InheritedReviewContext && (execution.Parent == "" || !e.cfg.Definition.RequiresIndependentReview(attempt.Task.Step)) {
		return Acceptance{}, nil, false, fmt.Errorf("inherited review context differs from the issued independent child review")
	}
	if fact.Reference.Provider != "" && (attempt.Choice == nil || fact.Reference.Provider != attempt.Choice.Provider) {
		return Acceptance{}, nil, false, &RejectedError{Code: CodeProviderMismatch, Detail: "native fact differs from the frozen execution provider"}
	}
	if execution.Reference.Provider != "" && fact.Reference.Provider != "" && digestOfCanonical(execution.Reference) != digestOfCanonical(fact.Reference) {
		return Acceptance{}, nil, false, &RejectedError{Code: CodeReceiptConflict, Detail: "native fact names a different execution handle"}
	}
	if execution.Termination() != nil && fact.Kind == ExecutionEnded && execution.Termination().Cause != fact.Cause {
		return Acceptance{}, nil, false, fmt.Errorf("native termination conflicts with the original terminal fact")
	}
	if execution.Reference.Provider == "" && fact.Reference.Provider != "" {
		execution.Reference = fact.Reference
	}
	if fact.InheritedReviewContext {
		execution.InheritedReviewContext = true
		if staged, ok := state.StagedResults[execution.ID]; ok {
			state.archiveObsoleteResult(staged)
			delete(state.StagedResults, execution.ID)
		}
	}
	if fact.Kind == ExecutionTurnFailed || fact.Kind == ExecutionTurnStarted {
		if state.currentTurnWriter(fact.Ref, attempt, execution) {
			if err := state.admitExecutionTurn(&attempt, &execution, fact); err != nil {
				return Acceptance{}, nil, false, err
			}
		}
	} else if fact.Kind == ExecutionMessageAccepted || fact.Kind == ExecutionOperationError && fact.Operation == ExecutionSend {
		receipt := TaskMessageDelivery{Execution: fact.Ref, DeliveryID: fact.DeliveryID, Source: fact.Source, Status: taskMessageUnknown, Reason: fact.Reason}
		if fact.Kind == ExecutionMessageAccepted {
			receipt.Status, receipt.Reason = taskMessageAccepted, ""
		}
		if _, err := state.recordTaskMessageDelivery(fact.MessageID, receipt); err != nil {
			return Acceptance{}, nil, false, err
		}
	} else if fact.Kind == ExecutionStopAccepted || fact.Kind == ExecutionOperationError && fact.Operation == ExecutionStop {
		intent, exists := state.HostIntent(fact.ControlRequestID)
		if !exists || intent.Terminate == nil || intent.Terminate.Execution != fact.Ref {
			return Acceptance{}, nil, false, fmt.Errorf("native stop differs from its original control request")
		}
		current := state.HostActionReceipts[intent.ActionID]
		if fact.StopDelivery != current.StopDelivery {
			return Acceptance{}, nil, false, fmt.Errorf("native stop fact differs from its outstanding delivery")
		}
		receipt := stopReceipt(intent, attempt.Choice.Provider, current.StopDelivery)
		receipt.Source, receipt.Digest = fact.Source, digestOfCanonical(fact)
		if fact.Kind == ExecutionOperationError {
			receipt.Status, receipt.Reason = HostActionStatusUnknown, fact.Reason
			if fact.StopNotSent {
				if current.Status != HostActionStatusUnknown || current.Source != "" {
					return Acceptance{}, nil, false, fmt.Errorf("undelivered stop does not match its outstanding delivery")
				}
				receipt.Status = HostActionStatusFailed
			}
			if !slices.ContainsFunc(state.HostActionFailures[intent.ActionID], func(existing HostActionReceipt) bool { return existing.Digest == receipt.Digest }) {
				state.HostActionFailures[intent.ActionID] = append(state.HostActionFailures[intent.ActionID], receipt)
			}
		} else {
			receipt.Status = HostActionStatusAccepted
		}
		if current.Status != HostActionStatusAccepted {
			state.HostActionReceipts[intent.ActionID] = receipt
		}
	} else if !execution.Stopped() {
		if fact.Kind.Unavailable() {
			if prior := execution.Observed; prior == nil || !prior.Kind.Unavailable() {
				outage := &ObservationOutage{Since: at.UTC()}
				if prior != nil {
					outage.LastConfirmed = prior.Kind
				}
				execution.ObservationOutage = outage
			}
		} else {
			execution.ObservationOutage = nil
		}
		switch fact.Kind {
		case ExecutionStartFailed, ExecutionStartUncertain, ExecutionUnobservable:
			if fact.StartBlocked() && (!state.turnAuthorized(attempt, execution) || state.ResetPending()) {
				break
			}
			if prior := execution.Observed; prior == nil || prior.Kind != fact.Kind || prior.Reason != fact.Reason {
				recovery := RecoveryRecord{
					ActionID: attempt.ActionID, Task: attempt.Task, AttemptID: attempt.ID,
					Action: RecoveryWait, Revision: revision, InterruptionReason: fact.Reason,
					Detail: fmt.Sprintf("native execution %s reported %s (event %s, source %s)", execution.ID, fact.Kind, fact.EventID, fact.Source),
				}
				if fact.StartBlocked() {
					recovery.Class, recovery.Action = fact.FailureClass, RouteFailure(fact.FailureClass).Action
				}
				state.recordExecutionRecovery(recovery, fact.Ref)
			}
		}
		durable := fact.WithUsageSource("", "")
		execution.Observed = &durable
	}

	state.updateExecution(attempt, execution)
	status := "ACCEPTED"
	if !state.executionCurrent(fact.Ref) {
		status = "HISTORICAL_EXECUTION"
	}
	return Acceptance{EventID: string(event.ID), Kind: string(event.Kind), Status: status, Revision: revision, ActionID: attempt.ActionID}, state, true, nil
}

func (event Event) executionReadEvent(state *State, revision uint64) (Event, error) {
	fact := event.Execution
	if event.executionReadRevision == 0 || fact == nil ||
		fact.Kind != ExecutionStarted && fact.Kind != ExecutionRunning && fact.Kind != ExecutionUnobservable {
		return event, nil
	}
	repeated := event
	repeated.ID = EventID("execution-read:" + definition.Digest([]byte(fmt.Sprintf("%s:%d", fact.EventID, event.executionReadRevision))))
	if _, admitted := state.Events[string(repeated.ID)]; admitted {
		return repeated, nil
	}
	if state.Phase == PhaseTerminal || !state.executionCurrent(fact.Ref) {
		return event, nil
	}
	_, execution, err := state.Execution(fact.Ref)
	if err != nil || execution.Stopped() || execution.Observed == nil {
		return event, nil
	}
	previous := execution.Observed
	switch previous.Kind {
	case ExecutionStarted, ExecutionRunning, ExecutionUnobservable, ExecutionStartUncertain:
	default:
		return event, nil
	}
	if fact.Kind == previous.Kind && fact.Reason == previous.Reason ||
		!fact.Kind.Unavailable() && !previous.Kind.Unavailable() {
		return event, nil
	}
	if original, recorded := state.Events[string(event.ID)]; recorded {
		if _, err := original.Replay(event); err != nil {
			return event, err
		}
		if event.executionReadRevision == revision {
			return repeated, nil
		}
		return event, nil
	}
	if event.executionReadRevision != revision {
		return event, &RejectedError{Code: CodeEventNotCurrent, Detail: "native observation availability changed during the original read"}
	}
	return event, nil
}

func (e *Engine) admitObservedFacts(state *State, revision uint64) (bool, error) {
	changed := false
	if e.observation == nil {
		return false, nil
	}
	before := digestOfCanonical(state.Cost)
	if err := e.recordExecutionCosts(state, revision); err != nil {
		return false, err
	}
	changed = before != digestOfCanonical(state.Cost)
	for _, fact := range e.observation.Executions {
		event, err := NewExecutionObservationEvent(fact)
		if err != nil {
			return changed, err
		}
		digest, err := event.Digest()
		if err != nil {
			return changed, err
		}
		if recorded, exists := state.Events[fact.EventID]; exists {
			if recorded.Digest != digest {
				return changed, &RejectedError{Code: CodeDuplicateEventMismatch, Detail: "native event identity carries different original facts"}
			}
			continue
		}
		acceptance, _, _, err := e.admitExecutionObservation(event, state, revision, e.observation.At)
		if err != nil {
			return changed, err
		}
		state.Events[fact.EventID] = EventRecord{Digest: digest, Acceptance: acceptance}
		changed = true
	}
	for _, event := range e.observation.Receipts {
		if record, recorded := state.Events[string(event.ID)]; recorded {
			if _, err := record.Replay(event); err != nil {
				return changed, err
			}
			continue
		}
		digest, err := event.Digest()
		if err != nil {
			return changed, err
		}
		acceptance, _, _, err := e.admitHostActionReceipt(event, digest, state, revision-1, revision)
		if err != nil {
			return changed, err
		}
		state.Events[string(event.ID)] = EventRecord{Digest: digest, Acceptance: acceptance}
		changed = true
	}
	return changed, nil
}

func (a Attempt) ExecutionStopped() bool {
	for _, execution := range a.Executions {
		if execution.ClaimRevision == 0 || execution.Stopped() {
			continue
		}
		return false
	}
	return true
}

func (s *State) retireStoppedExecution(ref ExecutionRef, reason string) error {
	attempt, execution, err := s.Execution(ref)
	if err != nil {
		return err
	}
	if execution.Termination() == nil {
		return fmt.Errorf("replacement requires the original native writer's termination")
	}
	if block := execution.frozenWrite(); block != nil {
		reason = block.Error()
	}
	execution.RetiredReason = reason
	if execution.RetiredReason == "" {
		execution.RetiredReason = "original native execution was externally interrupted"
	}
	s.updateExecution(attempt, execution)
	s.discardExecutionStagedResult(execution.ID)
	return nil
}

func (s *State) discardExecutionStagedResult(id string) {
	if result, staged := s.StagedResults[id]; staged {
		s.archiveObsoleteResult(result)
		delete(s.StagedResults, id)
	}
}

// ExecutionContinuation finds the original normally completed writer of the
// accepted progress that this independent execution was issued to continue.
func (s *State) ExecutionContinuation(ref ExecutionRef, cd *definition.CompiledDefinition) (Execution, WorkerResult, bool) {
	attempt, execution, err := s.Execution(ref)
	if err != nil || execution.Parent != "" || execution.SourceResult == "" || !s.executionCurrent(ref) {
		return Execution{}, WorkerResult{}, false
	}
	// A start withdrawn before it ran opened no session; the one before it continues.
	earlier := slices.DeleteFunc(slices.Clone(attempt.Executions[:len(attempt.Executions)-1]), Execution.Withdrawn)
	if len(earlier) == 0 {
		return Execution{}, WorkerResult{}, false
	}
	previous := earlier[len(earlier)-1]
	end := previous.Termination()
	if previous.Parent != "" || previous.RetiredReason == "" || end == nil || end.Cause != ExecutionCompleted {
		return Execution{}, WorkerResult{}, false
	}
	original := ref
	original.ExecutionID = previous.ID
	result := s.Results[attempt.ActionID]
	role := s.validationRole(ref.Task, cd)
	if role == definition.HandlerQAExecution || role == definition.HandlerQADesign {
		binding := s.DispatchBindings[attempt.ActionID]
		if attempt.Work == nil || *attempt.Work != binding || previous.StopRequestID != "" || end.FailureClass != "" ||
			attempt.Choice == nil || previous.Reference.Provider == "" || previous.Reference.Provider != attempt.Choice.Provider {
			return Execution{}, WorkerResult{}, false
		}
		result = s.latestValidationCheckpoint(attempt.ActionID, binding)
		if role == definition.HandlerQADesign && (result.Validation == nil || result.Validation.Manifest == nil) {
			return Execution{}, WorkerResult{}, false
		}
	} else if !s.developmentContinuation(attempt.ActionID, cd) {
		return Execution{}, WorkerResult{}, false
	}
	if result.Digest != execution.SourceResult || result.Execution != original || result.FailureClass != "" {
		return Execution{}, WorkerResult{}, false
	}
	return previous, result, true
}

func (s *State) latestValidationCheckpoint(action string, binding WorkBinding) WorkerResult {
	for _, result := range slices.Backward(s.RecoverableResults[action]) {
		if v := result.Validation; v != nil && v.Checkpoint && v.Binding == binding && result.FailureClass == "" {
			return result
		}
	}
	return WorkerResult{}
}

func (e *Engine) advanceExecutions(state *State, revision uint64, input Observation) error {
	for _, attempt := range state.ActiveAttempts() {
		execution, ok := attempt.CurrentExecution()
		termination := execution.Termination()
		if !ok || termination == nil || execution.RetiredReason != "" {
			continue
		}
		ref, _ := state.ExecutionRef(attempt.Task)
		if execution.StopRequestID != "" || state.requirementChangePending() || state.recoveryHeld(attempt.Task) || state.validationDispatchBlocked(attempt.ActionID) || state.abortRequested() || state.ResetPending() {
			continue
		}
		interrupted := execution.externallyInterrupted()
		canContinueFromResult := termination.Cause != ExecutionFailed || interrupted
		if result, accepted := state.Results[attempt.ActionID]; accepted && result.Execution == ref && canContinueFromResult {
			if state.developmentContinuation(attempt.ActionID, e.cfg.Definition) {
				execution.RetiredReason = "accepted development progress continues from its original result"
				state.updateExecution(attempt, execution)
			}
			continue
		}
		// One writer can submit commands, report defective invocations and
		// compare other cases in separate checkpoints before it ends.
		recovered, checkpoint := false, false
		var issues []QACommandIssue
		for _, result := range state.RecoverableResults[attempt.ActionID] {
			if result.Execution != ref || result.FailureClass == "" && !canContinueFromResult {
				continue
			}
			recovered = true
			if v := result.Validation; result.FailureClass == "" && v != nil && v.Checkpoint {
				checkpoint = true
				issues = append(issues, v.QACommandIssues...)
			}
		}
		if recovered {
			if len(issues) != 0 {
				state.waitForQACommandRepair(attempt, issues)
			} else if checkpoint {
				execution.RetiredReason = "accepted checkpoint continues the original obligation"
				state.updateExecution(attempt, execution)
			}
			continue
		}
		if _, staged := state.StagedResults[execution.ID]; staged {
			continue
		}
		if execution.InheritedReviewContext {
			result := WorkerResultPayload{Execution: ref, ActionID: attempt.ActionID, Provider: attempt.Choice.Provider,
				Outcome: OutcomeRuntimeError, FailureClass: definition.FailureUserActionRequired,
				PayloadDigest: digestOfCanonical(termination), SourceResult: execution.SourceResult,
				InterruptionReason: termination.Reason}
			if _, err := e.completeResult(state, workerResultRecord(&result), revision, input); err != nil {
				return err
			}
			state.routingReleasedCapacity = true
			continue
		}
		if interrupted || execution.frozenWrite() != nil {
			if err := state.retireStoppedExecution(ref, termination.Reason); err != nil {
				return err
			}
			continue
		}
		if termination.Cause == ExecutionCancelled {
			continue
		}
		result := WorkerResultPayload{Execution: ref, ActionID: attempt.ActionID, Provider: attempt.Choice.Provider, Outcome: OutcomeRuntimeError, FailureClass: termination.FailureClass, PayloadDigest: digestOfCanonical(termination), SourceResult: execution.SourceResult, InterruptionReason: termination.Reason}
		if termination.Cause == ExecutionCompleted {
			result.FailureClass = definition.FailureAgentRecoverable
			result.InvalidReason = "native execution ended without a valid complete semantic result"
			if termination.Reason != "" {
				result.InvalidReason += ": " + termination.Reason
			}
		} else if result.FailureClass == "" {
			result.FailureClass = definition.FailureUserActionRequired
		}
		if _, _, err := e.admitWorkerResultRecord(state, attempt.ActionID, &result, termination.EventID, "", revision, revision, input); err != nil {
			return err
		}
	}
	return nil
}

func resultExecutionKey(result WorkerResult) string {
	return result.Execution.ExecutionID
}

func (s *State) workerResultExecution(result *WorkerResultPayload) (Attempt, Execution, error) {
	if err := result.Execution.Validate(); err != nil {
		return Attempt{}, Execution{}, &RejectedError{Code: CodeStaleAttempt, Detail: err.Error()}
	}
	attempt, execution, err := s.Execution(result.Execution)
	if err != nil || attempt.ActionID != result.ActionID || execution.ClaimRevision == 0 {
		return Attempt{}, Execution{}, &RejectedError{Code: CodeStaleAttempt, Detail: "worker result differs from its issued execution"}
	}
	return attempt, execution, nil
}

func (s *State) stagedResult(action string) (WorkerResult, bool) {
	_, attempt, current := s.workerActionTarget(action)
	if current {
		if execution, exists := attempt.CurrentExecution(); exists {
			result, ok := s.StagedResults[execution.ID]
			return result, ok
		}
	}
	return WorkerResult{}, false
}

func (s *State) AttemptForAction(action string) (Attempt, bool) {
	for _, attempt := range s.Attempts {
		if attempt.ActionID == action {
			return attempt, true
		}
	}
	return Attempt{}, false
}

func (s *State) discardStagedResults(action string) {
	for key, result := range s.StagedResults {
		if result.ActionID == action {
			s.archiveObsoleteResult(result)
			delete(s.StagedResults, key)
		}
	}
}

// executionProgressResult distinguishes declared nonterminal business progress
// from a complete semantic result, which requires actual native termination.
func (s *State) executionProgressResult(result WorkerResultPayload) bool {
	if result.Outcome != OutcomePass || result.FailureClass != "" || result.InvalidReason != "" || result.Validation == nil || !result.Validation.Checkpoint && result.Validation.Status != "CONTINUE" {
		return false
	}
	_, execution, err := s.Execution(result.Execution)
	return err == nil && s.executionCurrent(result.Execution) && execution.Reference.Provider != "" && execution.StopRequestID == ""
}
