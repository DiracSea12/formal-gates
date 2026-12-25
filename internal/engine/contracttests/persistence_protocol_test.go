package contracttests

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"sort"
	"strings"
	"testing"

	"formal-gates/internal/app/runstate"
	"formal-gates/internal/engine/definition"
	"formal-gates/internal/engine/persistence"
	"formal-gates/internal/engine/testkit"
	testWorkflow "formal-gates/internal/engine/testkit/workflow"
	"formal-gates/internal/engine/workflow"
)

const (
	protocolPackageDigest = "sha256:protocol-fixture-package"
	protocolFingerprint   = "sha256:protocol-fixture-facts"
	protocolProvider      = "protocol-fixture-host"
)

func protocolStore(t *testing.T, dir string, injector func(persistence.FaultPoint) error) *persistence.Store {
	t.Helper()
	store, err := persistence.NewStore(dir, persistence.Config{
		PackageDigest: protocolPackageDigest,
		FaultInjector: injector,
	})
	if err != nil {
		t.Fatalf("NewStore: %v", err)
	}
	return store
}

func protocolSave(t *testing.T, store *persistence.Store, revision uint64, content any, collect func() (string, error)) persistence.SaveResult {
	t.Helper()
	result, err := store.Save(persistence.Transaction{
		ExpectedRevision:    revision,
		ExpectedFingerprint: protocolFingerprint,
		CollectFingerprint:  collect,
		Content:             content,
	})
	if err != nil {
		t.Fatalf("Save revision %d: %v", revision, err)
	}
	return result
}

func protocolEngine(t *testing.T, collect func() (string, error)) (*runstate.Control, runstate.Observation) {
	t.Helper()
	store := protocolStore(t, t.TempDir(), nil)
	compiled, err := definition.Compile(testWorkflow.Workflow(), testWorkflow.Registry())
	if err != nil {
		t.Fatalf("Compile: %v", err)
	}
	engine, err := runstate.New(store, workflow.Config{InternalSteps: testkit.InternalSteps(),
		Definition: compiled,
		Registry:   testWorkflow.Registry(),
		Capacity:   2,
	}, runstate.Sources{})
	if err != nil {
		t.Fatalf("protocol.New: %v", err)
	}
	view, err := workflow.NewPlanningState(testWorkflow.Version, workflow.PhaseIntakeRegistered)
	if err != nil {
		t.Fatalf("decision.NewState: %v", err)
	}
	input := protocolObservation(collect)
	if err := engine.InitWithMetadata(view, protocolProvider, input, "", nil, "", "", nil); err != nil {
		t.Fatalf("Engine.InitWithMetadata: %v", err)
	}
	return engine, input
}

func protocolSubmit(t *testing.T, engine *runstate.Control, input runstate.Observation, event workflow.Event) workflow.Acceptance {
	t.Helper()
	acceptance, err := engine.Submit(event, input)
	if err != nil {
		t.Fatalf("Submit %s: %v", event.ID, err)
	}
	return acceptance
}

func protocolRejectionCode(t *testing.T, err error) string {
	t.Helper()
	var rejected *workflow.RejectedError
	if !errors.As(err, &rejected) {
		t.Fatalf("error %v is not a protocol rejection", err)
	}
	return rejected.Code
}

// The five base envelope identity fields are pre-write fences. Missing and
// mismatched values must be classified before fingerprint collection or protocol writes.
func TestEngineBaseEnvelopeIdentityRejectsEachFieldBeforeWrite(t *testing.T) {
	seedDir := t.TempDir()
	seedStore := protocolStore(t, seedDir, nil)
	stableCollect := func() (string, error) { return protocolFingerprint, nil }
	protocolSave(t, seedStore, 0, map[string]string{"value": "seed"}, stableCollect)
	seedBytes, err := os.ReadFile(filepath.Join(seedDir, "state.json"))
	if err != nil {
		t.Fatalf("read seed state: %v", err)
	}
	var seed map[string]any
	if err := json.Unmarshal(seedBytes, &seed); err != nil {
		t.Fatalf("decode seed state: %v", err)
	}

	cases := []struct {
		name    string
		field   string
		missing bool
		value   string
	}{
		{"missing writer", "writer", true, ""},
		{"wrong writer", "writer", false, "legacy"},
		{"missing state schema", "stateSchemaVersion", true, ""},
		{"old state schema", "stateSchemaVersion", false, "5"},
		{"missing workflow definition", "workflowDefinitionVersion", true, ""},
		{"old workflow definition", "workflowDefinitionVersion", false, "1"},
		{"zero workflow definition", "workflowDefinitionVersion", false, "0"},
		{"missing definition digest", "definitionDigest", true, ""},
		{"wrong definition digest", "definitionDigest", false, "sha256:foreign-definition"},
		{"missing package digest", "packageDigest", true, ""},
		{"wrong package digest", "packageDigest", false, "sha256:foreign-package"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			state := make(map[string]any, len(seed))
			for key, value := range seed {
				state[key] = value
			}
			if tc.missing {
				delete(state, tc.field)
			} else {
				state[tc.field] = tc.value
			}
			invalidBytes, err := json.MarshalIndent(state, "", "  ")
			if err != nil {
				t.Fatalf("encode invalid state: %v", err)
			}
			statePath := filepath.Join(dir, "state.json")
			if err := os.WriteFile(statePath, append(invalidBytes, '\n'), 0o600); err != nil {
				t.Fatalf("write invalid state: %v", err)
			}
			before, err := os.ReadFile(statePath)
			if err != nil {
				t.Fatalf("read invalid state before Save: %v", err)
			}
			store := protocolStore(t, dir, nil)
			collectCalls := 0
			_, err = store.Save(persistence.Transaction{
				ExpectedRevision:    1,
				ExpectedFingerprint: protocolFingerprint,
				CollectFingerprint: func() (string, error) {
					collectCalls++
					return protocolFingerprint, nil
				},
				Content: map[string]string{"value": "must-not-write"},
			})
			var unsupported *persistence.UnsupportedRunVersionError
			if !errors.As(err, &unsupported) || unsupported.Field != tc.field {
				t.Fatalf("Save error = %v, want unsupported %s", err, tc.field)
			}
			if collectCalls != 0 {
				t.Fatalf("invalid envelope collected external facts %d times", collectCalls)
			}
			after, err := os.ReadFile(statePath)
			if err != nil {
				t.Fatalf("read invalid state after Save: %v", err)
			}
			if !reflect.DeepEqual(before, after) {
				t.Fatal("invalid envelope was rewritten")
			}
			entries, err := os.ReadDir(dir)
			if err != nil {
				t.Fatalf("read invalid state directory: %v", err)
			}
			names := make([]string, 0, len(entries))
			for _, entry := range entries {
				names = append(names, entry.Name())
			}
			sort.Strings(names)
			// 被拒路径不落协议字节；目录里只有 state.json 与持久的锁工件。
			if !reflect.DeepEqual(names, []string{"state.json", "write.lock"}) {
				t.Fatalf("invalid envelope left protocol artifacts: %v", names)
			}
		})
	}
}

