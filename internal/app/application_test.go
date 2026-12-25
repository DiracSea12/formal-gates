package app

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	goruntime "runtime"
	"strings"
	"sync"
	"testing"
	"time"

	"formal-gates/internal/app/runstate"
	"formal-gates/internal/coordination"
	"formal-gates/internal/engine/definition"
	"formal-gates/internal/engine/persistence"
	"formal-gates/internal/engine/testkit"
	"formal-gates/internal/engine/workflow"
)

func recordedUserDecision(f *Application, request string) (*workflow.RecordedDecision, error) {
	resolved, err := f.ResolvedControls([]string{request})
	if decision := resolved[request].Decision; decision.UserInput != nil {
		return &decision, nil
	}
	return nil, err
}

func testReceipt() IntakeConfirmationReceipt {
	revision := fmt.Sprintf("%x", sha256.Sum256([]byte(validationDocument)))
	receipt := IntakeConfirmationReceipt{
		IntakeID:          "11111111111111111111111111111111",
		Source:            DefaultIntakeSource,
		Authority:         DefaultIntakeAuthority,
		Transport:         DefaultIntakeTransport,
		RequirementSource: "requirements.md", RequirementRevision: revision,
		Artifacts:        []IntakeArtifact{{Path: "requirements.md", Revision: revision}},
		SolutionRevision: revision, SolutionDigest: "sha256:" + revision,
	}
	if err := CompleteIntakeClarification(&receipt); err != nil {
		panic(err)
	}
	return receipt
}

func TestTerminalRunRetainsOnlyDurableEvidenceAndReplaysReadOnly(t *testing.T) {
	requireEndToEnd(t)
	t.Parallel()
	d := concludePromoted(t)
	f := d.f
	completed := d.run
	if completed.Status != "COMPLETE" || string(completed.Next.Kind) != "COMPLETE" {
		t.Fatalf("terminal projection = %+v", completed)
	}
	stateDir := f.stateDir
	statePath := filepath.Join(stateDir, "state.json")
	if _, err := os.Stat(statePath); !os.IsNotExist(err) {
		t.Fatalf("terminal drive retained active state: %v", err)
	}
	if _, err := os.Stat(filepath.Join(stateDir, "state.json.intent")); !os.IsNotExist(err) {
		t.Fatalf("terminal drive retained protocol file state.json.intent: %v", err)
	}
	// write.lock 是持久的锁工件（内核文件锁，永不删除），保留是预期。
	if _, err := os.Stat(filepath.Join(stateDir, "write.lock")); err != nil {
		t.Fatalf("terminal drive lost the persistent lock file: %v", err)
	}
	if temps, err := filepath.Glob(filepath.Join(stateDir, ".state.json.*.tmp")); err != nil {
		t.Fatal(err)
	} else if len(temps) != 0 {
		t.Fatalf("terminal drive retained protocol temp files: %v", temps)
	}
	second, err := f.Drive()
	if err != nil {
		t.Fatalf("terminal replay drive: %v", err)
	}
	if second.Revision != completed.Revision {
		t.Fatalf("terminal replay mutated state: first=%d second=%d", completed.Revision, second.Revision)
	}
	var summary TerminalSummary
	data, err := os.ReadFile(filepath.Join(stateDir, "terminal-summary.json"))
	if err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(data, &summary); err != nil {
		t.Fatal(err)
	}
	if summary.Status != "COMPLETE" || string(summary.Next.Kind) != "COMPLETE" {
		t.Fatalf("summary = %+v", summary)
	}
	firstSummary := string(data)
	if _, err := f.Drive(); err != nil {
		t.Fatalf("second terminal replay drive: %v", err)
	}
	secondSummary, err := os.ReadFile(filepath.Join(stateDir, "terminal-summary.json"))
	if err != nil {
		t.Fatal(err)
	}
	if string(secondSummary) != firstSummary {
		t.Fatal("terminal summary changed during replay")
	}
	readOnly, err := f.Show()
	if err != nil || readOnly.Status != "COMPLETE" || string(readOnly.Next.Kind) != "COMPLETE" {
		t.Fatalf("summary-only terminal replay = %+v err=%v", readOnly, err)
	}
}

