package worker

import (
	"encoding/json"
	"reflect"
	"slices"
	"strings"
	"testing"

	"formal-gates/internal/engine/definition"
	"formal-gates/internal/engine/qa"
	"formal-gates/internal/engine/workflow"
)

func TestQAOperationContextSeparatesOriginalInput(t *testing.T) {
	catalog := materialCatalog(t)
	for _, duty := range []string{definition.HandlerQADesign, definition.HandlerQAReview, definition.HandlerQAExecution, "compare"} {
		t.Run(duty, func(t *testing.T) {
			handler := duty
			if duty == "compare" {
				handler = definition.HandlerQAExecution
			}
			input := roleMaterialInput(handler, qa.ReviewBlackbox)
			v := input.Validation
			start := qa.Operation{Kind: qa.OperationArgv, Argv: []string{"tool", "prepare"}}
			original := qa.Operation{Kind: qa.OperationArgv, Argv: []string{"tool", "check", "two words"}, Stdin: "private implementation\r\n中文\n"}
			shared := qa.Operation{Kind: qa.OperationShell, Command: "tool setup", Stdin: "private setup\n"}
			v.Manifest.Cases[0].Operations = []qa.Operation{{Kind: qa.OperationShell, Command: "tool other", Stdin: "private sibling"}}
			v.Manifest.Cases[1].Operations = []qa.Operation{start, original}
			v.Manifest.Cases[1].SharedSteps = []string{"setup"}
			v.Manifest.SharedSteps[0].Operations = []qa.Operation{shared}
			switch duty {
			case definition.HandlerQAExecution:
				v.CommandCases, v.CommandSources = []string{"prior"}, []string{"shared:setup"}
				v.Manifest.SharedSteps[0].Operations = nil
			case "compare":
				v.RequiredCases, v.PendingCases = []string{"prior"}, []string{"prior"}
				fact := workflow.ExecutionFact{CaseID: "prior"}
				for i, op := range []qa.Operation{shared, start, original} {
					p := workflow.QACheckParameters{CaseID: "prior", Ordinal: i, Operation: op}
					fact.Operations = append(fact.Operations, workflow.ExecutionOperationFact{Parameters: workflow.CheckParameters{QA: &p}})
				}
				v.ExecutionFacts = []workflow.ExecutionFact{fact}
			}
			material, err := renderFixture(input, catalog)
			if err != nil {
				t.Fatal(err)
			}
			for _, issued := range []Material{material, reopenDuty(t, material)} {
				_, sections := contextBytes(t, issued.Input)
				entry := sections["cases"]
				if duty == "compare" {
					entry = sections["facts"][1].(map[string]any)["approvedCases"].([]any)
				}
				check := func(record any, section string, index, ordinal int, op qa.Operation) {
					t.Helper()
					body, err := json.Marshal(record)
					if err != nil || strings.Contains(string(body), "private") {
						t.Fatal("the operation description included standard input", err)
					}
					value := record.(map[string]any)["operations"].([]any)[ordinal-1].(map[string]any)
					ref := map[string]any{"section": section, "entry": index, "record": ordinal}
					if !reflect.DeepEqual(value["stdin"], ref) || sections[section][index-1].(ContextStreams)[ordinal] != op.Stdin ||
						op.Command != "" && value["command"] != op.Command || op.Argv != nil && !reflect.DeepEqual(value["argv"], op.Argv) {
						t.Fatal("operation or stream differs from the original", value)
					}
				}
				check(entry[len(entry)-1], "approvedStdin", 2, 2, original)
				if duty != definition.HandlerQAExecution {
					check(sections["sharedSteps"][0], "sharedStdin", 1, 1, shared)
				}
				if handler == definition.HandlerQAExecution && sections["approvedStdin"][0] != nil {
					t.Fatal("a sibling input was exposed outside the issued cases")
				}
			}
		})
	}
}

func TestRelatedCasesKeepDistinctInputReferences(t *testing.T) {
	input := roleMaterialInput(definition.HandlerValidationObservation, qa.ReviewBlackbox)
	v := input.Validation
	for _, body := range []string{"original input", "separate input"} {
		op := qa.Operation{Kind: qa.OperationShell, Command: "tool check", Stdin: body}
		m := qa.AcceptanceManifest{Cases: []qa.AcceptanceCase{{CaseID: "case", Operations: []qa.Operation{op}}}}
		v.Observation.Scopes = append(v.Observation.Scopes, workflow.ObservationScope{Manifest: m})
	}
	_, sections := contextBytes(t, input)
	for i, scope := range v.Observation.Scopes {
		op := sections["scopeCases"][i].(map[string]any)["operations"].([]any)[0].(map[string]any)
		ref := map[string]any{"section": "approvedStdin", "entry": i + 1, "record": 1}
		if !reflect.DeepEqual(op["stdin"], ref) || sections["approvedStdin"][i].(ContextStreams)[1] != scope.Manifest.Cases[0].Operations[0].Stdin {
			t.Fatal("related manifests shared an input position", op)
		}
	}
}

func TestCaseMaterialSeparatesOptionalFieldsFromMissingMethods(t *testing.T) {
	command := []qa.Operation{{Kind: qa.OperationArgv, Argv: []string{"tool", "check"}}}
	cases := map[qa.ReviewKind][]qa.AcceptanceCase{
		qa.ReviewBlackbox: {{CaseID: "steps", PublicEntry: "app", Preconditions: "none", Steps: "run app", Oracle: "exit 0"}, {CaseID: "command", Operations: command}},
		qa.ReviewWhitebox: {{CaseID: "test", TestRef: "pkg.TestApp", Oracle: "pass"}, {CaseID: "command", Operations: command}, {CaseID: "incomplete", Oracle: "pass"}},
	}
	for kind, entries := range cases {
		t.Run(string(kind), func(t *testing.T) {
			input := roleMaterialInput(definition.HandlerQAReview, kind)
			input.Validation.Manifest.Cases = entries
			_, sections := contextBytes(t, input)
			step := sections["sharedSteps"][0].(map[string]any)
			for _, entry := range append(slices.Clone(sections["cases"]), step) {
				for _, field := range []string{"files", "sharedSteps", "artifacts", "test"} {
					if value, shown := entry.(map[string]any)[field]; shown && reflect.ValueOf(value).Len() == 0 {
						t.Errorf("optional %s is presented as an unfilled field: %v", field, entry)
					}
				}
			}
			method := func(position int) any { return sections["cases"][position].(map[string]any)["operations"] }
			if commands, ok := method(1).([]any); !ok || len(commands) != 1 {
				t.Error("the declared command is not shown", method(1))
			}
			if kind == qa.ReviewBlackbox {
				for _, note := range []any{method(0), step["operations"]} {
					if text, ok := note.(string); !ok || !strings.Contains(text, "执行者") || !strings.Contains(text, "程序运行") {
						t.Errorf("who writes and runs the command is not stated: %v", note)
					}
				}
				return
			}
			if method(0) != nil {
				t.Error("a case with an exact test reference appears to lack a command", method(0))
			}
			if text, ok := method(2).(string); !ok || !strings.Contains(text, "缺少") {
				t.Error("a whitebox case without a test reference or command does not show the gap", method(2))
			}
		})
	}
}
