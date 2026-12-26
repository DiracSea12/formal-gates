package app

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"time"

	"formal-gates/internal/engine/workflow"
	"formal-gates/internal/host"
)

// operationKey identifies one issue of a native operation to its receiver.
type operationKey struct {
	ref              workflow.ExecutionRef
	kind             workflow.ExecutionOperationKind
	message          string
	control          string
	provider, parent string
}

func keyFor(operation workflow.ExecutionOperation) operationKey {
	key := operationKey{ref: operation.Ref, kind: operation.Kind, message: operation.MessageID}
	if operation.Kind == workflow.ExecutionStop {
		key.control = operation.ControlRequestID
	}
	if operation.Kind == workflow.ExecutionObserve || operation.Kind == workflow.ExecutionStart {
		key.provider, key.parent = operation.Provider, operation.Parent
	}
	return key
}

// source names the operation's own request in the blocked projection.
func (key operationKey) source() string {
	if key.control != "" {
		return key.control
	}
	if key.message != "" {
		return key.message
	}
	return key.ref.ExecutionID
}

// observedOperation records an issued operation. Performed ones ran in this
// process, and a recheck limits how long a deferred start stays issued.
type observedOperation struct {
	performed bool
	recheck   time.Time
}

type parentWake struct {
	requirement NativeStartRequirement
	recheck     time.Time
}

// runDispatch is the state behind the operations prepared for one run.
type runDispatch struct {
	owner   *Application
	session Session
	// receiver is the waiting request whose session receives the operations.
	receiver *servedRequest
	// blocked collects the reasons of this dispatch.
	blocked    map[string]error
	deferred   map[workflow.ExecutionRef]bool
	controller NativeStartRequirement
	revision   uint64
}

// operationRoute is the way one operation reaches its execution. A route that
// neither performs nor delivers hands the operation to the session's receiver.
type operationRoute struct {
	// controllerChild routes reach a child of the original controlling session.
	controllerChild bool
	// perform returns the native reply for the consumer to admit.
	perform func(context.Context, workflow.ExecutionOperation) (workflow.ExecutionObservation, error)
	// deliver admits each native reply itself, even after the observer leaves.
	deliver func(context.Context, workflow.ExecutionOperation, func(workflow.ExecutionObservation) error) error
}

// route selects the controlling session for its own children, the managed
// parent's turn for messages and stops to its children, and otherwise the
// execution runner.
func (dispatch runDispatch) route(operation workflow.ExecutionOperation) (operationRoute, error) {
	dependencies := dispatch.owner.dependencies
	runner := operationRoute{perform: dependencies.PerformExecution}
	if operation.Parent == "" {
		return runner, nil
	}
	if host.ControllerChild(dispatch.controller.Provider, operation.Provider) {
		return operationRoute{controllerChild: true, perform: dispatch.session.Perform}, nil
	}
	managed := operation.Kind == workflow.ExecutionSend || operation.Kind == workflow.ExecutionStop
	if dependencies.PerformExecution == nil || managed && dependencies.DeliverExecution == nil {
		return operationRoute{}, fmt.Errorf("HOST_SUBAGENT_UNAVAILABLE: the original %s execution parent is unavailable", operation.Provider)
	}
	if managed {
		return operationRoute{deliver: dependencies.DeliverExecution}, nil
	}
	return runner, nil
}

func (dispatch runDispatch) startRequirement(operation workflow.ExecutionOperation) NativeStartRequirement {
	return NativeStartRequirement{Root: dispatch.owner.root, RunID: dispatch.owner.runID, Provider: operation.Provider, Parent: operation.Parent}
}

// receivingSession selects the session that can receive the run's operations.
func (c *consumption) receivingSession(owner *Application) (Session, *servedRequest) {
	session := c.sessionOf(c.run(owner.runID))
	if session.Perform != nil {
		return session, nil
	}
	// A fresh pull from the parent must reach the worker even while a drive waits.
	for _, request := range slices.Backward(c.requests) {
		receives := request.Session.ReceiveOperations != nil || request.Session.Perform != nil
		if request.responded || request.Session.ObserveOnly || !receives || !c.result.includesRun(request.Owner.runID, owner.runID) {
			continue
		}
		session = request.Session
		// Claim-time refusal withdraws the operation receiver, not its interaction.
		if receive := session.ReceiveOperations; receive != nil {
			session.ReceiveOperations = func() bool {
				if request.Session.ReceiveOperations == nil {
					return false
				}
				if receive() {
					return true
				}
				request.Session.ReceiveOperations = nil
				return false
			}
		}
		return session, request
	}
	return session, nil
}

