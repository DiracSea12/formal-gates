// sliced_runs_test.go 覆盖拆分 run 身份层的应用行为：split 拓扑绑定的
// AC 责任映射校验与合并路线锁定、child 的继承身份，以及 child 全程继承（无自身审查轮、QA-free 路线）。
package app

import (
	"crypto/sha256"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"

	"formal-gates/internal/engine/definition"
	developmentplan "formal-gates/internal/engine/plan"
	"formal-gates/internal/engine/testkit"
	"formal-gates/internal/engine/workflow"
)

// splitMasterDriver 建立双审已 PASS 且确认需求文档已冻结的 master（分片
// 绑定起点：AC 责任映射以冻结文档的验收条件为宇宙）。
func splitMasterDriver(t *testing.T) *validationDriver {
	t.Helper()
	d := nativeMasterDriver(t)
	passPreDevelopmentReviews(t, d, splitCommandPlan())
	d.drive()
	return d
}

// splitMaster 绑定合法 split 拓扑（AC-001 主责 lane-core）并返回驱动。
func splitMaster(t *testing.T) *validationDriver {
	t.Helper()
	d := splitMasterDriver(t)
	d.adoptPlan()
	return d
}

// controlError 走完整两段并返回首个错误（Ask 创建或决定），供拒绝断言。
func controlError(t *testing.T, d *validationDriver, control workflow.ControlKind, choice string, payload workflow.ReviewDecisionPayload) error {
	t.Helper()
	id := d.eventID()
	var ask workflow.Event
	var err error
	if control == workflow.ControlSelectRoute && payload.Route != nil {
		ask, err = workflow.NewRouteRequestEvent(id, payload.Route.Gates, workflow.AskOption{ID: workflow.AskOptionID(choice), Label: choice})
	} else {
		ask = testkit.RequestEvent(id, control, workflow.AskOption{ID: workflow.AskOptionID(choice), Label: choice})
	}
	if err != nil {
		t.Fatal(err)
	}
	if i := d.routeAskIndex(control, ask.Request.RouteGates); i >= 0 {
		id = workflow.EventID(d.run.PendingAsks[i].RequestID)
	} else {
		_, run, askErr := d.f.Submit(ask)
		if askErr != nil {
			return askErr
		}
		d.run = run
	}
	token := ""
	for _, pending := range d.run.PendingAsks {
		if pending.RequestID == string(id) {
			token = pending.Token
		}
	}
	if token == "" {
		t.Fatalf("ask %s is not pending after creation", id)
	}
	decide, err := workflow.NewReviewDecideEvent(d.eventID(), workflow.RequestID(id), token, workflow.AskOptionID(choice), payload)
	if err != nil {
		t.Fatal(err)
	}
	_, run, err := d.f.Submit(decide)
	if err != nil {
		return err
	}
	d.run = run
	return nil
}

// decideRaw 走完整两段，但决定以字面事件提交（不经构造器前置校验），使
// schema 层拒绝落在引擎接纳处——供载荷形状拒绝用例断言。
func decideRaw(t *testing.T, d *validationDriver, control workflow.ControlKind, choice string, payload workflow.ReviewDecisionPayload) error {
	t.Helper()
	id := d.eventID()
	var ask workflow.Event
	var err error
	if control == workflow.ControlSelectRoute && payload.Route != nil {
		ask, err = workflow.NewRouteRequestEvent(id, payload.Route.Gates, workflow.AskOption{ID: workflow.AskOptionID(choice), Label: choice})
	} else {
		ask = testkit.RequestEvent(id, control, workflow.AskOption{ID: workflow.AskOptionID(choice), Label: choice})
	}
	if err != nil {
		t.Fatal(err)
	}
	if i := d.routeAskIndex(control, ask.Request.RouteGates); i >= 0 {
		id = workflow.EventID(d.run.PendingAsks[i].RequestID)
	} else {
		if _, run, askErr := d.f.Submit(ask); askErr != nil {
			return askErr
		} else {
			d.run = run
		}
	}
	token := ""
	for _, pending := range d.run.PendingAsks {
		if pending.RequestID == string(id) {
			token = pending.Token
		}
	}
	decide := workflow.Event{ID: d.eventID(), Kind: workflow.KindDecide, Decide: &workflow.DecidePayload{
		Request: workflow.RequestID(id), Token: token, Choice: workflow.AskOptionID(choice), Review: &payload,
	}}
	_, run, err := d.f.Submit(decide)
	if err != nil {
		return err
	}
	d.run = run
	return nil
}

