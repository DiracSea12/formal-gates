package workflow

import (
	"errors"
	"reflect"
	"slices"
	"strings"
	"testing"

	"formal-gates/internal/engine/definition"
	"formal-gates/internal/engine/plan"
	"formal-gates/internal/engine/qa"
	"formal-gates/internal/engine/review"
	"formal-gates/internal/settings"
)

func TestConfigurationPreviewKeepsCompletedDevelopmentAndReplacesOnlyOpenWork(t *testing.T) {
	t.Parallel()
	e, state, pending := unfinishedDevelopmentState(t, "engine.development.batch.v6")
	selected := ConfigurationSelection{Configuration: settings.DefaultConfiguration()}
	selected.Configuration.FlowSelection = &FlowSelection{Disabled: []string{"development"}}
	preview, err := e.configurationPreview(state, selected, []string{"quality"}, 2)
	if err != nil {
		t.Fatal(err)
	}
	var disposition string
	for _, choice := range preview.Work {
		if choice.Work.ActionID == pending.ActionID {
			disposition = choice.Disposition
		}
	}
	if disposition != RequirementWorkRedo {
		t.Fatal("closed unfinished development lost its replacement disposition")
	}
	state.Results[pending.ActionID] = WorkerResult{WorkerResultPayload: WorkerResultPayload{ActionID: pending.ActionID, Outcome: OutcomePass}, Digest: "completed-development"}
	state.removePendingFixture(pending.ActionID)
	state.releaseAttempt(pending.Task, false)
	state.setTaskStatus(pending.Task, TaskTerminal)
	addAssembly(t, state, state.DispatchIssueRevisions[pending.ActionID]+1, "completed-native-source")
	preview, err = e.configurationPreview(state, selected, []string{"quality"}, 3)
	if err != nil {
		t.Fatal(err)
	}
	found := false
	for _, choice := range preview.Work {
		if choice.Work.ActionID == pending.ActionID {
			found = true
			if choice.Disposition != RequirementWorkCarry || choice.Work.ResultDigest != "completed-development" {
				t.Fatal("configuration invalidated completed development")
			}
		}
	}
	if !found || state.DevelopmentSnapshot() != "completed-native-source" {
		t.Fatal("completed development evidence was lost")
	}
}

func TestWorkProvenanceComesFromConfigurationOrNodeDecision(t *testing.T) {
	for _, owner := range []string{"configuration", "node-decision"} {
		t.Run(owner, func(t *testing.T) {
			_, state, pending := unfinishedDevelopmentState(t, "engine.development.batch.v6")
			state.normalizeCollections()
			decisions := len(state.Decisions)
			work := RequirementWorkDecision{Work: RequirementWork{ActionID: pending.ActionID, Task: pending.Task}, Disposition: RequirementWorkRedo, Reason: "Replace unfinished work"}
			preview := &NodeContinuationPreview{To: BusinessNode{Kind: "development"}, RequirementRevision: state.RequirementRevision(), Work: []RequirementWorkDecision{work}}
			effect := &NodeContinuationDecision{AppliedRevision: 2, Work: preview.Work}
			if owner == "configuration" {
				state.AppliedConfigurations = append(state.AppliedConfigurations, AppliedConfiguration{Revision: 2, Preview: preview, Effect: effect})
			} else {
				state.PendingAsks["continue-work"] = PendingAsk{Control: ControlContinueNode, Continuation: preview, Resolved: true}
				state.Decisions["continue-work"] = RecordedDecision{RequestID: "continue-work", Control: ControlContinueNode, Choice: "approve", Revision: 2, Continuation: effect}
			}
			replacement := replacementWorkTask(ConfirmedRevision{StateRevision: 2, WorkDecisions: preview.Work}, 0)
			if source := state.sourceValidationTask(replacement); source != pending.Task {
				t.Fatal("replacement lost its issued work source", source, pending.Task)
			}
			if owner == "configuration" && len(state.Decisions) != decisions {
				t.Fatal("a configuration application fabricated a user decision")
			}
		})
	}
}

