package harness

import (
	"bytes"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"testing"

	"formal-gates/internal/engine/definition"
	"formal-gates/internal/engine/plan"
	"formal-gates/internal/engine/review"
	"formal-gates/internal/engine/worker"
	"formal-gates/internal/engine/workflow"
	"formal-gates/internal/jsondoc"
)

func TestNativeSemanticSubmissionPreservesOriginalToolEvidence(t *testing.T) {
	workspace, directory := t.TempDir(), t.TempDir()
	input := workflow.WorkerInput{InputCodec: workflow.WorkerInputCodec, OutputCodec: worker.OutputCodec, Handler: "engine.review.worker.v3", Provider: "dsh", Pending: workflow.PendingAction{ActionID: "original-action", AttemptID: "original-attempt"}, Review: &workflow.WorkerReviewInput{Action: review.ProductReview, RequirementRevision: "confirmed"}}
	material := worker.Material{Input: input, ReadOnly: true}
	materialPath := filepath.Join(directory, "material.json")
	if err := writeAtomicJSON(materialPath, material); err != nil {
		t.Fatal(err)
	}
	request := map[string]any{"provider": "dsh", "workspace": workspace, "read_only": true, "engine": map[string]any{"workerMaterial": map[string]any{"path": materialPath, "actionId": input.Pending.ActionID, "attemptId": input.Pending.AttemptID}}}
	if err := writeAtomicJSON(filepath.Join(directory, "native-request.json"), request); err != nil {
		t.Fatal(err)
	}
	services := ExecutionServices{AdmitWorkspace: nativeToolAdmission}
	metadata := openDSHTurn(t, directory, "original-session")
	call := func(arguments any) bool {
		t.Helper()
		wire, err := json.Marshal(map[string]any{"jsonrpc": "2.0", "id": 1, "method": "tools/call", "params": map[string]any{"name": nativeSemanticTool, "arguments": arguments, "_meta": metadata}})
		if err != nil {
			t.Fatal(err)
		}
		var out, errout bytes.Buffer
		if code := NativeTools(directory, bytes.NewReader(wire), &out, &errout, services); code != 0 {
			t.Fatalf("tool exit %d: %s", code, &errout)
		}
		var reply map[string]any
		if err := json.Unmarshal(out.Bytes(), &reply); err != nil {
			t.Fatal(err)
		}
		return jsondoc.Get(jsondoc.Get(reply, "result"), "isError") == false
	}
	value := map[string]any{"findings": []any{}}
	if !call(value) || !call(value) {
		t.Fatal("original and repeated submission rejected")
	}
	if call(map[string]any{"interruptionReason": "different result"}) {
		t.Fatal("same invocation changed its semantics")
	}
	completeDSHTurn(t, directory, "original-session")
	source, err := observeNative(directory, "original-session", ExecutionServices{})
	if err != nil {
		t.Fatal(err)
	}
	evidence, err := NativeWorkerResultEvidence("dsh", directory, source, ExecutionServices{})
	if err != nil {
		t.Fatal(err)
	}
	expected, _ := json.Marshal(value)
	if !bytes.Equal(evidence.Answer, expected) {
		t.Fatalf("canonical semantic bytes differ: %s", evidence.Answer)
	}
	event, err := worker.DecodeResultWithFacts(input, "result", evidence.Answer, evidence.Digest, nil, evidence.LocationFacts)
	if err != nil {
		t.Fatal(err)
	}
	if event.Result.ActionID != input.Pending.ActionID || event.Result.Review.RequirementRevision != "confirmed" {
		t.Fatal("program-owned review binding changed")
	}
	before, err := os.ReadFile(filepath.Join(directory, worker.ToolCallsFile))
	if err != nil {
		t.Fatal(err)
	}
	recovered, err := observeNative(directory, "original-session", ExecutionServices{})
	if err != nil || !jsondoc.ValuesEqual(source, recovered) {
		t.Fatal("recovery changed original source", err)
	}
	after, _ := os.ReadFile(filepath.Join(directory, worker.ToolCallsFile))
	if !bytes.Equal(before, after) {
		t.Fatal("recovery submitted new semantics")
	}
	if _, err := os.Stat(filepath.Join(directory, "answer.raw.txt")); !os.IsNotExist(err) {
		t.Fatal("prose answer path remains")
	}
	if err := os.WriteFile(filepath.Join(directory, worker.ToolCallsFile), []byte("{}\n"), 0600); err != nil {
		t.Fatal(err)
	}
	if _, err := NativeWorkerResultEvidence("dsh", directory, source, ExecutionServices{}); err == nil {
		t.Fatal("missing original tool proof accepted")
	}
}

func nativeSemanticToolFixture(t *testing.T) string {
	t.Helper()
	directory := t.TempDir()
	if err := writeAtomicJSON(filepath.Join(directory, "native-request.json"), map[string]any{"workspace": t.TempDir(), "read_only": true}); err != nil {
		t.Fatal(err)
	}
	return directory
}

