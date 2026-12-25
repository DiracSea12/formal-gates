package testkit

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"sort"
	"strings"
	"time"

	"formal-gates/internal/app/runstate"
	"formal-gates/internal/atomicfile"
	engineDefinition "formal-gates/internal/engine/definition"
	"formal-gates/internal/engine/persistence"
	testWorkflow "formal-gates/internal/engine/testkit/workflow"
	"formal-gates/internal/engine/workflow"
)

const (
	HarnessPackageDigest = "sha256:testkit"
	terminalSummaryName  = "terminal-summary.json"
)

// HarnessOptions supplies the isolated project and inputs for test-only scenarios.
type HarnessOptions struct {
	ProjectRoot       string
	Scenario          string
	EventID           string
	ActionID          string
	RequestID         string
	Control           string
	Choice            string
	Provider          string
	Correlation       string
	Identity          string
	Status            string
	Outcome           string
	PayloadDigest     string
	FailureClass      string
	Fault             string
	MissingField      string
	Interruption      string
	Fixture           string
	DefinitionFixture string
	Declared          string
	Declaredness      string
	ExpectedRevision  uint64
	Capacity          int
	Target            string
}

type HarnessError struct {
	Code    string `json:"code"`
	Message string `json:"message"`
}

type NextRecord struct {
	Kind    workflow.Kind `json:"kind"`
	Payload any           `json:"payload"`
}

type HarnessAction struct {
	ActionID string `json:"actionID"`
}

type HarnessReport struct {
	Status            string                     `json:"status"`
	Scenario          string                     `json:"scenario"`
	Phase             string                     `json:"phase,omitempty"`
	Recovery          persistence.RecoveryReport `json:"recovery,omitempty"`
	Envelope          *persistence.Envelope      `json:"envelope,omitempty"`
	Summary           StateSummary               `json:"summary,omitempty"`
	Snapshot          *workflow.Snapshot         `json:"snapshot,omitempty"`
	PreResultSnapshot *workflow.Snapshot         `json:"preResultSnapshot,omitempty"`
	Terminal          *TerminalSummary           `json:"terminal,omitempty"`
	Acceptances       []workflow.Acceptance      `json:"acceptances,omitempty"`
	Acceptance        *workflow.Acceptance       `json:"acceptance,omitempty"`
	Errors            []HarnessError             `json:"errors,omitempty"`
	RecoveryPlan      []workflow.RecoveryPlan    `json:"recoveryPlans,omitempty"`
	Next              []NextRecord               `json:"next,omitempty"`
	Freshness         map[string]string          `json:"freshness,omitempty"`
	Revisions         []uint64                   `json:"revisions,omitempty"`
	Actions           []HarnessAction            `json:"actions,omitempty"`
	SideEffects       map[string]int             `json:"sideEffects,omitempty"`
	FaultCalls        []persistence.FaultPoint   `json:"faultCalls,omitempty"`
	Paths             []string                   `json:"paths,omitempty"`
	StatePath         string                     `json:"statePath,omitempty"`
	SummaryPath       string                     `json:"summaryPath,omitempty"`
	Metadata          map[string]any             `json:"metadata,omitempty"`
	Error             string                     `json:"error,omitempty"`
}

type TerminalSummary struct {
	Writer                    string              `json:"writer"`
	StateSchemaVersion        string              `json:"stateSchemaVersion"`
	WorkflowDefinitionVersion string              `json:"workflowDefinitionVersion"`
	DefinitionDigest          string              `json:"definitionDigest"`
	PackageDigest             string              `json:"packageDigest"`
	Status                    string              `json:"status"`
	Revision                  uint64              `json:"revision"`
	Next                      NextRecord          `json:"next"`
	LastRequestReceipt        workflow.Acceptance `json:"lastRequestReceipt"`
	LastRequestDigest         string              `json:"lastRequestDigest"`
	LastEventReceipt          workflow.Acceptance `json:"lastEventReceipt"`
	LastEventDigest           string              `json:"lastEventDigest"`
}

func RunHarness(options HarnessOptions) (HarnessReport, error) {
	root, err := filepath.Abs(strings.TrimSpace(options.ProjectRoot))
	if err != nil {
		return HarnessReport{}, err
	}
	if root == "" {
		return HarnessReport{}, fmt.Errorf("testkit: project root is required")
	}
	if err := os.MkdirAll(root, 0o700); err != nil {
		return HarnessReport{}, err
	}
	scenario := strings.ToLower(strings.TrimSpace(options.Scenario))
	if scenario == "" {
		scenario = "smoke"
	}
	report := HarnessReport{
		Status: "PASS", Scenario: scenario,
		StatePath:   filepath.Join(root, "engine-state", "state.json"),
		SummaryPath: filepath.Join(root, "engine-state", terminalSummaryName),
		Metadata:    map[string]any{"provider": "fake-host", "vcs": "fake-vcs"},
	}
	envelope, envelopeErr := expectedEnvelope(HarnessPackageDigest)
	if envelopeErr != nil {
		return report, envelopeErr
	}
	report.Envelope = &envelope

	if scenario == "envelope" || scenario == "envelope-write" || scenario == "envelope_write" {
		return runEnvelopeScenario(report, options, root, envelope)
	}
	if scenario == "next-sequence" {
		return runNextSequence(report)
	}
	if scenario == "query-terminal" {
		summary, readErr := ReadTerminalSummary(root)
		if readErr != nil {
			report.Status = "ERROR"
			report.addError(readErr)
			return report, readErr
		}
		report.Terminal = &summary
		report.Next = []NextRecord{summary.Next}
		report.Phase = "terminal-query"
		report.Paths, _ = harnessPaths(root)
		return report, nil
	}
	if scenario == "terminal-replay" {
		return runTerminalReplay(report, options, root)
	}
	if scenario == "failure-routing" {
		if engineDefinition.FailureClass(strings.TrimSpace(options.FailureClass)) == engineDefinition.FailureAgentRecoverable {
			semanticReport, semanticErr := runSemanticRecoveryScenario(report, root, options)
			if semanticErr != nil {
				semanticReport.Status = "ERROR"
				semanticReport.addError(semanticErr)
			}
			semanticReport.Paths, _ = harnessPaths(root)
			return semanticReport, semanticErr
		}
		return runFailureRouting(report, options)
	}
	if scenario == "definition-declaredness" || scenario == "definition-declaration" || scenario == "definition-fixture" || scenario == "definition_declaredness" {
		return runDefinitionDeclaredness(report, options, root)
	}
	if scenario == "unknown-receipt" || scenario == "unknown_receipt" {
		options.Interruption = valueOr(options.Interruption, "receipt-none")
		fixture, fixtureErr := NewProtocolFixture(root)
		if fixtureErr != nil {
			return report, fixtureErr
		}
		return runScenarioWithFixture(report, fixture, func(r *HarnessReport) error {
			err := runInterruption(r, fixture, options)
			filtered := r.Next[:0]
			for _, next := range r.Next {
				if next.Kind != workflow.KindReady {
					filtered = append(filtered, next)
				}
			}
			r.Next = filtered
			return err
		})
	}
	if _, statErr := os.Stat(report.SummaryPath); statErr == nil {
		if _, readErr := ReadTerminalSummary(root); readErr != nil {
			report.Status = "ERROR"
			readErr = terminalSummaryError(readErr)
			report.addError(readErr)
			return report, readErr
		}
		err := &workflow.RejectedError{Code: workflow.CodeEventNotCurrent, Detail: "terminal summary exists; active engine state cannot be recreated"}
		report.Status = "ERROR"
		report.addError(err)
		return report, err
	} else if !os.IsNotExist(statErr) {
		return report, statErr
	}
	if scenario == "capacity-refill" {
		return runCapacityRefill(report, options, root)
	}

	fixture, err := newHarnessFixture(root)
	if err != nil {
		return report, err
	}
	fixture.Host.VCS = fixture.VCS

	var runErr error
	switch scenario {
	case "smoke":
		runErr = runSmoke(&report, fixture)
	case "initialize":
		_, runErr = ensureReady(&report, fixture)
		report.Phase = "initialized"
	case "load":
		report.Phase = "load"
	case "revision-sequence":
		runErr = runRevisionSequence(&report, fixture)
	case "submit-request":
		runErr = runSubmitRequest(&report, fixture, options)
	case "submit-decision":
		runErr = runSubmitDecision(&report, fixture, options)
	case "submit-worker":
		runErr = runSubmitWorker(&report, fixture, options)
	case "submit-spawn":
		runErr = runSubmitSpawn(&report, fixture, options)
	case "idempotency":
		runErr = runIdempotency(&report, fixture)
	case "freshness":
		runErr = runFreshness(&report, fixture)
	case "concurrent-submit":
		runErr = runConcurrent(&report, fixture)
	case "cas":
		runErr = runCAS(&report, fixture, options)
	case "fault":
		runErr = runFault(&report, fixture, options)
	case "recover":
		report.Recovery, runErr = fixture.Store.Recover()
		report.Phase = "restart"
		if runErr == nil {
			runErr = recoverSpawnAfterAttach(&report, fixture)
		}
	case "lock-recovery":
		runErr = runLockRecovery(&report, fixture)
	case "lifecycle":
		runErr = runLifecycle(&report, fixture)
	case "interruption":
		runErr = runInterruption(&report, fixture, options)
	case "result-before-receipt":
		runErr = runResultBeforeReceipt(&report, fixture)
	case "invalid-events":
		runErr = runInvalidEvents(&report, fixture)
	case "terminal":
		runErr = runTerminal(&report, fixture)
	default:
		runErr = fmt.Errorf("testkit: unknown harness scenario %q", scenario)
	}

	if runErr != nil {
		report.Status = "ERROR"
		report.addError(runErr)
	}
	if len(report.Acceptances) == 1 {
		acceptance := report.Acceptances[0]
		report.Acceptance = &acceptance
	}
	if count, countErr := fixture.VCS.OperationCount("fault-replace-after"); countErr == nil && count > 0 {
		if report.SideEffects == nil {
			report.SideEffects = map[string]int{}
		}
		report.SideEffects["fakeVCS.fault-replace-after"] = count
	}
	report.FaultCalls = fixture.Faults.TriggeredCalls()
	if _, statErr := os.Stat(report.StatePath); statErr == nil {
		if summary, summaryErr := Summarize(fixture.Engine); summaryErr == nil {
			report.Summary = summary
		}
		if snapshot, snapshotErr := fixture.Engine.Load(); snapshotErr == nil {
			report.Snapshot = &snapshot
		}
	}
	report.Paths, _ = harnessPaths(root)
	return report, runErr
}

