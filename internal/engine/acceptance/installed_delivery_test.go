package acceptance_test

import (
	"bytes"
	"encoding/json"
	"formal-gates/internal/engine/testkit"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"sync"
	"testing"

	"formal-gates/internal/app"
	"formal-gates/internal/engine/plan"
	"formal-gates/internal/engine/qa"
	"formal-gates/internal/engine/vcs"
	"formal-gates/internal/engine/workflow"
	"formal-gates/internal/prompts"
)

func nativeWorktreeAddCount(trace string, resource workflow.NativeResource) int {
	count := 0
	for _, line := range strings.Split(trace, "\n") {
		prefix, arguments, found := strings.Cut(line, "\tworktree\tadd\t")
		if !found {
			continue
		}
		fields := strings.Split(arguments, "\t")
		boundary := slices.Index(fields, "--")
		if boundary < 0 || len(fields) != boundary+3 {
			continue
		}
		path := fields[boundary+1]
		if !filepath.IsAbs(path) {
			cwd, _, _ := strings.Cut(prefix, "\t")
			path = filepath.Join(cwd, path)
		}
		if vcs.SamePath(path, resource.Path) && fields[boundary+2] == resource.Source {
			count++
		}
	}
	return count
}

func TestNativeWorktreeAddCountUsesRecordedIdentity(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	resource := workflow.NativeResource{Path: filepath.Join(root, "workspace"), Source: strings.Repeat("a", 40)}
	line := func(cwd, prefix, path, source string, options ...string) string {
		if len(options) == 0 {
			options = []string{"--detach"}
		}
		return cwd + prefix + "\tworktree\tadd\t" + strings.Join(options, "\t") + "\t--\t" + path + "\t" + source + "\n"
	}
	relative := line(root, "", "workspace", resource.Source)
	for _, test := range []struct {
		name, trace string
		count       int
	}{
		{"absolute", line(root, "", resource.Path, resource.Source), 1},
		{"relative", relative, 1},
		{"global-config", line(root, "\t-c\tcore.longpaths=true", "workspace", resource.Source), 1},
		{"checkout-options", line(root, "", "workspace", resource.Source, "--no-checkout", "--detach"), 1},
		{"reordered-options", line(root, "", "workspace", resource.Source, "--detach", "--no-checkout"), 1},
		{"different-directory", line(filepath.Join(root, "other"), "", "workspace", resource.Source), 0},
		{"different-path", line(root, "", "other-workspace", resource.Source), 0},
		{"different-source", line(root, "", "workspace", strings.Repeat("b", 40)), 0},
		{"duplicate", relative + relative, 2},
	} {
		t.Run(test.name, func(t *testing.T) {
			if count := nativeWorktreeAddCount(test.trace, resource); count != test.count {
				t.Fatalf("native add count=%d, want=%d; trace=%q", count, test.count, test.trace)
			}
		})
	}
}

