package app

import (
	"cmp"
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	goruntime "runtime"
	"slices"
	"strings"
	"testing"
	"time"

	"formal-gates/internal/app/runstate"
	"formal-gates/internal/engine/definition"
	"formal-gates/internal/engine/persistence"
	developmentplan "formal-gates/internal/engine/plan"
	"formal-gates/internal/engine/qa"
	"formal-gates/internal/engine/review"
	"formal-gates/internal/engine/testkit"
	commandfixture "formal-gates/internal/engine/testkit/command"
	"formal-gates/internal/engine/vcs"
	"formal-gates/internal/engine/worker"
	"formal-gates/internal/engine/workflow"
	"formal-gates/internal/host"
	"formal-gates/internal/settings"
)

// Semantic fixtures bind an explicit generic platform that runs its own
// children; execution and lifecycle evidence retain the same provider identity
// as their issued calls.
const fixtureProvider = "engine"

func init() {
	descriptor, err := host.Lookup(host.Default)
	if err != nil {
		panic(err)
	}
	platform := descriptor
	platform.ID, platform.Aliases = fixtureProvider, nil
	platform.Installable, platform.Configuration = false, nil
	platform.Children = &host.ChildWorkers{}
	if err := host.Register(&platform); err != nil {
		panic(err)
	}
}

const validationDocument = "# Delivery\n\n## 需求点\n\n### REQ-001：命令\n\n#### 要求\n命令验证输入。\n\n#### 验收条件\n- AC-001：正常输入成功，错误输入拒绝。\n\n#### 来源\n用户要求。\n"

type validationDriver struct {
	mockNative               bool
	fixtureTool              string
	fixtureEnvironment       string
	fixtureQAResults         map[string]workflow.CheckEvidence
	fixtureCandidateObserver func(workflow.HostActionIntent, workflow.CandidateParameters) workflow.Event
	t                        *testing.T
	f                        *Application
	run                      Run
	seq                      int
	revision                 string
	// provider 是本 driver 的宿主 provider 身份（事件/回执按它提交）；缺省
	// fixtureProvider，可计量 provider（transcript 计量链）按需覆写。
	provider string
	session  Session
	// git 是本 driver 场景固定的 Git provider（root＋注入 runner）：候选回执
	// 的身份/树摘要取自它——reopen 后的 façade 持生产 exec runner，测试替身
	// 不随重开丢失。frozen 非空时 materialize 冻结候选提交，保持目标 HEAD。
	git    *vcs.Provider
	frozen *testkit.FrozenGitRepo
	// routeRedos 记录本 driver 已走过的路线重走次数：每次重走需要一个
	// 全新的需求文档 revision（账本要求严格单调），递增换行数产生唯一
	// revision。
	routeRedos int
	// interruptControls ends each review verification control after its
	// durable acceptance, as a process stopped before the consumer advances
	// the run; the test recovers through the reopened run.
	interruptControls bool
}

// host 返回本 driver 使用的宿主 provider 身份。
func (d *validationDriver) host() string {
	if d.provider != "" {
		return d.provider
	}
	return d.f.admission.Provider
}

func (d *validationDriver) eventID() workflow.EventID {
	d.seq++
	return workflow.EventID(fmt.Sprintf("event-%d", d.seq))
}

// bindAdjudication gives a first adjudication the digest of the findings the
// run currently presents, as the main agent's prepared judgment carries it.
func (d *validationDriver) bindAdjudication(e workflow.Event) workflow.Event {
	d.t.Helper()
	if e.Observation == nil || e.Observation.Validation == nil || e.Observation.Validation.Kind != "ADJUDICATE" || e.Observation.Validation.InputDigest != "" {
		return e
	}
	current, err := d.f.currentOrTerminalState()
	if err != nil {
		d.t.Fatal(err)
	}
	if pending := current.State.PendingAdjudication(d.f.definition); pending != nil {
		observation, payload := *e.Observation.Validation, *e.Observation
		observation.InputDigest = pending.Digest
		payload.Validation = &observation
		e.Observation = &payload
	}
	return e
}

// rejectAdjudication submits a first adjudication carrying the shown digest and
// requires the engine to refuse it for the given reason without writing state.
func (d *validationDriver) rejectAdjudication(wave, reason string, resolutions ...workflow.FindingResolution) {
	d.t.Helper()
	before, err := d.f.engine.Load()
	if err != nil {
		d.t.Fatal(err)
	}
	event := d.bindAdjudication(workflow.Event{ID: d.eventID(), Kind: workflow.KindOperatorObservation, Observation: &workflow.OperatorObservationPayload{Subject: wave, Validation: &workflow.ValidationObservation{Kind: "ADJUDICATE", Findings: resolutions}}})
	_, _, err = d.f.Submit(event)
	after, _ := d.f.engine.Load()
	if err == nil || !strings.Contains(err.Error(), reason) || !reflect.DeepEqual(before, after) {
		d.t.Fatalf("adjudication was not refused for %q without writes: %v", reason, err)
	}
}

// adjudicate submits one first adjudication covering every given finding.
func (d *validationDriver) adjudicate(wave string, resolutions ...workflow.FindingResolution) workflow.Acceptance {
	d.t.Helper()
	return d.submit(workflow.Event{Kind: workflow.KindOperatorObservation, Observation: &workflow.OperatorObservationPayload{Subject: wave, Validation: &workflow.ValidationObservation{Kind: "ADJUDICATE", Findings: resolutions}}})
}

func (d *validationDriver) submit(e workflow.Event) workflow.Acceptance {
	d.t.Helper()
	e = d.bindAdjudication(e)
	if e.ID == "" {
		e.ID = d.eventID()
	}
	var facts []workflow.ExecutionObservation
	if e.Result != nil && e.Result.Execution.ExecutionID == "" {
		operation, err := fixtureExecution(d.t, d.f, e.Result.ActionID)
		if err != nil {
			d.t.Fatal(err)
		}
		e.Result.Execution = operation.Ref
		continuation := e.Result.Validation != nil && (e.Result.Validation.Status == "CONTINUE" || e.Result.Validation.Checkpoint)
		if !continuation {
			ended := fixtureExecutionFact(d.t, d.f, operation, workflow.ExecutionEnded, workflow.ExecutionCompleted, string(d.eventID()))
			facts = append(facts, *ended.Execution)
		}
	}
	var a workflow.Acceptance
	var r Run
	var err error
	if len(facts) != 0 {
		a, r, _, err = d.f.submit(e, "", false, facts...)
		if err == nil && !d.mockNative {
			var advanced AdvanceResult
			advanced, err = d.f.AdmitAndAdvance(context.Background(), Session{ObserveOnly: true})
			r, err = advanced.Run, errors.Join(err, advanced.Failures[d.f.runID])
		}
	} else if d.mockNative {
		current, loadErr := d.f.engine.Load()
		if loadErr != nil {
			d.t.Fatal(loadErr)
		}
		if current.State.UserControlRequired(e) {
			a, r, err = submitDirectUser(d.t, d.f, e)
		} else {
			a, r, _, err = d.f.submit(e, "", false)
		}
	} else {
		a, r, err = submitFixtureEvent(d.t, d.f, e)
	}
	if err != nil {
		d.t.Fatalf("submit %s: %v", e.Kind, err)
	}
	d.run = r
	return a
}

// admit records an event through admission alone, leaving the effects it
// enables for the test to drive.
func (d *validationDriver) admit(e workflow.Event) workflow.Acceptance {
	d.t.Helper()
	e = d.bindAdjudication(e)
	accepted, run, _, err := d.f.submit(e, "", false)
	if err != nil {
		d.t.Fatalf("admit %s: %v", e.Kind, err)
	}
	d.run = run
	return accepted
}

func (d *validationDriver) drive() {
	d.t.Helper()
	for {
		var r Run
		var err error
		if d.mockNative {
			snapshot, loadErr := d.f.engine.Load()
			if loadErr != nil {
				d.t.Fatal(loadErr)
			}
			if err := d.f.recordIntakeReceipt(snapshot.State); err != nil {
				d.t.Fatal(err)
			}
			_, _, err = d.f.engine.Drive(runstate.Observation{})
			if err == nil {
				r, err = d.f.project(nil)
			}
		} else {
			r, err = d.f.Drive()
		}
		if err != nil {
			d.t.Fatal(err)
		}
		d.run = r
		if d.mockNative {
			if d.observeFixtureAdapter() {
				continue
			}
			return
		}
		waiting := false
		if r.Next.Kind == workflow.KindHostAction && r.Next.HostAction != nil {
			for _, intent := range r.AdapterIntents {
				if intent.Adapter != nil && intent.Adapter.Operation == "op.check" && slices.Contains(r.Next.HostAction.Steps, intent.Step) {
					waiting = true
					break
				}
			}
		}
		if !waiting {
			return
		}
		time.Sleep(100 * time.Millisecond)
	}
}

func (d *validationDriver) receipt(id string) {
	d.t.Helper()
	operation, err := fixtureExecution(d.t, d.f, id, d.session)
	if err != nil {
		d.t.Fatal(err)
	}
	snapshot, err := d.f.engine.Load()
	if err != nil {
		d.t.Fatal(err)
	}
	_, execution, err := snapshot.State.Execution(operation.Ref)
	if err != nil {
		d.t.Fatal(err)
	}
	if execution.Reference.Provider == "" {
		d.submit(fixtureExecutionFact(d.t, d.f, operation, workflow.ExecutionStarted, "", string(d.eventID())))
	}
}

