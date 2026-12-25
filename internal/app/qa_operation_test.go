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
	developmentplan "formal-gates/internal/engine/plan"
	"formal-gates/internal/engine/qa"
	commandfixture "formal-gates/internal/engine/testkit/command"
	"formal-gates/internal/engine/vcs"
	"formal-gates/internal/engine/worker"
	"formal-gates/internal/engine/workflow"
)

func qaArgumentExecutable(t *testing.T, format, marker, value string) string {
	t.Helper()
	return buildPreparationExecutable(t, t.TempDir(), fmt.Sprintf(`package main
import ("fmt"; "io"; "os")
func main() {
	for _, argument := range os.Args[1:] { fmt.Printf(%q, argument) }
	if _, err := io.Copy(os.Stdout, os.Stdin); err != nil { panic(err) }
	f, err := os.OpenFile(%q, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0600)
	if err != nil { panic(err) }
	if _, err := f.WriteString(%q); err != nil { panic(err) }
	if err := f.Close(); err != nil { panic(err) }
}`, format, marker, value))
}

func TestQAApprovedOperationsObserveOriginalFacts(t *testing.T) {
	requireEndToEnd(t)
	t.Parallel()
	root := t.TempDir()
	snapshotRepoCommits(t, root)
	files := map[string]string{
		"go.mod":          "module fixture\n\ngo 1.23\n",
		"app_test.go":     "package main\nimport \"testing\"\nfunc TestPass(t *testing.T) { t.Log(\"actual output\") }\nfunc TestFail(t *testing.T) { t.Fatal(\"actual failure\") }\nfunc TestSkip(t *testing.T) { t.Skip(\"unavailable\") }\n",
		"ignored_test.go": "//go:build unavailable\n\npackage main\nimport \"testing\"\nfunc TestIgnored(t *testing.T) {}\n",
	}
	for name, body := range files {
		if err := os.WriteFile(filepath.Join(root, name), []byte(body), 0600); err != nil {
			t.Fatal(err)
		}
	}
	run := func(argv ...string) string {
		t.Helper()
		out, err := (vcs.ExecRunner{}).RunRaw(root, "git", nil, argv...)
		if err != nil {
			t.Fatalf("git %v: %v %s", argv, err, out)
		}
		return strings.TrimSpace(string(out))
	}
	run("add", ".")
	run("commit", "-qm", "Executable tests")
	base := run("rev-parse", "HEAD")
	d := nativeMasterAt(t, root, base, nil)
	plan := commandPlan()
	plan.Batches[0].Checks = []developmentplan.DevelopmentCheck{{ID: "probe-build", Purpose: developmentplan.CheckFullBuild, Command: "go build ./..."}, {ID: "probe-tests", Purpose: developmentplan.CheckFullTests, Command: "go test -timeout=0 -run ^TestPass$ ./..."}}
	d.reviewPass(plan)

	d.confirmRoute(routeDecisionForGates([]string{"blackbox", "whitebox"}))
	d.drive()
	development, di := d.action("engine.development.batch.v6")
	argumentTool := qaArgumentExecutable(t, "<%s>", "executions", "x")
	cases := []struct {
		name                string
		operation           qa.Operation
		ref, output, status string
		exit                int
	}{
		{name: "argv", operation: qa.Operation{Kind: qa.OperationArgv, Argv: []string{argumentTool, "", "two words", "\"quoted\""}, Stdin: "stdin\n"}, output: "<><two words><\"quoted\">stdin\n"},
		{name: "shell", operation: qa.Operation{Kind: qa.OperationShell, Command: commandfixture.Shell("printf '%s' 'line with quotes'\nprintf '\\n'; cat", "[Console]::Write('line with quotes'+[char]10); [Console]::Write([Console]::In.ReadToEnd())"), Stdin: "exact input\n"}, output: "line with quotes\nexact input\n"},
		{name: "negative", operation: qa.Operation{Kind: qa.OperationShell, Command: commandfixture.Shell("printf rejection; exit 7", "[Console]::Write('rejection'); exit 7")}, output: "rejection", exit: 7},
		{name: "GoPass", ref: "app_test.go::TestPass", status: "pass"},
		{name: "GoFail", ref: "app_test.go::TestFail", status: "fail", exit: 1},
		{name: "GoSkip", ref: "app_test.go::TestSkip", status: "not-executed"},
		{name: "GoNoMatch", ref: "ignored_test.go::TestIgnored", status: "not-executed"},
	}
	for _, mode := range []qa.ReviewKind{qa.ReviewBlackbox, qa.ReviewWhitebox} {
		if mode == qa.ReviewWhitebox {
			if err := os.WriteFile(filepath.Join(di.Workspace.Path, "app.go"), []byte("package main\nfunc main() {}\n"), 0600); err != nil {
				t.Fatal(err)
			}
			d.business(development, workflow.ValidationResult{Binding: di.Binding, Status: "PASS", Development: batchEvidence(di)})
			d.materialize()
			d.materialize()
		}

		if mode == qa.ReviewWhitebox {
			awaitMatchingInput(d, definition.HandlerQADesign, func(input workflow.ValidationInput) bool { return input.Manifest.Binding.ReviewKind == mode })
		}
		design, qi := qaModeAction(d, "engine.qa.design.v6", mode)
		manifest := qi.Manifest
		manifest.Cases = nil
		manifest.Edges = nil
		for _, item := range cases {
			if (item.ref != "") != (mode == qa.ReviewWhitebox) {
				continue
			}
			scenario := "SUCCESS"
			if item.exit != 0 {
				scenario = "FAILURE"
			}
			c := qa.AcceptanceCase{CaseID: item.name, Scenario: scenario, Oracle: "observe the approved operation exact exit, streams and execution status"}
			if item.ref != "" {
				c.TestRef = item.ref
				c.Files = []string{strings.Split(item.ref, "::")[0]}
			} else {
				c.PublicEntry = "approved operation"
				c.Preconditions = "accepted source"
				c.Steps = "execute the reviewed operation"
				c.Operations = []qa.Operation{item.operation}
			}
			manifest.Cases = append(manifest.Cases, c)
			for _, link := range qi.SourcePoints {
				manifest.Edges = append(manifest.Edges, qa.CoverageEdge{ReviewKind: mode, SourceID: link.SourceID, PointID: link.PointID, CaseID: item.name})
			}
		}
		d.business(design, workflow.ValidationResult{Binding: qi.Binding, Status: "PASS", Manifest: &manifest})
		d.drive()
		reviewAction, ri := qaModeAction(d, "engine.qa.review.rationale.v2", mode)
		approved := approvedReview(manifest)
		d.business(reviewAction, workflow.ValidationResult{Binding: ri.Binding, Status: "PASS", Review: &approved})
		d.drive()
	}
	f := d.f
	var workspace workflow.NativeResource
	var argvWorkspace string
	for _, item := range cases {
		t.Run(item.name, func(t *testing.T) {
			var intent workflow.HostActionIntent
			var s *workflow.State
			await(d, "the signed operation of "+item.name, func() bool {
				s = driverState(t, d)
				for _, candidate := range s.PendingHostActions {
					if candidate.Adapter == nil || candidate.Adapter.Operation != "op.check" {
						continue
					}
					var p workflow.CheckParameters
					if err := decodeNativeParams(candidate, &p); err != nil {
						t.Fatal(err)
					}
					if p.QA != nil && p.QA.CaseID == item.name {
						intent = candidate
						workspace = s.NativeResources[p.WorkspaceID]
						return true
					}
				}
				for _, effect := range s.ReconciledEffects {
					if effect.Intent == nil || effect.Intent.Adapter == nil || effect.Intent.Adapter.Operation != "op.check" {
						continue
					}
					var p workflow.CheckParameters
					if err := decodeNativeParams(*effect.Intent, &p); err != nil {
						t.Fatal(err)
					}
					if p.QA != nil && p.QA.CaseID == item.name {
						intent = *effect.Intent
						workspace = s.NativeResources[p.WorkspaceID]
						return true
					}
				}
				return false
			})
			if item.name == "argv" {
				argvWorkspace = workspace.Path
			}
			first := observeDevelopmentCheck(t, f, s, intent, true)
			assertCheckLauncher(t, f, first)
			if first.ExitCode != item.exit || first.Error != "" || first.GoResult != item.status || first.Tool == "" || first.Environment == "" {
				t.Fatalf("native execution facts: %+v", first)
			}
			if item.output != "" && first.StdoutText != item.output {
				t.Fatalf("raw stdout %q, expected %q", first.StdoutText, item.output)
			}
			var request struct {
				Argv  []string
				Cwd   string
				Stdin string
			}
			if err := readCheckDocument(filepath.Join(first.Directory, "request.json"), &request); err != nil {
				t.Fatal(err)
			}
			if item.operation.Kind == qa.OperationArgv && !reflect.DeepEqual(request.Argv, item.operation.Argv) {
				t.Fatalf("argv values changed: %q", request.Argv)
			}
			if item.operation.Kind == qa.OperationShell && !reflect.DeepEqual(request.Argv, commandfixture.Invocation(item.operation.Command)) {
				t.Fatalf("shell bytes changed: %q", request.Argv)
			}
			if request.Stdin != item.operation.Stdin || request.Cwd != workspace.Path {
				t.Fatalf("issued stdin/cwd changed: %+v", request)
			}
			if item.ref != "" && (!strings.Contains(first.StdoutText, `"Action":"run"`) && item.status != "not-executed" || first.GoTestName != strings.Split(item.ref, "::")[1]) {
				t.Fatalf("Go exact event/name missing: %+v", first)
			}
			second := observeDevelopmentCheck(t, f, s, intent, true)
			if !reflect.DeepEqual(first, second) {
				t.Fatalf("original receipt changed across recovery: first %+v second %+v", first, second)
			}
		})
	}
	body, err := os.ReadFile(filepath.Join(argvWorkspace, "executions"))
	if err != nil || string(body) != "x" {
		t.Fatalf("lost response re-executed argv operation: %q %v", body, err)
	}
}

