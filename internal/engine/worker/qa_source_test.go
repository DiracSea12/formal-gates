package worker

import (
	"bytes"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"testing"

	"formal-gates/internal/engine/definition"
	"formal-gates/internal/engine/qa"
	"formal-gates/internal/engine/workflow"
)

// Authored invocations retain exact values; workspace reads supply semantic payloads.
func qaRecipeFacts(t *testing.T) []LocationFact {
	t.Helper()
	contents := []string{"Recipe:\nprintf '%s\\n' '中文'\nprintf '%s\\n' '\"quoted\"'\n", "public-tool", "two words \"quoted\" 中文", "Input:\n first line\nsecond 中文\n", "outputs/中文 raw"}
	var facts []LocationFact
	for index, content := range contents {
		name := fmt.Sprintf("source-%d.txt", index+1)
		path := filepath.Join(t.TempDir(), name)
		if err := os.WriteFile(path, []byte(content), 0600); err != nil {
			t.Fatal(err)
		}
		raw, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		facts = append(facts, LocationFact{Kind: "read", Paths: []string{name}, Content: raw})
	}
	return facts
}

func TestQAOperationInputIsOnlyReusableAsStdin(t *testing.T) {
	input := retainedDesignInput()
	input.Validation.AffectedCases = []string{"keep"}
	facts := []LocationFact{{Kind: "stdin", Content: []byte("one\r\ntwo")}, {Kind: "context", Content: []byte("not a command input")}}
	const selection = `{"read":1,"from":1,"to":2}`
	const operation = `{"kind":"ARGV","argv":["git","hash-object","--stdin"],"stdin":{"parts":["header\n",` + selection + `]}}`
	for _, raw := range []string{
		`{"cases":[{}],"sharedSteps":[{"artifacts":[` + selection + `]}]}`,
		`{"cases":[{}],"sharedSteps":[{"artifacts":[{"parts":[` + selection + `]}]}]}`,
		`{"cases":[{"files":[{"read":1}]}]}`,
		`{"cases":[{"operations":[{"reuse":1,"stdin":{"read":2,"from":1,"to":1}}]}]}`,
		`{"cases":[{"operations":[{"reuse":1,"stdin":{"read":1,"from":1,"to":3}}]}]}`,
	} {
		err := submissionError(input, []byte(raw), nil, facts)
		_, replay := DecodeResultWithFacts(input, "invalid", []byte(raw), "original-source", []string{}, facts)
		if err == nil || replay == nil || err.Error() != replay.Error() {
			t.Fatal("non-input selection or unissued source admitted", raw, err, replay)
		}
	}
	input.Validation.AffectedCases = nil
	raw := []byte(`{"cases":[{"case":2,"operations":[` + operation + `]}],"coverage":[null,null]}`)
	assertQARecipeReplay(t, input, raw, facts, func(event workflow.Event) {
		if got := event.Result.Validation.Manifest.Cases[1].Operations[0].Stdin; got != "header\none\r\ntwo" {
			t.Fatalf("design lost original input bytes %q", got)
		}
	})
	input.Handler = definition.HandlerQAExecution
	input.Validation.CommandCases = []string{"change"}
	raw = []byte(`{"commands":[{"case":2,"operations":[` + operation + `]}]}`)
	assertQARecipeReplay(t, input, raw, facts, func(event workflow.Event) {
		if got := event.Result.Validation.QACommands[0].Operations[0].Stdin; got != "header\none\r\ntwo" {
			t.Fatalf("execution lost original input bytes %q", got)
		}
	})
	for _, section := range []string{"approvedStdin", "sharedStdin"} {
		if !QACommandInput(input, section) {
			t.Fatal("missing invocation cannot reuse its issued input", section)
		}
	}
	for _, section := range []string{"stdin", "stdout", "stderr", "preparationStdin", "cases", "revision"} {
		if QACommandInput(input, section) {
			t.Fatal("ordinary business context exported as a script", section)
		}
	}
	input.Validation.CommandCases = nil
	if QACommandInput(input, "approvedStdin") {
		t.Fatal("comparison granted command authorship")
	}
	input.Handler = definition.HandlerQAReview
	if QACommandInput(input, "sharedStdin") {
		t.Fatal("independent review granted command authorship")
	}
}

const qaInvocationOperations = `[{"kind":"SHELL","command":"printf '%s\\n' '中文'\nprintf '%s\\n' '\"quoted\"'\n","stdin":{"read":4,"from":2,"to":3}},{"kind":"ARGV","argv":["public-tool","","two words \"quoted\" 中文"],"stdin":{"read":4,"from":2,"to":3}}]`

