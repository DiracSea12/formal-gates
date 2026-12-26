package cli

import (
	"encoding/json"
	"flag"
	"fmt"
	"maps"
	"slices"
	"strconv"
	"strings"

	"formal-gates/internal/app"
	"formal-gates/internal/engine/qa"
	"formal-gates/internal/engine/workflow"
	"formal-gates/internal/jsondoc"
)

// Only semantic choices belong to the host tool. The CLI also accepts local
// files and exact run identities which the host must resolve for itself.
var controlFieldNames = slices.Sorted(maps.Keys(registerNextArguments(flag.NewFlagSet("workflow next", flag.ContinueOnError)).groups))

func (call *toolCall) nextCommand(raw json.RawMessage) (confirmationCommand, error) {
	var input struct {
		Root   string `json:"root"`
		Run    *int   `json:"run"`
		Fields []struct {
			Name  string  `json:"name"`
			Value *string `json:"value"`
		} `json:"fields"`
	}
	if err := jsondoc.StrictDecode(raw, &input); err != nil {
		return confirmationCommand{}, err
	}
	root, err := call.root(input.Root)
	if err != nil {
		return confirmationCommand{}, err
	}
	args := []string{"--root", root}
	if input.Run != nil {
		if *input.Run < 1 {
			return confirmationCommand{}, fmt.Errorf("select an original run position")
		}
		args = append(args, "--run", strconv.Itoa(*input.Run))
	}
	for _, field := range input.Fields {
		if !slices.Contains(controlFieldNames, field.Name) || field.Value == nil {
			return confirmationCommand{}, fmt.Errorf("workflow_next requires an ordered semantic name and value, got %q", field.Name)
		}
		args = append(args, "--"+field.Name+"="+*field.Value)
	}
	return confirmationCommand{args, runWorkflowNext}, nil
}

type controlChildArguments struct {
	choice app.ChildChoice
	work   map[int]*app.WorkChoice
}

type controlArguments struct {
	fs                *flag.FlagSet
	groups            map[string]string
	value             app.ControlInput
	requirement       app.RequirementChangeInput
	validation        app.ValidationControlInput
	request           string
	validationMode    string
	redo              stringListFlag
	changedItems      stringListFlag
	transitiveImpact  stringListFlag
	carryReasons      stringListFlag
	cases             stringListFlag
	remedies          stringListFlag
	work              map[int]*app.WorkChoice
	children          map[int]*controlChildArguments
	selectedWork      *app.WorkChoice
	selectedChild     *controlChildArguments
	selectedChildWork *app.WorkChoice
}

func registerNextArguments(fs *flag.FlagSet) *controlArguments {
	a := registerControlArguments(fs)
	fs.Var((*positionListFlag)(&a.validation.TargetPositions), "validation-obligation", "target number under the selected validation option")
	a.groups["validation-obligation"] = "validation"
	return a
}