func nativeWorkerGranularityFixture() *worker.Granularity {
	return &worker.Granularity{
		Reason: "one cohesive public behavior", VerificationTier: "FINAL",
		Batches: []worker.Batch{{
			ExecutionRequirements: []string{"WORKSPACE", "NATIVE_COMMAND"},
			Subtasks:              []worker.Subtask{{Description: "implement the documented public behavior"}},
			Deliverable:           "public behavior matches the confirmed input contract", PublicEntry: "app", NewArtifacts: []string{"app.go"},
			Interfaces: "existing input and output", StateBoundary: "no persistent state", Risk: "invalid inputs must be rejected",
			DoD:      []worker.Criterion{{Description: "normal and invalid inputs satisfy their outcomes"}},
			Checks:   []worker.Check{{Purpose: plan.CheckFullBuild, Command: "go build ./..."}, {Purpose: plan.CheckFullTests, Command: "go test -timeout=0 ./..."}},
			Rollback: "revert the behavior change", Recovery: "repeat from the accepted baseline",
			Handoff: "implementation ready for independent validation", ContextCost: "one public interface fits the implementation context",
		}},
	}
}

func nativeSemanticToolRoundTrip(t *testing.T, value any) (any, error) {
	t.Helper()
	directory := nativeSemanticToolFixture(t)
	request, err := json.Marshal(map[string]any{"jsonrpc": "2.0", "id": 1, "method": "tools/call", "params": map[string]any{"name": nativeSemanticTool, "arguments": value}})
	if err != nil {
		return nil, err
	}
	var out, errout bytes.Buffer
	if code := NativeTools(directory, bytes.NewReader(request), &out, &errout, ExecutionServices{}); code != 0 {
		return nil, fmt.Errorf("semantic tool: %s", &errout)
	}
	body, err := submittedSemantics(directory, ExecutionServices{})
	if err != nil {
		return nil, err
	}
	return jsondoc.Decode(body)
}

// peerFinding is a complete minor finding whose message identifies its author.
func peerFinding(message string) map[string]any {
	return map[string]any{"title": "Peer finding", "severity": "P3", "message": message,
		"actualError": "The label is unclear.", "deferralImpact": "Readers pause on the label.", "suggestedChange": "Rename the label."}
}

// issuedEngine is what the run adds to a request: the execution and the material
// of the review or development action it serves.
func issuedEngine(t *testing.T, execution string, readOnly bool) map[string]any {
	t.Helper()
	input := semanticAdmissionInput(definition.HandlerDevelopmentBatch)
	if readOnly {
		input = semanticAdmissionInput(definition.HandlerReviewWorker)
		input.Validation, input.Review = nil, &workflow.WorkerReviewInput{Action: review.ProductReview, RequirementRevision: "confirmed"}
	}
	path := filepath.Join(t.TempDir(), "material.json")
	if err := writeAtomicJSON(path, worker.Material{ReadOnly: readOnly, Input: input}); err != nil {
		t.Fatal(err)
	}
	return map[string]any{
		"execution":      map[string]any{"executionId": execution},
		"workerMaterial": map[string]any{"path": path, "actionId": input.Pending.ActionID, "attemptId": input.Pending.AttemptID},
	}
}

// Scripted hosts invoke the original MCP boundary, never write result facts.
func peerSubmitSemantics(directory string, value any, metadata ...map[string]any) {
	params := map[string]any{"name": nativeSemanticTool, "arguments": value}
	if len(metadata) != 0 {
		params["_meta"] = metadata[0]
	}
	request, err := json.Marshal(map[string]any{"jsonrpc": "2.0", "id": 1, "method": "tools/call", "params": params})
	if err != nil {
		panic(err)
	}
	var out, errout bytes.Buffer
	services := ExecutionServices{AdmitWorkspace: func(directory string, request map[string]any) (worker.WorkspaceAccess, error) {
		if jsondoc.Get(jsondoc.Get(request, "engine"), "workerMaterial") != nil {
			return nativeToolAdmission(directory, request)
		}
		return worker.WorkspaceAccess{Release: func() {}, CheckSubmission: checkFixtureSubmission}, nil
	}}
	if code := NativeTools(directory, bytes.NewReader(request), &out, &errout, services); code != 0 {
		panic(errout.String())
	}
	reply, err := jsondoc.Decode(out.Bytes())
	if err != nil {
		panic(err)
	}
	if jsondoc.Get(jsondoc.Get(reply, "result"), "isError") != false {
		panic(jsondoc.Text(reply))
	}
}

func argsFlag(args []string, flag string) string {
	for i, v := range args {
		if v == flag && i+1 < len(args) {
			return args[i+1]
		}
	}
	return ""
}