func (d *validationDriver) completeWorkerTerminations() {
	d.t.Helper()
	for {
		var intent workflow.HostActionIntent
		for _, candidate := range d.run.AdapterIntents {
			if candidate.Terminate != nil {
				intent = candidate
				break
			}
		}
		if intent.Terminate == nil {
			return
		}
		operation, err := d.f.ExecutionOperation(intent.Terminate.Execution)
		if err != nil {
			d.t.Fatal(err)
		}
		d.submit(fixtureExecutionFact(d.t, d.f, operation, workflow.ExecutionEnded, workflow.ExecutionCancelled, string(d.eventID())))
	}
}
func (d *validationDriver) businessEvent(id string, p workflow.ValidationResult) workflow.Event {
	d.t.Helper()
	d.receipt(id)
	worker, issued := driverState(d.t, d).WorkerInput(id, d.f.definition)
	if !issued {
		d.t.Fatalf("positive business fixture has no signed worker input: %s", id)
	}
	if p.Status == "PASS" || p.Status == "FAIL" {
		if p.GranularityReview != nil {
			fixturePlanRequirements(p.GranularityReview, worker.RequirementPoints)
		}
		if p.Development != nil && p.Development.Completion == nil && p.GranularityReview == nil && worker.Validation != nil && worker.Validation.Repair != nil && p.Development.RequirementResults == nil {
			p.Development.RequirementResults = fixtureImplementedPoints(worker.Validation.Repair.RequiredPoints, p.Development.Summary)
		}
		if p.Development != nil && p.Development.Completion != nil && p.Development.Completion.RequirementResults == nil {
			p.Development.Completion.RequirementResults = fixtureImplementedPoints(worker.RequirementPoints, p.Development.Summary)
		}
		if worker.Validation != nil && worker.Validation.Gate != nil && p.RequirementResults == nil {
			p.RequirementResults = fixtureGatePointDecisions(worker.RequirementPoints, worker.Validation.Gate.Candidate.Identity, p.Findings)
		}
	}
	return workflow.Event{Kind: workflow.KindWorkerResult, Result: &workflow.WorkerResultPayload{ActionID: id, Provider: d.host(), Outcome: workflow.OutcomePass, PayloadDigest: string(d.eventID()), Validation: &p}}
}

func (d *validationDriver) business(id string, p workflow.ValidationResult) {
	d.t.Helper()

	d.submit(d.businessEvent(id, p))
	if d.mockNative && p.Development != nil {
		d.drive()
	}
}

// recordBusinessResult establishes the original result/termination facts before
// the next native effect, so tests can interrupt that effect's real boundary.
func (d *validationDriver) recordBusinessResult(id string, value workflow.ValidationResult) {
	d.t.Helper()
	event := d.businessEvent(id, value)
	event.ID = d.eventID()
	operation, err := fixtureExecution(d.t, d.f, id)
	if err != nil {
		d.t.Fatal(err)
	}
	event.Result.Execution = operation.Ref
	ended := fixtureExecutionFact(d.t, d.f, operation, workflow.ExecutionEnded, workflow.ExecutionCompleted, string(d.eventID()))
	accepted, run, _, err := d.f.submit(event, "", false, *ended.Execution)
	if err != nil || accepted.Status != "ACCEPTED" {
		d.t.Fatal("original business fact was not accepted", accepted, err)
	}
	d.run = run
}
func (d *validationDriver) routeAskIndex(kind workflow.ControlKind, gates []string) int {
	return slices.IndexFunc(d.run.PendingAsks, func(pending PendingAskFace) bool {
		return kind == workflow.ControlSelectRoute && pending.Control == kind && slices.Equal(pending.RouteGates, gates)
	})
}

func (d *validationDriver) control(kind workflow.ControlKind, choice string, p workflow.ReviewDecisionPayload) {
	d.t.Helper()

	id := d.eventID()
	var e workflow.Event
	var err error
	if kind == workflow.ControlSelectRoute && p.Route != nil {
		e, err = workflow.NewRouteRequestEvent(id, p.Route.Gates, workflow.AskOption{ID: workflow.AskOptionID(choice), Label: choice})
	} else {
		e = testkit.RequestEvent(id, kind, workflow.AskOption{ID: workflow.AskOptionID(choice), Label: choice})
	}
	if err != nil {
		d.t.Fatal(err)
	}
	if i := d.routeAskIndex(kind, e.Request.RouteGates); i >= 0 {
		id = workflow.EventID(d.run.PendingAsks[i].RequestID)
	} else {
		d.submit(e)
	}
	var token string
	for _, a := range d.run.PendingAsks {
		if a.RequestID == string(id) {
			token = a.Token
		}
	}
	e, err = workflow.NewReviewDecideEvent(d.eventID(), workflow.RequestID(id), token, workflow.AskOptionID(choice), p)
	if err != nil {
		d.t.Fatal(err)
	}
	d.submit(e)
}
func startValidationDriver(t *testing.T, inventory *workflow.CoverageInventory) *validationDriver {
	return startValidationDriverAt(t, t.TempDir(), fixtureProvider, inventory)
}
func startValidationDriverAt(t *testing.T, root, provider string, inventory *workflow.CoverageInventory) *validationDriver {
	repo := testkit.NewFrozenGitRepo()
	d := startValidationDriverAtVCS(t, root, provider, repo, testkit.FrozenSnapshot, inventory)
	d.frozen = repo
	return d
}

// startValidationDriverAtVCS 以注入的 Git runner 与显式 base 身份建立验证
// 驱动；真仓链路传 nil runner（生产 exec），base 由调用方从仓库解析。
func startValidationDriverAtVCS(t *testing.T, root, provider string, runner vcs.Runner, base string, inventory *workflow.CoverageInventory, solutionPaths ...string) *validationDriver {
	t.Helper()
	sum := sha256.Sum256([]byte(validationDocument))
	// 修订语言＝裸 hex：与 intake 工件绑定校验和 QA 工作区登记的重算同源。
	revision := fmt.Sprintf("%x", sum)
	if err := os.WriteFile(filepath.Join(root, "requirements.md"), []byte(validationDocument), 0600); err != nil {
		t.Fatal(err)
	}
	solution := ""
	if len(solutionPaths) > 0 {
		solution = solutionPaths[0]
	}
	if source, err := host.Lookup(provider); err == nil && source.Installable && len(source.Configuration) != 0 {
		testkit.ConfigureNativePaths(t, root, provider)
	}
	preview, err := prepareIdentifiedIntake(t, root, "requirements.md", solution, nil, true)
	if err != nil {
		t.Fatal(err)
	}
	receipt := preview.IntakeCandidate
	if inventory != nil {
		receipt.Coverage = inventory
		if err := CompleteIntakeClarification(&receipt); err != nil {
			t.Fatal(err)
		}
		receipt.Digest = receipt.ClarificationDigest
	}
	_, mocked := runner.(*testkit.FrozenGitRepo)
	var f *Application
	var r Run
	if mocked {
		f, r, err = abstractValidationFacade(t, root, provider, runner, base, receipt)
	} else {
		ensureEditableConfiguration(t, root)
		f, r, err = startWithSelectedIntake(t, StartOptions{Owner: OwnerBinding{Session: "22222222-2222-4222-8222-222222222222"}, Root: testkit.WithVCSRunner(root, runner), ArtifactRoot: root, Capacity: 16, Admission: testAdmission(t, root, "candidate", "sha256:package", provider), Request: StartRequest{RunID: "validation", Provider: provider, BaseSnapshot: base, IntakeConfirmationReceipt: receipt}})
	}
	if err != nil {
		t.Fatal(err)
	}
	d := &validationDriver{t: t, f: f, run: r, revision: revision, provider: provider, git: vcs.New(root, runner), mockNative: mocked}
	d.drive()
	if d.mockNative {
		d.submit(workflow.Event{Kind: workflow.KindOperatorObservation, Observation: &workflow.OperatorObservationPayload{Subject: revision, Validation: &workflow.ValidationObservation{Kind: "REQUIREMENT", RequirementRevision: revision, Document: validationDocument}}})
	}
	return d
}
func newValidationDriver(t *testing.T, gates ...string) *validationDriver {
	return configuredValidationDriver(t, nil, gates...)
}
func configuredValidationDriver(t *testing.T, inventory *workflow.CoverageInventory, gates ...string) *validationDriver {
	return plannedValidationDriver(t, inventory, commandPlan(), gates...)
}

// routeDecisionForGates pins the candidate catalogue and the requested obligations.
func routeDecisionForGates(gates []string) developmentplan.RouteDecision {
	candidates := []string{"blackbox", "whitebox"}
	for _, gate := range gates {
		if !slices.Contains(candidates, gate) {
			candidates = append(candidates, gate)
		}
	}
	return developmentplan.RouteDecision{Gates: candidates, Selected: gates}
}
func plannedValidationDriver(t *testing.T, inventory *workflow.CoverageInventory, plan *developmentplan.GranularityReview, gates ...string) *validationDriver {
	return plannedValidationDriverAt(t, t.TempDir(), fixtureProvider, inventory, plan, gates...)
}
func plannedValidationDriverAt(t *testing.T, root, provider string, inventory *workflow.CoverageInventory, plan *developmentplan.GranularityReview, gates ...string) *validationDriver {
	repo := testkit.NewFrozenGitRepo()
	d := plannedValidationDriverAtVCS(t, root, provider, repo, testkit.FrozenSnapshot, inventory, plan, gates...)
	d.frozen = repo
	return d
}

// passPreDevelopmentReviews 完成两条开发前审查系列的 PASS 轮（产品审→
// start-readiness，后者携结构化粒度计划），驱动至拓扑确认起点。
func passPreDevelopmentReviews(t *testing.T, d *validationDriver, plan *developmentplan.GranularityReview, actions ...review.Action) {
	t.Helper()
	if len(actions) == 0 {
		actions = []review.Action{review.ProductReview, review.StartReadiness}
	}
	for _, action := range actions {
		submitPreDevelopmentReview(t, d, plan, action)
		d.drive()
	}
}

