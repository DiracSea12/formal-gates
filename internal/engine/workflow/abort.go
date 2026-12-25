package workflow

import (
	"fmt"
	"strconv"
	"strings"

	"formal-gates/internal/engine/definition"
)

// AbortAuthority carries the accepted parent decision and its original event.
// CancelChild accepts it only before a local abort; revisions belong to each run.
type AbortAuthority struct {
	Decision      RecordedDecision   `json:"decision"`
	Event         EventRecord        `json:"event"`
	RequestDigest string             `json:"requestDigest,omitempty"`
	Requirement   *ConfirmedRevision `json:"requirement,omitempty"`
}

// AbortOption ends the run from any question that offers it.
func AbortOption() AskOption {
	return AskOption{ID: "abort", Label: definition.DutyName("abort")}
}

// AbortDecision derives the terminal authority from the accepted user decision.
func (s *State) AbortDecision() (RecordedDecision, bool) {
	if s.SliceChild != nil && s.SliceChild.ParentAbort != nil {
		return s.SliceChild.ParentAbort.Decision, true
	}
	var chosen RecordedDecision
	for _, d := range s.Decisions {
		ordinary := d.Choice == "abort" && (d.Control == ControlAbort || d.Control == ControlValidation || d.Control == ControlRecovery)
		continuation := d.Control == ControlContinueNode && d.Choice == "approve" && d.Continuation != nil && s.PendingAsks[d.RequestID].Continuation != nil && s.PendingAsks[d.RequestID].Continuation.To.Kind == "abort"
		if (ordinary || continuation) && (chosen.Revision == 0 || d.Revision < chosen.Revision) {
			chosen = d
		}
	}
	return chosen, chosen.Revision != 0
}

// AbortEvent returns the event owned by the selected terminal decision.
func (s *State) AbortEvent() (EventRecord, bool) {
	if s.SliceChild != nil && s.SliceChild.ParentAbort != nil {
		return s.SliceChild.ParentAbort.Event, true
	}
	d, ok := s.AbortDecision()
	if !ok {
		return EventRecord{}, false
	}
	record, found := s.Events[d.EventID]
	return record, found
}
func (s *State) abortRequested() bool { _, ok := s.AbortDecision(); return ok }

func (s *State) cleanupRetryRequest(r *ValidationRequest) bool {
	if r == nil || r.Kind != "RETRY" {
		return false
	}
	intent := s.PendingHostActions[r.Target]
	return intent.Adapter != nil && intent.Adapter.Operation == "op.cleanup" && len(s.HostActionFailures[intent.ActionID]) != 0
}

// advanceAbort stops business progression and reconciles signed external work.
// Termination records the typed agentHostIntent result in PendingHostActions.
func (e *Engine) advanceAbort(s *State, nextRevision uint64) (bool, error) {
	d, ok := s.AbortDecision()
	if !ok || s.Phase == PhaseTerminal {
		return false, nil
	}
	changed := false
	for id, ask := range s.PendingAsks {
		if !ask.Resolved {
			if ask.Control == ControlValidation && s.cleanupRetryRequest(ask.Validation) {
				continue
			}
			ask.Resolved = true
			s.PendingAsks[id] = ask
			changed = true
		}
	}
	changed = e.executeHeldFailureRoutes(s, nextRevision) || changed
	settled, err := e.executeHeldSettles(s, nextRevision)
	if err != nil {
		return changed, err
	}
	changed = settled || changed
	if made, err := e.advanceCandidateFailures(s, nextRevision); err != nil {
		return changed, err
	} else if made {
		return true, nil
	}
	stopped, err := e.stopControlledWorkers(s, d.RequestID, "run aborted by ", nextRevision, true)
	if err != nil {
		return changed, err
	}
	changed = stopped || changed
	waiting := len(s.PendingActions()) > 0 || len(s.PendingHostActions) > 0
	for _, attempt := range s.EndedAttempts() {
		waiting = waiting || attempt.AwaitingResult
	}
	if !waiting && !s.pendingControl(e.cfg.Definition) && s.ResourcesCleaned() {
		if err := s.TransitionPhase(PhaseTerminal); err != nil {
			return changed, err
		}
		changed = true
	}
	return changed, nil
}

func (s *State) abortPlan(plan *Plan, cd *definition.CompiledDefinition) {
	if !s.abortRequested() || s.Phase == PhaseTerminal {
		return
	}
	plan.Frontier = nil
	if plan.Next.Kind == KindAsk || plan.Next.Kind == KindOperator {
		return
	}
	plan.Next = NextResult{Kind: KindWait, Wait: &WaitPayload{Reason: WaitTasksInFlight}}
	if next, ok := s.executableHostActionNext(cd); ok {
		plan.Next = next
	}
}

func (e *Engine) agentHostIntent(s *State, operation HostActionOperation, workerActionID, identity, reason, correlation string, revision uint64) (HostActionIntent, error) {
	if operation != HostActionTerminateAgent {
		return HostActionIntent{}, fmt.Errorf("unsupported native execution control %s", operation)
	}
	attempt, known := s.AttemptForAction(workerActionID)
	execution, exists := attempt.CurrentExecution()
	if !known || !exists || execution.ID != identity {
		return HostActionIntent{}, &RejectedError{Code: CodeUnknownAction, Detail: "termination requires its exact issued execution"}
	}
	ref := ExecutionRef{RunID: s.RunID, Task: attempt.Task, Generation: attempt.Generation, AttemptID: attempt.ID, ExecutionID: execution.ID}
	payload := &AgentHostAction{Execution: ref, Reason: reason}
	return HostActionIntent{ActionID: ref.stopActionID(revision), Operation: HostActionTerminateAgent, Terminate: payload, PayloadDigest: digestOfCanonical(payload), Correlation: strings.TrimSpace(correlation), Revision: revision}, nil
}

func (ref ExecutionRef) stopActionID(revision uint64) string {
	return "stop:" + ref.ExecutionID + ":" + strconv.FormatUint(revision, 10)
}

// ObservesStop identifies the observation of this execution under its own stop intent.
func (op ExecutionOperation) ObservesStop() bool {
	index := strings.LastIndexByte(op.ControlRequestID, ':')
	revision, err := strconv.ParseUint(op.ControlRequestID[index+1:], 10, 64)
	return op.Kind == ExecutionObserve && err == nil && revision > op.StartDelivery && op.ControlRequestID == op.Ref.stopActionID(revision)
}