// runScenarioWithFixture applies the same final report projection used by the
// main scenario switch to the small alias scenarios handled before creation of
// the canonical fixture.
func runScenarioWithFixture(report HarnessReport, fixture *ProtocolFixture, run func(*HarnessReport) error) (HarnessReport, error) {
	err := run(&report)
	if err != nil {
		report.Status = "ERROR"
		report.Error = errorCode(err)
		report.addError(err)
	}
	if snapshot, loadErr := fixture.Engine.Load(); loadErr == nil {
		report.Snapshot = &snapshot
		report.Summary, _ = Summarize(fixture.Engine)
	}
	report.Paths, _ = harnessPaths(fixture.Root)
	return report, err
}

func runSmoke(report *HarnessReport, fixture *ProtocolFixture) error {
	if _, err := os.Stat(filepath.Join(fixture.Root, "engine-state", "state.json")); os.IsNotExist(err) {
		actions, err := ensureReady(report, fixture)
		if err != nil {
			return err
		}
		if len(actions) != 1 {
			return fmt.Errorf("harness issued %d actions, want 1", len(actions))
		}
		snapshot, err := fixture.Engine.Load()
		if err != nil {
			return err
		}
		spawn, err := fixture.Host.SpawnEvent("smoke-spawn", actions[0], "installed-agent", "spawned")
		if err != nil {
			return err
		}
		report.Acceptances = append(report.Acceptances, spawn.Acceptance)
		acceptance, err := fixture.Worker.ResultEventFor("smoke-result", actions[0], snapshot.State.PendingActions()[actions[0]].ReviewSeries, "sha256:harness-result")
		if err != nil {
			return err
		}
		report.Acceptances = append(report.Acceptances, acceptance)
		if acceptance.Status != "ACCEPTED" {
			return fmt.Errorf("smoke result status %q, want ACCEPTED", acceptance.Status)
		}
		report.Phase = "initial"
		return nil
	}
	recovery, err := fixture.Store.Recover()
	if err != nil {
		return err
	}
	report.Recovery = recovery
	report.Phase = "restart"
	return nil
}

func ensureReady(report *HarnessReport, fixture *ProtocolFixture) ([]string, error) {
	statePath := filepath.Join(fixture.Root, "engine-state", "state.json")
	if _, err := os.Stat(statePath); os.IsNotExist(err) {
		issued, err := fixture.PrepareReady()
		if err != nil {
			return nil, err
		}
		for _, action := range issued {
			report.Actions = append(report.Actions, HarnessAction{ActionID: action.ActionID})
		}
		if len(issued) > 0 {
			report.Next = append(report.Next, NextRecord{Kind: workflow.KindReady, Payload: issued})
		}
		actionIDs := make([]string, 0, len(issued))
		for _, action := range issued {
			actionIDs = append(actionIDs, action.ActionID)
		}
		return actionIDs, nil
	} else if err != nil {
		return nil, err
	}
	snapshot, err := fixture.Engine.Load()
	if err != nil {
		return nil, err
	}
	actions := make([]string, 0, len(snapshot.State.PendingActions()))
	for actionID := range snapshot.State.PendingActions() {
		actions = append(actions, actionID)
	}
	sort.Strings(actions)
	for _, actionID := range actions {
		report.Actions = append(report.Actions, HarnessAction{ActionID: actionID})
	}
	return actions, nil
}

func runRevisionSequence(report *HarnessReport, fixture *ProtocolFixture) error {
	if _, err := ensureReady(report, fixture); err != nil {
		return err
	}
	snapshot, err := fixture.Engine.Load()
	if err != nil {
		return err
	}
	report.Revisions = append(report.Revisions, snapshot.Revision)
	for index := 1; index <= 5; index++ {
		event := RequestEvent(workflow.EventID(fmt.Sprintf("revision-event-%d", index)), workflow.ControlAbort, workflow.AskOption{ID: "cancel", Label: "Cancel abort"})
		acceptance, err := submit(fixture, event)
		if err != nil {
			return err
		}
		report.Acceptances = append(report.Acceptances, acceptance)
		report.Revisions = append(report.Revisions, acceptance.Revision)
	}
	report.Phase = "revision-sequence"
	return nil
}

func runSubmitRequest(report *HarnessReport, fixture *ProtocolFixture, options HarnessOptions) error {
	if _, err := ensureReady(report, fixture); err != nil {
		return err
	}
	eventID := valueOr(options.EventID, "request-event")
	requestID := eventID
	control := workflow.ControlKind(strings.TrimSpace(valueOr(options.Control, string(workflow.ControlAbort))))
	event := RequestEvent(workflow.EventID(eventID), control, workflow.AskOption{ID: workflow.AskOptionID(valueOr(options.Choice, "cancel")), Label: "Cancel abort"})
	acceptance, err := submit(fixture, event)
	if err != nil {
		return err
	}
	report.Acceptances = append(report.Acceptances, acceptance)
	token, err := fixture.Engine.Freshness(workflow.RequestID(requestID))
	if err == nil {
		report.Freshness = map[string]string{requestID: token}
		report.Next = append(report.Next, NextRecord{Kind: workflow.KindAsk, Payload: map[string]any{"requestId": requestID, "freshness": token}})
	}
	report.Phase = "submitted"
	return nil
}

func runSubmitDecision(report *HarnessReport, fixture *ProtocolFixture, options HarnessOptions) error {
	if _, err := ensureReady(report, fixture); err != nil {
		return err
	}
	requestID := valueOr(options.RequestID, "request-event")
	var err error
	token := strings.TrimSpace(options.PayloadDigest)
	if token == "" {
		token, err = fixture.Engine.Freshness(workflow.RequestID(requestID))
		if err != nil {
			return err
		}
	}
	event, err := workflow.NewDecideEvent(workflow.EventID(valueOr(options.EventID, "decision-event")), workflow.RequestID(requestID), token, workflow.AskOptionID(valueOr(options.Choice, "cancel")))
	if err != nil {
		return err
	}
	acceptance, err := submit(fixture, event)
	if err != nil {
		return err
	}
	report.Acceptances = append(report.Acceptances, acceptance)

	return nil
}

func runSubmitWorker(report *HarnessReport, fixture *ProtocolFixture, options HarnessOptions) error {
	actions, err := ensureReady(report, fixture)
	if err != nil {
		return err
	}
	actionID := valueOr(options.ActionID, first(actions))
	class := engineDefinition.FailureClass(strings.TrimSpace(options.FailureClass))
	event, err := workflow.NewWorkerResultEvent(workflow.EventID(valueOr(options.EventID, "worker-result")), actionID,
		valueOr(options.Provider, "fake-host"), valueOr(options.Outcome, workflow.OutcomePass), valueOr(options.PayloadDigest, "sha256:harness-result"), class)
	if err != nil {
		return err
	}
	before, loadErr := fixture.Engine.Load()
	if loadErr != nil {
		return loadErr
	}
	_, replayed := before.State.Events[string(event.ID)]
	acceptance, err := submit(fixture, event)
	if err != nil {
		return err
	}
	if replayed && acceptance.Status == "ACCEPTED" {
		acceptance.Status = "DUPLICATE"
	}
	report.Acceptances = append(report.Acceptances, acceptance)
	// A duplicate result is a historical receipt, not a new ready set. Its
	// acceptance may retain refill action IDs from the original submission,
	// even though those actions have since completed or been replaced.
	if acceptance.Status == "DUPLICATE" {
		return nil
	}
	if len(acceptance.Refill) > 0 {
		snapshot, loadErr := fixture.Engine.Load()
		if loadErr != nil {
			return loadErr
		}
		ready := make([]workflow.IssuedAction, 0, len(acceptance.Refill))
		for _, actionID := range acceptance.Refill {
			pending, ok := snapshot.State.PendingActions()[actionID]
			if !ok {
				return fmt.Errorf("testkit: refill action %q is not pending after acceptance", actionID)
			}
			ready = append(ready, workflow.IssuedAction{ActionID: pending.ActionID, Task: pending.Task, Step: engineDefinition.StepID(pending.Step)})
		}
		report.Next = append(report.Next, NextRecord{Kind: workflow.KindReady, Payload: ready})
	} else {
		plan, _, decideErr := fixture.Engine.Plan(runstate.Observation{})
		if decideErr != nil {
			return decideErr
		}
		if plan.Next.Kind == workflow.KindComplete {
			report.Next = append(report.Next, nextRecord(plan.Next))
		}
	}
	return nil
}