// driverState 读取 run 的权威状态投影。
func driverState(t *testing.T, d *validationDriver) *workflow.State {
	t.Helper()
	if d.run.Termination != nil && d.run.Termination.Phase == workflow.PhaseTerminal {
		return d.run.Termination
	}
	snapshot, err := d.f.engine.Load()
	if err != nil {
		t.Fatal(err)
	}
	return snapshot.State
}

// sliceChildStart 构造 child run 的启动请求（与 master 同根、共享同一 Git
// 夹具 runner；child 身份与受理均由 master 账本派生，不由本载荷证明）。
func sliceChildStart(d *validationDriver, childRunID, sliceID string, receipt IntakeConfirmationReceipt) StartOptions {
	return StartOptions{Capacity: 16, Root: d.f.root, Request: StartRequest{
		RunID: childRunID, Provider: d.host(), BaseSnapshot: d.run.BaseSnapshot,
		DefinitionSource: DefaultDefinitionSource, DefinitionDigest: definition.WorkflowDefinitionDigest,
		IntakeConfirmationReceipt: receipt, MasterRunID: d.f.runID, SliceID: sliceID,
	}, Admission: &d.f.admission}
}

// sliceChildReceipt 构造绑定指定 revision 的 child 受理回执载荷。
func sliceChildReceipt(revision string) IntakeConfirmationReceipt {
	receipt := testReceipt()
	receipt.RequirementRevision = revision
	receipt.Artifacts = []IntakeArtifact{{Path: "requirements.md", Revision: revision}}
	return receipt
}

// sliceLanePlan 是宿主为 lane-core 分片派生的片内开发计划（从 master 继承
// 的整体粒度审派生的单批退化形态——child 无自身 readiness 候选，计划随路
// 线决定内联确认）。
func sliceLanePlan() *developmentplan.GranularityReview {
	plan := commandPlan()
	plan.Reason = "The lane-core slice inherits the master granularity review as one cohesive batch."
	return plan
}

// confirmSliceRoute confirms the current projected plan when the program requests it.
func (d *validationDriver) confirmSliceRoute(route developmentplan.RouteDecision, plan *developmentplan.GranularityReview) {
	d.t.Helper()
	d.configureRoute(&route)
	d.drive()
	state := driverState(d.t, d)
	if !state.RouteConfirmationDue(d.f.definition) {
		return
	}
	preview, err := d.f.engine.ChildPlanPreview(route.Gates)
	if err != nil || preview == nil || preview.DevelopmentPlan.Digest != developmentplan.ContractDigest(plan) {
		d.t.Fatal("slice Ask did not keep its exact parent projection", err)
	}
	d.control(workflow.ControlSelectRoute, "approve", workflow.ReviewDecisionPayload{Route: preview})
}

// abortRun 提交并落账 abort 决定，使 run 离开 ACTIVE（保持 ABORTING：账
// 本与状态目录仍在）。
func abortRun(t *testing.T, d *validationDriver) {
	t.Helper()
	id := d.eventID()
	ask := testkit.RequestEvent(id, workflow.ControlAbort, workflow.AskOption{ID: "abort", Label: "中止"})
	d.submit(ask)
	token := ""
	for _, pending := range d.run.PendingAsks {
		if pending.RequestID == string(id) {
			token = pending.Token
		}
	}
	decide, err := workflow.NewDecideEvent(d.eventID(), workflow.RequestID(id), token, "abort")
	if err != nil {
		t.Fatal(err)
	}
	d.submit(decide)
}