func TestStartRejectsInvalidReceiptBeforeStateWrite(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	verifiedStartFixture(t, root)
	receipt := testReceipt()
	receipt.RequirementRevision = ""
	_, _, err := testDependencies().Start(StartOptions{Root: testkit.WithVCSRunner(root, testkit.NewFrozenGitRepo()), Request: StartRequest{
		RunID: "invalid-intake", BaseSnapshot: testkit.FrozenSnapshot,
		DefinitionSource: DefaultDefinitionSource, DefinitionDigest: definition.WorkflowDefinitionDigest,
		IntakeConfirmationReceipt: receipt,
	}, Admission: testAdmission(t, root, "target-1", "sha256:package", fixtureProvider)})
	if err == nil || !strings.Contains(err.Error(), InvalidIntakeConfirmation) {
		t.Fatalf("invalid receipt error = %v", err)
	}
	if _, statErr := os.Stat(filepath.Join(root, EngineNamespace)); !os.IsNotExist(statErr) {
		t.Fatalf("invalid receipt created engine namespace: %v", statErr)
	}
}

func TestConcurrentStartSameRunIDHasSingleOwner(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	verifiedStartFixture(t, root)
	request := StartRequest{
		RunID: "concurrent-start", DefinitionSource: DefaultDefinitionSource, BaseSnapshot: testkit.FrozenSnapshot,
		DefinitionDigest: definition.WorkflowDefinitionDigest, IntakeConfirmationReceipt: testReceipt(),
	}
	admission := testAdmission(t, root, "target-1", "sha256:package", fixtureProvider)
	selectOriginalIntake(t, StartOptions{Root: root, Request: request})
	start := make(chan struct{})
	type result struct {
		f   *Application
		run Run
		err error
	}
	results := make(chan result, 2)
	var wg sync.WaitGroup
	for i := 0; i < 2; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			<-start
			f, run, err := testDependencies().Start(StartOptions{Root: testkit.WithVCSRunner(root, testkit.NewFrozenGitRepo()), Request: request, Admission: admission})
			results <- result{f: f, run: run, err: err}
		}()
	}
	close(start)
	wg.Wait()
	close(results)
	var winner *Application
	var failures int
	for item := range results {
		if item.err == nil {
			if winner != nil {
				t.Fatal("concurrent starts both reported success")
			}
			winner = item.f
			if item.run.Status != "ACTIVE" {
				t.Fatalf("winning start projection = %+v", item.run)
			}
			continue
		}
		failures++
		if !strings.Contains(item.err.Error(), "already exists") {
			t.Fatalf("losing concurrent start error = %v", item.err)
		}
	}
	if winner == nil || failures != 1 {
		t.Fatalf("concurrent starts yielded winner=%v failures=%d", winner != nil, failures)
	}
	driven, err := winner.Drive()
	if err != nil || driven.Status != "ACTIVE" {
		t.Fatalf("winning run after loser rejection = %+v err=%v", driven, err)
	}
}

