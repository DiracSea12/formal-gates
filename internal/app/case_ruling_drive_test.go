package app_test

import (
	"bytes"
	"encoding/json"
	"strings"
	"testing"

	"formal-gates/internal/app"
	"formal-gates/internal/cli"
)

// Drive hands the disputed cases to the main agent, and shows its judgments in
// the conversation once without holding the run back.
func TestDriveHandsOverDisputedCasesAndShowsTheRulings(t *testing.T) {
	for _, decisions := range [][2]string{{"DISMISSED", "DEFERRED"}, {"REQUIREMENT", "NEW"}} {
		t.Run(strings.Join(decisions[:], "_"), func(t *testing.T) {
			f := app.DisputeFixture(t, validationAdmission(t))
			drive := func(args ...string) string {
				t.Helper()
				var out, diagnostics bytes.Buffer
				if code := cli.Run("formal-gates", append([]string{"workflow", "drive", "--root", f.Root()}, args...), cli.IO{Context: t.Context(), Application: f.Dependencies(), Stdout: &out, Stderr: &diagnostics}); code != 0 {
					t.Fatal("drive failed", code, diagnostics.String(), out.String())
				}
				return out.String()
			}
			item := func(text, kind string) string {
				_, text, _ = strings.Cut(text, "工作项 "+kind)
				_, value, _ := strings.Cut(text, "item = ")
				value, _, _ = strings.Cut(value, "\n")
				return strings.TrimSpace(value)
			}
			reply := func(value map[string]any) string {
				t.Helper()
				answer, err := json.Marshal(value)
				if err != nil {
					t.Fatal(err)
				}
				return drive("--reply", string(answer))
			}
			asked := drive("--run-id", f.RunID())
			for _, want := range []string{"No case shows what the record holds", "The normal case has no preparation"} {
				if !strings.Contains(asked, want) {
					t.Fatalf("the hand-over does not state %q: %s", want, asked)
				}
			}
			told := reply(map[string]any{"item": item(asked, "JUDGE"), "findings": []map[string]string{{"decision": decisions[0], "reason": "第一条理由"}, {"decision": decisions[1], "reason": "第二条理由"}}})
			show := item(told, "SHOW")
			if show == "" || !strings.Contains(told, "第一条理由") || !strings.Contains(told, "第二条理由") {
				t.Fatal("the judgments are not shown at once", told)
			}
			if again := drive("--run-id", f.RunID()); item(again, "SHOW") != show {
				t.Fatal("judgments that were not confirmed as shown are lost", again)
			}
			after := reply(map[string]any{"item": show})
			if strings.Contains(after, "工作项 SHOW") {
				t.Fatal("the judgments are shown twice", after)
			}
			revision := strings.Contains(after, "工作项 REVISE")
			if revision != (decisions[0] == "REQUIREMENT") {
				t.Fatal("only a judgment on the requirement opens its revision", after)
			}
		})
	}
}
