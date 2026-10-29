package protocol

import (
	"fmt"
	"sort"
	"strings"
)

// TaskMessage is supplementary user text bound to an already issued action.
// It changes neither its confirmed scope nor task, attempt, result or budgets.
type TaskMessage struct {
	ID                string `json:"id"`
	ActionID          string `json:"actionId"`
	AttemptID         string `json:"attemptId"`
	Identity          string `json:"identity"`
	OriginalActionID  string `json:"originalActionId,omitempty"`
	OriginalAttemptID string `json:"originalAttemptId,omitempty"`
	Text              string `json:"text"`
	Status            string `json:"status"`
	Reason            string `json:"reason,omitempty"`
	Revision          uint64 `json:"revision"`
}

// Handoff moves unclaimed messages and records unresolved delivery after the
// original worker stops. Archived payloads retain their original owner.
func (s *State) handoffTaskMessages(action, replacement, attempt string) {
	for id, message := range s.TaskMessages {
		if message.ActionID != action {
			continue
		}
		if message.Status == "SENDING" {
			message.Status = "UNKNOWN"
			message.Reason = "original worker stopped before delivery acknowledgement; outcome unknown"
			s.TaskMessages[id] = message
			continue
		}
		if message.Status != "PENDING" {
			continue
		}
		if message.OriginalActionID == "" {
			message.OriginalActionID, message.OriginalAttemptID = message.ActionID, message.AttemptID
		}
		message.ActionID, message.AttemptID, message.Identity = replacement, attempt, ""
		s.TaskMessages[id] = message
	}
}

// TaskMessageOrigin resolves archived text through accepted handoff decisions.
func (s *State) TaskMessageOrigin(message TaskMessage) (string, string, error) {
	if message.OriginalActionID == "" && message.OriginalAttemptID == "" {
		return message.ActionID, message.AttemptID, nil
	}
	if message.OriginalActionID == "" || message.OriginalAttemptID == "" {
		return "", "", fmt.Errorf("MESSAGE_BINDING: incomplete original handoff source")
	}
	origin, known := s.SpawnReceipts[message.OriginalActionID]
	if !known || !inflightWitnessReceipt(origin.Status) || origin.agentIdentity() == "" {
		return "", "", fmt.Errorf("MESSAGE_BINDING: original handoff recipient is unavailable")
	}
	current := message.OriginalActionID
	for step := 0; step <= len(s.ObsoleteActions); step++ {
		if current == message.ActionID {
			return message.OriginalActionID, message.OriginalAttemptID, nil
		}
		retired, ok := s.ObsoleteActions[current]
		if !ok || retired.ReplacedBy == "" || step == 0 && retired.AttemptID != message.OriginalAttemptID {
			break
		}
		authorized := false
		for _, record := range s.RecoveryRecords {
			if record.Handoff && record.ActionID == current && record.AttemptID == retired.AttemptID {
				decision, found := s.Decisions[record.RequestID]
				if found && decision.Choice == "fresh" {
					authorized = true
					break
				}
			}
		}
		if !authorized {
			break
		}
		current = retired.ReplacedBy
	}
	return "", "", fmt.Errorf("MESSAGE_BINDING: original text is not connected by accepted handoffs")
}

