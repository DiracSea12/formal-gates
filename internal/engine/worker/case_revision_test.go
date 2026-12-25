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

func TestCaseRevisionKeepsUntouchedContentAndFillsIssuedIDs(t *testing.T) {
	input := retainedDesignInput()
	input.Validation.AffectedCases = []string{"change", "keep"}
	before, _ := json.Marshal(input)
	raw := []byte(`{"cases":[{"case":2,"oracle":"corrected success"},{"case":1,"preconditions":"initialize the corrected fixture"}],"sharedSteps":[{"step":1,"procedure":"prepare the corrected fixture"}]}`)
	result, err := DecodeResultWithPaths(input, "result", raw, "original-revision-output", []string{})
	if err != nil {
		t.Fatal(err)
	}
	manifest := result.Result.Validation.Manifest
	if len(manifest.Cases) != 3 || manifest.Cases[0].CaseID != "keep" || manifest.Cases[1].CaseID != "change" || manifest.Cases[2].CaseID != "delete" || manifest.Cases[0].Preconditions != "initialize the corrected fixture" || manifest.Cases[1].Oracle != "corrected success" || !reflect.DeepEqual(manifest.Cases[2], input.Validation.Manifest.Cases[2]) || !reflect.DeepEqual(manifest.Edges, input.Validation.Manifest.Edges) || !reflect.DeepEqual(manifest.SharedSteps[1], input.Validation.Manifest.SharedSteps[1]) || manifest.SharedSteps[0].Procedure != "prepare the corrected fixture" {
		t.Fatal("revision lost exact issued IDs/order, original untouched cases, shared content or coverage")
	}
	for index := range input.Validation.Manifest.Cases {
		if manifest.Cases[index].Scenario != input.Validation.Manifest.Cases[index].Scenario {
			t.Fatal("omitted scenario changed its approved classification")
		}
	}
	if !reflect.DeepEqual(manifest.Cases[0].Operations, input.Validation.Manifest.Cases[0].Operations) || !reflect.DeepEqual(manifest.Cases[0].Files, input.Validation.Manifest.Cases[0].Files) || result.Result.PayloadDigest != "original-revision-output" {
		t.Fatal("revision lost issued command bytes, files or original output evidence")
	}
	after, _ := json.Marshal(input)
	if !bytes.Equal(before, after) {
		t.Fatal("revision mutated its original input")
	}
}

func TestCaseRevisionRejectsManualRetentionAndIdentityOrMissingDuty(t *testing.T) {
	input := retainedDesignInput()
	input.Validation.AffectedCases = []string{"change"}
	for _, sample := range []struct{ raw, defect string }{
		{`{"retainCases":[1,2,3],"cases":[{"case":2}]}`, "retainCases："},
		{`{"cases":[{"case":2}],"coverage":[null,null]}`, "coverage："},
		{`{"cases":[{"case":2,"caseId":"change","oracle":"corrected"}]}`, "cases 第 1 项（原编号 2）.caseId："},
		{`{"cases":[]}`, "缺少受影响的用例 2"},
		{`{"cases":[{"case":2},{"case":2}]}`, "用例 2 给出了不止一次"},
		{`{"cases":[{"case":2},{"case":3}]}`, "cases 第 2 项（原编号 3）：本次只能修改用例 2"},
		{`{"cases":[{"case":2}],"sharedSteps":[{"step":1,"id":"setup","procedure":"corrected"}]}`, "sharedSteps 第 1 项（原编号 1）.id："},
	} {
		if _, err := DecodeResultWithPaths(input, "result", []byte(sample.raw), "original-output", []string{}); err == nil || !strings.Contains(err.Error(), sample.defect) {
			t.Fatalf("unissued or copied revision admitted: %s, %v", sample.raw, err)
		}
	}
	result, err := DecodeResultWithPaths(input, "result", []byte(`{"cases":[{"case":2,"oracle":""}]}`), "original-output", []string{})
	if err != nil || result.Result.Validation.Manifest.Cases[1].Oracle != "" {
		t.Fatal("an explicit semantic clear was confused with retaining a field", err)
	}
}

// A case may leave its commands to the executor, who writes them from the steps.
func TestDesignLeavesCommandsToTheExecutor(t *testing.T) {
	input := retainedDesignInput()
	added := decodeSemantic(t, input, json.RawMessage(`{"cases":[{"scenario":"FAILURE","publicEntry":"app","preconditions":"one row","steps":"count captured rows","oracle":"all rows present"}],"coverage":[[4],null]}`)).Validation.Manifest
	if last := added.Cases[len(added.Cases)-1]; last.Steps != "count captured rows" || len(last.Operations) != 0 {
		t.Fatal("the case without commands was not kept as written", last)
	}
}

