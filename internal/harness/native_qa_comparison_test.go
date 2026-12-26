package harness

import (
	"encoding/json"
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

func qaComparisonInput(mode qa.ReviewKind) workflow.WorkerInput {
	accept := qa.Operation{Kind: qa.OperationShell, Command: "sample publish"}
	reject := qa.Operation{Kind: qa.OperationArgv, Argv: []string{"sample", "publish", "--invalid"}, Stdin: "original request\n"}
	cases := []qa.AcceptanceCase{
		{CaseID: "accept", Scenario: "SUCCESS", Preconditions: "sample was built", Steps: "publish the valid request", Oracle: "exit 0 with published output", Operations: []qa.Operation{accept}},
		{CaseID: "reject", Scenario: "FAILURE", Preconditions: "sample was built", Steps: "publish the invalid request", Oracle: "exit 2 with validation error", Operations: []qa.Operation{reject}},
	}
	edges := []qa.CoverageEdge{
		{ReviewKind: mode, SourceID: "source", PointID: "p-reject", CaseID: "reject"},
		{ReviewKind: mode, SourceID: "source", PointID: "p-accept", CaseID: "accept"},
	}
	native := func(id string, operation qa.Operation, exit int, stdout, stderr string) workflow.ExecutionFact {
		return workflow.ExecutionFact{CaseID: id, Operations: []workflow.ExecutionOperationFact{{
			ActionID: "native-" + id, Parameters: workflow.CheckParameters{QA: &workflow.QACheckParameters{CaseID: id, Ordinal: 1, Source: "case:" + id, Operation: operation}},
			Evidence: workflow.CheckEvidence{ExitCode: exit, StdoutText: stdout, StderrText: stderr, Invocation: "invoke " + id, WorkingDirectory: "original-workspace", Tool: "native-tool", Environment: "original-environment"},
		}}}
	}
	manifest := qa.AcceptanceManifest{Binding: qa.ManifestBinding{ReviewKind: mode}, Cases: cases, Edges: edges}
	return workflow.WorkerInput{
		InputCodec: workflow.WorkerInputCodec, OutputCodec: worker.OutputCodec, Handler: definition.HandlerQAExecution,
		Validation: &workflow.ValidationInput{
			Manifest: manifest, Contract: &qa.CoverageContract{Manifests: []qa.AcceptanceManifest{manifest}},
			Execution:     &qa.ExecutionBinding{ExpectedCaseIDs: []string{"reject", "accept"}},
			Whitelist:     &qa.ApprovedWhitelist{Entries: edges},
			RequiredCases: []string{"reject", "accept"}, PendingCases: []string{"accept", "reject"},
			ExecutionFacts: []workflow.ExecutionFact{
				native("reject", reject, 2, "", "validation error\n"),
				native("accept", accept, 0, "queued\n", ""),
			},
		},
	}
}

func TestNativeQAComparisonContextAndResultUseApprovedCaseNumbers(t *testing.T) {
	for _, mode := range []qa.ReviewKind{qa.ReviewBlackbox, qa.ReviewWhitebox, qa.ReviewMerge} {
		t.Run(string(mode), func(t *testing.T) {
			input := qaComparisonInput(mode)
			originalInput := strings.Repeat("ECHO INPUT 中文 0123456789\r\n", 2600)
			input.Validation.Manifest.Cases[1].Operations[0].Stdin = originalInput
			input.Validation.ExecutionFacts[0].Operations[0].Parameters.QA.Operation.Stdin = originalInput
			input.Validation.ExecutionFacts[0].Operations[0].Evidence.StdoutText = originalInput
			directory := nativeSchemaToolFixture(t, "", "zcode", input)
			required, _ := readRequiredContext(t, directory)
			if strings.Contains(required, "# cases，") || !strings.Contains(required, "# facts，共 2 项") || !strings.Contains(required, "## facts 1\n") || !strings.Contains(required, "## facts 2\n") {
				t.Fatal("native comparisons lost their approved numbers or expose a second ordered case list", required)
			}
			readText := func(reference any, record int) string {
				t.Helper()
				ref := jsondoc.Object(reference)
				if jsondoc.Text(ref["section"]) == "" || intOf(ref["entry"]) == 0 || intOf(ref["record"]) != record {
					t.Fatalf("comparison did not identify its original stream receipt: %v", reference)
				}
				ref["action"] = "context"
				var body strings.Builder
				for {
					page := nativeContextRPC(t, directory, ref)
					body.WriteString(nativeContextText(page))
					next := jsondoc.Object(page["next"])
					if len(next) == 0 {
						return body.String()
					}
					ref["from"] = next["from"]
				}
			}
			for i, fact := range input.Validation.ExecutionFacts {
				position := 2 - i
				body := nativeContextEntry(t, directory, "facts", position)
				if strings.Contains(string(mustJSON(t, body)), "ECHO INPUT") {
					t.Fatal("comparison replay inlined an original stream")
				}
				approved := jsondoc.List(jsondoc.Get(body, "approvedCases"))
				ops := jsondoc.List(jsondoc.Get(body, "operations"))
				if len(approved) != 1 || intOf(jsondoc.Get(approved[0], "case")) != position || len(ops) != 1 {
					t.Errorf("case %d did not publish its approved text and native operation together: %v", position, body)
					continue
				}
				originalCase := input.Validation.Manifest.Cases[position-1]
				fields := map[string]string{"scenario": originalCase.Scenario, "oracle": originalCase.Oracle}
				if mode != qa.ReviewWhitebox {
					fields["steps"], fields["preconditions"] = originalCase.Steps, originalCase.Preconditions
				}
				for key, want := range fields {
					if jsondoc.Get(approved[0], key) != want {
						t.Errorf("case %d %s differs from original value", position, key)
					}
				}
				operation := fact.Operations[0]
				evidence := jsondoc.Get(ops[0], "evidence")
				readOperation := func(value any) any {
					recipe := jsondoc.Object(value)
					if ref := recipe["stdin"]; ref != nil {
						recipe["stdin"] = readText(ref, 1)
					}
					return recipe
				}
				if !jsondoc.ValuesEqual(readOperation(jsondoc.List(jsondoc.Get(approved[0], "operations"))[0]), qaComparisonJSON(t, originalCase.Operations[0])) ||
					!jsondoc.ValuesEqual(readOperation(jsondoc.Get(ops[0], "operation")), qaComparisonJSON(t, operation.Parameters.QA.Operation)) ||
					intOf(jsondoc.Get(evidence, "exitCode")) != operation.Evidence.ExitCode ||
					readText(jsondoc.Get(evidence, "stdoutText"), 1) != operation.Evidence.StdoutText ||
					readText(jsondoc.Get(evidence, "stderrText"), 1) != operation.Evidence.StderrText {
					t.Errorf("case %d native operation or observed values differ from its receipt", position)
				}
			}

			const judged = `{"records":[{"case":2,"comparison":"Invalid request exited 2 with the expected validation error","result":"EXECUTED_PASS"},{"case":1,"comparison":"Valid request exited 0 but only queued the request","result":"EXECUTED_FAIL"}]}`
			for range 2 {
				if reply := semanticAdmissionCall(t, directory, judged); jsondoc.Get(reply, "isError") != false {
					t.Fatalf("the issued cases did not accept or replay its comparison: %v", reply)
				}
			}
			tools, err := newNativeWorkspaceTools(directory, ExecutionServices{})
			if err != nil {
				t.Fatal(err)
			}
			if len(tools.facts) != 1 || tools.facts[0].Kind != "semantics" || string(tools.facts[0].Content) != judged {
				t.Fatal("the comparison did not retain its one submission")
			}
			restored, err := submittedSemantics(directory, ExecutionServices{})
			if err != nil || string(restored) != judged {
				t.Fatalf("could not recover original submitted comparisons: %v", err)
			}
			event, err := worker.DecodeResultWithFacts(tools.material.Input, "comparison", restored, "native-source", nil, nil)
			if err != nil {
				t.Fatal(err)
			}
			want := map[string]qa.ExecutionRecord{}
			for i, fact := range input.Validation.ExecutionFacts {
				edge := input.Validation.Whitelist.Entries[i]
				procedure, observation, err := fact.Render()
				if err != nil {
					t.Fatal(err)
				}
				want[fact.CaseID] = qa.ExecutionRecord{
					CaseID: fact.CaseID, SourceID: edge.SourceID, PointID: edge.PointID, ReviewKind: mode, Procedure: procedure, Observation: observation,
					Result: []qa.ExecutionStatus{qa.ExecutedPass, qa.ExecutedFail}[i], Provenance: qa.ProvenanceExecuted,
					Comparison: []string{"Invalid request exited 2 with the expected validation error", "Valid request exited 0 but only queued the request"}[i],
				}
			}
			report := event.Result.Validation
			if report.Status != workflow.OutcomeFail || report.Checkpoint || len(report.Execution.Records) != len(want) {
				t.Fatalf("original two-case disposition changed: %+v", report)
			}
			for _, record := range report.Execution.Records {
				if !reflect.DeepEqual(record, want[record.CaseID]) {
					t.Errorf("report attached a comparison to the wrong source or native receipt: %+v", record)
				}
			}
		})
	}
}

func qaComparisonJSON(t *testing.T, operation qa.Operation) any {
	t.Helper()
	raw, err := json.Marshal(operation)
	if err != nil {
		t.Fatal(err)
	}
	value, err := jsondoc.Decode(raw)
	if err != nil {
		t.Fatal(err)
	}
	return value
}

func TestQAComparisonStreamKeepsManifestPositionAfterCheckpoint(t *testing.T) {
	input := qaComparisonInput(qa.ReviewBlackbox)
	directory := nativeSchemaToolFixture(t, "", "zcode", input)
	services := ExecutionServices{
		AdmitWorkspace: func(directory string, request map[string]any) (worker.WorkspaceAccess, error) {
			access, err := nativeToolAdmission(directory, request)
			if err == nil {
				original := access.Context
				access.Context = func() (worker.Material, *workflow.WorkerInput, error) {
					issued, _, err := original()
					return issued, &input, err
				}
			}
			return access, err
		},
	}
	call := func(arguments map[string]any) any {
		t.Helper()
		tools, err := newNativeWorkspaceTools(directory, services)
		if err != nil {
			t.Fatal(err)
		}
		arguments["action"] = "context"
		value, err := tools.invoke(nativeWorkspaceTool, mustJSON(t, arguments))
		if err != nil {
			t.Fatal(err)
		}
		return value
	}
	fact := func(number int) (any, map[string]any) {
		t.Helper()
		reply := call(map[string]any{"section": "facts", "entry": number})
		row, err := jsondoc.Decode([]byte(nativeContextBody(t, reply.(map[string]any), "facts", number)))
		if err != nil {
			t.Fatal(err)
		}
		op := jsondoc.List(jsondoc.Get(row, "operations"))[0]
		return jsondoc.Get(jsondoc.List(jsondoc.Get(row, "approvedCases"))[0], "case"), jsondoc.Object(jsondoc.Get(jsondoc.Get(op, "evidence"), "stdoutText"))
	}
	before, issued := fact(1)
	if intOf(before) != 1 || intOf(issued["entry"]) != 1 || intOf(issued["record"]) != 1 {
		t.Fatal("the comparison did not refer to its first manifest case", before, issued)
	}
	input.Validation.PendingCases = []string{"accept"}
	after, current := fact(1)
	if intOf(after) != 1 || !jsondoc.ValuesEqual(issued, current) {
		t.Fatal("completion of a separate case changed the remaining receipt reference", after, issued, current)
	}
	reply := call(issued)
	if got := strings.Join(jsondoc.Get(reply, "lines").([]string), ""); got != input.Validation.ExecutionFacts[1].Operations[0].Evidence.StdoutText {
		t.Fatal("original stream reference returned a different case's actual bytes", got)
	}
}

func TestQAComparisonRejectsIncompleteObjectsBeforePublishing(t *testing.T) {
	for _, transport := range []string{"mcp", "host"} {
		t.Run(transport, func(t *testing.T) {
			input := qaComparisonInput(qa.ReviewBlackbox)
			provider := "zcode"
			var services ExecutionServices
			if transport == "host" {
				provider = host.Codex
				services = semanticAdmissionHost(t, "original-turn")
			}
			newDuty := func() string {
				return nativeSchemaToolFixture(t, "", provider, input)
			}
			submit := func(directory, body string) string {
				t.Helper()
				if transport == "host" {
					if _, err := InvokeHostWorkerTool(directory, "submit", creationChild, json.RawMessage(body), services); err != nil {
						return err.Error()
					}
					return ""
				}
				reply := semanticAdmissionCall(t, directory, body)
				if jsondoc.Get(reply, "isError") == true {
					return jsondoc.Text(jsondoc.Get(jsondoc.List(jsondoc.Get(reply, "content"))[0], "text"))
				}
				return ""
			}
			directory := newDuty()
			for malformed, defect := range map[string]string{
				`{"interruptionReason":"Other judgment unfinished","records":[{"case":2,"comparison":"Expected rejection happened","result":"EXECUTED_PASS"},{"case":1,"comparison":"Judgment pending","result":null}]}`: "records 第 2 项（原编号 1）.result：缺少。",
				`{"records":[{"case":2,"comparison":"Expected rejection happened","result":"EXECUTED_PASS"},{"case":1,"comparison":"Judgment pending"}]}`:                                                                "records 第 2 项（原编号 1）.result：缺少。",
				`{"records":[{"case":2,"comparison":"Expected rejection happened","result":"EXECUTED_PASS"},{"case":1,"comparison":"Judgment pending","result":""}]}`:                                                    `records 第 2 项（原编号 1）.result：不能填 ""。`,
				`{"records":[{"case":2,"comparison":"Expected rejection happened","result":"EXECUTED_PASS"},{"case":1,"comparison":"  ","result":"EXECUTED_FAIL"}]}`:                                                     "records 第 2 项（原编号 1）.comparison：不能为空。",
			} {
				if err := submit(directory, malformed); !strings.Contains(err, defect) {
					t.Errorf("incomplete object should fail without publication: %q", err)
				}
			}
			if err := submit(directory, `{"interruptionReason":"Still comparing","records":[]}`); !strings.Contains(err, "records 没有任何对照结果") {
				t.Errorf("a note alone cannot replace comparison progress: %q", err)
			}
			if facts := semanticAdmissionFacts(t, directory); len(facts) != 0 {
				t.Errorf("invalid comparison locked the original invocation with %d immutable facts", len(facts))
			}
			checkpoint := func(directory, body string) *workflow.ValidationResult {
				t.Helper()
				for range 2 {
					if err := submit(directory, body); err != "" {
						t.Fatal("same invocation could not correct or replay its partial result", err)
					}
				}
				report, facts := readQACheckpoint(t, directory, body, services)
				if len(facts) != 1 {
					t.Fatal("repeated submission duplicated a comparison", facts)
				}
				return report
			}
			for _, progress := range []struct {
				directory, records string
				complete, pending  string
				result             qa.ExecutionStatus
				status             string
			}{
				{directory, `[{"case":2,"comparison":"Expected rejection happened","result":"EXECUTED_PASS"}]`, "reject", "accept", qa.ExecutedPass, ""},
				{newDuty(), `[{"case":1,"comparison":"Valid request was queued instead of published","result":"EXECUTED_FAIL"}]`, "accept", "reject", qa.ExecutedFail, workflow.OutcomeFail},
			} {
				noted := checkpoint(progress.directory, `{"interruptionReason":"Other judgment unfinished","records":`+progress.records+`}`)
				plain := checkpoint(newDuty(), `{"records":`+progress.records+`}`)
				if !reflect.DeepEqual(noted, plain) || noted.Status != progress.status {
					t.Fatal("comparison progress changed with an optional note or lost its verdict", noted, plain)
				}
				report := noted.Execution
				if len(report.Records) != 1 || report.Records[0].CaseID != progress.complete || report.Records[0].Result != progress.result ||
					len(report.NotExecuted) != 1 || report.NotExecuted[0].CaseID != progress.pending {
					t.Fatalf("partial report misbound the finished and unfinished native cases: %+v", report)
				}
			}
		})
	}
}
