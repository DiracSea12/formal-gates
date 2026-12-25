package app

import (
	"bytes"
	"os"
	"testing"

	"formal-gates/internal/atomicfile"
)

func TestRunEvidenceFindsSummaryPublishedDuringTerminalRead(t *testing.T) {
	dir := t.TempDir()
	published, intent := terminalSummaryPath(dir), terminalIntentPath(dir)
	original := []byte(`{"runId":"original","status":"ABORTED"}`)
	if err := writeFileAtomic(intent, original, 0o600); err != nil {
		t.Fatal(err)
	}

	var evidence []byte
	path, err := inspectRunEvidence(dir, false, func(path string) error {
		if path == intent {
			if err := writeFileAtomic(published, original, 0o600); err != nil {
				t.Fatal(err)
			}
			if err := os.Remove(intent); err != nil {
				t.Fatal(err)
			}
		}
		var readErr error
		evidence, readErr = atomicfile.ReadFile(path)
		return readErr
	})
	if err != nil || path != published || !bytes.Equal(evidence, original) {
		t.Fatalf("terminal evidence missed publication: %s %s %v", path, evidence, err)
	}
}
