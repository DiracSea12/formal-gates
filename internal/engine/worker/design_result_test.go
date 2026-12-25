package worker

import (
	"bytes"
	"encoding/json"
	"fmt"
	"reflect"
	"strings"
	"testing"

	"formal-gates/internal/engine/qa"
	"formal-gates/internal/engine/workflow"
)

func retainedDesignInput() workflow.WorkerInput {
	input := semanticInput()
	input.Validation.Manifest.Cases = []qa.AcceptanceCase{
		{CaseID: "keep", Scenario: "MISUSE", PublicEntry: "app --invalid", Preconditions: "approved fixture", Steps: "run the invalid input", Oracle: "reject invalid input", Operations: []qa.Operation{{Kind: qa.OperationArgv, Argv: []string{"app", "", "two words"}, Stdin: "line\n"}}, SharedSteps: []string{"setup"}, Files: []string{"keep.fixture"}},
		{CaseID: "change", Scenario: "SUCCESS", Oracle: "original success"},
		{CaseID: "delete", Scenario: "BOUNDARY", Oracle: "original boundary"},
	}
	input.Validation.Manifest.SharedSteps = []qa.SharedStep{{ID: "setup", Procedure: "prepare the approved fixture", Operations: []qa.Operation{{Kind: qa.OperationShell, Command: "printf '%s' 'prepared'"}}, Files: []string{"setup.fixture"}}, {ID: "unused", Procedure: "unused setup"}}
	input.Validation.Manifest.Edges = []qa.CoverageEdge{
		{ReviewKind: qa.ReviewBlackbox, SourceID: "alpha", PointID: "one", CaseID: "keep"},
		{ReviewKind: qa.ReviewBlackbox, SourceID: "beta", PointID: "one", CaseID: "keep"},
		{ReviewKind: qa.ReviewBlackbox, SourceID: "beta", PointID: "two", CaseID: "change"},
		{ReviewKind: qa.ReviewBlackbox, SourceID: "beta", PointID: "two", CaseID: "delete"},
	}
	return input
}

func TestDesignRetentionPreservesIssuedContentAndCoverage(t *testing.T) {
	input := retainedDesignInput()
	before, _ := json.Marshal(input)
	raw := []byte(`{"removeCases":[3],"removeSharedSteps":[2],"cases":[{"case":2,"scenario":"SUCCESS","oracle":"rewritten oracle"}],"coverage":[null,[2]]}`)
	original := bytes.Clone(raw)
	result, err := DecodeResultWithPaths(input, "result", raw, "verified-original-output", []string{})
	if err != nil {
		t.Fatal(err)
	}
	manifest := result.Result.Validation.Manifest
	if !reflect.DeepEqual(manifest.Cases[0], input.Validation.Manifest.Cases[0]) || !reflect.DeepEqual(manifest.SharedSteps, input.Validation.Manifest.SharedSteps[:1]) {
		t.Fatal("retention changed issued narrative, operations, argv/stdin or files")
	}
	if len(manifest.Cases) != 2 || manifest.Cases[1].CaseID != input.Validation.Manifest.Cases[1].CaseID || manifest.Cases[1].Oracle != "rewritten oracle" || len(manifest.Edges) != 3 || manifest.Edges[2].CaseID != manifest.Cases[1].CaseID {
		t.Fatal("rewriting or deleting a case changed retained relations")
	}
	input.Validation.Interruption = &workflow.RecoveryRecord{}
	resumed, err := DecodeResultWithPaths(input, "result", raw, "verified-original-output", []string{})
	if err != nil || !reflect.DeepEqual(result, resumed) {
		t.Fatal("recovered input uses a different assembly", err)
	}
	input.Validation.Interruption = nil
	after, _ := json.Marshal(input)
	if !bytes.Equal(before, after) || !bytes.Equal(original, raw) || result.Result.PayloadDigest != "verified-original-output" {
		t.Fatal("assembly mutated issued facts or original model output/proof")
	}
}

