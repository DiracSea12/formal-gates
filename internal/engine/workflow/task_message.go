package workflow

import (
	"fmt"
	"sort"
	"strings"
)

// TaskMessage is supplementary user text bound to an already issued action.
// It changes neither its confirmed scope nor task, attempt, result or budgets.
type TaskMessage struct {
	ID                string                `json:"id"`
	ActionID          string                `json:"actionId"`
	AttemptID         string                `json:"attemptId"`
	Execution         ExecutionRef          `json:"execution"`
	DeliveryID        string                `json:"deliveryId,omitempty"`
	Source            string                `json:"source,omitempty"`
	Read              bool                  `json:"read"`
	Deliveries        []TaskMessageDelivery `json:"deliveries,omitempty"`
	OriginalActionID  string                `json:"originalActionId,omitempty"`
	OriginalAttemptID string                `json:"originalAttemptId,omitempty"`
	Text              string                `json:"text"`
	Status            string                `json:"status"`
	Reason            string                `json:"reason,omitempty"`
	Revision          uint64                `json:"revision"`
}

// TaskMessageDelivery preserves each recipient's actual delivery and read fact.
// Message text stays in its single TaskMessage owner across physical replacement.
type TaskMessageDelivery struct {
	Execution  ExecutionRef `json:"execution"`
	DeliveryID string       `json:"deliveryId,omitempty"`
	Source     string       `json:"source,omitempty"`
	Status     string       `json:"status"`
	Reason     string       `json:"reason,omitempty"`
	Read       bool         `json:"read"`
}

// Delivery resolves the originally claimed recipient, including retired writers.
func (message TaskMessage) Delivery(ref ExecutionRef) (TaskMessageDelivery, bool) {
	if message.Execution == ref {
		return TaskMessageDelivery{Execution: ref, DeliveryID: message.DeliveryID, Source: message.Source, Status: message.Status, Reason: message.Reason, Read: message.Read}, true
	}
	for _, delivery := range message.Deliveries {
		if delivery.Execution == ref {
			return delivery, true
		}
	}
	return TaskMessageDelivery{}, false
}

func awaitingMessageReceipt(status, source string) bool {
	return source == "" && (status == taskMessageSending || status == taskMessageUnknown)
}

// UnconfirmedRecipients includes prior deliveries after a writer handoff.
func (message TaskMessage) UnconfirmedRecipients() []ExecutionRef {
	var refs []ExecutionRef
	for _, prior := range message.Deliveries {
		if awaitingMessageReceipt(prior.Status, prior.Source) {
			refs = append(refs, prior.Execution)
		}
	}
	if awaitingMessageReceipt(message.Status, message.Source) {
		refs = append(refs, message.Execution)
	}
	return refs
}

func (s *State) recordTaskMessageDelivery(id string, receipt TaskMessageDelivery) (bool, error) {
	message, found := s.TaskMessages[id]
	original, known := message.Delivery(receipt.Execution)
	if !found || !known {
		return false, fmt.Errorf("MESSAGE_BINDING: receipt requires its original recipient")
	}
	receipt.Read = original.Read
	if original == receipt || original.Status == taskMessageAccepted && receipt.Status != taskMessageAccepted {
		return false, nil
	}
	unprovedFailure := original.Status == taskMessageFailed && original.Source == "" && original.DeliveryID == ""
	receivedReply := receipt.Source != "" && receipt.DeliveryID != "" && (receipt.Status == taskMessageAccepted || receipt.Status == taskMessageFailed)
	pending := original.Status == taskMessageSending || original.Status == taskMessageUnknown || original.Status == taskMessageAccepted || unprovedFailure && receivedReply
	if !pending || receipt.Status != taskMessageAccepted && receipt.Status != taskMessageFailed && receipt.Status != taskMessageUnknown || receipt.Status != taskMessageAccepted && strings.TrimSpace(receipt.Reason) == "" || receipt.Status == taskMessageAccepted && strings.TrimSpace(receipt.Source) == "" {
		return false, fmt.Errorf("MESSAGE_STATE: receipt requires an actual pending delivery outcome")
	}
	if original.DeliveryID != "" && receipt.DeliveryID != original.DeliveryID {
		return false, fmt.Errorf("MESSAGE_BINDING: delivery identity conflicts with its original receipt")
	}
	if message.Execution == receipt.Execution {
		message.DeliveryID, message.Source, message.Status, message.Reason = receipt.DeliveryID, receipt.Source, receipt.Status, receipt.Reason
	} else {
		for index := range message.Deliveries {
			if message.Deliveries[index].Execution == receipt.Execution {
				message.Deliveries[index] = receipt
				break
			}
		}
	}
	s.TaskMessages[id] = message
	return true, nil
}

