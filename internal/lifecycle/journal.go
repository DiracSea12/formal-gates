package lifecycle

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
)

type eventRecord struct {
	Provider string `json:"provider"`
	Event    string `json:"event"`
	Identity string `json:"identity,omitempty"`
}

type bindingRecord struct {
	RunID      string `json:"runId"`
	DispatchID string `json:"dispatchId"`
	Provider   string `json:"provider"`
	Identity   string `json:"identity"`
}

func readBinding(root, runID, dispatchID string) (bindingRecord, bool, error) {
	record, err := readJSON[bindingRecord](bindingPath(root, runID, dispatchID), "dispatch binding")
	if os.IsNotExist(err) {
		return bindingRecord{}, false, nil
	}
	if err == nil && (record.RunID != runID || record.DispatchID != dispatchID) {
		err = fmt.Errorf("lifecycle dispatch binding is inconsistent")
	}
	return record, err == nil, err
}

func eventExists(root, runID, dispatchID, provider, identity, event string) (bool, error) {
	record, err := readJSON[eventRecord](runEventPath(root, runID, dispatchID, event), "event journal entry")
	if os.IsNotExist(err) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	if record.Provider != provider || record.Event != event || record.Identity != identity {
		return false, fmt.Errorf("lifecycle event journal entry is inconsistent")
	}
	return true, nil
}

func readJSON[T any](path, kind string) (T, error) {
	var record T
	data, err := os.ReadFile(path)
	if err != nil {
		return record, err
	}
	if err := json.Unmarshal(data, &record); err != nil {
		return record, fmt.Errorf("lifecycle %s is invalid: %w", kind, err)
	}
	return record, nil
}

func runLifecycleRoot(root, runID string) string {
	return filepath.Join(CleanRoot(root), ".gates", "tmp", runID, "lifecycle")
}

func runEventPath(root, runID, dispatchID, event string) string {
	return filepath.Join(runLifecycleRoot(root, runID), "events", digest(dispatchID), event+".json")
}

func bindingPath(root, runID, dispatchID string) string {
	return filepath.Join(runLifecycleRoot(root, runID), digest(dispatchID)+".json")
}

func digest(value string) string {
	sum := sha256.Sum256([]byte(value))
	return hex.EncodeToString(sum[:])
}

func CleanRoot(root string) string {
	if strings.TrimSpace(root) == "" {
		return "."
	}
	return root
}