func runSubmitSpawn(report *HarnessReport, fixture *ProtocolFixture, options HarnessOptions) error {
	actions, err := ensureReady(report, fixture)
	if err != nil {
		return err
	}
	event, err := executionEvent(fixture.Engine, workflow.EventID(valueOr(options.EventID, "spawn-receipt")), valueOr(options.ActionID, first(actions)), valueOr(options.Correlation, valueOr(options.Identity, "agent-1")), valueOr(options.Status, "spawned"), runstate.Observation{})
	if err != nil {
		return err
	}
	acceptance, err := submit(fixture, event)
	if err != nil {
		return err
	}
	report.Acceptances = append(report.Acceptances, acceptance)
	return nil
}

func runIdempotency(report *HarnessReport, fixture *ProtocolFixture) error {
	if _, err := ensureReady(report, fixture); err != nil {
		return err
	}
	event := RequestEvent("idempotent-event", workflow.ControlAbort, workflow.AskOption{ID: "cancel", Label: "Cancel abort"})
	firstAcceptance, err := submit(fixture, event)
	if err != nil {
		return err
	}
	secondAcceptance, err := submit(fixture, event)
	if err != nil {
		return err
	}
	report.Acceptances = append(report.Acceptances, firstAcceptance, secondAcceptance)
	mismatch := RequestEvent("idempotent-event", workflow.ControlAbort, workflow.AskOption{ID: "abort", Label: "Abort"})
	_, mismatchErr := submit(fixture, mismatch)
	if mismatchErr == nil {
		return fmt.Errorf("same event ID with different payload was accepted")
	}
	report.addError(mismatchErr)
	report.Revisions = []uint64{firstAcceptance.Revision, secondAcceptance.Revision}
	return nil
}

func runFreshness(report *HarnessReport, fixture *ProtocolFixture) error {
	actions, err := ensureReady(report, fixture)
	if err != nil {
		return err
	}
	intervening, err := executionEvent(fixture.Engine, "freshness-observation", first(actions), "freshness-agent", "spawned", runstate.Observation{})
	if err != nil {
		return err
	}
	request := RequestEvent("freshness-request", workflow.ControlAbort, workflow.AskOption{ID: "cancel", Label: "Cancel abort"})
	requestAcceptance, err := submit(fixture, request)
	if err != nil {
		return err
	}
	t1, err := fixture.Engine.Freshness("freshness-request")
	if err != nil {
		return err
	}
	if _, err := submit(fixture, intervening); err != nil {
		return err
	}
	t2, err := fixture.Engine.Freshness("freshness-request")
	if err != nil {
		return err
	}
	stale, _ := workflow.NewDecideEvent("freshness-stale", "freshness-request", t1, "cancel")
	if _, staleErr := submit(fixture, stale); staleErr == nil {
		return fmt.Errorf("stale freshness token was accepted")
	} else {
		report.addError(staleErr)
	}
	fresh, _ := workflow.NewDecideEvent("freshness-current", "freshness-request", t2, "cancel")
	freshAcceptance, err := submit(fixture, fresh)
	if err != nil {
		return err
	}
	report.Acceptances = append(report.Acceptances, requestAcceptance, freshAcceptance)
	report.Freshness = map[string]string{"stale": t1, "current": t2}
	return nil
}

func runConcurrent(report *HarnessReport, fixture *ProtocolFixture) error {
	if _, err := ensureReady(report, fixture); err != nil {
		return err
	}
	events := []workflow.Event{}
	for _, item := range []struct {
		id      workflow.EventID
		control workflow.ControlKind
	}{{"concurrent-a", workflow.ControlAbort}, {"concurrent-b", workflow.ControlAbort}} {
		event := RequestEvent(item.id, item.control, workflow.AskOption{ID: "cancel", Label: "Cancel abort"})
		events = append(events, event)
	}
	acceptances := make([]workflow.Acceptance, 2)
	errs := SubmitConcurrently(
		func() (workflow.Acceptance, error) {
			var submitErr error
			acceptances[0], submitErr = submit(fixture, events[0])
			return acceptances[0], submitErr
		},
		func() (workflow.Acceptance, error) {
			var submitErr error
			acceptances[1], submitErr = submit(fixture, events[1])
			return acceptances[1], submitErr
		},
	)
	for index, concurrentErr := range errs {
		if concurrentErr != nil {
			report.addError(concurrentErr)
		}
		if acceptances[index].Status == "" {
			acceptance, retryErr := submit(fixture, events[index])
			if retryErr != nil {
				return retryErr
			}
			acceptances[index] = acceptance
		}
	}
	report.Acceptances = append(report.Acceptances, acceptances...)
	return nil
}

func runCAS(report *HarnessReport, fixture *ProtocolFixture, options HarnessOptions) error {
	actions, err := ensureReady(report, fixture)
	if err != nil {
		return err
	}
	event, err := executionEvent(fixture.Engine, "cas-observation", first(actions), "cas-agent", "spawned", runstate.Observation{})
	if err != nil {
		return err
	}
	base, err := fixture.Engine.Load()
	if err != nil {
		return err
	}
	advance, err := submit(fixture, event)
	if err != nil {
		return err
	}
	current, err := fixture.Engine.Load()
	if err != nil {
		return err
	}
	observedInput, err := fixture.VCS.Observe()
	if err != nil {
		return err
	}
	sampleDigest, err := observedInput.Facts.Digest()
	if err != nil {
		return err
	}
	staleRevision := base.Revision
	if options.ExpectedRevision != 0 {
		staleRevision = options.ExpectedRevision
	}
	_, staleErr := fixture.Store.Save(persistence.Transaction{ExpectedRevision: staleRevision, ExpectedFingerprint: sampleDigest, CollectFingerprint: observedInput.Fingerprint, Content: &current.State})
	if staleErr == nil {
		return fmt.Errorf("stale revision %d was accepted at current revision %d", staleRevision, current.Revision)
	}
	report.addError(staleErr)
	saved, err := fixture.Store.Save(persistence.Transaction{ExpectedRevision: current.Revision, ExpectedFingerprint: sampleDigest, CollectFingerprint: observedInput.Fingerprint, Content: &current.State})
	if err != nil {
		return err
	}
	report.Acceptances = append(report.Acceptances, advance)
	report.Revisions = []uint64{base.Revision, current.Revision, saved.Revision}
	return nil
}

func runFault(report *HarnessReport, fixture *ProtocolFixture, options HarnessOptions) error {
	actions, err := ensureReady(report, fixture)
	if err != nil {
		return err
	}
	point, err := faultPoint(options.Fault)
	if err != nil {
		return err
	}
	if isPersistenceFault(point) {
		fixture.Faults.ArmCrash(point)
	} else {
		fixture.Faults.Arm(point)
	}
	report.Phase = "fault-injected"
	if point == persistence.FaultExecuteAfter {
		count, applyErr := fixture.VCS.ApplyOnce("fault-replace-after", "delivery/fault-replace-after.txt", []byte("committed\n"))
		if applyErr != nil {
			return applyErr
		}
		report.SideEffects = map[string]int{"fakeVCS.fault-replace-after": count}
	}
	switch point {
	case FaultSpawnAfterAttach:
		_, err = fixture.Host.SpawnEvent("fault-spawn", first(actions), "fault-agent", "spawned")
		report.SideEffects = map[string]int{"fakeHost.spawn": fixture.Host.SpawnCalls(first(actions))}
	case FaultResultBeforeReceipt:
		_, err = fixture.Worker.ResultBeforeReceipt(first(actions), workflow.OutcomePass, "sha256:fault-result", "")
	case FaultSubmitResponseLost:
		if _, spawnErr := fixture.Host.SpawnEventWithoutSubmitResponseFault("fault-spawn", first(actions), "fault-agent", "spawned"); spawnErr != nil {
			return spawnErr
		}
		snapshot, loadErr := fixture.Engine.Load()
		if loadErr != nil {
			return loadErr
		}
		var acceptance workflow.Acceptance
		acceptance, err = fixture.Worker.ResultEventFor("fault-result", first(actions), snapshot.State.PendingActions()[first(actions)].ReviewSeries, "sha256:fault-result")
		report.Acceptances = append(report.Acceptances, acceptance)
		if (err == nil || errors.Is(err, ErrInjected)) && acceptance.Status != "ACCEPTED" {
			return fmt.Errorf("response-lost result status %q, want ACCEPTED", acceptance.Status)
		}
		report.SideEffects = map[string]int{"fakeHost.spawn": fixture.Host.SpawnCalls(first(actions))}
	default:
		event := RequestEvent("fault-request", workflow.ControlAbort, workflow.AskOption{ID: "cancel", Label: "Cancel abort"})
		_, err = submit(fixture, event)
	}
	if err == nil {
		return fmt.Errorf("fault %s was not consumed", point)
	}
	return err
}