// The accepted development plan binds primary owners and locks the merge route.
func TestSplitTopologyBindsACOwnersAndLocksMergeRoute(t *testing.T) {
	requireEndToEnd(t)
	t.Parallel()

	t.Run("master-merge primary responsibility binds", func(t *testing.T) {
		d := nativeMasterDriver(t)
		plan := splitCommandPlan()
		for i := range plan.Batches {
			plan.Batches[i].RequirementPoints = []string{}
			if plan.Batches[i].Owner == "master-merge" {
				plan.Batches[i].RequirementPoints = []string{"AC-001"}
			}
		}
		passPreDevelopmentReviews(t, d, plan)
		d.adoptPlan()
		if state := driverState(t, d); state.Topology == nil || state.Topology.ACOwners["AC-001"] != "master-merge" {
			t.Fatalf("master-merge owner binding = %+v", state.Topology)
		}
	})

	d := splitMasterDriver(t)
	ordinary := slices.DeleteFunc(slices.Clone(driverState(t, d).SelectedGates), func(gate string) bool {
		return gate == "blackbox" || gate == "whitebox"
	})
	d.adoptPlan()
	state := driverState(t, d)
	if state.Topology == nil || state.Topology.Decision != "split" {
		t.Fatalf("split topology = %+v", state.Topology)
	}
	if len(state.Topology.ACOwners) != 1 || state.Topology.ACOwners["AC-001"] != "lane-core" {
		t.Fatalf("AC owner map = %v", state.Topology.ACOwners)
	}
	if !state.RouteConfirmed || !slices.Equal(state.SelectedGates, append(ordinary, "merge-gate")) {
		t.Fatalf("merge route lock = %t %v", state.RouteConfirmed, state.SelectedGates)
	}
	if state.Phase != workflow.PhaseTopologyAndRoute {
		t.Fatalf("master phase after split binding = %s, want TOPOLOGY_AND_ROUTE", state.Phase)
	}
	for _, ask := range state.PendingAsks {
		if ask.Control == workflow.ControlSelectRoute {
			t.Fatalf("merge-locked master carries a pending SELECT_ROUTE ask: %+v", ask)
		}
	}
	if err := controlError(t, d, workflow.ControlSelectRoute, "approve", workflow.ReviewDecisionPayload{Route: &developmentplan.RouteDecision{
		Gates: []string{"gate.quality"}, Selected: []string{"gate.quality"},
	}}); err == nil {
		t.Fatal("route selection accepted on the merge-locked master")
	}
}

// Route confirmation cannot precede topology or leave an unresolvable Ask on
// a split master.
func TestRouteConfirmationCannotPrecedeSplitTopology(t *testing.T) {
	requireEndToEnd(t)
	t.Parallel()
	d := splitMasterDriver(t)
	gates, err := configurationGates(d.f.admission.Target, d.f.root)()
	if err != nil {
		t.Fatal(err)
	}
	ask, err := workflow.NewRouteRequestEvent(d.eventID(), gates, workflow.AskOption{ID: "approve", Label: "Confirm plan"})
	if err != nil {
		t.Fatal(err)
	}
	before := driverState(t, d)
	if _, _, err := d.f.Submit(ask); err == nil || !strings.Contains(err.Error(), "route confirmation is not due") {
		t.Fatalf("route request before topology was not rejected: %v", err)
	}
	if after := driverState(t, d); !reflect.DeepEqual(before, after) {
		t.Fatal("rejected route request changed authority")
	}
	d.adoptPlan()
	if state := driverState(t, d); state.Topology == nil || state.Topology.Decision != "split" || !state.RouteConfirmed || len(d.run.PendingAsks) != 0 {
		t.Fatalf("split binding retained a route Ask or lost its topology: %+v", state.Topology)
	}
}