// Probe edits remain in frozen evidence. Serial delivery reuses the editing
// root after taking the production start and consumes the original conclusion.
func TestInstalledSpikeArtifactsRemainOutsideDelivery(t *testing.T) {
	if testkit.RunLimitedNativePackageTest(t, installedSlots) {
		return
	}
	for _, scenario := range []struct {
		name, tier, mode string
		interrupt, abort bool
	}{
		{name: "final", tier: "FINAL", mode: "none"},
		{name: "checkpoint", tier: "CHECKPOINT", mode: "both"},
		{name: "workspace-resume", tier: "FINAL", mode: "none", interrupt: true},
		{name: "abort", tier: "FINAL", mode: "none", abort: true},
	} {
		t.Run(scenario.name, func(t *testing.T) {
			t.Parallel()
			draft := candidatePlan([]string{"AC-001"})
			command := draft.Batches[0]
			spike := command
			spike.ID, spike.Spike = "investigate", true
			spike.RequirementPoints = nil
			spike.Subtasks = []plan.DevelopmentSubtask{{ID: "uncertainty", Description: "Establish the command input boundary"}}
			spike.Deliverable, spike.Artifacts, spike.Handoff = "Input boundary conclusion", []string{"probe.go"}, "Use the established input boundary"
			command.DependsOn = []string{spike.ID}
			extension := command
			extension.ID, extension.DependsOn, extension.Artifacts = "extension", []string{command.ID}, []string{"app.go", "extension.go"}
			extension.Subtasks = []plan.DevelopmentSubtask{{ID: "extend", Description: "Consume the implemented input boundary"}}
			draft.Batches = []plan.DevelopmentBatch{spike, command, extension}
			draft.VerificationTier = scenario.tier
			if scenario.tier == "CHECKPOINT" {
				draft.CheckpointGroups = [][]string{{spike.ID}, {command.ID, extension.ID}}
				draft.CheckpointReason = "The implementation consumes the established input boundary"
			}
			d := newCandidateDriverWithPlan(t, scenario.mode, draft)
			stage := "observe"
			if scenario.interrupt {
				stage = "workspace"
			}
			d.breakNative(stage)
			d.reviews()
			find := func(batchID string) (string, workflow.ValidationInput) {
				t.Helper()
				for id, input := range d.run.ValidationInputs {
					if input.Handler == "engine.development.batch.v6" && input.Development != nil && input.Development.Batch.ID == batchID {
						return id, input
					}
				}
				t.Fatalf("missing issued development input %s", batchID)
				return "", workflow.ValidationInput{}
			}
			spikeAction, spikeInput := find(spike.ID)
			probe := "package main\nfunc uncertainInput(s string) bool { return len(s)>0 }\n"
			d.write(spikeInput.Workspace.Path, "probe.go", probe, 0644)
			build := exec.Command("go", "build", "-o", filepath.Join(t.TempDir(), "probe"), "./...")
			build.Dir = spikeInput.Workspace.Path
			if out, err := build.CombinedOutput(); err != nil {
				t.Fatalf("probe build: %v %s", err, out)
			}
			conclusion := workflow.ValidationResult{Binding: spikeInput.Binding, Status: "PASS", Development: &workflow.DevelopmentEvidence{
				Paths: []string{"probe.go"}, Summary: "Nonempty command input is accepted; empty input is rejected",
				Commands:   []string{"go build ./...", "go test -timeout=0 ./..."},
				Completion: &plan.DevelopmentCompletion{DoD: map[string]string{"behavior": "Input boundary established"}, Handoff: spike.Handoff},
			}}
			d.business(spikeAction, conclusion)
			if scenario.abort {
				d.abort("codex")
				d.drive()
				d.assertTargetMatchesAcceptedWorkspace()
				d.assertAbortedResources()
				if _, ok := d.run.Termination.NativeResources[spikeInput.Workspace.ID]; !ok || !reflect.DeepEqual(d.run.Termination.Results[spikeAction].Validation, &conclusion) {
					t.Fatal("abort omitted the spike resource responsibility or its conclusion")
				}
				return
			}
			var group sync.WaitGroup
			type nativeFailure struct {
				output []byte
				err    error
			}
			failures := make(chan nativeFailure, 2)
			for n := 0; n < 2; n++ {
				group.Add(1)
				go func() {
					defer group.Done()
					cmd := d.p.command(nil, "workflow", "drive", "--root", d.p.project, "--run-id", d.runID)
					cmd.Env = append(cmd.Env, d.env...)
					if out, err := cmd.CombinedOutput(); err != nil && !strings.Contains(string(out), "REVISION_CONFLICT") && !strings.Contains(string(out), "LOCK_HELD") {
						failures <- nativeFailure{out, err}
					}
				}()
			}
			group.Wait()
			close(failures)
			for failure := range failures {
				if !scenario.interrupt {
					t.Fatalf("concurrent resource drive: %v %s", failure.err, failure.output)
				}
				d.observeNativeInterruption(failure.err, failure.output, nil)
			}
			d.drive()
			commandAction, commandInput := find(command.ID)
			_, state := d.p.bindings(t, d.runID, "codex")
			if !reflect.DeepEqual(commandInput.Development.Dependencies[spike.ID], state.Results[spikeAction]) || !reflect.DeepEqual(state.Results[spikeAction].Validation, &conclusion) {
				t.Fatal("successor lost the original spike action, binding or full conclusion")
			}
			if spikeInput.Workspace.ID != commandInput.Workspace.ID || spikeInput.Workspace.Path != commandInput.Workspace.Path || spikeInput.Workspace.Ref != commandInput.Workspace.Ref || commandInput.Workspace.Source != d.p.base || d.p.git(t, "rev-parse", commandInput.Workspace.Identity+"^{tree}") != d.p.git(t, "rev-parse", d.p.base+"^{tree}") {
				t.Fatalf("serial delivery did not reuse the original resource at its exact production start: spike=%+v command=%+v base=%s", spikeInput.Workspace, commandInput.Workspace, d.p.base)
			}
			if _, err := os.Stat(filepath.Join(commandInput.Workspace.Path, "probe.go")); !os.IsNotExist(err) {
				t.Fatal("experimental edits entered the delivery workspace", err)
			}
			var spikeSource string
			for action, receipt := range state.HostActionReceipts {
				intent := state.ReconciledEffects[action].Intent
				if receipt.AdapterOperation != "op.candidate" || receipt.Status != workflow.HostActionStatusExecuted || intent == nil || intent.Adapter == nil {
					continue
				}
				var parameters workflow.CandidateParameters
				if err := json.Unmarshal(installedJSON(t, intent.Adapter.Params), &parameters); err != nil {
					t.Fatal(err)
				}
				if parameters.Stage != "CHECK_SOURCE" || parameters.SourceResults[spikeAction] != state.Results[spikeAction].Digest {
					continue
				}
				var proof workflow.CandidateEvidence
				if err := json.Unmarshal(installedJSON(t, receipt.AdapterEvidence.Values), &proof); err != nil || proof.ParametersDigest != intent.PayloadDigest || proof.WorkspaceID != spikeInput.Workspace.ID {
					t.Fatal("spike source lost its exact native proof", err)
				}
				spikeSource = proof.Identity
			}
			if spikeSource == "" {
				t.Fatal("spike has no frozen source evidence")
			}
			if state.Validation.Candidate != nil || len(state.Validation.Waves) != 0 || d.run.PromotedSnapshot != "" {
				t.Fatal("spike-only completion produced a candidate or validation wave")
			}
			trace := string(readInstalledFile(t, d.breakLog))
			owned := 0
			var interruptedResource workflow.NativeResource
			for _, resource := range state.NativeResources {
				expected := 0
				if !resource.Borrowed {
					expected = 1
					owned++
					interruptedResource = resource
				}
				if nativeWorktreeAddCount(trace, resource) != expected {
					t.Fatalf("native add differs from its unique registered path and source: %+v\n%s", resource, trace)
				}
			}
			if strings.Count(trace, "\tworktree\tadd\t") != owned {
				t.Fatalf("resource resume or concurrent drive repeated a native add:\n%s", trace)
			}
			if scenario.interrupt {
				if owned != 1 {
					t.Fatalf("interception fixture has %d owned workspaces, want one", owned)
				}
				if _, err := os.Stat(d.breakMarker); err != nil {
					t.Fatalf("spike workspace was not interrupted after a native prefix: %v", err)
				}
				created := 0
				for id, effect := range state.ReconciledEffects {
					intent := effect.Intent
					if intent == nil || intent.Adapter == nil || intent.Adapter.Operation != "op.workspace" {
						continue
					}
					var parameters workflow.WorkspaceParameters
					if err := json.Unmarshal(installedJSON(t, intent.Adapter.Params), &parameters); err != nil {
						t.Fatal(err)
					}
					if parameters.Resource.ID != interruptedResource.ID || parameters.Resource.Status != "PLANNED" || parameters.Start != "" {
						continue
					}
					created++
					expected := interruptedResource
					expected.Status, expected.Identity = "PLANNED", ""
					receipt, exists := state.HostActionReceipts[id]
					if !exists || receipt.AdapterEvidence == nil {
						t.Fatalf("native resume omitted the original typed workspace creation receipt: %s", id)
					}
					var evidence workflow.WorkspaceEvidence
					raw := installedJSON(t, receipt.AdapterEvidence.Values)
					if err := json.Unmarshal(raw, &evidence); err != nil {
						t.Fatal(err)
					}
					if parameters.Resource != expected || intent.ActionID != id || receipt.ActionID != id || receipt.AdapterOperation != "op.workspace" || receipt.Status != workflow.HostActionStatusExecuted || receipt.PayloadDigest != intent.PayloadDigest || evidence.ParametersDigest != intent.PayloadDigest || evidence.Resource != interruptedResource {
						t.Fatalf("native resume changed the original spike workspace creation receipt: action=%s parameters=%+v evidence=%+v receipt=%+v", id, parameters, evidence, receipt)
					}
				}
				if created != 1 {
					t.Fatalf("native resume retained %d creation receipts for the original spike workspace", created)
				}
			}
			d.develop(commandAction, commandInput)
			d.drive()
			catalog, err := prompts.LoadPromptCatalog(d.p.source)
			if err != nil {
				t.Fatal(err)
			}
			var gateNames []string
			for _, id := range catalog.RouteCandidates() {
				if _, found := catalog.Gate(id); found {
					gateNames = append(gateNames, id)
				}
			}
			expected := d.run.Configuration.SelectedGates(gateNames)
			var issued, gateActions []string
			var commandSource string
			for id, input := range d.run.ValidationInputs {
				if input.Development != nil && input.Development.Batch.ID == extension.ID {
					t.Fatal("dependent development was issued before its predecessor gates passed")
				}
				if input.Handler != "engine.gate.v3" {
					continue
				}
				if input.Binding.BatchID != command.ID || input.Gate == nil || len(input.Gate.Batches) != 1 || !reflect.DeepEqual(input.Gate.Batches[0], commandInput.Development.Batch) {
					t.Fatal("development gate lost its exact predecessor batch")
				}
				if input.Binding.Candidate == "" || commandSource != "" && commandSource != input.Binding.Candidate {
					t.Fatal("predecessor gates do not share the exact immutable source")
				}
				commandSource = input.Binding.Candidate
				issued = append(issued, input.Gate.Gate)
				gateActions = append(gateActions, id)
			}
			slices.Sort(expected)
			slices.Sort(issued)
			if len(expected) == 0 || !slices.Equal(issued, expected) {
				t.Fatalf("development gates differ from saved configuration: issued=%v expected=%v", issued, expected)
			}
			slices.Sort(gateActions)
			for _, id := range gateActions {
				d.business(id, d.gateResult(id, d.run.ValidationInputs[id]))
			}
			d.drive()
			_, commandState := d.p.bindings(t, d.runID, "codex")
			extensionAction, extensionInput := find(extension.ID)
			if extensionInput.Workspace.Source != d.p.base || d.p.git(t, "rev-parse", extensionInput.Workspace.Identity+"^{tree}") != d.p.git(t, "rev-parse", commandSource+"^{tree}") || extensionInput.Workspace.ID != commandInput.Workspace.ID || extensionInput.Workspace.Path != commandInput.Workspace.Path || extensionInput.Workspace.Ref != commandInput.Workspace.Ref {
				t.Fatal("dependent development did not take the exact validated predecessor in the shared resource")
			}
			if !reflect.DeepEqual(extensionInput.Development.Dependencies[command.ID], commandState.Results[commandAction]) || extensionInput.Development.Dependencies[command.ID].Validation.Development.Completion.Handoff == "" {
				t.Fatal("ordinary members lost the complete original dependency or handoff")
			}
			original, err := (vcs.ExecRunner{}).RunRaw(d.p.project, "git", nil, "show", commandSource+":app.go")
			if err != nil {
				t.Fatal(err)
			}
			if !bytes.Equal(readInstalledFile(t, filepath.Join(extensionInput.Workspace.Path, "app.go")), original) {
				t.Fatal("dependent development lost validated predecessor content")
			}
			d.write(extensionInput.Workspace.Path, "extension.go", "package main\nfunc extended(s string) bool { return len(s)>0 }\n", 0644)
			d.implementation = "package main\nimport \"os\"\nfunc main(){if len(os.Args)!=2 || !valid(os.Args[1]){os.Exit(2)}}\nfunc valid(s string)bool{return s!=\"\" && extended(s)}\n"
			d.develop(extensionAction, extensionInput, "extension.go")
			d.drive()
			d.untilValidation()
			_, state = d.p.bindings(t, d.runID, "codex")
			probeEvidence, err := (vcs.ExecRunner{}).RunRaw(d.p.project, "git", nil, "show", spikeSource+":probe.go")
			if err != nil || !bytes.Equal(probeEvidence, []byte(probe)) {
				t.Fatal("candidate preparation altered the frozen probe bytes", err)
			}
			for _, snapshot := range []string{state.DevelopmentSnapshot(), d.candidate} {
				if snapshot == "" || d.p.git(t, "ls-tree", "--name-only", snapshot, "--", "probe.go") != "" || !strings.Contains(d.p.git(t, "show", snapshot+":app.go"), "extended(s)") || d.p.git(t, "show", snapshot+":extension.go") != "package main\nfunc extended(s string) bool { return len(s)>0 }" {
					t.Fatal("development or validation snapshot lost delivery content isolation")
				}
			}
			wave := state.Validation.Waves[len(state.Validation.Waves)-1]
			if len(wave.SourceTasks) != 2 || slices.Contains(wave.SourceTasks, spikeInput.Binding.Task) || !slices.Contains(wave.SourceTasks, commandInput.Binding.Task) || !slices.Contains(wave.SourceTasks, extensionInput.Binding.Task) || wave.Scope != qa.ScopeFull || len(wave.CheckpointTasks) != 0 {
				t.Fatal("final validation sources differ from the complete delivery plan")
			}
			d.execute()
			d.assertClean()
			terminal := d.run.Termination
			if terminal.NativeResources[spikeInput.Workspace.ID].Status != "CLEANED" || !reflect.DeepEqual(terminal.Results[spikeAction].Validation, &conclusion) || d.p.git(t, "ls-tree", "--name-only", "HEAD", "--", "probe.go") != "" {
				t.Fatal("delivery or terminal cleanup lost spike isolation or its conclusion")
			}
			for _, receipt := range terminal.HostActionReceipts {
				if receipt.AdapterOperation == "op.cleanup" {
					var proof workflow.WorkspaceCleanupReceipt
					if err := json.Unmarshal(installedJSON(t, receipt.AdapterEvidence.Values), &proof); err != nil || len(proof.Resources) != len(terminal.NativeResources) {
						t.Fatal("cleanup receipt omitted an owned resource")
					}
					for _, resource := range proof.Resources {
						if resource != terminal.NativeResources[resource.ID] {
							t.Fatal("cleanup evidence differs from the native resource registry")
						}
					}
				}
			}
		})
	}
}

