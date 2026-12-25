package app

import (
	"bytes"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"sync"
	"testing"

	"formal-gates/internal/app/runstate"
	"formal-gates/internal/engine/definition"
	"formal-gates/internal/engine/persistence"
	"formal-gates/internal/engine/plan"
	"formal-gates/internal/engine/testkit"
	"formal-gates/internal/engine/vcs"
	"formal-gates/internal/engine/workflow"
)

// reviewReadySlice drives a real Git child through development and candidate freeze.
func reviewReadySlice(t *testing.T, mode string, owner OwnerBinding) *validationDriver {
	t.Helper()
	master := nativeMasterDriver(t)
	gates := []string{"quality", "security"}
	if mode == "selected" {
		gates = []string{"security"}
	}
	saveVerificationRoute(t, master, gates...)
	base := master.run.BaseSnapshot
	passPreDevelopmentReviews(t, master, splitCommandPlan())

	var decisions []ControlInput
	for index, ask := range master.run.PendingAsks {
		if ask.Control != workflow.ControlReviewFindingDecision {
			t.Fatal("slice bootstrap requires its original plan decisions", ask)
		}
		decisions = append(decisions, ControlInput{Ask: index + 1, Choice: "CONFIRM"})
	}
	adoption, err := master.f.prepareReviewDecisions(decisions)
	if err != nil {
		t.Fatal(err)
	}
	if _, master.run, err = submitDirectUser(t, master.f, adoption.Event); err != nil {
		t.Fatal(err)
	}
	if owner.Session == "" {
		owner.Session = "fixture-controller"
	}
	options := sliceChildStart(master, "child", "lane-core", sliceChildReceipt(master.revision))
	options.Request.BaseSnapshot = base
	options.Owner = owner
	f, run, err := semanticValidationFacade(t, options)
	if err != nil {
		t.Fatal(err)
	}
	child := &validationDriver{t: t, f: f, run: run, revision: master.revision, git: f.vcs}
	route := plan.RouteDecision{Selected: gates}
	child.confirmSliceRoute(route, sliceLanePlan())

	child.drive()
	id, input := planBatchAction(child, "command")
	author := input.Workspace.Path
	child.git = vcs.New(author, nil)
	if err := os.WriteFile(filepath.Join(author, "app_test.go"), []byte("package main\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	evidence := batchEvidence(input)
	evidence.Paths = append(evidence.Paths, "app_test.go")
	child.business(id, workflow.ValidationResult{Binding: input.Binding, Status: "PASS", Development: evidence})
	child.drive()
	return child
}

func completeSliceGates(t *testing.T, child *validationDriver) {
	t.Helper()
	for _, gate := range driverState(t, child).SelectedGates {
		id, input := child.gateAction(gate)
		child.business(id, workflow.ValidationResult{Binding: input.Binding, Status: "PASS"})
	}
}

func recordSliceGateResults(t *testing.T, child *validationDriver) {
	t.Helper()
	for _, gate := range driverState(t, child).SelectedGates {
		id, input := child.gateAction(gate)
		child.recordBusinessResult(id, workflow.ValidationResult{Binding: input.Binding, Status: "PASS"})
	}
}

func TestSliceDisabledQualityRoleKeepsRealRouteAndEmptyGateEvidence(t *testing.T) {
	requireEndToEnd(t)
	t.Parallel()
	root := t.TempDir()
	base := snapshotRepoCommits(t, root)[0]
	selection := &workflow.FlowSelection{Disabled: []string{"gate", "qa"}}
	master := nativeMasterAt(t, root, base, nil, selection)
	passPreDevelopmentReviews(t, master, splitCommandPlan())
	master.adoptPlan()
	f, run, err := createdSliceFacade(t, master.f, "lane-core", OwnerBinding{})
	if err != nil {
		t.Fatal(err)
	}
	child := &validationDriver{t: t, f: f, run: run, revision: master.revision, git: f.vcs}
	child.confirmSliceRoute(plan.RouteDecision{Gates: []string{"quality", "security"}, Selected: []string{"quality", "security"}}, sliceLanePlan())
	child.drive()
	id, input := planBatchAction(child, "command")
	if err := os.WriteFile(filepath.Join(input.Workspace.Path, "app_test.go"), []byte("package main\n"), 0600); err != nil {
		t.Fatal(err)
	}
	evidence := batchEvidence(input)
	evidence.Paths = append(evidence.Paths, "app_test.go")
	child.business(id, workflow.ValidationResult{Binding: input.Binding, Status: "PASS", Development: evidence})
	child.drive()
	child.reopen()
	state := driverState(t, child)
	if state.Phase != workflow.PhaseSliceReady || state.FlowNodeEnabled("gate") || len(state.SelectedGates) != 2 {
		t.Fatal("child lost its inherited quality selection or real route", state.Phase, state.FlowSelection, state.SelectedGates)
	}
	receipt := readSliceReceipt(t, child).Receipt
	if !reflect.DeepEqual(receipt.FlowSelection, selection) {
		t.Fatal("receipt lost the child's frozen workflow selection", receipt.FlowSelection)
	}
	if len(receipt.SelectedGates) != 2 || len(receipt.Validation.Results) != 1 || receipt.Validation.Results[0].Target.Kind != "CHECK" || receipt.Validation.Status != "COMPLETE" {
		t.Fatal("child demanded or fabricated disabled gate results", receipt.Validation)
	}
	if targets := state.Validation.Waves[len(state.Validation.Waves)-1].Targets; len(targets) != 1 {
		t.Fatal("disabled child gate retained targets", targets)
	}
	master.reopen()
	master.drive()
	accepted := driverState(t, master).SliceReceipts[child.f.runID]
	if !reflect.DeepEqual(accepted.Receipt, receipt) {
		t.Fatal("master recovery changed the child's frozen workflow selection")
	}
	child.drive()
	master.reopen()
	if repeated := driverState(t, master).SliceReceipts[child.f.runID]; !reflect.DeepEqual(repeated, accepted) {
		t.Fatal("repeated checkpoint handoff changed the accepted receipt")
	}
	abortRun(t, child)
	child.drive()
	child.reopen()
	if child.run.Termination == nil || child.run.Termination.SliceReceipt == nil {
		t.Fatal("aborted child lost its frozen receipt")
	}
	aborted := *child.run.Termination.SliceReceipt
	applied := child.run.Termination.AppliedConfigurations
	if len(applied) == 0 {
		t.Fatal("aborted child lost its applied configuration history")
	}
	aborted.Configuration = &applied[len(applied)-1]
	if aborted.Receipt.Status != "ABORTED" || !reflect.DeepEqual(aborted.Receipt.FlowSelection, selection) {
		t.Fatal("aborted receipt lost the child's frozen workflow selection", aborted.Receipt.FlowSelection)
	}
	master.reopen()
	master.drive()
	if current := driverState(t, master).SliceReceipts[child.f.runID]; !reflect.DeepEqual(current, aborted) {
		actual, _ := json.Marshal(current)
		expected, _ := json.Marshal(aborted)
		t.Fatalf("master recovery changed the aborted receipt:\nactual=%s\nchild=%s", actual, expected)
	}
}

// promotedSlice binds the original native delivery before its checkpoint.
func promotedSlice(t *testing.T, mode string, owner OwnerBinding) *validationDriver {
	t.Helper()
	child := reviewReadySlice(t, mode, owner)
	recordSliceGateResults(t, child)
	if _, err := child.f.PrepareCandidate(""); err != nil {
		t.Fatal(err)
	}
	return child
}

func promotedSliceWithAuthorizedRecovery(t *testing.T, mode string, owner OwnerBinding) (*validationDriver, workflow.PendingAsk, workflow.Event) {
	t.Helper()
	child := reviewReadySlice(t, mode, owner)
	for _, gate := range driverState(t, child).SelectedGates {
		if gate != "security" {
			id, input := child.gateAction(gate)
			child.business(id, workflow.ValidationResult{Binding: input.Binding, Status: "PASS"})
		}
	}
	// The program asks how to go on after a failure only the user can clear.
	interrupted, _ := child.gateAction("security")
	child.receipt(interrupted)
	operation, err := fixtureExecution(t, child.f, interrupted)
	if err != nil {
		t.Fatal(err)
	}
	outage := fixtureExecutionFact(t, child.f, operation, workflow.ExecutionEnded, workflow.ExecutionFailed, string(child.eventID()))
	outage.Execution.FailureClass, outage.Execution.Reason = definition.FailureUserActionRequired, "the host session closed"
	child.submit(outage)
	child.drive()
	face := child.run.PendingAsks[askPosition(t, child.run, workflow.ControlRecovery)-1]
	offer := driverState(t, child).PendingAsks[face.RequestID]
	event := workflow.Event{ID: child.eventID(), Kind: workflow.KindDecide, Decide: &workflow.DecidePayload{Request: workflow.RequestID(face.RequestID), Token: face.Token, Choice: "fresh"}}
	child.submit(event)
	child.drive()
	id, input := child.gateAction("security")
	child.recordBusinessResult(id, workflow.ValidationResult{Binding: input.Binding, Status: "PASS"})
	if _, err := child.f.PrepareCandidate(""); err != nil {
		t.Fatal(err)
	}
	return child, offer, event
}

func assertSliceRequestEvidence(t *testing.T, child *validationDriver, receipt workflow.SliceReceipt, offer workflow.PendingAsk, event workflow.Event) {
	t.Helper()
	var canonical bytes.Buffer
	enc := json.NewEncoder(&canonical)
	enc.SetEscapeHTML(false)
	enc.SetIndent("", "  ")
	if err := enc.Encode(offer); err != nil {
		t.Fatal(err)
	}
	decisionDigest, err := event.Digest()
	if err != nil {
		t.Fatal(err)
	}
	state := driverState(t, child)
	if _, external := state.Events[offer.RequestID]; external {
		t.Fatal("generated request was manufactured as an external event")
	}
	want := &workflow.SliceRequestIdentity{RequestID: offer.RequestID, EventID: string(event.ID), RequestDigest: fmt.Sprintf("sha256:%x", sha256.Sum256(canonical.Bytes())), DecisionDigest: decisionDigest, Revision: state.Decisions[offer.RequestID].Revision}
	if !reflect.DeepEqual(receipt.Receipt.LastRequest, want) {
		t.Fatalf("frozen request evidence = %+v, want %+v", receipt.Receipt.LastRequest, want)
	}
}

func TestSliceReceiptBindsTheAuthorizedGeneratedRequest(t *testing.T) {
	requireEndToEnd(t)
	t.Parallel()
	child, offer, event := promotedSliceWithAuthorizedRecovery(t, "all", OwnerBinding{})
	child.drive()
	assertSliceRequestEvidence(t, child, readSliceReceipt(t, child), offer, event)
}

func assertNoSuccessfulSliceReceipt(t *testing.T, child *validationDriver) {
	t.Helper()
	if state := driverState(t, child); state.SliceReceipt != nil || state.Phase == workflow.PhaseSliceReady {
		t.Fatal("waiting/rejected child froze a successful checkpoint")
	}
	if _, err := os.Stat(filepath.Join(child.f.stateDir, "slice-receipt.json")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("waiting/rejected child published receipt: %v", err)
	}
}

func TestSliceCheckpointRequiresAllDeliveryFacts(t *testing.T) {
	requireEndToEnd(t)
	t.Parallel()
	t.Run("selected gate missing", func(t *testing.T) {
		t.Parallel()
		child := reviewReadySlice(t, "all", OwnerBinding{})
		id, input := child.gateAction("quality")
		child.business(id, workflow.ValidationResult{Binding: input.Binding, Status: "PASS"})
		if _, err := child.f.PrepareCandidate(""); err == nil {
			t.Fatal("promotion admitted while security gate is missing")
		}
		state := driverState(t, child)
		if err := child.f.engine.CheckpointSlice(state.Validation.Candidate.Identity, state.Validation.Candidate.Digest, nil, "", runstate.Observation{}); err == nil {
			t.Fatal("checkpoint admitted missing gate")
		}
		child.drive()
		assertNoSuccessfulSliceReceipt(t, child)
	})
	t.Run("promotion missing", func(t *testing.T) {
		t.Parallel()
		child := reviewReadySlice(t, "selected", OwnerBinding{})
		recordSliceGateResults(t, child)
		state := driverState(t, child)
		if err := child.f.engine.CheckpointSlice(state.Validation.Candidate.Identity, state.Validation.Candidate.Digest, nil, "", runstate.Observation{}); err == nil {
			t.Fatal("checkpoint admitted unbound promotion")
		}
		assertNoSuccessfulSliceReceipt(t, child)
	})
	for _, kind := range []string{"dirty", "drift", "tree", "barrier", "abort", "independent-seal"} {
		t.Run(kind, func(t *testing.T) {
			t.Parallel()
			child := promotedSlice(t, "all", OwnerBinding{})
			state := driverState(t, child)
			var err error
			switch kind {
			case "dirty":
				if err := os.WriteFile(filepath.Join(child.f.vcs.Root(), "unsubmitted.go"), []byte("package main\n"), 0o600); err != nil {
					t.Fatal(err)
				}
				_, err = child.f.Drive()
			case "drift":
				snapshotCommitOne(t, child.f.vcs.Root(), "different delivery")
				_, err = child.f.Drive()
			case "tree":
				err = child.f.engine.CheckpointSlice(state.PromotedSnapshot, strings.Repeat("1", 40), nil, "", runstate.Observation{})
			case "barrier":
				parent, e := testDependencies().Open(child.f.root, state.SliceChild.MasterRunID)
				if e != nil {
					t.Fatal(e)
				}
				request := testkit.RequestEvent("parent-checkpoint-barrier", workflow.ControlRequestRequirementChange, workflow.AskOption{ID: "proceed", Label: "Revise"}, workflow.AskOption{ID: "abort", Label: "Keep"})
				if _, _, e := submitDirectUser(t, parent, request); e != nil {
					t.Fatal(e)
				}
				child.drive()
				err = child.f.engine.CheckpointSlice(state.PromotedSnapshot, state.PromotedDigest, nil, "", runstate.Observation{})
				child.drive()
			case "abort":
				child.run = decideAbort(t, child.f)
				err = child.f.engine.CheckpointSlice(state.PromotedSnapshot, state.PromotedDigest, nil, "", runstate.Observation{})
			case "independent-seal":
				err = child.f.engine.SealTerminal(state.PromotedSnapshot, runstate.Observation{})
			}
			if err == nil {
				t.Fatalf("%s was accepted", kind)
			}
			assertNoSuccessfulSliceReceipt(t, child)
		})
	}
}

func TestSliceCheckpointPreservesUnavailableOwner(t *testing.T) {
	requireEndToEnd(t)
	t.Parallel()
	path := filepath.Join(t.TempDir(), "missing.jsonl")
	child := promotedSlice(t, "selected", OwnerBinding{Session: "fixture-controller", Transcript: path, Provider: meteredProvider})
	child.drive()
	r := readSliceReceipt(t, child).Receipt
	if r.Cost.Owner == nil || *r.Cost.Owner != (workflow.OwnerCost{Source: workflow.CostUnavailable, Reason: "owner baseline is unavailable"}) || r.OwnerTranscript != path || r.OwnerStartedAt == "" || r.OwnerEndedAt == "" {
		t.Fatalf("unavailable owner was fabricated or dropped: %+v", r)
	}
}

func TestConcurrentSliceCheckpointFreezesOwnerOnce(t *testing.T) {
	requireEndToEnd(t)
	t.Parallel()
	path := filepath.Join(t.TempDir(), "owner.jsonl")
	writeTranscript(t, path, []string{intervalBaseLine})
	child, offer, event := promotedSliceWithAuthorizedRecovery(t, "all", OwnerBinding{Session: "fixture-controller", Transcript: path, Provider: meteredProvider})
	writeTranscript(t, path, []string{intervalBaseLine, intervalDuringLine})
	if _, _, err := child.f.engine.Drive(runstate.Observation{}); err != nil {
		t.Fatal(err)
	}
	before, err := child.f.engine.Load()
	if err != nil {
		t.Fatal(err)
	}
	var writers []*Application
	for i := 0; i < 3; i++ {
		f, err := testDependencies().Open(child.f.root, child.f.runID)
		if err != nil {
			t.Fatal(err)
		}
		writers = append(writers, f)
	}
	var wg sync.WaitGroup
	errs := make(chan error, len(writers))
	for _, writer := range writers {
		wg.Add(1)
		go func(f *Application) { defer wg.Done(); _, err := f.Drive(); errs <- err }(writer)
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		if err != nil {
			t.Fatal(err)
		}
	}
	after, err := child.f.engine.Load()
	if err != nil {
		t.Fatal(err)
	}
	if after.Revision != before.Revision+1 || after.State.Cost.Owner == nil || after.State.Cost.TotalInputTokens != before.State.Cost.TotalInputTokens+17 || after.State.Cost.OutputTokens != before.State.Cost.OutputTokens+8 {
		t.Fatalf("concurrent checkpoint did not freeze exactly once: before=%d after=%d cost=%+v", before.Revision, after.Revision, after.State.Cost)
	}
	assertSliceRequestEvidence(t, child, readSliceReceipt(t, child), offer, event)
}

func TestSliceChildPromotionReachesRecoverableCheckpoint(t *testing.T) {
	requireEndToEnd(t)
	t.Parallel()
	for _, mode := range []string{"all", "selected"} {
		t.Run(mode, func(t *testing.T) {
			child := promotedSlice(t, mode, OwnerBinding{})
			before := driverState(t, child)
			wave := before.Validation.Waves[len(before.Validation.Waves)-1]
			var lastID string
			var lastRevision uint64
			for id, event := range before.Events {
				if event.Acceptance.Revision > lastRevision {
					lastID, lastRevision = id, event.Acceptance.Revision
				}
			}
			child.drive()
			state := driverState(t, child)
			if state.Phase != workflow.PhaseSliceReady || child.run.Status != "SLICE_READY" {
				t.Fatalf("child completed independently: phase=%s status=%s", state.Phase, child.run.Status)
			}
			if child.run.Next.Kind != workflow.KindWait || child.run.Next.Wait.Reason != workflow.WaitDependencies || child.run.SummaryPath != "" {
				t.Fatalf("checkpoint boundary = %+v", child.run)
			}
			receipt := readSliceReceipt(t, child)
			r := receipt.Receipt
			if len(r.DevelopmentChecks) == 0 {
				t.Fatal("slice checkpoint omitted its bound development calls")
			}
			for _, checks := range r.DevelopmentChecks {
				for _, check := range checks {
					if check.Command == "" {
						t.Fatal("slice checkpoint retained an unbound verification goal", check)
					}
					if check.Purpose == plan.CheckFullBuild || check.Purpose == plan.CheckFullTests {
						intent := developmentCheckIntent(t, child.f, before, "", check.ID, check.Command)
						var parameters workflow.CheckParameters
						if err := decodeNativeParams(intent, &parameters); err != nil || parameters.Check != check || before.HostActionReceipts[intent.ActionID].Status != workflow.HostActionStatusExecuted {
							t.Fatal("slice checkpoint call differs from its actual execution", check, err)
						}
					}
				}
			}
			tree, err := child.git.TreeDigest(before.PromotedSnapshot)
			if err != nil {
				t.Fatal(err)
			}
			parent, err := testDependencies().Open(child.f.root, before.SliceChild.MasterRunID)
			if err != nil {
				t.Fatal(err)
			}
			membership, err := parent.engine.Load()
			if err != nil {
				t.Fatal(err)
			}
			assigned := membership.State.SliceChildren[before.SliceChild.SliceID]
			if assigned == "" || assigned != child.f.runID || r.Status != workflow.PhaseSliceReady || r.ChildRunID != assigned || r.MasterRunID != before.SliceChild.MasterRunID || r.SliceID != before.SliceChild.SliceID || r.Envelope != child.f.envelope || r.Snapshot != before.PromotedSnapshot || r.Tree != tree || r.Digest != tree || r.RequirementRevision != child.revision || !reflect.DeepEqual(r.Topology, *before.Topology) || !r.RouteConfirmed || !reflect.DeepEqual(r.SelectedGates, before.SelectedGates) {
				t.Fatalf("receipt bindings = %+v", r)
			}
			if content, err := (vcs.ExecRunner{}).Run(child.f.vcs.Root(), "git", "show", r.Snapshot+":app_test.go"); err != nil || content != "package main" {
				t.Fatalf("final native identity lost developer tests: content=%q error=%v", content, err)
			}
			v := r.Validation
			if v.WaveID != wave.ID || v.Status != "COMPLETE" || v.RequirementRevision != child.revision || v.Generation != wave.Generation || v.RouteDigest != wave.RouteDigest || v.ExpectedDigest != wave.ExpectedDigest || v.Candidate != wave.Candidate || v.Scope != wave.Scope || len(v.Results) != len(before.SelectedGates)+1 {
				t.Fatalf("final wave receipt = %+v", v)
			}
			for _, result := range v.Results {
				if result.Target.Kind == "CHECK" {
					if result.Target.Status != "PASS" || !reflect.DeepEqual(result.Target, *wave.Targets[result.Target.Task.String()]) {
						t.Fatalf("complete checks do not bind the final wave: %+v", result.Target)
					}
					continue
				}
				if result.Target.Kind != "GATE" || result.Target.Status != "PASS" || !reflect.DeepEqual(result.Target, *wave.Targets[result.Target.Task.String()]) || !reflect.DeepEqual(result.Result, before.Results[result.Target.ResultAction]) || result.Result.Validation == nil || result.Result.Validation.Binding.WaveID != wave.ID {
					t.Fatalf("gate evidence does not bind the final wave: %+v", result)
				}
			}
			if r.SelectedQA == nil || len(r.SelectedQA) != 0 || r.ApprovedCases == nil || len(r.ApprovedCases) != 0 || !reflect.DeepEqual(r.Cost, before.Cost) || r.OwnerTranscript != "" || r.OwnerStartedAt != "" || r.OwnerEndedAt != "" {
				t.Fatalf("QA-free and cost facts = %+v", r)
			}
			lastEvent := before.Events[lastID]
			if lastID == "" || r.LastEvent == nil || r.LastEvent.EventID != lastID || r.LastEvent.RequestID != lastEvent.Acceptance.RequestID || r.LastEvent.Digest != lastEvent.Digest || r.LastEvent.Revision != lastEvent.Acceptance.Revision {
				t.Fatalf("last event identity = %+v, want %s / %+v", r.LastEvent, lastID, lastEvent)
			}
			var latest workflow.RecordedDecision
			for _, candidate := range before.Decisions {
				if _, local := before.Events[candidate.EventID]; local && candidate.Revision > latest.Revision {
					latest = candidate
				}
			}
			var wantRequest *workflow.SliceRequestIdentity
			if latest.RequestID != "" {
				request, hasRequest := before.Events[latest.RequestID]
				decision, hasDecision := before.Events[latest.EventID]
				if !hasRequest || !hasDecision || request.Digest == "" || decision.Digest == "" {
					t.Fatal("slice receipt lost its actual last local request", latest, request, decision)
				}
				wantRequest = &workflow.SliceRequestIdentity{RequestID: latest.RequestID, EventID: latest.EventID, RequestDigest: request.Digest, DecisionDigest: decision.Digest, Revision: latest.Revision}
			}
			if !reflect.DeepEqual(r.LastRequest, wantRequest) {
				t.Fatalf("last request identity = %+v, want %+v", r.LastRequest, wantRequest)
			}
			if state.Phase != workflow.PhaseSliceReady || state.RunID != assigned || state.IntakeReceipt == nil || state.Validation == nil || len(state.Results) == 0 || len(state.DispatchBindings) == 0 || state.SliceReceipt == nil || !reflect.DeepEqual(child.run.SliceReceipt, state.SliceReceipt) {
				t.Fatal("checkpoint discarded recovery evidence or query receipt")
			}
			for _, name := range []string{"terminal-summary.json", terminalIntentName} {
				if _, err := os.Stat(filepath.Join(child.f.stateDir, name)); !errors.Is(err, os.ErrNotExist) {
					t.Fatalf("child has terminal artifact %s: %v", name, err)
				}
			}
		})
	}
}

func readSliceReceipt(t *testing.T, child *validationDriver) workflow.SliceReceipt {
	t.Helper()
	data, err := os.ReadFile(filepath.Join(child.f.stateDir, "slice-receipt.json"))
	if err != nil {
		t.Fatal(err)
	}
	var receipt workflow.SliceReceipt
	if err := json.Unmarshal(data, &receipt); err != nil {
		t.Fatal(err)
	}
	if receipt.Digest != receipt.Receipt.CanonicalDigest() || !reflect.DeepEqual(&receipt, driverState(t, child).SliceReceipt) {
		t.Fatalf("sidecar is not the state-owned receipt: %s", data)
	}
	return receipt
}

func TestSliceReceiptRemainsFrozenAcrossReplayAndLaterCommits(t *testing.T) {
	requireEndToEnd(t)
	t.Parallel()
	path := filepath.Join(t.TempDir(), "owner.jsonl")
	writeTranscript(t, path, []string{intervalBaseLine})
	child, offer, event := promotedSliceWithAuthorizedRecovery(t, "all", OwnerBinding{Session: "fixture-controller", Transcript: path, Provider: meteredProvider})
	writeTranscript(t, path, []string{intervalBaseLine, intervalDuringLine})
	child.drive()
	receipt := readSliceReceipt(t, child)
	assertSliceRequestEvidence(t, child, receipt, offer, event)
	if receipt.Receipt.Cost.Owner == nil || *receipt.Receipt.Cost.Owner != (workflow.OwnerCost{Source: workflow.CostTranscript, TotalInputTokens: 17, InputCacheHitTokens: 2, InputCacheMissTokens: 15, OutputTokens: 8}) || receipt.Receipt.OwnerTranscript != path || receipt.Receipt.OwnerStartedAt == "" || receipt.Receipt.OwnerEndedAt == "" {
		t.Fatalf("owner receipt = %+v", receipt.Receipt)
	}
	stateBytes, err := os.ReadFile(filepath.Join(child.f.stateDir, "state.json"))
	if err != nil {
		t.Fatal(err)
	}
	bytesBefore, err := os.ReadFile(filepath.Join(child.f.stateDir, "slice-receipt.json"))
	if err != nil {
		t.Fatal(err)
	}
	snapshotCommitOne(t, child.f.vcs.Root(), "later authorized work")
	writeTranscript(t, path, []string{intervalBaseLine, intervalDuringLine, intervalLaterLine})
	child.reopen()
	for i := 0; i < 2; i++ {
		child.drive()
	}
	if _, err := child.f.PrepareCandidate("another candidate"); err == nil {
		t.Fatal("checkpoint allowed a second candidate promotion")
	}
	bytesAfter, _ := os.ReadFile(filepath.Join(child.f.stateDir, "slice-receipt.json"))
	stateAfter, _ := os.ReadFile(filepath.Join(child.f.stateDir, "state.json"))
	if !bytes.Equal(bytesBefore, bytesAfter) || !bytes.Equal(stateBytes, stateAfter) || !reflect.DeepEqual(readSliceReceipt(t, child), receipt) {
		t.Fatal("replay changed frozen identity, cost, endpoint or state")
	}
	for _, query := range []func() (Run, error){child.f.Show} {
		run, err := query()
		if err != nil || run.Status != "SLICE_READY" || !reflect.DeepEqual(run.SliceReceipt, &receipt) {
			t.Fatalf("checkpoint query = %+v, %v", run, err)
		}
	}
	next, err := child.f.Next()
	if err != nil || next.Kind != workflow.KindWait {
		t.Fatalf("checkpoint next = %+v, %v", next, err)
	}
	// The state-owned endpoint is already closed before sidecar discovery.
	if err := os.Remove(filepath.Join(child.f.stateDir, "slice-receipt.json")); err != nil {
		t.Fatal(err)
	}
	later := startIntervalRun(t, child.f.root, "later-owner", path)
	writeTranscript(t, path, []string{intervalBaseLine, intervalDuringLine, intervalLaterLine, `{"type":"assistant","uuid":"last","message":{"id":"msg-last","usage":{"input_tokens":5,"cache_read_input_tokens":1,"output_tokens":2}}}`})
	laterRun, err := later.Show()
	if err != nil {
		t.Fatal(err)
	}
	abortRun(t, &validationDriver{t: t, f: later, run: laterRun})
	laterRun, err = later.Drive()
	if err != nil {
		t.Fatal(err)
	}
	if laterRun.Cost == nil || laterRun.Cost.Owner == nil || *laterRun.Cost.Owner != (workflow.OwnerCost{Source: workflow.CostTranscript, TotalInputTokens: 6, InputCacheHitTokens: 1, InputCacheMissTokens: 5, OutputTokens: 2}) {
		t.Fatalf("closed child interval overlaps later owner: %+v", laterRun.Cost.Owner)
	}
	child.drive()
	if !reflect.DeepEqual(readSliceReceipt(t, child), receipt) {
		t.Fatal("missing sidecar caused remeasurement")
	}
}

func TestSliceCheckpointRecoveryUsesTheSameFrozenReceipt(t *testing.T) {
	requireEndToEnd(t)
	t.Parallel()
	for _, point := range []persistence.FaultPoint{persistence.FaultIntentBefore, persistence.FaultExecuteAfter, persistence.FaultCommitResponseLost} {
		t.Run(string(point), func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "owner.jsonl")
			writeTranscript(t, path, []string{intervalBaseLine})
			child, offer, event := promotedSliceWithAuthorizedRecovery(t, "selected", OwnerBinding{Session: "fixture-controller", Transcript: path, Provider: meteredProvider})
			writeTranscript(t, path, []string{intervalBaseLine, intervalDuringLine})
			// Settle the engine's internal frontier before injecting the checkpoint transaction.
			if _, _, err := child.f.engine.Drive(runstate.Observation{}); err != nil {
				t.Fatal(err)
			}
			store, err := persistence.NewStore(child.f.stateDir, runPersistenceConfig(persistence.Config{PackageDigest: child.f.envelope.PackageDigest, DefinitionSource: child.f.envelope.DefinitionSource, InstalledTargetIdentity: child.f.envelope.InstalledTargetIdentity, AcquireAdmission: child.f.admission.acquire, FaultInjector: func(at persistence.FaultPoint) error {
				if at == point {
					return &persistence.InjectedCrashError{Point: at}
				}
				return nil
			}}))
			if err != nil {
				t.Fatal(err)
			}
			engineConfiguration := workflow.Config{}
			engineConfiguration.Definition = child.f.definition
			engineConfiguration.Registry = definition.WorkflowRegistry()
			engineConfiguration.Capacity = 16
			eng, err := runstate.New(store, engineConfiguration, testDependencies().runSources(child.f.root, child.f.admission, child.f.runtimeFiles))
			if err != nil {
				t.Fatal(err)
			}
			child.f.store, child.f.engine = store, eng
			if _, err := child.f.Drive(); err == nil {
				t.Fatal("checkpoint fault did not interrupt")
			}
			if _, err := os.Stat(filepath.Join(child.f.stateDir, "slice-receipt.json")); !errors.Is(err, os.ErrNotExist) {
				t.Fatalf("sidecar published across interruption: %v", err)
			}
			var frozen *workflow.SliceReceipt
			if point != persistence.FaultIntentBefore {
				frozen = driverState(t, child).SliceReceipt
				if frozen == nil {
					t.Fatal("post-commit interruption lost checkpoint")
				}
				if frozen.Receipt.Cost.Owner == nil || frozen.Receipt.Cost.Owner.TotalInputTokens != 17 || frozen.Receipt.OwnerEndedAt == "" {
					t.Fatal("post-commit interruption split receipt, owner cost or endpoint")
				}
				writeTranscript(t, path, []string{intervalBaseLine, intervalDuringLine, intervalLaterLine})
				snapshotCommitOne(t, child.f.vcs.Root(), "later work after checkpoint commit")
			} else if driverState(t, child).Cost.Owner != nil {
				t.Fatal("failed checkpoint committed owner separately")
			}
			child.reopen()
			child.drive()
			receipt := readSliceReceipt(t, child)
			assertSliceRequestEvidence(t, child, receipt, offer, event)
			if frozen != nil && !reflect.DeepEqual(&receipt, frozen) {
				t.Fatal("recovery replaced the committed receipt")
			}
			if child.run.Status != "SLICE_READY" || receipt.Receipt.Cost.Owner == nil || receipt.Receipt.Cost.Owner.TotalInputTokens != 17 {
				t.Fatalf("recovered checkpoint = %+v", child.run)
			}
			child.drive()
		})
	}
}
