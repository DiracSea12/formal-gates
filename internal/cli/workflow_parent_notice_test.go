package cli

import (
	"strings"
	"testing"

	"formal-gates/internal/app"
	"formal-gates/internal/engine/review"
	"formal-gates/internal/engine/testkit"
	"formal-gates/internal/harness"
	"formal-gates/internal/host"
)

// The Claude program shows a decision's body when its form opens. No text the
// conversation reads repeats that body, and the plugin's own requests add
// nothing about a decision that a drive already returned.
func TestClaudeConversationNeverReadsTheBodyItsProgramShows(t *testing.T) {
	if testkit.RunNativePackageTest(t) {
		return
	}
	nativeReviewHome(t)
	root, _, run, verification := terminalReviewSource(t, false, true, func(t *testing.T, root string) *app.Application {
		return startAdmittedEngineRunForHost(t, root, host.Claude, []string{host.Claude})
	}, []review.Finding{{Severity: "P2", Title: "补充命令示例", Message: "missing command example", NormalPath: "documented command invocation",
		ActualError: "missing documentation detail", DeferralImpact: "readers cannot run the command", SuggestedChange: "add the example", Locations: []string{"requirements.md"}}})
	home, err := harness.NativeConfigRoot(host.Claude, workflowConfirmationValues(run))
	if err != nil {
		t.Fatal(err)
	}
	t.Setenv("CLAUDE_CONFIG_DIR", home)
	const session = "displaying-parent"
	recordClaudeSession(t, home, root, session)
	forms := 0
	call, close := serveToolConnection(t, []string{"--root", root}, true, func(id any, _ map[string]any) (any, map[string]any) {
		forms++
		return id, map[string]any{"action": "cancel"}
	})
	t.Cleanup(close)
	source := map[string]string{"session": session}
	turnStep := func() string {
		t.Helper()
		return claudePayload(t, call("worker", map[string]any{"root": root, "operation": "operations", "parent": session, "source": source})).Text
	}

	input := verification.Input.ReviewVerification
	first := claudeAnswer(t, call, "drive", map[string]any{"root": root, "source": source, "reply": map[string]any{
		"item": run.WorkItems()[0].Item, "verification": input.Verification, "findings": input.Findings}}, "toolu_first")
	if len(first.facts.FeedbackDeliveries) != 1 {
		t.Fatal("the drive returned no decision to display", first)
	}
	body := first.facts.FeedbackDeliveries[0].Feedback
	const pending = "有决定等用户处理。再次调用 drive，程序会显示正文并打开表单。"
	if !strings.Contains(first.text, pending) || strings.Contains(first.text, body) || strings.Contains(first.text, "正文开始") || forms != 0 {
		t.Fatal("the drive's text does not only announce the decision", first.text, forms)
	}
	if text := turnStep(); text != "" {
		t.Fatal("the plugin told the returned decision again", text)
	}

	arguments := map[string]any{"root": root, "source": source}
	shown := claudeAnswer(t, call, "drive", arguments, "toolu_shown")
	if len(shown.facts.FeedbackDeliveries) != 1 || shown.facts.FeedbackDeliveries[0].Feedback != body {
		t.Fatal("the next drive lost the body to display", shown)
	}
	recordClaudeDisplay(t, session, "toolu_shown", shown.facts.FeedbackDeliveries[0].ConfirmationMarker)
	arguments["source"] = host.CallSource{Session: session, Resumes: shown.facts.FeedbackDeliveries[0].ResumeRunID}
	closed := claudeAnswer(t, call, "drive", arguments, "toolu_shown")
	if forms != 1 || strings.Contains(closed.text, body) || strings.Contains(closed.text, pending) {
		t.Fatal("the closed form did not leave its own way back", forms, closed.text)
	}
	reopenDecisionReply(t, closed.text, run.RunID)
	if text := turnStep(); text != "" {
		t.Fatal("the plugin told the closed decision again", text)
	}
}
