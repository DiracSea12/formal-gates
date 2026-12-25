package cli

import (
	"context"
	"encoding/json"
	"io"
	"slices"
	"strings"
	"testing"

	"formal-gates/internal/app"
	"formal-gates/internal/engine/review"
	"formal-gates/internal/engine/testkit"
	"formal-gates/internal/engine/workflow"
	"formal-gates/internal/harness"
	"formal-gates/internal/host"
)

type zcodeFormStep struct {
	question string // text the page must show
	labels   []string
	answer   string
}

// zcodeNativeForm shows each form in ZCode, over the real tool connection, and
// answers its pages in the order of steps.
func zcodeNativeForm(t *testing.T, steps []zcodeFormStep, pages *int) func(any) error {
	return func(value any) (formErr error) {
		testkit.HostForms(t, "zcode", map[string]any{"elicitation": map[string]any{"form": map[string]any{}}}, func(in io.Reader, out io.Writer) {
			harness.ServeToolsWithContext(context.Background(), in, out, io.Discard, nil, func(_ context.Context, _ string, _ json.RawMessage, confirm func(any) error, _ json.RawMessage) (any, error) {
				formErr = confirm(value)
				return nil, formErr
			}, nil, nil)
		}, func(_ string, params map[string]any) map[string]any {
			return testkit.AnswerZCodeForm(params, func(page testkit.ZCodeFormPage) (string, string) {
				*pages++
				if *pages > len(steps) {
					t.Errorf("page %d is not needed: %+v", *pages, page)
					return "", "cancel"
				}
				step := steps[*pages-1]
				if !strings.Contains(page.Question, step.question) || !slices.Equal(page.Labels(), step.labels) {
					t.Errorf("page %d shows %+v, want %q with %q", *pages, page, step.question, step.labels)
				}
				return step.answer, ""
			})
		})
		return formErr
	}
}