func (s *State) handoffTaskMessages(action, replacement, attempt string) {
	for id, message := range s.TaskMessages {
		if message.ActionID != action || message.Read || message.Status == taskMessageWithdrawn {
			continue
		}
		if message.OriginalActionID == "" {
			message.OriginalActionID, message.OriginalAttemptID = message.ActionID, message.AttemptID
		}
		message.ActionID, message.AttemptID = replacement, attempt
		s.TaskMessages[id] = message
	}
}

// TaskMessageOrigin resolves original text through explicit accepted handoffs.
func (s *State) TaskMessageOrigin(message TaskMessage) (string, string, error) {
	if message.OriginalActionID == "" && message.OriginalAttemptID == "" {
		return message.ActionID, message.AttemptID, nil
	}
	origin, known := s.AttemptForAction(message.OriginalActionID)
	if !known || origin.ID != message.OriginalAttemptID {
		return "", "", fmt.Errorf("MESSAGE_BINDING: original handoff recipient is unavailable")
	}
	current := message.OriginalActionID
	for step := 0; step <= len(s.ObsoleteActions); step++ {
		if current == message.ActionID {
			return message.OriginalActionID, message.OriginalAttemptID, nil
		}
		retired, ok := s.ObsoleteActions[current]
		if !ok || retired.ReplacedBy == "" {
			break
		}
		authorized := false
		for request, ask := range s.PendingAsks {
			if ask.Handoff != nil && ask.Execution != nil && ask.Execution.AttemptID == retired.AttemptID && s.Decisions[request].Choice == "fresh" {
				authorized = true
				break
			}
		}
		if !authorized {
			break
		}
		current = retired.ReplacedBy
	}
	return "", "", fmt.Errorf("MESSAGE_BINDING: original text is not connected by accepted handoffs")
}

// HandoffMessageContext qualifies original text for the exact current recipient.
// It preserves an earlier delivery outcome without treating Send as a read.
func (s *State) HandoffMessageContext(message TaskMessage, ref ExecutionRef) error {
	attempt, _, err := s.Execution(ref)
	if err != nil || !s.executionCurrent(ref) {
		return fmt.Errorf("MESSAGE_BINDING: current execution required")
	}
	if message.ActionID == attempt.ActionID && message.AttemptID == attempt.ID {
		if _, _, err := s.TaskMessageOrigin(message); err != nil {
			return err
		}
		return nil
	}
	candidate := message
	candidate.OriginalActionID, candidate.OriginalAttemptID = message.ActionID, message.AttemptID
	candidate.ActionID, candidate.AttemptID = attempt.ActionID, attempt.ID
	_, _, err = s.TaskMessageOrigin(candidate)
	return err
}

