// review_projection_test.go 覆盖 façade Run 投影的审查面：分动作的
// completed/base/extra/effective/remaining/NextRoundRequirement、raw/
// adjudication/correction 计数、effective 状态与来源，以及拓扑/路线绑定
// 的逐项投影；最小节点选择 run 的完整接线面。
package app

import (
	"reflect"
	"slices"
	"testing"

	"formal-gates/internal/app/runstate"
	"formal-gates/internal/engine/definition"
	"formal-gates/internal/engine/review"
	"formal-gates/internal/engine/testkit"
	"formal-gates/internal/engine/worker"
	"formal-gates/internal/engine/workflow"
	"formal-gates/internal/settings"
)

// TestReviewFaceProjectsLedgerAndBindings：投影纯函数逐项断言。
func TestReviewFaceProjectsLedgerAndBindings(t *testing.T) {
	t.Parallel()
	set := review.NewSetWithLimits(settings.DefaultRoundLimit, settings.DefaultRoundLimit, 0)
	set, _, err := review.RecordCandidate(set, "run-face", review.ProductReview,
		review.Dispatch{ID: "dispatch-1", RequirementRevision: "rev-1"},
		review.Result{Status: "FAIL", Message: "Complete original review conclusion", Findings: []review.Finding{{Severity: "P1", Message: "blocker"}}},
		review.OperatorVerification{
			Checks:   []string{"binding", "completeness", "evidence", "locations", "normal-entry", "requirement-match", "scope", "severity"},
			Evidence: "operator verified the dispatch",
		})
	if err != nil {
		t.Fatalf("record candidate: %v", err)
	}
	series, _ := set.Series(review.ProductReview)
	candidate := series.RawCandidates[0]
	set, err = review.ApplyCorrection(set, "run-face", "rev-1", review.CorrectionInput{
		Action: review.ProductReview, DispatchID: "dispatch-1", RequirementRevision: "rev-1",
		ResultDigest: candidate.ResultDigest, FindingID: candidate.Findings[0].ID,
		Decision: "DISMISS", Reason: "not a real blocker", Source: "engine-decide:req-1",
		UserAuthorized: true, ExpectedEffectiveRevision: 1,
	})
	if err != nil {
		t.Fatalf("apply correction: %v", err)
	}
	view, err := workflow.NewPlanningState(definition.Version, workflow.PhaseIntakeRegistered)
	if err != nil {
		t.Fatalf("new view: %v", err)
	}
	state := workflow.NewState(*view)
	state.RunID = "run-face"
	state.ReviewSeries = set
	state.Topology = &workflow.TopologyBinding{Decision: "no-split", Note: "建议不拆：模块小"}
	state.RouteConfirmed = true
	state.SelectedGates = []string{"gate.quality"}

	face := reviewFace(state)
	if len(face.Actions) != 2 {
		t.Fatalf("actions = %d, want both series", len(face.Actions))
	}
	product := face.Actions[0]
	if product.Action != "product-review" || product.Completed != 1 || product.BaseLimit != 3 ||
		product.ExtraAuthorized != 0 || product.EffectiveLimit != 3 || product.Remaining != 2 ||
		product.NextRoundRequirement != "AUTOMATIC_CAPACITY" || product.RawResults != 1 ||
		product.Adjudications != 1 || product.Corrections != 0 || product.EffectiveStatus != "PASS" {
		t.Fatalf("product face = %+v", product)
	}
	if product.EffectiveSource == "" || product.EffectiveSource == candidate.ResultDigest {
		t.Fatalf("effective source must name the adjudication: %q", product.EffectiveSource)
	}
	// 裁决身份面：候选/派发/需求 revision/raw 状态/排除态与逐 finding 的
	// 有效裁决（DISMISS 已落）与投影代数全部在面内。
	if len(product.Candidates) != 1 || product.Candidates[0].ResultDigest != candidate.ResultDigest ||
		product.Candidates[0].DispatchID != "dispatch-1" || product.Candidates[0].RequirementRevision != "rev-1" ||
		product.Candidates[0].RawStatus != "FAIL" || product.Candidates[0].Excluded {
		t.Fatalf("candidate face = %+v", product.Candidates)
	}
	if product.Candidates[0].Message != "Complete original review conclusion" || product.Candidates[0].OperatorVerification.Evidence != "operator verified the dispatch" {
		t.Fatal("original conclusion was replaced by independent verification", product.Candidates[0])
	}
	finding := product.Candidates[0].Findings[0]
	if finding.ID != candidate.Findings[0].ID || finding.Digest != candidate.Findings[0].Digest ||
		finding.Severity != "P1" || finding.Message != "blocker" || finding.EffectiveDecision != "DISMISS" || finding.DecisionReason != "not a real blocker" {
		t.Fatalf("finding face = %+v", finding)
	}
	series, _ = set.Series(review.ProductReview)
	if product.EffectiveRevision != series.Effective.Revision {
		t.Fatalf("effective revision = %d, want the projected %d", product.EffectiveRevision, series.Effective.Revision)
	}
	readiness := face.Actions[1]
	if readiness.Action != "start-readiness" || readiness.Completed != 0 || readiness.EffectiveStatus != "PENDING" ||
		readiness.Remaining != 3 || readiness.NextRoundRequirement != "AUTOMATIC_CAPACITY" ||
		readiness.RawResults != 0 || readiness.Adjudications != 0 || readiness.Corrections != 0 {
		t.Fatalf("readiness face = %+v", readiness)
	}
	if face.Topology == nil || face.Topology.Decision != "no-split" || !face.RouteConfirmed ||
		len(face.SelectedGates) != 1 || face.SelectedGates[0] != "gate.quality" {
		t.Fatalf("bindings = %+v %t %v", face.Topology, face.RouteConfirmed, face.SelectedGates)
	}
}

