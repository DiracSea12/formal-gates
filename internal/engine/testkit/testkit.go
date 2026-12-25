// Package testkit contains test-only adapters for the engine protocol.
// It deliberately has no public workflow or CLI write entry: callers must
// construct an Engine and point it at an explicitly isolated state directory.
package testkit

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"sync/atomic"

	"formal-gates/internal/app/runstate"
	"formal-gates/internal/engine/definition"
	"formal-gates/internal/engine/persistence"
	"formal-gates/internal/engine/review"
	testWorkflow "formal-gates/internal/engine/testkit/workflow"
	"formal-gates/internal/engine/workflow"
	"formal-gates/internal/requirement"
)

var ErrInjected = errors.New("testkit: injected fault")

// FaultPlan is a deterministic, named, single-trigger fault controller. A
// point is armed once and consumes itself on the first matching call. The
// call log is useful in tests because it proves which boundary was exercised.
type FaultPlan struct {
	mu        sync.Mutex
	armed     map[persistence.FaultPoint]error
	calls     []persistence.FaultPoint
	triggered []persistence.FaultPoint
	consumed  map[persistence.FaultPoint]int
}

func NewFaultPlan() *FaultPlan {
	return &FaultPlan{
		armed:    map[persistence.FaultPoint]error{},
		consumed: map[persistence.FaultPoint]int{},
	}
}

func (p *FaultPlan) Arm(point persistence.FaultPoint) { p.ArmError(point, ErrInjected) }

// ArmCrash leaves persistence protocol artifacts for a subsequent Recover,
// matching a process loss at the named boundary.
func (p *FaultPlan) ArmCrash(point persistence.FaultPoint) {
	p.ArmError(point, &persistence.InjectedCrashError{Point: point})
}

