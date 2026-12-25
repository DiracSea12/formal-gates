package cli

import (
	"flag"
	"io"
	"reflect"
	"testing"

	"formal-gates/internal/app"
	"formal-gates/internal/engine/qa"
	"formal-gates/internal/engine/workflow"
)

func TestControlArgumentsPreserveAllSemanticFieldsAndSelectedPositions(t *testing.T) {
	fs := flag.NewFlagSet("control", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	a := registerNextArguments(fs)
	args := []string{
		"--request", "REQUEST_REQUIREMENT_CHANGE", "--ask", "2", "--choice", "proceed", "--reason", "保留 \"原文\"\n和空格  ",
		"--review", "4", "--candidate", "3", "--finding", "2", "--severity", "P2", "--severity-rationale", "可规避", "--invalidity", "wrong premise",
		"--classification", "meaning-changed", "--redo", "route", "--redo", "product-review", "--changed-item", "new output", "--changed-item", "new command",
		"--transitive-impact", "dependent caller", "--carry-reason", "unaffected UI",
		"--work", "2", "--work-disposition", "REDO", "--work-reason", "output changed", "--work", "1", "--work-disposition", "CARRY", "--work-reason", "unaffected",
		"--child", "2", "--child-route", "REDO", "--child-reason", "route changed", "--child-candidate", "REDO", "--child-receipt", "REDO",
		"--child-work", "1", "--child-work-disposition", "REDO", "--child-work-reason", "child output changed",
		"--child", "1", "--child-route", "CARRY", "--child-reason", "child unchanged", "--child-candidate", "CARRY", "--child-receipt", "CARRY",
		"--child-work", "2", "--child-work-disposition", "CARRY", "--child-work-reason", "second unchanged",
		"--child-work", "1", "--child-work-disposition", "CARRY", "--child-work-reason", "first unchanged",
		"--validation-kind", "DISPOSE", "--validation-mode", "blackbox", "--validation-category", "QA",
		"--validation-target", "3", "--validation-case", "2", "--validation-case", "1", "--validation-obligation", "4", "--validation-obligation", "2",
		"--validation-remedies", "retry", "--validation-remedies", "skip",
	}
	if err := fs.Parse(args); err != nil {
		t.Fatal(err)
	}
	actual, provided, err := a.input()
	expected := app.ControlInput{
		Request: workflow.ControlKind("REQUEST_REQUIREMENT_CHANGE"), Ask: 2, Choice: "proceed", Reason: "保留 \"原文\"\n和空格  ", Review: 4, Candidate: 3, Finding: 2, Severity: "P2", SeverityRationale: "可规避", Invalidity: "wrong premise",
		Requirement: &app.RequirementChangeInput{
			Classification: "meaning-changed", Redo: []string{"route", "product-review"},
			Impact: workflow.RequirementImpact{ChangedItems: []string{"new output", "new command"}, TransitiveImpacts: []string{"dependent caller"}, CarryReasons: []string{"unaffected UI"}},
			Work:   []app.WorkChoice{{Disposition: "CARRY", Reason: "unaffected"}, {Disposition: "REDO", Reason: "output changed"}},
			Children: []app.ChildChoice{
				{Receipt: "CARRY", Candidate: "CARRY", Route: "CARRY", Reason: "child unchanged", Work: []app.WorkChoice{{Disposition: "CARRY", Reason: "first unchanged"}, {Disposition: "CARRY", Reason: "second unchanged"}}},
				{Receipt: "REDO", Candidate: "REDO", Route: "REDO", Reason: "route changed", Work: []app.WorkChoice{{Disposition: "REDO", Reason: "child output changed"}}},
			},
		},
		Validation: &app.ValidationControlInput{Kind: "DISPOSE", Mode: qa.ReviewKind("blackbox"), Category: "QA", Target: 3, Cases: []int{2, 1}, TargetPositions: []int{4, 2}, Remedies: []string{"retry", "skip"}},
	}
	if err != nil || !provided || !reflect.DeepEqual(actual, expected) {
		t.Fatalf("all semantic fields must retain their values and own selected positions: provided=%v err=%v\nactual=%#v\nexpected=%#v", provided, err, actual, expected)
	}
}

func TestControlArgumentsRejectChoicesOwnedByConfigurationAndPlan(t *testing.T) {
	for _, flagName := range []string{"--execution-node", "--platform", "--model", "--effort", "--configuration", "--flow-node", "--qa-mode", "--enabled", "--gate", "--all-gates", "--no-gates", "--parallel", "--owner"} {
		fs := flag.NewFlagSet("execution selection", flag.ContinueOnError)
		fs.SetOutput(io.Discard)
		registerControlArguments(fs)
		if err := fs.Parse([]string{flagName, "development"}); err == nil {
			t.Fatal("workflow control accepted a choice owned by configuration or plan", flagName)
		}
	}
}

func TestControlArgumentsDistinguishAbsentAndExplicitEmptyFields(t *testing.T) {
	for _, test := range []struct {
		args     []string
		provided bool
		input    app.ControlInput
	}{
		{args: []string{"--root", "somewhere"}},
		{args: []string{"--reason", ""}, provided: true},
		{args: []string{"--node", "3"}, provided: true, input: app.ControlInput{Request: workflow.ControlContinueNode, Node: 3}},
		{args: []string{"--classification", ""}, provided: true, input: app.ControlInput{Requirement: &app.RequirementChangeInput{}}},
		{args: []string{"--validation-kind", ""}, provided: true, input: app.ControlInput{Validation: &app.ValidationControlInput{}}},
		{args: []string{"--ask", "1", "--choice", "DISMISS"}, provided: true, input: app.ControlInput{Ask: 1, Choice: "DISMISS"}},
	} {
		fs := flag.NewFlagSet("control", flag.ContinueOnError)
		fs.String("root", "", "root")
		a := registerControlArguments(fs)
		if err := fs.Parse(test.args); err != nil {
			t.Fatal(err)
		}
		input, provided, err := a.input()
		if err != nil || provided != test.provided || !reflect.DeepEqual(input, test.input) {
			t.Fatalf("%v: input=%#v provided=%v err=%v", test.args, input, provided, err)
		}
	}
}

func TestControlArgumentsRejectUnselectedFieldsAndMissingPositions(t *testing.T) {
	for _, args := range [][]string{
		{"--work-disposition", "CARRY"}, {"--work-reason", "unaffected"},
		{"--child-work", "1"}, {"--child-receipt", "CARRY"}, {"--child-candidate", "CARRY"}, {"--child-route", "CARRY"}, {"--child-reason", "unaffected"},
		{"--child-work-disposition", "CARRY"}, {"--child-work-reason", "unaffected"},
		{"--child", "1", "--child-work", "1", "--child", "2", "--child-work-reason", "must select this child's work"},
		{"--child", "2"},
		{"--work", "0"}, {"--child", "not-a-number"}, {"--gate", "missing-number"}, {"--validation-case", "missing-number"},
	} {
		fs := flag.NewFlagSet("control", flag.ContinueOnError)
		fs.SetOutput(io.Discard)
		a := registerControlArguments(fs)
		err := fs.Parse(args)
		if err == nil {
			_, _, err = a.input()
		}
		if err == nil {
			t.Fatal("unselected field or missing current position accepted", args)
		}
	}
}

// A named work position states only a deviation; the others keep the
// program's disposition.
func TestControlArgumentsKeepUnnamedWorkPositions(t *testing.T) {
	fs := flag.NewFlagSet("requirement work", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	arguments := registerControlArguments(fs)
	if err := fs.Parse([]string{"--work", "2", "--work-disposition", "REDO", "--work-reason", "the user asked to redo it"}); err != nil {
		t.Fatal(err)
	}
	input, _, err := arguments.input()
	if err != nil || input.Requirement == nil || !reflect.DeepEqual(input.Requirement.Work, []app.WorkChoice{{}, {Disposition: "REDO", Reason: "the user asked to redo it"}}) {
		t.Fatalf("deviation lost its position: %+v %v", input.Requirement, err)
	}
}
