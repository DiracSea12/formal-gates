package worker

import (
	"slices"
	"strings"
	"testing"

	"formal-gates/internal/engine/definition"
	"formal-gates/internal/engine/qa"
	"formal-gates/internal/engine/workflow"
)

// numberedExecutionInput issues facts for the second and fourth approved case,
// in the order of their identities instead of the approved list.
func numberedExecutionInput() workflow.WorkerInput {
	input := roleMaterialInput(definition.HandlerQAExecution, qa.ReviewBlackbox)
	v := input.Validation
	v.Manifest = qa.AcceptanceManifest{
		Binding:     qa.ManifestBinding{ReviewKind: qa.ReviewBlackbox},
		SharedSteps: []qa.SharedStep{{ID: "unused"}, {ID: "prepare", Procedure: "prepare the input"}},
	}
	for _, id := range []string{"w", "z", "x", "a"} {
		v.Manifest.Cases = append(v.Manifest.Cases, qa.AcceptanceCase{CaseID: id, Oracle: "oracle of " + id, SharedSteps: []string{"prepare"}})
	}
	v.Contract = &qa.CoverageContract{Manifests: []qa.AcceptanceManifest{v.Manifest}}
	v.Execution, v.Whitelist = &qa.ExecutionBinding{}, &qa.ApprovedWhitelist{}
	v.RequiredCases, v.PendingCases = []string{"a", "z"}, []string{"a", "z"}
	for _, id := range v.RequiredCases {
		v.Whitelist.Entries = append(v.Whitelist.Entries, qa.WhitelistEntry{ReviewKind: qa.ReviewBlackbox, SourceID: "source", PointID: "point", CaseID: id})
		operation := qa.Operation{Kind: qa.OperationArgv, Argv: []string{"./run", id}}
		v.ExecutionFacts = append(v.ExecutionFacts, workflow.ExecutionFact{CaseID: id, Operations: []workflow.ExecutionOperationFact{{
			ActionID:   "run-" + id,
			Parameters: workflow.CheckParameters{QA: &workflow.QACheckParameters{CaseID: id, Source: "case:" + id, Operation: operation, Recipe: []qa.Operation{operation}}},
			Evidence:   workflow.CheckEvidence{Tool: "tool", Environment: "environment", StdoutText: id},
		}}})
	}
	return input
}

func TestExecutionFactsAreNumberedAsTheApprovedCases(t *testing.T) {
	raw, sections := contextBytes(t, numberedExecutionInput())
	facts := sections["facts"]
	if len(facts) != 4 || facts[0] != nil || facts[1] == nil || facts[2] != nil || facts[3] == nil {
		t.Fatalf("facts are not at their approved case numbers: %v", facts)
	}
	if strings.Contains(string(raw), "recordSlot") {
		t.Fatal("facts publish a second case number")
	}
	text, err := RenderContext("facts", facts)
	if err != nil || !strings.HasPrefix(text, "# facts，共 2 项\n## facts 2\n") || !strings.Contains(text, "\n## facts 4\n") {
		t.Fatalf("the reader sees other numbers than the approved ones: %v\n%s", err, text)
	}
}

func TestExecutionRecordsNameTheirApprovedCase(t *testing.T) {
	input := numberedExecutionInput()
	const second = `{"case":2,"result":"EXECUTED_PASS","comparison":"z matches"}`
	const fourth = `{"case":4,"result":"EXECUTED_FAIL","comparison":"a differs"}`
	for body, want := range map[string]map[string]string{
		`{"records":[` + fourth + `]}`:                {"a": "a differs"},
		`{"records":[` + fourth + `,` + second + `]}`: {"a": "a differs", "z": "z matches"},
		`{"records":[` + second + `],"commandIssues":[{"case":4,"operation":1,"reason":"the wrapper stopped first"}]}`: {"z": "z matches"},
	} {
		event, err := DecodeResult(input, "result", []byte(body), "digest")
		if err != nil {
			t.Fatal(body, err)
		}
		result := event.Result.Validation
		got := map[string]string{}
		for _, record := range result.Execution.Records {
			got[record.CaseID] = record.Comparison
		}
		if len(got) != len(want) || got["a"] != want["a"] || got["z"] != want["z"] {
			t.Fatalf("records were bound to other cases: %s\n%v", body, got)
		}
		if strings.Contains(body, "commandIssues") && (len(result.QACommandIssues) != 1 || result.QACommandIssues[0].CaseID != "a" || result.QACommandIssues[0].ActionID != "run-a") {
			t.Fatalf("the issue was bound to another call: %v", result.QACommandIssues)
		}
	}
	for body, want := range map[string]string{
		`{"records":[{"case":1,"result":"EXECUTED_PASS","comparison":"no facts"}]}`:                           "2、4",
		`{"records":[` + second + `,` + second + `]}`:                                                         "用例 2 只能对照一次",
		`{"records":[` + second + `,null]}`:                                                                   "records 第 2 项",
		`{"records":[{"result":"EXECUTED_PASS","comparison":"unnamed"}]}`:                                     "records 第 1 项.case",
		`{"records":[],"commandIssues":[{"case":3,"operation":1,"reason":"no facts"}]}`:                       "2、4",
		`{"records":[` + second + `],"commandIssues":[{"case":2,"operation":1,"reason":"already compared"}]}`: "commandIssues 第 1 项",
	} {
		if _, err := DecodeResult(input, "result", []byte(body), "digest"); err == nil || !strings.Contains(err.Error(), want) {
			t.Fatalf("%s: got %v, want %s", body, err, want)
		}
	}
}