// TestSliceChildInheritsAndSelectsRoute：child 创建成功后 master 记录认领映
// 射、child 状态含继承事实，全程无自身审查轮，携片内计划的 QA-free 路线
// 确认后推进开发段；继承拓扑不可重切。
func TestSliceChildInheritsAndSelectsRoute(t *testing.T) {
	requireEndToEnd(t)
	t.Parallel()
	master := splitMaster(t)
	f, run, err := semanticValidationFacade(t, sliceChildStart(master, "child-lane-core", "lane-core", sliceChildReceipt(master.revision)))
	if err != nil {
		t.Fatalf("slice child start: %v", err)
	}
	if state := driverState(t, master); state.SliceChildren["lane-core"] != f.runID {
		t.Fatalf("master claim map = %v", state.SliceChildren)
	}
	child := &validationDriver{t: t, f: f, run: run, provider: master.host(), git: f.vcs}
	if !driverState(t, child).RouteConfirmed {
		t.Fatal("unchanged inherited child was not confirmed")
	}
	route := developmentplan.RouteDecision{Selected: []string{"security"}}
	child.configureRoute(&route)
	reviseSliceDeliverables(t, master)
	child.reopen()
	child.drive()
	state := driverState(t, child)
	if state.SliceChild == nil || state.SliceChild.MasterRunID != master.f.runID || state.SliceChild.SliceID != "lane-core" {
		t.Fatalf("child inheritance binding = %+v", state.SliceChild)
	}
	if state.Topology == nil || state.Topology.Decision != "split" || state.Topology.ACOwners["AC-001"] != "lane-core" {
		t.Fatalf("inherited topology = %+v", state.Topology)
	}
	if state.Phase != workflow.PhaseDevelopmentParallel || state.RouteConfirmed {
		t.Fatalf("changed child lost its execution phase or retained plan confirmation: %s %t", state.Phase, state.RouteConfirmed)
	}
	if state.ReviewSeries.ProductReview.Completed() != 0 || state.ReviewSeries.StartReadiness.Completed() != 0 {
		t.Fatalf("child ran its own review rounds: %+v", state.ReviewSeries)
	}
	if len(state.PendingActions()) != 0 {
		t.Fatalf("child dispatched work before its route was selected: %+v", state.PendingActions())
	}
	if _, err := child.f.PrepareControl(ControlInput{Request: "CONFIRM_TOPOLOGY"}); err == nil {
		t.Fatal("child topology confirmation accepted")
	}
	// 候选含 QA 的 Ask 拒绝；缺片内计划的决定拒绝（计划随路线内联确认）。
	if err := controlError(t, child, workflow.ControlSelectRoute, "approve", workflow.ReviewDecisionPayload{Route: &developmentplan.RouteDecision{
		Gates: []string{"blackbox", "whitebox", "gate.quality"},
	}}); err == nil {
		t.Fatal("QA-carrying child route ask accepted")
	}
	child.configureRoute(&route)
	if err := controlError(t, child, workflow.ControlSelectRoute, "approve", workflow.ReviewDecisionPayload{Route: &route}); err == nil {
		t.Fatal("child route decision without its slice plan accepted")
	} else if !strings.Contains(err.Error(), "slice development plan") {
		t.Fatalf("plan-less child route error = %v", err)
	}
	if state := driverState(t, child); state.RouteConfirmed {
		t.Fatalf("rejected plan-less decision bound a route: %t", state.RouteConfirmed)
	}
	// 携片内计划的 QA-free 路线照常绑定并推进。
	changedPlan, err := driverState(t, master).SliceDevelopmentPlan("lane-core")
	if err != nil {
		t.Fatal(err)
	}
	if reflect.DeepEqual(changedPlan.Batches, state.InheritedDevelopmentPlan().Batches) {
		t.Fatal("changed slice fixture retained the inherited batch contract")
	}
	child.confirmSliceRoute(route, changedPlan)
	state = driverState(t, child)
	if !state.RouteConfirmed || len(state.SelectedGates) != 1 || state.SelectedGates[0] != "security" {
		t.Fatalf("child route binding = %t %v", state.RouteConfirmed, state.SelectedGates)
	}
	if state.Phase != workflow.PhaseDevelopmentParallel {
		t.Fatalf("child phase after route = %s, want DEVELOPMENT_PARALLEL", state.Phase)
	}
}

// reviseSliceDeliverables retains child identities while renewing their exact contracts.
func reviseSliceDeliverables(t *testing.T, master *validationDriver) {
	t.Helper()
	var err error
	master.run, err = master.f.Show()
	if err != nil {
		t.Fatal(err)
	}
	plan := driverState(t, master).ReadinessProposal()
	for i := range plan.Batches {
		if plan.Batches[i].Owner != "master-merge" {
			plan.Batches[i].Deliverable += "; report the documented input diagnostic"
			plan.Notes = append(plan.Notes, developmentplan.PlanNote{Batch: plan.Batches[i].ID, Reason: "The confirmed input diagnostic extends this workspace unit delivery; ownership and dependency boundaries remain unchanged."})
		}
	}
	confirmValidationDocument(master, "", nil, validationDocument+"\n", true)
	refreshValidationPlan(master, plan)
	master.drive()
}

