package app

import (
	"fmt"
	"formal-gates/internal/engine/workflow"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
)

func TestRecoveryBudgetRetryPreservesOriginalEffectAndReplay(t *testing.T) {
	t.Parallel()
	for _, cap := range []bool{false, true} {
		t.Run(fmt.Sprintf("token-cap=%t", cap), func(t *testing.T) {
			root := t.TempDir()
			if cap {
				writeTokenCap(t, root, `{"engineDispatchMaxTotalTokens":21}`)
			}
			d := startValidationDriverAt(t, root, meteredProvider, nil)
			var original workflow.Attempt
			current := func() string {
				t.Helper()
				for action := range d.run.PendingActions {
					return action
				}
				t.Fatal("original review obligation has no current attempt")
				return ""
			}
			for failure := 1; failure <= attemptLimit; failure++ {
				action := current()
				operation, err := fixtureExecution(t, d.f, action)
				if cap && failure > 1 {
					if err == nil || !strings.Contains(err.Error(), "GUARD_ALLOWANCE_BLOCKED") {
						t.Fatal("new review execution crossed token boundary", err)
					}
					d.reopen()
					ask := budgetAsk(d)
					for _, option := range ask.Options {
						if option.ID == "retry" {
							t.Fatal("token continuation offered business extension")
						}
					}
					if err := submitDecide(d, ask, "continue", "one current execution"); err != nil {
						t.Fatal(err)
					}
					d.reopen()
					operation, err = fixtureExecution(t, d.f, action)
				}
				if err != nil {
					t.Fatal(err)
				}
				original, _ = driverState(t, d).AttemptForAction(action)
				transcript := filepath.Join(operation.Directory, "native-usage.jsonl")
				tokens := 0
				if cap && failure == 1 {
					tokens = 21
				}
				writeTranscript(t, transcript, []string{fmt.Sprintf(`{"type":"assistant","uuid":"original","message":{"usage":{"input_tokens":%d,"output_tokens":0}}}`, tokens)})
				bindMeteredSource(t, d.f, operation, transcript)
				reportModelFailure(d, action)
				d.reopen()
				ended, _ := driverState(t, d).AttemptForAction(action)
				if ended.BusinessFailures != failure || ended.MaxAttempts != attemptLimit {
					t.Fatal("native business failure changed finite policy", ended)
				}
			}
			judged, err := d.f.PrepareControl(ControlInput{Adjudication: &AdjudicationControl{Findings: []workflow.FindingJudgment{rule(workflow.FindingNew, "one additional business attempt")}}})
			if err != nil {
				t.Fatal(err)
			}
			accepted := d.submit(judged.Event)
			d.reopen()
			if repeated := d.submit(judged.Event); !reflect.DeepEqual(repeated, accepted) || len(driverState(t, d).WorkRulings) != 1 {
				t.Fatal("replaying the judgment changed its original acceptance")
			}
			d.drive()
			action := current()
			if cap {
				if _, err := fixtureExecution(t, d.f, action); err == nil {
					t.Fatal("retry extension bypassed token cap")
				}
				d.reopen()
				if err := submitDecide(d, budgetAsk(d), "continue", "one current execution"); err != nil {
					t.Fatal(err)
				}
				d.reopen()
			}
			d.receipt(action)
			next, _ := driverState(t, d).AttemptForAction(action)
			if next.ID == original.ID || next.PreviousAction != original.ActionID || next.Task != original.Task || next.BusinessFailures != attemptLimit || next.MaxAttempts != attemptLimit+1 {
				t.Fatal("retry lost original logical effect", next)
			}
			reportModelFailure(d, action)
			if works := stoppedWorks(d); len(works) != 1 || works[0].Stopped.Failures != attemptLimit+1 {
				t.Fatal("the additional attempt was not judged again", works)
			}
		})
	}
}
