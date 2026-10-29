package facade

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	goruntime "runtime"
	"strings"
	"testing"
	"time"

	"formal-gates/internal/engine/coverage"
	"formal-gates/internal/engine/protocol"
	"formal-gates/internal/engine/runtime"
	"formal-gates/internal/engine/vcs"
	"formal-gates/internal/engine/worker"
	"formal-gates/internal/harness"
)

func developmentCheckFixture(t *testing.T, checks ...protocol.DevelopmentCheck) (*Facade, *protocol.State, string) {
	t.Helper()
	root := t.TempDir()
	snapshotRepoCommits(t, root)
	if err := os.WriteFile(filepath.Join(root, "app.txt"), []byte("source"), 0600); err != nil {
		t.Fatal(err)
	}
	for _, args := range [][]string{{"add", "app.txt"}, {"commit", "-qm", "Check source"}} {
		cmd := exec.Command("git", args...)
		cmd.Dir = root
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("check source %v %s", err, out)
		}
	}
	cmd := exec.Command("git", "rev-parse", "HEAD")
	cmd.Dir = root
	out, err := cmd.Output()
	if err != nil {
		t.Fatal(err)
	}
	base := strings.TrimSpace(string(out))
	d := nativeMasterAt(t, root, base, nil)
	plan := commandPlan()
	if len(checks) > 0 {
		plan.Batches[0].Checks = checks
	}
	d.reviewPass(plan)
	d.control(protocol.ControlConfirmTopology, "no-split", protocol.ReviewDecisionPayload{Topology: &protocol.TopologyDecision{Decision: "no-split", Note: "One approved check contract"}})
	d.confirmRoute(routeDecisionForGates([]string{"quality"}))
	d.drive()
	action, input := planBatchAction(d, "command")
	if err := os.WriteFile(filepath.Join(input.Workspace.Path, "app.go"), []byte("package main // delivered input\n"), 0600); err != nil {
		t.Fatal(err)
	}
	d.business(action, protocol.ValidationResult{Binding: input.Binding, Status: "PASS", Development: batchEvidence(input)})
	if _, err := d.f.Drive(); err != nil {
		t.Fatal(err)
	}
	state := driverState(t, d)
	t.Cleanup(func() {
		checks := filepath.Join(d.f.stateDir, "checks")
		entries, err := os.ReadDir(checks)
		if err != nil {
			t.Error(err)
			return
		}
		for _, entry := range entries {
			if !entry.IsDir() {
				continue
			}
			directory := filepath.Join(checks, entry.Name())
			if _, err := os.Stat(filepath.Join(directory, "request.json")); err != nil {
				continue
			}
			var request map[string]any
			if err := readCheckDocument(filepath.Join(directory, "request.json"), &request); err != nil {
				t.Error(err)
				continue
			}
			digest, err := d.f.checkRequestDigest(request)
			if err != nil {
				t.Error(err)
				continue
			}
			for {
				var receipt struct {
					RequestDigest string `json:"request_digest"`
					ExitCode      *int   `json:"exit_code"`
				}
				if err := readCheckDocument(filepath.Join(directory, "exit.json"), &receipt); err == nil {
					if receipt.RequestDigest != digest || receipt.ExitCode == nil {
						t.Error("original check exit does not match its request")
					}
				}
				var process struct {
					Alive bool `json:"alive"`
				}
				unlock, err := d.f.acquireWriteWindow()
				if err != nil {
					t.Error(err)
					break
				}
				err = d.f.checkBridge("supervisor-process", map[string]any{"directory": directory, "requestDigest": digest, "cancel": false}, &process)
				unlock()
				if err != nil {
					t.Error(err)
					break
				}
				if !process.Alive {
					break
				}
				time.Sleep(10 * time.Millisecond)
			}
		}
	})
	return d.f, state, base
}

func developmentCheckIntent(t *testing.T, f *Facade, s *protocol.State, base, action, command string) protocol.HostActionIntent {
	t.Helper()
	intents := []protocol.HostActionIntent{}
	for _, intent := range s.PendingHostActions {
		intents = append(intents, intent)
	}
	for _, effect := range s.ReconciledEffects {
		if effect.Intent != nil {
			intents = append(intents, *effect.Intent)
		}
	}
	for _, intent := range intents {
		if intent.Adapter == nil || intent.Adapter.Operation != "op.check" {
			continue
		}
		var parameters protocol.CheckParameters
		if err := decodeNativeParams(intent, &parameters); err != nil {
			t.Fatal(err)
		}
		if parameters.Check.ID == action && parameters.Check.Command == command {
			return intent
		}
	}
	t.Fatalf("check %s is not in the original approved contract", action)
	return protocol.HostActionIntent{}
}

func observeDevelopmentCheck(t *testing.T, f *Facade, s *protocol.State, intent protocol.HostActionIntent, execute bool) protocol.CheckEvidence {
	t.Helper()
	invoked := false
	observe := func(mayWrite bool) (nativeResult, bool, error) {
		unlock, err := f.acquireWriteWindow()
		if err != nil {
			return nativeResult{}, false, err
		}
		defer unlock()
		return f.checkEvidence(s, intent, mayWrite, &invoked)
	}
	result, done, err := observe(execute)
	if err != nil {
		t.Fatal(err)
	}

	for !done {
		time.Sleep(10 * time.Millisecond)
		result, done, err = observe(false)
		if err != nil {
			t.Fatal(err)
		}
	}
	if !done || result.Check == nil {
		t.Fatal("check did not produce original execution evidence")
	}
	return *result.Check
}