// TestSliceChildBoundaryFollowsRouteSelection covers automatic confirmation of
// the inherited contract and the route boundary for a materially changed plan.
func TestSliceChildBoundaryFollowsRouteSelection(t *testing.T) {
	requireEndToEnd(t)
	t.Parallel()
	master, child := controlChildren(t)
	if !driverState(t, child).RouteConfirmed {
		t.Fatal("unchanged inherited child was not confirmed")
	}
	route := developmentplan.RouteDecision{Selected: []string{"quality"}}
	child.configureRoute(&route)
	reviseSliceDeliverables(t, master)
	child.revision = master.revision
	child.reopen()
	child.drive()
	if child.run.Next.Ask == nil || len(child.run.Next.Ask.Requests) != 1 || len(child.run.PendingAsks) != 1 {
		t.Fatalf("slice route has no exact current decision: %+v", child.run.Next)
	}
	ask := child.run.PendingAsks[0]
	if ask.Control != workflow.ControlSelectRoute || ask.RequestID != child.run.Next.Ask.Requests[0] {
		t.Fatalf("child boundary requested a different responsibility: %+v", ask)
	}
	plan, err := driverState(t, master).SliceDevelopmentPlan("lane-core")
	if err != nil {
		t.Fatal(err)
	}
	child.confirmSliceRoute(route, plan)
	child.drive()
	if child.run.Validation == nil || child.run.Validation.Document.Content != master.run.Validation.Document.Content || child.run.Validation.RequirementRevision != master.revision {
		t.Fatal("route selection lost the inherited confirmed requirement binding")
	}
	if !child.run.Review.RouteConfirmed {
		t.Fatal("child route confirmation was not retained")
	}
	action, input := planBatchAction(child, "command")
	if input.Development == nil || input.Development.Batch.ID != "command" {
		t.Fatal("confirmed inline plan did not expose its development duty")
	}
	before := driverState(t, child)
	confirmed := before.Decisions[ask.RequestID]
	if confirmed.Choice != "approve" || confirmed.Review == nil || confirmed.Review.Route == nil || confirmed.Review.Route.DevelopmentPlan == nil {
		t.Fatal("child lacks its original route and inline plan approval")
	}
	continuation := continueBusinessNode(child, "route")
	carried := false
	for _, work := range continuation.Event.Decide.Continuation.Work {
		if work.Disposition != workflow.RequirementWorkCarry {
			t.Fatal("returning to the same route changed original work", work)
		}
		carried = carried || work.Work.ActionID == action
	}
	if !carried {
		t.Fatal("returning to the same route lost the current development duty")
	}
	child.reopen()
	child.drive()
	after := driverState(t, child)
	for _, pending := range after.PendingAsks {
		if pending.Control == workflow.ControlSelectRoute && !pending.Resolved {
			t.Errorf("continuation offered another route approval: %s", pending.RequestID)
		}
	}
	if !after.RouteConfirmed || !reflect.DeepEqual(after.SelectedGates, before.SelectedGates) || !reflect.DeepEqual(after.Decisions[ask.RequestID], confirmed) {
		t.Error("continuation lost the original approved route and plan")
	}
	if current := child.run.ValidationInputs[action]; !reflect.DeepEqual(current.Development, input.Development) || !reflect.DeepEqual(after.Topology, before.Topology) {
		t.Error("continuation changed the original topology or development duty")
	}
}

// TestSliceChildConfirmsInheritedPlanIntoDevelopmentDispatch：child 全程——
// 继承→选 QA-free 路线（携片内计划）→提交 REQUIREMENT 观察→Drive 产生开
// 发派发任务；断言具体 batch/task 与 DevelopmentInput 内容（片内计划即执
// 行契约）。
func TestSliceChildConfirmsInheritedPlanIntoDevelopmentDispatch(t *testing.T) {
	requireEndToEnd(t)
	t.Parallel()
	master := splitMaster(t)
	f, run, err := semanticValidationFacade(t, sliceChildStart(master, "child-dispatch", "lane-core", sliceChildReceipt(master.revision)))
	if err != nil {
		t.Fatalf("slice child start: %v", err)
	}
	child := &validationDriver{t: t, f: f, run: run, revision: master.revision, provider: master.host(), git: f.vcs}
	child.drive()
	route := developmentplan.RouteDecision{Selected: []string{"quality"}}
	plan := driverState(t, child).InheritedDevelopmentPlan()
	child.confirmSliceRoute(route, plan)

	child.drive()
	child.reopen()
	child.drive()
	id, in := planBatchAction(child, "command")
	if in.Development == nil {
		t.Fatalf("child route produced no development dispatch: inputs=%+v next=%+v", child.run.ValidationInputs, child.run.Next)
	}
	if !reflect.DeepEqual(in.Development.Batch, plan.Batches[0]) {
		t.Fatalf("dispatched batch contract = %+v, want the confirmed slice plan batch", in.Development.Batch)
	}
	if len(in.Development.Dependencies) != 0 {
		t.Fatalf("single-batch slice plan carried dependencies: %+v", in.Development.Dependencies)
	}
	if state := driverState(t, child); len(state.PendingActions()) == 0 || state.PendingActions()[id].Task != in.Binding.Task {
		t.Fatalf("development dispatch %s is not pending: %+v", id, state.PendingActions())
	}
}