func TestDesignIdentityUsesResolvedContentAndOriginalStepNumbers(t *testing.T) {
	input := semanticInput()
	raw := json.RawMessage(`{
		"replace":true,
		"sharedSteps":[{"procedure":"prepare","independent":true,"artifacts":["data"],"operations":[{"kind":"ARGV","argv":["app","init"]}]}],
		"cases":[{"scenario":"MISUSE","sharedSteps":[2],"publicEntry":"app","preconditions":"ready","steps":"invoke","oracle":"reject","operations":[{"kind":"ARGV","argv":["app","bad"]}]}],
		"coverage":[[1],[1]]
	}`)
	manifest := decodeSemantic(t, input, raw).Validation.Manifest
	wantID := func(kind, published string) string {
		return contentID(kind, struct {
			Binding qa.ManifestBinding
			Item    json.RawMessage
		}{input.Validation.Manifest.Binding, json.RawMessage(published)}, 0)
	}
	stepID := wantID("shared", `{"artifacts":["data"],"independent":true,"procedure":"prepare","operations":[{"kind":"ARGV","argv":["app","init"]}]}`)
	caseID := wantID("case", `{"operations":[{"kind":"ARGV","argv":["app","bad"]}],"scenario":"MISUSE","sharedSteps":[2],"publicEntry":"app","preconditions":"ready","steps":"invoke","oracle":"reject"}`)
	if manifest.SharedSteps[0].ID != stepID || manifest.Cases[0].CaseID != caseID || !reflect.DeepEqual(manifest.Cases[0].SharedSteps, []string{stepID}) {
		t.Fatalf("unexpected design identities or dependency: %+v", manifest)
	}
}

func TestDesignRejectsRemovalFieldsOnEntries(t *testing.T) {
	for _, sample := range []struct{ raw, place string }{
		{`{"cases":[{"case":1,"remove":true}],"coverage":[null,null]}`, "cases 第 1 项（原编号 1）.remove"},
		{`{"cases":[],"sharedSteps":[{"step":1,"remove":true}],"coverage":[null,null]}`, "sharedSteps 第 1 项（原编号 1）.remove"},
	} {
		if err := submissionError(retainedDesignInput(), []byte(sample.raw), nil, nil); err == nil || !strings.Contains(err.Error(), sample.place) {
			t.Fatalf("unexpected design removal result: %v", err)
		}
	}
}

func TestDesignCheckpointRequiresChangedContent(t *testing.T) {
	input := retainedDesignInput()
	input.Validation.SourceResult = "accepted checkpoint"
	facts := []LocationFact{{Kind: "material", Paths: []string{"input.txt"}, Content: []byte("line\n")}}
	check := func(raw string, valid bool) {
		t.Helper()
		live := submissionError(input, []byte(raw), nil, facts)
		event, recovered := DecodeResultWithFacts(input, "design", []byte(raw), "original-output", nil, facts)
		if !valid {
			if live == nil || recovered == nil || live.Error() != recovered.Error() || !strings.Contains(live.Error(), "QA increment has no substantive additions") {
				t.Fatalf("unchanged checkpoint admitted at submission or recovery: %v, %v", live, recovered)
			}
			return
		}
		if live != nil || recovered != nil || event.Result.SourceResult != input.Validation.SourceResult {
			t.Fatal("legitimate design submission lost its checkpoint", live, recovered)
		}
	}
	check(`{"checkpoint":true,"cases":[],"coverage":[null,null]}`, false)
	check(`{"checkpoint":true,"cases":[],"coverage":[null,[1]]}`, true)
	check(`{"checkpoint":true,"cases":[],"removeCases":[3],"coverage":[null,null]}`, true)
	check(`{"cases":[],"coverage":[null,null]}`, true)
	input.Validation.AffectedCases = []string{"keep", "change"}
	check(`{"checkpoint":true,"cases":[{"case":1,"operations":[{"reuse":1,"stdin":{"read":1,"from":1,"to":1}}]},{"case":2}]}`, false)
	check(`{"checkpoint":true,"cases":[{"case":1},{"case":2}],"sharedSteps":[{"step":1,"operations":[{"reuse":1}]}]}`, false)
	check(`{"checkpoint":true,"cases":[{"case":1,"operations":[{"reuse":1},{"kind":"ARGV","argv":["go","version"]}]},{"case":2}]}`, true)
	input.Validation.ReviewedDesignDigest = input.Validation.Manifest.DesignDigest()
	check(`{"cases":[{"case":1},{"case":2}]}`, false)
	input.Validation.Manifest.Cases[1].Oracle = "verify the exact output"
	check(`{"checkpoint":true,"cases":[{"case":1},{"case":2}]}`, false)
	check(`{"cases":[{"case":1},{"case":2}]}`, true)
	check(`{"cases":[{"case":1},{"case":2,"oracle":"original success"}]}`, false)
}