func submitPreDevelopmentReview(t *testing.T, d *validationDriver, plan *developmentplan.GranularityReview, action review.Action, findings ...review.Finding) {
	t.Helper()
	id := ""
	for key, pending := range d.run.PendingActions {
		if pending.ReviewSeries == action {
			id = key
		}
	}
	if id == "" {
		t.Fatalf("missing %s dispatch: %+v", action, d.run)
	}
	if d.host() != fixtureProvider {
		// The source belongs to this exact execution and is sampled at completion.
		d.meteredSpawn(d.f.root, id)
	} else {
		d.receipt(id)
	}
	e, err := workflow.NewReviewWorkerResultEvent(d.eventID(), id, d.host(), string(d.eventID()), workflow.ReviewResultEvidence{GranularityReview: func() *developmentplan.GranularityReview {
		if action == review.StartReadiness {
			worker, issued := driverState(t, d).WorkerInput(id, d.f.definition)
			if !issued {
				t.Fatal("readiness fixture lacks its issued input")
			}
			fixturePlanRequirements(plan, worker.RequirementPoints)
			return plan
		}
		return nil
	}(), Action: action, DispatchID: id, RequirementRevision: d.revision, Status: "PASS", Findings: append([]review.Finding{}, findings...)})
	if err != nil {
		t.Fatal(err)
	}
	d.submit(e)
	verifyReviewFixture(t, d, e)
}

// plannedValidationDriverAtVCS 以注入的 Git runner 建立已过审查/拓扑/路线/需
// 求确认的驱动（runner nil＝生产 exec，用于真仓链路）。
func plannedValidationDriverAtVCS(t *testing.T, root, provider string, runner vcs.Runner, base string, inventory *workflow.CoverageInventory, plan *developmentplan.GranularityReview, gates ...string) *validationDriver {
	t.Helper()
	d := startValidationDriverAtVCS(t, root, provider, runner, base, inventory)
	passPreDevelopmentReviews(t, d, plan)

	d.confirmRoute(routeDecisionForGates(gates))
	d.drive()
	return d
}

// meteredSpawn binds zero usage to the exact issued native execution.
func (d *validationDriver) meteredSpawn(root, id string) {
	d.t.Helper()
	operation, err := fixtureExecution(d.t, d.f, id, d.session)
	if err != nil {
		d.t.Fatal(err)
	}
	transcript := filepath.Join(operation.Directory, "native-usage.jsonl")
	writeTranscript(d.t, transcript, []string{`{"type":"assistant","uuid":"metered-zero","message":{"usage":{"input_tokens":0,"output_tokens":0,"cache_read_input_tokens":0}}}`})
	prior := d.f.dependencies.NativeUsageSource
	d.f.dependencies.NativeUsageSource = func(provider, directory string, handle workflow.NativeHandle, request []byte) (string, error) {
		if directory == operation.Directory && provider == installProvider(operation.Provider) {
			return transcript, nil
		}
		if prior == nil {
			return "", fmt.Errorf("fixture has no original usage source")
		}
		return prior(provider, directory, handle, request)
	}
	d.receipt(id)
}

func (d *validationDriver) action(handler string) (string, workflow.ValidationInput) {
	d.t.Helper()
	for i := 0; i < 2; i++ {
		for id, input := range d.run.ValidationInputs {
			if input.Handler == handler {
				return id, input
			}
		}
		if i == 0 {
			d.drive()
		}
	}
	d.t.Fatalf("missing %s; inputs=%+v, next=%+v, validation=%+v", handler, d.run.ValidationInputs, d.run.Next, d.run.Validation)
	return "", workflow.ValidationInput{}
}

// issuedMaterial publishes the pending actions' frozen materials through a
// production drive and returns the one issued for action.
func (d *validationDriver) issuedMaterial(action string) workflow.WorkerMaterial {
	d.t.Helper()
	run, err := d.f.Drive()
	if err != nil {
		d.t.Fatal(err)
	}
	d.run = run
	material, ok := run.WorkerMaterials[action]
	if !ok {
		d.t.Fatalf("action %s has no issued material", action)
	}
	return material
}

func (d *validationDriver) materialize() {
	d.t.Helper()
	d.drive()
	if !d.mockNative {
		return
	}
	snapshot := driverState(d.t, d)
	ids := make([]string, 0, len(d.run.AdapterIntents))
	for id := range d.run.AdapterIntents {
		ids = append(ids, id)
	}
	slices.SortFunc(ids, func(a, b string) int {
		return cmp.Compare(d.run.AdapterIntents[a].Revision, d.run.AdapterIntents[b].Revision)
	})
	for _, id := range ids {
		intent := d.run.AdapterIntents[id]
		if intent.Adapter == nil || intent.Adapter.Operation != "op.candidate" {
			continue
		}
		if !snapshot.NativeActionWritable(intent, d.f.definition) {
			continue
		}
		data, _ := json.Marshal(intent.Adapter.Params)
		var p workflow.CandidateParameters
		if err := json.Unmarshal(data, &p); err != nil {
			d.t.Fatal(err)
		}
		if p.Stage == "PROMOTION" {
			continue
		}
		d.fixtureCandidate(id, intent, p)
		d.drive()
		return
	}
	d.t.Fatalf("missing candidate intent: %+v", d.run)
}
func simpleManifest(input workflow.ValidationInput) qa.AcceptanceManifest {
	m := input.Manifest
	app := []string{"./app"}
	if goruntime.GOOS == "windows" {
		app = []string{"cmd.exe", "/D", "/S", "/C", `.\app.cmd`}
	}
	m.Cases = []qa.AcceptanceCase{{Operations: []qa.Operation{{Kind: qa.OperationArgv, Argv: append(slices.Clone(app), "run", "valid")}}, CaseID: "normal", Scenario: "SUCCESS", PublicEntry: "app run", Preconditions: "clean project", Steps: "run with valid input", Oracle: "exits zero"}, {Operations: []qa.Operation{{Kind: qa.OperationArgv, Argv: append(slices.Clone(app), "run", "invalid")}}, CaseID: "invalid", Scenario: "FAILURE", PublicEntry: "app run", Preconditions: "clean project", Steps: "run with invalid input", Oracle: "rejects invalid input"}}
	for _, c := range m.Cases {
		m.Edges = append(m.Edges, qa.CoverageEdge{SourceID: "REQ-001", PointID: "AC-001", CaseID: c.CaseID})
	}
	return m
}
func approvedReview(m qa.AcceptanceManifest) qa.ReviewResult {
	r := qa.ReviewResult{Binding: m.Binding, Scope: qa.ScopeFull, SetStatus: qa.StatusPass}
	for _, s := range m.Sources {
		r.SourceDecisions = append(r.SourceDecisions, qa.ReviewDecision{ID: s, Status: qa.StatusPass})
	}
	for _, p := range m.Points {
		r.PointDecisions = append(r.PointDecisions, qa.ReviewDecision{ID: p.PointID, Status: qa.StatusPass})
	}
	for _, step := range m.SharedSteps {
		r.SharedStepDecisions = append(r.SharedStepDecisions, qa.ReviewDecision{ID: step.ID, Status: qa.StatusPass, Reason: "The original shared preparation is reachable and its operations support the declared preconditions: " + step.Procedure})
	}
	for _, c := range m.Cases {
		r.CaseDecisions = append(r.CaseDecisions, qa.ReviewDecision{ID: c.CaseID, Status: qa.StatusPass, Reason: fmt.Sprintf("Public entry and parameters, setup order and environment support %s; procedure %v records its evidence; oracle %v directly verifies the declared case scope.", c.CaseID, c.Steps, c.Oracle)})
	}
	return r
}
func (d *validationDriver) reviewReady() {
	d.t.Helper()
	_, input := d.action("engine.qa.design.v6")
	d.reviewReadyWithManifest(simpleManifest(input))
}
func (d *validationDriver) reviewReadyWithManifest(m qa.AcceptanceManifest) {
	d.t.Helper()
	dev, di := d.action("engine.development.batch.v6")
	design, qi := d.action("engine.qa.design.v6")
	if len(d.run.PendingActions) != 2 {
		d.t.Fatalf("development/design must be concurrent: %+v", d.run.PendingActions)
	}
	d.business(design, workflow.ValidationResult{Binding: qi.Binding, Status: "PASS", Manifest: &m})
	d.drive()
	reviewID, ri := d.action("engine.qa.review.rationale.v2")
	r := approvedReview(m)
	d.business(reviewID, workflow.ValidationResult{Binding: ri.Binding, Status: "PASS", Review: &r})
	d.drive()
	if _, ok := d.run.ValidationInputs[dev]; !ok {
		d.t.Fatal("QA review disturbed development")
	}
	d.business(dev, workflow.ValidationResult{Binding: di.Binding, Status: "PASS", Development: &workflow.DevelopmentEvidence{Completion: commandCompletion(), Paths: []string{"app.go"}, Summary: "implemented input checks"}})
	d.drive()
	d.materialize()
	d.materialize()
}
func executionFor(input workflow.ValidationInput) qa.ExecutionReport {
	r := qa.ExecutionReport{Binding: *input.Execution}
	settled := append(slices.Clone(input.Completed), input.Inherited...)
	for _, edge := range input.Whitelist.Entries {
		inherited := slices.IndexFunc(settled, func(row qa.ExecutionRecord) bool {
			return row.ReviewKind == edge.ReviewKind && row.SourceID == edge.SourceID && row.PointID == edge.PointID && row.CaseID == edge.CaseID
		})
		if inherited >= 0 {
			r.Records = append(r.Records, settled[inherited])
		} else {
			index := slices.IndexFunc(input.ExecutionFacts, func(f workflow.ExecutionFact) bool { return f.CaseID == edge.CaseID })
			if index < 0 {
				panic("execution fixture has no native facts for " + edge.CaseID)
			}
			procedure, observation, err := input.ExecutionFacts[index].Render()
			if err != nil {
				panic(err)
			}
			r.Records = append(r.Records, qa.ExecutionRecord{ReviewKind: edge.ReviewKind, SourceID: edge.SourceID, PointID: edge.PointID, CaseID: edge.CaseID, Result: qa.ExecutedPass, Provenance: qa.ProvenanceExecuted, Procedure: procedure, Observation: observation, Comparison: "exit status and output match the specified oracle"})
		}
		if !slices.Contains(r.Binding.ActualCaseIDs, edge.CaseID) {
			r.Binding.ActualCaseIDs = append(r.Binding.ActualCaseIDs, edge.CaseID)
		}
	}
	return r
}

