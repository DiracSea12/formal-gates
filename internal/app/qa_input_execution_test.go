package app

import (
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"runtime"
	"slices"
	"strings"
	"testing"
	"time"

	"formal-gates/internal/engine/definition"
	"formal-gates/internal/engine/qa"
	"formal-gates/internal/engine/testkit"
	commandfixture "formal-gates/internal/engine/testkit/command"
	"formal-gates/internal/engine/vcs"
	"formal-gates/internal/engine/worker"
	"formal-gates/internal/engine/workflow"
	proofcodec "formal-gates/internal/harness/proof"
)

func nativeQACheckDriver(t *testing.T, configure func(*qa.AcceptanceManifest)) (*validationDriver, qa.AcceptanceManifest) {
	t.Helper()
	return nativeQACheckDriverAt(t, t.TempDir(), configure)
}

func nativeQACheckDriverAt(t *testing.T, root string, configure func(*qa.AcceptanceManifest), gates ...string) (*validationDriver, qa.AcceptanceManifest) {
	t.Helper()
	base := snapshotRepoCommits(t, root)[0]
	d := nativeMasterAt(t, root, base, nil)
	return d, issueQAChecks(t, d, configure, gates...)
}

// issueQAChecks takes a started run to a delivered candidate with approved cases.
func issueQAChecks(t *testing.T, d *validationDriver, configure func(*qa.AcceptanceManifest), gates ...string) qa.AcceptanceManifest {
	t.Helper()
	plan := commandPlan()
	plan.Batches[0].Checks[0].Command = commandfixture.Shell("printf checked", "[Console]::Write('checked')")
	d.reviewPass(plan)

	d.confirmRoute(routeDecisionForGates(append([]string{"blackbox"}, gates...)))
	d.drive()
	development, di := d.action("engine.development.batch.v6")
	design, qi := d.action("engine.qa.design.v6")
	manifest := simpleManifest(qi)
	configure(&manifest)
	d.business(design, workflow.ValidationResult{Binding: qi.Binding, Status: "PASS", Manifest: &manifest})
	review, ri := d.action("engine.qa.review.rationale.v2")
	approved := approvedReview(manifest)
	d.business(review, workflow.ValidationResult{Binding: ri.Binding, Status: "PASS", Review: &approved})
	if err := os.WriteFile(filepath.Join(di.Workspace.Path, "app.go"), []byte("package main // candidate input\n"), 0600); err != nil {
		t.Fatal(err)
	}
	d.business(development, workflow.ValidationResult{Binding: di.Binding, Status: "PASS", Development: batchEvidence(di)})
	return manifest
}

func awaitQAInput(t *testing.T, d *validationDriver, ready func(workflow.ValidationInput) bool) (string, workflow.ValidationInput) {
	t.Helper()
	return awaitMatchingInput(d, definition.HandlerQAExecution, ready)
}

func TestNativeQASharedPreparationReviewHasOneDecisionPerStep(t *testing.T) {
	requireEndToEnd(t)
	t.Parallel()
	d, manifest := nativeQACheckDriver(t, func(m *qa.AcceptanceManifest) {
		m.SharedSteps = []qa.SharedStep{{ID: "prepare-input", Procedure: "Prepare the documented public input"}}
		for i := range m.Cases {
			m.Cases[i].SharedSteps = []string{"prepare-input"}
		}
	})
	set := d.run.Validation.Sets[qa.ReviewBlackbox]
	if set == nil || set.Review == nil || len(set.Review.SharedStepDecisions) != len(manifest.SharedSteps) {
		state := driverState(t, d)
		var rejected []string
		for _, result := range state.RejectedResults {
			if result.Payload.Validation != nil && result.Payload.Validation.Review != nil {
				rejected = append(rejected, fmt.Sprintf("%s; shared decisions=%d", result.Reason, len(result.Payload.Validation.Review.SharedStepDecisions)))
			}
		}
		t.Fatalf("native shared preparation review was not accepted exactly once: %v", rejected)
	}
	for i, step := range manifest.SharedSteps {
		decision := set.Review.SharedStepDecisions[i]
		if decision.ID != step.ID || decision.Status != qa.StatusPass || decision.Reason == "" {
			t.Fatalf("accepted review lost its original shared preparation decision: %+v", decision)
		}
	}
}

func TestQAExecutionRejectsUnavailableBindingOnSubmissionAndRecovery(t *testing.T) {
	requireEndToEnd(t)
	t.Parallel()
	for _, entry := range []string{"direct", "staged"} {
		t.Run(entry, func(t *testing.T) {
			d, _ := nativeQACheckDriverAt(t, testkit.ShortRoot(t), func(manifest *qa.AcceptanceManifest) {
				manifest.SharedSteps = []qa.SharedStep{{ID: "prepare", Procedure: "Check the original Git work tree", Operations: []qa.Operation{{Kind: qa.OperationArgv, Argv: []string{"git", "rev-parse", "--is-inside-work-tree"}}}}}
				for i := range manifest.Cases {
					manifest.Cases[i].SharedSteps = []string{"prepare"}
				}
				manifest.Cases[1].Operations = nil
			})
			action, input := awaitQAInput(t, d, func(in workflow.ValidationInput) bool { return len(in.CommandCases) == 1 })
			issued := workflow.WorkerInput{InputCodec: workflow.WorkerInputCodec, OutputCodec: worker.OutputCodec, Handler: input.Handler, Provider: d.host(), Pending: d.run.PendingActions[action], Validation: &input}
			raw := []byte(`{"commands":[{"case":2,"operations":[{"kind":"ARGV","argv":["formal-gates-unavailable-qa-command"]}]}]}`)
			event, err := worker.DecodeResultWithFacts(issued, d.eventID(), raw, "original-command-source", nil, nil)
			if err != nil {
				t.Fatal(err)
			}
			operation, err := fixtureExecution(t, d.f, action)
			if err != nil {
				t.Fatal(err)
			}
			event.Result.Execution = operation.Ref
			const executableError = `verification executable "formal-gates-unavailable-qa-command" is unavailable on PATH`
			if entry == "direct" {
				d.receipt(action)
				if _, _, err := d.f.Submit(event); err == nil || !strings.Contains(err.Error(), executableError) {
					t.Fatalf("running execution received no direct binding error: %v", err)
				}
				ended := fixtureExecutionFact(t, d.f, operation, workflow.ExecutionEnded, workflow.ExecutionCompleted, string(d.eventID()))
				result, _, _, err := d.f.submit(event, "", false, *ended.Execution)
				if err != nil || result.Status != "REJECTED_INVALID_RESULT" {
					t.Fatalf("completed direct binding was not rejected: %+v %v", result, err)
				}
			} else {
				if result := d.submit(event); result.Status != "STAGED" {
					t.Fatalf("pre-registration binding was not staged: %+v", result)
				}
				d.reopen()
				d.receipt(action)
				d.submit(fixtureExecutionFact(t, d.f, operation, workflow.ExecutionEnded, workflow.ExecutionCompleted, string(d.eventID())))
			}
			state := driverState(t, d)
			rejected := state.RejectedResults[action]
			if rejected.Status != "REJECTED_INVALID_RESULT" || rejected.Payload.Execution != operation.Ref ||
				!strings.Contains(rejected.Reason, workflow.CodeValidationEvidenceRejected) ||
				!strings.Contains(rejected.Reason, executableError) {
				t.Fatalf("original executable rejection was not retained: %+v", rejected)
			}
			if len(state.StagedResults) != 0 || len(state.RecoverableResults[action]) != 0 {
				t.Fatal("rejected binding remained staged or entered the accepted checkpoint history")
			}
		})
	}
}

