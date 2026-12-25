package app_test

import (
	"bytes"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"testing"

	"formal-gates/internal/app"
	"formal-gates/internal/cli"
	"formal-gates/internal/engine/qa"
)

func TestWorkflowNextRetriesBlackboxByDisplayedNumber(t *testing.T) {
	f, _ := app.ValidationRetryFixture(t, validationAdmission(t))
	decision := retryFindingDecisions(t, f, 2)
	before := requireValidationProgress(t, f, decision)
	if len(decision.Work) != 1 || len(before.PendingAsks) != 1 || len(before.PendingAsks[0].Targets["retry_qa"]) != 2 {
		t.Fatal("expected a repair decision with two retry targets")
	}
	item := decision.Work[0].Item
	rejected := driveValidation(t, f, map[string]any{
		"item": item, "choice": "decline", "targets": []int{1},
	})
	if rejected.Acceptance != nil || len(rejected.Blocked) == 0 || len(rejected.Work) != 1 || rejected.Work[0].Item != item {
		t.Fatal("decline consumed a target from retry_qa", rejected)
	}
	command := func(name string, args ...string) string {
		t.Helper()
		var out, diagnostics bytes.Buffer
		base := []string{"workflow", name, "--root", f.Root(), "--run-id", f.RunID()}
		streams := cli.IO{Application: f.Dependencies(), Stdout: &out, Stderr: &diagnostics}
		if code := cli.Run("formal-gates", append(base, args...), streams); code != 0 {
			t.Fatalf("%s exit %d: %s", name, code, diagnostics.String())
		}
		return out.String()
	}
	shown := command("next")
	number := func(pattern string) int {
		t.Helper()
		match := regexp.MustCompile(pattern).FindStringSubmatch(shown)
		if match == nil {
			t.Fatalf("next does not show %s: %s", pattern, shown)
		}
		value, err := strconv.Atoi(match[1])
		if err != nil {
			t.Fatal(err)
		}
		return value
	}
	if strings.Count(shown, "可重试：") != 2 {
		t.Fatal("retry must number only the two QA targets", shown)
	}
	ask, blackbox := number(`待决定的问题 (\d+)（ask）`), number(`可重试：检查项 (\d+)：黑盒`)
	waivedGate, waivedCase := number(`豁免.*检查项 (\d+)：exit status zero`), number(`豁免.*检查项 (\d+)：第 2 条用例`)
	if blackbox != 1 || waivedGate+waivedCase != 3 {
		t.Fatal("the shown numbers do not match the two option lists", blackbox, waivedGate, waivedCase)
	}
	saved := filepath.Join(t.TempDir(), "retry.json")
	command("next", "--ask", strconv.Itoa(ask), "--choice", "retry_qa", "--validation-obligation", strconv.Itoa(blackbox), "--reason", "重试黑盒", "--save-candidate", saved)
	command("submit", "--confirmation", saved, "--conversation")
	after, err := f.Show()
	if err != nil || len(after.Validation.Waves) != 2 {
		t.Fatal("retry was not accepted", err)
	}
	original, retry := before.Validation.Waves[0], after.Validation.Waves[1]
	for id, target := range original.Targets {
		if target.Mode == qa.ReviewBlackbox {
			continue
		}
		if retained := retry.Targets[id]; retained == nil || retained.ResultAction != target.ResultAction {
			t.Fatal("retry changed an unselected result", id)
		}
	}
	for id, target := range retry.Targets {
		if target.Mode == qa.ReviewBlackbox && original.Targets[id] == nil {
			return
		}
	}
	t.Fatal("retry did not issue a new blackbox task")
}
