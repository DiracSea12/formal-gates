package app

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"iter"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"formal-gates/internal/app/runstate"
	"formal-gates/internal/atomicfile"
	"formal-gates/internal/engine/definition"
	"formal-gates/internal/engine/vcs"
	"formal-gates/internal/engine/worker"
	"formal-gates/internal/engine/workflow"
	"formal-gates/internal/host"
	"formal-gates/internal/prompts"
	"formal-gates/internal/settings"
)

// Session contains capabilities of the current connection. It holds no run
// state; absence of a native operation channel leaves its original work pending.
type Session struct {
	ObserveOnly         bool
	ClaimOnly           bool
	Subscribe           bool
	RefreshObservations bool
	WakeExecutions      []workflow.ExecutionRef
	// ReceiveOperations takes responsibility for this call's complete operation
	// batch. A successful receiver must return that batch even if cancelled later.
	ReceiveOperations func() bool
	Provider          string
	Parent            string
	Caller            host.Call
	NativeStart       func() bool
	WakeParent        func(context.Context, NativeStartRequirement) error
	Perform           func(context.Context, workflow.ExecutionOperation) (workflow.ExecutionObservation, error)
	Interact          func(context.Context, *Application, Run, func()) (bool, error)
	// InteractionRun identifies the run that must handle this input before
	// the caller can receive the tree's response.
	InteractionRun string
	// InteractionInput identifies original input that can arrive between calls.
	InteractionInput func(root, runID string) string
	// ResponsePending reports whether the caller can still receive a response.
	ResponsePending func() bool
	// ResumeRepair accepts response responsibility before invoking the installed
	// program; false leaves continuation for another receiver.
	ResumeRepair func(context.Context, *RepairBinding, AdvanceResult) (bool, error)
	// ReportDuties describes the projected work visible to the current request.
	ReportDuties func(status string, duties []string)
	Respond      func(AdvanceResult, error)
	OwnRun       func(root, runID string) bool
	Requests     <-chan AdvanceRequest
}

// AdvanceRequest carries one caller's original input to its connection's
// consumer. Respond returns that caller's target run and first boundary.
type AdvanceRequest struct {
	Owner   *Application
	Session Session
	Events  []workflow.Event
}

// A drive and the last execution report advance the whole tree. Admission
// still targets the owner of the original input.
func (request AdvanceRequest) ConsumerRunID() string {
	if request.Owner.masterRunID != "" && (request.driving() || request.endsExecution()) {
		return request.Owner.masterRunID
	}
	return request.Owner.runID
}

func (request AdvanceRequest) driving() bool {
	return !request.Session.ObserveOnly && !request.Session.ClaimOnly
}

func (request AdvanceRequest) endsExecution() bool {
	return request.Session.ClaimOnly && !request.Session.ObserveOnly && slices.ContainsFunc(request.Events, func(event workflow.Event) bool {
		return event.Execution != nil && event.Execution.Kind == workflow.ExecutionEnded
	})
}

func (session Session) matches(provider, parent string) bool {
	return session.Provider == provider && session.Parent == parent
}

func (session Session) nativeReceiver(kind workflow.ExecutionOperationKind, provider, parent string) bool {
	receives := session.ReceiveOperations != nil && (kind == workflow.ExecutionObserve || !session.Caller.Source.ChildOperationsUnavailable)
	return parent == "" || session.matches(provider, parent) && (session.Perform != nil || receives)
}

func (session Session) receiveOperations() bool {
	return session.Perform != nil || session.ReceiveOperations != nil && session.ReceiveOperations()
}

func (session Session) nativeStartReady(requirement NativeStartRequirement) error {
	if requirement.Parent != "" {
		descriptor, err := host.Lookup(requirement.Provider)
		if err != nil {
			return err
		}
		needsAuthority := descriptor.Children != nil && descriptor.Children.RequiresRootToolAuthority
		if (needsAuthority || session.Perform == nil && session.NativeStart != nil) && (session.NativeStart == nil || !session.NativeStart()) {
			return requirement
		}
	}
	return nil
}

// NativeStartRequirement identifies the parent that needs live tool authority
// before a run can start new native work. Session.WakeParent asks the serving
// connection for that parent's next step, which obtains the authority or shows
// a waiting question; the wake neither authorizes nor claims a start.
type NativeStartRequirement struct {
	Root     string `json:"root"`
	RunID    string `json:"runId"`
	Provider string `json:"provider"`
	Parent   string `json:"parent"`
}

func (requirement NativeStartRequirement) Error() string {
	return "HOST_CHILD_PERMISSION_UNAVAILABLE: original parent has no live tool authority for a new execution; original duty remains pending" +
		nativeParentEntry(requirement.Provider, requirement.Root, requirement.RunID)
}

// unavailableNativeParent tells the user how to continue when nothing in the
// original parent session takes its native operations.
func unavailableNativeParent(parent NativeStartRequirement) error {
	descriptor, _ := host.Lookup(parent.Provider)
	next := "请退出并重新打开运行这个流程的会话，再说“继续”。"
	if descriptor.ParentEntry != nil {
		next = descriptor.ParentEntry(parent.Root, parent.RunID)
	}
	return errors.New("HOST_SUBAGENT_UNAVAILABLE: 派发模块没有响应，任务没有派出去或收不到进展，已完成的部分保留。" + next)
}

// nativeParentEntry appends the host's declared way for the original parent
// session to regain native operation authority for the run.
func nativeParentEntry(provider, root, runID string) string {
	descriptor, _ := host.Lookup(provider)
	if descriptor.ParentEntry == nil {
		return ""
	}
	return ". " + descriptor.ParentEntry(root, runID)
}

// DeferredStartRecheck retries a deferred start on the progress loop if the original
// receiver has no completion to signal a capacity change.
const DeferredStartRecheck = 5 * time.Second

type AdvanceResult struct {
	InteractionErrors map[string]error              `json:"-"`
	Run               Run                           `json:"run"`
	Acceptance        *workflow.Acceptance          `json:"acceptance,omitempty"`
	Children          map[string]Run                `json:"children,omitempty"`
	Operations        []workflow.ExecutionOperation `json:"operations,omitempty"`
	Blocked           map[string]string             `json:"blocked,omitempty"`

	// Failures holds the error of each run that could not advance. The run's
	// Blocked explains it to every caller; only a caller that asked for the
	// advancement has failed with it.
	Failures map[string]error `json:"-"`

	// Admitted tracks new input, since a replay returns the original acceptance.
	Admitted bool `json:"-"`

	// Silent marks an execution report that needs nothing from the parent
	// conversation: a waiting drive returns the boundary, work continues, or
	// the parent was already told everything the runs need from it.
	Silent bool `json:"-"`

	// Single-step Drive reports the original errors of its child controls.
	childControlError error
}

func (result AdvanceResult) includesRun(owner, target string) bool {
	if owner == target || owner == result.Run.RunID {
		return true
	}
	for _, child := range result.Children[owner].SliceChildren {
		if result.includesRun(child, target) {
			return true
		}
	}
	return false
}

func (result AdvanceResult) reportDuties(runID string, report func(string, []string)) {
	run := result.Run
	if run.RunID != runID {
		run = result.Children[runID]
	}
	var duties []string
	add := func(run Run) {
		for _, action := range run.PendingActions {
			duties = append(duties, run.DutyNames[action.Task])
		}
	}
	add(run)
	for id, child := range result.Children {
		if id != runID && result.includesRun(runID, id) {
			add(child)
		}
	}
	report(run.Status, duties)
}

