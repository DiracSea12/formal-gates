package harness

import (
	"bytes"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"formal-gates/internal/engine/definition"
	developmentplan "formal-gates/internal/engine/plan"
	"formal-gates/internal/engine/qa"
	"formal-gates/internal/engine/review"
	"formal-gates/internal/engine/worker"
	"formal-gates/internal/engine/workflow"
	"formal-gates/internal/jsondoc"
	"formal-gates/internal/requirement"
)

func TestQACommandAttachmentKeepsOriginalReadAcrossContinuation(t *testing.T) {
	input := nativeSchemaRoleInputs()["execution-commands"]
	input.Validation.Manifest.Binding.ReviewKind = qa.ReviewBlackbox
	input.Validation.Manifest.Cases = []qa.AcceptanceCase{{CaseID: "case", PublicEntry: "go version", Steps: "supply the frozen input"}}
	input.Validation.CommandSources = []string{"case:case"}
	input.RequirementDocument = requirement.FrozenRequirementProjection{Path: "requirements.md", Content: "required behavior"}
	const content = "private first line\n中文 \"quoted\"\n  last line  "
	revision := strings.TrimPrefix(definition.Digest([]byte(content)), "sha256:")
	input.Materials = []workflow.IntakeMaterial{
		{Path: "inputs/source.txt", Content: content, Revision: revision},
		{Path: "inputs/other.txt", Content: content, Revision: revision},
	}
	directory := nativeSchemaToolFixture(t, "", "codex", input)
	declarationDigest := func(tools *nativeWorkspaceTools) string {
		t.Helper()
		schemas, err := tools.projectedSchemas(nil)
		if err != nil {
			t.Fatal(err)
		}
		digest, err := codexToolDeclarationDigest(schemas)
		if err != nil {
			t.Fatal(err)
		}
		return digest
	}
	tools, err := newNativeWorkspaceTools(directory, ExecutionServices{AdmitWorkspace: nativeToolAdmission})
	if err != nil {
		t.Fatal(err)
	}
	before := declarationDigest(tools)
	frozen := readTestFileBytes(t, filepath.Join(directory, "material.json"))
	for _, invalid := range []string{
		`{"action":"context","section":"materials","entry":3}`,
		`{"action":"context","section":"materials","entry":1,"to":999}`,
	} {
		if _, err := tools.invoke(nativeWorkspaceTool, json.RawMessage(invalid)); err == nil || len(tools.facts) != 0 {
			t.Fatal("an invalid index selection published a source", err)
		}
	}
	params := map[string]any{"threadId": "worker", "turnId": "turn", "callId": "index", "tool": nativeWorkspaceTool,
		"arguments": map[string]any{"action": "context", "section": "materials", "entry": 1, "from": 2, "to": 2}}
	reply, err := codexWorkspaceReply(t.Context(), tools, params, "worker", "turn")
	if err != nil {
		t.Fatal(err)
	}
	result := jsondoc.Get(reply.payload, "result")
	page := jsondoc.Object(decodeTestJSON(t, jsondoc.Text(jsondoc.Get(jsondoc.List(jsondoc.Get(result, "contentItems"))[0], "text"))))
	stdin := jsondoc.Object(page["stdin"])
	read := intOf(stdin["read"])
	if read < 1 || len(stdin) != 3 || intOf(stdin["from"]) != 1 || intOf(stdin["to"]) != 3 || page["contentDigest"] != revision {
		t.Fatal("material index did not carry a separate complete attachment selection", page)
	}
	if intOf(page["from"]) != 2 || intOf(page["to"]) != 2 || len(jsondoc.List(page["lines"])) != 1 || intOf(page["total"]) != 6 {
		t.Fatal("attachment selection changed index pagination", page)
	}
	input.Validation.Interruption = &workflow.RecoveryRecord{Class: definition.FailureAgentRecoverable, InterruptionReason: "input pending"}
	resumed := nativeSchemaToolFixture(t, filepath.Join(filepath.Dir(directory), "resumed"), "codex", input)
	continued, err := newNativeWorkspaceTools(resumed, ExecutionServices{})
	if err != nil {
		t.Fatal(err)
	}
	if before != declarationDigest(continued) {
		t.Fatal("the continuation changed the registered tool declarations")
	}
	for _, call := range []string{directory, resumed} {
		index := nativeContextRPC(t, call, map[string]any{"action": "context", "section": "materials", "entry": 1})
		if !reflect.DeepEqual(index["stdin"], stdin) || bytes.Contains(readTestFileBytes(t, filepath.Join(call, worker.ToolCallsFile)), []byte("private first line")) {
			t.Fatal("material index lost the original read or exposed source text", index)
		}
	}
	other := nativeContextRPC(t, resumed, map[string]any{"action": "context", "section": "materials", "entry": 2})
	if second := intOf(jsondoc.Get(other["stdin"], "read")); second == 0 || second == read {
		t.Fatal("different material paths shared a read because their content matched")
	}
	command := func(selection any) any {
		return map[string]any{"commands": []any{map[string]any{"case": 1, "operations": []any{map[string]any{"kind": "ARGV", "argv": []string{"go", "version"}, "stdin": selection}}}}}
	}
	for _, invalid := range []any{
		map[string]any{"read": read + 5, "from": 1, "to": 1},
		map[string]any{"read": read, "from": 1, "to": 4},
	} {
		if reply := nativeSchemaSemanticRequest(t, resumed, command(invalid)); jsondoc.Get(reply, "isError") != true {
			t.Fatal("submission accepted an unpublished read or an out-of-bounds range", reply)
		}
	}
	for range 2 {
		if reply := nativeSchemaSemanticRequest(t, resumed, command(stdin)); jsondoc.Get(reply, "isError") != false {
			t.Fatal("original selection did not survive continuation", reply)
		}
	}
	answer, err := submittedSemantics(resumed, ExecutionServices{})
	if err != nil {
		t.Fatal(err)
	}
	facts, err := nativeToolFacts(resumed, readNativeRequest)
	if err != nil {
		t.Fatal(err)
	}
	if len(facts) != 3 {
		t.Fatal("expected two original materials and one accepted submission", len(facts))
	}
	source := facts[read-1]
	if source.Job != directory || source.Kind != "material" || !reflect.DeepEqual(source.Paths, []string{"inputs/source.txt"}) || string(source.Content) != content {
		t.Fatal("recovery replaced the original bound source")
	}
	digest, err := semanticFactDigest(facts[len(facts)-1])
	if err != nil {
		t.Fatal(err)
	}
	event, err := worker.DecodeResultWithFacts(continued.material.Input, "result", answer, digest, nil, workerLocationFacts(facts))
	if err != nil {
		t.Fatal(err)
	}
	want := []workflow.QACaseOperations{{CaseID: "case", Operations: []qa.Operation{{Kind: qa.OperationArgv, Argv: []string{"go", "version"}, Stdin: content}}}}
	if !reflect.DeepEqual(event.Result.Validation.QACommands, want) {
		t.Fatal("recovered command changed the issued invocation or frozen stdin bytes")
	}
	if bytes.Contains(readTestFileBytes(t, filepath.Join(resumed, worker.ToolCallsFile)), []byte("private first line")) || !bytes.Equal(frozen, readTestFileBytes(t, filepath.Join(directory, "material.json"))) {
		t.Fatal("submission exposed attachment text or rewrote the original material")
	}
	explicit := nativeContextRPC(t, resumed, map[string]any{"action": "requirement", "material": 1, "from": 1, "to": 1})
	if intOf(explicit["read"]) != read || !reflect.DeepEqual(jsondoc.List(explicit["lines"]), []any{"private first line\n"}) {
		t.Fatal("explicit source pagination changed or duplicated the frozen read", explicit)
	}
}

