package app

import (
	"bytes"
	"cmp"
	"encoding/json"
	"formal-gates/internal/host"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"

	"formal-gates/internal/engine/definition"
	"formal-gates/internal/engine/qa"
	commandfixture "formal-gates/internal/engine/testkit/command"
	"formal-gates/internal/engine/worker"
	"formal-gates/internal/engine/workflow"
)

func TestQARevisionWorkChangesWithControlScopeOnly(t *testing.T) {
	t.Parallel()
	issue := func(note string, selected int) string {
		t.Helper()
		d := newValidationDriver(t, "blackbox", "quality")
		_, input := d.action("engine.qa.design.v6")
		manifest := simpleManifest(input)
		d.reviewReadyWithManifest(manifest)
		request, err := d.f.PrepareControl(ControlInput{Request: workflow.ControlValidation, Validation: &ValidationControlInput{Kind: "THAW", Mode: qa.ReviewBlackbox, Category: "CASE_EXECUTABILITY", Cases: []int{selected}}})
		if err != nil {
			t.Fatal(err)
		}
		d.submit(request.Event)
		confirm, err := d.f.PrepareControl(ControlInput{Ask: askPosition(t, d.run, workflow.ControlValidation), Choice: "approve", Reason: note})
		if err != nil {
			t.Fatal(err)
		}
		accepted, run, err := submitControlWithHost(t, d.f, confirm)
		if err != nil || accepted.Status != "ACCEPTED" {
			t.Fatal(accepted, err)
		}
		d.run = run
		d.drive()
		id, issued := d.action("engine.qa.design.v6")
		op, err := fixtureExecution(t, d.f, id)
		if err != nil {
			t.Fatal(err)
		}
		material, err := readWorkerMaterial(op.Material)
		if err != nil {
			t.Fatal(err)
		}
		original := driverState(t, d).Decisions[string(confirm.Event.Decide.Request)]
		instruction := material.Input.Validation.RevisionInstruction
		if original.Validation == nil || original.Validation.Reason != note || instruction == nil || instruction.Decision.RequestID != original.RequestID || instruction.Decision.Validation.Reason != "" ||
			!reflect.DeepEqual(instruction, issued.RevisionInstruction) || !reflect.DeepEqual(material.Input.Validation.AffectedCases, []string{manifest.Cases[selected-1].CaseID}) {
			t.Fatal("signed revision did not retain its original case selection and separate audit note", instruction)
		}
		read := managedQAContext(t, d, op)
		revision := read("revision", 1)
		if strings.Contains(material.Prompt, cmp.Or(note, "仅供参考")) || !reflect.DeepEqual(revision["affectedCases"], []any{float64(selected)}) {
			t.Fatal("the issued task took in the note or lost the chosen case", revision)
		}
		if note != "" {
			if notes := read("notes", 1); !strings.Contains(notes["message"].(string), "仅供参考，不改变任务要求") || !reflect.DeepEqual(notes["notes"], []any{note}) {
				t.Fatal("the designer cannot read the user's note as a reference", notes)
			}
		}
		sections, err := worker.ContextSections(material.Input)
		if err != nil || (sections["notes"] != nil) != (note != "") {
			t.Fatal("the reference section must follow the user's own note", sections["notes"], err)
		}
		delete(sections, "notes")
		issuedWork, err := json.Marshal(sections)
		if err != nil {
			t.Fatal(err)
		}
		return string(issuedWork)
	}
	first := issue("keep all current checks", 1)
	for _, note := range []string{"replace all current checks", ""} {
		if same := issue(note, 1); first != same {
			t.Fatalf("changing the note changed issued work: %s != %s", first, same)
		}
	}
	if other := issue("keep all current checks", 2); first == other {
		t.Fatal("changing the selected case did not change issued work")
	}
}

