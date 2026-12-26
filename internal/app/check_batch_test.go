package app

import (
	"errors"
	"fmt"
	"os"
	"path"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"formal-gates/internal/engine/qa"
	"formal-gates/internal/engine/testkit"
	commandfixture "formal-gates/internal/engine/testkit/command"
	"formal-gates/internal/engine/workflow"
	proofcodec "formal-gates/internal/harness/proof"
)

// heldCommand ends its check only once release exists, so that a test decides
// which checks end together.
func heldCommand(release, posix, powershell string) string {
	hold, shell := heldScripts(release)
	return commandfixture.Shell(hold+posix, shell+powershell)
}

// heldScripts wait until release exists. A test that fails or times out never
// creates it, so the wait also ends with the directory of release and with the
// test process.
func heldScripts(release string) (posix, powershell string) {
	release = filepath.ToSlash(release)
	directory := path.Dir(release)
	posix = fmt.Sprintf("while [ ! -e '%s' ] && [ -d '%s' ] && kill -0 %d 2>/dev/null; do sleep 0.05; done; ", release, directory, os.Getpid())
	powershell = fmt.Sprintf("while (-not (Test-Path '%s') -and (Test-Path '%s') -and (Get-Process -Id %d -ErrorAction SilentlyContinue)) { Start-Sleep -Milliseconds 50 }; ", release, directory, os.Getpid())
	return posix, powershell
}

// waitsFor recognizes the checks whose own command waits for release. The run
// executes other checks beside them, such as the project checks of its final
// candidate, and those end by themselves.
func waitsFor(release string) func(workflow.CheckParameters) bool {
	return func(p workflow.CheckParameters) bool {
		command := p.Check.Command
		if p.QA != nil {
			command = p.QA.Operation.Command
		}
		return strings.Contains(command, "'"+filepath.ToSlash(release)+"'")
	}
}

// comparesRepair recognizes the comparisons of a repair with the approved cases.
func comparesRepair(p workflow.CheckParameters) bool { return p.Repair != nil }

// startedChecks drives the run until count held checks execute at once and
// every other check it issued is recorded.
func startedChecks(t *testing.T, d *validationDriver, count int, held func(workflow.CheckParameters) bool) []workflow.HostActionIntent {
	t.Helper()
	for deadline := time.Now().Add(10 * time.Minute); time.Now().Before(deadline); time.Sleep(50 * time.Millisecond) {
		if _, err := d.f.Drive(); err != nil {
			t.Fatal(err)
		}
		state := driverState(t, d)
		var started []workflow.HostActionIntent
		others := false
		for id, intent := range state.PendingHostActions {
			if intent.Adapter == nil || intent.Adapter.Operation != "op.check" || state.HostActionReceipts[id].ActionID != "" {
				continue
			}
			claimed, err := proofcodec.JobClaimed(d.f.checkDirectory(id))
			if err != nil {
				t.Fatal(err)
			}
			if claimed && held(checkParametersOf(t, intent)) {
				started = append(started, intent)
			} else {
				others = true
			}
		}
		if len(started) == count && !others {
			return started
		}
	}
	t.Fatalf("the run did not start %d checks at once: %+v", count, driverState(t, d).PendingHostActions)
	return nil
}

// endChecks lets the held checks end and waits for their exit receipts.
func endChecks(t *testing.T, f *Application, release string, checks []workflow.HostActionIntent) {
	t.Helper()
	if err := os.WriteFile(release, nil, 0600); err != nil {
		t.Fatal(err)
	}
	deadline := time.Now().Add(time.Minute)
	for _, check := range checks {
		for {
			if _, err := os.Stat(f.checkExitPath(check.ActionID)); err == nil {
				break
			}
			if time.Now().After(deadline) {
				t.Fatalf("check %s did not end", check.ActionID)
			}
			time.Sleep(20 * time.Millisecond)
		}
	}
}

// issuedTogether requires one commit to have issued the checks, each as an
// action of its own.
func issuedTogether(t *testing.T, checks []workflow.HostActionIntent) {
	t.Helper()
	for _, check := range checks[1:] {
		if check.Revision != checks[0].Revision || check.ActionID == checks[0].ActionID || check.Correlation == checks[0].Correlation {
			t.Fatalf("checks that were ready together were not issued by one commit as separate actions: %+v", checks)
		}
	}
}

