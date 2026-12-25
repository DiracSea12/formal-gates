package app_test

import (
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"

	"formal-gates/internal/app"
	"formal-gates/internal/engine/plan"
	"formal-gates/internal/engine/workflow"
	"formal-gates/internal/host"
)

// A note beside the plan decision is read before development starts. Development
// then starts from the plan the user chose, or from the draft edited to what the
// note asks, without another review or question. Without a note there is no such step.
func TestDriveAnswersTheNoteOnThePlan(t *testing.T) {
	admission := validationAdmission(t)
	const note = "先做共用规则"
	type plans struct{ draft, proposal, edited *plan.GranularityReview }
	for _, test := range []struct {
		name, choice, note string
		edit, planChanged  bool
		want               func(plans) *plan.GranularityReview
	}{
		{"adopted without a note", "CONFIRM", "", false, false, func(p plans) *plan.GranularityReview { return p.proposal }},
		{"adopted, note unrelated to the plan", "CONFIRM", note, false, false, func(p plans) *plan.GranularityReview { return p.proposal }},
		{"declined, note unrelated to the plan", "DISMISS", note, false, false, func(p plans) *plan.GranularityReview { return p.draft }},
		{"note asks for another plan", "CONFIRM", note, true, true, func(p plans) *plan.GranularityReview { return p.edited }},
		{"note asks for the draft", "CONFIRM", note, false, true, func(p plans) *plan.GranularityReview { return p.draft }},
	} {
		t.Run(test.name, func(t *testing.T) {
			f, draft, proposal := app.PlanDecisionFixture(t, admission)
			request := decideProposedPlan(t, f, test.choice, test.note)
			view := driveValidation(t, f, nil)
			expected := plans{draft: draft, proposal: proposal}
			if test.note != "" {
				if revisionState(t, f).AcceptedPlan != nil || len(view.Work) != 1 || view.Work[0].Kind != "REVISE" || !slices.Equal(view.Work[0].Notes.Notes, []string{test.note}) {
					t.Fatal("the note was not handed over before development", view)
				}
				chosen, other := proposal, draft
				if test.choice == "DISMISS" {
					chosen, other = draft, proposal
				}
				if revision := view.Work[0].Plan; revision == nil || !reflect.DeepEqual(revision.Adopted, chosen) || !reflect.DeepEqual(revision.Declined, other) {
					t.Fatal("the item does not carry the chosen plan and the other one", revision)
				}
				item := view.Work[0].Item
				answer := map[string]any{"planChanged": test.planChanged}
				if test.edit {
					expected.edited = editPlanDraft(t, f)
					refused := driveValidation(t, f, map[string]any{"item": item, "findings": []any{map[string]any{"planChanged": false}}})
					if len(refused.Work) != 1 || refused.Work[0].Item != item || !refused.blocked("planChanged 须填 true") {
						t.Fatal("an edited plan was dropped without a word", refused)
					}
				}
				if test.planChanged {
					answer["change"] = "按用户的说明改好计划"
				}
				view = driveValidation(t, f, map[string]any{"item": item, "findings": []any{answer}})
			}
			run, err := f.Show()
			if err != nil || len(run.PendingAsks) != 0 || len(run.PendingActions) == 0 && len(run.AdapterIntents) == 0 {
				t.Fatal("the decided plan was asked again or did not start development", err, view)
			}
			accepted := revisionState(t, f).AcceptedPlan
			if want := test.want(expected); accepted == nil || !strings.HasSuffix(request, accepted.SourceAction) || !reflect.DeepEqual(accepted.Contracts[accepted.Current].Proposal, want) {
				t.Fatalf("development started from another plan: %+v, want %+v", accepted, want)
			}
			for _, review := range run.Review.Actions {
				if review.Completed != 1 {
					t.Fatal("the plan change repeated a review", review)
				}
			}
		})
	}
}

