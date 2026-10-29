package facade

import (
	"bytes"
	"encoding/json"
	"os"
	"strings"
	"testing"

	"formal-gates/internal/engine/coverage"
	"formal-gates/internal/engine/protocol"
	"formal-gates/internal/engine/testkit"
	"formal-gates/internal/engine/worker"
	"formal-gates/internal/prompts"
)

func TestHostWorkerQAMaterialPreservesIssuedProtocolValues(t *testing.T) {
	requireEndToEnd(t)
	t.Parallel()
	d, _ := nativeQACheckDriverAt(t, testkit.ShortRoot(t), func(m *coverage.AcceptanceManifest) {
		m.SharedSteps = []coverage.SharedStep{{ID: "prepare-input", Procedure: "Print prepared and capture the command exit and streams"}}
		for i := range m.Cases {
			m.Cases[i].SharedSteps = []string{"prepare-input"}
			m.Cases[i].Operations = []coverage.Operation{{Kind: coverage.OperationShell, Command: nativeFixtureCommand("printf accepted", "[Console]::Write('accepted')")}}
			m.Cases[i].Oracle = "stdout is accepted, stderr is empty and exit is zero"
		}
		m.Cases[1].Operations = []coverage.Operation{{Kind: coverage.OperationShell, Command: nativeFixtureCommand("printf rejected; printf detail >&2; exit 7", "[Console]::Write('rejected'); [Console]::Error.Write('detail'); exit 7")}}
		m.Cases[1].Oracle = "stdout is rejected, stderr is detail and exit is 7"
	})
	action, input := awaitQAInput(t, d, func(in protocol.ValidationInput) bool { return len(in.CommandCases) > 0 })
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
	snapshot, err := d.f.engine.Load()
	if err != nil {
		t.Fatal(err)
	}
	issued, ok := snapshot.State.WorkerInput(action, d.f.definition)
	if !ok || issued.Validation.ExecutionFacts == nil || value.Input.Validation.ExecutionFacts != nil || !jsonValuesEqual(issued.Validation, value.Input.Validation) {
		t.Fatal("normal issuance did not exercise the empty optional facts JSON round trip")
	}
	for _, name := range []string{"initial command preparation", "persisted command preparation"} {
		if name == "persisted command preparation" {
			d.reopen()
		}
		t.Run(name, func(t *testing.T) {
			identity, err := d.f.HostWorkerContinuation(material)
			if err != nil || identity != "" {
				t.Fatalf("fresh QA preparation rejected its unchanged issued protocol values: identity=%q err=%v", identity, err)
			}
		})
	}
	catalog, err := prompts.LoadPromptCatalog(d.f.admission.Target)
	if err != nil {
		t.Fatal(err)
	}
	for _, change := range []struct {
		name  string
		apply func(*protocol.WorkerInput)
	}{
		{"pending task", func(in *protocol.WorkerInput) { in.Pending.Task.Scope += "-different" }},
		{"execution model", func(in *protocol.WorkerInput) { in.Execution.Model = "different-model" }},
		{"validation candidate", func(in *protocol.WorkerInput) { in.Validation.Binding.Candidate = "different-candidate" }},
	} {
		t.Run(change.name, func(t *testing.T) {
			var changed worker.Material
			if err := json.Unmarshal(body, &changed); err != nil {
				t.Fatal(err)
			}
			changed.Input.Materials = nil
			change.apply(&changed.Input)
			ref, err := d.f.workerMaterial(changed.Input, catalog, true)
			if err != nil {
				t.Fatal(err)
			}
			if _, err := d.f.HostWorkerContinuation(ref); err == nil || !strings.Contains(err.Error(), "host continuation input changed") {
				t.Fatalf("real protocol value change was not rejected: %v", err)
			}
		})
	}
	raw, err := json.Marshal(map[string]any{"commands": [][]coverage.Operation{{{Kind: coverage.OperationShell, Command: nativeFixtureCommand("printf prepared", "[Console]::Write('prepared')")}}}})
	if err != nil {
		t.Fatal(err)
	}
	event, err := worker.DecodeResult(issued, d.eventID(), raw, "original-shared-invocation-output")
	if err != nil {
		t.Fatal(err)
	}
	d.receipt(action)
	if accepted := d.submit(event); accepted.Status != "ACCEPTED" {
		t.Fatalf("original QA command preparation was rejected: %+v", accepted)
	}
	comparisonAction, comparison := awaitQAInput(t, d, func(in protocol.ValidationInput) bool {
		return len(in.CommandCases) == 0 && len(in.ExecutionFacts) == 2
	})
	if comparisonAction != action {
		t.Fatal("native facts changed the original action identity")
	}
	complete := d.run.WorkerMaterials[action]
	if complete == material {
		t.Fatal("completed native facts did not produce their current material")
	}
	progress, err := d.f.ProgressSince(0, nil)
	if err != nil || progress.RecordedCheckMillis == nil || *progress.RecordedCheckMillis <= 0 {
		t.Fatal("completed real checks lack their recorded timing intervals", progress.RecordedCheckMillis, err)
	}
	for _, name := range []string{"complete facts", "persisted complete facts"} {
		if name == "persisted complete facts" {
			d.reopen()
		}
		t.Run(name, func(t *testing.T) {
			frozen, err := readWorkerMaterial(complete)
			if err != nil {
				t.Fatal(err)
			}
			if !jsonValuesEqual(frozen.Input.Validation.ExecutionFacts, comparison.ExecutionFacts) {
				t.Fatal("material changed the complete original native facts")
			}
			for _, fact := range frozen.Input.Validation.ExecutionFacts {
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
			if identity, err := d.f.HostWorkerContinuation(complete); err != nil || identity != "" {
				t.Fatalf("comparison rejected unchanged complete native facts: identity=%q err=%v", identity, err)
			}
		})
	}
	t.Run("changed native fact", func(t *testing.T) {
		frozen, err := readWorkerMaterial(complete)
		if err != nil {
			t.Fatal(err)
		}
		frozen.Input.Materials = nil
		frozen.Input.Validation.ExecutionFacts[0].Operations[0].Evidence.StdoutText = "different-output"
		ref, err := d.f.workerMaterial(frozen.Input, catalog, true)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := d.f.HostWorkerContinuation(ref); err == nil || !strings.Contains(err.Error(), "host continuation input changed") {
			t.Fatalf("changed execution fact was not rejected: %v", err)
		}
	})
	if unchanged, err := os.ReadFile(material.Path); err != nil || !bytes.Equal(unchanged, body) {
		t.Fatal("later facts or rejected input changes overwrote the original material", err)
	}
}