func TestNewlySelectedQAUsesPreparationBeforeFreezingValidation(t *testing.T) {
	t.Parallel()
	e := &Engine{cfg: Config{Definition: compiledCanonicalWorkflow(t)}}
	candidate := qa.ValidationCandidate{Identity: "native-source", Digest: "tree"}
	state := &State{RunID: "run", RouteConfirmed: true, Topology: &TopologyBinding{Decision: plan.TopologyNoSplit}, SelectedGates: []string{"quality"}, Validation: &Validation{Candidate: &candidate, Sets: map[qa.ReviewKind]*CaseSet{}}}
	if !e.freezeValidationWave(state, qa.ScopeFull, "", nil) {
		t.Fatal("ordinary gate wave did not freeze")
	}
	original := state.currentValidationWave().ID
	state.SelectedGates = []string{"blackbox", "whitebox", "quality"}
	e.rebindValidationRoute(state)
	if state.Validation.Candidate != nil || state.currentValidationWave().ID != original || state.currentValidationWave().Status != "INVALIDATED" || len(state.Validation.Sets) != 0 {
		t.Fatal("new QA bypassed design and review preparation")
	}
}

func TestEquivalentFlowSelectionsRetainTheValidationRoute(t *testing.T) {
	t.Parallel()
	state := State{RouteConfirmed: true, SelectedGates: []string{"quality"}}
	original := state.validationRouteDigest(state.RouteConfirmed)
	state.FlowSelection = &FlowSelection{}
	if state.validationRouteDigest(state.RouteConfirmed) != original {
		t.Fatal("enabling an enabled responsibility changed the route")
	}
	state.FlowSelection.Disabled = []string{"repair", "development"}
	original = state.validationRouteDigest(state.RouteConfirmed)
	state.FlowSelection.Disabled = []string{"development", "repair"}
	if state.validationRouteDigest(state.RouteConfirmed) != original {
		t.Fatal("equivalent selections changed the validation obligation")
	}
}

func TestSliceReceiptQualificationUsesItsAppliedConfigurationRevision(t *testing.T) {
	topology := TopologyBinding{Decision: plan.TopologySplit, Slices: []string{"core"}}
	parent := &State{RunID: "master", Topology: &topology, SliceChildren: map[string]string{"core": "child"}}
	receipt := SliceReceipt{Receipt: SliceTerminalReceipt{Status: PhaseSliceReady, ChildRunID: "child", MasterRunID: "master", SliceID: "core", Topology: topology, ConfigurationRevision: 1}}
	if !parent.SliceReceiptQualified(receipt) {
		t.Fatal("matching checkpoint was not qualified")
	}
	frozen := receipt.Receipt
	receipt.Configuration = &AppliedConfiguration{Revision: 2, RouteChanged: true, Effect: &NodeContinuationDecision{AppliedRevision: 2}}
	if parent.SliceReceiptQualified(receipt) || !reflect.DeepEqual(receipt.Receipt, frozen) {
		t.Fatal("a new route retained the old qualification or rewrote its checkpoint")
	}
	receipt.Receipt.ConfigurationRevision = 2
	if !parent.SliceReceiptQualified(receipt) {
		t.Fatal("checkpoint from the applied route did not regain qualification")
	}
}

func TestTransientLibraryReadStillIssuesTheLastAppliedModel(t *testing.T) {
	e, _ := readyReviewEngine(t)
	library := bindLibrary(t, e, executionLibrary("product-review", ExecutionChoice{Model: "applied-model"}))
	before := e.LoadMustSucceed(t)
	library.value.Execution["product-review"] = ExecutionChoice{Model: "unread-model"}
	library.err = errors.New("configuration file is being replaced")
	if _, _, err := e.Drive(fixtureObservation{}); err != nil {
		t.Fatal(err)
	}
	state := e.LoadMustSucceed(t).State
	if len(state.PendingActions()) != 1 || !reflect.DeepEqual(state.AppliedConfigurations, before.State.AppliedConfigurations) {
		t.Fatal("transient read stopped issuance or changed applied history")
	}
	for id := range state.PendingActions() {
		choice, known := state.ActionExecutionChoice(id)
		if !known || choice.Model != "applied-model" {
			t.Fatal("transient read did not use the last applied model", choice)
		}
	}
}

