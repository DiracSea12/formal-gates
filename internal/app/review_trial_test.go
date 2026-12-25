package app

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"formal-gates/internal/engine/definition"
	"formal-gates/internal/engine/qa"
	"formal-gates/internal/engine/vcs"
	"formal-gates/internal/engine/worker"
	"formal-gates/internal/engine/workflow"
)

// trialProgram changes and prints files the way a command under trial may.
const trialProgram = `package main

import (
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
)

func check(err error) {
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
}

func main() {
	switch os.Args[1] {
	case "write":
		check(os.MkdirAll(filepath.Dir(os.Args[2]), 0755))
		check(os.WriteFile(os.Args[2], []byte(os.Args[3]), 0644))
	case "write-and-run":
		body, err := io.ReadAll(os.Stdin)
		check(err)
		check(os.WriteFile(os.Args[2], body, 0644))
		command := exec.Command(os.Args[3], os.Args[4:]...)
		command.Stdout, command.Stderr = os.Stdout, os.Stderr
		check(command.Run())
	case "remove":
		check(os.RemoveAll(os.Args[2]))
	case "read-only":
		check(os.Chmod(os.Args[2], 0444))
	case "print":
		body, err := os.ReadFile(os.Args[2])
		check(err)
		fmt.Print(string(body))
	case "long":
		fmt.Print("first line\n" + strings.Repeat("line\n", 20000) + "last line")
	}
}
`

type trialReply struct {
	Error      string
	Trial      int
	Operations []struct {
		ExitCode       int
		Stdout, Stderr string
		ChangedSources []string
	}
}

func (reply trialReply) last() (int, string, []string) {
	operation := reply.Operations[len(reply.Operations)-1]
	return operation.ExitCode, operation.Stdout, operation.ChangedSources
}

func argv(values ...string) map[string]any { return map[string]any{"kind": "ARGV", "argv": values} }

// buildTrialProgram returns the call of the program with the given arguments.
func buildTrialProgram(t *testing.T) func(...string) map[string]any {
	t.Helper()
	directory := t.TempDir()
	source, program := filepath.Join(directory, "main.go"), filepath.Join(directory, "change.exe")
	if err := os.WriteFile(source, []byte(trialProgram), 0600); err != nil {
		t.Fatal(err)
	}
	if output, err := exec.Command("go", "build", "-o", program, source).CombinedOutput(); err != nil {
		t.Fatal(err, string(output))
	}
	return func(arguments ...string) map[string]any { return argv(append([]string{program}, arguments...)...) }
}

// reviewOperation starts the execution issued for an action.
func reviewOperation(d *validationDriver, action string) workflow.ExecutionOperation {
	d.t.Helper()
	operation, err := fixtureExecution(d.t, d.f, action)
	if err != nil {
		d.t.Fatal(err)
	}
	d.receipt(action)
	if err := os.MkdirAll(operation.Directory, 0700); err != nil {
		d.t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(operation.Directory, "native-request.json"), operation.Request, 0600); err != nil {
		d.t.Fatal(err)
	}
	return operation
}

// runTrials calls trial on the installed tool server the way a host does.
func runTrials(d *validationDriver, operation workflow.ExecutionOperation, trials ...any) []trialReply {
	t := d.t
	t.Helper()
	wire, err := json.Marshal(map[string]any{"jsonrpc": "2.0", "id": 1, "method": "tools/call", "params": map[string]any{"name": "workspace", "arguments": map[string]any{"action": "trial", "trials": trials}}})
	if err != nil {
		t.Fatal(err)
	}
	limited, cancel := context.WithTimeout(t.Context(), 3*time.Minute)
	defer cancel()
	command := exec.CommandContext(limited, d.f.admission.LauncherPath, "harness", "native-tools", operation.Directory)
	var diagnostics bytes.Buffer
	command.Stderr = &diagnostics
	in, err := command.StdinPipe()
	if err != nil {
		t.Fatal(err)
	}
	out, err := command.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	if err := command.Start(); err != nil {
		t.Fatal(err)
	}
	if _, err := in.Write(append(wire, '\n')); err != nil {
		t.Fatal(err)
	}
	line, err := bufio.NewReader(out).ReadBytes('\n')
	if err != nil {
		t.Fatal(err, diagnostics.String())
	}
	_ = in.Close()
	if err := command.Wait(); err != nil {
		t.Fatal(err, diagnostics.String())
	}
	var reply struct {
		Result struct {
			Content []struct{ Text string }
		}
	}
	var replies []trialReply
	if err := json.Unmarshal(line, &reply); err != nil || len(reply.Result.Content) != 1 {
		t.Fatal(err, string(line))
	}
	if err := json.Unmarshal([]byte(reply.Result.Content[0].Text), &replies); err != nil || len(replies) != len(trials) {
		t.Fatal("not every case has its reply", err, string(line))
	}
	return replies
}

