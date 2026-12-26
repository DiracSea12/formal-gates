package app

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	proofcodec "formal-gates/internal/harness/proof"
	"formal-gates/internal/jsondoc"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	goruntime "runtime"
	"slices"
	"strings"
	"testing"
	"time"

	"formal-gates/internal/app/runstate"
	developmentplan "formal-gates/internal/engine/plan"
	"formal-gates/internal/engine/qa"
	commandfixture "formal-gates/internal/engine/testkit/command"
	"formal-gates/internal/engine/vcs"
	"formal-gates/internal/engine/worker"
	"formal-gates/internal/engine/workflow"
	"formal-gates/internal/harness"
)

func developmentCheckFixture(t *testing.T, checks ...developmentplan.DevelopmentCheck) (*Application, *workflow.State, string) {
	t.Helper()
	root := t.TempDir()
	snapshotRepoCommits(t, root)
	if err := os.WriteFile(filepath.Join(root, "app.txt"), []byte("source"), 0600); err != nil {
		t.Fatal(err)
	}
	for _, args := range [][]string{{"add", "app.txt"}, {"commit", "-qm", "Check source"}} {
		if out, err := (vcs.ExecRunner{}).RunRaw(root, "git", nil, args...); err != nil {
			t.Fatalf("check source %v %s", err, out)
		}
	}
	out, err := (vcs.ExecRunner{}).RunRaw(root, "git", nil, "rev-parse", "HEAD")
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

	d.confirmRoute(routeDecisionForGates([]string{"quality"}))
	d.drive()
	action, input := planBatchAction(d, "command")
	if err := os.WriteFile(filepath.Join(input.Workspace.Path, "app.go"), []byte("package main // delivered input\n"), 0600); err != nil {
		t.Fatal(err)
	}
	d.recordBusinessResult(action, workflow.ValidationResult{Binding: input.Binding, Status: "PASS", Development: batchEvidence(input)})
	state := issuedCheckState(t, d.f)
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
			digest, err := jsondoc.CanonicalDigest(request)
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
				process.Alive, err = proofcodec.ObserveSupervisor(directory, digest, false)
				unlock()
				if errors.Is(err, os.ErrNotExist) {
					time.Sleep(10 * time.Millisecond) // An issued check is still starting.
					continue
				}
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

// issuedCheckState advances the run to its first check and stops before the
// program launches it, so a test starts and observes that check itself.
func issuedCheckState(t *testing.T, f *Application) *workflow.State {
	t.Helper()
	unlock, err := f.acquireNativeWindow()
	if err != nil {
		t.Fatal(err)
	}
	defer unlock()
	for {
		if _, _, err := f.engine.Drive(runstate.Observation{}); err != nil {
			t.Fatal(err)
		}
		state := driverStateOf(t, f)
		for _, intent := range state.PendingHostActions {
			if intent.Adapter != nil && intent.Adapter.Operation == "op.check" {
				return state
			}
		}
		if progress, err := f.driveNative(nil); err != nil || !progress {
			t.Fatal("the run issued no check for its delivered batch", err)
		}
	}
}

func developmentCheckIntent(t *testing.T, f *Application, s *workflow.State, base, action, command string) workflow.HostActionIntent {
	t.Helper()
	intents := []workflow.HostActionIntent{}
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
		var parameters workflow.CheckParameters
		if err := decodeNativeParams(intent, &parameters); err != nil {
			t.Fatal(err)
		}
		if parameters.Check.ID == action && parameters.Check.Command == command {
			return intent
		}
	}
	t.Fatalf("check %s is not in the original approved contract", action)
	return workflow.HostActionIntent{}
}