func TestDevelopmentCheckExactCommandAndObservedReceipt(t *testing.T) {
	requireEndToEnd(t)
	t.Parallel()
	command := nativeFixtureCommand("printf '%s' 'a b' | cat > generated; printf x >> executions; printf '%s' 'a b'", "[IO.File]::WriteAllText('generated','a b'); [IO.File]::AppendAllText('executions','x'); [Console]::Write('a b')")
	f, s, base := developmentCheckFixture(t, protocol.DevelopmentCheck{ID: "quoted", Purpose: protocol.CheckFullBuild, Command: command}, protocol.DevelopmentCheck{ID: "dependent", Purpose: protocol.CheckFullTests, Command: nativeFixtureCommand("test \"$(cat generated)\" = 'a b'; printf 'dependent'", "if ([IO.File]::ReadAllText('generated') -cne 'a b') { exit 1 }; [Console]::Write('dependent')")})
	intent := developmentCheckIntent(t, f, s, base, "quoted", command)
	first := observeDevelopmentCheck(t, f, s, intent, true)
	if first.ExitCode != 0 || first.Error != "" {
		t.Fatalf("actual first check: %#v", first)
	}
	body, err := os.ReadFile(filepath.Join(first.Directory, "stdout.log"))
	if err != nil || string(body) != "a b" || first.StdoutText != string(body) {
		t.Fatalf("exact stdout %q %v", body, err)
	}
	var request struct {
		Argv []string `json:"argv"`
		Cwd  string   `json:"cwd"`
	}
	if err := readCheckDocument(filepath.Join(first.Directory, "request.json"), &request); err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(request.Argv, coverage.ShellCommand(command)) || request.Cwd != first.WorkingDirectory {
		t.Fatalf("actual command transport %#v", request)
	}
	shell, err := exec.LookPath(coverage.ShellCommand(command)[0])
	if err != nil {
		t.Fatal(err)
	}
	toolBytes, err := os.ReadFile(shell)
	if err != nil {
		t.Fatal(err)
	}
	tool := fmt.Sprintf("%s sha256:%x", shell, sha256.Sum256(toolBytes))
	var receipt struct {
		Tool        string `json:"tool_identity"`
		Environment string `json:"environment_identity"`
	}
	if err := readCheckDocument(filepath.Join(first.Directory, "exit.json"), &receipt); err != nil {
		t.Fatal(err)
	}
	invocation, err := json.Marshal(request.Argv)
	if err != nil {
		t.Fatal(err)
	}
	environment, err := hex.DecodeString(first.Environment)
	if err != nil || len(environment) != sha256.Size {
		t.Fatal("receipt lacks actual environment digest")
	}
	if first.Tool != tool || first.Tool != receipt.Tool || first.Environment != receipt.Environment || first.Invocation != string(invocation) || first.WorkingDirectory != request.Cwd {
		t.Fatalf("actual process identities differ from bound request/receipt: %+v", first)
	}
	// A reopened caller observes the same owned receipt, without repeating effects.
	reopened := *f
	second := observeDevelopmentCheck(t, &reopened, s, intent, true)
	if !reflect.DeepEqual(second, first) {
		t.Fatalf("recovered execution differs: %#v %#v", first, second)
	}
	count, err := os.ReadFile(filepath.Join(first.WorkingDirectory, "executions"))
	if err != nil || string(count) != "x" {
		t.Fatalf("check repeated effect %q %v", count, err)
	}
	if _, err := f.Drive(); err != nil {
		t.Fatal(err)
	}
	snap, err := f.engine.Load()
	if err != nil {
		t.Fatal(err)
	}
	s = snap.State
	dependent := developmentCheckIntent(t, f, s, base, "dependent", nativeFixtureCommand("test \"$(cat generated)\" = 'a b'; printf 'dependent'", "if ([IO.File]::ReadAllText('generated') -cne 'a b') { exit 1 }; [Console]::Write('dependent')"))
	candidate, err := f.PrepareControl(ControlInput{Request: protocol.ControlValidation, Validation: &ValidationControlInput{Kind: protocol.CheckFullTests, Target: 1}})
	if err != nil {
		t.Fatal(err)
	}
	confirm := func(value any) error {
		choice, ok := value.(ControlCandidate)
		if !ok || choice.FullTestInvocation == nil || choice.FullTestInvocation.Command != nativeFixtureCommand("test \"$(cat generated)\" = 'a b'; printf 'dependent'", "if ([IO.File]::ReadAllText('generated') -cne 'a b') { exit 1 }; [Console]::Write('dependent')") || choice.FullTestInvocation.WorkingDirectory != first.WorkingDirectory || choice.FullTestInvocation.SourceIdentity == "" || choice.FullTestInvocation.SourceDigest == "" {
			return fmt.Errorf("user confirmation differs from the original dependent invocation")
		}
		return nil
	}
	if _, _, err := f.SubmitUserControl(candidate, confirm); err != nil {
		t.Fatal(err)
	}
	run, err := f.Show()
	if err != nil {
		t.Fatal(err)
	}
	ask := 0
	for index, item := range run.PendingAsks {
		if item.Validation != nil && item.Validation.Kind == protocol.CheckFullTests {
			ask = index + 1
		}
	}
	if ask == 0 {
		t.Fatal("dependent check has no original full-test approval request")
	}
	approval, err := f.PrepareControl(ControlInput{Ask: ask, Choice: "approve", Reason: "Explicit user confirmation of the isolated dependent check"})
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err := f.SubmitUserControl(approval, confirm); err != nil {
		t.Fatal(err)
	}
	snap, err = f.engine.Load()
	if err != nil {
		t.Fatal(err)
	}
	s = snap.State
	if result := observeDevelopmentCheck(t, f, s, dependent, true); result.ExitCode != 0 {
		t.Fatalf("same batch generator dependency lost %#v", result)
	}
	// Changed command requests and changed raw streams refuse evidence admission.
	requestPath := filepath.Join(first.Directory, "request.json")
	original, _ := os.ReadFile(requestPath)
	var altered map[string]any
	if err := json.Unmarshal(original, &altered); err != nil {
		t.Fatal(err)
	}
	altered["argv"] = coverage.ShellCommand(nativeFixtureCommand("true", "exit 0"))
	changed, _ := json.Marshal(altered)
	if err := os.WriteFile(requestPath, changed, 0600); err != nil {
		t.Fatal(err)
	}
	invoked := false
	if _, _, err := f.checkEvidence(s, intent, false, &invoked); err == nil {
		t.Fatal("changed approved command request admitted")
	}
	if err := os.WriteFile(requestPath, original, 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(first.Directory, "stdout.log"), []byte("altered"), 0600); err != nil {
		t.Fatal(err)
	}
	if _, _, err := f.checkEvidence(s, intent, false, &invoked); err == nil {
		t.Fatal("changed raw stdout admitted")
	}
}

