package harness

import (
	"encoding/json"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"formal-gates/internal/engine/definition"
	"formal-gates/internal/engine/qa"
	"formal-gates/internal/engine/worker"
	"formal-gates/internal/engine/workflow"
	"formal-gates/internal/host"
	"formal-gates/internal/jsondoc"
)

func readQACheckpoint(t *testing.T, directory, body string, services ExecutionServices) (*workflow.ValidationResult, []nativeToolFact) {
	t.Helper()
	stored, err := submittedSemantics(directory, services)
	if err != nil || string(stored) != body {
		t.Fatalf("QA submission changed on recovery: %s %v", stored, err)
	}
	tools, err := newNativeWorkspaceTools(directory, services)
	if err != nil || len(tools.facts) == 0 {
		t.Fatal("missing published QA evidence", err)
	}
	fact := tools.facts[len(tools.facts)-1]
	if fact.Kind != "semantics" || fact.Job != directory || string(fact.Content) != body {
		t.Fatal("QA checkpoint lost its original invocation or content", fact)
	}
	digest, err := semanticFactDigest(fact)
	if err != nil {
		t.Fatal(err)
	}
	event, err := worker.DecodeResultWithFacts(tools.material.Input, "checkpoint", stored, digest, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	result := event.Result
	if result.Outcome != workflow.OutcomePass || result.FailureClass != "" || result.InterruptionReason != "" || result.Validation == nil || !result.Validation.Checkpoint {
		t.Fatal("partial QA evidence became an interruption or a final verdict", result)
	}
	if result.SourceResult != fact.SourceResult || result.PayloadDigest != digest {
		t.Fatal("QA checkpoint lost its source", result)
	}
	return result.Validation, tools.facts
}

func TestQACommandPreparationCorrectsUnfinishedCallsBeforePublication(t *testing.T) {
	input := nativeSchemaRoleInputs()["execution-commands"]
	input.Validation.Binding.Candidate = "approved-candidate"
	input.Validation.CommandCases = []string{"first", "second"}
	input.Validation.CommandSources = []string{"case:first", "case:second"}
	input.Validation.Manifest.Cases = []qa.AcceptanceCase{{CaseID: "first"}, {CaseID: "second"}}
	directory := nativeSchemaToolFixture(t, "", host.Codex, input)
	for range 2 {
		reply := semanticAdmissionCall(t, directory, `{"interruptionReason":"未能准备完整观察器，未执行"}`)
		if jsondoc.Get(reply, "isError") != true || jsondoc.Get(jsondoc.Get(reply, "structuredContent"), "requirementRejected") != true {
			t.Fatal("the original invocation could not correct unfinished preparation", reply)
		}
	}
	if facts := semanticAdmissionFacts(t, directory); len(facts) != 0 {
		t.Fatal("unfinished preparation published a worker result", facts)
	}
	submit := func(directory, raw, caseID string, argv []string) []nativeToolFact {
		t.Helper()
		for range 2 {
			if reply := semanticAdmissionCall(t, directory, raw); jsondoc.Get(reply, "isError") != false {
				t.Fatal("the original invocation rejected a prepared call", reply)
			}
		}
		result, facts := readQACheckpoint(t, directory, raw, ExecutionServices{})
		want := []workflow.QACaseOperations{{CaseID: caseID, Operations: []qa.Operation{{Kind: qa.OperationArgv, Argv: argv}}}}
		if facts[len(facts)-1].SourceResult != input.Validation.SourceResult || result.Binding != input.Validation.Binding || !reflect.DeepEqual(result.QACommands, want) {
			t.Fatal("prepared call bound to a different case or candidate", result)
		}
		return facts
	}
	const partial = `{"commands":[{"case":2,"operations":[{"argv":["go","version"],"kind":"ARGV"}]}]}`
	first := submit(directory, partial, "second", []string{"go", "version"})
	if len(first) != 1 {
		t.Fatal("repeated submission duplicated the prepared operation", first)
	}
	input.Validation.CommandCases = []string{"first"}
	input.Validation.CommandSources = []string{"case:first"}
	input.Validation.SourceResult = "accepted-command-checkpoint"
	remaining := nativeSchemaToolFixture(t, filepath.Join(filepath.Dir(directory), "remaining"), host.Codex, input)
	if reply := semanticAdmissionCall(t, remaining, partial); jsondoc.Get(reply, "isError") != true {
		t.Fatal("the remaining invocation accepted an already prepared call", reply)
	}
	const complete = `{"commands":[{"case":1,"operations":[{"argv":["go","env","GOVERSION"],"kind":"ARGV"}]}]}`
	all := submit(remaining, complete, "first", []string{"go", "env", "GOVERSION"})
	if len(all) != 2 || !reflect.DeepEqual(first[0], all[0]) {
		t.Fatal("the remaining invocation duplicated or changed the accepted checkpoint", all)
	}
}

func TestNativeQACommandBindingAllowsCorrectingRejectedCalls(t *testing.T) {
	input := workflow.WorkerInput{
		InputCodec: workflow.WorkerInputCodec, OutputCodec: worker.OutputCodec,
		Handler: definition.HandlerQAExecution, Provider: "zcode",
		Validation: &workflow.ValidationInput{
			CommandCases:   []string{"public-entry", "alternate-entry"},
			CommandSources: []string{"shared:prepare-fixture", "case:alternate-entry"},
			Manifest: qa.AcceptanceManifest{
				Cases:       []qa.AcceptanceCase{{CaseID: "public-entry", SharedSteps: []string{"prepare-fixture"}}, {CaseID: "alternate-entry"}},
				SharedSteps: []qa.SharedStep{{ID: "prepare-fixture"}},
			},
		},
	}
	directory := nativeSchemaToolFixture(t, "", input.Provider, input)
	const rejected = `{"commands":[{"operations":[{"argv":["go","build","-o","produced","."],"kind":"ARGV"}],"sharedStep":1},{"case":2,"operations":[{"argv":["./produced","  input  "],"kind":"ARGV","stdin":"original\n"},{"command":"go version","kind":"SHELL"}]},{"case":1,"operations":[{"argv":["go","version"],"kind":"ARGV"}]}]}`
	reply := semanticAdmissionCall(t, directory, rejected)
	feedback := jsondoc.Text(jsondoc.Get(jsondoc.List(jsondoc.Get(reply, "content"))[0], "text"))
	if jsondoc.Get(reply, "isError") != true || !strings.Contains(feedback, "commands") {
		t.Errorf("an unissued command requires immediate feedback: %v", reply)
	}
	if facts := semanticAdmissionFacts(t, directory); len(facts) != 0 {
		t.Errorf("rejected command published semantic facts: %+v", facts)
	}

	const corrected = `{"commands":[{"operations":[{"argv":["go","build","-o","produced","."],"kind":"ARGV"}],"sharedStep":1},{"case":2,"operations":[{"argv":["./produced","  input  "],"kind":"ARGV","stdin":"original\n"},{"command":"go version","kind":"SHELL"}]}]}`
	for range 2 {
		reply := semanticAdmissionCall(t, directory, corrected)
		if jsondoc.Get(reply, "isError") != false {
			t.Errorf("same invocation must accept the corrected command binding: %v", reply)
		}
	}
	result, facts := readQACheckpoint(t, directory, corrected, ExecutionServices{})
	if len(facts) != 1 {
		t.Fatalf("expected one semantic fact with the original corrected binding: %+v", facts)
	}
	want := []workflow.QACaseOperations{
		{CaseID: "public-entry", Source: "shared:prepare-fixture", Operations: []qa.Operation{
			{Kind: qa.OperationArgv, Argv: []string{"go", "build", "-o", "produced", "."}},
		}},
		{CaseID: "alternate-entry", Operations: []qa.Operation{
			{Kind: qa.OperationArgv, Argv: []string{"./produced", "  input  "}, Stdin: "original\n"},
			{Kind: qa.OperationShell, Command: "go version"},
		}},
	}
	if !reflect.DeepEqual(result.QACommands, want) {
		t.Fatalf("binding lost issued identities, operation order or values: %+v", result)
	}
}

func TestHostQACommandBindingAllowsCorrectingRejectedSubmission(t *testing.T) {
	input := workflow.WorkerInput{
		InputCodec: workflow.WorkerInputCodec, OutputCodec: worker.OutputCodec,
		Handler:    definition.HandlerQAExecution,
		Validation: &workflow.ValidationInput{CommandCases: []string{"public-entry"}, Manifest: qa.AcceptanceManifest{Cases: []qa.AcceptanceCase{{CaseID: "public-entry"}}}},
	}
	directory := nativeSchemaToolFixture(t, "", host.Codex, input)
	ref := host.Invocation{Provider: host.Codex, Session: creationChild, Parent: creationRoot, Turn: "original-turn"}
	facts := creationIdentity(ref.Session, ref.Parent, "/root/worker") +
		creationRecord("event_msg", map[string]string{"type": "task_started", "turn_id": ref.Turn}) +
		creationRecord("turn_context", map[string]string{"turn_id": ref.Turn, "model": "original-model", "effort": "high"})
	ref.Transcript = creationRollout(t, t.TempDir(), ref.Session, facts)
	services := referenceServices(ref)
	services.AdmitWorkspace = nativeToolAdmission
	rejected := json.RawMessage(`{"commands":[{"case":1,"operations":[{"argv":["go","version"],"kind":"ARGV"}]},{"case":2,"operations":[{"argv":["go","version"],"kind":"ARGV"}]}]}`)
	if _, err := InvokeHostWorkerTool(directory, "submit", ref.Session, rejected, services); err == nil || !strings.Contains(err.Error(), "commands") {
		t.Fatalf("host worker received no reason for its rejected binding: %v", err)
	}
	if facts := semanticAdmissionFacts(t, directory); len(facts) != 0 {
		t.Fatalf("host worker published a rejected binding: %+v", facts)
	}
	corrected := json.RawMessage(`{"commands":[{"case":1,"operations":[{"argv":["go","version"],"kind":"ARGV"}]}]}`)
	if _, err := InvokeHostWorkerTool(directory, "submit", ref.Session, corrected, services); err != nil {
		t.Fatalf("same host worker invocation could not correct its binding: %v", err)
	}
	accepted := semanticAdmissionFacts(t, directory)
	if len(accepted) != 1 || accepted[0].Job != directory || accepted[0].Kind != "semantics" || string(accepted[0].Content) != string(corrected) {
		t.Fatalf("host worker did not retain its original corrected binding: %+v", accepted)
	}
}

func TestNativeQACommandBindingPublishesAndEnforcesNumberedCalls(t *testing.T) {
	input := nativeSchemaRoleInputs()["execution-commands"]
	input.Provider = "zcode"
	input.Validation.Binding.Candidate = "approved-candidate"
	input.Validation.CommandCases = []string{"public-entry", "alternate-entry"}
	input.Validation.CommandSources = []string{"case:public-entry", "shared:prepare-fixture"}
	input.Validation.Manifest = qa.AcceptanceManifest{
		Cases:       []qa.AcceptanceCase{{CaseID: "public-entry"}, {CaseID: "alternate-entry", SharedSteps: []string{"prepare-fixture"}}},
		SharedSteps: []qa.SharedStep{{ID: "prepare-fixture"}},
	}
	directory := nativeSchemaToolFixture(t, "", input.Provider, input)
	declared := jsondoc.List(jsondoc.Get(nativeSchemaToolRequest(t, directory, "tools/list", nil), "tools"))
	if len(declared) != 2 || jsondoc.Get(declared[1], "name") != nativeSemanticTool {
		t.Fatalf("missing public semantic tool: %v", declared)
	}
	schema := jsondoc.Get(declared[1], "inputSchema")
	commands := jsondoc.Get(jsondoc.Get(schema, "properties"), "commands")
	call := jsondoc.Get(jsondoc.Get(commands, "items"), "properties")
	if jsondoc.Get(commands, "type") != "array" || jsondoc.Get(jsondoc.Get(call, "case"), "type") != "integer" || jsondoc.Get(jsondoc.Get(call, "sharedStep"), "type") != "integer" || jsondoc.Get(jsondoc.Get(call, "operations"), "type") != "array" {
		t.Fatalf("each call must name its approved case or shared step and its operations: %v", commands)
	}

	for _, malformed := range []string{
		`{"commands":[[{"kind":"ARGV","argv":["node"]}]]}`,
		`{"commands":["node test.mjs"]}`,
	} {
		reply := semanticAdmissionCall(t, directory, malformed)
		feedback := jsondoc.Text(jsondoc.Get(jsondoc.List(jsondoc.Get(reply, "content"))[0], "text"))
		if jsondoc.Get(reply, "isError") != true || !strings.Contains(feedback, "commands 第 1 项：类型不对。") {
			t.Errorf("flat submission must reject with its position: %v", reply)
		}
	}
	for _, check := range []struct{ body, failure string }{
		{`{"commands":[]}`, "commands：不能为空。"},
		{`{"commands":[{"case":1,"operations":[]}]}`, "commands 第 1 项（原编号 1）.operations：不能为空。"},
		{`{"commands":[null]}`, "commands 第 1 项：类型不对。"},
		{`{"commands":[{"case":1,"operations":[{"reuse":1}]}]}`, "commands 第 1 项（原编号 1） 第 1 项（原编号 1）：reuse 1 没有对应的条目"},
		{`{"commands":[{"case":1,"operations":[{"argv":["node"],"kind":"ARGV"}]}],"interruptionReason":"source missing"}`, "commands：这里没有这个字段，请删除。"},
	} {
		reply := semanticAdmissionCall(t, directory, check.body)
		if jsondoc.Get(reply, "isError") != true || !strings.Contains(jsondoc.Text(jsondoc.Get(jsondoc.List(jsondoc.Get(reply, "content"))[0], "text")), check.failure) {
			t.Errorf("existing rejection changed for %s: %v", check.body, reply)
		}
	}
	if facts := semanticAdmissionFacts(t, directory); len(facts) != 0 {
		t.Fatalf("rejected bindings published as facts: %+v", facts)
	}

	const nested = `{"commands":[{"case":1,"operations":[{"argv":["node","test.mjs","  Aa b  "],"kind":"ARGV"},{"argv":["node","inspect.mjs"],"kind":"ARGV","stdin":"原文\n"}]},{"operations":[{"argv":["node","prepare.mjs"],"kind":"ARGV"}],"sharedStep":1}]}`
	for range 2 {
		if reply := semanticAdmissionCall(t, directory, nested); jsondoc.Get(reply, "isError") != false {
			t.Fatalf("valid binding or its identical replay rejected: %v", reply)
		}
	}
	result, facts := readQACheckpoint(t, directory, nested, ExecutionServices{})
	if len(facts) != 1 {
		t.Fatalf("expected one accepted binding with the original values: %+v", facts)
	}
	want := []workflow.QACaseOperations{
		{CaseID: "public-entry", Operations: []qa.Operation{
			{Kind: qa.OperationArgv, Argv: []string{"node", "test.mjs", "  Aa b  "}},
			{Kind: qa.OperationArgv, Argv: []string{"node", "inspect.mjs"}, Stdin: "原文\n"},
		}},
		{CaseID: "alternate-entry", Source: "shared:prepare-fixture", Operations: []qa.Operation{
			{Kind: qa.OperationArgv, Argv: []string{"node", "prepare.mjs"}},
		}},
	}
	if result.Binding != input.Validation.Binding || !reflect.DeepEqual(result.QACommands, want) {
		t.Fatalf("binding lost issued identities, operation order or values: %+v", result)
	}

	input.Validation = &workflow.ValidationInput{PendingCases: []string{"public-entry"}}
	judgments := nativeSchemaToolFixture(t, "", input.Provider, input)
	reply := semanticAdmissionCall(t, judgments, `{"records":{}}`)
	if jsondoc.Get(reply, "isError") != true || !strings.Contains(jsondoc.Text(jsondoc.Get(jsondoc.List(jsondoc.Get(reply, "content"))[0], "text")), "records：类型不对。") {
		t.Fatalf("judgment decode error changed: %v", reply)
	}
}