// recordedChecks requires one commit to have recorded the checks, and returns
// their evidence.
func recordedChecks(t *testing.T, state *workflow.State, checks []workflow.HostActionIntent) []workflow.CheckEvidence {
	t.Helper()
	var evidence []workflow.CheckEvidence
	var commit uint64
	for _, check := range checks {
		receipt := state.HostActionReceipts[check.ActionID]
		if receipt.Status != workflow.HostActionStatusExecuted || receipt.PayloadDigest != check.PayloadDigest {
			t.Fatalf("ended check %s is not recorded: %+v", check.ActionID, receipt)
		}
		recorded := state.Events["native:"+check.ActionID].Acceptance.Revision
		if commit == 0 {
			commit = recorded
		}
		if recorded == 0 || recorded != commit {
			t.Fatalf("checks that ended together were recorded by commits %d and %d", commit, recorded)
		}
		var fact workflow.CheckEvidence
		if err := decodeReceiptEvidence(receipt, &fact); err != nil {
			t.Fatal(err)
		}
		evidence = append(evidence, fact)
	}
	return evidence
}

func checkParametersOf(t *testing.T, check workflow.HostActionIntent) workflow.CheckParameters {
	t.Helper()
	var p workflow.CheckParameters
	if err := decodeNativeParams(check, &p); err != nil {
		t.Fatal(err)
	}
	return p
}

// heldCases gives every case one held operation for each release. The output
// names the case and the operation, and an operation appends to executions.
func heldCases(releases ...string) func(*qa.AcceptanceManifest) {
	return func(m *qa.AcceptanceManifest) {
		for i := range m.Cases {
			m.Cases[i].Operations = nil
			for _, release := range releases {
				output := m.Cases[i].CaseID + "-" + filepath.Base(release)
				m.Cases[i].Operations = append(m.Cases[i].Operations, qa.Operation{Kind: qa.OperationShell, Command: heldCommand(release,
					`printf x >> "$FORMAL_GATES_QA_OUTPUT_DIR/executions"; printf `+output,
					`[IO.File]::AppendAllText(($env:FORMAL_GATES_QA_OUTPUT_DIR+'/executions'),'x'); [Console]::Write('`+output+`')`)})
			}
		}
	}
}

// providerQADriver takes a run on the named VCS to its approved cases.
func providerQADriver(t *testing.T, name string, configure func(*qa.AcceptanceManifest)) *validationDriver {
	t.Helper()
	if name == "git" {
		d, _ := nativeQACheckDriver(t, configure)
		return d
	}
	d, _ := startNativeProviderDriver(t, name)
	issueQAChecks(t, d, configure)
	return d
}

func TestChecksOfOneWorkspaceShareTheirCommits(t *testing.T) {
	requireEndToEnd(t)
	t.Parallel()
	for _, name := range []string{"git", "svn", "p4"} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			first, second := filepath.Join(t.TempDir(), "first"), filepath.Join(t.TempDir(), "second")
			d := providerQADriver(t, name, heldCases(first, second))
			var source workflow.CheckParameters
			for _, release := range []string{first, second} {
				checks := startedChecks(t, d, 2, waitsFor(release))
				issuedTogether(t, checks)
				endChecks(t, d.f, release, checks)
				if _, err := d.f.Drive(); err != nil {
					t.Fatal(err)
				}
				for i, evidence := range recordedChecks(t, driverState(t, d), checks) {
					p := checkParametersOf(t, checks[i])
					if source.WorkspaceID == "" {
						source = p
					}
					if evidence.WorkspaceID != source.WorkspaceID || evidence.SourceIdentity != source.SourceIdentity || evidence.SourceDigest != source.SourceDigest {
						t.Fatalf("a check lost the source it shares: %+v", evidence)
					}
					if evidence.Error != "" || evidence.ExitCode != 0 || evidence.StdoutText != p.QA.CaseID+"-"+filepath.Base(release) {
						t.Fatalf("case %s carries the evidence of another check: %+v", p.QA.CaseID, evidence)
					}
				}
			}
		})
	}
}