func TestDevelopmentCheckActualFailureAndUnknownOwnership(t *testing.T) {
	requireEndToEnd(t)
	t.Parallel()
	f, s, base := developmentCheckFixture(t, protocol.DevelopmentCheck{ID: "exit-comparison", Purpose: protocol.CheckFullBuild, Command: nativeFixtureCommand("sh -c 'exit 2'; test $? -eq 1", "& $env:COMSPEC /D /C exit 2; if ($LASTEXITCODE -ne 1) { exit 1 }")}, protocol.DevelopmentCheck{ID: "tests", Purpose: protocol.CheckFullTests, Command: nativeFixtureCommand("true", "exit 0")})
	intent := developmentCheckIntent(t, f, s, base, "exit-comparison", nativeFixtureCommand("sh -c 'exit 2'; test $? -eq 1", "& $env:COMSPEC /D /C exit 2; if ($LASTEXITCODE -ne 1) { exit 1 }"))
	result := observeDevelopmentCheck(t, f, s, intent, true)
	if result.ExitCode != 1 || result.Error != "" {
		t.Fatalf("approved comparison was not faithfully failed %#v", result)
	}
	if err := os.Remove(filepath.Join(result.Directory, "exit.json")); err != nil {
		t.Fatal(err)
	}
	invoked := false
	if _, done, err := f.checkEvidence(s, intent, true, &invoked); err == nil || done || invoked {
		t.Fatalf("unknown owned effect was rerun: done %v invoked %v err %v", done, invoked, err)
	}
}

func TestDevelopmentCheckAbortSettlesProcess(t *testing.T) {
	requireEndToEnd(t)
	t.Parallel()
	f, s, base := developmentCheckFixture(t, protocol.DevelopmentCheck{ID: "cancel", Purpose: protocol.CheckFullBuild, Command: nativeFixtureCommand("printf 'started'; sleep 10", "[Console]::Write('started'); Start-Sleep -Seconds 10")}, protocol.DevelopmentCheck{ID: "tests", Purpose: protocol.CheckFullTests, Command: nativeFixtureCommand("true", "exit 0")})
	intent := developmentCheckIntent(t, f, s, base, "cancel", nativeFixtureCommand("printf 'started'; sleep 10", "[Console]::Write('started'); Start-Sleep -Seconds 10"))
	invoked := false
	unlock, err := f.acquireWriteWindow()
	if err != nil {
		t.Fatal(err)
	}
	_, done, err := f.checkEvidence(s, intent, true, &invoked)
	unlock()
	if err != nil || done {
		t.Fatalf("start check: %v %v", done, err)
	}
	directory := filepath.Join(f.stateDir, "checks", strings.ReplaceAll(intent.ActionID, ":", "-"))
	deadline := time.Now().Add(time.Second)
	for {
		if _, err := os.Stat(filepath.Join(directory, "process.json")); err == nil {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("no persisted process")
		}
		time.Sleep(10 * time.Millisecond)
	}
	s.Decisions = map[string]protocol.RecordedDecision{"abort": {Control: protocol.ControlAbort, Choice: "abort", Revision: 1}}
	result := observeDevelopmentCheck(t, f, s, intent, false)
	if result.ExitCode != 130 || result.Error != "owned job was cancelled" {
		t.Fatalf("abort actual receipt %#v", result)
	}
}

