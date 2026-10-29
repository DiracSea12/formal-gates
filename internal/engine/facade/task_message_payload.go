package facade

import (
	"bytes"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"path/filepath"
	"strings"
	"unicode/utf8"

	"formal-gates/internal/atomicfile"
	"formal-gates/internal/engine/protocol"
)

const taskPayloadNotice = "程序生成的原补充正文引用（不是用户正文）。请显式用 workspace action=payload 和本消息 read 读取；原受管能力不可用时保留这条文字，使用原 inline 入口。消息 ACK 只表示提示送达。\n"

type taskPayloadReference struct {
	ActionID  string `json:"actionId"`
	AttemptID string `json:"attemptId"`
	Position  int    `json:"position"`
	SHA256    string `json:"sha256"`
}

// WorkerTextDirectory derives the original text archive from its issued owner.
func (f *Facade) WorkerTextDirectory(action, attempt string) string {
	identity := sha256.Sum256([]byte(fmt.Sprintf("%q\n%q", action, attempt)))
	return filepath.Join(f.stateDir, "payloads", "messages", fmt.Sprintf("%x", identity))
}

func (f *Facade) QueueWorkerPayloadReference(worker, position int) (protocol.TaskMessage, error) {
	release, err := f.acquireWriteWindow()
	if err != nil {
		return protocol.TaskMessage{}, err
	}
	defer release()
	snapshot, err := f.engine.Load()
	if err != nil {
		return protocol.TaskMessage{}, err
	}
	ids := workerActionOrder(snapshot.State.WorkerInputs(f.definition))
	if worker < 1 || worker > len(ids) {
		return protocol.TaskMessage{}, fmt.Errorf("message worker is not one of the current workers")
	}
	action := ids[worker-1]
	attempt := snapshot.State.PendingActions[action].AttemptID
	paths, err := OriginalPayloadPaths(f.WorkerTextDirectory(action, attempt))
	if err != nil {
		return protocol.TaskMessage{}, err
	}
	if position < 1 || position > len(paths) {
		return protocol.TaskMessage{}, fmt.Errorf("select an original text payload for this worker")
	}
	body, err := atomicfile.ReadFile(paths[position-1])
	if err != nil {
		return protocol.TaskMessage{}, err
	}
	if !utf8.Valid(body) {
		return protocol.TaskMessage{}, fmt.Errorf("original text payload is not UTF-8")
	}
	reference := taskPayloadReference{ActionID: action, AttemptID: attempt, Position: position, SHA256: fmt.Sprintf("%x", sha256.Sum256(body))}
	encoded, err := json.Marshal(reference)
	if err != nil {
		return protocol.TaskMessage{}, err
	}
	return f.engine.QueueTaskMessage(action, taskPayloadNotice+string(encoded), snapshot.Revision, protocol.Observation{})
}

// NativeMessagePayload follows only an explicitly selected original message.
// Its archived bytes remain data, without authority over workspace targets.
func NativeMessagePayload(directory, identity string, selected protocol.TaskMessage) ([]byte, error) {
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
	snapshot, err := f.engine.Load()
	if err != nil {
		return nil, err
	}
	if _, _, err := snapshot.State.WorkerExecutionIdentity(ref.ActionID, ref.AttemptID, invocation.binding.ResumeActionID, f.definition); err != nil {
		return nil, err
	}
	original, exists := snapshot.State.TaskMessages[selected.ID]
	if !exists || source.Session != identity || turn.State != "running" || original.ActionID != selected.ActionID || original.AttemptID != selected.AttemptID || original.Identity != selected.Identity || original.OriginalActionID != selected.OriginalActionID || original.OriginalAttemptID != selected.OriginalAttemptID || original.Text != selected.Text || original.Revision != selected.Revision {
		return nil, fmt.Errorf("MESSAGE_BINDING: payload requires this original worker's published message")
	}
	current := original.ActionID == ref.ActionID && original.AttemptID == ref.AttemptID && original.Identity == identity && (original.Status == "SENDING" || original.Status == "ACCEPTED")
	if !current && snapshot.State.HandoffMessageContext(original, ref.ActionID, ref.AttemptID) != nil {
		return nil, fmt.Errorf("MESSAGE_BINDING: payload is not an accepted handoff context")
	}
	action, attempt, err := snapshot.State.TaskMessageOrigin(original)
	if err != nil {
		return nil, err
	}
	encoded, referenced := strings.CutPrefix(original.Text, taskPayloadNotice)
	if !referenced {
		return nil, fmt.Errorf("selected message is inline text, not an explicit saved payload reference")
	}
	var reference taskPayloadReference
	if err := json.Unmarshal([]byte(encoded), &reference); err != nil {
		return nil, fmt.Errorf("selected message has no valid original text payload reference")
	}
	canonical, err := json.Marshal(reference)
	if err != nil || !bytes.Equal(canonical, []byte(encoded)) || reference.ActionID != action || reference.AttemptID != attempt {
		return nil, fmt.Errorf("payload reference differs from its original worker or format")
	}
	paths, err := OriginalPayloadPaths(f.WorkerTextDirectory(action, attempt))
	if err != nil {
		return nil, err
	}
	if reference.Position < 1 || reference.Position > len(paths) {
		return nil, fmt.Errorf("original saved text payload is unavailable")
	}
	body, err := atomicfile.ReadFile(paths[reference.Position-1])
	if err != nil {
		return nil, err
	}
	if !utf8.Valid(body) || fmt.Sprintf("%x", sha256.Sum256(body)) != reference.SHA256 {
		return nil, fmt.Errorf("saved text payload differs from its original content digest")
	}
	return body, nil
}
