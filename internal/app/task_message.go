package app

import (
	"encoding/json"
	"errors"
	"fmt"
	"sort"
	"strings"

	"formal-gates/internal/app/runstate"
	"formal-gates/internal/engine/definition"
	"formal-gates/internal/engine/workflow"
	"formal-gates/internal/host"
)

func (f *Application) recoverMessageDeliveries(state *workflow.State, message workflow.TaskMessage) error {
	read := f.dependencies.VerifyExecutionObservation
	for _, ref := range message.UnconfirmedRecipients() {
		if read == nil {
			break
		}
		attempt, execution, err := state.Execution(ref)
		if err != nil {
			return err
		}
		if execution.Parent == "" {
			continue
		}
		op := f.issuedOperation(ref, execution, *attempt.Choice, *attempt.Material)
		op.Kind, op.MessageID, op.Message = workflow.ExecutionSend, message.ID, message.Text
		fact, err := read(op, workflow.ExecutionObservation{}, host.Call{})
		if err != nil {
			return err
		}
		if fact.Kind == "" {
			continue
		}
		if err := f.acceptDelivery(op, fact); err != nil {
			return err
		}
		if ref == message.Execution {
			return nil
		}
	}
	// A prior recipient's acknowledgement cannot clear the current delivery failure.
	if !message.Read && message.Reason != "" {
		return errors.New(message.Reason)
	}
	return nil
}

func (f *Application) QueueWorkerMessage(worker int, text string) (workflow.TaskMessage, error) {
	release, err := f.acquireWriteWindow()
	if err != nil {
		return workflow.TaskMessage{}, err
	}
	defer release()
	snap, action, err := f.currentWorker(worker)
	if err != nil {
		return workflow.TaskMessage{}, err
	}
	return f.engine.QueueTaskMessage(action, text, snap.Revision, runstate.Observation{})
}

// WithdrawWorkerMessages selects the same stable message positions shown by
// the run view and retains their original text in the workflow state.
func (f *Application) WithdrawWorkerMessages(worker int, positions []int, reason string) error {
	release, err := f.acquireWriteWindow()
	if err != nil {
		return err
	}
	defer release()
	snap, action, err := f.currentWorker(worker)
	if err != nil {
		return err
	}
	var messages []workflow.TaskMessage
	for _, message := range snap.State.TaskMessages {
		messages = append(messages, message)
	}
	sort.Slice(messages, func(i, j int) bool { return messages[i].Revision < messages[j].Revision })
	ids := make([]string, 0, len(positions))
	for _, position := range positions {
		if position < 1 || position > len(messages) {
			return fmt.Errorf("select an original displayed message position")
		}
		ids = append(ids, messages[position-1].ID)
	}
	return f.engine.WithdrawTaskMessages(action, snap.State.PendingActions()[action].AttemptID, ids, reason, snap.Revision, runstate.Observation{})
}

func (dependencies Dependencies) PendingNativeMessage(directory, identity string, begin bool) (*workflow.TaskMessage, error) {
	f, invocation, release, err := dependencies.runningMessageOwner(directory, identity, false)
	if err != nil {
		return nil, err
	}
	defer release()
	return f.engine.ClaimTaskMessage(invocation.binding.Execution, runstate.Observation{}, begin, "", nil)
}
func (dependencies Dependencies) RecordNativeMessage(directory, id string, receipt workflow.TaskMessageDelivery) error {
	f, invocation, release, err := dependencies.lockWorkerInvocation(directory)
	if err != nil {
		return err
	}
	defer release()
	if receipt.Execution != invocation.binding.Execution {
		return fmt.Errorf("MESSAGE_BINDING: receipt differs from the original execution")
	}
	ref := invocation.binding.WorkerMaterial
	message, ok := invocation.state.TaskMessages[id]
	if !ok {
		return fmt.Errorf("MESSAGE_BINDING: original supplementary message %s is missing", id)
	}
	message.ActionID, message.AttemptID, message.Execution = ref.ActionID, ref.AttemptID, receipt.Execution
	message.DeliveryID, message.Source, message.Status, message.Reason = receipt.DeliveryID, receipt.Source, receipt.Status, receipt.Reason
	return f.engine.RecordTaskMessage(message, runstate.Observation{})
}

// NativeTaskMessages exposes current delivery and retained handoff context.
// Selecting a current entry claims its original recipient before content is presented.
func (dependencies Dependencies) NativeTaskMessages(directory, identity string, entry int) ([]workflow.TaskMessage, error) {
	f, invocation, release, err := dependencies.runningMessageOwner(directory, identity, true)
	if err != nil {
		return nil, err
	}
	defer release()
	messages, err := nativeTaskMessages(invocation.state, *invocation.binding.WorkerMaterial, invocation.binding.Execution)
	if err != nil || entry == 0 {
		return messages, err
	}
	if entry < 1 || entry > len(messages) {
		return nil, fmt.Errorf("MESSAGE_BINDING: select an original message entry")
	}
	message, err := f.messageForRead(invocation.binding.Execution, messages[entry-1])
	if err != nil {
		return nil, err
	}
	return []workflow.TaskMessage{message}, nil
}

