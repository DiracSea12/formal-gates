package worker

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"

	"formal-gates/internal/atomicfile"
)

const managedToolRefusalFile = "managed-tool-refusal.json"

// HostWorkerSubmitOperation is the worker operation that submits semantics.
const HostWorkerSubmitOperation = "submit"

// The hook records the latest native tool it refused for a managed worker as
// the tool call log's size at that moment. A worker that reports
// HOST_PERMISSION_DENIED with no worker tool operation logged after that point
// reports our own refusal, so each such report, including a returned semantic
// submission, is rejected for the original duty to correct. A report after a
// further worker tool operation is accepted as a host refusal.
type managedToolRefusal struct {
	Offset int64 `json:"offset"`
}

// RecordManagedToolRefusal replaces the execution's latest refusal record.
func RecordManagedToolRefusal(directory string) error {
	var offset int64
	info, err := os.Stat(filepath.Join(directory, ToolCallsFile))
	if err == nil {
		offset = info.Size()
	} else if !errors.Is(err, os.ErrNotExist) {
		return err
	}
	body, err := json.Marshal(managedToolRefusal{Offset: offset})
	if err != nil {
		return err
	}
	return atomicfile.Publish(filepath.Join(directory, managedToolRefusalFile), body, 0600, false)
}

// ManagedToolJustRefused reports whether the worker has made no tool operation
// since the hook's latest refusal.
func ManagedToolJustRefused(directory string) (bool, error) {
	body, err := os.ReadFile(filepath.Join(directory, managedToolRefusalFile))
	if errors.Is(err, os.ErrNotExist) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	var refusal managedToolRefusal
	if err := json.Unmarshal(body, &refusal); err != nil {
		return false, err
	}
	for call, err := range ToolCalls(directory, refusal.Offset) {
		if err != nil {
			return false, err
		}
		if call.Method == "workflow/worker" && call.Operation != HostWorkerSubmitOperation {
			return false, nil
		}
	}
	return true, nil
}
