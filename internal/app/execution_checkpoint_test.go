package app

import (
	"encoding/json"
	"fmt"
	"formal-gates/internal/host"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"

	"formal-gates/internal/engine/definition"
	"formal-gates/internal/engine/qa"
	"formal-gates/internal/engine/worker"
	"formal-gates/internal/engine/workflow"
	"formal-gates/internal/settings"
)

func TestQAExecutionResumesOriginalNativeHandleThroughCommandCheckpoints(t *testing.T) {
	d := newValidationDriver(t, "blackbox", "quality")
	platform := selectionPlatformFixture(t, "qa", true).descriptor.ID
	saveExecution(t, d.f, ExecutionSelectionInput{Node: "qa-blackbox", Platform: platform})
	d.reopen()
	dev, di := d.action(definition.HandlerDevelopmentBatch)
	design, designInput := d.action(definition.HandlerQADesign)
	manifest := simpleManifest(designInput)
	manifest.SharedSteps = []qa.SharedStep{{ID: "prepare", Procedure: "Prepare the common public input"}}
	for i := range manifest.Cases {
		manifest.Cases[i].SharedSteps = []string{"prepare"}
	}
	manifest.Cases[1].Operations = nil
	owner := d.provider
	d.provider = platform
	d.business(design, workflow.ValidationResult{Binding: designInput.Binding, Status: "PASS", Manifest: &manifest})
	d.provider = owner
	d.drive()
	review, reviewInput := d.action(definition.HandlerQAReview)
	approved := approvedReview(manifest)
	d.provider = platform
	d.business(review, workflow.ValidationResult{Binding: reviewInput.Binding, Status: "PASS", Review: &approved})
	d.provider = owner
	d.business(dev, workflow.ValidationResult{Binding: di.Binding, Status: "PASS", Development: &workflow.DevelopmentEvidence{Completion: commandCompletion(), Paths: []string{"app.go"}, Summary: "Implemented approved input behavior"}})
	d.materialize()
	d.materialize()
	action, input := d.action(definition.HandlerQAExecution)
	if len(input.CommandCases) != 2 || !slices.Equal(input.CommandSources, []string{"shared:prepare", "case:invalid"}) {
		t.Fatal("fixture did not issue both missing invocations", input.CommandCases)
	}
	const nativeIdentity = "original-qa-thread"
	handle := workflow.NativeHandle{Provider: platform, Payload: json.RawMessage(`{"identity":"original-qa-thread"}`)}
	runtimeBinding := map[string]any{"identity": "original-runtime"}
	boundRuntimes, continuationReads := 0, 0
	sources := map[string]worker.ResultSource{}
	d.f.dependencies.NativeExecutionBinding = func(provider string, _ settings.Values) (map[string]any, error) {
		if provider != platform {
			return nil, fmt.Errorf("unexpected native runner %s", provider)
		}
		boundRuntimes++
		return runtimeBinding, nil
	}
	d.f.dependencies.WorkerResultEvidence = func(provider, directory string, source map[string]any) (worker.ResultSource, error) {
		evidence, ok := sources[directory]
		if !ok || provider != platform || source["identity"] != nativeIdentity || source["digest"] != evidence.Digest {
			return worker.ResultSource{}, fmt.Errorf("reader received a different native QA source")
		}
		continuationReads++
		return evidence, nil
	}
	var previous workflow.ExecutionOperation
	var latestSource string
	for _, raw := range []string{
		`{"commands":[{"case":2,"operations":[{"kind":"ARGV","argv":["./app","run","invalid"]}]}]}`,
		`{"commands":[{"sharedStep":1,"operations":[{"kind":"ARGV","argv":["./app","prepare"]}]}]}`,
		`{"records":[{"case":1,"result":"EXECUTED_PASS","comparison":"Original case matched its oracle"},{"case":2,"result":"EXECUTED_PASS","comparison":"Remaining case matched its oracle"}]}`,
	} {
		operation, err := fixtureExecution(t, d.f, action)
		if err != nil {
			t.Fatal(err)
		}
		request := fixtureNativeRequest(t, operation)
		if operation.Parent != "" || !jsonValuesEqual(request["binding"], runtimeBinding) {
			t.Fatal("independent execution lost its runner binding")
		}
		if previous.Ref.ExecutionID == "" {
			if request["continuation"] != nil {
				t.Fatal("first turn claimed a fabricated predecessor")
			}
		} else if !jsonValuesEqual(request["continuation"], handle) || operation.SourceResult != latestSource || operation.Ref.AttemptID != previous.Ref.AttemptID || operation.Ref.ExecutionID == previous.Ref.ExecutionID || operation.Material != previous.Material {
			t.Fatal("signed continuation did not reuse the original native session and current checkpoint")
		}
		d.receipt(action)
		issued, ok := driverState(t, d).WorkerInput(action, d.f.definition)
		if !ok || issued.Validation.Binding != input.Binding {
			t.Fatal("continued QA was rebound away from its initial approved cases")
		}
		answer := []byte(raw)
		event, err := worker.DecodeResultWithFacts(issued, d.eventID(), answer, definition.Digest(answer), nil, nil)
		if err != nil {
			t.Fatal(err)
		}
		if accepted := d.submit(event); accepted.Status != "ACCEPTED" {
			t.Fatal("QA semantic result was not accepted", accepted)
		}
		if !event.Result.Validation.Checkpoint {
			break
		}
		checkpoints := driverState(t, d).RecoverableResults[action]
		checkpoint := checkpoints[len(checkpoints)-1]
		latestSource = checkpoint.Digest
		sources[operation.Directory] = worker.ResultSource{Answer: answer, Identity: nativeIdentity, Digest: event.Result.PayloadDigest, SourceResult: checkpoint.SourceResult, Continuation: func() (workflow.NativeHandle, error) { return handle, nil }}
		ended := fixtureExecutionFact(t, d.f, operation, workflow.ExecutionEnded, workflow.ExecutionCompleted, string(d.eventID()))
		ended.Execution.SourceResult = filepath.Join(operation.Directory, "source.json")
		source, err := json.Marshal(map[string]any{"identity": nativeIdentity, "digest": event.Result.PayloadDigest})
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(ended.Execution.SourceResult, source, 0600); err != nil {
			t.Fatal(err)
		}
		d.submit(ended)
		previous = operation
		d.reopen()
		d.drive()
	}
	target := d.run.Validation.Waves[len(d.run.Validation.Waves)-1].Targets[input.Binding.Task.String()]
	if target.Status != "PASS" || len(target.Execution.Records) != 2 || boundRuntimes != 1 || continuationReads != 2 {
		t.Fatal("final comparison did not complete after two exact native continuations", target.Status, boundRuntimes, continuationReads)
	}
}

