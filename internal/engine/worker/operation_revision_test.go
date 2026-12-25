package worker

import (
	"bytes"
	"encoding/json"
	"reflect"
	"strings"
	"testing"

	"formal-gates/internal/engine/qa"
	"formal-gates/internal/engine/workflow"
)

func TestOperationRevisionCarriesOriginalValuesAcrossDesignEntrypoints(t *testing.T) {
	original := []qa.Operation{
		{Kind: qa.OperationArgv, Argv: []string{"public-tool", "", "two words", "\"quoted\"", "中文"}, Stdin: " original input\n"},
		{Kind: qa.OperationShell, Command: "printf '%s' \"$value\"\n", Stdin: "shell input\n"},
	}
	added := qa.Operation{Kind: qa.OperationArgv, Argv: []string{"public-tool", "new-observation"}}
	for _, affected := range []bool{false, true} {
		t.Run(map[bool]string{false: "selected-originals", true: "affected-originals"}[affected], func(t *testing.T) {
			input := retainedDesignInput()
			input.Validation.Manifest.Cases[0].Operations = original
			input.Validation.Manifest.SharedSteps[0].Operations = original
			var raw []byte
			if affected {
				input.Validation.AffectedCases = []string{"keep"}
				raw = []byte(`{"cases":[{"case":1,"operations":[{"reuse":1},{"reuse":2},{"kind":"ARGV","argv":["public-tool","new-observation"]}]}],"sharedSteps":[{"step":1,"operations":[{"reuse":1},{"reuse":2},{"kind":"ARGV","argv":["public-tool","new-observation"]}]}]}`)
			} else {
				raw = []byte(`{"cases":[{"case":1,"operations":[{"reuse":1},{"reuse":2},{"kind":"ARGV","argv":["public-tool","new-observation"]}]}],"sharedSteps":[{"step":1,"operations":[{"reuse":1},{"reuse":2},{"kind":"ARGV","argv":["public-tool","new-observation"]}]}],"coverage":[null,null]}`)
			}
			before, _ := json.Marshal(input)
			originalRaw := bytes.Clone(raw)
			event, err := DecodeResultWithPaths(input, "result", raw, "original-semantic-proof", []string{})
			if err != nil {
				t.Fatal(err)
			}
			want := append(append([]qa.Operation{}, original...), added)
			manifest := event.Result.Validation.Manifest
			if !reflect.DeepEqual(manifest.Cases[0].Operations, want) || !reflect.DeepEqual(manifest.SharedSteps[0].Operations, want) || event.Result.PayloadDigest != "original-semantic-proof" {
				t.Fatal("append changed original command bytes or lost original output evidence", manifest)
			}
			for _, interruption := range []*workflow.RecoveryRecord{nil, {}} {
				input.Validation.Interruption = interruption
				repeated, err := DecodeResultWithPaths(input, "result", raw, "original-semantic-proof", []string{})
				if err != nil || !reflect.DeepEqual(event, repeated) {
					t.Fatal("repeated or continued input used different operation assembly", err)
				}
			}
			input.Validation.Interruption = nil
			after, _ := json.Marshal(input)
			if !bytes.Equal(before, after) || !bytes.Equal(originalRaw, raw) {
				t.Fatal("operation revision mutated original input or raw semantic bytes")
			}
		})
	}
}

func TestOperationRevisionChangesOnlyPresentFieldsAndUsesFinalOrder(t *testing.T) {
	input := retainedDesignInput()
	original := []qa.Operation{
		{Kind: qa.OperationArgv, Argv: []string{"public-tool", "", "two words"}, Stdin: " original input\n"},
		{Kind: qa.OperationShell, Command: "printf '%s' \"$value\"\n", Stdin: "shell input\n"},
	}
	input.Validation.AffectedCases = []string{"keep"}
	input.Validation.Manifest.Cases[0].Operations = original
	input.Validation.Manifest.SharedSteps[0].Operations = original
	for _, sample := range []struct {
		name, operations string
		want             []qa.Operation
	}{
		{"change-stdin", `[{"reuse":1,"stdin":"changed input\n"},{"reuse":2,"stdin":""}]`, []qa.Operation{{Kind: original[0].Kind, Argv: original[0].Argv, Stdin: "changed input\n"}, {Kind: original[1].Kind, Command: original[1].Command}}},
		{"change-argv", `[{"reuse":1,"argv":["new-tool","new argument"]},{"reuse":2}]`, []qa.Operation{{Kind: original[0].Kind, Argv: []string{"new-tool", "new argument"}, Stdin: original[0].Stdin}, original[1]}},
		{"change-command", `[{"reuse":1},{"reuse":2,"command":"printf changed\n"}]`, []qa.Operation{original[0], {Kind: original[1].Kind, Command: "printf changed\n", Stdin: original[1].Stdin}}},
		{"reorder", `[{"reuse":2},{"reuse":1}]`, []qa.Operation{original[1], original[0]}},
		{"delete-original", `[{"reuse":2}]`, []qa.Operation{original[1]}},
		{"clear", `[]`, []qa.Operation{}},
		{"change-kind", `[{"reuse":1,"kind":"SHELL","command":"printf converted"},{"reuse":2,"kind":"ARGV","argv":["new-tool"]}]`, []qa.Operation{{Kind: qa.OperationShell, Command: "printf converted", Stdin: original[0].Stdin}, {Kind: qa.OperationArgv, Argv: []string{"new-tool"}, Stdin: original[1].Stdin}}},
	} {
		t.Run(sample.name, func(t *testing.T) {
			for _, affected := range []bool{true, false} {
				raw := []byte(`{"cases":[{"case":1,"operations":` + sample.operations + `}],"sharedSteps":[{"step":1,"operations":` + sample.operations + `}]}`)
				if affected {
					input.Validation.AffectedCases = []string{"keep"}
				} else {
					input.Validation.AffectedCases = nil
					raw = []byte(`{"cases":[{"case":1,"operations":` + sample.operations + `}],"sharedSteps":[{"step":1,"operations":` + sample.operations + `}],"coverage":[null,null]}`)
				}
				event, err := DecodeResultWithPaths(input, "result", raw, "original-output", []string{})
				if err != nil {
					t.Fatal(err)
				}
				manifest := event.Result.Validation.Manifest
				if !reflect.DeepEqual(manifest.Cases[0].Operations, sample.want) || !reflect.DeepEqual(manifest.SharedSteps[0].Operations, sample.want) {
					t.Fatal("explicit sequence or field inheritance differed from requested semantics", affected, manifest)
				}
			}
		})
	}
	if !reflect.DeepEqual(input.Validation.Manifest.Cases[0].Operations, original) || !reflect.DeepEqual(input.Validation.Manifest.SharedSteps[0].Operations, original) {
		t.Fatal("local changes mutated original operation storage")
	}
}