func TestDevelopmentCheckPublicWorkflowReceiptsOwnCompletion(t *testing.T) {
	requireEndToEnd(t)
	t.Parallel()
	for _, successful := range []bool{true, false} {
		t.Run(map[bool]string{true: "pass", false: "fail"}[successful], func(t *testing.T) {
			root := t.TempDir()
			base := snapshotRepoCommits(t, root)[0]
			plan := commandPlan()
			command := nativeFixtureCommand("printf '%s' 'a b' | cat; sh -c 'exit 2'; test $? -eq 2", "[Console]::Write('a b'); & $env:COMSPEC /D /C exit 2; if ($LASTEXITCODE -ne 2) { exit 1 }; exit 0")
			if !successful {
				command = nativeFixtureCommand("printf '%s' 'a b' | cat; sh -c 'exit 2'; test $? -eq 1", "[Console]::Write('a b'); & $env:COMSPEC /D /C exit 2; if ($LASTEXITCODE -ne 1) { exit 1 }; exit 0")
			}
			plan.Batches[0].Checks[0].Command = command
			consumer := plan.Batches[0]
			consumer.ID = "consumer"
			consumer.DependsOn = []string{plan.Batches[0].ID}
			consumer.Subtasks = []protocol.DevelopmentSubtask{{ID: "consume", Description: "Consume verified command"}}
			consumer.Artifacts = []string{"consumer.go"}
			plan.Batches = append(plan.Batches, consumer)
			d := nativeMasterAt(t, root, base, nil)
			d.reviewPass(plan)
			d.control(protocol.ControlConfirmTopology, "no-split", protocol.ReviewDecisionPayload{Topology: &protocol.TopologyDecision{Decision: "no-split", Note: "One command with a verified dependent"}})
			d.confirmRoute(routeDecisionForGates([]string{"quality"}))
			d.drive()
			action, input := planBatchAction(d, "command")
			if err := os.WriteFile(filepath.Join(input.Workspace.Path, "app.go"), []byte("package main // implemented input\n"), 0600); err != nil {
				t.Fatal(err)
			}
			d.business(action, protocol.ValidationResult{Binding: input.Binding, Status: "PASS", Development: batchEvidence(input)})
			sourceState := driverState(t, d)
			if sourceState.Results[action].Outcome != protocol.OutcomePass {
				t.Fatal("original editor result changed")
			}
			var receipt protocol.HostActionReceipt
			var executed protocol.CheckEvidence
			for {
				d.drive()
				state := driverState(t, d)
				for _, observed := range state.HostActionReceipts {
					if observed.AdapterOperation != "op.check" || observed.Status != protocol.HostActionStatusExecuted {
						continue
					}
					intent := state.ReconciledEffects[observed.ActionID].Intent
					if intent == nil {
						t.Fatal("executed check lacks its original signed intent")
					}
					var parameters protocol.CheckParameters
					if err := decodeNativeParams(*intent, &parameters); err != nil {
						t.Fatal(err)
					}
					if parameters.SourceActionID != action || parameters.Check.ID != plan.Batches[0].Checks[0].ID || parameters.Check.Command != command {
						continue
					}
					receipt = observed
					if err := decodeReceiptEvidence(observed, &executed); err != nil {
						t.Fatal(err)
					}
					break
				}
				if receipt.ActionID != "" {
					break
				}
				time.Sleep(10 * time.Millisecond)
			}
			if receipt.ActionID == "" {
				t.Fatalf("public workflow produced no check receipt: %#v", d.run.Next)
			}
			expectedExit := 0
			if !successful {
				expectedExit = 1
			}
			if executed.ExitCode != expectedExit || executed.Error != "" || executed.SourceActionID != action || executed.ParametersDigest != receipt.PayloadDigest {
				t.Fatalf("admitted actual execution %#v receipt %#v", executed, receipt)
			}
			stdout, err := os.ReadFile(filepath.Join(executed.Directory, "stdout.log"))
			if err != nil || string(stdout) != "a b" {
				t.Fatalf("actual stdout %q %v", stdout, err)
			}
			if successful {
				passDevelopmentBatchGates(d)
			}
			state := driverState(t, d)
			if state.Results[action].Outcome != protocol.OutcomePass {
				t.Fatal("program changed the original worker transport result")
			}
			consumerIssued := false
			for _, issued := range state.DispatchBindings {
				if issued.BatchID == "consumer" {
					consumerIssued = true
				}
			}
			if consumerIssued != successful {
				t.Fatalf("actual check did not own dependency: successful=%v issued=%v next=%#v", successful, consumerIssued, d.run.Next)
			}
			// Reopen through the public loader and retain the exact admitted execution.
			reopened, err := Open(root, d.f.runID)
			if err != nil {
				t.Fatal(err)
			}
			run, err := reopened.Drive()
			if err != nil {
				t.Fatal(err)
			}
			_ = run
			snap, err := reopened.engine.Load()
			if err != nil {
				t.Fatal(err)
			}
			if snap.State.HostActionReceipts[receipt.ActionID].Digest != receipt.Digest || snap.State.Results[action].Outcome != protocol.OutcomePass {
				t.Fatal("reopen changed execution or raw editor result")
			}
			retainNativeEvidence(t, reopened)
		})
	}
}