func (result AdvanceResult) snapshotFor(runID string) (AdvanceResult, error) {
	if runID == result.Run.RunID {
		result.InteractionErrors, result.Failures = maps.Clone(result.InteractionErrors), maps.Clone(result.Failures)
	} else {
		source := result
		result.Run = source.Children[runID]
		result.Children = map[string]Run{}
		result.Blocked = map[string]string{}
		maps.Copy(result.Blocked, result.Run.Blocked)
		included := map[string]bool{runID: true}
		queue := slices.Collect(maps.Values(result.Run.SliceChildren))
		for len(queue) != 0 {
			id := queue[0]
			queue = queue[1:]
			if included[id] {
				continue
			}
			included[id] = true
			child := source.Children[id]
			result.Children[id] = child
			queue = slices.AppendSeq(queue, maps.Values(child.SliceChildren))
			for key, reason := range child.Blocked {
				if key != id {
					key = id + ":" + key
				}
				result.Blocked[key] = reason
			}
		}
		result.Operations = nil
		for _, operation := range source.Operations {
			if included[operation.Ref.RunID] {
				result.Operations = append(result.Operations, operation)
			}
		}
		result.InteractionErrors, result.Failures = map[string]error{}, map[string]error{}
		for id := range included {
			if err, ok := source.InteractionErrors[id]; ok {
				result.InteractionErrors[id] = err
			}
			if err, ok := source.Failures[id]; ok {
				result.Failures[id] = err
			}
		}
	}
	body, err := json.Marshal(result)
	if err != nil {
		return AdvanceResult{}, err
	}
	var snapshot AdvanceResult
	if err := json.Unmarshal(body, &snapshot); err != nil {
		return snapshot, err
	}
	snapshot.Run.ReplacedChildRunIDs = slices.Clone(result.Run.ReplacedChildRunIDs)
	snapshot.Run.underway = result.Run.underway
	for id, child := range snapshot.Children {
		child.underway = result.Children[id].underway
		snapshot.Children[id] = child
	}
	snapshot.InteractionErrors, snapshot.Failures = result.InteractionErrors, result.Failures
	return snapshot, nil
}

func (run Run) terminal() bool {
	return run.Status == "COMPLETE" || run.Status == "ABORTED"
}

func (run Run) driveSettled() bool {
	return run.terminal() || run.Status == "SLICE_READY"
}

func (run Run) liveExecutions(yield func(workflow.Attempt, workflow.Execution) bool) {
	for _, attempt := range run.Attempts {
		execution, current := currentWorkerExecution(attempt)
		if !current || execution.ClaimRevision == 0 || execution.Stopped() {
			continue
		}
		if !yield(attempt, execution) {
			return
		}
	}
}

func (run Run) unblockedExecutions(yield func(workflow.Attempt, workflow.Execution) bool) {
	for attempt, execution := range run.liveExecutions {
		if run.Blocked[execution.ID] != "" || run.Blocked[attempt.ActionID] != "" {
			continue
		}
		if !yield(attempt, execution) {
			return
		}
	}
}

func hasExecution(executions iter.Seq2[workflow.Attempt, workflow.Execution]) bool {
	for range executions {
		return true
	}
	return false
}

func ExecutionDirectory(material workflow.WorkerMaterial, ref workflow.ExecutionRef) string {
	return filepath.Join(workerActionDirectory(filepath.Dir(filepath.Dir(material.Path)), material.ActionID), strings.TrimPrefix(definition.Digest([]byte(ref.ExecutionID)), "sha256:"))
}

func IssuedExecutionPending(execution workflow.Execution) bool {
	return execution.ClaimRevision != 0 && !execution.Observed.DispatchComplete() && !execution.Withdrawn()
}

func (f *Application) appendIssuedOperations(state *workflow.State, prepared []workflow.ExecutionOperation) ([]workflow.ExecutionOperation, error) {
	operations := prepared
	for _, attempt := range state.Attempts {
		for _, execution := range attempt.Executions {
			if !IssuedExecutionPending(execution) {
				continue
			}
			ref := executionRef(state.RunID, attempt, execution)
			if slices.ContainsFunc(prepared, func(op workflow.ExecutionOperation) bool { return op.Ref == ref }) {
				continue
			}
			operation, err := f.executionOperation(state, attempt, execution)
			if err != nil {
				return prepared, err
			}
			operations = append(operations, operation)
		}
	}
	return operations, nil
}

// CheckDispatch rechecks the claim and the native target at parent handoff.
func CheckDispatch(root string, operation workflow.ExecutionOperation) error {
	snapshot, err := readNativeRunState(root, operation.Ref.RunID)
	if err != nil {
		return err
	}
	if !snapshot.DispatchCurrent(operation) {
		return errors.New("native operation is no longer issued to this execution")
	}
	if operation.Kind == workflow.ExecutionStop {
		active, err := originalStopTargetActive(operation)
		if err != nil {
			return err
		}
		if !active {
			return errors.New("original stop target is no longer active; awaiting its terminal observation")
		}
	}
	return nil
}

func originalStopTargetActive(operation workflow.ExecutionOperation) (bool, error) {
	if operation.Parent == "" {
		return true, nil
	}
	descriptor, err := host.Lookup(operation.Provider)
	if err != nil {
		return false, err
	}
	if descriptor.Children == nil || descriptor.Children.StopTargetActive == nil {
		return true, nil
	}
	if operation.Reference.Provider == "" {
		return false, fmt.Errorf("原任务 %s 的停止请求正在等待原生子代理身份。请在原宿主继续观察同一执行", operation.Ref.Task)
	}
	target, err := descriptor.ReadChildInvocation(operation.Reference.Payload)
	if err != nil {
		return false, err
	}
	return descriptor.Children.StopTargetActive(target)
}

func (f *Application) claimExecutionStop(operation workflow.ExecutionOperation) (uint64, error) {
	release, err := f.acquireWriteWindow()
	if err != nil {
		return 0, err
	}
	defer release()
	return f.engine.ClaimExecutionStop(operation)
}

func executionReply(operation workflow.ExecutionOperation, fact workflow.ExecutionObservation) (workflow.Event, error) {
	if fact.Ref != operation.Ref || fact.RequestDigest != operation.RequestDigest {
		return workflow.Event{}, errors.New("native observation differs from original execution")
	}
	if operation.Kind == workflow.ExecutionStop && (fact.Kind == workflow.ExecutionStopAccepted ||
		fact.Kind == workflow.ExecutionOperationError && fact.Operation == workflow.ExecutionStop) {
		if fact.StopDelivery != 0 && fact.StopDelivery != operation.StopDelivery {
			return workflow.Event{}, errors.New("native stop fact differs from its original delivery")
		}
		fact.StopDelivery = operation.StopDelivery
	}
	return workflow.NewExecutionObservationEvent(fact)
}

// Delivery outlives the observer. Only the consumer owns the scheduling queues.
func (f *Application) acceptDelivery(operation workflow.ExecutionOperation, fact workflow.ExecutionObservation) error {
	event, err := executionReply(operation, fact)
	if err != nil {
		return err
	}
	_, _, _, err = f.submit(event, "", false)
	if err != nil && f.stopReplyAlreadySettled(operation, *event.Execution, err) {
		return nil
	}
	return err
}

// recoverTermination admits the end of a native child that its own host can no
// longer report.
func (f *Application) recoverTermination(operation workflow.ExecutionOperation) error {
	read := f.dependencies.VerifyExecutionObservation
	if read == nil || operation.Parent == "" {
		return nil
	}
	fact, err := read(operation, workflow.ExecutionObservation{}, host.Call{})
	if err != nil || fact.Kind == "" {
		return err
	}
	return f.acceptDelivery(operation, fact)
}

// stopReplyAlreadySettled checks the original Stop when its native reply races
// with terminal cleanup. The terminal event ledger remains read-only.
func (f *Application) stopReplyAlreadySettled(operation workflow.ExecutionOperation, fact workflow.ExecutionObservation, err error) bool {
	if operation.Kind != workflow.ExecutionStop || fact.Kind != workflow.ExecutionStopAccepted || fact.ControlRequestID != operation.ControlRequestID {
		return false
	}
	var rejected *workflow.RejectedError
	if !errors.As(err, &rejected) || rejected.Code != workflow.CodeNotInitialized && rejected.Code != workflow.CodeEventNotCurrent {
		return false
	}
	snapshot, err := f.currentOrTerminalState()
	return err == nil && snapshot.State.Phase == workflow.PhaseTerminal && snapshot.State.ExecutionStopSettled(operation, fact)
}

