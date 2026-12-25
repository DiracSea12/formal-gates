package app

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"formal-gates/internal/engine/testkit"
	"maps"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"sync"
	"testing"

	"formal-gates/internal/app/runstate"
	"formal-gates/internal/engine/definition"
	developmentplan "formal-gates/internal/engine/plan"
	"formal-gates/internal/engine/qa"
	"formal-gates/internal/engine/review"
	"formal-gates/internal/engine/vcs"
	"formal-gates/internal/engine/worker"
	"formal-gates/internal/engine/workflow"
	"formal-gates/internal/host"
	"formal-gates/internal/settings"
)

// These trajectories use the public drive/submit surface and actual Git
// branches, conflicts, modes, artifacts, validation targets and cleanup.
func mainlineReady(t *testing.T, conflict string, identical bool, supplied ...*developmentplan.GranularityReview) (*validationDriver, []*validationDriver) {
	t.Helper()
	return mainlineWithCases(t, conflict, identical, simpleManifest, supplied...)
}

// mainlineWithCases delivers three slices to a main line that runs the given cases.
func mainlineWithCases(t *testing.T, conflict string, identical bool, cases func(workflow.ValidationInput) qa.AcceptanceManifest, supplied ...*developmentplan.GranularityReview) (*validationDriver, []*validationDriver) {
	t.Helper()
	root := t.TempDir()
	base := snapshotRepoCommits(t, root)[0]
	if err := os.WriteFile(filepath.Join(root, "go.mod"), []byte("module command\n\ngo 1.22\n"), 0644); err != nil {
		t.Fatal(err)
	}
	runner := vcs.ExecRunner{}
	if conflict == "markdown" {
		if err := os.WriteFile(filepath.Join(root, "README.md"), []byte("Heading\n=======\n\nbase choice\n"), 0644); err != nil {
			t.Fatal(err)
		}
	}
	if conflict == "binary" {
		if err := os.WriteFile(filepath.Join(root, "asset.bin"), []byte{0, 0}, 0644); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := runner.Run(root, "git", "add", "--all"); err != nil {
		t.Fatal(err)
	}
	if _, err := runner.Run(root, "git", "commit", "-m", "command module"); err != nil {
		t.Fatal(err)
	}
	master := nativeMasterAt(t, root, base, nil)
	plan := splitCommandPlan("parser", "command", "tooling")
	if len(supplied) > 0 {
		plan = supplied[0]
	}
	plan.Batches[0].ID = plan.Batches[0].Owner
	for i := range plan.Batches {
		batch := &plan.Batches[i]
		if batch.Owner != "master-merge" {
			batch.Artifacts = []string{batch.Owner + ".go"}
			if identical {
				batch.Artifacts = []string{"app.go"}
			}
		}
	}
	passPreDevelopmentReviews(t, master, plan)
	route := routeDecisionForGates([]string{"blackbox", "quality", "security"})
	master.configureRoute(&route)

	topology := &developmentplan.TopologyDecision{Decision: "split", Slices: []string{"parser", "command", "tooling"}, ACOwners: []developmentplan.ACOwner{{AC: "AC-001", Owner: "master-merge"}}, SplitCount: 3, Parallel: "three independent slices"}
	master.adoptPlan()
	master.drive()
	design, input := master.action("engine.qa.design.v6")
	if input.Manifest.Binding.ReviewKind != qa.ReviewMerge {
		t.Fatal("retained master did not start merge QA design")
	}
	manifest := cases(input)
	master.business(design, workflow.ValidationResult{Binding: input.Binding, Status: "PASS", Manifest: &manifest})
	master.drive()
	reviewer, reviewInput := master.action("engine.qa.review.rationale.v2")
	review := approvedReview(manifest)
	master.business(reviewer, workflow.ValidationResult{Binding: reviewInput.Binding, Status: "PASS", Review: &review})
	master.drive()
	if driverState(t, master).Validation.Sets[qa.ReviewMerge].Status != "FROZEN" {
		t.Fatal("merge cases did not freeze before child development")
	}
	var children []*validationDriver
	for index, sliceID := range topology.Slices {
		state := driverState(t, master)
		childFacade, err := testDependencies().Open(master.f.root, state.SliceChildren[sliceID])
		if err != nil {
			t.Fatal(err)
		}
		run, err := childFacade.Show()
		if err != nil {
			t.Fatal(err)
		}
		child := &validationDriver{t: t, f: childFacade, run: run, revision: master.revision, git: childFacade.vcs}
		route := developmentplan.RouteDecision{Gates: []string{"quality", "security"}, Selected: []string{"quality", "security"}}
		if index == 1 {
			route.Selected = []string{"security"}
		}
		child.configureRoute(&route)

		child.drive()
		inherited := driverState(t, child).InheritedDevelopmentPlan()
		id, in := planBatchAction(child, inherited.Batches[0].ID)
		path := sliceID + ".go"
		body := []byte("package main\n// " + sliceID + "\n")
		if identical {
			path = "app.go"
			body = []byte("package main\n// shared command behavior\nfunc main() {}\n")
		}
		if conflict != "" && index < 2 {
			path = "app.go"
			body = []byte("package main\n// " + sliceID + " chooses command behavior\nfunc main() {}\n")
		}
		if conflict == "markdown" && index < 2 {
			path, body = "README.md", []byte("Heading\n=======\n\n"+sliceID+" choice\n")
		}
		if conflict == "binary" && index < 2 {
			path, body = "asset.bin", []byte{0, byte(index + 1)}
		}
		if conflict == "delete" && index == 0 {
			if err := os.Remove(filepath.Join(in.Workspace.Path, path)); err != nil {
				t.Fatal(err)
			}
		} else if err := os.WriteFile(filepath.Join(in.Workspace.Path, path), body, 0644); err != nil {
			t.Fatal(err)
		}
		if !identical {
			module := []byte("package main\n")
			if conflict == "delete" && index == 0 {
				module = []byte("package main // parser implementation\n\nfunc parseCommand(value string) string { return value }\nfunc main() {}\n")
			}
			if err := os.WriteFile(filepath.Join(in.Workspace.Path, sliceID+".go"), module, 0644); err != nil {
				t.Fatal(err)
			}
		}
		evidence := batchEvidence(in)
		if !slices.Contains(evidence.Paths, path) {
			evidence.Paths = append(evidence.Paths, path)
		}
		if index == 2 && !identical {
			if err := os.WriteFile(filepath.Join(in.Workspace.Path, "tool"), []byte("#!/bin/sh\nexit 0\n"), 0755); err != nil {
				t.Fatal(err)
			}
			if _, err := runner.Run(in.Workspace.Path, "git", "update-index", "--add", "--chmod=+x", "tool"); err != nil {
				t.Fatal(err)
			}
			evidence.Paths = append(evidence.Paths, "tool")
		}
		child.business(id, workflow.ValidationResult{Binding: in.Binding, Status: "PASS", Development: evidence})
		child.drive()
		deferOldFailure(child, workflow.ValidationResult{Binding: in.Binding, Status: "PASS", Development: evidence})
		completeSliceGates(t, child)
		if _, _, err := child.f.verifyDelivered(); err != nil {
			t.Fatal(err)
		}
		child.drive()
		if conflict == "delete" && index == 0 {
			proof := readSliceReceipt(t, child)
			diff, err := runner.Run(root, "git", "diff", "--summary", state.ChildCreation.Source, proof.Receipt.Snapshot)
			if err != nil || !strings.Contains(diff, "delete mode") || strings.Contains(diff, "rename") {
				t.Fatal("delete fixture must have a native deletion without rename", diff, err)
			}
		}
		children = append(children, child)
	}
	return master, children
}

func mainlineChildren(t *testing.T, conflict string) (*validationDriver, []*validationDriver) {
	master, children := mainlineReady(t, conflict, false)
	master.drive()
	return master, children
}

type mergeInterruption struct {
	vcs.Runner
	point            string
	root             string
	interrupted      bool
	merges, commits  int
	cleanupError     error
	cleanupDirectory string
	cleanupArguments []string
	observeCleanup   func()
}

func (r *mergeInterruption) Run(dir, command string, args ...string) (string, error) {
	if r.observeCleanup != nil {
		r.observeCleanup()
	}
	out, err := r.Runner.Run(dir, command, args...)
	merge := command == "git" && slices.Contains(args, "--no-commit")
	commits := func(operation string) bool {
		return command == "git" && slices.Contains(args, "commit") && strings.Contains(strings.Join(args, " "), "formal-gates "+operation+" ")
	}
	candidate, commit := commits("candidate"), commits("merge")
	promotion := dir == r.root && command == "git" && len(args) > 1 && args[0] == "update-ref" && args[1] == "HEAD"
	resolution := command == "git" && len(args) > 0 && args[0] == "add" && slices.Contains(args, "app.go")
	cleanup := command == "git" && len(args) > 1 && args[0] == "worktree" && args[1] == "remove"
	if merge {
		r.merges++
	}
	if commit {
		r.commits++
	}
	if err == nil && !r.interrupted && (r.point == "candidate" && candidate || r.point == "merge" && merge || r.point == "commit" && commit || r.point == "later-commit" && commit && r.commits == 2 || r.point == "resolution" && resolution || r.point == "promotion" && promotion || r.point == "cleanup" && cleanup) {
		r.interrupted = true
		if r.point == "cleanup" {
			r.cleanupDirectory, r.cleanupArguments = dir, slices.Clone(args)
			if r.cleanupError != nil {
				return out, r.cleanupError
			}
		}
		panic("native response lost")
	}
	return out, err
}

func TestMainlineReopenAdmitsOriginalNativePrefixes(t *testing.T) {
	requireEndToEnd(t)
	t.Parallel()
	for _, point := range []string{"merge", "commit"} {
		t.Run(point, func(t *testing.T) {
			t.Parallel()
			r := &mergeInterruption{Runner: vcs.ExecRunner{}, point: point}
			master, _ := mainlineReady(t, "", false)
			root := master.f.root
			testkit.WithVCSRunner(master.f.root, r)
			master.f.vcs = vcs.New(root, r)
			func() {
				defer func() {
					if recover() == nil {
						t.Fatal("native interruption was not reached")
					}
				}()
				_, _ = master.f.Drive()
			}()
			master.reopen()
			testkit.WithVCSRunner(master.f.root, r)
			master.f.vcs = vcs.New(root, r)
			master.drive()
			if driverState(t, master).Validation.Candidate == nil || r.merges != 3 || r.commits != 3 {
				t.Fatal("native prefix replayed or candidate omitted", r.merges, r.commits)
			}
			before := driverState(t, master).Validation.Candidate.Identity
			master.reopen()
			master.drive()
			if driverState(t, master).Validation.Candidate.Identity != before {
				t.Fatal("reopen changed frozen candidate")
			}
		})
	}
}

func passMainlineTargets(t *testing.T, master *validationDriver) {
	t.Helper()
	for len(master.run.ValidationInputs) > 0 {
		submitMainlineTarget(t, master)
		master.drive()
	}
}

func submitMainlineTarget(t *testing.T, master *validationDriver) {
	t.Helper()
	var id string
	var input workflow.ValidationInput
	for action, in := range master.run.ValidationInputs {
		if in.Handler == "engine.qa.execution.v4" || in.Handler == "engine.gate.v3" {
			id, input = action, in
			break
		}
	}
	if id == "" {
		t.Fatalf("unexpected mainline task: %+v", master.run.ValidationInputs)
	}
	master.business(id, mainlineResult(input))
}

func TestMainlineIntegratesFixedOrderWithFrozenCasesAndFullChildGates(t *testing.T) {
	requireEndToEnd(t)
	t.Parallel()
	master, children := mainlineChildren(t, "")
	var mu sync.Mutex
	interactions := map[string]int{}
	active, err := children[0].f.AdmitAndAdvance(t.Context(), Session{Interact: func(_ context.Context, owner *Application, run Run, _ func()) (bool, error) {
		mu.Lock()
		interactions[owner.runID]++
		mu.Unlock()
		if owner.runID != run.RunID {
			t.Errorf("interaction for %s reached %s", run.RunID, owner.runID)
		}
		return false, nil
	}})
	if err != nil || active.Run.RunID != master.f.runID || active.Run.Status != "ACTIVE" || active.Run.Termination != nil ||
		interactions[master.f.runID] != 1 || len(interactions) != len(children)+1 || len(active.Children) != len(children) {
		t.Fatal("checkpoint drive did not resume the active mainline", active.Run.RunID, active.Run.Status, interactions, err)
	}
	for _, child := range children {
		checkpoint := active.Children[child.f.runID]
		if checkpoint.RunID != child.f.runID || checkpoint.MasterRunID != master.f.runID || checkpoint.Status != "SLICE_READY" ||
			checkpoint.Termination != nil || interactions[child.f.runID] != 1 {
			t.Fatal("a live checkpoint lost its host interaction", checkpoint.RunID, checkpoint.Status, interactions)
		}
	}
	state := driverState(t, master)
	if state.Validation.Candidate == nil || len(state.Validation.Waves) != 1 {
		t.Fatal("mainline did not freeze one final candidate")
	}
	wave := state.Validation.Waves[0]
	if len(wave.Targets) != 8 || len(master.run.ValidationInputs) != 7 {
		t.Fatalf("merge QA/gate plus five selected child gates must issue together, next to the complete checks: %d/%d", len(wave.Targets), len(master.run.ValidationInputs))
	}
	for action, input := range master.run.ValidationInputs {
		if input.Binding.Candidate != wave.Candidate.Identity {
			t.Fatal("mixed candidate validation")
		}
		if input.Handler == "engine.gate.v3" && (input.Gate == nil || input.Gate.BaseSnapshot != state.BaseSnapshot || input.Gate.Candidate != wave.Candidate) {
			t.Fatal("gate lost original FULL range")
		}
		target := wave.Targets[input.Binding.Task.String()]
		if target == nil {
			t.Fatal("mainline action has no validation target", action)
		}
		if target.SliceID == "" {
			continue
		}
		operation, err := fixtureExecution(t, master.f, action)
		if err != nil {
			t.Fatal(err)
		}
		material, err := readWorkerMaterial(operation.Material)
		if err != nil {
			t.Fatal(err)
		}
		owner := state.SliceChildren[target.SliceID]
		index := slices.IndexFunc(children, func(child *validationDriver) bool { return child.f.runID == owner })
		if index < 0 {
			t.Fatal("slice gate has no fixture child", target.SliceID)
		}
		child := children[index]
		checkpoint := readSliceReceipt(t, child)
		sources, checks, err := driverState(t, child).SliceWorkerSources(checkpoint, true, child.f.definition)
		if err != nil || len(sources) == 0 || len(checks) != 2 {
			t.Fatalf("slice %s lacks its original development evidence: %v, %v", target.SliceID, checks, err)
		}
		if !material.ReadOnly || !jsonValuesEqual(material.Input.SourceRefs, sources) || !jsonValuesEqual(material.Input.CheckResults, checks) {
			t.Fatalf("slice %s gate lacks its exact original development evidence (%d execution references, %d checks)", target.SliceID, len(material.Input.SourceRefs), len(material.Input.CheckResults))
		}
	}
	var receipts []workflow.CandidateParameters
	for _, receipt := range state.HostActionReceipts {
		if receipt.AdapterOperation != "op.candidate" {
			continue
		}
		for _, effect := range state.ReconciledEffects {
			if effect.Intent == nil {
				continue
			}
			intent := *effect.Intent
			if intent.ActionID == receipt.ActionID {
				raw, _ := json.Marshal(intent.Adapter.Params)
				var p workflow.CandidateParameters
				_ = json.Unmarshal(raw, &p)
				if p.Stage == "MERGE_FINISH" {
					receipts = append(receipts, p)
				}
			}
		}
	}
	if len(receipts) != 3 {
		t.Fatalf("fixed sequence has %d completion receipts", len(receipts))
	}
	for _, child := range children {
		receipt := readSliceReceipt(t, child)
		if err := master.f.vcs.IsAncestorOrEqual(state.ChildCreation.Source, receipt.Receipt.Snapshot); err != nil {
			t.Fatal("child checkpoint lost its creation source ancestry", err)
		}
		if err := master.f.vcs.IsAncestorOrEqual(receipt.Receipt.Snapshot, wave.Candidate.Identity); err != nil {
			t.Fatal("candidate lacks child history", err)
		}
	}
	mode, err := master.f.vcs.Entry(wave.Candidate.Identity, "tool")
	if err != nil || !strings.HasPrefix(mode, "100755 ") {
		t.Fatal("integration lost executable mode", err)
	}
	owner := children[0].f
	request, err := owner.PrepareControl(ControlInput{Request: workflow.ControlAbort})
	if err != nil {
		t.Fatal(err)
	}
	request.Event.Request.Adoption = nil
	_, pending, err := submitControlWithHost(t, owner, request)
	if err != nil {
		t.Fatal(err)
	}
	const note = "  保留分片结果。\n原生回复🙂  "
	input := &workflow.ControlUserInput{Session: "original-conversation", Choice: "decline", Text: note, Action: "accept"}
	candidate, err := owner.PrepareControl(ControlInput{Ask: askPosition(t, pending, workflow.ControlAbort), Choice: "decline", Reason: note, UserInput: input})
	if err != nil {
		t.Fatal(err)
	}
	accepted, _, err := submitControlWithHost(t, owner, candidate)
	if err != nil {
		t.Fatal(err)
	}
	requestID := string(candidate.Event.Decide.Request)

	cleanupIntent := filepath.Join(owner.stateDir, "cleanup.intent.json")
	if err := os.Mkdir(cleanupIntent, 0700); err != nil {
		t.Fatal(err)
	}
	for id, input := range master.run.ValidationInputs {
		master.recordBusinessResult(id, mainlineResult(input))
	}
	if _, err := master.f.Drive(); err == nil || !strings.Contains(err.Error(), cleanupIntent) {
		t.Fatal("fixture did not interrupt after publishing the child summary", err)
	}
	retained, err := os.ReadFile(terminalSummaryPath(owner.stateDir))
	if err != nil {
		t.Fatal("the child summary was not recorded before removing its active state", err)
	}
	if _, err := owner.engine.Load(); err != nil {
		t.Fatal("the interrupted cleanup removed the original child writer", err)
	}
	if err := os.Remove(cleanupIntent); err != nil {
		t.Fatal(err)
	}
	master.reopen()
	master.drive()
	if master.run.Status != "COMPLETE" {
		t.Fatalf("mainline did not close after child checkpoint cleanup: %s", master.run.Status)
	}
	for _, child := range children {
		if _, err := os.Stat(filepath.Join(child.f.stateDir, "slice-receipt.json")); !os.IsNotExist(err) {
			t.Fatal("child checkpoint sidecar remains", err)
		}
		if _, err := child.f.engine.Load(); !isMissingEngineState(err) {
			t.Fatal("child checkpoint active state remains", err)
		}
		child.reopen()
		run, err := child.f.Show()
		if err != nil || run.Status != "SLICE_READY" || run.MasterRunID != master.f.runID {
			t.Fatal("retired child lost its original checkpoint and parent", run.Status, run.MasterRunID, err)
		}
		child.f.dependencies.NativeConfigRoot = func(string, settings.Values) (string, error) {
			t.Fatal("retired child requested shell permission")
			return "", nil
		}
		session := Session{Caller: host.Call{Provider: host.Codex, Session: codexShellThread, Shell: true},
			Interact: func(context.Context, *Application, Run, func()) (bool, error) {
				return false, errors.New("retired child attempted a host interaction")
			}}
		result, err := child.f.AdmitAndAdvance(t.Context(), session)
		if err != nil || result.Run.Status != "COMPLETE" || result.Run.RunID != run.MasterRunID ||
			result.Run.SliceChildren[run.SliceID] != child.f.runID || len(result.InteractionErrors) != 0 {
			t.Fatal("retired child drive did not stay read-only", result.Run.Status, result.InteractionErrors, err)
		}
		if after, err := child.f.Show(); err != nil || after.Status != run.Status || after.MasterRunID != run.MasterRunID || after.Revision != run.Revision {
			t.Fatal("retired child drive changed the original checkpoint", after.Status, after.MasterRunID, err)
		}
	}
	resolved, err := owner.ResolvedControls([]string{requestID})
	decision := resolved[requestID].Decision
	if err != nil || decision.EventID != accepted.EventID || !reflect.DeepEqual(decision.UserInput, input) {
		t.Fatal("retired checkpoint lost its original native decision", decision, err)
	}
	if after, err := os.ReadFile(terminalSummaryPath(owner.stateDir)); err != nil || string(after) != string(retained) {
		t.Fatal("resumed retirement rewrote the published checkpoint summary", err)
	}
	assertNoMainlineResources(t, master)
	requireEnabledNodesCompleted(t, master.run.NodeStates)
	finished := []*Application{master.f}
	for _, child := range children {
		run, err := child.f.Show()
		if err != nil {
			t.Fatal(err)
		}
		requireEnabledNodesCompleted(t, run.NodeStates)
		finished = append(finished, child.f)
	}
	requireFinishedRunsStandAlone(t, master.f.root, finished...)
}

func TestMainlineConflictWorkerHasExactContentAuthority(t *testing.T) {
	requireEndToEnd(t)
	t.Parallel()
	master, _ := mainlineChildren(t, "text")
	id, input := master.action("engine.merge.resolve.v3")
	if input.Conflict == nil || len(input.Conflict.Evidence.Conflicts) != 1 || input.Conflict.Evidence.Conflicts[0].Path != "app.go" {
		t.Fatal("conflict did not carry exact native stages")
	}
	if err := os.WriteFile(filepath.Join(input.Workspace.Path, "app.go"), []byte("package main\n// integrated command behavior\nfunc main() {}\n"), 0644); err != nil {
		t.Fatal(err)
	}
	master.recordBusinessResult(id, workflow.ValidationResult{Binding: input.Binding, Status: "PASS", Resolution: &workflow.ConflictResolution{Paths: []string{"app.go"}, Summary: "choose the unified command behavior"}})
	r := &mergeInterruption{Runner: vcs.ExecRunner{}, point: "resolution"}
	testkit.WithVCSRunner(master.f.root, r)
	master.f.vcs = vcs.New(master.f.root, r)
	func() {
		defer func() {
			if recover() == nil {
				t.Fatal("resolution staging response loss was not reached")
			}
		}()
		_, _ = master.f.Drive()
	}()
	master.reopen()
	testkit.WithVCSRunner(master.f.root, r)
	master.f.vcs = vcs.New(master.f.root, r)
	master.drive()
	if driverState(t, master).Validation.Candidate == nil {
		t.Fatal("resolved prefix did not freeze")
	}
	passMainlineTargets(t, master)
	master.drive()
	if master.run.Status != "COMPLETE" {
		t.Fatal("conflict trajectory failed terminal cleanup", master.run.Status)
	}
}

func TestConflictContextRejectsNonConflictEdits(t *testing.T) {
	t.Parallel()
	original := []byte("keep before\n<<<<<<< HEAD\nours\n||||||| base\nbase\n=======\ntheirs\n>>>>>>> incoming\nkeep after\n")
	for name, body := range map[string]string{"valid": "keep before\nchosen\nkeep after\n", "outside": "edited before\nchosen\nkeep after\n", "markers": string(original)} {
		t.Run(name, func(t *testing.T) {
			err := preserveConflictContext(original, []byte(body))
			if (err == nil) != (name == "valid") {
				t.Fatal(fmt.Sprintf("wrong content boundary: %v", err))
			}
		})
	}
}

func mainlineResult(input workflow.ValidationInput) workflow.ValidationResult {
	result := workflow.ValidationResult{Binding: input.Binding, Status: "PASS"}
	if input.Handler == "engine.qa.execution.v4" {
		report := executionFor(input)
		result.Execution = &report
		result.Tool, result.Environment = workflow.ExecutionIdentities(input.ExecutionFacts)
	}
	return result
}

func TestMainlineCapacityRefillAndRepairUseOneFinalCandidate(t *testing.T) {
	requireEndToEnd(t)
	t.Parallel()
	master, children := mainlineReady(t, "", false)
	engineConfiguration := workflow.Config{}
	engineConfiguration.NativeRoot = master.f.root
	engineConfiguration.Definition = master.f.definition
	engineConfiguration.Registry = definition.WorkflowRegistry()
	engineConfiguration.Capacity = 3
	engine, err := runstate.New(master.f.store, engineConfiguration, testDependencies().runSources(master.f.root, master.f.admission, master.f.runtimeFiles))
	if err != nil {
		t.Fatal(err)
	}
	master.f.engine = engine
	master.drive()
	original := master.run.Validation.Waves[0].Candidate
	if len(master.run.ValidationInputs) != 3 {
		t.Fatal("capacity did not issue min(N,C)", len(master.run.ValidationInputs))
	}
	completed := 0
	var failedCase string
	for master.run.Validation.Waves[0].Status == "COLLECTING" {
		var id string
		var input workflow.ValidationInput
		for action, in := range master.run.ValidationInputs {
			id, input = action, in
			break
		}
		result := mainlineResult(input)
		if input.Handler == "engine.gate.v3" && master.run.Validation.Waves[0].Targets[input.Binding.Task.String()].SliceID == "" {
			result.Status = "FAIL"
			result.Findings = []review.Finding{{Severity: "P2", Message: "Combined command output differs from the confirmed oracle"}}
		}
		if input.Handler == "engine.qa.execution.v4" {
			result.Status = "FAIL"
			result.Execution.Records[0].Result = qa.ExecutedFail
			failedCase = result.Execution.Records[0].CaseID
		}
		master.business(id, result)
		completed++
		master.drive()
		if completed < 7 {
			if master.run.Validation.Waves[0].Status != "COLLECTING" || master.run.Validation.Waves[0].Repair != nil {
				t.Fatal("partial failure bypassed collecting")
			}
			want := min(3, 7-completed)
			if len(master.run.ValidationInputs) != want {
				t.Fatalf("refill issued %d, expected %d", len(master.run.ValidationInputs), want)
			}
		}
	}
	if completed != 7 {
		t.Fatal("slice identity collapsed gate obligations", completed)
	}
	wave := master.run.Validation.Waves[0]
	var gateFinding string
	for id, finding := range master.run.Validation.Findings {
		if finding.Raw != nil {
			gateFinding = id
		}
	}
	resolution := workflow.FindingResolution{FindingID: gateFinding, Decision: "NEW", RootCause: "combined output formatting", Severity: "P2", Reason: "observed the exact output mismatch"}
	resolutions := []workflow.FindingResolution{resolution}
	for id, finding := range master.run.Validation.Findings {
		if finding.ExecutionFailure == nil {
			continue
		}
		item := resolution
		item.FindingID, item.Decision, item.ProblemID = id, "SAME_AS", workflow.FindingProblemID(*master.run.Validation.Findings[gateFinding])
		item.RootCause, item.Severity = "", ""
		resolutions = append(resolutions, item)
	}
	master.adjudicate(wave.ID, resolutions...)
	master.drive()
	repair, input := master.action("engine.repair.v7")
	if input.Repair == nil || len(input.Repair.Problems) != 1 || len(input.Repair.ExecutionFailures) != 1 {
		t.Fatal("simultaneous merge failures did not join one repair")
	}
	if input.Binding.Candidate != original.Identity {
		t.Fatal("repair lost its actual source candidate")
	}
	path := "integration_test.go"
	if err := os.WriteFile(filepath.Join(input.Workspace.Path, path), []byte("package main\nimport \"testing\"\nfunc TestCombinedCommand(t *testing.T) {}\n"), 0644); err != nil {
		t.Fatal(err)
	}
	master.business(repair, workflow.ValidationResult{Binding: input.Binding, Status: "PASS", Development: &workflow.DevelopmentEvidence{Paths: []string{path}, Summary: "verified integrated command output", AffectedCases: []string{failedCase}, CaseRuns: []workflow.RepairCaseEvidence{{Mode: qa.ReviewMerge, CaseID: failedCase, Result: qa.ExecutedPass, Procedure: "invoke the combined command", Observation: "specified output returned", Comparison: "exact match to approved oracle"}}}})
	master.drive()
	state := driverState(t, master)
	current := state.Validation.Waves[len(state.Validation.Waves)-1]
	if current.Candidate == original || current.Scope != qa.ScopeAffected || state.Validation.Sets[qa.ReviewMerge].Status != "FROZEN" {
		t.Fatal("repair did not preserve the AFFECTED wave and frozen cases")
	}
	master.submit(workflow.Event{Kind: workflow.KindOperatorObservation, Observation: &workflow.OperatorObservationPayload{Subject: current.ID, Validation: &workflow.ValidationObservation{Kind: "EXECUTION_SCOPE", Mode: qa.ReviewMerge, AffectedCases: []string{failedCase}, Reason: "only the failed case changes; preserve the original PASS evidence"}}})
	master.reopen()
	master.drive()
	if len(master.run.ValidationInputs) != 2 {
		t.Fatal("unchanged FULL child views were reexecuted", len(master.run.ValidationInputs))
	}
	for _, target := range current.Targets {
		if target.SliceID != "" && (target.Status != "PASS" || target.Reuse == nil || target.Reuse.SourceCandidate != original.Identity) {
			t.Fatal("prior mainline PASS lacked exact native reuse proof")
		}
	}
	// Independent results race through the public store admission and replay
	// their original event identities without changing the native candidate.
	var events []workflow.Event
	var terminations []workflow.Event
	for id, in := range master.run.ValidationInputs {
		if in.Handler == "engine.qa.execution.v4" && (len(in.RequiredCases) != 1 || in.RequiredCases[0] != failedCase || len(in.Inherited) != 1) {
			t.Fatal("AFFECTED execution lost the exact failed case or original PASS complement", in.RequiredCases, in.Inherited)
		}
		if in.Handler == "engine.gate.v3" && (in.Gate == nil || in.Gate.BaseSnapshot != state.BaseSnapshot || in.Gate.Candidate != current.Candidate) {
			t.Fatal("QA scope narrowed the ordinary gate")
		}
		master.receipt(id)
		result := mainlineResult(in)
		if in.Gate != nil {
			issued, ok := driverState(t, master).WorkerInput(id, master.f.definition)
			if !ok {
				t.Fatal("parallel gate lacks its original signed input")
			}
			result.RequirementResults = fixtureGatePointDecisions(issued.RequirementPoints, in.Gate.Candidate.Identity, result.Findings)
		}
		operation, err := fixtureExecution(t, master.f, id)
		if err != nil {
			t.Fatal(err)
		}
		events = append(events, workflow.Event{ID: master.eventID(), Kind: workflow.KindWorkerResult, Result: &workflow.WorkerResultPayload{Execution: operation.Ref, ActionID: id, Provider: master.host(), Outcome: workflow.OutcomePass, PayloadDigest: id, Validation: &result}})
		terminations = append(terminations, fixtureExecutionFact(t, master.f, operation, workflow.ExecutionEnded, workflow.ExecutionCompleted, string(master.eventID())))
	}
	results := make(chan struct {
		acceptance workflow.Acceptance
		err        error
	}, len(events))
	for index, event := range events {
		go func(event, ended workflow.Event) {
			advanced, err := master.f.AdmitAndAdvance(context.Background(), Session{ObserveOnly: true}, event, ended)
			var acceptance workflow.Acceptance
			if advanced.Acceptance != nil {
				acceptance = *advanced.Acceptance
			}
			results <- struct {
				acceptance workflow.Acceptance
				err        error
			}{acceptance: acceptance, err: err}
		}(event, terminations[index])
	}
	for range events {
		result := <-results
		if result.err != nil || result.acceptance.Status != "ACCEPTED" {
			t.Fatalf("parallel original result admission: %+v, err=%v", result.acceptance, result.err)
		}
	}
	for index, event := range events {
		master.submit(event)
		master.submit(terminations[index])
	}
	master.run, err = master.f.Show()
	if err != nil {
		t.Fatal(err)
	}
	joined := false
	for _, wave := range master.run.Validation.Waves {
		joined = joined || wave.ID == current.ID && wave.Status == "COMPLETE"
	}
	if !joined {
		t.Fatal("parallel AFFECTED results did not join")
	}
	for _, child := range children {
		original := state.SliceReceipts[child.f.runID]
		retained := driverState(t, master).SliceReceipts[child.f.runID]
		if original.Receipt.ChildRunID != child.f.runID || !reflect.DeepEqual(retained, original) || retained.Receipt.Snapshot == current.Candidate.Identity {
			t.Fatal("mainline repair changed child checkpoint")
		}
	}
	master.drive()
	concluded := master.run.Validation.Waves[len(master.run.Validation.Waves)-1]
	if concluded.Scope != qa.ScopeAffected || concluded.Candidate != current.Candidate || concluded.Status != "COMPLETE" {
		t.Fatal("parallel required validation did not complete on the repaired candidate")
	}
	if master.run.Status != "COMPLETE" {
		t.Fatal("repaired mainline did not complete", master.run.Status)
	}
	assertNoMainlineResources(t, master)
}

func TestMainlineReusesOnlyEqualOriginalFullGateInputs(t *testing.T) {
	requireEndToEnd(t)
	t.Parallel()
	master, children := mainlineReady(t, "", true)
	master.drive()
	state := driverState(t, master)
	if state.BaseSnapshot == state.ChildCreation.Source {
		t.Fatal("fixture omitted the formal base ancestor")
	}
	if len(master.run.ValidationInputs) != 2 {
		t.Fatal("identical complete FULL inputs did not reuse", len(master.run.ValidationInputs))
	}
	for _, target := range state.Validation.Waves[0].Targets {
		if target.SliceID != "" && (target.Reuse == nil || target.Reuse.ChildReceiptDigest != state.SliceReceipts[state.SliceChildren[target.SliceID]].Digest) {
			t.Fatal("reuse lacks frozen child identity")
		}
	}
	for _, child := range children {
		receipt := readSliceReceipt(t, child)
		if receipt.Receipt.Validation.Candidate.Identity == state.ChildCreation.Source {
			t.Fatal("fixture omitted child content")
		}
	}
	for _, scope := range []qa.ScopeMode{qa.ScopeFull, qa.ScopeAffected} {
		// QA execution scope does not narrow an ordinary gate's issued native range.
		for id, receipt := range state.SliceReceipts {
			receipt.Receipt.Validation.Scope = scope
			state.SliceReceipts[id] = receipt
		}
		ownership, err := master.f.ownershipAt(state, state.Validation.Candidate.Identity)
		if err != nil {
			t.Fatal(err)
		}
		views, err := master.f.childValidationViews(state, state.Validation.Candidate.Identity, ownership)
		if err != nil {
			t.Fatal(err)
		}
		for _, view := range views {
			for _, gate := range view.Gates {
				if !gate.Equal || gate.SourceDigest == "" || gate.SourceDigest != gate.CandidateDigest || gate.SourceAction == "" {
					t.Fatalf("%s wave lost its equal original full gate range: %+v", scope, gate)
				}
			}
		}
	}
	passMainlineTargets(t, master)
}

func assertNoMainlineResources(t *testing.T, master *validationDriver) {
	t.Helper()
	trees, err := master.f.vcs.Worktrees()
	if err != nil || len(trees) != 1 {
		t.Fatal("registered temporary worktrees remain", trees, err)
	}
	refs, err := (vcs.ExecRunner{}).Run(master.f.root, "git", "for-each-ref", "--format=%(refname)", "refs/formal-gates/")
	if err != nil || refs != "" {
		t.Fatal("registered temporary refs remain", refs, err)
	}
}

func TestMainlineNativeChoicesPreserveNonConflictContent(t *testing.T) {
	requireEndToEnd(t)
	t.Parallel()
	for _, kind := range []string{"binary", "delete"} {
		t.Run(kind, func(t *testing.T) {
			t.Parallel()
			master, _ := mainlineChildren(t, kind)
			id, input := master.action("engine.merge.resolve.v3")
			if input.Conflict == nil || len(input.Conflict.Evidence.Conflicts) != 1 {
				t.Fatal("native conflict inventory is incomplete")
			}
			conflict := input.Conflict.Evidence.Conflicts[0]
			if conflict.Text || len(conflict.Entries) < 2 {
				t.Fatal("nontext conflict was converted to a text guess")
			}
			if kind == "delete" {
				if err := os.Remove(filepath.Join(input.Workspace.Path, conflict.Path)); err != nil {
					t.Fatal(err)
				}
			} else if err := os.WriteFile(filepath.Join(input.Workspace.Path, conflict.Path), []byte{0, 2}, 0644); err != nil {
				t.Fatal(err)
			}
			outside := filepath.Join(input.Workspace.Path, "parser.go")
			if err := os.WriteFile(outside, []byte("package main\n// unauthorized content\n"), 0644); err != nil {
				t.Fatal(err)
			}
			native := master.f.vcs.At(input.Workspace.Path)
			if err := validateConflictEdits(native, input.Workspace.Path, input.Conflict.Evidence); err == nil {
				t.Fatal("worker edit outside conflict authority was admitted")
			}
			original := []byte("package main\n")
			if kind == "delete" {
				original = []byte("package main // parser implementation\n\nfunc parseCommand(value string) string { return value }\nfunc main() {}\n")
			}
			if err := os.WriteFile(outside, original, 0644); err != nil {
				t.Fatal(err)
			}
			master.business(id, workflow.ValidationResult{Binding: input.Binding, Status: "PASS", Resolution: &workflow.ConflictResolution{Paths: []string{conflict.Path}, Summary: "choose the documented native content outcome"}})
			master.reopen()
			master.drive()
			candidate := master.run.Validation.Candidate.Identity
			if kind == "delete" {
				entry, err := master.f.vcs.Entry(candidate, conflict.Path)
				if err != nil || entry != "" {
					t.Fatal("delete choice was not preserved", entry, err)
				}
			} else {
				body, err := (vcs.ExecRunner{}).Run(master.f.root, "git", "show", candidate+":"+conflict.Path)
				if err != nil || body != string([]byte{0, 2}) {
					t.Fatal("binary choice changed bytes", err)
				}
			}
			passMainlineTargets(t, master)
			master.drive()
			if master.run.Status != "COMPLETE" {
				t.Fatal("native choice delivery did not complete", master.run.Status)
			}
			assertNoMainlineResources(t, master)
		})
	}
}

func TestMainlineAbortReconcilesPrefixAndStopsConflictWorker(t *testing.T) {
	requireEndToEnd(t)
	t.Parallel()
	for _, point := range []string{"prefix", "later-commit", "worker"} {
		t.Run(point, func(t *testing.T) {
			t.Parallel()
			kind := ""
			if point == "worker" {
				kind = "text"
			}
			master, _ := mainlineReady(t, kind, false)
			var workerWorkspace string
			if point != "worker" {
				nativePoint := "merge"
				if point == "later-commit" {
					nativePoint = point
				}
				r := &mergeInterruption{Runner: vcs.ExecRunner{}, point: nativePoint}
				testkit.WithVCSRunner(master.f.root, r)
				master.f.vcs = vcs.New(master.f.root, r)
				func() {
					defer func() {
						if recover() == nil {
							t.Fatal("merge response loss not reached")
						}
					}()
					_, _ = master.f.Drive()
				}()
				request := holdRequirement(t, master)
				master.drive()
				expectedMerges := 1
				if point == "later-commit" {
					expectedMerges = 2
				}
				if r.merges != expectedMerges || master.run.Validation.Candidate != nil || driverState(t, master).DevelopmentSnapshot() != "" {
					t.Fatal("requirement barrier admitted another native prefix")
				}
				ask := master.run.PendingRequirementAsk
				if ask == nil || ask.RequestID != string(request.ID) {
					t.Fatal("original requirement barrier disappeared before abort")
				}
				release := workflow.Event{ID: master.eventID(), Kind: workflow.KindDecide, Decide: &workflow.DecidePayload{Request: workflow.RequestID(request.ID), Token: ask.Token, Choice: "abort"}}
				var err error
				if _, master.run, err = submitDirectUser(t, master.f, release); err != nil {
					t.Fatal(err)
				}
			} else {
				master.drive()
				id, in := master.action("engine.merge.resolve.v3")
				master.receipt(id)
				workerWorkspace = in.Workspace.Path
				if err := os.WriteFile(filepath.Join(in.Workspace.Path, "app.go"), []byte("package main\n// resolution in flight\nfunc main() {}\n"), 0644); err != nil {
					t.Fatal(err)
				}
			}
			master.run = decideAbort(t, master.f)
			master.drive()
			if point == "worker" {
				if master.run.Status != "ABORTING" {
					t.Fatal("active worker bypassed termination")
				}
				if _, err := os.Stat(workerWorkspace); err != nil {
					t.Fatal(err)
				}
				master.completeWorkerTerminations()
				master.drive()
			}
			if master.run.Status != "ABORTED" || master.run.Termination.Validation.Candidate != nil || len(master.run.Termination.PendingHostActions) != 0 {
				t.Fatal("abort left a candidate or unresolved native debt", master.run.Status)
			}
			assertNoMainlineResources(t, master)
		})
	}
}

func TestMainlineReopensDeliveryAndPartialCleanup(t *testing.T) {
	requireEndToEnd(t)
	t.Parallel()
	for _, point := range []string{"promotion", "cleanup"} {
		t.Run(point, func(t *testing.T) {
			t.Parallel()
			master, children := mainlineChildren(t, "")
			r := &mergeInterruption{Runner: vcs.ExecRunner{}, point: point, root: master.f.root}
			testkit.WithVCSRunner(master.f.root, r)
			master.f.vcs = vcs.New(master.f.root, r)
			if point == "cleanup" {
				r.cleanupError = errors.New("native response lost")
				for id, input := range master.run.ValidationInputs {
					master.recordBusinessResult(id, mainlineResult(input))
				}
				var driveErr error
				master.run, driveErr = master.f.Drive()
				if !errors.Is(driveErr, r.cleanupError) || !r.interrupted {
					t.Fatalf("delivery did not lose the successful child cleanup response: %v", driveErr)
				}
			} else {
				func() {
					defer func() {
						lost := recover()
						if lost == nil {
							t.Fatal("delivery interruption not reached")
						}
						if lost != "native response lost" || !r.interrupted {
							t.Fatalf("delivery did not lose the successful %s response: %v", point, lost)
						}
					}()
					// The final result's common advancement performs promotion and cleanup.
					passMainlineTargets(t, master)
					_, _ = master.f.Drive()
				}()
			}
			operation := "op.candidate"
			owner := master
			masterState := driverState(t, master)
			var cleanup workflow.CleanupParameters
			if point == "cleanup" {
				operation = "op.cleanup"
				owner = nil
				for _, child := range children {
					state := driverState(t, child)
					if state.NativeRoot != r.cleanupDirectory {
						continue
					}
					for _, intent := range state.PendingHostActions {
						if intent.Adapter == nil || intent.Adapter.Operation != "op.cleanup" {
							continue
						}
						if err := decodeNativeParams(intent, &cleanup); err != nil {
							t.Fatal(err)
						}
						if slices.ContainsFunc(cleanup.Resources, func(resource workflow.NativeResource) bool {
							return resource.Owner == state.RunID && state.NativeResources[resource.ID] == resource && slices.Contains(r.cleanupArguments, resource.Path)
						}) {
							owner = child
						}
					}
				}
				if owner == nil {
					t.Fatal("first successful cleanup has no original child intent and registered resource")
				}
			}
			original := nativeIncompleteState(t, owner, operation)
			state := driverState(t, owner)
			prefix, complete, err := owner.f.nativeEvidence(state, original, false)
			if err != nil || !masterState.FinalValidationComplete(master.f.definition) {
				t.Fatal("delivery interruption lost its validated source", err)
			}
			if point == "promotion" && (!complete || prefix.Candidate == nil || prefix.Candidate.Promotion == nil) {
				t.Fatal("successful native promotion has no original observable proof")
			}
			if point == "cleanup" && (complete || !prefix.observedEffect) {
				t.Fatal("native cleanup did not leave a partial deletion prefix")
			}
			var admitted *workflow.State
			if point == "cleanup" {
				if cleanup.Checkpoint == nil || state.SliceChild == nil || state.SliceReceipt == nil || masterState.CandidatePromotion == nil || cleanup.Checkpoint.MasterRunID != masterState.RunID || state.SliceChild.MasterRunID != masterState.RunID || cleanup.Checkpoint.ReceiptDigest != state.SliceReceipt.Digest || cleanup.Checkpoint.ReceiptDigest != masterState.SliceReceipts[state.RunID].Digest || !reflect.DeepEqual(&cleanup.Checkpoint.Promotion, masterState.CandidatePromotion) {
					t.Fatal("child cleanup lost its original delivered master and checkpoint authority")
				}
				for _, resource := range cleanup.Resources {
					if resource.Owner != state.RunID || state.NativeResources[resource.ID] != resource {
						t.Fatal("child cleanup intent differs from its original owner registry")
					}
				}
				// Master completion retires child states. The next native command
				// reads the child's actual admission before checkpoint retirement.
				r.observeCleanup = func() {
					if admitted != nil {
						return
					}
					actual := driverState(t, owner)
					if _, accepted := actual.HostActionReceipts[original.ActionID]; accepted {
						admitted = actual
					}
				}
			}
			t.Logf("successful native %s response lost: action=%s correlation=%s payload=%s complete=%t observedEffect=%t", point, original.ActionID, original.Correlation, original.PayloadDigest, complete, prefix.observedEffect)
			master.reopen()
			testkit.WithVCSRunner(master.f.root, r)
			master.f.vcs = vcs.New(master.f.root, r)
			master.drive()
			if master.run.Status != "COMPLETE" {
				t.Fatal("delivery prefix did not complete", master.run.Status)
			}
			terminal := master.run.Termination
			if terminal == nil {
				t.Fatal("delivery lost its terminal admission state")
			}
			admission := terminal
			if point == "cleanup" {
				if admitted == nil || admitted.RunID != state.RunID {
					t.Fatal("delivery lost the actual child cleanup admission state")
				}
				admission = admitted
			}
			receipt := admission.HostActionReceipts[original.ActionID]
			effect := admission.ReconciledEffects[original.ActionID]
			if !reflect.DeepEqual(effect.Intent, &original) || effect.Status != "FULFILLED" || effect.ObservationDigest != receipt.Digest {
				t.Fatal("delivery recovery changed its original intent or settlement")
			}
			if receipt.Status != workflow.HostActionStatusExecuted || receipt.ActionID != original.ActionID || receipt.AdapterOperation != original.Adapter.Operation || receipt.Correlation != original.Correlation || receipt.PayloadDigest != original.PayloadDigest {
				t.Fatal("delivery recovery changed its original intent or receipt admission")
			}
			if point == "promotion" && !reflect.DeepEqual(terminal.CandidatePromotion, prefix.Candidate.Promotion) {
				t.Fatal("delivery recovery changed the observed native promotion proof")
			}
			if point == "cleanup" {
				var evidence workflow.WorkspaceCleanupReceipt
				if receipt.AdapterEvidence == nil {
					t.Fatal("child cleanup admission has no typed receipt content")
				}
				raw, err := json.Marshal(receipt.AdapterEvidence.Values)
				if err != nil {
					t.Fatal(err)
				}
				if err := json.Unmarshal(raw, &evidence); err != nil {
					t.Fatal(err)
				}
				expected := slices.Clone(cleanup.Resources)
				for i := range expected {
					expected[i].Status = "CLEANED"
				}
				if evidence.ParametersDigest != original.PayloadDigest || !reflect.DeepEqual(evidence.Resources, expected) || !admitted.ResourcesCleaned() {
					t.Fatal("child cleanup receipt does not account for its original resource contents")
				}
				if directory := os.Getenv("NATIVE_VCS_EVIDENCE"); directory != "" {
					for name, value := range map[string]any{
						"cleanup-context":        map[string]any{"parent": masterState, "parameters": cleanup, "commandDirectory": r.cleanupDirectory, "command": append([]string{"git"}, r.cleanupArguments...), "complete": complete, "observedEffect": prefix.observedEffect},
						"cleanup-admitted-state": admitted,
					} {
						body, err := json.MarshalIndent(value, "", "  ")
						if err != nil {
							t.Fatal(err)
						}
						path := filepath.Join(directory, strings.ReplaceAll(t.Name(), "/", "-")+"-"+name+".json")
						if err := os.WriteFile(path, body, 0644); err != nil {
							t.Fatal(err)
						}
					}
				}
			}
			assertNoMainlineResources(t, master)
			before, err := os.ReadFile(filepath.Join(master.f.stateDir, "terminal-summary.json"))
			if err != nil {
				t.Fatal(err)
			}
			if directory := os.Getenv("NATIVE_VCS_EVIDENCE"); directory != "" {
				path := filepath.Join(directory, strings.ReplaceAll(t.Name(), "/", "-")+"-terminal-summary.json")
				if err := os.WriteFile(path, before, 0644); err != nil {
					t.Fatal(err)
				}
			}
			master.reopen()
			master.drive()
			after, err := os.ReadFile(filepath.Join(master.f.stateDir, "terminal-summary.json"))
			if err != nil || string(after) != string(before) {
				t.Fatal("terminal replay changed evidence", err)
			}
		})
	}
}

func TestMainlineTextSeparatorsResolveAndReopen(t *testing.T) {
	requireEndToEnd(t)
	t.Parallel()
	master, _ := mainlineChildren(t, "markdown")
	id, input := master.action("engine.merge.resolve.v3")
	if input.Conflict == nil || len(input.Conflict.Evidence.Conflicts) != 1 || input.Conflict.Evidence.Conflicts[0].Path != "README.md" {
		t.Fatal("native Markdown conflict is absent")
	}
	resolved := []byte("Heading\n=======\n\nintegrated choice\n")
	if err := os.WriteFile(filepath.Join(input.Workspace.Path, "README.md"), resolved, 0644); err != nil {
		t.Fatal(err)
	}
	master.business(id, workflow.ValidationResult{Binding: input.Binding, Status: "PASS", Resolution: &workflow.ConflictResolution{Paths: []string{"README.md"}, Summary: "preserve the heading and resolve the native conflict"}})
	master.reopen()
	master.drive()
	candidate := master.run.Validation.Candidate
	if candidate == nil {
		t.Fatal("normal resolved text did not freeze")
	}
	body, err := (vcs.ExecRunner{}).Run(master.f.root, "git", "show", candidate.Identity+":README.md")
	if err != nil || body != strings.TrimSpace(string(resolved)) {
		t.Fatal("resolution changed ordinary text", body, err)
	}
	master.reopen()
	master.drive()
	if *master.run.Validation.Candidate != *candidate {
		t.Fatal("reopen changed the original resolved candidate")
	}
}

func TestConflictContextPreservesSeparatorsBetweenNativeHunks(t *testing.T) {
	t.Parallel()
	hunk := "<<<<<<< HEAD\nours\n||||||| base\nbase\n=======\ntheirs\n>>>>>>> incoming\n"
	original := []byte("Heading\n=======\n" + hunk + "Middle\n=======\n" + hunk + "Tail\n=======\n")
	resolved := "Heading\n=======\nchosen\nMiddle\n=======\nchosen again\nTail\n=======\n"
	if err := preserveConflictContext(original, []byte(resolved)); err != nil {
		t.Fatal("ordinary separators outside two native hunks were rejected", err)
	}
	for _, body := range []string{strings.Replace(resolved, "Middle\n=======", "changed\n=======", 1), strings.Replace(resolved, "chosen\n", hunk, 1)} {
		if err := preserveConflictContext(original, []byte(body)); err == nil {
			t.Fatal("context edit or unresolved native hunk was accepted")
		}
	}
}

func TestMasterPreparesMissingCallsAfterNativeIntegration(t *testing.T) {
	requireEndToEnd(t)
	t.Parallel()
	plan := splitCommandPlan("parser", "command", "tooling")
	var master *developmentplan.DevelopmentBatch
	for i := range plan.Batches {
		if plan.Batches[i].Owner == "master-merge" {
			master = &plan.Batches[i]
		}
	}
	if master == nil {
		t.Fatal("fixture has no master-owned contract")
	}
	for i := range master.Checks {
		master.Checks[i].Command, master.Checks[i].Goal = "", "Verify the integrated project"
	}
	d, _ := mainlineReady(t, "", false, plan)
	d.drive()
	action, input := planBatchAction(d, master.ID)
	if input.Workspace == nil || input.Workspace.Role != "merge" {
		t.Fatal("master goal did not use the original integration workspace")
	}
	state := driverState(t, d)
	finished := 0
	for _, receipt := range state.HostActionReceipts {
		if receipt.AdapterOperation != "op.candidate" || receipt.Status != workflow.HostActionStatusExecuted {
			continue
		}
		var params workflow.CandidateParameters
		if intent := state.ReconciledEffects[receipt.ActionID].Intent; intent != nil && decodeNativeParams(*intent, &params) == nil && params.Stage == "MERGE_FINISH" {
			finished++
		}
	}
	if finished != 3 {
		t.Fatalf("master developer started before all native merges: %d", finished)
	}
	native := vcs.NewNative(input.Workspace.Path, "git", nil).At(input.Workspace.Path, input.Workspace.Handle)
	paths, err := native.ChangedPaths()
	if err != nil {
		t.Fatal(err)
	}
	if paths == nil {
		paths = []string{}
	}
	if len(paths) != 0 {
		t.Fatalf("integrated workspace has unexpected edits: %v", paths)
	}
	d.receipt(action)
	state = driverState(t, d)
	issued, ok := state.WorkerInput(action, d.f.definition)
	if !ok {
		t.Fatal("missing original developer input")
	}
	completed := make([]string, len(master.DoD))
	for i := range completed {
		completed[i] = "Integrated verification calls prepared"
	}
	points := make([]string, len(issued.RequirementPoints))
	for i, point := range issued.RequirementPoints {
		points[i] = point.ID + ": prepared build and regression calls for the integrated command contract: " + point.Text
	}
	raw, err := json.Marshal(map[string]any{"summary": "Prepared integrated project verification", "commands": []string{"go build ./...", "go test -timeout=0 -count=1 ./..."}, "completion": map[string]any{"dod": completed, "requirements": points, "handoff": "Ready for program verification"}})
	if err != nil {
		t.Fatal(err)
	}
	event, err := worker.DecodeResultWithFacts(issued, d.eventID(), raw, "prepared-integration-calls", paths, nil)
	if err != nil {
		t.Fatal(err)
	}
	if len(event.Result.Validation.Development.Paths) != 0 {
		t.Fatal("program invented developer changes from child paths")
	}
	d.submit(event)
	for {
		d.drive()
		state = driverState(t, d)
		batchGates := 0
		for _, input := range d.run.ValidationInputs {
			if input.Gate != nil && input.Binding.BatchID == master.ID {
				batchGates++
				if input.Gate.Gate != "quality" && input.Gate.Gate != "security" {
					t.Fatal("master delivery batch selected an integration or QA duty as an ordinary gate")
				}
			}
		}
		if batchGates > 0 {
			if batchGates != 2 {
				t.Fatalf("master batch requires both configured ordinary gates, got %d", batchGates)
			}
			passDevelopmentBatchGates(d)
			continue
		}
		if state.DevelopmentSnapshot() != "" {
			break
		}
	}
	checks := 0
	for _, receipt := range state.HostActionReceipts {
		if receipt.AdapterOperation != "op.check" || receipt.Status != workflow.HostActionStatusExecuted {
			continue
		}
		var value workflow.CheckEvidence
		if err := decodeReceiptEvidence(receipt, &value); err != nil {
			t.Fatal(err)
		}
		if value.SourceActionID == action && value.ExitCode == 0 {
			checks++
		}
	}
	if checks != len(master.Checks) {
		t.Fatalf("master source passed without every actual check: %d", checks)
	}
	if !slices.Contains(state.SelectedGates, "quality") || !slices.Contains(state.SelectedGates, "security") || !slices.Contains(state.SelectedGates, "merge-gate") || !slices.Contains(state.SelectedGates, "merge-qa") || slices.Contains(state.SelectedGates, "blackbox") || slices.Contains(state.SelectedGates, "whitebox") {
		t.Fatalf("master selected duties lost ordinary gates or admitted ordinary QA: %v", state.SelectedGates)
	}
	history := len(state.AppliedConfigurations)
	d.reopen()
	d.drive()
	d.drive()
	if got := len(driverState(t, d).AppliedConfigurations); got != history {
		t.Fatalf("master ordinary/integration gate projection reapplied unchanged configuration: %d -> %d", history, got)
	}
	retainNativeEvidence(t, d.f)
}

// answeredRun answers every issued task with an accepted result. A test names
// only what differs from that.
type answeredRun struct {
	*validationDriver
	plan      *developmentplan.GranularityReview
	version   string // the content that developers deliver
	clause    string // the package of the project, main unless set
	repairs   string // the file that a repair writes
	finding   string // the gate that reports a finding once
	hold      string // the handler whose work stays open
	conflicts int
}

// slicePlan gives every slice its own file. Only the first slice implements
// the requirement point, so changing it repeats that slice alone.
func slicePlan(owners ...string) *developmentplan.GranularityReview {
	plan := splitCommandPlan(owners...)
	plan.Batches = plan.Batches[:len(owners)]
	plan.Batches[0].ID = owners[0]
	for i := range plan.Batches {
		batch := &plan.Batches[i]
		batch.Artifacts, batch.RequirementPoints = []string{batch.Owner + ".go"}, []string{}
		batch.Checks[0].Command, batch.Checks[1].Command = "gofmt -l .", "gofmt -l "+batch.Owner+".go"
	}
	plan.Batches[0].RequirementPoints = []string{"AC-001"}
	return plan
}

func developedFile(version, batch string) string {
	return "package main\n\n// " + version + " " + batch + "\n"
}

const repairedFile = "package main\n\n// corrected ordering\n"

// mergedSlicesRun has all three slices on the main line and its gates issued.
func mergedSlicesRun(t *testing.T) *answeredRun {
	t.Helper()
	plan := slicePlan("parser", "command", "tooling")
	master, _ := mainlineReady(t, "", false, plan)
	master.drive()
	return &answeredRun{validationDriver: master, plan: plan, version: "second", repairs: "ordering.go"}
}

func (r *answeredRun) state() *workflow.State { return driverState(r.t, r.validationDriver) }

func (r *answeredRun) write(in workflow.ValidationInput, path, body string) {
	r.t.Helper()
	if err := os.WriteFile(filepath.Join(in.Workspace.Path, path), []byte(r.source(body)), 0644); err != nil {
		r.t.Fatal(err)
	}
}

// source puts a delivered file into the package of the project.
func (r *answeredRun) source(body string) string {
	return strings.Replace(body, "package main", "package "+cmp.Or(r.clause, "main"), 1)
}

// answer completes one issued task and reports whether there was one.
func (r *answeredRun) answer() bool {
	r.t.Helper()
	for _, id := range slices.Sorted(maps.Keys(r.run.ValidationInputs)) {
		in := r.run.ValidationInputs[id]
		if in.Handler == r.hold {
			continue
		}
		result := workflow.ValidationResult{Binding: in.Binding, Status: "PASS"}
		switch in.Handler {
		case definition.HandlerDevelopmentBatch:
			batch := in.Development.Batch
			r.write(in, batch.Artifacts[0], developedFile(r.version, batch.ID))
			result.Development = batchEvidence(in)
		case definition.HandlerQADesign:
			manifest := simpleManifest(in)
			result.Manifest = &manifest
		case definition.HandlerQAReview:
			approved := approvedReview(in.Manifest)
			result.Review = &approved
		case definition.HandlerQAExecution:
			result = mainlineResult(in)
		case definition.HandlerGate:
			if in.Gate.Gate == r.finding {
				r.finding = ""
				result.Status, result.Findings = "FAIL", []review.Finding{{Severity: "P2", Message: "combined output ordering needs correction"}}
			}
		case definition.HandlerRepair:
			r.repair(id, in)
			return true
		case definition.HandlerMergeResolve:
			r.conflicts++
			var paths []string
			for _, conflict := range in.Conflict.Evidence.Conflicts {
				paths = append(paths, conflict.Path)
				r.write(in, conflict.Path, developedFile(r.version, "resolved"))
			}
			result.Resolution = &workflow.ConflictResolution{Paths: paths, Summary: "keep the new delivery and the repair"}
		default:
			r.t.Fatalf("unexpected task %s", in.Handler)
		}
		r.business(id, result)
		r.drive()
		return true
	}
	return false
}

func (r *answeredRun) repair(id string, in workflow.ValidationInput) {
	r.t.Helper()
	r.write(in, r.repairs, repairedFile)
	result := workflow.ValidationResult{Binding: in.Binding, Status: "PASS", Development: &workflow.DevelopmentEvidence{Paths: []string{r.repairs}, Summary: "correct the combined ordering"}}
	compares := r.state().FlowNodeEnabled("qa")
	if compares {
		result.Development.AffectedCases = []string{"normal"}
		result.Development.CaseRuns = []workflow.RepairCaseEvidence{{Mode: qa.ReviewMerge, CaseID: "normal", Result: qa.ExecutedPass, Procedure: "invoke the command", Observation: "specified output returned", Comparison: "exact match to approved oracle"}}
	}
	r.business(id, result)
	if compares {
		r.verifyRepair(result)
	}
	r.drive()
}

// settle answers the run's own work until only held or outside work is left.
func (r *answeredRun) settle() {
	r.t.Helper()
	r.drive()
	for {
		if v := r.state().Validation; v != nil && len(v.Waves) > 0 && v.Waves[len(v.Waves)-1].Status == "ADJUDICATING" {
			wave, resolved := v.Waves[len(v.Waves)-1], false
			for id, finding := range v.Findings {
				if finding.WaveID == wave.ID {
					resolveGateFinding(r.validationDriver, id, wave.ID)
					resolved = true
				}
			}
			if !resolved {
				r.t.Fatal("the validation waits for a decision on no finding")
			}
			continue
		}
		if !r.answer() {
			return
		}
	}
}

func (r *answeredRun) child(slice string) *answeredRun {
	r.t.Helper()
	child := openDependencyChild(r.t, r.validationDriver, slice)
	child.seq = 1000 * len(r.state().Events)
	return &answeredRun{validationDriver: child, version: r.version, clause: r.clause}
}

// deliver completes every released slice whose delivery is not in force.
func (r *answeredRun) deliver() {
	r.t.Helper()
	delivered := map[string]bool{}
	for worked := true; worked; {
		worked = false
		s := r.state()
		for _, slice := range s.Topology.Slices {
			id := s.SliceChildren[slice]
			if receipt, exists := s.SliceReceipts[id]; id == "" || exists && s.SliceReceiptQualified(receipt) {
				continue
			}
			if delivered[slice] {
				r.t.Fatalf("the new delivery of slice %s is not in force", slice)
			}
			child := r.child(slice)
			child.settle()
			if child.state().Phase != workflow.PhaseSliceReady {
				r.t.Fatalf("slice %s did not deliver: %+v", slice, child.run.Next)
			}
			worked, delivered[slice] = true, true
		}
		r.drive()
	}
}

// reset starts a delivered slice over and delivers it again. Its development
// is kept unless one of its gates has a finding.
func (r *answeredRun) reset(slice, finding string) {
	r.t.Helper()
	child := r.child(slice)
	resetControl(r.t, child.validationDriver)
	completeFixtureCleanup(r.t, child.validationDriver)
	confirmResetControl(r.t, child.validationDriver)
	child.revision = child.state().RequirementRevision()
	child.finding, child.repairs = finding, slice+".go"
	r.drive()
	child.settle()
	if child.state().Phase != workflow.PhaseSliceReady {
		r.t.Fatalf("the reset slice did not deliver: %+v", child.run.Next)
	}
}

// change confirms a new meaning of the requirement point, which repeats the
// development that implements it, and adopts the unchanged plan again. The
// user may ask to repeat the work of further steps.
func (r *answeredRun) change(repeated ...definition.StepID) {
	r.t.Helper()
	opened, err := r.f.PrepareControl(ControlInput{Request: workflow.ControlRequestRequirementChange})
	if err != nil {
		r.t.Fatal(err)
	}
	if _, _, err := r.f.SubmitConversationControl(host.Call{}, opened); err != nil {
		r.t.Fatal(err)
	}
	intake, err := intakeFiles{}.capture(r.f.root, r.state().CurrentIntakeConfirmation())
	if err != nil {
		r.t.Fatal(err)
	}
	if err := saveIntake(r.f.stateDir, intake); err != nil {
		r.t.Fatal(err)
	}
	document := strings.ReplaceAll(validationDocument, "正常输入成功，错误输入拒绝。", "正常输入成功并输出诊断 "+r.version+"，错误输入拒绝。")
	if err := os.WriteFile(filepath.Join(r.f.root, filepath.FromSlash(r.state().CurrentIntakeConfirmation().RequirementSource)), []byte(document), 0600); err != nil {
		r.t.Fatal(err)
	}
	change := RequirementChangeInput{Classification: workflow.RequirementClassificationChanged, Impact: workflow.RequirementImpact{ChangedItems: []string{"diagnostic output"}, CarryReasons: []string{"other work implements no changed point"}}}
	if len(repeated) != 0 {
		run, err := r.f.Show()
		if err != nil {
			r.t.Fatal(err)
		}
		for _, work := range run.RequirementWork {
			choice := WorkChoice{}
			if slices.Contains(repeated, work.Task.Step) {
				choice = WorkChoice{Disposition: workflow.RequirementWorkRedo, Reason: "the user asks to repeat it"}
			}
			change.Work = append(change.Work, choice)
		}
	}
	candidate, err := r.f.PrepareControl(ControlInput{Request: workflow.ControlRequestRequirementChange, Requirement: &change, Reason: "print the diagnostic"})
	if err != nil {
		r.t.Fatal(err)
	}
	if _, _, err := submitControlWithHost(r.t, r.f, candidate); err != nil {
		r.t.Fatal(err)
	}
	r.drive()
	r.revision = r.state().RequirementRevision()
	passPreDevelopmentReviews(r.t, r.validationDriver, r.plan, review.StartReadiness)
	r.adoptPlan()
	r.drive()
}

// assertDelivered finishes the run and checks the delivered files, the number
// of slice merges, and that every final conclusion was reached on that content.
func (r *answeredRun) assertDelivered(merges int, files map[string]string) {
	r.t.Helper()
	r.hold = ""
	for range 4 {
		if r.run.Status == "COMPLETE" {
			break
		}
		r.settle()
		if r.run.Status != "COMPLETE" {
			r.deliver()
		}
	}
	if r.run.Status != "COMPLETE" {
		r.t.Fatalf("the run stopped: next=%+v inputs=%d", r.run.Next, len(r.run.ValidationInputs))
	}
	s := r.state()
	wave := s.Validation.Waves[len(s.Validation.Waves)-1]
	for path, want := range files {
		body, err := os.ReadFile(filepath.Join(r.f.root, path))
		if want = r.source(want); err != nil || string(body) != want {
			r.t.Errorf("final %s = %q, want %q (%v)", path, body, want, err)
		}
	}
	if r.run.Termination.PromotedDigest() != wave.Candidate.Digest {
		r.t.Error("the delivered content is not the validated one")
	}
	finished := 0
	for id := range s.HostActionReceipts {
		intent, _ := s.HostIntent(id)
		var p workflow.CandidateParameters
		if intent.Adapter != nil && intent.Adapter.Operation == "op.candidate" && decodeNativeParams(intent, &p) == nil && p.Stage == "MERGE_FINISH" {
			finished++
		}
	}
	if finished != merges {
		r.t.Errorf("the main line took %d merges, want %d", finished, merges)
	}
	if len(wave.Targets) == 0 {
		r.t.Error("the final content was not validated")
	}
	for _, target := range wave.Targets {
		if target.Status != "PASS" || target.Kind != "CHECK" && s.DispatchBindings[target.ResultAction].WaveID != wave.ID {
			r.t.Errorf("final %s%s of slice %q did not run on the final content: %s", target.Gate, target.Mode, target.SliceID, target.Status)
		}
	}
}

// A slice repeated while the main line is under repair joins the repaired
// content, whichever of the two is delivered first. A repair that the user
// repeats as well starts from the new content.
func TestRepeatedSliceJoinsRepairedMainline(t *testing.T) {
	requireEndToEnd(t)
	t.Parallel()
	for name, sample := range map[string]struct {
		sliceFirst bool
		repeated   []definition.StepID
		repairs    string
		conflicts  int
	}{
		"repair first":    {repairs: "ordering.go"},
		"slice first":     {repairs: "ordering.go", sliceFirst: true},
		"same file":       {repairs: "parser.go", conflicts: 1},
		"repair repeated": {repairs: "ordering.go", repeated: []definition.StepID{definition.DevelopmentRepairStep}},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			r := mergedSlicesRun(t)
			r.finding, r.hold, r.repairs = settings.MergeGateID, definition.HandlerRepair, sample.repairs
			r.settle()
			r.change(sample.repeated...)
			if sample.sliceFirst {
				r.deliver()
			} else {
				r.hold = ""
				r.settle()
			}
			want := map[string]string{"parser.go": developedFile("second", "parser"), "command.go": "package main\n", "tooling.go": "package main\n", "ordering.go": repairedFile}
			if sample.conflicts != 0 {
				delete(want, "ordering.go")
				want["parser.go"] = developedFile("second", "resolved")
			}
			r.assertDelivered(4, want)
			if r.conflicts != sample.conflicts {
				t.Errorf("%d conflicts were resolved, want %d", r.conflicts, sample.conflicts)
			}
		})
	}
}

// Repeating a slice ends the validation of the content that held its replaced
// delivery, and the whole validation runs again on the new content.
func TestRepeatedSliceReplacesContentUnderValidation(t *testing.T) {
	requireEndToEnd(t)
	t.Parallel()
	r := mergedSlicesRun(t)
	first := r.state().Validation.Waves[0]
	running := slices.Collect(maps.Keys(r.run.ValidationInputs))
	r.change()
	s := r.state()
	if s.Validation.Candidate != nil || s.Validation.Waves[0].Status != "INVALIDATED" {
		t.Fatal("content of a replaced delivery is still validated", s.Validation.Waves[0].Status)
	}
	for _, action := range running {
		if _, obsolete := s.ObsoleteActions[action]; !obsolete {
			t.Fatal("a gate still runs on the replaced content", s.DispatchBindings[action].Task)
		}
	}
	r.assertDelivered(4, map[string]string{"parser.go": developedFile("second", "parser"), "command.go": "package main\n", "tooling.go": "package main\n"})
	if waves := r.state().Validation.Waves; len(waves) != 2 || waves[0].ID != first.ID {
		t.Fatal("the replaced content was validated again", len(waves))
	}
}
