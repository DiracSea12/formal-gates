package app

import (
	"bytes"
	"encoding/json"
	"os"
	"strings"
	"testing"

	"formal-gates/internal/engine/definition"
	"formal-gates/internal/engine/qa"
	"formal-gates/internal/engine/testkit"
	commandfixture "formal-gates/internal/engine/testkit/command"
	"formal-gates/internal/engine/worker"
	"formal-gates/internal/engine/workflow"
	"formal-gates/internal/settings"
)

func TestQAReviewRefreshRetainsTheIssuedMaterial(t *testing.T) {
	t.Parallel()
	d := newValidationDriver(t, "blackbox", "quality")
	design, input := d.action(definition.HandlerQADesign)
	manifest := simpleManifest(input)
	d.business(design, workflow.ValidationResult{Binding: input.Binding, Status: "PASS", Manifest: &manifest})
	action, _ := d.action(definition.HandlerQAReview)
	op, err := fixtureExecution(t, d.f, action)
	if err != nil {
		t.Fatal(err)
	}
	issued, err := readWorkerMaterial(op.Material)
	if err != nil {
		t.Fatal(err)
	}
	d.reopen()
	state := driverState(t, d)
	current, ok := state.WorkerInput(action, d.f.definition)
	if !ok {
		t.Fatal("reopen lost the issued review input")
	}
	refreshed, err := d.f.workerMaterialFrom(state, current, true, map[workflow.WorkerMaterial]worker.Material{op.Material: issued})
	if err != nil {
		t.Fatal(err)
	}
	if refreshed != op.Material {
		t.Fatal("refresh replaced the material that the review received", refreshed)
	}
	context, err := d.f.workerContext(nativeWorkerInvocation{binding: nativeWorkerBinding{Execution: op.Ref}, material: issued})
	if err != nil || context.Pending.AttemptID != issued.Input.Pending.AttemptID {
		t.Fatal("recovery changed the original attempt", err)
	}
}