func TestQACommandAttachmentFollowsTheIssuedRoleAndMaterial(t *testing.T) {
	roles := nativeSchemaRoleInputs()
	correction := roles[definition.HandlerQADesign]
	correction.Validation = &workflow.ValidationInput{CommandCases: []string{"case"}, Binding: workflow.WorkBinding{QACommandIssue: "issued-call"}}
	roles["correction"] = correction
	for name, author := range map[string]bool{
		"BLACKBOX-design": true, "BLACKBOX-design-affected": true, "WHITEBOX-design": true, "WHITEBOX-design-affected": true,
		"correction": true, "execution-commands": true,
		definition.HandlerQAReview: false, definition.HandlerQAExecution: false, definition.HandlerGate: false,
	} {
		t.Run(name, func(t *testing.T) {
			input := roles[name]
			input.RequirementDocument = requirement.FrozenRequirementProjection{Path: "requirements.md", Content: "requirement"}
			input.Intake = &workflow.IntakeConfirmationReceipt{SolutionSource: "solution.md"}
			input.Materials = []workflow.IntakeMaterial{
				{Path: "requirements.md", Content: "requirement"},
				{Path: "solution.md", Content: "confirmed solution"},
				{Path: "empty.txt"},
				{Path: "source.txt", Content: "entire source\n", Revision: "revision"},
			}
			directory := nativeSchemaToolFixture(t, "", "dsh", input)
			for entry := 1; entry <= len(input.Materials); entry++ {
				reply := nativeContextRPC(t, directory, map[string]any{"action": "context", "section": "materials", "entry": entry})
				if author && entry == 4 {
					if intOf(jsondoc.Get(reply["stdin"], "to")) != 1 || reply["contentDigest"] != "revision" {
						t.Fatal("nonempty ordinary attachment has no complete selection", reply)
					}
				} else if reply["stdin"] != nil || reply["contentDigest"] != nil {
					t.Fatal("index offered an unassigned attachment", reply)
				}
			}
			facts, err := nativeToolFacts(directory, readNativeRequest)
			want := 0
			if author {
				want = 1
			}
			if err != nil || len(facts) != want {
				t.Fatal("index published unrelated source facts", len(facts), err)
			}
		})
	}
}