func observeDevelopmentCheck(t *testing.T, f *Application, s *workflow.State, intent workflow.HostActionIntent, execute bool) workflow.CheckEvidence {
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

func assertCheckLauncher(t *testing.T, f *Application, result workflow.CheckEvidence) {
	t.Helper()
	body, err := os.ReadFile(filepath.Join(result.Directory, "fixture-supervise-launcher"))
	if err != nil || !vcs.SamePath(string(body), f.admission.LauncherPath) {
		t.Fatalf("check ran outside its registered launcher: %q, expected %q: %v", body, f.admission.LauncherPath, err)
	}
}

// A supervisor that takes long to start is not launched again meanwhile, and
// one that ended before it claimed its check is.
func TestStartingCheckIsLaunchedOnce(t *testing.T) {
	requireEndToEnd(t)
	gate := t.TempDir()
	t.Setenv("FORMAL_GATES_TEST_SUPERVISOR_GATE", gate)
	f, s, _ := developmentCheckFixture(t)
	id := ""
	for action, intent := range s.PendingHostActions {
		if intent.Adapter != nil && intent.Adapter.Operation == "op.check" {
			id = action
		}
	}
	if err := os.WriteFile(filepath.Join(gate, "directory"), []byte(f.checkDirectory(id)), 0600); err != nil {
		t.Fatal(err)
	}
	launched := func() int {
		t.Helper()
		if _, err := f.Drive(); err != nil {
			t.Fatal(err)
		}
		supervisors, err := filepath.Glob(filepath.Join(gate, "supervise-*"))
		if err != nil {
			t.Fatal(err)
		}
		return len(supervisors)
	}
	for launched() == 0 {
		time.Sleep(10 * time.Millisecond)
	}
	for range 5 {
		launched()
	}
	if err := os.WriteFile(filepath.Join(gate, "release"), nil, 0600); err != nil {
		t.Fatal(err)
	}
	for {
		count := launched()
		state, err := f.engine.Load()
		if err != nil {
			t.Fatal(err)
		}
		if state.State.HostActionReceipts[id].Status == workflow.HostActionStatusExecuted {
			if count != 1 {
				t.Fatalf("the check was launched %d times while its supervisor started", count)
			}
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
}

func TestDevelopmentCheckExactCommandAndObservedReceipt(t *testing.T) {
	requireEndToEnd(t)
	t.Parallel()
	command := commandfixture.Shell("printf '%s' 'a b' | cat > generated; printf x >> executions; printf '%s' 'a b'", "[IO.File]::WriteAllText('generated','a b'); [IO.File]::AppendAllText('executions','x'); [Console]::Write('a b')")
	f, s, base := developmentCheckFixture(t, developmentplan.DevelopmentCheck{ID: "quoted", Purpose: developmentplan.CheckFullBuild, Command: command}, developmentplan.DevelopmentCheck{ID: "dependent", Purpose: developmentplan.CheckFullTests, Command: commandfixture.Shell("test \"$(cat generated)\" = 'a b'; printf 'dependent'", "if ([IO.File]::ReadAllText('generated') -cne 'a b') { exit 1 }; [Console]::Write('dependent')")})
	intent := developmentCheckIntent(t, f, s, base, "quoted", command)
	first := observeDevelopmentCheck(t, f, s, intent, true)
	assertCheckLauncher(t, f, first)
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
	operation, err := qa.CommandOperation(command)
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(request.Argv, operation.Argv) || request.Cwd != first.WorkingDirectory {
		t.Fatalf("actual command transport %#v", request)
	}
	shell, err := exec.LookPath(operation.Argv[0])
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
	toolMatches := first.Tool == tool
	if goruntime.GOOS == "windows" {
		toolMatches = strings.EqualFold(first.Tool, tool)
	}
	if !toolMatches || first.Tool != receipt.Tool || first.Environment != receipt.Environment || first.Invocation != string(invocation) || first.WorkingDirectory != request.Cwd {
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
	dependent := developmentCheckIntent(t, f, s, base, "dependent", commandfixture.Shell("test \"$(cat generated)\" = 'a b'; printf 'dependent'", "if ([IO.File]::ReadAllText('generated') -cne 'a b') { exit 1 }; [Console]::Write('dependent')"))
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
	altered["argv"] = commandfixture.Invocation(commandfixture.Shell("true", "exit 0"))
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
	f, s, base := developmentCheckFixture(t, developmentplan.DevelopmentCheck{ID: "exit-comparison", Purpose: developmentplan.CheckFullBuild, Command: commandfixture.Shell("sh -c 'exit 2'; test $? -eq 1", "& $env:COMSPEC /D /C exit 2; if ($LASTEXITCODE -ne 1) { exit 1 }")}, developmentplan.DevelopmentCheck{ID: "tests", Purpose: developmentplan.CheckFullTests, Command: commandfixture.Shell("true", "exit 0")})
	intent := developmentCheckIntent(t, f, s, base, "exit-comparison", commandfixture.Shell("sh -c 'exit 2'; test $? -eq 1", "& $env:COMSPEC /D /C exit 2; if ($LASTEXITCODE -ne 1) { exit 1 }"))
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

func TestDevelopmentCheckRecoversCompleteStagedExit(t *testing.T) {
	requireEndToEnd(t)
	t.Parallel()
	command := commandfixture.Shell("printf x >> executions; printf output; printf diagnostic >&2", "[IO.File]::AppendAllText('executions','x'); [Console]::Write('output'); [Console]::Error.Write('diagnostic')")
	f, s, base := developmentCheckFixture(t, developmentplan.DevelopmentCheck{ID: "staged", Purpose: developmentplan.CheckFullBuild, Command: command}, developmentplan.DevelopmentCheck{ID: "tests", Purpose: developmentplan.CheckFullTests, Command: commandfixture.Shell("true", "exit 0")})
	intent := developmentCheckIntent(t, f, s, base, "staged", command)
	before := observeDevelopmentCheck(t, f, s, intent, true)
	if before.ExitCode != 0 || before.StdoutText != "output" || before.StderrText != "diagnostic" {
		t.Fatalf("actual streams were not produced: %+v", before)
	}
	deadline := time.Now().Add(5 * time.Second)
	for proofcodec.SupervisorAlive(before.Directory) {
		if time.Now().After(deadline) {
			t.Fatal("original check supervisor did not finish")
		}
		time.Sleep(10 * time.Millisecond)
	}
	exitPath := filepath.Join(before.Directory, "exit.json")
	stagedPath := filepath.Join(before.Directory, ".atomic-1.tmp")
	if err := os.Rename(exitPath, stagedPath); err != nil {
		t.Fatal(err)
	}
	original, err := os.ReadFile(stagedPath)
	if err != nil {
		t.Fatal(err)
	}
	write := func(path string, body []byte) {
		t.Helper()
		if err := os.WriteFile(path, body, 0600); err != nil {
			t.Fatal(err)
		}
	}
	reopened := *f
	completeIntent := func(state *workflow.State) (bool, error) {
		t.Helper()
		unlock, err := reopened.acquireWriteWindow()
		if err != nil {
			t.Fatal(err)
		}
		defer unlock()
		return reopened.completeNativeIntent(state, intent, false)
	}
	reject := func(message string) {
		t.Helper()
		unlock, err := reopened.acquireWriteWindow()
		if err != nil {
			t.Fatal(err)
		}
		defer unlock()
		var invoked bool
		_, complete, err := reopened.checkEvidence(s, intent, true, &invoked)
		if complete || invoked || err == nil || !strings.Contains(err.Error(), message) {
			t.Fatalf("unqualified receipt admitted: complete=%t invoked=%t error=%v", complete, invoked, err)
		}
		if _, err := os.Stat(exitPath); !os.IsNotExist(err) {
			t.Fatalf("unqualified receipt was published: %v", err)
		}
	}
	write(stagedPath, original[:len(original)-1])
	reject("unknown without an exit receipt")
	if complete, err := completeIntent(s); complete || err == nil || !strings.Contains(err.Error(), "unknown without an exit receipt") {
		t.Fatalf("lost publication did not retain its original unknown owner: %t, %v", complete, err)
	}
	unknown, err := reopened.engine.Load()
	if err != nil {
		t.Fatal(err)
	}
	if receipt := unknown.State.HostActionReceipts[intent.ActionID]; receipt.Status != workflow.HostActionStatusUnknown || receipt.PayloadDigest != intent.PayloadDigest {
		t.Fatalf("missing original UNKNOWN receipt: %+v", receipt)
	}
	write(stagedPath, bytes.Replace(original, []byte(before.RequestDigest), []byte(strings.Repeat("0", 64)), 1))
	reject("unknown without an exit receipt")
	write(stagedPath, append(bytes.Clone(original), '\n'))
	reject("unknown without an exit receipt")
	var extended map[string]any
	write(stagedPath, original)
	if err := readCheckDocument(stagedPath, &extended); err != nil {
		t.Fatal(err)
	}
	startedAt := extended["started_at"]
	extended["started_at"] = 1
	tooEarly, err := jsondoc.CanonicalJSON(extended)
	if err != nil {
		t.Fatal(err)
	}
	write(stagedPath, tooEarly)
	reject("unknown without an exit receipt")
	extended["started_at"] = startedAt
	write(stagedPath, original)
	stdoutPath := filepath.Join(before.Directory, "stdout.log")
	write(stdoutPath, []byte("changed"))
	reject("EVIDENCE_CHANGED: stdout.log")
	write(stdoutPath, []byte(before.StdoutText))
	copyPath := filepath.Join(before.Directory, ".atomic-2.tmp")
	write(copyPath, original)
	reject("multiple staged exit receipts")
	if err := os.Remove(copyPath); err != nil {
		t.Fatal(err)
	}
	extended["execution_note"] = "preserve additional exit evidence"
	recoverable, err := jsondoc.CanonicalJSON(extended)
	if err != nil {
		t.Fatal(err)
	}
	write(stagedPath, recoverable)
	if complete, err := completeIntent(unknown.State); !complete || err != nil {
		t.Fatalf("original typed check receipt did not advance: %t, %v", complete, err)
	}
	recovered, err := reopened.engine.Load()
	if err != nil {
		t.Fatal(err)
	}
	receipt := recovered.State.HostActionReceipts[intent.ActionID]
	var accepted workflow.CheckEvidence
	if err := decodeReceiptEvidence(receipt, &accepted); err != nil || receipt.Status != workflow.HostActionStatusExecuted || !reflect.DeepEqual(accepted, before) {
		t.Fatalf("typed accepted check differs from the original evidence: %+v, %v", accepted, err)
	}
	if after := observeDevelopmentCheck(t, &reopened, recovered.State, intent, false); !reflect.DeepEqual(after, before) {
		t.Fatalf("original execution evidence changed: %+v, want %+v", after, before)
	}
	if advanced, err := completeIntent(recovered.State); advanced || err != nil {
		t.Fatalf("replay advanced an accepted check: %t, %v", advanced, err)
	}
	if final, err := os.ReadFile(exitPath); err != nil || !bytes.Equal(final, recoverable) {
		t.Fatalf("exit receipt did not retain its original bytes: %v", err)
	}
	if _, err := os.Stat(stagedPath); !os.IsNotExist(err) {
		t.Fatalf("staged receipt remained after publication: %v", err)
	}
	if count, err := os.ReadFile(filepath.Join(before.WorkingDirectory, "executions")); err != nil || string(count) != "x" {
		t.Fatalf("recovery repeated the original command: %q, %v", count, err)
	}
}

func TestDevelopmentCheckAbortSettlesProcess(t *testing.T) {
	requireEndToEnd(t)
	t.Parallel()
	f, s, base := developmentCheckFixture(t, developmentplan.DevelopmentCheck{ID: "cancel", Purpose: developmentplan.CheckFullBuild, Command: commandfixture.Shell("printf 'started'; sleep 10", "[Console]::Write('started'); Start-Sleep -Seconds 10")}, developmentplan.DevelopmentCheck{ID: "tests", Purpose: developmentplan.CheckFullTests, Command: commandfixture.Shell("true", "exit 0")})
	intent := developmentCheckIntent(t, f, s, base, "cancel", commandfixture.Shell("printf 'started'; sleep 10", "[Console]::Write('started'); Start-Sleep -Seconds 10"))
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
	s.Decisions = map[string]workflow.RecordedDecision{"abort": {Control: workflow.ControlAbort, Choice: "abort", Revision: 1}}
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
			command := commandfixture.Shell("printf '%s' 'a b' | cat; sh -c 'exit 2'; test $? -eq 2", "[Console]::Write('a b'); & $env:COMSPEC /D /C exit 2; if ($LASTEXITCODE -ne 2) { exit 1 }; exit 0")
			if !successful {
				command = commandfixture.Shell("printf '%s' 'a b' | cat; sh -c 'exit 2'; test $? -eq 1", "[Console]::Write('a b'); & $env:COMSPEC /D /C exit 2; if ($LASTEXITCODE -ne 1) { exit 1 }; exit 0")
			}
			plan.Batches[0].Checks[0].Command = command
			consumer := plan.Batches[0]
			consumer.ID = "consumer"
			consumer.DependsOn = []string{plan.Batches[0].ID}
			consumer.Subtasks = []developmentplan.DevelopmentSubtask{{ID: "consume", Description: "Consume verified command"}}
			consumer.Artifacts = []string{"consumer.go"}
			plan.Batches = append(plan.Batches, consumer)
			d := nativeMasterAt(t, root, base, nil)
			d.reviewPass(plan)

			d.confirmRoute(routeDecisionForGates([]string{"quality"}))
			d.drive()
			action, input := planBatchAction(d, "command")
			if err := os.WriteFile(filepath.Join(input.Workspace.Path, "app.go"), []byte("package main // implemented input\n"), 0600); err != nil {
				t.Fatal(err)
			}
			d.business(action, workflow.ValidationResult{Binding: input.Binding, Status: "PASS", Development: batchEvidence(input)})
			sourceState := driverState(t, d)
			if sourceState.Results[action].Outcome != workflow.OutcomePass {
				t.Fatal("original editor result changed")
			}
			var receipt workflow.HostActionReceipt
			var executed workflow.CheckEvidence
			deadline := time.Now().Add(30 * time.Second)
			for {
				if time.Now().After(deadline) {
					t.Fatalf("public workflow produced no check receipt before deadline: %#v", d.run.Next)
				}
				d.drive()
				state := driverState(t, d)
				for _, observed := range state.HostActionReceipts {
					if observed.AdapterOperation != "op.check" || observed.Status != workflow.HostActionStatusExecuted {
						continue
					}
					intent := state.ReconciledEffects[observed.ActionID].Intent
					if intent == nil {
						t.Fatal("executed check lacks its original signed intent")
					}
					var parameters workflow.CheckParameters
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
				found := false
				for gate, input := range d.run.ValidationInputs {
					if input.Gate == nil {
						continue
					}
					material, err := readWorkerMaterial(d.run.WorkerMaterials[gate])
					if err != nil {
						t.Fatal(err)
					}
					for _, result := range material.Input.CheckResults {
						if result.Check.Command == command {
							found = true
							if !jsonValuesEqual(result.Evidence, executed) || result.Evidence.SourceIdentity != input.Gate.Candidate.Identity || result.Evidence.SourceDigest != input.Gate.Candidate.Digest {
								t.Fatal("gate received another source's check evidence", result)
							}
						}
					}
				}
				if !found {
					t.Fatal("public gate material omitted its original executed check")
				}
				passDevelopmentBatchGates(d)
			}
			state := driverState(t, d)
			if state.Results[action].Outcome != workflow.OutcomePass {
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
			reopened, err := testDependencies().Open(root, d.f.runID)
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
			if snap.State.HostActionReceipts[receipt.ActionID].Digest != receipt.Digest || snap.State.Results[action].Outcome != workflow.OutcomePass {
				t.Fatal("reopen changed execution or raw editor result")
			}
			retainNativeEvidence(t, reopened)
		})
	}
}

func TestDevelopmentCheckSourceChangeCannotProveInput(t *testing.T) {
	requireEndToEnd(t)
	t.Parallel()
	f, s, base := developmentCheckFixture(t, developmentplan.DevelopmentCheck{ID: "source-change", Purpose: developmentplan.CheckFullBuild, Command: commandfixture.Shell("printf changed > app.txt; printf 'exit zero'", "[IO.File]::WriteAllText('app.txt','changed'); [Console]::Write('exit zero')")}, developmentplan.DevelopmentCheck{ID: "tests", Purpose: developmentplan.CheckFullTests, Command: commandfixture.Shell("true", "exit 0")})
	intent := developmentCheckIntent(t, f, s, base, "source-change", commandfixture.Shell("printf changed > app.txt; printf 'exit zero'", "[IO.File]::WriteAllText('app.txt','changed'); [Console]::Write('exit zero')"))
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
	consumer.Subtasks = []developmentplan.DevelopmentSubtask{{ID: "consume", Description: "Consume verified implementation"}}
	consumer.Artifacts, consumer.Checks = []string{"consumer.go"}, commandPlan().Batches[0].Checks
	plan.Batches = append(plan.Batches, consumer)
	d.reviewPass(plan)

	d.confirmRoute(routeDecisionForGates([]string{"quality"}))
	d.drive()
	action, input := planBatchAction(d, "command")
	if err := os.WriteFile(filepath.Join(input.Workspace.Path, "app.go"), []byte("package main // implemented input\n"), 0600); err != nil {
		t.Fatal(err)
	}
	evidence := batchEvidence(input)
	evidence.Commands = []string{commandfixture.Shell("printf 'actual build'", "[Console]::Write('actual build')"), commandfixture.Shell("./missing-project-test", `& .\missing-project-test`)}
	d.business(action, workflow.ValidationResult{Binding: input.Binding, Status: "PASS", Development: evidence})
	missingExit := 127
	if goruntime.GOOS == "windows" {
		missingExit = 1
	}
	var failed workflow.HostActionReceipt
	var failure workflow.CheckEvidence
	for attempt := 0; failed.ActionID == ""; attempt++ {
		if attempt == 200 {
			t.Fatalf("the missing project test did not produce its actual failed check: wait=%+v asks=%+v", d.run.Next.Wait, d.run.PendingAsks)
		}
		d.drive()
		state := driverState(t, d)
		for _, receipt := range state.HostActionReceipts {
			if receipt.AdapterOperation != "op.check" || receipt.Status != workflow.HostActionStatusExecuted {
				continue
			}
			var observed workflow.CheckEvidence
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
	reopened, err := testDependencies().Open(root, d.f.runID)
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
	correction.Commands = []string{evidence.Commands[0], commandfixture.Shell("printf 'actual tests'", "[Console]::Write('actual tests')")}
	accepted := d.submit(workflow.Event{Kind: workflow.KindWorkerResult, Result: &workflow.WorkerResultPayload{ActionID: action, Provider: d.host(), Outcome: workflow.OutcomePass, PayloadDigest: string(d.eventID()), SourceResult: next.Development.Result.Digest, Validation: &workflow.ValidationResult{Binding: next.Binding, Status: "PASS", Development: correction}}})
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
		if receipt.AdapterOperation != "op.check" || receipt.Status != workflow.HostActionStatusExecuted {
			continue
		}
		var observed workflow.CheckEvidence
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
			argv = []string{"cmd.exe", "/D", "/S", "/C", `.\app.cmd run ` + value}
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
		if state.Tasks[input.Binding.Task].Status == workflow.TaskTerminal {
			break
		}
	}
	if len(state.Results[action].Validation.Development.Paths) != 0 {
		t.Fatal("new calls invented file changes")
	}
	checked := 0
	for _, receipt := range state.HostActionReceipts {
		if receipt.AdapterOperation != "op.check" || receipt.Status != workflow.HostActionStatusExecuted {
			continue
		}
		var value workflow.CheckEvidence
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

func TestFullTestRunsOnceAfterReopen(t *testing.T) {
	requireEndToEnd(t)
	t.Parallel()
	build := developmentplan.DevelopmentCheck{ID: "source-build", Purpose: developmentplan.CheckFullBuild, Command: commandfixture.Shell("printf build", "[Console]::Write('build')")}
	suite := developmentplan.DevelopmentCheck{ID: "suite", Purpose: developmentplan.CheckFullTests, Command: commandfixture.Shell("printf full >> suite-executions; printf full; printf detail >&2", "[IO.File]::AppendAllText('suite-executions','full'); [Console]::Write('full'); [Console]::Error.Write('detail')")}
	f, state, base := developmentCheckFixture(t, build, suite)
	first := developmentCheckIntent(t, f, state, base, build.ID, build.Command)
	if result := observeDevelopmentCheck(t, f, state, first, true); result.ExitCode != 0 {
		t.Fatal(result)
	}
	if _, err := f.Drive(); err != nil {
		t.Fatal(err)
	}
	snapshot, err := f.engine.Load()
	if err != nil {
		t.Fatal(err)
	}
	state = snapshot.State
	intent := developmentCheckIntent(t, f, state, base, suite.ID, suite.Command)
	if _, err := os.Stat(filepath.Join(f.checkDirectory(intent.ActionID), "request.json")); err != nil {
		t.Fatal("confirmed complete check did not start through Drive", err)
	}
	result := observeDevelopmentCheck(t, f, state, intent, true)
	if result.ExitCode != 0 || result.StdoutText != "full" || result.StderrText != "detail" || result.SourceIdentity == "" || result.SourceDigest == "" {
		t.Fatal("complete check did not execute its original contract", result)
	}
	for _, ask := range state.PendingAsks {
		if ask.Validation != nil && ask.Validation.Kind == developmentplan.CheckFullTests {
			t.Fatal("project contract acquired a separate full-test authorization obligation")
		}
	}
	reopened, err := testDependencies().Open(f.root, f.runID)
	if err != nil {
		t.Fatal(err)
	}
	if replay := observeDevelopmentCheck(t, reopened, state, intent, true); !reflect.DeepEqual(result, replay) {
		t.Fatal("reopen changed the original complete-check receipt")
	}
	body, err := os.ReadFile(filepath.Join(result.WorkingDirectory, "suite-executions"))
	if err != nil || string(body) != "full" {
		t.Fatal("complete check did not execute exactly once", string(body), err)
	}
}

func TestFullTestKeepsParallelQA(t *testing.T) {
	requireEndToEnd(t)
	t.Parallel()
	d := nativeMasterDriver(t)
	plan := commandPlan()
	build := developmentplan.DevelopmentCheck{ID: "build", Purpose: developmentplan.CheckFullBuild, Command: commandfixture.Shell("printf build", "[Console]::Write('build')")}
	suite := developmentplan.DevelopmentCheck{ID: "suite", Purpose: developmentplan.CheckFullTests, Command: commandfixture.Shell("printf x >> suite-executions; printf suite; printf detail >&2", "[IO.File]::AppendAllText('suite-executions','x'); [Console]::Write('suite'); [Console]::Error.Write('detail')")}
	plan.Batches[0].Checks = []developmentplan.DevelopmentCheck{build, suite}
	passPreDevelopmentReviews(t, d, plan)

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
	d.business(development, workflow.ValidationResult{Binding: input.Binding, Status: "PASS", Development: batchEvidence(input)})
	deadline := time.Now().Add(15 * time.Second)
	var intent workflow.HostActionIntent
	for intent.ActionID == "" {
		d.run, err = d.f.Drive()
		if err != nil {
			t.Fatal(err)
		}
		if checks := fullTestChecks(d.run); len(checks) == 1 {
			intent = checks[0]
		}
		if time.Now().After(deadline) {
			t.Fatal("original complete check was not issued")
		}
	}
	if _, pending := d.run.PendingActions[design]; !pending || d.run.WorkerMaterials[design] != material {
		t.Fatal("complete check lost independent signed QA work")
	}
	body, err := os.ReadFile(material.Path)
	if err != nil || !bytes.Equal(body, original) {
		t.Fatal("check execution changed original QA material", err)
	}
	manifest := simpleManifest(qa)
	d.business(design, workflow.ValidationResult{Binding: qa.Binding, Status: "PASS", Manifest: &manifest})
	d.run, err = d.f.Drive()
	if err != nil {
		t.Fatal("accepting parallel QA failed during complete checks", err)
	}
	state := driverState(t, d)
	if state.Results[design].Validation == nil || !reflect.DeepEqual(state.Results[design].Validation.Manifest, &manifest) {
		t.Fatal("parallel QA result was not accepted through its original business path")
	}
	if _, pending := d.run.PendingActions[design]; pending {
		t.Fatal("accepted parallel QA work remains pending")
	}
	state = driverState(t, d)
	result := observeDevelopmentCheck(t, d.f, state, intent, true)
	if result.ExitCode != 0 || result.StdoutText != "suite" || result.StderrText != "detail" {
		t.Fatal("authorized original full check lost its real dual-stream receipt", result)
	}
	reopened, err := testDependencies().Open(d.f.root, d.f.runID)
	if err != nil {
		t.Fatal(err)
	}
	if replay := observeDevelopmentCheck(t, reopened, state, intent, true); !reflect.DeepEqual(replay, result) {
		t.Fatal("reopened suite did not retain the original result")
	}
	body, err = os.ReadFile(filepath.Join(result.WorkingDirectory, "suite-executions"))
	if err != nil || string(body) != "x" {
		t.Fatal("authorized original check executed more than once", string(body), err)
	}
}

func TestCheckExecutionRequestPreservesCanonicalDocument(t *testing.T) {
	request := &checkExecutionRequest{Kind: "approved-development-check", Argv: []string{"tool", "<中文>"}, Cwd: "workspace", Environment: map[string]string{"PATH": "tools"}, ParametersDigest: "approved", Engine: checkEngine{Root: "root", RunID: "run", ActionID: "action"}}
	for _, input := range []string{"", "sha256:input"} {
		request.QAPreparationInput = input
		body, err := jsondoc.CanonicalBody(request)
		if err != nil {
			t.Fatal(err)
		}
		document, err := request.document()
		if err != nil {
			t.Fatal(err)
		}
		projected, err := jsondoc.CanonicalJSON(document)
		if err != nil {
			t.Fatal(err)
		}
		if !bytes.Equal(body, projected) {
			t.Fatalf("typed request %s differs from document %s", body, projected)
		}
	}
}

func checkRequestDocument(t *testing.T, request *checkExecutionRequest) map[string]any {
	t.Helper()
	document, err := request.document()
	if err != nil {
		t.Fatal(err)
	}
	return document
}

// fullTestChecks lists pending complete-project test invocations.
func fullTestChecks(run Run) []workflow.HostActionIntent {
	var checks []workflow.HostActionIntent
	for _, intent := range run.AdapterIntents {
		if intent.Adapter == nil || intent.Adapter.Operation != "op.check" {
			continue
		}
		var parameters workflow.CheckParameters
		if decodeNativeParams(intent, &parameters) == nil && parameters.Check.Purpose == developmentplan.CheckFullTests {
			checks = append(checks, intent)
		}
	}
	slices.SortFunc(checks, func(a, b workflow.HostActionIntent) int {
		return strings.Compare(a.ActionID, b.ActionID)
	})
	return checks
}