func TestRevisionAnswersItsFindingAtSubmissionAndReplay(t *testing.T) {
	input := retainedDesignInput()
	m := input.Validation.Manifest
	input.Validation.ReviewedDesignDigest = m.DesignDigest()
	input.Validation.RevisionInstruction = &workflow.QARevisionInstruction{
		ReviewFeedback: &qa.ReviewResult{CaseDecisions: []qa.ReviewDecision{{ID: "keep", Status: qa.StatusFail, Reason: "missing rejection evidence"}}},
		FailedItems:    map[string]string{"case:keep": qa.CaseReviewIdentity(m, "keep")},
		ReviewedItems:  map[string]string{"case:keep": qa.ItemIdentity(m, "case:keep"), "case:change": qa.ItemIdentity(m, "case:change")},
	}
	const accepted = `"answers":[{"kind":"case","entry":1,"accept":true,"reason":"the rejection is not observed"}]`
	const declined = `"answers":[{"kind":"case","entry":1,"accept":false,"reason":"the exit code already shows it"}]`
	for _, test := range []struct{ raw, refusal string }{
		{`{"cases":[{"case":1,"oracle":"exit 2 and report invalid input"}]}`, "answers：缺少"},
		{`{"answers":[],"cases":[{"case":1,"oracle":"exit 2 and report invalid input"}]}`, "answers"},
		{`{"answers":[{"kind":"case","entry":1,"accept":false,"reason":"seen"},{"kind":"case","entry":1,"accept":false,"reason":"seen"}]}`, "answers 第 2 项"},
		{`{"answers":[{"kind":"case","entry":2,"accept":false,"reason":"seen"}]}`, "answers 第 1 项"},
		{`{"answers":[{"kind":"case","entry":1,"accept":false,"reason":" "}]}`, "answers 第 1 项（原编号 1）.reason"},
		{`{` + accepted + `}`, "没有对应的修改"},
		{`{` + accepted + `,"cases":[{"case":2,"oracle":"changed only success"}]}`, "没有审查意见"},
		{`{` + declined + `,"cases":[{"case":1,"oracle":"exit 2 and report invalid input"}]}`, "请让该条保持原样"},
		{`{"checkpoint":true,"cases":[{"case":2,"oracle":"changed only success"}]}`, "没有审查意见"},
		{`{` + declined + `}`, ""},
		{`{` + accepted + `,"cases":[{"case":1,"oracle":"exit 2 and report invalid input"}]}`, ""},
		{`{` + accepted + `,"removeCases":[1]}`, ""},
		{`{"checkpoint":true,"cases":[{"case":1,"oracle":"exit 2 and report invalid input"}]}`, ""},
	} {
		raw := []byte(test.raw)
		live := submissionError(input, raw, nil, nil)
		_, replay := DecodeResultWithPaths(input, "design", raw, "original-output", []string{})
		if (live == nil) != (test.refusal == "") || fmt.Sprint(live) != fmt.Sprint(replay) || live != nil && !strings.Contains(live.Error(), test.refusal) {
			t.Fatalf("%s: live %v, replay %v", test.raw, live, replay)
		}
	}
}