func TestPreparedCommandsNameTheirApprovedCall(t *testing.T) {
	input := numberedExecutionInput()
	v := input.Validation
	v.ExecutionFacts = nil
	v.CommandCases, v.CommandSources = []string{"a", "a", "z"}, []string{"shared:prepare", "case:a", "case:z"}
	_, sections := contextBytes(t, input)
	calls := sections["calls"][0].(map[string][]int)
	if len(sections["calls"]) != 1 || !slices.Equal(calls["cases"], []int{2, 4}) || !slices.Equal(calls["sharedSteps"], []int{2}) {
		t.Fatalf("calls carry other numbers than the approved ones: %v", sections["calls"])
	}
	event, err := DecodeResult(input, "result", []byte(`{"commands":[{"case":2,"operations":[{"kind":"ARGV","argv":["./run","z"]}]},{"sharedStep":2,"operations":[{"kind":"ARGV","argv":["./prepare"]}]}]}`), "digest")
	if err != nil {
		t.Fatal(err)
	}
	commands := event.Result.Validation.QACommands
	if len(commands) != 2 || commands[0].Source != "shared:prepare" || commands[0].Operations[0].Argv[0] != "./prepare" ||
		commands[1].CaseID != "z" || commands[1].Source != "" || commands[1].Operations[0].Argv[1] != "z" {
		t.Fatalf("operations were bound to another call: %+v", commands)
	}
	const operations = `"operations":[{"kind":"ARGV","argv":["./run"]}]`
	for body, want := range map[string]string{
		`{"commands":[]}`: "commands：不能为空",
		`{"commands":[{"case":2,"operations":[]}]}`:                                  "operations：不能为空",
		`{"commands":[{"case":1,` + operations + `}]}`:                               "commands 第 1 项（原编号 1）",
		`{"commands":[{"sharedStep":1,` + operations + `}]}`:                         "commands 第 1 项",
		`{"commands":[{"case":2,"sharedStep":2,` + operations + `}]}`:                "commands 第 1 项",
		`{"commands":[{"case":2,` + operations + `},{"case":2,` + operations + `}]}`: "commands 第 2 项",
		`{"commands":[[{"kind":"ARGV","argv":["./run"]}]]}`:                          "commands 第 1 项",
	} {
		if _, err := DecodeResult(input, "result", []byte(body), "digest"); err == nil || !strings.Contains(err.Error(), want) {
			t.Fatalf("%s: got %v, want %s", body, err, want)
		}
	}
}

func TestPreparationDoesNotInviteOneCallPerSubmission(t *testing.T) {
	input := numberedExecutionInput()
	input.Validation.CommandCases, input.Validation.CommandSources = []string{"a", "z"}, []string{"case:a", "case:z"}
	material, err := renderFixture(input, materialCatalog(t))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(material.Prompt, "当前有 2 项已批准的调用待准备") {
		t.Fatal("the task does not state how many calls are issued")
	}
	for _, invitation := range []string{"可先", "一项完整调用", "槽"} {
		if strings.Contains(material.Prompt, invitation) {
			t.Fatalf("the task tells the executor to prepare one call at a time: %q", invitation)
		}
	}
}

func TestRepairVerificationAnswersEveryApprovedCaseByNumber(t *testing.T) {
	input := numberedExecutionInput()
	v := input.Validation
	input.Handler = definition.HandlerRepairVerify
	v.Execution, v.Whitelist = nil, nil
	v.Repair = &workflow.RepairInput{FinalCandidate: &qa.ValidationCandidate{Identity: "candidate"}, VerificationCases: []string{"a", "z"}}
	_, sections := contextBytes(t, input)
	if facts := sections["facts"]; len(facts) != 4 || facts[1] == nil || facts[3] == nil {
		t.Fatalf("facts are not at their approved case numbers: %v", facts)
	}
	event, err := DecodeResultWithPaths(input, "result", []byte(`{"records":[{"case":2,"result":"EXECUTED_PASS","comparison":"z matches"},{"case":4,"result":"EXECUTED_FAIL","comparison":"a differs"}]}`), "digest", []string{})
	if err != nil {
		t.Fatal(err)
	}
	for _, run := range event.Result.Validation.Development.CaseRuns {
		if want := map[string]string{"a": "a differs", "z": "z matches"}[run.CaseID]; run.Comparison != want {
			t.Fatalf("case %s received the comparison %q", run.CaseID, run.Comparison)
		}
	}
	if _, err := DecodeResultWithPaths(input, "result", []byte(`{"records":[{"case":2,"result":"EXECUTED_PASS","comparison":"z matches"}]}`), "digest", []string{}); err == nil || !strings.Contains(err.Error(), "还缺用例 4") {
		t.Fatal("a missing case was not named", err)
	}
}