func TestDevelopmentCheckSourceChangeCannotProveInput(t *testing.T) {
	requireEndToEnd(t)
	t.Parallel()
	f, s, base := developmentCheckFixture(t, protocol.DevelopmentCheck{ID: "source-change", Purpose: protocol.CheckFullBuild, Command: nativeFixtureCommand("printf changed > app.txt; printf 'exit zero'", "[IO.File]::WriteAllText('app.txt','changed'); [Console]::Write('exit zero')")}, protocol.DevelopmentCheck{ID: "tests", Purpose: protocol.CheckFullTests, Command: nativeFixtureCommand("true", "exit 0")})
	intent := developmentCheckIntent(t, f, s, base, "source-change", nativeFixtureCommand("printf changed > app.txt; printf 'exit zero'", "[IO.File]::WriteAllText('app.txt','changed'); [Console]::Write('exit zero')"))
	result := observeDevelopmentCheck(t, f, s, intent, true)
	if result.ExitCode != 0 || result.Error != "check changed an immutable source input: app.txt" {
		t.Fatalf("changed source falsely verified %#v", result)
	}
}

func TestDevelopmentPreparesMissingCallsAndRepairsActualFailure(t *testing.T) {
	requireEndToEnd(t)
	t.Parallel()
	root := t.TempDir()
	base := snapshotRepoCommits(t, root)[0]
	d := nativeMasterAt(t, root, base, nil)
	plan := commandPlan()
	batch := &plan.Batches[0]
	batch.Checks[0].Command, batch.Checks[0].Goal = "", "Build the complete project"
	batch.Checks[1].Command, batch.Checks[1].Goal = "", "Run every project test"
	consumer := *batch
	consumer.ID, consumer.DependsOn = "consumer", []string{batch.ID}
	consumer.Subtasks = []protocol.DevelopmentSubtask{{ID: "consume", Description: "Consume verified implementation"}}
	consumer.Artifacts, consumer.Checks = []string{"consumer.go"}, commandPlan().Batches[0].Checks
	plan.Batches = append(plan.Batches, consumer)
	d.reviewPass(plan)
	d.control(protocol.ControlConfirmTopology, "no-split", protocol.ReviewDecisionPayload{Topology: &protocol.TopologyDecision{Decision: "no-split", Note: "One verified dependency"}})
	d.confirmRoute(routeDecisionForGates([]string{"quality"}))
	d.drive()
	action, input := planBatchAction(d, "command")
	if err := os.WriteFile(filepath.Join(input.Workspace.Path, "app.go"), []byte("package main // implemented input\n"), 0600); err != nil {
		t.Fatal(err)
	}
	evidence := batchEvidence(input)
	evidence.Commands = []string{nativeFixtureCommand("printf 'actual build'", "[Console]::Write('actual build')"), nativeFixtureCommand("./missing-project-test", `& .\missing-project-test`)}
	d.business(action, protocol.ValidationResult{Binding: input.Binding, Status: "PASS", Development: evidence})
	missingExit := 127
	if goruntime.GOOS == "windows" {
		missingExit = 1
	}
	var failed protocol.HostActionReceipt
	var failure protocol.CheckEvidence
	for attempt := 0; failed.ActionID == ""; attempt++ {
		if attempt == 200 {
			t.Fatalf("the missing project test did not produce its actual failed check: wait=%+v asks=%+v", d.run.Next.Wait, d.run.PendingAsks)
		}
		d.drive()
		state := driverState(t, d)
		for _, receipt := range state.HostActionReceipts {
			if receipt.AdapterOperation != "op.check" || receipt.Status != protocol.HostActionStatusExecuted {
				continue
			}
			var observed protocol.CheckEvidence
			if err := decodeReceiptEvidence(receipt, &observed); err != nil {
				t.Fatal(err)
			}
			if observed.SourceActionID == action && observed.ExitCode == missingExit {
				failed, failure = receipt, observed
			}
		}
		if failed.ActionID == "" {
			time.Sleep(10 * time.Millisecond)
		}
	}
	state := driverState(t, d)
	for _, binding := range state.DispatchBindings {
		if binding.BatchID == consumer.ID {
			t.Fatal("failed call released its dependent")
		}
	}
	stderr, err := os.ReadFile(filepath.Join(failure.Directory, "stderr.log"))
	if err != nil || !strings.Contains(string(stderr), "missing-project-test") {
		t.Fatalf("actual missing-call evidence absent: %q %v", stderr, err)
	}
	reopened, err := Open(root, d.f.runID)
	if err != nil {
		t.Fatal(err)
	}
	d.f = reopened
	d.drive()
	continued, next := planBatchAction(d, "command")
	if continued != action || next.Development.Result == nil {
		t.Fatal("failure did not retain its original development obligation")
	}
	correction := batchEvidence(next)
	correction.Commands = []string{evidence.Commands[0], nativeFixtureCommand("printf 'actual tests'", "[Console]::Write('actual tests')")}
	accepted := d.submit(protocol.Event{Kind: protocol.KindWorkerResult, Result: &protocol.WorkerResultPayload{ActionID: action, Provider: d.host(), Outcome: protocol.OutcomePass, PayloadDigest: string(d.eventID()), SourceResult: next.Development.Result.Digest, Validation: &protocol.ValidationResult{Binding: next.Binding, Status: "PASS", Development: correction}}})
	if accepted.Status != "ACCEPTED" {
		t.Fatalf("corrected call rejected: %+v", accepted)
	}
	gateIssued := false
	for attempt := 0; !gateIssued; attempt++ {
		if attempt == 200 {
			t.Fatalf("corrected checks did not issue the batch gate: wait=%+v asks=%+v", d.run.Next.Wait, d.run.PendingAsks)
		}
		d.drive()
		state = driverState(t, d)
		for _, binding := range state.DispatchBindings {
			if binding.BatchID == consumer.ID {
				t.Fatal("dependent batch started before its predecessor gate passed")
			}
		}
		for _, in := range d.run.ValidationInputs {
			gateIssued = gateIssued || in.Gate != nil && in.Binding.BatchID == batch.ID
		}
		if !gateIssued {
			time.Sleep(10 * time.Millisecond)
		}
	}
	passDevelopmentBatchGates(d)
	issued := false
	for attempt := 0; !issued; attempt++ {
		if attempt == 200 {
			t.Fatalf("the passed batch gate did not release the dependent batch: wait=%+v asks=%+v", d.run.Next.Wait, d.run.PendingAsks)
		}
		d.drive()
		state = driverState(t, d)
		for _, binding := range state.DispatchBindings {
			issued = issued || binding.BatchID == consumer.ID
		}
		if !issued {
			time.Sleep(10 * time.Millisecond)
		}
	}
	if state.HostActionReceipts[failed.ActionID].Digest != failed.Digest {
		t.Fatal("original failure receipt was overwritten")
	}
	actualSuccesses := 0
	for _, receipt := range state.HostActionReceipts {
		if receipt.AdapterOperation != "op.check" || receipt.Status != protocol.HostActionStatusExecuted {
			continue
		}
		var observed protocol.CheckEvidence
		if err := decodeReceiptEvidence(receipt, &observed); err != nil {
			t.Fatal(err)
		}
		if observed.SourceActionID == action && observed.ExitCode == 0 {
			actualSuccesses++
		}
	}
	if actualSuccesses != 2 {
		t.Fatalf("corrected source did not pass both actual checks: %d", actualSuccesses)
	}
	retainNativeEvidence(t, d.f)
}