func (f *Application) prepareExecutions(ctx context.Context, session Session) ([]workflow.ExecutionOperation, map[string]error, map[workflow.ExecutionRef]bool, NativeStartRequirement) {
	failures := map[string]error{}
	deferred := map[workflow.ExecutionRef]bool{}
	snapshot, err := f.engine.Load()
	if err != nil {
		failures[f.runID] = err
		return nil, failures, deferred, NativeStartRequirement{}
	}
	controller := NativeStartRequirement{Root: f.root, RunID: f.runID, Provider: snapshot.State.RunProvider, Parent: session.Parent}
	for id, message := range snapshot.State.TaskMessages {
		if err := f.recoverMessageDeliveries(snapshot.State, message); err != nil {
			failures[id] = err
		}
	}
	issued, err := f.appendIssuedOperations(snapshot.State, nil)
	if err != nil {
		failures[f.runID] = err
	}
	for _, operation := range issued {
		if err := f.recoverTermination(operation); err != nil {
			failures[operation.Ref.ExecutionID] = err
		}
	}
	snapshot, err = f.engine.Load()
	if err != nil {
		failures[f.runID] = err
		return nil, failures, deferred, controller
	}
	for id, receipts := range snapshot.State.HostActionFailures {
		if intent, pending := snapshot.State.PendingHostActions[id]; pending && intent.Terminate != nil && len(receipts) != 0 &&
			snapshot.State.HostActionReceipts[id].Status != workflow.HostActionStatusAccepted {
			failures[id] = errors.New(receipts[len(receipts)-1].Reason)
		}
	}
	var operations []workflow.ExecutionOperation
	inputs := snapshot.State.WorkerInputs(f.definition)
	for _, action := range workerActionOrder(inputs) {
		operation, err := f.prepareExecution(ctx, action, session)
		if err != nil {
			failures[action] = err
			continue
		}
		if operation != nil {
			operations = append(operations, *operation)
		}
	}
	snapshot, err = f.engine.Load()
	if err != nil {
		failures[f.runID] = err
		return operations, failures, deferred, controller
	}
	operations, err = f.appendIssuedOperations(snapshot.State, operations)
	if err != nil {
		failures[f.runID] = err
		return operations, failures, deferred, controller
	}
	for _, attempt := range snapshot.State.ActiveAttempts() {
		if execution, ok := attempt.CurrentExecution(); ok && execution.Observed != nil && !execution.Observed.Kind.Unavailable() && execution.Observed.Reason != "" {
			failures[execution.ID] = errors.New(execution.Observed.Reason)
			if execution.Observed.Kind == workflow.ExecutionStartDeferred {
				deferred[execution.Observed.Ref] = true
			}
		}
	}
	for _, intent := range snapshot.State.ExecutableHostActions(f.definition) {
		if intent.Terminate == nil {
			continue
		}
		operation, err := f.executionOperationAt(snapshot.State, intent.Terminate.Execution)
		if err != nil {
			failures[intent.ActionID] = err
			continue
		}
		operation.Kind, operation.ControlRequestID, operation.Reason = workflow.ExecutionStop, intent.ActionID, intent.Terminate.Reason
		if receipt := snapshot.State.HostActionReceipts[intent.ActionID]; receipt.StopDelivery != 0 && operation.Parent != "" {
			descriptor, err := host.Lookup(operation.Provider)
			if err != nil {
				failures[intent.ActionID] = err
				continue
			}
			target, readErr := descriptor.ReadChildInvocation(operation.Reference.Payload)
			if descriptor.Children == nil || descriptor.Children.StopRetryTarget == nil ||
				readErr != nil || target.Parent != operation.Parent ||
				!descriptor.Children.StopRetryTarget(target, operation.Locator) {
				failures[intent.ActionID] = errors.New("original native stop retry awaits an exact execution target")
				continue
			}
		}
		operations = append(operations, operation)
	}
	for _, attempt := range snapshot.State.ActiveAttempts() {
		execution, ok := attempt.CurrentExecution()
		if !ok || execution.Parent == "" || execution.Reference.Provider == "" || execution.Termination() != nil || execution.RetiredReason != "" || execution.StopRequestID != "" {
			continue
		}
		if len(snapshot.State.TaskMessages) == 0 {
			continue
		}
		var receive func() bool
		if host.ControllerChild(controller.Provider, execution.Reference.Provider) {
			if !session.nativeReceiver(workflow.ExecutionSend, execution.Reference.Provider, execution.Parent) {
				continue
			}
			receive = session.receiveOperations
		} else if f.dependencies.DeliverExecution == nil {
			continue
		}
		operation, err := f.executionOperation(snapshot.State, attempt, execution)
		if err != nil {
			failures[execution.ID] = err
			continue
		}
		release, err := f.acquireWriteWindow()
		if err != nil {
			failures[execution.ID] = err
			continue
		}
		message, err := f.engine.ClaimTaskMessage(operation.Ref, runstate.Observation{}, true, "", receive)
		release()
		if err != nil {
			failures[execution.ID] = err
			continue
		}
		if message != nil {
			operation.Kind, operation.MessageID, operation.Message = workflow.ExecutionSend, message.ID, message.Text
			operations = append(operations, operation)
		}
	}
	return operations, failures, deferred, controller
}

func (f *Application) claimDeferredStart(operation workflow.ExecutionOperation) (uint64, error) {
	observation, err := f.executionSamples(nil, operation.Material.Path)
	if err != nil {
		return 0, err
	}
	release, err := f.acquireWriteWindow()
	if err != nil {
		return 0, err
	}
	defer release()
	claimed, revision, err := f.engine.ClaimExecution(operation, observation)
	if !claimed {
		return 0, err
	}
	return revision, err
}

// A reservation can name a parent before ClaimExecution freezes its choice.
func executionProvider(attempt workflow.Attempt) string {
	if attempt.Choice != nil {
		return attempt.Choice.Provider
	}
	return attempt.Bindings.Responsibility
}

func executionParent(state *workflow.State, provider string) (string, error) {
	var parent string
	for _, attempt := range state.Attempts {
		if executionProvider(attempt) != provider {
			continue
		}
		for _, execution := range attempt.Executions {
			if execution.Parent == "" {
				continue
			}
			if parent != "" && parent != execution.Parent {
				return "", fmt.Errorf("HOST_SUBAGENT_UNAVAILABLE: the run has multiple %s execution parents", provider)
			}
			parent = execution.Parent
		}
	}
	return parent, nil
}

// Resolve the target outside the write window. The reservation checks the
// snapshot revision before committing this parent and its execution choice.
func (f *Application) executionTarget(ctx context.Context, state *workflow.State, choice workflow.ExecutionChoice, session Session) (string, func() (map[string]any, error), error) {
	controllerChild := host.ControllerChild(state.RunProvider, choice.Provider)
	// A parent and its child share a single native capture. An independent
	// continuation keeps its signed binding without resolving any new paths.
	var binding func() (map[string]any, error)
	if capture := f.dependencies.NativeExecutionBinding; capture != nil {
		binding = sync.OnceValues(func() (map[string]any, error) {
			configured := *stateSettings(state)
			configured.Values.Model, configured.Values.ReasoningEffort = choice.Model, choice.ReasoningEffort
			if !controllerChild {
				var err error
				configured, err = settings.Freeze(choice.Provider, configured)
				if err != nil {
					return nil, err
				}
			}
			return capture(installProvider(choice.Provider), configured.Values)
		})
	}
	if controllerChild {
		if session.Parent == "" {
			return "", nil, fmt.Errorf("HOST_SUBAGENT_UNAVAILABLE: original controlling parent identity is unavailable")
		}
		descriptor, err := host.Lookup(choice.Provider)
		if err == nil {
			err = descriptor.Children.CheckOptions(choice.Options)
		}
		return session.Parent, binding, err
	}
	previous, err := executionParent(state, choice.Provider)
	if err != nil {
		return "", nil, err
	}
	var parent string
	if open := f.dependencies.ExecutionParent; open != nil {
		parent, err = open(ctx, f.root, f.stateDir, choice, previous, binding)
		if err != nil {
			return "", nil, err
		}
	}
	if previous != "" && previous != parent {
		return "", nil, fmt.Errorf("HOST_SUBAGENT_UNAVAILABLE: %s did not reconnect the original execution parent", choice.Provider)
	}
	return parent, binding, nil
}