// A finding the user adopts may add an acceptance condition. The review is not
// repeated, so development starts from the plan revised with the finding and the
// proposal it answers is not offered again. It is the same for the first plan and
// for one made after development started.
func TestDriveKeepsThePlanRevisedForAnAdoptedFinding(t *testing.T) {
	for name, replanned := range map[string]bool{"first plan": false, "replanned": true} {
		t.Run(name, func(t *testing.T) {
			f := app.AdoptedPlanFindingFixture(t, validationAdmission(t), replanned)
			path := filepath.Join(f.Root(), "requirements.md")
			edit := func(old, replacement string) string {
				t.Helper()
				body, err := os.ReadFile(path)
				if err != nil || !strings.Contains(string(body), old) {
					t.Fatal("the requirement file lost the text to edit", old, err)
				}
				text := strings.Replace(string(body), old, replacement, 1)
				if err := os.WriteFile(path, []byte(text), 0600); err != nil {
					t.Fatal(err)
				}
				return text
			}
			revise := func(item string, planChanged bool) validationResponse {
				t.Helper()
				return driveValidation(t, f, map[string]any{"item": item, "findings": []any{
					map[string]any{"change": "新增 AC-002", "meaningChanged": true, "meaning": "空输入须拒绝", "points": []string{"AC-002"}},
					map[string]any{"change": "命令单元负责 AC-002", "planChanged": planChanged},
				}})
			}
			view := driveValidation(t, f, nil)
			if len(view.Work) != 1 || view.Work[0].Kind != "REVISE" || view.Work[0].Plan == nil {
				t.Fatal("the adopted finding was not handed over with the plan", view)
			}
			item, before := view.Work[0].Item, revisionState(t, f).AcceptedPlan
			reviewed, err := f.Show()
			if err != nil {
				t.Fatal(err)
			}
			edit("错误输入拒绝。\n", "错误输入拒绝。\n- AC-002：空输入拒绝。\n")

			// The plan has to cover the new condition; until then the same item stays.
			refused := revise(item, false)
			for _, response := range []validationResponse{refused, driveValidation(t, f, nil)} {
				if len(response.Work) != 1 || response.Work[0].Kind != "REVISE" || response.Work[0].Item != item || !reflect.DeepEqual(revisionState(t, f).AcceptedPlan, before) {
					t.Fatal("a plan that omits the new condition did not return for its revision", response)
				}
			}
			if !refused.blocked("AC-002") || !refused.blocked("开发计划草案") {
				t.Fatal("the refusal does not say what the plan has to cover", refused.Blocked)
			}

			want, err := workflow.ParseDevelopmentPlan(edit(`"requirementPoints":["AC-001"]`, `"requirementPoints":["AC-001","AC-002"]`))
			if err != nil {
				t.Fatal(err)
			}
			accepted := revise(item, true)
			run, err := f.Show()
			if err != nil || accepted.Acceptance == nil || run.Review.PlanProposal != nil || len(run.PendingAsks) != 0 {
				t.Fatal("the revised plan was asked again", err, accepted.Blocked, run.Review.PlanProposal)
			}
			if plan := revisionState(t, f).AcceptedPlan; plan == nil || !reflect.DeepEqual(plan.Contracts[plan.Current].Proposal, want) {
				t.Fatalf("development did not start from the revised plan: %+v", plan)
			}
			developing := false
			for _, input := range run.ValidationInputs {
				developing = developing || input.Development != nil && slices.Contains(input.Development.Batch.RequirementPoints, "AC-002")
			}
			if !developing {
				t.Fatal("no developer received the new condition", run.ValidationInputs)
			}
			for i, review := range run.Review.Actions {
				if review.Completed != reviewed.Review.Actions[i].Completed || review.EffectiveStatus != reviewed.Review.Actions[i].EffectiveStatus {
					t.Fatal("the adopted finding repeated a review", review)
				}
			}
		})
	}
}

// decideProposedPlan submits the user's window with the plan decision and its
// note, and returns the request it answers.
func decideProposedPlan(t *testing.T, f *app.Application, choice, note string) string {
	t.Helper()
	run, err := f.Show()
	if err != nil {
		t.Fatal(err)
	}
	index := slices.IndexFunc(run.PendingAsks, func(ask app.PendingAskFace) bool { return ask.RequestID == run.Review.PlanProposal.Request })
	candidate, err := f.PrepareControlDecisions(run, []app.ControlInput{{Ask: index + 1, Choice: choice, Reason: note}})
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err := f.SubmitUserControl(host.Call{}, candidate, func(any) error { return nil }); err != nil {
		t.Fatal(err)
	}
	return run.Review.PlanProposal.Request
}

// editPlanDraft edits the draft in the requirement file and returns the plan it holds.
func editPlanDraft(t *testing.T, f *app.Application) *plan.GranularityReview {
	t.Helper()
	path := filepath.Join(f.Root(), "requirements.md")
	body, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	text := strings.Replace(string(body), "Command accepts valid input and rejects invalid input", "Shared input rules used by the command", 1)
	if text == string(body) {
		t.Fatal("the requirement file has no draft to edit")
	}
	if err := os.WriteFile(path, []byte(text), 0600); err != nil {
		t.Fatal(err)
	}
	edited, err := workflow.ParseDevelopmentPlan(text)
	if err != nil {
		t.Fatal(err)
	}
	return edited
}