func TestStartRecoversIncompleteStartIntent(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	verifiedStartFixture(t, root)
	runID := "recover-start-intent"
	stateDir := filepath.Join(root, EngineNamespace, runID)
	if err := os.MkdirAll(stateDir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(stateDir, "partial-state"), []byte("incomplete\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := writeJSONAtomic(startIntentPath(root, runID), startIntent{RunID: runID, Admission: *testAdmission(t, root, "target-1", "sha256:package", fixtureProvider), DefinitionSource: DefaultDefinitionSource, DefinitionDigest: definition.WorkflowDefinitionDigest, DefinitionVersion: definition.WorkflowDefinitionVersion}); err != nil {
		t.Fatal(err)
	}
	f, run, err := startWithSelectedIntake(t, StartOptions{Root: testkit.WithVCSRunner(root, testkit.NewFrozenGitRepo()), Request: StartRequest{
		RunID: runID, BaseSnapshot: testkit.FrozenSnapshot, DefinitionSource: DefaultDefinitionSource,
		DefinitionDigest: definition.WorkflowDefinitionDigest, IntakeConfirmationReceipt: testReceipt(),
	}, Admission: testAdmission(t, root, "target-1", "sha256:package", fixtureProvider)})
	if err != nil || f == nil || run.Status != "ACTIVE" {
		t.Fatalf("recovered start = app=%v run=%+v err=%v", f != nil, run, err)
	}
	if _, err := os.Stat(startIntentPath(root, runID)); !os.IsNotExist(err) {
		t.Fatalf("start intent remained after successful start: %v", err)
	}
}

// TestCompletedRunEvidenceSurvivesSameIDStartRetry：run 已完成（终态清理删
// state.json、留不可变 terminal-summary.json）后同 ID Start 重试不得把终态
// 当半启动清除——可区分 already-exists 拒绝、终态摘要字节不变、Open 仍可
// 用、过期 intent 被清。
func TestCompletedRunEvidenceSurvivesSameIDStartRetry(t *testing.T) {
	requireEndToEnd(t)
	t.Parallel()
	d := concludePromoted(t)
	f := d.f
	root := f.root
	run := d.run
	summaryPath := filepath.Join(root, EngineNamespace, run.RunID, "terminal-summary.json")
	before, err := os.ReadFile(summaryPath)
	if err != nil {
		t.Fatal(err)
	}
	// 重造 start intent：代表成功启动后、清理 intent 前中断所遗留的持久盘
	// 面（该窗口内 state.json 已写、run 已成立；终态清理只删 state，不清
	// 此残留）。
	if err := writeJSONAtomic(startIntentPath(root, run.RunID), startIntent{RunID: run.RunID, Admission: f.admission, DefinitionSource: f.envelope.DefinitionSource, DefinitionDigest: f.envelope.DefinitionDigest, DefinitionVersion: f.envelope.WorkflowDefinitionVersion}); err != nil {
		t.Fatal(err)
	}
	retry := StartOptions{Root: testkit.WithVCSRunner(root, testkit.NewFrozenGitRepo()), Request: StartRequest{
		RunID: run.RunID, BaseSnapshot: testkit.FrozenSnapshot, DefinitionSource: DefaultDefinitionSource,
		DefinitionDigest: definition.WorkflowDefinitionDigest, IntakeConfirmationReceipt: testReceipt(),
	}, Admission: &f.admission}
	if _, _, err := startWithSelectedIntake(t, retry); err == nil || !strings.Contains(err.Error(), "already exists") {
		t.Fatalf("same-ID start on the completed run = %v", err)
	}
	after, readErr := os.ReadFile(summaryPath)
	if readErr != nil || !bytes.Equal(before, after) {
		t.Fatal("same-ID start retry destroyed or rewrote the completed run's terminal evidence")
	}
	if _, err := testDependencies().Open(root, run.RunID); err != nil {
		t.Fatalf("open after the rejected retry: %v", err)
	}
	if _, err := os.Stat(startIntentPath(root, run.RunID)); !os.IsNotExist(err) {
		t.Fatal("stale start intent survived the rejected retry")
	}
}

func TestStartHonorsAdmissionLockAndRechecksGeneration(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	verifiedStartFixture(t, root)
	admission := testAdmission(t, root, "target-1", "sha256:package", fixtureProvider)
	selectOriginalIntake(t, StartOptions{Root: root, Request: StartRequest{IntakeConfirmationReceipt: testReceipt()}})
	unlock, err := coordination.AcquirePath(admission.RegistryPath+".lock", "admission")
	if err != nil {
		t.Fatal(err)
	}
	result := make(chan error, 1)
	go func() {
		_, _, err := testDependencies().Start(StartOptions{Root: testkit.WithVCSRunner(root, testkit.NewFrozenGitRepo()), Request: StartRequest{
			RunID: "admission-lock", BaseSnapshot: testkit.FrozenSnapshot, DefinitionSource: DefaultDefinitionSource,
			DefinitionDigest: definition.WorkflowDefinitionDigest, IntakeConfirmationReceipt: testReceipt(),
		}, Admission: admission})
		result <- err
	}()
	select {
	case err := <-result:
		unlock()
		t.Fatalf("start did not wait for its admission window: %v", err)
	case <-time.After(40 * time.Millisecond):
	}
	if _, statErr := os.Stat(filepath.Join(root, EngineNamespace, "admission-lock")); !os.IsNotExist(statErr) {
		unlock()
		t.Fatalf("admission-locked start created state: %v", statErr)
	}
	data, err := os.ReadFile(admission.RegistryPath)
	if err != nil {
		unlock()
		t.Fatal(err)
	}
	var document map[string]any
	if err := json.Unmarshal(data, &document); err != nil {
		unlock()
		t.Fatal(err)
	}
	document["records"].([]any)[0].(map[string]any)["generation"] = admission.Generation + 1
	if err := writeJSONAtomic(admission.RegistryPath, document); err != nil {
		unlock()
		t.Fatal(err)
	}
	unlock()
	if err := <-result; !errors.Is(err, errStaleFencingToken) {
		t.Fatalf("stale admission error = %v", err)
	}
	if _, err := os.Stat(startIntentPath(root, "admission-lock")); !os.IsNotExist(err) {
		t.Fatalf("stale start left intent: %v", err)
	}
}

func TestDriveRecoversTerminalCleanupIntentBeforePublishingSummary(t *testing.T) {
	requireEndToEnd(t)
	t.Parallel()
	// 模拟摘要发布后、intent 清理前崩溃留下的持久面：intent 是恢复的唯
	// 一权威，summary 与 state.json 已被清理。
	d := concludePromoted(t)
	f := d.f
	summary, err := f.readSummary()
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(terminalSummaryPath(f.stateDir)); err != nil {
		t.Fatal(err)
	}
	if err := writeJSONAtomic(terminalIntentPath(f.stateDir), summary); err != nil {
		t.Fatalf("write terminal intent: %v", err)
	}
	checkWaiting := func(reader *Application) {
		t.Helper()
		for _, read := range []func() (Run, error){reader.Show} {
			current, err := read()
			if err != nil || current.Status != "FINALIZING_CLEANUP" || current.Next.Kind != workflow.KindWait {
				t.Fatalf("unpublished terminal: %+v %v", current, err)
			}
		}
		next, err := reader.Next()
		if err != nil || next.Kind != workflow.KindWait {
			t.Fatalf("unpublished Next: %+v %v", next, err)
		}
	}
	opened, err := testDependencies().Open(f.root, f.runID)
	if err != nil {
		t.Fatalf("open terminal intent: %v", err)
	}
	checkWaiting(opened)
	if _, err := os.Stat(terminalSummaryPath(f.stateDir)); !os.IsNotExist(err) {
		t.Fatal("read published terminal summary")
	}
	if _, err := os.Stat(filepath.Join(f.stateDir, "state.json")); !os.IsNotExist(err) {
		t.Fatal("read recreated active state")
	}
	recovered, err := opened.Drive()
	if err != nil || recovered.Status != "COMPLETE" || recovered.Next.Kind != workflow.KindComplete {
		t.Fatalf("recovered terminal run = %+v err=%v", recovered, err)
	}
	if _, err := os.Stat(terminalIntentPath(f.stateDir)); !os.IsNotExist(err) {
		t.Fatalf("terminal intent remained after recovery: %v", err)
	}
	if _, err := os.Stat(terminalSummaryPath(f.stateDir)); err != nil {
		t.Fatalf("terminal summary missing after recovery: %v", err)
	}
}

func TestIntakeDigestCanonicalizesArtifactOrderAndBindsAuthorityAndTransport(t *testing.T) {
	t.Parallel()
	left := testReceipt()
	left.Artifacts = append(left.Artifacts, IntakeArtifact{Path: "design.md", Revision: "design-rev"})
	right := left
	right.Artifacts = []IntakeArtifact{{Path: "design.md", Revision: "design-rev"}, {Path: "requirements.md", Revision: left.RequirementRevision}}
	a, err := IntakeDigest(left)
	if err != nil {
		t.Fatal(err)
	}
	b, err := IntakeDigest(right)
	if err != nil {
		t.Fatal(err)
	}
	if a != b {
		t.Fatalf("canonical digest differs by artifact order: %s vs %s", a, b)
	}
	changedAuthority := left
	changedAuthority.Authority = IntakeAuthority("other-driver")
	c, err := IntakeDigest(changedAuthority)
	if err != nil {
		t.Fatal(err)
	}
	if c == a {
		t.Fatal("canonical digest ignored authority binding")
	}
	changedTransport := left
	changedTransport.Transport = IntakeTransport("other-transport")
	d, err := IntakeDigest(changedTransport)
	if err != nil {
		t.Fatal(err)
	}
	if d == a {
		t.Fatal("canonical digest ignored transport binding")
	}
}

func TestStartCanonicalizesArtifactsAndChecksSolutionDigest(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	verifiedStartFixture(t, root)
	requirement := []byte(validationDocument)
	solution := []byte("# solution\n")
	if err := os.WriteFile(filepath.Join(root, "requirements.md"), requirement, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "design.md"), solution, 0o600); err != nil {
		t.Fatal(err)
	}
	preview, err := prepareIdentifiedIntake(t, root, "requirements.md", "design.md", nil, false)
	if err != nil {
		t.Fatal(err)
	}
	receipt := preview.IntakeCandidate
	receipt.RequirementSource = "./requirements.md"
	receipt.Artifacts[0], receipt.Artifacts[1] = receipt.Artifacts[1], receipt.Artifacts[0]
	receipt.Artifacts[0].Path = "./requirements.md"
	f, _, err := startWithSelectedIntake(t, StartOptions{Root: testkit.WithVCSRunner(root, testkit.NewFrozenGitRepo()), ArtifactRoot: root, Request: StartRequest{
		RunID: "canonical-artifacts", BaseSnapshot: testkit.FrozenSnapshot, DefinitionSource: DefaultDefinitionSource,
		DefinitionDigest: definition.WorkflowDefinitionDigest, IntakeConfirmationReceipt: receipt,
	}, Admission: testAdmission(t, root, "target-1", "sha256:package", fixtureProvider)})
	if err != nil {
		t.Fatalf("start with valid normalized bindings: %v", err)
	}
	var request StartRequest
	data, err := os.ReadFile(filepath.Join(root, EngineNamespace, "canonical-artifacts", "request.json"))
	if err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(data, &request); err != nil {
		t.Fatal(err)
	}
	if got := request.IntakeConfirmationReceipt.RequirementSource; got != "requirements.md" {
		t.Fatalf("canonical requirement source = %q", got)
	}
	if got := request.IntakeConfirmationReceipt.Artifacts[0].Path; got != "design.md" {
		t.Fatalf("canonical artifact order = %+v", request.IntakeConfirmationReceipt.Artifacts)
	}
	if _, err := f.Drive(); err != nil {
		t.Fatal(err)
	}
	if _, err := abortVerifiedRun(t, f); err != nil {
		t.Fatal(err)
	}
	var summary TerminalSummary
	data, err = os.ReadFile(filepath.Join(root, EngineNamespace, "canonical-artifacts", "terminal-summary.json"))
	if err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(data, &summary); err != nil {
		t.Fatal(err)
	}
	if got := summary.IntakeReceipt.Confirmation.Artifacts[0].Path; got != "design.md" {
		t.Fatalf("summary artifact order = %+v", summary.IntakeReceipt.Confirmation.Artifacts)
	}

	badRoot := t.TempDir()
	verifiedStartFixture(t, badRoot)
	if err := os.WriteFile(filepath.Join(badRoot, "requirements.md"), requirement, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(badRoot, "design.md"), solution, 0o600); err != nil {
		t.Fatal(err)
	}
	receipt.SolutionDigest = "sha256:" + fmt.Sprintf("%064d", 0)
	_, _, err = testDependencies().Start(StartOptions{Root: testkit.WithVCSRunner(badRoot, testkit.NewFrozenGitRepo()), ArtifactRoot: badRoot, Request: StartRequest{
		RunID: "bad-solution-digest", BaseSnapshot: testkit.FrozenSnapshot, DefinitionSource: DefaultDefinitionSource,
		DefinitionDigest: definition.WorkflowDefinitionDigest, IntakeConfirmationReceipt: receipt,
	}, Admission: testAdmission(t, badRoot, "target-1", "sha256:package", fixtureProvider)})
	if err == nil || !strings.Contains(err.Error(), InvalidIntakeConfirmation) {
		t.Fatalf("bad solution digest error = %v", err)
	}
	if _, statErr := os.Stat(filepath.Join(badRoot, EngineNamespace)); !os.IsNotExist(statErr) {
		t.Fatalf("bad solution digest created engine namespace: %v", statErr)
	}
}