func written(number int, commands ...any) map[string]any {
	return map[string]any{"case": number, "commands": commands}
}

func withInput(operation map[string]any, body string) map[string]any {
	operation["stdin"] = body
	return operation
}

// reviewRejecting approves every issued place except the first of one group,
// which names the trial.
func reviewRejecting(t *testing.T, issued qa.AcceptanceManifest, rejected qa.ReviewGroup, trial int) string {
	t.Helper()
	fields := map[qa.ReviewGroup]string{qa.ReviewSource: "sourceDecisions", qa.ReviewPoint: "pointDecisions", qa.ReviewCase: "caseDecisions"}
	review := map[string][]any{}
	for group, field := range fields {
		for index := range issued.ReviewIDs(group) {
			row := map[string]any{"entry": index + 1, "status": "PASS", "reason": "detects the missing behavior"}
			if group == rejected && index == 0 {
				row = map[string]any{"entry": 1, "status": "FAIL", "reason": "the behavior is not shown", "basis": issued.Points[0].ObservableBehavior, "trial": trial,
					"evidence": "the trial ends otherwise", "deferralImpact": "the behavior stays unknown", "suggestedChange": "check the behavior itself"}
			}
			review[field] = append(review[field], row)
		}
	}
	body, err := json.Marshal(review)
	if err != nil {
		t.Fatal(err)
	}
	return string(body)
}

// recordTried settles the review from the submission and the facts of its trials.
func recordTried(d *validationDriver, id string, operation workflow.ExecutionOperation, submission string) {
	t := d.t
	t.Helper()
	material, err := readWorkerMaterial(operation.Material)
	if err != nil {
		t.Fatal(err)
	}
	journal, err := os.ReadFile(filepath.Join(filepath.Dir(operation.Directory), "tool-facts.jsonl"))
	if err != nil {
		t.Fatal(err)
	}
	var facts []worker.LocationFact
	for line := range bytes.Lines(journal) {
		var fact worker.LocationFact
		if err := json.Unmarshal(line, &fact); err != nil {
			t.Fatal(err)
		}
		facts = append(facts, fact)
	}
	event, err := worker.DecodeResultWithFacts(material.Input, d.eventID(), []byte(submission), "tried-review", nil, facts)
	if err != nil {
		t.Fatal(err)
	}
	d.business(id, *event.Result.Validation)
	d.drive()
}

// The candidate accepts two characters and more. The tests let through the
// first error and find the second.
const (
	acceptedInput = "package command\nfunc Valid(s string) bool { return len(s) > 1 }\n"
	missedError   = "package command\nfunc Valid(s string) bool { return len(s) != 0 }\n"
	foundError    = "package command\nfunc Valid(s string) bool { return true }\n"
)

var whiteboxTests = map[string]string{
	"app_test.go":    "package command\nimport \"testing\"\nfunc TestValid(t *testing.T) { if !Valid(\"ok\") { t.Fatal(\"valid input\") } }\n",
	"misuse_test.go": "package command\nimport \"testing\"\nfunc TestInvalid(t *testing.T) { if Valid(\"\") { t.Fatal(\"invalid input\") } }\n",
}