func (f *Application) prepareExecution(ctx context.Context, action string, session Session) (*workflow.ExecutionOperation, error) {
	for {
		snapshot, err := f.engine.Load()
		if err != nil {
			return nil, err
		}
		input, current := snapshot.State.WorkerInput(action, f.definition)
		if !current {
			return nil, nil
		}
		attempt, ok := snapshot.State.CurrentAttempt(input.Pending.Task)
		if !ok {
			return nil, nil
		}
		if execution, exists := attempt.CurrentExecution(); exists && execution.ClaimRevision != 0 && execution.RetiredReason == "" {
			if execution.Observed.DispatchComplete() {
				return nil, nil
			}
			operation, err := f.executionOperation(snapshot.State, attempt, execution)
			if err != nil || !snapshot.State.RunnerStartPending(operation.Ref) ||
				host.ControllerChild(snapshot.State.RunProvider, operation.Provider) && !session.nativeReceiver(workflow.ExecutionStart, operation.Provider, operation.Parent) {
				return &operation, err
			}
			reissue, err := f.recheckRunnerStart(snapshot.State, operation, session.Caller)
			if err != nil {
				return nil, err
			}
			if reissue {
				continue
			}
			if operation.Parent == "" {
				operation.Kind = workflow.ExecutionStart
			}
			return &operation, nil
		}
		if ctx.Err() != nil {
			return nil, nil
		}
		grant, err := f.selectExecutionGrant(snapshot.State, input, session.Caller)
		if err != nil {
			return nil, err
		}
		choice := input.Execution
		controllerChild := host.ControllerChild(snapshot.State.RunProvider, choice.Provider)
		parent, nativeBinding, err := f.executionTarget(ctx, snapshot.State, choice, session)
		if err != nil {
			return nil, err
		}
		requirement := NativeStartRequirement{Root: f.root, RunID: f.runID, Provider: choice.Provider, Parent: parent}
		if controllerChild {
			if !session.nativeReceiver(workflow.ExecutionStart, choice.Provider, parent) {
				return nil, unavailableNativeParent(requirement)
			}
			if err := session.nativeStartReady(requirement); err != nil {
				return nil, err
			}
		}
		observation, err := f.executionSamples(nil)
		if err != nil {
			return nil, err
		}
		release, err := f.acquireWriteWindow()
		if err != nil {
			return nil, err
		}
		locked, err := f.engine.Load()
		if err != nil {
			release()
			return nil, err
		}
		if locked.Revision != snapshot.Revision {
			release()
			continue
		}
		if original, _ := locked.State.CurrentAttempt(input.Pending.Task); len(original.Executions) != 0 {
			previous, _ := original.CurrentExecution()
			if stop := previous.Termination(); stop != nil && stop.FrozenWrite != nil {
				if err := f.recheckFrozenWrite(input, *stop.FrozenWrite); err != nil {
					release()
					return nil, err
				}
			}
		}
		ref, reservedRevision, err := f.engine.ReserveExecution(action, parent, observation)
		release()
		if err != nil {
			return nil, err
		}
		snapshot, err = f.engine.Load()
		if err != nil {
			return nil, err
		}
		if snapshot.Revision != reservedRevision {
			continue
		}
		attempt, execution, err := snapshot.State.Execution(ref)
		if err != nil {
			return nil, err
		}
		input, current = snapshot.State.WorkerInput(action, f.definition)
		if !current {
			return nil, nil
		}
		if !choice.Equal(input.Execution) || execution.Parent != parent || execution.ClaimRevision != 0 {
			continue
		}
		var material workflow.WorkerMaterial
		var value worker.Material
		var originals map[workflow.WorkerMaterial]worker.Material
		if attempt.Material != nil {
			material = *attempt.Material
			value, err = readWorkerMaterial(material)
			if err != nil {
				return nil, err
			}
			input, err = f.currentWorkerMaterial(snapshot.State, input, value)
			if err != nil {
				return nil, err
			}
			value, err = value.Render(input)
			if err != nil {
				return nil, err
			}
		} else {
			material, originals, err = f.workerMaterial(snapshot.State, input)
			if err != nil {
				return nil, err
			}
			value = originals[material]
		}
		workspace := materialWorkspace(f.root, value.Input)
		directory := ExecutionDirectory(material, ref)
		binding := nativeWorkerBinding{Root: f.root, RunID: f.runID, WorkerMaterial: &material, Execution: ref}
		request := map[string]any{"package_root": f.admission.Target, "sourceResult": execution.SourceResult, "engine": binding, "provider": installProvider(choice.Provider), "prompt": value.Prompt, "read_only": value.ReadOnly, "workspace": workspace, "model": choice.Model, "reasoning_effort": choice.ReasoningEffort, "options": choice.Options, "nativeCommands": worker.NativeCommands(input.Handler)}
		continuation, err := f.executionContinuation(snapshot.State, ref, choice.Provider, grant)
		if err != nil {
			return nil, err
		}
		if continuation != nil {
			request["continuation"], request["binding"] = continuation.session, continuation.binding
		} else if nativeBinding != nil {
			request["binding"], err = nativeBinding()
			if err != nil {
				return nil, err
			}
		}
		if grant != nil {
			runtimeBinding, _ := request["binding"].(map[string]any)
			if runtimeBinding == nil {
				return nil, fmt.Errorf("HOST_PERMISSION_UNAVAILABLE: the runner has no native runtime binding")
			}
			workerBinding := maps.Clone(runtimeBinding)
			workerBinding[host.ExecutionGrantField] = grant
			request["binding"] = workerBinding
		}
		body, err := json.Marshal(request)
		if err != nil {
			return nil, err
		}
		if execution.Parent != "" {
			tools, err := f.dependencies.WorkerTools(body, value)
			if err != nil {
				return nil, err
			}
			request["prompt"] = value.ExecutionPrompt(tools)
			if body, err = json.Marshal(request); err != nil {
				return nil, err
			}
		}
		operation := f.issuedOperation(ref, execution, choice, material)
		operation.Kind, operation.Directory = workflow.ExecutionStart, directory
		operation.Request, operation.RequestDigest = body, definition.Digest(body)
		operation.Workspace, operation.ReadOnly = workspace, value.ReadOnly
		supervised, err := json.Marshal(f.workerSupervisorRequest(directory, workspace, binding))
		if err != nil {
			return nil, err
		}
		observation, err = f.executionSamples(nil, material.Path)
		if err != nil {
			return nil, err
		}
		release, err = f.acquireWriteWindow()
		if err != nil {
			return nil, err
		}
		latest, err := f.engine.Load()
		if err != nil {
			release()
			return nil, err
		}
		currentAttempt, currentExecution, err := latest.State.Execution(ref)
		if err != nil {
			release()
			return nil, err
		}
		if currentExecution.ClaimRevision != 0 {
			release()
			continue
		}
		if latest.Revision != snapshot.Revision {
			release()
			continue
		}
		if currentAttempt.Material == nil && input.Handler == definition.HandlerGate {
			gate, err := selectWorkerGate(latest.State, input, originals, func() (prompts.PromptCatalog, error) {
				return gateCatalog(f.admission.Target, f.root)
			})
			if err != nil {
				release()
				return nil, err
			}
			if !value.MatchesGate(gate) {
				release()
				continue
			}
		}
		if controllerChild {
			if err := session.nativeStartReady(requirement); err != nil {
				release()
				return nil, err
			}
		}
		if ctx.Err() != nil {
			release()
			return nil, nil
		}
		claimed, err := func() (bool, error) {
			defer release()
			if controllerChild && !session.receiveOperations() {
				return false, unavailableNativeParent(requirement)
			}
			if err := os.MkdirAll(directory, 0700); err != nil {
				return false, err
			}
			if err := atomicfile.Publish(filepath.Join(directory, "native-request.json"), body, 0600, false); err != nil {
				return false, err
			}
			if err := atomicfile.Publish(filepath.Join(directory, "request.json"), supervised, 0600, false); err != nil {
				return false, err
			}
			claimed, revision, err := f.engine.ClaimExecution(operation, observation)
			if claimed && operation.Parent != "" {
				operation.StartDelivery = revision
			}
			return claimed, err
		}()
		if err != nil {
			return nil, err
		}
		if !claimed {
			operation.Kind = workflow.ExecutionObserve
		}
		return &operation, nil
	}
}

type executionContinuation struct {
	session workflow.NativeHandle
	binding map[string]any
}