// TestSliceChildRouteWithoutPlanIsRejected：child 路线决定缺片内计划（提案
// 为空）可区分拒绝、零写；摘要与提案不一致同样拒绝。
func TestSliceChildRouteWithoutPlanIsRejected(t *testing.T) {
	requireEndToEnd(t)
	t.Parallel()
	master := splitMaster(t)
	f, run, err := semanticValidationFacade(t, sliceChildStart(master, "child-unplanned", "lane-core", sliceChildReceipt(master.revision)))
	if err != nil {
		t.Fatalf("slice child start: %v", err)
	}
	child := &validationDriver{t: t, f: f, run: run, provider: master.host(), git: f.vcs}
	child.drive()
	route := developmentplan.RouteDecision{Selected: []string{"quality"}}
	child.configureRoute(&route)
	if !driverState(t, child).RouteConfirmed {
		t.Fatal("unchanged inherited child was not confirmed")
	}
	reviseSliceDeliverables(t, master)
	child.reopen()
	child.drive()
	before := driverState(t, child)
	if err := controlError(t, child, workflow.ControlSelectRoute, "approve", workflow.ReviewDecisionPayload{Route: &route}); err == nil {
		t.Fatal("child route decision without a slice plan accepted")
	} else if !strings.Contains(err.Error(), "slice development plan") {
		t.Fatalf("plan-less child route error = %v", err)
	}
	// 摘要与提案不一致：schema 层拒绝。
	mismatched := route
	mismatched.DevelopmentPlan = &developmentplan.DevelopmentPlanConfirmation{Digest: "sha256:wrong", Proposal: sliceLanePlan()}
	if err := decideRaw(t, child, workflow.ControlSelectRoute, "approve", workflow.ReviewDecisionPayload{Route: &mismatched}); err == nil {
		t.Fatal("child route decision with a mismatched plan digest accepted")
	} else if !strings.Contains(err.Error(), "digest must match its proposal") {
		t.Fatalf("mismatched digest error = %v", err)
	}
	after := driverState(t, child)
	if after.RouteConfirmed || !reflect.DeepEqual(after.SelectedGates, before.SelectedGates) || len(after.Decisions) != len(before.Decisions) {
		t.Fatalf("rejected plan-less child route changed state: %t %v", after.RouteConfirmed, after.SelectedGates)
	}
}

// TestChildCreationIsFrozenByRequirementBarrier：需求变化写屏障在
// 位时 child 认领可区分拒绝、零写；Ask 了结后照常认领。
func TestChildCreationIsFrozenByRequirementBarrier(t *testing.T) {
	requireEndToEnd(t)
	t.Parallel()
	master := splitMasterDriver(t)
	var choices []ControlInput
	for index, ask := range master.run.PendingAsks {
		if ask.Control != workflow.ControlReviewFindingDecision {
			t.Fatal("fixture expected original plan differences", ask)
		}
		choices = append(choices, ControlInput{Ask: index + 1, Choice: "CONFIRM"})
	}
	adoption, err := master.f.prepareReviewDecisions(choices)
	if err != nil {
		t.Fatal(err)
	}
	if _, master.run, err = submitDirectUser(t, master.f, adoption.Event); err != nil {
		t.Fatal(err)
	}
	if state := driverState(t, master); state.ChildCreation != nil || len(state.SliceChildren) != 0 {
		t.Fatal("fixture crossed the original child creation boundary before its requirement request")
	}
	ask := testkit.RequestEvent(master.eventID(), workflow.ControlRequestRequirementChange, workflow.AskOption{ID: "proceed", Label: "Revise"}, workflow.AskOption{ID: "abort", Label: "Keep"})
	master.submit(ask)
	if master.run.PendingRequirementAsk == nil {
		t.Fatal("requirement barrier not established")
	}
	master.drive()
	if driverState(t, master).ChildCreation != nil {
		t.Fatal("barrier created a child intent")
	}
	if state := driverState(t, master); state.SliceChildren["lane-core"] != "" {
		t.Fatalf("barrier-period start wrote a claim: %v", state.SliceChildren)
	}
	// 了结屏障（放弃变更）后认领照常。
	decide, err := workflow.NewDecideEvent(master.eventID(), workflow.RequestID(master.run.PendingRequirementAsk.RequestID), master.run.PendingRequirementAsk.Token, "abort")
	if err != nil {
		t.Fatal(err)
	}
	master.submit(decide)
	master.drive()
	if state := driverState(t, master); state.SliceChildren["lane-core"] == "" {
		t.Fatalf("post-barrier claim = %v", state.SliceChildren)
	}
}