func TestQARevisionMaterialCarriesStructuredInstruction(t *testing.T) {
	t.Parallel()
	d := newValidationDriver(t, "blackbox", "quality")
	_, initial := d.action("engine.qa.design.v6")
	originalManifest := simpleManifest(initial)
	originalManifest.SharedSteps = []qa.SharedStep{{ID: "setup", Procedure: "Prepare the documented clean project", Operations: []qa.Operation{{Kind: qa.OperationShell, Command: commandfixture.Shell("printf prepared", "echo prepared")}}}}
	originalManifest.Cases[0].SharedSteps = []string{"setup"}
	d.reviewReadyWithManifest(originalManifest)
	thaw := func(reason string) ControlCandidate {
		t.Helper()
		request, err := d.f.PrepareControl(ControlInput{Request: workflow.ControlValidation, Validation: &ValidationControlInput{Kind: "THAW", Mode: qa.ReviewBlackbox, Category: "CASE_EXECUTABILITY", Cases: []int{1}}})
		if err != nil {
			t.Fatal(err)
		}
		d.submit(request.Event)
		candidate, err := d.f.PrepareControl(ControlInput{Ask: askPosition(t, d.run, workflow.ControlValidation), Choice: "approve", Reason: reason})
		if err != nil {
			t.Fatal(err)
		}
		acceptance, run, err := submitControlWithHost(t, d.f, candidate)
		if err != nil || acceptance.Status != "ACCEPTED" {
			t.Fatal(acceptance, err)
		}
		d.run = run
		current, err := d.f.currentOrTerminalState()
		if err != nil {
			t.Fatal(err)
		}
		if current.State.Decisions[string(candidate.Event.Decide.Request)].Validation.Reason != reason {
			t.Fatal("original decision lost the audit note")
		}
		before := run.Revision
		if _, again, err := submitControlWithHost(t, d.f, candidate); err != nil || again.Revision != before {
			t.Fatal("replay changed authoritative state", err)
		}
		d.drive()
		return candidate
	}
	reason := "Replace the setup with the documented command; retain exact stdin and original negative oracle."
	candidate := thaw(reason)
	id, input := d.action("engine.qa.design.v6")
	instruction := input.RevisionInstruction
	if instruction == nil || instruction.Decision.RequestID != string(candidate.Event.Decide.Request) || instruction.Decision.Choice != "approve" || instruction.Decision.Validation.Reason != "" || instruction.Request.Category != "CASE_EXECUTABILITY" || !reflect.DeepEqual(instruction.Request.AffectedCases, []string{"normal"}) || instruction.Request.Binding.RequirementRevision != input.Binding.RequirementRevision {
		t.Fatal("revision instruction lost its original confirmed facts")
	}
	checkMaterial := func(action string, note string, requestID string) workflow.WorkerMaterial {
		t.Helper()
		operation, err := fixtureExecution(t, d.f, action)
		if err != nil {
			t.Fatal(err)
		}
		ref := operation.Material
		body, err := os.ReadFile(ref.Path)
		if err != nil {
			t.Fatal(err)
		}
		var material worker.Material
		if err := json.Unmarshal(body, &material); err != nil {
			t.Fatal(err)
		}
		if notes := material.Input.DecisionNotes; notes == nil || !slices.Equal(notes.Notes, []string{note}) {
			t.Fatal("the issued material does not carry this decision's note alone", notes)
		}
		material.Input.DecisionNotes = nil
		context, required := materialContextBytes(t, material), mustJSONBytes(t, material)
		if bytes.Contains(required, []byte(note)) || !bytes.Contains(context, []byte("CASE_EXECUTABILITY")) || bytes.Contains(context, []byte(requestID)) || material.Input.Validation.RevisionInstruction.Decision.RequestID != requestID {
			t.Fatal("actual issued material omitted original instruction, category or identity")
		}
		return ref
	}
	materialRef := checkMaterial(id, reason, instruction.Decision.RequestID)
	before := input
	d.reopen()
	d.drive()
	againID, again := d.action("engine.qa.design.v6")
	if againID != id || !reflect.DeepEqual(before, again) {
		t.Fatal("reopen changed original revision instruction")
	}
	material, err := readWorkerMaterial(materialRef)
	if err != nil {
		t.Fatal(err)
	}
	invocationRequestDirectory, err := fixtureExecution(t, d.f, materialRef.ActionID)
	if err != nil {
		t.Fatal(err)
	}
	readContext := managedQAContext(t, d, invocationRequestDirectory)
	if revision := readContext("revision", 1); revision["reason"] != nil || revision["choice"] != "approve" || readContext("cases", 2)["oracle"] != input.Manifest.Cases[1].Oracle || readContext("sharedSteps", 1)["procedure"] != originalManifest.SharedSteps[0].Procedure {
		t.Fatal("managed reads changed persisted cases, shared preparation or current structured choice")
	}
	preconditions := input.Manifest.Cases[0].Preconditions + "; use the documented setup"
	raw, err := json.Marshal(map[string]any{"cases": []any{map[string]any{"case": 1, "preconditions": preconditions}}})
	if err != nil {
		t.Fatal(err)
	}
	decoded, err := worker.DecodeResultWithFacts(material.Input, "increment", raw, "original-semantic-result", nil, nil)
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
	d.business(reviewAction, workflow.ValidationResult{Binding: reviewInput.Binding, Status: "PASS", Review: &approved})
	d.drive()
	executionAction, executionInput := d.action("engine.qa.execution.v4")
	if len(executionInput.ExecutionFacts) == 0 {
		t.Fatal("revised approved cases did not reach native execution facts")
	}
	report := executionFor(executionInput)
	tool, environment := workflow.ExecutionIdentities(executionInput.ExecutionFacts)
	d.business(executionAction, workflow.ValidationResult{Binding: executionInput.Binding, Status: "PASS", Execution: &report, Tool: tool, Environment: environment})
	d.drive()
	later := "Review the invalid input recipe and preserve its exact return code."
	currentWave := d.run.Validation.Waves[len(d.run.Validation.Waves)-1]
	next, err := d.f.PrepareControl(ControlInput{Request: workflow.ControlValidation, Validation: &ValidationControlInput{
		Kind: "QA_ARTIFACT_REPAIR", Mode: qa.ReviewBlackbox, Category: "CASE_EXECUTABILITY", Cases: []int{2},
	}})
	if err != nil || !next.AcceptsNativeControlReply() {
		t.Fatal("new repair did not bind the current candidate for its original native response", err)
	}
	request := next.Event.Request.Validation
	if request.Binding.WaveID != currentWave.ID || request.Binding.CaseVersion != currentWave.Versions[qa.ReviewBlackbox] {
		t.Fatal("new repair selected a different case-set version or validation wave", request.Binding)
	}
	content, err := json.Marshal(map[string]string{"reason": later})
	if err != nil {
		t.Fatal(err)
	}
	answer := &workflow.ControlUserInput{Session: "qa-revision-owner", Choice: "accept", Action: "accept", Text: later, ContentDigest: definition.Digest(content)}
	accepted, run, err := d.f.SubmitNativeControlReply(host.Call{}, next, answer, func(any) error { return nil })
	if err != nil || accepted.Status != "ACCEPTED" {
		t.Fatal("the original native approval did not apply this repair", accepted, err)
	}
	requestID := string(next.Event.ID)
	decision, err := recordedUserDecision(d.f, requestID)
	if err != nil || decision == nil || decision.RequestID != requestID || decision.Choice != "approve" || decision.UserInput == nil || *decision.UserInput != *answer || decision.Validation == nil || decision.Validation.Reason != later {
		t.Fatal("the actual native note and new decision were not kept with this repair", decision, err)
	}
	d.run = run
	d.reopen()
	d.drive()
	nextID, nextInput := d.action("engine.qa.design.v6")
	if nextID == id || nextInput.RevisionInstruction == nil || nextInput.RevisionInstruction.Decision.RequestID != requestID || nextInput.RevisionInstruction.Decision.Validation.Reason != "" ||
		!reflect.DeepEqual(nextInput.AffectedCases, []string{"invalid"}) || !reflect.DeepEqual(nextInput.RevisionInstruction.Request.AffectedCases, nextInput.AffectedCases) {
		t.Fatal("later authorized revision reused the old instruction")
	}
	nextMaterial := checkMaterial(nextID, later, nextInput.RevisionInstruction.Decision.RequestID)
	body, err := os.ReadFile(nextMaterial.Path)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(body), reason) {
		t.Fatal("old revision reason leaked into new issued material")
	}
	resetRequest, err := d.f.PrepareControl(ControlInput{Request: workflow.ControlReset})
	if err != nil {
		t.Fatal(err)
	}
	d.submit(resetRequest.Event)
	reset, err := d.f.PrepareControl(ControlInput{Ask: askPosition(t, d.run, workflow.ControlReset), Choice: "proceed", Reason: "reset the current QA scope"})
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
	for _, ref := range d.run.WorkerMaterials {
		if material, err := readWorkerMaterial(ref); err != nil || material.Input.DecisionNotes != nil {
			t.Fatal("reset work retained notes from before the reset", material.Input.DecisionNotes, err)
		}
	}
}

func managedQAContext(t *testing.T, d *validationDriver, operation workflow.ExecutionOperation) func(section string, entry int) map[string]any {
	t.Helper()
	if err := os.MkdirAll(operation.Directory, 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(operation.Directory, "native-request.json"), operation.Request, 0600); err != nil {
		t.Fatal(err)
	}
	d.receipt(operation.Material.ActionID)
	return func(section string, entry int) map[string]any {
		t.Helper()
		page := callNativeWorkspace(t, d.f, operation.Directory, map[string]any{"action": "context", "section": section, "entry": entry})
		var value map[string]any
		if err := json.Unmarshal(contextBody(t, page, section, entry), &value); err != nil {
			t.Fatal("managed workspace returned the wrong original context", page, err)
		}
		return value
	}
}