// Execution metadata is projected from the same original receipts as the rows.
func nativeExecutionResult(input workflow.ValidationInput, result workflow.ValidationResult) workflow.ValidationResult {
	result.Tool, result.Environment = workflow.ExecutionIdentities(input.ExecutionFacts)
	return result
}

// Canonical receipt admission is exercised through Application.Submit. The driver
// supplies typed native facts; physical Application.Drive is covered by the native
// public-workflow checks.
func TestValidationPipelineAdmitsCanonicalReceiptFacts(t *testing.T) {
	t.Parallel()
	d := newValidationDriver(t, "blackbox", "quality")
	d.reviewReady()
	qa, qi := d.action("engine.qa.execution.v4")
	gate, gi := d.action("engine.gate.v3")
	if len(d.run.PendingActions) != 2 {
		t.Fatal("QA and gates were not issued together")
	}
	report := executionFor(qi)
	tool, environment := workflow.ExecutionIdentities(qi.ExecutionFacts)
	d.business(qa, workflow.ValidationResult{Binding: qi.Binding, Status: "PASS", Execution: &report, Tool: tool, Environment: environment})
	d.drive()
	if d.run.Validation.Waves[0].Status != "COLLECTING" {
		t.Fatal("wave closed before gate arrived")
	}
	d.business(gate, workflow.ValidationResult{Binding: gi.Binding, Status: "PASS"})
	d.drive()
	w := d.run.Validation.Waves[0]
	if w.Status != "COMPLETE" || d.run.Status == "COMPLETE" || len(d.run.AdapterIntents) != 0 {
		t.Fatalf("expected validated candidate waiting for promotion: %+v", d.run)
	}
	if w.Candidate != *d.run.Validation.Candidate || w.ExpectedDigest == "" {
		t.Fatal("final candidate binding missing")
	}
}

func TestMissingReviewIsJudgedOnceItsAttemptsAreSpent(t *testing.T) {
	t.Parallel()
	d := startValidationDriver(t, nil)
	var task workflow.PendingAction
	for i := 0; i < attemptLimit+1; i++ {
		if len(d.run.PendingActions) != 1 {
			t.Fatalf("expected one execution: %+v", d.run.PendingActions)
		}
		var id string
		for key, p := range d.run.PendingActions {
			id = key
			if i == 0 {
				task = p
			} else if p.Task != task.Task {
				t.Fatal("invalid result changed the logical review duty")
			}
		}
		d.receipt(id)
		a := d.submit(workflow.Event{Kind: workflow.KindWorkerResult, Result: &workflow.WorkerResultPayload{ActionID: id, Provider: fixtureProvider, Outcome: workflow.OutcomePass, PayloadDigest: fmt.Sprintf("missing-%d", i)}})
		if a.Status != "REJECTED_INVALID_RESULT" || d.run.RejectedResults[id].Reason == "" {
			t.Fatalf("missing evidence accepted: %+v", a)
		}
		d.drive()
		if i == attemptLimit-1 {
			awaitStoppedWork(d)
			if len(d.run.PendingActions) != 0 {
				t.Fatalf("retry did not stop: %+v", d.run)
			}
			sendBackStoppedWork(d)
		}
	}
	if len(d.run.PendingActions) != 0 {
		t.Fatal("extra attempt expanded after exhaustion")
	}
	awaitStoppedWork(d)
	for _, a := range d.run.EndedAttempts {
		if a.BusinessFailures != attemptLimit+1 || a.MaxAttempts != attemptLimit+1 || !a.BudgetExhausted() {
			t.Fatalf("wrong retry state %+v", a)
		}
	}
}

func TestConfirmedSolutionCoverageAndNonQAEvidenceReachWhitelist(t *testing.T) {
	t.Parallel()
	inventory := &workflow.CoverageInventory{
		Sources:      []qa.RequiredSource{{SourceID: "SOL-001", Category: qa.SolutionConstraint, Applicability: qa.QAApplicability}, {SourceID: "SOL-002", Category: qa.SolutionConstraint, Applicability: qa.NonQAApplicability}},
		Points:       []qa.AcceptancePoint{{PointID: "SP-001", ObservableBehavior: "operation records its result", Oracle: "record exists after success"}},
		Links:        []workflow.SourcePoint{{SourceID: "SOL-001", PointID: "AC-001"}, {SourceID: "SOL-001", PointID: "SP-001"}},
		Alternatives: []qa.AlternativeVerification{{SourceID: "SOL-002", Reason: "release policy is document verification", Method: "inspect release policy", Status: qa.StatusPass, Evidence: "policy contains required supported platform statement"}},
	}
	d := configuredValidationDriver(t, inventory, "blackbox", "quality")
	design, qi := d.action("engine.qa.design.v6")
	dev, di := d.action("engine.development.batch.v6")
	m := simpleManifest(qi)
	m.Edges = nil
	for _, link := range qi.SourcePoints {
		for _, c := range m.Cases {
			m.Edges = append(m.Edges, qa.CoverageEdge{SourceID: link.SourceID, PointID: link.PointID, CaseID: c.CaseID})
		}
	}
	d.business(design, workflow.ValidationResult{Binding: qi.Binding, Status: "PASS", Manifest: &m})
	d.drive()
	id, ri := d.action("engine.qa.review.rationale.v2")
	r := approvedReview(m)
	d.business(id, workflow.ValidationResult{Binding: ri.Binding, Status: "PASS", Review: &r})
	d.business(dev, workflow.ValidationResult{Binding: di.Binding, Status: "PASS", Development: &workflow.DevelopmentEvidence{Completion: commandCompletion(), Paths: []string{"app.go"}, Summary: "implemented records"}})
	d.materialize()
	d.materialize()
	_, input := d.action("engine.qa.execution.v4")
	if len(input.Contract.RequiredSources.Sources) != 2 || len(input.Whitelist.Entries) != 6 {
		t.Fatalf("source/point edges lost: %+v", input)
	}
	if got := d.run.IntakeConfirmationReceipt.Coverage; got == nil || got.Alternatives[0].Evidence != inventory.Alternatives[0].Evidence {
		t.Fatal("confirmed non-QA evidence lost")
	}
}

func (d *validationDriver) carryFormattingChange() string {
	d.t.Helper()
	priorPlan := driverState(d.t, d).ReadinessProposal()
	confirmValidationDocument(d, "", nil, validationDocument+"\n", false)
	refreshValidationPlan(d, priorPlan)
	d.revision = driverState(d.t, d).RequirementRevision()
	d.drive()
	return d.revision
}

func TestConfirmedCarryKeepsIssuedDevelopmentAndDesign(t *testing.T) {
	t.Parallel()
	d := newValidationDriver(t, "blackbox", "quality")
	old := map[string]workflow.PendingAction{}
	for id, a := range d.run.PendingActions {
		old[id] = a
	}
	revision := d.carryFormattingChange()
	for _, input := range d.run.ValidationInputs {
		assertConfirmedMaterial(t, d, input, validationDocument+"\n")
		if input.Binding.RequirementRevision == revision {
			t.Fatal("carried work replaced its original issued identity")
		}
	}
	if len(d.run.PendingActions) != 2 {
		t.Fatalf("carry duplicated obligations: %+v", d.run.PendingActions)
	}
	for id, a := range old {
		if d.run.PendingActions[id] != a {
			t.Fatal("carry replaced issued identity")
		}
	}
	// Carried source bindings are projected after verifying the original result's dispatch.
	id, input := d.action("engine.qa.design.v6")
	m := simpleManifest(input)
	d.business(id, workflow.ValidationResult{Binding: input.Binding, Status: "PASS", Manifest: &m})
	if d.run.Validation.Sets[qa.ReviewBlackbox].Manifest.Binding.RequirementRevision != revision {
		t.Fatal("carried design did not bind the confirmed revision")
	}
}