// Slice plan replacement cannot use a runtime route Ask. Explicit requirement
// work decisions authorize the replacement without losing the original batch.
func TestSliceChildPlanSwapRequiresPerBatchUserDecisions(t *testing.T) {
	requireEndToEnd(t)
	t.Parallel()
	master, child := controlChildren(t)
	child.drive()
	first := driverState(t, child).InheritedDevelopmentPlan()
	route := developmentplan.RouteDecision{Selected: []string{"quality"}}
	child.confirmSliceRoute(route, first)
	// Reapplying the same library value keeps the initial plan confirmation.
	child.confirmSliceRoute(route, first)
	if state := driverState(t, child); !state.RouteConfirmed || len(state.SelectedGates) != 1 {
		t.Fatalf("pre-development same-plan reselection = %t %v", state.RouteConfirmed, state.SelectedGates)
	}

	child.drive()
	old, oldInput := planBatchAction(child, "command")
	if oldInput.Development == nil {
		t.Fatal("development did not start under the first plan")
	}
	// 开发后换计划、无用户工作决定：可区分拒绝、零写。
	swapped := driverState(t, child).InheritedDevelopmentPlan()
	swapped.Batches[0].RequirementPoints = append([]string{}, first.Batches[0].RequirementPoints...)
	swapped.Batches[0].Deliverable = swapped.Batches[0].Deliverable + " (swapped execution contract)"
	swapRoute := developmentplan.RouteDecision{Selected: []string{"quality", "security"}, DevelopmentPlan: &developmentplan.DevelopmentPlanConfirmation{Proposal: swapped}}
	child.configureRoute(&swapRoute)
	swapRoute.DevelopmentPlan.Digest = developmentplan.ContractDigest(swapped)
	before := driverState(t, child)
	if err := controlError(t, child, workflow.ControlSelectRoute, "approve", workflow.ReviewDecisionPayload{Route: &swapRoute}); err == nil {
		t.Fatal("plan swap after development start accepted without per-batch user decisions")
	} else if !strings.Contains(err.Error(), "route confirmation is not due") {
		t.Fatalf("plan swap rejection = %v", err)
	}
	after := driverState(t, child)
	if after.RouteConfirmed != before.RouteConfirmed || len(after.SelectedGates) != len(before.SelectedGates) ||
		len(after.Decisions) != len(before.Decisions) || len(after.PendingActions()) != len(before.PendingActions()) {
		t.Fatalf("rejected plan swap changed state: %t %v decisions=%d pending=%d", after.RouteConfirmed, after.SelectedGates, len(after.Decisions), len(after.PendingActions()))
	}
	if _, pending := after.PendingActions()[old]; !pending {
		t.Fatal("rejected plan swap disturbed the dispatched batch")
	}
	// 带齐逐批用户决定（需求变化对换约批次 REDO）：换约接纳并切换执行
	// 契约。
	children := requirementChildChoices(t, master)
	matched := false
	for i := range children {
		if children[i].ChildRunID != child.f.runID {
			continue
		}
		children[i].RouteDisposition = workflow.RequirementWorkRedo
		children[i].Reason = "the changed slice plan requires a fresh exact plan confirmation"
		for j := range children[i].WorkDecisions {
			work := &children[i].WorkDecisions[j]
			if work.Work.ActionID == old {
				matched = true
				work.Disposition = workflow.RequirementWorkRedo
				work.Reason = "the swapped slice contract replaces the command dispatch"
			}
		}
	}
	if !matched {
		t.Fatal("issued batch missing from master child work decisions")
	}
	document := validationDocument + "\n"
	if err := os.WriteFile(filepath.Join(master.f.root, "requirements.md"), []byte(document), 0600); err != nil {
		t.Fatal(err)
	}
	revision := fmt.Sprintf("sha256:%x", sha256.Sum256([]byte(document)))
	intake, err := intakeFiles{}.prepareConfirmed(master.f.root, master.run.IntakeConfirmationReceipt, true)
	if err != nil {
		t.Fatal(err)
	}
	pkg := workflow.RequirementDecisionPackage{Intake: &intake.IntakeCandidate, CandidateRevision: revision, DeltaDigest: "sha256:slice-plan-swap", ImpactDigest: "sha256:command-contract", Source: workflow.RequirementSourceUserInitiated, Classification: workflow.RequirementClassificationPreserved, RedoStartReadiness: true, RedoTopology: true, Children: children, Impact: &workflow.RequirementImpact{ChangedItems: []string{"slice command contract"}, TransitiveImpacts: []string{"slice batch replacement"}, CarryReasons: []string{"unchanged sibling obligations"}}}
	for _, work := range master.run.RequirementWork {
		pkg.WorkDecisions = append(pkg.WorkDecisions, workflow.RequirementWorkDecision{Work: work, Disposition: workflow.RequirementWorkCarry, Reason: "unchanged master responsibility"})
	}
	request, err := workflow.NewRequirementRequestEvent(master.eventID(), pkg, workflow.AskOption{ID: "proceed", Label: "Confirm slice plan change"})
	if err != nil {
		t.Fatal(err)
	}
	newPlan := driverState(t, master).ReadinessProposal()
	for i := range newPlan.Batches {
		if newPlan.Batches[i].ID == swapped.Batches[0].ID {
			newPlan.Batches[i].Deliverable = swapped.Batches[0].Deliverable
			newPlan.Notes = append(newPlan.Notes, developmentplan.PlanNote{Batch: newPlan.Batches[i].ID, Reason: "The confirmed command delivery changes how this workspace reports input without changing its ownership or dependencies."})
		}
	}
	master.submit(request)
	ask := master.run.PendingRequirementAsk
	master.submit(workflow.Event{Kind: workflow.KindDecide, Decide: &workflow.DecidePayload{Request: workflow.RequestID(ask.RequestID), Token: ask.Token, Choice: "proceed", Requirement: &workflow.RequirementDecisionPayload{RequirementDecisionPackage: workflow.RequirementDecisionPackage{Intake: pkg.Intake, CandidateRevision: revision, DeltaDigest: pkg.DeltaDigest, ImpactDigest: pkg.ImpactDigest, Source: pkg.Source, Classification: pkg.Classification, WorkDecisions: pkg.WorkDecisions, Children: children, RedoStartReadiness: pkg.RedoStartReadiness, RedoTopology: pkg.RedoTopology, Impact: pkg.Impact}, BaseRevision: ask.BaseRevision, Reason: "authorize the bound slice plan and work changes"}}}.WithRequirementDocument(document))
	refreshValidationPlan(master, newPlan)
	master.drive()
	swapped, err = driverState(t, master).SliceDevelopmentPlan(before.SliceChild.SliceID)
	if err != nil {
		t.Fatal(err)
	}
	child.drive()
	child.confirmSliceRoute(swapRoute, swapped)
	if got := child.run.Review.SelectedGates; len(got) != 2 || !strings.Contains(strings.Join(got, ","), "security") {
		t.Fatalf("swap route binding = %v", got)
	}
	child.drive()
	id, in := planBatchAction(child, "command")
	if id == old || in.Binding.Task == oldInput.Binding.Task {
		t.Fatal("authorized swap kept the old dispatch identity")
	}
	if !strings.Contains(in.Development.Batch.Deliverable, "(swapped execution contract)") {
		t.Fatalf("re-dispatched batch contract = %q, want the swapped plan", in.Development.Batch.Deliverable)
	}
}

