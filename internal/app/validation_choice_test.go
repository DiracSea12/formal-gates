package app

import (
	"slices"
	"testing"

	"formal-gates/internal/engine/workflow"
	"formal-gates/internal/host"
)

func TestValidationChoiceBindsOnlyTheOfferedTarget(t *testing.T) {
	d := postwaveRepairOffer(t)
	ask := d.validationAsk("REPAIR")
	if len(ask.Validation.Obligations) < 2 {
		t.Fatal("the fixture offers no choice between problems", ask.Validation.Obligations)
	}
	waived := ask.Validation.Obligations[:1]
	for _, channel := range []DecisionChannel{DecisionTerminal, DecisionNativeForm} {
		group, err := d.f.PrepareControlDecisionGroup(d.run, nil, channel)
		if err != nil || len(group) != 1 || !slices.Equal(group[0].Options, ask.Options) {
			t.Fatal("ready validation missing its original choices", channel, len(group), err)
		}
		preview := group[0].Preview
		if preview.Event.Decide == nil || string(preview.Event.Decide.Request) != ask.RequestID ||
			preview.Event.Decide.Choice != "" || preview.Input.Choice != "" || preview.Event.Decide.Validation != nil {
			t.Fatal("preview made a decision before the user chose", preview.Event.Decide)
		}
	}
	input := ControlInput{Ask: askPosition(t, d.run, workflow.ControlValidation), Choice: "waive", Reason: "用户说明", Validation: &ValidationControlInput{Obligations: waived}}
	if err := openIndependentAbortAsk(d.f); err != nil {
		t.Fatal(err)
	}
	candidate, err := d.f.PrepareControlDecisions(d.run, []ControlInput{input})
	if err != nil {
		t.Fatal(err)
	}
	if decision := candidate.Event.Decide; decision.Validation == nil || decision.Validation.Digest != ask.Validation.Digest || !slices.Equal(decision.Validation.Obligations, waived) {
		t.Fatal("selected operation lost its exact scope", decision.Validation)
	}
	if current, err := d.f.engine.Load(); err != nil || current.Revision <= candidate.Run.Revision {
		t.Fatal("no independent progress reached the run before the answer", err)
	}
	restored := candidate.ForPersistence()
	if len(restored.Run.Validation.Waves) != 0 {
		t.Fatal("archived a whole wave with the decision")
	}
	if _, err := d.f.UserControlPreview(&restored); err != nil {
		t.Fatal(err)
	}
	if !slices.ContainsFunc(restored.Run.Validation.Waves, func(wave workflow.ValidationWave) bool { return wave.ID == ask.Validation.Binding.WaveID }) {
		t.Fatal("the original wave was not restored for display")
	}
	if _, d.run, err = d.f.SubmitUserControl(host.Call{}, candidate, func(any) error { return nil }); err != nil {
		t.Fatal(err)
	}
	d.drive()
	if current := d.validationAsk("REPAIR"); !slices.Equal(current.Validation.Obligations, ask.Validation.Obligations[1:]) {
		t.Fatal("the waiver settled more or less than its problem", current.Validation.Obligations)
	}
}

func TestValidationQuestionNeedsAnUnambiguousScope(t *testing.T) {
	ask := PendingAskFace{Targets: map[workflow.AskOptionID][]string{"waive": {"problem-a", "problem-b"}, "retry_qa": {"blackbox", "whitebox"}}}
	for _, choice := range []workflow.AskOptionID{"waive", "retry_qa"} {
		if _, err := ask.validationTargets(choice, nil); err == nil {
			t.Fatal("guessed a target", choice)
		}
	}
	if _, err := ask.validationTargets("retry_qa", &ValidationControlInput{Obligations: []string{"problem-a"}}); err == nil {
		t.Fatal("a repair problem was used as a QA target")
	}
	scope, err := ask.validationTargets("retry_qa", &ValidationControlInput{Obligations: []string{"whitebox"}})
	if err != nil || !slices.Equal(scope, []string{"whitebox"}) {
		t.Fatal("selection lost its QA target", scope, err)
	}
	scope, err = ask.validationTargets("retry_qa", &ValidationControlInput{TargetPositions: []int{2, 1}})
	if err != nil || !slices.Equal(scope, []string{"whitebox", "blackbox"}) {
		t.Fatal("target numbers did not select the original identifiers in order", scope, err)
	}
	for _, positions := range [][]int{{1, 1}, {3}} {
		if _, err := ask.validationTargets("retry_qa", &ValidationControlInput{TargetPositions: positions}); err == nil {
			t.Fatal("accepted an invalid selection", positions)
		}
	}
}