func TestCheckThatChangesItsSourceIsNamedInASharedCommit(t *testing.T) {
	requireEndToEnd(t)
	t.Parallel()
	for _, name := range []string{"git", "svn", "p4"} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			release := filepath.Join(t.TempDir(), "release")
			d := providerQADriver(t, name, func(m *qa.AcceptanceManifest) {
				heldCases(release)(m)
				m.Cases[0].Operations[0].Command = heldCommand(release,
					"chmod u+w app.go; printf changed > app.go",
					"[IO.File]::SetAttributes('app.go','Normal'); [IO.File]::WriteAllText('app.go','changed')")
			})
			checks := startedChecks(t, d, 2, waitsFor(release))
			endChecks(t, d.f, release, checks)
			if _, err := d.f.Drive(); err != nil {
				t.Fatal(err)
			}
			for _, evidence := range recordedChecks(t, driverState(t, d), checks) {
				if evidence.Error != "check changed an immutable source input: app.go" {
					t.Fatalf("evidence does not name the changed file: %+v", evidence)
				}
			}
		})
	}
}

// Members of a repair are edited in workspaces of their own, so their project
// checks and then their comparisons with the approved case run side by side.
func TestParallelRepairChecksShareTheirCommits(t *testing.T) {
	requireEndToEnd(t)
	t.Parallel()
	d, initial, id := nativeRepairReady(t, "P2", func(m *qa.AcceptanceManifest) {
		m.Cases[0].Operations = append(m.Cases[0].Operations, builtAppOperation("again"))
	})
	releases := t.TempDir()
	plan := repairBatchPlan("FINAL")
	for i := range plan.Batches {
		checks := slices.Clone(plan.Batches[i].Checks)
		checks[0].Command = heldCommand(filepath.Join(releases, "build"), "printf built", "[Console]::Write('built')")
		checks[1].Command = heldCommand(filepath.Join(releases, "tests"), "printf tested", "[Console]::Write('tested')")
		plan.Batches[i].Checks = checks
	}
	d.business(id, workflow.ValidationResult{Binding: initial.Binding, Status: "PASS", GranularityReview: plan})
	d.drive()
	members := map[string]workflow.ValidationInput{}
	for _, batch := range []string{"parser", "logging"} {
		action, input := planBatchAction(d, batch)
		members[action] = input
	}
	// The case runs the member's own program, which waits for the release that
	// its argument names, but not beyond the test, as heldScripts does.
	program := fmt.Sprintf(`package main

import (
	"os"
	"runtime"
	"syscall"
	"time"
)

func init() {
	const releases, test = %q, %d
	for len(os.Args) > 1 {
		if _, err := os.Stat(releases + os.Args[1]); err == nil {
			return
		}
		if _, err := os.Stat(releases); err != nil {
			return
		}
		process, err := os.FindProcess(test)
		if err != nil || runtime.GOOS != "windows" && process.Signal(syscall.Signal(0)) != nil {
			return
		}
		_ = process.Release()
		time.Sleep(20 * time.Millisecond)
	}
}
`, filepath.ToSlash(releases)+"/", os.Getpid())
	for action, input := range members {
		if err := os.WriteFile(filepath.Join(input.Workspace.Path, input.Development.Batch.ID+".go"), []byte(program), 0644); err != nil {
			t.Fatal(err)
		}
		evidence := batchEvidence(input)
		evidence.AffectedCases = []string{"normal"}
		d.business(action, workflow.ValidationResult{Binding: input.Binding, Status: "PASS", Development: evidence})
	}
	for _, stage := range []struct {
		release, output     string
		comparison, waiting bool
	}{
		{release: "build", output: "built"},
		{release: "tests", output: "tested", waiting: true},
		{release: "valid", comparison: true},
		{release: "again", comparison: true, waiting: true},
	} {
		held := comparesRepair
		if !stage.comparison {
			held = waitsFor(filepath.Join(releases, stage.release))
		}
		checks := startedChecks(t, d, 2, held)
		if stage.waiting {
			// Only the checks of the previous stage held these back.
			issuedTogether(t, checks)
		}
		endChecks(t, d.f, filepath.Join(releases, stage.release), checks)
		if _, err := d.f.Drive(); err != nil {
			t.Fatal(err)
		}
		sources := map[string]bool{}
		for i, evidence := range recordedChecks(t, driverState(t, d), checks) {
			if evidence.Error != "" || evidence.ExitCode != 0 || evidence.StdoutText != stage.output || evidence.SourceDigest != checkParametersOf(t, checks[i]).SourceDigest {
				t.Fatalf("member check carries wrong evidence: %+v", evidence)
			}
			sources[evidence.SourceDigest] = true
		}
		if len(sources) != 2 {
			t.Fatalf("the checks do not cover both members: %v", sources)
		}
	}
}