func TestDesignKeepsItsExactTest(t *testing.T) {
	input := semanticInput()
	input.Validation.Manifest.Binding.ReviewKind = qa.ReviewWhitebox
	input.Validation.AffectedCases = []string{"new"}
	const fields = `"oracle":"check captured data"`
	facts := []LocationFact{{Kind: "read", Paths: []string{"rows_test.go"}, Content: []byte("package rows\nimport \"testing\"\nfunc TestRows(t *testing.T) {}\n")}}
	for _, selection := range []string{`,"test":{"read":1,"symbol":1}`, ""} {
		raw := []byte(`{"cases":[{"case":1,` + fields + selection + `}]}`)
		if err := submissionError(input, raw, []string{}, facts); err != nil {
			t.Fatal(err)
		}
		event, err := DecodeResultWithFacts(input, "design", raw, "original-source", []string{}, facts)
		if err != nil || event.Result.Validation.Manifest.Cases[0].TestRef != "rows_test.go::TestRows" {
			t.Fatal("exact test was not retained for independent review", err)
		}
		input.Validation.Manifest = *event.Result.Validation.Manifest
	}
}

func TestRevisionCompletesOnlyTheMissingInvocationsThatRemain(t *testing.T) {
	input := retainedDesignInput()
	v := input.Validation
	v.Manifest.Cases[0].Operations, v.Manifest.SharedSteps[0].Operations = nil, nil
	v.AffectedCases = []string{"keep"}
	v.RevisionInstruction = &workflow.QARevisionInstruction{
		Request: &workflow.ValidationRequest{Category: "CASE_EXECUTABILITY", AffectedCases: v.AffectedCases},
		Execution: &workflow.QARevisionExecution{
			CommandCases: []string{"keep", "keep"}, CommandSources: []string{"shared:setup", "case:keep"}, NoValidSubmission: true,
		},
	}
	const prepare = `"operations":[{"kind":"ARGV","argv":["go","env","GOVERSION"]}]`
	const execute = `"operations":[{"kind":"ARGV","argv":["go","version"]}]`
	check := func(raw string, missing string) *qa.AcceptanceManifest {
		t.Helper()
		err := submissionError(input, []byte(raw), nil, nil)
		event, replay := DecodeResult(input, "revision", []byte(raw), "original-source")
		if missing != "" {
			if err == nil || replay == nil || err.Error() != replay.Error() || !strings.Contains(err.Error(), "operations") || !strings.Contains(err.Error(), missing) {
				t.Fatalf("incomplete %s not rejected at submission and recovery: %v, %v", missing, err, replay)
			}
			return nil
		}
		if err != nil || replay != nil {
			t.Fatal("valid correction rejected", raw, err, replay)
		}
		return event.Result.Validation.Manifest
	}
	check(`{"cases":[{"case":1,`+execute+`}]}`, "sharedSteps")
	v.Manifest.Cases[1].SharedSteps = []string{"setup"}
	check(`{"cases":[{"case":1,`+execute+`}]}`, "")
	v.RevisionInstruction.Request.AffectedCases = []string{"keep", "change"}
	v.RevisionInstruction.ReviewFeedback = &qa.ReviewResult{CaseDecisions: []qa.ReviewDecision{{ID: "keep", Status: qa.StatusFail}, {ID: "change", Status: qa.StatusPass}}}
	check(`{"answers":[{"kind":"case","entry":1,"accept":true,"reason":"nothing runs the program"}],"cases":[{"case":1,`+execute+`}]}`, "")
	v.RevisionInstruction.Request.AffectedCases, v.RevisionInstruction.ReviewFeedback = v.AffectedCases, nil
	v.Manifest.Cases[1].SharedSteps = nil
	check(`{"checkpoint":true,"cases":[{"case":1,"steps":"use the installed program"}]}`, "checkpoint")
	check(`{"checkpoint":true,"cases":[{"case":1,"sharedSteps":[]}],"removeSharedSteps":[1]}`, "")
	check(`{"removeCases":[1],"removeSharedSteps":[1]}`, "")
	check(`{"cases":[{"case":1,"sharedSteps":[],`+execute+`}],"removeSharedSteps":[1]}`, "")
	v.Manifest = *check(`{"cases":[{"case":1}],"sharedSteps":[{"step":1,`+prepare+`}],"checkpoint":true}`, "")
	check(`{"cases":[{"case":1,"steps":"use the installed program"}]}`, "cases")
	complete := check(`{"cases":[{"case":1,`+execute+`}]}`, "")
	if !reflect.DeepEqual(complete.SharedSteps, v.Manifest.SharedSteps) || !reflect.DeepEqual(complete.Cases[1:], v.Manifest.Cases[1:]) || !reflect.DeepEqual(complete.Cases[0].Operations[0].Argv, []string{"go", "version"}) {
		t.Fatal("completing the missing call rewrote prior progress or unrelated cases", complete)
	}
	v.Manifest = *complete
	check(`{"checkpoint":true,"cases":[{"case":1,"steps":"inspect the installed version"}]}`, "checkpoint")
	check(`{"cases":[{"case":1,"steps":"inspect the installed version"}]}`, "")
}