func TestDesignCoverageReplacesAndClearsExplicitPointMappings(t *testing.T) {
	input := retainedDesignInput()
	value := Design{DesignManifest: DesignManifest{Cases: []DesignedCase{}, Coverage: [][]int{{}, {1}}}}
	manifest := decodeSemantic(t, input, value).Validation.Manifest
	want := []qa.CoverageEdge{{ReviewKind: qa.ReviewBlackbox, SourceID: "beta", PointID: "two", CaseID: "keep"}}
	if !reflect.DeepEqual(manifest.Edges, want) {
		t.Fatalf("changed mapping mixed with original relations: %+v", manifest.Edges)
	}
	value.DesignManifest.RemoveCases, value.DesignManifest.RemoveSharedSteps = []int{1, 2, 3}, []int{1, 2}
	value.DesignManifest.Coverage = [][]int{nil, nil}
	manifest = decodeSemantic(t, input, value).Validation.Manifest
	if len(manifest.Cases) != 0 || len(manifest.SharedSteps) != 0 || len(manifest.Edges) != 0 {
		t.Fatal("omission silently retained a deleted entry or relation")
	}
}

func TestDesignChangeRejectsUnknownDuplicateAndAuthoredIDs(t *testing.T) {
	for _, raw := range []string{
		`{"removeCases":[99],"cases":[],"coverage":[null,null]}`,
		`{"removeCases":[1,1],"cases":[],"coverage":[null,null]}`,
		`{"retainCases":["keep"],"cases":[{"caseId":"keep","scenario":"MISUSE","oracle":"conflicting body"}],"coverage":{}}`,
		`{"removeSharedSteps":[99],"cases":[],"coverage":[null,null]}`,
		`{"removeSharedSteps":[1,1],"cases":[],"coverage":[null,null]}`,
		`{"retainSharedSteps":["setup"],"sharedSteps":[{"id":"setup","procedure":"conflicting instructions"}],"cases":[],"coverage":{}}`,
	} {
		if _, err := DecodeResultWithPaths(retainedDesignInput(), "result", []byte(raw), "original-output", []string{}); err == nil {
			t.Fatalf("ambiguous retention accepted: %s", raw)
		}
	}
}

func TestDesignRejectionNamesTheEntryFieldAndRange(t *testing.T) {
	const kept = `{"case":1}`
	for _, test := range []struct{ raw, want string }{
		{`{"cases":[` + kept + `,{"case":5,"scenario":"BOUNDARY","oracle":"rejects"}],"coverage":[null,null]}`, "cases 第 2 项（原编号 5）：case 5 超出可选范围 1–3，新增时省略 case"},
		{`{"sharedSteps":[{"step":3,"procedure":"Check the project"}],"cases":[],"coverage":[null,null]}`, "sharedSteps 第 1 项（原编号 3）：step 3 超出可选范围 1–2，新增时省略 step"},
		{`{"removeCases":[9],"cases":[],"coverage":[null,null]}`, "removeCases：9 超出可选范围 1–3"},
		{`{"cases":[],"coverage":[null,[4]]}`, "coverage 第 2 项：4 超出可选范围 1–3"},
		{`{"cases":[],"coverage":[null]}`, "coverage"},
		{`{"cases":[{}],"coverage":[null,null]}`, "scenario、oracle"},
	} {
		if err := submissionError(retainedDesignInput(), []byte(test.raw), nil, nil); err == nil || !strings.Contains(err.Error(), test.want) {
			t.Errorf("%s: got %v, want %q", test.raw, err, test.want)
		}
	}
}

func TestDesignRetentionPreservesSharedReferenceForCoreValidation(t *testing.T) {
	input := retainedDesignInput()
	manifest := decodeSemantic(t, input, Design{DesignManifest: DesignManifest{RemoveSharedSteps: []int{1, 2}, Cases: []DesignedCase{}, Coverage: [][]int{nil, nil}}}).Validation.Manifest
	if len(manifest.SharedSteps) != 0 || !reflect.DeepEqual(manifest.Cases[0].SharedSteps, []string{"setup"}) {
		t.Fatal("assembly invented a shared step or erased a real invalid reference")
	}
}