// TestReviewFaceComposesTheCorrectionInput：仅凭 face 字段构造
// CorrectionInput 完成一次 DISMISS 的包内走查——候选摘要、派发、需求
// revision、finding 身份与 CAS 代数全部在审查面内，Show 的审查面自足
// 于裁决输入；纠正后重投影把有效裁决如实带出面。
func TestReviewFaceComposesTheCorrectionInput(t *testing.T) {
	t.Parallel()
	set := review.NewSetWithLimits(settings.DefaultRoundLimit, settings.DefaultRoundLimit, 0)
	set, _, err := review.RecordCandidate(set, "run-compose", review.ProductReview,
		review.Dispatch{ID: "dispatch-compose", RequirementRevision: "rev-1"},
		review.Result{Status: "FAIL", Findings: []review.Finding{{Severity: "P1", Message: "compose blocker"}}},
		review.OperatorVerification{
			Checks:   []string{"binding", "completeness", "evidence", "locations", "normal-entry", "requirement-match", "scope", "severity"},
			Evidence: "operator verified the dispatch",
		})
	if err != nil {
		t.Fatalf("record candidate: %v", err)
	}
	view, err := workflow.NewPlanningState(definition.Version, workflow.PhaseIntakeRegistered)
	if err != nil {
		t.Fatalf("new view: %v", err)
	}
	state := workflow.NewState(*view)
	state.RunID = "run-compose"
	state.ReviewSeries = set

	product := reviewFace(state).Actions[0]
	candidate := product.Candidates[0]
	dismiss := review.CorrectionInput{
		Action: review.ProductReview, DispatchID: candidate.DispatchID,
		RequirementRevision: candidate.RequirementRevision,
		ResultDigest:        candidate.ResultDigest,
		FindingID:           candidate.Findings[0].ID,
		Decision:            "DISMISS", Reason: "the blocker does not survive re-verification",
		Source: "face-walkthrough", UserAuthorized: true,
		ExpectedEffectiveRevision: product.EffectiveRevision,
	}
	set, err = review.ApplyCorrection(set, "run-compose", candidate.RequirementRevision, dismiss)
	if err != nil {
		t.Fatalf("face-composed dismissal: %v", err)
	}
	series, _ := set.Series(review.ProductReview)
	if series.Effective.Status != "PASS" || !series.FirstPass {
		t.Fatalf("the face-composed dismissal must conclude the series: %+v", series.Effective)
	}
	state.ReviewSeries = set
	if decision := reviewFace(state).Actions[0].Candidates[0].Findings[0].EffectiveDecision; decision != "DISMISS" {
		t.Fatalf("the effective decision must be face-visible after the dismissal: %q", decision)
	}
}

