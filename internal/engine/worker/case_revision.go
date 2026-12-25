package worker

import (
	"encoding/json"
	"fmt"
	"slices"
	"strings"

	"formal-gates/internal/engine/qa"
	"formal-gates/internal/engine/workflow"
)

// CaseChange and SharedStepChange keep the omitted fields of a selected entry.
type CaseChange struct {
	Files         *[]Location        `json:"files,omitempty"`
	Operations    *[]OperationChange `json:"operations,omitempty"`
	Scenario      *string            `json:"scenario,omitempty"`
	SharedSteps   *[]int             `json:"sharedSteps,omitempty"`
	PublicEntry   *string            `json:"publicEntry,omitempty"`
	Preconditions *string            `json:"preconditions,omitempty"`
	Steps         *string            `json:"steps,omitempty"`
	Oracle        *string            `json:"oracle,omitempty"`
	Test          *TestSelection     `json:"test,omitempty"`
}
type SharedStepChange struct {
	Artifacts   *[]StringChange    `json:"artifacts,omitempty"`
	Independent *bool              `json:"independent,omitempty"`
	Procedure   *string            `json:"procedure,omitempty"`
	Operations  *[]OperationChange `json:"operations,omitempty"`
	Files       *[]Location        `json:"files,omitempty"`
}

type OperationChange struct {
	Reuse   *int              `json:"reuse,omitempty"`
	Kind    *qa.OperationKind `json:"kind,omitempty"`
	Argv    *[]StringChange   `json:"argv,omitempty"`
	Command *string           `json:"command,omitempty"`
	Stdin   *StringChange     `json:"stdin,omitempty"`
}

// StringChange selects original field positions or read bytes, or authors new text.
type StringChange struct {
	Reuse      *int            `json:"reuse,omitempty"`
	Read       *int            `json:"read,omitempty"`
	From       *int            `json:"from,omitempty"`
	To         *int            `json:"to,omitempty"`
	FromColumn *int            `json:"fromColumn,omitempty"`
	ToColumn   *int            `json:"toColumn,omitempty"`
	Parts      *[]StringChange `json:"parts,omitempty"`
	value      string
}

func (change *StringChange) UnmarshalJSON(raw []byte) error {
	*change = StringChange{}
	if len(raw) > 0 && raw[0] == '"' {
		return json.Unmarshal(raw, &change.value)
	}
	type body StringChange
	return decodeObject(raw, (*body)(change))
}
func (change StringChange) MarshalJSON() ([]byte, error) {
	if change.Reuse != nil || change.Read != nil || change.Parts != nil {
		type body StringChange
		return json.Marshal(body(change))
	}
	return json.Marshal(change.value)
}

func (change StringChange) text(original []string, facts []LocationFact, stdin bool) (string, error) {
	type choice struct{ parts, reuse, read bool }
	switch (choice{change.Parts != nil, change.Reuse != nil, change.Read != nil}) {
	case choice{parts: true}:
		var text strings.Builder
		for index, part := range *change.Parts {
			value, err := part.text(original, facts, stdin)
			if err != nil {
				return "", fmt.Errorf("%s：%w", entryPath("parts", index, 0), err)
			}
			text.WriteString(value)
		}
		return text.String(), nil
	case choice{reuse: true}:
		text, err := selectEntry(*change.Reuse, original)
		if err != nil {
			return "", fmt.Errorf("reuse %w", err)
		}
		return text, nil
	case choice{read: true}:
		return sourceReadText(facts, *change.Read, *change.From, *change.To, change.FromColumn, change.ToColumn, stdin)
	case choice{}:
		return change.value, nil
	}
	return "", fmt.Errorf("parts、reuse 和 read 只能选一种")
}

func reviseStrings(field string, original []string, changes []StringChange, facts []LocationFact) ([]string, error) {
	result := make([]string, 0, len(changes))
	for index, change := range changes {
		value, err := change.text(original, facts, false)
		if err != nil {
			return nil, fmt.Errorf("%s：%w", entryPath(field, index, 0), err)
		}
		result = append(result, value)
	}
	return result, nil
}

