package app

import (
	"encoding/json"
	"os"
	"path/filepath"
	"reflect"
	"testing"

	"formal-gates/internal/engine/qa"
	commandfixture "formal-gates/internal/engine/testkit/command"
	"formal-gates/internal/engine/worker"
	"formal-gates/internal/engine/workflow"
)

func TestRevisedQAOperationsUseOriginalNativeReceiptPipeline(t *testing.T) {
	requireEndToEnd(t)
	t.Parallel()
	root := t.TempDir()
	base := snapshotRepoCommits(t, root)[0]
	d := nativeMasterAt(t, root, base, nil)
	plan := commandPlan()
	plan.Batches[0].Checks[0].Command = commandfixture.Shell("printf checked", "[Console]::Write('checked')")
	d.reviewPass(plan)

	d.confirmRoute(routeDecisionForGates([]string{"blackbox"}))
	development, di := d.action("engine.development.batch.v6")
	design, qi := d.action("engine.qa.design.v6")
	manifest := simpleManifest(qi)
	original := []qa.Operation{
		{Kind: qa.OperationArgv, Argv: []string{qaArgumentExecutable(t, "<%s>", "qa-executions", "a"), "", "two words"}, Stdin: " original input\n"},
		{Kind: qa.OperationShell, Command: commandfixture.Shell("printf '%s' 'shell original'; cat; printf b >> qa-executions", "[Console]::Write('shell original'); [Console]::Write([Console]::In.ReadToEnd()); [IO.File]::AppendAllText('qa-executions','b')"), Stdin: " shell input\n"},
	}
	manifest.Cases[0].Operations = original
	manifest.Cases[0].Oracle = "The approved operations and final new observation produce their declared streams"
	manifest.Cases[1].Operations = []qa.Operation{{Kind: qa.OperationShell, Command: commandfixture.Shell("printf rejected; exit 7", "[Console]::Write('rejected'); exit 7")}}
	d.business(design, workflow.ValidationResult{Binding: qi.Binding, Status: "PASS", Manifest: &manifest})
	review, ri := d.action("engine.qa.review.rationale.v2")
	rejected := approvedReview(manifest)
	rejected.CaseDecisions[0].Status = qa.StatusFail
	rejected.PointDecisions[0].Status = qa.StatusFail
	rejected.SourceDecisions[0].Status = qa.StatusFail
	rejected.SetStatus = qa.StatusFail
	d.business(review, workflow.ValidationResult{Binding: ri.Binding, Status: "FAIL", Review: &rejected})
	design, qi = d.action("engine.qa.design.v6")
	workerInput := workflow.WorkerInput{InputCodec: workflow.WorkerInputCodec, OutputCodec: worker.OutputCodec, Handler: qi.Handler, Provider: d.host(), Pending: d.run.PendingActions[design], Validation: &qi}
	newCommand := commandfixture.Shell("printf new-observation; printf c >> qa-executions", "[Console]::Write('new-observation'); [IO.File]::AppendAllText('qa-executions','c')")
	raw, err := json.Marshal(map[string]any{"cases": []any{map[string]any{"case": 1, "operations": []any{map[string]any{"reuse": 1, "stdin": " changed input\n"}, map[string]any{"reuse": 2}, qa.Operation{Kind: qa.OperationShell, Command: newCommand}}}}, "coverage": []any{nil}, "answers": acceptFindings(qi)})
	if err != nil {
		t.Fatal(err)
	}
	event, err := worker.DecodeResultWithFacts(workerInput, d.eventID(), raw, "original-revision-output", []string{}, nil)
	if err != nil {
		t.Fatal(err)
	}
	want := append(append([]qa.Operation{}, original...), qa.Operation{Kind: qa.OperationShell, Command: newCommand})
	want[0].Stdin = " changed input\n"
	if !reflect.DeepEqual(event.Result.Validation.Manifest.Cases[0].Operations, want) || !reflect.DeepEqual(qi.Manifest.Cases[0].Operations, original) {
		t.Fatal("revision changed unmodified invocation bytes or its original manifest")
	}
	d.receipt(design)
	if accepted := d.submit(event); accepted.Status != "ACCEPTED" {
		t.Fatalf("revised operations failed original worker admission: %+v", accepted)
	}
	before := driverState(t, d)
	d.submit(event)
	if after := driverState(t, d); !reflect.DeepEqual(before, after) {
		t.Fatal("replaying accepted design changed state")
	}
	d.reopen()
	review, ri = d.action("engine.qa.review.rationale.v2")
	approved := approvedReview(ri.Manifest)
	d.business(review, workflow.ValidationResult{Binding: ri.Binding, Status: "PASS", Review: &approved})
	if err := os.WriteFile(filepath.Join(di.Workspace.Path, "app.go"), []byte("package main // candidate input\n"), 0600); err != nil {
		t.Fatal(err)
	}
	d.business(development, workflow.ValidationResult{Binding: di.Binding, Status: "PASS", Development: batchEvidence(di)})
	_, comparison := awaitQAInput(t, d, func(in workflow.ValidationInput) bool { return len(in.ExecutionFacts) == 2 })
	var operations []workflow.ExecutionOperationFact
	for _, fact := range comparison.ExecutionFacts {
		if fact.CaseID == "normal" {
			operations = fact.Operations
		}
	}
	if len(operations) != len(want) {
		t.Fatal("revised sequence did not reach every original native operation", operations)
	}
	state := driverState(t, d)
	for index, operation := range operations {
		if operation.Parameters.QA == nil || !reflect.DeepEqual(operation.Parameters.QA.Operation, want[index]) || operation.Parameters.QA.Ordinal != index {
			t.Fatal("execution changed revised order or approved invocation values", operation)
		}
		receipt := state.HostActionReceipts[operation.ActionID]
		if receipt.Status != workflow.HostActionStatusExecuted || receipt.AdapterOperation != "op.check" || receipt.PayloadDigest != operation.Evidence.ParametersDigest {
			t.Fatal("revised operation bypassed original native receipt admission", receipt)
		}
		var request struct {
			Argv  []string
			Stdin string
		}
		if err := readCheckDocument(filepath.Join(operation.Evidence.Directory, "request.json"), &request); err != nil {
			t.Fatal(err)
		}
		if request.Stdin != want[index].Stdin || want[index].Kind == qa.OperationArgv && !reflect.DeepEqual(request.Argv, want[index].Argv) || want[index].Kind == qa.OperationShell && !reflect.DeepEqual(request.Argv, commandfixture.Invocation(want[index].Command)) {
			t.Fatal("persistent native request changed original invocation bytes", request)
		}
		if operation.Evidence.ExitCode != 0 || operation.Evidence.StdoutText != []string{"<><two words> changed input\n", "shell original shell input\n", "new-observation"}[index] {
			t.Fatal("native streams do not reflect each distinct revised operation", operation.Evidence)
		}
	}
	data, err := os.ReadFile(filepath.Join(comparison.Workspace.Path, "qa-executions"))
	if err != nil || string(data) != "abc" {
		t.Fatal("revised sequence did not execute exactly once in its requested order", string(data), err)
	}
	d.reopen()
	_, recovered := awaitQAInput(t, d, func(in workflow.ValidationInput) bool { return len(in.ExecutionFacts) == 2 })
	if !reflect.DeepEqual(comparison.ExecutionFacts, recovered.ExecutionFacts) {
		t.Fatal("recovery changed original native receipts")
	}
	data, err = os.ReadFile(filepath.Join(recovered.Workspace.Path, "qa-executions"))
	if err != nil || string(data) != "abc" {
		t.Fatal("recovery reexecuted approved operations", string(data), err)
	}
}
