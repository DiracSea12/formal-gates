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

	"formal-gates/internal/engine/protocol"
	"formal-gates/internal/engine/review"
	"formal-gates/internal/engine/worker"
	"formal-gates/internal/requirement"
)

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
	input := protocol.WorkerInput{InputCodec: protocol.WorkerInputCodec, OutputCodec: worker.OutputCodec, Handler: "engine.review.worker.v3", Provider: "dsh", Pending: protocol.PendingAction{ActionID: "original-action", AttemptID: "original-attempt"}, Review: &protocol.WorkerReviewInput{Action: review.ProductReview, RequirementRevision: "original-revision"}, RequirementDocument: document}
	schema, err := worker.ResultSchema(input)
	if err != nil {
		t.Fatal(err)
	}
	materialPath := filepath.Join(directory, "material.json")
	if err := writeAtomicJSON(materialPath, worker.Material{Input: input, ReadOnly: true, ResultSchema: schema}); err != nil {
		t.Fatal(err)
	}
	if err := writeAtomicJSON(filepath.Join(directory, "native-request.json"), map[string]any{"provider": "dsh", "workspace": workspace, "read_only": true, "schema": schema, "engine": map[string]any{"workerMaterial": map[string]any{"path": materialPath, "actionId": input.Pending.ActionID, "attemptId": input.Pending.AttemptID}}}); err != nil {
		t.Fatal(err)
	}
	call := func(name string, arguments any) any {
		t.Helper()
		request, err := json.Marshal(map[string]any{"jsonrpc": "2.0", "id": 1, "method": "tools/call", "params": map[string]any{"name": name, "arguments": arguments}})
		if err != nil {
			t.Fatal(err)
		}
		var out, errout bytes.Buffer
		if code := NativeTools(directory, bytes.NewReader(request), &out, &errout, ExecutionServices{Admit: nativeToolAdmission}); code != 0 {
			t.Fatalf("original MCP exit %d: %s", code, &errout)
		}
		reply, err := decodeNativeJSON(out.Bytes())
		if err != nil {
			t.Fatal(err)
		}
		return getOf(reply, "result")
	}
	read := call(nativeWorkspaceTool, map[string]any{"action": "requirement", "from": 2, "to": 2})
	var published struct {
		Read int `json:"read"`
	}
	if getOf(read, "isError") != false || json.Unmarshal([]byte(textOf(getOf(listOf(getOf(read, "content"))[0], "text"))), &published) != nil || published.Read != 1 {
		t.Fatal("original requirement read was not published", read)
	}
	value := worker.Review{Findings: []worker.Finding{{Severity: "P3", Message: "Frozen wording needs clarification", Locations: []worker.Location{{Read: published.Read, Line: 3}}}}}
	invalid := call(nativeSemanticTool, value)
	if getOf(invalid, "isError") != true {
		t.Fatal("invalid finding location was published before mechanical assembly", invalid)
	}
	if _, err := submittedSemantics(directory); err == nil {
		t.Fatal("rejected location manufactured accepted semantic facts")
	}
	value.Findings[0].Locations[0].Line = 2
	for range 2 {
		if result := call(nativeSemanticTool, value); getOf(result, "isError") != false {
			t.Fatal("original frozen finding or exact replay rejected", result)
		}
	}
	if err := os.WriteFile(filepath.Join(directory, "native-source.json"), []byte(`{"sessionId":"original-session","turn":1}`), 0600); err != nil {
		t.Fatal(err)
	}
	events := `{"sessionId":"original-session","event":{"type":"assistant/message","data":{"turn":1,"message":{"content":[{"type":"text","text":"Done"}]},"usage":{"inputTokens":23,"outputTokens":7}}}}` + "\n" + `{"sessionId":"original-session","event":{"type":"turn/end","data":{"turn":1,"reason":{"kind":"completed"}}}}` + "\n"
	if err := os.WriteFile(filepath.Join(directory, "native-events.jsonl"), []byte(events), 0600); err != nil {
		t.Fatal(err)
	}
	source, err := observeNative(directory, "original-session")
	if err != nil {
		t.Fatal(err)
	}
	contextBefore := readTestFileBytes(t, filepath.Join(directory, nativeToolContextFile))
	materialBefore := readTestFileBytes(t, materialPath)
	for range 2 {
		evidence, err := NativeWorkerResultEvidence("dsh", directory, source)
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
		if _, err := newNativeWorkspaceTools(directory); err != nil {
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
	plan := &protocol.GranularityReview{Reason: "One cohesive delivery", VerificationTier: "FINAL", Batches: []protocol.DevelopmentBatch{{ID: "original-batch", Deliverable: "Public behavior", PublicEntry: "sample", Artifacts: []string{"app.go"}, Interfaces: "Documented CLI", StateBoundary: "Project files", Risk: "Local change", Rollback: "Restore original source", Recovery: "Resume original work", Handoff: "Ready for validation", ContextCost: "One duty", Subtasks: []protocol.DevelopmentSubtask{{ID: "implement", Description: "Implement public behavior"}}, DoD: []protocol.DevelopmentCriterion{{ID: "observable", Description: "Original public oracle holds"}}, Checks: []protocol.DevelopmentCheck{{ID: "build", Purpose: protocol.CheckFullBuild, Goal: "Build complete project"}, {ID: "tests", Purpose: protocol.CheckFullTests, Goal: "Run complete suite"}}}}}
	if err := protocol.ValidateGranularity(plan); err != nil {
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
	request := objectOrEmpty(requestValue)
	materialPath := textOf(getOf(getOf(getOf(request, "engine"), "workerMaterial"), "path"))
	prefix := "# 中文需求\r\n```json\r\n{\"manifest\":{\"runId\":\"业务🙂\"},\"formal-gates-plan\":\"业务键\"}\r\n```\r\n"
	suffix := "重复原行\r\n末行🙂"
	document := prefix + nativeRequirementPlanBlock(t) + suffix
	ordinary := "````markdown\r\n~~~formal-gates-plan\r\nordinary example body\r\n~~~\r\n````\r\n"
	input := protocol.WorkerInput{InputCodec: protocol.WorkerInputCodec, OutputCodec: worker.OutputCodec, Handler: "engine.review.worker.v3", Provider: "codex", Pending: protocol.PendingAction{ActionID: "issued-action", AttemptID: "original-attempt"}, Review: &protocol.WorkerReviewInput{Action: review.ProductReview}, RequirementDocument: requirement.FrozenRequirementProjection{Path: "requirements.md", Content: document, ContentDigest: "raw-document-digest"}, Materials: []protocol.IntakeMaterial{{Path: "requirements.md", Content: document, Revision: "raw-document-digest"}, {Path: "design.md", Content: document, Revision: "raw-design-digest"}, {Path: "reference.md", Content: ordinary, Revision: "raw-reference-digest"}}}
	schema, err := worker.ResultSchema(input)
	if err != nil {
		t.Fatal(err)
	}
	material := worker.Material{Input: input, ReadOnly: true, ResultSchema: schema}
	request["read_only"], request["schema"] = true, schema
	if err := writeAtomicJSON(materialPath, material); err != nil {
		t.Fatal(err)
	}
	if err := writeAtomicJSON(filepath.Join(directory, "native-request.json"), request); err != nil {
		t.Fatal(err)
	}
	physical := []byte("Physical workspace text is not the frozen document\n")
	if err := os.WriteFile(filepath.Join(workspace, "requirements.md"), physical, 0600); err != nil {
		t.Fatal(err)
	}
	for selection := 0; selection <= 3; selection++ {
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
			wantLines = []int{1, 2, 3, 4, 5}
			digest = "raw-reference-digest"
		}
		lines := []string{}
		for _, line := range listOf(full["lines"]) {
			lines = append(lines, textOf(line))
		}
		numbers := []int{}
		for _, line := range listOf(full["sourceLines"]) {
			numbers = append(numbers, intOf(line))
		}
		if strings.Join(lines, "") != want || !reflect.DeepEqual(numbers, wantLines) || full["contentDigest"] != digest {
			t.Fatal("selected material lost business bytes, raw source digest or physical line mapping", selection, full)
		}
		args["from"], args["to"] = len(wantLines), len(wantLines)
		page := nativeContextRPC(t, directory, args)
		if len(listOf(page["lines"])) != 1 || textOf(listOf(page["lines"])[0]) != lines[len(lines)-1] || intOf(listOf(page["sourceLines"])[0]) != wantLines[len(wantLines)-1] {
			t.Fatal("business-view pagination shifted physical source", selection, page)
		}
		tools, err := newNativeWorkspaceTools(directory, ExecutionServices{Admit: nativeToolAdmission})
		if err != nil {
			t.Fatal(err)
		}
		if len(tools.facts) != 2*(selection+1) {
			t.Fatal("reopen lost original view facts")
		}
		for _, fact := range tools.facts[2*selection:] {
			if string(fact.Content) != want {
				t.Fatal("published fact contains different bytes than the complete business view")
			}
			if selection <= 1 && (fact.Kind != "requirement" || len(fact.Paths) != 0) {
				t.Fatal("formal document alias gained physical authority")
			}
			if selection >= 2 && (fact.Kind != "material" || len(fact.Paths) != 1 || fact.Paths[0] != input.Materials[selection-1].Path) {
				t.Fatal("selected original material source changed")
			}
		}
		raw, err := json.Marshal(worker.Review{Findings: []worker.Finding{{Severity: "P3", Message: "Clarify the original business wording", Locations: []worker.Location{{Read: intOf(full["read"]), Line: len(wantLines)}}}}})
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