// executionContinuation resumes the original native session under the
// current grant. A source signed without a grant takes the current one. A
// source signed with a different authority carries it in its native session,
// so the duty is issued in a new session under the current grant.
func (f *Application) executionContinuation(state *workflow.State, ref workflow.ExecutionRef, provider string, current *host.ExecutionGrant) (*executionContinuation, error) {
	previous, result, ok := state.ExecutionContinuation(ref, f.definition)
	if !ok || f.dependencies.WorkerResultEvidence == nil {
		return nil, nil
	}
	sourcePath := previous.Termination().SourceResult
	if sourcePath == "" {
		return nil, fmt.Errorf("continuation lacks the original native completion source")
	}
	request, err := readNativeRequest(previous.Directory)
	if err != nil {
		return nil, err
	}
	if request.digest() != previous.RequestDigest {
		return nil, fmt.Errorf("continuation source differs from its signed request")
	}
	source, _, err := executionResultSource(sourcePath)
	if err != nil {
		return nil, err
	}
	evidence, err := f.dependencies.WorkerResultEvidence(installProvider(provider), previous.Directory, source)
	if err != nil {
		return nil, err
	}
	if evidence.Digest != result.PayloadDigest || evidence.SourceResult != result.SourceResult || evidence.TurnID != result.TurnID {
		return nil, fmt.Errorf("continuation source differs from the accepted progress")
	}
	if evidence.Continuation == nil {
		return nil, nil
	}
	handle, err := evidence.Continuation()
	if err != nil {
		return nil, err
	}
	if handle.Provider != provider || len(handle.Payload) == 0 {
		return nil, fmt.Errorf("continuation source did not identify the original native provider and session")
	}
	var binding map[string]any
	if err := request.field("binding", &binding); err != nil || len(binding) == 0 {
		return nil, fmt.Errorf("continuation source has no original native runtime binding")
	}
	signed, err := readExecutionGrant(request)
	if err != nil {
		return nil, err
	}
	if signed != nil && !sameAuthority(signed, current) {
		return nil, nil
	}
	return &executionContinuation{session: handle, binding: binding}, nil
}

func (f *Application) executionOperation(state *workflow.State, attempt workflow.Attempt, execution workflow.Execution) (workflow.ExecutionOperation, error) {
	request, err := readNativeRequest(execution.Directory)
	if err != nil {
		return workflow.ExecutionOperation{}, err
	}
	return f.executionOperationWithStop(state, attempt, execution, request)
}

func (f *Application) executionOperationWithStop(state *workflow.State, attempt workflow.Attempt, execution workflow.Execution, request nativeRequest) (workflow.ExecutionOperation, error) {
	operation, err := f.executionOperationFromRequest(state.RunID, attempt, execution, request)
	if err != nil {
		return operation, err
	}
	if execution.StopRequestID == "" {
		return operation, nil
	}
	for id, intent := range state.PendingHostActions {
		if intent.Terminate != nil && intent.Terminate.Execution == operation.Ref {
			operation.ControlRequestID = id
			if receipt := state.HostActionReceipts[id]; receipt.Status == workflow.HostActionStatusUnknown {
				operation.StopDelivery = receipt.StopDelivery
			}
			break
		}
	}
	return operation, nil
}

func executionRef(runID string, attempt workflow.Attempt, execution workflow.Execution) workflow.ExecutionRef {
	return workflow.ExecutionRef{RunID: runID, Task: attempt.Task, Generation: attempt.Generation, AttemptID: attempt.ID, ExecutionID: execution.ID}
}

func (f *Application) executionOperationFromRequest(runID string, attempt workflow.Attempt, execution workflow.Execution, request nativeRequest) (workflow.ExecutionOperation, error) {
	if request.digest() != execution.RequestDigest || attempt.Material == nil || attempt.Choice == nil {
		return workflow.ExecutionOperation{}, fmt.Errorf("execution original input differs from its signed request")
	}
	var workspace string
	if err := request.field("workspace", &workspace); err != nil {
		return workflow.ExecutionOperation{}, err
	}
	var readOnly bool
	if err := request.field("read_only", &readOnly); err != nil {
		return workflow.ExecutionOperation{}, err
	}
	ref := executionRef(runID, attempt, execution)
	operation := f.issuedOperation(ref, execution, *attempt.Choice, *attempt.Material)
	operation.Kind, operation.Request = workflow.ExecutionObserve, request.body
	operation.Workspace, operation.ReadOnly = workspace, readOnly
	return operation, nil
}

func (f *Application) issuedOperation(ref workflow.ExecutionRef, execution workflow.Execution, choice workflow.ExecutionChoice, material workflow.WorkerMaterial) workflow.ExecutionOperation {
	return workflow.ExecutionOperation{
		Ref: ref, SourceResult: execution.SourceResult, RequestDigest: execution.RequestDigest,
		Provider: choice.Provider, Parent: execution.Parent, Locator: execution.Locator, Directory: execution.Directory,
		Material: material, Choice: choice.Clone(), Reference: execution.Reference, StartDelivery: execution.StartDelivery,
		IndependentReview: execution.Parent != "" && choice.Provider == host.Codex && f.definition.RequiresIndependentReview(ref.Task.Step),
	}
}

func (f *Application) admitExecution(directory string, request map[string]any, binding nativeWorkerBinding) (access worker.WorkspaceAccess, err error) {
	snapshot, err := f.engine.Load()
	if err != nil {
		return access, err
	}
	supervised := request["kind"] == "native"
	if binding.WorkerMaterial == nil && !supervised {
		return access, f.admitCheckExecution(snapshot.State, binding.ActionID, directory, request)
	}
	original, err := readNativeRequest(directory)
	if err != nil {
		return access, err
	}
	if supervised && !jsonValuesEqual(original.fields["engine"], request["engine"]) {
		return access, fmt.Errorf("supervised native request has a different engine reference")
	}
	if binding.WorkerMaterial == nil {
		var check map[string]any
		if err := json.Unmarshal(original.body, &check); err != nil {
			return access, err
		}
		return access, f.admitCheckExecution(snapshot.State, binding.ActionID, directory, check)
	}
	attempt, execution, err := snapshot.State.Execution(binding.Execution)
	if err != nil {
		return access, err
	}
	var input workflow.WorkerInput
	if supervised {
		current, ok := snapshot.State.ExecutionRef(binding.Execution.Task)
		if !ok || current != binding.Execution || execution.ClaimRevision == 0 || execution.Stopped() ||
			execution.RetiredReason != "" || execution.StopRequestID != "" || snapshot.State.ResetPending() {
			return access, fmt.Errorf("supervisor execution is not the current claimed request")
		}
	} else {
		input, err = snapshot.State.WorkerExecutionIdentity(binding.Execution, f.definition)
		if err != nil {
			return access, err
		}
	}
	if attempt.Material == nil || *attempt.Material != *binding.WorkerMaterial || !vcs.SamePath(directory, execution.Directory) || !vcs.SamePath(directory, ExecutionDirectory(*attempt.Material, binding.Execution)) {
		return access, fmt.Errorf("worker operation differs from its original execution")
	}
	if original.digest() != execution.RequestDigest {
		return access, fmt.Errorf("worker request differs from its signed content")
	}
	if supervised {
		var workspace any
		if err := original.field("workspace", &workspace); err != nil {
			return access, err
		}
		if !jsonValuesEqual(request, f.workerSupervisorRequest(directory, fmt.Sprint(workspace), request["engine"])) {
			return access, fmt.Errorf("supervisor differs from original execution")
		}
		return access, nil
	} else if !jsonValuesEqual(json.RawMessage(original.body), request) {
		return access, fmt.Errorf("worker request differs from original execution input")
	}
	access.Context = func() (worker.Material, *workflow.WorkerInput, error) {
		material, err := readWorkerMaterial(*attempt.Material)
		if err != nil {
			return material, nil, err
		}
		if material.Input.RunID != f.runID {
			return material, nil, fmt.Errorf("native worker invocation differs from its original execution request")
		}
		current, err := f.projectWorkerContext(snapshot.State, input, material)
		return material, &current, err
	}
	access.CheckSubmission = func(input workflow.WorkerInput, body []byte, facts []worker.LocationFact) ([]string, error) {
		return f.checkSubmission(snapshot.State, binding.Execution, input, body, facts)
	}
	grant, err := readExecutionGrant(original)
	if err != nil {
		return access, err
	}
	if grant != nil && grant.Handoff != nil && worker.NativeCommands(input.Handler) {
		controller := grant.Handoff
		var workspace string
		if err := original.field("workspace", &workspace); err != nil {
			return access, err
		}
		access.VerifyWrite = func() error {
			return f.verifyCommandHandoff(snapshot.State, *grant, workspace)
		}
		issue := func(callID, shell string, check *workflow.NativeEditCheck) (func() (json.RawMessage, error), error) {
			command := workflow.NativeCommand{Execution: binding.Execution, RequestDigest: execution.RequestDigest,
				WorkerCall: callID, Provider: controller.Provider, Parent: controller.Parent, Workspace: workspace, Command: shell, EditCheck: check}
			if err := f.engine.IssueNativeCommand(command); err != nil {
				return nil, err
			}
			return func() (json.RawMessage, error) { return f.nativeCommandResult(command) }, nil
		}
		access.NativeCommand = func(callID, shell string) (func() (json.RawMessage, error), error) {
			return issue(callID, shell, nil)
		}
		if controller.EditChecks {
			access.NativeEditCheck = func(callID string, check workflow.NativeEditCheck) (func() (json.RawMessage, error), error) {
				return issue(callID, "", &check)
			}
		}
	}
	access.Messages = func(identity string) ([]workflow.TaskMessage, error) {
		var provider string
		if err := original.field("provider", &provider); err != nil {
			return nil, err
		}
		if err := f.dependencies.verifyNativeMessageRecipient(provider, directory, identity, execution.Reference, original.body); err != nil {
			return nil, err
		}
		return nativeTaskMessages(snapshot.State, *attempt.Material, binding.Execution)
	}
	return access, nil
}