func whiteboxCases(manifest qa.AcceptanceManifest) qa.AcceptanceManifest {
	for _, row := range [][3]string{{"white-success", "SUCCESS", "app_test.go::TestValid"}, {"white-misuse", "MISUSE", "misuse_test.go::TestInvalid"}} {
		manifest.Cases = append(manifest.Cases, qa.AcceptanceCase{CaseID: row[0], Scenario: row[1], TestRef: row[2], Oracle: "specified input outcome"})
		manifest.Edges = append(manifest.Edges, qa.CoverageEdge{SourceID: "REQ-001", PointID: "AC-001", CaseID: row[0]})
	}
	return manifest
}

// writeWhiteboxTests puts the tests in the author's workspace.
func writeWhiteboxTests(t *testing.T, root string, tests map[string]string) *workflow.DevelopmentEvidence {
	t.Helper()
	for path, body := range tests {
		if err := os.WriteFile(filepath.Join(root, path), []byte(body), 0644); err != nil {
			t.Fatal(err)
		}
	}
	return &workflow.DevelopmentEvidence{Paths: slices.Sorted(maps.Keys(tests))}
}

// brokenImplementations runs the tests of the candidate, then the same tests on
// each error, and runs them once more on what the errors left.
func brokenImplementations(program func(...string) map[string]any) []any {
	broken := func(body string) map[string]any {
		return written(1, withInput(program("write-and-run", "app.go", "go", "test", "-count=1", "-v", "-buildvcs=false", "."), body))
	}
	return []any{map[string]any{"case": 1}, broken(missedError), broken(foundError), map[string]any{"case": 2}}
}

// submitMissedError has the uncovered source rejected on the error that the
// tests let through, and on no other trial.
func submitMissedError(d *validationDriver, operation workflow.ExecutionOperation, issued qa.AcceptanceManifest, replies []trialReply) string {
	t := d.t
	t.Helper()
	for index, want := range []struct {
		failed  bool
		changed []string
	}{{false, nil}, {false, []string{"app.go"}}, {true, []string{"app.go"}}, {false, nil}} {
		if code, stdout, changed := replies[index].last(); (code != 0) != want.failed || !slices.Equal(changed, want.changed) {
			t.Fatalf("trial %d ended with %d on %v: %s", index+1, code, changed, stdout)
		}
	}
	if _, stdout, _ := replies[1].last(); strings.Count(stdout, "--- PASS") != 2 {
		t.Fatal("the trial does not show the tests that ran", stdout)
	}
	server := toolServerWorker(t, d.f, operation)
	for _, other := range []int{0, 2} {
		server.rejected(t, reviewRejecting(t, issued, qa.ReviewSource, replies[other].Trial), "sourceDecisions 第 1 项", "证明不了")
	}
	submission := reviewRejecting(t, issued, qa.ReviewSource, replies[1].Trial)
	server.accepted(t, submission)
	return submission
}

// The error that the tests let through reaches the designer with the command,
// its input and the source it changed.
func TestReviewTrialsBreakTheImplementation(t *testing.T) {
	requireEndToEnd(t)
	root := t.TempDir()
	d := plannedValidationDriverAtVCS(t, root, "claude", nil, snapshotRepoCommits(t, root)[0], nil, commandPlan(), "whitebox", "quality")
	id, input := d.action(definition.HandlerDevelopmentBatch)
	if err := os.WriteFile(filepath.Join(input.Workspace.Path, "app.go"), []byte(acceptedInput), 0644); err != nil {
		t.Fatal(err)
	}
	d.business(id, workflow.ValidationResult{Binding: input.Binding, Status: "PASS", Development: batchEvidence(input)})
	d.drive()
	id, input = d.action(definition.HandlerQADesign)
	manifest := whiteboxCases(input.Manifest)
	d.business(id, workflow.ValidationResult{Binding: input.Binding, Status: "PASS", Manifest: &manifest, Development: writeWhiteboxTests(t, input.Workspace.Path, whiteboxTests)})
	d.drive()

	id, input = d.action(definition.HandlerQAReview)
	operation := reviewOperation(d, id)
	replies := runTrials(d, operation, brokenImplementations(buildTrialProgram(t))...)
	if body, err := os.ReadFile(filepath.Join(input.Workspace.Path, "app.go")); err != nil || string(body) != acceptedInput {
		t.Fatalf("the source is not restored: %q %v", body, err)
	}
	recordTried(d, id, operation, submitMissedError(d, operation, input.Manifest, replies))
	id, _ = d.action(definition.HandlerQADesign)
	context := issuedContext(d, id)
	for _, want := range []string{"write-and-run", "len(s) != 0", "changedSources"} {
		if !strings.Contains(context, want) {
			t.Fatalf("the designer does not read %q: %s", want, context)
		}
	}
}

