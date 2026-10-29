package facade

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"

	"formal-gates/internal/engine/coverage"
	"formal-gates/internal/engine/definition"
	"formal-gates/internal/engine/protocol"
	"formal-gates/internal/engine/review"
	"formal-gates/internal/engine/vcs"
	"formal-gates/internal/engine/worker"
)

// These trajectories use the public drive/submit surface and actual Git
// branches, conflicts, modes, artifacts, validation targets and cleanup.
func mainlineReady(t *testing.T, conflict string, identical bool, supplied ...*protocol.GranularityReview) (*validationDriver, []*validationDriver) {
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
	passPreDevelopmentReviews(t, master, plan)
	route := routeDecisionForGates([]string{"blackbox", "quality", "security"})
	master.configureRoute(&route)

	topology := &protocol.TopologyDecision{Decision: "split", Slices: []string{"parser", "command", "tooling"}, ACOwners: []protocol.ACOwner{{AC: "AC-001", Owner: "master-merge"}}, SplitCount: 3, Parallel: "three independent slices"}
	master.control(protocol.ControlConfirmTopology, "split", protocol.ReviewDecisionPayload{Topology: topology})
	master.drive()
	design, input := master.action("engine.qa.design.v6")
	if input.Manifest.Binding.ReviewKind != coverage.ReviewMerge {
		t.Fatal("retained master did not start merge QA design")
	}
	manifest := simpleManifest(input)
	for i := range manifest.Cases {
		manifest.Cases[i].Mode = coverage.CaseMerge
	}
	master.business(design, protocol.ValidationResult{Binding: input.Binding, Status: "PASS", Manifest: &manifest})
	master.drive()
	reviewer, reviewInput := master.action("engine.qa.review.rationale.v2")
	review := approvedReview(manifest)
	master.business(reviewer, protocol.ValidationResult{Binding: reviewInput.Binding, Status: "PASS", Review: &review})
	master.drive()
	if driverState(t, master).Validation.Sets[coverage.ReviewMerge].Status != "FROZEN" {
		t.Fatal("merge cases did not freeze before child development")
	}
	var children []*validationDriver
	for index, sliceID := range topology.Slices {
		state := driverState(t, master)
		childFacade, err := Open(master.f.root, state.SliceChildren[sliceID])
		if err != nil {
			t.Fatal(err)
		}
		run, err := childFacade.Show()
		if err != nil {
			t.Fatal(err)
		}
		child := &validationDriver{t: t, f: childFacade, run: run, revision: master.revision, git: childFacade.vcs, fullTestConfirmation: master.fullTestConfirmation}
		route := protocol.RouteDecision{Gates: []string{"quality", "security"}, Selected: []string{"quality", "security"}}
		if index == 1 {
			route.Selected = []string{"security"}
		}
		plan := sliceLanePlan()
		plan.Batches[0].Artifacts = []string{sliceID + ".go"}
		if identical {
			plan.Batches[0].Artifacts = []string{"app.go"}
		}
		child.confirmSliceRoute(route, plan)

		child.drive()
		id, in := planBatchAction(child, "command")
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
		child.business(id, protocol.ValidationResult{Binding: in.Binding, Status: "PASS", Development: evidence})
		child.drive()
		completeSliceGates(t, child)
		if _, err := child.f.PrepareCandidate("child validated delivery"); err != nil {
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
	promotionReset   bool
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
	commit := command == "git" && len(args) > 2 && args[0] == "commit" && strings.HasPrefix(args[2], "formal-gates merge ")
	candidate := command == "git" && len(args) > 2 && args[0] == "commit" && strings.HasPrefix(args[2], "formal-gates candidate ")
	cases := command == "git" && len(args) > 0 && args[0] == "add" && slices.Contains(args, ".gates/results/validation.merge-cases.md")
	if err == nil && dir == r.root && command == "git" && len(args) > 1 && args[0] == "reset" && args[1] == "--soft" {
		r.promotionReset = true
	}
	promotion := dir == r.root && r.promotionReset && command == "git" && len(args) > 2 && args[0] == "commit" && strings.HasPrefix(args[2], "formal-gates delivery ")
	resolution := command == "git" && len(args) > 0 && args[0] == "add" && slices.Contains(args, "app.go")
	cleanup := command == "git" && len(args) > 1 && args[0] == "worktree" && args[1] == "remove"
	if merge {
		r.merges++
	}
	if commit {
		r.commits++
	}
	if err == nil && !r.interrupted && (r.point == "merge" && merge || r.point == "commit" && commit || r.point == "later-commit" && commit && r.commits == 2 || r.point == "resolution" && resolution || r.point == "candidate" && candidate || r.point == "cases" && cases || r.point == "promotion" && promotion || r.point == "cleanup" && cleanup) {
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
	for _, point := range []string{"merge", "commit", "cases", "candidate"} {
		t.Run(point, func(t *testing.T) {
			t.Parallel()
			r := &mergeInterruption{Runner: vcs.ExecRunner{}, point: point}
			master, _ := mainlineReady(t, "", false)
			root := master.f.root
			master.f.vcsRunner = r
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
			master.f.vcsRunner = r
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
	var input protocol.ValidationInput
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
	state := driverState(t, master)
	if state.Validation.Candidate == nil || len(state.Validation.Waves) != 1 {
		t.Fatal("mainline did not freeze one final candidate")
	}
	wave := state.Validation.Waves[0]
	if len(wave.Targets) != 7 || len(master.run.ValidationInputs) != 7 {
		t.Fatalf("merge QA/gate plus five selected child gates must issue together: %d/%d", len(wave.Targets), len(master.run.ValidationInputs))
	}
	for _, input := range master.run.ValidationInputs {
		if input.Binding.Candidate != wave.Candidate.Identity {
			t.Fatal("mixed candidate validation")
		}
		if input.Handler == "engine.gate.v3" && (input.Gate == nil || input.Gate.BaseSnapshot != state.BaseSnapshot || input.Gate.Candidate != wave.Candidate) {
			t.Fatal("gate lost original FULL range")
		}
	}
	var receipts []protocol.CandidateParameters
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
				var p protocol.CandidateParameters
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
	body, err := vcs.ExecRunner{}.Run(master.f.root, "git", "show", state.Validation.DevelopmentSnapshot+":.gates/results/"+state.RunID+".merge-cases.md")
	if err != nil || body != strings.TrimSpace(protocol.MergeCasesMarkdown(state.RunID, state.Validation.Sets[coverage.ReviewMerge].Manifest)) {
		t.Fatal("approved complete merge cases missing before development snapshot", err)
	}
	mode, err := master.f.vcs.Entry(wave.Candidate.Identity, "tool")
	if err != nil || !strings.HasPrefix(mode, "100755 ") {
		t.Fatal("integration lost executable mode", err)
	}
	passMainlineTargets(t, master)
	master.drive()
	if master.run.Status != "COMPLETE" {
		t.Fatalf("mainline did not close after child checkpoint cleanup: %s", master.run.Status)
	}
	for _, child := range children {
		if _, err := os.Stat(filepath.Join(child.f.stateDir, "slice-receipt.json")); !os.IsNotExist(err) {
			t.Fatal("child checkpoint sidecar remains", err)
		}
		for _, path := range []string{filepath.Join(child.f.stateDir, "state.json"), filepath.Join(child.f.root, ".gates", "tmp", child.f.runID, "lifecycle", "active")} {
			if _, err := os.Stat(path); !os.IsNotExist(err) {
				t.Fatal("child checkpoint active state remains", path, err)
			}
		}
	}
	assertNoMainlineResources(t, master)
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
	master.business(id, protocol.ValidationResult{Binding: input.Binding, Status: "PASS", Resolution: &protocol.ConflictResolution{Paths: []string{"app.go"}, Summary: "choose the unified command behavior"}})
	r := &mergeInterruption{Runner: vcs.ExecRunner{}, point: "resolution"}
	master.f.vcsRunner, master.f.vcs = r, vcs.New(master.f.root, r)
	func() {
		defer func() {
			if recover() == nil {
				t.Fatal("resolution staging response loss was not reached")
			}
		}()
		_, _ = master.f.Drive()
	}()
	master.reopen()
	master.f.vcsRunner, master.f.vcs = r, vcs.New(master.f.root, r)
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

func mainlineResult(input protocol.ValidationInput) protocol.ValidationResult {
	result := protocol.ValidationResult{Binding: input.Binding, Status: "PASS"}
	if input.Handler == "engine.qa.execution.v4" {
		report := executionFor(input)
		result.Execution = &report
		result.Tool, result.Environment = protocol.ExecutionIdentities(input.ExecutionFacts)
	}
	return result
}

func TestMainlineCapacityRefillAndRepairUseOneFinalCandidate(t *testing.T) {
	requireEndToEnd(t)
	t.Parallel()
	master, children := mainlineReady(t, "", false)
	engine, err := protocol.New(master.f.store, protocol.Config{NativeRoot: master.f.root, Definition: master.f.definition, Registry: definition.Registry(), Capacity: 3, CostSource: CostSourceBridge(master.f.root, master.f.runID), ClaimDispatch: dispatchClaimBridge(master.f.root, master.f.runID, master.f.admission), WorkerExecution: workerExecutionBridge(master.f.root, master.f.runID)})
	if err != nil {
		t.Fatal(err)
	}
	master.f.engine, master.f.capacity = engine, 3
	master.drive()
	original := master.run.Validation.Waves[0].Candidate
	if len(master.run.ValidationInputs) != 3 {
		t.Fatal("capacity did not issue min(N,C)", len(master.run.ValidationInputs))
	}
	completed := 0
	var failedCase string
	for master.run.Validation.Waves[0].Status == "COLLECTING" {
		var id string
		var input protocol.ValidationInput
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
			result.Execution.Records[0].Result = coverage.ExecutedFail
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
	resolution := protocol.FindingResolution{FindingID: gateFinding, Decision: "NEW", Requirement: "AC-001", NormalPath: "command accepts valid input", Module: "command", RootCause: "combined output formatting", Consequence: "specified output differs", Severity: "P2", SeverityRationale: "limited output mismatch", Verification: review.FindingVerification{Scope: "confirmed command", Severity: "limited output mismatch", Causality: "combined output formatting", Reproduction: "invoke command with valid input", Classification: "implementation"}, Reason: "observed the exact output mismatch"}
	master.submit(protocol.Event{Kind: protocol.KindOperatorObservation, Observation: &protocol.OperatorObservationPayload{Subject: wave.ID, Validation: &protocol.ValidationObservation{Kind: "ADJUDICATE", Findings: []protocol.FindingResolution{resolution}}}})
	for id, finding := range master.run.Validation.Findings {
		if finding.ExecutionFailure == nil {
			continue
		}
		item := resolution
		item.FindingID, item.Decision, item.ProblemID = id, "SAME_AS", master.run.Validation.Findings[gateFinding].History[0].ProblemID
		item.Severity, item.SeverityRationale, item.Verification.Severity = "", "", ""
		master.submit(protocol.Event{Kind: protocol.KindOperatorObservation, Observation: &protocol.OperatorObservationPayload{Subject: wave.ID, Validation: &protocol.ValidationObservation{Kind: "ADJUDICATE", Findings: []protocol.FindingResolution{item}}}})
	}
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
	master.business(repair, protocol.ValidationResult{Binding: input.Binding, Status: "PASS", Development: &protocol.DevelopmentEvidence{Paths: []string{path}, Summary: "verified integrated command output", AffectedCases: []string{failedCase}, CaseRuns: []protocol.RepairCaseEvidence{{Mode: coverage.ReviewMerge, CaseID: failedCase, Result: coverage.ExecutedPass, Procedure: "invoke the combined command", Observation: "specified output returned", Comparison: "exact match to approved oracle"}}}})
	master.drive()
	state := driverState(t, master)
	current := state.Validation.Waves[len(state.Validation.Waves)-1]
	if current.Candidate == original || current.Scope != coverage.ScopeAffected || state.Validation.Sets[coverage.ReviewMerge].Status != "FROZEN" {
		t.Fatal("repair did not preserve the AFFECTED wave and frozen cases")
	}
	master.submit(protocol.Event{Kind: protocol.KindOperatorObservation, Observation: &protocol.OperatorObservationPayload{Subject: current.ID, Validation: &protocol.ValidationObservation{Kind: "EXECUTION_SCOPE", Mode: coverage.ReviewMerge, AffectedCases: []string{failedCase}, Reason: "only the failed case changes; preserve the original PASS evidence"}}})
	master.reopen()
	master.drive()
	if len(master.run.ValidationInputs) != 2 || len(state.AffectedChildSet()) != 0 {
		t.Fatal("unchanged FULL child views were reexecuted", state.AffectedChildSet(), len(master.run.ValidationInputs))
	}
	for _, target := range current.Targets {
		if target.SliceID != "" && (target.Status != "PASS" || target.Reuse == nil || target.Reuse.SourceCandidate != original.Identity) {
			t.Fatal("prior mainline PASS lacked exact native reuse proof")
		}
	}
	// Independent results race through the public store admission and replay
	// their original event identities without changing the native candidate.
	var events []protocol.Event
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
		events = append(events, protocol.Event{ID: master.eventID(), Kind: protocol.KindWorkerResult, Result: &protocol.WorkerResultPayload{ActionID: id, Provider: master.host(), Outcome: protocol.OutcomePass, PayloadDigest: id, Validation: &result}})
	}
	results := make(chan struct {
		acceptance protocol.Acceptance
		err        error
	}, len(events))
	for _, event := range events {
		go func(event protocol.Event) {
			acceptance, _, err := master.f.Submit(event)
			results <- struct {
				acceptance protocol.Acceptance
				err        error
			}{acceptance: acceptance, err: err}
		}(event)
	}
	for range events {
		result := <-results
		if result.err != nil || result.acceptance.Status != "ACCEPTED" {
			t.Fatalf("parallel original result admission: %+v, err=%v", result.acceptance, result.err)
		}
	}
	for _, event := range events {
		master.submit(event)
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
		if readSliceReceipt(t, child).Receipt.Snapshot == current.Candidate.Identity {
			t.Fatal("mainline repair changed child checkpoint")
		}
	}
	master.drive()
	concluded := master.run.Validation.Waves[len(master.run.Validation.Waves)-1]
	if concluded.Scope != coverage.ScopeAffected || concluded.Candidate != current.Candidate || concluded.Status != "COMPLETE" {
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
	if len(master.run.ValidationInputs) != 2 || len(state.AffectedChildSet()) != 0 {
		t.Fatal("identical complete FULL inputs did not reuse", state.AffectedChildSet(), len(master.run.ValidationInputs))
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
	for _, scope := range []coverage.ScopeMode{coverage.ScopeFull, coverage.ScopeAffected} {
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
			master.business(id, protocol.ValidationResult{Binding: input.Binding, Status: "PASS", Resolution: &protocol.ConflictResolution{Paths: []string{conflict.Path}, Summary: "choose the documented native content outcome"}})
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
				master.f.vcsRunner, master.f.vcs = r, vcs.New(master.f.root, r)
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
				if r.merges != expectedMerges || master.run.Validation.Candidate != nil || master.run.Validation.DevelopmentSnapshot != "" {
					t.Fatal("requirement barrier admitted another native prefix")
				}
				releaseRequirement(t, master, request)
			} else {
				master.drive()
				id, in := master.action("engine.merge.resolve.v3")
				master.receipt(id)
				workerWorkspace = in.Workspace.Path
				if err := os.WriteFile(filepath.Join(in.Workspace.Path, "app.go"), []byte("package main\n// resolution in flight\nfunc main() {}\n"), 0644); err != nil {
					t.Fatal(err)
				}
			}
			abortRun(t, master)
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
			master.f.vcsRunner, master.f.vcs = r, vcs.New(master.f.root, r)
			if point == "cleanup" {
				r.cleanupError = errors.New("native response lost")
				var driveErr error
				for len(master.run.ValidationInputs) > 0 {
					submitMainlineTarget(t, master)
					var run Run
					run, driveErr = master.f.Drive()
					if driveErr != nil {
						break
					}
					master.run = run
				}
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
					// The final result's Drive performs promotion and cleanup.
					passMainlineTargets(t, master)
					if _, err := master.f.PrepareCandidate("validated integration"); err != nil {
						t.Fatal(err)
					}
					_, _ = master.f.Drive()
				}()
			}
			operation := "op.candidate"
			owner := master
			masterState := driverState(t, master)
			var cleanup protocol.CleanupParameters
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
						if slices.ContainsFunc(cleanup.Resources, func(resource protocol.NativeResource) bool {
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
			var admitted *protocol.State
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
			master.f.vcsRunner, master.f.vcs = r, vcs.New(master.f.root, r)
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
			if receipt.Status != protocol.HostActionStatusExecuted || receipt.ActionID != original.ActionID || receipt.AdapterOperation != original.Adapter.Operation || receipt.Correlation != original.Correlation || receipt.PayloadDigest != original.PayloadDigest {
				t.Fatal("delivery recovery changed its original intent or receipt admission")
			}
			if point == "promotion" && !reflect.DeepEqual(terminal.CandidatePromotion, prefix.Candidate.Promotion) {
				t.Fatal("delivery recovery changed the observed native promotion proof")
			}
			if point == "cleanup" {
				var evidence protocol.WorkspaceCleanupReceipt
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
	master.business(id, protocol.ValidationResult{Binding: input.Binding, Status: "PASS", Resolution: &protocol.ConflictResolution{Paths: []string{"README.md"}, Summary: "preserve the heading and resolve the native conflict"}})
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
	var master *protocol.DevelopmentBatch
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
		if receipt.AdapterOperation != "op.candidate" || receipt.Status != protocol.HostActionStatusExecuted {
			continue
		}
		var params protocol.CandidateParameters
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
		if state.Validation.DevelopmentSnapshot != "" {
			break
		}
	}
	checks := 0
	for _, receipt := range state.HostActionReceipts {
		if receipt.AdapterOperation != "op.check" || receipt.Status != protocol.HostActionStatusExecuted {
			continue
		}
		var value protocol.CheckEvidence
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
