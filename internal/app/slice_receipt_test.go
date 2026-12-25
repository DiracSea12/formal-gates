package app

import (
	"bytes"
	"cmp"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"sync"
	"testing"

	"formal-gates/internal/app/runstate"
	"formal-gates/internal/engine/definition"
	"formal-gates/internal/engine/persistence"
	developmentplan "formal-gates/internal/engine/plan"
	"formal-gates/internal/engine/review"
	"formal-gates/internal/engine/vcs"
	"formal-gates/internal/engine/workflow"
	"formal-gates/internal/host"
	"formal-gates/internal/settings"
)

func receiptMaster(t *testing.T, owner ...OwnerBinding) *validationDriver {
	t.Helper()
	root := t.TempDir()
	base := snapshotRepoCommits(t, root)[0]
	d := startValidationDriverAtVCS(t, root, meteredProvider, nil, base, nil)
	saveVerificationRoute(t, d, "blackbox", "quality", "security")
	meterReceiptDispatches(d, 3, 9, 4)
	passPreDevelopmentReviews(t, d, splitCommandPlan())

	if len(owner) == 0 {
		d.adoptPlan()
	} else {
		adoptPlanBeforeChildren(t, d)
		child, _, err := createdSliceFacade(t, d.f, "lane-core", owner[0])
		if err != nil {
			t.Fatal(err)
		}
		bound, err := child.engine.Load()
		if err != nil || bound.State.RunID != child.runID || bound.State.OwnerSession != owner[0].Session || bound.State.OwnerTranscript != owner[0].Transcript || bound.State.OwnerProvider != owner[0].Provider || bound.State.OwnerStartedAt == "" || bound.State.OwnerBaseline == nil {
			t.Fatal("child creation did not bind its actual owner interval", err)
		}
		if got, want := bound.State.OwnerBaseline.Usage, (workflow.TokenUsage{InputCacheHitTokens: 3, InputCacheMissTokens: 9, OutputTokens: 4}); got != want {
			t.Fatalf("child owner baseline usage = %+v, want %+v", got, want)
		}
	}
	d.drive()
	return d
}

// The metering seam parses one transcript bound to each actual dispatch identity.
func meterReceiptDispatches(d *validationDriver, hit, miss, output int64) {
	d.t.Helper()
	prior := d.f.dependencies.NativeUsageSource
	d.f.dependencies.NativeUsageSource = func(provider, directory string, handle workflow.NativeHandle, request []byte) (string, error) {
		path := filepath.Join(directory, "fixture-usage.jsonl")
		if _, err := os.Stat(path); err == nil {
			return path, nil
		}
		owner, err := d.f.dependencies.openNativeWorkerOwner(directory)
		if err != nil || owner == nil {
			d.t.Fatal("metering source omitted its original application", err)
		}
		if owner.runID != d.f.runID {
			return prior(provider, directory, handle, request)
		}
		snapshot, err := owner.engine.Load()
		if err != nil {
			d.t.Fatal(err)
		}
		state := snapshot.State
		var execution workflow.Execution
		for _, attempt := range state.Attempts {
			for _, candidate := range attempt.Executions {
				if candidate.Directory == directory {
					if attempt.Choice == nil || installProvider(attempt.Choice.Provider) != provider || candidate.ClaimRevision == 0 {
						d.t.Fatal("metering source differs from its issued execution")
					}
					execution = candidate
				}
			}
		}
		if execution.ID == "" {
			d.t.Fatal("metering source omitted its exact execution directory")
		}
		var line string
		switch provider {
		case installProvider(host.Claude):
			line = fmt.Sprintf(`{"type":"assistant","uuid":%q,"message":{"usage":{"input_tokens":%d,"cache_read_input_tokens":%d,"output_tokens":%d}}}`, execution.ID, miss, hit, output)
		case host.Codex:
			line = fmt.Sprintf(`{"type":"token_usage_record","payload":{"response_id":%q,"usage":{"input_tokens":%d,"cached_input_tokens":%d,"output_tokens":%d}}}`, execution.ID, miss+hit, hit, output)
		default:
			d.t.Fatalf("metered fixture requires an original provider parser: %s", provider)
		}
		if err := os.WriteFile(path, []byte(line+"\n"), 0o600); err != nil {
			return "", err
		}
		return path, nil
	}
}