func (p *FaultPlan) ArmError(point persistence.FaultPoint, err error) {
	if err == nil {
		err = ErrInjected
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	p.armed[point] = err
}

func (p *FaultPlan) Inject(point persistence.FaultPoint) error {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.calls = append(p.calls, point)
	err, ok := p.armed[point]
	if !ok {
		return nil
	}
	delete(p.armed, point)
	p.consumed[point]++
	p.triggered = append(p.triggered, point)
	return err
}

func (p *FaultPlan) Calls() []persistence.FaultPoint {
	p.mu.Lock()
	defer p.mu.Unlock()
	return append([]persistence.FaultPoint(nil), p.calls...)
}

func (p *FaultPlan) Count(point persistence.FaultPoint) int {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.consumed[point]
}

// TriggeredCalls reports only armed fault points that actually interrupted a
// boundary. Calls() intentionally remains the raw injection census for unit
// tests; harness reports use this admission-facing view.
func (p *FaultPlan) TriggeredCalls() []persistence.FaultPoint {
	p.mu.Lock()
	defer p.mu.Unlock()
	return append([]persistence.FaultPoint(nil), p.triggered...)
}

func (p *FaultPlan) PersistenceInjector() func(persistence.FaultPoint) error {
	return p.Inject
}

// FakeHost models the host side of the spawn protocol. It counts
// side effects before returning receipts, so a lost response can be retried
// and checked for duplicate execution.
type FakeHost struct {
	Engine   *runstate.Control
	Provider string
	Faults   *FaultPlan
	VCS      *FakeVCS

	collectObservation func() (runstate.Observation, error)
	seq                atomic.Uint64
	mu                 sync.Mutex
	spawnCalls         map[string]int
	spawned            map[string]string
}

func NewFakeHost(engine *runstate.Control, provider string, faults *FaultPlan, collectObservation func() (runstate.Observation, error)) *FakeHost {
	if faults == nil {
		faults = NewFaultPlan()
	}
	return &FakeHost{
		Engine: engine, Provider: provider, Faults: faults, collectObservation: collectObservation,
		spawnCalls: map[string]int{}, spawned: map[string]string{},
	}
}

type SpawnResult struct {
	Acceptance workflow.Acceptance
	ActionID   string
	Identity   string
	Calls      int
}

func (h *FakeHost) Spawn(actionID, identity string, status string) (SpawnResult, error) {
	eventID := fmt.Sprintf("fake-host-spawn-%d", h.seq.Add(1))
	return h.SpawnEvent(workflow.EventID(eventID), actionID, identity, status)
}

// SpawnEvent is Spawn with a caller-owned event ID. It lets the installed
// harness replay the exact same receipt across process boundaries.
func (h *FakeHost) SpawnEvent(eventID workflow.EventID, actionID, identity, status string) (SpawnResult, error) {
	return h.spawnEvent(eventID, actionID, identity, status, false)
}

// SpawnEventWithoutSubmitResponseFault is used by the response-loss harness
// scenario to reserve the shared response-loss point for the worker result
// that follows this already committed spawn receipt.
func (h *FakeHost) SpawnEventWithoutSubmitResponseFault(eventID workflow.EventID, actionID, identity, status string) (SpawnResult, error) {
	return h.spawnEvent(eventID, actionID, identity, status, true)
}

func (h *FakeHost) spawnEvent(eventID workflow.EventID, actionID, identity, status string, skipSubmitResponseFault bool) (SpawnResult, error) {
	if h.Engine == nil {
		return SpawnResult{}, fmt.Errorf("testkit: fake host engine is required")
	}
	observedInput, err := h.collectObservation()
	if err != nil {
		return SpawnResult{}, err
	}
	operation, err := ReserveExecution(h.Engine, actionID, observedInput)
	if err != nil {
		return SpawnResult{}, err
	}
	if status == "" {
		status = "spawned"
	}
	if h.VCS != nil {
		name := sha256.Sum256([]byte(operation.Ref.ExecutionID))
		_, err := h.VCS.ApplyOnce("fake-host.spawn:"+operation.Ref.ExecutionID, filepath.Join("fake-host", "spawn", hex.EncodeToString(name[:])+".txt"), []byte(identity+"\n"))
		if err != nil {
			return SpawnResult{}, err
		}
	}
	h.mu.Lock()
	identityAlreadySpawned := h.spawned[operation.Ref.ExecutionID]
	calls := h.spawnCalls[actionID]
	if identityAlreadySpawned == "" {
		h.spawned[operation.Ref.ExecutionID] = identity
		if h.VCS == nil {
			h.spawnCalls[actionID]++
		}
		calls = h.spawnCalls[actionID]
	}
	h.mu.Unlock()
	if h.VCS != nil {
		calls = h.SpawnCalls(actionID)
	}
	if identityAlreadySpawned != "" && identityAlreadySpawned != identity {
		return SpawnResult{ActionID: actionID, Identity: identity, Calls: calls}, fmt.Errorf("testkit: action %q already spawned as %q", actionID, identityAlreadySpawned)
	}
	if fault := h.Faults.Inject(FaultSpawnAfterAttach); fault != nil {
		return SpawnResult{ActionID: actionID, Identity: identity, Calls: calls}, fault
	}
	ev, err := executionEvent(h.Engine, eventID, actionID, identity, status, observedInput)
	if err != nil {
		return SpawnResult{}, err
	}
	observedInput, err = h.collectObservation()
	if err != nil {
		return SpawnResult{}, err
	}
	acceptance, err := h.Engine.Submit(ev, observedInput)
	if err != nil {
		return SpawnResult{Acceptance: acceptance, ActionID: actionID, Identity: identity, Calls: calls}, err
	}
	if !skipSubmitResponseFault {
		if fault := h.Faults.Inject(FaultSubmitResponseLost); fault != nil {
			return SpawnResult{Acceptance: acceptance, ActionID: actionID, Identity: identity, Calls: calls}, fault
		}
	}
	return SpawnResult{Acceptance: acceptance, ActionID: actionID, Identity: identity, Calls: calls}, nil
}

func (h *FakeHost) SpawnCalls(actionID string) int {
	if h.VCS != nil {
		snapshot, err := h.Engine.Load()
		if err == nil {
			count := 0
			for _, attempt := range snapshot.State.Attempts {
				if attempt.ActionID != actionID {
					continue
				}
				for _, execution := range attempt.Executions {
					calls, err := h.VCS.OperationCount("fake-host.spawn:" + execution.ID)
					if err == nil {
						count += calls
					}
				}
			}
			return count
		}
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.spawnCalls[actionID]
}

// FakeWorker submits typed results and deliberately supports result-before-
// receipt. The response-loss point fires after Engine.Submit has committed.
type FakeWorker struct {
	Engine             *runstate.Control
	Provider           string
	Faults             *FaultPlan
	collectObservation func() (runstate.Observation, error)
	seq                atomic.Uint64
}

func NewFakeWorker(engine *runstate.Control, provider string, faults *FaultPlan, collectObservation func() (runstate.Observation, error)) *FakeWorker {
	if faults == nil {
		faults = NewFaultPlan()
	}
	return &FakeWorker{Engine: engine, Provider: provider, Faults: faults, collectObservation: collectObservation}
}

func (w *FakeWorker) Result(actionID, outcome, payloadDigest string, class definition.FailureClass) (workflow.Acceptance, error) {
	wireID := workflow.EventID(fmt.Sprintf("fake-worker-result-%d", w.seq.Add(1)))
	return w.ResultEvent(wireID, actionID, outcome, payloadDigest, class)
}

// ResultEvent submits a typed worker result with a caller-owned event ID.
func (w *FakeWorker) ResultEvent(eventID workflow.EventID, actionID, outcome, payloadDigest string, class definition.FailureClass) (workflow.Acceptance, error) {
	ev, err := workflow.NewWorkerResultEvent(eventID, actionID, w.Provider, outcome, payloadDigest, class)
	if err != nil {
		return workflow.Acceptance{}, err
	}
	observedInput, err := w.collectObservation()
	if err != nil {
		return workflow.Acceptance{}, err
	}
	if err := bindWorkerResult(w.Engine, &ev, &observedInput, true); err != nil {
		return workflow.Acceptance{}, err
	}
	acceptance, err := w.Engine.Submit(ev, observedInput)
	if err != nil {
		return acceptance, err
	}
	if fault := w.Faults.Inject(FaultSubmitResponseLost); fault != nil {
		return acceptance, fault
	}
	return acceptance, nil
}

// ResultBeforeReceipt is named for the protocol boundary it exercises: the
// worker result is submitted before the host sends the SpawnReceipt.
func (w *FakeWorker) ResultBeforeReceipt(actionID, outcome, payloadDigest string, class definition.FailureClass) (workflow.Acceptance, error) {
	if fault := w.Faults.Inject(FaultResultBeforeReceipt); fault != nil {
		return workflow.Acceptance{}, fault
	}
	return w.Result(actionID, outcome, payloadDigest, class)
}

// ReviewResult submits a typed worker result carrying review evidence: a
// complete review awaits independent Operator admission before it counts.
func (w *FakeWorker) ReviewResult(actionID string, action review.Action, payloadDigest string) (workflow.Acceptance, error) {
	wireID := workflow.EventID(fmt.Sprintf("fake-worker-review-%d", w.seq.Add(1)))
	return w.ReviewResultEvent(wireID, actionID, action, payloadDigest)
}

// ReviewResultEvent submits a review-evidence result with a caller-owned
// event ID.
func (w *FakeWorker) ReviewResultEvent(eventID workflow.EventID, actionID string, action review.Action, payloadDigest string) (workflow.Acceptance, error) {
	snapshot, err := w.Engine.Load()
	if err != nil {
		return workflow.Acceptance{}, err
	}
	ev, err := workflow.NewReviewWorkerResultEvent(eventID, actionID, w.Provider, payloadDigest, workflow.ReviewResultEvidence{
		Action: action, DispatchID: actionID, RequirementRevision: snapshot.State.RequirementRevision(),
		Status: workflow.OutcomePass, Message: "fake review round",
	})
	if err != nil {
		return workflow.Acceptance{}, err
	}
	observedInput, err := w.collectObservation()
	if err != nil {
		return workflow.Acceptance{}, err
	}
	if err := bindWorkerResult(w.Engine, &ev, &observedInput, true); err != nil {
		return workflow.Acceptance{}, err
	}
	acceptance, err := w.Engine.Submit(ev, observedInput)
	if err != nil {
		return acceptance, err
	}
	if fault := w.Faults.Inject(FaultSubmitResponseLost); fault != nil {
		return acceptance, fault
	}
	return acceptance, nil
}

// ReviewResultBeforeReceipt stages the review-evidence variant of the
// result-before-receipt boundary.
func (w *FakeWorker) ReviewResultBeforeReceipt(actionID string, action review.Action, payloadDigest string) (workflow.Acceptance, error) {
	if fault := w.Faults.Inject(FaultResultBeforeReceipt); fault != nil {
		return workflow.Acceptance{}, fault
	}
	return w.ReviewResult(actionID, action, payloadDigest)
}

// ResultEventFor submits the typed result a dispatch's review-series mark
// calls for: ledger-marked dispatches need review evidence, everything else
// settles with a plain PASS.
func (w *FakeWorker) ResultEventFor(eventID workflow.EventID, actionID string, mark review.Action, payloadDigest string) (workflow.Acceptance, error) {
	if mark == review.ProductReview || mark == review.StartReadiness {
		return w.ReviewResultEvent(eventID, actionID, mark, payloadDigest)
	}
	return w.ResultEvent(eventID, actionID, workflow.OutcomePass, payloadDigest, "")
}

// SubmitConcurrently runs two deterministic callers against one state
// directory. The persistence lock/CAS protocol decides the winner; callers
// receive both results without test timing or sleep-based races.
func SubmitConcurrently(first, second func() (workflow.Acceptance, error)) [2]error {
	var start sync.WaitGroup
	var done sync.WaitGroup
	start.Add(1)
	done.Add(2)
	var results [2]error
	go func() { defer done.Done(); start.Wait(); _, results[0] = first() }()
	go func() { defer done.Done(); start.Wait(); _, results[1] = second() }()
	start.Done()
	done.Wait()
	return results
}

// StateSummary is the stable, human-readable projection used by harness
// reports. It intentionally reports ledger counts instead of private state
// representation details.
type StateSummary struct {
	Revision             uint64 `json:"revision"`
	Expected             int    `json:"expected"`
	Attempts             int    `json:"attempts"`
	PendingActions       int    `json:"pendingActions"`
	PendingResults       int    `json:"pendingResults"`
	Results              int    `json:"results"`
	RegisteredExecutions int    `json:"registeredExecutions"`
	PendingHostAction    int    `json:"pendingHostActions"`
	HostReceipts         int    `json:"hostActionReceipts"`
	RecoveryRecords      int    `json:"recoveryRecords"`
}

func Summarize(engine *runstate.Control) (StateSummary, error) {
	snapshot, err := engine.Load()
	if err != nil {
		return StateSummary{}, err
	}
	state := snapshot.State
	registered := 0
	for _, attempt := range state.Attempts {
		for _, execution := range attempt.Executions {
			if execution.Reference.Provider != "" {
				registered++
			}
		}
	}
	return StateSummary{
		Revision: snapshot.Revision, Expected: len(state.Expected), Attempts: len(state.Attempts),
		PendingActions: len(state.PendingActions()), PendingResults: len(state.StagedResults),
		Results: len(state.Results), RegisteredExecutions: registered,
		PendingHostAction: len(state.PendingHostActions), HostReceipts: len(state.HostActionReceipts),
		RecoveryRecords: len(state.RecoveryRecords),
	}, nil
}

// FakeVCS provides the small VCS surface needed by isolated harnesses: track
// explicit delivery paths, take content snapshots, compute ownership-aware
// diffs, and create deterministic commit IDs. It never touches a real VCS.
type FakeVCS struct {
	Root    string
	mu      sync.Mutex
	tracked map[string]struct{}
	commits []FakeCommit
}

type fakeVCSOperation struct {
	Name  string `json:"name"`
	Path  string `json:"path"`
	Calls int    `json:"calls"`
}

type FakeCommit struct {
	ID      string
	Message string
	Digest  string
}

type FileSnapshot map[string]string

type FileChange struct {
	Path   string
	Before string
	After  string
}

func NewFakeVCS(root string) (*FakeVCS, error) {
	abs, err := filepath.Abs(root)
	if err != nil {
		return nil, err
	}
	if _, err := os.Stat(abs); err != nil {
		return nil, err
	}
	return &FakeVCS{Root: abs, tracked: map[string]struct{}{}}, nil
}

func (v *FakeVCS) Track(paths ...string) error {
	v.mu.Lock()
	defer v.mu.Unlock()
	for _, path := range paths {
		rel, err := v.relative(path)
		if err != nil {
			return err
		}
		if _, err := os.Stat(filepath.Join(v.Root, rel)); err != nil {
			return err
		}
		v.tracked[rel] = struct{}{}
	}
	return nil
}

func (v *FakeVCS) Tracked() []string {
	v.mu.Lock()
	defer v.mu.Unlock()
	paths := make([]string, 0, len(v.tracked))
	for path := range v.tracked {
		paths = append(paths, path)
	}
	sort.Strings(paths)
	return paths
}

func (v *FakeVCS) Snapshot() (FileSnapshot, error) {
	files := FileSnapshot{}
	err := filepath.WalkDir(v.Root, func(path string, entry fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if entry.IsDir() {
			if path != v.Root && (entry.Name() == ".git" || entry.Name() == ".gates") {
				return filepath.SkipDir
			}
			return nil
		}
		rel, err := filepath.Rel(v.Root, path)
		if err != nil {
			return err
		}
		data, err := os.ReadFile(path)
		if err != nil {
			return err
		}
		sum := sha256.Sum256(data)
		files[filepath.ToSlash(rel)] = hex.EncodeToString(sum[:])
		return nil
	})
	return files, err
}

func (v *FakeVCS) Diff(before, after FileSnapshot) []FileChange {
	paths := map[string]struct{}{}
	for path := range before {
		paths[path] = struct{}{}
	}
	for path := range after {
		paths[path] = struct{}{}
	}
	ordered := make([]string, 0, len(paths))
	for path := range paths {
		ordered = append(ordered, path)
	}
	sort.Strings(ordered)
	changes := make([]FileChange, 0, len(ordered))
	for _, path := range ordered {
		if before[path] != after[path] {
			changes = append(changes, FileChange{Path: path, Before: before[path], After: after[path]})
		}
	}
	return changes
}

func (v *FakeVCS) Commit(message string) (FakeCommit, error) {
	snapshot, err := v.Snapshot()
	if err != nil {
		return FakeCommit{}, err
	}
	data, err := json.Marshal(snapshot)
	if err != nil {
		return FakeCommit{}, err
	}
	sum := sha256.Sum256(append(data, []byte("\n"+message)...))
	digest := sha256.Sum256(data)
	commit := FakeCommit{ID: hex.EncodeToString(sum[:]), Message: message, Digest: hex.EncodeToString(digest[:])}
	v.mu.Lock()
	v.commits = append(v.commits, commit)
	v.mu.Unlock()
	return commit, nil
}

func (v *FakeVCS) Observe() (runstate.Observation, error) {
	read := func() (workflow.Facts, error) {
		snapshot, err := v.Snapshot()
		if err != nil {
			return workflow.Facts{}, err
		}
		data, err := json.Marshal(snapshot)
		if err != nil {
			return workflow.Facts{}, err
		}
		sum := sha256.Sum256(data)
		return workflow.Facts{Facts: []workflow.Fact{{Source: workflow.SourceVCS, Key: v.Root, Value: "sha256:" + hex.EncodeToString(sum[:])}}}, nil
	}
	facts, err := read()
	// 引擎层夹具本身就是脚本化的用户：受保护控制由它显式代替真实用户
	// 决定。没有这项确认，协议引擎按需求拒绝一切用户专属操作。
	return runstate.Observation{Facts: facts, Read: read, UserConfirmed: true}, err
}

func (v *FakeVCS) Write(path string, data []byte) error {
	rel, err := v.relative(path)
	if err != nil {
		return err
	}
	full := filepath.Join(v.Root, filepath.FromSlash(rel))
	if err := os.MkdirAll(filepath.Dir(full), 0o700); err != nil {
		return err
	}
	return os.WriteFile(full, data, 0o600)
}

// ApplyOnce performs one project-local fake VCS side effect and records a
// durable call count. Replaying the same operation after a harness restart is
// a no-op, which makes at-most-once recovery externally observable.
func (v *FakeVCS) ApplyOnce(name, path string, data []byte) (int, error) {
	if strings.TrimSpace(name) == "" {
		return 0, fmt.Errorf("testkit: fake VCS operation name is required")
	}
	v.mu.Lock()
	defer v.mu.Unlock()
	ledgerPath := filepath.Join(v.Root, ".fake-vcs-operations.json")
	operations := map[string]fakeVCSOperation{}
	if encoded, err := os.ReadFile(ledgerPath); err == nil {
		if err := json.Unmarshal(encoded, &operations); err != nil {
			return 0, err
		}
	} else if !os.IsNotExist(err) {
		return 0, err
	}
	if operation, ok := operations[name]; ok {
		return operation.Calls, nil
	}
	rel, err := v.relative(path)
	if err != nil {
		return 0, err
	}
	full := filepath.Join(v.Root, filepath.FromSlash(rel))
	if err := os.MkdirAll(filepath.Dir(full), 0o700); err != nil {
		return 0, err
	}
	if err := os.WriteFile(full, data, 0o600); err != nil {
		return 0, err
	}
	operations[name] = fakeVCSOperation{Name: name, Path: rel, Calls: 1}
	encoded, err := json.MarshalIndent(operations, "", "  ")
	if err != nil {
		return 0, err
	}
	encoded = append(encoded, '\n')
	if err := os.WriteFile(ledgerPath, encoded, 0o600); err != nil {
		return 0, err
	}
	return 1, nil
}

func (v *FakeVCS) OperationCount(name string) (int, error) {
	v.mu.Lock()
	defer v.mu.Unlock()
	data, err := os.ReadFile(filepath.Join(v.Root, ".fake-vcs-operations.json"))
	if os.IsNotExist(err) {
		return 0, nil
	}
	if err != nil {
		return 0, err
	}
	operations := map[string]fakeVCSOperation{}
	if err := json.Unmarshal(data, &operations); err != nil {
		return 0, err
	}
	return operations[name].Calls, nil
}

func (v *FakeVCS) relative(path string) (string, error) {
	abs := path
	if !filepath.IsAbs(abs) {
		abs = filepath.Join(v.Root, abs)
	}
	abs, err := filepath.Abs(abs)
	if err != nil {
		return "", err
	}
	rel, err := filepath.Rel(v.Root, abs)
	if err != nil || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
		return "", fmt.Errorf("testkit: path %q is outside fake VCS root", path)
	}
	return filepath.ToSlash(rel), nil
}

// IsolatedProject owns all writable namespaces used by an installed harness.
// Stable paths are intentionally siblings, making accidental writes visible
// in a before/after snapshot without requiring a real registry.
type IsolatedProject struct {
	Root        string
	HostConfig  string
	State       string
	Resources   string
	Stable      string
	StableState string
	StableRun   string
}

func NewIsolatedProject(parent string) (*IsolatedProject, error) {
	root, err := os.MkdirTemp(parent, "engine-test-project-")
	if err != nil {
		return nil, err
	}
	p := &IsolatedProject{
		Root:        root,
		HostConfig:  filepath.Join(root, "host-config"),
		State:       filepath.Join(root, "state"),
		Resources:   filepath.Join(root, "resources"),
		Stable:      filepath.Join(root, "stable"),
		StableState: filepath.Join(root, "stable", "state"),
		StableRun:   filepath.Join(root, "stable", "run"),
	}
	for _, dir := range []string{p.HostConfig, p.State, p.Resources, p.StableState, p.StableRun} {
		if err := os.MkdirAll(dir, 0o700); err != nil {
			return nil, err
		}
	}
	return p, nil
}

func (p *IsolatedProject) Snapshot() (FileSnapshot, error) {
	vcs, err := NewFakeVCS(p.Root)
	if err != nil {
		return nil, err
	}
	return vcs.Snapshot()
}

func (p *IsolatedProject) RunInstalled(binary string, args ...string) ([]byte, error) {
	cmd := exec.Command(binary, args...)
	cmd.Dir = p.Root
	cmd.Env = append(os.Environ(),
		"FORMAL_GATES_TEST_PROJECT="+p.Root,
		"FORMAL_GATES_HOST_CONFIG="+p.HostConfig,
		"FORMAL_GATES_ENGINE_STATE="+p.State,
		"FORMAL_GATES_ENGINE_RESOURCES="+p.Resources,
	)
	return cmd.CombinedOutput()
}

// ProtocolFixture holds a fully isolated engine fixture without using a stable registry.
type ProtocolFixture struct {
	Root       string
	Store      *persistence.Store
	Engine     *runstate.Control
	Faults     *FaultPlan
	Host       *FakeHost
	Worker     *FakeWorker
	VCS        *FakeVCS
	Definition *definition.CompiledDefinition
	Registry   *definition.Registry
	Capacity   int
}

func NewProtocolFixture(root string) (*ProtocolFixture, error) {
	compiled, err := definition.Compile(testWorkflow.Workflow(), testWorkflow.Registry())
	if err != nil {
		return nil, err
	}
	return NewProtocolFixtureWithDefinition(root, compiled, testWorkflow.Registry(), 4)
}

// NewProtocolFixtureWithDefinition is the test-only constructor for scenarios
// that need a small, explicit definition fixture (for example a bounded retry
// policy). The normal harness uses the shared test workflow.
func NewProtocolFixtureWithDefinition(root string, compiled *definition.CompiledDefinition, registry *definition.Registry, capacity int) (*ProtocolFixture, error) {
	if compiled == nil || registry == nil {
		return nil, fmt.Errorf("testkit: compiled definition and registry are required")
	}
	if capacity < 0 {
		return nil, fmt.Errorf("testkit: fixture capacity %d invalid", capacity)
	}
	faults := NewFaultPlan()
	workspace := filepath.Join(root, "workspace")
	if err := os.MkdirAll(workspace, 0o700); err != nil {
		return nil, err
	}
	vcs, err := NewFakeVCS(workspace)
	if err != nil {
		return nil, err
	}
	stateDir := filepath.Join(root, "engine-state")
	if err := os.MkdirAll(stateDir, 0o700); err != nil {
		return nil, err
	}
	store, err := persistence.NewStore(stateDir, persistence.Config{PackageDigest: HarnessPackageDigest, FaultInjector: faults.PersistenceInjector()})
	if err != nil {
		return nil, err
	}
	engine, err := runstate.New(store, workflow.Config{
		Definition: compiled, Registry: registry, Capacity: capacity, InternalSteps: InternalSteps(),
	}, runstate.Sources{})
	if err != nil {
		return nil, err
	}
	fixture := &ProtocolFixture{Root: root, Store: store, Engine: engine, Faults: faults, VCS: vcs, Definition: compiled, Registry: registry, Capacity: capacity}
	fixture.Host = NewFakeHost(engine, "fake-host", faults, vcs.Observe)
	fixture.Worker = NewFakeWorker(engine, "fake-host", faults, vcs.Observe)
	return fixture, nil
}

func (f *ProtocolFixture) Restart() (*ProtocolFixture, persistence.RecoveryReport, error) {
	report, err := f.Store.Recover()
	if err != nil {
		return nil, report, err
	}
	restarted, err := NewProtocolFixtureWithDefinition(f.Root, f.Definition, f.Registry, f.Capacity)
	return restarted, report, err
}

// fakeIntakeConfirmation 是测试适配器为 run 预置的受理确认：审查证据必
// 须绑已确认的需求 revision，测试 run 因此从受理回执起步（与真实首驱
// 一致）。
func fakeIntakeConfirmation() *workflow.IntakeConfirmationReceipt {
	return &workflow.IntakeConfirmationReceipt{
		Source: "fake-adapter", Authority: workflow.IntakeAuthorityStableDriver, Transport: workflow.IntakeTransportStableLauncher,
		RequirementSource: "requirement.md", RequirementRevision: "rev-1",
		Artifacts:        []workflow.IntakeArtifact{{Path: "requirement.md", Revision: "r1"}},
		SolutionRevision: "s1", SolutionDigest: "sha256:solution",
	}
}

func (f *ProtocolFixture) Initialize(view *workflow.PlanningState, provider string) error {
	observedInput, err := f.VCS.Observe()
	if err != nil {
		return err
	}
	confirmation := fakeIntakeConfirmation()
	if err := f.Engine.InitWithMetadata(view, provider, observedInput, "testkit", confirmation, "", "", nil); err != nil {
		return err
	}
	observedInput, err = f.VCS.Observe()
	if err != nil {
		return err
	}
	_, err = f.Engine.RecordIntakeReceipt(workflow.IntakeReceipt{Confirmation: *confirmation, IntakeDigest: "sha256:testkit-intake"}, observedInput)
	if err != nil {
		return err
	}
	snapshot, err := f.Engine.Load()
	if err != nil {
		return err
	}
	snapshot.State.Validation = &workflow.Validation{RequirementRevision: confirmation.RequirementRevision, Document: requirement.FrozenRequirementProjection{Path: confirmation.RequirementSource, Content: "Perform the confirmed synthetic fixture obligation"}}
	digest, err := observedInput.Fingerprint()
	if err != nil {
		return err
	}
	_, err = f.Store.Save(persistence.Transaction{ExpectedRevision: snapshot.Revision, ExpectedFingerprint: digest, CollectFingerprint: observedInput.Fingerprint, Content: snapshot.State})
	return err
}

func (f *ProtocolFixture) PrepareReady() (workflow.IssuedSet, error) {
	if f.Definition == nil {
		return nil, fmt.Errorf("testkit: fixture definition is required")
	}
	view, err := workflow.NewPlanningState(f.Definition.Version, workflow.PhaseIntakeRegistered)
	if err != nil {
		return nil, err
	}
	compiled := f.Definition
	for _, step := range []definition.StepID{"entry.parse"} {
		found := false
		for _, candidate := range compiled.Steps {
			if candidate.Header.ID == step {
				found = true
				break
			}
		}
		if found {
			if err := view.CompleteStep(step, compiled); err != nil {
				return nil, err
			}
		}
	}
	if err := f.Initialize(view, "fake-host"); err != nil {
		return nil, err
	}
	observedInput, err := f.VCS.Observe()
	if err != nil {
		return nil, err
	}
	plan, _, err := f.Engine.Plan(observedInput)
	if err != nil {
		return nil, err
	}
	issued, _, err := f.Engine.IssueFromPlan(plan, workflow.Admission{Capacity: 4}, observedInput)
	return issued, err
}

// Keep the imported runtime visible to package consumers that build fixtures
// around the checked-in task key without duplicating its import path.
func TaskKey(node, step string) workflow.TaskKey {
	return workflow.TaskKey{Node: definition.NodeID(node), Step: definition.StepID(step)}
}

// InternalSteps binds the fixture's registered entry and transaction-local scheduling nodes.
func InternalSteps() map[definition.HandlerID]workflow.InternalStep {
	registered := func(s *workflow.State, _ definition.CompiledStep) (bool, error) { return s.RunProvider != "", nil }
	bindings := map[definition.HandlerID]workflow.InternalStep{
		"engine.entry.parse": {Runner: definition.RunnerEngineLocal, Run: registered},
	}
	for _, id := range []definition.HandlerID{"engine.fan.slice", "engine.fan.join", "engine.report.cost"} {
		bindings[id] = workflow.InternalStep{Runner: definition.RunnerEngineLocal, Run: func(*workflow.State, definition.CompiledStep) (bool, error) { return true, nil }}
	}
	return bindings
}

const (
	FaultSpawnAfterAttach    persistence.FaultPoint = "spawn_after_attach"
	FaultResultBeforeReceipt persistence.FaultPoint = "result_before_receipt"
	FaultSubmitResponseLost  persistence.FaultPoint = "submit_response_lost"
)