// 所选普通门真实执行至 wave COMPLETE，全程不产生 QA 派发。
func TestSliceChildSelectedGatesExecuteToCompletion(t *testing.T) {
	requireEndToEnd(t)
	t.Parallel()
	master := splitMaster(t)
	f, run, err := semanticValidationFacade(t, sliceChildStart(master, "child-gates", "lane-core", sliceChildReceipt(master.revision)))
	if err != nil {
		t.Fatalf("slice child start: %v", err)
	}
	child := &validationDriver{t: t, f: f, run: run, revision: master.revision, provider: master.host(), git: f.vcs}
	route := developmentplan.RouteDecision{Gates: []string{"quality"}, Selected: []string{"quality"}}
	child.confirmSliceRoute(route, sliceLanePlan())

	child.drive()
	id, in := planBatchAction(child, "command")
	if in.Binding.RequirementRevision == "" {
		t.Fatal("development dispatch has no bound revision")
	}
	child.business(id, workflow.ValidationResult{Binding: in.Binding, Status: "PASS", Development: batchEvidence(in)})
	// 候选逐段冻结直至 REVIEW_READY（开发交付物进候选，片内计划收口）。
	child.drive()
	child.drive()
	if child.run.Validation == nil || child.run.Validation.Candidate == nil {
		t.Fatalf("REVIEW_READY candidate missing after development: candidate=%v", child.run.Validation.Candidate)
	}
	// 所选门真实派发并接纳。
	gate, gateInput := child.gateAction("quality")
	if gateInput.Gate == nil || gateInput.Gate.Gate != "quality" {
		t.Fatalf("selected gate dispatch = %+v", gateInput.Gate)
	}
	child.business(gate, workflow.ValidationResult{Binding: gateInput.Binding, Status: "PASS"})
	child.drive()
	child.reopen()
	child.drive()
	waves := child.run.Validation.Waves
	if len(waves) == 0 || waves[len(waves)-1].Status != "COMPLETE" {
		t.Fatalf("selected gates did not complete: %+v", waves)
	}
	for _, input := range child.run.ValidationInputs {
		if input.Handler == "engine.qa.execution.v4" || input.Handler == "engine.qa.design.v6" {
			t.Fatalf("QA-free route dispatched QA work: %+v", input)
		}
	}
}