// dispatchRun prepares the run's available work and issues each operation once.
func (c *consumption) dispatchRun(owner *Application) {
	session, receiver := c.receivingSession(owner)
	if session.ObserveOnly {
		return
	}
	operations, blocked, deferred, controller := owner.prepareExecutions(c.ctx, session, c.sending())
	if receiver != nil && session.ReceiveOperations != nil && receiver.Session.ReceiveOperations == nil {
		c.queue = append(c.queue, owner)
	}
	c.run(owner.runID).blocked = blocked
	prepared, err := owner.Show()
	if err != nil {
		key := failureKey{owner.runID, owner.runID}
		c.failures[key] = errors.Join(c.failures[key], err)
	} else {
		c.setView(owner.runID, prepared)
	}
	dispatch := runDispatch{owner: owner, session: session, receiver: receiver, blocked: blocked, deferred: deferred, controller: controller, revision: prepared.Revision}
	for _, operation := range operations {
		c.dispatchOperation(dispatch, operation)
	}
	// Another consumer can end the run meanwhile. That leaves nothing to issue,
	// and the refused claims are no fault of the run.
	if _, err := owner.engine.Load(); isMissingEngineState(err) {
		c.run(owner.runID).blocked = nil
		if ended, err := owner.Show(); err == nil {
			c.setView(owner.runID, ended)
		}
		return
	}
	c.wakeParent(dispatch)
}

func (c *consumption) dispatchOperation(dispatch runDispatch, operation workflow.ExecutionOperation) {
	route, err := dispatch.route(operation)
	if err != nil {
		dispatch.blocked[operation.Ref.ExecutionID] = err
		return
	}
	if operation.Kind == workflow.ExecutionObserve && dispatch.deferred[operation.Ref] && !c.claimDeferredStart(dispatch, route, &operation) {
		return
	}
	if operation.Kind == workflow.ExecutionObserve && c.active[operationKey{ref: operation.Ref, kind: workflow.ExecutionStart, provider: operation.Provider, parent: operation.Parent}] {
		return
	}
	key := keyFor(operation)
	if c.issued(key) {
		return
	}
	if route.controllerChild && !dispatch.session.nativeReceiver(operation.Kind, operation.Provider, operation.Parent) {
		dispatch.blocked[operation.Ref.ExecutionID] = unavailableNativeParent(dispatch.startRequirement(operation))
		return
	}
	// Managed parents check liveness when they take the turn. A missing
	// child identity must still leave the stop unclaimed.
	if operation.Kind == workflow.ExecutionStop && (route.controllerChild && dispatch.session.Caller.Provider != "" || route.deliver != nil && operation.Reference.Empty()) {
		active, err := originalStopTargetActive(operation)
		if err != nil {
			dispatch.blocked[operation.ControlRequestID] = err
		}
		if err != nil || !active {
			return
		}
	}
	performed := route.perform != nil || route.deliver != nil
	// Only a command cell needs a drive to take over observation. Other
	// parents report through their hooks and pull observations themselves.
	if !performed && operation.Kind == workflow.ExecutionObserve && dispatch.receiver != nil && dispatch.receiver.driving() {
		source, _ := host.Lookup(operation.Provider)
		if source.CommandCell == nil {
			return
		}
	}
	if !performed && operation.Parent != "" && operation.Kind != workflow.ExecutionSend && !dispatch.session.receiveOperations() {
		return
	}
	if operation.Kind == workflow.ExecutionStop {
		delivery, err := dispatch.owner.claimExecutionStop(operation)
		if err != nil {
			dispatch.blocked[operation.ControlRequestID] = err
		}
		if err != nil || delivery == 0 {
			return
		}
		operation.StopDelivery = delivery
	}
	c.observed[key] = observedOperation{performed: performed}
	switch {
	case performed:
		c.perform(dispatch, route, operation)
	case dispatch.receiver != nil:
		dispatch.receiver.operations = append(dispatch.receiver.operations, operation)
	default:
		c.result.Operations = append(c.result.Operations, operation)
	}
}

// sending names the executions that a message is on its way to.
func (c *consumption) sending() map[workflow.ExecutionRef]bool {
	recipients := map[workflow.ExecutionRef]bool{}
	for key := range c.active {
		if key.kind == workflow.ExecutionSend {
			recipients[key.ref] = true
		}
	}
	return recipients
}

func (c *consumption) issued(key operationKey) bool {
	_, delivered := c.observed[key]
	return delivered || c.active[key]
}

