package app_test

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"formal-gates/internal/app"
	"formal-gates/internal/engine/workflow"
	"formal-gates/internal/host"
)

type revisionAnswer struct {
	Change         string   `json:"change"`
	MeaningChanged *bool    `json:"meaningChanged,omitempty"`
	Meaning        string   `json:"meaning,omitempty"`
	Points         []string `json:"points,omitempty"`
}

func revisedAnswer(changed bool) revisionAnswer {
	answer := revisionAnswer{Change: "验收条件写明错误输入的结果", MeaningChanged: &changed}
	if changed {
		answer.Meaning, answer.Points = "错误输入须以退出码 1 结束", []string{"AC-001"}
	}
	return answer
}

// answerRevision edits the requirement file for the only REVISE item, returns
// the answer through drive and confirms it: in conversation, or in the user's
// own window when the revision discards finished work.
func answerRevision(t *testing.T, f *app.Application, item validationWork, changed bool) *workflow.RequirementDecisionPackage {
	t.Helper()
	path := filepath.Join(f.Root(), "requirements.md")
	body, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(strings.Replace(string(body), "错误输入拒绝。", "错误输入以退出码 1 拒绝。", 1)), 0600); err != nil {
		t.Fatal(err)
	}
	prepared := driveValidation(t, f, map[string]any{"item": item.Item, "findings": []revisionAnswer{revisedAnswer(changed)}})
	if len(prepared.Work) != 1 || prepared.Work[0].Kind != "DECISION" {
		t.Fatal("the user was not asked to confirm the prepared revision", prepared)
	}
	question := prepared.Work[0]
	if changed {
		if len(question.Options) != 0 || !strings.Contains(question.Message, "专用窗口") {
			t.Fatal("discarding finished work was offered in conversation", question)
		}
		run, err := f.Show()
		if err != nil {
			t.Fatal(err)
		}
		group, err := f.PendingDecisions(run, app.DecisionNativeForm, nil)
		if err != nil || group.Revision == nil {
			t.Fatal("the window lost the prepared revision", err)
		}
		if _, _, err := f.SubmitUserControl(host.Call{}, *group.Revision, func(any) error { return nil }); err != nil {
			t.Fatal(err)
		}
		driveValidation(t, f, nil)
	} else {
		if len(question.Options) != 1 || question.Options[0].Choice != "proceed" {
			t.Fatal("the revision was not offered in conversation", question)
		}
		accepted := driveValidation(t, f, map[string]any{"item": question.Item, "choice": "proceed", "reason": "按此修订"})
		if accepted.Acceptance == nil || accepted.Acceptance.Status != "ACCEPTED" {
			t.Fatal("the confirmed revision was not adopted", accepted)
		}
	}
	run, err := f.Show()
	if err != nil || run.PendingRequirementAsk != nil {
		t.Fatal("the adopted revision is still pending", err)
	}
	snapshot := revisionState(t, f)
	return snapshot.PendingAsks[snapshot.RequirementRevisions[len(snapshot.RequirementRevisions)-1].RequestID].Package
}

// Development repeats after a validation decision to revise the requirement
// only when the revision changes the meaning it implements.
func TestDriveRevisesRequirementAfterValidationDecision(t *testing.T) {
	admission := validationAdmission(t)
	for _, changed := range []bool{false, true} {
		t.Run(map[bool]string{false: "wording", true: "meaning"}[changed], func(t *testing.T) {
			f, question := validationRemedies(t, admission, true)
			choice := ""
			for _, option := range question.Options {
				if option.Choice == "requirement" || option.Choice == "REQUEST_REQUIREMENT_CHANGE" {
					choice = option.Choice
				}
			}
			if !strings.Contains(question.Message, "把用户的原话填进 reason") {
				t.Error("the main agent is not told to pass on the requested change", question.Message)
			}
			view := driveValidation(t, f, map[string]any{"item": question.Item, "choice": choice, "reason": "写明错误输入的退出码"})
			if len(view.Work) != 1 || view.Work[0].Kind != "REVISE" || !strings.Contains(view.Work[0].Text, "用户的要求（request）：写明错误输入的退出码\n") || strings.Contains(view.Work[0].Text, "仅供参考") {
				t.Fatal("the user's request was not handed over as a revision", view)
			}
			item := view.Work[0]
			untouched := driveValidation(t, f, map[string]any{"item": item.Item, "findings": []revisionAnswer{revisedAnswer(changed)}})
			if len(untouched.Work) != 1 || untouched.Work[0].Item != item.Item || !untouched.blocked("还没有改动") {
				t.Fatal("an unedited requirement was submitted", untouched)
			}
			before := revisionState(t, f)
			pkg := answerRevision(t, f, item, changed)
			want := workflow.RequirementWorkCarry
			if changed {
				want = workflow.RequirementWorkRedo
			}
			developed := 0
			for _, work := range pkg.WorkDecisions {
				result, found := before.Results[work.Work.ActionID]
				if !found || result.Validation == nil || result.Validation.Development == nil {
					continue
				}
				developed++
				if work.Disposition != want {
					t.Fatal("completed development has the wrong disposition", work)
				}
			}
			if developed == 0 {
				t.Fatal("the completed development was not decided", pkg.WorkDecisions)
			}
		})
	}
}

// Each slice of a revised split requirement keeps or repeats its own delivery
// by the points it implements, including one already in the mainline.
func TestDriveRevisionDerivesEverySliceDisposition(t *testing.T) {
	admission := validationAdmission(t)
	for _, changed := range []bool{false, true} {
		t.Run(map[bool]string{false: "wording", true: "meaning"}[changed], func(t *testing.T) {
			f := app.SplitRevisionFixture(t, admission)
			view := driveValidation(t, f, nil)
			if len(view.Work) != 1 || view.Work[0].Kind != "REVISE" {
				t.Fatal("the requested revision was not handed over", view)
			}
			pkg := answerRevision(t, f, view.Work[0], changed)
			if len(pkg.Children) != 3 {
				t.Fatal("the revision omitted a slice", pkg.Children)
			}
			for _, child := range pkg.Children {
				want := workflow.RequirementWorkCarry
				if changed && child.SliceID == "core" {
					want = workflow.RequirementWorkRedo
				}
				if child.RouteDisposition != want || child.ReceiptDigest != "" && child.ReceiptDisposition != want || child.EnteredMainline != (child.SliceID == "core") {
					t.Fatal("slice disposition differs from its own requirement points", child)
				}
				if child.SliceID == "core" && child.ReceiptDigest == "" {
					t.Fatal("the delivered slice lost its receipt", child)
				}
			}
		})
	}
}

func revisionState(t *testing.T, f *app.Application) *workflow.State {
	t.Helper()
	body, err := os.ReadFile(filepath.Join(f.Root(), app.EngineNamespace, f.RunID(), "state.json"))
	if err != nil {
		t.Fatal(err)
	}
	var document struct{ Content workflow.State }
	if err := json.Unmarshal(body, &document); err != nil {
		t.Fatal(err)
	}
	return &document.Content
}