func TestDualQACandidatePreservesReviewedTestBytesAndDeletion(t *testing.T) {
	requireEndToEnd(t)
	t.Parallel()
	d := candidateSourceDriver(t, "blackbox", "whitebox", "quality")
	request, err := d.f.request()
	if err != nil {
		t.Fatal(err)
	}
	base := request.BaseSnapshot
	id, input := d.action("engine.qa.design.v6")
	m := simpleManifest(input)
	d.business(id, workflow.ValidationResult{Binding: input.Binding, Status: "PASS", Manifest: &m})
	d.drive()
	id, input = d.action("engine.qa.review.rationale.v2")
	r := approvedReview(m)
	d.business(id, workflow.ValidationResult{Binding: input.Binding, Status: "PASS", Review: &r})
	id, input = d.action("engine.development.batch.v6")
	trees := map[string]map[string]string{base: candidateSourceTree(t, d, base)}
	observe := func(intent workflow.HostActionIntent, p workflow.CandidateParameters) workflow.Event {
		t.Helper()
		if trees[p.Base] == nil {
			trees[p.Base] = candidateSourceTree(t, d, p.Base)
		}
		tree := map[string]string{}
		for path, content := range trees[p.Base] {
			tree[path] = content
		}
		stage := p.Stage
		if stage == "CHECK_SOURCE" {
			stage = "QA_ARTIFACT"
			if slices.Contains(p.Paths, "app.go") {
				stage = "DEVELOPMENT"
			}
		}
		switch stage {
		case "DEVELOPMENT":
			tree["app.go"] = "validated production bytes"
			tree["old_test.go"] = "obsolete test"
		case "QA_ARTIFACT":
			tree["app_test.go"] = "reviewed assertion bytes"
			delete(tree, "old_test.go")
		}
		for mode, a := range p.QAArtifacts {
			if a.Identity != d.run.Validation.Sets[mode].Candidate {
				t.Fatal("assembly used an unreviewed artifact")
			}
			for _, path := range a.Paths {
				if content, ok := trees[a.Identity][path]; ok {
					tree[path] = content
				} else {
					delete(tree, path)
				}
			}
		}
		identity, digest := freezeCandidateSource(t, d, p, tree)
		trees[identity] = tree
		e := workflow.CandidateEvidence{ParametersDigest: intent.PayloadDigest, Identity: identity, Digest: digest, WorkspaceID: p.WorkspaceID, Paths: p.Paths, TestOnly: true, ProductionViewEqual: true}
		e.GateView = gateReviewView(p)
		data, _ := json.Marshal(e)
		values := map[string]any{}
		_ = json.Unmarshal(data, &values)
		event, err := workflow.NewAdapterHostActionReceiptEvent(d.eventID(), intent.ActionID, "op.candidate", d.host(), intent.Correlation, intent.PayloadDigest, workflow.HostActionStatusExecuted, "", "", values)
		if err != nil {
			t.Fatal(err)
		}
		return event
	}
	d.fixtureCandidateObserver = observe
	materialize := func() (string, workflow.CandidateParameters) {
		t.Helper()
		d.drive()
		if len(d.run.AdapterIntents) != 1 {
			t.Fatalf("expected one typed candidate intent: %+v; next=%+v rejected=%+v sets=%+v", d.run.AdapterIntents, d.run.Next, d.run.RejectedResults, d.run.Validation.Sets)
		}
		var intent workflow.HostActionIntent
		for _, i := range d.run.AdapterIntents {
			intent = i
		}
		data, _ := json.Marshal(intent.Adapter.Params)
		var p workflow.CandidateParameters
		if err := json.Unmarshal(data, &p); err != nil {
			t.Fatal(err)
		}
		event := observe(intent, p)
		identity := event.HostAction.AdapterEvidence.Values["identity"].(string)
		d.submit(event)
		d.drive()
		return identity, p
	}
	d.business(id, workflow.ValidationResult{Binding: input.Binding, Status: "PASS", Development: &workflow.DevelopmentEvidence{Completion: commandCompletion(), Paths: []string{"app.go", "old_test.go"}, Summary: "production and existing tests"}})
	materialize()
	materialize()
	id, input = d.action("engine.qa.design.v6")
	m = input.Manifest
	for _, row := range []struct{ id, scenario, test string }{{"white-success", "SUCCESS", "TestSuccess"}, {"white-misuse", "MISUSE", "TestMisuse"}} {
		m.Cases = append(m.Cases, qa.AcceptanceCase{CaseID: row.id, Scenario: row.scenario, TestRef: "app_test.go::" + row.test, Oracle: "specified input outcome"})
		m.Edges = append(m.Edges, qa.CoverageEdge{SourceID: "REQ-001", PointID: "AC-001", CaseID: row.id})
	}
	d.business(id, workflow.ValidationResult{Binding: input.Binding, Status: "PASS", Manifest: &m, Development: &workflow.DevelopmentEvidence{Paths: []string{"app_test.go", "old_test.go"}}})
	materialize()
	id, input = d.action("engine.qa.review.rationale.v2")
	r = approvedReview(m)
	d.business(id, workflow.ValidationResult{Binding: input.Binding, Status: "PASS", Review: &r})
	final, p := materialize()
	if p.Stage != "REVIEW_READY" || trees[final]["app.go"] != "validated production bytes" || trees[final]["app_test.go"] != "reviewed assertion bytes" {
		t.Fatalf("final artifact contents: %+v", trees[final])
	}
	if _, exists := trees[final]["old_test.go"]; exists {
		t.Fatal("reviewed deletion disappeared during assembly")
	}
	_, gate := d.gateAction("quality")
	if p.ReviewBase != base || p.Base == p.ReviewBase || gate.Gate == nil || gate.Gate.Gate != "quality" || gate.Gate.BaseSnapshot != p.ReviewBase || gate.Gate.Candidate != d.run.Validation.Waves[0].Candidate || !reflect.DeepEqual(gate.Gate.TestOwnedPaths, []string{"app_test.go", "old_test.go"}) {
		t.Fatalf("gate range lost native base, candidate, or explicit artifact ownership: %+v", gate.Gate)
	}
	if len(gate.Manifest.Cases) != 0 || len(gate.Completed) != 0 || gate.Whitelist != nil {
		t.Fatal("gate received QA case content")
	}
	// Both QA modes, the gate and the complete checks.
	if len(d.run.Validation.Waves) != 1 || len(d.run.Validation.Waves[0].Targets) != 4 {
		t.Fatalf("shared AC did not reach dual-QA validation: %+v", d.run.Validation.Waves)
	}
}

func TestConfirmedCarryAcceptsOriginalReviewAndWaveEvidence(t *testing.T) {
	t.Parallel()
	for _, handler := range []string{"engine.qa.review.rationale.v2", "engine.qa.execution.v4", "engine.gate.v3"} {
		t.Run(handler, func(t *testing.T) {
			d := newValidationDriver(t, "blackbox", "quality")
			var action string
			var input workflow.ValidationInput
			var result workflow.ValidationResult
			if handler == "engine.qa.review.rationale.v2" {
				design, designed := d.action("engine.qa.design.v6")
				manifest := simpleManifest(designed)
				d.business(design, workflow.ValidationResult{Binding: designed.Binding, Status: "PASS", Manifest: &manifest})
				d.drive()
				action, input = d.action(handler)
				reviewed := approvedReview(manifest)
				result = workflow.ValidationResult{Binding: input.Binding, Status: "PASS", Review: &reviewed}
			} else {
				d.reviewReady()
				action, input = d.action(handler)
				result = workflow.ValidationResult{Binding: input.Binding, Status: "PASS"}
				if handler == "engine.gate.v3" {
					worker, issued := driverState(t, d).WorkerInput(action, d.f.definition)
					if !issued {
						t.Fatal("original gate has no signed requirement points")
					}
					result.RequirementResults = fixtureGatePointDecisions(worker.RequirementPoints, input.Gate.Candidate.Identity, nil)
				}
				if handler == "engine.qa.execution.v4" {
					report := executionFor(input)
					result.Execution, result.Tool, result.Environment = &report, "app-v1", "isolated-project"
				} else {
					qa, qi := d.action("engine.qa.execution.v4")
					report := executionFor(qi)
					d.business(qa, workflow.ValidationResult{Binding: qi.Binding, Status: "PASS", Execution: &report, Tool: "app-v1", Environment: "isolated-project"})
				}
			}
			oldAction := d.run.PendingActions[action]
			before := driverState(t, d)
			revision := d.carryFormattingChange()
			if d.run.PendingActions[action] != oldAction {
				t.Fatal("carry replaced the signed execution")
			}
			current := d.run.ValidationInputs[action]
			if current.Binding != input.Binding {
				t.Fatal("carry rewrote the issued work binding")
			}
			if handler == "engine.qa.execution.v4" {
				before, _ := json.Marshal(input.Execution)
				after, _ := json.Marshal(current.Execution)
				if string(before) != string(after) {
					t.Fatal("carry changed the frozen execution contract")
				}
			}
			d.receipt(action)
			accepted := d.submit(workflow.Event{Kind: workflow.KindWorkerResult, Result: &workflow.WorkerResultPayload{ActionID: action, Provider: fixtureProvider, Outcome: workflow.OutcomePass, PayloadDigest: "carried-result", Validation: &result}})
			if accepted.Status != "ACCEPTED" || len(d.run.RejectedResults) != 0 {
				t.Fatalf("carried result rejected: %+v %+v", accepted, d.run.RejectedResults)
			}
			if handler == "engine.qa.review.rationale.v2" {
				set := d.run.Validation.Sets[qa.ReviewBlackbox]
				if set.Status != "FROZEN" || set.Review.Binding.RequirementRevision != revision {
					t.Fatal("carried review did not fulfill current obligation")
				}
				if len(set.ReviewHistory) != 1 || set.ReviewHistory[0].Review.Binding != result.Review.Binding {
					t.Fatal("raw review history lost the original binding")
				}
			} else if handler == "engine.gate.v3" {
				current := d.run.Validation.Waves[len(d.run.Validation.Waves)-1]
				state := driverState(t, d)
				if current.Status != "COMPLETE" || current.Scope != qa.ScopeFull || current.RequirementRevision != revision || current.Generation != state.Validation.Generation || current.Candidate != before.Validation.Waves[0].Candidate || d.run.Validation.Waves[0].ExpectedDigest != before.Validation.Waves[0].ExpectedDigest || !reflect.DeepEqual(state.Results[action].Validation, &result) {
					t.Fatal("carried gate did not fulfill current FULL qualification with original evidence")
				}
				for id, original := range before.Results {
					if !reflect.DeepEqual(original, state.Results[id]) {
						t.Fatal("carry changed a previously accepted raw result")
					}
				}
			}
			for _, pending := range d.run.PendingActions {
				if pending.Task == oldAction.Task {
					t.Fatal("accepted carry left a duplicate task or retry")
				}
			}
		})
	}
}