// HandoffMessageContext authorizes read-only context from an earlier recipient.
// Its delivery outcome and identity remain owned by that recipient.
func (s *State) HandoffMessageContext(message TaskMessage, action, attempt string) error {
	if message.Status != "ACCEPTED" && message.Status != "UNKNOWN" && message.Status != "FAILED" || message.ActionID == action || message.Identity == "" {
		return fmt.Errorf("MESSAGE_BINDING: an earlier delivery outcome is required")
	}
	if pending, ok := s.PendingActions[action]; !ok || pending.AttemptID != attempt {
		return fmt.Errorf("MESSAGE_BINDING: current handoff attempt is required")
	}
	retired, ok := s.ObsoleteActions[message.ActionID]
	if !ok || retired.AttemptID != message.AttemptID {
		return fmt.Errorf("MESSAGE_BINDING: earlier delivery attempt is unavailable")
	}
	spawn, ok := s.SpawnReceipts[message.ActionID]
	if !ok || !inflightWitnessReceipt(spawn.Status) || spawn.agentIdentity() != message.Identity {
		return fmt.Errorf("MESSAGE_BINDING: earlier delivery recipient differs")
	}
	if _, _, err := s.TaskMessageOrigin(message); err != nil {
		return err
	}
	candidate := message
	candidate.OriginalActionID, candidate.OriginalAttemptID = message.ActionID, message.AttemptID
	candidate.ActionID, candidate.AttemptID = action, attempt
	_, _, err := s.TaskMessageOrigin(candidate)
	return err
}

func (e *Engine) QueueTaskMessage(action, text string, revision uint64, fingerprint Observation) (TaskMessage, error) {
	e = e.observing(fingerprint)
	current, state, err := e.load()
	if err != nil {
		return TaskMessage{}, err
	}
	if state == nil || current != revision {
		return TaskMessage{}, fmt.Errorf("MESSAGE_BINDING: current run revision required")
	}
	pending, active := state.PendingActions[action]
	spawn, started := state.SpawnReceipts[action]
	if _, issued := state.WorkerInput(action, e.cfg.Definition); !issued || !active || !started || !inflightWitnessReceipt(spawn.Status) || spawn.agentIdentity() == "" || strings.TrimSpace(text) == "" || state.abortRequested() {
		return TaskMessage{}, fmt.Errorf("MESSAGE_BINDING: supplementary text requires a started unfinished action")
	}
	message := TaskMessage{ID: digestOfCanonical(struct {
		Run, Action, Text string
		Revision          uint64
	}{state.RunID, action, text, current}), ActionID: action, AttemptID: pending.AttemptID, Identity: spawn.agentIdentity(), Text: text, Status: "PENDING", Revision: current + 1}
	if state.TaskMessages == nil {
		state.TaskMessages = map[string]TaskMessage{}
	}
	state.TaskMessages[message.ID] = message
	_, err = e.commit(state, current, fingerprint)
	return message, err
}

// WithdrawTaskMessages preserves the original text while preventing delivery
// of messages the user explicitly withdrew before they were claimed.
func (e *Engine) WithdrawTaskMessages(action, attempt string, ids []string, reason string, revision uint64, fingerprint Observation) error {
	e = e.observing(fingerprint)
	current, state, err := e.load()
	if err != nil {
		return err
	}
	if state == nil || current != revision || strings.TrimSpace(reason) == "" || len(ids) == 0 {
		return fmt.Errorf("MESSAGE_BINDING: current revision, original messages and user reason required")
	}
	if pending, ok := state.PendingActions[action]; !ok || pending.AttemptID != attempt {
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
		if message.Status == "WITHDRAWN" && message.Reason == reason {
			continue
		}
		if message.Status != "PENDING" {
			return fmt.Errorf("MESSAGE_STATE: only unclaimed messages can be withdrawn")
		}
		changed = true
	}
	if !changed {
		return nil
	}
	for _, id := range ids {
		message := state.TaskMessages[id]
		if message.Status == "PENDING" {
			message.Status, message.Reason = "WITHDRAWN", reason
			state.TaskMessages[id] = message
		}
	}
	_, err = e.commit(state, current, fingerprint)
	return err
}

