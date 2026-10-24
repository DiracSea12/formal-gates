package facade

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"formal-gates/internal/engine/coverage"
	"formal-gates/internal/engine/protocol"
	"formal-gates/internal/engine/worker"
	"formal-gates/internal/harness"
)

func TestQARevisionMaterialCarriesOriginalConfirmedInstruction(t *testing.T) {
	t.Parallel()
	d := newValidationDriver(t, "blackbox", "quality")
	_, initial := d.action("engine.qa.design.v6")
	originalManifest := simpleManifest(initial)
	originalManifest.SharedSteps = []coverage.SharedStep{{ID: "setup", Procedure: "Prepare the documented clean project", Operations: []coverage.Operation{{Kind: coverage.OperationShell, Command: nativeFixtureCommand("printf prepared", "echo prepared")}}}}
	originalManifest.Cases[0].SharedSteps = []string{"setup"}
	d.reviewReadyWithManifest(originalManifest)
	thaw := func(kind, reason string) ControlCandidate {
		t.Helper()
		request, err := d.f.PrepareControl(ControlInput{Request: protocol.ControlValidation, Validation: &ValidationControlInput{Kind: kind, Mode: coverage.ReviewBlackbox, Category: "CASE_EXECUTABILITY", Cases: []int{1}}})
		if err != nil {
			t.Fatal(err)
		}
		d.submit(request.Event)
		candidate, err := d.f.PrepareControl(ControlInput{Ask: askPosition(t, d.run, protocol.ControlValidation), Choice: "approve", Reason: reason})
		if err != nil {
			t.Fatal(err)
		}
		acceptance, run, err := submitControlWithHost(t, d.f, candidate)
		if err != nil || acceptance.Status != "ACCEPTED" {
			t.Fatal(acceptance, err)
		}
		d.run = run
		before := run.Revision
		if _, again, err := submitControlWithHost(t, d.f, candidate); err != nil || again.Revision != before {
			t.Fatal("replay changed authoritative state", err)
		}
		d.drive()
		return candidate
	}
	reason := "Replace the setup with the documented command; retain exact stdin and original negative oracle."
	candidate := thaw("THAW", reason)
	id, input := d.action("engine.qa.design.v6")
	instruction := input.RevisionInstruction
	if instruction == nil || instruction.Decision.RequestID != string(candidate.Event.Decide.Request) || instruction.Decision.Validation.Reason != reason || instruction.Request.Category != "CASE_EXECUTABILITY" || !reflect.DeepEqual(instruction.Request.AffectedCases, []string{"normal"}) || instruction.Request.Binding.RequirementRevision != input.Binding.RequirementRevision {
		t.Fatal("revision instruction lost its original confirmed facts")
	}
	checkMaterial := func(action string, expected string, requestID string) {
		t.Helper()
		d.drive()
		ref := d.run.WorkerMaterials[action]
		body, err := os.ReadFile(ref.Path)
		if err != nil {
			t.Fatal(err)
		}
		var material worker.Material
		if err := json.Unmarshal(body, &material); err != nil {
			t.Fatal(err)
		}
		context := materialContextBytes(t, material)
		if !strings.Contains(string(context), expected) || !strings.Contains(string(context), "CASE_EXECUTABILITY") || strings.Contains(string(context), requestID) || material.Input.Validation.RevisionInstruction.Decision.RequestID != requestID {
			t.Fatal("actual issued material omitted original instruction, category or identity")
		}
	}
	checkMaterial(id, reason, instruction.Decision.RequestID)
	before := input
	d.reopen()
	d.drive()
	againID, again := d.action("engine.qa.design.v6")
	if againID != id || !reflect.DeepEqual(before, again) {
		t.Fatal("reopen changed original revision instruction")
	}
	material, err := readWorkerMaterial(d.run.WorkerMaterials[id])
	if err != nil {
		t.Fatal(err)
	}
	request, _, directory, _, err := d.f.WorkerExecutionRequest(d.run.WorkerMaterials[id], "")
	if err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(directory, 0700); err != nil {
		t.Fatal(err)
	}
	requestBody, err := json.Marshal(request)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(directory, "native-request.json"), requestBody, 0600); err != nil {
		t.Fatal(err)
	}
	readContext := func(section string, entry int) map[string]any {
		t.Helper()
		wire, err := json.Marshal(map[string]any{"jsonrpc": "2.0", "id": 1, "method": "tools/call", "params": map[string]any{"name": "workspace", "arguments": map[string]any{"action": "context", "section": section, "entry": entry}}})
		if err != nil {
			t.Fatal(err)
		}
		var out, errout bytes.Buffer
		if code := harness.NativeTools(directory, bytes.NewReader(wire), &out, &errout, harness.ExecutionServices{Admit: AdmitExecution}); code != 0 {
			t.Fatal("managed original-context read failed", errout.String())
		}
		var response struct {
			Result struct {
				IsError bool `json:"isError"`
				Content []struct {
					Text string `json:"text"`
				} `json:"content"`
			} `json:"result"`
		}
		if err := json.Unmarshal(out.Bytes(), &response); err != nil || response.Result.IsError || len(response.Result.Content) != 1 {
			t.Fatal("managed original-context read rejected", out.String(), err)
		}
		var page struct {
			Lines []string `json:"lines"`
		}
		if err := json.Unmarshal([]byte(response.Result.Content[0].Text), &page); err != nil {
			t.Fatal(err)
		}
		var value map[string]any
		if err := json.Unmarshal([]byte(strings.Join(page.Lines, "")), &value); err != nil {
			t.Fatal(err)
		}
		return value
	}
	if readContext("revision", 1)["reason"] != reason || readContext("cases", 2)["oracle"] != input.Manifest.Cases[1].Oracle || readContext("sharedSteps", 1)["procedure"] != originalManifest.SharedSteps[0].Procedure {
		t.Fatal("managed reads changed persisted cases, shared preparation or current accepted reason")
	}
	preconditions := input.Manifest.Cases[0].Preconditions + "; use the documented setup"
	raw, err := json.Marshal(worker.CaseRevisions{Cases: []worker.CaseChange{{Preconditions: &preconditions}}})
	if err != nil {
		t.Fatal(err)
	}
	decoded, err := worker.DecodeResultWithPaths(material.Input, "increment", raw, "original-semantic-result", nil)
	if err != nil {
		t.Fatal(err)
	}
	manifest := *decoded.Result.Validation.Manifest
	if !reflect.DeepEqual(manifest.Cases[1:], input.Manifest.Cases[1:]) || !reflect.DeepEqual(manifest.SharedSteps, input.Manifest.SharedSteps) || !reflect.DeepEqual(manifest.Edges, input.Manifest.Edges) || manifest.Binding != input.Manifest.Binding || decoded.Result.Validation.Binding != input.Binding {
		t.Fatal("increment rewrote untouched cases, shared preparation, coverage or signed binding")
	}
	d.business(id, *decoded.Result.Validation)
	reviewAction, reviewInput := d.action("engine.qa.review.rationale.v2")
	if !reflect.DeepEqual(reviewInput.RevisionInstruction, instruction) {
		t.Fatal("independent review did not receive the same confirmed instruction")
	}
	checkMaterial(reviewAction, reason, instruction.Decision.RequestID)
	approved := approvedReview(manifest)
	d.business(reviewAction, protocol.ValidationResult{Binding: reviewInput.Binding, Status: "PASS", Review: &approved})
	d.drive()
	d.materialize()
	qa, executionInput := d.action("engine.qa.execution.v4")
	if len(executionInput.ExecutionFacts) == 0 {
		t.Fatal("revised approved cases did not reach native execution facts")
	}
	report := executionFor(executionInput)
	tool, environment := protocol.ExecutionIdentities(executionInput.ExecutionFacts)
	d.business(qa, protocol.ValidationResult{Binding: executionInput.Binding, Status: "PASS", Execution: &report, Tool: tool, Environment: environment})
	d.drive()
	later := "Use the new current setup and preserve its exact return code."
	next := thaw("QA_ARTIFACT_REPAIR", later)
	nextID, nextInput := d.action("engine.qa.design.v6")
	if nextID == id || nextInput.RevisionInstruction == nil || nextInput.RevisionInstruction.Decision.RequestID != string(next.Event.Decide.Request) || nextInput.RevisionInstruction.Decision.Validation.Reason != later {
		t.Fatal("later authorized revision reused the old instruction")
	}
	checkMaterial(nextID, later, nextInput.RevisionInstruction.Decision.RequestID)
	body, err := os.ReadFile(d.run.WorkerMaterials[nextID].Path)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(body), reason) {
		t.Fatal("old revision reason leaked into new issued material")
	}
	resetRequest, err := d.f.PrepareControl(ControlInput{Request: protocol.ControlReset})
	if err != nil {
		t.Fatal(err)
	}
	d.submit(resetRequest.Event)
	reset, err := d.f.PrepareControl(ControlInput{Ask: askPosition(t, d.run, protocol.ControlReset), Choice: "proceed", Reason: "reset the current QA scope"})
	if err != nil {
		t.Fatal(err)
	}
	if _, run, err := submitControlWithHost(t, d.f, reset); err != nil {
		t.Fatal(err)
	} else {
		d.run = run
	}
	d.drive()
	for _, input := range d.run.ValidationInputs {
		if input.RevisionInstruction != nil {
			t.Fatal("reset scope retained old QA revision feedback")
		}
	}
}
