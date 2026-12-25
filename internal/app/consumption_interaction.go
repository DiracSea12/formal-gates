package app

import (
	"context"
	"errors"
	"sync/atomic"
)

type interactionContextKey struct{}

type nativeInteraction struct {
	cancel  context.CancelFunc
	held    atomic.Bool
	command atomic.Bool
}

// BindNativeCommandCancellation connects one persisted native command to the
// consuming run's existing interaction lifetime.
func BindNativeCommandCancellation(ctx context.Context) {
	if interaction, ok := ctx.Value(interactionContextKey{}).(*nativeInteraction); ok {
		interaction.command.Store(true)
	}
}

func (c *consumption) prepareInteractions(serving map[string]*servedRequest, polled bool) []func() {
	var drives []*servedRequest
	for _, caller := range c.requests {
		if caller.checked != nil && !caller.responded && caller.driving() && caller.pending() {
			drives = append(drives, caller)
		}
	}
	var interactions []func()
	for id, run := range c.runs {
		if run.owner == nil || run.interaction != nil {
			continue
		}
		view := c.view(id)
		session := c.sessionOf(run)
		request := serving[id]
		if len(drives) != 0 && c.result.includesCurrent(c.primary.runID, id) {
			request, session = interactionCaller(view, request, session, drives)
		}
		if session.Interact == nil {
			continue
		}
		if c.needsInteraction(run, view, request, session, polled) {
			interactions = append(interactions, c.prepareInteraction(run, view, session, drives))
		} else {
			for _, caller := range drives {
				caller.checked[id] = true
			}
		}
	}
	return interactions
}

// A request arriving during a check still needs its first turn. A new
// decision can use any waiting drive unless it has its own targeted input.
func interactionCaller(view Run, request *servedRequest, session Session, drives []*servedRequest) (*servedRequest, Session) {
	if request != nil && request.Session.InteractionRun == view.RunID {
		return request, request.Session
	}
	if request == nil {
		for _, caller := range drives {
			if !caller.checked[view.RunID] {
				return caller, caller.Session
			}
		}
	}
	if view.decisionBoundary() != "" {
		session = drives[len(drives)-1].Session
	}
	return request, session
}

func (c *consumption) needsInteraction(run *consumedRun, view Run, request *servedRequest, session Session, polled bool) bool {
	// A live slice checkpoint can still interact until its master archives it.
	if view.RunID == "" || view.terminal() || view.Status == "SLICE_READY" && view.Termination != nil {
		return false
	}
	if polled && !view.driveSettled() {
		input := session.InteractionInput
		if view.awaitingCommandReceipt || input != nil && c.files.changed(input(run.owner.root, view.RunID)) {
			return true
		}
	}
	if c.result.InteractionErrors[view.RunID] == nil {
		// A worker can still ask a question while its operation channel is blocked.
		return request != nil || run.asked != view.Revision || polled && hasExecution(view.liveExecutions)
	}
	// Execution updates can replace their own diagnostics, but an unresolved
	// decision keeps its result until delivery or new input.
	hasEvents := request != nil && len(request.Events) != 0
	if len(run.asks) == 0 && (run.asked != view.Revision || hasEvents) {
		return true
	}
	if request == nil {
		return false
	}
	_, delivered := run.reported[view.RunID]
	target := request.Session.InteractionRun
	return target != "" && c.result.includesCurrent(target, view.RunID) || delivered && (request.driving() || hasEvents)
}

func (c *consumption) prepareInteraction(run *consumedRun, view Run, session Session, waiting []*servedRequest) func() {
	owner := run.owner
	// The interaction reads the run's input when it starts and records its own
	// replies there while it runs. Taking the baseline at both ends leaves only
	// input that arrives between interactions to wake the run again.
	var input []string
	if c.session.Subscribe && session.InteractionInput != nil {
		input = []string{session.InteractionInput(owner.root, owner.runID)}
		c.files.changed(input...)
	}
	delete(c.result.InteractionErrors, owner.runID)
	ctx, cancel := context.WithCancel(c.ctx)
	interaction := &nativeInteraction{cancel: cancel}
	run.interaction = interaction
	ctx = context.WithValue(ctx, interactionContextKey{}, interaction)
	run.asked, run.asks = view.Revision, nil
	for _, ask := range view.PendingAsks {
		run.asks = append(run.asks, ask.RequestID)
	}
	c.pending++
	return func() {
		hold := func() { interaction.held.Store(true) }
		changed, err := session.Interact(ctx, owner, view, hold)
		c.complete(func() {
			c.files.changed(input...)
			for _, caller := range waiting {
				caller.checked[owner.runID] = true
			}
			c.settleInteraction(owner, changed, err)
		})
	}
}

func (c *consumption) settleInteraction(owner *Application, changed bool, err error) {
	run := c.run(owner.runID)
	run.interaction.cancel()
	run.interaction = nil
	if errors.Is(err, context.Canceled) && c.ctx.Err() == nil {
		err = nil
	}
	if err != nil {
		// Identical results from successive interactions each need delivery.
		delete(run.reported, owner.runID)
		c.result.InteractionErrors[owner.runID] = err
	}
	if err != nil || run.asked != c.view(owner.runID).Revision {
		c.queue = append(c.queue, owner)
	}
	if changed {
		c.requeue(owner)
	}
}