// Checkpoint validation releases the next confirmed development group while
// preserving the target. Delivery includes every group and approved artifact.
func TestInstalledCheckpointDeliversTheCompletePlan(t *testing.T) {
	if testkit.RunLimitedNativePackageTest(t, installedSlots) {
		return
	}
	for _, mode := range []string{"none", "blackbox"} {
		t.Run(mode, func(t *testing.T) {
			t.Parallel()
			draft := candidatePlan([]string{"AC-001"})
			extension := draft.Batches[0]
			extension.ID = "extension"
			extension.Subtasks = []plan.DevelopmentSubtask{{ID: "extend", Description: "Use the validated command in an extension"}}
			extension.DependsOn = []string{"command"}
			extension.Artifacts = []string{"app.go", "extension.go"}
			draft.Batches = append(draft.Batches, extension)
			draft.VerificationTier = "CHECKPOINT"
			draft.CheckpointGroups = [][]string{{"command"}, {"extension"}}
			draft.CheckpointReason = "The extension consumes the verified command boundary"
			d := newCandidateDriverWithPlan(t, mode, draft)
			d.breakNative("observe")
			d.reviews()
			d.untilValidation()
			intermediate := d.candidate
			d.executeWorkers()
			d.drive()
			d.assertTargetMatchesAcceptedWorkspace()
			if d.run.PromotedSnapshot != "" || d.run.Status != "ACTIVE" {
				t.Fatalf("checkpoint closed delivery: %+v", d.run)
			}
			wave := d.run.Validation.Waves[len(d.run.Validation.Waves)-1]
			if wave.Status != "COMPLETE" || wave.Scope != qa.ScopeFull || len(wave.SourceTasks) != 1 || len(wave.CheckpointTasks) != 1 {
				t.Fatalf("checkpoint lost its exact group: %+v", wave)
			}
			var action string
			var input workflow.ValidationInput
			for id, in := range d.run.ValidationInputs {
				if in.Handler == "engine.development.batch.v6" && in.Development != nil && in.Development.Batch.ID == "extension" {
					action, input = id, in
				}
			}
			if action == "" || input.Workspace == nil || input.Workspace.Source != d.p.base || d.p.git(t, "rev-parse", input.Workspace.Identity+"^{tree}") != d.p.git(t, "rev-parse", intermediate+"^{tree}") || len(input.Development.Dependencies) != 1 || input.Development.Dependencies["command"].Validation.Development.Completion.Handoff == "" {
				t.Fatalf("checkpoint omitted the exact successor workspace or dependency evidence: action=%s workspace=%+v intermediate=%s base=%s", action, input.Workspace, intermediate, d.p.base)
			}
			before := installedJSON(t, d.run)
			worktrees := d.p.git(t, "worktree", "list", "--porcelain")
			refs := d.p.git(t, "for-each-ref", "--format=%(refname) %(objectname)", "refs/formal-gates/")
			var group sync.WaitGroup
			for n := 0; n < 2; n++ {
				group.Add(1)
				go func() {
					defer group.Done()
					cmd := d.p.command(nil, "workflow", "drive", "--root", d.p.project, "--run-id", d.runID)
					cmd.Env = append(cmd.Env, d.env...)
					if out, err := cmd.CombinedOutput(); err != nil {
						t.Errorf("parallel checkpoint drive: %v %s", err, out)
					}
				}()
			}
			group.Wait()
			d.drive()
			if string(installedJSON(t, d.run)) != string(before) || d.p.git(t, "worktree", "list", "--porcelain") != worktrees || d.p.git(t, "for-each-ref", "--format=%(refname) %(objectname)", "refs/formal-gates/") != refs {
				t.Fatal("checkpoint replay changed frontier or native resource responsibility")
			}
			d.assertTargetMatchesAcceptedWorkspace()
			trace := string(readInstalledFile(t, d.breakLog))
			if strings.Contains(trace, "\tmerge\t--ff-only\t") || strings.Contains(trace, "\tworktree\tremove\t") || strings.Contains(trace, "\tupdate-ref\t-d\t") {
				t.Fatal("intermediate checkpoint promoted or cleaned resources")
			}
			d.write(input.Workspace.Path, "extension.go", "package main\nfunc extended(s string) bool {return len(s)>0}\n", 0644)
			d.implementation = "package main\nimport \"os\"\nfunc main(){if len(os.Args)!=2 || !valid(os.Args[1]){os.Exit(2)}}\nfunc valid(s string)bool{return s!=\"\" && extended(s)}\n"
			d.develop(action, input, "extension.go")
			binary := executablePath(filepath.Join(t.TempDir(), "command"))
			build := exec.Command("go", "build", "-o", binary, "./...")
			build.Dir = input.Workspace.Path
			if out, err := build.CombinedOutput(); err != nil {
				t.Fatalf("successor build: %v %s", err, out)
			}
			if out, err := exec.Command(binary, "ok").CombinedOutput(); err != nil {
				t.Fatalf("successor valid input: %v %s", err, out)
			}
			if out, err := exec.Command(binary, "").CombinedOutput(); err == nil {
				t.Fatalf("successor invalid input accepted: %s", out)
			}
			d.drive()
			d.untilValidation()
			if d.candidate == intermediate || !strings.Contains(d.p.git(t, "show", d.candidate+":app.go"), "extended(s)") || d.p.git(t, "show", d.candidate+":extension.go") != "package main\nfunc extended(s string) bool {return len(s)>0}" {
				t.Fatal("final candidate omitted a confirmed group")
			}
			final := d.run.Validation.Waves[len(d.run.Validation.Waves)-1]
			if final.Scope != qa.ScopeFull || len(final.SourceTasks) != 2 || len(final.CheckpointTasks) != 0 {
				t.Fatalf("final candidate retained an intermediate validation scope: %+v", final)
			}
			d.execute()
			d.assertClean()
			promotion := d.run.Termination.CandidatePromotion
			if promotion == nil || promotion.Source != d.candidate || promotion.SourceDigest != d.candidateTree || promotion.Final != d.run.PromotedSnapshot || promotion.FinalDigest != d.candidateTree || promotion.TargetBase != d.p.base {
				t.Fatal("final promotion omitted its native content binding")
			}
		})
	}
}

