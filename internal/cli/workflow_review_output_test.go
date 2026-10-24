package cli

import (
	"bytes"
	"encoding/json"
	"io"
	"reflect"
	"testing"

	"formal-gates/internal/engine/facade"
	"formal-gates/internal/engine/testkit"
)

func TestReviewConfirmationOutputRefreshesOriginalDisposition(t *testing.T) {
	if testkit.RunNativePackageTest(t) {
		return
	}
	for _, choice := range []string{"CONFIRM", "DISMISS", "DEFER"} {
		t.Run(choice, func(t *testing.T) {
			root, f, original := terminalReviewFixture(t)
			stale := workflowConsumption{Run: original, Boundary: "ASK"}
			stale.Progress.Decisions = 1
			check := func(current facade.Run, expectedBoundary string) {
				t.Helper()
				before := snapshotEngineRunTree(t, root, current.RunID)
				for _, machine := range []bool{false, true} {
					var stdout bytes.Buffer
					code, err := printCurrentWorkflowConsumption(IO{Stdout: &stdout, Stderr: io.Discard}, f, stale, machine, nil)
					if err != nil || code != 0 {
						t.Fatal("current consumption output failed", machine, code, err)
					}
					var view struct {
						Boundary string          `json:"boundary"`
						Run      json.RawMessage `json:"run"`
						Progress struct {
							Decisions int `json:"decisions"`
						} `json:"progress"`
					}
					if err := json.Unmarshal(stdout.Bytes(), &view); err != nil {
						t.Fatal(err)
					}
					if view.Boundary != expectedBoundary || view.Progress.Decisions != len(current.PendingAsks) {
						t.Fatalf("stale confirmation boundary survived: machine=%t boundary=%s expected=%s decisions=%d current=%d", machine, view.Boundary, expectedBoundary, view.Progress.Decisions, len(current.PendingAsks))
					}
					if machine {
						var shown facade.Run
						if err := json.Unmarshal(view.Run, &shown); err != nil || !reflect.DeepEqual(shown.Next, current.Next) || !reflect.DeepEqual(shown.PendingAsks, current.PendingAsks) || !bytes.Equal(mustJSON(t, shown.Review), mustJSON(t, current.Review)) {
							t.Fatal("machine output did not retain the complete current original review protocol and obligations", err)
						}
					} else {
						var shown struct {
							Next struct {
								Kind string `json:"kind"`
							} `json:"next"`
							Questions []json.RawMessage `json:"questions"`
							Feedback  string            `json:"reviewFeedback"`
						}
						if err := json.Unmarshal(view.Run, &shown); err != nil || shown.Next.Kind != string(current.Next.Kind) || len(shown.Questions) != len(current.PendingAsks) || shown.Feedback != workflowReviewFeedback(current.Review) {
							t.Fatal("normal output concealed original feedback or retained a disposed question", err)
						}
					}
				}
				if !reflect.DeepEqual(before, snapshotEngineRunTree(t, root, current.RunID)) {
					t.Fatal("refreshing confirmation output changed the engine")
				}
			}
			check(original, "ASK")
			candidate, err := f.PrepareControl(facade.ControlInput{Ask: 1, Choice: choice, Reason: "Direct user disposition must appear in the returned consumption"})
			if err != nil {
				t.Fatal(err)
			}
			_, current, err := f.SubmitUserControl(candidate, func(any) error { return nil })
			if err != nil || len(current.PendingAsks) != 0 || string(current.Next.Kind) == "ASK" {
				t.Fatal("original disposition did not clear its finding Ask", err)
			}
			check(current, string(current.Next.Kind))
			beforeFinding := original.Review.Actions[0].Candidates[0].Findings[0]
			finding := current.Review.Actions[0].Candidates[0].Findings[0]
			if finding.EffectiveDecision != choice || finding.Revised || finding.Digest != beforeFinding.Digest || !reflect.DeepEqual(finding.Evidence, beforeFinding.Evidence) {
				t.Fatal("output verification changed the original finding or claimed a revision", finding)
			}
		})
	}
}