func TestDesignAddsAndRemovesSharedPreparation(t *testing.T) {
	input := retainedDesignInput()
	raw := json.RawMessage(`{"cases":[{"case":1,"sharedSteps":[3]}],"sharedSteps":[{"procedure":"verify the captured log","operations":[{"kind":"ARGV","argv":["./verify-log","trace.log"]}]}],"coverage":[null,null]}`)
	manifest := decodeSemantic(t, input, raw).Validation.Manifest
	shared := manifest.SharedSteps[2]
	if shared.Procedure != "verify the captured log" ||
		!reflect.DeepEqual(shared.Operations, []qa.Operation{{Kind: qa.OperationArgv, Argv: []string{"./verify-log", "trace.log"}}}) ||
		!reflect.DeepEqual(manifest.Cases[0].SharedSteps, []string{shared.ID}) || !reflect.DeepEqual(manifest.SharedSteps[:2], input.Validation.Manifest.SharedSteps) {
		t.Fatal("a new shared step must be added once and used by its case")
	}
	input.Validation.Manifest = *manifest
	removed := decodeSemantic(t, input, json.RawMessage(`{"cases":[],"removeCases":[1],"removeSharedSteps":[3],"coverage":[null,null]}`)).Validation.Manifest
	input.Validation.AffectedCases = []string{"keep"}
	scoped := decodeSemantic(t, input, json.RawMessage(`{"removeCases":[1],"removeSharedSteps":[3]}`)).Validation.Manifest
	if !reflect.DeepEqual(scoped, removed) || !reflect.DeepEqual(scoped.Cases, manifest.Cases[1:]) || !reflect.DeepEqual(scoped.SharedSteps, manifest.SharedSteps[:2]) {
		t.Fatal("a removal must take away only the selected entries")
	}
	for _, mixed := range []string{
		`{"removeCases":[1],"cases":[{"case":1}],"removeSharedSteps":[3]}`,
		`{"removeCases":[1],"removeSharedSteps":[3],"sharedSteps":[{"step":3}]}`,
	} {
		if err := submissionError(input, []byte(mixed), nil, nil); err == nil {
			t.Fatal("a removed entry was revised in the same submission", mixed)
		}
	}
}

func TestWhiteboxInvocationSelection(t *testing.T) {
	const test = `"test":{"read":1,"symbol":1}`
	const command = `"operations":[{"kind":"ARGV","argv":["go","test","."]}]`
	facts := []LocationFact{{Kind: "read", Paths: []string{"rows_test.go"}, Content: []byte("package rows\nimport \"testing\"\nfunc TestRows(t *testing.T) {}\n")}}
	for _, mode := range []string{"selected", "affected"} {
		t.Run(mode, func(t *testing.T) {
			input := semanticInput()
			v := input.Validation
			m := &v.Manifest
			m.Binding.ReviewKind = qa.ReviewWhitebox
			m.Sources = []string{"alpha"}
			m.Points = m.Points[:1]
			m.SharedSteps = nil
			operations := []qa.Operation{{Kind: qa.OperationArgv, Argv: []string{"go", "test", "."}}}
			m.Cases = []qa.AcceptanceCase{{CaseID: "rows", Scenario: "SUCCESS", Operations: operations, Oracle: "check rows", Files: []string{"input.data"}}}
			m.Edges = []qa.CoverageEdge{{ReviewKind: qa.ReviewWhitebox, SourceID: "alpha", PointID: "one", CaseID: "rows"}}
			v.Contract.RequiredSources = qa.RequiredSources{Binding: m.Binding.SourceBinding, Sources: []qa.RequiredSource{{SourceID: "alpha", Category: qa.ProductRequirement, Applicability: qa.QAApplicability}}}
			if mode != "selected" {
				v.AffectedCases = []string{"rows"}
			}
			body := func(method string) []byte {
				fields := `"oracle":"reject missing rows",` + method
				if mode == "selected" {
					return []byte(`{"cases":[{"case":1,` + fields + `}],"coverage":[null]}`)
				}
				return []byte(`{"cases":[{"case":1,` + fields + `}]}`)
			}
			for _, method := range []string{test + "," + command, test, command} {
				v.Contract.Manifests[0] = *m
				if err := v.Contract.Validate(); err != nil {
					t.Fatal(err)
				}
				raw := body(method)
				live := submissionError(input, raw, []string{"input.data", "rows_test.go"}, facts)
				event, err := DecodeResultWithFacts(input, "design", raw, "source", []string{"input.data", "rows_test.go"}, facts)
				if method == test+","+command {
					if live == nil || err == nil || !strings.Contains(live.Error(), "operations") || !strings.Contains(live.Error(), "test") {
						t.Error("conflicting invocation", live, err)
					}
					continue
				}
				if live != nil || err != nil {
					t.Fatal(method, live, err)
				}
				result := event.Result.Validation.Manifest
				v.Contract.Manifests[0] = *result
				if err := v.Contract.Validate(); err != nil {
					t.Fatal(method, err)
				}
				want := m.Cases[0]
				want.Oracle = "reject missing rows"
				want.Files = []string{"rows_test.go", "input.data"}
				if method == test {
					want.Operations, want.TestRef = nil, "rows_test.go::TestRows"
				} else {
					want.Operations, want.TestRef = operations, ""
				}
				if !reflect.DeepEqual(result.Cases[0], want) || !reflect.DeepEqual(result.Edges, m.Edges) {
					t.Fatal(method, result)
				}
				*m = *result
			}
		})
	}
}