// A reviewer tries several cases in one call. Each starts from the unchanged
// source of the review's own copy, and a case with commands passes only after
// its trial.
func TestReviewTrialsRunInTheirOwnCopy(t *testing.T) {
	requireEndToEnd(t)
	root := t.TempDir()
	d := plannedValidationDriverAtVCS(t, root, "claude", nil, snapshotRepoCommits(t, root)[0], nil, commandPlan(), "blackbox", "quality")
	id, input := d.action(definition.HandlerQADesign)
	design := *input.Workspace
	manifest := simpleManifest(input)
	manifest.Cases[0].Operations = []qa.Operation{{Kind: qa.OperationArgv, Argv: []string{"git", "no-such-command"}}}
	manifest.Cases[1].Operations = []qa.Operation{{Kind: qa.OperationArgv, Argv: []string{"git", "--version"}}}
	d.business(id, workflow.ValidationResult{Binding: input.Binding, Status: "PASS", Manifest: &manifest})
	d.drive()
	id, input = d.action(definition.HandlerQAReview)
	operation := reviewOperation(d, id)
	d.drive()
	revision := d.run.Revision
	if err := os.WriteFile(filepath.Join(root, "unfinished.go"), []byte("package main\n"), 0600); err != nil {
		t.Fatal(err)
	}

	program := buildTrialProgram(t)
	replies := runTrials(d, operation,
		written(1, argv("git", "show", "HEAD:app.go"), program("print", "app.go")),
		map[string]any{"case": 1},
		written(1, program("write", "left.txt", "left"), program("write", "app.go", "changed"), program("print", "app.go")),
		written(1, program("write-and-run", "app.go", "git", "-c", "user.name=fixture", "-c", "user.email=fixture@example.invalid", "commit", "-qam", "changed")),
		written(1, program("print", "app.go")),
		written(1, program("print", "left.txt")),
		written(1, program("print", "unfinished.go")),
		written(1, program("long")),
		map[string]any{"case": 9})
	source := replies[0].Operations[0].Stdout
	if _, stdout, changed := replies[0].last(); !strings.Contains(source, "func main") || stdout != source || len(changed) != 0 {
		t.Fatal("the copy is not the reviewed source", replies[0])
	}
	if code, _, _ := replies[1].last(); code == 0 {
		t.Fatal("a missing command ran", replies[1])
	}
	if _, _, changed := replies[2].last(); len(replies[2].Operations) != 2 || !slices.Equal(changed, []string{"app.go"}) {
		t.Fatal("the trial did not stop at the changed source", replies[2])
	}
	if code, _, _ := replies[3].last(); code != 0 {
		t.Fatal("the command could not commit in its copy", replies[3])
	}
	if _, stdout, _ := replies[4].last(); stdout != source {
		t.Fatal("a trial met the source that an earlier one changed", stdout)
	}
	for _, reply := range replies[5:7] {
		if code, stdout, _ := reply.last(); code == 0 {
			t.Fatal("a trial met a file from outside its source", stdout)
		}
	}
	if _, stdout, _ := replies[7].last(); len(stdout) > 1100 || !strings.HasPrefix(stdout, "first line\n") || !strings.HasSuffix(stdout, "last line") || !strings.Contains(stdout, "省略") {
		t.Fatal("long output does not keep both ends", len(stdout))
	}
	if replies[8].Error == "" {
		t.Fatal("an unknown case was tried", replies[8])
	}
	for _, path := range []string{design.Path, root, input.Workspace.Path} {
		body, err := os.ReadFile(filepath.Join(path, "app.go"))
		if _, left := os.Stat(filepath.Join(path, "left.txt")); err != nil || string(body) != source || !os.IsNotExist(left) {
			t.Fatal("a trial changed the source", path, err)
		}
	}
	if d.drive(); d.run.Revision != revision {
		t.Fatal("a trial advanced the run")
	}

	material, err := readWorkerMaterial(operation.Material)
	if err != nil {
		t.Fatal(err)
	}
	review := func(trial int) string {
		t.Helper()
		return reviewRejecting(t, material.Input.Validation.Manifest, qa.ReviewCase, trial)
	}
	server := toolServerWorker(t, d.f, operation)
	server.rejected(t, review(replies[1].Trial), "caseDecisions 第 2 项", "先用 trial 试跑")
	if code, _, _ := runTrials(d, operation, map[string]any{"case": 2})[0].last(); code != 0 {
		t.Fatal("the case's own commands did not run")
	}
	server = toolServerWorker(t, d.f, operation)
	server.rejected(t, review(replies[0].Trial), "证明不了")
	server.accepted(t, review(replies[1].Trial))

	recordTried(d, id, operation, review(replies[1].Trial))
	id, _ = d.action(definition.HandlerQADesign)
	if context := issuedContext(d, id); !strings.Contains(context, "exitCode") {
		t.Fatal("the designer does not read the failed trial", context)
	}
}