// An explicit sequence supplies its final order; omitted original positions
// are removed. Reused operations retain omitted fields applicable to their kind.
func reviseOperations(field string, original []qa.Operation, changes []OperationChange, facts []LocationFact) ([]qa.Operation, error) {
	result := make([]qa.Operation, 0, len(changes))
	for index, change := range changes {
		reuse := 0
		if change.Reuse != nil {
			reuse = *change.Reuse
		}
		item, err := change.apply(original, facts)
		if err == nil {
			_, err = item.Invocation()
		}
		if err != nil {
			return nil, fmt.Errorf("%s：%w", entryPath(field, index, reuse), err)
		}
		result = append(result, item)
	}
	return result, nil
}

func (change OperationChange) apply(original []qa.Operation, facts []LocationFact) (item qa.Operation, err error) {
	if change.Reuse != nil {
		if item, err = selectEntry(*change.Reuse, original); err != nil {
			return item, fmt.Errorf("reuse %w", err)
		}
	}
	if change.Kind != nil {
		if item.Kind != *change.Kind {
			switch *change.Kind {
			case qa.OperationArgv:
				item.Command = ""
			case qa.OperationShell:
				item.Argv = nil
			}
		}
		item.Kind = *change.Kind
	}
	if change.Argv != nil {
		item.Argv, err = reviseStrings("argv", item.Argv, *change.Argv, facts)
		if err != nil {
			return item, err
		}
	} else {
		item.Argv = slices.Clone(item.Argv)
	}
	if change.Command != nil {
		item.Command = *change.Command
	}
	if change.Stdin != nil {
		item.Stdin, err = change.Stdin.text(nil, facts, true)
		if err != nil {
			return item, fmt.Errorf("stdin：%w", err)
		}
	}
	return item, nil
}

// editableTargets are the cases and shared steps a revision may change. Coverage
// and progress use the full approval.
func editableTargets(issued workflow.WorkerInput) (cases []string, shared []int) {
	input := issued.Validation
	shared = []int{}
	editable := qa.EditableSharedSteps(input.Manifest, input.AffectedCases, input.RevisionInstruction.Review())
	for i, step := range input.Manifest.SharedSteps {
		if editable[step.ID] {
			shared = append(shared, i+1)
		}
	}
	return input.AffectedCases, shared
}

// revisionDefects compares a revision with its issued scope. Entries outside the
// scope keep their approved content, and each affected case is given once unless
// the answers to a review say what changes.
func revisionDefects(issued workflow.WorkerInput, value *Design) []string {
	affected, shared := editableTargets(issued)
	cases := casePositions(issued.Validation.Manifest, affected)
	var defects []string
	answered := map[int]int{}
	for index, item := range value.Cases {
		answered[item.Case]++
		if !slices.Contains(cases, item.Case) {
			defects = append(defects, fmt.Sprintf("%s：本次只能修改用例 %s。", entryPath("cases", index, item.Case), numberList(cases)))
		}
	}
	for _, position := range value.RemoveCases {
		answered[position]++
		if !slices.Contains(cases, position) {
			defects = append(defects, fmt.Sprintf("removeCases：%d 不在本次可修改的用例 %s 中。", position, numberList(cases)))
		}
	}
	var missing, repeated []int
	for _, position := range cases {
		switch answered[position] {
		case 0:
			missing = append(missing, position)
		case 1:
		default:
			repeated = append(repeated, position)
		}
	}
	if len(missing) > 0 && len(value.Answers) == 0 {
		defects = append(defects, fmt.Sprintf("cases：缺少受影响的用例 %s，每条都要答一次。", numberList(missing)))
	}
	if len(repeated) > 0 {
		defects = append(defects, fmt.Sprintf("cases：用例 %s 给出了不止一次。", numberList(repeated)))
	}
	for index, item := range value.SharedSteps {
		if !slices.Contains(shared, item.Step) {
			defects = append(defects, fmt.Sprintf("%s：本次只能修改共享步骤 %s。", entryPath("sharedSteps", index, item.Step), numberList(shared)))
		}
	}
	for _, position := range value.RemoveSharedSteps {
		if !slices.Contains(shared, position) {
			defects = append(defects, fmt.Sprintf("removeSharedSteps：%d 不在本次可修改的共享步骤 %s 中。", position, numberList(shared)))
		}
	}
	return defects
}