func TestNativeRequirementFindingUsesOriginalReadAcrossSourceRecovery(t *testing.T) {
	workspace := t.TempDir()
	directory := filepath.Join(t.TempDir(), "action", "call")
	if err := os.MkdirAll(directory, 0700); err != nil {
		t.Fatal(err)
	}
	physical := []byte("Physical file differs from the confirmed requirement\n")
	if err := os.WriteFile(filepath.Join(workspace, "requirements.md"), physical, 0600); err != nil {
		t.Fatal(err)
	}
	business := "# Frozen requirement\r\nOriginal behavior.  \r\n"
	document := requirement.FrozenRequirementProjection{Path: "requirements.md", Content: "# Frozen requirement\r\n" + nativeRequirementPlanBlock(t) + "Original behavior.  \r\n"}
	input := workflow.WorkerInput{InputCodec: workflow.WorkerInputCodec, OutputCodec: worker.OutputCodec, Handler: "engine.review.worker.v3", Provider: "dsh", Pending: workflow.PendingAction{ActionID: "original-action", AttemptID: "original-attempt"}, Review: &workflow.WorkerReviewInput{Action: review.ProductReview, RequirementRevision: "original-revision"}, RequirementDocument: document}
	materialPath := filepath.Join(directory, "material.json")
	if err := writeAtomicJSON(materialPath, worker.Material{Input: input, ReadOnly: true}); err != nil {
		t.Fatal(err)
	}
	if err := writeAtomicJSON(filepath.Join(directory, "native-request.json"), map[string]any{"provider": "dsh", "workspace": workspace, "read_only": true, "engine": map[string]any{"workerMaterial": map[string]any{"path": materialPath, "actionId": input.Pending.ActionID, "attemptId": input.Pending.AttemptID}}}); err != nil {
		t.Fatal(err)
	}
	metadata := openDSHTurn(t, directory, "original-session")
	call := func(name string, arguments any) any {
		t.Helper()
		request, err := json.Marshal(map[string]any{"jsonrpc": "2.0", "id": 1, "method": "tools/call", "params": map[string]any{"name": name, "arguments": arguments, "_meta": metadata}})
		if err != nil {
			t.Fatal(err)
		}
		var out, errout bytes.Buffer
		if code := NativeTools(directory, bytes.NewReader(request), &out, &errout, ExecutionServices{AdmitWorkspace: nativeToolAdmission}); code != 0 {
			t.Fatalf("original MCP exit %d: %s", code, &errout)
		}
		reply, err := jsondoc.Decode(out.Bytes())
		if err != nil {
			t.Fatal(err)
		}
		return jsondoc.Get(reply, "result")
	}
	read := call(nativeWorkspaceTool, map[string]any{"action": "requirement", "from": 2, "to": 2})
	var published struct {
		Read int `json:"read"`
	}
	if jsondoc.Get(read, "isError") != false || json.Unmarshal([]byte(jsondoc.Text(jsondoc.Get(jsondoc.List(jsondoc.Get(read, "content"))[0], "text"))), &published) != nil || published.Read != 1 {
		t.Fatal("original requirement read was not published", read)
	}
	value := worker.Review{Findings: []worker.Finding{{Title: "Clarify wording", Severity: "P3", Message: "Frozen wording needs clarification", ActualError: "The frozen wording leaves the behavior ambiguous.", DeferralImpact: "Readers may interpret the behavior differently.", SuggestedChange: "Clarify the behavior in the original requirement.", Locations: []worker.Location{{Read: published.Read, Line: 3}}}}}
	invalid := call(nativeSemanticTool, value)
	if jsondoc.Get(invalid, "isError") != true {
		t.Fatal("invalid finding location was published before mechanical assembly", invalid)
	}
	if _, err := submittedSemantics(directory, ExecutionServices{}); err == nil {
		t.Fatal("rejected location manufactured accepted semantic facts")
	}
	value.Findings[0].Locations[0].Line = 2
	for range 2 {
		if result := call(nativeSemanticTool, value); jsondoc.Get(result, "isError") != false {
			t.Fatal("original frozen finding or exact replay rejected", result)
		}
	}
	completeDSHTurn(t, directory, "original-session")
	source, err := observeNative(directory, "original-session", ExecutionServices{})
	if err != nil {
		t.Fatal(err)
	}
	contextBefore := readTestFileBytes(t, filepath.Join(directory, nativeToolContextFile))
	materialBefore := readTestFileBytes(t, materialPath)
	for range 2 {
		evidence, err := NativeWorkerResultEvidence("dsh", directory, source, ExecutionServices{})
		if err != nil {
			t.Fatal("original source verifier rejected unchanged source", err)
		}
		if evidence.LocationFacts[0].Kind != "requirement" || len(evidence.LocationFacts[0].Paths) != 0 || string(evidence.LocationFacts[0].Content) != business {
			t.Fatal("original requirement fact gained physical permission or changed bytes")
		}
		before, _ := json.Marshal(evidence.LocationFacts)
		event, err := worker.DecodeResultWithFacts(input, "result", evidence.Answer, evidence.Digest, nil, evidence.LocationFacts)
		if err != nil || !reflect.DeepEqual(event.Result.Review.Findings[0].Locations, []string{"requirements.md:5"}) {
			t.Fatal("verified original read failed finding assembly", err)
		}
		after, _ := json.Marshal(evidence.LocationFacts)
		if !bytes.Equal(before, after) {
			t.Fatal("assembler mutated original verified facts")
		}
		if _, err := newNativeWorkspaceTools(directory, ExecutionServices{}); err != nil {
			t.Fatal("reopened original published read lost its identity", err)
		}
		if !bytes.Equal(contextBefore, readTestFileBytes(t, filepath.Join(directory, nativeToolContextFile))) || !bytes.Equal(materialBefore, readTestFileBytes(t, materialPath)) {
			t.Fatal("recovery rewrote original fact or frozen material evidence")
		}
	}
	if actual, err := os.ReadFile(filepath.Join(workspace, "requirements.md")); err != nil || !bytes.Equal(actual, physical) {
		t.Fatal("semantic requirement read edited the physical document", err)
	}
}