func qaExpectedOperations() []qa.Operation {
	stdin := " first line\nsecond 中文\n"
	return []qa.Operation{{Kind: qa.OperationShell, Command: "printf '%s\\n' '中文'\nprintf '%s\\n' '\"quoted\"'\n", Stdin: stdin}, {Kind: qa.OperationArgv, Argv: []string{"public-tool", "", "two words \"quoted\" 中文"}, Stdin: stdin}}
}

func TestQAInitialRecipesAuthorCallsAndRetainOriginalPayloads(t *testing.T) {
	facts := qaRecipeFacts(t)
	for _, mode := range []qa.ReviewKind{qa.ReviewBlackbox, qa.ReviewWhitebox, qa.ReviewMerge} {
		for _, shared := range []bool{false, true} {
			t.Run(string(mode)+map[bool]string{false: "-case", true: "-shared"}[shared], func(t *testing.T) {
				input := semanticInput()
				input.Validation.Manifest.Binding.ReviewKind = mode
				input.Validation.Manifest.Cases = nil
				input.Validation.Manifest.SharedSteps = nil
				fields := `"publicEntry":"public-tool","preconditions":"none","steps":"run public-tool",`
				if mode == qa.ReviewWhitebox {
					fields = ""
				}
				raw := []byte(`{"cases":[{` + fields + `"scenario":"SUCCESS","oracle":"exact original output","operations":` + qaInvocationOperations + `}],"coverage":[[1],[1]]}`)
				if shared {
					raw = []byte(`{"cases":[{` + fields + `"scenario":"SUCCESS","oracle":"exact original output","sharedSteps":[1]}],"sharedSteps":[{"procedure":"prepare original recipe","artifacts":[{"read":5,"from":1,"to":1}],"operations":` + qaInvocationOperations + `}],"coverage":[[1],[1]]}`)
				}
				assertQARecipeReplay(t, input, raw, facts, func(event workflow.Event) {
					manifest := event.Result.Validation.Manifest
					got := manifest.Cases[0].Operations
					if shared {
						got = manifest.SharedSteps[0].Operations
						if !reflect.DeepEqual(manifest.SharedSteps[0].Artifacts, []string{"outputs/中文 raw"}) {
							t.Fatal("artifact bytes changed", manifest.SharedSteps)
						}
					}
					if !reflect.DeepEqual(got, qaExpectedOperations()) {
						t.Fatalf("read bytes changed: %#v", got)
					}
				})
			})
		}
	}
	input := semanticInput()
	input.Handler = "engine.qa.execution.v4"
	input.Validation.CommandCases = []string{"prior"}
	raw := []byte(`{"commands":[{"case":2,"operations":[{"kind":"SHELL","command":"./public-tool '%s\\n' '中文'\n","stdin":{"read":4,"from":2,"to":3}},{"kind":"ARGV","argv":["./public-tool","","two words \"quoted\" 中文"],"stdin":{"read":4,"from":2,"to":3}}]}]}`)
	stdin := " first line\nsecond 中文\n"
	want := []qa.Operation{
		{Kind: qa.OperationShell, Command: "./public-tool '%s\\n' '中文'\n", Stdin: stdin},
		{Kind: qa.OperationArgv, Argv: []string{"./public-tool", "", "two words \"quoted\" 中文"}, Stdin: stdin},
	}
	assertQARecipeReplay(t, input, raw, facts, func(event workflow.Event) {
		commands := event.Result.Validation.QACommands
		if len(commands) != 1 || commands[0].CaseID != "prior" || !event.Result.Validation.Checkpoint || !reflect.DeepEqual(commands[0].Operations, want) {
			t.Fatal("command binding lost issued identity, bytes or checkpoint", commands)
		}
	})
	for _, raw := range []string{`{"commands":[]}`, `{"commands":[{"case":2,"operations":[]}]}`, `{"commands":[{"case":2,"operations":[{"reuse":1}]}]}`, `{"commands":[{"case":2,"caseId":"other","operations":[{"kind":"SHELL","command":{"read":1,"from":2,"to":3}}]}]}`} {
		if _, err := DecodeResultWithFacts(input, "invalid", []byte(raw), "original-output", []string{}, facts); err == nil {
			t.Fatal("unissued command binding admitted", raw)
		}
	}
}