// Each named crash window must recover to one whole revision: either the
// previous committed state or the complete next state, never a partial mix.
func TestEngineEveryDurableCrashWindowConverges(t *testing.T) {
	cases := []struct {
		point          persistence.FaultPoint
		outcome        persistence.RecoveryOutcome
		revision       uint64
		committedValue string
	}{
		{persistence.FaultTempSyncBefore, persistence.RecoveryClean, 1, "baseline"},
		{persistence.FaultTempSyncAfter, persistence.RecoveryClean, 1, "baseline"},
		{persistence.FaultIntentBefore, persistence.RecoveryClean, 1, "baseline"},
		{persistence.FaultIntentAfter, persistence.RecoveryRecovered, 2, "candidate"},
		{persistence.FaultExecuteBefore, persistence.RecoveryRecovered, 2, "candidate"},
		{persistence.FaultExecuteAfter, persistence.RecoveryCommitted, 2, "candidate"},
		{persistence.FaultObserveBefore, persistence.RecoveryCommitted, 2, "candidate"},
		{persistence.FaultCommitResponseLost, persistence.RecoveryClean, 2, "candidate"},
	}
	for _, tc := range cases {
		t.Run(string(tc.point), func(t *testing.T) {
			dir := t.TempDir()
			stableCollect := func() (string, error) { return protocolFingerprint, nil }
			protocolSave(t, protocolStore(t, dir, nil), 0, map[string]string{"value": "baseline"}, stableCollect)
			faultedStore := protocolStore(t, dir, func(point persistence.FaultPoint) error {
				if point == tc.point {
					return &persistence.InjectedCrashError{Point: point}
				}
				return nil
			})
			_, err := faultedStore.Save(persistence.Transaction{
				ExpectedRevision:    1,
				ExpectedFingerprint: protocolFingerprint,
				CollectFingerprint:  stableCollect,
				Content:             map[string]string{"value": "candidate"},
			})
			if !errors.Is(err, persistence.ErrInjectedCrash) {
				t.Fatalf("Save error = %v, want injected crash", err)
			}
			cleanStore := protocolStore(t, dir, nil)
			report, err := cleanStore.Recover()
			if err != nil {
				t.Fatalf("Recover: %v", err)
			}
			if report.Outcome != tc.outcome || report.Revision != tc.revision {
				t.Fatalf("recovery report = %+v, want outcome=%s revision=%d", report, tc.outcome, tc.revision)
			}
			snapshot, err := cleanStore.Load()
			if err != nil {
				t.Fatalf("Load after recovery: %v", err)
			}
			var content map[string]string
			if err := json.Unmarshal(snapshot.Content, &content); err != nil {
				t.Fatalf("decode recovered content: %v", err)
			}
			if snapshot.Revision != tc.revision || content["value"] != tc.committedValue {
				t.Fatalf("recovered snapshot = revision %d content %v", snapshot.Revision, content)
			}
			entries, err := os.ReadDir(dir)
			if err != nil {
				t.Fatalf("read recovered directory: %v", err)
			}
			names := make([]string, 0, len(entries))
			for _, entry := range entries {
				names = append(names, entry.Name())
			}
			sort.Strings(names)
			if !reflect.DeepEqual(names, persistenceFixtureStateArtifacts) {
				t.Fatalf("recovery left protocol artifacts: %v", names)
			}
		})
	}
}

// Failure classification is a closed routing table. Engine and invariant
// failures may not drift onto the agent edge; only the explicit agent-
// recoverable class permits that route.
func TestEngineFailureRoutingIsClosedAndNonAgentByDefault(t *testing.T) {
	cases := []struct {
		class  definition.FailureClass
		action workflow.RecoveryAction
	}{
		{definition.FailureTransientEngine, workflow.RecoveryRetryEffect},
		{definition.FailureBusinessReject, workflow.RecoveryFail},
		{definition.FailureUserActionRequired, workflow.RecoveryAsk},
		{definition.FailureSideEffectUnknown, workflow.RecoveryReconcile},
		{definition.FailureInvariantViolation, workflow.RecoveryFail},
		{definition.FailureBlockedBug, workflow.RecoveryFail},
		{definition.FailureAgentRecoverable, workflow.RecoveryAgent},
		{definition.FailureClass("UNRECOGNIZED"), workflow.RecoveryOperator},
	}
	for _, tc := range cases {
		route := workflow.RouteFailure(tc.class)
		if route.Class != tc.class || route.Action != tc.action {
			t.Fatalf("RouteFailure(%s) = %+v, want %s", tc.class, route, tc.action)
		}
		if route.Action == workflow.RecoveryAgent && tc.class != definition.FailureAgentRecoverable {
			t.Fatalf("failure class %s dynamically downgraded to agent", tc.class)
		}
	}

	if _, err := workflow.NewWorkerResultEvent("protocol-missing-failure-class", "action", protocolProvider, workflow.OutcomeFail, "sha256:result", ""); err == nil {
		t.Fatal("failed worker result without explicit failure class was accepted")
	}

}

// Provider and Attempt bindings fence every unified admission family before
// ledger mutation. Rejections across native observations and business
// results must leave the same revision and state projection.
func TestEngineProviderAndAttemptRejectionsAreZeroWrite(t *testing.T) {
	fixture, err := testkit.NewProtocolFixture(t.TempDir())
	if err != nil {
		t.Fatalf("NewProtocolFixture: %v", err)
	}
	issued, err := fixture.PrepareReady()
	if err != nil {
		t.Fatalf("PrepareReady: %v", err)
	}
	if len(issued) != 1 {
		t.Fatalf("issued actions = %d, want 1", len(issued))
	}
	action := issued[0]
	operation := reserveFixtureExecution(t, fixture, action.ActionID)
	before, err := fixture.Engine.Load()
	if err != nil {
		t.Fatalf("Load before rejected events: %v", err)
	}

	spawn := nativeFixtureEvent(t, operation, "protocol-wrong-provider-spawn", workflow.ExecutionStarted, "agent", "")
	spawn.Execution.Reference.Provider = "wrong-provider"
	result, err := workflow.NewWorkerResultEvent(
		"protocol-wrong-provider-result", action.ActionID, "wrong-provider", workflow.OutcomePass, "sha256:result", "")
	if err != nil {
		t.Fatalf("NewWorkerResultEvent: %v", err)
	}
	result.Result.Execution = operation.Ref
	stale := nativeFixtureEvent(t, operation, "protocol-stale-attempt", workflow.ExecutionRunning, "agent", "")
	stale.Execution.Ref.AttemptID = "att:stale"
	cases := []struct {
		name  string
		event workflow.Event
		code  string
	}{
		{"spawn provider", spawn, workflow.CodeProviderMismatch},
		{"result provider", result, workflow.CodeProviderMismatch},
		{"observation attempt", stale, workflow.CodeStaleAttempt},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			observedInput, err := fixture.VCS.Observe()
			if err != nil {
				t.Fatalf("Fingerprint: %v", err)
			}
			if _, err := fixture.Engine.Submit(tc.event, observedInput); err == nil {
				t.Fatalf("event %s was accepted", tc.event.ID)
			} else if code := protocolRejectionCode(t, err); code != tc.code {
				t.Fatalf("event %s rejection = %s, want %s", tc.event.ID, code, tc.code)
			}
			after, err := fixture.Engine.Load()
			if err != nil {
				t.Fatalf("Load after rejection: %v", err)
			}
			if after.Revision != before.Revision || !reflect.DeepEqual(after.State, before.State) {
				t.Fatalf("rejected event %s changed durable state", tc.event.ID)
			}
		})
	}
}