func (d *candidateDriver) abort(provider string) {
	d.t.Helper()
	_, original := d.p.bindings(d.t, d.runID, provider)
	request := d.prepareControl(app.ControlInput{Request: workflow.ControlAbort, Reason: "Stop interrupted run"})
	request.receipt, d.run = d.confirmControl(request, true)
	d.accepted = append(d.accepted, request)
	for _, attempt := range original.ActiveAttempts() {
		execution, exists := attempt.CurrentExecution()
		if !exists || execution.ClaimRevision == 0 || execution.Termination() != nil {
			continue
		}
		operation := d.execution(attempt.ActionID)
		d.submit(installedExecutionEvent(d.t, operation, d.id(), workflow.ExecutionEnded, workflow.ExecutionInterrupted))
	}

}

func (d *candidateDriver) showTerminal() {
	d.t.Helper()
	shown := d.p.run(d.t, "show", d.runID)
	if shown.Status != d.run.Status || shown.Revision != d.run.Revision || !reflect.DeepEqual(shown.Termination, d.run.Termination) {
		d.t.Fatal("terminal show changed the completed run identity or evidence")
	}
	d.run = shown
}

func (d *candidateDriver) assertAbortedResources() {
	d.t.Helper()
	d.showTerminal()
	state := d.run.Termination
	if d.run.Status != "ABORTED" || state == nil || !state.ResourcesCleaned() || len(state.PendingHostActions) != 0 || len(state.PendingActions()) != 0 {
		d.t.Fatalf("abort retained an execution responsibility: %+v", d.run)
	}
	cleanupProofs := 0
	for _, r := range state.NativeResources {
		d.assertResourceReclaimed(r)
	}
	if trees := d.p.git(d.t, "worktree", "list", "--porcelain"); strings.Count(trees, "worktree ") != 1 {
		d.t.Fatalf("abort native registrations remain: %s", trees)
	}
	for _, receipt := range state.HostActionReceipts {
		if receipt.AdapterOperation == "op.cleanup" {
			cleanupProofs++
			if receipt.Status != workflow.HostActionStatusExecuted || receipt.AdapterEvidence == nil {
				d.t.Fatal("cleanup has no actual typed completion")
			}
			var proof workflow.WorkspaceCleanupReceipt
			raw, err := json.Marshal(receipt.AdapterEvidence.Values)
			if err != nil || json.Unmarshal(raw, &proof) != nil || proof.ParametersDigest != receipt.PayloadDigest || len(proof.Resources) != len(state.NativeResources) {
				d.t.Fatal("cleanup receipt omitted its exact resource set")
			}
			for _, r := range proof.Resources {
				if !reflect.DeepEqual(r, state.NativeResources[r.ID]) {
					d.t.Fatal("cleanup proof differs from the final registry")
				}
			}
		}
	}
	if len(state.NativeResources) != 0 && cleanupProofs == 0 {
		d.t.Fatal("abort cleaned resources without a native cleanup receipt")
	}
	d.t.Logf("aborted native proof: %s", installedJSON(d.t, state))
	d.assertAcceptedReplay(true)
	summary := readInstalledFile(d.t, d.run.SummaryPath)
	d.drive()
	d.showTerminal()
	if string(summary) != string(readInstalledFile(d.t, d.run.SummaryPath)) {
		d.t.Fatal("abort replay changed the frozen summary")
	}
}

