//go:build windows

package harness

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestExecuteNativeRestartsWhileStartEvidenceIsHeld(t *testing.T) {
	directory := t.TempDir()
	path := filepath.Join(directory, "host.stderr")
	const evidence = "original startup failure\n"
	if err := os.WriteFile(path, []byte(evidence), 0600); err != nil {
		t.Fatal(err)
	}
	// A process left behind by the failed start keeps its inherited handle.
	held, err := os.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer held.Close()
	if err := os.Rename(path, path+".control"); !nativeEvidenceBusy(err) {
		t.Fatalf("file handle did not establish the intended sharing violation: %v", err)
	}
	starts := 0
	impl := nativeImplementation{execute: func(any, string, bool, ExecutionServices) (map[string]any, error) {
		starts++
		if starts == 1 {
			return nil, &blockedError{message: "platform temporarily unavailable", host: true}
		}
		return nil, nil
	}, observe: func(string, ExecutionServices) (map[string]any, error) {
		return map[string]any{"provider": "devin"}, nil
	}}
	started := time.Now()
	if _, err := executeNative(impl, map[string]any{}, directory, false, ExecutionServices{}); err != nil || starts != 2 {
		t.Fatalf("held startup evidence stopped the restart: starts=%d error=%v", starts, err)
	}
	if elapsed := time.Since(started); elapsed < nativeStartBackoff {
		t.Fatalf("restart skipped policy backoff: %s", elapsed)
	}
	archived, err := os.ReadFile(path + ".start-1")
	if err != nil || string(archived) != evidence {
		t.Fatalf("archived evidence = %q, %v", archived, err)
	}
	current, err := os.ReadFile(path)
	if err != nil || len(current) != 0 {
		t.Fatalf("restart log kept the failed start: %q, %v", current, err)
	}
}

// Exhausted external starts retain their evidence and original failure class.
func TestExecuteNativeExhaustedStartsRetainBusyEvidence(t *testing.T) {
	directory := t.TempDir()
	path := filepath.Join(directory, "host.stderr")
	const evidence = "original startup failure\n"
	if err := os.WriteFile(path, []byte(evidence), 0600); err != nil {
		t.Fatal(err)
	}
	held, err := os.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer held.Close()
	if err := os.Rename(path, path+".control"); !nativeEvidenceBusy(err) {
		t.Fatalf("missing sharing violation: %v", err)
	}
	starts := 0
	original := &blockedError{message: "platform temporarily unavailable", host: true}
	impl := nativeImplementation{execute: func(any, string, bool, ExecutionServices) (map[string]any, error) { starts++; return nil, original }}
	_, err = executeNative(impl, map[string]any{}, directory, false, ExecutionServices{})
	var blocked *blockedError
	if starts != nativeStartAttempts || !errors.As(err, &blocked) || !blocked.host || !strings.Contains(err.Error(), original.message) {
		t.Fatalf("starts=%d error=%v", starts, err)
	}
	archived, err := os.ReadFile(path + ".start-1")
	if err != nil || string(archived) != evidence {
		t.Fatalf("archived evidence=%q error=%v", archived, err)
	}
}