func (e *Evaluation) QueueTaskMessage(action, text string, revision uint64) (TaskMessage, error) {
	current, state := e.before.Revision, e.before.State
	if current != revision {
		return TaskMessage{}, fmt.Errorf("MESSAGE_BINDING: current run revision required")
	}
	pending, active := state.PendingActions()[action]
	ref, started := state.ExecutionRef(pending.Task)
	_, execution, sourceErr := state.Execution(ref)
	if _, issued := state.WorkerInput(action, e.cfg.Definition); !issued || !active || !started || sourceErr != nil || execution.Reference.Provider == "" || execution.Termination() != nil || strings.TrimSpace(text) == "" || state.abortRequested() {
		return TaskMessage{}, fmt.Errorf("MESSAGE_BINDING: supplementary text requires a started unfinished action")
	}
	message := TaskMessage{ID: digestOfCanonical(struct {
		Run, Action, Text string
		Revision          uint64
	}{state.RunID, action, text, current}), ActionID: action, AttemptID: pending.AttemptID, Execution: ref, Text: text, Status: taskMessagePending, Revision: current + 1}
	if state.TaskMessages == nil {
		state.TaskMessages = map[string]TaskMessage{}
	}
	state.TaskMessages[message.ID] = message
	_, err := e.commit(state, current)
	return message, err
}

// WithdrawTaskMessages preserves the original text while preventing delivery
// of messages the user explicitly withdrew before they were claimed.
func (e *Evaluation) WithdrawTaskMessages(action, attempt string, ids []string, reason string, revision uint64) error {
	current, state := e.before.Revision, e.before.State
	if current != revision || strings.TrimSpace(reason) == "" || len(ids) == 0 {
		return fmt.Errorf("MESSAGE_BINDING: current revision, original messages and user reason required")
	}
	if pending, ok := state.PendingActions()[action]; !ok || pending.AttemptID != attempt {
		return fmt.Errorf("MESSAGE_BINDING: current worker attempt required")
	}
	seen := map[string]bool{}
	changed := false
	for _, id := range ids {
		message, ok := state.TaskMessages[id]
		if !ok || seen[id] || message.ActionID != action || message.AttemptID != attempt {
			return fmt.Errorf("MESSAGE_BINDING: select distinct original messages for this worker")
		}
		seen[id] = true
		if message.Status == taskMessageWithdrawn && message.Reason == reason {
			continue
		}
		if message.Status != taskMessagePending {
			return fmt.Errorf("MESSAGE_STATE: only unclaimed messages can be withdrawn")
		}
		changed = true
	}
	if !changed {
		return nil
	}
	for _, id := range ids {
		message := state.TaskMessages[id]
		if message.Status == taskMessagePending {
			message.Status, message.Reason = taskMessageWithdrawn, reason
			state.TaskMessages[id] = message
		}
	}
	_, err := e.commit(state, current)
	return err
}

// PrepareTaskMessageClaim selects a pending delivery before the application
// asks a native receiver to take responsibility.
func (e *Evaluation) PrepareTaskMessageClaim(ref ExecutionRef, begin bool, selected string) (*TaskMessage, error) {
	revision, state := e.before.Revision, e.before.State
	if _, err := state.WorkerExecutionIdentity(ref, e.cfg.Definition); err != nil {
		if selected == "" && state.awaitingTermination(ref) {
			return nil, nil
		}
		return nil, err
	}
	messages := []TaskMessage{}
	changed := false
	for id, message := range state.TaskMessages {
		if state.HandoffMessageContext(message, ref) != nil || message.Read || message.Status == taskMessageWithdrawn {
			continue
		}
		if message.Execution != ref {
			_, previous, err := state.Execution(message.Execution)
			if err != nil || previous.RetiredReason == "" {
				continue
			}
			message.Deliveries = append(message.Deliveries, TaskMessageDelivery{Execution: message.Execution, DeliveryID: message.DeliveryID, Source: message.Source, Status: message.Status, Reason: message.Reason, Read: message.Read})
			message.Execution, message.Status, message.DeliveryID, message.Source, message.Reason = ref, taskMessagePending, "", "", ""
			state.TaskMessages[id] = message
			changed = true
		}
		if begin && message.Status == taskMessageSending {
			message.Status, message.Reason = taskMessageUnknown, "delivery acknowledgement unavailable; not automatically resent to the same execution"
			state.TaskMessages[id] = message
			changed = true
		}
		if message.Status == taskMessagePending && (selected == "" || message.ID == selected) {
			messages = append(messages, message)
		}
	}
	sort.Slice(messages, func(i, j int) bool {
		if messages[i].Revision == messages[j].Revision {
			return messages[i].ID < messages[j].ID
		}
		return messages[i].Revision < messages[j].Revision
	})
	if len(messages) == 0 {
		if changed {
			_, err := e.commit(state, revision)
			return nil, err
		}
		return nil, nil
	}
	e.messageClaim = messages[0].ID
	return &messages[0], nil
}