func TestUnavailableLibraryAcceptsIssuedResultsWithoutRefilling(t *testing.T) {
	e, _ := readyReviewEngine(t)
	library := bindLibrary(t, e, settings.DefaultConfiguration())
	action := issueReady(t, e)[0]
	library.err = &ConfigurationUnavailable{Reason: "config.json: invalid JSON"}
	submitVerifiedReviewResult(t, e, "result-while-unavailable", action, plannedReviewEvidence(review.ProductReview, action, "", "PASS", "complete", nil))
	state := e.LoadMustSucceed(t).State
	if len(state.ReviewSeries.ProductReview.RawCandidates) != 1 || len(state.PendingActions()) != 0 {
		t.Fatal("configuration failure rejected an issued result or refilled new work")
	}
	plan, _, err := e.Plan(fixtureObservation{})
	if err != nil || plan.Next.Wait == nil || plan.Next.Wait.Detail != "config.json: invalid JSON" {
		t.Fatal("result acceptance hid the configuration cause", plan, err)
	}
	library.err = nil
	if _, _, err := e.Drive(fixtureObservation{}); err != nil {
		t.Fatal(err)
	}
	if len(e.LoadMustSucceed(t).State.PendingActions()) != 1 {
		t.Fatal("repairing the library did not resume the remaining responsibility")
	}
}

func TestConfigurationNilGatesTracksCatalogueGrowth(t *testing.T) {
	e, _ := readyReviewEngine(t)
	catalogue := []string{"quality"}
	e.gateReader = func() ([]string, error) { return slices.Clone(catalogue), nil }
	library := bindLibrary(t, e, settings.DefaultConfiguration())
	before := e.LoadMustSucceed(t)
	catalogue = append(catalogue, "security")
	if _, _, err := e.Drive(fixtureObservation{}); err != nil {
		t.Fatal(err)
	}
	after := e.LoadMustSucceed(t)
	entry := after.State.AppliedConfigurations[len(after.State.AppliedConfigurations)-1]
	if after.Revision <= before.Revision || !slices.Equal(after.State.SelectedGates, catalogue) || !slices.Equal(entry.Changed, []string{"gates"}) || entry.Configuration.Gates != nil {
		t.Fatal("all-gates binding did not include the new discovered gate", entry)
	}
	none := []string{}
	library.value.Gates = &none
	reconcile(t, e)
	count := len(e.LoadMustSucceed(t).State.AppliedConfigurations)
	catalogue = append(catalogue, "another")
	if _, _, err := e.Drive(fixtureObservation{}); err != nil {
		t.Fatal(err)
	}
	state := e.LoadMustSucceed(t).State
	if len(state.SelectedGates) != 0 || len(state.AppliedConfigurations) != count || state.AppliedConfiguration().Gates == nil {
		t.Fatal("explicit no-gates silently became all-gates")
	}
}

func TestRouteGateCandidatesAreReadOncePerOperation(t *testing.T) {
	e, _ := readyReviewEngine(t)
	catalogue := []string{"quality"}
	reads := 0
	e.gateReader = func() ([]string, error) {
		reads++
		return slices.Clone(catalogue), nil
	}
	bindLibrary(t, e, settings.DefaultConfiguration())
	before := e.LoadMustSucceed(t).Revision
	reads = 0
	catalogue = append(catalogue, "security")
	if _, _, err := e.Drive(fixtureObservation{}); err != nil {
		t.Fatal(err)
	}
	after := e.LoadMustSucceed(t)
	if after.Revision <= before || !slices.Equal(after.State.SelectedGates, catalogue) {
		t.Fatal("drive did not apply the catalogue it read", after.State.SelectedGates)
	}
	if reads != 1 {
		t.Fatalf("one drive read the route catalogue %d times across its transactions", reads)
	}
	reads = 0
	projection, err := e.Project(fixtureObservation{})
	if err != nil {
		t.Fatal(err)
	}
	if reads != 1 || len(projection.ExecutionNodes) == 0 {
		t.Fatalf("one projection read the route catalogue %d times", reads)
	}
	catalogue = append(catalogue, "another")
	reads = 0
	if _, _, err := e.Drive(fixtureObservation{}); err != nil {
		t.Fatal(err)
	}
	if reads != 1 || !slices.Equal(e.LoadMustSucceed(t).State.SelectedGates, catalogue) {
		t.Fatal("the next operation did not read the current catalogue", reads)
	}
}