func nativeRequirementPlanBlock(t *testing.T) string {
	t.Helper()
	plan := &developmentplan.GranularityReview{Reason: "One cohesive delivery", VerificationTier: "FINAL", Batches: []developmentplan.DevelopmentBatch{{ID: "original-batch", Deliverable: "Public behavior", PublicEntry: "sample", Artifacts: []string{"app.go"}, Interfaces: "Documented CLI", StateBoundary: "Project files", Risk: "Local change", Rollback: "Restore original source", Recovery: "Resume original work", Handoff: "Ready for validation", ContextCost: "One duty", Subtasks: []developmentplan.DevelopmentSubtask{{ID: "implement", Description: "Implement public behavior"}}, DoD: []developmentplan.DevelopmentCriterion{{ID: "observable", Description: "Original public oracle holds"}}, Checks: []developmentplan.DevelopmentCheck{{ID: "build", Purpose: developmentplan.CheckFullBuild, Goal: "Build complete project"}, {ID: "tests", Purpose: developmentplan.CheckFullTests, Goal: "Run complete suite"}}}}}
	if err := developmentplan.ValidateGranularity(plan); err != nil {
		t.Fatal(err)
	}
	body, err := json.Marshal(plan)
	if err != nil {
		t.Fatal(err)
	}
	return "~~~formal-gates-plan\r\n" + string(body) + "\r\n~~~\r\n"
}