func TestReviewFaceMarksCandidatesWhoseFindingsCanStillChange(t *testing.T) {
	t.Parallel()
	const runID = "run-correctable"
	view, err := workflow.NewPlanningState(definition.Version, workflow.PhaseIntakeRegistered)
	if err != nil {
		t.Fatal(err)
	}
	state := workflow.NewState(*view)
	state.ReviewSeries = review.NewSetWithLimits(settings.DefaultRoundLimit, settings.DefaultRoundLimit, 1)
	record := func(dispatch, revision string) {
		t.Helper()
		state.ReviewSeries, _, err = review.RecordCandidate(state.ReviewSeries, runID, review.ProductReview,
			review.Dispatch{ID: dispatch, RequirementRevision: revision},
			review.Result{Status: "FAIL", Findings: []review.Finding{{Severity: "P1", Message: "blocker"}}},
			review.OperatorVerification{
				Checks:   []string{"binding", "completeness", "evidence", "locations", "normal-entry", "requirement-match", "scope", "severity"},
				Evidence: "operator verified the dispatch",
			})
		if err != nil {
			t.Fatal(err)
		}
	}
	correctable := func(want ...bool) {
		t.Helper()
		var got []bool
		for _, candidate := range reviewFace(state).Actions[0].Candidates {
			got = append(got, candidate.Correctable)
		}
		if !slices.Equal(got, want) {
			t.Fatalf("correctable candidates = %v, want %v", got, want)
		}
	}
	record("dispatch-1", "rev-1")
	correctable(true)
	record("dispatch-2", "rev-2")
	record("dispatch-3", "rev-2")
	correctable(false, true, true)
	product := reviewFace(state).Actions[0]
	invalid := product.Candidates[1]
	state.ReviewSeries, err = review.ApplyCorrection(state.ReviewSeries, runID, invalid.RequirementRevision, review.CorrectionInput{
		Action: review.ProductReview, DispatchID: invalid.DispatchID, RequirementRevision: invalid.RequirementRevision, ResultDigest: invalid.ResultDigest,
		Decision: "INVALIDATE_RESULT", Invalidity: "INVALID", Reason: "the round is unusable", Source: "engine-decide:invalidate",
		UserAuthorized: true, ExpectedEffectiveRevision: product.EffectiveRevision,
	})
	if err != nil {
		t.Fatal(err)
	}
	correctable(false, false, true)
}

