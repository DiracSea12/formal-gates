package worker

import (
	"formal-gates/internal/engine/qa"
	"formal-gates/internal/engine/workflow"
	"reflect"
	"testing"
)

func TestDesignSelectedItemsRetainOmittedSemantics(t *testing.T) {
	operation := qa.Operation{Kind: qa.OperationArgv, Argv: []string{"./app", "original input"}}
	original := qa.AcceptanceCase{CaseID: "issued-case", Scenario: "SUCCESS", PublicEntry: "./app", Preconditions: "built original app", Steps: "run original input", Oracle: "original output", Operations: []qa.Operation{operation}, SharedSteps: []string{"issued-step"}, Files: []string{"app_test.go"}, TestRef: "app_test.go#TestOriginal"}
	shared := qa.SharedStep{ID: "issued-step", Procedure: "prepare original input", Artifacts: []string{"prepared.txt"}, Independent: true, Operations: []qa.Operation{operation}, Files: []string{"setup_test.go"}}
	input := workflow.WorkerInput{InputCodec: workflow.WorkerInputCodec, OutputCodec: OutputCodec, Handler: "engine.qa.design.v6", Validation: &workflow.ValidationInput{Manifest: qa.AcceptanceManifest{Binding: qa.ManifestBinding{ReviewKind: qa.ReviewWhitebox}, Cases: []qa.AcceptanceCase{original}, SharedSteps: []qa.SharedStep{shared}}}}
	value, _, err := decodeRoleBody(input, []byte(`{"cases":[{"case":1,"oracle":"new output"}],"sharedSteps":[{"step":1,"procedure":"new preparation"}],"coverage":[]}`), nil)
	if err != nil {
		t.Fatal(err)
	}
	item := value.Validation.Manifest.Cases[0]
	expected := original
	expected.Oracle = "new output"
	if !reflect.DeepEqual(item, expected) {
		t.Fatalf("partial case changed omitted values: %#v", item)
	}
	step := value.Validation.Manifest.SharedSteps[0]
	if step.ID != shared.ID || step.Procedure != "new preparation" || !step.Independent || !reflect.DeepEqual(step.Artifacts, shared.Artifacts) || !reflect.DeepEqual(step.Operations, shared.Operations) {
		t.Fatal("partial shared step changed omitted values", step)
	}
	if !reflect.DeepEqual(step.Files, shared.Files) {
		t.Fatal("omission changed shared file relations")
	}
	value, _, err = decodeRoleBody(input, []byte(`{"cases":[{"case":1,"operations":[],"sharedSteps":[]}],"sharedSteps":[{"step":1,"artifacts":[],"independent":false}],"coverage":[]}`), nil)
	if err != nil {
		t.Fatal(err)
	}
	if len(value.Validation.Manifest.Cases[0].Operations) != 0 || len(value.Validation.Manifest.Cases[0].SharedSteps) != 0 || value.Validation.Manifest.SharedSteps[0].Independent || len(value.Validation.Manifest.SharedSteps[0].Artifacts) != 0 {
		t.Fatal("explicit changed values were not applied")
	}
	if _, _, err := decodeRoleBody(input, []byte(`{"cases":[{"oracle":"new output"}],"coverage":[]}`), nil); err == nil {
		t.Fatal("new case lacks its required scenario")
	}
}

func TestSharedInstructionSelectionAfterEditingOriginal(t *testing.T) {
	input := retainedDesignInput()
	input.Validation.Manifest.SharedSteps = []qa.SharedStep{input.Validation.Manifest.SharedSteps[0]}
	raw := []byte(`{"sharedSteps":[{"step":1,"procedure":"edited original setup"},{"procedure":"new setup"}],"cases":[{"case":2,"sharedSteps":[2]}],"coverage":[null,null]}`)
	result, err := DecodeResultWithPaths(input, "observation", raw, "original-semantic-output", []string{})
	if err != nil {
		t.Fatal(err)
	}
	manifest := result.Result.Validation.Manifest
	if len(manifest.SharedSteps) != 2 || manifest.SharedSteps[0].ID != input.Validation.Manifest.SharedSteps[0].ID || manifest.SharedSteps[0].Procedure != "edited original setup" || manifest.Cases[1].SharedSteps[0] != manifest.SharedSteps[1].ID {
		t.Fatalf("original+new instruction choice resolved incorrectly: %#v", manifest)
	}
}

