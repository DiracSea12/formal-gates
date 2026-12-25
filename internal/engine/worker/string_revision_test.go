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

func TestStringRevisionPreservesOriginalValuesAcrossDesignEntrypoints(t *testing.T) {
	originalArgv := []string{"public-tool", "", "two words", "\"quoted\"", "中文"}
	originalArtifacts := []string{"outputs/raw one", "results/中文"}
	for _, affected := range []bool{false, true} {
		for _, sample := range []struct {
			name, argv, artifacts   string
			wantArgv, wantArtifacts []string
		}{
			{"append", `[{"reuse":1},{"reuse":2},{"reuse":3},{"reuse":4},{"reuse":5},"new-flag"]`, `[{"reuse":1},{"reuse":2},"metrics/new"]`, append(append([]string{}, originalArgv...), "new-flag"), []string{"outputs/raw one", "results/中文", "metrics/new"}},
			{"reorder-delete-repeat", `[{"reuse":1},{"reuse":5},{"reuse":4},{"reuse":2},{"reuse":5}]`, `[{"reuse":2},{"reuse":1},{"reuse":2}]`, []string{"public-tool", "中文", "\"quoted\"", "", "中文"}, []string{"results/中文", "outputs/raw one", "results/中文"}},
			{"replace", `["new-tool","","new \"quoted\" value","新参数"]`, `["new artifact","新产物"]`, []string{"new-tool", "", "new \"quoted\" value", "新参数"}, []string{"new artifact", "新产物"}},
			{"clear-artifacts", `[{"reuse":1}]`, `[]`, []string{"public-tool"}, []string{}},
		} {
			t.Run(sample.name+map[bool]string{false: "-selected", true: "-affected"}[affected], func(t *testing.T) {
				input := retainedDesignInput()
				original := qa.Operation{Kind: qa.OperationArgv, Argv: originalArgv, Stdin: " original input\n"}
				input.Validation.Manifest.Cases[0].Operations = []qa.Operation{original}
				input.Validation.Manifest.SharedSteps[0].Operations = []qa.Operation{original}
				input.Validation.Manifest.SharedSteps[0].Artifacts = originalArtifacts
				operation := `"operations":[{"reuse":1,"argv":` + sample.argv + `}]`
				raw := []byte(`{"cases":[{"case":1,` + operation + `}],"sharedSteps":[{"step":1,` + operation + `,"artifacts":` + sample.artifacts + `}]}`)
				if affected {
					input.Validation.AffectedCases = []string{"keep"}
				} else {
					raw = []byte(`{"cases":[{"case":1,` + operation + `}],"sharedSteps":[{"step":1,` + operation + `,"artifacts":` + sample.artifacts + `}],"coverage":[null,null]}`)
				}
				before, _ := json.Marshal(input)
				originalRaw := bytes.Clone(raw)
				event, err := DecodeResultWithPaths(input, "result", raw, "original-output", []string{})
				if err != nil {
					t.Fatal(err)
				}
				manifest := event.Result.Validation.Manifest
				want := []qa.Operation{{Kind: original.Kind, Argv: sample.wantArgv, Stdin: original.Stdin}}
				if !reflect.DeepEqual(manifest.Cases[0].Operations, want) || !reflect.DeepEqual(manifest.SharedSteps[0].Operations, want) || !reflect.DeepEqual(manifest.SharedSteps[0].Artifacts, sample.wantArtifacts) || event.Result.PayloadDigest != "original-output" {
					t.Fatal("array assembly changed selected original values or output identity", manifest)
				}
				for _, interruption := range []*workflow.RecoveryRecord{nil, {}} {
					input.Validation.Interruption = interruption
					repeated, err := DecodeResultWithPaths(input, "result", raw, "original-output", []string{})
					if err != nil || !reflect.DeepEqual(event, repeated) {
						t.Fatal("replay or continuation changed array assembly", err)
					}
				}
				input.Validation.Interruption = nil
				after, _ := json.Marshal(input)
				if !bytes.Equal(before, after) || !bytes.Equal(raw, originalRaw) {
					t.Fatal("array revision mutated original material or semantic bytes")
				}
				manifest.Cases[0].Operations[0].Argv[0] = "changed result only"
				manifest.SharedSteps[0].Artifacts = append(manifest.SharedSteps[0].Artifacts, "result only")
				if input.Validation.Manifest.Cases[0].Operations[0].Argv[0] != "public-tool" || !reflect.DeepEqual(input.Validation.Manifest.SharedSteps[0].Artifacts, originalArtifacts) {
					t.Fatal("assembled array aliases original storage")
				}
			})
		}
	}
}

