package app

import (
	"bytes"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"

	"formal-gates/internal/engine/definition"
	"formal-gates/internal/engine/plan"
	"formal-gates/internal/engine/qa"
	"formal-gates/internal/engine/vcs"
	"formal-gates/internal/engine/worker"
	"formal-gates/internal/engine/workflow"
	"formal-gates/internal/lifecycle"
)

// A shared workspace can stop after applying only part of its accepted start.
// Reopening completes that same operation and observes it without another commit.
func TestDevelopmentWorkspaceStartResumesAppliedPrefix(t *testing.T) {
	requireEndToEnd(t)
	t.Parallel()
	root := t.TempDir()
	base := snapshotRepoCommits(t, root)[0]
	git := func(directory string, args ...string) string {
		t.Helper()
		out, err := (vcs.ExecRunner{}).Run(directory, "git", args...)
		if err != nil {
			t.Fatal(err)
		}
		return out
	}
	for _, name := range []string{"one.txt", "two.txt"} {
		if err := os.WriteFile(filepath.Join(root, name), []byte(name+"\n"), 0600); err != nil {
			t.Fatal(err)
		}
	}
	git(root, "add", "--", "one.txt", "two.txt")
	git(root, "commit", "-qm", "Accepted artifacts")
	start := git(root, "rev-parse", "HEAD")
	path := filepath.Join(t.TempDir(), "editing")
	git(root, "worktree", "add", "--detach", path, base)
	ref := "refs/formal-gates/command/development"
	git(root, "update-ref", ref, base)
	r := workflow.NativeResource{ID: "editing", Owner: "command", Role: "development", Path: path, Ref: ref, Source: base, Identity: base, Status: "READY"}
	p := workflow.WorkspaceParameters{Resource: r, Start: start}
	intent := workflow.HostActionIntent{ActionID: "workspace-start", PayloadDigest: "accepted-start"}
	// The start belongs to a run whose confirmed intake has no workspace artifacts.
	s := &workflow.State{RunID: r.Owner, IntakeConfirmationReceipt: &workflow.IntakeConfirmationReceipt{}}
	f := &Application{root: root, vcs: vcs.New(root, nil), admission: *testAdmission(t, root, r.Owner, "sha256:workspace-package", fixtureProvider)}
	if err := f.vcs.At(path, r.Handle).ApplyArtifact(start, []string{"one.txt"}); err != nil {
		t.Fatal(err)
	}
	invoked := false
	foreign := filepath.Join(path, "user.txt")
	if err := os.WriteFile(foreign, []byte("unrelated edit\n"), 0600); err != nil {
		t.Fatal(err)
	}
	if _, done, err := f.startWorkspace(s, intent, p, true, &invoked); err == nil || done || invoked {
		t.Fatalf("unrelated edit was accepted or overwritten: done=%t invoked=%t %v", done, invoked, err)
	}
	if body, err := os.ReadFile(foreign); err != nil || string(body) != "unrelated edit\n" {
		t.Fatal("unrelated edit was not preserved", err)
	}
	if err := os.Remove(foreign); err != nil {
		t.Fatal(err)
	}
	if _, done, err := f.startWorkspace(s, intent, p, false, &invoked); err != nil || done || invoked {
		t.Fatalf("partial prefix was changed or accepted by observation: done=%t invoked=%t %v", done, invoked, err)
	}
	result, done, err := f.startWorkspace(s, intent, p, true, &invoked)
	if err != nil || !done || !invoked || result.Workspace == nil {
		t.Fatalf("applied prefix did not resume: done=%t invoked=%t %v", done, invoked, err)
	}
	if have, want := git(path, "rev-parse", "HEAD^{tree}"), git(root, "rev-parse", start+"^{tree}"); have != want {
		t.Fatal("workspace did not preserve the accepted start values")
	}
	if count, err := f.vcs.At(path, r.Handle).CommitCount(base, result.Workspace.Resource.Identity); err != nil || count != 1 {
		t.Fatalf("start did not make one commit: %d %v", count, err)
	}
	git(root, "update-ref", ref, base)
	invoked = false
	if observed, done, err := f.startWorkspace(s, intent, p, false, &invoked); err != nil || done || invoked || !observed.committed {
		t.Fatalf("committed prefix was changed or accepted before its ref: done=%t invoked=%t %v", done, invoked, err)
	}
	if observed, done, err := f.startWorkspace(s, intent, p, true, &invoked); err != nil || !done || !invoked || !reflect.DeepEqual(observed, result) {
		t.Fatalf("committed prefix did not finish its original ref: done=%t invoked=%t %v", done, invoked, err)
	}
	for range 2 {
		invoked = false
		observed, done, err := f.startWorkspace(s, intent, p, false, &invoked)
		if err != nil || !done || invoked || !reflect.DeepEqual(observed, result) {
			t.Fatalf("reopen changed its original evidence: %+v done=%t invoked=%t %v", observed, done, invoked, err)
		}
	}
}