func receiptChild(t *testing.T, master *validationDriver, childID, sliceID string) *validationDriver {
	t.Helper()
	f, run, err := createdSliceFacade(t, master.f, sliceID, OwnerBinding{})
	if err != nil {
		t.Fatal(err)
	}
	d := &validationDriver{t: t, f: f, run: run, revision: master.revision, git: f.vcs, session: master.session}
	meterReceiptDispatches(d, 1, 4, 2)
	catalog, err := gateCatalog(d.f.admission.Target, d.f.root)
	if err != nil {
		t.Fatal(err)
	}
	configuration := workflow.ConfigurationSelection{Configuration: driverState(t, master).AppliedConfiguration()}
	route := developmentplan.RouteDecision{Selected: configuration.SelectedGates(catalog.RouteCandidates())}
	plan, err := driverState(t, master).SliceDevelopmentPlan(sliceID)
	if err != nil || len(plan.Batches) != 1 {
		t.Fatal("receipt child requires its exact single-batch parent contract", err)
	}
	d.confirmSliceRoute(route, plan)
	d.drive()
	id, input := planBatchAction(d, plan.Batches[0].ID)
	author := input.Workspace.Path
	d.git = vcs.New(author, nil)
	path := childID + "_test.go"
	if err := os.WriteFile(filepath.Join(author, path), []byte("package main\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	evidence := batchEvidence(input)
	evidence.Paths = append(evidence.Paths, path)
	d.business(id, workflow.ValidationResult{Binding: input.Binding, Status: "PASS", Development: evidence})
	d.drive()
	return d
}

func promoteReceiptChild(t *testing.T, child *validationDriver) {
	t.Helper()
	completeSliceGates(t, child)
	if promotion := driverState(t, child).CandidatePromotion; promotion == nil || promotion.Final == "" || promotion.FinalDigest == "" {
		t.Fatal("child completion omitted its original native promotion")
	}
}

func publishReceiptChild(t *testing.T, child *validationDriver) workflow.SliceReceipt {
	t.Helper()
	unlock, err := child.f.acquireNativeWindow()
	if err != nil {
		t.Fatal(err)
	}
	err = child.f.checkpointDeliveredInWindow()
	unlock()
	if err != nil {
		t.Fatal(err)
	}
	return readSliceReceipt(t, child)
}

func assertReceiptQualification(t *testing.T, source *workflow.State, receipt workflow.SliceReceipt) {
	t.Helper()
	if source.RunID != receipt.Receipt.ChildRunID || source.SliceChild == nil || source.SliceChild.MasterRunID != receipt.Receipt.MasterRunID || receipt.Digest != receipt.Receipt.CanonicalDigest() {
		t.Fatal("receipt qualification lost its frozen child identity")
	}
	if authority := receipt.Configuration; authority != nil {
		found := false
		for _, applied := range source.AppliedConfigurations {
			found = found || reflect.DeepEqual(applied, *authority)
		}
		if !found || authority.Revision == 0 || authority.Bypassed || !authority.RouteChanged || authority.Preview == nil || authority.Effect == nil || authority.Effect.AppliedRevision < authority.Revision || authority.Effect.PreviewDigest != authority.Preview.CanonicalDigest() {
			t.Fatal("receipt configuration qualification is not an applied fact of its child")
		}
	}
	if authority := receipt.Continuation; authority != nil {
		decision := source.Decisions[authority.Decision.RequestID]
		preview := source.PendingAsks[authority.Decision.RequestID].Continuation
		event := source.Events[authority.Decision.EventID]
		if !reflect.DeepEqual(decision, authority.Decision) || !reflect.DeepEqual(event, authority.Event) || !reflect.DeepEqual(preview, &authority.Preview) || decision.Continuation == nil || decision.Continuation.AppliedRevision < decision.Revision || decision.Continuation.PreviewDigest != authority.Preview.CanonicalDigest() {
			t.Fatal("receipt continuation qualification is not the child's accepted applied control")
		}
	}
}

func assertMasterReceiptProjection(t *testing.T, master *validationDriver, own *workflow.State, receipts ...workflow.SliceReceipt) {
	t.Helper()
	state := driverState(t, master)
	want := &workflow.RunCost{}
	if own.Cost != nil {
		data, _ := json.Marshal(own.Cost)
		if err := json.Unmarshal(data, want); err != nil {
			t.Fatal(err)
		}
	}
	if len(state.SliceReceipts) != len(receipts) {
		t.Fatalf("accepted children = %d, want %d", len(state.SliceReceipts), len(receipts))
	}
	for _, receipt := range receipts {
		r := receipt.Receipt
		if !reflect.DeepEqual(state.SliceReceipts[r.ChildRunID], receipt) || len(r.SelectedQA) != 0 || r.SelectedQA == nil || len(r.ApprovedCases) != 0 || r.ApprovedCases == nil {
			t.Fatalf("master lost child identity/cases payload: %+v", state.SliceReceipts)
		}
		for id, entry := range r.Cost.Dispatches {
			key := r.ChildRunID + "/" + id
			if !reflect.DeepEqual(state.Cost.Dispatches[key], entry) {
				t.Fatalf("namespaced source %s changed", key)
			}
			want.TotalInputTokens += entry.TotalInputTokens
			want.InputCacheHitTokens += entry.InputCacheHitTokens
			want.InputCacheMissTokens += entry.InputCacheMissTokens
			want.OutputTokens += entry.OutputTokens
			if want.Dispatches == nil {
				want.Dispatches = map[string]workflow.DispatchCost{}
			}
			want.Dispatches[key] = entry
		}
		if r.Cost.Owner != nil {
			want.TotalInputTokens += r.Cost.Owner.TotalInputTokens
			want.InputCacheHitTokens += r.Cost.Owner.InputCacheHitTokens
			want.InputCacheMissTokens += r.Cost.Owner.InputCacheMissTokens
			want.OutputTokens += r.Cost.Owner.OutputTokens
		}
	}
	if !reflect.DeepEqual(state.Cost, want) || !reflect.DeepEqual(state.Attempts, own.Attempts) || !reflect.DeepEqual(state.DispatchBindings, own.DispatchBindings) {
		t.Fatalf("master cost/own dispatch facts changed: costEqual=%t attemptsEqual=%t bindingsEqual=%t cost=%+v want=%+v", reflect.DeepEqual(state.Cost, want), reflect.DeepEqual(state.Attempts, own.Attempts), reflect.DeepEqual(state.DispatchBindings, own.DispatchBindings), state.Cost, want)
	}
	data, err := os.ReadFile(filepath.Join(master.f.stateDir, "state.json"))
	if err != nil {
		t.Fatal(err)
	}
	var stored struct {
		persistence.Envelope
		Content workflow.State `json:"content"`
	}
	if err := json.Unmarshal(data, &stored); err != nil || stored.Envelope != master.f.envelope || !reflect.DeepEqual(stored.Content.SliceReceipts, state.SliceReceipts) || !reflect.DeepEqual(stored.Content.Cost, want) {
		t.Fatalf("durable envelope/content differs: error=%v data=%s", err, data)
	}
	if state.Guard.UsedRequests != own.Guard.UsedRequests || state.Guard.UsedRetries != own.Guard.UsedRetries || state.Guard.TokenCapStatus != own.Guard.TokenCapStatus || state.Guard.TokenCapMax != own.Guard.TokenCapMax || state.Guard.TokenCapDispatch != own.Guard.TokenCapDispatch || !reflect.DeepEqual(state.EndedAttempts(), own.EndedAttempts()) {
		t.Fatal("imported dispatch changed the master's actual issued or billed work")
	}
	assertReceiptGuardBasis(t, master, state, receipts)
	for _, query := range []func() (Run, error){master.f.Show} {
		run, err := query()
		if err != nil || run.Status != "ACTIVE" || run.Next.Kind == workflow.KindComplete || !reflect.DeepEqual(run.SliceReceipts, state.SliceReceipts) || !reflect.DeepEqual(run.SliceChildren, state.SliceChildren) {
			t.Fatalf("master query = %+v, %v", run, err)
		}
	}
	if next, err := master.f.Next(); err != nil || next.Kind == workflow.KindComplete {
		t.Fatalf("master next crossed the integration boundary: %+v, %v", next, err)
	}
	after, err := os.ReadFile(filepath.Join(master.f.stateDir, "state.json"))
	if err != nil || !bytes.Equal(data, after) {
		t.Fatal("read-only master queries mutated durable state")
	}
}

func TestMasterReceiptAcceptancePreservesCostsAcrossConcurrencyAndReplay(t *testing.T) {
	requireEndToEnd(t)
	t.Parallel()
	path := filepath.Join(t.TempDir(), "core-owner.jsonl")
	writeTranscript(t, path, []string{intervalBaseLine})
	master := receiptMaster(t, OwnerBinding{Session: "fixture-controller", Transcript: path, Provider: meteredProvider})
	own := driverState(t, master)
	core := receiptChild(t, master, "core", "lane-core")
	ownerStartedAt := driverState(t, core).OwnerStartedAt
	writeTranscript(t, path, []string{intervalBaseLine, intervalDuringLine})
	promoteReceiptChild(t, core)
	first := publishReceiptChild(t, core)
	if first.Receipt.OwnerTranscript != path || first.Receipt.OwnerStartedAt != ownerStartedAt || ownerStartedAt == "" {
		t.Fatal("child receipt lost the bound owner transcript or interval start")
	}
	if first.Receipt.Cost.Owner == nil || *first.Receipt.Cost.Owner != (workflow.OwnerCost{Source: workflow.CostTranscript, TotalInputTokens: 17, InputCacheHitTokens: 2, InputCacheMissTokens: 15, OutputTokens: 8}) {
		t.Fatalf("owner fixture does not have the known transcript interval: %+v", first.Receipt.Cost.Owner)
	}
	for _, entry := range first.Receipt.Cost.Dispatches {
		if entry.Source != workflow.CostTranscript || entry.InputCacheHitTokens != 1 || entry.InputCacheMissTokens != 4 || entry.TotalInputTokens != 5 || entry.OutputTokens != 2 {
			t.Fatalf("child dispatch differs from its known transcript: %+v", entry)
		}
	}
	tooling := receiptChild(t, master, "tooling", "lane-tooling")
	tooling.reopen()
	priorSource := tooling.f.dependencies.NativeUsageSource
	tooling.f.dependencies.NativeUsageSource = func(provider, directory string, handle workflow.NativeHandle, request []byte) (string, error) {
		owner, err := tooling.f.dependencies.openNativeWorkerOwner(directory)
		if err != nil {
			return "", err
		}
		if owner.runID == tooling.f.runID {
			path := filepath.Join(directory, "fixture-usage.jsonl")
			if _, err := os.Stat(path); err == nil {
				return path, nil
			}
			return filepath.Join(directory, "missing-native-usage.jsonl"), nil
		}
		return priorSource(provider, directory, handle, request)
	}
	promoteReceiptChild(t, tooling)
	second := publishReceiptChild(t, tooling)
	unavailable := false
	for _, entry := range second.Receipt.Cost.Dispatches {
		if entry.Source == workflow.CostUnavailable {
			unavailable = true
			if entry.TotalInputTokens != 0 || entry.InputCacheHitTokens != 0 || entry.InputCacheMissTokens != 0 || entry.OutputTokens != 0 {
				t.Fatal("unavailable dispatch received fabricated usage")
			}
		}
	}
	owner := second.Receipt.Cost.Owner
	if !unavailable || owner == nil || owner.Source != workflow.CostUnavailable || owner.TotalInputTokens != 0 || owner.InputCacheHitTokens != 0 || owner.InputCacheMissTokens != 0 || owner.OutputTokens != 0 || second.Receipt.OwnerTranscript != "" || second.Receipt.OwnerStartedAt != "" || second.Receipt.OwnerEndedAt != "" {
		t.Fatal("missing child transcript/owner did not retain its actual availability")
	}
	var wg sync.WaitGroup
	errs := make(chan error, 3)
	for _, receipt := range []workflow.SliceReceipt{first, first, second} {
		wg.Add(1)
		go func(r workflow.SliceReceipt) {
			defer wg.Done()
			errs <- master.f.acceptSliceReceipt(r)
		}(receipt)
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		if err != nil {
			t.Fatal(err)
		}
	}
	assertMasterReceiptProjection(t, master, own, first, second)
	errs = make(chan error, 3)
	for _, f := range []*Application{core.f, tooling.f, master.f} {
		wg.Add(1)
		go func(f *Application) {
			defer wg.Done()
			_, err := f.Drive()
			errs <- err
		}(f)
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		if err != nil {
			t.Fatal(err)
		}
	}
	assertMasterReceiptProjection(t, master, own, first, second)
	state := driverState(t, master)
	if state.Validation.Candidate != nil || !reflect.DeepEqual(state.PendingActions(), own.PendingActions()) {
		t.Fatal("native integration advanced the pending merge design")
	}
	var completed []workflow.ReconciledEffect
	for _, effect := range state.ReconciledEffects {
		if effect.Intent == nil || effect.AdapterOperation != "op.candidate" {
			continue
		}
		raw, err := json.Marshal(effect.Intent.Adapter.Params)
		if err != nil {
			t.Fatal(err)
		}
		var input workflow.CandidateParameters
		if err := json.Unmarshal(raw, &input); err != nil {
			t.Fatal(err)
		}
		if input.Stage == "MERGE_FINISH" {
			completed = append(completed, effect)
		}
	}
	slices.SortFunc(completed, func(a, b workflow.ReconciledEffect) int { return cmp.Compare(a.Intent.Revision, b.Intent.Revision) })
	if len(completed) != len(state.Topology.Slices) {
		t.Fatalf("completed integrations=%d, want %d", len(completed), len(state.Topology.Slices))
	}
	prefix := state.ChildCreation.Source
	for i, effect := range completed {
		intent := effect.Intent
		raw, err := json.Marshal(intent.Adapter.Params)
		if err != nil {
			t.Fatal(err)
		}
		var input workflow.CandidateParameters
		if err := json.Unmarshal(raw, &input); err != nil {
			t.Fatal(err)
		}
		sliceID := state.Topology.Slices[i]
		child := state.SliceReceipts[state.SliceChildren[sliceID]]
		binding := input.Integration
		if binding == nil || binding.SliceID != sliceID || binding.ChildRunID != child.Receipt.ChildRunID || binding.ChildReceiptDigest != child.Digest || binding.Incoming != child.Receipt.Snapshot || binding.IncomingTree != child.Receipt.Tree || input.Base != prefix {
			t.Fatal("integration lost its topology order or original child receipt", input)
		}
		start := state.ReconciledEffects[binding.StartAction]
		if start.Intent == nil || start.Status != "FULFILLED" || start.Intent.Revision >= intent.Revision {
			t.Fatal("integration finish lost its preceding native start", binding)
		}
		receipt := state.HostActionReceipts[intent.ActionID]
		if effect.Status != "FULFILLED" || receipt.Status != workflow.HostActionStatusExecuted || receipt.AdapterEvidence == nil || receipt.PayloadDigest != intent.PayloadDigest {
			t.Fatal("integration completion lost its original typed receipt", receipt)
		}
		raw, err = json.Marshal(receipt.AdapterEvidence.Values)
		if err != nil {
			t.Fatal(err)
		}
		var proof workflow.CandidateEvidence
		if err := json.Unmarshal(raw, &proof); err != nil {
			t.Fatal(err)
		}
		resource := state.NativeResources[input.WorkspaceID]
		native := vcs.New(resource.Path, nil)
		if resource.Role != "merge" || resource.Owner != master.f.runID || proof.WorkspaceID != resource.ID || proof.ParametersDigest != intent.PayloadDigest || proof.Integration == nil || proof.Integration.Incoming != binding.Incoming || proof.Integration.Prefix != prefix || proof.Integration.MergeHead != "" || len(proof.Integration.Conflicts) != 0 {
			t.Fatal("integration proof differs from the original source and merge workspace", proof)
		}
		if err := native.IsAncestorOrEqual(binding.Incoming, proof.Identity); err != nil {
			t.Fatal("integrated native prefix lost its child history", err)
		}
		if digest, err := native.TreeDigest(proof.Identity); err != nil || digest != proof.Digest {
			t.Fatal("integration proof differs from its actual native tree", digest, err)
		}
		prefix = proof.Identity
		if i == len(completed)-1 {
			if current, err := native.Resolve(); err != nil || current != prefix || resource.Identity != prefix {
				t.Fatal("merge workspace does not contain the complete native prefix", current, err)
			}
			for _, path := range []string{"core_test.go", "tooling_test.go"} {
				if body, err := os.ReadFile(filepath.Join(resource.Path, path)); err != nil || string(body) != "package main\n" {
					t.Fatal("integrated workspace lost the child's actual content", path, err)
				}
			}
		}
	}
	// The admitted native prefix is complete; the remaining merge design still waits.
	before, err := os.ReadFile(filepath.Join(master.f.stateDir, "state.json"))
	if err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 2; i++ {
		core.reopen()
		core.drive()
		master.reopen()
		master.drive()
	}
	after, err := os.ReadFile(filepath.Join(master.f.stateDir, "state.json"))
	state = driverState(t, master)
	if err != nil || !bytes.Equal(before, after) || state.Validation.Candidate != nil || !reflect.DeepEqual(state.PendingActions(), own.PendingActions()) {
		t.Fatalf("replay mutated acceptance or advanced the pending merge design: next=%+v", master.run.Next)
	}
	assertMasterReceiptProjection(t, master, own, first, second)
}

func TestMasterWaitsForExactClaimsAndRejectsReceiptConflicts(t *testing.T) {
	requireEndToEnd(t)
	t.Parallel()
	master := receiptMaster(t)
	master.drive()
	if len(driverState(t, master).SliceReceipts) != 0 || master.run.Status != "ACTIVE" {
		t.Fatal("unclaimed slices did not wait")
	}
	child := receiptChild(t, master, "core", "lane-core")
	master.drive()
	if len(driverState(t, master).SliceReceipts) != 0 {
		t.Fatal("unfinished child was accepted")
	}
	master.drive()
	if len(driverState(t, master).SliceReceipts) != 0 {
		t.Fatal("claim without child state fabricated receipt")
	}
	promoteReceiptChild(t, child)
	receipt := publishReceiptChild(t, child)
	for _, field := range []string{"master", "slice", "child", "requirement", "topology", "envelope", "route", "status"} {
		t.Run(field, func(t *testing.T) {
			bad := receipt
			switch field {
			case "master":
				bad.Receipt.MasterRunID = "other-master"
			case "slice":
				bad.Receipt.SliceID = "lane-tooling"
			case "child":
				bad.Receipt.ChildRunID = "other-child"
			case "requirement":
				bad.Receipt.RequirementRevision = "other-revision"
				bad.Receipt.Validation.RequirementRevision = "other-revision"
			case "topology":
				bad.Receipt.Topology.Note = "different confirmed topology"
			case "envelope":
				bad.Receipt.Envelope.PackageDigest = "sha256:other-package"
			case "route":
				bad.Receipt.RouteConfirmed = false
			case "status":
				bad.Receipt.Status = workflow.PhaseTerminal
			}
			bad.Digest = bad.Receipt.CanonicalDigest()
			before, _ := os.ReadFile(filepath.Join(master.f.stateDir, "state.json"))
			if err := master.f.acceptSliceReceipt(bad); err == nil {
				t.Fatal("mismatched receipt was accepted")
			}
			after, _ := os.ReadFile(filepath.Join(master.f.stateDir, "state.json"))
			if !bytes.Equal(before, after) {
				t.Fatal("rejected receipt changed costs or acceptance")
			}
		})
	}
	child.drive()
	master.drive()
	if len(driverState(t, master).SliceReceipts) != 1 {
		t.Fatal("child Drive did not directly deliver its receipt")
	}
	before, _ := os.ReadFile(filepath.Join(master.f.stateDir, "state.json"))
	conflict := receipt
	conflict.Receipt.Snapshot = master.run.BaseSnapshot
	conflict.Digest = conflict.Receipt.CanonicalDigest()
	if err := master.f.acceptSliceReceipt(conflict); err == nil {
		t.Fatal("same child different digest was accepted")
	}
	after, _ := os.ReadFile(filepath.Join(master.f.stateDir, "state.json"))
	next, _ := json.Marshal(master.run.Next)
	if !bytes.Equal(before, after) || !strings.Contains(string(next), "1/2 accepted") || strings.Contains(string(next), "all expected slices") {
		t.Fatal("partial receipts or duplicate child identity became all-ready")
	}
}

func TestMasterReceiptDiscoveryRecoversPublicationAndAcceptance(t *testing.T) {
	requireEndToEnd(t)
	t.Parallel()
	for _, point := range []persistence.FaultPoint{"", persistence.FaultIntentBefore, persistence.FaultExecuteAfter, persistence.FaultCommitResponseLost} {
		t.Run(string(point), func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "owner.jsonl")
			writeTranscript(t, path, []string{intervalBaseLine})
			master := receiptMaster(t, OwnerBinding{Session: "fixture-controller", Transcript: path, Provider: meteredProvider})
			issued := driverState(t, master)
			home, err := os.UserHomeDir()
			if err != nil {
				t.Fatal(err)
			}
			if _, err := settings.EditConfiguration(master.f.root, home, "project", issued.ConfigurationName(), nil, func(configuration *settings.Configuration) error {
				configuration.SetFlowNodeEnabled("product-review", false)
				return nil
			}); err != nil {
				t.Fatal(err)
			}
			master.drive()
			own := driverState(t, master)
			if reflect.DeepEqual(own.FlowSelection, issued.FlowSelection) || !reflect.DeepEqual(own.PendingActions(), issued.PendingActions()) || !reflect.DeepEqual(own.DispatchBindings, issued.DispatchBindings) {
				t.Fatal("a completed-node configuration change did not preserve the original merge design issuance")
			}
			child := receiptChild(t, master, "core", "lane-core")
			writeTranscript(t, path, []string{intervalBaseLine, intervalDuringLine})
			for _, gate := range driverState(t, child).SelectedGates {
				action, input := child.gateAction(gate)
				admitValidationCompletion(t, child, action, workflow.ValidationResult{Binding: input.Binding, Status: "PASS"})
			}
			if _, err := child.f.PrepareCandidate("verified child delivery"); err != nil {
				t.Fatal(err)
			}
			receipt := publishReceiptChild(t, child)
			if err := os.Remove(filepath.Join(child.f.stateDir, "slice-receipt.json")); err != nil {
				t.Fatal(err)
			}
			if point != "" {
				statePath := filepath.Join(master.f.stateDir, "state.json")
				before := readWorkerFile(t, statePath)
				store, err := persistence.NewStore(master.f.stateDir, runPersistenceConfig(persistence.Config{PackageDigest: master.f.envelope.PackageDigest, DefinitionSource: master.f.envelope.DefinitionSource, InstalledTargetIdentity: master.f.envelope.InstalledTargetIdentity, AcquireAdmission: master.f.admission.acquire, FaultInjector: func(at persistence.FaultPoint) error {
					if at == point {
						return &persistence.InjectedCrashError{Point: at}
					}
					return nil
				}}))
				if err != nil {
					t.Fatal(err)
				}
				engineConfiguration := workflow.Config{}
				engineConfiguration.Settings = own.Settings
				engineConfiguration.VCSName = own.VCSName
				engineConfiguration.NativeHandle = own.NativeHandle
				engineConfiguration.NativeRoot = own.NativeRoot
				engineConfiguration.Definition = master.f.definition
				engineConfiguration.Registry = definition.WorkflowRegistry()
				engineConfiguration.Capacity = 16
				eng, err := runstate.New(store, engineConfiguration, testDependencies().runSources(master.f.root, master.f.admission, master.f.runtimeFiles))
				if err != nil {
					t.Fatal(err)
				}
				master.f.store, master.f.engine = store, eng
				// Stop at the master's failed advancement before the consumer can
				// drive the child and hand off its published receipt again.
				if _, err := master.f.advanceLocal(nil); !errors.Is(err, persistence.ErrInjectedCrash) {
					t.Fatal("master acceptance fault did not interrupt", err)
				}
				if point == persistence.FaultIntentBefore {
					if !bytes.Equal(before, readWorkerFile(t, statePath)) {
						t.Fatal("interruption before the intent changed the persisted receipt or cost")
					}
				} else {
					assertMasterReceiptProjection(t, master, own, receipt)
				}
			}
			// Later native work and transcript usage cannot redefine frozen child facts.
			snapshotCommitOne(t, child.f.vcs.Root(), "later authorized work")
			writeTranscript(t, path, []string{intervalBaseLine, intervalDuringLine, intervalLaterLine})
			master.reopen()
			master.drive()
			assertMasterReceiptProjection(t, master, own, receipt)
			if !reflect.DeepEqual(readSliceReceipt(t, child), receipt) {
				t.Fatal("master discovery rewrote published child evidence")
			}
			before, _ := os.ReadFile(filepath.Join(master.f.stateDir, "state.json"))
			master.drive()
			after, _ := os.ReadFile(filepath.Join(master.f.stateDir, "state.json"))
			if !bytes.Equal(before, after) {
				t.Fatal("recovered acceptance was not idempotent")
			}
		})
	}
}

