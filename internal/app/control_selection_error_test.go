package app

import (
	"reflect"
	"strings"
	"testing"
)

func TestControlSelectionExplainsMissingAndStaleChoices(t *testing.T) {
	for _, check := range []struct {
		name  string
		input ControlInput
		want  []string
	}{
		{"requirement request omitted", ControlInput{Requirement: &RequirementChangeInput{}}, []string{"当前没有可选择的待决定事项", "--request REQUEST_REQUIREMENT_CHANGE"}},
		{"no pending question", ControlInput{Ask: 1, Choice: "proceed"}, []string{"当前没有可选择的待决定事项", "workflow next"}},
	} {
		t.Run(check.name, func(t *testing.T) {
			_, err := (&Application{}).prepareControl(check.input, Run{})
			if err == nil {
				t.Fatal("missing question was accepted")
			}
			t.Log(err)
			for _, want := range check.want {
				if !strings.Contains(err.Error(), want) {
					t.Fatalf("missing cause or next step %q: %v", want, err)
				}
			}
		})
	}
	for _, number := range []int{0, -1, 3} {
		_, err := position([]string{"first", "second"}, number, "Ask")
		if err == nil || strings.Contains(err.Error(), "outside the current") || !strings.Contains(err.Error(), "workflow next") {
			t.Fatal("invalid question number has no readable recovery", err)
		}
	}
	value, err := position([]string{"first", "second"}, 2, "Ask")
	if err != nil || value != "second" {
		t.Fatal("valid selection changed", value, err)
	}
}

func TestCurrentControlSelectionExplainsMissingQuestionWithoutWriting(t *testing.T) {
	requireEndToEnd(t)
	d := newValidationDriver(t)
	before := installationFiles(t, d.f.stateDir)
	input := ControlInput{Requirement: &RequirementChangeInput{}}
	for _, prepare := range []func(ControlInput) (ControlCandidate, error){d.f.PrepareControl, d.f.PrepareCurrentControl} {
		_, err := prepare(input)
		if err == nil || !strings.Contains(err.Error(), "当前没有可选择的待决定事项") || !strings.Contains(err.Error(), "--request REQUEST_REQUIREMENT_CHANGE") {
			t.Fatal("public preparation did not explain the missing request", err)
		}
	}
	if !reflect.DeepEqual(before, installationFiles(t, d.f.stateDir)) {
		t.Fatal("invalid selection wrote workflow state")
	}
}