// Abort consumes the original intent after a real successful native prefix;
// it does not finish that cancelled operation to manufacture a success receipt.
func TestInstalledAbortReclaimsInterruptedNativePrefixes(t *testing.T) {
	if testkit.RunLimitedNativePackageTest(t, installedSlots) {
		return
	}
	for _, stage := range []string{"workspace", "pin", "track", "freeze"} {
		t.Run(stage, func(t *testing.T) {
			t.Parallel()
			d := newCandidateDriver(t, "whitebox", ".gates/input/requirements.md")
			d.pauseOnInterrupt = true
			if stage == "workspace" || stage == "pin" {
				d.breakNative(stage)
				d.reviews()
				d.untilValidation()
			} else {
				d.reviews()
				d.breakNative(stage)
				for id, in := range d.run.ValidationInputs {
					if in.Handler == "engine.development.batch.v6" {
						d.develop(id, in)
					}
				}
			}
			if _, err := os.Stat(d.breakMarker); err != nil {
				t.Fatalf("native prefix was not interrupted: %v", err)
			}
			trace := string(readInstalledFile(t, d.breakLog))
			_, state := d.p.bindings(t, d.runID, "codex")
			if len(state.PendingHostActions) == 0 {
				t.Fatal("interruption lost its original native intent")
			}
			head := d.p.git(t, "rev-parse", "HEAD")
			index := d.p.git(t, "write-tree")
			diff := d.p.git(t, "diff", "HEAD", "--")
			d.abort("codex")
			d.drive()
			if d.p.git(t, "rev-parse", "HEAD") != head || d.p.git(t, "write-tree") != index || d.p.git(t, "diff", "HEAD", "--") != diff {
				t.Fatal("abort changed the main workspace native prefix")
			}
			d.assertAbortedResources()
			after := string(readInstalledFile(t, d.breakLog))
			t.Logf("interruption trace:\n%s\nfinal trace:\n%s", trace, after)
			for _, command := range []string{"\tworktree\tadd\t", "\tadd\t--all\t", "\tcommit\t-m\t", "\tupdate-ref\trefs/"} {
				if strings.Count(after, command) != strings.Count(trace, command) {
					t.Fatalf("cancelled native prefix continued %q", command)
				}
			}
		})
	}
}