func TestDevelopmentPreparesCallsInCleanWorkspace(t *testing.T) {
	requireEndToEnd(t)
	t.Parallel()
	root := t.TempDir()
	base := snapshotRepoCommits(t, root)[0]
	d := nativeMasterAt(t, root, base, nil)
	plan := commandPlan()
	for i := range plan.Batches[0].Checks {
		plan.Batches[0].Checks[i].Command, plan.Batches[0].Checks[i].Goal = "", "Verify the existing complete project"
	}
	d.reviewPass(plan)
	d.control(protocol.ControlConfirmTopology, "no-split", protocol.ReviewDecisionPayload{Topology: &protocol.TopologyDecision{Decision: "no-split", Note: "Prepare complete verification calls"}})
	d.confirmRoute(routeDecisionForGates([]string{"quality"}))
	d.drive()
	action, input := planBatchAction(d, "command")
	native := vcs.NewNative(input.Workspace.Path, "git", nil).At(input.Workspace.Path, input.Workspace.Handle)
	paths, err := native.ChangedPaths()
	if err != nil {
		t.Fatal(err)
	}
	if paths == nil {
		paths = []string{}
	}
	if len(paths) != 0 {
		t.Fatalf("native workspace is not clean: %v", paths)
	}
	d.receipt(action)
	state := driverState(t, d)
	issued, ok := state.WorkerInput(action, d.f.definition)
	if !ok {
		t.Fatal("missing original developer input")
	}
	if len(issued.RequirementPoints) != 1 || issued.RequirementPoints[0].ID != "AC-001" || issued.RequirementPoints[0].Text != "正常输入成功，错误输入拒绝。" {
		t.Fatal("clean command fixture received another requirement duty", issued.RequirementPoints)
	}
	for _, value := range []string{"valid", "invalid"} {
		argv := []string{"./app", "run", value}
		if goruntime.GOOS == "windows" {
			argv = coverage.ShellCommand(`.\app.cmd run ` + value)
		}
		command := exec.Command(argv[0], argv[1:]...)
		harness.ApplyNativeCommandLine(command)
		command.Dir = input.Workspace.Path
		output, err := command.CombinedOutput()
		if value == "valid" && err != nil || value == "invalid" && err == nil {
			t.Fatal("existing public command differs from its original point", value, err, string(output))
		}
	}
	raw, err := json.Marshal(worker.Development{Summary: "Prepared complete project verification", Commands: []string{"go build ./...", "go test -timeout=0 -count=1 ./..."}, Completion: &worker.Completion{DoD: []string{"Existing command contract is ready for program verification"}, Handoff: "Ready for checks", Requirements: []string{"Ran the existing ./app run valid command with exit 0 and ./app run invalid with a nonzero exit; no implementation files changed"}}})
	if err != nil {
		t.Fatal(err)
	}
	event, err := worker.DecodeResultWithFacts(issued, d.eventID(), raw, "prepared-clean-workspace-calls", paths, nil)
	if err != nil {
		t.Fatal(err)
	}
	d.submit(event)
	for {
		d.drive()
		state = driverState(t, d)
		if state.Tasks[input.Binding.Task] == runtime.TaskTerminal {
			break
		}
	}
	if len(state.Results[action].Validation.Development.Paths) != 0 {
		t.Fatal("new calls invented file changes")
	}
	checked := 0
	for _, receipt := range state.HostActionReceipts {
		if receipt.AdapterOperation != "op.check" || receipt.Status != protocol.HostActionStatusExecuted {
			continue
		}
		var value protocol.CheckEvidence
		if err := decodeReceiptEvidence(receipt, &value); err != nil {
			t.Fatal(err)
		}
		if value.SourceActionID == action && value.ExitCode == 0 {
			checked++
		}
	}
	if checked != len(plan.Batches[0].Checks) {
		t.Fatalf("clean source did not pass every actual check: %d", checked)
	}
	retainNativeEvidence(t, d.f)
}