func TestQAOperationPublicWorkflowUsesNativeReceipts(t *testing.T) {
	requireEndToEnd(t)
	t.Parallel()
	root := t.TempDir()
	base := snapshotRepoCommits(t, root)[0]
	plan := commandPlan()
	plan.Batches[0].Checks[0].Command = commandfixture.Shell("printf checked", "[Console]::Write('checked')")
	d := nativeMasterAt(t, root, base, nil)
	d.reviewPass(plan)

	d.confirmRoute(routeDecisionForGates([]string{"blackbox"}))
	d.drive()
	dev, di := d.action("engine.development.batch.v6")
	design, qi := d.action("engine.qa.design.v6")
	manifest := simpleManifest(qi)
	manifest.Cases[0].Operations = []qa.Operation{{Kind: qa.OperationArgv, Argv: []string{qaArgumentExecutable(t, "%s", "qa-executions", "x"), "quoted words"}, Stdin: " actual-input"}}
	manifest.Cases[0].Oracle = "stdout is quoted words actual-input"
	manifest.Cases[1].Operations = []qa.Operation{{Kind: qa.OperationShell, Command: commandfixture.Shell("printf rejected; exit 7", "[Console]::Write('rejected'); exit 7")}}
	manifest.Cases[1].Oracle = "stdout is rejected and actual exit is 7"
	d.business(design, workflow.ValidationResult{Binding: qi.Binding, Status: "PASS", Manifest: &manifest})
	d.drive()
	reviewAction, ri := d.action("engine.qa.review.rationale.v2")
	approved := approvedReview(manifest)
	d.business(reviewAction, workflow.ValidationResult{Binding: ri.Binding, Status: "PASS", Review: &approved})
	d.drive()
	if err := os.WriteFile(filepath.Join(di.Workspace.Path, "app.go"), []byte("package main // delivered input contract\n"), 0600); err != nil {
		t.Fatal(err)
	}
	d.business(dev, workflow.ValidationResult{Binding: di.Binding, Status: "PASS", Development: batchEvidence(di)})
	action, issued := awaitInput(d, definition.HandlerQAExecution)
	if len(issued.ExecutionFacts) != 2 {
		t.Fatalf("comparison lacks native case facts: %+v", issued.ExecutionFacts)
	}
	originalExits := map[string][]byte{}
	for _, fact := range issued.ExecutionFacts {
		if len(fact.Operations) != 1 {
			t.Fatalf("case did not execute exactly once: %+v", fact)
		}
		op := fact.Operations[0]
		state := driverState(t, d)
		receipt, present := state.HostActionReceipts[op.ActionID]
		if !present || receipt.Status != workflow.HostActionStatusExecuted || receipt.AdapterOperation != "op.check" || receipt.PayloadDigest != op.Evidence.ParametersDigest {
			t.Fatalf("ready did not originate from admitted native receipt: %+v", receipt)
		}
		if fact.CaseID == "invalid" && (op.Evidence.ExitCode != 7 || op.Evidence.StdoutText != "rejected") {
			t.Fatalf("negative oracle lost actual facts: %+v", op.Evidence)
		}
		if fact.CaseID == "normal" && op.Evidence.StdoutText != "quoted words actual-input" {
			t.Fatalf("approved argv/stdin changed: %+v", op.Evidence)
		}
		path := filepath.Join(op.Evidence.Directory, "exit.json")
		body, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		originalExits[path] = body
	}
	d.receipt(action)
	pending := d.run.PendingActions[action]
	workerInput := workflow.WorkerInput{InputCodec: workflow.WorkerInputCodec, OutputCodec: worker.OutputCodec, Handler: "engine.qa.execution.v4", Provider: d.host(), Pending: pending, Validation: &issued}
	compare := worker.ExecutionJudgments{Execution: worker.Execution{Records: numberedObservations(issued, map[string]worker.Observation{"invalid": {Result: qa.ExecutedPass, Comparison: "Actual stdout rejected and exit 7 match the declared negative oracle"}})}}
	raw, err := json.Marshal(compare)
	if err != nil {
		t.Fatal(err)
	}
	event, err := worker.DecodeResultWithFacts(workerInput, d.eventID(), raw, "verified-semantic-output", nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	if accepted := d.submit(event); accepted.Status != "ACCEPTED" {
		t.Fatalf("semantic checkpoint rejected: %+v", accepted)
	}
	d.reopen()
	d.drive()
	resumedAction, resumed := d.action("engine.qa.execution.v4")
	if resumedAction != action || len(resumed.Completed) != 1 || resumed.Completed[0].CaseID != "invalid" || !reflect.DeepEqual(resumed.PendingCases, []string{"normal"}) {
		t.Fatalf("native checkpoint partition changed: %+v", resumed)
	}
	if !reflect.DeepEqual(resumed.ExecutionFacts, issued.ExecutionFacts) {
		t.Fatalf("checkpoint recovery changed original native facts: %+v", resumed.ExecutionFacts)
	}
	executions, err := os.ReadFile(filepath.Join(issued.Workspace.Path, "qa-executions"))
	if err != nil || string(executions) != "x" {
		t.Fatalf("normal case ran other than once across checkpoint recovery: %q %v", executions, err)
	}
	compare.Records = numberedObservations(resumed, map[string]worker.Observation{"normal": {Result: qa.ExecutedPass, Comparison: "Actual stdout quoted words actual-input matches the declared oracle"}})
	workerInput.Pending, workerInput.Validation = d.run.PendingActions[action], &resumed
	raw, err = json.Marshal(compare)
	if err != nil {
		t.Fatal(err)
	}
	event, err = worker.DecodeResultWithFacts(workerInput, d.eventID(), raw, "verified-final-semantic-output", nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	if accepted := d.submit(event); accepted.Status != "ACCEPTED" {
		t.Fatalf("final semantic comparison rejected: %+v", accepted)
	}
	state := driverState(t, d)
	target := state.Validation.Waves[0].Targets[issued.Binding.Task.String()]
	if target.Status != "PASS" || len(target.Execution.Records) != 2 {
		t.Fatalf("native facts/comparison failed to close QA: %+v", target)
	}
	d.reopen()
	d.drive()
	if d.run.Status != "COMPLETE" {
		t.Fatalf("QA run did not reach terminal cleanup: %s", d.run.Status)
	}
	if _, err := os.Stat(issued.Workspace.Path); !os.IsNotExist(err) {
		t.Fatalf("terminal cleanup left QA candidate %s: %v", issued.Workspace.Path, err)
	}
	for path, original := range originalExits {
		actual, err := os.ReadFile(path)
		if err != nil || !reflect.DeepEqual(actual, original) {
			t.Fatalf("terminal cleanup changed original native evidence: %s %v", path, err)
		}
	}
}

// A Go test that produces no result returns to its designer, and a Go test that
// failed can only be reported as failed.
func TestQAGoResultsDecideWhatIsReturnedAndWhatIsCompared(t *testing.T) {
	requireEndToEnd(t)
	t.Parallel()
	root := t.TempDir()
	snapshotRepoCommits(t, root)
	files := map[string]string{
		"go.mod":          "module fixture\n\ngo 1.23\n",
		"app_test.go":     "package main\nimport \"testing\"\nfunc TestFailure(t *testing.T) {}\n",
		"ignored_test.go": "//go:build unavailable\n\npackage main\nimport \"testing\"\nfunc TestIgnored(t *testing.T) {}\n",
	}
	for name, body := range files {
		if err := os.WriteFile(filepath.Join(root, name), []byte(body), 0600); err != nil {
			t.Fatal(err)
		}
	}
	run := func(args ...string) string {
		t.Helper()
		out, err := (vcs.ExecRunner{}).RunRaw(root, "git", nil, args...)
		if err != nil {
			t.Fatalf("git %v: %v %s", args, err, out)
		}
		return strings.TrimSpace(string(out))
	}
	run("add", ".")
	run("commit", "-qm", "Frozen tests")
	base := run("rev-parse", "HEAD")
	plan := commandPlan()
	plan.Batches[0].Checks[0].Command = commandfixture.Shell("printf checked", "[Console]::Write('checked')")
	d := nativeMasterAt(t, root, base, nil)
	d.reviewPass(plan)

	d.confirmRoute(routeDecisionForGates([]string{"whitebox"}))
	d.drive()
	dev, input := d.action("engine.development.batch.v6")
	if err := os.WriteFile(filepath.Join(input.Workspace.Path, "app.go"), []byte("package main // delivered source\n"), 0600); err != nil {
		t.Fatal(err)
	}
	d.business(dev, workflow.ValidationResult{Binding: input.Binding, Status: "PASS", Development: batchEvidence(input)})
	design, authored := awaitInput(d, definition.HandlerQADesign)
	if err := os.WriteFile(filepath.Join(authored.Workspace.Path, "app_test.go"), []byte("package main\nimport \"testing\"\nfunc TestFailure(t *testing.T){t.Fatal(\"observed failure\")}\n"), 0600); err != nil {
		t.Fatal(err)
	}
	manifest := authored.Manifest
	manifest.Cases = []qa.AcceptanceCase{{CaseID: "failure", Scenario: "FAILURE", TestRef: "app_test.go::TestFailure", Oracle: "test passes"}, {CaseID: "unmatched", Scenario: "BOUNDARY", TestRef: "ignored_test.go::TestIgnored", Oracle: "test executes and passes"}}
	for _, item := range manifest.Cases {
		manifest.Edges = append(manifest.Edges, qa.CoverageEdge{SourceID: "REQ-001", PointID: "AC-001", CaseID: item.CaseID})
	}
	d.business(design, workflow.ValidationResult{Binding: authored.Binding, Status: "PASS", Manifest: &manifest, Development: &workflow.DevelopmentEvidence{Paths: []string{"app_test.go"}, Summary: "author the failing acceptance assertion"}})
	review, reviewed := awaitInput(d, definition.HandlerQAReview)
	approved := approvedReview(manifest)
	d.business(review, workflow.ValidationResult{Binding: reviewed.Binding, Status: "PASS", Review: &approved})
	redesign, returned := awaitInput(d, definition.HandlerQADesign)
	findings := returned.RevisionInstruction.Review().Findings()
	if len(findings) != 1 || findings[0].ID != "unmatched" || !strings.Contains(issuedContext(d, redesign), "没有得到 ignored_test.go::TestIgnored 的通过或失败结果") {
		t.Fatal("not exactly the test without a result returned to its designer", findings)
	}
	unmatched := false
	for _, receipt := range driverState(t, d).HostActionReceipts {
		var evidence workflow.CheckEvidence
		if receipt.AdapterOperation == "op.check" && decodeReceiptEvidence(receipt, &evidence) == nil && evidence.GoTestName == "TestIgnored" {
			unmatched = evidence.GoResult == "not-executed" && evidence.ExitCode == 0
		}
	}
	if !unmatched {
		t.Fatal("no-match actual operation receipt was lost")
	}
	if err := os.WriteFile(filepath.Join(returned.Workspace.Path, "ignored_test.go"), []byte("package main\nimport \"testing\"\nfunc TestIgnored(t *testing.T) {}\n"), 0600); err != nil {
		t.Fatal(err)
	}
	d.business(redesign, workflow.ValidationResult{Binding: returned.Binding, Status: "PASS", Manifest: &manifest, Development: &workflow.DevelopmentEvidence{Paths: []string{"ignored_test.go"}, Summary: "the test is built on every platform"}})
	review, reviewed = awaitInput(d, definition.HandlerQAReview)
	d.business(review, workflow.ValidationResult{Binding: reviewed.Binding, Status: "PASS", Review: &approved})
	action, issued := awaitQAInput(t, d, bothCases)
	failure := slices.IndexFunc(issued.ExecutionFacts, func(fact workflow.ExecutionFact) bool { return fact.CaseID == "failure" })
	if evidence := issued.ExecutionFacts[failure].Operations[0].Evidence; evidence.GoResult != "fail" || evidence.ExitCode != 1 {
		t.Fatal("the failed test lost its native result", evidence)
	}
	d.receipt(action)
	workerInput := workflow.WorkerInput{InputCodec: workflow.WorkerInputCodec, OutputCodec: worker.OutputCodec, Handler: "engine.qa.execution.v4", Provider: d.host(), Pending: d.run.PendingActions[action], Validation: &issued}
	passed := worker.Observation{Result: qa.ExecutedPass, Comparison: "The exact test ran and passed"}
	falsePass := worker.ExecutionJudgments{Execution: worker.Execution{Records: numberedObservations(issued, map[string]worker.Observation{"failure": {Result: qa.ExecutedPass, Comparison: "claimed the exact test passed"}, "unmatched": passed})}}
	raw, _ := json.Marshal(falsePass)
	if _, err := worker.DecodeResultWithFacts(workerInput, d.eventID(), raw, "verified-invalid-comparison", nil, nil); err == nil || !strings.Contains(err.Error(), "Go test did not actually pass: failure") {
		t.Fatalf("failed Go test supplied a passing comparison: %v", err)
	}
	compare := worker.ExecutionJudgments{Execution: worker.Execution{Records: numberedObservations(issued, map[string]worker.Observation{"failure": {Result: qa.ExecutedFail, Comparison: "The exact test ran and failed its assertion, contrary to the passing oracle"}, "unmatched": passed})}}
	raw, _ = json.Marshal(compare)
	event, err := worker.DecodeResultWithFacts(workerInput, d.eventID(), raw, "verified-go-comparison", nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	if accepted := d.submit(event); accepted.Status != "ACCEPTED" {
		t.Fatalf("actual Go failure checkpoint rejected: %+v", accepted)
	}
	state := driverState(t, d)
	records := state.Validation.Waves[len(state.Validation.Waves)-1].Targets[issued.Binding.Task.String()].Execution.Records
	if len(records) != 2 || records[failure].CaseID != "failure" || records[failure].Result != qa.ExecutedFail {
		t.Fatal("the compared cases were not recorded as they ran", records)
	}
	d.reopen()
	d.drive()
	restored := driverState(t, d)
	var before, after workflow.CheckEvidence
	before = issued.ExecutionFacts[failure].Operations[0].Evidence
	if err := decodeReceiptEvidence(restored.HostActionReceipts[issued.ExecutionFacts[failure].Operations[0].ActionID], &after); err != nil || !reflect.DeepEqual(before, after) {
		t.Fatalf("reopen repeated or changed the actual Go execution: %+v %v", after, err)
	}
}

// numberedCall is one submitted call under the approved number of its case or shared step.
type numberedCall struct {
	Case       int            `json:"case,omitempty"`
	SharedStep int            `json:"sharedStep,omitempty"`
	Operations []qa.Operation `json:"operations"`
}

// approvedCase is the number a case has in the approved manifests issued to the worker.
func approvedCase(id string, manifests ...qa.AcceptanceManifest) int {
	number := 0
	for _, manifest := range manifests {
		for _, item := range manifest.Cases {
			number++
			if item.CaseID == id {
				return number
			}
		}
	}
	return 0
}

// numberedObservations states each pending comparison under its approved case number.
func numberedObservations(input workflow.ValidationInput, comparisons map[string]worker.Observation) []worker.Observation {
	records := []worker.Observation{}
	for id, record := range comparisons {
		if slices.Contains(input.PendingCases, id) {
			record.Case = approvedCase(id, input.Manifest)
			records = append(records, record)
		}
	}
	return records
}