// newEngineRouteFacade 在包内直接构建用于屏障投影的 engine façade。
func newEngineRouteFacade(t *testing.T, runID string) *Application {
	t.Helper()
	root := t.TempDir()
	stateDir := filepath.Join(root, EngineNamespace, runID)
	admission := testAdmission(t, root, "target-1", "sha256:package", "provider.test")
	cd, err := definition.Compile(definition.Workflow(), definition.WorkflowRegistry())
	if err != nil {
		t.Fatalf("compile: %v", err)
	}
	store, err := persistence.NewStore(stateDir, runPersistenceConfig(persistence.Config{
		PackageDigest: "sha256:package", DefinitionSource: DefaultDefinitionSource, InstalledTargetIdentity: "target-1", AcquireAdmission: admission.acquire,
	}))
	if err != nil {
		t.Fatalf("store: %v", err)
	}
	engine, err := runstate.New(store, workflow.Config{Definition: cd, Registry: definition.WorkflowRegistry(), Capacity: 4}, runstate.Sources{})
	if err != nil {
		t.Fatalf("engine: %v", err)
	}
	view, err := workflow.NewPlanningState(definition.Version, workflow.PhaseIntakeRegistered)
	if err != nil {
		t.Fatalf("view: %v", err)
	}
	confirmation := &workflow.IntakeConfirmationReceipt{
		Authority: workflow.IntakeAuthorityStableDriver, Transport: workflow.IntakeTransportStableLauncher,
		Source: "stable-driver", RequirementSource: "requirement.md", RequirementRevision: "rev-1",
		Artifacts:        []workflow.IntakeArtifact{{Path: "requirement.md", Revision: "r1"}},
		SolutionRevision: "s1", SolutionDigest: "sha256:solution",
	}
	fp := runstate.Observation{}
	if err := engine.InitWithMetadata(view, "provider.test", fp, runID, confirmation, "", "", nil); err != nil {
		t.Fatalf("init: %v", err)
	}
	if _, err := engine.RecordIntakeReceipt(workflow.IntakeReceipt{Confirmation: *confirmation, IntakeDigest: "sha256:intake"}, fp); err != nil {
		t.Fatalf("intake receipt: %v", err)
	}
	payload, err := definition.Encode(cd)
	if err != nil {
		t.Fatal(err)
	}
	f := &Application{
		root: root, runID: runID, stateDir: stateDir, metadata: filepath.Join(stateDir, "request.json"),
		store: store, engine: engine, envelope: Envelope{DefinitionDigest: definition.Digest(payload)}, definition: cd, definitionPayload: payload, admission: *admission,
	}
	// 预建 promotion 锁文件：生产的等待式开锁不自建文件（正常由 Start 建立）。
	release, err := coordination.AcquirePath(f.promotionLockPath(), promotionLockDescription)
	if err != nil {
		t.Fatal(err)
	}
	release()
	return f
}