func TestReviewFaceBindsSuccessiveCorrectionsToEachFinding(t *testing.T) {
	t.Parallel()
	const runID = "run-finding-decisions"
	set, _, err := review.RecordCandidate(review.NewSetWithLimits(settings.DefaultRoundLimit, settings.DefaultRoundLimit, 0), runID, review.ProductReview,
		review.Dispatch{ID: "dispatch-findings", RequirementRevision: "rev-1"},
		review.Result{Status: "FAIL", Findings: []review.Finding{
			{Severity: "P1", Message: "first blocker"},
			{Severity: "P1", Message: "second blocker"},
		}},
		review.OperatorVerification{
			Checks:   []string{"binding", "completeness", "evidence", "locations", "normal-entry", "requirement-match", "scope", "severity"},
			Evidence: "operator verified both findings",
		})
	if err != nil {
		t.Fatalf("record candidate: %v", err)
	}
	view, err := workflow.NewPlanningState(definition.Version, workflow.PhaseIntakeRegistered)
	if err != nil {
		t.Fatalf("new view: %v", err)
	}
	state := workflow.NewState(*view)
	state.RunID = runID
	state.ReviewSeries = set

	// 纠正输入的绑定信息全部取自公开面；调用方只选择 finding 和决定。
	decide := func(index int, decision, severity string) {
		t.Helper()
		product := reviewFace(state).Actions[0]
		candidate := product.Candidates[0]
		finding := candidate.Findings[index]
		next, err := review.ApplyCorrection(state.ReviewSeries, runID, candidate.RequirementRevision, review.CorrectionInput{
			Action: review.Action(product.Action), DispatchID: candidate.DispatchID,
			RequirementRevision: candidate.RequirementRevision,
			ResultDigest:        candidate.ResultDigest, FindingID: finding.ID,
			Decision: decision, Severity: severity, Supersedes: finding.EffectiveDecisionID,
			Reason: "user verified the finding", Source: "engine-decide:findings", UserAuthorized: true,
			ExpectedEffectiveRevision: product.EffectiveRevision,
		})
		if err != nil {
			t.Fatalf("finding %d %s from public projection: %v", index, decision, err)
		}
		state.ReviewSeries = next
	}
	for _, finding := range reviewFace(state).Actions[0].Candidates[0].Findings {
		if finding.EffectiveDecisionID != "" {
			t.Fatalf("unadjudicated finding has a decision identity: %+v", finding)
		}
	}
	decide(0, "CONFIRM", "")
	decide(1, "CONFIRM", "")
	product := reviewFace(state).Actions[0]
	first := product.Candidates[0].Findings[0]
	second := product.Candidates[0].Findings[1]
	if first.EffectiveDecisionID == "" || second.EffectiveDecisionID == "" || first.EffectiveDecisionID == second.EffectiveDecisionID {
		t.Fatalf("findings need distinct decision identities: %+v", product.Candidates[0].Findings)
	}

	for _, change := range []struct{ decision, severity string }{
		{"RESEVERITIZE", "P2"},
		{"DISMISS", ""},
	} {
		decide(0, change.decision, change.severity)
		product = reviewFace(state).Actions[0]
		updated := product.Candidates[0].Findings[0]
		if updated.EffectiveDecision != change.decision || updated.Severity != "P2" ||
			updated.EffectiveDecisionID == "" || updated.EffectiveDecisionID == first.EffectiveDecisionID {
			t.Fatalf("correction did not replace the projected decision: %+v", updated)
		}
		if untouched := product.Candidates[0].Findings[1]; !reflect.DeepEqual(untouched, second) {
			t.Fatalf("correction changed the other finding: got %+v, want %+v", untouched, second)
		}
		if product.EffectiveStatus != "FAIL" {
			t.Fatalf("the other confirmed P1 must remain blocking: %s", product.EffectiveStatus)
		}
		first = updated
	}
}