func runLockRecovery(report *HarnessReport, fixture *ProtocolFixture) error {
	if _, err := ensureReady(report, fixture); err != nil {
		return err
	}
	lockPath := filepath.Join(fixture.Root, "engine-state", "write.lock")
	if err := os.WriteFile(lockPath, []byte("pid=999999999 token=crashed\n"), 0o600); err != nil {
		return err
	}
	event := RequestEvent("after-crashed-lock", workflow.ControlAbort, workflow.AskOption{ID: "cancel", Label: "Cancel abort"})
	acceptance, err := submit(fixture, event)
	if err != nil {
		return err
	}
	report.Acceptances = append(report.Acceptances, acceptance)
	report.Metadata["lockRecovered"] = true
	return nil
}

func recoverSpawnAfterAttach(report *HarnessReport, fixture *ProtocolFixture) error {
	snapshot, err := fixture.Engine.Load()
	if err != nil {
		return err
	}
	actionIDs := make([]string, 0, len(snapshot.State.PendingActions()))
	for _, attempt := range snapshot.State.ActiveAttempts() {
		execution, exists := attempt.CurrentExecution()
		if !exists || execution.Reference.Provider != "" {
			continue
		}
		actionID := attempt.ActionID
		count, countErr := fixture.VCS.OperationCount("fake-host.spawn:" + execution.ID)
		if countErr != nil || count == 0 {
			continue
		}
		actionIDs = append(actionIDs, actionID)
	}
	sort.Strings(actionIDs)
	for _, actionID := range actionIDs {
		event, eventErr := executionEvent(fixture.Engine, "fault-spawn", actionID, "fault-agent", "spawned", runstate.Observation{})
		if eventErr != nil {
			return eventErr
		}
		acceptance, submitErr := submit(fixture, event)
		if submitErr != nil {
			return submitErr
		}
		report.Acceptances = append(report.Acceptances, acceptance)
		report.SideEffects = map[string]int{"fakeHost.spawn": countSpawnCalls(fixture, actionID)}
	}
	return nil
}

func countSpawnCalls(fixture *ProtocolFixture, actionID string) int {
	return fixture.Host.SpawnCalls(actionID)
}

func runLifecycle(report *HarnessReport, fixture *ProtocolFixture) error {
	actions, err := ensureReady(report, fixture)
	if err != nil {
		return err
	}
	action := first(actions)
	spawn, err := fixture.Host.SpawnEvent("lifecycle-spawn", action, "agent-verified", "spawned")
	if err != nil {
		return err
	}
	report.Acceptances = append(report.Acceptances, spawn.Acceptance)
	operation, err := ReserveExecution(fixture.Engine, action, runstate.Observation{})
	if err != nil {
		return err
	}
	fact := workflow.ExecutionObservation{Ref: operation.Ref, RequestDigest: operation.RequestDigest, Source: "fake-host:" + operation.Ref.ExecutionID, Reference: operation.Reference}
	fact.Kind, fact.EventID = workflow.ExecutionRunning, "observation-running"
	running, err := workflow.NewExecutionObservationEvent(fact)
	if err != nil {
		return err
	}
	fact.Kind, fact.Cause, fact.EventID = workflow.ExecutionEnded, workflow.ExecutionCompleted, "observation-ended"
	ended, err := workflow.NewExecutionObservationEvent(fact)
	if err != nil {
		return err
	}
	foreign := fact
	foreign.Ref.ExecutionID, foreign.EventID = "different-execution", "foreign-end"
	wrong, err := workflow.NewExecutionObservationEvent(foreign)
	if err != nil {
		return err
	}
	before, err := os.ReadFile(report.StatePath)
	if err != nil {
		return err
	}
	if _, err := submit(fixture, wrong); err == nil {
		return fmt.Errorf("foreign termination was accepted")
	} else {
		report.addError(err)
	}
	after, err := os.ReadFile(report.StatePath)
	if err != nil {
		return err
	}
	if !bytes.Equal(before, after) {
		return fmt.Errorf("foreign termination changed state bytes")
	}
	for _, event := range []workflow.Event{running, ended} {
		accepted, err := submit(fixture, event)
		if err != nil {
			return err
		}
		report.Acceptances = append(report.Acceptances, accepted)
	}
	before, err = os.ReadFile(report.StatePath)
	if err != nil {
		return err
	}
	for i, event := range []workflow.Event{running, ended} {
		replayed, err := submit(fixture, event)
		if err != nil || !reflect.DeepEqual(report.Acceptances[i+1], replayed) {
			return fmt.Errorf("original native observation was not replayed: %+v (%v)", replayed, err)
		}
		report.Acceptances = append(report.Acceptances, replayed)
	}
	after, err = os.ReadFile(report.StatePath)
	if err != nil {
		return err
	}
	if !bytes.Equal(before, after) {
		return fmt.Errorf("native observation replay changed state bytes")
	}
	return nil
}

func runInterruption(report *HarnessReport, fixture *ProtocolFixture, options HarnessOptions) error {
	actions, err := ensureReady(report, fixture)
	if err != nil {
		return err
	}
	action := first(actions)
	mode := strings.ToLower(valueOr(options.Interruption, "transient"))
	started, err := fixture.Host.SpawnEvent("interruption-start", action, "interruption-agent", "spawned")
	if err != nil {
		return err
	}
	report.Acceptances = append(report.Acceptances, started.Acceptance)
	operation, err := ReserveExecution(fixture.Engine, action, runstate.Observation{})
	if err != nil {
		return err
	}
	fact := workflow.ExecutionObservation{Ref: operation.Ref, RequestDigest: operation.RequestDigest, EventID: "interruption-observed", Source: "fake-host:" + operation.Ref.ExecutionID, Reference: operation.Reference}
	switch mode {
	case "transient", "nontransient":
		fact.Kind, fact.Cause = workflow.ExecutionEnded, workflow.ExecutionInterrupted
	case "unknown", "receipt-none", "receipt-multiple":
		fact.Kind, fact.Reason = workflow.ExecutionUnobservable, "fixture native process is not observable"
	case "receipt-one":
		fact.Kind = workflow.ExecutionRunning
	default:
		return fmt.Errorf("testkit: unknown interruption mode %q", mode)
	}
	event, err := workflow.NewExecutionObservationEvent(fact)
	if err != nil {
		return err
	}
	accepted, err := submit(fixture, event)
	if err != nil {
		return err
	}
	report.Acceptances = append(report.Acceptances, accepted)
	if fact.Kind == workflow.ExecutionEnded {
		replacement, err := ReserveExecution(fixture.Engine, action, runstate.Observation{})
		if err != nil {
			return err
		}
		if replacement.Ref.AttemptID != operation.Ref.AttemptID || replacement.Ref.ExecutionID == operation.Ref.ExecutionID {
			return fmt.Errorf("physical interruption changed the business attempt or reused its execution")
		}
		report.Metadata["execution"] = replacement.Ref
	} else {
		report.Metadata["execution"] = operation.Ref
	}
	projected, _, err := fixture.Engine.Plan(runstate.Observation{})
	if err != nil {
		return err
	}
	report.Next = append(report.Next, nextRecord(projected.Next))
	return nil
}

func runResultBeforeReceipt(report *HarnessReport, fixture *ProtocolFixture) error {
	actions, err := ensureReady(report, fixture)
	if err != nil {
		return err
	}
	actionID := first(actions)
	snapshot, err := fixture.Engine.Load()
	if err != nil {
		return err
	}
	staged, err := fixture.Worker.ResultEventFor("result-before-receipt", actionID, snapshot.State.PendingActions()[actionID].ReviewSeries, "sha256:staged")
	if err != nil {
		return err
	}
	if staged.Status != "STAGED" {
		return fmt.Errorf("result-before-receipt status %q, want STAGED", staged.Status)
	}
	restarted, recovery, err := fixture.Restart()
	if err != nil {
		return err
	}
	restarted.Host.VCS = restarted.VCS
	spawn, err := restarted.Host.SpawnEvent("result-after-restart-receipt", actionID, "staged-agent", "spawned")
	if err != nil {
		return err
	}
	ended, err := restarted.Host.Finish("result-after-restart-ended", actionID, workflow.ExecutionCompleted)
	if err != nil {
		return err
	}
	report.Acceptances = append(report.Acceptances, staged, spawn.Acceptance, ended)
	report.Recovery = recovery
	report.SideEffects = map[string]int{"fakeHost.spawn": restarted.Host.SpawnCalls(actionID)}
	report.Phase = "staged-result-settled"
	return nil
}