func TestConflictResolutionUsesExactIssuedPaths(t *testing.T) {
	input := semanticInput()
	input.Handler = "engine.merge.resolve.v3"
	input.Validation.Conflict = &workflow.ConflictInput{Evidence: workflow.IntegrationEvidence{Conflicts: []workflow.MergeConflict{{Path: "z.go"}, {Path: "a.go"}}}}
	raw := []byte(`{"summary":"Resolved the conflicting behavior while preserving both approved interfaces"}`)
	before, _ := json.Marshal(input)
	original := bytes.Clone(raw)
	result, err := DecodeResultWithPaths(input, "result", raw, "original-native-output", []string{})
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(result.Result.Validation.Resolution.Paths, []string{"z.go", "a.go"}) || result.Result.PayloadDigest != "original-native-output" {
		t.Fatal("resolution reconstructed a different path set or output proof")
	}
	input.Validation.Interruption = &workflow.RecoveryRecord{}
	resumed, err := DecodeResultWithPaths(input, "result", raw, "original-native-output", []string{})
	if err != nil || !reflect.DeepEqual(result, resumed) {
		t.Fatal("recovery uses another conflict assembly", err)
	}
	input.Validation.Interruption = nil
	after, _ := json.Marshal(input)
	if !bytes.Equal(before, after) || !bytes.Equal(original, raw) {
		t.Fatal("resolution mutated original input/output")
	}
	if _, err := DecodeResultWithPaths(input, "result", []byte(`{"paths":["a.go"],"summary":"authored path copy"}`), "original-native-output", []string{}); err == nil {
		t.Fatal("model path authority accepted")
	}
	input.Validation.Conflict = nil
	if _, err := DecodeResultWithPaths(input, "result", raw, "original-native-output", []string{}); err == nil {
		t.Fatal("missing original conflict gained a completed result")
	}
	input.Validation.Conflict = &workflow.ConflictInput{}
	if _, err := DecodeResultWithPaths(input, "result", raw, "original-native-output", []string{}); err == nil {
		t.Fatal("empty original conflict gained a completed result")
	}
}

func TestDesignCoverageKeepsOriginalRelationValuesAndOrder(t *testing.T) {
	input := retainedDesignInput()
	input.Validation.Manifest.Edges[0], input.Validation.Manifest.Edges[1] = input.Validation.Manifest.Edges[1], input.Validation.Manifest.Edges[0]
	input.Validation.Manifest.Edges[0].ReviewKind = ""
	original := append([]qa.CoverageEdge(nil), input.Validation.Manifest.Edges[:2]...)
	value := Design{DesignManifest: DesignManifest{RemoveCases: []int{2, 3}, RemoveSharedSteps: []int{2}, Cases: []DesignedCase{}, Coverage: [][]int{{1}, nil}}}
	manifest := decodeSemantic(t, input, value).Validation.Manifest
	if !reflect.DeepEqual(manifest.Edges, original) || !reflect.DeepEqual(manifest.Cases[0], input.Validation.Manifest.Cases[0]) {
		t.Fatal("unchanged selected coverage relations or case were rewritten by model choice order")
	}
}

func TestDesignCoverageUsesOnlySourcesPublishedForItsMode(t *testing.T) {
	input := retainedDesignInput()
	v := input.Validation
	v.SourcePoints = append(v.SourcePoints, workflow.SourcePoint{SourceID: "whitebox-only", PointID: "one"})
	raw := []byte(`{"cases":[],"coverage":[[1,2],null]}`)
	if err := submissionError(input, raw, nil, nil); err != nil {
		t.Fatal(err)
	}
	for _, interruption := range []*workflow.RecoveryRecord{nil, {}} {
		v.Interruption = interruption
		result, err := DecodeResultWithPaths(input, "design", raw, "original-output", nil)
		if err != nil {
			t.Fatal(err)
		}
		edges := result.Result.Validation.Manifest.Edges
		if len(edges) != len(v.Manifest.Edges)+2 {
			t.Fatalf("expected two new edges for the issued sources, got %+v", edges)
		}
		for i, source := range []string{"alpha", "beta"} {
			want := qa.CoverageEdge{ReviewKind: qa.ReviewBlackbox, SourceID: source, PointID: "one", CaseID: "change"}
			if edges[len(v.Manifest.Edges)+i] != want {
				t.Fatalf("unexpected coverage for the added case: %+v", edges)
			}
		}
	}
}