func TestQACommandRecoveryIssuesOneCompleteInvocation(t *testing.T) {
	t.Parallel()
	d := newValidationDriver(t, "blackbox")
	_, design := d.action(definition.HandlerQADesign)
	manifest := simpleManifest(design)
	manifest.SharedSteps = []qa.SharedStep{{ID: "prepare", Procedure: "Prepare the invalid input and record its value"}}
	manifest.Cases[1].SharedSteps = []string{"prepare"}
	manifest.Cases[1].Operations = nil
	d.reviewReadyWithManifest(manifest)
	compareQACase(t, d, "normal", 0, "valid")
	action, initial := d.action(definition.HandlerQAExecution)
	if !slices.Equal(initial.CommandSources, []string{"shared:prepare", "case:invalid"}) || len(initial.ExecutionFacts) != 1 || initial.ExecutionFacts[0].CaseID != "normal" {
		t.Fatal("initial preparation did not offer both calls alongside the completed case", initial.CommandSources)
	}
	d.receipt(action)
	input, ok := driverState(t, d).WorkerInput(action, d.f.definition)
	if !ok {
		t.Fatal("missing original command duty")
	}
	report := []byte(`{"interruptionReason":"I could not prepare both approved invocations together."}`)
	event, err := worker.DecodeResultWithFacts(input, d.eventID(), report, definition.Digest(report), nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	d.submit(event)
	d.drive()
	retry, issued := d.action(definition.HandlerQAExecution)
	if retry == action || issued.Binding != initial.Binding || issued.Interruption == nil || issued.Interruption.Class != definition.FailureAgentRecoverable {
		t.Fatal("retry did not carry the original preparation failure", issued.Interruption)
	}
	if !slices.Equal(issued.CommandSources, initial.CommandSources[:1]) || !reflect.DeepEqual(issued.ExecutionFacts, initial.ExecutionFacts) {
		t.Fatal("business retry must issue only the unfinished preparation and preserve completed receipts", issued.CommandSources)
	}
	d.receipt(retry)
	previous, err := fixtureExecution(t, d.f, retry)
	if err != nil {
		t.Fatal(err)
	}
	original := readWorkerFile(t, previous.Material.Path)
	d.submit(fixtureExecutionFact(t, d.f, previous, workflow.ExecutionEnded, workflow.ExecutionFailed, string(d.eventID())))
	d.drive()
	decision, err := d.f.PrepareControl(ControlInput{Ask: askPosition(t, d.run, workflow.ControlRecovery), Choice: "fresh"})
	if err != nil {
		t.Fatal(err)
	}
	if _, d.run, err = d.f.SubmitConversationControl(host.Call{}, decision); err != nil {
		t.Fatal(err)
	}
	d.reopen()
	d.drive()
	d.receipt(retry)
	fresh, err := fixtureExecution(t, d.f, retry)
	if err != nil || fresh.Material != previous.Material || fresh.Ref == previous.Ref || fresh.Ref.AttemptID != previous.Ref.AttemptID || !slices.Equal(original, readWorkerFile(t, previous.Material.Path)) {
		t.Fatal("recovery replaced the issued material or attempt", err)
	}
	current, err := d.f.dependencies.ExecutionContext(fresh.Directory)
	if err != nil || current.Validation == nil {
		t.Fatal("recovery lost the issued evidence contract", err)
	}
	if !slices.Equal(current.Validation.CommandCases, initial.CommandCases[:1]) || !slices.Equal(current.Validation.CommandSources, initial.CommandSources[:1]) {
		t.Fatal("recovery should issue just the first unfinished call", current.Validation.CommandSources)
	}
	if current.Validation.Binding != initial.Binding || !reflect.DeepEqual(current.Validation.Interruption, issued.Interruption) || !jsonValuesEqual(current.Validation.Manifest, manifest) || !reflect.DeepEqual(current.Validation.ExecutionFacts, initial.ExecutionFacts) {
		t.Fatal("the recovered call lost the approved contract or original interruption")
	}
	request := fixtureNativeRequest(t, fresh)
	if !strings.Contains(request["prompt"].(string), "本次只准备") {
		t.Fatal("the signed request does not match the single invocation")
	}
	sections, err := worker.ContextSections(current)
	if err != nil || len(sections["calls"]) != 1 || len(sections["recovery"]) != 1 {
		t.Fatal("the recovered context does not match the issued call", err)
	}
	raw := []byte(`{"commands":[{"sharedStep":1,"operations":[{"kind":"ARGV","argv":["./app","prepare","invalid"]},{"kind":"ARGV","argv":["./app","show","invalid"]}]}]}`)
	event, err = worker.DecodeResultWithFacts(current, d.eventID(), raw, definition.Digest(raw), nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	event.Result.Execution = fresh.Ref
	if accepted := d.submit(event); accepted.Status != "ACCEPTED" {
		t.Fatal("the complete ordered invocation was not accepted", accepted)
	}
	d.reopen()
	checkpoint := driverState(t, d).RecoverableResults[retry]
	remaining, err := d.f.dependencies.ExecutionContext(fresh.Directory)
	if err != nil || len(checkpoint) != 2 || remaining.Validation.SourceResult != checkpoint[1].Digest ||
		!slices.Equal(remaining.Validation.CommandCases, initial.CommandCases[1:]) || !slices.Equal(remaining.Validation.CommandSources, initial.CommandSources[1:]) {
		t.Fatal("the next invocation did not follow accepted progress", err)
	}
	bound := checkpoint[1].Validation.QACommands
	if len(bound) != 1 || bound[0].CaseID != "invalid" || bound[0].Source != "shared:prepare" || len(bound[0].Operations) != 2 ||
		!slices.Equal(bound[0].Operations[0].Argv, []string{"./app", "prepare", "invalid"}) || !slices.Equal(bound[0].Operations[1].Argv, []string{"./app", "show", "invalid"}) {
		t.Fatal("the checkpoint changed the signed identity or operation order", bound)
	}
	event.ID = d.eventID()
	if repeat := d.submit(event); repeat.Status != "DUPLICATE" {
		t.Fatal("replay reinterpreted accepted operations against the next call", repeat)
	}
}

func TestInterruptedExecutionCarriesCheckpointAndCompletesOnlyRemainingCases(t *testing.T) {
	t.Parallel()
	for _, reopen := range []bool{false, true} {
		t.Run(map[bool]string{false: "normal", true: "reopen"}[reopen], func(t *testing.T) {
			d := newValidationDriver(t, "blackbox", "quality")
			d.reviewReady()
			id, in := d.action("engine.qa.execution.v4")
			full := executionFor(in)
			tool, environment := workflow.ExecutionIdentities(in.ExecutionFacts)
			d.receipt(id)
			original, err := fixtureExecution(t, d.f, id)
			if err != nil {
				t.Fatal(err)
			}
			part := full
			part.Records = append([]qa.ExecutionRecord(nil), full.Records[:1]...)
			part.Binding.ActualCaseIDs = []string{part.Records[0].CaseID}
			d.submit(workflow.Event{Kind: workflow.KindWorkerResult, Result: &workflow.WorkerResultPayload{ActionID: id, Provider: fixtureProvider, Outcome: workflow.OutcomePass, PayloadDigest: "first actual case", Validation: &workflow.ValidationResult{Binding: in.Binding, Status: "PASS", Execution: &part, Tool: tool, Environment: environment, Checkpoint: true}}})
			checkpoint := driverState(t, d).RecoverableResults[id]
			if len(checkpoint) != 1 {
				t.Fatal("original checkpoint was not accepted")
			}
			d.submit(fixtureExecutionFact(t, d.f, original, workflow.ExecutionEnded, workflow.ExecutionInterrupted, string(d.eventID())))
			if reopen {
				d.reopen()
			}
			replacement, err := fixtureExecution(t, d.f, id)
			if err != nil {
				t.Fatal(err)
			}
			if replacement.Ref.AttemptID != original.Ref.AttemptID || replacement.Ref.ExecutionID == original.Ref.ExecutionID || replacement.Material != original.Material || replacement.SourceResult != checkpoint[0].Digest {
				t.Fatal("interruption replaced the original checkpoint responsibility")
			}
			d.receipt(id)
			context, err := d.f.dependencies.ExecutionContext(replacement.Directory)
			if err != nil {
				t.Fatal(err)
			}
			input := context.Validation
			if input == nil || input.Binding != in.Binding || !reflect.DeepEqual(input.Completed, part.Records) || len(input.PendingCases) != 1 || input.PendingCases[0] == part.Records[0].CaseID {
				t.Fatalf("replacement changed actual completed/remaining partition: %+v", input)
			}
			attempt := driverState(t, d).Attempts[original.Ref.AttemptID]
			if attempt.BusinessFailures != 0 {
				t.Fatal("native interruption consumed business allowance")
			}
			remaining := full
			remaining.Records = append([]qa.ExecutionRecord(nil), full.Records[1:]...)
			remaining.Binding.ActualCaseIDs = nil
			for _, row := range remaining.Records {
				if !slices.Contains(remaining.Binding.ActualCaseIDs, row.CaseID) {
					remaining.Binding.ActualCaseIDs = append(remaining.Binding.ActualCaseIDs, row.CaseID)
				}
			}
			d.submit(workflow.Event{Kind: workflow.KindWorkerResult, Result: &workflow.WorkerResultPayload{ActionID: id, Provider: fixtureProvider, Outcome: workflow.OutcomePass, PayloadDigest: "remaining actual case", SourceResult: input.SourceResult, Validation: &workflow.ValidationResult{Binding: in.Binding, Status: "PASS", Execution: &remaining, Tool: tool, Environment: environment}}})
			gate, gi := d.gateAction("quality")
			d.business(gate, workflow.ValidationResult{Binding: gi.Binding, Status: "PASS"})
			d.drive()
			d.reopen()
			wave := d.run.Validation.Waves[len(d.run.Validation.Waves)-1]
			target := wave.Targets[in.Binding.Task.String()]
			if wave.Status != "COMPLETE" || len(target.Execution.Records) != len(full.Records) {
				t.Fatal("remaining evidence failed to complete the original wave")
			}
			for _, row := range part.Records {
				if !slices.ContainsFunc(target.Execution.Records, func(saved qa.ExecutionRecord) bool { return reflect.DeepEqual(saved, row) }) {
					t.Fatal("replacement rewrote completed case content")
				}
			}
		})
	}
}