func TestInstalledUnknownIncompleteWorkspaceRemainsObserved(t *testing.T) {
	if testkit.RunLimitedNativePackageTest(t, installedSlots) {
		return
	}
	d := newCandidateDriver(t, "whitebox", ".gates/input/requirements.md")
	d.pauseOnInterrupt = true
	d.unknownReceipt = true
	d.breakNative("workspace")
	d.reviews()
	d.untilValidation()
	before := string(readInstalledFile(t, d.breakLog))
	statePath := filepath.Join(d.p.project, app.EngineNamespace, d.runID, "state.json")
	stateBytes := readInstalledFile(t, statePath)
	revision := d.run.Revision
	_, state := d.p.bindings(t, d.runID, "codex")
	intent, ok := state.PendingHostActions[d.unknownAction]
	if !ok {
		t.Fatal("unknown original responsibility is missing")
	}
	for n := 0; n < 2; n++ {
		d.drive()
	}
	_, state = d.p.bindings(t, d.runID, "codex")
	if d.run.Revision != revision || !reflect.DeepEqual(stateBytes, readInstalledFile(t, statePath)) {
		t.Fatal("UNKNOWN observation changed its durable state")
	}
	if state.HostActionReceipts[d.unknownAction].Status != workflow.HostActionStatusUnknown || !reflect.DeepEqual(state.PendingHostActions[d.unknownAction], intent) || len(state.HostActionFailures[d.unknownAction]) != 0 || d.run.Status == "ABORTED" {
		t.Fatal("incomplete UNKNOWN was falsely completed or cancelled")
	}
	after := string(readInstalledFile(t, d.breakLog))
	for _, command := range []string{"\tworktree\tadd\t", "\tworktree\tremove\t", "\tupdate-ref\t"} {
		if strings.Count(before, command) != strings.Count(after, command) {
			t.Fatalf("unknown observation wrote native state %q", command)
		}
	}
	t.Logf("unknown observed responsibility: %s", installedJSON(t, state))
}