func TestValidationRequirementRemedyUsesOneConfirmableAsk(t *testing.T) {
	t.Parallel()
	for _, choice := range []workflow.AskOptionID{"proceed", "abort"} {
		t.Run(string(choice), func(t *testing.T) {
			d := newValidationDriver(t, "blackbox", "quality")
			d.reviewReady()
			qa, qi := d.action("engine.qa.execution.v4")
			gate, gi := d.action("engine.gate.v3")
			report := executionFor(qi)
			d.business(qa, workflow.ValidationResult{Binding: qi.Binding, Status: "PASS", Execution: &report, Tool: "app-v1", Environment: "isolated-project"})
			d.business(gate, workflow.ValidationResult{Binding: gi.Binding, Status: "FAIL", Findings: []review.Finding{{Severity: "P2", Message: "Output ordering needs correction"}}})
			wave := d.run.Validation.Waves[0]
			var findingID string
			for id := range d.run.Validation.Findings {
				findingID = id
			}
			resolution := workflow.FindingResolution{FindingID: findingID, Decision: "NEW", RootCause: "ordering", Severity: "P2", Reason: "verified"}
			d.submit(workflow.Event{Kind: workflow.KindOperatorObservation, Observation: &workflow.OperatorObservationPayload{Subject: wave.ID, Validation: &workflow.ValidationObservation{Kind: "ADJUDICATE", Findings: []workflow.FindingResolution{resolution}}}})
			d.submit(workflow.Event{Kind: workflow.KindRequestControl, Request: &workflow.RequestPayload{Control: workflow.ControlValidation, Options: []workflow.AskOption{{ID: "approve", Label: "Choose remedy"}}, Validation: &workflow.ValidationRequest{Kind: "VALIDATION_DETAIL_DISPOSITION", Target: wave.ID, Remedies: []string{"REPAIR", "REQUEST_REQUIREMENT_CHANGE"}}}})
			var selected bool
			for _, ask := range d.run.PendingAsks {
				if ask.Validation != nil && ask.Validation.Kind == "VALIDATION_DETAIL_DISPOSITION" {
					d.submit(workflow.Event{Kind: workflow.KindDecide, Decide: &workflow.DecidePayload{Request: workflow.RequestID(ask.RequestID), Token: ask.Token, Choice: "approve", Validation: &workflow.ValidationDecision{Reason: "Clarify the required ordering before further repair", Digest: ask.Validation.Digest, StateRevision: d.run.Revision, Remedy: "REQUEST_REQUIREMENT_CHANGE"}}})
					selected = true
					break
				}
			}
			if !selected || d.run.PendingRequirementAsk == nil {
				t.Fatal("remedy did not create the requirement barrier")
			}
			if d.run.RevisionDisposition == nil || d.run.RevisionRequest != "Clarify the required ordering before further repair" || d.run.RevisionNotes != nil {
				t.Fatal("the revision lost the question it answers or the user's request", d.run.RevisionDisposition, d.run.RevisionRequest, d.run.RevisionNotes)
			}
			ask := *d.run.PendingRequirementAsk
			t.Logf("created requirement ask=%s options=%+v package=%+v", ask.RequestID, ask.Options, ask.Package)
			d.drive()
			if len(d.run.PendingActions) != 0 || d.run.PendingRequirementAsk.RequestID != ask.RequestID {
				t.Fatal("requirement barrier dispatched repair or changed Ask identity")
			}
			document := validationDocument + "\n"
			revision := fmt.Sprintf("sha256:%x", sha256.Sum256([]byte(document)))
			work := []workflow.RequirementWorkDecision{}
			for _, w := range d.run.RequirementWork {
				work = append(work, workflow.RequirementWorkDecision{Work: w, Disposition: workflow.RequirementWorkCarry, Reason: "same obligations and execution inputs"})
			}
			receipt := driverState(t, d).CurrentIntakeConfirmation()
			if err := os.WriteFile(filepath.Join(d.f.root, receipt.RequirementSource), []byte(document), 0600); err != nil {
				t.Fatal(err)
			}
			intake, err := intakeFiles{}.prepareConfirmed(d.f.root, receipt, true)
			if err != nil {
				t.Fatal(err)
			}
			pkg := workflow.RequirementDecisionPackage{Intake: &intake.IntakeCandidate, CandidateRevision: revision, DeltaDigest: "sha256:editorial", ImpactDigest: "sha256:unchanged-work", Source: workflow.RequirementSourceUserInitiated, Classification: workflow.RequirementClassificationPreserved, RedoStartReadiness: true, RedoRoute: true, Impact: &workflow.RequirementImpact{ChangedItems: []string{"document formatting"}}, WorkDecisions: work}
			d.submit(workflow.Event{Kind: workflow.KindRequestControl, Request: &workflow.RequestPayload{Control: workflow.ControlRequestRequirementChange, Request: workflow.RequestID(ask.RequestID), Token: d.run.PendingRequirementAsk.Token, Package: &pkg}})
			if d.run.PendingRequirementAsk.RequestID != ask.RequestID || d.run.PendingRequirementAsk.Package == nil {
				t.Fatal("package update replaced or failed to bind the existing Ask")
			}
			t.Logf("package bound to same ask=%s", ask.RequestID)
			decision := &workflow.DecidePayload{Request: workflow.RequestID(ask.RequestID), Token: d.run.PendingRequirementAsk.Token, Choice: choice}
			if choice == "proceed" {
				decision.Requirement = &workflow.RequirementDecisionPayload{RequirementDecisionPackage: workflow.RequirementDecisionPackage{Intake: pkg.Intake, CandidateRevision: revision, DeltaDigest: pkg.DeltaDigest, ImpactDigest: pkg.ImpactDigest, Source: pkg.Source, Classification: pkg.Classification, RedoStartReadiness: pkg.RedoStartReadiness, RedoRoute: pkg.RedoRoute, Impact: pkg.Impact, WorkDecisions: work}, BaseRevision: d.revision, Reason: "Confirmed unchanged ordering requirement"}
			}
			confirmation := workflow.Event{Kind: workflow.KindDecide, Decide: decision}
			if choice == "proceed" {
				confirmation = confirmation.WithRequirementDocument(document)
			}
			d.submit(confirmation)
			if d.run.PendingRequirementAsk != nil {
				t.Fatal("resolved Ask retained the requirement barrier")
			}
			expected := d.revision
			if choice == "proceed" {
				expected = revision
			}
			if d.run.Review.RequirementRevision != expected {
				t.Fatalf("requirement=%s want %s", d.run.Review.RequirementRevision, expected)
			}
			if choice == "proceed" {
				refreshValidationPlan(d, commandPlan())
			}
			d.drive()
			_, repair := d.action("engine.repair.v7")
			if repair.Binding.RequirementRevision != expected {
				t.Fatal("repair resumed against the wrong confirmed requirement")
			}
			t.Logf("resolved %s; current requirement=%s; repair resumed", choice, expected)
		})
	}
}

// The adapter fixture classifies the explicitly declared QA artifacts. It does
// not infer ownership from path spelling or provide evidence in Submit/Drive.
func gateReviewView(params workflow.CandidateParameters) *workflow.GateReviewView {
	if params.Stage != "REVIEW_READY" {
		return nil
	}
	view := &workflow.GateReviewView{TestOwnedPaths: []string{}}
	for _, artifact := range params.QAArtifacts {
		for _, path := range artifact.Paths {
			if !slices.Contains(view.TestOwnedPaths, path) {
				view.TestOwnedPaths = append(view.TestOwnedPaths, path)
			}
		}
	}
	slices.Sort(view.TestOwnedPaths)
	return view
}

// abstractValidationFacade composes the protocol and injected Git facts for
// semantic admission tests. Native workspace effects have real-repository
// public-chain coverage; these fixtures provide typed operation observations.
func abstractValidationFacade(t *testing.T, root, provider string, runner vcs.Runner, base string, receipt IntakeConfirmationReceipt) (*Application, Run, error) {
	return semanticValidationFacade(t, StartOptions{Owner: OwnerBinding{Session: "22222222-2222-4222-8222-222222222222"}, Capacity: 16, Root: testkit.WithVCSRunner(root, runner), ArtifactRoot: root, Admission: testAdmission(t, root, "candidate", "sha256:package", provider), Request: StartRequest{RunID: "validation", Provider: provider, BaseSnapshot: base, IntakeConfirmationReceipt: receipt}})
}