// awaitingTermination reports a native turn that keeps running without current
// business input: its stop was requested and has yet to arrive, or its accepted
// checkpoint is closing it. A later execution owns any messages still pending.
func (s *State) awaitingTermination(ref ExecutionRef) bool {
	attempt, execution, err := s.Execution(ref)
	if err == nil && execution.StopRequestID != "" && !execution.Stopped() {
		return true
	}
	if err != nil || attempt.Work == nil || execution.ClaimRevision == 0 || execution.Reference.Provider == "" ||
		!s.currentTurnWriter(ref, attempt, execution) || s.ResetPending() || !s.parentReviewReady() {
		return false
	}
	return s.latestValidationCheckpoint(attempt.ActionID, *attempt.Work).Execution == ref
}

// AdmitTaskMessageClaim marks the selected message after the receiver accepts.
func (e *Evaluation) AdmitTaskMessageClaim(id string) (*TaskMessage, error) {
	if id == "" || id != e.messageClaim {
		return nil, fmt.Errorf("MESSAGE_BINDING: current prepared message required")
	}
	state := e.before.State
	message := state.TaskMessages[id]
	message.Status = taskMessageSending
	state.TaskMessages[message.ID] = message
	if _, err := e.commit(state, e.before.Revision); err != nil {
		return nil, err
	}
	return &message, nil
}

// ConfirmTaskMessageRead accepts the worker's explicit read acknowledgement.
func (e *Evaluation) ConfirmTaskMessageRead(ref ExecutionRef, id string) error {
	revision, state := e.before.Revision, e.before.State
	if _, err := state.WorkerExecutionIdentity(ref, e.cfg.Definition); err != nil {
		return err
	}
	message, ok := state.TaskMessages[id]
	if !ok || message.Execution != ref || message.Status == taskMessageWithdrawn {
		return fmt.Errorf("MESSAGE_BINDING: original recipient and message required")
	}
	if message.Read {
		return nil
	}
	message.Read = true
	state.TaskMessages[id] = message
	_, err := e.commit(state, revision)
	return err
}

func (e *Evaluation) RecordTaskMessage(message TaskMessage) error {
	revision, state := e.before.Revision, e.before.State
	original, found := state.TaskMessages[message.ID]
	attempt, _, executionErr := state.Execution(message.Execution)
	if !found || executionErr != nil || message.ActionID != attempt.ActionID || message.AttemptID != attempt.ID || message.Text != original.Text || message.Revision != original.Revision {
		return fmt.Errorf("MESSAGE_BINDING: receipt differs from original supplementary text")
	}
	changed, err := state.recordTaskMessageDelivery(message.ID, TaskMessageDelivery{Execution: message.Execution, DeliveryID: message.DeliveryID, Source: message.Source, Status: message.Status, Reason: message.Reason})
	if err != nil || !changed {
		return err
	}
	_, err = e.commit(state, revision)
	return err
}

// A closed action cannot consume queued supplementary text. In-flight delivery
// remains owned by its native acknowledgement or interrupted-delivery handling.
func (s *State) retireTaskMessages() {
	for id, message := range s.TaskMessages {
		if message.Status != taskMessagePending {
			continue
		}
		if _, active := s.PendingActions()[message.ActionID]; !active {
			message.Status = taskMessageFailed
			message.Reason = "target action finished before delivery acknowledgement; not automatically resent"
			s.TaskMessages[id] = message
		}
	}
}

const (
	taskMessageSending   = "SENDING"
	taskMessageAccepted  = "ACCEPTED"
	taskMessageUnknown   = "UNKNOWN"
	taskMessageFailed    = "FAILED"
	taskMessageWithdrawn = "WITHDRAWN"
	taskMessagePending   = "PENDING"
)
