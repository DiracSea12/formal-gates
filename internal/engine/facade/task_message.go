package facade

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"sort"

	"formal-gates/internal/engine/protocol"
)

func (f *Facade) QueueWorkerMessage(worker int, text string) (protocol.TaskMessage, error) {
	release, err := f.acquireWriteWindow()
	if err != nil {
		return protocol.TaskMessage{}, err
	}
	defer release()
	snap, err := f.engine.Load()
	if err != nil {
		return protocol.TaskMessage{}, err
	}
	ids := workerActionOrder(snap.State.WorkerInputs(f.definition))
	if worker < 1 || worker > len(ids) {
		return protocol.TaskMessage{}, fmt.Errorf("message worker is not one of the current workers")
	}
	return f.engine.QueueTaskMessage(ids[worker-1], text, snap.Revision, protocol.Observation{})
}

// WithdrawWorkerMessages selects the same stable message positions shown by
// the run view and retains their original text in the workflow state.
func (f *Facade) WithdrawWorkerMessages(worker int, positions []int, reason string) error {
	release, err := f.acquireWriteWindow()
	if err != nil {
		return err
	}
	defer release()
	snap, err := f.engine.Load()
	if err != nil {
		return err
	}
	workers := workerActionOrder(snap.State.WorkerInputs(f.definition))
	if worker < 1 || worker > len(workers) {
		return fmt.Errorf("message worker is not one of the current workers")
	}
	var messages []protocol.TaskMessage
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
	action := workers[worker-1]
	return f.engine.WithdrawTaskMessages(action, snap.State.PendingActions[action].AttemptID, ids, reason, snap.Revision, protocol.Observation{})
}

// Message delivery resolves the supervisor's original issued material. It never
// accepts a caller-selected task, attempt or native session.
func nativeMessageOwner(directory, identity string) (*Facade, WorkerMaterial, error) {
	raw, err := os.ReadFile(filepath.Join(directory, "native-request.json"))
	if err != nil {
		return nil, WorkerMaterial{}, err
	}
	var request struct {
		Engine struct {
			Root     string         `json:"root"`
			RunID    string         `json:"runId"`
			Material WorkerMaterial `json:"workerMaterial"`
			Resume   string         `json:"resumeActionId"`
		} `json:"engine"`
	}
	if err := json.Unmarshal(raw, &request); err != nil {
		return nil, WorkerMaterial{}, err
	}
	ref := request.Engine.Material
	if ref.Path == "" {
		return nil, WorkerMaterial{}, nil
	}
	f, err := Open(request.Engine.Root, request.Engine.RunID)
	if err != nil {
		return nil, WorkerMaterial{}, err
	}
	if !sameExecutionPath(directory, WorkerExecutionDirectory(ref, request.Engine.Resume)) {
		return nil, WorkerMaterial{}, fmt.Errorf("MESSAGE_BINDING: original native job required")
	}
	if _, err := readWorkerMaterial(ref); err != nil {
		return nil, WorkerMaterial{}, err
	}
	return f, ref, nil
}
func PendingNativeMessage(directory, identity string, begin bool) (*protocol.TaskMessage, error) {
	f, ref, err := nativeMessageOwner(directory, identity)
	if err != nil || f == nil {
		return nil, err
	}
	release, err := f.acquireWriteWindow()
	if err != nil {
		return nil, err
	}
	defer release()
	return f.engine.ClaimTaskMessage(ref.ActionID, ref.AttemptID, identity, protocol.Observation{}, begin, "")
}
func RecordNativeMessage(directory string, message protocol.TaskMessage) error {
	f, ref, err := nativeMessageOwner(directory, message.Identity)
	if err != nil {
		return err
	}
	if f == nil || ref.ActionID != message.ActionID || ref.AttemptID != message.AttemptID {
		return fmt.Errorf("MESSAGE_BINDING: delivery owner differs")
	}
	release, err := f.acquireWriteWindow()
	if err != nil {
		return err
	}
	defer release()
	return f.engine.RecordTaskMessage(message, protocol.Observation{})
}

// NativeTaskMessages exposes only text bound to the original running host
// invocation. Selecting an entry claims delivery; the returned read fact owns
// acknowledgement through RecordNativeMessage.
func NativeTaskMessages(directory, identity string, entry int) ([]protocol.TaskMessage, error) {
	f, ref, err := nativeMessageOwner(directory, identity)
	if err != nil {
		return nil, err
	}
	if f == nil {
		return nil, fmt.Errorf("MESSAGE_BINDING: original worker material required")
	}
	release, err := f.acquireWriteWindow()
	if err != nil {
		return nil, err
	}
	defer release()
	invocation, err := readNativeWorkerInvocation(f.root, f.runID, directory)
	if err != nil {
		return nil, err
	}
	source, turn, err := f.verifyHostWorker(invocation.request, invocation.material)
	if err != nil {
		return nil, err
	}
	if source.Session != identity || turn.State != "running" {
		return nil, fmt.Errorf("MESSAGE_BINDING: original running native child required")
	}
	snap, err := f.engine.Load()
	if err != nil {
		return nil, err
	}
	var messages []protocol.TaskMessage
	for _, message := range snap.State.TaskMessages {
		own := message.ActionID == ref.ActionID && message.AttemptID == ref.AttemptID && (message.Identity == identity || message.Identity == "" && message.OriginalActionID != "" && message.OriginalAttemptID != "")
		if own {
			if _, _, err := snap.State.TaskMessageOrigin(message); err != nil {
				return nil, err
			}
			messages = append(messages, message)
		} else if snap.State.HandoffMessageContext(message, ref.ActionID, ref.AttemptID) == nil {
			messages = append(messages, message)
		}
	}
	sort.Slice(messages, func(i, j int) bool { return messages[i].Revision < messages[j].Revision })
	if entry == 0 {
		return messages, nil
	}
	if entry < 1 || entry > len(messages) {
		return nil, fmt.Errorf("MESSAGE_BINDING: select an original message entry")
	}
	message := messages[entry-1]
	switch message.Status {
	case "PENDING":
		claimed, err := f.engine.ClaimTaskMessage(ref.ActionID, ref.AttemptID, identity, protocol.Observation{}, false, message.ID)
		if err != nil {
			return nil, err
		}
		if claimed == nil {
			return nil, fmt.Errorf("MESSAGE_BINDING: original message is no longer pending")
		}
		message = *claimed
	case "SENDING", "ACCEPTED", "UNKNOWN":
	case "FAILED":
		if message.ActionID == ref.ActionID {
			return nil, fmt.Errorf("MESSAGE_STATE: original message is no longer deliverable")
		}
	default:
		return nil, fmt.Errorf("MESSAGE_STATE: original message is no longer deliverable")
	}
	return []protocol.TaskMessage{message}, nil
}

func workerActionOrder(inputs map[string]protocol.WorkerInput) []string {
	ids := make([]string, 0, len(inputs))
	for id := range inputs {
		ids = append(ids, id)
	}
	sort.Strings(ids)
	return ids
}