func TestReviewedWhiteboxCompletionUsesNativeFileChanges(t *testing.T) {
	input := retainedDesignInput()
	input.Validation.Manifest.Binding.ReviewKind = qa.ReviewWhitebox
	input.Validation.ReviewedDesignDigest = input.Validation.Manifest.DesignDigest()
	raw := []byte(`{"cases":[],"coverage":[null,null]}`)
	_, replay := DecodeResultWithPaths(input, "design", raw, "original-source", []string{})
	for _, err := range []error{submissionError(input, raw, []string{}, nil), replay} {
		if err == nil || !strings.Contains(err.Error(), "QA increment has no substantive additions") {
			t.Fatal("unchanged whitebox submission with no file changes was accepted", err)
		}
	}
	paths := []string{"keep.fixture"}
	if err := submissionError(input, raw, paths, nil); err != nil {
		t.Fatal("live submission rejected a file-only repair", err)
	}
	event, err := DecodeResultWithPaths(input, "design", raw, "original-source", paths)
	if err != nil || !reflect.DeepEqual(event.Result.Validation.Development.Paths, paths) || !input.Validation.Manifest.SameDesign(*event.Result.Validation.Manifest) {
		t.Fatal("file-only repair did not reach review with its unchanged design", err)
	}
}

func TestWhiteboxDesignKeepsCompleteNativeDeliveryPaths(t *testing.T) {
	input := retainedDesignInput()
	input.Validation.Manifest.Binding.ReviewKind = qa.ReviewWhitebox
	paths := []string{"keep.fixture", "support.data", "removed.fixture"}
	raw := []byte(`{"removeCases":[2,3],"removeSharedSteps":[2],"cases":[],"coverage":[null,[]]}`)
	event, err := DecodeResultWithPaths(input, "result", raw, "original-source", paths)
	if err != nil {
		t.Fatal(err)
	}
	if event.Result.Validation.Development == nil || !reflect.DeepEqual(event.Result.Validation.Development.Paths, paths) {
		t.Fatalf("captured delivery dropped helper/removal: %+v", event.Result.Validation.Development)
	}
	if !reflect.DeepEqual(event.Result.Validation.Manifest.TestFiles(), []string{"keep.fixture", "setup.fixture"}) {
		t.Fatal("captured delivery invented semantic case relations")
	}
	input.Validation.Interruption = &workflow.RecoveryRecord{}
	recovered, err := DecodeResultWithPaths(input, "result", raw, "original-source", paths)
	if err != nil || !reflect.DeepEqual(event, recovered) {
		t.Fatal("recovery changed native delivery or semantic relations", err)
	}
}