// Constructing the persistent engine with an explicit isolated project root must
// leave host, resource, and stable namespaces untouched. The only durable file
// is the engine state selected by the test-only fixture.
func TestEngineEngineWritesStayInsideExplicitIsolationRoot(t *testing.T) {
	project, err := testkit.NewIsolatedProject(t.TempDir())
	if err != nil {
		t.Fatalf("NewIsolatedProject: %v", err)
	}
	before, err := project.Snapshot()
	if err != nil {
		t.Fatalf("Snapshot before engine: %v", err)
	}
	fixture, err := testkit.NewProtocolFixture(project.Root)
	if err != nil {
		t.Fatalf("NewProtocolFixture: %v", err)
	}
	issued, err := fixture.PrepareReady()
	if err != nil {
		t.Fatalf("PrepareReady: %v", err)
	}
	if len(issued) != 1 {
		t.Fatalf("issued actions = %d, want 1", len(issued))
	}
	if _, err := fixture.Host.Spawn(issued[0].ActionID, "protocol-isolated-agent", "spawned"); err != nil {
		t.Fatalf("FakeHost.Spawn: %v", err)
	}
	if _, err := fixture.Worker.Result(issued[0].ActionID, workflow.OutcomePass, "sha256:isolated-result", ""); err != nil {
		t.Fatalf("FakeWorker.Result: %v", err)
	}
	after, err := project.Snapshot()
	if err != nil {
		t.Fatalf("Snapshot after engine: %v", err)
	}
	changes := (&testkit.FakeVCS{Root: project.Root}).Diff(before, after)
	// 引擎只允许改动隔离根内的状态与锁工件：state.json 必须写入，
	// write.lock 是持久的目录互斥工件（每次持锁刷新诊断内容）。
	allowed := map[string]bool{"engine-state/state.json": true, "engine-state/write.lock": true}
	changedPaths := map[string]bool{}
	for _, change := range changes {
		if !allowed[change.Path] {
			t.Fatalf("isolated engine changes = %+v", changes)
		}
		changedPaths[change.Path] = true
	}
	if !changedPaths["engine-state/state.json"] {
		t.Fatalf("engine state was not written inside the isolation root: %+v", changes)
	}
	for _, dir := range []string{
		project.HostConfig,
		project.State,
		project.Resources,
		project.StableState,
		project.StableRun,
	} {
		entries, err := os.ReadDir(dir)
		if err != nil {
			t.Fatalf("read namespace %s: %v", dir, err)
		}
		if len(entries) != 0 {
			t.Fatalf("isolated engine modified namespace %s: %v", dir, entries)
		}
	}
}

// A stale writer must fail its revision comparison before collecting external
// facts or creating any persistence protocol artifacts.
func TestEngineCASConflictSkipsFingerprintAndArtifacts(t *testing.T) {
	dir := t.TempDir()
	store := protocolStore(t, dir, nil)
	stableCollect := func() (string, error) { return protocolFingerprint, nil }
	protocolSave(t, store, 0, map[string]string{"value": "committed"}, stableCollect)

	before, err := os.ReadFile(filepath.Join(dir, "state.json"))
	if err != nil {
		t.Fatalf("read committed state: %v", err)
	}
	store = protocolStore(t, dir, nil)
	collectCalls := 0
	_, err = store.Save(persistence.Transaction{
		ExpectedRevision:    0,
		ExpectedFingerprint: protocolFingerprint,
		CollectFingerprint: func() (string, error) {
			collectCalls++
			return protocolFingerprint, nil
		},
		Content: map[string]string{"value": "stale-writer"},
	})
	var conflict *persistence.RevisionConflictError
	if !errors.As(err, &conflict) || conflict.Expected != 0 || conflict.Observed != 1 {
		t.Fatalf("stale Save error = %v, want revision 0 -> 1 conflict", err)
	}
	if collectCalls != 0 {
		t.Fatalf("stale Save collected external facts %d times, want 0", collectCalls)
	}
	after, err := os.ReadFile(filepath.Join(dir, "state.json"))
	if err != nil {
		t.Fatalf("read state after conflict: %v", err)
	}
	if !reflect.DeepEqual(before, after) {
		t.Fatal("revision conflict changed committed state bytes")
	}
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatalf("read state directory: %v", err)
	}
	names := make([]string, 0, len(entries))
	for _, entry := range entries {
		names = append(names, entry.Name())
	}
	sort.Strings(names)
	if !reflect.DeepEqual(names, persistenceFixtureStateArtifacts) {
		t.Fatalf("revision conflict left protocol artifacts: %v", names)
	}
}