// semanticValidationFacade supplies typed native observations in owner tests.
// Start's business initializer retains the actual budget and lifecycle rules;
// installed public tests own the physical workspace lifecycle coverage.
func semanticValidationFacade(t *testing.T, options StartOptions) (*Application, Run, error) {
	t.Helper()
	root := options.Root
	admitted := *options.Admission
	req := options.Request
	req.VCS = "git"
	req.DefinitionSource = DefaultDefinitionSource
	req.DefinitionDigest = definition.WorkflowDefinitionDigest
	req.PackageDigest, req.InstalledTargetIdentity = admitted.PackageDigest, admitted.InstalledTargetIdentity
	req.AdmissionRegistryPath, req.AdmissionTarget, req.AdmissionRoot = admitted.RegistryPath, admitted.Target, admitted.Root
	req.AdmissionGeneration, req.AdmissionLease, req.AdmissionToken = admitted.Generation, admitted.Lease, admitted.Token
	if req.MasterRunID != "" {
		master, err := testDependencies().Open(root, req.MasterRunID)
		if err != nil {
			return nil, Run{}, err
		}
		if admitted != master.admission {
			return nil, Run{}, fmt.Errorf("child fixture requires the exact parent admission")
		}
		return createdSliceFacade(t, master, req.SliceID, options.Owner)
	}
	var sliceStart *workflow.SliceRunStart
	cd, err := definition.Compile(definition.Workflow(), definition.WorkflowRegistry())
	if err != nil {
		return nil, Run{}, err
	}
	stateDir := filepath.Join(root, EngineNamespace, req.RunID)
	if err := os.MkdirAll(stateDir, 0o700); err != nil {
		return nil, Run{}, err
	}
	if err := os.WriteFile(filepath.Join(stateDir, "promotion.lock"), nil, 0o600); err != nil {
		return nil, Run{}, err
	}
	store, err := persistence.NewStore(stateDir, runPersistenceConfig(persistence.Config{PackageDigest: admitted.PackageDigest, DefinitionSource: DefaultDefinitionSource, InstalledTargetIdentity: admitted.InstalledTargetIdentity, AcquireAdmission: admitted.acquire}))
	if err != nil {
		return nil, Run{}, err
	}
	if err := os.WriteFile(filepath.Join(root, req.IntakeConfirmationReceipt.RequirementSource), []byte(validationDocument), 0600); err != nil {
		return nil, Run{}, err
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return nil, Run{}, err
	}
	ensureEditableConfiguration(t, root)
	effective, err := settings.Load(root, home)
	if err != nil {
		return nil, Run{}, err
	}
	if effective, err = settings.Freeze(req.Provider, effective); err != nil {
		return nil, Run{}, err
	}
	tokenCap := effective.Values.TokenCap
	engineConfiguration := workflow.Config{}
	engineConfiguration.Settings = &effective
	engineConfiguration.NativeRoot = root
	engineConfiguration.Definition = cd
	engineConfiguration.Registry = definition.WorkflowRegistry()
	engineConfiguration.Capacity = options.Capacity
	dependencies := testDependencies()
	engine, err := runstate.New(store, engineConfiguration, dependencies.runSources(root, admitted, vcs.RuntimeFiles{}))
	if err != nil {
		return nil, Run{}, err
	}
	provider := dependencies.nativeVCSProvider(root, req.VCS)
	initialSnapshot, err := provider.Resolve()
	if err != nil {
		return nil, Run{}, err
	}
	var initialMaterials *IntakePreview
	if options.ArtifactRoot != "" {
		preview, err := intakeFiles{}.capture(options.ArtifactRoot, &req.IntakeConfirmationReceipt)
		if err != nil {
			return nil, Run{}, err
		}
		initialMaterials = &preview
	}
	if err := dependencies.initializeRun(engine, root, req, initialSnapshot, sliceStart, options.Owner, tokenCap, admitted, cd, initialMaterials); err != nil {
		return nil, Run{}, err
	}
	if err := writeJSONAtomic(filepath.Join(stateDir, "request.json"), req); err != nil {
		return nil, Run{}, err
	}
	f := &Application{dependencies: dependencies, admission: admitted, root: root, runID: req.RunID, stateDir: stateDir, metadata: filepath.Join(stateDir, "request.json"), store: store, engine: engine, envelope: store.Envelope(), definition: cd, vcs: provider}
	run, err := f.project(nil)
	return f, run, err
}

func (d *validationDriver) candidateReceipt(id string, intent workflow.HostActionIntent, p workflow.CandidateParameters) workflow.Event {
	assertCandidateStep(d.t, d, intent)
	if d.fixtureCandidateObserver != nil {
		return d.fixtureCandidateObserver(intent, p)
	}
	// 候选回执用当前原生身份与树摘要作证据（与晋升的内容绑定同源）。
	// 冻结场景产生候选对象而不改变目标 HEAD；真仓语义夹具
	// 从场景的 source provider 读取候选身份与其树摘要。
	identity, err := d.git.Resolve()
	if err != nil {
		d.t.Fatal(err)
	}
	if d.frozen != nil {
		identity = d.frozen.CommitDetached()
	}
	digest, err := d.git.TreeDigest(identity)
	if err != nil {
		d.t.Fatal(err)
	}
	evidence := workflow.CandidateEvidence{ParametersDigest: intent.PayloadDigest, Identity: identity, Digest: digest, Paths: p.Paths, WorkspaceID: p.WorkspaceID, TestOnly: true, ProductionViewEqual: true}
	evidence.GateView = gateReviewView(p)
	data, _ := json.Marshal(evidence)
	fields := map[string]any{}
	_ = json.Unmarshal(data, &fields)
	e, err := workflow.NewAdapterHostActionReceiptEvent(d.eventID(), id, "op.candidate", d.host(), intent.Correlation, intent.PayloadDigest, "EXECUTED", "", "", fields)
	if err != nil {
		d.t.Fatal(err)
	}
	return e
}

func (d *validationDriver) fixtureCandidate(id string, intent workflow.HostActionIntent, p workflow.CandidateParameters) {
	d.submit(d.candidateReceipt(id, intent, p))
	snapshot, err := d.f.engine.Load()
	if err != nil {
		d.t.Fatal(err)
	}
	if snapshot.State.HostActionReceipts[id].Step != intent.Step {
		d.t.Fatal("candidate completion lost its original compiled step")
	}
}

// Typed adapter fixtures observe each original operation and submit its own
// parameter-bound facts. Physical execution is covered by native workflow tests.
func (d *validationDriver) observeFixtureAdapter() bool {
	snapshot, err := d.f.engine.Load()
	if err != nil {
		d.t.Fatal(err)
	}

	ids := make([]string, 0, len(d.run.AdapterIntents))
	for id := range d.run.AdapterIntents {
		ids = append(ids, id)
	}
	slices.Sort(ids)
	for _, id := range ids {
		intent := d.run.AdapterIntents[id]
		if receipt, known := snapshot.State.HostActionReceipts[id]; known && receipt.Status == workflow.HostActionStatusExecuted {
			continue
		}
		if intent.Adapter != nil && !snapshot.State.NativeActionWritable(intent, d.f.definition) {
			continue
		}
		if intent.Adapter == nil {
			continue
		}
		raw, err := json.Marshal(intent.Adapter.Params)
		if err != nil {
			d.t.Fatal(err)
		}
		var value any
		switch intent.Adapter.Operation {
		case "op.workspace":
			var p workflow.WorkspaceParameters
			if err := json.Unmarshal(raw, &p); err != nil {
				d.t.Fatal(err)
			}
			r := p.Resource
			r.Identity, r.Status = r.Source, "READY"
			digest, err := d.git.TreeDigest(r.Source)
			if err != nil {
				d.t.Fatal(err)
			}
			value = workflow.WorkspaceEvidence{ParametersDigest: intent.PayloadDigest, Resource: r, Digest: digest, SourceDigest: digest}
		case "op.candidate":
			var p workflow.CandidateParameters
			if err := json.Unmarshal(raw, &p); err != nil {
				d.t.Fatal(err)
			}
			if p.Stage != "CHECK_SOURCE" {
				continue
			}
			d.fixtureCandidate(id, intent, p)
			return true
		case "op.check":
			var p workflow.CheckParameters
			if err := json.Unmarshal(raw, &p); err != nil {
				d.t.Fatal(err)
			}
			stdout, stderr, code := "completed approved command: "+p.Check.Command, "", 0
			if p.Check.Command == "false" {
				code = 1
			}
			evidence := workflow.CheckEvidence{ParametersDigest: intent.PayloadDigest, SourceActionID: p.SourceActionID, SourceIdentity: p.SourceIdentity, SourceDigest: p.SourceDigest, WorkspaceID: p.WorkspaceID, Directory: filepath.Join(d.f.stateDir, "fixture-checks", id), RequestDigest: fixtureDigest(intent.Adapter.Params), ExitCode: code}
			if p.QA != nil {
				operation := p.QA.Operation
				goName := ""
				if p.QA.GoTestRef != "" {
					resolved, err := qa.GoTestOperation(p.QA.GoTestRef)
					if err != nil {
						d.t.Fatal(err)
					}
					operation, goName = resolved.Operation, resolved.GoTestName
				}
				argv := operation.Argv
				if operation.Kind == qa.OperationShell {
					argv = commandfixture.Invocation(operation.Command)
				}
				invocation, err := json.Marshal(argv)
				if err != nil {
					d.t.Fatal(err)
				}
				stdout = "completed approved operation: " + string(invocation)
				if slices.Contains(argv, "invalid") {
					code = 2
					stdout = "rejected invalid input"
				}
				evidence.Tool, evidence.Environment = d.fixtureTool, d.fixtureEnvironment
				if evidence.Tool == "" {
					if argv[0] == "app" || argv[0] == "./app" || goruntime.GOOS == "windows" && len(argv) == 7 && argv[4] == `.\app.cmd` {
						evidence.Tool = "app-v1"
					} else {
						evidence.Tool = "fixture-executable:" + fixtureDigest(argv[0])
					}
				}
				if evidence.Environment == "" {
					evidence.Environment = "isolated-project"
				}

				evidence.Invocation, evidence.WorkingDirectory = string(invocation), filepath.Join(p.QA.WorkspaceRoot, p.QA.Directory)
				if goName != "" {
					runEvent, err := json.Marshal(map[string]string{"Action": "run", "Test": goName})
					if err != nil {
						d.t.Fatal(err)
					}
					terminalEvent, err := json.Marshal(map[string]string{"Action": "pass", "Test": goName})
					if err != nil {
						d.t.Fatal(err)
					}
					stdout = string(runEvent) + "\n" + string(terminalEvent) + "\n"
					evidence.GoTestName, evidence.GoResult = goName, "pass"
				}
				if result, configured := d.fixtureQAResults[p.QA.CaseID]; configured {
					code, stdout, stderr = result.ExitCode, result.StdoutText, result.StderrText
					if goName != "" {
						evidence.GoResult = qa.GoTestExecutionResult([]byte(stdout), goName)
					}
				}
			}
			evidence.ExitCode = code
			evidence.StdoutText, evidence.StderrText = stdout, stderr
			evidence.Stdout = fixtureStreamProof(stdout)
			evidence.Stderr = fixtureStreamProof(stderr)
			value = evidence
		default:
			continue
		}
		values, err := evidenceFields(value)
		if err != nil {
			d.t.Fatal(err)
		}
		event, err := workflow.NewAdapterHostActionReceiptEvent(d.eventID(), id, intent.Adapter.Operation, d.host(), intent.Correlation, intent.PayloadDigest, workflow.HostActionStatusExecuted, "", "", values)
		if err != nil {
			d.t.Fatal(err)
		}
		d.submit(event)
		return true
	}
	return false
}
func fixtureDigest(value any) string {
	body, err := json.Marshal(value)
	if err != nil {
		panic(err)
	}
	sum := sha256.Sum256(body)
	return fmt.Sprintf("sha256:%x", sum)
}
func fixtureStreamProof(value string) workflow.CheckStreamProof {
	sum := sha256.Sum256([]byte(value))
	return workflow.CheckStreamProof{SHA256: fmt.Sprintf("%x", sum), Size: len(value)}
}