// TestReviewFaceProjectsRequirementState：当前权威需求 revision 与最近一次
// 修订确认（revision/classification/scope/来源）进入只读投影；只有受理
// 初始账目（或账本为空）时不带最近修订。
func TestReviewFaceProjectsRequirementState(t *testing.T) {
	t.Parallel()
	view, err := workflow.NewPlanningState(definition.Version, workflow.PhaseIntakeRegistered)
	if err != nil {
		t.Fatalf("new view: %v", err)
	}
	state := workflow.NewState(*view)
	state.ReviewSeries = review.NewSetWithLimits(settings.DefaultRoundLimit, settings.DefaultRoundLimit, 1)
	state.RunID = "run-requirement-face"
	state.IntakeConfirmationReceipt = &workflow.IntakeConfirmationReceipt{RequirementRevision: "rev-1"}

	// 只有回填的初始账目（或账本为空）时：投影带受理 revision、无最近修订。
	seeded := reviewFace(state)
	if seeded.RequirementRevision != "rev-1" || seeded.LastRequirementChange != nil {
		t.Fatalf("intake-only face = %+v", seeded)
	}

	state.RequirementRevisions = append(state.RequirementRevisions,
		workflow.ConfirmedRevision{Revision: "rev-1", Source: workflow.RequirementSourceIntake, Classification: workflow.RequirementClassificationIntake, StateRevision: 2},
		workflow.ConfirmedRevision{
			Revision: "rev-2", DeltaDigest: "sha256:delta", BaseRevision: "rev-1",
			Source: workflow.RequirementSourceUserInitiated, Classification: workflow.RequirementClassificationChanged,
			DecidedScope: []string{"product-review", "topology"}, RequestID: "req-change-1", StateRevision: 5,
		})
	decisions := []workflow.RequirementWorkDecision{{
		Work: workflow.RequirementWork{
			ActionID: "development-worker", Task: workflow.TaskKey{Node: "development", Step: "development.worker"},
			IssuedRevision: 3, RequirementRevision: "rev-1", ResultDigest: "sha256:development-result",
		},
		Disposition: workflow.RequirementWorkCarry, Reason: "the changed wording does not affect this result",
	}}
	state.RequirementRevisions[1].WorkDecisions = decisions
	face := reviewFace(state)
	if face.RequirementRevision != "rev-2" {
		t.Fatalf("requirement revision = %q, want rev-2", face.RequirementRevision)
	}
	change := face.LastRequirementChange
	if change == nil || change.Revision != "rev-2" || change.Classification != workflow.RequirementClassificationChanged ||
		change.Source != workflow.RequirementSourceUserInitiated || len(change.Scope) != 2 || change.Scope[0] != "product-review" || change.Scope[1] != "topology" {
		t.Fatalf("last change face = %+v", change)
	}
	if !reflect.DeepEqual(change.WorkDecisions, decisions) {
		t.Fatalf("confirmed per-work decisions = %+v, want %+v", change.WorkDecisions, decisions)
	}
	confirmedReason := decisions[0].Reason
	change.WorkDecisions[0].Reason = "caller edit"
	if state.RequirementRevisions[1].WorkDecisions[0].Reason != confirmedReason {
		t.Fatal("editing the projection changed the confirmed decision ledger")
	}
}

func TestFacadeProjectsWorkIdentitiesForRequirementDecisions(t *testing.T) {
	t.Parallel()
	f := newEngineRouteFacade(t, "work-decision-face")
	registry := definition.NewRegistry()
	for _, err := range []error{
		registry.RegisterHandler("development.worker", definition.RunnerAgentWorker),
		registry.RegisterCodec(workflow.WorkerInputCodec), registry.RegisterCodec(worker.OutputCodec),
		registry.RegisterPredicate("pred.review.post"),
	} {
		if err != nil {
			t.Fatalf("register worker: %v", err)
		}
	}
	worker, err := definition.NewAgentStep(
		definition.Header{ID: "development.worker", NodeID: "development", DefinitionVersion: definition.Version},
		definition.IO{InputCodec: workflow.WorkerInputCodec, OutputCodec: worker.OutputCodec, Postconditions: []definition.PredicateRef{{ID: "pred.review.post"}}},
		definition.AgentSpec{Handler: "development.worker", Reason: definition.ReasonCreativeImplementation, Timeout: 0})
	if err != nil {
		t.Fatalf("worker: %v", err)
	}
	compiled, err := definition.Compile(&definition.Definition{Version: definition.Version, EntryNode: "development", Steps: []definition.Step{worker}}, registry)
	if err != nil {
		t.Fatalf("compile worker: %v", err)
	}
	f.engine, err = runstate.New(f.store, workflow.Config{Definition: compiled, Registry: registry, Capacity: 4}, runstate.Sources{})
	if err != nil {
		t.Fatalf("worker engine: %v", err)
	}
	plan, _, err := f.engine.Plan(runstate.Observation{})
	if err != nil {
		t.Fatalf("worker plan: %v", err)
	}
	fingerprint := runstate.Observation{}
	issued, _, err := f.engine.IssueFromPlan(plan, workflow.Admission{Capacity: 4}, fingerprint)
	if err != nil || len(issued) != 1 {
		t.Fatalf("issue worker: %+v %v", issued, err)
	}
	run, err := f.Show()
	if err != nil {
		t.Fatalf("show: %v", err)
	}
	if len(run.RequirementWork) != 1 {
		t.Fatalf("show work = %+v", run.RequirementWork)
	}
	work := run.RequirementWork[0]
	if work.ActionID != issued[0].ActionID || work.Task.Step != "development.worker" || work.RequirementRevision != "rev-1" || work.IssuedRevision == 0 || work.ResultDigest != "" {
		t.Fatalf("show work identity = %+v", work)
	}
}