func TestDevelopmentFullTestRequiresSeparateUserControl(t *testing.T) {
	requireEndToEnd(t)
	build := protocol.DevelopmentCheck{ID: "source-build", Purpose: protocol.CheckFullBuild, Command: nativeFixtureCommand("printf build", "[Console]::Write('build')")}
	suite := protocol.DevelopmentCheck{ID: "suite", Purpose: protocol.CheckFullTests, Command: nativeFixtureCommand("printf full >> suite-executions; printf full", "[IO.File]::AppendAllText('suite-executions','full'); [Console]::Write('full')")}
	f, state, base := developmentCheckFixture(t, build, suite)
	first := developmentCheckIntent(t, f, state, base, build.ID, build.Command)
	if result := observeDevelopmentCheck(t, f, state, first, true); result.ExitCode != 0 {
		t.Fatal(result)
	}
	waiting, err := f.Drive()
	if err != nil || len(waiting.FullTestApprovalRequired) != 1 || waiting.RunID != f.runID {
		t.Fatal("full tests did not remain a visible local approval wait", waiting.FullTestApprovalRequired, err)
	}
	run, err := f.Show()
	if err != nil {
		t.Fatal(err)
	}
	checks := FullTestChecks(run)
	if len(checks) != 1 {
		t.Fatal("original full test choice missing", checks)
	}
	directory := filepath.Join(f.stateDir, "checks", strings.ReplaceAll(checks[0].ActionID, ":", "-"))
	for _, name := range []string{"owner", "process.json", "exit.json"} {
		if _, err := os.Stat(filepath.Join(directory, name)); !os.IsNotExist(err) {
			t.Fatal("unauthorized full tests acquired execution", name, err)
		}
	}
	candidate, err := f.PrepareControl(ControlInput{Request: protocol.ControlValidation, Validation: &ValidationControlInput{Kind: protocol.CheckFullTests, Target: 1}})
	if err != nil {
		t.Fatal(err)
	}
	if p := candidate.FullTestInvocation; p == nil || p.Command != suite.Command || p.Tool == "" || len(p.Arguments) == 0 || p.WorkingDirectory == "" || p.Environment["FORMAL_GATES_WORKSPACE"] != p.WorkingDirectory || p.SourceIdentity == "" || p.SourceDigest == "" {
		t.Fatal("user cannot inspect the complete original invocation", p)
	}
	changed := candidate
	altered := *candidate.FullTestInvocation
	altered.Command = "different displayed command"
	changed.FullTestInvocation = &altered
	prompted := false
	if _, _, err := f.SubmitUserControl(changed, func(any) error { prompted = true; return nil }); err == nil || prompted {
		t.Fatal("changed invocation reached user confirmation", err)
	}
	if _, _, err := f.SubmitControl(candidate, func(any) error { return nil }); err == nil || !strings.Contains(err.Error(), "USER_CONTROL_REQUIRED") {
		t.Fatal("model could request full test approval", err)
	}
	if _, _, err := f.SubmitUserControl(candidate, func(any) error { return nil }); err != nil {
		t.Fatal(err)
	}
	run, err = f.Show()
	if err != nil {
		t.Fatal(err)
	}
	ask := 0
	for index, item := range run.PendingAsks {
		if item.Validation != nil && item.Validation.Kind == protocol.CheckFullTests {
			ask = index + 1
		}
	}
	if ask == 0 {
		t.Fatal("full test approval missing")
	}
	approve, err := f.PrepareControl(ControlInput{Ask: ask, Choice: "approve"})
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err := f.SubmitControl(approve, func(any) error { return nil }); err == nil {
		t.Fatal("model approval bypassed user interaction")
	}
	if _, _, err := f.SubmitUserControl(approve, func(any) error { return nil }); err != nil {
		t.Fatal(err)
	}
	if _, err := f.Drive(); err != nil {
		t.Fatal(err)
	}
	snapshot, err := f.engine.Load()
	if err != nil {
		t.Fatal(err)
	}
	state = snapshot.State
	intent := checks[0]
	result := observeDevelopmentCheck(t, f, state, intent, true)
	if result.ExitCode != 0 || result.StdoutText != "full" {
		t.Fatal("approved suite did not execute original command", result)
	}
	reopened, err := Open(f.root, f.runID)
	if err != nil {
		t.Fatal(err)
	}
	if replay := observeDevelopmentCheck(t, reopened, state, intent, true); !reflect.DeepEqual(result, replay) {
		t.Fatal("reopen changed original suite receipt")
	}
	body, err := os.ReadFile(filepath.Join(result.WorkingDirectory, "suite-executions"))
	if err != nil || string(body) != "full" {
		t.Fatal("approved suite did not execute exactly once", string(body), err)
	}
}