func TestDevelopmentWorkspaceStartPreservesRuntimeSettings(t *testing.T) {
	requireEndToEnd(t)
	t.Parallel()
	for _, superseded := range []bool{false, true} {
		name := "normal"
		if superseded {
			name = "superseded"
		}
		t.Run(name, func(t *testing.T) {
			root := t.TempDir()
			snapshotRepoCommits(t, root)
			// Every runtime consumer projects saved settings out of business changes.
			native := vcs.New(root, nil).WithRuntimeFiles(lifecycle.VCSRuntimeFiles(vcs.RuntimeFiles{}))
			const configuration = ".gates/config.json"
			base, original := trackedProjectConfiguration(t, native, []byte("original configuration\n"), nil)
			const output = ".gates/results/accepted.md"
			if err := writeFileAtomic(filepath.Join(root, output), []byte("accepted QA output\n"), 0600); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(root, "accepted.txt"), []byte("accepted business change\n"), 0600); err != nil {
				t.Fatal(err)
			}
			if err := native.Track([]string{"accepted.txt", output}); err != nil {
				t.Fatal(err)
			}
			if err := native.Commit("accepted workspace start", "HEAD"); err != nil {
				t.Fatal(err)
			}
			start, err := native.Resolve()
			if err != nil {
				t.Fatal(err)
			}
			workspace := filepath.Join(t.TempDir(), "editing")
			if err := native.AddWorktree(workspace, base); err != nil {
				t.Fatal(err)
			}
			settings := []byte("saved configuration\n")
			if err := os.WriteFile(filepath.Join(workspace, configuration), settings, 0600); err != nil {
				t.Fatal(err)
			}
			resource := workflow.NativeResource{ID: "editing", Owner: "command", Role: "development", Path: workspace, Source: base, Identity: base, Status: "READY"}
			params := workflow.WorkspaceParameters{Resource: resource, Start: start}
			if superseded {
				params.Superseded = &workflow.SupersededEdits{ActionID: "writer", Location: "refs/formal-gates/command/superseded"}
				if err := os.WriteFile(filepath.Join(workspace, "partial.go"), []byte("package main\n"), 0600); err != nil {
					t.Fatal(err)
				}
			}
			state := &workflow.State{RunID: resource.Owner, IntakeConfirmationReceipt: &workflow.IntakeConfirmationReceipt{}}
			intent := workflow.HostActionIntent{ActionID: "workspace-start", PayloadDigest: "accepted-start"}
			f := &Application{root: root, vcs: native, admission: *testAdmission(t, root, resource.Owner, "sha256:workspace-package", fixtureProvider)}
			invoked := false
			result, done, err := f.startWorkspace(state, intent, params, true, &invoked)
			if err != nil || !done || result.Workspace == nil {
				t.Fatalf("saved settings blocked workspace start: %+v done=%t invoked=%t error=%v", result, done, invoked, err)
			}
			if body, err := os.ReadFile(filepath.Join(workspace, configuration)); err != nil || !bytes.Equal(body, settings) {
				t.Fatalf("workspace start changed saved settings: %q %v", body, err)
			}
			if entry, err := native.Entry(result.Workspace.Resource.Identity, configuration); err != nil || entry != original {
				t.Fatalf("workspace start committed saved settings: %q %v", entry, err)
			}
			if body, err := os.ReadFile(filepath.Join(workspace, output)); err != nil || string(body) != "accepted QA output\n" {
				t.Fatalf("workspace start lost its explicit QA output: %q %v", body, err)
			}
			if superseded {
				if result.Workspace.Superseded == nil || !slices.ContainsFunc(result.Workspace.Superseded.Changes, func(change vcs.Change) bool { return change.Path == "partial.go" && change.Kind == "A" }) {
					t.Fatalf("kept evidence lost superseded worker edits: %+v", result.Workspace.Superseded)
				}
			}
			for range 2 {
				f = &Application{root: root, vcs: native, admission: f.admission}
				invoked = false
				observed, done, err := f.startWorkspace(state, intent, params, false, &invoked)
				if err != nil || !done || invoked || !reflect.DeepEqual(observed, result) {
					t.Fatalf("reopened workspace start changed evidence: %+v done=%t invoked=%t error=%v", observed, done, invoked, err)
				}
			}
		})
	}
}