// TestReviewFaceProjectsGrantProvenance：每条额外轮授权都以 id/reason/占用
// 态投影——占用态随整轮失效回收而回落，未占用授权在位则如实可见。
func TestReviewFaceProjectsGrantProvenance(t *testing.T) {
	t.Parallel()
	runID := "run-grants"
	verification := review.OperatorVerification{
		Checks:   []string{"binding", "completeness", "evidence", "locations", "normal-entry", "requirement-match", "scope", "severity"},
		Evidence: "operator verified the dispatch",
	}
	set := review.NewSetWithLimits(settings.DefaultRoundLimit, settings.DefaultRoundLimit, 0)
	for round := 1; round <= 3; round++ {
		next, _, err := review.RecordCandidate(set, runID, review.ProductReview,
			review.Dispatch{ID: "dispatch-" + string(rune('0'+round)), RequirementRevision: "rev-1"},
			review.Result{Status: "PASS"}, verification)
		if err != nil {
			t.Fatalf("record round %d: %v", round, err)
		}
		set = next
	}
	// 三轮自动容量耗尽、未授权：façade 面如实可见 Remaining=0 与"需要用
	// 户"（签发闸扣发期间用户看到的就是这个面）。
	exhaustedView, err := workflow.NewPlanningState(definition.Version, workflow.PhaseIntakeRegistered)
	if err != nil {
		t.Fatalf("new view: %v", err)
	}
	exhaustedState := workflow.NewState(*exhaustedView)
	exhaustedState.RunID = runID
	exhaustedState.ReviewSeries = set
	exhausted := reviewFace(exhaustedState).Actions[0]
	if exhausted.Remaining != 0 || exhausted.NextRoundRequirement != "USER_DECISION_REQUIRED" {
		t.Fatalf("exhausted capacity face = %+v", exhausted)
	}

	set, err = review.AppendAuthorization(set, runID, review.ProductReview, "fourth round for the open concern")
	if err != nil {
		t.Fatalf("grant: %v", err)
	}
	set, err = review.BindDispatch(set, runID, review.ProductReview, "dispatch-4", nil)
	if err != nil {
		t.Fatalf("bind fourth: %v", err)
	}
	series, _ := set.Series(review.ProductReview)
	fourthGrantID := series.Authorizations[0].ID
	next, _, err := review.RecordCandidate(set, runID, review.ProductReview,
		review.Dispatch{ID: "dispatch-4", RequirementRevision: "rev-1", AuthorizationID: fourthGrantID},
		review.Result{Status: "FAIL", Findings: []review.Finding{{Severity: "P2", Message: "advisory concern"}}}, verification)
	if err != nil {
		t.Fatalf("record fourth: %v", err)
	}
	set = next
	set, err = review.AppendAuthorization(set, runID, review.ProductReview, "fifth round while the concern stays open")
	if err != nil {
		t.Fatalf("grant: %v", err)
	}
	set, err = review.BindDispatch(set, runID, review.ProductReview, "dispatch-5", nil)
	if err != nil {
		t.Fatalf("bind fifth: %v", err)
	}

	view, err := workflow.NewPlanningState(definition.Version, workflow.PhaseIntakeRegistered)
	if err != nil {
		t.Fatalf("new view: %v", err)
	}
	state := workflow.NewState(*view)
	state.RunID = runID
	state.ReviewSeries = set

	face := reviewFace(state)
	grants := face.Actions[0].Grants
	if len(grants) != 2 {
		t.Fatalf("grants = %d, want the occupied and the fresh one", len(grants))
	}
	if grants[0].ID != fourthGrantID || grants[0].Reason != "fourth round for the open concern" || !grants[0].Occupied {
		t.Fatalf("occupied grant face = %+v", grants[0])
	}
	if grants[1].ID == fourthGrantID || grants[1].Reason != "fifth round while the concern stays open" || grants[1].Occupied {
		t.Fatalf("unoccupied grant face = %+v", grants[1])
	}
	if readiness := face.Actions[1]; len(readiness.Grants) != 0 {
		t.Fatalf("readiness grants = %+v, want none", readiness.Grants)
	}
}