func TestQAExecutionBindsCommandsThenComparesOriginalFacts(t *testing.T) {
	requireEndToEnd(t)
	t.Parallel()
	d, manifest := nativeQACheckDriver(t, func(m *qa.AcceptanceManifest) {
		m.Cases[0].Operations = nil
		m.Cases[0].Steps = "Print accepted input and capture both streams and the exit"
		m.Cases[0].Oracle = "stdout is accepted"
		m.Cases[1].Operations = []qa.Operation{{Kind: qa.OperationShell, Command: commandfixture.Shell("printf rejected; printf detail >&2; exit 7", "[Console]::Write('rejected'); [Console]::Error.Write('detail'); exit 7")}}
		m.Cases[1].Oracle = "stdout is rejected, stderr is detail and exit is 7"
	})
	awaitQAInput(t, d, func(in workflow.ValidationInput) bool { return len(in.ExecutionFacts) == 1 })
	compareQACase(t, d, "invalid", 7, "rejected")
	action, input := awaitQAInput(t, d, func(in workflow.ValidationInput) bool { return len(in.CommandCases) > 0 })
	if !slices.Equal(input.CommandCases, []string{"normal"}) || d.run.Validation.Sets[qa.ReviewBlackbox].Status != "FROZEN" {
		t.Fatal("missing invocation was not approved and frozen before execution input")
	}
	raw, err := json.Marshal(map[string]any{"commands": []numberedCall{{Case: 1, Operations: []qa.Operation{{Kind: qa.OperationShell, Command: commandfixture.Shell(`printf unexpected; printf x > "$FORMAL_GATES_QA_OUTPUT_DIR/invocations"`, `[Console]::Write('unexpected'); [IO.File]::WriteAllText(($env:FORMAL_GATES_QA_OUTPUT_DIR+'/invocations'),'x')`)}}}}})
	if err != nil {
		t.Fatal(err)
	}
	issued := workflow.WorkerInput{InputCodec: workflow.WorkerInputCodec, OutputCodec: worker.OutputCodec, Handler: input.Handler, Provider: d.host(), Pending: d.run.PendingActions[action], Validation: &input}
	event, err := worker.DecodeResultWithFacts(issued, d.eventID(), raw, "original-command-author-output", nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	first, err := fixtureExecution(t, d.f, action)
	if err != nil {
		t.Fatal(err)
	}
	d.receipt(action)
	resumed := replaceFixtureExecution(t, d, action)
	for _, op := range []workflow.ExecutionOperation{first, resumed} {
		request := fixtureNativeRequest(t, op)
		prompt, _ := request["prompt"].(string)
		if request["read_only"] != true || !strings.Contains(prompt, "FORMAL_GATES_QA_WORK_DIR") {
			t.Fatal("signed QA request must describe its private command directory and keep its candidate read-only")
		}
	}
	if accepted := d.submit(event); accepted.Status != "ACCEPTED" {
		t.Fatalf("execution invocation rejected: %+v", accepted)
	}
	before, _ := d.f.engine.Load()
	d.submit(event)
	after, _ := d.f.engine.Load()
	if !reflect.DeepEqual(before, after) {
		t.Fatal("command checkpoint replay created another native intent")
	}
	d.reopen()
	resumedAction, comparison := awaitQAInput(t, d, func(in workflow.ValidationInput) bool {
		return len(in.CommandCases) == 0 && len(in.ExecutionFacts) == 2
	})
	if resumedAction != action || comparison.Binding != input.Binding || !reflect.DeepEqual(d.run.Validation.Sets[qa.ReviewBlackbox].Manifest.Cases, manifest.Cases) {
		t.Fatal("command binding changed original QA duty or approved semantic content")
	}
	if _, err := worker.DecodeResultWithFacts(workflow.WorkerInput{InputCodec: workflow.WorkerInputCodec, OutputCodec: worker.OutputCodec, Handler: comparison.Handler, Provider: d.host(), Pending: d.run.PendingActions[action], Validation: &comparison}, d.eventID(), raw, "attempt-command-replacement", nil, nil); err == nil {
		t.Fatal("already bound command was offered for replacement")
	}
	observations := map[string]worker.Observation{}
	for _, fact := range comparison.ExecutionFacts {
		operation := fact.Operations[len(fact.Operations)-1]
		evidence := operation.Evidence
		result := qa.ExecutedPass
		if fact.CaseID == "normal" {
			if evidence.ExitCode != 0 || evidence.StdoutText != "unexpected" {
				t.Fatalf("actual missing-command execution facts: %+v", evidence)
			}
			result = qa.ExecutedFail
		} else if evidence.ExitCode != 7 || evidence.StdoutText != "rejected" || evidence.StderrText != "detail" {
			t.Fatalf("nonzero negative case lost original facts: %+v", evidence)
		}
		observations[fact.CaseID] = worker.Observation{Result: result, Comparison: "Compared the actual streams and exit with the unchanged approved oracle"}
		invoked := false
		state := driverState(t, d)
		intent := state.PendingHostActions[operation.ActionID]
		if intent.ActionID == "" {
			for _, effect := range state.ReconciledEffects {
				if effect.Intent != nil && effect.Intent.ActionID == operation.ActionID {
					intent = *effect.Intent
				}
			}
		}
		observed, done, err := d.f.checkEvidence(state, intent, false, &invoked)
		if err != nil || !done || invoked || !reflect.DeepEqual(*observed.Check, evidence) {
			t.Fatal("recovery did not observe the original admitted job", err)
		}
	}
	judgment, _ := json.Marshal(worker.ExecutionJudgments{Execution: worker.Execution{Records: numberedObservations(comparison, observations)}})
	event, err = worker.DecodeResultWithFacts(workflow.WorkerInput{InputCodec: workflow.WorkerInputCodec, OutputCodec: worker.OutputCodec, Handler: comparison.Handler, Provider: d.host(), Pending: d.run.PendingActions[action], Validation: &comparison}, d.eventID(), judgment, "original-oracle-comparison", nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	if accepted := d.submit(event); accepted.Status != "ACCEPTED" {
		t.Fatalf("semantic comparison rejected: %+v", accepted)
	}
	target := d.run.Validation.Waves[len(d.run.Validation.Waves)-1].Targets[comparison.Binding.Task.String()]
	if target.Status != "FAIL" || target.Execution == nil {
		t.Fatal("zero process exit replaced semantic FAIL")
	}
}

func buildPreparationExecutable(t *testing.T, directory, source string) string {
	t.Helper()
	file := filepath.Join(directory, "prepare.go")
	if err := os.WriteFile(file, []byte(source), 0600); err != nil {
		t.Fatal(err)
	}
	tool := filepath.Join(directory, "prepare")
	if runtime.GOOS == "windows" {
		tool += ".exe"
	}
	build := exec.Command("go", "build", "-o", tool, file)
	if out, err := build.CombinedOutput(); err != nil {
		t.Fatalf("build preparation executable: %v %s", err, out)
	}
	return tool
}

func TestShellPreparationExecutesEachCaseAndIsolatesCaseWork(t *testing.T) {
	requireEndToEnd(t)
	t.Parallel()
	d, _ := nativeQACheckDriver(t, func(m *qa.AcceptanceManifest) {
		m.SharedSteps = []qa.SharedStep{{ID: "prepare", Procedure: "Prepare a common product once", Artifacts: []string{"prepared"}, Operations: []qa.Operation{{Kind: qa.OperationShell, Command: commandfixture.Shell("mkdir -p prepared; printf x >> prepared/runs; printf common > prepared/product", "[IO.Directory]::CreateDirectory('prepared') > $null; [IO.File]::AppendAllText('prepared/runs','x'); [IO.File]::WriteAllText('prepared/product','common')")}}}}
		for index := range m.Cases {
			m.Cases[index].SharedSteps = []string{"prepare"}
			m.Cases[index].Operations = []qa.Operation{{Kind: qa.OperationShell, Command: commandfixture.Shell(`test ! -e "$FORMAL_GATES_QA_WORK_DIR/state"; printf private > "$FORMAL_GATES_QA_WORK_DIR/state"; cat prepared/product; printf '%s' "$FORMAL_GATES_QA_WORK_DIR"; printf '%s' "$TMPDIR" >&2`, `if ([IO.File]::Exists($env:FORMAL_GATES_QA_WORK_DIR+'/state')) { exit 1 }; [IO.File]::WriteAllText(($env:FORMAL_GATES_QA_WORK_DIR+'/state'),'private'); [Console]::Write([IO.File]::ReadAllText('prepared/product')); [Console]::Write($env:FORMAL_GATES_QA_WORK_DIR); [Console]::Error.Write($env:TMPDIR)`)}}
		}
	})
	_, input := awaitQAInput(t, d, func(in workflow.ValidationInput) bool { return len(in.ExecutionFacts) == 2 })
	first, second := input.ExecutionFacts[0].Operations[0], input.ExecutionFacts[1].Operations[0]
	if first.Evidence.PreparationInput != "" || second.Evidence.PreparationInput != "" || first.Evidence.PreparationSourceAction != "" || second.Evidence.PreparationSourceAction != "" || second.ActionID == first.ActionID {
		t.Fatalf("SHELL preparation did not retain each actual execution: %+v %+v", first, second)
	}
	if first.Evidence.Directory == second.Evidence.Directory || first.Evidence.RequestDigest == second.Evidence.RequestDigest {
		t.Fatal("SHELL preparation reused another process identity")
	}
	data, err := os.ReadFile(filepath.Join(first.Parameters.QA.WorkspaceRoot, "prepared", "runs"))
	if err != nil || string(data) != "xx" {
		t.Fatal("SHELL preparation did not execute once per case", string(data), err)
	}
	progress, err := d.f.ProgressSince(0)
	if err != nil || progress.PreparationExecuted != 2 || progress.PreparationReused != 0 {
		t.Fatalf("actual SHELL preparation count: %+v %v", progress, err)
	}
	assertCaseWorkIsolationAndSharedExecutionRecovery(t, d, input)
	data, _ = os.ReadFile(filepath.Join(first.Parameters.QA.WorkspaceRoot, "prepared", "runs"))
	if string(data) != "xx" {
		t.Fatal("recovery repeated shared preparation")
	}
}

func TestSharedPreparationReusesOriginalARGVJobAndIsolatesCaseWork(t *testing.T) {
	requireEndToEnd(t)
	if testkit.RunNativePackageTest(t) {
		return
	}
	tool := buildPreparationExecutable(t, t.TempDir(), `package main
import "os"
func main() {
	if err := os.MkdirAll("prepared", 0700); err != nil { panic(err) }
	f, err := os.OpenFile("prepared/runs", os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0600)
	if err != nil { panic(err) }
	if _, err := f.WriteString("x"); err != nil { panic(err) }
	if err := f.Close(); err != nil { panic(err) }
	if err := os.WriteFile("prepared/product", []byte("common"), 0600); err != nil { panic(err) }
}`)
	d, _ := nativeQACheckDriver(t, func(m *qa.AcceptanceManifest) {
		m.SharedSteps = []qa.SharedStep{{ID: "prepare", Procedure: "Prepare a common product once", Artifacts: []string{"prepared"}, Operations: []qa.Operation{{Kind: qa.OperationArgv, Argv: []string{tool}}}}}
		for index := range m.Cases {
			m.Cases[index].SharedSteps = []string{"prepare"}
			m.Cases[index].Operations = []qa.Operation{{Kind: qa.OperationShell, Command: commandfixture.Shell(`test ! -e "$FORMAL_GATES_QA_WORK_DIR/state"; printf private > "$FORMAL_GATES_QA_WORK_DIR/state"; cat prepared/product; printf '%s' "$FORMAL_GATES_QA_WORK_DIR"; printf '%s' "$TMPDIR" >&2`, `if ([IO.File]::Exists($env:FORMAL_GATES_QA_WORK_DIR+'/state')) { exit 1 }; [IO.File]::WriteAllText(($env:FORMAL_GATES_QA_WORK_DIR+'/state'),'private'); [Console]::Write([IO.File]::ReadAllText('prepared/product')); [Console]::Write($env:FORMAL_GATES_QA_WORK_DIR); [Console]::Error.Write($env:TMPDIR)`)}}
		}
	})
	_, input := awaitQAInput(t, d, func(in workflow.ValidationInput) bool { return len(in.ExecutionFacts) == 2 })
	first, second := input.ExecutionFacts[0].Operations[0], input.ExecutionFacts[1].Operations[0]
	if first.Evidence.PreparationInput == "" || first.Evidence.PreparationSourceAction != "" || second.Evidence.PreparationSourceAction != first.ActionID || second.ActionID != first.ActionID || !reflect.DeepEqual(first.Parameters, second.Parameters) {
		t.Fatalf("shared use did not retain its actual original action/parameters: %+v %+v", first, second)
	}
	if first.Evidence.Directory != second.Evidence.Directory || first.Evidence.RequestDigest != second.Evidence.RequestDigest || first.Evidence.Stdout != second.Evidence.Stdout || first.Evidence.Stderr != second.Evidence.Stderr {
		t.Fatal("shared preparation rebound original process or stream identity")
	}
	data, err := os.ReadFile(filepath.Join(first.Parameters.QA.WorkspaceRoot, "prepared", "runs"))
	if err != nil || string(data) != "x" {
		t.Fatal("shared preparation executed more than once", string(data), err)
	}
	progress, err := d.f.ProgressSince(0)
	if err != nil || progress.PreparationExecuted != 1 || progress.PreparationReused != 1 {
		t.Fatalf("actual shared preparation count: %+v %v", progress, err)
	}
	assertCaseWorkIsolationAndSharedExecutionRecovery(t, d, input)
	data, _ = os.ReadFile(filepath.Join(first.Parameters.QA.WorkspaceRoot, "prepared", "runs"))
	if string(data) != "x" {
		t.Fatal("recovery repeated shared preparation")
	}
	s := driverState(t, d)
	p := first.Parameters
	request, err := d.f.checkRequest(s, workflow.HostActionIntent{PayloadDigest: first.Evidence.ParametersDigest}, p)
	if err != nil || request.QAPreparationInput != first.Evidence.PreparationInput {
		t.Fatal("declared products or private case paths changed effective preparation input", err)
	}
	source := filepath.Join(p.QA.WorkspaceRoot, "app.go")
	original, err := os.ReadFile(source)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(source, append(slices.Clone(original), []byte("// uncommitted input\n")...), 0600); err != nil {
		t.Fatal(err)
	}
	changed, err := d.f.qaPreparationInput(s, p, checkRequestDocument(t, request))
	if err != nil || changed == first.Evidence.PreparationInput {
		t.Fatal("uncommitted source change reused old preparation input", err)
	}
	if err := os.WriteFile(source, original, 0600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("QA_PREPARATION_SETTING", "private-setting-value")
	changed, err = d.f.qaPreparationInput(s, p, checkRequestDocument(t, request))
	if err != nil || changed == first.Evidence.PreparationInput || strings.Contains(changed, "private-setting-value") {
		t.Fatal("effective environment change was omitted or its value was exposed", err)
	}
	t.Setenv("QA_PREPARATION_SETTING", "")
	check := *p.QA
	step := *check.Preparation
	step.Operations = []qa.Operation{{Kind: qa.OperationArgv, Argv: []string{tool}}}
	check.Preparation, check.Operation = &step, step.Operations[0]
	p.QA = &check
	toolInput, err := d.f.qaPreparationInput(s, p, checkRequestDocument(t, request))
	if err != nil {
		t.Fatal(err)
	}
	buildPreparationExecutable(t, filepath.Dir(tool), "package main\nfunc main() { println(\"changed\") }\n")
	changed, err = d.f.qaPreparationInput(s, p, checkRequestDocument(t, request))
	if err != nil || changed == toolInput {
		t.Fatal("in-place tool update reused the original preparation", err)
	}
}

func assertCaseWorkIsolationAndSharedExecutionRecovery(t *testing.T, d *validationDriver, input workflow.ValidationInput) {
	t.Helper()
	paths := []string{}
	for _, fact := range input.ExecutionFacts {
		operation := fact.Operations[1]
		if operation.Evidence.ExitCode != 0 || !strings.HasPrefix(operation.Evidence.StdoutText, "common") {
			t.Fatal("case work was contaminated or lost shared product", operation.Evidence)
		}
		path := strings.TrimPrefix(operation.Evidence.StdoutText, "common")
		paths = append(paths, path)
		data, err := os.ReadFile(filepath.Join(path, "state"))
		if err != nil || string(data) != "private" || operation.Evidence.StderrText != filepath.Join(filepath.Dir(path), "temp") {
			t.Fatal("private mutable paths were not used by the actual process", err)
		}
	}
	if paths[0] == paths[1] {
		t.Fatal("different cases shared mutable work")
	}
	d.reopen()
	_, restored := awaitQAInput(t, d, func(in workflow.ValidationInput) bool { return len(in.ExecutionFacts) == 2 })
	if !reflect.DeepEqual(input.ExecutionFacts, restored.ExecutionFacts) {
		t.Fatal("recovery changed the original shared execution reference")
	}
}

func TestIndependentPreparationActuallyRunsInEachPrivateEnvironment(t *testing.T) {
	requireEndToEnd(t)
	t.Parallel()
	d, _ := nativeQACheckDriver(t, func(m *qa.AcceptanceManifest) {
		m.SharedSteps = []qa.SharedStep{{ID: "install", Procedure: "Exercise independent mutable installation", Independent: true, Artifacts: []string{"private installation"}, Operations: []qa.Operation{{Kind: qa.OperationShell, Command: commandfixture.Shell(`test ! -e "$FORMAL_GATES_QA_WORK_DIR/install"; printf x > "$FORMAL_GATES_QA_WORK_DIR/install"; printf '%s' "$FORMAL_GATES_QA_WORK_DIR"`, `if ([IO.File]::Exists($env:FORMAL_GATES_QA_WORK_DIR+'/install')) { exit 1 }; [IO.File]::WriteAllText(($env:FORMAL_GATES_QA_WORK_DIR+'/install'),'x'); [Console]::Write($env:FORMAL_GATES_QA_WORK_DIR)`)}}}}
		for index := range m.Cases {
			m.Cases[index].SharedSteps = []string{"install"}
			m.Cases[index].Operations = []qa.Operation{{Kind: qa.OperationShell, Command: commandfixture.Shell(`cat "$FORMAL_GATES_QA_WORK_DIR/install"`, `[Console]::Write([IO.File]::ReadAllText($env:FORMAL_GATES_QA_WORK_DIR+'/install'))`)}}
		}
	})
	_, input := awaitQAInput(t, d, func(in workflow.ValidationInput) bool { return len(in.ExecutionFacts) == 2 })
	first, second := input.ExecutionFacts[0].Operations[0], input.ExecutionFacts[1].Operations[0]
	if first.ActionID == second.ActionID || first.Evidence.PreparationSourceAction != "" || second.Evidence.PreparationSourceAction != "" || first.Evidence.StdoutText == second.Evidence.StdoutText {
		t.Fatal("independent target was treated as reusable common preparation")
	}
	for _, fact := range input.ExecutionFacts {
		if fact.Operations[0].Evidence.ExitCode != 0 || fact.Operations[1].Evidence.StdoutText != "x" {
			t.Fatal("independent preparation or its private product was not actually consumed")
		}
	}
	progress, err := d.f.ProgressSince(0)
	if err != nil || progress.PreparationExecuted != 2 || progress.PreparationReused != 0 {
		t.Fatalf("actual independent preparation count: %+v %v", progress, err)
	}
}

func TestFailedSharedPreparationIsNotReused(t *testing.T) {
	requireEndToEnd(t)
	t.Parallel()
	tool := buildPreparationExecutable(t, t.TempDir(), `package main
import "os"
func main() {
	const artifact = "product"
	previous, err := os.ReadFile(artifact)
	if err != nil && !os.IsNotExist(err) { panic(err) }
	if err := os.WriteFile(artifact, []byte("ready"), 0600); err != nil { panic(err) }
	if previous == nil {
		os.Stderr.WriteString("preparation failed after writing its output")
		os.Exit(1)
	}
}`)
	d, _ := nativeQACheckDriver(t, func(m *qa.AcceptanceManifest) {
		m.SharedSteps = []qa.SharedStep{{ID: "prepare", Procedure: "Prepare a product for comparison", Artifacts: []string{"product"}, Operations: []qa.Operation{{Kind: qa.OperationArgv, Argv: []string{tool}}}}}
		for index := range m.Cases {
			m.Cases[index].SharedSteps = []string{"prepare"}
			m.Cases[index].Oracle = "prints the prepared product and exits with code 7"
			m.Cases[index].Operations = []qa.Operation{{Kind: qa.OperationShell, Command: commandfixture.Shell("cat product; exit 7", "[Console]::Write([IO.File]::ReadAllText('product')); exit 7")}}
		}
	})
	both := func(input workflow.ValidationInput) bool { return len(input.ExecutionFacts) == 2 }
	_, input := awaitQAInput(t, d, both)
	for _, fact := range input.ExecutionFacts {
		preparation := fact.Operations[0].Evidence
		if preparation.PreparationSourceAction != "" {
			t.Fatal("a case took over the preparation of the other")
		}
		switch preparation.ExitCode {
		case 0:
			if consumer := fact.Operations[1].Evidence; consumer.ExitCode != 7 || consumer.StdoutText != "ready" || !fact.AllowsResult(qa.ExecutedPass) {
				t.Fatal("the next case did not run its own preparation and retain its expected negative exit")
			}
		default:
			if len(fact.Operations) != 1 || preparation.StderrText != "preparation failed after writing its output" || fact.AllowsResult(qa.ExecutedPass) {
				t.Fatal("the failed preparation did not end its case", fact)
			}
		}
	}
	progress, err := d.f.ProgressSince(0)
	if err != nil || progress.PreparationExecuted != 2 || progress.PreparationReused != 0 {
		t.Fatalf("actual preparation count: %+v %v", progress, err)
	}
	d.reopen()
	_, restored := awaitQAInput(t, d, both)
	if !reflect.DeepEqual(restored.ExecutionFacts, input.ExecutionFacts) {
		t.Fatal("recovery altered the original comparison evidence")
	}
}

func TestQACaseScratchDoesNotChangeAnotherCasesCandidateSnapshot(t *testing.T) {
	requireEndToEnd(t)
	t.Parallel()
	markers := t.TempDir()
	peer := buildPreparationExecutable(t, t.TempDir(), `package main
import (
    "crypto/sha256"
    "fmt"
    "io/fs"
    "os"
    "path/filepath"
    "time"
)
func must(err error) {
    if err != nil { panic(err) }
}
func wait(path string) {
    for until := time.Now().Add(30*time.Second); time.Now().Before(until); time.Sleep(10*time.Millisecond) {
        if _, err := os.Stat(path); err == nil { return } else if !os.IsNotExist(err) { panic(err) }
    }
    panic("did not observe " + path)
}
func snapshot() {
    must(filepath.WalkDir(".", func(path string, entry fs.DirEntry, err error) error {
        if err != nil { return err }
        if entry.IsDir() {
            fmt.Println(filepath.ToSlash(path) + "/")
        } else {
            body, err := os.ReadFile(path)
            if err != nil { return err }
            fmt.Printf("%s %x\n", filepath.ToSlash(path), sha256.Sum256(body))
        }
        return nil
    }))
}
func main() {
    first := filepath.Join(os.Args[2], "snapshot")
    written := filepath.Join(os.Args[2], "sibling-write")
    private := filepath.Join(os.Getenv("TMPDIR"), "data")
    switch os.Args[1] {
    case "before":
        must(os.WriteFile(private, []byte("snapshot case"), 0600))
        snapshot()
        must(os.WriteFile(first, nil, 0600))
    case "wait":
        wait(first)
    case "write":
        if _, err := os.Stat(private); !os.IsNotExist(err) { panic("sibling temp was already populated") }
        must(os.WriteFile(private, []byte("sibling case"), 0600))
        must(os.WriteFile(written, nil, 0600))
    case "after":
        wait(written)
        body, err := os.ReadFile(private)
        must(err)
        if string(body) != "snapshot case" { panic("same-case private data changed") }
        snapshot()
    default:
        panic("unknown approved operation")
    }
}`)
	op := func(mode string) qa.Operation {
		return qa.Operation{Kind: qa.OperationArgv, Argv: []string{peer, mode, markers}}
	}
	d, _ := nativeQACheckDriver(t, func(m *qa.AcceptanceManifest) {
		m.SharedSteps = []qa.SharedStep{
			{ID: "snapshot", Procedure: "Record a candidate snapshot and prepare private data", Independent: true, Operations: []qa.Operation{op("before")}},
			{ID: "wait-for-snapshot", Procedure: "Wait for the first snapshot", Operations: []qa.Operation{op("wait")}},
		}
		m.Cases[0].SharedSteps = []string{"snapshot"}
		m.Cases[0].Operations = []qa.Operation{op("after")}
		m.Cases[0].PublicEntry = "Inspect the registered candidate directory"
		m.Cases[0].Steps = "Compare complete candidate snapshots across the other case's private write"
		m.Cases[0].Oracle = "Both complete candidate snapshots are identical and private data is retained"
		m.Cases[1].SharedSteps = []string{"wait-for-snapshot"}
		m.Cases[1].Operations = []qa.Operation{op("write")}
		m.Cases[1].Scenario = "BOUNDARY"
		m.Cases[1].PublicEntry = "Use the private temp directory"
		m.Cases[1].Steps = "Write private data while another case uses the same candidate"
		m.Cases[1].Oracle = "Writing sibling-private data succeeds"
	})
	_, input := awaitQAInput(t, d, func(in workflow.ValidationInput) bool { return len(in.ExecutionFacts) == 2 })
	var before, after string
	for _, fact := range input.ExecutionFacts {
		if len(fact.Operations) != 2 {
			t.Fatalf("expected original preparation and operation for %s: %+v", fact.CaseID, fact)
		}
		modes := []string{"before", "after"}
		if fact.CaseID == "invalid" {
			modes = []string{"wait", "write"}
		}
		for i, operation := range fact.Operations {
			e := operation.Evidence
			if !reflect.DeepEqual(operation.Parameters.QA.Operation.Argv, op(modes[i]).Argv) || e.WorkingDirectory != input.Workspace.Path || e.ExitCode != 0 || e.Error != "" {
				t.Fatalf("approved operation %s at the candidate failed: %+v", modes[i], e)
			}
		}
		if fact.CaseID == "normal" {
			before, after = fact.Operations[0].Evidence.StdoutText, fact.Operations[1].Evidence.StdoutText
		}
	}
	if before == "" || before != after {
		t.Fatalf("sibling's private write changed full candidate snapshot\nbefore:\n%s\nafter:\n%s", before, after)
	}
}

func TestPublishedQACaseRequestSurvivesResumeAndTerminalCleanup(t *testing.T) {
	requireEndToEnd(t)
	t.Parallel()
	d, _ := nativeQACheckDriver(t, func(m *qa.AcceptanceManifest) {
		m.Cases[0].Operations = nil
		m.Cases[0].Steps = "Write to the case's private temp directory and read it in the next operation"
		m.Cases[0].Oracle = "the later operation reads x"
		m.Cases[1].Operations = []qa.Operation{{Kind: qa.OperationShell, Command: commandfixture.Shell("printf rejected; exit 7", "[Console]::Write('rejected'); exit 7")}}
	})
	awaitQAInput(t, d, func(in workflow.ValidationInput) bool { return len(in.ExecutionFacts) == 1 })
	compareQACase(t, d, "invalid", 7, "rejected")
	action, input := awaitQAInput(t, d, func(in workflow.ValidationInput) bool {
		return slices.Equal(in.CommandCases, []string{"normal"})
	})
	commands := []qa.Operation{
		{Kind: qa.OperationShell, Command: commandfixture.Shell(`printf x >> "$TMPDIR/carry"`, `[IO.File]::AppendAllText(($env:TMPDIR+'/carry'),'x')`)},
		{Kind: qa.OperationShell, Command: commandfixture.Shell(`cat "$TMPDIR/carry"`, `[Console]::Write([IO.File]::ReadAllText($env:TMPDIR+'/carry'))`)},
	}
	raw, err := json.Marshal(map[string]any{"commands": []numberedCall{{Case: 1, Operations: commands}}})
	if err != nil {
		t.Fatal(err)
	}
	issued := workflow.WorkerInput{InputCodec: workflow.WorkerInputCodec, OutputCodec: worker.OutputCodec, Handler: input.Handler, Provider: d.host(), Pending: d.run.PendingActions[action], Validation: &input}
	event, err := worker.DecodeResultWithFacts(issued, d.eventID(), raw, "approved-case-invocations", nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	d.receipt(action)
	execution, err := fixtureExecution(t, d.f, action)
	if err != nil {
		t.Fatal(err)
	}
	event.Result.Execution = execution.Ref
	accepted, run, _, err := d.f.submit(event, "", false)
	if err != nil || accepted.Status != "ACCEPTED" {
		t.Fatalf("bind approved commands without running them: %+v %v", accepted, err)
	}
	d.run = run
	state := driverState(t, d)
	var intent workflow.HostActionIntent
	var p workflow.CheckParameters
	for _, candidate := range state.PendingHostActions {
		if candidate.Adapter == nil || candidate.Adapter.Operation != "op.check" {
			continue
		}
		var parameters workflow.CheckParameters
		if err := decodeNativeParams(candidate, &parameters); err != nil {
			t.Fatal(err)
		}
		if parameters.QA != nil && parameters.QA.CaseID == "normal" && parameters.QA.Ordinal == 0 {
			intent, p = candidate, parameters
			break
		}
	}
	if intent.ActionID == "" || !state.NativeActionWritable(intent, d.f.definition) || !reflect.DeepEqual(p.QA.Operation, commands[0]) {
		t.Fatalf("first case operation is unavailable under the original contract: %+v", p)
	}
	invoked := false
	if _, complete, err := d.f.checkEvidence(state, intent, true, &invoked); err != nil || complete || !invoked {
		t.Fatalf("publish the first case operation: complete=%v invoked=%v err=%v", complete, invoked, err)
	}
	requestPath := filepath.Join(d.f.checkDirectory(intent.ActionID), "request.json")
	original, err := os.ReadFile(requestPath)
	if err != nil {
		t.Fatal(err)
	}
	var originalDocument map[string]any
	if err := readCheckDocument(requestPath, &originalDocument); err != nil {
		t.Fatal(err)
	}
	originalDigest, err := proofcodec.CanonicalDigest(originalDocument)
	if err != nil {
		t.Fatal(err)
	}
	info, err := os.Stat(requestPath)
	if err != nil {
		t.Fatal(err)
	}
	publishedAt := info.ModTime()
	scratch := filepath.Join(d.f.stateDir, qa.CaseScratch)
	environment, _ := originalDocument["environment"].(map[string]any)
	firstTemp, _ := environment["TMPDIR"].(string)
	if !vcs.SamePath(filepath.Dir(filepath.Dir(firstTemp)), scratch) {
		t.Fatalf("original request lacks a run-owned private directory: %q", firstTemp)
	}

	d.reopen()
	resumedAction, input := awaitQAInput(t, d, func(in workflow.ValidationInput) bool {
		return len(in.CommandCases) == 0 && len(in.ExecutionFacts) == 2
	})
	if resumedAction != action {
		t.Fatal("resume replaced the original QA logical execution")
	}
	assertPublished := func() {
		t.Helper()
		body, err := os.ReadFile(requestPath)
		if err != nil || !reflect.DeepEqual(body, original) {
			t.Fatalf("resume changed the original published request: %v", err)
		}
		info, err := os.Stat(requestPath)
		if err != nil || !info.ModTime().Equal(publishedAt) {
			t.Fatalf("resume rewrote the original published request: %v", err)
		}
	}
	assertPublished()
	state = driverState(t, d)
	retained, found := state.HostIntent(intent.ActionID)
	receipt := state.HostActionReceipts[intent.ActionID]
	if !found || !reflect.DeepEqual(retained, intent) || receipt.Status != workflow.HostActionStatusExecuted || receipt.PayloadDigest != intent.PayloadDigest || receipt.Correlation != intent.Correlation {
		t.Fatalf("native admission lost the originally signed operation or its accepted receipt: %+v", receipt)
	}
	rawEvidence := map[string][]byte{}
	for _, fact := range input.ExecutionFacts {
		for _, op := range fact.Operations {
			for _, name := range []string{"exit.json", "stdout.log"} {
				path := filepath.Join(op.Evidence.Directory, name)
				body, err := os.ReadFile(path)
				if err != nil {
					t.Fatal(err)
				}
				rawEvidence[path] = body
			}
		}
		if fact.CaseID == "normal" {
			if len(fact.Operations) != 2 || fact.Operations[0].ActionID != intent.ActionID || fact.Operations[0].Evidence.RequestDigest != originalDigest || fact.Operations[1].Evidence.ExitCode != 0 || fact.Operations[1].Evidence.StdoutText != "x" {
				t.Fatalf("continued same case lost the original proof or private data: %+v", fact)
			}
		}
		if fact.CaseID == "invalid" {
			if len(fact.Operations) != 1 || fact.Operations[0].Evidence.ExitCode != 7 || fact.Operations[0].Evidence.StdoutText != "rejected" {
				t.Fatalf("independent case lost the original execution result: %+v", fact)
			}
			var sibling checkExecutionRequest
			if err := readCheckDocument(filepath.Join(fact.Operations[0].Evidence.Directory, "request.json"), &sibling); err != nil {
				t.Fatal(err)
			}
			temp := sibling.Environment["TMPDIR"]
			if !vcs.SamePath(filepath.Dir(filepath.Dir(temp)), scratch) || vcs.SamePath(temp, firstTemp) {
				t.Fatalf("independent case lacks its own private directory: %q", temp)
			}
		}
	}
	invoked = false
	observed, complete, err := d.f.checkEvidence(state, retained, false, &invoked)
	if err != nil || !complete || invoked || observed.Check.RequestDigest != originalDigest {
		t.Fatalf("native read-only observation did not recover the original effect: %+v %v", observed.Check, err)
	}
	if info, err := os.Stat(scratch); err != nil || !info.IsDir() {
		t.Fatalf("run-owned scratch was removed before terminal cleanup: %v", err)
	}
	judgment := worker.ExecutionJudgments{Execution: worker.Execution{Records: numberedObservations(input, map[string]worker.Observation{
		"normal":  {Result: qa.ExecutedPass, Comparison: "The next operation printed x from the original case's temp directory"},
		"invalid": {Result: qa.ExecutedPass, Comparison: "The invalid command printed rejected and exited 7"},
	})}}
	raw, err = json.Marshal(judgment)
	if err != nil {
		t.Fatal(err)
	}
	issued.Pending, issued.Validation = d.run.PendingActions[action], &input
	event, err = worker.DecodeResultWithFacts(issued, d.eventID(), raw, "verified-case-scratch-results", nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	if accepted := d.submit(event); accepted.Status != "ACCEPTED" {
		t.Fatalf("original native evidence was not accepted: %+v", accepted)
	}
	d.drive()
	if d.run.Status != "COMPLETE" {
		t.Fatalf("fixture did not reach terminal cleanup: %s %+v", d.run.Status, d.run.Next)
	}
	if _, err := os.Stat(scratch); !os.IsNotExist(err) {
		t.Fatalf("terminal cleanup left case scratch: %v", err)
	}
	assertPublished()
	for path, expected := range rawEvidence {
		body, err := os.ReadFile(path)
		if err != nil || !reflect.DeepEqual(body, expected) {
			t.Fatalf("terminal cleanup changed original evidence %s: %v", path, err)
		}
	}
}

func TestSharedPreparationReusesCompleteRecipeOrRebuildsAllProducts(t *testing.T) {
	requireEndToEnd(t)
	t.Parallel()
	first := buildPreparationExecutable(t, t.TempDir(), `package main
import "os"
func main() {
	if err := os.MkdirAll("prepared", 0700); err != nil { panic(err) }
	f, err := os.OpenFile("prepared/runs", os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0600)
	if err != nil { panic(err) }
	if _, err := f.WriteString("x"); err != nil { panic(err) }
	if err := f.Close(); err != nil { panic(err) }
	if err := os.WriteFile("prepared/stage", []byte("common"), 0600); err != nil { panic(err) }
}`)
	second := buildPreparationExecutable(t, t.TempDir(), `package main
import "os"
func main() {
	body, err := os.ReadFile("prepared/stage")
	if err != nil { panic(err) }
	if err := os.WriteFile("prepared/intermediate", body, 0600); err != nil { panic(err) }
}`)
	last := buildPreparationExecutable(t, t.TempDir(), `package main
import "os"
func main() {
	body, err := os.ReadFile("prepared/intermediate")
	if err != nil { panic(err) }
	if err := os.WriteFile("prepared/product", body, 0600); err != nil { panic(err) }
}`)
	for _, scenario := range []struct{ name, cleanup, windowsCleanup string }{
		{"unchanged", "", ""},
		{"removed", "; rm -f prepared/stage prepared/intermediate prepared/product", "; [IO.File]::Delete('prepared/stage'); [IO.File]::Delete('prepared/intermediate'); [IO.File]::Delete('prepared/product')"},
		{"changed", "; printf changed > prepared/intermediate", "; [IO.File]::WriteAllText('prepared/intermediate','changed')"},
	} {
		t.Run(scenario.name, func(t *testing.T) {
			t.Parallel()
			d, _ := nativeQACheckDriver(t, func(m *qa.AcceptanceManifest) {
				m.SharedSteps = []qa.SharedStep{{ID: "prepare", Procedure: "Create stage, intermediate and common product", Artifacts: []string{"prepared"}, Operations: []qa.Operation{
					{Kind: qa.OperationArgv, Argv: []string{first}},
					{Kind: qa.OperationArgv, Argv: []string{second}},
					{Kind: qa.OperationArgv, Argv: []string{last}},
				}}}
				for index := range m.Cases {
					m.Cases[index].SharedSteps = []string{"prepare"}
					m.Cases[index].Operations = []qa.Operation{{Kind: qa.OperationShell, Command: commandfixture.Shell("cat prepared/product"+scenario.cleanup, "[Console]::Write([IO.File]::ReadAllText('prepared/product'))"+scenario.windowsCleanup)}}
				}
			})
			_, input := awaitQAInput(t, d, func(in workflow.ValidationInput) bool { return len(in.ExecutionFacts) == 2 })
			for _, fact := range input.ExecutionFacts {
				if len(fact.Operations) != 4 || fact.Operations[3].Evidence.StdoutText != "common" || fact.Operations[3].Evidence.StderrText != "" {
					t.Fatalf("case did not receive all prepared products: %+v", fact)
				}
			}
			for ordinal := range 3 {
				original, next := input.ExecutionFacts[0].Operations[ordinal], input.ExecutionFacts[1].Operations[ordinal]
				if original.Evidence.ExitCode != 0 || next.Evidence.ExitCode != 0 || next.Parameters.QA.Operation.Argv[0] != []string{first, second, last}[ordinal] {
					t.Fatalf("actual recipe operation differs: %+v %+v", original, next)
				}
				if scenario.cleanup == "" {
					if next.ActionID != original.ActionID || next.Evidence.PreparationSourceAction != original.ActionID || next.Evidence.Directory != original.Evidence.Directory || next.Evidence.RequestDigest != original.Evidence.RequestDigest || next.Evidence.Stdout != original.Evidence.Stdout || next.Evidence.Stderr != original.Evidence.Stderr {
						t.Fatalf("complete preparation did not retain its original execution: %+v %+v", original, next)
					}
				} else if next.ActionID == original.ActionID || next.Evidence.PreparationSourceAction != "" {
					t.Fatalf("changed preparation did not execute the whole recipe: %+v %+v", original, next)
				}
			}
			wantRuns, executed, reused := "x", 3, 3
			if scenario.cleanup != "" {
				wantRuns, executed, reused = "xx", 6, 0
			}
			root := input.ExecutionFacts[0].Operations[0].Parameters.QA.WorkspaceRoot
			runs, err := os.ReadFile(filepath.Join(root, "prepared", "runs"))
			if err != nil || string(runs) != wantRuns {
				t.Fatalf("preparation actually ran %q, expected %q: %v", runs, wantRuns, err)
			}
			progress, err := d.f.ProgressSince(0)
			if err != nil || progress.PreparationExecuted != executed || progress.PreparationReused != reused {
				t.Fatalf("complete recipe counts differ: %+v %v", progress, err)
			}
			d.reopen()
			_, restored := awaitQAInput(t, d, func(in workflow.ValidationInput) bool { return len(in.ExecutionFacts) == 2 })
			runs, err = os.ReadFile(filepath.Join(root, "prepared", "runs"))
			if err != nil || string(runs) != wantRuns || !reflect.DeepEqual(input.ExecutionFacts, restored.ExecutionFacts) {
				t.Fatal("recovery repeated or rebound completed preparation", string(runs), err)
			}
		})
	}
}

func TestPreparationToolFromEnvironmentExecutesAfterToolChanges(t *testing.T) {
	requireEndToEnd(t)
	if testkit.RunNativePackageTest(t) {
		return
	}
	assertPreparationExecutesChangedExternalInput(t, "SHELL")
}

func TestPreparationInterpreterScriptExecutesAfterScriptChanges(t *testing.T) {
	requireEndToEnd(t)
	if testkit.RunNativePackageTest(t) {
		return
	}
	assertPreparationExecutesChangedExternalInput(t, "SCRIPT_ARGUMENT")
}

func TestPreparationScriptExecutableExecutesAfterEnvironmentToolChanges(t *testing.T) {
	requireEndToEnd(t)
	if testkit.RunNativePackageTest(t) {
		return
	}
	assertPreparationExecutesChangedExternalInput(t, "SCRIPT_EXECUTABLE")
}

func assertPreparationExecutesChangedExternalInput(t *testing.T, invocation string) {
	t.Helper()
	directory := t.TempDir()
	tool := filepath.Join(directory, "prepare.sh")
	ready, release := filepath.Join(directory, "ready"), filepath.Join(directory, "release")
	t.Setenv("QA_PREPARATION_READY", ready)
	t.Setenv("QA_PREPARATION_RELEASE", release)
	old := "#!/bin/sh\nmkdir -p prepared; printf x >> prepared/runs; printf old > prepared/product; printf old; printf ready > \"$QA_PREPARATION_READY\"; while test ! -e \"$QA_PREPARATION_RELEASE\"; do sleep 0.01; done\n"
	updated := "#!/bin/sh\nmkdir -p prepared; printf x >> prepared/runs; printf new > prepared/product; printf new\n"
	interpreter := []string{"/bin/sh"}
	if runtime.GOOS == "windows" {
		tool = filepath.Join(directory, "prepare.ps1")
		old = "[IO.Directory]::CreateDirectory('prepared') > $null; [IO.File]::AppendAllText('prepared/runs','x'); [IO.File]::WriteAllText('prepared/product','old'); [Console]::Write('old'); [IO.File]::WriteAllText($env:QA_PREPARATION_READY,'ready'); while (-not [IO.File]::Exists($env:QA_PREPARATION_RELEASE)) { Start-Sleep -Milliseconds 10 }\n"
		updated = "[IO.Directory]::CreateDirectory('prepared') > $null; [IO.File]::AppendAllText('prepared/runs','x'); [IO.File]::WriteAllText('prepared/product','new'); [Console]::Write('new')\n"
		interpreter = []string{"powershell", "-NoProfile", "-NonInteractive", "-ExecutionPolicy", "Bypass", "-File"}
	}
	t.Setenv("QA_PREPARATION_TOOL", tool)
	if err := os.WriteFile(tool, []byte(old), 0700); err != nil {
		t.Fatal(err)
	}
	operation := qa.Operation{Kind: qa.OperationArgv, Argv: append(append([]string{}, interpreter...), tool)}
	switch invocation {
	case "SHELL":
		operation = qa.Operation{Kind: qa.OperationShell, Command: commandfixture.Shell(`"$QA_PREPARATION_TOOL"`, `& powershell -NoProfile -NonInteractive -ExecutionPolicy Bypass -File $env:QA_PREPARATION_TOOL`)}
	case "SCRIPT_EXECUTABLE":
		script := filepath.Join(directory, "invoke.sh")
		body := "#!/bin/sh\n\"$QA_PREPARATION_TOOL\"\n"
		if runtime.GOOS == "windows" {
			script = filepath.Join(directory, "invoke.cmd")
			body = "@powershell -NoProfile -NonInteractive -ExecutionPolicy Bypass -File \"%QA_PREPARATION_TOOL%\"\r\n"
		}
		if err := os.WriteFile(script, []byte(body), 0700); err != nil {
			t.Fatal(err)
		}
		operation = qa.Operation{Kind: qa.OperationArgv, Argv: []string{script}}
		if runtime.GOOS == "windows" {
			operation.Argv = []string{"cmd.exe", "/D", "/S", "/C", `"` + script + `"`}
		}
	}
	d, _ := nativeQACheckDriver(t, func(m *qa.AcceptanceManifest) {
		m.SharedSteps = []qa.SharedStep{{ID: "prepare", Procedure: "Prepare the product using the configured external tool", Artifacts: []string{"prepared"}, Operations: []qa.Operation{operation}}}
		for index := range m.Cases {
			m.Cases[index].SharedSteps = []string{"prepare"}
			m.Cases[index].Operations = []qa.Operation{{Kind: qa.OperationShell, Command: commandfixture.Shell("cat prepared/product", "[Console]::Write([IO.File]::ReadAllText('prepared/product'))")}}
		}
	})
	changed := make(chan error, 1)
	go func() {
		for {
			if _, err := os.Stat(ready); err == nil {
				break
			} else if !os.IsNotExist(err) {
				changed <- err
				return
			}
			time.Sleep(10 * time.Millisecond)
		}
		if err := os.WriteFile(tool, []byte(updated), 0700); err != nil {
			changed <- err
			return
		}
		changed <- os.WriteFile(release, []byte("continue"), 0600)
	}()
	_, input := awaitQAInput(t, d, func(in workflow.ValidationInput) bool { return len(in.ExecutionFacts) == 2 })
	if err := <-changed; err != nil {
		t.Fatal(err)
	}
	seen := map[string]bool{}
	for _, fact := range input.ExecutionFacts {
		preparation := fact.Operations[0]
		if preparation.Evidence.PreparationInput != "" || preparation.Evidence.PreparationSourceAction != "" || preparation.Evidence.ExitCode != 0 || seen[preparation.ActionID] {
			t.Fatalf("external inputs reused an old job: %+v", preparation)
		}
		seen[preparation.ActionID] = true
	}
	first, second := input.ExecutionFacts[0].Operations[0], input.ExecutionFacts[1].Operations[0]
	if first.Evidence.StdoutText != "old" || second.Evidence.StdoutText != "new" {
		t.Fatalf("changed external contents were not actually executed: %q %q", first.Evidence.StdoutText, second.Evidence.StdoutText)
	}
	root := first.Parameters.QA.WorkspaceRoot
	product, err := os.ReadFile(filepath.Join(root, "prepared", "product"))
	if err != nil || string(product) != "new" {
		t.Fatal("changed external input did not produce the current product", string(product), err)
	}
	runs, err := os.ReadFile(filepath.Join(root, "prepared", "runs"))
	if err != nil || string(runs) != "xx" {
		t.Fatal("each preparation was not executed exactly once", string(runs), err)
	}
	if input.ExecutionFacts[1].Operations[1].Evidence.StdoutText != "new" {
		t.Fatal("case did not consume the changed preparation product")
	}
	d.reopen()
	_, restored := awaitQAInput(t, d, func(in workflow.ValidationInput) bool { return len(in.ExecutionFacts) == 2 })
	if !reflect.DeepEqual(input.ExecutionFacts, restored.ExecutionFacts) {
		t.Fatal("recovery changed original non-reusable preparation receipts")
	}
	runs, _ = os.ReadFile(filepath.Join(root, "prepared", "runs"))
	if string(runs) != "xx" {
		t.Fatal("recovery repeated a completed preparation", string(runs))
	}
}

func TestQACommandCheckpointExecutesEveryBoundCase(t *testing.T) {
	requireEndToEnd(t)
	t.Parallel()
	d, _ := nativeQACheckDriver(t, func(m *qa.AcceptanceManifest) {
		for index := range m.Cases {
			m.Cases[index].Operations = nil
			m.Cases[index].PublicEntry = "platform command fixture"
			m.Cases[index].Steps = "Print this case's fixed streams and exit, and append its private invocation proof"
		}
		m.Cases[0].Oracle = "stdout alpha, stderr one, exit zero"
		m.Cases[1].Oracle = "stdout beta, stderr two, exit seven"
	})
	action, input := awaitQAInput(t, d, func(in workflow.ValidationInput) bool { return len(in.CommandCases) == 2 })
	commands := []numberedCall{}
	for _, id := range input.CommandCases {
		command := commandfixture.Shell(`printf alpha; printf one >&2; printf x >> "$FORMAL_GATES_QA_OUTPUT_DIR/executed"`, `[Console]::Write('alpha'); [Console]::Error.Write('one'); [IO.File]::AppendAllText(($env:FORMAL_GATES_QA_OUTPUT_DIR+'/executed'),'x')`)
		if id == "invalid" {
			command = commandfixture.Shell(`printf beta; printf two >&2; printf y >> "$FORMAL_GATES_QA_OUTPUT_DIR/executed"; exit 7`, `[Console]::Write('beta'); [Console]::Error.Write('two'); [IO.File]::AppendAllText(($env:FORMAL_GATES_QA_OUTPUT_DIR+'/executed'),'y'); exit 7`)
		}
		commands = append(commands, numberedCall{Case: approvedCase(id, input.Manifest), Operations: []qa.Operation{{Kind: qa.OperationShell, Command: command}}})
	}
	body, _ := json.Marshal(map[string]any{"commands": commands})
	event, err := worker.DecodeResultWithFacts(workflow.WorkerInput{InputCodec: workflow.WorkerInputCodec, OutputCodec: worker.OutputCodec, Handler: input.Handler, Provider: d.host(), Pending: d.run.PendingActions[action], Validation: &input}, d.eventID(), body, "original-two-case-commands", nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	d.receipt(action)
	original, err := fixtureExecution(t, d.f, action)
	if err != nil {
		t.Fatal(err)
	}
	message, err := d.f.QueueWorkerMessage(1, "Compare the original stdout and stderr independently.")
	if err != nil {
		t.Fatal(err)
	}
	var comparison workflow.ExecutionOperation
	d.f.dependencies.NativeStartVerifier = func(provider, directory string, _ workflow.NativeHandle, _ []byte) (string, error) {
		for _, operation := range []workflow.ExecutionOperation{original, comparison} {
			if directory == operation.Directory && provider == fixtureNativeRequest(t, operation)["provider"] {
				return operation.Ref.ExecutionID, nil
			}
		}
		return "", fmt.Errorf("different native invocation %s at %s", provider, directory)
	}
	if result := d.submit(event); result.Status != "ACCEPTED" {
		t.Fatal("dual command binding rejected", result)
	}
	state := driverState(t, d)
	checkpoints := state.RecoverableResults[action]
	if len(checkpoints) != 1 || len(checkpoints[0].Validation.QACommands) != 2 {
		t.Fatal("complete submission did not retain both operations in one checkpoint")
	}
	if _, ready := state.WorkerInput(action, d.f.definition); ready {
		t.Fatal("comparison was issued before its command receipts")
	}
	if got, err := d.f.dependencies.PendingNativeMessage(original.Directory, original.Ref.ExecutionID, false); err != nil || got != nil {
		t.Fatal("passive poll after the accepted checkpoint interrupted its native turn or claimed another message", got, err)
	}
	if actual := driverState(t, d).TaskMessages[message.ID]; !reflect.DeepEqual(actual, message) {
		t.Fatal("passive poll changed the queued message before the original turn ended", actual)
	}
	if _, err := d.f.dependencies.PendingNativeMessage(original.Directory, "other-native-recipient", false); err == nil {
		t.Fatal("another native recipient entered the original polling boundary")
	}
	if _, err := d.f.dependencies.NativeTaskMessages(original.Directory, original.Ref.ExecutionID, 1); err == nil {
		t.Fatal("the closing execution retained explicit access to new messages")
	}
	d.submit(fixtureExecutionFact(t, d.f, original, workflow.ExecutionEnded, workflow.ExecutionCompleted, string(d.eventID())))
	if _, err := d.f.dependencies.PendingNativeMessage(original.Directory, original.Ref.ExecutionID, false); err == nil {
		t.Fatal("the ended execution remained a native message recipient")
	}
	d.reopen()
	resumedAction, completed := awaitQAInput(t, d, func(in workflow.ValidationInput) bool {
		return len(in.ExecutionFacts) == 2
	})
	d.receipt(resumedAction)
	comparison, err = fixtureExecution(t, d.f, resumedAction)
	if err != nil {
		t.Fatal(err)
	}
	got, err := d.f.dependencies.PendingNativeMessage(comparison.Directory, comparison.Ref.ExecutionID, false)
	if err != nil || got == nil || got.ID != message.ID || got.Text != message.Text || got.Execution != comparison.Ref || comparison.Ref == original.Ref || comparison.Ref.AttemptID != original.Ref.AttemptID {
		t.Fatal("the resumed comparison did not claim the original message", got, err)
	}
	if replay, err := d.f.dependencies.PendingNativeMessage(comparison.Directory, comparison.Ref.ExecutionID, false); err != nil || replay != nil {
		t.Fatal("the resumed comparison claimed the original message twice", replay, err)
	}
	if len(completed.CommandCases) != 0 {
		t.Fatalf("approved invocation still missing: %v", completed.CommandCases)
	}
	seen := map[string]bool{}
	for _, fact := range completed.ExecutionFacts {
		op := fact.Operations[0]
		if seen[op.ActionID] {
			t.Fatal("different cases share an execution identity")
		}
		seen[op.ActionID] = true
		out, stderr, exit := "alpha", "one", 0
		if fact.CaseID == "invalid" {
			out, stderr, exit = "beta", "two", 7
		}
		if op.Evidence.StdoutText != out || op.Evidence.StderrText != stderr || op.Evidence.ExitCode != exit {
			t.Fatal("case lost its own actual streams or exit", op.Evidence)
		}
	}
	before, _ := d.f.engine.Load()
	d.submit(event)
	after, _ := d.f.engine.Load()
	if !reflect.DeepEqual(before, after) {
		t.Fatal("command event replay changed completed native effects")
	}
	d.reopen()
	_, recovered := awaitQAInput(t, d, func(in workflow.ValidationInput) bool { return len(in.ExecutionFacts) == 2 })
	if !reflect.DeepEqual(completed.ExecutionFacts, recovered.ExecutionFacts) {
		t.Fatal("recovery changed either original execution")
	}
	for _, fact := range recovered.ExecutionFacts {
		var request struct {
			Environment map[string]string `json:"environment"`
		}
		if err := readCheckDocument(filepath.Join(fact.Operations[0].Evidence.Directory, "request.json"), &request); err != nil {
			t.Fatal(err)
		}
		data, err := os.ReadFile(filepath.Join(request.Environment["FORMAL_GATES_QA_OUTPUT_DIR"], "executed"))
		if err != nil || len(data) != 1 {
			t.Fatal("replay or recovery repeated a case command", string(data), err)
		}
	}
}

func TestQACommandRepairRetainsOtherComparisonsAndGate(t *testing.T) {
	requireEndToEnd(t)
	t.Run("procedure not reached", func(t *testing.T) {
		badCommand := commandfixture.Shell("printf 'test invocation exited before calling git' >&2; exit 19", "[Console]::Error.Write('test invocation exited before calling git'); exit 19")
		testQACommandRepairRetainsOtherComparisonsAndGate(t, qa.Operation{Kind: qa.OperationShell, Command: badCommand}, 19, "", "before calling git")
	})
	t.Run("executable not produced", func(t *testing.T) {
		operation := qa.Operation{Kind: qa.OperationArgv, Argv: []string{filepath.FromSlash("./qa-invocation-not-produced")}}
		testQACommandRepairRetainsOtherComparisonsAndGate(t, operation, 127, "qa-invocation-not-produced", "")
	})
}

func testQACommandRepairRetainsOtherComparisonsAndGate(t *testing.T, badCommand qa.Operation, exitCode int, startError, stderr string) {
	t.Helper()
	gitCommand := commandfixture.Shell("git rev-parse --is-inside-work-tree", "git rev-parse --is-inside-work-tree")
	const badCase = "invalid"
	root := t.TempDir()
	config := filepath.Join(root, ".gates", "config.json")
	if err := os.MkdirAll(filepath.Dir(config), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(config, []byte(`{"qaCapacity":1}`), 0600); err != nil {
		t.Fatal(err)
	}
	d, manifest := nativeQACheckDriverAt(t, root, func(m *qa.AcceptanceManifest) {
		m.SharedSteps = []qa.SharedStep{{ID: "prepare", Procedure: "Verify the Git working tree before checking the public command"}}
		m.Cases[0].SharedSteps = []string{"prepare"}
		for i := range m.Cases {
			m.Cases[i].Operations = []qa.Operation{{Kind: qa.OperationShell, Command: gitCommand}}
			if m.Cases[i].CaseID == badCase {
				m.Cases[i].Operations = nil
			}
			m.Cases[i].PublicEntry = "git rev-parse --is-inside-work-tree"
			m.Cases[i].Steps = "Run the candidate Git command from its working tree"
			m.Cases[i].Oracle = "The command prints true and exits zero"
		}
	}, "quality")
	action, input := awaitQAInput(t, d, func(in workflow.ValidationInput) bool { return len(in.CommandCases) != 0 })
	if !slices.Equal(input.CommandSources, []string{"case:" + badCase, "shared:prepare"}) {
		t.Fatal("expected the authored invocation and the independent preparation", input.CommandSources)
	}
	if driverState(t, d).Settings.Values.QACapacity != 1 {
		t.Fatal("test does not enforce the configured one-worker QA capacity")
	}
	submit := func(id string, raw []byte, end bool) workflow.Event {
		t.Helper()
		d.receipt(id)
		operation, err := fixtureExecution(t, d.f, id)
		if err != nil {
			t.Fatal(err)
		}
		issued, ok := driverState(t, d).WorkerInput(id, d.f.definition)
		if !ok {
			t.Fatal("missing authorized input for", id)
		}
		event, err := worker.DecodeResultWithFacts(issued, d.eventID(), raw, definition.Digest(raw), nil, nil)
		if err != nil {
			t.Fatal(err)
		}
		event.Result.Execution = operation.Ref
		if accepted := d.submit(event); accepted.Status != "ACCEPTED" && accepted.Status != "STAGED" {
			t.Fatal("comparison or invocation was not accepted", accepted)
		}
		if end {
			d.submit(fixtureExecutionFact(t, d.f, operation, workflow.ExecutionEnded, workflow.ExecutionCompleted, string(d.eventID())))
		}
		return event
	}
	body, _ := json.Marshal(map[string]any{"commands": []numberedCall{{Case: 2, Operations: []qa.Operation{badCommand}}, {SharedStep: 1, Operations: []qa.Operation{{Kind: qa.OperationShell, Command: gitCommand}}}}})
	submit(action, body, true)
	action, comparison := awaitQAInput(t, d, func(in workflow.ValidationInput) bool { return len(in.ExecutionFacts) == 2 })
	if len(comparison.ExecutionFacts) != 2 {
		t.Fatalf("comparison lost the original defective invocation: %+v", comparison.ExecutionFacts)
	}
	gate, gateInput := d.gateAction("quality")
	d.business(gate, workflow.ValidationResult{Binding: gateInput.Binding, Status: "PASS"})
	d.drive()
	judgments := worker.ExecutionJudgments{}
	judgments.InterruptionReason = "Only the completed comparison and the exact defective invocation are known."
	var bad, good workflow.ExecutionOperationFact
	for _, fact := range comparison.ExecutionFacts {
		op := fact.Operations[len(fact.Operations)-1]
		if fact.CaseID == badCase {
			if (startError == "") != fact.Comparable() {
				t.Fatal("the original receipt has the wrong comparison eligibility", op.Evidence)
			}
			bad = op
			judgments.CommandIssues = []worker.QACommandIssue{{Case: 2, Operation: 1, Reason: "The test command did not reach its approved Git invocation"}}
		} else {
			good = op
			judgments.Records = []worker.Observation{{Case: 1, Result: qa.ExecutedPass, Comparison: "The original Git invocation prints true and exits zero"}}
		}
	}
	if bad.Evidence.ExitCode != exitCode || !strings.Contains(bad.Evidence.StderrText, stderr) || (startError == "") != (bad.Evidence.Error == "") || !strings.Contains(bad.Evidence.Error, startError) || good.Evidence.ExitCode != 0 || strings.TrimSpace(good.Evidence.StdoutText) != "true" {
		t.Fatal("missing real check evidence", good.Evidence, bad.Evidence)
	}
	d.receipt(action)
	issued, _ := driverState(t, d).WorkerInput(action, d.f.definition)
	if startError != "" {
		for _, verdict := range []qa.ExecutionStatus{qa.ExecutedPass, qa.ExecutedFail} {
			compared := judgments
			compared.CommandIssues = nil
			compared.Records = append(slices.Clone(judgments.Records), worker.Observation{Case: 2, Result: verdict, Comparison: "The executable could not start"})
			raw, err := json.Marshal(compared)
			if err != nil {
				t.Fatal(err)
			}
			if _, err := worker.DecodeSubmission(issued, raw, nil, nil); err == nil || !strings.Contains(err.Error(), "用例 2 的 canCompare 为 false，不能对照") {
				t.Fatalf("startup failure supplied a comparison verdict %q: %v", verdict, err)
			}
		}
	}
	for _, empty := range []string{`{"records":[],"interruptionReason":"test command failed"}`, `{"interruptionReason":"test command failed"}`} {
		if _, err := worker.DecodeSubmission(issued, []byte(empty), nil, nil); err == nil {
			t.Fatal("new comparison can discard available facts", empty)
		}
	}
	for _, offset := range []int{0, 1} {
		wrong := judgments
		wrong.CommandIssues = slices.Clone(judgments.CommandIssues)
		wrong.CommandIssues[0].Case = 1
		if offset != 0 {
			wrong.CommandIssues[0] = judgments.CommandIssues[0]
			wrong.CommandIssues[0].Operation = 2
		}
		raw, _ := json.Marshal(wrong)
		if _, err := worker.DecodeSubmission(issued, raw, nil, nil); err == nil {
			t.Fatal("a different case/operation was accepted")
		}
	}
	frozen := judgments
	frozen.Records = []worker.Observation{}
	for _, operation := range []int{1, 2} {
		frozen.CommandIssues = []worker.QACommandIssue{{Case: 1, Operation: operation, Reason: "A shared or frozen command would need its original approval"}}
		raw, _ := json.Marshal(frozen)
		if _, err := worker.DecodeSubmission(issued, raw, nil, nil); err == nil || !strings.Contains(err.Error(), "commandIssues 第 1 项（原编号 1）：只能报告 canRepairInvocation 为 true 的操作") {
			t.Fatal("a shared or frozen approved command entered automatic recipe repair", err)
		}
	}
	body, _ = json.Marshal(judgments)
	report := submit(action, body, true)
	d.reopen()
	d.drive()
	id, design := d.action(definition.HandlerQADesign)
	if len(design.CommandCases) != 1 || design.CommandCases[0] != badCase || design.Binding.QACommandIssue != bad.ActionID || len(design.ExecutionFacts) != 1 || !reflect.DeepEqual(design.ExecutionFacts[0].Operations[0], bad) || design.Manifest.Version() != manifest.Version() {
		t.Fatal("repair did not bind only the defective invocation", design)
	}
	state := driverState(t, d)
	designInput, ok := state.WorkerInput(id, d.f.definition)
	if !ok || design.Workspace == nil || design.Workspace.Role != "blackbox-design" || design.Workspace.ID == comparison.Binding.WorkspaceID {
		t.Fatal("repair received access to the implementation candidate", design.Workspace)
	}
	correction, err := readWorkerMaterial(d.run.WorkerMaterials[id])
	if err != nil {
		t.Fatal(err)
	}
	repairSections, err := worker.ContextSections(correction.Input)
	if err != nil || repairSections["candidateFiles"] != nil {
		t.Fatal("command correction received delivery files", err)
	}
	readOnly, err := worker.ReadOnly(designInput)
	sections, contextErr := worker.ContextSections(designInput)
	if err != nil || !readOnly || contextErr != nil || len(sections["calls"]) != 1 || len(sections["facts"]) != 2 {
		t.Fatal("repair did not receive the original read-only case and receipt scope", sections, err, contextErr)
	}
	if _, err := worker.DecodeSubmission(designInput, []byte(`{"cases":[{"case":1,"oracle":"override the approved behavior"}]}`), nil, nil); err == nil || !strings.Contains(err.Error(), "cases：这里没有这个字段") {
		t.Fatal("scoped repair can submit edits to the approved manifest", err)
	}
	wave := d.run.Validation.Waves[len(d.run.Validation.Waves)-1]
	previous := wave.Targets[comparison.Binding.Task.String()]
	if previous.Execution == nil || len(previous.Execution.Records) == 0 || slices.Contains(previous.Execution.Binding.ActualCaseIDs, badCase) {
		t.Fatal("the valid comparison was not saved before correction", previous.Execution)
	}
	originalGate := state.Results[gate]
	originalReceipt := state.HostActionReceipts[good.ActionID]
	repair := []byte(`{"commands":[{"case":2,"operations":[{"kind":"ARGV","argv":["git","rev-parse","--is-inside-work-tree"]}]}]}`)
	submit(id, repair, true)
	d.reopen()
	remaining, finalInput := awaitQAInput(t, d, func(in workflow.ValidationInput) bool { return slices.Equal(in.PendingCases, []string{badCase}) })
	newIndex := slices.IndexFunc(finalInput.ExecutionFacts, func(fact workflow.ExecutionFact) bool { return fact.CaseID == badCase })
	if remaining == action || finalInput.Binding != comparison.Binding || newIndex < 0 || !reflect.DeepEqual(finalInput.Completed, previous.Execution.Records) {
		t.Fatal("resumed comparison lost its original partition", finalInput)
	}
	newFact := finalInput.ExecutionFacts[newIndex].Operations[0]
	originalTool, _ := workflow.ExecutionIdentities(comparison.ExecutionFacts)
	newTool, _ := workflow.ExecutionIdentities(finalInput.ExecutionFacts)
	if newFact.ActionID == bad.ActionID || newTool == originalTool || strings.TrimSpace(newFact.Evidence.StdoutText) != "true" {
		t.Fatal("replacement did not produce independent real evidence", newFact)
	}
	late := report
	late.ID = d.eventID()
	late.Result = new(workflow.WorkerResultPayload)
	*late.Result = *report.Result
	late.Result.PayloadDigest = "different late report from the original invocation"
	d.submit(late)
	if current, ok := driverState(t, d).WorkerInput(remaining, d.f.definition); !ok || !reflect.DeepEqual(current.Validation.Completed, previous.Execution.Records) {
		t.Fatal("late old invocation altered the new business obligation")
	}
	submit(remaining, []byte(`{"records":[{"case":2,"result":"EXECUTED_PASS","comparison":"The corrected original Git invocation prints true and exits zero"}]}`), true)
	d.drive()
	before := driverState(t, d)
	d.submit(report)
	after := driverState(t, d)
	wave = d.run.Validation.Waves[len(d.run.Validation.Waves)-1]
	target := wave.Targets[comparison.Binding.Task.String()]
	if wave.Status != "COMPLETE" || wave.Candidate.Identity != comparison.Binding.Candidate || target.Status != "PASS" || len(target.Execution.Binding.ActualCaseIDs) != 2 ||
		!reflect.DeepEqual(after.HostActionReceipts, before.HostActionReceipts) || !reflect.DeepEqual(after.Results[gate], originalGate) || !reflect.DeepEqual(after.HostActionReceipts[good.ActionID], originalReceipt) {
		t.Fatal("successful correction or replay changed unrelated checks, gate, or candidate", wave.Status, target.Status)
	}
}

func TestWhiteboxRecipeFreezesTestMaterialAndRetainsNativeExecution(t *testing.T) {
	requireEndToEnd(t)
	t.Parallel()
	python := nativePython(t)
	root := t.TempDir()
	base := snapshotRepoCommits(t, root)[0]
	d := nativeMasterAt(t, root, base, nil)
	d.reviewPass(commandPlan())

	d.confirmRoute(routeDecisionForGates([]string{"whitebox"}))
	d.drive()
	development, di := d.action("engine.development.batch.v6")
	d.business(development, workflow.ValidationResult{Binding: di.Binding, Status: "PASS", Development: batchEvidence(di)})
	d.drive()
	design, qi := d.action("engine.qa.design.v6")
	body := "import os\nimport subprocess\nimport unittest\ncommand = [os.environ['COMSPEC'], '/D', '/S', '/C', r'.\\app.cmd'] if os.name == 'nt' else ['./app']\nclass Behavior(unittest.TestCase):\n    def test_normal(self):\n        self.assertEqual(subprocess.run(command + ['run', 'valid']).returncode, 0)\n    def test_invalid(self):\n        self.assertNotEqual(subprocess.run(command + ['run', 'invalid']).returncode, 0)\n"
	if err := os.WriteFile(filepath.Join(qi.Workspace.Path, "test_recipe.py"), []byte(body), 0600); err != nil {
		t.Fatal(err)
	}
	manifest := qi.Manifest
	for i, name := range []string{"test_normal", "test_invalid"} {
		id, scenario := "normal", "SUCCESS"
		if i == 1 {
			id, scenario = "invalid", "FAILURE"
		}
		manifest.Cases = append(manifest.Cases, qa.AcceptanceCase{CaseID: id, Scenario: scenario, Files: []string{"test_recipe.py"}, Oracle: "Python unittest runs one test, passes its assertion and reports OK", Operations: []qa.Operation{{Kind: qa.OperationArgv, Argv: []string{python, "-m", "unittest", "test_recipe.Behavior." + name}}}})
		manifest.Edges = append(manifest.Edges, qa.CoverageEdge{SourceID: "REQ-001", PointID: "AC-001", CaseID: id})
	}
	paths, err := vcs.New(qi.Workspace.Path, nil).ChangedPaths()
	if err != nil {
		t.Fatal(err)
	}
	d.business(design, workflow.ValidationResult{Binding: qi.Binding, Status: "PASS", Manifest: &manifest, Development: &workflow.DevelopmentEvidence{Paths: paths}})
	d.drive()
	review, ri := d.action("engine.qa.review.rationale.v2")
	approved := approvedReview(manifest)
	d.business(review, workflow.ValidationResult{Binding: ri.Binding, Status: "PASS", Review: &approved})
	_, input := awaitQAInput(t, d, func(in workflow.ValidationInput) bool { return len(in.ExecutionFacts) == 2 })
	if len(input.Manifest.Cases) != 2 || d.run.Validation.Sets[qa.ReviewWhitebox].Status != "FROZEN" {
		t.Fatal("whitebox recipe did not freeze its complete test set")
	}
	candidate := d.run.Validation.Candidate.Identity
	actual, err := (vcs.ExecRunner{}).RunRaw(root, "git", nil, "show", candidate+":test_recipe.py")
	if err != nil || string(actual) != body {
		t.Fatal("candidate omitted or changed approved Python test material", err)
	}
	for _, fact := range input.ExecutionFacts {
		if len(fact.Operations) != 1 {
			t.Fatal("recipe invoked extra operations")
		}
		evidence := fact.Operations[0].Evidence
		if evidence.ExitCode != 0 || evidence.GoResult != "" || !strings.Contains(evidence.StderrText, "Ran 1 test") || !strings.Contains(evidence.StderrText, "OK") {
			t.Fatal("Python test did not actually run and pass", evidence)
		}
	}
	d.reopen()
	_, restored := awaitQAInput(t, d, func(in workflow.ValidationInput) bool { return len(in.ExecutionFacts) == 2 })
	if !reflect.DeepEqual(input.ExecutionFacts, restored.ExecutionFacts) {
		t.Fatal("recovery changed or repeated the original recipe execution")
	}
}

// The shared invocation checkpoint binds only missing invocations before native
// execution, and same-source commands run there in order without folding.
func TestSharedInvocationCheckpointExecutesApprovedPrefixAndDeclaredCase(t *testing.T) {
	requireEndToEnd(t)
	t.Parallel()
	readProducts := commandfixture.Shell("cat prepared-input prepared-marker", "[Console]::Write([IO.File]::ReadAllText('prepared-input')+[IO.File]::ReadAllText('prepared-marker'))")
	writeMarker := commandfixture.Shell("printf checked > prepared-marker", "[IO.File]::WriteAllText('prepared-marker','checked')")
	writeReady := commandfixture.Shell("printf ready > prepared-input", "[IO.File]::WriteAllText('prepared-input','ready')")
	for _, scenario := range []struct{ name, first, second string }{
		{"same-source duplicate commands are not folded", writeReady, writeReady},
		{"same-source commands run in order", commandfixture.Shell("printf re > prepared-input", "[IO.File]::WriteAllText('prepared-input','re')"), commandfixture.Shell("sleep 0.1; printf ady >> prepared-input", "Start-Sleep -Milliseconds 100; [IO.File]::AppendAllText('prepared-input','ady')")},
	} {
		t.Run(scenario.name, func(t *testing.T) {
			d, manifest := nativeQACheckDriverAt(t, testkit.ShortRoot(t), func(m *qa.AcceptanceManifest) {
				m.SharedSteps = []qa.SharedStep{{ID: "prepare-input", Procedure: "Create prepared-input with exact content ready", Artifacts: []string{"prepared-input"}}, {ID: "prepare-marker", Procedure: "Create prepared-marker with content checked", Artifacts: []string{"prepared-marker"}}}
				for i := range m.Cases {
					m.Cases[i].SharedSteps = []string{"prepare-input", "prepare-marker"}
					m.Cases[i].PublicEntry = "cat prepared-input prepared-marker"
					m.Cases[i].Preconditions = "shared input and marker are present"
					m.Cases[i].Steps = "read the input and marker"
					m.Cases[i].Oracle = "stdout is readychecked and exit zero"
				}
				m.Cases[0].Operations = []qa.Operation{{Kind: qa.OperationShell, Command: readProducts}}
				m.Cases[1].Operations = nil
			})
			action, input := awaitQAInput(t, d, func(in workflow.ValidationInput) bool { return len(in.CommandCases) > 0 })
			if !reflect.DeepEqual(input.CommandSources, []string{"shared:prepare-input", "shared:prepare-marker", "case:invalid"}) {
				t.Fatalf("wrong missing source identities: %+v", input)
			}
			raw, err := json.Marshal(map[string]any{"commands": []numberedCall{
				{SharedStep: 2, Operations: []qa.Operation{{Kind: qa.OperationShell, Command: writeMarker}}},
				{Case: 2, Operations: []qa.Operation{{Kind: qa.OperationShell, Command: readProducts}}},
			}})
			if err != nil {
				t.Fatal(err)
			}
			issued := workflow.WorkerInput{InputCodec: workflow.WorkerInputCodec, OutputCodec: worker.OutputCodec, Handler: input.Handler, Provider: d.host(), Pending: d.run.PendingActions[action], Validation: &input}
			event, err := worker.DecodeResultWithFacts(issued, d.eventID(), raw, "actual-source-bound-invocations", nil, nil)
			if err != nil {
				t.Fatal(err)
			}
			if event.Result.Validation.QACommands[0].Source != "shared:prepare-marker" || event.Result.Validation.QACommands[1].Source != "" {
				t.Fatal("program did not bind missing invocation source")
			}
			d.receipt(action)
			if accepted := d.submit(event); accepted.Status != "ACCEPTED" {
				t.Fatalf("checkpoint rejected %+v", accepted)
			}
			d.reopen()
			resumedAction, remaining := awaitQAInput(t, d, func(in workflow.ValidationInput) bool {
				return len(in.CommandCases) < 3
			})
			if resumedAction != action || remaining.Binding != input.Binding || len(remaining.ExecutionFacts) != 0 || !slices.Equal(remaining.CommandSources, []string{"shared:prepare-input"}) {
				t.Fatal("recovery renewed completed bindings or skipped the missing preparation", remaining.CommandSources)
			}
			issued.Pending, issued.Validation = d.run.PendingActions[action], &remaining
			raw, err = json.Marshal(map[string]any{"commands": []numberedCall{
				{SharedStep: 1, Operations: []qa.Operation{{Kind: qa.OperationShell, Command: scenario.first}, {Kind: qa.OperationShell, Command: scenario.second}}},
			}})
			if err != nil {
				t.Fatal(err)
			}
			event, err = worker.DecodeResultWithFacts(issued, d.eventID(), raw, "remaining-source-bound-invocations", nil, nil)
			if err != nil {
				t.Fatal(err)
			}
			d.receipt(action)
			if accepted := d.submit(event); accepted.Status != "ACCEPTED" {
				t.Fatalf("remaining checkpoint rejected %+v", accepted)
			}
			_, done := awaitQAInput(t, d, func(in workflow.ValidationInput) bool {
				return len(in.CommandCases) == 0 && len(in.ExecutionFacts) == 2
			})
			if !reflect.DeepEqual(d.run.Validation.Sets[qa.ReviewBlackbox].Manifest.SharedSteps, manifest.SharedSteps) {
				t.Fatal("frozen shared procedures were changed")
			}
			for _, fact := range done.ExecutionFacts {
				if len(fact.Operations) != 4 {
					t.Fatalf("prefix incomplete %+v", fact)
				}
				for i, source := range []string{"shared:prepare-input", "shared:prepare-input", "shared:prepare-marker", "case:" + fact.CaseID} {
					p := fact.Operations[i].Parameters
					if p.QA.Source != source || p.QA.Ordinal != i {
						t.Fatalf("source/order lost %+v", p.QA)
					}
				}
				last := fact.Operations[3]
				if last.Evidence.ExitCode != 0 || last.Evidence.StdoutText != "readychecked" || last.Evidence.StderrText != "" {
					t.Fatalf("actual native invocation did not follow preparation %+v", last.Evidence)
				}
				if fact.CaseID == "normal" && !reflect.DeepEqual(last.Parameters.QA.Operation, manifest.Cases[0].Operations[0]) {
					t.Fatal("known case command was rewritten")
				}
			}
			issued.Pending, issued.Validation = d.run.PendingActions[action], &done
			raw = []byte(`{"records":[{"case":2,"result":"EXECUTED_PASS","comparison":"Both preparations preceded the recorded output readychecked with zero exit"},{"case":1,"result":"EXECUTED_PASS","comparison":"The complete native invocation output readychecked and exited zero"}]}`)
			event, err = worker.DecodeResultWithFacts(issued, d.eventID(), raw, "complete-source-bound-comparison", nil, nil)
			if err != nil {
				t.Fatal(err)
			}
			if accepted := d.submit(event); accepted.Status != "ACCEPTED" {
				t.Fatalf("complete comparison rejected %+v", accepted)
			}
			target := d.run.Validation.Waves[len(d.run.Validation.Waves)-1].Targets[done.Binding.Task.String()]
			if target.Status != "PASS" || target.Execution == nil {
				t.Fatal("complete comparison was not accepted as an execution result")
			}
		})
	}
}