func executionResultSource(sourcePath string) (map[string]any, []byte, error) {
	body, err := atomicfile.ReadFile(sourcePath)
	if err != nil {
		return nil, nil, err
	}
	var source map[string]any
	decoder := json.NewDecoder(bytes.NewReader(body))
	decoder.UseNumber()
	if err := decoder.Decode(&source); err != nil {
		return nil, nil, err
	}
	return source, body, nil
}

func (f *Application) admitExecutionResult(operation workflow.ExecutionOperation, sourcePath string, facts ...workflow.ExecutionObservation) error {
	if f.dependencies.WorkerResultEvidence == nil {
		return fmt.Errorf("original native result verifier is unavailable")
	}
	source, body, err := executionResultSource(sourcePath)
	if err != nil {
		return err
	}
	_, _, _, err = f.submitWorkerResult(workflow.EventID("result:"+operation.Ref.ExecutionID+":"+definition.Digest(body)), operation.Material, operation.Directory, source, f.dependencies.WorkerResultEvidence, facts...)
	return err
}

// ExecutionObserved rereads the original job's request and facts. A duplicate
// callback reaches the same event ledger and cannot repeat a business result.
func (dependencies Dependencies) ExecutionObserved(ctx context.Context, directory string, sources ...string) error {
	request, binding, err := readBoundNativeRequest(directory, false)
	if err != nil {
		return err
	}
	if binding.WorkerMaterial == nil {
		return nil
	}
	f, snapshot, err := dependencies.openNativeRun(binding)
	if err != nil {
		return err
	}
	attempt, execution, err := snapshot.State.Execution(binding.Execution)
	if err != nil {
		return err
	}
	if !vcs.SamePath(directory, execution.Directory) {
		return fmt.Errorf("execution observation differs from the original job")
	}
	operation, err := f.executionOperationFromRequest(snapshot.State.RunID, attempt, execution, request)
	if err != nil {
		return err
	}
	// A runner reports its own facts. Only the controlling session can supply
	// current permissions and receive work made ready by those facts.
	session := Session{ObserveOnly: true}
	if len(sources) != 0 {
		for _, source := range sources {
			if err := f.admitExecutionResult(operation, source); err != nil {
				return err
			}
		}
		_, err := f.AdmitAndAdvance(ctx, session)
		return err
	}
	if dependencies.PerformExecution == nil {
		return fmt.Errorf("native completion observer is unavailable")
	}
	fact, err := dependencies.PerformExecution(ctx, operation)
	if err != nil {
		return err
	}
	if fact.Ref != operation.Ref || fact.RequestDigest != operation.RequestDigest {
		return fmt.Errorf("execution observation differs from the original job")
	}
	event, err := workflow.NewExecutionObservationEvent(fact)
	if err != nil {
		return err
	}
	result, err := f.AdmitAndAdvance(ctx, session, event.WithExecutionRead(snapshot.Revision))
	if err != nil {
		return err
	}
	if reason := result.Blocked[fact.SourceResult]; reason != "" {
		return errors.New(reason)
	}
	return nil
}

// ExecutionTurnBoundary admits original turn evidence. A failed turn's claim
// checks current eligibility without reading the admitted native source again.
func (dependencies Dependencies) ExecutionTurnBoundary(ctx context.Context, directory string, fact workflow.ExecutionObservation) (workflow.ExecutionTurnClaim, error) {
	if fact.Kind != workflow.ExecutionTurnFailed && fact.Kind != workflow.ExecutionTurnStarted {
		return nil, fmt.Errorf("native turn callback requires a failed or newly started turn")
	}
	request, binding, err := readBoundNativeRequest(directory, true)
	if err != nil {
		return nil, err
	}
	if binding.WorkerMaterial == nil {
		return nil, fmt.Errorf("native turn requires its issued worker")
	}
	f, snapshot, err := dependencies.openNativeRun(binding)
	if err != nil {
		return nil, err
	}
	attempt, execution, err := snapshot.State.Execution(binding.Execution)
	if err != nil {
		return nil, err
	}
	operation, err := f.executionOperationWithStop(snapshot.State, attempt, execution, request)
	if err != nil {
		return nil, err
	}
	if _, err := f.issuedWorkerInvocation(directory, request, binding, attempt, execution); err != nil {
		return nil, err
	}
	fact.Ref, fact.RequestDigest = operation.Ref, operation.RequestDigest
	event, err := f.verifyExecutionObservation(operation, fact, host.Call{}, snapshot.Revision)
	if err != nil {
		return nil, err
	}
	return dependencies.admitTurn(ctx, f, event)
}

// ContinueStoppingWorker answers a native child that is about to end its host
// turn. Every submission reaches the run as it is made, so a child without one
// has failed this part of the turn and goes on while its work has attempts left.
func (dependencies Dependencies) ContinueStoppingWorker(ctx context.Context, root string, caller host.Call) (workflow.ExecutionTurnDirective, error) {
	f, operation, err := dependencies.ResolveCallingWorker(ctx, root, caller, false)
	if err != nil {
		return workflow.ExecutionTurnDirective{}, err
	}
	snapshot, err := f.engine.Load()
	if err != nil {
		return workflow.ExecutionTurnDirective{}, err
	}
	attempt, execution, err := snapshot.State.Execution(operation.Ref)
	if err != nil {
		return workflow.ExecutionTurnDirective{}, err
	}
	if recordedExecutionResult(snapshot.State, attempt.ActionID, operation.Ref) {
		return workflow.ExecutionTurnDirective{Disposition: workflow.ExecutionTurnInactive}, nil
	}
	child, err := host.ReadChildInvocation(execution.Reference.Provider, execution.Reference.Payload)
	if err != nil {
		return workflow.ExecutionTurnDirective{}, err
	}
	event, err := workflow.NewExecutionObservationEvent(workflow.ExecutionObservation{
		Ref: operation.Ref, RequestDigest: operation.RequestDigest, Reference: execution.Reference, Source: child.Transcript,
		Kind: workflow.ExecutionTurnFailed, TurnID: execution.ChildTurn(), FailureClass: definition.FailureAgentRecoverable,
		Reason: "本回合结束时没有被接纳的提交。用 worker submit 提交并被接纳才算完成；做不了就按格式写明原因提交。",
	})
	if err != nil {
		return workflow.ExecutionTurnDirective{}, err
	}
	claim, err := dependencies.admitTurn(ctx, f, event)
	if err != nil {
		return workflow.ExecutionTurnDirective{}, err
	}
	return claim()
}

// admitTurn records a turn fact and returns the claim that follows a failed one.
func (dependencies Dependencies) admitTurn(ctx context.Context, f *Application, event workflow.Event) (workflow.ExecutionTurnClaim, error) {
	if _, err := f.AdmitAndAdvance(ctx, Session{ObserveOnly: true}, event); err != nil {
		return nil, err
	}
	if event.Execution.Kind == workflow.ExecutionTurnStarted {
		return nil, nil
	}
	var owner atomic.Pointer[Application]
	owner.Store(f)
	return func() (workflow.ExecutionTurnDirective, error) {
		current := owner.Load()
		release, err := current.acquireWriteWindow()
		if errors.Is(err, errStaleFencingToken) {
			latest, openErr := dependencies.Open(f.root, f.runID)
			if openErr != nil {
				return workflow.ExecutionTurnDirective{}, openErr
			}
			owner.CompareAndSwap(current, latest)
			current = latest
			release, err = current.acquireWriteWindow()
		}
		if err != nil {
			return workflow.ExecutionTurnDirective{}, err
		}
		defer release()
		if err := ctx.Err(); err != nil {
			return workflow.ExecutionTurnDirective{}, err
		}
		return current.engine.ClaimExecutionTurn(*event.Execution)
	}, nil
}

