package worker

import (
	"reflect"
	"testing"

	"formal-gates/internal/engine/definition"
	"formal-gates/internal/engine/qa"
	"formal-gates/internal/engine/workflow"
)

func TestQACommandRepairSelectsOnlyTheIssuedRecipe(t *testing.T) {
	input := semanticInput()
	v := input.Validation
	v.CommandCases = []string{"prior"}
	v.CommandIssue = "The second operation failed to check the target"
	v.CommandIssueEntry = 2
	v.Binding.QACommandIssue = "reported"
	recipe := []qa.Operation{
		{Kind: qa.OperationArgv, Argv: []string{"./first", "original"}, Stdin: "first input"},
		{Kind: qa.OperationArgv, Argv: []string{"./second", "wrong"}, Stdin: "second input"},
	}
	v.ExecutionFacts = []workflow.ExecutionFact{{CaseID: "prior", Operations: []workflow.ExecutionOperationFact{{
		ActionID: "reported",
		Parameters: workflow.CheckParameters{QA: &workflow.QACheckParameters{
			CaseID: "prior", Source: "case:prior", Ordinal: 1, Recipe: recipe, Operation: recipe[1],
		}},
	}}}}
	facts := qaRecipeFacts(t)
	raw := []byte(`{"commands":[{"case":2,"operations":[{"reuse":2,"argv":[{"reuse":1},"target"],"stdin":{"read":4,"from":2,"to":3}},{"reuse":1}]}]}`)
	assertQARecipeReplay(t, input, raw, facts, func(event workflow.Event) {
		result := event.Result.Validation
		want := []qa.Operation{{Kind: qa.OperationArgv, Argv: []string{"./second", "target"}, Stdin: " first line\nsecond 中文\n"}, recipe[0]}
		if result.Binding != v.Binding || result.Manifest != nil || result.Checkpoint ||
			!reflect.DeepEqual(result.QACommands, []workflow.QACaseOperations{{CaseID: "prior", Operations: want}}) {
			t.Fatal("repair changed its approved scope or selected values", result)
		}
	})
	for _, body := range []string{
		`{"commands":[]}`, `{"commands":[{"case":2,"operations":[]}]}`, `{"commands":[{"case":1,"operations":[{"reuse":1}]}]}`,
		`{"commands":[{"case":2,"operations":[{"reuse":3}]}]}`, `{"commands":[{"case":2,"operations":[{"reuse":1}]},{"case":1,"operations":[{"reuse":2}]}]}`,
		`{"commands":[{"case":2,"operations":[{"reuse":1,"argv":[{"reuse":3}]}]}]}`, `{"commands":[{"case":2,"operations":[{"reuse":2,"stdin":{"reuse":1}}]}]}`,
		`{"commands":[{"case":2,"operations":[{"reuse":2,"stdin":{"read":99,"from":1,"to":1}}]}]}`,
	} {
		if err := submissionError(input, []byte(body), nil, facts); err == nil {
			t.Fatal("accepted an unavailable selection or incomplete group", body)
		}
	}
	input.Handler = definition.HandlerQAExecution
	v.Binding.QACommandIssue, v.CommandIssue, v.CommandIssueEntry = "", "", 0
	if err := submissionError(input, raw, nil, facts); err == nil {
		t.Fatal("a missing invocation could reuse another case's operations")
	}
}

func TestQACommandRepairWithoutRecipePositionKeepsTheIssuedReceipt(t *testing.T) {
	input := roleMaterialInput(definition.HandlerQADesign, qa.ReviewWhitebox)
	v := input.Validation
	v.CommandCases = []string{"prior"}
	v.Manifest.Cases[1].SharedSteps = []string{"setup"}
	v.CommandIssue = "The repeated command failed"
	v.Binding.QACommandIssue = "reported"
	op := qa.Operation{Kind: qa.OperationArgv, Argv: []string{"./check"}, Stdin: "input\n"}
	v.ExecutionFacts = []workflow.ExecutionFact{{CaseID: "prior", Operations: []workflow.ExecutionOperationFact{{
		ActionID: "reported",
		Parameters: workflow.CheckParameters{QA: &workflow.QACheckParameters{
			CaseID: "prior", Source: "case:prior", Ordinal: 3, Recipe: []qa.Operation{op, op}, Operation: op,
		}},
		Evidence: workflow.CheckEvidence{ExitCode: 19, StdoutText: "out\n", StderrText: "error\n"},
	}}}}
	material, err := renderFixture(input, materialCatalog(t))
	if err != nil {
		t.Fatal(err)
	}
	_, sections := contextBytes(t, reopenDuty(t, material).Input)
	fact := sections["facts"][1].(map[string]any)
	if fact["reportedOperation"] != nil || fact["reportedIssue"] != v.CommandIssue || len(fact["operations"].([]any)) != 2 {
		t.Fatal("the archived receipt lost the recipe or acquired a guessed operation position", fact)
	}
	evidence := fact["evidence"].(map[string]any)
	for stream, want := range map[string]string{"stdout": "out\n", "stderr": "error\n"} {
		ref := map[string]any{"section": stream, "entry": 2, "record": 1}
		if !reflect.DeepEqual(evidence[stream+"Text"], ref) || sections[stream][1].(ContextStreams)[1] != want {
			t.Fatal("the original receipt stream lost its readable record", evidence)
		}
	}
}