func assertQARecipeReplay(t *testing.T, input workflow.WorkerInput, raw []byte, facts []LocationFact, check func(workflow.Event)) {
	t.Helper()
	before, _ := json.Marshal(input)
	original := bytes.Clone(raw)
	if err := submissionError(input, raw, []string{}, facts); err != nil {
		t.Fatal("original source admission rejected", err)
	}
	event, err := DecodeResultWithFacts(input, "result", raw, "original-output", []string{}, facts)
	if err != nil {
		t.Fatal(err)
	}
	check(event)
	for _, continued := range []bool{false, true} {
		inputBytes, _ := json.Marshal(input)
		factBytes, _ := json.Marshal(facts)
		var restored workflow.WorkerInput
		var restoredFacts []LocationFact
		if err := json.Unmarshal(inputBytes, &restored); err != nil {
			t.Fatal(err)
		}
		if err := json.Unmarshal(factBytes, &restoredFacts); err != nil {
			t.Fatal(err)
		}
		if continued {
			restored.Validation.Interruption = &workflow.RecoveryRecord{}
		}
		repeated, err := DecodeResultWithFacts(restored, "result", original, "original-output", []string{}, restoredFacts)
		if err != nil || !reflect.DeepEqual(event, repeated) {
			t.Fatal("repeat/continued serialized source assembly changed", err)
		}
	}
	after, _ := json.Marshal(input)
	if !bytes.Equal(before, after) || !bytes.Equal(original, raw) {
		t.Fatal("assembly mutated issued input or source semantics")
	}
}

func TestQACommandCheckpointBindsThePreparedCalls(t *testing.T) {
	input := semanticInput()
	input.Handler = "engine.qa.execution.v4"
	input.Validation.CommandCases = []string{"new", "new", "prior"}
	input.Validation.CommandSources = []string{"shared:setup", "case:new", "case:prior"}
	const operation = `"operations":[{"kind":"ARGV","argv":["./documented-entry"]}]`
	body := []byte(`{"commands":[{"sharedStep":1,` + operation + `},{"case":2,` + operation + `}]}`)
	result, _, err := decodeRoleBody(input, body, nil)
	if err != nil {
		t.Fatal(err)
	}
	commands := result.Validation.QACommands
	if !result.Validation.Checkpoint || len(commands) != 2 || commands[0].CaseID != "new" || commands[0].Source != "shared:setup" || commands[1].CaseID != "prior" || commands[1].Source != "" {
		t.Fatal("partial binding changed the original call identities", commands)
	}
	for _, invalid := range []string{`{"commands":[]}`, `{"commands":[{"case":2,` + operation + `},null]}`, `{"commands":[{"case":3,` + operation + `}]}`} {
		if _, _, err := decodeRoleBody(input, []byte(invalid), nil); err == nil {
			t.Fatal("invalid calls accepted", invalid)
		}
	}
}

func TestQARecipeRevisionReusesArgumentsAndRetainsOriginalPayloads(t *testing.T) {
	facts := qaRecipeFacts(t)
	original := []qa.Operation{{Kind: qa.OperationArgv, Argv: []string{"original-tool", "", "retained 中文"}, Stdin: "old argv input"}, {Kind: qa.OperationShell, Command: "original shell", Stdin: "old shell input"}}
	for _, affected := range []bool{false, true} {
		input := retainedDesignInput()
		input.Validation.Manifest.Cases[0].Operations = original
		input.Validation.Manifest.SharedSteps[0].Operations = original
		input.Validation.Manifest.SharedSteps[0].Artifacts = []string{"old/path", "retained/path"}
		operations := `[{"reuse":2,"command":"printf '%s\\n' '中文'\nprintf '%s\\n' '\"quoted\"'\n","stdin":{"read":4,"from":2,"to":3}},{"reuse":1,"argv":[{"reuse":1},{"reuse":2},"two words \"quoted\" 中文",{"reuse":3}]}]`
		artifacts := `[{"reuse":2},{"read":5,"from":1,"to":1},{"reuse":2}]`
		raw := []byte(`{"cases":[{"case":1,"operations":` + operations + `}],"sharedSteps":[{"step":1,"operations":` + operations + `,"artifacts":` + artifacts + `}],"coverage":[null,null]}`)
		if affected {
			input.Validation.AffectedCases = []string{"keep"}
			raw = []byte(`{"cases":[{"case":1,"operations":` + operations + `}],"sharedSteps":[{"step":1,"operations":` + operations + `,"artifacts":` + artifacts + `}]}`)
		}
		assertQARecipeReplay(t, input, raw, facts, func(event workflow.Event) {
			want := []qa.Operation{qaExpectedOperations()[0], {Kind: qa.OperationArgv, Argv: []string{"original-tool", "", "two words \"quoted\" 中文", "retained 中文"}, Stdin: "old argv input"}}
			manifest := event.Result.Validation.Manifest
			if !reflect.DeepEqual(manifest.Cases[0].Operations, want) || !reflect.DeepEqual(manifest.SharedSteps[0].Operations, want) || !reflect.DeepEqual(manifest.SharedSteps[0].Artifacts, []string{"retained/path", "outputs/中文 raw", "retained/path"}) {
				t.Fatal("revision changed inherited bytes/order or source text", manifest)
			}
		})
	}
}