// ExecutionReference reads the handle registered for this exact signed request.
func (dependencies Dependencies) ExecutionReference(directory string) (workflow.NativeHandle, error) {
	request, binding, err := readBoundNativeRequest(directory, false)
	if err != nil {
		return workflow.NativeHandle{}, err
	}
	_, snapshot, err := dependencies.openNativeRun(binding)
	if err != nil {
		return workflow.NativeHandle{}, err
	}
	return executionReference(snapshot.State, binding.Execution, directory, request.digest())
}

func executionReference(state *workflow.State, ref workflow.ExecutionRef, directory, digest string) (workflow.NativeHandle, error) {
	_, execution, err := state.Execution(ref)
	if err != nil {
		return workflow.NativeHandle{}, err
	}
	if execution.RequestDigest != digest || !vcs.SamePath(execution.Directory, directory) {
		return workflow.NativeHandle{}, fmt.Errorf("execution handle request differs from original")
	}
	return execution.Reference, nil
}

func (f *Application) ExecutionOperation(ref workflow.ExecutionRef) (workflow.ExecutionOperation, error) {
	snapshot, err := f.currentOrTerminalState()
	if err != nil {
		return workflow.ExecutionOperation{}, err
	}
	return f.executionOperationAt(snapshot.State, ref)
}

func (f *Application) ExecutionBinding(ref workflow.ExecutionRef, kind workflow.ExecutionObservationKind) (workflow.ExecutionObservationBinding, error) {
	snapshot, err := f.currentOrTerminalState()
	if err != nil {
		return workflow.ExecutionObservationBinding{}, err
	}
	return snapshot.State.ExecutionBinding(ref, kind, f.definition)
}

func (f *Application) executionOperationAt(state *workflow.State, ref workflow.ExecutionRef) (workflow.ExecutionOperation, error) {
	attempt, execution, err := state.Execution(ref)
	if err != nil {
		return workflow.ExecutionOperation{}, err
	}
	return f.executionOperation(state, attempt, execution)
}

func (f *Application) ExecutionObservation(ref workflow.ExecutionRef, fact workflow.ExecutionObservation, caller host.Call) (workflow.Event, error) {
	snapshot, err := f.currentOrTerminalState()
	if err != nil {
		return workflow.Event{}, err
	}
	operation, err := f.executionOperationAt(snapshot.State, ref)
	if err != nil {
		return workflow.Event{}, err
	}
	if fact.Kind == workflow.ExecutionMessageAccepted || fact.Kind == workflow.ExecutionOperationError && fact.Operation == workflow.ExecutionSend {
		message, ok := snapshot.State.TaskMessages[fact.MessageID]
		_, issued := message.Delivery(ref)
		if !ok || !issued {
			return workflow.Event{}, fmt.Errorf("native message observation has no original issued recipient")
		}
		operation.Kind, operation.MessageID, operation.Message = workflow.ExecutionSend, message.ID, message.Text
	}
	if fact.Kind == workflow.ExecutionStopAccepted || fact.Kind == workflow.ExecutionOperationError && fact.Operation == workflow.ExecutionStop {
		intent, ok := snapshot.State.HostIntent(fact.ControlRequestID)
		if !ok || intent.Terminate == nil || intent.Terminate.Execution != ref {
			return workflow.Event{}, fmt.Errorf("native stop observation has no original issued control request")
		}
		operation.Kind, operation.ControlRequestID, operation.Reason = workflow.ExecutionStop, intent.ActionID, intent.Terminate.Reason
		operation.StopDelivery = snapshot.State.HostActionReceipts[intent.ActionID].StopDelivery
	}
	return f.verifyExecutionObservation(operation, fact, caller, snapshot.Revision)
}

func (f *Application) verifyExecutionObservation(operation workflow.ExecutionOperation, fact workflow.ExecutionObservation, caller host.Call, revision uint64) (workflow.Event, error) {
	if fact.StopNotSent {
		return workflow.Event{}, fmt.Errorf("undelivered stop requires verified transport evidence")
	}
	if f.dependencies.VerifyExecutionObservation == nil {
		return workflow.Event{}, fmt.Errorf("native execution verifier is unavailable")
	}
	fact, err := f.dependencies.VerifyExecutionObservation(operation, fact, caller)
	if err != nil {
		return workflow.Event{}, err
	}
	event, err := workflow.NewExecutionObservationEvent(fact)
	if err == nil && fact.IsCurrentRead() {
		event = event.WithExecutionRead(revision)
	}
	return event, err
}

func (f *Application) ObserveExecution(ctx context.Context, session Session, ref workflow.ExecutionRef, fact workflow.ExecutionObservation, caller host.Call) (AdvanceResult, error) {
	event, err := f.ExecutionObservation(ref, fact, caller)
	if err != nil {
		return AdvanceResult{}, err
	}
	return f.AdmitAndAdvance(ctx, session, event)
}

// WorkerExecution admits only the registered current execution to managed tools.
func (f *Application) WorkerExecution(ref workflow.ExecutionRef, caller host.Call) (workflow.ExecutionOperation, error) {
	if ref == (workflow.ExecutionRef{}) {
		return workflow.ExecutionOperation{}, ref.Validate()
	}
	snapshot, err := f.engine.Load()
	if err != nil {
		return workflow.ExecutionOperation{}, err
	}
	return f.workerExecution(snapshot.State, ref, caller)
}

func (f *Application) workerExecution(state *workflow.State, ref workflow.ExecutionRef, caller host.Call) (workflow.ExecutionOperation, error) {
	attempt, execution, err := registeredWorker(state, ref, caller)
	if err != nil {
		return workflow.ExecutionOperation{}, err
	}
	if _, err := state.WorkerExecutionIdentity(executionRef(state.RunID, attempt, execution), f.definition); err != nil {
		return workflow.ExecutionOperation{}, err
	}
	return f.executionOperation(state, attempt, execution)
}

func registeredWorker(state *workflow.State, ref workflow.ExecutionRef, caller host.Call) (workflow.Attempt, workflow.Execution, error) {
	check := func(handle workflow.NativeHandle) error {
		if handle.Empty() {
			return host.ErrUnregisteredWorkerExecution
		}
		native, err := host.ReadChildInvocation(handle.Provider, handle.Payload)
		if err != nil {
			return err
		}
		if native.Session == "" || native.Session != caller.Session || native.Provider != caller.Provider || caller.Parent != "" && native.Parent != caller.Parent {
			return fmt.Errorf("native caller differs from the registered worker")
		}
		return nil
	}
	if ref != (workflow.ExecutionRef{}) {
		attempt, execution, err := state.Execution(ref)
		if err == nil {
			err = check(execution.Reference)
		}
		return attempt, execution, err
	}
	var selected workflow.Attempt
	var worker workflow.Execution
	for _, attempt := range state.Attempts {
		for _, execution := range attempt.Executions {
			if execution.Reference.Provider != caller.Provider || check(execution.Reference) != nil {
				continue
			}
			if worker.ID != "" {
				return selected, worker, fmt.Errorf("native caller does not identify one registered worker execution")
			}
			selected, worker = attempt, execution
		}
	}
	if worker.ID == "" {
		return selected, worker, host.ErrUnregisteredWorkerExecution
	}
	return selected, worker, nil
}

// OriginalController matches a live call to the controlling session in the
// original run. Installation authority alone cannot receive native work.
func (f *Application) OriginalController(caller host.Call) bool {
	if caller.Session == "" || caller.Agent != "" || caller.ManagedChild {
		return false
	}
	snap, err := f.engine.Load()
	if err != nil {
		return false
	}
	owner, err := f.engine.ControllerState(snap.State)
	return err == nil && owner != nil && owner.OwnerSession == caller.Session && owner.RunProvider == caller.Provider
}

func (state nativeRunState) parentLink(parent string, workerLookup bool) parentRunLink {
	if state.State == nil {
		return parentRunLink{}
	}
	link := parentRunLink{state: state.State}
	link.direct = slices.ContainsFunc(controllers(state.State), func(controller ownerIdentity) bool { return controller.session == parent })
	if workerLookup {
		for _, attempt := range state.Attempts {
			for _, execution := range attempt.Executions {
				link.direct = link.direct || execution.Parent == parent
			}
		}
	}
	return link
}