// Actual Abort withdraws an exact partial UNKNOWN and then cleans its resource.
// The uncertain response and original intent remain immutable evidence.
func TestInstalledAbortWithdrawsIncompleteUnknownWorkspace(t *testing.T) {
	if testkit.RunLimitedNativePackageTest(t, installedSlots) {
		return
	}
	d := newCandidateDriver(t, "whitebox", ".gates/input/requirements.md")
	d.pauseOnInterrupt = true
	d.unknownReceipt = true
	d.breakNative("checkout")
	d.reviews()
	d.untilValidation()
	_, state := d.p.bindings(t, d.runID, "codex")
	intent, pending := state.PendingHostActions[d.unknownAction]
	unknown := state.HostActionReceipts[d.unknownAction]
	if !pending || unknown.Status != workflow.HostActionStatusUnknown || len(state.HostActionFailures[d.unknownAction]) != 0 {
		t.Fatal("partial UNKNOWN has no original unresolved responsibility")
	}
	var params workflow.WorkspaceParameters
	if err := json.Unmarshal(installedJSON(t, intent.Adapter.Params), &params); err != nil {
		t.Fatal(err)
	}
	r := params.Resource
	head := d.p.git(t, "-C", r.Path, "rev-parse", "HEAD")
	tree := d.p.git(t, "-C", r.Path, "rev-parse", "HEAD^{tree}")
	index := d.p.git(t, "-C", r.Path, "write-tree")
	clean := d.p.git(t, "-C", r.Path, "status", "--porcelain=v1") == ""
	ref := d.p.git(t, "for-each-ref", "--format=%(objectname)", r.Ref)
	if head != r.Source || tree != index || !clean || ref != "" {
		t.Fatal("UNKNOWN fixture does not have the exact incomplete workspace prefix")
	}
	before := string(readInstalledFile(t, d.breakLog))
	d.abort("codex")
	accepted := d.accepted[len(d.accepted)-1].receipt
	d.drive()
	d.assertTargetMatchesAcceptedWorkspace()
	d.assertAbortedResources()
	terminal := d.run.Termination
	effect := terminal.ReconciledEffects[intent.ActionID]
	if effect.Status != "WITHDRAWN" || !reflect.DeepEqual(effect.Intent, &intent) || !reflect.DeepEqual(effect.UnknownReceipt, &unknown) || !reflect.DeepEqual(terminal.HostActionReceipts[intent.ActionID], unknown) || len(terminal.HostActionFailures[intent.ActionID]) != 0 {
		t.Fatal("Abort changed the original UNKNOWN fact or manufactured a native result")
	}
	observation := effect.Resource
	if observation == nil || observation.ParametersDigest != intent.PayloadDigest || observation.Resource != r || !observation.WorktreeExists || observation.RefIdentity != ref || observation.Prefix == nil || observation.Prefix.Head != head || observation.Prefix.Tree != tree || observation.Prefix.IndexTree != index || !observation.Prefix.Clean || observation.Prefix.StagedOnly || len(observation.Prefix.Changes) != 0 {
		t.Fatalf("withdrawal omitted its exact original resource/prefix: %+v", observation)
	}
	var summary app.TerminalSummary
	if err := json.Unmarshal(readInstalledFile(t, d.run.SummaryPath), &summary); err != nil {
		t.Fatal(err)
	}
	if record, aborted := summary.Termination.AbortEvent(); !aborted || !reflect.DeepEqual(record.Acceptance, accepted) {
		t.Fatal("Abort summary changed the original accepted DECIDE")
	}
	after := string(readInstalledFile(t, d.breakLog))
	for _, command := range []string{"\tworktree\tadd\t", "\treset\t--hard\t", "\tadd\t--all\t", "\tcommit\t-m\t", "\tupdate-ref\trefs/"} {
		if strings.Count(before, command) != strings.Count(after, command) {
			t.Fatalf("withdrawn UNKNOWN continued native work %q", command)
		}
	}
	t.Logf("original UNKNOWN=%s withdrawal=%s summary=%s native trace=%s", installedJSON(t, unknown), installedJSON(t, effect), installedJSON(t, summary), after)
}

// A completed UNKNOWN operation supplies its original typed evidence during
// Abort; observation cannot re-execute it or replace the accepted decision.
func TestInstalledAbortObservesCompletedUnknownWorkspace(t *testing.T) {
	if testkit.RunLimitedNativePackageTest(t, installedSlots) {
		return
	}
	d := newCandidateDriver(t, "whitebox", ".gates/input/requirements.md")
	d.pauseOnInterrupt = true
	d.unknownReceipt = true
	d.breakNative("pin")
	d.reviews()
	d.untilValidation()
	if _, err := os.Stat(d.breakMarker); err != nil {
		t.Fatalf("completed native prefix not interrupted: %v", err)
	}
	d.abort("codex")
	before := string(readInstalledFile(t, d.breakLog))
	d.drive()
	d.assertTargetMatchesAcceptedWorkspace()
	d.assertAbortedResources()
	receipt, ok := d.run.Termination.HostActionReceipts[d.unknownAction]
	if !ok || receipt.Status != workflow.HostActionStatusExecuted || receipt.AdapterOperation != "op.workspace" || receipt.AdapterEvidence == nil {
		t.Fatalf("UNKNOWN responsibility lost its original typed completion: %+v", receipt)
	}
	after := string(readInstalledFile(t, d.breakLog))
	for _, command := range []string{"\tworktree\tadd\t", "\tadd\t--all\t", "\tcommit\t-m\t", "\tupdate-ref\trefs/"} {
		if strings.Count(before, command) != strings.Count(after, command) {
			t.Fatalf("completed UNKNOWN responsibility repeated %q", command)
		}
	}
	t.Logf("UNKNOWN typed completion: %s\nraw native trace:\n%s", installedJSON(t, receipt), after)
}