func TestInterruptedCheckCommitNeitherLosesNorRepeatsChecks(t *testing.T) {
	requireEndToEnd(t)
	t.Parallel()
	for _, point := range []testkit.FaultPoint{testkit.FaultBeforeCommit, testkit.FaultAfterCommit} {
		t.Run(string(point), func(t *testing.T) {
			t.Parallel()
			first, second := filepath.Join(t.TempDir(), "first"), filepath.Join(t.TempDir(), "second")
			d := providerQADriver(t, "git", heldCases(first, second))
			checks := startedChecks(t, d, 2, waitsFor(first))
			endChecks(t, d.f, first, checks)
			interruptNextCommit(t, d.f, point)
			if err := testkit.UntilProcessLost(func() error {
				_, err := d.f.Drive()
				return err
			}); !errors.Is(err, testkit.ErrProcessLost) {
				t.Fatal("the commit was not interrupted", err)
			}
			d.reopen()
			next := startedChecks(t, d, 2, waitsFor(second))
			issuedTogether(t, next)
			recordedChecks(t, driverState(t, d), checks)
			endChecks(t, d.f, second, next)
			if _, err := d.f.Drive(); err != nil {
				t.Fatal(err)
			}
			recordedChecks(t, driverState(t, d), next)
			for _, check := range next {
				var request struct {
					Environment map[string]string `json:"environment"`
				}
				if err := readCheckDocument(filepath.Join(d.f.checkDirectory(check.ActionID), "request.json"), &request); err != nil {
					t.Fatal(err)
				}
				body, err := os.ReadFile(filepath.Join(request.Environment["FORMAL_GATES_QA_OUTPUT_DIR"], "executions"))
				if err != nil || string(body) != "xx" {
					t.Fatalf("the case did not run each operation once: %q %v", body, err)
				}
			}
		})
	}
}

func TestUnusableCheckEvidenceHoldsBackOnlyItsOwnCheck(t *testing.T) {
	requireEndToEnd(t)
	t.Parallel()
	release := filepath.Join(t.TempDir(), "release")
	d := providerQADriver(t, "git", heldCases(release))
	checks := startedChecks(t, d, 2, waitsFor(release))
	endChecks(t, d.f, release, checks)
	damaged := filepath.Join(d.f.checkDirectory(checks[0].ActionID), "stdout.log")
	original, err := os.ReadFile(damaged)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(damaged, []byte("changed"), 0600); err != nil {
		t.Fatal(err)
	}
	for range 3 {
		if _, err := d.f.Drive(); err == nil || !strings.Contains(err.Error(), "EVIDENCE_CHANGED: stdout.log") {
			t.Fatal("the drive does not report the changed evidence", err)
		}
		recordedChecks(t, driverState(t, d), checks[1:])
		if receipt := driverState(t, d).HostActionReceipts[checks[0].ActionID]; receipt.Status == workflow.HostActionStatusExecuted {
			t.Fatalf("changed evidence was recorded: %+v", receipt)
		}
	}
	if err := os.WriteFile(damaged, original, 0600); err != nil {
		t.Fatal(err)
	}
	if _, err := d.f.Drive(); err != nil {
		t.Fatal(err)
	}
	recordedChecks(t, driverState(t, d), checks[:1])
}

func TestEndedCheckWakesItsRunOnceBeforeTheRecheck(t *testing.T) {
	requireEndToEnd(t)
	t.Parallel()
	release := filepath.Join(t.TempDir(), "release")
	d := providerQADriver(t, "git", heldCases(release))
	checks := startedChecks(t, d, 2, waitsFor(release))
	run, err := d.f.Show()
	if err != nil {
		t.Fatal(err)
	}
	now := time.Now()
	watch := func() *consumption {
		return &consumption{
			primary: d.f, result: AdvanceResult{Run: run}, files: subscriptionFiles{},
			runs: map[string]*consumedRun{d.f.runID: {owner: d.f, retryAt: now.Add(DeferredStartRecheck)}},
		}
	}
	woken := func(c *consumption) bool {
		c.queue = nil
		c.pollChanges(now)
		return slices.Contains(c.queue, d.f)
	}
	watching := watch()
	if woken(watching) {
		t.Fatal("a running check woke its run")
	}
	endChecks(t, d.f, release, checks)
	if !woken(watching) {
		t.Fatal("ended checks did not wake their run before the recheck")
	}
	if woken(watching) {
		t.Fatal("ended checks woke their run again")
	}
	if !woken(watch()) {
		t.Fatal("checks that ended before the watch began did not wake their run")
	}
}