// TestMinimalSelectionRunCarriesReviewFace：仅启用 product-review 的 run 的
// show 投影带完整审查面（两条初始 series、无拓扑、无路线选择）；终态（abort）
// 后审查面与所选节点仍保留。
func TestMinimalSelectionRunCarriesReviewFace(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	verifiedStartFixture(t, root)
	configureFlowNodes(t, root, "start-readiness", "development", "qa", "gate", "repair")
	request := StartRequest{
		RunID: "minimal-review-face", BaseSnapshot: testkit.FrozenSnapshot, DefinitionSource: DefaultDefinitionSource,
		DefinitionDigest: definition.WorkflowDefinitionDigest, IntakeConfirmationReceipt: testReceipt(),
	}
	f, run, err := startWithSelectedIntake(t, StartOptions{Root: testkit.WithVCSRunner(root, testkit.NewFrozenGitRepo()), Request: request, Admission: testAdmission(t, root, "target-1", "sha256:package", fixtureProvider)})
	if err != nil {
		t.Fatalf("start: %v", err)
	}
	if len(run.Review.Actions) != 2 {
		t.Fatalf("review actions = %d, want both series", len(run.Review.Actions))
	}
	if face := run.Review.Actions[0]; face.Completed != 0 || face.BaseLimit != 3 || face.Remaining != 3 ||
		face.NextRoundRequirement != "AUTOMATIC_CAPACITY" || face.EffectiveStatus != "PENDING" {
		t.Fatalf("initial product-review face = %+v", face)
	}
	snapshot, err := f.engine.Load()
	if err != nil {
		t.Fatal(err)
	}
	gates, err := configurationGates(f.admission.Target, f.root)()
	if err != nil {
		t.Fatal(err)
	}
	if run.Review.Topology != nil || run.Review.RouteConfirmed ||
		!reflect.DeepEqual(run.Review.SelectedGates, run.Configuration.SelectedGates(gates)) ||
		!reflect.DeepEqual(run.Review.SelectedGates, snapshot.State.AppliedConfigurations[0].SelectedGates) ||
		!reflect.DeepEqual(run.FlowSelection.Disabled, []string{"start-readiness", "development", "qa", "gate", "repair"}) {
		t.Fatalf("minimal selection run lost its configuration facts or confirmed a route: %+v", run.Review)
	}
	completed, err := abortVerifiedRun(t, f)
	if err != nil {
		t.Fatalf("terminal drive: %v", err)
	}
	if completed.Status != "ABORTED" {
		t.Fatalf("terminal status = %s", completed.Status)
	}
	if len(completed.Review.Actions) != 2 || completed.Review.RouteConfirmed {
		t.Fatalf("terminal review face = %+v", completed.Review)
	}
}