func TestPagedHostSettlesFindings(t *testing.T) {
	if testkit.RunNativePackageTest(t) {
		return
	}
	lost := review.Finding{Title: "取消后丢失意见", Severity: "P2", Message: "The cancellation example is missing.", ActualError: "取消后意见未保留。", SuggestedChange: "保留原待办。"}
	record := review.Finding{Title: "缺少运行记录", Severity: "P2", Message: "The run record is missing.", ActualError: "找不到运行记录。", SuggestedChange: "补上运行记录。"}
	quick := []string{"采纳第 1、2 项", "都不采纳", "逐项选择或写说明"}
	item, single, blank := []string{"采纳", "不采纳"}, []string{"采纳", "不采纳", "选择并写说明"}, []string{"不填写"}
	for _, example := range []struct {
		name     string
		findings []review.Finding
		invalid  bool // the main agent found the last finding invalid
		steps    []zcodeFormStep
		want     []string
		note     string
	}{
		{name: "defaults in one click", findings: []review.Finding{lost, record},
			steps: []zcodeFormStep{{"第2项：缺少运行记录", quick, quick[0]}}, want: []string{"CONFIRM", "CONFIRM"}},
		{name: "none in one click", findings: []review.Finding{lost, record},
			steps: []zcodeFormStep{{"第1项：取消后丢失意见", quick, quick[1]}}, want: []string{"DISMISS", "DISMISS"}},
		{name: "defaults leave out the invalid finding", findings: []review.Finding{lost, record}, invalid: true,
			steps: []zcodeFormStep{{"第2项：缺少运行记录（默认不采纳）", []string{"采纳第 1 项，不采纳第 2 项", quick[1], quick[2]}, "采纳第 1 项，不采纳第 2 项"}}, want: []string{"CONFIRM", "DISMISS"}},
		{name: "one by one with a note", findings: []review.Finding{lost, record},
			steps: []zcodeFormStep{{"处置审查意见", quick, quick[2]}, {"第1项：取消后丢失意见", item, "不采纳"}, {"第2项：缺少运行记录", item, "采纳"}, {"说明（选填）", blank, "第一项留到下轮"}},
			want:  []string{"DISMISS", "CONFIRM"}, note: "第一项留到下轮"},
		{name: "text on the first page is a note", findings: []review.Finding{lost, record},
			steps: []zcodeFormStep{{"处置审查意见", quick, "记录要写清路径"}, {"第1项：取消后丢失意见", item, "采纳"}, {"第2项：缺少运行记录", item, "采纳"}},
			want:  []string{"CONFIRM", "CONFIRM"}, note: "记录要写清路径"},
		{name: "text on an item page is a note", findings: []review.Finding{lost, record},
			steps: []zcodeFormStep{{"处置审查意见", quick, quick[2]}, {"第1项：取消后丢失意见", item, "先保留待办"}, {"说明已记下", item, "采纳"}, {"第2项：缺少运行记录", item, "不采纳"}},
			want:  []string{"CONFIRM", "DISMISS"}, note: "先保留待办"},
		{name: "single finding in one click", findings: []review.Finding{lost},
			steps: []zcodeFormStep{{"第1项：取消后丢失意见", single, "采纳"}}, want: []string{"CONFIRM"}},
		{name: "text on a single finding", findings: []review.Finding{lost},
			steps: []zcodeFormStep{{"第1项：取消后丢失意见", single, "只改示例"}, {"第1项：取消后丢失意见", item, "采纳"}}, want: []string{"CONFIRM"}, note: "只改示例"},
	} {
		t.Run(example.name, func(t *testing.T) {
			root, f, _, verification := terminalReviewSource(t, false, false, startReviewCodeModeRun, example.findings)
			if example.invalid {
				judged := *verification.Input.ReviewVerification
				judged.Findings = []workflow.ReviewFindingVerification{{Valid: true, Reason: "复现了取消后丢失意见"}, {Reason: "记录已在清单中"}}
				var err error
				if verification, err = f.PrepareControl(app.ControlInput{ReviewVerification: &judged}); err != nil {
					t.Fatal(err)
				}
			}
			_, run, err := f.SubmitControl(host.Call{}, verification, nil)
			if err != nil {
				t.Fatal(err)
			}
			streams := reviewPresentedCaller(t, run)
			streams.replyRoot, streams.userReply = root, &workflowUserReply{}
			pages := 0
			streams.nativeForm = zcodeNativeForm(t, example.steps, &pages)
			displayReviewFixture(t, &streams, f, run)
			changed, err := confirmPendingWorkflowDecisions(streams, f, run)
			if err != nil || !changed || pages != len(example.steps) {
				t.Fatal("the findings were not settled by the expected pages", changed, err, pages)
			}
			after, err := f.Show()
			if err != nil {
				t.Fatal(err)
			}
			for index, finding := range after.Review.Actions[0].Candidates[0].Findings {
				if finding.EffectiveDecision != example.want[index] {
					t.Errorf("finding %d was settled as %s, want %s", index+1, finding.EffectiveDecision, example.want[index])
				}
			}
			for _, ask := range run.PendingAsks {
				decision, err := recordedUserDecision(f, ask.RequestID)
				if err != nil || decision == nil || decision.UserInput == nil || decision.UserInput.Text != example.note || decision.UserInput.ContentDigest == "" {
					t.Error("the user's own reply was not recorded", decision, err)
				}
			}
		})
	}
}

func TestPagedHostSettlesFindingsBesideAnotherDecision(t *testing.T) {
	if testkit.RunNativePackageTest(t) {
		return
	}
	_, f, run, streams := mixedDecisionFixture(t)
	pages := 0
	abort := run.PendingAsks[askIndex(t, run, workflow.ControlAbort)-1]
	labels := []string{abort.Options[0].Label, abort.Options[1].Label}
	streams.nativeForm = zcodeNativeForm(t, []zcodeFormStep{
		{"处置审查意见", []string{"采纳第 1、2 项", "都不采纳", "逐项选择或写说明"}, "都不采纳"},
		{"第 3/3 项", labels, "继续做完"},
		{"说明已记下", labels, labels[1]},
	}, &pages)
	if changed, err := submitSelectedWorkflowGroup(t, streams, f, run, workflow.ControlAbort); err != nil || !changed || pages != 3 {
		t.Fatal("the group was not settled at once", changed, err, pages)
	}
	after, err := f.Show()
	if err != nil || len(after.PendingAsks) != 0 {
		t.Fatal("a decision remained", after.PendingAsks, err)
	}
	for _, ask := range run.PendingAsks {
		if decision, err := recordedUserDecision(f, ask.RequestID); err != nil || decision == nil || decision.UserInput == nil || decision.UserInput.Text != "继续做完" {
			t.Fatal("the shared note was lost", decision, err)
		}
	}
}