// Lost cleanup responses preserve authoritative control and the original
// business receipt until the user keeps the requirement or aborts the run.
func TestInstalledCleanupControlRemainsAuthoritative(t *testing.T) {
	if testkit.RunLimitedNativePackageTest(t, installedSlots) {
		return
	}
	for _, control := range []workflow.ControlKind{workflow.ControlRequestRequirementChange, workflow.ControlAbort} {
		t.Run(string(control), func(t *testing.T) {
			t.Parallel()
			d := newCandidateDriver(t, "none")
			d.reviews()
			d.untilValidation()
			d.pauseOnInterrupt = true
			d.breakNative("cleanup")
			d.executeWorkers()
			if d.run.Status != "FINALIZING_CLEANUP" {
				t.Fatalf("no genuine cleanup prefix: %s", d.run.Status)
			}
			request := d.prepareControl(app.ControlInput{Request: control})
			request.candidate.Event.Request.Adoption = nil
			request.event = request.candidate.Event
			position, err := app.SaveOriginalControlCandidate(filepath.Join(d.p.project, app.EngineNamespace, d.runID, "payloads", "control"), request.candidate)
			if err != nil {
				t.Fatal(err)
			}
			request.confirmation = position
			request.receipt, d.run = d.confirmControl(request, true)
			d.accepted = append(d.accepted, request)
			target := func() string {
				return strings.Join([]string{d.p.git(t, "rev-parse", "HEAD"), d.p.git(t, "rev-parse", "HEAD^{tree}"), d.p.git(t, "write-tree"), d.p.git(t, "status", "--porcelain=v1")}, "\n")
			}
			targetBefore := target()
			_, originalState := d.p.bindings(t, d.runID, "codex")
			promotion := originalState.CandidatePromotion
			if promotion == nil || promotion.Final != d.p.git(t, "rev-parse", "HEAD") || promotion.FinalDigest != d.p.git(t, "rev-parse", "HEAD^{tree}") {
				t.Fatal("cleanup has no exact completed promotion")
			}
			promotionReceipt := originalState.HostActionReceipts[promotion.OperationID]
			before := d.p.git(t, "worktree", "list", "--porcelain") + d.p.git(t, "for-each-ref", "--format=%(refname) %(objectname)", "refs/formal-gates/")
			statePath := filepath.Join(d.p.project, app.EngineNamespace, d.runID, "state.json")
			stateBytes := readInstalledFile(t, statePath)
			var next workflow.NextResult
			for _, command := range []string{"next", "show", "status"} {
				out := d.call(nil, "workflow", command, "--machine", "--root", d.p.project, "--run-id", d.runID)
				if command == "next" {
					if err := json.Unmarshal(out, &next); err != nil {
						t.Fatal(err)
					}
				} else {
					var run app.Run
					if err := json.Unmarshal(out, &run); err != nil {
						t.Fatal(err)
					}
					next = run.Next
				}
				if next.Kind != workflow.KindAsk {
					t.Fatalf("%s hid the active Ask: %s", command, out)
				}
			}
			if !reflect.DeepEqual(stateBytes, readInstalledFile(t, statePath)) {
				t.Fatal("read projection wrote State")
			}
			if control == workflow.ControlRequestRequirementChange {
				d.drive()
				if after := d.p.git(t, "worktree", "list", "--porcelain") + d.p.git(t, "for-each-ref", "--format=%(refname) %(objectname)", "refs/formal-gates/"); after != before {
					t.Fatal("requirement barrier wrote native cleanup")
				}
				_, held := d.p.bindings(t, d.runID, "codex")
				if !reflect.DeepEqual(held.CandidatePromotion, promotion) || !reflect.DeepEqual(held.HostActionReceipts[promotion.OperationID], promotionReceipt) || !reflect.DeepEqual(held.NativeResources, originalState.NativeResources) || !reflect.DeepEqual(held.PendingHostActions, originalState.PendingHostActions) {
					t.Fatal("requirement barrier changed original native facts")
				}
			}
			decide := d.control(app.ControlInput{Ask: d.ask(control), Choice: "abort", Reason: "Resolve the active cleanup control"})
			original := d.accepted[len(d.accepted)-1].receipt
			_, decided := d.p.bindings(t, d.runID, "codex")
			repeated, _ := d.replayAccepted(decide)
			_, replayed := d.p.bindings(t, d.runID, "codex")
			if !reflect.DeepEqual(repeated, original) || !reflect.DeepEqual(decided, replayed) {
				t.Fatal("duplicate control decision changed its acceptance or durable state")
			}
			d.drive()
			want := "COMPLETE"
			if control == workflow.ControlAbort {
				want = "ABORTED"
			}
			if d.run.Status != want || d.run.Termination == nil || !d.run.Termination.ResourcesCleaned() || len(d.run.Termination.PendingHostActions) != 0 {
				t.Fatalf("control did not close its genuine debt: %s %+v", d.run.Status, d.run.Termination)
			}
			var summary app.TerminalSummary
			d.showTerminal()
			if err := json.Unmarshal(readInstalledFile(t, d.run.SummaryPath), &summary); err != nil {
				t.Fatal(err)
			}
			if control == workflow.ControlAbort {
				if record, aborted := summary.Termination.AbortEvent(); !aborted || !reflect.DeepEqual(record.Acceptance, original) {
					t.Fatalf("abort identity changed: %+v != %+v", record, original)
				}
			}
			if target() != targetBefore || !reflect.DeepEqual(d.run.Termination.CandidatePromotion, promotion) || !reflect.DeepEqual(d.run.Termination.HostActionReceipts[promotion.OperationID], promotionReceipt) {
				t.Fatal("cleanup control changed delivered native content or its original promotion proof")
			}
			if control == workflow.ControlAbort {
				d.assertAbortedResources()
			} else {
				d.assertClean()
			}
		})
	}
}