func TestOperationRevisionRejectsIncompleteOrConflictingInvocations(t *testing.T) {
	input := retainedDesignInput()
	input.Validation.AffectedCases = []string{"keep"}
	input.Validation.Manifest.Cases[0].Operations = append(input.Validation.Manifest.Cases[0].Operations, qa.Operation{Kind: qa.OperationShell, Command: "printf original", Stdin: "shell original input"})
	input.Validation.Manifest.SharedSteps[0].Operations = input.Validation.Manifest.Cases[0].Operations
	for _, operations := range []string{
		`[{"reuse":0,"kind":"ARGV","argv":["tool"]}]`,
		`[{"reuse":-1}]`, `[{"reuse":99}]`,
		`[{"reuse":1,"kind":"SHELL","command":"printf converted","argv":["conflicting-tool"]}]`,
		`[{"reuse":1,"kind":"SHELL"}]`,
		`[{"reuse":2,"kind":"ARGV"}]`,
		`[{"reuse":2,"kind":"ARGV","argv":["tool"],"command":"printf conflict"}]`,
		`[{"reuse":1,"kind":"ARGV","command":"printf conflict","argv":["tool"]}]`,
		`[{"reuse":1,"argv":[]}]`,
		`[{"reuse":1,"command":"printf conflict"}]`,
		`[{"kind":"ARGV"}]`, `[{"argv":["tool"]}]`,
		`[{"kind":"SHELL"}]`, `[{"kind":"SHELL","command":" "}]`,
		`[{"kind":"ARGV","argv":["tool"],"command":"printf conflict"}]`,
		`[{"kind":"SHELL","command":"printf conflict","argv":["tool"]}]`,
		`[{"reuse":1,"remove":true}]`,
	} {
		for _, raw := range []string{
			`{"cases":[{"case":1,"operations":` + operations + `}]}`,
			`{"cases":[{"case":1}],"sharedSteps":[{"step":1,"operations":` + operations + `}]}`,
		} {
			if _, err := DecodeResultWithPaths(input, "invalid", []byte(raw), "original-output", []string{}); err == nil || !strings.Contains(err.Error(), "operations 第 1 项") {
				t.Fatal("incomplete, unknown or conflicting invocation admitted or not located", raw, err)
			}
		}
	}
	input.Validation.AffectedCases = nil
	for _, raw := range []string{
		`{"cases":[{"scenario":"SUCCESS","oracle":"new oracle","publicEntry":"app","preconditions":"none","steps":"run app","operations":[{"reuse":1}]}],"coverage":[null,null]}`,
		`{"cases":[{"scenario":"SUCCESS","oracle":"new oracle","publicEntry":"app","preconditions":"none","steps":"run app","operations":[{"kind":"ARGV"}]}],"coverage":[null,null]}`,
		`{"cases":[],"sharedSteps":[{"procedure":"new preparation","operations":[{"reuse":1}]}],"coverage":[null,null]}`,
		`{"cases":[],"sharedSteps":[{"procedure":"new preparation","operations":[{"kind":"SHELL"}]}],"coverage":[null,null]}`,
	} {
		if _, err := DecodeResultWithPaths(input, "invalid", []byte(raw), "original-output", []string{}); err == nil || !strings.Contains(err.Error(), "operations 第 1 项") {
			t.Fatal("new item admitted an inherited or incomplete operation, or did not locate it", raw, err)
		}
	}
}