func TestConfigurationClosurePreservesClaimedReviewUntilNormalResult(t *testing.T) {
	for _, nativeClaim := range []bool{false, true} {
		t.Run(map[bool]string{false: "unclaimed", true: "native-claimed"}[nativeClaim], func(t *testing.T) {
			e, _ := readyReviewEngine(t)
			library := bindLibrary(t, e, settings.DefaultConfiguration())
			action := issueReady(t, e)[0]
			original := e.LoadMustSucceed(t).State
			pending := original.PendingActions()[action]
			if nativeClaim {
				fact := executionUnknownEvent(t, e, "original-claim", action, "original-native-create")
				if fact.Execution.Ref.AttemptID != pending.AttemptID {
					t.Fatal("claim lost original attempt")
				}
				if _, err := e.Submit(fact, fixtureObservation{}); err != nil {
					t.Fatal(err)
				}
				original = e.LoadMustSucceed(t).State
			}
			library.value.FlowSelection = &FlowSelection{Disabled: []string{"product-review"}}
			reconcile(t, e)
			closing := e.LoadMustSucceed(t).State
			entry := closing.AppliedConfigurations[len(closing.AppliedConfigurations)-1]
			if nativeClaim && len(closing.ObsoleteActions) != 0 {
				t.Fatal("configuration withdrew a signed call")
			}
			for _, intent := range closing.PendingHostActions {
				if intent.Terminate != nil {
					t.Fatal("configuration requested worker termination")
				}
			}
			if nativeClaim {
				if _, exists := closing.PendingActions()[action]; !exists || !slices.Contains(entry.PendingNodes, "product-review") || entry.Effect.AppliedRevision != 0 {
					t.Fatal("native-claimed review did not remain closing", entry)
				}
				if !reflect.DeepEqual(closing.ActiveAttempts()[pending.Task], original.ActiveAttempts()[pending.Task]) {
					t.Fatal("closing changed the original attempt")
				}
				submitVerifiedReviewResult(t, e, "closing-result", action, plannedReviewEvidence(review.ProductReview, action, "", "PASS", "complete", nil))
				after := e.LoadMustSucceed(t).State
				if after.FlowNodeEnabled("product-review") || len(after.ReviewSeries.ProductReview.RawCandidates) != 1 {
					t.Fatal("closing did not accept the normal result and then disable the node")
				}
			} else if _, exists := closing.PendingActions()[action]; exists || closing.FlowNodeEnabled("product-review") || entry.Effect.AppliedRevision == 0 {
				t.Fatal("unclaimed dispatch was not retired and the node disabled", entry)
			}
			if len(closing.Decisions) != 0 {
				t.Fatal("configuration application fabricated a user decision")
			}
		})
	}
}

