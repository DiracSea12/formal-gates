package cli

import (
	"bytes"
	"encoding/json"
	"errors"
	"formal-gates/internal/host"
	"strings"
	"testing"

	"formal-gates/internal/app"
	"formal-gates/internal/engine/testkit"
	"formal-gates/internal/harness"
)

func TestReviewInvalidationUsesNativeConfirmationForBothSubmissionModes(t *testing.T) {
	if testkit.RunNativePackageTest(t) {
		return
	}
	nativeReviewHome(t)
	for _, conversation := range []bool{false, true} {
		for _, action := range []string{"accept", "decline"} {
			t.Run(strings.Join([]string{map[bool]string{false: "control", true: "conversation"}[conversation], action}, "/"), func(t *testing.T) {
				_, f, before, _ := terminalReviewSourceFixture(t, true, true, startNativeReviewRun)
				candidate, err := f.PrepareControl(app.ControlInput{ReviewVerification: &app.ReviewVerificationInput{Digest: before.ReviewVerifications[0].Digest, InvalidReason: "The report did not read the required materials; repeat this review using the complete original materials."}})
				if err != nil {
					t.Fatal(err)
				}
				if _, _, err := f.SubmitControl(host.Call{}, candidate, nil); err == nil || !strings.Contains(err.Error(), "MCP confirm_control or confirm_conversation") || strings.Contains(err.Error(), "panel") {
					t.Fatal("ordinary permission error gives no usable native path", err)
				}
				calls := 0
				var output bytes.Buffer
				streams := IO{Application: testDependencies(), Services: testExecutionServices(), Stdout: &output, Stderr: &output, nativeForm: func(value any) error {
					calls++
					form := value.(*harness.Form)
					if !strings.HasPrefix(form.Message, "重跑原审查\n\n") || strings.Contains(form.Message, candidate.Input.ReviewVerification.InvalidReason) {
						t.Fatal("wrong native invalidation operation or window payload", form.Message)
					}
					form.Action, form.Content = action, json.RawMessage(`{}`)
					return nil
				}, confirmation: func(any) error {
					t.Fatal("host permission replaced native confirmation")
					return nil
				}}
				tool := map[bool]string{false: "confirm_control", true: "confirm_conversation"}[conversation]
				// The reason is delivered in the main conversation before the short window opens.
				body := publishFixtureConfirmation(t, &streams, candidate.Run, tool, func(preview IO) error {
					_, _, err := submitSavedControl(preview, f, candidate, "", conversation)
					return err
				})
				if !strings.Contains(body, candidate.Input.ReviewVerification.InvalidReason) {
					t.Fatal("conversation body lost the invalidation reason", body)
				}
				acceptance, _, err := submitSavedControl(streams, f, candidate, "", conversation)
				if calls != 1 {
					t.Fatalf("native confirmation count = %d, error %v", calls, err)
				}
				after, showErr := f.Show()
				if showErr != nil {
					t.Fatal(showErr)
				}
				if action == "decline" {
					if !errors.Is(err, errUserControlCancelled) || after.Revision != before.Revision || len(after.ReviewVerifications) != 1 {
						t.Fatal("decline lost original review", err, after.ReviewVerifications)
					}
				} else if err != nil || acceptance.Status != "REJECTED_INVALID_RESULT" || len(after.ReviewVerifications) != 0 || len(after.Review.Actions[0].Unadmitted) != 1 || after.Review.Actions[0].Unadmitted[0].Reason != candidate.Input.ReviewVerification.InvalidReason {
					t.Fatal("native invalidation was not accepted", acceptance, err, after.Review)
				}
			})
		}
	}
}