// Repair comparison uses its own issued role and the retained native facts.
func (d *validationDriver) verifyRepair(edit workflow.ValidationResult) {
	d.t.Helper()
	d.drive()
	snapshot, err := d.f.engine.Load()
	if err != nil {
		d.t.Fatal(err)
	}
	id := ""
	var input workflow.WorkerInput
	for action, issued := range snapshot.State.WorkerInputs(d.f.definition) {
		if issued.Handler != "engine.repair.verify.v2" || issued.Validation == nil {
			continue
		}
		original := snapshot.State.Results[issued.Validation.Binding.VerificationSource]
		if original.Validation != nil && original.Validation.Binding.Task == edit.Binding.Task {
			id, input = action, issued
		}
	}
	if id == "" {
		d.t.Fatal("repair edit has no issued comparison for its original source")
	}
	observations := map[string]worker.Observation{}
	for _, row := range edit.Development.CaseRuns {
		observations[row.CaseID] = worker.Observation{Result: row.Result, Comparison: row.Comparison}
	}
	records := []worker.Observation{}
	for _, caseID := range input.Validation.Repair.VerificationCases {
		value, exists := observations[caseID]
		if !exists {
			d.t.Fatalf("original repair comparison lacks issued case %s", caseID)
		}
		value.Case = approvedCase(caseID, input.Validation.Contract.Manifests...)
		records = append(records, value)
	}
	raw, err := json.Marshal(worker.Execution{Records: records})
	if err != nil {
		d.t.Fatal(err)
	}
	sum := sha256.Sum256(raw)
	event, err := worker.DecodeResultWithFacts(input, d.eventID(), raw, fmt.Sprintf("sha256:%x", sum), nil, nil)
	if err != nil {
		d.t.Fatal(err)
	}
	d.receipt(id)
	accepted := d.submit(event)
	if accepted.Status != "ACCEPTED" {
		d.t.Fatalf("repair comparison refused: %+v", accepted)
	}
	d.drive()
}

// Required validation includes the approved complement's original PASS facts.
func (d *validationDriver) assertRequiredValidationComplete(scope qa.ScopeMode) {
	d.t.Helper()
	if d.mockNative {
		d.drive()
	} else {
		// The complete checks run in the background, so stepping has to wait for them.
		for deadline := time.Now().Add(90 * time.Second); time.Now().Before(deadline); time.Sleep(10 * time.Millisecond) {
			current, err := d.f.currentOrTerminalState()
			if err != nil {
				d.t.Fatal(err)
			}
			if current.State.FinalValidationComplete(d.f.definition) {
				break
			}
			if _, _, err := d.f.engine.Drive(runstate.Observation{}); err != nil {
				d.t.Fatal(err)
			}
			if _, err := d.f.driveNative(nil); err != nil {
				d.t.Fatal(err)
			}
		}
		var err error
		d.run, err = d.f.projectOrSummary(nil)
		if err != nil {
			d.t.Fatal(err)
		}
	}
	snapshot, err := d.f.currentOrTerminalState()
	if err != nil {
		d.t.Fatal(err)
	}
	wave := d.run.Validation.Waves[len(d.run.Validation.Waves)-1]
	if wave.Status != "COMPLETE" || wave.Scope != scope || !snapshot.State.FinalValidationComplete(d.f.definition) {
		facts, _ := json.Marshal(struct {
			Wave     workflow.ValidationWave
			Operator any
		}{wave, d.run.Next.Operator})
		d.t.Fatalf("required validation did not qualify for promotion: scope=%s status=%s next=%+v facts=%s", wave.Scope, wave.Status, d.run.Next, facts)
	}
	for _, input := range d.run.ValidationInputs {
		if input.Handler == "engine.qa.execution.v4" || input.Handler == "engine.gate.v3" {
			d.t.Fatal("completed validation issued an additional QA or gate")
		}
	}
	assertCompleteChecksCoverCandidate(d.t, snapshot.State, wave)
}

// assertCompleteChecksCoverCandidate requires the approved complete checks to
// have passed on the content that the wave delivers.
func assertCompleteChecksCoverCandidate(t *testing.T, state *workflow.State, wave workflow.ValidationWave) {
	t.Helper()
	checked := 0
	for _, target := range wave.Targets {
		if target.Kind != "CHECK" {
			continue
		}
		checked++
		intent, issued := state.HostIntent(target.ResultAction)
		if !issued {
			t.Fatalf("complete checks have no execution: %+v", target)
		}
		if p := checkParametersOf(t, intent); target.Status != "PASS" || p.SourceDigest != wave.Candidate.Digest {
			t.Fatalf("complete checks do not cover the final candidate %+v: %+v", wave.Candidate, target)
		}
	}
	if checked != 1 {
		t.Fatalf("final candidate has %d complete check duties", checked)
	}
}

// verifyReviewFixture submits independent evidence after comparing the exact
// completed worker source with the fixture's declared review and requirement.
func verifyReviewFixture(t *testing.T, d *validationDriver, event workflow.Event) {
	t.Helper()
	judgments := []workflow.ReviewFindingVerification{}
	for _, finding := range event.Result.Review.Findings {
		judgments = append(judgments, workflow.ReviewFindingVerification{Valid: true, Reason: "Independent fixture verifies the declared normal entry and actual evidence: " + finding.NormalPath + "; " + finding.ActualError})
	}
	verifyReviewFindings(t, d, event, judgments)
}

// verifyReviewFindings records the controller's judgment of each finding.
func verifyReviewFindings(t *testing.T, d *validationDriver, event workflow.Event, judgments []workflow.ReviewFindingVerification) {
	t.Helper()
	var original workflow.WorkerResult
	for _, source := range d.run.ReviewVerifications {
		if source.ActionID == event.Result.ActionID {
			if source.PayloadDigest != event.Result.PayloadDigest || !reflect.DeepEqual(source.Review, event.Result.Review) {
				t.Fatal("independent fixture received a different original review or requirement")
			}
			original = source
		}
	}
	if original.Digest == "" {
		state := driverState(t, d)
		_, execution, _ := state.Execution(event.Result.Execution)
		t.Fatalf("complete review has no independent verification duty: execution=%+v staged=%+v result=%+v rejected=%+v", execution.Observed, state.StagedResults[event.Result.Execution.ExecutionID], state.Results[event.Result.ActionID], state.RejectedResults[event.Result.ActionID])
	}
	context := d.run.ReviewVerificationContexts[original.ActionID]
	var document string
	if context.Input != nil {
		input := context.Input
		if input.Review == nil || input.Review.Action != original.Review.Action || input.Review.RequirementRevision != original.Review.RequirementRevision {
			t.Fatal("independent fixture received another original responsibility")
		}
		document = input.RequirementDocument.Content
	} else if context.Intake != nil {
		document = context.Intake.Content
	}
	if document == "" || strings.TrimPrefix(RequirementContentRevision([]byte(document)), "sha256:") != strings.TrimPrefix(original.Review.RequirementRevision, "sha256:") {
		t.Fatal("independent fixture lacks the complete original confirmed requirement")
	}
	if err := review.ValidateResult(original.Review.Action, review.Result{Status: original.Review.Status, Message: original.Review.Message, Findings: original.Review.Findings}); err != nil {
		t.Fatal(err)
	}
	if original.Review.Action == review.StartReadiness {
		if err := developmentplan.ValidateGranularity(original.Review.GranularityReview); err != nil {
			t.Fatal(err)
		}
	}
	evidence := []string{}
	for _, check := range review.RequiredVerificationChecks() {
		evidence = append(evidence, "Independent synthetic actor checked "+check+" against the complete original confirmed requirement and declared normal fixture scenario; exact source and original plan were compared separately")
	}
	candidate, err := d.f.PrepareControl(ControlInput{ReviewVerification: &ReviewVerificationInput{Digest: original.Digest, Verification: evidence, Findings: judgments}})
	if err != nil {
		t.Fatal(err)
	}
	if d.mockNative {
		if accepted := d.submit(candidate.Event); accepted.Status != "ACCEPTED" {
			t.Fatal("independent fixture verification", accepted)
		}
		return
	}
	if d.interruptControls {
		admitControlBeforeAdvance(t, d.f, candidate)
		if d.run, err = d.f.Show(); err != nil {
			t.Fatal(err)
		}
		return
	}
	accepted, run, err := submitControlWithHost(t, d.f, candidate)
	if err != nil || accepted.Status != "ACCEPTED" {
		t.Fatalf("independent fixture verification: %+v %v", accepted, err)
	}
	d.run = run
}