func TestQARecipeIdentityUsesAuthoredInvocationContent(t *testing.T) {
	input := semanticInput()
	input.Validation.Manifest.Cases = nil
	input.Validation.Manifest.SharedSteps = nil
	decode := func(command string) workflow.Event {
		t.Helper()
		value, _ := json.Marshal(map[string]any{"cases": []any{map[string]any{"scenario": "SUCCESS", "oracle": "output", "publicEntry": "app", "preconditions": "none", "steps": "run app", "operations": []any{map[string]any{"kind": "SHELL", "command": command}}}}, "coverage": [][]int{{1}, {1}}})
		event, err := DecodeResultWithFacts(input, "result", value, "output", []string{}, nil)
		if err != nil {
			t.Fatal(err)
		}
		return event
	}
	first, second := decode("printf first"), decode("printf second")
	if first.Result.Validation.Manifest.Cases[0].CaseID == second.Result.Validation.Manifest.Cases[0].CaseID {
		t.Fatal("new case identity lost its authored invocation content")
	}
	if !reflect.DeepEqual(first, decode("printf first")) {
		t.Fatal("the same authored invocation changed its identity")
	}
}

func TestQAOperationFormatSeparatesInvocationValuesAndOriginalPayloads(t *testing.T) {
	operation := operationFormat()["properties"].(map[string]any)
	if operation["command"].(map[string]any)["type"] != "string" {
		t.Fatal("command still exposes mechanical text sources")
	}
	argument := operation["argv"].(map[string]any)["items"].(map[string]any)["anyOf"].([]any)
	if len(argument) != 2 || !slices.Equal(sortedKeys(argument[1].(map[string]any)["properties"].(map[string]any)), []string{"reuse"}) {
		t.Fatal("arguments offer more than authored text or an original argument", argument)
	}
	source := operation["stdin"].(map[string]any)["anyOf"].([]any)[1].(map[string]any)["properties"].(map[string]any)
	if !slices.Equal(sortedKeys(source), []string{"from", "fromColumn", "parts", "read", "to", "toColumn"}) {
		t.Fatal("standard input lost its original source, columns or ordered parts", source)
	}
	input := semanticInput()
	input.Handler = "engine.qa.execution.v4"
	input.Validation.CommandCases = []string{"new"}
	if err := submissionError(input, []byte(`{"commands":[{"case":1,"operations":[]}]}`), nil, nil); err == nil {
		t.Fatal("a call without operations completed the preparation obligation")
	}
}

func TestQACallValuesRejectMechanicalTextSources(t *testing.T) {
	facts := []LocationFact{{Kind: "listing"}, {Kind: "requirement", Content: []byte("Build uses project-build; test uses project-tests.\n")}}
	for _, value := range []string{`{"read":2,"from":1,"to":1}`, `{"read":2,"from":1,"to":1,"fromColumn":1,"toColumn":5}`, `{"parts":[{"read":2,"from":1,"to":1}]}`} {
		for _, operation := range []string{`{"kind":"SHELL","command":` + value + `}`, `{"kind":"ARGV","argv":[` + value + `]}`} {
			for _, entry := range []string{"design", "revision", "preparation"} {
				input := semanticInput()
				raw := `{"cases":[{"scenario":"SUCCESS","oracle":"complete output","publicEntry":"app","preconditions":"none","steps":"run app","operations":[` + operation + `]}],"coverage":[[1],[1]]}`
				switch entry {
				case "design":
					input.Validation.Manifest.Cases = nil
					input.Validation.Manifest.SharedSteps = nil
				case "revision":
					input = retainedDesignInput()
					input.Validation.AffectedCases = []string{"keep"}
					raw = `{"cases":[{"case":1,"operations":[` + operation + `]}]}`
				case "preparation":
					input.Handler = "engine.qa.execution.v4"
					input.Validation.CommandCases = []string{"new"}
					raw = `{"commands":[{"case":1,"operations":[` + operation + `]}]}`
				}
				if err := submissionError(input, []byte(raw), nil, facts); err == nil {
					t.Fatalf("%s exposed a mechanical invocation source: %s", entry, operation)
				}
				if _, err := DecodeResultWithFacts(input, "invalid", []byte(raw), "native-source", []string{}, facts); err == nil {
					t.Fatalf("%s admitted a mechanical invocation source", entry)
				}
			}
		}
	}
}