func runInvalidEvents(report *HarnessReport, fixture *ProtocolFixture) error {
	if _, err := ensureReady(report, fixture); err != nil {
		return err
	}
	snapshot, err := fixture.Engine.Load()
	if err != nil {
		return err
	}
	before := snapshot.Revision
	beforeBytes, err := os.ReadFile(report.StatePath)
	if err != nil {
		return err
	}
	invalid := []workflow.Event{
		{ID: "invalid-kind", Kind: workflow.EventKind("USER_ABORT")},
		{ID: "invalid-user-decision", Kind: workflow.EventKind("USER_DECIDE")},
		{ID: "invalid-schema", Kind: workflow.KindRequestControl},
		{ID: "invalid-task-progress", Kind: "TASK_PROGRESS"},
		{ID: "invalid-lifecycle", Kind: "LIFECYCLE_EVENT"},
	}
	for _, event := range invalid {
		if _, submitErr := submit(fixture, event); submitErr == nil {
			return fmt.Errorf("invalid event %q was accepted", event.ID)
		} else {
			report.addError(submitErr)
		}
		afterBytes, readErr := os.ReadFile(report.StatePath)
		if readErr != nil {
			return readErr
		}
		if !bytes.Equal(beforeBytes, afterBytes) {
			return fmt.Errorf("invalid event %q changed state bytes", event.ID)
		}
	}
	after, err := fixture.Engine.Load()
	if err != nil {
		return err
	}
	report.Revisions = []uint64{before, after.Revision}
	return nil
}

func runTerminal(report *HarnessReport, fixture *ProtocolFixture) error {
	if _, err := os.Stat(report.StatePath); err == nil {
		return fmt.Errorf("testkit: terminal scenario requires a fresh project")
	}
	view, err := workflow.NewPlanningState(testWorkflow.Version, workflow.PhaseIntakeRegistered)
	if err != nil {
		return err
	}
	if err := fixture.Initialize(view, "fake-host"); err != nil {
		return err
	}
	request := RequestEvent("terminal-request", workflow.ControlAbort, workflow.AskOption{ID: "abort", Label: "Abort"})
	requestAcceptance, err := submit(fixture, request)
	if err != nil {
		return err
	}
	token, err := fixture.Engine.Freshness("terminal-request")
	if err != nil {
		return err
	}
	decisionEvent, _ := workflow.NewDecideEvent("terminal-decision", "terminal-request", token, "abort")
	eventAcceptance, err := submit(fixture, decisionEvent)
	if err != nil {
		return err
	}
	snapshot, err := fixture.Engine.Load()
	if err != nil {
		return err
	}
	requestDigest, _ := request.Digest()
	eventDigest, _ := decisionEvent.Digest()
	summary, err := WriteTerminalSummary(fixture.Root, snapshot.Revision, requestAcceptance, requestDigest, eventAcceptance, eventDigest, "ABORTED")
	if err != nil {
		return err
	}
	if err := os.Remove(report.StatePath); err != nil {
		return err
	}
	report.Terminal = &summary
	report.Acceptances = append(report.Acceptances, requestAcceptance, eventAcceptance)
	report.Next = append(report.Next, summary.Next)
	report.Phase = "terminal"
	return nil
}

func runEnvelopeScenario(report HarnessReport, options HarnessOptions, root string, envelope persistence.Envelope) (HarnessReport, error) {
	envelopeWrite := strings.ReplaceAll(report.Scenario, "_", "-") == "envelope-write"
	target := report.StatePath
	if strings.TrimSpace(options.Target) != "" {
		candidate := strings.TrimSpace(options.Target)
		if !filepath.IsAbs(candidate) {
			candidate = filepath.Join(root, candidate)
		}
		target = candidate
	}
	if envelopeWrite && strings.TrimSpace(options.Fixture) != "" {
		loaded, fixtureTarget, err := readEnvelopeWriteFixture(options.Fixture)
		if err != nil {
			return report, err
		}
		envelope = loaded
		if strings.TrimSpace(options.Target) == "" && fixtureTarget != "" {
			target = fixtureTarget
			if !filepath.IsAbs(target) {
				target = filepath.Join(root, target)
			}
		}
	}
	if envelopeWrite {
		// A fresh target is created so a rejected write has an observable
		// zero-byte target. An existing target belongs to the caller and must
		// remain byte-for-byte unchanged when validation rejects the envelope.
		if err := os.MkdirAll(filepath.Dir(target), 0o700); err != nil {
			return report, err
		}
		if _, err := os.Stat(target); os.IsNotExist(err) {
			if err := os.WriteFile(target, nil, 0o600); err != nil {
				return report, err
			}
		} else if err != nil {
			return report, err
		}
	}
	field := strings.ToLower(strings.TrimSpace(options.MissingField))
	field = strings.ReplaceAll(field, "-", "")
	switch field {
	case "writer":
		envelope.Writer = ""
	case "stateSchemaVersion":
		envelope.StateSchemaVersion = ""
	case "workflowDefinitionVersion":
		envelope.WorkflowDefinitionVersion = ""
	case "definitionDigest":
		envelope.DefinitionDigest = ""
	case "packageDigest":
		envelope.PackageDigest = ""
	case "packagedigest":
		envelope.PackageDigest = ""
	case "stateschemaversion":
		envelope.StateSchemaVersion = ""
	case "workflowdefinitionversion":
		envelope.WorkflowDefinitionVersion = ""
	case "definitiondigest":
		envelope.DefinitionDigest = ""
	case "":
		// The envelope-write fixture accepts a complete envelope;
		// the envelope rejection scenario requires --missing-field.
		if !envelopeWrite {
			return report, fmt.Errorf("testkit: --missing-field is required for envelope")
		}
	default:
		return report, fmt.Errorf("testkit: --missing-field must name writer, stateSchemaVersion, workflowDefinitionVersion, definitionDigest, or packageDigest")
	}
	report.Envelope = &envelope
	err := validateEnvelope(envelope, HarnessPackageDigest)
	if err != nil {
		report.Error = errorCode(err)
		report.Metadata["errorCode"] = report.Error
		report.Metadata["targetBytes"] = fileSize(target)
		report.Metadata["target"] = target
		report.Phase = "write-barrier"
		report.addError(err)
		return report, nil
	}
	data, marshalErr := json.MarshalIndent(envelope, "", "  ")
	if marshalErr != nil {
		return report, marshalErr
	}
	data = append(data, '\n')
	if writeErr := writeHarnessJSON(target, json.RawMessage(data)); writeErr != nil {
		return report, writeErr
	}
	report.Metadata["targetBytes"] = fileSize(target)
	report.Metadata["target"] = target
	report.Phase = "envelope-write"
	return report, nil
}

func fileSize(path string) int64 {
	info, err := os.Stat(path)
	if err != nil {
		return 0
	}
	return info.Size()
}

func readEnvelopeWriteFixture(path string) (persistence.Envelope, string, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return persistence.Envelope{}, "", err
	}
	var raw map[string]json.RawMessage
	if err := json.Unmarshal(data, &raw); err != nil {
		return persistence.Envelope{}, "", err
	}
	var envelope persistence.Envelope
	var nested json.RawMessage
	for key, value := range raw {
		if strings.EqualFold(key, "envelope") {
			nested = value
			break
		}
	}
	if nested != nil {
		if err := json.Unmarshal(nested, &envelope); err != nil {
			return persistence.Envelope{}, "", err
		}
	} else if err := json.Unmarshal(data, &envelope); err != nil {
		return persistence.Envelope{}, "", err
	}
	var target string
	for key, value := range raw {
		if strings.EqualFold(key, "target") {
			_ = json.Unmarshal(value, &target)
			break
		}
	}
	return envelope, target, nil
}

func runTerminalReplay(report HarnessReport, options HarnessOptions, root string) (HarnessReport, error) {
	summary, err := ReadTerminalSummary(root)
	if err != nil {
		report.Status = "ERROR"
		err = terminalSummaryError(err)
		report.addError(err)
		return report, err
	}
	eventID := valueOr(options.EventID, summary.LastEventReceipt.EventID)
	digest := valueOr(options.PayloadDigest, summary.LastEventDigest)
	if eventID != summary.LastEventReceipt.EventID || digest != summary.LastEventDigest {
		err := &workflow.RejectedError{Code: workflow.CodeDuplicateEventMismatch, Detail: fmt.Sprintf("terminal event %q digest mismatch", eventID)}
		report.Status = "ERROR"
		report.addError(err)
		return report, err
	}
	report.Terminal = &summary
	report.Acceptances = append(report.Acceptances, summary.LastEventReceipt)
	report.Next = append(report.Next, summary.Next)
	report.Phase = "terminal-replay"
	report.Paths, _ = harnessPaths(root)
	return report, nil
}

func newHarnessFixture(root string) (*ProtocolFixture, error) {
	fixture, err := NewProtocolFixture(root)
	if err != nil {
		return nil, err
	}
	statePath := filepath.Join(root, "engine-state", "state.json")
	if _, statErr := os.Stat(statePath); os.IsNotExist(statErr) {
		return fixture, nil
	} else if statErr != nil {
		return nil, statErr
	}
	// 容量场景的状态引用合成任务 TASK_1/TASK_2，严格的定义绑定校验会拒绝
	// 内置定义；场景创建时记下了它的定义，按记录重新打开。
	if _, err := os.Stat(capacityRefillMarker(root)); err == nil {
		compiled, registry, err := capacityRefillDefinition()
		if err != nil {
			return nil, err
		}
		return NewProtocolFixtureWithDefinition(root, compiled, registry, 1)
	}
	if _, err := fixture.Engine.Load(); err != nil {
		return nil, err
	}
	return fixture, nil
}