func TestChildConfigurationWaitsForClaimsThenRecordsMainlineBypass(t *testing.T) {
	cd := compiledCanonicalWorkflow(t)
	view, err := NewPlanningState(definition.Version, PhaseDevelopmentParallel)
	if err != nil {
		t.Fatal(err)
	}
	child := NewState(*view)
	child.RunID = "child"
	child.SliceChild = &SliceChildBinding{MasterRunID: "master", SliceID: "core"}
	initial := settings.DefaultConfiguration()
	child.AppliedConfigurations = []AppliedConfiguration{{Revision: 1, Configuration: initial, Effect: &NodeContinuationDecision{AppliedRevision: 1}}}
	parent := NewState(*view)
	parent.RunID = "master"
	parent.SliceChildren = map[string]string{"core": "child"}
	intent := HostActionIntent{ActionID: "merge-child", Adapter: &AdapterHostAction{Operation: "op.candidate", Params: map[string]any{
		"stage": "MERGE_FINISH", "base": "prefix", "integration": map[string]any{"childRunId": "child", "incoming": "incoming"},
	}}}
	parent.PendingHostActions[intent.ActionID] = intent
	gates := []string{"security"}
	current := settings.Configuration{QAModes: []string{}, Gates: &gates}
	evaluation := func() *Evaluation {
		values := Observation{Control: ControlFacts{
			Sources:       ControlSources{Configuration: true, RouteGates: true, Parent: true},
			Configuration: &ConfigurationRead{Name: child.ConfigurationName(), Value: current},
			RouteGates:    &RouteGatesRead{Gates: []string{"quality", "security"}},
			Parent:        &ParentRead{RunID: "master", Snapshot: Snapshot{Revision: 4, State: parent}},
		}}
		return (&Engine{cfg: Config{Definition: cd}}).Begin(Snapshot{State: child}, values)
	}
	if changed, err := evaluation().reconcileConfiguration(child, 2); err != nil || changed || len(child.AppliedConfigurations) != 1 {
		t.Fatal("a claimed child route was applied before integration settled", changed, err)
	}
	delete(parent.PendingHostActions, intent.ActionID)
	addCandidate(t, parent, 1, CandidateParameters{Stage: candidateStageMergeFinish, Base: "prefix", Integration: &IntegrationParameters{ChildRunID: "child", Incoming: "incoming"}}, CandidateEvidence{Identity: "merged"})
	if !parent.SliceEnteredMainline("child") {
		t.Fatal("fixture did not prove actual mainline entry")
	}
	disabled := settings.CloneConfiguration(initial)
	disabled.SetFlowNodeEnabled("development", false)
	if _, _, err := evaluation().ValidateConfigurationWrite(child.ConfigurationName(), &initial, disabled); err == nil || !strings.Contains(err.Error(), "changes development, which is already completed, claimed, or bypassed") {
		t.Fatal("a bound write must keep the child's bypassed node locked", err)
	}
	if changed, err := evaluation().reconcileConfiguration(child, 2); err != nil || !changed {
		t.Fatal("bypassed configuration was not recorded", changed, err)
	}
	last := child.AppliedConfigurations[len(child.AppliedConfigurations)-1]
	if !last.Bypassed || !last.Preview.EnteredMainline || last.Preview.ParentRevision != 4 || !reflect.DeepEqual(last.Configuration, current) || !reflect.DeepEqual(child.AppliedConfiguration(), initial) {
		t.Fatal("mainline bypass changed the child's applied value or lost its parent proof", last)
	}
	if changed, err := evaluation().reconcileConfiguration(child, 3); err != nil || changed {
		t.Fatal("unchanged bypass created another application", changed, err)
	}
}

func TestExecutionNodeProjectionIncludesBlockedAndClaimedObligations(t *testing.T) {
	e, _ := readyReviewEngine(t)
	library := bindLibrary(t, e, settings.DefaultConfiguration())
	projection, err := e.Project(fixtureObservation{})
	if err != nil {
		t.Fatal(err)
	}
	nodes := projection.ExecutionNodes
	if !nodes[0].Owed || !nodes[0].Editable || nodes[0].Completed || nodes[0].Running {
		t.Fatal("an unissued review obligation was marked completed", nodes[0])
	}
	action := issueReady(t, e)[0]
	if _, err := e.Submit(executionUnknownEvent(t, e, "node-native-claim", action, "original-native-create"), fixtureObservation{}); err != nil {
		t.Fatal(err)
	}
	library.value.FlowSelection = &FlowSelection{Disabled: []string{"product-review"}}
	reconcile(t, e)
	projection, err = e.Project(fixtureObservation{})
	nodes = projection.ExecutionNodes
	if err != nil || !nodes[0].Running || !nodes[0].Closing || nodes[0].Editable || nodes[0].Completed {
		t.Fatal("native ownership was not shown as closing", nodes, err)
	}
}