// Presence in the semantic input controls inheritance for both design entries
// and affected-case revisions; no retained text is supplied by the model.
func (item *DesignedCase) UnmarshalJSON(raw []byte) error {
	var value struct {
		CaseChange
		Case int `json:"case"`
	}
	if err := decodeObject(raw, &value); err != nil {
		return err
	}
	*item = DesignedCase{Case: value.Case, changes: &value.CaseChange}
	return nil
}

func (item *DesignedSharedStep) UnmarshalJSON(raw []byte) error {
	var value struct {
		SharedStepChange
		Step int `json:"step"`
	}
	if err := decodeObject(raw, &value); err != nil {
		return err
	}
	*item = DesignedSharedStep{Step: value.Step, changes: &value.SharedStepChange}
	return nil
}

func applyField[T any](field *T, change *T) {
	if change != nil {
		*field = *change
	}
}

func (change CaseChange) selectInvocation(item *qa.AcceptanceCase, facts []LocationFact) error {
	if change.Operations != nil && len(item.Operations) > 0 {
		if change.Test != nil {
			return fmt.Errorf("精确 test 与 operations 只能选择一种")
		}
		if _, exact := qa.CaseInvocation(nil, item.TestRef); exact {
			item.TestRef = ""
		}
	}
	selection := change.Test
	if selection == nil {
		return nil
	}
	fact, err := selectEntry(selection.Read, facts)
	if err != nil || fact.Kind != "read" || len(fact.Paths) != 1 {
		return fmt.Errorf("test.read %d 不是读取测试文件得到的编号", selection.Read)
	}
	symbols, err := qa.GoTestSymbols(fact.Paths[0], fact.Content)
	if err != nil {
		return err
	}
	symbol, err := selectEntry(selection.Symbol, symbols)
	if err != nil {
		return fmt.Errorf("test.symbol %w", err)
	}
	if !slices.Contains(item.Files, fact.Paths[0]) {
		item.Files = append([]string{fact.Paths[0]}, item.Files...)
	}
	item.Operations = nil
	item.TestRef = fact.Paths[0] + "::" + symbol
	return nil
}

func applyCaseChange(item *qa.AcceptanceCase, change CaseChange, stepIDs []string, facts []LocationFact) error {
	var err error
	if change.Operations != nil {
		item.Operations, err = reviseOperations("operations", item.Operations, *change.Operations, facts)
		if err != nil {
			return err
		}
	}
	applyField(&item.Scenario, change.Scenario)
	applyField(&item.PublicEntry, change.PublicEntry)
	applyField(&item.Preconditions, change.Preconditions)
	applyField(&item.Steps, change.Steps)
	applyField(&item.Oracle, change.Oracle)
	if change.SharedSteps != nil {
		item.SharedSteps, err = selectIDs("sharedSteps", *change.SharedSteps, stepIDs)
		if err != nil {
			return err
		}
	}
	return applyTestFiles(&item.Files, change.Files, facts)
}

func applySharedStepChange(item *qa.SharedStep, change SharedStepChange, facts []LocationFact) error {
	var err error
	if change.Operations != nil {
		item.Operations, err = reviseOperations("operations", item.Operations, *change.Operations, facts)
		if err != nil {
			return err
		}
	}
	applyField(&item.Procedure, change.Procedure)
	applyField(&item.Independent, change.Independent)
	if change.Artifacts != nil {
		item.Artifacts, err = reviseStrings("artifacts", item.Artifacts, *change.Artifacts, facts)
		if err != nil {
			return err
		}
	}
	return applyTestFiles(&item.Files, change.Files, facts)
}
