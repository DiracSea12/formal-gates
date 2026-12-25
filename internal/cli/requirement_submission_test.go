package cli

import (
	"bytes"
	"encoding/json"
	"testing"

	"formal-gates/internal/app"
	"formal-gates/internal/engine/testkit"
	"formal-gates/internal/engine/workflow"
)

func TestNativeRequirementResponsePreservesOriginalRequest(t *testing.T) {
	if testkit.RunNativePackageTest(t) {
		return
	}
	nativeReviewHome(t)
	_, f, original := reviewRequirementCandidate(t)
	var saved app.ControlCandidate
	if err := json.Unmarshal(mustJSON(t, original), &saved); err != nil {
		t.Fatal(err)
	}
	input := saved.Input
	input.UserInput = &workflow.ControlUserInput{Session: "native-session", Choice: "accept", Text: "actual optional note", Action: "accept"}
	current, err := f.PrepareControl(input)
	if err != nil {
		t.Fatal(err)
	}
	expected, actual := mustJSON(t, workflowRequirementPackage(saved)), mustJSON(t, workflowRequirementPackage(current))
	if !bytes.Equal(expected, actual) {
		t.Fatalf("response changed the package\nexpected=%s\nactual=%s", expected, actual)
	}
	expectedDigest, err := original.Event.Digest()
	if err != nil {
		t.Fatal(err)
	}
	actualDigest, err := current.Event.Digest()
	if err != nil || current.Event.ID != original.Event.ID || actualDigest != expectedDigest {
		t.Fatal("native response changed the original request identity", err)
	}
}