// In a project with a long path, cases test packages deep in the source and name
// files in their own temporary directory, when tried and when executed.
func TestCasesRunInADeepProject(t *testing.T) {
	requireEndToEnd(t)
	parent := t.TempDir()
	root := filepath.Join(parent, strings.Repeat("p", 100-len(parent)-1))
	if err := os.Mkdir(root, 0755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("GOTMPDIR", "")
	snapshotRepoCommits(t, root)
	goTest := "package deep\nimport (\"os\"; \"path/filepath\"; \"testing\")\nfunc TestTemporary(t *testing.T) { if err := os.WriteFile(filepath.Join(t.TempDir(), \"data\"), nil, 0600); err != nil { t.Fatal(err) } }\n"
	deep := filepath.Join(root, strings.Repeat("d", 50), strings.Repeat("e", 59))
	if err := os.MkdirAll(deep, 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(deep, "deep_test.go"), []byte(goTest), 0600); err != nil {
		t.Fatal(err)
	}
	for _, arguments := range [][]string{{"add", "--all"}, {"commit", "-m", "tests"}} {
		if _, err := (vcs.ExecRunner{}).Run(root, "git", arguments...); err != nil {
			t.Fatal(err)
		}
	}
	base, err := vcs.New(root, nil).Resolve()
	if err != nil {
		t.Fatal(err)
	}
	d := plannedValidationDriverAtVCS(t, root, "claude", nil, base, nil, commandPlan(), "blackbox", "quality")
	id, input := d.action(definition.HandlerQADesign)
	manifest := simpleManifest(input)
	for index, arguments := range [][]string{
		{"node", "-e", "const fs = require('fs'), path = require('path'); fs.writeFileSync(path.join(fs.mkdtempSync(path.join(require('os').tmpdir(), 'case-')), 'data'), '')"},
		{"go", "test", "-count=1", "-buildvcs=false", "./..."},
	} {
		manifest.Cases[index].Operations = []qa.Operation{{Kind: qa.OperationArgv, Argv: arguments}}
	}
	d.business(id, workflow.ValidationResult{Binding: input.Binding, Status: "PASS", Manifest: &manifest})
	d.drive()

	id, input = d.action(definition.HandlerQAReview)
	operation := reviewOperation(d, id)
	for number := 1; number <= 2; number++ {
		reply := runTrials(d, operation, map[string]any{"case": number})[0]
		if code, stdout, _ := reply.last(); code != 0 {
			t.Errorf("trial of case %d ended with %d: %s%s", number, code, stdout, reply.Operations[0].Stderr)
		}
	}
	review := approvedReview(input.Manifest)
	d.business(id, workflow.ValidationResult{Binding: input.Binding, Status: "PASS", Review: &review})
	d.drive()
	id, input = d.action(definition.HandlerDevelopmentBatch)
	if err := os.WriteFile(filepath.Join(input.Workspace.Path, "app.go"), []byte("package main\n\nfunc main() {}\n"), 0644); err != nil {
		t.Fatal(err)
	}
	d.business(id, workflow.ValidationResult{Binding: input.Binding, Status: "PASS", Development: batchEvidence(input)})
	d.drive()
	_, input = d.action(definition.HandlerQAExecution)
	if len(input.ExecutionFacts) != 2 {
		t.Fatal("not every case was executed", input.ExecutionFacts)
	}
	for _, fact := range input.ExecutionFacts {
		if evidence := fact.Operations[0].Evidence; evidence.ExitCode != 0 {
			t.Errorf("execution of %s ended with %d: %s%s", fact.CaseID, evidence.ExitCode, evidence.StdoutText, evidence.StderrText)
		}
	}
}

// Trials, carried cases and the execution after them behave alike under every
// native tool.
func TestReviewTrialsOnNativeWorkspaces(t *testing.T) {
	requireEndToEnd(t)
	for _, name := range []string{"svn", "p4"} {
		t.Run(name, func(t *testing.T) {
			d, runner := startNativeProviderDriver(t, name)
			if name == "p4" {
				t.Setenv("P4PORT", runner.port)
				t.Setenv("P4USER", runner.user)
				t.Setenv("P4TICKETS", runner.tickets)
			}
			passPreDevelopmentReviews(t, d, commandPlan())
			recordNativeRoute(d, routeDecisionForGates([]string{"blackbox", "whitebox", "quality"}))
			d.drive()

			program := buildTrialProgram(t)
			trial := func(id string, input workflow.ValidationInput, trials ...any) []trialReply {
				t.Helper()
				copied := vcs.NewNative(input.Workspace.Path, name, runner).At(input.Workspace.Path, input.Workspace.Handle)
				original, err := os.ReadFile(filepath.Join(copied.Root(), "app.go"))
				if err != nil {
					t.Fatal(err)
				}
				replies := runTrials(d, reviewOperation(d, id), trials...)
				if pending, err := copied.Pending(input.Workspace.Identity, ""); err != nil || !pending.Clean {
					t.Fatal("trials left changes", pending, err)
				}
				if after, err := os.ReadFile(filepath.Join(copied.Root(), "app.go")); err != nil || !bytes.Equal(after, original) {
					t.Fatalf("the source is not restored: %q %v", after, err)
				}
				return replies
			}
			review := func(rejected string) workflow.ValidationInput {
				t.Helper()
				id, input := d.action(definition.HandlerQAReview)
				body := approvedReview(input.Manifest)
				for _, group := range qa.ReviewGroups() {
					rows := *body.Decisions(group)
					for i := range rows {
						if carried, ok := input.CarriedReview.Decision(group, rows[i].ID); ok {
							rows[i] = carried
						}
						if rows[i].ID == rejected {
							rows[i].Status, rows[i].Reason = qa.StatusFail, "the expected output is missing"
						}
					}
				}
				body.Scope, body.SetStatus = input.ReviewScope, body.Verdict()
				d.business(id, workflow.ValidationResult{Binding: input.Binding, Status: string(body.SetStatus), Review: &body})
				d.drive()
				return input
			}

			design, input := d.action(definition.HandlerQADesign)
			manifest := simpleManifest(input)
			for i, test := range []string{"TestValid", "TestInvalid"} {
				manifest.Cases[i].Operations = []qa.Operation{{Kind: qa.OperationArgv, Argv: []string{"go", "test", "-count=1", "-buildvcs=false", "-run", "^" + test + "$", "."}}}
			}
			d.business(design, workflow.ValidationResult{Binding: input.Binding, Status: "PASS", Manifest: &manifest})
			d.drive()
			stored := map[string]map[string]any{"svn": argv("svn", "cat", "-r", "BASE", "app.go"), "p4": argv("p4", "print", "-q", "//depot/main/app.go")}[name]
			id, input := d.action(definition.HandlerQAReview)
			replies := trial(id, input,
				written(1, stored, program("write", "out/deep/left.txt", "left"), program("write", "app.go", "changed")),
				written(1, program("remove", "app.go")),
				written(1, program("read-only", "app.go")),
				written(1, program("write", "app.go", "again")),
				map[string]any{"case": 2})
			for i, changes := range []bool{true, true, false, true, false} {
				code, _, changed := replies[i].last()
				if changes != slices.Equal(changed, []string{"app.go"}) {
					t.Errorf("trial %d changed %v", i+1, changed)
				}
				if i < 4 && code != 0 {
					t.Errorf("trial %d failed on what an earlier one left", i+1)
				}
			}
			if stdout := replies[0].Operations[0].Stdout; !strings.Contains(stdout, "func Valid") {
				t.Error("the stored source cannot be read from the copy", stdout)
			}
			review(manifest.Cases[0].CaseID)

			design, input = d.action(definition.HandlerQADesign)
			manifest = input.Manifest
			manifest.Cases = slices.Clone(manifest.Cases)
			manifest.Cases[0].Oracle += "; exit status 0"
			d.business(design, workflow.ValidationResult{Binding: input.Binding, Status: "PASS", Manifest: &manifest})
			d.drive()
			id, input = d.action(definition.HandlerQAReview)
			if carried, ok := input.CarriedReview.Decision(qa.ReviewCase, manifest.Cases[1].CaseID); !ok || carried.Status != qa.StatusPass {
				t.Fatal("the unchanged black-box case is reviewed again")
			}
			if _, ok := input.CarriedReview.Decision(qa.ReviewCase, manifest.Cases[0].CaseID); ok {
				t.Fatal("the changed black-box case is carried")
			}
			trial(id, input, written(1, program("remove", ".gates"), program("remove", "app.go")))
			review("")

			development, input := d.action(definition.HandlerDevelopmentBatch)
			if err := os.WriteFile(filepath.Join(input.Workspace.Path, "app.go"), []byte(acceptedInput), 0644); err != nil {
				t.Fatal(err)
			}
			d.business(development, workflow.ValidationResult{Binding: input.Binding, Status: "PASS", Development: batchEvidence(input)})
			d.drive()

			tests := maps.Clone(whiteboxTests)
			design, input = d.action(definition.HandlerQADesign)
			manifest = whiteboxCases(input.Manifest)
			d.business(design, workflow.ValidationResult{Binding: input.Binding, Status: "PASS", Manifest: &manifest, Development: writeWhiteboxTests(t, input.Workspace.Path, tests)})
			d.drive()
			id, input = d.action(definition.HandlerQAReview)
			replies = trial(id, input, brokenImplementations(program)...)
			operation, err := fixtureExecution(t, d.f, id)
			if err != nil {
				t.Fatal(err)
			}
			submitMissedError(d, operation, input.Manifest, replies)
			first := review("white-success")

			design, input = d.action(definition.HandlerQADesign)
			manifest = input.Manifest
			tests["app_test.go"] = strings.Replace(tests["app_test.go"], `"ok"`, `"okay"`, 1)
			d.business(design, workflow.ValidationResult{Binding: input.Binding, Status: "PASS", Manifest: &manifest, Development: writeWhiteboxTests(t, input.Workspace.Path, tests)})
			d.drive()
			id, input = d.action(definition.HandlerQAReview)
			if input.ReviewBase != first.ReviewBase || input.Binding.Candidate == first.Binding.Candidate {
				t.Fatal("the revision is not compared on the same development code")
			}
			if carried, ok := input.CarriedReview.Decision(qa.ReviewCase, "white-misuse"); !ok || carried.Status != qa.StatusPass {
				t.Fatal("the unchanged white-box case is reviewed again")
			}
			trial(id, input, map[string]any{"case": 1})
			if body, err := os.ReadFile(filepath.Join(input.Workspace.Path, "app_test.go")); err != nil || string(body) != tests["app_test.go"] {
				t.Fatal("the review copy holds the earlier test", string(body), err)
			}
			review("")
			_, execution := d.action(definition.HandlerQAExecution)
			for _, record := range executionFor(execution).Records {
				if record.Result != qa.ExecutedPass {
					t.Fatal("execution after the trials failed", record)
				}
			}
		})
	}
}