// TestFacadeProjectsThePendingRequirementAsk：修订屏障在位时，未决需求变
// 化 Ask 即 run 的当前外部边界——Show/Status/Next 呈 ask 面与确认包而不
// 报错，Drive 冻结签发也不报错（等待用户而非错误）；放弃后断言屏障解除
// 与需求确认包投影消失。
func TestFacadeProjectsThePendingRequirementAsk(t *testing.T) {
	t.Parallel()
	f := newEngineRouteFacade(t, "pending-ask-face")
	pkg := workflow.RequirementDecisionPackage{
		CandidateRevision: "rev-2", DeltaDigest: "sha256:delta-face", ImpactDigest: "sha256:impact-face",
		Source: workflow.RequirementSourceUserInitiated, Classification: workflow.RequirementClassificationPreserved,
	}
	askEvent, err := workflow.NewRequirementRequestEvent("req-face-ask", pkg,
		workflow.AskOption{ID: "proceed", Label: "确认变更包"}, workflow.AskOption{ID: "abort", Label: "放弃变更"})
	if err != nil {
		t.Fatalf("ask event: %v", err)
	}
	if _, _, err := submitDirectUser(t, f, askEvent); err != nil {
		t.Fatalf("submit ask: %v", err)
	}
	run, err := f.Show()
	if err != nil {
		t.Fatalf("show during the barrier: %v", err)
	}
	if run.PendingRequirementAsk == nil {
		t.Fatal("the pending requirement ask was not projected")
	}
	face := run.PendingRequirementAsk
	if face.RequestID != "req-face-ask" || face.Package == nil || !reflect.DeepEqual(*face.Package, pkg) ||
		len(face.Options) != 2 || face.BaseRevision != "rev-1" {
		t.Fatalf("ask face = %+v", face)
	}
	if run.Next.Kind != workflow.KindAsk || run.Next.Ask == nil {
		t.Fatalf("next during the barrier = %+v, want the ask boundary", run.Next)
	}
	if statusRun, err := f.Show(); err != nil || statusRun.PendingRequirementAsk == nil {
		t.Fatalf("status during the barrier = %v %v", statusRun.PendingRequirementAsk, err)
	}
	if next, err := f.Next(); err != nil || next.Kind != workflow.KindAsk {
		t.Fatalf("next during the barrier = %+v %v", next, err)
	}
	// 屏障期 Drive：签发冻结＝等待用户，不是错误。
	before, err := f.engine.Load()
	if err != nil {
		t.Fatal(err)
	}
	driven, err := f.Drive()
	if err != nil {
		t.Fatalf("drive during the barrier: %v", err)
	}
	if !reflect.DeepEqual(driven.PendingRequirementAsk, face) {
		t.Fatal("drive during the barrier changed the original ask package or token")
	}
	after, err := f.engine.Load()
	if err != nil || !reflect.DeepEqual(before.State.PendingActions(), after.State.PendingActions()) || !reflect.DeepEqual(before.State.PendingHostActions, after.State.PendingHostActions) || !reflect.DeepEqual(before.State.NativeResources, after.State.NativeResources) {
		t.Fatal("requirement barrier issued work or native effects", err)
	}
	// 放弃变更：断言屏障解除、确认包投影消失。
	token, err := f.Freshness("req-face-ask")
	if err != nil {
		t.Fatalf("freshness: %v", err)
	}
	abort, err := workflow.NewDecideEvent("evt-face-ask", "req-face-ask", token, "abort")
	if err != nil {
		t.Fatalf("abort event: %v", err)
	}
	if _, lifted, err := submitDirectUser(t, f, abort); err != nil || lifted.PendingRequirementAsk != nil {
		t.Fatalf("abort lifted the barrier: %v %+v", err, lifted.PendingRequirementAsk)
	}
}

