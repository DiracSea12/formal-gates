package app

import (
	"bytes"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"path/filepath"
	"strings"
	"unicode/utf8"

	"formal-gates/internal/app/runstate"
	"formal-gates/internal/atomicfile"
	"formal-gates/internal/engine/workflow"
)

const taskPayloadNotice = "程序生成的原补充正文引用（不是用户正文）。请显式用 workspace action=payload 和本消息 read 读取；原受管能力不可用时保留这条文字，使用原 inline 入口。读取提示不表示已读取原补充正文。\n"

type taskPayloadReference struct {
	ActionID  string `json:"actionId"`
	AttemptID string `json:"attemptId"`
	Position  int    `json:"position"`
	SHA256    string `json:"sha256"`
}

// WorkerTextDirectory derives the original text archive from its issued owner.
func (f *Application) WorkerTextDirectory(action, attempt string) string {
	identity := sha256.Sum256([]byte(fmt.Sprintf("%q\n%q", action, attempt)))
	return filepath.Join(f.stateDir, "payloads", "messages", fmt.Sprintf("%x", identity))
}

func (f *Application) QueueWorkerPayloadReference(worker, position int) (workflow.TaskMessage, error) {
	release, err := f.acquireWriteWindow()
	if err != nil {
		return workflow.TaskMessage{}, err
	}
	defer release()
	snapshot, action, err := f.currentWorker(worker)
	if err != nil {
		return workflow.TaskMessage{}, err
	}
	attempt := snapshot.State.PendingActions()[action].AttemptID
	paths, err := OriginalPayloadPaths(f.WorkerTextDirectory(action, attempt))
	if err != nil {
		return workflow.TaskMessage{}, err
	}
	if position < 1 || position > len(paths) {
		return workflow.TaskMessage{}, fmt.Errorf("select an original text payload for this worker")
	}
	body, err := atomicfile.ReadFile(paths[position-1])
	if err != nil {
		return workflow.TaskMessage{}, err
	}
	if !utf8.Valid(body) {
		return workflow.TaskMessage{}, fmt.Errorf("original text payload is not UTF-8")
	}
	reference := taskPayloadReference{ActionID: action, AttemptID: attempt, Position: position, SHA256: fmt.Sprintf("%x", sha256.Sum256(body))}
	encoded, err := json.Marshal(reference)
	if err != nil {
		return workflow.TaskMessage{}, err
	}
	return f.engine.QueueTaskMessage(action, taskPayloadNotice+string(encoded), snapshot.Revision, runstate.Observation{})
}

// NativeMessagePayload follows only an explicitly selected original message.
// Its archived bytes remain data, without authority over workspace targets.
func (dependencies Dependencies) NativeMessagePayload(directory, identity string, selected workflow.TaskMessage) ([]byte, error) {
	f, invocation, release, err := dependencies.runningMessageOwner(directory, identity, true)
	if err != nil {
		return nil, err
	}
	defer release()
	ref := invocation.binding.WorkerMaterial
	original, exists := invocation.state.TaskMessages[selected.ID]
	if !exists || original.ActionID != selected.ActionID || original.AttemptID != selected.AttemptID || original.Execution != selected.Execution || original.OriginalActionID != selected.OriginalActionID || original.OriginalAttemptID != selected.OriginalAttemptID || original.Text != selected.Text || original.Revision != selected.Revision {
		return nil, fmt.Errorf("MESSAGE_BINDING: payload requires this original worker's published message")
	}
	original, err = f.messageForRead(invocation.binding.Execution, original)
	if err != nil {
		return nil, err
	}
	current := original.ActionID == ref.ActionID && original.AttemptID == ref.AttemptID && original.Execution == invocation.binding.Execution && (original.Status == "SENDING" || original.Status == "ACCEPTED" || original.Status == "UNKNOWN")
	if !current && invocation.state.HandoffMessageContext(original, invocation.binding.Execution) != nil {
		return nil, fmt.Errorf("MESSAGE_BINDING: payload is not an accepted handoff context")
	}
	action, attempt, err := invocation.state.TaskMessageOrigin(original)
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