func nativeTaskMessages(state *workflow.State, ref workflow.WorkerMaterial, execution workflow.ExecutionRef) ([]workflow.TaskMessage, error) {
	var messages []workflow.TaskMessage
	for _, message := range state.TaskMessages {
		own := message.ActionID == ref.ActionID && message.AttemptID == ref.AttemptID && (message.Execution == execution || message.Execution.ExecutionID == "")
		if own {
			if _, _, err := state.TaskMessageOrigin(message); err != nil {
				return nil, err
			}
			messages = append(messages, message)
		} else if state.HandoffMessageContext(message, execution) == nil {
			messages = append(messages, message)
		}
	}
	sort.Slice(messages, func(i, j int) bool { return messages[i].Revision < messages[j].Revision })
	return messages, nil
}

// ReadNativeMessage records a successful presentation by the exact current reader.
func (dependencies Dependencies) ReadNativeMessage(directory, identity, messageID, contentDigest string) error {
	f, invocation, release, err := dependencies.runningMessageOwner(directory, identity, true)
	if err != nil {
		return err
	}
	defer release()
	message, exists := invocation.state.TaskMessages[messageID]
	if !exists || message.Execution != invocation.binding.Execution {
		return fmt.Errorf("MESSAGE_BINDING: read differs from its original recipient")
	}
	expected := definition.Digest([]byte(message.Text))
	if encoded, referenced := strings.CutPrefix(message.Text, taskPayloadNotice); referenced {
		var reference taskPayloadReference
		if json.Unmarshal([]byte(encoded), &reference) == nil && reference.SHA256 != "" {
			if contentDigest == expected {
				return nil
			}
			expected = "sha256:" + reference.SHA256
		}
	}
	if contentDigest != expected {
		return fmt.Errorf("MESSAGE_BINDING: presented content differs from the original message")
	}
	return f.engine.ConfirmTaskMessageRead(invocation.binding.Execution, messageID, runstate.Observation{})
}

func (f *Application) messageForRead(ref workflow.ExecutionRef, message workflow.TaskMessage) (workflow.TaskMessage, error) {
	if message.Read && message.Execution != ref {
		return message, nil
	}
	if message.Status == "PENDING" || !message.Read && message.Execution != ref {
		claimed, err := f.engine.ClaimTaskMessage(ref, runstate.Observation{}, false, message.ID, nil)
		if err != nil {
			return workflow.TaskMessage{}, err
		}
		if claimed == nil {
			return workflow.TaskMessage{}, fmt.Errorf("MESSAGE_BINDING: original message is no longer pending")
		}
		message = *claimed
	}
	switch message.Status {
	case "SENDING", "ACCEPTED", "UNKNOWN":
		return message, nil
	default:
		return workflow.TaskMessage{}, fmt.Errorf("MESSAGE_STATE: original message is no longer deliverable")
	}
}

func workerActionOrder(inputs map[string]workflow.WorkerInput) []string {
	ids := make([]string, 0, len(inputs))
	for id := range inputs {
		ids = append(ids, id)
	}
	sort.Strings(ids)
	return ids
}

func (f *Application) currentWorker(position int) (workflow.Snapshot, string, error) {
	snapshot, err := f.engine.Load()
	if err != nil {
		return workflow.Snapshot{}, "", err
	}
	ids := workerActionOrder(snapshot.State.WorkerInputs(f.definition))
	if position < 1 || position > len(ids) {
		return workflow.Snapshot{}, "", fmt.Errorf("message worker is not one of the current workers")
	}
	return snapshot, ids[position-1], nil
}

func (dependencies Dependencies) runningMessageOwner(directory, identity string, requireInput bool) (*Application, nativeWorkerInvocation, func(), error) {
	f, invocation, release, err := dependencies.lockWorkerInvocation(directory)
	if err != nil {
		return nil, invocation, nil, err
	}
	if requireInput {
		_, err = invocation.state.WorkerExecutionIdentity(invocation.binding.Execution, f.definition)
	}
	if err == nil {
		err = dependencies.verifyNativeMessageRecipient(invocation.provider, directory, identity, invocation.handle, invocation.request)
	}
	if err != nil {
		release()
		return nil, invocation, nil, err
	}
	return f, invocation, release, nil
}

func (dependencies Dependencies) verifyNativeMessageRecipient(provider, directory, identity string, handle workflow.NativeHandle, request []byte) error {
	if dependencies.NativeStartVerifier == nil {
		return fmt.Errorf("MESSAGE_BINDING: native session verifier is unavailable")
	}
	actual, err := dependencies.NativeStartVerifier(provider, directory, handle, request)
	if err == nil && actual != identity {
		return fmt.Errorf("MESSAGE_BINDING: original native recipient required")
	}
	return err
}