func TestFullTestApprovalWaitPreservesParallelWorkAndRecovery(t *testing.T) {
	requireEndToEnd(t)
	d := nativeMasterDriver(t)
	plan := commandPlan()
	build := protocol.DevelopmentCheck{ID: "build", Purpose: protocol.CheckFullBuild, Command: nativeFixtureCommand("printf build", "[Console]::Write('build')")}
	suite := protocol.DevelopmentCheck{ID: "suite", Purpose: protocol.CheckFullTests, Command: nativeFixtureCommand("printf x >> suite-executions; printf suite; printf detail >&2", "[IO.File]::AppendAllText('suite-executions','x'); [Console]::Write('suite'); [Console]::Error.Write('detail')")}
	plan.Batches[0].Checks = []protocol.DevelopmentCheck{build, suite}
	passPreDevelopmentReviews(t, d, plan)
	d.control(protocol.ControlConfirmTopology, "no-split", protocol.ReviewDecisionPayload{Topology: &protocol.TopologyDecision{Decision: "no-split", Note: "One tiny command and independent QA design"}})
	d.confirmRoute(routeDecisionForGates([]string{"quality", "blackbox"}))
	d.drive()
	development, input := planBatchAction(d, "command")
	design, qa := d.action("engine.qa.design.v6")
	material := d.run.WorkerMaterials[design]
	original, err := os.ReadFile(material.Path)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(input.Workspace.Path, "app.go"), []byte("package main\n"), 0600); err != nil {
		t.Fatal(err)
	}
	d.business(development, protocol.ValidationResult{Binding: input.Binding, Status: "PASS", Development: batchEvidence(input)})
	deadline := time.Now().Add(15 * time.Second)
	for {
		d.run, err = d.f.Drive()
		if err != nil {
			t.Fatal(err)
		}
		if len(d.run.FullTestApprovalRequired) == 1 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("original suite never reached its local approval wait")
		}
		time.Sleep(10 * time.Millisecond)
	}
	checks := FullTestChecks(d.run)
	if len(checks) != 1 || checks[0].ActionID != d.run.FullTestApprovalRequired[0] {
		t.Fatal("approval wait lost its original suite", checks)
	}
	intent := checks[0]
	directory := filepath.Join(d.f.stateDir, "checks", strings.ReplaceAll(intent.ActionID, ":", "-"))
	for attempt := range 2 {
		if attempt != 0 {
			d.f, err = Open(d.f.root, d.f.runID)
			if err != nil {
				t.Fatal(err)
			}
		}
		d.run, err = d.f.Drive()
		if err != nil || d.run.RunID != d.f.runID || len(d.run.FullTestApprovalRequired) != 1 || d.run.FullTestApprovalRequired[0] != intent.ActionID {
			t.Fatal("local approval wait became a global failure", d.run.RunID, err)
		}
		if _, pending := d.run.PendingActions[design]; !pending || d.run.WorkerMaterials[design] != material {
			t.Fatal("independent signed QA work was lost during the suite wait")
		}
		body, err := os.ReadFile(material.Path)
		if err != nil || !bytes.Equal(body, original) {
			t.Fatal("waiting changed original QA material", err)
		}
		for _, name := range []string{"request.json", "owner", "process.json", "exit.json"} {
			if _, err := os.Stat(filepath.Join(directory, name)); !os.IsNotExist(err) {
				t.Fatal("unapproved suite acquired an execution effect", name, err)
			}
		}
	}
	manifest := simpleManifest(qa)
	d.business(design, protocol.ValidationResult{Binding: qa.Binding, Status: "PASS", Manifest: &manifest})
	d.run, err = d.f.Drive()
	if err != nil || len(d.run.FullTestApprovalRequired) != 1 {
		t.Fatal("accepting parallel QA lost the independent full-suite wait", err)
	}
	state := driverState(t, d)
	if state.Results[design].Validation == nil || !reflect.DeepEqual(state.Results[design].Validation.Manifest, &manifest) {
		t.Fatal("parallel QA result was not accepted through its original business path")
	}
	if _, pending := d.run.PendingActions[design]; pending {
		t.Fatal("accepted parallel QA work remains pending")
	}
	d.fullTestConfirmation = confirmTinyProjectFullTests
	d.confirmFullTest(intent.ActionID)
	state = driverState(t, d)
	result := observeDevelopmentCheck(t, d.f, state, intent, true)
	if result.ExitCode != 0 || result.StdoutText != "suite" || result.StderrText != "detail" {
		t.Fatal("authorized original full check lost its real dual-stream receipt", result)
	}
	reopened, err := Open(d.f.root, d.f.runID)
	if err != nil {
		t.Fatal(err)
	}
	if replay := observeDevelopmentCheck(t, reopened, state, intent, true); !reflect.DeepEqual(replay, result) {
		t.Fatal("reopened suite did not retain the original result")
	}
	body, err := os.ReadFile(filepath.Join(result.WorkingDirectory, "suite-executions"))
	if err != nil || string(body) != "x" {
		t.Fatal("authorized original check executed more than once", string(body), err)
	}
}