func developmentWorkspaces(t *testing.T, d *validationDriver) []workflow.NativeResource {
	t.Helper()
	var resources []workflow.NativeResource
	for _, r := range driverState(t, d).NativeResources {
		if r.Role == "development" {
			resources = append(resources, r)
		}
	}
	return resources
}

// Serial units continue in one development workspace; each unit starts from
// its predecessor's frozen candidate, which stays a fixed native snapshot.
func TestSerialUnitsShareOneDevelopmentWorkspace(t *testing.T) {
	requireEndToEnd(t)
	t.Parallel()
	p := commandPlan()
	base := p.Batches[0]
	p.Batches = nil
	for i, id := range []string{"parser", "command", "extension"} {
		b := base
		b.ID, b.Artifacts = id, []string{id + ".go"}
		b.Subtasks = []plan.DevelopmentSubtask{{ID: id + "-body", Description: "implement " + id}}
		if i > 0 {
			b.DependsOn = []string{p.Batches[i-1].ID}
		}
		p.Batches = append(p.Batches, b)
	}
	d := nativeMasterDriver(t)
	passPreDevelopmentReviews(t, d, p)

	d.confirmRoute(routeDecisionForGates([]string{"quality"}))
	d.drive()
	record := filepath.Join(d.f.root, "owner-notes.md")
	if err := os.WriteFile(record, []byte("owner decisions\n"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := d.f.RecordWorkspaceWrites(workflow.WorkspaceWriter{Session: "owner"}, []string{record}); err != nil {
		t.Fatal(err)
	}
	if err := d.f.vcs.Track([]string{"owner-notes.md"}); err != nil {
		t.Fatal(err)
	}
	var inputs []workflow.ValidationInput
	for i, batch := range p.Batches {
		id, in := planBatchAction(d, batch.ID)
		inputs = append(inputs, in)
		if !vcs.SamePath(in.Workspace.Path, d.f.root) {
			t.Fatal("ordinary development did not use the project workspace", in.Workspace.Path)
		}
		body := "package main\n// " + batch.ID + "\n"
		if err := os.WriteFile(filepath.Join(in.Workspace.Path, batch.Artifacts[0]), []byte(body), 0600); err != nil {
			t.Fatal(err)
		}
		d.business(id, workflow.ValidationResult{Binding: in.Binding, Status: "PASS", Development: batchEvidence(in)})
		d.drive()
		if i < len(p.Batches)-1 {
			passDevelopmentBatchGates(d)
		}
	}
	for i, in := range inputs {
		if in.Workspace.ID != inputs[0].Workspace.ID || in.Workspace.Path != inputs[0].Workspace.Path {
			t.Fatalf("unit %s opened another development workspace: %s", p.Batches[i].ID, in.Workspace.Path)
		}
		// Each start is the previous unit's frozen candidate: it holds exactly
		// the earlier units' files, independent of the workspace's later HEAD.
		for j, batch := range p.Batches {
			_, err := (vcs.ExecRunner{}).Run(d.f.root, "git", "cat-file", "-e", in.Workspace.Identity+":"+batch.Artifacts[0])
			if (err == nil) != (j < i) {
				t.Fatalf("unit %s start %s has %s=%t", p.Batches[i].ID, in.Workspace.Identity, batch.ID, err == nil)
			}
		}
		if i > 0 && in.Workspace.Identity == inputs[i-1].Workspace.Identity {
			t.Fatal("serial units share one candidate identity")
		}
	}
	if body, err := os.ReadFile(record); err != nil || string(body) != "owner decisions\n" {
		t.Fatal("serial development lost owner records", err)
	}
	if resources := developmentWorkspaces(t, d); len(resources) != 1 {
		t.Fatalf("serial run created %d development workspaces", len(resources))
	}
}

// A repair continues the development workspace from the exact reviewed candidate.
func TestRepairContinuesTheDevelopmentWorkspace(t *testing.T) {
	requireEndToEnd(t)
	t.Parallel()
	d, in, id := nativeRepairReady(t, "P1")
	resources := developmentWorkspaces(t, d)
	if len(resources) != 1 || in.Workspace == nil || in.Workspace.ID != resources[0].ID {
		t.Fatalf("repair did not continue the development workspace: %+v %+v", in.Workspace, resources)
	}
	state := driverState(t, d)
	wave := state.Validation.Waves[len(state.Validation.Waves)-1]
	if in.Workspace.Identity != wave.Candidate.Identity {
		t.Fatal("repair does not start from the reviewed candidate", in.Workspace.Identity, wave.Candidate.Identity)
	}
	if err := os.WriteFile(filepath.Join(in.Workspace.Path, "app.go"), []byte("package main\nimport \"os\"\nfunc main(){if len(os.Args)>1&&os.Args[1]==\"invalid\"{os.Exit(2)}; println(\"composed\")}\n"), 0644); err != nil {
		t.Fatal(err)
	}
	d.business(id, workflow.ValidationResult{Binding: in.Binding, Status: "PASS", Development: &workflow.DevelopmentEvidence{Paths: []string{"app.go"}, Summary: "compose the documented output", AffectedCases: []string{"normal"}}})
	d.drive()
	if resources := developmentWorkspaces(t, d); len(resources) != 1 {
		t.Fatalf("repair created another development workspace: %d", len(resources))
	}
	if driverState(t, d).DevelopmentSnapshot() == wave.Candidate.Identity {
		t.Fatal("repair did not freeze a new candidate identity")
	}
}

// Investigation code remains in its frozen evidence, while its dependent
// delivery takes the accepted production start in the same editing directory.
func TestSpikeWorkspaceContinuesWithoutExperimentalEdits(t *testing.T) {
	requireEndToEnd(t)
	t.Parallel()
	p := commandPlan()
	spike := p.Batches[0]
	spike.ID, spike.Spike, spike.Artifacts = "investigate", true, []string{"probe.go"}
	spike.Subtasks = []plan.DevelopmentSubtask{{ID: "probe", Description: "Resolve the command input contract"}}
	p.Batches[0].DependsOn = []string{spike.ID}
	p.Batches = append([]plan.DevelopmentBatch{spike}, p.Batches...)
	d := nativeMasterDriver(t)
	passPreDevelopmentReviews(t, d, p)

	d.confirmRoute(routeDecisionForGates([]string{"quality"}))
	d.drive()
	id, in := planBatchAction(d, spike.ID)
	if err := os.WriteFile(filepath.Join(in.Workspace.Path, "probe.go"), []byte("package main\nvar experimental = true\n"), 0600); err != nil {
		t.Fatal(err)
	}
	d.business(id, workflow.ValidationResult{Binding: in.Binding, Status: "PASS", Development: batchEvidence(in)})
	d.drive()
	_, next := planBatchAction(d, "command")
	if next.Workspace.ID != in.Workspace.ID || next.Workspace.Path != in.Workspace.Path {
		t.Fatal("the investigation opened another serial development workspace")
	}
	if _, err := os.Stat(filepath.Join(next.Workspace.Path, "probe.go")); !os.IsNotExist(err) {
		t.Fatal("experimental code entered the delivery workspace", err)
	}
	if next.Development.Dependencies[spike.ID].ActionID != id {
		t.Fatal("the investigation conclusion was not carried to delivery")
	}
	if resources := developmentWorkspaces(t, d); len(resources) != 1 {
		t.Fatalf("investigation and delivery created %d workspaces", len(resources))
	}
}

// Independent units assigned to one workspace wait for one another's fixed
// candidate and gates; distinct topology workspaces own actual parallel work.
func TestSharedWorkspaceSerializesIndependentUnits(t *testing.T) {
	requireEndToEnd(t)
	t.Parallel()
	p := commandPlan()
	base := p.Batches[0]
	p.Batches = nil
	for _, name := range []string{"parser", "command", "extension"} {
		b := base
		b.ID, b.Artifacts = name, []string{name + ".go"}
		b.Subtasks = []plan.DevelopmentSubtask{{ID: name, Description: "Implement the independent command behavior"}}
		p.Batches = append(p.Batches, b)
	}
	d := nativeMasterDriver(t)
	passPreDevelopmentReviews(t, d, p)

	d.confirmRoute(routeDecisionForGates([]string{"quality"}))
	d.drive()
	workspace := ""
	for i := range p.Batches {
		var action string
		var in workflow.ValidationInput
		for id, candidate := range d.run.ValidationInputs {
			if candidate.Development == nil {
				continue
			}
			if action != "" {
				t.Fatal("independent units were allowed to edit the shared workspace concurrently")
			}
			action, in = id, candidate
		}
		if action == "" || in.Workspace == nil {
			t.Fatal("no independent unit was released")
		}
		if workspace != "" && workspace != in.Workspace.ID {
			t.Fatal("serial independent units opened different workspaces")
		}
		workspace = in.Workspace.ID
		path := in.Development.Batch.Artifacts[0]
		if err := os.WriteFile(filepath.Join(in.Workspace.Path, path), []byte("package main\n"), 0600); err != nil {
			t.Fatal(err)
		}
		d.business(action, workflow.ValidationResult{Binding: in.Binding, Status: "PASS", Development: batchEvidence(in)})
		d.drive()
		for _, pending := range d.run.ValidationInputs {
			if pending.Development != nil {
				t.Fatal("a shared workspace was released before its unit's gate completed")
			}
		}
		if i < len(p.Batches)-1 {
			passDevelopmentBatchGates(d)
		}
	}
	if resources := developmentWorkspaces(t, d); len(resources) != 1 {
		t.Fatalf("independent serial units created %d workspaces", len(resources))
	}
}

// Dependency chains and singleton checkpoint groups both make a repair serial.
// Their members preserve one run workspace and the original fixed-source gates.
func TestSerialRepairMembersShareTheRunDevelopmentWorkspace(t *testing.T) {
	requireEndToEnd(t)
	t.Parallel()
	for _, sample := range []struct {
		name, severity string
		checkpoint     bool
	}{
		{name: "dependency-chain", severity: "P1"},
		{name: "checkpoint-groups", severity: "P2", checkpoint: true},
	} {
		t.Run(sample.name, func(t *testing.T) {
			d, initial, action := nativeRepairReady(t, sample.severity)
			resources := developmentWorkspaces(t, d)
			if len(resources) != 1 {
				t.Fatal("initial repair has no unique run workspace")
			}
			workspace := resources[0]
			plan := repairBatchPlan("FINAL")
			plan.Batches[1].DependsOn = []string{"parser"}
			plan.Batches[2].DependsOn = []string{"logging"}
			if sample.checkpoint {
				plan.VerificationTier = "CHECKPOINT"
				plan.CheckpointGroups = [][]string{{"parser"}, {"logging"}, {"command"}}
				plan.CheckpointReason = "Verify each command boundary before the next group"
				for i := range plan.Batches {
					plan.Batches[i].DependsOn = nil
				}
			}
			d.business(action, workflow.ValidationResult{Binding: initial.Binding, Status: "PASS", GranularityReview: plan})
			d.drive()
			for _, batch := range plan.Batches {
				id, input := planBatchAction(d, batch.ID)
				if input.Workspace.ID != workspace.ID || input.Workspace.Path != workspace.Path {
					t.Fatal("a serial repair member opened another development workspace", batch.ID)
				}
				writers := 0
				for _, pending := range d.run.ValidationInputs {
					if pending.Development != nil {
						writers++
					}
				}
				if writers != 1 {
					t.Fatal("serial repair admitted concurrent writers", writers)
				}
				nativeMemberCompletion(t, d, id, input)
				for {
					var gateAction string
					var gate workflow.ValidationInput
					for id, pending := range d.run.ValidationInputs {
						if pending.Gate != nil && pending.Binding.Candidate != initial.Binding.Candidate {
							gateAction, gate = id, pending
							break
						}
					}
					if gateAction == "" {
						break
					}
					if gate.Workspace.ID == workspace.ID || gate.Gate.Candidate.Identity == "" {
						t.Fatal("serial repair gate does not own a fixed isolated candidate")
					}
					d.business(gateAction, workflow.ValidationResult{Binding: gate.Binding, Status: "PASS"})
					d.drive()
				}
				d.reopen()
				d.drive()
			}
			if sample.severity == "P2" {
				id, input := repairComparisonAction(t, d, "")
				if input.Repair.FinalCandidate == nil || len(input.Repair.MemberResults) != 3 {
					t.Fatal("serial repair lost its final integrated self-run")
				}
				nativeRepairComparison(t, d, id, input)
				d.drive()
			}
			state := driverState(t, d)
			for name, expected := range map[string]string{
				"parser.go":  "package main\nfunc parse() string { return \"parsed\" }\n",
				"logging.go": "package main\nfunc logMessage() string { return \"logged\" }\n",
				"command.go": "package main\nfunc command() string { return parse() }\n",
			} {
				body, err := (vcs.ExecRunner{}).Run(d.f.root, "git", "show", state.DevelopmentSnapshot()+":"+name)
				if err != nil || body != strings.TrimSpace(expected) {
					t.Fatal("final serial repair changed a member's exact content", name, body, err)
				}
			}
			if got := len(developmentWorkspaces(t, d)); got != 1 {
				t.Fatal("serial repair allocated more development workspaces", got)
			}
		})
	}
}

// A redone unit's replacement starts from the exact unit start. The edits the
// superseded worker left are kept at a run-owned location that the
// replacement's material names, and the run's cleanup releases them.
func TestRedoneUnitKeepsSupersededEdits(t *testing.T) {
	requireEndToEnd(t)
	t.Parallel()
	for _, name := range []string{"git", "svn", "p4"} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			d := nativeMasterDriver(t)
			if name != "git" {
				d, _ = startNativeProviderDriver(t, name)
			}
			redoneUnitKeepsSupersededEdits(t, d)
		})
	}
}

