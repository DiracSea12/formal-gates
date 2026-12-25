package app

import (
	"encoding/json"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"formal-gates/internal/engine/vcs"
	"formal-gates/internal/engine/workflow"
)

func TestResourceInspectionProtectsActiveRunAndCleansTerminalResources(t *testing.T) {
	requireEndToEnd(t)
	root := filepath.Join(t.TempDir(), "project[records]")
	if err := os.MkdirAll(root, 0700); err != nil {
		t.Fatal(err)
	}
	base := snapshotRepoCommits(t, root)[0]
	native := vcs.New(root, nil)
	path := filepath.Join(root, ".gates", "qa-isolation", "editing")
	ref := "refs/formal-gates/owner/development"
	if err := native.AddWorktree(path, base); err != nil {
		t.Fatal(err)
	}
	if err := native.Pin(ref, base); err != nil {
		t.Fatal(err)
	}
	r := workflow.NativeResource{ID: "editing", Owner: "owner", Role: "development", Path: path, Ref: ref, Source: base, Status: "READY"}
	state := workflow.State{RunID: "owner", VCSName: "git", NativeResources: map[string]workflow.NativeResource{
		r.ID:       r,
		"borrowed": {Path: root, Borrowed: true},
	}}
	file := filepath.Join(root, ".gates", "engine", "owner", "state.json")
	body := writeResourceProjection(t, file, map[string]any{"content": state})
	resources, err := InspectResources(root, true)
	if err != nil || len(resources) != 2 {
		t.Fatalf("active inventory: %+v %v", resources, err)
	}
	for _, r := range resources {
		if !r.Active {
			t.Fatal("active resource orphaned", r)
		}
	}
	if data, err := os.ReadFile(file); err != nil || string(data) != string(body) {
		t.Fatal("active state changed", err)
	}
	state.Phase = workflow.PhaseTerminal
	summary := terminalSummaryPath(filepath.Dir(file))
	summaryBody := writeResourceProjection(t, summary, map[string]any{"termination": state})
	if err := os.Remove(file); err != nil {
		t.Fatal(err)
	}
	resources, err = InspectResources(root, false)
	if err != nil || len(resources) != 2 {
		t.Fatalf("terminal inventory: %+v %v", resources, err)
	}
	for _, r := range resources {
		if r.Active {
			t.Fatal("terminal run still keeps resource active", r)
		}
	}
	resources, err = InspectResources(root, true)
	if err != nil || len(resources) != 0 {
		t.Fatalf("cleanup: %+v %v", resources, err)
	}
	if _, err := native.Resolve(); err != nil {
		t.Fatal("project workspace removed", err)
	}
	if data, err := os.ReadFile(summary); err != nil || string(data) != string(summaryBody) {
		t.Fatal("terminal summary changed", err)
	}
}