// capacityRefillMarker records that a fixture root holds the capacity scenario.
func capacityRefillMarker(root string) string {
	return filepath.Join(root, "capacity-refill")
}

func runCapacityRefill(report HarnessReport, options HarnessOptions, root string) (HarnessReport, error) {
	capacity := options.Capacity
	if capacity == 0 {
		capacity = 1
	}
	if capacity != 1 {
		return report, fmt.Errorf("testkit: capacity-refill requires --capacity 1")
	}
	compiled, registry, err := capacityRefillDefinition()
	if err != nil {
		return report, err
	}
	fixture, err := NewProtocolFixtureWithDefinition(root, compiled, registry, capacity)
	if err != nil {
		return report, err
	}
	view, err := workflow.NewPlanningState(testWorkflow.Version, workflow.PhaseIntakeRegistered)
	if err != nil {
		return report, err
	}
	if err := fixture.Initialize(view, "fake-host"); err != nil {
		return report, err
	}
	if err := os.WriteFile(capacityRefillMarker(root), nil, 0o600); err != nil {
		return report, err
	}
	observedInput, err := fixture.VCS.Observe()
	if err != nil {
		return report, err
	}
	plan, _, err := fixture.Engine.Plan(observedInput)
	if err != nil {
		return report, err
	}
	issued, _, err := fixture.Engine.IssueFromPlan(plan, workflow.Admission{Capacity: capacity}, observedInput)
	if err != nil {
		return report, err
	}
	if len(issued) != 1 {
		return report, fmt.Errorf("capacity-refill issued %d actions initially, want 1", len(issued))
	}
	snapshot, err := fixture.Engine.Load()
	if err != nil {
		return report, err
	}
	report.Actions = []HarnessAction{{ActionID: issued[0].ActionID}}
	report.Next = append(report.Next, NextRecord{Kind: workflow.KindReady, Payload: issued})
	report.Snapshot = &snapshot
	report.Summary, _ = Summarize(fixture.Engine)
	report.Phase = "capacity-initialized"
	report.Paths, _ = harnessPaths(root)
	return report, nil
}

func capacityRefillDefinition() (*engineDefinition.CompiledDefinition, *engineDefinition.Registry, error) {
	registry := testWorkflow.Registry()
	steps := make([]engineDefinition.Step, 0, 2)
	for _, id := range []engineDefinition.StepID{"TASK_1", "TASK_2"} {
		step, err := engineDefinition.NewAgentStep(
			engineDefinition.Header{ID: id, NodeID: "capacity", DefinitionVersion: testWorkflow.Version},
			engineDefinition.IO{InputCodec: "codec.any.in", OutputCodec: "codec.any.out", Postconditions: []engineDefinition.PredicateRef{{ID: "pred.review.post"}}},
			engineDefinition.AgentSpec{Handler: engineDefinition.HandlerReviewWorker, Reason: engineDefinition.ReasonIndependentReview,
				ReviewSeries: engineDefinition.ReviewSeriesUnaffiliated, Timeout: time.Minute},
		)
		if err != nil {
			return nil, nil, err
		}
		steps = append(steps, step)
	}
	compiled, err := engineDefinition.Compile(&engineDefinition.Definition{Version: testWorkflow.Version, EntryNode: "capacity", Steps: steps}, registry)
	if err != nil {
		return nil, nil, err
	}
	return compiled, registry, nil
}

func runNextSequence(report HarnessReport) (HarnessReport, error) {
	values := []workflow.NextResult{
		{Kind: workflow.KindReady, Ready: &workflow.ReadyPayload{Tasks: []workflow.ReadyTask{{Task: TaskKey("review", "review.worker"), Step: "review.worker"}}}},
		{Kind: workflow.KindAsk, Ask: &workflow.AskPayload{Requests: []string{"user-decision"}}},
		{Kind: workflow.KindWait, Wait: &workflow.WaitPayload{Reason: workflow.WaitTasksInFlight}},
		{Kind: workflow.KindHostAction, HostAction: &workflow.HostActionPayload{Steps: []engineDefinition.StepID{"fan.transport"}}},
		{Kind: workflow.KindOperator, Operator: &workflow.OperatorPayload{Facts: []workflow.Fact{{Source: workflow.SourceReceipt, Key: "receipt", Value: "unknown"}}}},
		{Kind: workflow.KindComplete, Complete: &workflow.CompletePayload{}},
	}
	for _, next := range values {
		if err := next.Validate(); err != nil {
			return report, err
		}
		report.Next = append(report.Next, nextRecord(next))
	}
	report.Phase = "decision-regression"
	return report, nil
}

func runFailureRouting(report HarnessReport, options HarnessOptions) (HarnessReport, error) {
	classes := []engineDefinition.FailureClass{}
	if strings.TrimSpace(options.FailureClass) != "" {
		classes = append(classes, engineDefinition.FailureClass(options.FailureClass))
	} else {
		classes = []engineDefinition.FailureClass{engineDefinition.FailureBusinessReject, engineDefinition.FailureUserActionRequired, engineDefinition.FailureAgentRecoverable, engineDefinition.FailureTransientEngine, engineDefinition.FailureInvariantViolation, engineDefinition.FailureBlockedBug}
	}
	for _, class := range classes {
		if !class.Valid() {
			return report, fmt.Errorf("testkit: unknown failure class %q", class)
		}
		route := workflow.RouteFailure(class)
		plan := workflow.RecoveryPlan{Class: route.Class, Action: route.Action, Detail: route.ActionDetail()}
		report.RecoveryPlan = append(report.RecoveryPlan, plan)
		if class == engineDefinition.FailureBusinessReject || class == engineDefinition.FailureInvariantViolation || class == engineDefinition.FailureBlockedBug {
			report.addError(&workflow.RejectedError{Code: string(class), Detail: plan.Detail})
		}
		if class == engineDefinition.FailureTransientEngine {
			if err := runTransientRetryRouting(&report, options); err != nil {
				return report, err
			}
		}
	}
	if report.SideEffects == nil {
		report.SideEffects = map[string]int{"spawn": 0}
	}
	if _, ok := report.SideEffects["hostAction"]; !ok {
		report.SideEffects["hostAction"] = 0
	}
	report.Phase = "failure-routing"
	return report, nil
}

// runTransientRetryRouting drives transient worker failures past the business
// attempt limit through the same Engine admission path used by normal results.
// Each failure replaces its execution for the same logical task and consumes
// no business attempt. This scenario owns a small fixture whose
// retry declaration is part of the compiled definition.
func runTransientRetryRouting(report *HarnessReport, options HarnessOptions) error {
	registry := testWorkflow.Registry()
	step, err := engineDefinition.NewAgentStep(
		engineDefinition.Header{ID: "retry.worker", NodeID: "retry", DefinitionVersion: testWorkflow.Version},
		engineDefinition.IO{InputCodec: "codec.any.in", OutputCodec: "codec.any.out", Postconditions: []engineDefinition.PredicateRef{{ID: "pred.review.post"}}},
		engineDefinition.AgentSpec{Handler: engineDefinition.HandlerReviewWorker, Reason: engineDefinition.ReasonIndependentReview,
			ReviewSeries: engineDefinition.ReviewSeriesProductReview, Timeout: time.Minute},
	)
	if err != nil {
		return err
	}
	compiled, err := engineDefinition.Compile(&engineDefinition.Definition{Version: testWorkflow.Version, EntryNode: "retry", Steps: []engineDefinition.Step{step}}, registry)
	if err != nil {
		return err
	}
	fixture, err := NewProtocolFixtureWithDefinition(reportRoot(report), compiled, registry, 1)
	if err != nil {
		return err
	}
	actions, err := ensureReady(report, fixture)
	if err != nil {
		return err
	}
	if len(actions) != 1 {
		return fmt.Errorf("testkit: retry fixture issued %d actions, want 1", len(actions))
	}
	// Failure-routing reports the terminal routing decision rather than the
	// setup Ready record used to seed this isolated fixture.
	filteredNext := report.Next[:0]
	for _, next := range report.Next {
		if next.Kind != workflow.KindReady {
			filteredNext = append(filteredNext, next)
		}
	}
	report.Next = filteredNext
	actionID := actions[0]
	spawn, err := fixture.Host.SpawnEvent("failure-routing-spawn", actionID, "retry-agent", "spawned")
	if err != nil {
		return err
	}
	report.Acceptances = append(report.Acceptances, spawn.Acceptance)
	current, err := fixture.Engine.Load()
	if err != nil {
		return err
	}
	configured := current.State.ActiveAttempts()[workflow.TaskKey{Node: "retry", Step: "retry.worker"}]
	max := configured.MaxAttempts
	if max < 1 {
		return fmt.Errorf("testkit: retry fixture did not expose a positive compiled maxAttempts")
	}
	key := workflow.TaskKey{Node: "retry", Step: "retry.worker"}
	retrySequence := make([]int, 0, max+1)
	initialAction := actionID
	newSpawns := 0
	for i := 1; i <= max+1; i++ {
		accepted, err := fixture.Worker.ResultEvent(workflow.EventID(fmt.Sprintf("failure-routing-result-%d", i)), actionID, workflow.OutcomeRuntimeError, fmt.Sprintf("sha256:retry-%d", i), engineDefinition.FailureTransientEngine)
		if err != nil {
			return err
		}
		report.Acceptances = append(report.Acceptances, accepted)
		current, err := fixture.Engine.Load()
		if err != nil {
			return err
		}
		attempt, active := current.State.ActiveAttempts()[key]
		if !active || attempt.ActionID == actionID {
			return fmt.Errorf("testkit: failed execution was not replaced")
		}
		retrySequence = append(retrySequence, attempt.BusinessFailures)
		actionID = attempt.ActionID
		spawned, err := fixture.Host.SpawnEvent(workflow.EventID(fmt.Sprintf("retry-spawn-%d", i)), actionID, fmt.Sprintf("retry-agent-%d", i), "spawned")
		if err != nil {
			return err
		}
		report.Acceptances = append(report.Acceptances, spawned.Acceptance)
		newSpawns++
	}
	plan, _, err := fixture.Engine.Plan(runstate.Observation{})
	if err != nil {
		return err
	}
	report.Next = append(report.Next, nextRecord(plan.Next))
	report.Metadata["retryPolicyMaxAttempts"] = max
	report.Metadata["retryAttemptSequence"] = retrySequence
	initialSpawnCalls := fixture.Host.SpawnCalls(initialAction)
	report.Metadata["initialSpawn"] = initialSpawnCalls
	report.Metadata["newSpawns"] = newSpawns
	report.SideEffects = map[string]int{"spawn": newSpawns, "initialSpawn": initialSpawnCalls}

	snapshot, err := fixture.Engine.Load()
	if err != nil {
		return err
	}
	report.Snapshot = &snapshot
	report.Summary, err = Summarize(fixture.Engine)
	if err != nil {
		return err
	}
	report.Phase = "failure-routing"
	report.Paths, _ = harnessPaths(fixture.Root)
	return nil
}