func TestStringRevisionRetainsOmittedFieldsAndCreatesNewArrays(t *testing.T) {
	input := retainedDesignInput()
	input.Validation.Manifest.SharedSteps[0].Artifacts = []string{"outputs/raw one", "results/中文"}
	for _, affected := range []bool{false, true} {
		raw := `{"cases":[{"case":1}],"sharedSteps":[{"step":1}],"coverage":[null,null]}`
		if affected {
			raw = `{"cases":[{"case":1}],"sharedSteps":[{"step":1}]}`
			input.Validation.AffectedCases = []string{"keep"}
		}
		event, err := DecodeResultWithPaths(input, "result", []byte(raw), "original-output", []string{})
		if err != nil || !reflect.DeepEqual(event.Result.Validation.Manifest.Cases[0].Operations, input.Validation.Manifest.Cases[0].Operations) || !reflect.DeepEqual(event.Result.Validation.Manifest.SharedSteps[0].Artifacts, input.Validation.Manifest.SharedSteps[0].Artifacts) {
			t.Fatal("omitted field failed to inherit its original array", err)
		}
	}
	input.Validation.AffectedCases = nil
	raw := []byte(`{"cases":[{"scenario":"SUCCESS","oracle":"new oracle","publicEntry":"new-tool","preconditions":"none","steps":"run new-tool","operations":[{"kind":"ARGV","argv":["new-tool","","two words","\"quoted\"","中文"]}]}],"sharedSteps":[{"procedure":"new preparation","artifacts":["new path","新产物"],"operations":[{"kind":"ARGV","argv":["prepare-tool"]}]}],"coverage":[null,null]}`)
	event, err := DecodeResultWithPaths(input, "result", raw, "original-output", []string{})
	if err != nil {
		t.Fatal(err)
	}
	manifest := event.Result.Validation.Manifest
	if len(manifest.Cases) != len(input.Validation.Manifest.Cases)+1 || len(manifest.SharedSteps) != len(input.Validation.Manifest.SharedSteps)+1 || !reflect.DeepEqual(manifest.Cases[len(manifest.Cases)-1].Operations[0].Argv, []string{"new-tool", "", "two words", "\"quoted\"", "中文"}) || !reflect.DeepEqual(manifest.SharedSteps[len(manifest.SharedSteps)-1].Artifacts, []string{"new path", "新产物"}) {
		t.Fatal("new semantic strings changed during assembly", manifest)
	}
}

func TestStringRevisionRejectsUnissuedPositionsAndIncompatibleKindReuse(t *testing.T) {
	input := retainedDesignInput()
	for _, affected := range []bool{false, true} {
		for _, fields := range []string{
			`"operations":[{"reuse":1,"argv":[{"reuse":0}]}]`,
			`"operations":[{"reuse":1,"argv":[{"reuse":99}]}]`,
			`"operations":[{"reuse":1,"argv":[{}]}]`,
			`"operations":[{"reuse":1,"argv":[{"reuse":1,"value":"copy"}]}]`,
			`"operations":[{"reuse":1,"kind":"SHELL","command":"printf converted","argv":[{"reuse":1}]}]`,
		} {
			input.Validation.AffectedCases = nil
			raw := `{"cases":[{"case":1,` + fields + `}],"coverage":[null,null]}`
			if affected {
				input.Validation.AffectedCases = []string{"keep"}
				raw = `{"cases":[{"case":1,` + fields + `}]}`
			}
			if _, err := DecodeResultWithPaths(input, "invalid", []byte(raw), "original-output", []string{}); err == nil || !strings.Contains(err.Error(), "operations 第 1 项") {
				t.Fatal("invalid or incompatible element selection admitted or not located", raw, err)
			}
		}
	}
	input.Validation.AffectedCases = nil
	for raw, place := range map[string]string{
		`{"cases":[{"scenario":"SUCCESS","oracle":"new oracle","publicEntry":"app","preconditions":"none","steps":"run app","operations":[{"kind":"ARGV","argv":[{"reuse":1}]}]}],"coverage":[null,null]}`: "argv 第 1 项",
		`{"cases":[],"sharedSteps":[{"procedure":"new preparation","artifacts":[{"reuse":1}]}],"coverage":[null,null]}`:                                                                                    "artifacts 第 1 项",
		`{"cases":[],"sharedSteps":[{"step":1,"artifacts":[{"reuse":99}]}],"coverage":[null,null]}`:                                                                                                        "artifacts 第 1 项",
	} {
		if _, err := DecodeResultWithPaths(input, "invalid", []byte(raw), "original-output", []string{}); err == nil || !strings.Contains(err.Error(), place) {
			t.Fatal("new or unissued artifact selection admitted or not located", raw, err)
		}
	}
}