func TestMasterReceiptAcceptsRepairCarryWithoutRewritingEvidence(t *testing.T) {
	requireEndToEnd(t)
	t.Parallel()
	master := receiptMaster(t)
	own := driverState(t, master)
	child := receiptChild(t, master, "core", "lane-core")
	quality, input := child.gateAction("quality")
	child.business(quality, workflow.ValidationResult{Binding: input.Binding, Status: "FAIL", Findings: []review.Finding{{Severity: "P2", Message: "documented output order differs"}}})
	security, input := child.gateAction("security")
	child.business(security, workflow.ValidationResult{Binding: input.Binding, Status: "PASS"})
	wave := child.run.Validation.Waves[0]
	var finding string
	for id := range child.run.Validation.Findings {
		finding = id
	}
	resolveGateFinding(child, finding, wave.ID)
	repair, input := child.action("engine.repair.v7")
	if err := os.WriteFile(filepath.Join(input.Workspace.Path, "app.go"), []byte("package main\nfunc main() {}\n// documented output order\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	child.business(repair, workflow.ValidationResult{Binding: input.Binding, Status: "PASS", Development: &workflow.DevelopmentEvidence{Paths: []string{"app.go"}, Summary: "corrected ordering"}})
	child.drive()
	assertChildRepairHasNoComparisonWorker(t, child)
	current := child.run.Validation.Waves[len(child.run.Validation.Waves)-1]
	child.submit(workflow.Event{Kind: workflow.KindOperatorObservation, Observation: &workflow.OperatorObservationPayload{Subject: current.ID, Validation: &workflow.ValidationObservation{Kind: "GATE_IMPACT", Gate: "security", Decision: "INHERIT", Reason: "The ordering repair leaves the checked security boundaries unchanged"}}})
	child.drive()
	receipt := readSliceReceipt(t, child)
	if body, err := (vcs.ExecRunner{}).RunRaw(child.f.vcs.Root(), "git", nil, "show", receipt.Receipt.Snapshot+":app.go"); err != nil || !bytes.Equal(body, []byte("package main\nfunc main() {}\n// documented output order\n")) {
		t.Fatalf("repair checkpoint lost its actual edited blob: %q (%v)", body, err)
	}
	state := driverState(t, child)
	delivered := state.Validation.Waves[len(state.Validation.Waves)-1]
	assertCompleteChecksCoverCandidate(t, state, delivered)
	if len(receipt.Receipt.Validation.Results) != len(delivered.Targets) {
		t.Fatalf("receipt lists %d of %d duties", len(receipt.Receipt.Validation.Results), len(delivered.Targets))
	}
	for _, result := range receipt.Receipt.Validation.Results {
		if result.Target.Kind == "CHECK" {
			// The repair changed the content, so the complete checks ran on it again.
			if !reflect.DeepEqual(result.Target, *delivered.Targets[result.Target.Task.String()]) {
				t.Fatalf("receipt changed the complete checks: %+v", result)
			}
			continue
		}
		want := security
		if result.Target.Gate == "quality" {
			want = repair
		}
		if result.Target.ResultAction != want || result.Result.ActionID != want || result.Target.Status != "PASS" {
			t.Fatalf("repair/carry identity changed: %+v", result)
		}
	}
	if state.Results[quality].Validation.Status != "FAIL" {
		t.Fatal("raw gate FAIL was rewritten")
	}
	assertMasterReceiptProjection(t, master, own, receipt)
}

func TestMasterReceiptHistorySurvivesRequirementScopeChanges(t *testing.T) {
	requireEndToEnd(t)
	t.Parallel()
	for _, scope := range []string{"requirement", "topology", "route"} {
		t.Run(scope, func(t *testing.T) {
			master := receiptMaster(t)
			child := receiptChild(t, master, "core", "lane-core")
			promoteReceiptChild(t, child)
			child.drive()
			receipt := readSliceReceipt(t, child)
			master.run, _ = master.f.Show()
			before := driverState(t, master)
			document := validationDocument + "\n"
			revision := fmt.Sprintf("sha256:%x", sha256.Sum256([]byte(document)))
			var choices []workflow.RequirementWorkDecision
			for _, item := range master.run.RequirementWork {
				choices = append(choices, workflow.RequirementWorkDecision{Work: item, Disposition: workflow.RequirementWorkCarry, Reason: "retain confirmed work outside the selected context scope"})
			}
			children := requirementChildChoices(t, master)
			for i := range children {
				if children[i].ChildRunID == child.f.runID {
					children[i].ReceiptDisposition = workflow.RequirementWorkRedo
					children[i].CandidateDisposition = workflow.RequirementWorkRedo
				}
			}
			impact := &workflow.RequirementImpact{ChangedItems: []string{"confirmed context"}, TransitiveImpacts: []string{"fresh child validation"}, CarryReasons: []string{"development remains unchanged"}}
			pkg := workflow.RequirementDecisionPackage{Children: children, Impact: impact, CandidateRevision: revision, DeltaDigest: "sha256:formatting", ImpactDigest: "sha256:context", Source: workflow.RequirementSourceUserInitiated, Classification: workflow.RequirementClassificationPreserved, RedoStartReadiness: true, RedoTopology: true, RedoRoute: scope == "route", WorkDecisions: choices}
			event, err := workflow.NewRequirementRequestEvent(master.eventID(), pkg, workflow.AskOption{ID: "proceed", Label: "Confirm revised context"})
			if err != nil {
				t.Fatal(err)
			}
			master.submit(event)
			master.drive()
			if master.run.Next.Kind != workflow.KindAsk || !reflect.DeepEqual(driverState(t, master).SliceReceipts[child.f.runID], receipt) {
				t.Fatal("Phase A discarded or rejected accepted evidence")
			}
			ask := master.run.PendingRequirementAsk
			master.submit(workflow.Event{Kind: workflow.KindDecide, Decide: &workflow.DecidePayload{Request: workflow.RequestID(ask.RequestID), Token: ask.Token, Choice: "proceed", Requirement: &workflow.RequirementDecisionPayload{RequirementDecisionPackage: workflow.RequirementDecisionPackage{CandidateRevision: revision, DeltaDigest: pkg.DeltaDigest, ImpactDigest: pkg.ImpactDigest, Source: pkg.Source, Classification: pkg.Classification, RedoStartReadiness: pkg.RedoStartReadiness, RedoTopology: pkg.RedoTopology, RedoRoute: pkg.RedoRoute, Children: children, Impact: impact, WorkDecisions: choices}, BaseRevision: ask.BaseRevision, Reason: "confirm the current context scope"}}})
			master.reopen()
			master.drive()
			state := driverState(t, master)
			current := state.SliceReceipts[child.f.runID]
			if !reflect.DeepEqual(current.Receipt, receipt.Receipt) || current.Digest != receipt.Digest || !reflect.DeepEqual(state.Cost, before.Cost) || state.SliceReceiptCurrent(receipt) || state.SliceReceiptCurrent(current) || !reflect.DeepEqual(state.Topology, before.Topology) || state.RouteConfirmed {
				t.Fatal("Phase B history was coupled to the superseded current context")
			}
			assertReceiptQualification(t, driverState(t, child), current)
			next, _ := json.Marshal(master.run.Next)
			if strings.Contains(string(next), "all expected slices are ready") {
				t.Fatal("historical receipt qualified as current ready")
			}
			frozen, _ := os.ReadFile(filepath.Join(master.f.stateDir, "state.json"))
			child.reopen()
			child.drive()
			replayed, _ := os.ReadFile(filepath.Join(master.f.stateDir, "state.json"))
			if !bytes.Equal(frozen, replayed) {
				t.Fatal("historical duplicate changed the current master context")
			}
		})
	}
}

func TestMasterDriveAcceptsThePublishedChildReceipt(t *testing.T) {
	requireEndToEnd(t)
	t.Parallel()
	child := promotedSlice(t, "selected", OwnerBinding{})
	child.drive()
	receipt := readSliceReceipt(t, child)
	master, err := testDependencies().Open(child.f.root, receipt.Receipt.MasterRunID)
	if err != nil {
		t.Fatal(err)
	}
	run, err := master.Drive()
	if err != nil {
		t.Fatal(err)
	}
	data, err := json.Marshal(run)
	if err != nil {
		t.Fatal(err)
	}
	var projection struct {
		SliceReceipts map[string]workflow.SliceReceipt `json:"sliceReceipts"`
	}
	if err := json.Unmarshal(data, &projection); err != nil {
		t.Fatal(err)
	}
	if got, accepted := projection.SliceReceipts[child.f.runID]; !accepted || !reflect.DeepEqual(got, receipt) {
		t.Fatalf("master did not accept its claimed published child receipt: accepted=%v got=%+v", accepted, got)
	}
}

// Receipt import changes selected gate evidence, while this waiting master has
// one issued merge design request and no case-set. Construct its
// canonical basis from those confirmed inputs without the production calculator.
func assertReceiptGuardBasis(t *testing.T, master *validationDriver, state *workflow.State, receipts []workflow.SliceReceipt) {
	t.Helper()
	canonicalDigest := func(value any) string {
		var b bytes.Buffer
		enc := json.NewEncoder(&b)
		enc.SetEscapeHTML(false)
		enc.SetIndent("", "  ")
		if err := enc.Encode(value); err != nil {
			t.Fatal(err)
		}
		return fmt.Sprintf("sha256:%x", sha256.Sum256(b.Bytes()))
	}
	gates := slices.Clone(state.SelectedGates)
	slices.Sort(gates)
	disabled := []string{}
	if state.FlowSelection != nil {
		disabled = append(disabled, state.FlowSelection.Disabled...)
	}
	slices.Sort(disabled)
	topologyDigest := canonicalDigest(state.Topology)
	routeDigest := canonicalDigest(struct {
		Confirmed bool
		Gates     []string
		Topology  *workflow.TopologyBinding
		Disabled  []string
	}{state.RouteConfirmed, gates, state.Topology, disabled})
	confirmed := func(id, revision string) workflow.ConfirmedIdentity {
		return workflow.ConfirmedIdentity{Identity: workflow.Identity{ID: id, Revision: revision}, ConfirmedRevision: revision}
	}
	basis := workflow.Basis{
		SchemaVersion: 1,
		Requirement:   confirmed(state.IntakeConfirmationReceipt.RequirementSource, state.RequirementRevision()),
		Batch:         confirmed("merge-topology", topologyDigest),
		Route:         confirmed("validation-route", routeDigest),
		Topology:      confirmed("split", topologyDigest),
		Definition:    workflow.Definition{Identity: workflow.Identity{ID: definition.WorkflowDefinitionDigest, Revision: string(master.f.definition.Version)}, ExternalSteps: []workflow.TaskKey{}},
		ApprovedQA:    []workflow.Identity{}, SelectedGates: []workflow.Identity{}, EstablishedObligations: []workflow.Identity{}, EstablishedRepairs: []workflow.Identity{}, ExternalTasks: []workflow.ExternalTask{},
	}
	for _, gate := range gates {
		basis.SelectedGates = append(basis.SelectedGates, workflow.Identity{ID: gate, Revision: routeDigest})
	}
	for _, receipt := range receipts {
		for _, gate := range receipt.Receipt.SelectedGates {
			basis.SelectedGates = append(basis.SelectedGates, workflow.Identity{ID: receipt.Receipt.SliceID + ":" + gate, Revision: receipt.Digest})
		}
	}
	slices.SortFunc(basis.SelectedGates, func(a, b workflow.Identity) int { return strings.Compare(a.ID, b.ID) })
	// Agent steps share the program-wide business attempt limit (dogfood 17).
	attempts := definition.BusinessAttemptLimit
	for _, step := range master.f.definition.Steps {
		if payload, ok := step.Payload.(definition.CompiledAgentStep); ok {
			key := workflow.TaskKey{Node: step.Header.NodeID, Step: step.Header.ID}
			basis.Definition.ExternalSteps = append(basis.Definition.ExternalSteps, key)
			if payload.Handler == "engine.qa.design.v6" {
				key.Scope = fmt.Sprintf("%d:MERGE:1:", state.Validation.Generation)
				source := workflow.Provenance{Kind: workflow.RouteSource, Identity: basis.Route.Identity}
				issued := false
				for _, binding := range state.DispatchBindings {
					if binding.Task == key {
						issued = true
						if binding.RouteScope == "" {
							t.Fatal("issued merge design lost its original route")
						}
						source.Revision = binding.RouteScope
						if source.Identity != basis.Route.Identity {
							basis.HistoricalSources = append(basis.HistoricalSources, source)
						}
						break
					}
				}
				if !issued {
					t.Fatal("merge design budget has no signed dispatch")
				}
				basis.ExternalTasks = append(basis.ExternalTasks, workflow.ExternalTask{TaskKey: key, Provenance: source, MaxAttempts: &attempts})
			}
		}
	}
	slices.SortFunc(basis.Definition.ExternalSteps, func(a, b workflow.TaskKey) int { return strings.Compare(a.String(), b.String()) })
	encoded, err := json.Marshal(basis)
	if err != nil {
		t.Fatal(err)
	}
	wantDigest := definition.Digest(encoded)
	if state.Guard.RequestAllowance != 1 || state.Guard.RetryAllowance != attempts-1 || state.Guard.TotalAllowance != attempts || state.Guard.BudgetBasisDigest != wantDigest {
		t.Fatalf("master guard differs from confirmed merge task/receipt basis: got=%+v wantDigest=%s basis=%s", state.Guard, wantDigest, encoded)
	}
}