func redoneUnitKeepsSupersededEdits(t *testing.T, d *validationDriver) {
	passPreDevelopmentReviews(t, d, commandPlan())

	d.confirmRoute(routeDecisionForGates([]string{"quality"}))
	d.drive()
	id, in := planBatchAction(d, "command")
	d.receipt(id)
	requirement := driverState(t, d).RequirementArtifactPath()
	entries, err := os.ReadDir(in.Workspace.Path)
	if err != nil {
		t.Fatal(err)
	}
	tracked := ""
	for _, entry := range entries {
		if entry.Type().IsRegular() && !strings.HasPrefix(entry.Name(), ".") && entry.Name() != requirement && tracked == "" {
			tracked = entry.Name()
		}
	}
	original, err := os.ReadFile(filepath.Join(in.Workspace.Path, tracked))
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(in.Workspace.Path, tracked), []byte("superseded edit\n"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(in.Workspace.Path, "partial.go"), []byte("package main\n"), 0600); err != nil {
		t.Fatal(err)
	}
	priorPlan := driverState(t, d).ReadinessProposal()
	confirmValidationDocument(d, id, nil, validationDocument+"\n\n", false)
	refreshValidationPlan(d, priorPlan)
	for _, intent := range d.run.AdapterIntents {
		if intent.Adapter != nil && intent.Adapter.Operation == "op.workspace" {
			t.Fatal("the workspace was restored while the superseded worker could still write")
		}
	}
	d.completeWorkerTerminations()
	d.drive()
	next, replacement := planBatchAction(d, "command")
	native := d.f.resourceWorkspace(driverState(t, d), *replacement.Workspace)
	if body, err := os.ReadFile(filepath.Join(d.f.root, requirement)); err != nil || string(body) != validationDocument+"\n\n" {
		t.Fatalf("development redo changed the confirmed requirement: %q %v", body, err)
	}
	if next == id || replacement.Workspace.ID != in.Workspace.ID {
		t.Fatal("the replacement did not continue the run development workspace", next)
	}
	changed, err := native.ChangedPaths()
	if err != nil || slices.ContainsFunc(changed, func(path string) bool { return path != requirement }) {
		t.Fatal("superseded edits remained for the replacement:", changed, err)
	}
	if body, err := os.ReadFile(filepath.Join(in.Workspace.Path, tracked)); err != nil || !bytes.Equal(body, original) {
		t.Fatal("superseded edit replaced the unit start", err)
	}
	if _, err := os.Stat(filepath.Join(in.Workspace.Path, "partial.go")); !os.IsNotExist(err) {
		t.Fatal("a superseded new file remained for the replacement", err)
	}
	kept := driverState(t, d).ObsoleteActions[id].Superseded
	if kept == nil || kept.Base != in.Workspace.Source {
		t.Fatalf("superseded edits were not kept on the superseded writer's record: %+v", kept)
	}
	items, err := InspectResources(d.f.root, true)
	if err != nil || !slices.ContainsFunc(items, func(item vcs.ResourceResidue) bool {
		return item.Active && (item.Ref == kept.Location || item.Path != "" && vcs.SamePath(item.Path, kept.Location))
	}) {
		t.Fatal("cleanup did not protect the replacement's retained edits", items, err)
	}
	stored := func(path string) string {
		t.Helper()
		if kept.Identity != "" {
			body, err := (vcs.ExecRunner{}).RunRaw(d.f.root, "git", nil, "show", kept.Location+":"+path)
			if err != nil {
				t.Fatal(err)
			}
			return string(body)
		}
		body, err := os.ReadFile(filepath.Join(kept.Location, "files", filepath.FromSlash(path)))
		if err != nil {
			t.Fatal(err)
		}
		return string(body)
	}
	if stored(tracked) != "superseded edit\n" || stored("partial.go") != "package main\n" {
		t.Fatal("the kept location lost superseded edits")
	}
	kinds := map[string]string{}
	for _, change := range kept.Changes {
		kinds[change.Path] = change.Kind
	}
	if len(kinds) != 2 || kinds[tracked] != "M" || kinds["partial.go"] != "A" {
		t.Fatalf("kept changes do not summarize the superseded edits: %+v", kept.Changes)
	}
	if replacement.Development == nil || !reflect.DeepEqual(replacement.Development.Superseded, kept) {
		t.Fatal("the replacement material does not name the kept edits")
	}
	d.reopen()
	d.drive()
	reopened, input := planBatchAction(d, "command")
	if reopened != next || !reflect.DeepEqual(input, replacement) {
		t.Fatal("reopening changed the replacement's confirmed material or retained edits")
	}
	if body, err := os.ReadFile(filepath.Join(d.f.root, requirement)); err != nil || string(body) != validationDocument+"\n\n" {
		t.Fatalf("reopening changed the confirmed requirement: %q %v", body, err)
	}
	sections, err := worker.ContextSections(workflow.WorkerInput{Handler: definition.HandlerDevelopmentBatch, Validation: &replacement})
	if err != nil || len(sections["superseded"]) != 1 || sections["superseded"][0].(map[string]any)["location"] != kept.Location {
		t.Fatal("the replacement context does not present the kept edits", err)
	}
	// Keeping again never replaces the original kept edits.
	if err := os.WriteFile(filepath.Join(in.Workspace.Path, "later.go"), []byte("package main\n"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := native.KeepEdits(kept.Location, kept.Base, []string{"later.go"}, "repeat"); err != nil {
		t.Fatal(err)
	}
	if identity, changes, found, err := native.KeptEdits(kept.Location, kept.Base); err != nil || !found || identity != kept.Identity || !reflect.DeepEqual(changes, kept.Changes) {
		t.Fatal("a repeated keep replaced the original superseded edits", err)
	}
	if err := os.Remove(filepath.Join(in.Workspace.Path, "later.go")); err != nil {
		t.Fatal(err)
	}
	for id := range d.run.PendingActions {
		d.receipt(id)
	}
	continueBusinessNode(d, "abort")
	d.completeWorkerTerminations()
	d.drive()
	if d.run.Termination == nil || !d.run.Termination.ResourcesCleaned() {
		t.Fatal("the cancelled run did not finish its cleanup")
	}
	if _, _, found, err := d.f.vcs.KeptEdits(kept.Location, kept.Base); err != nil || found {
		t.Fatal("the run cleanup kept the superseded edits", err)
	}
}

// A unit issued with no batch gate before it continues from the delivery its
// predecessors left in the development workspace, and the delivery candidate
// holds every delivery batch. Spike code is removed at the next delivery start
// and is never delivered.
func TestBatchesWithoutBatchGatesContinueFromAcceptedDelivery(t *testing.T) {
	requireEndToEnd(t)
	t.Parallel()
	batch := func(id string, dependsOn ...string) plan.DevelopmentBatch {
		b := commandPlan().Batches[0]
		b.ID, b.DependsOn = id, dependsOn
		b.Subtasks = []plan.DevelopmentSubtask{{ID: id + "-body", Description: "implement " + id}}
		b.Artifacts = []string{id + ".go"}
		return b
	}
	spike := batch("probe")
	spike.Spike = true
	serial := []plan.DevelopmentBatch{batch("first"), batch("second", "first"), batch("third", "second")}
	joined := []plan.DevelopmentBatch{batch("left"), batch("right"), batch("joined", "left", "right")}
	probed := []plan.DevelopmentBatch{spike, batch("first", "probe"), batch("second", "first")}
	checkpoints := [][]string{{"first"}, {"second", "third"}}

	// The configuration rules allow two shapes without batch gates: the quality
	// gate duty closed, or its ordinary gates emptied while QA keeps its modes.
	closed := &workflow.FlowSelection{Disabled: []string{"gate", "qa"}}
	for _, scenario := range []struct {
		name        string
		batches     []plan.DevelopmentBatch
		checkpoints [][]string
		selection   *workflow.FlowSelection
		modes       []string
		reopen      bool
	}{
		{name: "serial/gates-closed", batches: serial, selection: closed},
		{name: "serial/gates-emptied/reopened", batches: serial, reopen: true},
		{name: "serial/gates-emptied/whitebox", batches: serial, modes: []string{"whitebox"}},
		{name: "serial/gates-emptied/checkpoints", batches: serial, checkpoints: checkpoints},
		{name: "independent-then-joined/gates-emptied", batches: joined},
		{name: "spike-then-serial/gates-emptied", batches: probed},
	} {
		t.Run(scenario.name, func(t *testing.T) {
			t.Parallel()
			p := commandPlan()
			p.Batches = slices.Clone(scenario.batches)
			if scenario.checkpoints != nil {
				p.VerificationTier, p.CheckpointGroups = "CHECKPOINT", scenario.checkpoints
				p.CheckpointReason = "The first delivery is verifiable before the batches that consume it"
			}
			root := t.TempDir()
			d := nativeMasterAt(t, root, snapshotRepoCommits(t, root)[0], nil, scenario.selection)
			passPreDevelopmentReviews(t, d, p)
			d.confirmRoute(routeDecisionForGates(scenario.modes))
			d.drive()

			delivered := map[string]string{}
			for _, b := range p.Batches {
				id, in := planBatchAction(d, b.ID)
				if scenario.reopen {
					d.reopen()
					d.drive()
					again, restored := planBatchAction(d, b.ID)
					if again != id || !reflect.DeepEqual(restored.Workspace, in.Workspace) {
						t.Fatalf("reopened batch %s changed its start: %+v, issued %+v", b.ID, restored.Workspace, in.Workspace)
					}
				}
				for path, want := range delivered {
					if body, err := os.ReadFile(filepath.Join(in.Workspace.Path, path)); err != nil || string(body) != want {
						t.Errorf("batch %s started without accepted %s: %q %v", b.ID, path, body, err)
					}
				}
				if _, err := os.Stat(filepath.Join(in.Workspace.Path, "probe.go")); !b.Spike && !os.IsNotExist(err) {
					t.Errorf("delivery batch %s started with spike code: %v", b.ID, err)
				}
				path := b.Artifacts[0]
				body := "package main\n// " + b.ID + "\n"
				if err := os.WriteFile(filepath.Join(in.Workspace.Path, path), []byte(body), 0600); err != nil {
					t.Fatal(err)
				}
				if !b.Spike {
					delivered[path] = body
				}
				d.business(id, workflow.ValidationResult{Binding: in.Binding, Status: "PASS", Development: batchEvidence(in)})
				if scenario.reopen {
					d.reopen()
				}
				d.drive()
			}
			if len(scenario.modes) != 0 {
				design, in := d.action("engine.qa.design.v6")
				manifest := in.Manifest
				manifest.Cases = []qa.AcceptanceCase{{CaseID: "valid", Scenario: "SUCCESS", TestRef: "app_test.go::TestValid", Oracle: "The command accepts the actual word", Files: []string{"app_test.go"}}, {CaseID: "invalid", Scenario: "MISUSE", TestRef: "app_test.go::TestInvalid", Oracle: "The command rejects empty input", Files: []string{"app_test.go"}}}
				manifest.Edges = []qa.CoverageEdge{{SourceID: "REQ-001", PointID: "AC-001", CaseID: "valid"}, {SourceID: "REQ-001", PointID: "AC-001", CaseID: "invalid"}}
				delivered["app_test.go"] = "package main\nimport \"testing\"\nfunc TestValid(t *testing.T) {}\nfunc TestInvalid(t *testing.T) {}\n"
				if err := os.WriteFile(filepath.Join(in.Workspace.Path, "app_test.go"), []byte(delivered["app_test.go"]), 0600); err != nil {
					t.Fatal(err)
				}
				d.business(design, workflow.ValidationResult{Binding: in.Binding, Status: "PASS", Manifest: &manifest, Development: &workflow.DevelopmentEvidence{Paths: []string{"app_test.go"}}})
				d.drive()
				review, artifact := d.action("engine.qa.review.rationale.v2")
				approved := approvedReview(manifest)
				d.business(review, workflow.ValidationResult{Binding: artifact.Binding, Status: "PASS", Review: &approved})
				d.drive()
			}
			candidate := driverState(t, d).Validation.Candidate
			if candidate == nil {
				t.Fatal("completed batches froze no delivery candidate")
			}
			show := func(path string) (string, error) {
				body, err := (vcs.ExecRunner{}).RunRaw(d.f.root, "git", nil, "show", candidate.Identity+":"+path)
				return string(body), err
			}
			for path, want := range delivered {
				if body, err := show(path); err != nil || body != want {
					t.Errorf("delivery candidate %s = %q, want %q: %v", path, body, want, err)
				}
			}
			if body, err := show("probe.go"); err == nil {
				t.Fatalf("delivery candidate holds spike code: %q", body)
			}
		})
	}
}