func registerControlArguments(fs *flag.FlagSet) *controlArguments {
	a := &controlArguments{fs: fs, groups: map[string]string{}, work: map[int]*app.WorkChoice{}, children: map[int]*controlChildArguments{}}
	text := func(name string, target *string, group, help string) {
		fs.StringVar(target, name, "", help)
		a.groups[name] = group
	}
	number := func(name string, target *int, group, help string) {
		fs.IntVar(target, name, 0, help)
		a.groups[name] = group
	}
	list := func(name string, target *stringListFlag, group, help string) {
		fs.Var(target, name, help+" (repeatable)")
		a.groups[name] = group
	}
	function := func(name, group, help string, set func(string) error) {
		fs.Func(name, help, set)
		a.groups[name] = group
	}
	text("request", &a.request, "control", "semantic control request")
	number("ask", &a.value.Ask, "control", "current Ask number")
	number("node", &a.value.Node, "control", "current business node number to continue from")
	text("choice", &a.value.Choice, "control", "offered semantic choice")
	text("reason", &a.value.Reason, "control", "decision reason")
	number("review", &a.value.Review, "control", "current review number")
	number("candidate", &a.value.Candidate, "control", "current review candidate number")
	number("finding", &a.value.Finding, "control", "current finding number")
	text("severity", &a.value.Severity, "control", "corrected severity")
	text("severity-rationale", &a.value.SeverityRationale, "control", "severity correction rationale")
	text("invalidity", &a.value.Invalidity, "control", "result invalidity explanation")

	text("classification", &a.requirement.Classification, "requirement", "requirement change classification")
	list("redo", &a.redo, "requirement", "business item to redo: "+strings.Join(app.RequirementRedoChoices(), ", "))
	list("changed-item", &a.changedItems, "requirement", "changed requirement meaning or plan scope; it refreshes an existing development plan")
	list("transitive-impact", &a.transitiveImpact, "requirement", "transitive impact explanation")
	list("carry-reason", &a.carryReasons, "requirement", "carry justification")
	function("work", "requirement", "select current requirement work number whose program disposition the following fields deviate from", func(value string) error {
		n, err := controlPosition(value)
		if err != nil {
			return err
		}
		if a.work[n] == nil {
			a.work[n] = &app.WorkChoice{}
		}
		a.selectedWork = a.work[n]
		return nil
	})
	function("work-disposition", "requirement", "CARRY or REDO for the selected work", func(value string) error {
		if a.selectedWork == nil {
			return fmt.Errorf("--work-disposition requires a preceding --work")
		}
		a.selectedWork.Disposition = value
		return nil
	})
	function("work-reason", "requirement", "reason for the selected work disposition", func(value string) error {
		if a.selectedWork == nil {
			return fmt.Errorf("--work-reason requires a preceding --work")
		}
		a.selectedWork.Reason = value
		return nil
	})
	function("child", "requirement", "select current child number for subsequent child fields", func(value string) error {
		n, err := controlPosition(value)
		if err != nil {
			return err
		}
		if a.children[n] == nil {
			a.children[n] = &controlChildArguments{work: map[int]*app.WorkChoice{}}
		}
		a.selectedChild, a.selectedChildWork = a.children[n], nil
		return nil
	})
	function("child-work", "requirement", "select work number in the selected child", func(value string) error {
		if a.selectedChild == nil {
			return fmt.Errorf("--child-work requires a preceding --child")
		}
		n, err := controlPosition(value)
		if err != nil {
			return err
		}
		if a.selectedChild.work[n] == nil {
			a.selectedChild.work[n] = &app.WorkChoice{}
		}
		a.selectedChildWork = a.selectedChild.work[n]
		return nil
	})
	function("child-work-disposition", "requirement", "CARRY or REDO for the selected child work", func(value string) error {
		if a.selectedChildWork == nil {
			return fmt.Errorf("--child-work-disposition requires a preceding --child-work")
		}
		a.selectedChildWork.Disposition = value
		return nil
	})
	function("child-work-reason", "requirement", "reason for the selected child work disposition", func(value string) error {
		if a.selectedChildWork == nil {
			return fmt.Errorf("--child-work-reason requires a preceding --child-work")
		}
		a.selectedChildWork.Reason = value
		return nil
	})
	childText := func(name, help string, set func(*app.ChildChoice, string)) {
		function(name, "requirement", help, func(value string) error {
			if a.selectedChild == nil {
				return fmt.Errorf("--%s requires a preceding --child", name)
			}
			set(&a.selectedChild.choice, value)
			return nil
		})
	}
	childText("child-receipt", "receipt disposition for the selected child", func(child *app.ChildChoice, value string) {
		child.Receipt = value
	})
	childText("child-candidate", "candidate disposition for the selected child", func(child *app.ChildChoice, value string) {
		child.Candidate = value
	})
	childText("child-route", "route disposition for the selected child", func(child *app.ChildChoice, value string) {
		child.Route = value
	})
	childText("child-reason", "reason for the selected child dispositions", func(child *app.ChildChoice, value string) {
		child.Reason = value
	})

	text("validation-kind", &a.validation.Kind, "validation", "validation action kind")
	text("validation-mode", &a.validationMode, "validation", "QA review kind")
	text("validation-category", &a.validation.Category, "validation", "validation category")
	number("validation-target", &a.validation.Target, "validation", "current validation target number")
	list("validation-case", &a.cases, "validation", "current QA case number")
	list("validation-remedies", &a.remedies, "validation", "validation remedy choice")
	return a
}

func (a *controlArguments) input() (app.ControlInput, bool, error) {
	provided, requirementProvided, validationProvided := false, false, false
	a.fs.Visit(func(argument *flag.Flag) {
		group, ok := a.groups[argument.Name]
		provided = provided || ok
		requirementProvided = requirementProvided || group == "requirement"
		validationProvided = validationProvided || group == "validation"
	})
	out := a.value
	out.Request = workflow.ControlKind(a.request)
	if out.Node != 0 && out.Request == "" {
		out.Request = workflow.ControlContinueNode
	}
	var err error
	if requirementProvided {
		requirement := a.requirement
		requirement.Redo = []string(a.redo)
		requirement.Impact = workflow.RequirementImpact{ChangedItems: []string(a.changedItems), TransitiveImpacts: []string(a.transitiveImpact), CarryReasons: []string(a.carryReasons)}
		requirement.Work = orderedControlWork(a.work)
		for n := 1; n <= len(a.children); n++ {
			child := a.children[n]
			if child == nil {
				return out, provided, fmt.Errorf("missing --child %d", n)
			}
			choice := child.choice
			choice.Work = orderedControlWork(child.work)
			requirement.Children = append(requirement.Children, choice)
		}
		out.Requirement = &requirement
	}
	if validationProvided {
		validation := a.validation
		validation.Mode, validation.Remedies = qa.ReviewKind(a.validationMode), []string(a.remedies)
		if validation.Cases, err = controlNumbers(a.cases); err != nil {
			return out, provided, fmt.Errorf("--validation-case: %w", err)
		}
		out.Validation = &validation
	}
	return out, provided, nil
}

func controlPosition(value string) (int, error) {
	n, err := strconv.Atoi(value)
	if err != nil || n < 1 {
		return 0, fmt.Errorf("expected a positive current position, got %q", value)
	}
	return n, nil
}

func controlNumbers(values []string) ([]int, error) {
	var out []int
	for _, value := range values {
		n, err := strconv.Atoi(value)
		if err != nil {
			return nil, fmt.Errorf("expected a current position, got %q", value)
		}
		out = append(out, n)
	}
	return out, nil
}

// orderedControlWork places each named work choice at its position; an unnamed
// position keeps the program's disposition.
func orderedControlWork(values map[int]*app.WorkChoice) []app.WorkChoice {
	var out []app.WorkChoice
	for n, choice := range values {
		if n > len(out) {
			out = append(out, make([]app.WorkChoice, n-len(out))...)
		}
		out[n-1] = *choice
	}
	return out
}