// callingWorker opens the given run, or finds the caller's run in the projects.
// Only discovery snapshots need the selected reference checked again against
// the admitted run.
func (dependencies Dependencies) callingWorker(roots []string, runID string, caller host.Call) (ParentRun, workflow.ExecutionOperation, error) {
	if caller.Session == "" || caller.Provider == "" {
		return ParentRun{}, workflow.ExecutionOperation{}, fmt.Errorf("native caller has no registered worker execution identity")
	}
	var root string
	var selected workflow.ExecutionRef
	if runID != "" {
		root = roots[0]
	} else {
		for _, project := range roots {
			states, err := nativeRunStates(project, "")
			if err != nil {
				return ParentRun{}, workflow.ExecutionOperation{}, err
			}
			for _, state := range states {
				attempt, execution, err := registeredWorker(state.State, workflow.ExecutionRef{}, caller)
				if errors.Is(err, host.ErrUnregisteredWorkerExecution) {
					continue
				}
				if err != nil {
					return ParentRun{}, workflow.ExecutionOperation{}, err
				}
				if root != "" {
					return ParentRun{}, workflow.ExecutionOperation{}, fmt.Errorf("native caller does not identify one registered worker execution")
				}
				root, selected = project, executionRef(state.RunID, attempt, execution)
			}
		}
		if root == "" {
			return ParentRun{}, workflow.ExecutionOperation{}, host.ErrUnregisteredWorkerExecution
		}
		runID = selected.RunID
	}
	owner, snapshot, err := dependencies.open(root, runID, dependencies.ResolveInstallation)
	if err != nil {
		return ParentRun{}, workflow.ExecutionOperation{}, err
	}
	run := ParentRun{RunID: runID, Owner: owner, snapshot: snapshot}
	if snapshot.State == nil {
		return run, workflow.ExecutionOperation{}, host.ErrUnregisteredWorkerExecution
	}
	operation, err := owner.workerExecution(snapshot.State, selected, caller)
	return run, operation, err
}

type parentRunLink struct {
	direct bool
	state  *workflow.State
}

func parentControlsRun(id string, lookup func(string) (parentRunLink, error)) (bool, error) {
	link, err := lookup(id)
	seen := map[string]bool{}
	for err == nil && !link.direct && link.state != nil && link.state.SliceChild != nil && !seen[id] {
		seen[id] = true
		masterID := link.state.SliceChild.MasterRunID
		master, err := lookup(masterID)
		if err != nil {
			return false, err
		}
		if !link.state.ReleasedBy(master.state) {
			return false, nil
		}
		id, link = masterID, master
	}
	return link.direct, err
}

type ParentRun struct {
	snapshot workflow.Snapshot
	RunID    string
	Owner    *Application
	Err      error
}

// ParentRuns admits a selected run, or discovers all related runs and reports
// each candidate's admission separately so it cannot block its peers.
func (dependencies Dependencies) ParentRuns(root, parent, runID string) ([]ParentRun, error) {
	return dependencies.parentRuns(root, parent, runID, false)
}

func (dependencies Dependencies) parentRuns(root, parent, runID string, workerLookup bool) ([]ParentRun, error) {
	if parent == "" {
		return nil, fmt.Errorf("original controlling parent identity is unavailable")
	}
	opened := map[string]struct {
		ParentRun
		link parentRunLink
	}{}
	qualified := func(id string) (parentRunLink, error) {
		if result, ok := opened[id]; ok {
			return result.link, result.Err
		}
		owner, snapshot, err := dependencies.open(root, id, dependencies.ResolveInstallation)
		link := nativeRunState{State: snapshot.State}.parentLink(parent, workerLookup)
		opened[id] = struct {
			ParentRun
			link parentRunLink
		}{ParentRun{RunID: id, Owner: owner, Err: err, snapshot: snapshot}, link}
		return link, err
	}
	if runID != "" {
		link, err := qualified(runID)
		if err != nil {
			return nil, err
		}
		if link.direct {
			return []ParentRun{opened[runID].ParentRun}, nil
		}
		projected := func(id string) (parentRunLink, error) {
			if id == runID {
				return link, nil
			}
			if !validRunID(id) {
				return parentRunLink{}, nil
			}
			state, err := readNativeRunState(root, id)
			if err != nil {
				return parentRunLink{}, nil
			}
			return state.parentLink(parent, workerLookup), nil
		}
		if selected, _ := parentControlsRun(runID, projected); !selected {
			return nil, fmt.Errorf("run is not bound to the original calling parent")
		}
		selected, err := parentControlsRun(runID, qualified)
		if err != nil {
			return nil, err
		}
		if !selected {
			return nil, fmt.Errorf("run is not bound to the original calling parent")
		}
		return []ParentRun{opened[runID].ParentRun}, nil
	}

	states, err := nativeRunStates(root, "")
	if err != nil {
		return nil, err
	}
	projected := func(id string) (parentRunLink, error) { return states[id].parentLink(parent, workerLookup), nil }
	var result []ParentRun
	for _, id := range slices.Sorted(maps.Keys(states)) {
		if selected, _ := parentControlsRun(id, projected); !selected {
			continue
		}
		selected, err := parentControlsRun(id, qualified)
		if err != nil {
			result = append(result, ParentRun{RunID: id, Err: err})
		} else if selected {
			result = append(result, opened[id].ParentRun)
		}
	}
	return result, nil
}

type parentOperation struct {
	ParentRun
	Ref     workflow.ExecutionRef
	Locator string
}

func (dependencies Dependencies) parentOperations(roots []string, runID, parent string, bound ParentRun) ([]parentOperation, error) {
	var runs []ParentRun
	var failures []error
	if bound.Owner != nil {
		runs = []ParentRun{bound}
	} else {
		for _, root := range roots {
			owners, err := dependencies.parentRuns(root, parent, runID, true)
			if err != nil {
				failures = append(failures, err)
				continue
			}
			runs = append(runs, owners...)
		}
	}
	var operations []parentOperation
	for _, run := range runs {
		if run.Err != nil {
			failures = append(failures, run.Err)
			continue
		}
		for _, attempt := range run.snapshot.State.Attempts {
			if executionProvider(attempt) != host.Codex {
				continue
			}
			for _, execution := range attempt.Executions {
				if execution.Parent != parent || !IssuedExecutionPending(execution) {
					continue
				}
				operations = append(operations, parentOperation{ParentRun: run, Ref: executionRef(run.RunID, attempt, execution), Locator: execution.Locator})
			}
		}
	}
	return operations, errors.Join(failures...)
}

// A retired run has no live snapshot. Its terminal summary identifies the
// original invocation for late evidence and historical context.
func (dependencies Dependencies) openNativeRun(binding nativeWorkerBinding) (*Application, workflow.Snapshot, error) {
	f, snapshot, err := dependencies.open(binding.Root, binding.RunID, dependencies.ResolveInstallation)
	if err == nil && snapshot.State == nil {
		snapshot, err = f.currentOrTerminalState()
	}
	return f, snapshot, err
}

// ExecutionContext projects current business context without granting write access.
// Historical executions keep their original material for result archival.
func (dependencies Dependencies) ExecutionContext(directory string) (workflow.WorkerInput, error) {
	request, binding, err := readBoundNativeRequest(directory, true)
	if err != nil {
		return workflow.WorkerInput{}, err
	}
	f, snapshot, err := dependencies.openNativeRun(binding)
	if err != nil {
		return workflow.WorkerInput{}, err
	}
	invocation, err := f.verifyNativeWorkerInvocation(directory, request, binding, snapshot.State)
	if err != nil {
		return workflow.WorkerInput{}, err
	}
	input, _, err := f.workerContextFrom(invocation.state, invocation)
	return input, err
}

func (f *Application) workerContextFrom(state *workflow.State, invocation nativeWorkerInvocation) (workflow.WorkerInput, bool, error) {
	input, current := state.WorkerExecutionContext(invocation.binding.Execution, f.definition)
	if !current {
		return invocation.material.Input, false, nil
	}
	input, err := f.projectWorkerContext(state, input, invocation.material)
	return input, true, err
}

func (f *Application) projectWorkerContext(state *workflow.State, input workflow.WorkerInput, original worker.Material) (workflow.WorkerInput, error) {
	input, err := f.workerSourceContext(input, state)
	if err != nil {
		return workflow.WorkerInput{}, err
	}
	return f.currentWorkerMaterial(state, input, original)
}