func TestDesignResubmissionKeepsFilesAddedToSameContent(t *testing.T) {
	input := semanticInput()
	input.Validation.Manifest.SharedSteps = nil
	raw := []byte(`{"replace":true,"sharedSteps":[{"procedure":"make fixture"}],"cases":[{"scenario":"SUCCESS","oracle":"expected output","sharedSteps":[1],"publicEntry":"app","preconditions":"fixture ready","steps":"run app","operations":[{"kind":"ARGV","argv":["app"]}]}],"coverage":[[1],[1]]}`)
	event, err := DecodeResultWithPaths(input, "design", raw, "original", []string{})
	if err != nil {
		t.Fatal(err)
	}
	input.Validation.Manifest = *event.Result.Validation.Manifest
	facts := []LocationFact{
		{Kind: "read", Paths: []string{"fixture.data"}},
		{Kind: "read", Paths: []string{"setup.sh"}},
	}
	update := []byte(`{"cases":[{"case":1,"files":[{"read":1}]}],"sharedSteps":[{"step":1,"files":[{"read":2}]}],"coverage":[null,null]}`)
	changed, err := DecodeResultWithFacts(input, "design", update, "file-selection", []string{}, facts)
	if err != nil {
		t.Fatal(err)
	}
	manifest := changed.Result.Validation.Manifest
	if !reflect.DeepEqual(manifest.Cases[0].Files, []string{"fixture.data"}) || !reflect.DeepEqual(manifest.SharedSteps[0].Files, []string{"setup.sh"}) {
		t.Fatal("file selections did not reach the issued design")
	}
	input.Validation.Manifest = *manifest
	if err := submissionError(input, raw, nil, nil); err != nil {
		t.Fatal(err)
	}
	repeated, err := DecodeResultWithPaths(input, "design", raw, "repeated", []string{})
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(repeated.Result.Validation.Manifest, manifest) {
		t.Fatalf("resubmission changed original relations: %#v", repeated.Result.Validation.Manifest)
	}
}

func TestWhiteboxResubmissionResolvesInvocationAfterRestoringFiles(t *testing.T) {
	input := semanticInput()
	input.Validation.Manifest.Binding.ReviewKind = qa.ReviewWhitebox
	facts := []LocationFact{
		{Kind: "read", Paths: []string{"input.data"}},
		{Kind: "read", Paths: []string{"rows_test.go"}, Content: []byte("package rows\nimport \"testing\"\nfunc TestRows(t *testing.T) {}\n")},
	}
	submit := func(raw string) qa.AcceptanceCase {
		t.Helper()
		event, err := DecodeResultWithFacts(input, "design", []byte(raw), "source", []string{"input.data", "rows_test.go"}, facts)
		if err != nil {
			t.Fatal(err)
		}
		input.Validation.Manifest = *event.Result.Validation.Manifest
		return input.Validation.Manifest.Cases[0]
	}
	const raw = `{"replace":true,"cases":[{"scenario":"SUCCESS","oracle":"check rows","operations":[{"kind":"ARGV","argv":["go","test","."]}]}],"coverage":[[1],[1]]}`
	original := submit(raw)
	selected := submit(`{"cases":[{"case":1,"files":[{"read":1}],"test":{"read":2,"symbol":1}}],"coverage":[null,null]}`)
	if selected.TestRef != "rows_test.go::TestRows" || len(selected.Operations) != 0 || !reflect.DeepEqual(selected.Files, []string{"rows_test.go", "input.data"}) {
		t.Fatal(selected)
	}
	original.Files = selected.Files
	if repeated := submit(raw); !reflect.DeepEqual(repeated, original) {
		t.Fatal(repeated)
	}
}