// TestFacadeProjectsEveryPendingAsk：泛化 pending-ask 面覆盖一切未决受
// 限控制 Ask（requestID/control/options/即时 token，按 requestID 排序）
// ——非需求变化的 Ask 同样可见；携包特化面只留给需求变化 Ask。
func TestFacadeProjectsEveryPendingAsk(t *testing.T) {
	t.Parallel()
	f := newEngineRouteFacade(t, "pending-asks-face")
	// 拓扑/路线 Ask 在本夹具前置审查未满足时不落为可决 Ask；终止 Ask
	// 无前置门，承担「普通控制 Ask 也投影」的覆盖。
	options := []workflow.AskOption{{ID: "abort", Label: "终止"}, {ID: "cancel", Label: "取消"}}
	abortAsk := testkit.RequestEvent("req-face-abort", workflow.ControlAbort, options...)
	if _, _, err := submitDirectUser(t, f, abortAsk); err != nil {
		t.Fatalf("submit abort ask: %v", err)
	}
	grant := testkit.RequestEvent("req-face-grant", workflow.ControlReviewRoundGrant, workflow.AskOption{ID: "grant", Label: "授权恰好一轮"}, workflow.AskOption{ID: "decline", Label: "拒绝"})
	if _, _, err := f.Submit(grant); err != nil {
		t.Fatalf("submit grant ask: %v", err)
	}

	run, err := f.Show()
	if err != nil {
		t.Fatalf("show with pending asks: %v", err)
	}
	if len(run.PendingAsks) != 2 {
		t.Fatalf("pending ask faces = %+v, want both asks", run.PendingAsks)
	}
	// 确定性输出：按 requestID 排序。
	if run.PendingAsks[0].RequestID != "req-face-abort" || run.PendingAsks[1].RequestID != "req-face-grant" {
		t.Fatalf("pending ask faces are not sorted: %+v", run.PendingAsks)
	}
	abortFace := run.PendingAsks[0]
	if abortFace.Control != workflow.ControlAbort || len(abortFace.Options) != 2 ||
		abortFace.Options[0].ID != options[0].ID || abortFace.Options[1].ID != options[1].ID {
		t.Fatalf("abort ask face = %+v", abortFace)
	}
	grantFace := run.PendingAsks[1]
	if grantFace.Control != workflow.ControlReviewRoundGrant || len(grantFace.Options) != 2 {
		t.Fatalf("grant ask face = %+v", grantFace)
	}
	for _, face := range run.PendingAsks {
		token, err := f.Freshness(face.RequestID)
		if err != nil || token == "" || face.Token != token {
			t.Fatalf("ask face token = %q, freshness = %q err=%v (request %s)", face.Token, token, err, face.RequestID)
		}
	}
	if run.PendingRequirementAsk != nil {
		t.Fatal("non-requirement asks must not populate the package-carrying face")
	}
	if statusRun, err := f.Show(); err != nil || len(statusRun.PendingAsks) != 2 {
		t.Fatalf("status with pending asks = %d %v", len(statusRun.PendingAsks), err)
	}
}