func (e *Engine) ClaimTaskMessage(action, attempt, identity string, fingerprint Observation, begin bool, selected ...string) (*TaskMessage, error) {
	e = e.observing(fingerprint)
	revision, state, err := e.load()
	if err != nil {
		return nil, err
	}
	if state == nil {
		return nil, fmt.Errorf("MESSAGE_BINDING: run unavailable")
	}
	needed := false
	for _, message := range state.TaskMessages {
		if message.ActionID == action && message.AttemptID == attempt && (message.Status == "PENDING" || message.Status == "SENDING") {
			needed = true
			break
		}
	}
	if !needed {
		return nil, nil
	}
	spawn, known := state.SpawnReceipts[action]
	if !known || spawn.agentIdentity() != identity {
		return nil, fmt.Errorf("MESSAGE_BINDING: original native identity required")
	}
	abandoned := false
	if begin {
		for id, message := range state.TaskMessages {
			if message.ActionID == action && message.AttemptID == attempt && message.Identity == identity && message.Status == "SENDING" {
				message.Status = "FAILED"
				message.Reason = "prior delivery has no acknowledgement; delivery outcome unknown; not automatically resent"
				state.TaskMessages[id] = message
				abandoned = true
			}
		}
	}
	messages := []TaskMessage{}
	for _, message := range state.TaskMessages {
		if message.ActionID == action && message.AttemptID == attempt && (message.Identity == identity || message.Identity == "" && message.OriginalActionID != "" && message.OriginalAttemptID != "") && message.Status == "PENDING" {
			if len(selected) != 0 && message.ID != selected[0] {
				continue
			}
			if _, _, err := state.TaskMessageOrigin(message); err != nil {
				return nil, err
			}
			messages = append(messages, message)
		}
	}
	sort.Slice(messages, func(i, j int) bool { return messages[i].Revision < messages[j].Revision })
	if len(messages) == 0 {
		if abandoned {
			_, err = e.commit(state, revision, fingerprint)
			return nil, err
		}
		return nil, nil
	}
	message := messages[0]
	if message.Identity == "" {
		message.Identity = identity
	}
	message.Status = "SENDING"
	state.TaskMessages[message.ID] = message
	if _, err := e.commit(state, revision, fingerprint); err != nil {
		return nil, err
	}
	return &message, nil
}
func (e *Engine) RecordTaskMessage(message TaskMessage, fingerprint Observation) error {
	e = e.observing(fingerprint)
	revision, state, err := e.load()
	if err != nil {
		return err
	}
	if state == nil {
		return fmt.Errorf("MESSAGE_BINDING: run unavailable")
	}
	original, found := state.TaskMessages[message.ID]
	if !found || message.ActionID != original.ActionID || message.AttemptID != original.AttemptID || message.Identity != original.Identity || message.OriginalActionID != original.OriginalActionID || message.OriginalAttemptID != original.OriginalAttemptID || message.Text != original.Text || message.Revision != original.Revision {
		return fmt.Errorf("MESSAGE_BINDING: receipt differs from original supplementary text")
	}
	if original.Status == message.Status && original.Reason == message.Reason {
		return nil
	}
	// A later invocation failure cannot revoke observed delivery.
	if original.Status == "ACCEPTED" && message.Status == "FAILED" {
		return nil
	}
	if original.Status != "SENDING" && original.Status != "UNKNOWN" || message.Status != "ACCEPTED" && message.Status != "FAILED" || message.Status == "FAILED" && strings.TrimSpace(message.Reason) == "" {
		return fmt.Errorf("MESSAGE_STATE: receipt requires an actual pending delivery outcome")
	}
	state.TaskMessages[message.ID] = message
	_, err = e.commit(state, revision, fingerprint)
	return err
}

// A closed action cannot consume queued supplementary text. In-flight delivery
// remains owned by its native acknowledgement or interrupted-delivery handling.
func (s *State) retireTaskMessages() {
	for id, message := range s.TaskMessages {
		if message.Status != "PENDING" {
			continue
		}
		if _, active := s.PendingActions[message.ActionID]; !active {
			message.Status = "FAILED"
			message.Reason = "target action finished before delivery acknowledgement; not automatically resent"
			s.TaskMessages[id] = message
		}
	}
}