func reportRoot(report *HarnessReport) string {
	if report == nil {
		return ""
	}
	return filepath.Dir(filepath.Dir(report.StatePath))
}

type definitionDeclarednessFixture struct {
	Declared     *bool           `json:"declared"`
	Declaredness string          `json:"declaredness"`
	FailureClass string          `json:"failureClass"`
	Escalate     string          `json:"escalate"`
	Definition   json.RawMessage `json:"definition"`
}

// declarednessFromOptions reads the explicit test fixture without treating a
// free-form string as executable definition content.
func declarednessFromOptions(options HarnessOptions) (bool, string, error) {
	declaredValue := strings.TrimSpace(options.Declared)
	if declaredValue == "" {
		declaredValue = strings.TrimSpace(options.Declaredness)
	}
	if declaredValue != "" {
		switch strings.ToLower(strings.ReplaceAll(declaredValue, "_", "-")) {
		case "true", "yes", "1", "declared", "agent-recoverable-semantic-error":
			return true, "options", nil
		case "false", "no", "0", "undeclared", "missing":
			return false, "options", nil
		default:
			return false, "", fmt.Errorf("testkit: declaredness must be true/false or declared/undeclared, got %q", declaredValue)
		}
	}
	path := strings.TrimSpace(options.DefinitionFixture)
	if path == "" {
		path = strings.TrimSpace(options.Fixture)
	}
	if path == "" {
		return false, "canonical-definition", nil
	}
	data, err := os.ReadFile(path)
	if err != nil {
		return false, "", err
	}
	var fixture definitionDeclarednessFixture
	if err := json.Unmarshal(data, &fixture); err != nil {
		return false, "", fmt.Errorf("testkit: read definition fixture: %w", err)
	}
	if fixture.Declared != nil {
		return *fixture.Declared, "fixture", nil
	}
	if strings.EqualFold(strings.TrimSpace(fixture.Declaredness), string(engineDefinition.FailureAgentRecoverable)) || strings.EqualFold(strings.TrimSpace(fixture.Declaredness), "declared") {
		return true, "fixture", nil
	}
	if strings.EqualFold(strings.TrimSpace(fixture.FailureClass), string(engineDefinition.FailureAgentRecoverable)) ||
		strings.EqualFold(strings.TrimSpace(fixture.Escalate), string(engineDefinition.FailureAgentRecoverable)) {
		return true, "fixture", nil
	}
	return false, "fixture", nil
}

func runDefinitionDeclaredness(report HarnessReport, options HarnessOptions, root string) (HarnessReport, error) {
	declared, source, err := declarednessFromOptions(options)
	if err != nil {
		return report, err
	}
	report.Metadata["declared"] = declared
	report.Metadata["declaredSource"] = source
	failureClass := engineDefinition.FailureAgentRecoverable
	if raw := strings.TrimSpace(options.FailureClass); raw != "" {
		failureClass = engineDefinition.FailureClass(raw)
		if !failureClass.Valid() {
			return report, fmt.Errorf("testkit: unknown failure class %q", raw)
		}
	}
	report.Metadata["failureClass"] = string(failureClass)
	if failureClass != engineDefinition.FailureAgentRecoverable {
		route := workflow.RouteFailure(failureClass)
		plan := workflow.RecoveryPlan{Class: route.Class, Action: route.Action, Detail: route.ActionDetail()}
		report.RecoveryPlan = []workflow.RecoveryPlan{plan}
		report.Phase = "definition-declaredness"
		if plan.Action == workflow.RecoveryFail {
			err := &workflow.RejectedError{Code: string(failureClass), Detail: plan.Detail}
			report.Status = "ERROR"
			report.Error = errorCode(err)
			report.addError(err)
			report.Paths, _ = harnessPaths(root)
			return report, err
		}
		report.Paths, _ = harnessPaths(root)
		return report, nil
	}
	if !declared {
		err := &workflow.RejectedError{Code: string(engineDefinition.FailureBlockedBug), Detail: "AGENT_RECOVERABLE_SEMANTIC_ERROR is not declared by the supplied workflow definition fixture"}
		report.Status = "ERROR"
		report.Error = errorCode(err)
		report.addError(err)
		report.Phase = "definition-declaredness"
		report.Paths, _ = harnessPaths(root)
		return report, err
	}
	report.RecoveryPlan = []workflow.RecoveryPlan{{Class: engineDefinition.FailureAgentRecoverable, Action: workflow.RecoveryAgent, Detail: "only an explicitly declared semantic failure may use the agent recovery edge"}}
	report.Next = []NextRecord{{Kind: workflow.KindOperator, Payload: map[string]any{"failureClass": engineDefinition.FailureAgentRecoverable}}}
	report.Phase = "definition-declaredness"
	report.Paths, _ = harnessPaths(root)
	return report, nil
}

func runSemanticRecoveryScenario(report HarnessReport, root string, options HarnessOptions) (HarnessReport, error) {
	declared, source, err := declarednessFromOptions(options)
	if err != nil {
		return report, err
	}
	report.Metadata["declared"] = declared
	report.Metadata["declaredSource"] = source
	if source == "canonical-definition" {
		declared = false
	}
	if !declared {
		return report, &workflow.RejectedError{
			Code:   string(engineDefinition.FailureBlockedBug),
			Detail: "AGENT_RECOVERABLE_SEMANTIC_ERROR is not declared by the current workflow definition",
		}
	}
	fixture, err := NewProtocolFixture(root)
	if err != nil {
		return report, err
	}
	actions, err := ensureReady(&report, fixture)
	if err != nil {
		return report, err
	}
	if len(actions) != 1 {
		return report, fmt.Errorf("testkit: semantic recovery fixture issued %d actions, want 1", len(actions))
	}
	snapshot, err := fixture.Engine.Load()
	if err != nil {
		return report, err
	}
	route := workflow.RouteFailure(engineDefinition.FailureAgentRecoverable)
	plan := workflow.RecoveryPlan{Class: route.Class, Action: route.Action, Detail: route.ActionDetail()}
	report.RecoveryPlan = append(report.RecoveryPlan, plan)
	report.Metadata["nonProgrammableReason"] = string(engineDefinition.ReasonIndependentReview)
	spawn, err := fixture.Host.SpawnEvent("semantic-recovery-spawn", actions[0], "semantic-agent", "spawned")
	if err != nil {
		return report, err
	}
	result, err := fixture.Worker.ResultEventFor("semantic-recovery-result", actions[0], snapshot.State.PendingActions()[actions[0]].ReviewSeries, "sha256:semantic-recovery")
	if err != nil {
		return report, err
	}
	report.Acceptances = append(report.Acceptances, spawn.Acceptance, result)
	if result.Status != "ACCEPTED" {
		return report, fmt.Errorf("semantic recovery result status %q, want ACCEPTED", result.Status)
	}
	report.SideEffects = map[string]int{"fakeHost.spawn": fixture.Host.SpawnCalls(actions[0])}
	report.Phase = "semantic-recovery"
	report.Paths, _ = harnessPaths(root)
	if snapshot, loadErr := fixture.Engine.Load(); loadErr == nil {
		report.Snapshot = &snapshot
		report.Summary, _ = Summarize(fixture.Engine)
	}
	return report, nil
}