// testAdmission supplies the same immutable registry/bootstrap contract used by
// installed runs. Only the installed payload and VCS/host execution are fixtures.
var admissionRuntime struct {
	once   sync.Once
	binary []byte
	err    error
}

func testAdmission(t *testing.T, root, recordID, packageDigest, provider string) *Admission {
	t.Helper()
	key := strings.Join([]string{root, recordID, provider}, "\x00")
	admissionFixtureMutex.Lock()
	a := admissionFixtures[key]
	admissionFixtureMutex.Unlock()
	if a != nil {
		return a
	}
	registryPath, target, generation, lease, token := testkit.Installation(t, root, recordID, packageDigest, provider)

	source, err := filepath.Abs("../..")
	if err != nil {
		t.Fatal(err)
	}
	for _, directory := range []string{"prompts", "gates"} {
		err := filepath.WalkDir(filepath.Join(source, directory), func(path string, entry os.DirEntry, err error) error {
			if err != nil {
				return err
			}
			relative, _ := filepath.Rel(source, path)
			destination := filepath.Join(target, relative)
			if entry.IsDir() {
				return os.MkdirAll(destination, 0700)
			}
			body, err := os.ReadFile(path)
			if err != nil {
				return err
			}
			return os.WriteFile(destination, body, 0600)
		})
		if err != nil {
			t.Fatal(err)
		}
	}
	name := "formal-gates"
	if goruntime.GOOS == "windows" {
		name += ".exe"
	}
	admissionRuntime.once.Do(func() {
		binary := filepath.Join(t.TempDir(), name)
		testkit.BuildBinary(t, source, "./internal/app/testdata/native_runtime.go", binary)
		admissionRuntime.binary, admissionRuntime.err = os.ReadFile(binary)
	})
	if admissionRuntime.err != nil {
		t.Fatal(admissionRuntime.err)
	}
	if err := os.MkdirAll(filepath.Join(target, "bin"), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(target, "bin", name), admissionRuntime.binary, 0700); err != nil {
		t.Fatal(err)
	}
	// Unit workflows issue this declared custom gate from their private catalog.
	quality, err := os.ReadFile(filepath.Join(source, "gates", "implementation-quality-gate.md"))
	if err != nil {
		t.Fatal(err)
	}
	for _, gate := range []string{"quality", "security", "performance"} {
		if err := os.WriteFile(filepath.Join(target, "gates", gate+".md"), quality, 0600); err != nil {
			t.Fatal(err)
		}
	}
	admissionFixtureMutex.Lock()
	defer admissionFixtureMutex.Unlock()
	if a := admissionFixtures[key]; a != nil {
		return a
	}
	a = &Admission{RegistryPath: registryPath, Target: target, Root: root,
		Provider: provider, PackageDigest: packageDigest, InstalledTargetIdentity: recordID,
		Generation: generation, Lease: lease, Token: token}
	resolved, _, resolveErr := testkit.FixtureInstallation(*a)
	if resolveErr != nil {
		t.Fatal(resolveErr)
	}
	*a = resolved
	if err := os.WriteFile(a.LauncherPath, admissionRuntime.binary, 0700); err != nil {
		t.Fatal(err)
	}
	admissionFixtures[key] = a
	t.Cleanup(func() {
		admissionFixtureMutex.Lock()
		defer admissionFixtureMutex.Unlock()
		delete(admissionFixtures, key)
	})
	return a
}

