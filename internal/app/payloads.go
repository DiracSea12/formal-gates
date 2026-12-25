package app

import (
	"bytes"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"

	"formal-gates/internal/atomicfile"
)

func OriginalPayloadPaths(directory string) ([]string, error) {
	return filepath.Glob(filepath.Join(directory, "payload-*"))
}

func SaveOriginalPayload(directory string, body []byte) (string, int, error) {
	return saveOriginalPayload(directory, body, nil)
}

func saveOriginalPayload(directory string, body []byte, equivalent func([]byte) bool) (string, int, error) {
	if err := os.MkdirAll(directory, 0700); err != nil {
		return "", 0, err
	}
	paths, err := OriginalPayloadPaths(directory)
	if err != nil {
		return "", 0, err
	}
	for i, path := range paths {
		original, err := atomicfile.ReadFile(path)
		if err != nil {
			return "", 0, err
		}
		if bytes.Equal(original, body) || equivalent != nil && equivalent(original) {
			return path, i + 1, nil
		}
	}
	path := ""
	for ordinal := len(paths) + 1; ; ordinal++ {
		path = filepath.Join(directory, fmt.Sprintf("payload-%09d", ordinal))
		err = WriteOriginalPayload(path, body, true)
		if os.IsExist(err) {
			continue
		}
		if err != nil {
			return "", 0, err
		}
		break
	}
	paths, err = OriginalPayloadPaths(directory)
	for i, original := range paths {
		if original == path {
			return path, i + 1, err
		}
	}
	return "", 0, err
}

func SaveOriginalCandidate(directory string, value any) (string, int, error) {
	body, err := json.MarshalIndent(value, "", "  ")
	if err != nil {
		return "", 0, err
	}
	return SaveOriginalPayload(directory, append(body, '\n'))
}

// SaveOriginalControlCandidate retains the same number for an equivalent
// original candidate even when its archive also contains a progress view.
func SaveOriginalControlCandidate(directory string, candidate ControlCandidate) (int, error) {
	body, err := json.MarshalIndent(candidate.ForPersistence(), "", "  ")
	if err != nil {
		return 0, err
	}
	eventID, _ := json.Marshal(candidate.Event.ID)
	_, position, err := saveOriginalPayload(directory, append(body, '\n'), func(original []byte) bool {
		var saved ControlCandidate
		if !bytes.Contains(original, eventID) || json.Unmarshal(original, &saved) != nil || saved.Event.ID != candidate.Event.ID {
			return false
		}
		projected, err := json.MarshalIndent(saved.ForPersistence(), "", "  ")
		return err == nil && bytes.Equal(projected, body)
	})
	return position, err
}

// WriteOriginalPayload preserves exact-save and exclusive numbered publication.
func WriteOriginalPayload(path string, body []byte, exclusive bool) error {
	return atomicfile.Publish(path, body, 0o600, exclusive)
}
