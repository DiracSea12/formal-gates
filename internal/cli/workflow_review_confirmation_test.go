package cli

import (
	"bytes"
	"strings"
	"testing"

	"formal-gates/internal/engine/testkit"
)

func TestReviewConsumerMachineAndSingleStepCannotBypassUserDecision(t *testing.T) {
	if testkit.RunNativePackageTest(t) {
		return
	}
	for _, args := range [][]string{{}, {"--machine"}, {"--single-step"}, {"--single-step", "--machine"}} {
		t.Run(strings.Join(args, " "), func(t *testing.T) {
			root, f, before := terminalReviewFixture(t)
			var output, feedback bytes.Buffer
			arguments := append([]string{"--root", root, "--run-id", before.RunID}, args...)
			code, err := runWorkflowDrive(arguments, IO{Stdin: strings.NewReader("1\nAgent supplied answer\n"), Stdout: &output, Stderr: &feedback})
			if err != nil || code != 0 {
				t.Fatal("unavailable interaction did not retain a recoverable boundary", code, err)
			}
			current, err := f.Show()
			if err != nil || current.Revision != before.Revision || current.PendingAsks[0].RequestID != before.PendingAsks[0].RequestID {
				t.Fatal("consumer bypassed original direct user decision", err)
			}
			if !strings.Contains(feedback.String(), "USER_CONTROL_REQUIRED") || !strings.Contains(feedback.String(), "Original terminal review conclusion") || !strings.Contains(feedback.String(), "The consequence remains in the original report") {
				t.Fatal("consumer did not deliver original feedback and confirmation boundary", feedback.String())
			}
		})
	}
}