var admissionFixtures = map[string]*Admission{}
var admissionFixtureMutex sync.Mutex

// decideAbort 提交并决定 abort 控制，返回未驱动的最新投影（ABORTING）。
// requireEndToEnd skips a test that drives real VCS and native shell processes
// unless the package is built with the e2e tag.
func storedRunCapacity(t *testing.T, f *Application) int {
	t.Helper()
	snapshot, err := f.engine.Load()
	if err != nil {
		t.Fatal(err)
	}
	if snapshot.State.Settings == nil {
		t.Fatal("run has no stored settings")
	}
	return snapshot.State.Settings.Values.Capacity
}

func requireEndToEnd(t *testing.T) {
	t.Helper()
	if !endToEnd {
		t.Skip("drives real VCS and native shell processes; run with -tags e2e")
	}
}

// submitFixtureEvent submits a fixture event through the path its effect
// requires: protected controls come from the direct user, other facts from the host.
func submitFixtureEvent(t *testing.T, f *Application, event workflow.Event) (workflow.Acceptance, Run, error) {
	t.Helper()
	current, err := f.currentOrTerminalState()
	if err != nil {
		return workflow.Acceptance{}, Run{}, err
	}
	if current.State.UserControlRequired(event) {
		_, recorded, err := f.recordedEvent(event)
		if err != nil {
			return workflow.Acceptance{}, Run{}, err
		}
		accepted, run, err := submitDirectUser(t, f, event)
		if err != nil || recorded {
			return accepted, run, err
		}
		result, err := f.AdmitAndAdvance(context.Background(), Session{ObserveOnly: true})
		return accepted, result.Run, err
	}
	return f.Submit(event)
}

// submitDirectUser submits an original event as the direct user interaction
// that confirmed it.
func submitDirectUser(t *testing.T, f *Application, event workflow.Event) (workflow.Acceptance, Run, error) {
	t.Helper()
	accepted, run, _, err := f.submit(event, "USER_INTERACTION", true)
	return accepted, run, err
}

func decideAbort(t *testing.T, f *Application) Run {
	t.Helper()
	ask := testkit.RequestEvent("abort-request", workflow.ControlAbort, workflow.AskOption{ID: "abort", Label: "abort"})
	_, run, err := submitDirectUser(t, f, ask)
	if err != nil {
		t.Fatal(err)
	}
	token := ""
	for _, pending := range run.PendingAsks {
		if pending.RequestID == "abort-request" {
			token = pending.Token
		}
	}
	if token == "" {
		t.Fatal("abort request did not raise a pending ask")
	}
	decide, err := workflow.NewDecideEvent("abort-decide", "abort-request", token, "abort")
	if err != nil {
		t.Fatal(err)
	}
	_, run, err = submitDirectUser(t, f, decide)
	if err != nil {
		t.Fatal(err)
	}
	return run
}

// abortVerifiedRun 提交并决定 abort 控制，驱动 run 到已发布终态（ABORTED）：
// request→decide 两段后 Drive 完成终态清理与摘要发布。
func abortVerifiedRun(t *testing.T, f *Application) (Run, error) {
	t.Helper()
	decideAbort(t, f)
	return f.Drive()
}