func TestConfigurationWithNoEnabledOwedNodeWaitsAndRecovers(t *testing.T) {
	e, dir := readyReviewEngine(t)
	library := bindLibrary(t, e, settings.DefaultConfiguration())
	library.value.FlowSelection = &FlowSelection{}
	for _, node := range definition.MainFlowNodes() {
		if !node.Switchless {
			library.value.FlowSelection.Disabled = append(library.value.FlowSelection.Disabled, node.ID)
		}
	}
	plan, _, err := e.Plan(fixtureObservation{})
	if err != nil || plan.Next.Wait == nil || plan.Next.Wait.Reason != WaitConfigurationUnavailable {
		t.Fatal("read-only evaluation missed the unavailable node set", plan, err)
	}
	before := stateBytesOf(t, dir)
	projection, err := e.Project(fixtureObservation{})
	if err != nil || projection.Plan.Next.Wait == nil || projection.Plan.Next.Wait.Reason != WaitConfigurationUnavailable {
		t.Fatal("projection did not hold dispatch under the saved disabled nodes", projection.Plan, err)
	}
	node := executionNodeState(t, projection.ExecutionNodes, "product-review")
	if !node.Owed || node.Enabled || node.Dispatchable || node.Completed {
		t.Fatal("projection lost the original review duty while its saved node was disabled", node)
	}
	if !reflect.DeepEqual(before, stateBytesOf(t, dir)) {
		t.Fatal("projection applied the saved configuration or wrote its wait")
	}
	plan, _, err = e.Drive(fixtureObservation{})
	if err != nil || plan.Next.Wait == nil || plan.Next.Wait.Reason != WaitConfigurationUnavailable {
		t.Fatal("all-disabled application did not remain recoverably stopped", plan, err)
	}
	if len(e.LoadMustSucceed(t).State.PendingActions()) != 0 {
		t.Fatal("all-disabled configuration issued work")
	}
	library.value.FlowSelection = nil
	if _, _, err := e.Drive(fixtureObservation{}); err != nil {
		t.Fatal(err)
	}
	if len(e.LoadMustSucceed(t).State.PendingActions()) != 1 {
		t.Fatal("restoring an enabled obligation did not resume dispatch")
	}
}

func TestConfigurationApplicationRecordsPreviewAndWorkEffect(t *testing.T) {
	e, _ := readyReviewEngine(t)
	library := bindLibrary(t, e, settings.DefaultConfiguration())
	library.value.FlowSelection = &FlowSelection{Disabled: []string{"repair"}}
	library.value.RoundLimits = map[string]int{"qa-whitebox": 5}
	reconcile(t, e)
	state := e.LoadMustSucceed(t).State
	entry := state.AppliedConfigurations[len(state.AppliedConfigurations)-1]
	if entry.Preview == nil || entry.Effect == nil || entry.Effect.PreviewDigest != entry.Preview.Digest || entry.Effect.AppliedRevision == 0 || !slices.Equal(entry.Changed, []string{"flowSelection", "roundLimits.qa-whitebox"}) {
		t.Fatal("application lost its preview, effect or field-level values", entry)
	}
	if len(state.Decisions) != 0 {
		t.Fatal("application was recorded as a user decision")
	}
}

func TestRuntimeRouteRequestsCannotChangeConfiguration(t *testing.T) {
	e, _ := readyReviewEngine(t)
	event := Event{ID: "runtime-configuration", Kind: KindRequestControl, Request: &RequestPayload{Control: ControlSelectRoute, RouteGates: []string{"quality"}, Options: routeOptions()}}
	if _, err := e.Submit(event, fixtureObservation{}); err == nil {
		t.Fatal("a runtime configuration Ask was accepted")
	}
}

func TestInitialPlanAdoptionReadsCurrentLibraryWithoutChoosingASubset(t *testing.T) {
	e, _ := canonicalReviewEngine(t)
	product := issueReady(t, e)[0]
	submitVerifiedReviewResult(t, e, "library-product", product, plannedReviewEvidence(review.ProductReview, product, "", "PASS", "complete", nil))
	readiness := pendingActionID(t, e)
	submitVerifiedReviewResult(t, e, "library-readiness", readiness, plannedReviewEvidence(review.StartReadiness, readiness, "", "PASS", "complete", nil))
	catalogue := []string{"blackbox", "whitebox", "quality", "security"}
	e.gateReader = func() ([]string, error) { return slices.Clone(catalogue), nil }
	gates := []string{"quality"}
	library := bindLibrary(t, e, settings.Configuration{QAModes: []string{"blackbox"}, Gates: &gates})
	gates = []string{"security"}
	library.value.Gates = &gates
	library.value.QAModes = []string{"whitebox"}
	decision, err := decidePlan(t, e, "initial-library-adoption", "CONFIRM", "")
	if err != nil {
		t.Fatal("adoption did not recompute current library gates", err)
	}
	state := e.LoadMustSucceed(t).State
	if !state.RouteConfirmed || !slices.Equal(state.SelectedGates, []string{"whitebox", "security"}) {
		t.Fatal("initial adoption retained a configuration snapshot or per-run subset", state.SelectedGates)
	}
	if _, err := e.Submit(decision, userConfirmation()); err != nil {
		t.Fatal("recomputed adoption changed original event replay", err)
	}
}
