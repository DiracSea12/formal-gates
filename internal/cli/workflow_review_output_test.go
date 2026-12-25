package cli

import (
	"bytes"
	"encoding/json"
	"io"
	"reflect"
	"strings"
	"testing"

	"formal-gates/internal/app"
	"formal-gates/internal/engine/testkit"
	"formal-gates/internal/host"
)

func TestReviewConfirmationOutputPreservesDecisionSnapshot(t *testing.T) {
	if testkit.RunNativePackageTest(t) {
		return
	}
	for _, choice := range []string{"CONFIRM", "DISMISS"} {
		t.Run(choice, func(t *testing.T) {
			root, f, original := terminalReviewFixture(t)
			streams := IO{Application: testDependencies(), Services: testExecutionServices(), Stderr: io.Discard, consumerObserveOnly: true}
			pending, err := consumeWorkflow(streams, f, root, original.RunID)
			if err != nil {
				t.Fatal(err)
			}
			check := func(snapshot workflowConsumption, current app.Run, expectedBoundary string) {
				t.Helper()
				before := snapshotEngineRunTree(t, root, current.RunID)
				for _, machine := range []bool{false, true} {
					var stdout bytes.Buffer
					streams.Stdout = &stdout
					code, err := printCurrentWorkflowConsumption(streams, f, snapshot, machine, nil)
					if err != nil || code != 0 {
						t.Fatal("current consumption output failed", machine, code, err)
					}
					if machine {
						var view struct {
							Boundary string
							Run      app.Run
						}
						if err := json.Unmarshal(stdout.Bytes(), &view); err != nil || view.Boundary != expectedBoundary || !reflect.DeepEqual(view.Run.Next, current.Next) || !reflect.DeepEqual(view.Run.PendingAsks, current.PendingAsks) || !bytes.Equal(mustJSON(t, view.Run.Review), mustJSON(t, current.Review)) {
							t.Fatal("machine output did not retain the complete current original review protocol and obligations", view.Boundary, expectedBoundary, err)
						}
						continue
					}
					waits := strings.Contains(stdout.String(), "请在专用确认窗口中处置审查意见。")
					if waits != (len(userDecisions(current)) != 0) {
						t.Fatal("normal output concealed an open question or retained a disposed one", stdout.String())
					}
				}
				if !reflect.DeepEqual(before, snapshotEngineRunTree(t, root, current.RunID)) {
					t.Fatal("printing confirmation output changed the engine")
				}
			}
			candidate, err := f.PrepareControl(app.ControlInput{Ask: 1, Choice: choice, Reason: "Direct user disposition must appear in the returned consumption"})
			if err != nil {
				t.Fatal(err)
			}
			_, current, err := f.SubmitUserControl(host.Call{}, candidate, func(any) error {
				return nil
			})
			if err != nil || len(userDecisions(current)) != 0 {
				t.Fatal("original disposition did not clear its finding Ask", err)
			}
			check(pending, original, workflowAsk)
			resolved, err := consumeWorkflow(streams, f, root, current.RunID)
			if err != nil {
				t.Fatal(err)
			}
			current, err = f.Show()
			if err != nil || len(userDecisions(current)) != 0 {
				t.Fatal("observation reopened a disposed finding", current.PendingAsks, err)
			}
			check(resolved, current, string(current.Next.Kind))
			beforeFinding := original.Review.Actions[0].Candidates[0].Findings[0]
			finding := current.Review.Actions[0].Candidates[0].Findings[0]
			if finding.EffectiveDecision != choice || finding.Revised || finding.Digest != beforeFinding.Digest || !reflect.DeepEqual(finding.Evidence, beforeFinding.Evidence) {
				t.Fatal("output verification changed the original finding or claimed a revision", finding)
			}
		})
	}
}