func TestResourceInspectionProtectsLinkedRunRegistrationAndPendingEdits(t *testing.T) {
	requireEndToEnd(t)
	sandbox := t.TempDir()
	root, linked := filepath.Join(sandbox, "project"), filepath.Join(sandbox, "linked")
	if err := os.Mkdir(root, 0700); err != nil {
		t.Fatal(err)
	}
	base := snapshotRepoCommits(t, root)[0]
	native := vcs.New(root, nil)
	if err := native.AddWorktree(linked, base); err != nil {
		t.Fatal(err)
	}
	owner := "linked-owner"
	kept := "refs/formal-gates/" + owner + "/superseded-writer"
	registered := "refs/formal-gates/original-namespace/development"
	path := filepath.Join(root, ".gates", "qa-isolation", "editing")
	orphan := "refs/formal-gates/finished-owner/development"
	state := workflow.State{
		RunID: owner, VCSName: "git",
		NativeResources: map[string]workflow.NativeResource{"editing": {Owner: owner, Path: path, Ref: registered, Status: "CLEANED"}},
		PendingHostActions: map[string]workflow.HostActionIntent{"workspace": {Adapter: &workflow.AdapterHostAction{
			Operation: "op.workspace", Params: map[string]any{"superseded": workflow.SupersededEdits{Location: kept}},
		}}},
	}
	file := filepath.Join(linked, ".gates", "engine", owner, "state.json")
	originalState := writeResourceProjection(t, file, map[string]any{"content": state})
	if err := native.AddWorktree(path, base); err != nil {
		t.Fatal(err)
	}
	for _, ref := range []string{registered, orphan} {
		if err := native.Pin(ref, base); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(filepath.Join(linked, "app.go"), []byte("package main\n\nfunc main() { println(1) }\n"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := native.At(linked).KeepEdits(kept, base, []string{"app.go"}, "retain original workspace edits"); err != nil {
		t.Fatal(err)
	}
	items, err := InspectResources(root, true)
	if err != nil || len(items) != 3 {
		t.Fatalf("linked resource inventory: %+v %v", items, err)
	}
	for _, item := range items {
		if !item.Active {
			t.Fatal("linked run resource is unprotected", item)
		}
	}
	if _, changes, found, err := native.KeptEdits(kept, base); err != nil || !found || len(changes) != 1 || changes[0].Path != "app.go" {
		t.Fatal("original pending edit is missing", changes, found, err)
	}
	if ref, err := native.Ref(orphan); err != nil || ref != "" {
		t.Fatal("unowned original reference remains", ref, err)
	}
	if data, err := os.ReadFile(file); err != nil || string(data) != string(originalState) {
		t.Fatal("linked run record changed", err)
	}
}

func TestResourceInspectionUsesOriginalNativeProvider(t *testing.T) {
	requireEndToEnd(t)
	for _, provider := range []string{"svn", "p4"} {
		t.Run(provider, func(t *testing.T) {
			nativeRoot, source, runner := nativeProviderFixture(t, provider)
			if provider == "p4" {
				t.Setenv("P4TICKETS", runner.tickets)
				t.Setenv("P4PORT", "127.0.0.1:1")
			}
			if items, err := InspectResources(nativeRoot, false); err != nil || len(items) != 0 {
				t.Fatalf("%s before its first run: %+v %v", provider, items, err)
			}

			root := t.TempDir()
			base := snapshotRepoCommits(t, root)[0]
			git := vcs.New(root, nil)
			ref := "refs/formal-gates/unregistered/kept"
			if err := git.Pin(ref, base); err != nil {
				t.Fatal(err)
			}
			native := vcs.NewNative(nativeRoot, provider, runner)
			resource := workflow.NativeResource{
				ID: "workspace", Owner: "finished-owner", Role: "blackbox-design",
				Path: filepath.Join(root, ".gates", "qa-isolation", "registered-workspace"), Source: source, Status: "READY",
				Handle: vcs.PlanWorkspace(provider, source, "finished-owner", "workspace"),
			}
			if err := native.CreateWorkspace(resource.Path, source, "registered native fixture", resource.Handle); err != nil {
				t.Fatal(err)
			}
			if err := os.RemoveAll(resource.Path); err != nil {
				t.Fatal(err)
			}
			if absent, err := native.WorkspaceAbsent(resource.Path, resource.Handle); err != nil || absent {
				t.Fatalf("missing checkout hid the original %s registration: %v %v", provider, absent, err)
			}

			summary := terminalSummaryPath(filepath.Join(root, EngineNamespace, resource.Owner))
			body := writeResourceProjection(t, summary, map[string]any{"termination": map[string]any{
				"runId": resource.Owner, "vcsName": provider, "phase": "TERMINAL",
				"tasks":           map[string]string{"development": "DONE"},
				"nativeResources": map[string]workflow.NativeResource{resource.ID: resource},
			}})
			plannedPath := filepath.Join(root, ".gates", "qa-isolation", "active-plan")
			activeFile := filepath.Join(root, ".gates", "engine", "active-owner", "state.json")
			writeResourceProjection(t, activeFile, map[string]any{"content": workflow.State{
				RunID: "active-owner", VCSName: provider,
				NativeResources: map[string]workflow.NativeResource{"planned": {Path: plannedPath, Status: "PLANNED"}},
			}})
			items, err := InspectResources(root, false)
			if err != nil || len(items) != 3 {
				t.Fatalf("mixed inventory: %+v %v", items, err)
			}
			if !slices.ContainsFunc(items, func(item vcs.ResourceResidue) bool { return item.Ref == ref && !item.Active }) {
				t.Fatalf("terminal %s owner hid Git ref: %+v", provider, items)
			}
			if !slices.ContainsFunc(items, func(item vcs.ResourceResidue) bool {
				return vcs.SamePath(item.Path, resource.Path) && item.Source == source && item.Handle == resource.Handle && !item.Active
			}) {
				t.Fatalf("missing original %s handle: %+v", provider, items)
			}
			for range 2 {
				if items, err := InspectResources(root, true); err != nil || len(items) != 1 ||
					!items[0].Active || !vcs.SamePath(items[0].Path, plannedPath) {
					t.Fatalf("mixed cleanup: %+v %v", items, err)
				}
			}
			if absent, err := native.WorkspaceAbsent(resource.Path, resource.Handle); err != nil || !absent {
				t.Fatalf("%s registration remains: %v %v", provider, absent, err)
			}
			if identity, err := git.Ref(ref); err != nil || identity != "" {
				t.Fatalf("Git ref remains: %s %v", identity, err)
			}
			if current, err := git.Resolve(); err != nil || current != base {
				t.Fatalf("Git project changed: %s %v", current, err)
			}
			if _, err := native.Resolve(); err != nil {
				t.Fatalf("%s project changed: %v", provider, err)
			}
			if data, err := os.ReadFile(summary); err != nil || string(data) != string(body) {
				t.Fatal("terminal summary changed", err)
			}
		})
	}
}

func TestResourceInspectionProtectsNativeEditsBeforeReceipt(t *testing.T) {
	for _, provider := range []string{"svn", "p4"} {
		t.Run(provider, func(t *testing.T) {
			root := t.TempDir()
			path := filepath.Join(root, ".gates", "qa-isolation", "superseded-writer")
			edits := workflow.SupersededEdits{ActionID: "writer", Location: path}
			file := filepath.Join(root, ".gates", "engine", "owner", "state.json")
			state := workflow.State{RunID: "owner", VCSName: provider, PendingHostActions: map[string]workflow.HostActionIntent{
				"workspace": {Adapter: &workflow.AdapterHostAction{Operation: "op.workspace", Params: map[string]any{"superseded": edits}}},
				"cleanup":   {Adapter: &workflow.AdapterHostAction{Operation: "op.cleanup", Params: map[string]any{"superseded": []workflow.SupersededEdits{edits}}}},
			}}
			originalState := writeResourceProjection(t, file, map[string]any{"content": state})
			native := vcs.NewNative(root, provider, nil)
			if err := native.KeepEdits(path, "", nil, "keep original workspace edits"); err != nil {
				t.Fatal(err)
			}
			items, err := InspectResources(root, true)
			if err != nil || len(items) != 1 || !items[0].Active || !vcs.SamePath(items[0].Path, path) {
				t.Fatal("the original native intent did not protect its retained edits", items, err)
			}
			if _, _, found, err := native.KeptEdits(path, ""); err != nil || !found {
				t.Fatal("the pending original edits disappeared", found, err)
			}
			if bytes, err := os.ReadFile(file); err != nil || string(bytes) != string(originalState) {
				t.Fatal("the original pending state changed", err)
			}
		})
	}
}

func TestResourceInspectionRefusesUnboundDirectoryAndDamagedOwner(t *testing.T) {
	root := t.TempDir()
	path := filepath.Join(root, ".gates", "qa-isolation", "unbound")
	if err := os.MkdirAll(path, 0700); err != nil {
		t.Fatal(err)
	}
	items, err := InspectResources(root, false)
	if err != nil || len(items) != 1 || !vcs.SamePath(items[0].Path, path) {
		t.Fatalf("unbound inventory: %+v %v", items, err)
	}
	if _, err := InspectResources(root, true); err == nil || !strings.Contains(err.Error(), "requires owner recovery") {
		t.Fatalf("unbound cleanup: %v", err)
	}
	if _, err := os.Stat(path); err != nil {
		t.Fatal("unbound directory changed", err)
	}
	file := filepath.Join(root, ".gates", "engine", "owner", "state.json")
	writeResourceProjection(t, file, map[string]any{"content": map[string]any{
		"runId": "owner", "vcsName": "svn",
		"nativeResources": map[string]any{"workspace": map[string]any{"handle": map[string]int{"url": 1}}},
	}})
	if _, err := InspectResources(root, false); err == nil || !strings.Contains(err.Error(), file) {
		t.Fatalf("damaged native record was accepted: %v", err)
	}
}

func writeResourceProjection(t *testing.T, file string, data map[string]any) []byte {
	t.Helper()
	body, err := json.Marshal(data)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Dir(file), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(file, body, 0600); err != nil {
		t.Fatal(err)
	}
	return body
}

func TestTerminalResourceVerificationPreservesBorrowedProject(t *testing.T) {
	requireEndToEnd(t)
	root := t.TempDir()
	snapshotRepoCommits(t, root)
	r := workflow.NativeResource{ID: "development", Path: root, Borrowed: true, Status: "CLEANED"}
	f := &Application{root: root, vcs: vcs.New(root, nil)}
	s := &workflow.State{NativeResources: map[string]workflow.NativeResource{r.ID: r}}
	if err := f.verifyResourceCleanup(s); err != nil {
		t.Fatal(err)
	}
	if _, err := f.vcs.Resolve(); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(root, ".gates", "qa-isolation", "remaining")
	if err := os.MkdirAll(path, 0700); err != nil {
		t.Fatal(err)
	}
	r.Path, r.Borrowed = path, false
	s.NativeResources[r.ID] = r
	if err := f.verifyResourceCleanup(s); err == nil {
		t.Fatal("terminal cleanup concealed an existing resource directory")
	}
}

func TestBorrowedWorkspaceDeliveryRetainsOwnerRecords(t *testing.T) {
	requireEndToEnd(t)
	root := t.TempDir()
	base := snapshotRepoCommits(t, root)[0]
	d := nativeMasterAt(t, root, base, nil, &workflow.FlowSelection{Disabled: []string{"qa", "gate"}})
	passPreDevelopmentReviews(t, d, commandPlan())
	d.confirmRoute(routeDecisionForGates([]string{"quality"}))
	d.drive()
	id, input := planBatchAction(d, "command")
	if !vcs.SamePath(input.Workspace.Path, root) || !input.Workspace.Borrowed {
		t.Fatal("developer did not borrow main workspace", input.Workspace)
	}
	record := filepath.Join(root, "owner-notes.md")
	if err := os.WriteFile(record, []byte("owner decisions\n"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := d.f.RecordWorkspaceWrites(workflow.WorkspaceWriter{Session: "owner"}, []string{record}); err != nil {
		t.Fatal(err)
	}
	if err := d.f.vcs.Track([]string{"owner-notes.md"}); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "app.go"), []byte("package main\nfunc main(){println(\"ready\")}\n"), 0600); err != nil {
		t.Fatal(err)
	}
	d.business(id, workflow.ValidationResult{Binding: input.Binding, Status: "PASS", Development: batchEvidence(input)})
	d.drive()
	if d.run.Status != "COMPLETE" {
		t.Fatalf("delivery blocked: %s %+v", d.run.Status, d.run.Next)
	}
	if data, err := os.ReadFile(record); err != nil || string(data) != "owner decisions\n" {
		t.Fatalf("record lost: %q %v", data, err)
	}
	if entry, err := d.f.vcs.Entry("HEAD", "owner-notes.md"); err != nil || entry != "" {
		t.Fatalf("record entered candidate: %q %v", entry, err)
	}
	staged, err := (vcs.ExecRunner{}).Run(root, "git", "diff", "--cached", "--name-only")
	if err != nil || staged != "owner-notes.md" {
		t.Fatalf("record staging changed: %q %v", staged, err)
	}
	if d.run.Termination == nil || !d.run.Termination.ResourcesCleaned() {
		t.Fatal("terminal resource evidence missing")
	}
	d.reopen()
	d.drive()
	if d.run.Status != "COMPLETE" {
		t.Fatal("terminal replay failed")
	}
}