func TestHostWorkerQAMaterialPreservesIssuedProtocolValues(t *testing.T) {
	requireEndToEnd(t)
	t.Parallel()
	d, _ := nativeQACheckDriverAt(t, testkit.ShortRoot(t), func(m *qa.AcceptanceManifest) {
		m.SharedSteps = []qa.SharedStep{{ID: "prepare-input", Procedure: "Print prepared and capture the command exit and streams"}}
		for i := range m.Cases {
			m.Cases[i].SharedSteps = []string{"prepare-input"}
			m.Cases[i].Operations = []qa.Operation{{Kind: qa.OperationShell, Command: commandfixture.Shell("printf accepted", "[Console]::Write('accepted')")}}
			m.Cases[i].Oracle = "stdout is accepted, stderr is empty and exit is zero"
		}
		m.Cases[1].Operations = []qa.Operation{{Kind: qa.OperationShell, Command: commandfixture.Shell("printf rejected; printf detail >&2; exit 7", "[Console]::Write('rejected'); [Console]::Error.Write('detail'); exit 7")}}
		m.Cases[1].Oracle = "stdout is rejected, stderr is detail and exit is 7"
	})
	action, input := awaitQAInput(t, d, func(in workflow.ValidationInput) bool { return len(in.CommandCases) > 0 })
	if len(input.CommandCases) != 1 || len(input.CommandSources) != 1 || input.CommandSources[0] != "shared:prepare-input" || len(input.ExecutionFacts) != 0 {
		t.Fatal("initial QA material must prepare its missing shared invocation before complete native facts")
	}
	material := d.run.WorkerMaterials[action]
	body, err := os.ReadFile(material.Path)
	if err != nil {
		t.Fatal(err)
	}
	value, err := readWorkerMaterial(material)
	if err != nil {
		t.Fatal(err)
	}
	assertCandidateFiles := func(input workflow.WorkerInput) {
		t.Helper()
		sections, err := worker.ContextSections(input)
		if err != nil || len(sections["candidateFiles"]) != 1 || !jsonValuesEqual(sections["candidateFiles"][0], value.Input.CandidateFiles) {
			t.Fatal("QA did not receive its one frozen candidate file context", err)
		}
	}
	candidate := value.Input.Validation.Execution.Candidate
	entry, err := d.f.vcs.Entry(candidate.Identity, "app.go")
	fields := strings.Fields(entry)
	if err != nil || len(fields) < 4 || fields[1] != "blob" || value.Input.CandidateFiles["app.go"] != fields[2] {
		t.Fatal("the issued metadata differs from the original candidate object", entry, err)
	}
	for path := range value.Input.CandidateFiles {
		if settings.RuntimePath(path) {
			t.Fatal("QA received a runtime artifact identity", path)
		}
	}
	assertCandidateFiles(value.Input)
	for _, role := range []string{definition.HandlerQADesign, definition.HandlerQAReview} {
		otherRole := value.Input
		otherRole.Handler = role
		if sections, err := worker.ContextSections(otherRole); err != nil || sections["candidateFiles"] != nil {
			t.Fatal("other QA roles received the execution candidate identities", role, err)
		}
	}
	snapshot, err := d.f.engine.Load()
	if err != nil {
		t.Fatal(err)
	}
	issued, ok := snapshot.State.WorkerInput(action, d.f.definition)
	if !ok || len(issued.Validation.ExecutionFacts) != 0 || value.Input.Validation.ExecutionFacts != nil || !jsonValuesEqual(issued.Validation, value.Input.Validation) {
		t.Fatal("serialized preparation differs from the original issued input or includes unissued facts")
	}
	operation, err := fixtureExecution(t, d.f, action)
	if err != nil {
		t.Fatal(err)
	}
	legacy := value
	legacy.Input.CandidateFiles = nil
	legacyContext, err := d.f.workerContext(nativeWorkerInvocation{binding: nativeWorkerBinding{Execution: operation.Ref}, material: legacy})
	if err != nil || legacyContext.CandidateFiles != nil {
		t.Fatal("refresh added new facts to an already signed material that had none", err)
	}
	for range 2 {
		context, err := d.f.dependencies.ExecutionContext(operation.Directory)
		if err != nil || !jsonValuesEqual(context.Validation, issued.Validation) {
			t.Fatal("current context lost original QA preparation values", err)
		}
		assertCandidateFiles(context)
		d.reopen()
	}
	raw, err := json.Marshal(map[string]any{"commands": []numberedCall{{SharedStep: 1, Operations: []qa.Operation{{Kind: qa.OperationShell, Command: commandfixture.Shell("printf prepared", "[Console]::Write('prepared')")}}}}})
	if err != nil {
		t.Fatal(err)
	}
	event, err := worker.DecodeResultWithFacts(issued, d.eventID(), raw, "original-shared-invocation-output", nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	d.receipt(action)
	if accepted := d.submit(event); accepted.Status != "ACCEPTED" {
		t.Fatalf("original QA command preparation was rejected: %+v", accepted)
	}
	comparisonAction, comparison := awaitQAInput(t, d, func(in workflow.ValidationInput) bool {
		return len(in.CommandCases) == 0 && len(in.ExecutionFacts) == 2
	})
	if comparisonAction != action {
		t.Fatal("native facts changed the original action identity")
	}
	complete := d.run.WorkerMaterials[action]
	if complete != material {
		t.Fatal("native facts replaced the immutable attempt material")
	}
	progress, err := d.f.ProgressSince(0)
	if err != nil || progress.RecordedCheckMillis == nil || *progress.RecordedCheckMillis <= 0 {
		t.Fatal("completed real checks lack their recorded timing intervals", progress.RecordedCheckMillis, err)
	}
	for _, name := range []string{"complete facts", "persisted complete facts"} {
		if name == "persisted complete facts" {
			d.reopen()
		}
		t.Run(name, func(t *testing.T) {
			current, err := d.f.dependencies.ExecutionContext(operation.Directory)
			if err != nil {
				t.Fatal(err)
			}
			if !jsonValuesEqual(current.Validation.ExecutionFacts, comparison.ExecutionFacts) {
				t.Fatal("material changed the complete original native facts")
			}
			assertCandidateFiles(current)
			for _, fact := range current.Validation.ExecutionFacts {
				if len(fact.Operations) != 2 || fact.Operations[0].Evidence.StdoutText != "prepared" || fact.Operations[0].Evidence.ExitCode != 0 || fact.Operations[0].Evidence.StderrText != "" {
					t.Fatalf("complete native invocation facts differ from the actual commands: %+v", fact)
				}
				stdout, stderr, exit := "accepted", "", 0
				if fact.CaseID == "invalid" {
					stdout, stderr, exit = "rejected", "detail", 7
				} else if fact.CaseID != "normal" {
					t.Fatalf("facts lost the original input identity: %q", fact.CaseID)
				}
				if evidence := fact.Operations[1].Evidence; evidence.StdoutText != stdout || evidence.StderrText != stderr || evidence.ExitCode != exit {
					t.Fatalf("native facts do not match their original case command: case=%q evidence=%+v", fact.CaseID, evidence)
				}
			}

		})
	}

	if unchanged, err := os.ReadFile(material.Path); err != nil || !bytes.Equal(unchanged, body) {
		t.Fatal("later facts or rejected input changes overwrote the original material", err)
	}
}