// Recovery may only rename a staged document after validating the staged
// runtime envelope. A foreign staged package is residual, not a new state.
func TestEngineRecoveryQuarantinesStagedEnvelopeMismatch(t *testing.T) {
	dir := t.TempDir()
	stableCollect := func() (string, error) { return protocolFingerprint, nil }
	store := protocolStore(t, dir, nil)
	protocolSave(t, store, 0, map[string]string{"value": "baseline"}, stableCollect)

	crashing := protocolStore(t, dir, func(point persistence.FaultPoint) error {
		if point == persistence.FaultIntentAfter {
			return &persistence.InjectedCrashError{Point: point}
		}
		return nil
	})
	_, err := crashing.Save(persistence.Transaction{
		ExpectedRevision:    1,
		ExpectedFingerprint: protocolFingerprint,
		CollectFingerprint:  stableCollect,
		Content:             map[string]string{"value": "uncommitted"},
	})
	if !errors.Is(err, persistence.ErrInjectedCrash) {
		t.Fatalf("faulted Save error = %v, want injected crash", err)
	}

	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatalf("read crashed state directory: %v", err)
	}
	stagedPath := ""
	for _, entry := range entries {
		if !entry.IsDir() && strings.HasPrefix(entry.Name(), ".state.json.") &&
			strings.HasSuffix(entry.Name(), ".tmp") {
			stagedPath = filepath.Join(dir, entry.Name())
			break
		}
	}
	if stagedPath == "" {
		t.Fatal("crash after intent did not leave a staged document")
	}
	stagedBytes, err := os.ReadFile(stagedPath)
	if err != nil {
		t.Fatalf("read staged document: %v", err)
	}
	var staged map[string]any
	if err := json.Unmarshal(stagedBytes, &staged); err != nil {
		t.Fatalf("decode staged document: %v", err)
	}
	staged["packageDigest"] = "sha256:foreign-runtime"
	stagedBytes, err = json.MarshalIndent(staged, "", "  ")
	if err != nil {
		t.Fatalf("encode foreign staged document: %v", err)
	}
	if err := os.WriteFile(stagedPath, append(stagedBytes, '\n'), 0o600); err != nil {
		t.Fatalf("write foreign staged document: %v", err)
	}

	store = protocolStore(t, dir, nil)
	report, err := store.Recover()
	if err != nil {
		t.Fatalf("Recover: %v", err)
	}
	if report.Outcome != persistence.RecoveryResidual || report.Revision != 1 {
		t.Fatalf("recovery report = %+v, want residual at revision 1", report)
	}
	snapshot, err := store.Load()
	if err != nil {
		t.Fatalf("Load recovered state: %v", err)
	}
	var content map[string]string
	if err := json.Unmarshal(snapshot.Content, &content); err != nil {
		t.Fatalf("decode recovered content: %v", err)
	}
	if snapshot.Revision != 1 || !reflect.DeepEqual(content, map[string]string{"value": "baseline"}) {
		t.Fatalf("foreign staged envelope replaced committed state: revision=%d content=%v", snapshot.Revision, content)
	}
	if names := persistenceFixtureArtifactNames(t, dir); !reflect.DeepEqual(names, persistenceFixtureStateArtifacts) {
		t.Fatalf("residual recovery did not clean protocol artifacts: %v", names)
	}
}

// Event-ledger replay is a read-only path: once an acceptance is durable, a
// changed or unavailable external fingerprint cannot turn the same event into
// a second write attempt.
func TestEngineReplaySkipsFingerprintRevalidation(t *testing.T) {
	collectCalls := 0
	var collectErr error
	engine, input := protocolEngine(t, func() (string, error) {
		collectCalls++
		if collectErr != nil {
			return "", collectErr
		}
		return protocolFingerprint, nil
	})
	request := testkit.RequestEvent("protocol-replay-request", workflow.ControlAbort, workflow.AskOption{ID: "cancel", Label: "Keep running"})
	first := protocolSubmit(t, engine, input, request)
	before, err := engine.Load()
	if err != nil {
		t.Fatalf("Load before replay: %v", err)
	}
	callsBeforeReplay := collectCalls
	collectErr = errors.New("external facts unavailable")
	replayInput := input
	replayInput.Facts = workflow.Facts{Facts: []workflow.Fact{{Source: workflow.SourceFile, Key: "protocol-fixture", Value: "sha256:obsolete-caller-fingerprint"}}}
	replayed, err := engine.Submit(request, replayInput)
	if err != nil {
		t.Fatalf("same-event replay revalidated external facts: %v", err)
	}
	if !reflect.DeepEqual(replayed, first) {
		t.Fatalf("replayed acceptance = %+v, want durable %+v", replayed, first)
	}
	if collectCalls != callsBeforeReplay {
		t.Fatalf("same-event replay called fingerprint collector: before=%d after=%d", callsBeforeReplay, collectCalls)
	}
	after, err := engine.Load()
	if err != nil {
		t.Fatalf("Load after replay: %v", err)
	}
	if after.Revision != before.Revision || !reflect.DeepEqual(after.State, before.State) {
		t.Fatal("same-event replay changed durable state")
	}
}