func WriteTerminalSummary(root string, revision uint64, request workflow.Acceptance, requestDigest string, event workflow.Acceptance, eventDigest, status string) (TerminalSummary, error) {
	envelope, err := expectedEnvelope(HarnessPackageDigest)
	if err != nil {
		return TerminalSummary{}, err
	}
	summary := TerminalSummary{
		Writer: envelope.Writer, StateSchemaVersion: envelope.StateSchemaVersion,
		WorkflowDefinitionVersion: envelope.WorkflowDefinitionVersion, DefinitionDigest: envelope.DefinitionDigest,
		PackageDigest: envelope.PackageDigest, Status: status, Revision: revision,
		Next:               NextRecord{Kind: workflow.KindComplete, Payload: workflow.CompletePayload{}},
		LastRequestReceipt: request, LastRequestDigest: requestDigest,
		LastEventReceipt: event, LastEventDigest: eventDigest,
	}
	if strings.TrimSpace(requestDigest) == "" || strings.TrimSpace(eventDigest) == "" {
		return TerminalSummary{}, fmt.Errorf("testkit: terminal summary receipt digests are required")
	}
	path := filepath.Join(root, "engine-state", terminalSummaryName)
	if err := writeHarnessJSON(path, summary); err != nil {
		return TerminalSummary{}, err
	}
	return summary, nil
}

func ReadTerminalSummary(root string) (TerminalSummary, error) {
	path := filepath.Join(root, "engine-state", terminalSummaryName)
	data, err := os.ReadFile(path)
	if err != nil {
		return TerminalSummary{}, err
	}
	var summary TerminalSummary
	if err := json.Unmarshal(data, &summary); err != nil {
		return TerminalSummary{}, err
	}
	if err := validateEnvelope(persistence.Envelope{
		Writer: summary.Writer, StateSchemaVersion: summary.StateSchemaVersion,
		WorkflowDefinitionVersion: summary.WorkflowDefinitionVersion,
		DefinitionDigest:          summary.DefinitionDigest, PackageDigest: summary.PackageDigest,
	}, HarnessPackageDigest); err != nil {
		return TerminalSummary{}, err
	}
	if strings.TrimSpace(summary.LastRequestDigest) == "" || strings.TrimSpace(summary.LastEventDigest) == "" {
		return TerminalSummary{}, fmt.Errorf("testkit: terminal summary receipt digests are required")
	}
	if summary.Status == "FINALIZING_CLEANUP" {
		summary.Next = NextRecord{Kind: workflow.KindWait, Payload: workflow.WaitPayload{Reason: workflow.WaitEngineInternal}}
	} else if summary.Status != "COMPLETE" && summary.Status != "ABORTED" {
		return TerminalSummary{}, fmt.Errorf("testkit: terminal summary status %q is not queryable", summary.Status)
	}
	return summary, nil
}

func terminalSummaryError(err error) error {
	var unsupported *persistence.UnsupportedRunVersionError
	if errors.As(err, &unsupported) {
		return fmt.Errorf("%w; rebuild the terminal summary with the owning writer", err)
	}
	return err
}

func writeHarnessJSON(path string, value any) error {
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return err
	}
	data, err := json.MarshalIndent(value, "", "  ")
	if err != nil {
		return err
	}
	data = append(data, '\n')
	temp, err := os.CreateTemp(filepath.Dir(path), ".harness-summary-*")
	if err != nil {
		return err
	}
	name := temp.Name()
	defer os.Remove(name)
	if err := temp.Chmod(0o600); err != nil {
		_ = temp.Close()
		return err
	}
	if _, err := temp.Write(data); err != nil {
		_ = temp.Close()
		return err
	}
	if err := atomicfile.Sync(temp); err != nil {
		_ = temp.Close()
		return err
	}
	if err := temp.Close(); err != nil {
		return err
	}
	return os.Rename(name, path)
}

func (r *HarnessReport) addError(err error) {
	if err == nil {
		return
	}
	r.Errors = append(r.Errors, HarnessError{Code: errorCode(err), Message: err.Error()})
}

func errorCode(err error) string {
	var rejected *workflow.RejectedError
	var unsupported *persistence.UnsupportedRunVersionError
	var integrity *persistence.IntegrityMismatchError
	var revision *persistence.RevisionConflictError
	var fingerprint *persistence.FingerprintChangedError
	var lock *persistence.LockHeldError
	switch {
	case errors.As(err, &rejected):
		return rejected.Code
	case errors.As(err, &unsupported):
		return persistence.UnsupportedRunVersionCode
	case errors.As(err, &integrity):
		return persistence.StateIntegrityCode
	case errors.As(err, &revision):
		return persistence.RevisionConflictCode
	case errors.As(err, &fingerprint):
		return persistence.FingerprintChangedCode
	case errors.As(err, &lock):
		return "LOCK_HELD"
	case errors.Is(err, persistence.ErrInjectedCrash), errors.Is(err, ErrInjected):
		return "INJECTED_FAULT"
	default:
		return "ERROR"
	}
}

func nextRecord(next workflow.NextResult) NextRecord {
	switch next.Kind {
	case workflow.KindReady:
		return NextRecord{Kind: next.Kind, Payload: next.Ready}
	case workflow.KindHostAction:
		return NextRecord{Kind: next.Kind, Payload: next.HostAction}
	case workflow.KindAsk:
		return NextRecord{Kind: next.Kind, Payload: next.Ask}
	case workflow.KindWait:
		return NextRecord{Kind: next.Kind, Payload: next.Wait}
	case workflow.KindOperator:
		return NextRecord{Kind: next.Kind, Payload: next.Operator}
	case workflow.KindComplete:
		return NextRecord{Kind: next.Kind, Payload: next.Complete}
	default:
		return NextRecord{Kind: next.Kind}
	}
}

func submit(fixture *ProtocolFixture, event workflow.Event) (workflow.Acceptance, error) {
	observedInput, err := fixture.VCS.Observe()
	if err != nil {
		return workflow.Acceptance{}, err
	}
	if event.Result != nil {
		if err := bindWorkerResult(fixture.Engine, &event, &observedInput, true); err != nil {
			return workflow.Acceptance{}, err
		}
	}
	return fixture.Engine.Submit(event, observedInput)
}

func harnessPaths(root string) ([]string, error) {
	paths := []string{}
	err := filepath.WalkDir(root, func(path string, entry os.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if entry.IsDir() {
			return nil
		}
		rel, err := filepath.Rel(root, path)
		if err != nil {
			return err
		}
		paths = append(paths, filepath.ToSlash(rel))
		return nil
	})
	sort.Strings(paths)
	return paths, err
}

func faultPoint(value string) (persistence.FaultPoint, error) {
	point := persistence.FaultPoint(strings.TrimSpace(value))
	for _, known := range []persistence.FaultPoint{
		persistence.FaultExecuteBefore, persistence.FaultExecuteAfter,
		persistence.FaultIntentBefore, persistence.FaultIntentAfter,
		persistence.FaultTempSyncBefore, persistence.FaultTempSyncAfter,
		persistence.FaultObserveBefore,
		persistence.FaultCommitResponseLost, FaultSpawnAfterAttach,
		FaultResultBeforeReceipt, FaultSubmitResponseLost,
	} {
		if point == known {
			return point, nil
		}
	}
	return "", fmt.Errorf("testkit: unknown fault point %q", value)
}

func isPersistenceFault(point persistence.FaultPoint) bool {
	switch point {
	case persistence.FaultExecuteBefore, persistence.FaultExecuteAfter, persistence.FaultIntentBefore, persistence.FaultIntentAfter,
		persistence.FaultTempSyncBefore, persistence.FaultTempSyncAfter,
		persistence.FaultObserveBefore,
		persistence.FaultCommitResponseLost:
		return true
	default:
		return false
	}
}

func valueOr(value, fallback string) string {
	if strings.TrimSpace(value) == "" {
		return fallback
	}
	return value
}

func first(values []string) string {
	if len(values) == 0 {
		return ""
	}
	return values[0]
}

// WriteProcessEvidence publishes the supervisor's live process receipt.
func WriteProcessEvidence(directory string, pid, pgid int, started time.Time, digest string) ([]byte, error) {
	body, err := json.Marshal(map[string]any{"pid": pid, "pgid": pgid, "started_at": float64(started.UnixNano()) / 1e9, "request_digest": digest})
	if err == nil {
		err = atomicfile.Publish(filepath.Join(directory, "process.json"), body, 0o600, false)
	}
	return body, err
}

func expectedEnvelope(packageDigest string) (persistence.Envelope, error) {
	return persistence.Envelope{Writer: persistence.Writer, StateSchemaVersion: engineDefinition.StateSchemaVersion, WorkflowDefinitionVersion: engineDefinition.WorkflowDefinitionVersion, DefinitionDigest: engineDefinition.WorkflowDefinitionDigest, PackageDigest: packageDigest}, nil
}
func validateEnvelope(observed persistence.Envelope, packageDigest string) error {
	expected, _ := expectedEnvelope(packageDigest)
	return persistence.ValidateEnvelopeAgainst(observed, expected)
}