func TestCaseFileSelectionsPreserveReferencesAndSelectPublishedSymbols(t *testing.T) {
	input := semanticInput()
	input.Validation.Manifest.Binding.ReviewKind = qa.ReviewWhitebox
	input.Validation.Manifest.Cases[0].Files = []string{"case_test.go", "support.data"}
	input.Validation.Manifest.Cases[0].TestRef = "case_test.go::TestOriginal"
	input.Validation.AffectedCases = []string{input.Validation.Manifest.Cases[0].CaseID}
	facts := []LocationFact{
		{Kind: "listing", Paths: []string{"case_test.go", "support.data", "replacement_test.go"}},
		{Kind: "read", Paths: []string{"case_test.go"}, Content: []byte("package sample\nimport \"testing\"\nfunc TestOriginal(t *testing.T) {}\nfunc TestOther(t *testing.T) {}\n")},
		{Kind: "read", Paths: []string{"replacement_test.go"}, Content: []byte("package sample\nimport check \"testing\"\nfunc TestCreated(t *check.T) {}\n")},
	}
	for _, sample := range []struct{ raw, ref string }{
		{`{"cases":[{"case":1}]}`, "case_test.go::TestOriginal"},
		{`{"cases":[{"case":1,"operations":[{"kind":"ARGV","argv":["go","test","."]}]}]}`, ""},
		{`{"cases":[{"case":1,"test":{"read":2,"symbol":2}}]}`, "case_test.go::TestOther"},
		{`{"cases":[{"case":1,"files":[],"test":{"read":3,"symbol":1}}]}`, "replacement_test.go::TestCreated"},
	} {
		event, err := DecodeResultWithFacts(input, "result", []byte(sample.raw), "original-source", []string{}, facts)
		if err != nil {
			t.Fatal(sample.raw, err)
		}
		if got := event.Result.Validation.Manifest.Cases[0].TestRef; got != sample.ref {
			t.Fatalf("reference %q != %q", got, sample.ref)
		}
		input.Validation.Interruption = &workflow.RecoveryRecord{}
		recovered, err := DecodeResultWithFacts(input, "result", []byte(sample.raw), "original-source", []string{}, facts)
		if err != nil || !reflect.DeepEqual(event, recovered) {
			t.Fatal("recovery changed selected file/reference", err)
		}
		input.Validation.Interruption = nil
	}
	for _, raw := range []string{
		`{"cases":[{"case":1,"files":["case_test.go"]}]}`,
		`{"cases":[{"case":1,"files":[{"read":2,"line":1}],"test":{"read":2,"symbol":1}}]}`,
		`{"cases":[{"case":1,"files":[{"requirementLine":1}]}]}`,
		`{"cases":[{"case":1,"testRef":"case_test.go::TestOriginal"}]}`,
		`{"cases":[{"case":1,"testRef":"TestCreated"}]}`,
		`{"cases":[{"case":1,"test":{"symbol":1}}]}`,
		`{"cases":[{"case":1,"test":{"read":1,"symbol":1}}]}`,
		`{"cases":[{"case":1,"test":{"read":4,"symbol":1}}]}`,
		`{"cases":[{"case":1,"test":{"read":3,"symbol":2}}]}`,
		`{"cases":[{"case":1,"test":{"read":2}}]}`,
		`{"cases":[{"case":1,"test":{"read":2,"symbol":0}}]}`,
	} {
		if _, err := DecodeResultWithFacts(input, "invalid", []byte(raw), "original-source", []string{}, facts); err == nil {
			t.Fatal("copied/invalid file identity accepted", raw)
		}
	}
	if input.Validation.Manifest.Cases[0].TestRef != "case_test.go::TestOriginal" || !reflect.DeepEqual(input.Validation.Manifest.Cases[0].Files, []string{"case_test.go", "support.data"}) {
		t.Fatal("assembly mutated original file/reference facts")
	}
}

func TestDesignFormatSeparatesWhiteboxAndBlackboxFields(t *testing.T) {
	input := semanticInput()
	input.Validation.Manifest.Binding.ReviewKind = qa.ReviewWhitebox
	item := itemFields(publishedFields(t, input)["cases"])
	for _, field := range []string{"publicEntry", "preconditions", "steps", "testRef"} {
		if item[field] != nil {
			t.Fatal("whitebox format publishes a field that it does not take", field)
		}
	}
	selection := item["test"].(map[string]any)["properties"].(map[string]any)
	if selection["read"] == nil || selection["symbol"] == nil {
		t.Fatal("test selection omits original read or symbol")
	}
	if file := itemFields(item["files"]); file["line"] != nil || file["requirementLine"] != nil {
		t.Fatal("a file selection publishes line numbers", file)
	}
	input.Validation.Manifest.Binding.ReviewKind = qa.ReviewBlackbox
	if itemFields(publishedFields(t, input)["cases"])["test"] != nil {
		t.Fatal("blackbox receives file-bound whitebox reference choice")
	}
}