func TestNativeRequirementBusinessViewKeepsSelectedMaterialBytesAndSourceLines(t *testing.T) {
	directory, workspace := nativeToolFixture(t)
	requestValue, err := readJSONFile(filepath.Join(directory, "native-request.json"))
	if err != nil {
		t.Fatal(err)
	}
	request := jsondoc.Object(requestValue)
	materialPath := jsondoc.Text(jsondoc.Get(jsondoc.Get(jsondoc.Get(request, "engine"), "workerMaterial"), "path"))
	prefix := "# 中文需求\r\n```json\r\n{\"manifest\":{\"runId\":\"业务🙂\"},\"formal-gates-plan\":\"业务键\"}\r\n```\r\n"
	suffix := "重复原行\r\n末行🙂"
	document := prefix + nativeRequirementPlanBlock(t) + suffix
	ordinary := "````markdown\r\n~~~formal-gates-plan\r\nordinary example body\r\n~~~\r\n````\r\n" +
		"# 无效输入样例\r\n~~~formal-gates-plan\r\n{\"batches\":\r\n~~~\r\n保留输入样例🙂"
	input := workflow.WorkerInput{
		InputCodec: workflow.WorkerInputCodec, OutputCodec: worker.OutputCodec, Handler: "engine.review.worker.v3", Provider: "codex",
		Pending: workflow.PendingAction{ActionID: "issued-action", AttemptID: "original-attempt"}, Review: &workflow.WorkerReviewInput{Action: review.ProductReview},
		RequirementDocument: requirement.FrozenRequirementProjection{Path: "requirements.md", Content: document, ContentDigest: "raw-document-digest"},
		Intake:              &workflow.IntakeConfirmationReceipt{SolutionSource: "design.md"},
		Materials: []workflow.IntakeMaterial{
			{Path: "requirements.md", Content: document, Revision: "raw-document-digest"},
			{Path: "design.md", Content: document, Revision: "raw-design-digest"},
			{Path: "reference.md", Content: ordinary, Revision: "raw-reference-digest"},
			{Path: "valid-example.md", Content: document, Revision: "raw-example-digest"},
		},
	}
	material := worker.Material{Input: input, ReadOnly: true}
	request["read_only"] = true
	issued, err := worker.MarshalMaterial(material)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(materialPath, issued, 0600); err != nil {
		t.Fatal(err)
	}
	if err := writeAtomicJSON(filepath.Join(directory, "native-request.json"), request); err != nil {
		t.Fatal(err)
	}
	physical := []byte("Physical workspace text is not the frozen document\n")
	if err := os.WriteFile(filepath.Join(workspace, "requirements.md"), physical, 0600); err != nil {
		t.Fatal(err)
	}
	for selection := 0; selection <= len(input.Materials); selection++ {
		args := map[string]any{"action": "requirement"}
		if selection != 0 {
			args["material"] = selection
		}
		full := nativeContextRPC(t, directory, args)
		want := prefix + suffix
		wantLines := []int{1, 2, 3, 4, 8, 9}
		digest := "raw-document-digest"
		if selection == 2 {
			digest = "raw-design-digest"
		}
		if selection == 3 {
			want = ordinary
			wantLines = []int{1, 2, 3, 4, 5, 6, 7, 8, 9, 10}
			digest = "raw-reference-digest"
		}
		if selection == 4 {
			want = document
			wantLines = []int{1, 2, 3, 4, 5, 6, 7, 8, 9}
			digest = "raw-example-digest"
		}
		lines := []string{}
		for _, line := range jsondoc.List(full["lines"]) {
			lines = append(lines, jsondoc.Text(line))
		}
		// Without sourceLines the lines keep the numbers of the original text.
		numbersOf := func(page map[string]any) []int {
			numbers := []int{}
			for index := range jsondoc.List(page["lines"]) {
				number := intOf(page["from"]) + index
				if page["sourceLines"] != nil {
					number = intOf(jsondoc.List(page["sourceLines"])[index])
				}
				numbers = append(numbers, number)
			}
			return numbers
		}
		if strings.Join(lines, "") != want || !reflect.DeepEqual(numbersOf(full), wantLines) || full["contentDigest"] != digest {
			t.Fatal("selected material lost business bytes, raw source digest or physical line mapping", selection, full)
		}
		args["from"], args["to"] = len(wantLines), len(wantLines)
		page := nativeContextRPC(t, directory, args)
		if len(jsondoc.List(page["lines"])) != 1 || jsondoc.Text(jsondoc.List(page["lines"])[0]) != lines[len(lines)-1] || !reflect.DeepEqual(numbersOf(page), wantLines[len(wantLines)-1:]) {
			t.Fatal("business-view pagination shifted physical source", selection, page)
		}
		tools, err := newNativeWorkspaceTools(directory, ExecutionServices{AdmitWorkspace: nativeToolAdmission})
		if err != nil {
			t.Fatal(err)
		}
		// Both pages and the formal document's own attachment share one read.
		if len(tools.facts) != max(selection, 1) || intOf(full["read"]) != len(tools.facts) || full["read"] != page["read"] {
			t.Fatal("reopen lost or repeated original view facts", selection, len(tools.facts))
		}
		fact := tools.facts[len(tools.facts)-1]
		if string(fact.Content) != want {
			t.Fatal("published fact contains different bytes than the complete business view")
		}
		if selection <= 1 && (fact.Kind != "requirement" || len(fact.Paths) != 0) {
			t.Fatal("formal document alias gained physical authority")
		}
		if selection >= 2 && (fact.Kind != "material" || len(fact.Paths) != 1 || fact.Paths[0] != input.Materials[selection-1].Path) {
			t.Fatal("selected original material source changed")
		}
		raw, err := json.Marshal(worker.Review{Findings: []worker.Finding{{Title: "Clarify business wording", Severity: "P3", Message: "Clarify the original business wording", ActualError: "The selected material leaves the behavior ambiguous.", DeferralImpact: "Readers may interpret the behavior differently.", SuggestedChange: "Clarify the behavior in the selected material.", Locations: []worker.Location{{Read: intOf(full["read"]), Line: len(wantLines)}}}}})
		if err != nil {
			t.Fatal(err)
		}
		event, err := worker.DecodeResultWithFacts(input, "result", raw, "original-output", nil, workerLocationFacts(tools.facts))
		if err != nil {
			t.Fatal(err)
		}
		path := "requirements.md"
		if selection >= 2 {
			path = input.Materials[selection-1].Path
		}
		if event.Result.Review.Findings[0].Locations[0] != fmt.Sprintf("%s:%d", path, wantLines[len(wantLines)-1]) {
			t.Fatal("real semantic decode mislabeled a business-view line as a physical line")
		}
	}
	if actual, err := os.ReadFile(filepath.Join(workspace, "requirements.md")); err != nil || !bytes.Equal(actual, physical) {
		t.Fatal("semantic read touched the physical source", err)
	}
}