// A duplicate payload under a fresh event ID must durably occupy that ID.
// This rotates revision-bound freshness, and the occupied ID can never be
// reused for different canonical bytes.
func TestEngineNewEventIDDuplicatePayloadIsDurablyOccupied(t *testing.T) {
	fixture, err := testkit.NewProtocolFixture(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	issued, err := fixture.PrepareReady()
	if err != nil || len(issued) != 1 {
		t.Fatal(issued, err)
	}
	engine, action := fixture.Engine, issued[0].ActionID
	state, err := engine.Load()
	if err != nil {
		t.Fatal(err)
	}
	mark := state.State.PendingActions()[action].ReviewSeries
	input, err := fixture.VCS.Observe()
	if err != nil {
		t.Fatal(err)
	}
	request := testkit.RequestEvent("protocol-freshness-request", workflow.ControlAbort, workflow.AskOption{ID: "keep", Label: "keep"})
	protocolSubmit(t, engine, input, request)
	if first, err := fixture.Worker.ResultEventFor("protocol-result-first", action, mark, "sha256:original-result"); err != nil || first.Status != "STAGED" {
		t.Fatal("original result was not staged", first, err)
	}
	token, err := engine.Freshness("protocol-freshness-request")
	if err != nil {
		t.Fatalf("Freshness: %v", err)
	}
	before, err := engine.Load()
	if err != nil {
		t.Fatalf("Load before duplicate: %v", err)
	}
	duplicateAcceptance, err := fixture.Worker.ResultEventFor("protocol-result-duplicate", action, mark, "sha256:original-result")
	if err != nil {
		t.Fatal(err)
	}
	if duplicateAcceptance.Status != "DUPLICATE" || duplicateAcceptance.Revision != before.Revision+1 {
		t.Fatalf("payload duplicate acceptance = %+v", duplicateAcceptance)
	}
	afterDuplicate, err := engine.Load()
	if err != nil {
		t.Fatalf("Load after duplicate: %v", err)
	}
	if afterDuplicate.Revision != before.Revision+1 {
		t.Fatalf("payload duplicate revision: before=%d after=%d", before.Revision, afterDuplicate.Revision)
	}
	if _, recorded := afterDuplicate.State.Events["protocol-result-duplicate"]; !recorded {
		t.Fatal("payload duplicate event ID was not durably occupied")
	}
	if len(afterDuplicate.State.Events) != len(before.State.Events)+1 {
		t.Fatalf("payload duplicate ledger size: before=%d after=%d", len(before.State.Events), len(afterDuplicate.State.Events))
	}
	if _, err := fixture.Worker.ResultEventFor("protocol-result-duplicate", action, mark, "sha256:different-result"); err == nil {
		t.Fatal("occupied duplicate event ID accepted different payload")
	} else if code := protocolRejectionCode(t, err); code != workflow.CodeDuplicateEventMismatch {
		t.Fatalf("occupied ID conflict code = %s", code)
	}
	decide, err := workflow.NewDecideEvent(
		"protocol-freshness-decision", "protocol-freshness-request", token, "keep")
	if err != nil {
		t.Fatalf("NewDecideEvent: %v", err)
	}
	if _, err := engine.Submit(decide, input); err == nil {
		t.Fatal("payload duplicate did not rotate freshness")
	} else if code := protocolRejectionCode(t, err); code != workflow.CodeStaleFreshness {
		t.Fatalf("stale decision code = %s", code)
	}
	freshToken, err := engine.Freshness("protocol-freshness-request")
	if err != nil {
		t.Fatalf("Freshness after duplicate: %v", err)
	}
	freshDecide, err := workflow.NewDecideEvent(
		"protocol-freshness-decision-fresh", "protocol-freshness-request", freshToken, "keep")
	if err != nil {
		t.Fatalf("NewDecideEvent fresh: %v", err)
	}
	accepted := protocolSubmit(t, engine, input, freshDecide)
	if accepted.Status != "ACCEPTED" {
		t.Fatalf("decision after payload duplicate = %+v", accepted)
	}
}

// A delayed native creation must identify the exact reserved execution before
// it can pair that execution's pending semantic result.
func TestEngineUnknownCreationRequiresExactRegistration(t *testing.T) {
	fixture, err := testkit.NewProtocolFixture(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	issued, err := fixture.PrepareReady()
	if err != nil || len(issued) != 1 {
		t.Fatal(issued, err)
	}
	action := issued[0].ActionID
	operation := reserveFixtureExecution(t, fixture, action)
	state, err := fixture.Engine.Load()
	if err != nil {
		t.Fatal(err)
	}
	if accepted, err := fixture.Worker.ReviewResultBeforeReceipt(action, state.State.PendingActions()[action].ReviewSeries, "sha256:protocol-result"); err != nil || accepted.Status != "STAGED" {
		t.Fatal(accepted, err)
	}
	observe := func(event workflow.Event) {
		input, err := fixture.VCS.Observe()
		if err != nil {
			t.Fatal(err)
		}
		protocolSubmit(t, fixture.Engine, input, event)
	}
	observe(nativeFixtureEvent(t, operation, "creation-unknown", workflow.ExecutionStartUncertain, "", ""))
	foreign := nativeFixtureEvent(t, operation, "foreign-creation", workflow.ExecutionStarted, "unrelated-agent", "")
	foreign.Execution.Ref.ExecutionID = "foreign-execution"
	input, err := fixture.VCS.Observe()
	if err != nil {
		t.Fatal(err)
	}
	if _, err := fixture.Engine.Submit(foreign, input); err == nil || protocolRejectionCode(t, err) != workflow.CodeStaleAttempt {
		t.Fatal("foreign creation escaped its execution binding", err)
	}
	state, err = fixture.Engine.Load()
	if err != nil {
		t.Fatal(err)
	}
	_, execution, err := state.State.Execution(operation.Ref)
	if err != nil || execution.Reference.Provider != "" || len(state.State.StagedResults) != 1 || len(state.State.Results) != 0 || state.State.PendingActions()[action].AttemptID != operation.Ref.AttemptID {
		t.Fatal("foreign creation claimed a native execution or released its pending result", err)
	}
	observe(nativeFixtureEvent(t, operation, "registered-original", workflow.ExecutionStarted, "original-agent", ""))
	if _, err := fixture.Host.Finish("completed-original", action, workflow.ExecutionCompleted); err != nil {
		t.Fatal(err)
	}
	state, err = fixture.Engine.Load()
	if err != nil {
		t.Fatal(err)
	}
	if len(state.State.StagedResults) != 0 || state.State.Results[action].PayloadDigest != "sha256:protocol-result" || len(state.State.PendingActions()) != 0 {
		t.Fatal("exact original registration and termination did not settle staged evidence")
	}
}

// Unobservable execution retains its original business duty. Recovery cannot
// infer a stopped writer or a user decision from an absent native observation.
func TestEngineUnknownObservationPreservesCurrentAttempt(t *testing.T) {
	fixture, err := testkit.NewProtocolFixture(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	issued, err := fixture.PrepareReady()
	if err != nil || len(issued) != 1 {
		t.Fatal(issued, err)
	}
	action := issued[0].ActionID
	if _, err := fixture.Host.Spawn(action, "original-worker", "spawned"); err != nil {
		t.Fatal(err)
	}
	operation := reserveFixtureExecution(t, fixture, action)
	before, err := fixture.Engine.Load()
	if err != nil {
		t.Fatal(err)
	}
	input, err := fixture.VCS.Observe()
	if err != nil {
		t.Fatal(err)
	}
	event := nativeFixtureEvent(t, operation, "observation-unavailable", workflow.ExecutionUnobservable, "original-worker", "")
	accepted := protocolSubmit(t, fixture.Engine, input, event)
	if accepted.RecoveryAction != "" {
		t.Fatal("missing observation manufactured a recovery decision")
	}
	restarted, _, err := fixture.Restart()
	if err != nil {
		t.Fatal(err)
	}
	after, err := restarted.Engine.Load()
	if err != nil {
		t.Fatal(err)
	}
	original := before.State.Attempts[operation.Ref.AttemptID]
	attempt, execution, err := after.State.Execution(operation.Ref)
	if err != nil || attempt.ID != original.ID || attempt.ActionID != original.ActionID || len(attempt.Executions) != 1 || attempt.BusinessFailures != original.BusinessFailures || execution.Termination() != nil || execution.Observed.Reason != event.Execution.Reason || len(after.State.PendingAsks) != len(before.State.PendingAsks) {
		t.Fatal("unknown observation changed execution authority", err)
	}
	if ref, _, err := restarted.Engine.ReserveExecution(action, operation.Parent, input); err != nil || ref != operation.Ref {
		t.Fatal("unknown writer authorized a replacement", ref, err)
	}
}

func TestEngineIntegrityMismatchFencesEveryStateOperation(t *testing.T) {
	dir := t.TempDir()
	store := protocolStore(t, dir, nil)
	stableCollect := func() (string, error) { return protocolFingerprint, nil }
	protocolSave(t, store, 0, map[string]string{"value": "trusted"}, stableCollect)

	statePath := filepath.Join(dir, "state.json")
	data, err := os.ReadFile(statePath)
	if err != nil {
		t.Fatalf("read trusted state: %v", err)
	}
	var document map[string]any
	if err := json.Unmarshal(data, &document); err != nil {
		t.Fatalf("decode trusted state: %v", err)
	}
	content, ok := document["content"].(map[string]any)
	if !ok {
		t.Fatalf("state content has type %T, want object", document["content"])
	}
	content["value"] = "tampered"
	corrupt, err := json.MarshalIndent(document, "", "  ")
	if err != nil {
		t.Fatalf("encode corrupt state: %v", err)
	}
	corrupt = append(corrupt, '\n')
	if err := os.WriteFile(statePath, corrupt, 0o600); err != nil {
		t.Fatalf("write corrupt state: %v", err)
	}

	assertIntegrity := func(operation string, err error) {
		t.Helper()
		var mismatch *persistence.IntegrityMismatchError
		if !errors.As(err, &mismatch) || mismatch.Path != statePath {
			t.Fatalf("%s error = %v, want integrity mismatch for %s", operation, err, statePath)
		}
		if !strings.HasPrefix(err.Error(), persistence.StateIntegrityCode+":") {
			t.Fatalf("%s error = %q, want code %s", operation, err, persistence.StateIntegrityCode)
		}
	}
	_, err = store.Load()
	assertIntegrity("Load", err)

	collectCalls := 0
	_, err = store.Save(persistence.Transaction{
		ExpectedRevision:    1,
		ExpectedFingerprint: protocolFingerprint,
		CollectFingerprint: func() (string, error) {
			collectCalls++
			return protocolFingerprint, nil
		},
		Content: map[string]string{"value": "replacement"},
	})
	assertIntegrity("Save", err)
	if collectCalls != 0 {
		t.Fatalf("integrity failure collected external facts %d times", collectCalls)
	}
	_, err = store.Recover()
	assertIntegrity("Recover", err)

	after, err := os.ReadFile(statePath)
	if err != nil {
		t.Fatalf("read corrupt state after operations: %v", err)
	}
	if !reflect.DeepEqual(after, corrupt) {
		t.Fatal("integrity failure path rewrote authoritative state")
	}
	if names := persistenceFixtureArtifactNames(t, dir); !reflect.DeepEqual(names, persistenceFixtureStateArtifacts) {
		t.Fatalf("integrity failure left protocol artifacts: %v", names)
	}
}

// External facts are checked on both sides of the atomic replacement. A
// pre-write change is zero-write; a post-write change reports that the whole
// new revision committed and requires re-observation rather than rollback.
func TestEngineFingerprintChangesDistinguishRejectedAndCommittedWrites(t *testing.T) {
	dir := t.TempDir()
	store := protocolStore(t, dir, nil)
	stableCollect := func() (string, error) { return protocolFingerprint, nil }
	protocolSave(t, store, 0, map[string]string{"value": "baseline"}, stableCollect)
	statePath := filepath.Join(dir, "state.json")
	baseline, err := os.ReadFile(statePath)
	if err != nil {
		t.Fatalf("read baseline: %v", err)
	}

	beforeCalls := 0
	_, err = store.Save(persistence.Transaction{
		ExpectedRevision:    1,
		ExpectedFingerprint: protocolFingerprint,
		CollectFingerprint: func() (string, error) {
			beforeCalls++
			return "sha256:changed-before", nil
		},
		Content: map[string]string{"value": "must-not-commit"},
	})
	var changedBefore *persistence.FingerprintChangedError
	if !errors.As(err, &changedBefore) || changedBefore.Phase != persistence.FingerprintPhaseBefore || changedBefore.Committed {
		t.Fatalf("pre-write fingerprint error = %v", err)
	}
	if beforeCalls != 1 {
		t.Fatalf("pre-write collector calls = %d, want 1", beforeCalls)
	}
	afterRejected, err := os.ReadFile(statePath)
	if err != nil {
		t.Fatalf("read state after pre-write rejection: %v", err)
	}
	if !reflect.DeepEqual(afterRejected, baseline) {
		t.Fatal("pre-write fingerprint change modified state")
	}
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatalf("read state directory after pre-write rejection: %v", err)
	}
	names := make([]string, 0, len(entries))
	for _, entry := range entries {
		names = append(names, entry.Name())
	}
	sort.Strings(names)
	// 被拒路径不落协议字节；目录里只有 state.json 与持久的锁工件。
	if !reflect.DeepEqual(names, []string{"state.json", "write.lock"}) {
		t.Fatalf("pre-write fingerprint rejection left protocol artifacts: %v", names)
	}

	afterCalls := 0
	result, err := store.Save(persistence.Transaction{
		ExpectedRevision:    1,
		ExpectedFingerprint: protocolFingerprint,
		CollectFingerprint: func() (string, error) {
			afterCalls++
			if afterCalls == 1 {
				return protocolFingerprint, nil
			}
			return "sha256:changed-after", nil
		},
		Content: map[string]string{"value": "candidate"},
	})
	var changedAfter *persistence.FingerprintChangedError
	if !errors.As(err, &changedAfter) || changedAfter.Phase != persistence.FingerprintPhaseAfter || !changedAfter.Committed {
		t.Fatalf("post-write fingerprint error = %v", err)
	}
	if result.Revision != 2 || afterCalls != 2 {
		t.Fatalf("post-write result = %+v collector calls = %d", result, afterCalls)
	}
	snapshot, err := store.Load()
	if err != nil {
		t.Fatalf("Load committed candidate: %v", err)
	}
	var content map[string]string
	if err := json.Unmarshal(snapshot.Content, &content); err != nil {
		t.Fatalf("decode committed candidate: %v", err)
	}
	if snapshot.Revision != 2 || content["value"] != "candidate" {
		t.Fatalf("post-write state = revision %d content %v", snapshot.Revision, content)
	}
	if names := persistenceFixtureArtifactNames(t, dir); !reflect.DeepEqual(names, persistenceFixtureStateArtifacts) {
		t.Fatalf("post-write fingerprint path left protocol artifacts: %v", names)
	}
}

// Event identity is a hard ledger key. Reusing an ID with different canonical
// bytes must fail before fingerprint collection and leave the first durable
// acceptance untouched.
func TestEngineSameEventIDDifferentDigestIsZeroWrite(t *testing.T) {
	collectCalls := 0
	engine, input := protocolEngine(t, func() (string, error) {
		collectCalls++
		return protocolFingerprint, nil
	})
	first := testkit.RequestEvent("protocol-digest-key", workflow.ControlAbort, workflow.AskOption{ID: "cancel", Label: "Keep running"})
	protocolSubmit(t, engine, input, first)
	before, err := engine.Load()
	if err != nil {
		t.Fatalf("Load before conflicting replay: %v", err)
	}
	callsBeforeConflict := collectCalls
	conflicting := testkit.RequestEvent("protocol-digest-key", workflow.ControlAbort, workflow.AskOption{ID: "cancel", Label: "different-payload"})
	if _, err := engine.Submit(conflicting, input); err == nil {
		t.Fatal("same event ID with different digest was accepted")
	} else if code := protocolRejectionCode(t, err); code != workflow.CodeDuplicateEventMismatch {
		t.Fatalf("conflicting replay code = %s", code)
	}
	if collectCalls != callsBeforeConflict {
		t.Fatalf("conflicting replay collected external facts: before=%d after=%d", callsBeforeConflict, collectCalls)
	}
	after, err := engine.Load()
	if err != nil {
		t.Fatalf("Load after conflicting replay: %v", err)
	}
	if after.Revision != before.Revision || !reflect.DeepEqual(after.State, before.State) {
		t.Fatal("different-digest replay changed durable state")
	}
}

// Freshness is revision-bound. An original native observation rotates the token;
// the stale decision is rejected without ledger mutation, while a decision
// using the re-fetched token is accepted.
func TestEngineInterveningCommitInvalidatesFreshnessToken(t *testing.T) {
	fixture, err := testkit.NewProtocolFixture(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	issued, err := fixture.PrepareReady()
	if err != nil || len(issued) != 1 {
		t.Fatal(issued, err)
	}
	engine := fixture.Engine
	operation := reserveFixtureExecution(t, fixture, issued[0].ActionID)
	input, err := fixture.VCS.Observe()
	if err != nil {
		t.Fatal(err)
	}
	request := testkit.RequestEvent("protocol-stale-request", workflow.ControlAbort, workflow.AskOption{ID: "cancel", Label: "Keep running"})
	protocolSubmit(t, engine, input, request)
	staleToken, err := engine.Freshness("protocol-stale-request")
	if err != nil {
		t.Fatalf("Freshness before observation: %v", err)
	}
	observation := nativeFixtureEvent(t, operation, "protocol-native-observation", workflow.ExecutionStarted, "protocol-identity", "")
	protocolSubmit(t, engine, input, observation)
	beforeStale, err := engine.Load()
	if err != nil {
		t.Fatalf("Load before stale decision: %v", err)
	}
	_, execution, err := beforeStale.State.Execution(operation.Ref)
	if err != nil || !reflect.DeepEqual(execution.Observed, observation.Execution) {
		t.Fatal("intervening observation was not recorded for the original execution", execution, err)
	}
	staleDecision, err := workflow.NewDecideEvent(
		"protocol-stale-decision", "protocol-stale-request", staleToken, "cancel")
	if err != nil {
		t.Fatalf("NewDecideEvent stale: %v", err)
	}
	if _, err := engine.Submit(staleDecision, input); err == nil {
		t.Fatal("stale freshness token was accepted")
	} else if code := protocolRejectionCode(t, err); code != workflow.CodeStaleFreshness {
		t.Fatalf("stale decision code = %s", code)
	}
	afterStale, err := engine.Load()
	if err != nil {
		t.Fatalf("Load after stale decision: %v", err)
	}
	if afterStale.Revision != beforeStale.Revision || !reflect.DeepEqual(afterStale.State, beforeStale.State) {
		t.Fatal("stale freshness rejection changed durable state")
	}

	currentToken, err := engine.Freshness("protocol-stale-request")
	if err != nil {
		t.Fatalf("Freshness after observation: %v", err)
	}
	if currentToken == staleToken {
		t.Fatal("intervening commit did not rotate freshness token")
	}
	freshDecision, err := workflow.NewDecideEvent(
		"protocol-fresh-decision", "protocol-stale-request", currentToken, "cancel")
	if err != nil {
		t.Fatalf("NewDecideEvent fresh: %v", err)
	}
	if acceptance := protocolSubmit(t, engine, input, freshDecision); acceptance.Status != "ACCEPTED" {
		t.Fatalf("fresh decision acceptance = %+v", acceptance)
	}
}

// Two writers may race after reading the same revision, but the directory
// lock and CAS must prevent a lost update. Retrying only the rejected caller
// converges to two durable events and two pending Asks.
func TestEngineConcurrentSubmitConvergesWithoutLostUpdate(t *testing.T) {
	fixture, err := testkit.NewProtocolFixture(t.TempDir())
	if err != nil {
		t.Fatalf("NewProtocolFixture: %v", err)
	}
	if _, err := fixture.PrepareReady(); err != nil {
		t.Fatalf("PrepareReady: %v", err)
	}
	baseline, err := fixture.Engine.Load()
	if err != nil {
		t.Fatalf("Load baseline: %v", err)
	}
	first := testkit.RequestEvent("protocol-concurrent-first", workflow.ControlAbort, workflow.AskOption{ID: "cancel", Label: "Keep running"})
	second := testkit.RequestEvent("protocol-concurrent-second", workflow.ControlAbort, workflow.AskOption{ID: "cancel", Label: "Keep running"})
	observedInput, err := fixture.VCS.Observe()
	if err != nil {
		t.Fatalf("Fingerprint: %v", err)
	}
	events := []workflow.Event{first, second}
	results := testkit.SubmitConcurrently(
		func() (workflow.Acceptance, error) { return fixture.Engine.Submit(first, observedInput) },
		func() (workflow.Acceptance, error) { return fixture.Engine.Submit(second, observedInput) },
	)
	initialSuccesses := 0
	for index, submitErr := range results {
		if submitErr == nil {
			initialSuccesses++
			continue
		}
		var conflict *persistence.RevisionConflictError
		var held *persistence.LockHeldError
		if !errors.As(submitErr, &conflict) && !errors.As(submitErr, &held) {
			t.Fatalf("concurrent submit %d error = %v", index, submitErr)
		}
		if _, retryErr := fixture.Engine.Submit(events[index], observedInput); retryErr != nil {
			t.Fatalf("retry concurrent submit %d: %v", index, retryErr)
		}
	}
	if initialSuccesses == 0 {
		t.Fatal("both concurrent writers failed before committing")
	}
	final, err := fixture.Engine.Load()
	if err != nil {
		t.Fatalf("Load converged state: %v", err)
	}
	if final.Revision != baseline.Revision+2 || len(final.State.Events) != 2 || len(final.State.PendingAsks) != 2 {
		t.Fatalf("converged state = revision %d events %d asks %d", final.Revision, len(final.State.Events), len(final.State.PendingAsks))
	}
	for _, id := range []string{"protocol-concurrent-first", "protocol-concurrent-second"} {
		if _, recorded := final.State.Events[id]; !recorded {
			t.Fatalf("concurrent event %s was lost", id)
		}
		if _, pending := final.State.PendingAsks[id]; !pending {
			t.Fatalf("concurrent request %s has no pending Ask", id)
		}
	}
}

// A result received before native registration survives Store recovery. Its
// exact registration and termination settle the staged semantics once.
func TestEngineResultBeforeReceiptSurvivesRestartAndSettlesOnce(t *testing.T) {
	fixture, err := testkit.NewProtocolFixture(t.TempDir())
	if err != nil {
		t.Fatalf("NewProtocolFixture: %v", err)
	}
	issued, err := fixture.PrepareReady()
	if err != nil {
		t.Fatalf("PrepareReady: %v", err)
	}
	if len(issued) != 1 {
		t.Fatalf("issued actions = %d, want 1", len(issued))
	}
	actionID := issued[0].ActionID
	issuedState, err := fixture.Engine.Load()
	if err != nil {
		t.Fatal(err)
	}
	staged, err := fixture.Worker.ReviewResultBeforeReceipt(actionID, issuedState.State.PendingActions()[actionID].ReviewSeries, "sha256:protocol-restart-result")
	if err != nil {
		t.Fatalf("ResultBeforeReceipt: %v", err)
	}
	if staged.Status != "STAGED" {
		t.Fatalf("result-before-receipt acceptance = %+v", staged)
	}

	restarted, report, err := fixture.Restart()
	if err != nil {
		t.Fatalf("Restart: %v", err)
	}
	if report.Outcome != persistence.RecoveryClean {
		t.Fatalf("restart recovery = %+v, want clean", report)
	}
	afterRestart, err := restarted.Engine.Load()
	if err != nil {
		t.Fatalf("Load after restart: %v", err)
	}
	if _, waiting := afterRestart.State.StagedResults[fixtureExecutionReference(t, afterRestart.State, actionID).ExecutionID]; !waiting {
		t.Fatal("restart lost staged worker result")
	}
	if _, completed := afterRestart.State.Results[actionID]; completed {
		t.Fatal("result completed before native registration and termination")
	}
	spawned, err := restarted.Host.Spawn(actionID, "protocol-restarted-agent", "spawned")
	if err != nil {
		t.Fatalf("Spawn receipt after restart: %v", err)
	}
	if spawned.Acceptance.Status != "ACCEPTED" {
		t.Fatalf("Spawn receipt acceptance = %+v", spawned.Acceptance)
	}
	if _, err := restarted.Host.Finish("completed-after-restart", actionID, workflow.ExecutionCompleted); err != nil {
		t.Fatal(err)
	}
	settled, err := restarted.Engine.Load()
	if err != nil {
		t.Fatalf("Load settled state: %v", err)
	}
	if _, waiting := settled.State.StagedResults[fixtureExecutionReference(t, settled.State, actionID).ExecutionID]; waiting {
		t.Fatal("registered and completed execution did not clear its staged result")
	}
	result, completed := settled.State.Results[actionID]
	if !completed || result.PayloadDigest != "sha256:protocol-restart-result" {
		t.Fatalf("settled result = %+v completed=%v", result, completed)
	}
	if _, pending := settled.State.PendingActions()[actionID]; pending {
		t.Fatal("settled action remained pending")
	}

	operation := reserveFixtureExecution(t, restarted, actionID)
	duplicate := nativeFixtureEvent(t, operation, "protocol-restarted-spawn-duplicate", workflow.ExecutionStarted, "protocol-restarted-agent", "")
	observedInput, err := restarted.VCS.Observe()
	if err != nil {
		t.Fatalf("Fingerprint duplicate: %v", err)
	}
	beforeDuplicate := settled.Revision
	acceptance, err := restarted.Engine.Submit(duplicate, observedInput)
	if err != nil {
		t.Fatalf("submit repeated native registration: %v", err)
	}
	if acceptance.Status != "HISTORICAL_EXECUTION" || acceptance.Revision != beforeDuplicate+1 {
		t.Fatalf("repeated native registration acceptance = %+v", acceptance)
	}
}

// A true native interruption replaces only the physical execution. Late
// evidence remains attached to the original execution after Store recovery.
func TestEngineReplacementExecutionArchivesLateResult(t *testing.T) {
	fixture, err := testkit.NewProtocolFixture(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	issued, err := fixture.PrepareReady()
	if err != nil || len(issued) != 1 {
		t.Fatal(issued, err)
	}
	action := issued[0].ActionID
	if _, err := fixture.Host.Spawn(action, "original-session", "spawned"); err != nil {
		t.Fatal(err)
	}
	original := reserveFixtureExecution(t, fixture, action)
	before, err := fixture.Engine.Load()
	if err != nil {
		t.Fatal(err)
	}
	if err := fixture.VCS.Write("bindings/snapshot.txt", []byte("changed")); err != nil {
		t.Fatal(err)
	}
	if _, err := fixture.Host.Finish("external-stop", action, workflow.ExecutionInterrupted); err != nil {
		t.Fatal(err)
	}
	restarted, _, err := fixture.Restart()
	if err != nil {
		t.Fatal(err)
	}
	replacement := reserveFixtureExecution(t, restarted, action)
	if replacement.Ref.AttemptID != original.Ref.AttemptID || replacement.Ref.Task != original.Ref.Task || replacement.Ref.Generation != original.Ref.Generation || replacement.Ref.ExecutionID == original.Ref.ExecutionID || replacement.Material != original.Material {
		t.Fatal("physical interruption replaced the business obligation or material")
	}
	if _, err := restarted.Host.SpawnEvent("replacement-started", action, "replacement-session", "spawned"); err != nil {
		t.Fatal(err)
	}
	for _, id := range []workflow.EventID{"late-original", "late-original-repeated"} {
		late, err := workflow.NewWorkerResultEvent(id, action, "fake-host", workflow.OutcomePass, "sha256:late-result", "")
		if err != nil {
			t.Fatal(err)
		}
		late.Result.Execution = original.Ref
		input, err := restarted.VCS.Observe()
		if err != nil {
			t.Fatal(err)
		}
		accepted := protocolSubmit(t, restarted.Engine, input, late)
		if accepted.Status != "OBSOLETE_EXECUTION" {
			t.Fatal("late result received current authority", accepted)
		}
	}
	after, err := restarted.Engine.Load()
	if err != nil {
		t.Fatal(err)
	}
	attempt, current, err := after.State.Execution(replacement.Ref)
	previous := before.State.Attempts[original.Ref.AttemptID]
	if err != nil || len(attempt.Executions) != 2 || attempt.BusinessFailures != previous.BusinessFailures || !attempt.Bindings.Equal(previous.Bindings) || attempt.Plan != previous.Plan || current.Termination() != nil || after.State.Results[action].ActionID != "" {
		t.Fatal("late result changed the original attempt or completed its replacement", err)
	}
	if records := after.State.ObsoleteResults[action]; len(records) != 1 || records[0].Execution != original.Ref || records[0].PayloadDigest != "sha256:late-result" {
		t.Fatal("obsolete evidence was lost or duplicated", records)
	}
}

func protocolObservation(read func() (string, error)) runstate.Observation {
	facts := func(value string) workflow.Facts {
		return workflow.Facts{Facts: []workflow.Fact{{Source: workflow.SourceFile, Key: "protocol-fixture", Value: value}}}
	}
	return runstate.Observation{Facts: facts(protocolFingerprint), Read: func() (workflow.Facts, error) { value, err := read(); return facts(value), err },
		// 本夹具代表直接作出决定的用户；受保护控制必须携带这一确认。
		UserConfirmed: true}
}