func TestReviewProjectionRetiresUnadmittedReportAfterLaterResult(t *testing.T) {
	view, err := workflow.NewPlanningState(definition.Version, workflow.PhaseProductReview)
	if err != nil {
		t.Fatal(err)
	}
	state := workflow.NewState(*view)
	state.ReviewSeries = review.NewSetWithLimits(settings.DefaultRoundLimit, settings.DefaultRoundLimit, 1)
	report := func(id string, issued uint64) workflow.WorkerResult {
		state.DispatchIssueRevisions[id] = issued
		return workflow.WorkerResult{WorkerResultPayload: workflow.WorkerResultPayload{ActionID: id, Review: &workflow.ReviewResultEvidence{Action: review.StartReadiness, Status: "FAIL", GranularityReview: commandPlan()}}}
	}
	reject := func(id string, issued uint64) {
		state.Results[id] = report(id, issued)
		state.RejectedResults[id] = workflow.RejectedResult{Status: "REJECTED_INVALID_RESULT", Reason: "omitted source"}
	}
	visible := func(want ...string) {
		t.Helper()
		var got []string
		for _, item := range reviewFace(state).Actions[1].Unadmitted {
			got = append(got, item.DispatchID)
		}
		if !slices.Equal(got, want) {
			t.Fatalf("unadmitted reports = %v, want %v", got, want)
		}
	}
	reject("z-first", 3)
	visible("z-first")
	state.Results["a-second"] = report("a-second", 7)
	visible("a-second")
	state.ReviewSeries.StartReadiness.RawCandidates = []review.RawCandidate{{DispatchID: "a-second"}}
	visible()
	reject("b-third", 9)
	visible("b-third")
}

func TestReviewProjectionKeepsOriginalReportsBeforeAdmission(t *testing.T) {
	view, err := workflow.NewPlanningState(definition.Version, workflow.PhaseProductReview)
	if err != nil {
		t.Fatal(err)
	}
	state := workflow.NewState(*view)
	state.ReviewSeries = review.NewSetWithLimits(settings.DefaultRoundLimit, settings.DefaultRoundLimit, 1)
	state.Results["source-report"] = workflow.WorkerResult{WorkerResultPayload: workflow.WorkerResultPayload{ActionID: "source-report", Review: &workflow.ReviewResultEvidence{Action: review.ProductReview, RequirementRevision: "reviewed-revision", Status: "PASS", Message: "Complete original conclusion without findings"}}}
	state.StagedResults["metered-report"] = workflow.WorkerResult{WorkerResultPayload: workflow.WorkerResultPayload{ActionID: "metered-report", Review: &workflow.ReviewResultEvidence{Action: review.StartReadiness, RequirementRevision: "other-revision", Status: "FAIL", GranularityReview: commandPlan(), Message: "Original report while source accounting settles", Findings: []review.Finding{{Severity: "P1", Message: "Original concern"}}}}}
	face := reviewFace(state)
	product, technical := face.Actions[0].Unadmitted, face.Actions[1].Unadmitted
	if len(product) != 1 || product[0].Message != "Complete original conclusion without findings" || product[0].Status != "PASS" || product[0].Admission != "PENDING" || len(product[0].Findings) != 0 || len(technical) != 1 || technical[0].Message != "Original report while source accounting settles" || technical[0].Findings[0].Message != "Original concern" || technical[0].RequirementRevision != "other-revision" {
		t.Fatal("original reports became invisible before admission", face)
	}
	state.RejectedResults["source-report"] = workflow.RejectedResult{Status: "REJECTED_INVALID_RESULT", Reason: "问题：The review omitted the selected source.\n影响：The conclusion cannot cover the confirmed scope.\n建议改法：Read the selected source and resubmit the review.", ActualError: "The review omitted the selected source.", DeferralImpact: "The conclusion cannot cover the confirmed scope.", SuggestedChange: "Read the selected source and resubmit the review."}
	face = reviewFace(state)
	projected := face.Actions[0].Unadmitted[0]
	original := state.RejectedResults["source-report"]
	if projected.Reason != original.Reason || projected.ActualError != "The review omitted the selected source." || projected.DeferralImpact != "The conclusion cannot cover the confirmed scope." || projected.SuggestedChange != "Read the selected source and resubmit the review." {
		t.Fatal("rejected review lost original evidence or structured explanation", projected)
	}
}