// claimDeferredStart turns the observation of a refused start into its next
// claimed delivery. It reports false while the start cannot be issued again.
func (c *consumption) claimDeferredStart(dispatch runDispatch, route operationRoute, operation *workflow.ExecutionOperation) bool {
	if dispatch.blocked[operation.Material.ActionID] != nil {
		return false
	}
	operation.Kind = workflow.ExecutionStart
	if c.issued(keyFor(*operation)) || c.ctx.Err() != nil {
		return false
	}
	if route.controllerChild {
		if !dispatch.session.nativeReceiver(operation.Kind, operation.Provider, operation.Parent) {
			return false
		}
		if err := dispatch.session.nativeStartReady(dispatch.startRequirement(*operation)); err != nil {
			dispatch.blocked[operation.Ref.ExecutionID] = err
			return false
		}
		if !dispatch.session.receiveOperations() {
			return false
		}
	}
	delivery, err := dispatch.owner.claimDeferredStart(*operation)
	if err != nil {
		dispatch.blocked[operation.Ref.ExecutionID] = err
	}
	if delivery == 0 {
		return false
	}
	operation.StartDelivery = delivery
	delete(dispatch.blocked, operation.Ref.ExecutionID)
	return true
}

// perform runs the operation on its route and settles it on the consumer.
func (c *consumption) perform(dispatch runDispatch, route operationRoute, operation workflow.ExecutionOperation) {
	owner := dispatch.owner
	c.pending++
	c.active[keyFor(operation)] = true
	c.start(func() {
		if route.deliver != nil {
			err := route.deliver(c.ctx, operation, func(fact workflow.ExecutionObservation) error {
				return owner.acceptDelivery(operation, fact)
			})
			c.complete(func() { c.settleDelivery(owner, operation, err) })
			return
		}
		fact, err := route.perform(c.ctx, operation)
		c.complete(func() { c.settleReply(owner, operation, fact, dispatch.revision, err) })
	})
}

// settleDelivery ends an operation whose replies its managed parent admitted.
func (c *consumption) settleDelivery(owner *Application, operation workflow.ExecutionOperation, err error) {
	delete(c.active, keyFor(operation))
	c.recordOutcome(owner, operation, err)
}

// settleReply admits the native reply that a performed operation returned.
func (c *consumption) settleReply(owner *Application, operation workflow.ExecutionOperation, fact workflow.ExecutionObservation, readRevision uint64, err error) {
	delete(c.active, keyFor(operation))
	if err == nil {
		err = c.admitReply(owner, operation, fact, readRevision)
	}
	c.recordOutcome(owner, operation, err)
}

func (c *consumption) admitReply(owner *Application, operation workflow.ExecutionOperation, fact workflow.ExecutionObservation, readRevision uint64) error {
	event, err := executionReply(operation, fact)
	if err != nil {
		return err
	}
	if operation.Kind == workflow.ExecutionObserve {
		event = event.WithExecutionRead(readRevision)
	}
	_, _, _, err = c.admitEvent(owner, event, &operation)
	if err != nil && owner.stopReplyAlreadySettled(operation, *event.Execution, err) {
		return nil
	}
	return err
}

// recordOutcome keeps an operation's failure, or advances its run again.
func (c *consumption) recordOutcome(owner *Application, operation workflow.ExecutionOperation, err error) {
	if err != nil {
		c.nativeFailures[keyFor(operation)] = err.Error()
		return
	}
	delete(c.nativeFailures, keyFor(operation))
	c.requeue(owner)
}

// wakeParent asks the serving connection once for the advancing parent's live
// authority while the run's starts wait for it.
func (c *consumption) wakeParent(dispatch runDispatch) {
	run := c.run(dispatch.owner.runID)
	for id, prior := range run.woken {
		var waiting NativeStartRequirement
		if !errors.As(dispatch.blocked[id], &waiting) || waiting != prior.requirement {
			delete(run.woken, id)
		}
	}
	wake, controller := dispatch.session.WakeParent, dispatch.controller
	if !c.session.Subscribe || wake == nil || c.ctx.Err() != nil {
		return
	}
	var starts []string
	now := time.Now()
	for id, err := range dispatch.blocked {
		var waiting NativeStartRequirement
		prior := run.woken[id]
		if errors.As(err, &waiting) && waiting == controller &&
			(prior.requirement != waiting || !prior.recheck.IsZero() && !now.Before(prior.recheck)) {
			starts = append(starts, id)
		}
	}
	if len(starts) == 0 {
		return
	}
	if run.woken == nil {
		run.woken = map[string]parentWake{}
	}
	for _, id := range starts {
		run.woken[id] = parentWake{requirement: controller}
	}
	c.pending++
	c.start(func() {
		err := wake(c.ctx, controller)
		c.complete(func() { c.settleWake(run, controller, starts, err) })
	})
}

// settleWake schedules another wake for the starts of a failed one.
func (c *consumption) settleWake(run *consumedRun, requirement NativeStartRequirement, starts []string, err error) {
	if err == nil {
		return
	}
	recheck := time.Now().Add(DeferredStartRecheck)
	for _, id := range starts {
		if run.woken[id].requirement == requirement {
			run.woken[id] = parentWake{requirement: requirement, recheck: recheck}
		}
	}
}
