package app

import (
	"path/filepath"
	"testing"

	"formal-gates/internal/engine/definition"
	"formal-gates/internal/engine/workflow"
)

func TestSharedUsageTranscriptFollowsTheSignedContinuation(t *testing.T) {
	root := t.TempDir()
	ordinary := []byte(`{"provider":"codex"}`)
	continuation := []byte(`{"provider":"codex","continuation":{"provider":"codex","payload":{"threadId":"original-thread"}}}`)
	previous := workflow.Execution{ClaimRevision: 2, RequestDigest: definition.Digest(ordinary), Directory: filepath.Join(root, "previous")}
	next := workflow.Execution{ClaimRevision: 3, RequestDigest: definition.Digest(continuation), Directory: filepath.Join(root, "next")}
	reads := 0
	read := func(path string) ([]byte, error) {
		reads++
		if path != filepath.Join(next.Directory, "native-request.json") {
			t.Fatalf("usage read work other than the exact successor: %q", path)
		}
		return continuation, nil
	}
	if scoped, err := sharedUsageTranscript([]workflow.Execution{previous, next}, ordinary, read); err != nil || !scoped || reads != 1 {
		t.Fatalf("old execution did not scope its reread to the original turns: %v %v %d", scoped, err, reads)
	}
	if scoped, err := sharedUsageTranscript([]workflow.Execution{next}, continuation, read); err != nil || !scoped || reads != 1 {
		t.Fatalf("new execution did not use its signed scope: %v %v %d", scoped, err, reads)
	}
	if scoped, err := sharedUsageTranscript([]workflow.Execution{previous}, ordinary, read); err != nil || scoped || reads != 1 {
		t.Fatalf("unshared execution changed its transcript scope: %v %v %d", scoped, err, reads)
	}
	next.RequestDigest = previous.RequestDigest
	if _, err := sharedUsageTranscript([]workflow.Execution{previous, next}, ordinary, read); err == nil {
		t.Fatal("usage accepted an unsigned continuation")
	}
}
