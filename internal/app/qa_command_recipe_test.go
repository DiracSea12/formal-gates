package app

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"

	"formal-gates/internal/engine/definition"
	"formal-gates/internal/engine/qa"
	"formal-gates/internal/engine/testkit"
	commandfixture "formal-gates/internal/engine/testkit/command"
	"formal-gates/internal/engine/worker"
	"formal-gates/internal/engine/workflow"
)

func submitQAAnswer(t *testing.T, d *validationDriver, action string, raw []byte) workflow.Event {
	t.Helper()
	event, op := submitQAProgress(t, d, action, raw)
	d.submit(fixtureExecutionFact(t, d.f, op, workflow.ExecutionEnded, workflow.ExecutionCompleted, string(d.eventID())))
	return event
}

func submitQAProgress(t *testing.T, d *validationDriver, action string, raw []byte) (workflow.Event, workflow.ExecutionOperation) {
	t.Helper()
	d.receipt(action)
	op, err := fixtureExecution(t, d.f, action)
	if err != nil {
		t.Fatal(err)
	}
	input, err := d.f.dependencies.ExecutionContext(op.Directory)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := worker.DecodeSubmission(input, raw, nil, nil); err != nil {
		t.Fatal(err)
	}
	event, err := worker.DecodeResultWithFacts(input, d.eventID(), raw, definition.Digest(raw), nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	event.Result.Execution = op.Ref
	if accepted := d.submit(event); accepted.Status != "ACCEPTED" && accepted.Status != "STAGED" {
		t.Fatal("QA submission rejected", accepted)
	}
	return event, op
}

func compareQACase(t *testing.T, d *validationDriver, id string, exit int, output string) {
	t.Helper()
	action, input := d.action(definition.HandlerQAExecution)
	index := slices.IndexFunc(input.ExecutionFacts, func(f workflow.ExecutionFact) bool { return f.CaseID == id })
	if index < 0 || !slices.Contains(input.PendingCases, id) || len(input.CommandCases) != 0 {
		t.Fatal("expected the original case before remaining calls", id, input.PendingCases, input.CommandSources)
	}
	fact := input.ExecutionFacts[index]
	evidence := fact.Operations[len(fact.Operations)-1].Evidence
	if evidence.ExitCode != exit || !strings.Contains(evidence.StdoutText, output) {
		t.Fatal("unexpected native case result", id, evidence)
	}
	event := submitQAAnswer(t, d, action, fmt.Appendf(nil, `{"records":[{"case":%d,"result":"EXECUTED_PASS","comparison":"The observed output and exit match the approved input oracle"}]}`, approvedCase(id, input.Manifest)))
	if !event.Result.Validation.Checkpoint || !slices.Equal(event.Result.Validation.Execution.Binding.ActualCaseIDs, []string{id}) {
		t.Fatal("the checkpoint must save only the compared case", id)
	}
	d.drive()
}

func TestQAComparisonPrecedesRemainingInvocations(t *testing.T) {
	t.Parallel()
	d := newValidationDriver(t, "blackbox")
	_, design := d.action(definition.HandlerQADesign)
	manifest := simpleManifest(design)
	for i := range manifest.Cases {
		manifest.Cases[i].Operations = nil
	}
	d.reviewReadyWithManifest(manifest)
	action, issued := d.action(definition.HandlerQAExecution)
	if !slices.Equal(issued.CommandCases, []string{"invalid", "normal"}) {
		t.Fatal("unexpected original calls", issued.CommandCases)
	}
	submitQAAnswer(t, d, action, []byte(`{"commands":[{"case":2,"operations":[{"kind":"ARGV","argv":["./app","run","invalid"]}]}]}`))
	d.reopen()
	d.drive()
	compareQACase(t, d, "invalid", 2, "rejected invalid input")
	d.reopen()
	resumed, remaining := d.action(definition.HandlerQAExecution)
	if resumed != action || remaining.Binding != issued.Binding || !slices.Equal(remaining.CommandCases, []string{"normal"}) ||
		len(remaining.Completed) != 1 || remaining.Completed[0].CaseID != "invalid" {
		t.Fatal("the pending invocation did not continue the approved work", remaining.CommandCases, remaining.Completed)
	}
	submitQAAnswer(t, d, resumed, []byte(`{"commands":[{"case":1,"operations":[{"kind":"ARGV","argv":["./app","run","valid"]}]}]}`))
	d.drive()
	submitQAAnswer(t, d, resumed, []byte(`{"records":[{"case":1,"result":"EXECUTED_PASS","comparison":"The valid input was accepted with exit zero"}]}`))
	d.drive()
	waves := d.run.Validation.Waves
	target := waves[len(waves)-1].Targets[issued.Binding.Task.String()]
	if target.Status != "PASS" || len(target.Execution.Records) != 2 || !slices.Contains(target.Execution.Records, remaining.Completed[0]) {
		t.Fatal("the final verdict lost earlier evidence", target.Status)
	}
}

func TestQACommandRepairBeforeRemainingCalls(t *testing.T) {
	requireEndToEnd(t)
	t.Parallel()
	root := testkit.ShortRoot(t)
	config := filepath.Join(root, ".gates", "config.json")
	if err := os.MkdirAll(filepath.Dir(config), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(config, []byte(`{"qaCapacity":1}`), 0600); err != nil {
		t.Fatal(err)
	}
	d, manifest := nativeQACheckDriverAt(t, root, func(m *qa.AcceptanceManifest) {
		for i := range m.Cases {
			m.Cases[i].Operations = nil
			m.Cases[i].PublicEntry = "git rev-parse"
			m.Cases[i].Steps = "Check the Git work tree"
			m.Cases[i].Oracle = "Git reports true with exit zero"
		}
		m.Cases[1].Steps = "Verify the nonexistent revision refs/heads/absent"
		m.Cases[1].Oracle = "Git rejects the unknown revision with exit 128"
		for _, id := range []string{"prefix", "root"} {
			item, edge := m.Cases[0], m.Edges[0]
			item.CaseID, edge.CaseID = id, id
			item.Steps = "Read the repository " + id
			item.Oracle = "Git reports the original repository " + id + " with exit zero"
			m.Cases = append(m.Cases, item)
			m.Edges = append(m.Edges, edge)
		}
	})
	action, issued := awaitQAInput(t, d, func(v workflow.ValidationInput) bool { return len(v.CommandCases) != 0 })
	if !slices.Equal(issued.CommandCases, []string{"invalid", "normal", "prefix", "root"}) || driverState(t, d).Settings.Values.QACapacity != 1 {
		t.Fatal("expected the four missing calls and one QA worker", issued.CommandCases)
	}
	bad := qa.Operation{Kind: qa.OperationShell, Command: commandfixture.Shell("printf 'unresolved placeholder' >&2; exit 7", "[Console]::Error.Write('unresolved placeholder'); exit 7")}
	raw, err := json.Marshal(map[string]any{"commands": []numberedCall{
		{Case: 2, Operations: []qa.Operation{bad}},
		{Case: 1, Operations: []qa.Operation{{Kind: qa.OperationArgv, Argv: []string{"git", "rev-parse", "--is-inside-work-tree"}}}},
	}})
	if err != nil {
		t.Fatal(err)
	}
	_, writer := submitQAProgress(t, d, action, raw)
	d.reopen()
	_, comparison := awaitQAInput(t, d, func(v workflow.ValidationInput) bool { return len(v.ExecutionFacts) == 2 })
	if len(comparison.CommandCases) != 0 || !slices.Equal(comparison.ExecutionCaseIDs(), []string{"invalid", "normal"}) {
		t.Fatal("unprepared calls displaced the original receipts", comparison.CommandCases, comparison.ExecutionCaseIDs())
	}
	defective := comparison.ExecutionFacts[0].Operations[0]
	good := comparison.ExecutionFacts[1].Operations[0]
	if defective.Evidence.ExitCode != 7 || defective.Evidence.StderrText != "unresolved placeholder" ||
		good.Evidence.ExitCode != 0 || strings.TrimSpace(good.Evidence.StdoutText) != "true" {
		t.Fatal("the original commands did not reproduce the expected evidence", defective.Evidence, good.Evidence)
	}
	report, _ := submitQAProgress(t, d, action, []byte(`{"commandIssues":[{"case":2,"operation":1,"reason":"An unresolved placeholder stopped the script before Git ran"}]}`))
	judgment := submitQAAnswer(t, d, action, []byte(`{"records":[{"case":1,"result":"EXECUTED_PASS","comparison":"Git reported true and exited zero"}]}`))
	if report.Result.Execution != writer.Ref || judgment.Result.Execution != writer.Ref {
		t.Fatal("command, issue and comparison checkpoints must share one execution")
	}
	d.reopen()
	d.drive()
	design, repair := d.action(definition.HandlerQADesign)
	if repair.Binding.QACommandIssue != defective.ActionID || repair.Manifest.Version() != manifest.Version() {
		t.Fatal("repair did not select the original defective invocation", repair.Binding)
	}
	submitQAAnswer(t, d, design, []byte(`{"commands":[{"case":2,"operations":[{"kind":"ARGV","argv":["git","rev-parse","--verify","refs/heads/absent"]}]}]}`))
	d.reopen()
	awaitQAInput(t, d, func(v workflow.ValidationInput) bool { return slices.Equal(v.ExecutionCaseIDs(), []string{"invalid"}) })
	compareQACase(t, d, "invalid", 128, "")
	resumed, remaining := d.action(definition.HandlerQAExecution)
	if resumed == action || remaining.Binding != issued.Binding || len(remaining.Completed) != 2 ||
		!slices.Equal(remaining.CommandCases, []string{"prefix", "root"}) || !reflect.DeepEqual(remaining.ExecutionFacts[1].Operations[0], good) {
		t.Fatal("missing or repeated case after correction", remaining.CommandCases, remaining.Completed)
	}
	report.ID = d.eventID()
	d.submit(report)
	current, ok := driverState(t, d).CurrentAttempt(issued.Binding.Task)
	if !ok || current.BusinessFailures != 0 || current.ActionID != resumed {
		t.Fatal("replayed correction changed the original execution allowance", current.BusinessFailures, current.ActionID)
	}
	submitQAAnswer(t, d, resumed, []byte(`{"commands":[{"case":3,"operations":[{"kind":"ARGV","argv":["git","rev-parse","--show-prefix"]}]},{"case":4,"operations":[{"kind":"ARGV","argv":["git","rev-parse","--show-toplevel"]}]}]}`))
	_, last := awaitQAInput(t, d, func(v workflow.ValidationInput) bool { return len(v.ExecutionFacts) == 4 })
	if !slices.Equal(last.ExecutionCaseIDs(), []string{"prefix", "root"}) || strings.TrimSpace(last.ExecutionFacts[2].Operations[0].Evidence.StdoutText) != "" ||
		!filepath.IsAbs(strings.TrimSpace(last.ExecutionFacts[3].Operations[0].Evidence.StdoutText)) {
		t.Fatal("the next comparison must cover just the new Git output", last.ExecutionCaseIDs())
	}
	submitQAAnswer(t, d, resumed, []byte(`{"records":[{"case":3,"result":"EXECUTED_PASS","comparison":"The prefix is empty at the repository root"},{"case":4,"result":"EXECUTED_PASS","comparison":"The root is an absolute path"}]}`))
	d.drive()
	waves := d.run.Validation.Waves
	target := waves[len(waves)-1].Targets[issued.Binding.Task.String()]
	if target.Status != "PASS" || len(target.Execution.Records) != 4 || !slices.Equal(target.Execution.Binding.ActualCaseIDs, issued.CommandCases) {
		t.Fatal("the final verdict must cover the original four cases", target.Status)
	}
}

func TestQACommandRepairReusesOriginalOperations(t *testing.T) {
	requireEndToEnd(t)
	t.Parallel()
	prefix := qa.Operation{Kind: qa.OperationArgv, Argv: []string{"git", "rev-parse", "--show-prefix"}, Stdin: "first\n"}
	bad := qa.Operation{Kind: qa.OperationShell, Command: commandfixture.Shell("printf stopped >&2; exit 19", "[Console]::Error.Write('stopped'); exit 19"), Stdin: "second\n"}
	recipe := []qa.Operation{prefix, bad, bad}
	check := qa.Operation{Kind: qa.OperationArgv, Argv: []string{"git", "rev-parse", "--is-inside-work-tree"}}
	d, manifest := nativeQACheckDriverAt(t, testkit.ShortRoot(t), func(m *qa.AcceptanceManifest) {
		m.Cases[0].Operations = []qa.Operation{check}
		m.Cases[0].SharedSteps = []string{"prepare"}
		m.Cases[1].Operations = nil
		m.Cases[1].SharedSteps = []string{"prepare"}
		m.SharedSteps = []qa.SharedStep{{ID: "prepare", Procedure: "Check the Git work tree and its prefix"}}
		for i := range m.Cases {
			m.Cases[i].PublicEntry = "git rev-parse"
			m.Cases[i].Steps = "Check the working tree from the repository root"
			m.Cases[i].Oracle = "Git reports true and exits zero"
		}
	})
	action, input := awaitQAInput(t, d, func(v workflow.ValidationInput) bool { return len(v.CommandCases) != 0 })
	if !slices.Equal(input.CommandSources, []string{"shared:prepare", "case:invalid"}) {
		t.Fatal("missing original shared and case invocations", input.CommandSources)
	}
	raw, err := json.Marshal(map[string]any{"commands": []numberedCall{{SharedStep: 1, Operations: []qa.Operation{check, prefix}}, {Case: 2, Operations: recipe}}})
	if err != nil {
		t.Fatal(err)
	}
	submitQAAnswer(t, d, action, raw)
	action, comparison := awaitQAInput(t, d, func(v workflow.ValidationInput) bool { return len(v.ExecutionFacts) == 2 })
	index := slices.IndexFunc(comparison.ExecutionFacts, func(f workflow.ExecutionFact) bool { return f.CaseID == "invalid" })
	if index < 0 || len(comparison.ExecutionFacts[index].Operations) != 5 {
		t.Fatal("missing original case operations and preparation", comparison.ExecutionFacts)
	}
	operations := comparison.ExecutionFacts[index].Operations
	if operations[2].Evidence.ExitCode != 0 || operations[3].Evidence.ExitCode != 19 || operations[4].Evidence.ExitCode != 19 {
		t.Fatal("the invocation did not reproduce both errors", operations)
	}
	const reason = "Both final Git checks stopped before calling Git"
	judgments := worker.ExecutionJudgments{CommandIssues: []worker.QACommandIssue{{Case: 2, Operation: 4, Reason: reason}}}
	judgments.Records = []worker.Observation{{Case: 1, Result: qa.ExecutedPass, Comparison: "Git reported true and exited zero"}}
	duplicate := judgments
	duplicate.CommandIssues = append(slices.Clone(judgments.CommandIssues), worker.QACommandIssue{Case: 2, Operation: 5, Reason: reason})
	duplicated, err := json.Marshal(duplicate)
	if err != nil {
		t.Fatal(err)
	}
	issued, ok := driverState(t, d).WorkerInput(action, d.f.definition)
	if _, err := worker.DecodeSubmission(issued, duplicated, nil, nil); !ok || err == nil {
		t.Fatal("one case could be split into conflicting invocation corrections")
	}
	raw, err = json.Marshal(judgments)
	if err != nil {
		t.Fatal(err)
	}
	submitQAAnswer(t, d, action, raw)
	d.reopen()
	d.drive()
	id, design := d.action(definition.HandlerQADesign)
	if design.Binding.QACommandIssue != operations[3].ActionID || design.Manifest.Version() != manifest.Version() {
		t.Fatal("repair lost the reported receipt or frozen manifest", design.Binding)
	}
	op, err := fixtureExecution(t, d.f, id)
	if err != nil {
		t.Fatal(err)
	}
	material, err := readWorkerMaterial(op.Material)
	if err != nil {
		t.Fatal(err)
	}
	sections, err := worker.ContextSections(material.Input)
	if err != nil || len(sections["facts"]) != 2 {
		t.Fatal("missing repair facts", err)
	}
	fact := sections["facts"][1].(map[string]any)
	original, _ := fact["operations"].([]any)
	if len(original) != len(recipe) || fact["reportedIssue"] != reason || fact["reportedOperation"] != 2 {
		t.Fatal("the reported operation must select the first repeated command after excluding the shared preparation", fact)
	}
	for i, value := range original {
		operation := value.(map[string]any)
		source := map[string]any{"section": "stdin", "entry": 2, "record": i + 1}
		if operation["kind"] != recipe[i].Kind || i == 0 && !reflect.DeepEqual(operation["argv"], prefix.Argv) ||
			i > 0 && operation["command"] != bad.Command || !reflect.DeepEqual(operation["stdin"], source) ||
			sections["stdin"][1].(worker.ContextStreams)[i+1] != recipe[i].Stdin {
			t.Fatal("original operation lost its arguments or input", operation)
		}
	}
	evidence := fact["evidence"].(map[string]any)
	if sections["stderr"][1].(worker.ContextStreams)[1] != "stopped" || evidence["exitCode"] != 19 ||
		!reflect.DeepEqual(evidence["stderrText"], map[string]any{"section": "stderr", "entry": 2, "record": 1}) {
		t.Fatal("the original receipt is not bound to the reported position", fact)
	}
	if _, err := worker.DecodeSubmission(material.Input, []byte(`{"commands":[{"case":2,"operations":[{"reuse":4}]}]}`), nil, nil); err == nil {
		t.Fatal("the comparison ordinal granted reuse outside the case recipe")
	}
	d.reopen()
	restored, ok := driverState(t, d).WorkerInput(id, d.f.definition)
	reread, err := worker.ContextSections(restored)
	if !ok || err != nil || !reflect.DeepEqual(reread["facts"], sections["facts"]) {
		t.Fatal("reopening changed the original correction context", err)
	}
	submitQAAnswer(t, d, id, []byte(`{"commands":[{"case":2,"operations":[{"reuse":1},{"reuse":2,"kind":"ARGV","argv":["git","rev-parse","--is-inside-work-tree"]},{"reuse":1,"argv":[{"reuse":1},{"reuse":2},"--is-inside-work-tree"]}]}]}`))
	d.reopen()
	remaining, corrected := awaitQAInput(t, d, func(v workflow.ValidationInput) bool { return slices.Equal(v.PendingCases, []string{"invalid"}) })
	if corrected.Binding != comparison.Binding || len(corrected.Completed) == 0 || len(corrected.ExecutionFacts) != 2 ||
		!reflect.DeepEqual(corrected.ExecutionFacts[1-index], comparison.ExecutionFacts[1-index]) {
		t.Fatal("correction changed the original comparison or its completed case", corrected)
	}
	actions := corrected.ExecutionFacts[index].Operations
	if len(actions) != 5 || !reflect.DeepEqual(actions[:2], operations[:2]) {
		t.Fatal("correction changed the approved preparation or unrelated comparison", corrected)
	}
	want := []qa.Operation{prefix, check, check}
	want[1].Stdin, want[2].Stdin = bad.Stdin, prefix.Stdin
	for i, action := range actions[2:] {
		if !reflect.DeepEqual(action.Parameters.QA.Recipe, want) || action.Evidence.ExitCode != 0 ||
			i > 0 && strings.TrimSpace(action.Evidence.StdoutText) != "true" {
			t.Fatal("the repaired case did not execute the selected source operations in order", action)
		}
	}
	submitQAAnswer(t, d, remaining, []byte(`{"records":[{"case":2,"result":"EXECUTED_PASS","comparison":"Both corrected Git invocations printed true and exited zero"}]}`))
	d.drive()
	waves := d.run.Validation.Waves
	if wave := waves[len(waves)-1]; wave.Status != "COMPLETE" || wave.Targets[comparison.Binding.Task.String()].Status != "PASS" {
		t.Fatal("correcting the original invocation left the original wave unfinished", wave.Status)
	}
}
