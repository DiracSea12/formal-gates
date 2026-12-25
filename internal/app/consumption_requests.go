package app

import (
	"cmp"
	"context"
	"errors"
	"maps"
	"slices"

	"formal-gates/internal/engine/workflow"
)

// servedRequest is one caller's request until its first boundary is returned.
type servedRequest struct {
	AdvanceRequest
	acceptance *workflow.Acceptance
	admitted   bool
	operations []workflow.ExecutionOperation
	responded  bool
	// receivesMaster makes an execution report wait for the master's next
	// response as a drive does.
	receivesMaster bool
	// checked records completed initial checks. Nil until the request
	// supplies the session for its input.
	checked map[string]bool
}

func (request *servedRequest) pending() bool {
	return request.Session.ResponsePending == nil || request.Session.ResponsePending()
}

func (request *servedRequest) driving() bool {
	return request.receivesMaster || request.AdvanceRequest.driving()
}

func (c *consumption) serve(request *servedRequest) {
	if request.driving() {
		request.Owner = c.primary
	}
	c.requests = append(c.requests, request)
}

// waitingDrives returns the callers that receive the master's next response.
func (c *consumption) waitingDrives() []*servedRequest {
	var drives []*servedRequest
	for _, request := range c.requests {
		if !request.responded && request.driving() && request.pending() {
			drives = append(drives, request)
		}
	}
	return drives
}

// The last native completion takes the master's next response when no drive
// in this tree can receive it. A slice still admits its own execution event.
func (c *consumption) lastExecutionReport() *servedRequest {
	if len(c.waitingDrives()) != 0 {
		return nil
	}
	for _, request := range c.requests {
		if request.responded || !request.endsExecution() || !request.pending() {
			continue
		}
		for id := range c.runs {
			for attempt, execution := range c.view(id).unblockedExecutions {
				if request.Session.matches(attempt.Choice.Provider, execution.Parent) {
					return nil
				}
			}
		}
		return request
	}
	return nil
}

func (c *consumption) transferToMaster(request *servedRequest) {
	request.Owner = c.primary
	request.checked = nil
	for _, run := range c.runs {
		c.enqueue(run.owner)
	}
}

const BoundaryBlocked = "BLOCKED"

func (run Run) decisionBoundary() string {
	switch {
	case run.Next.Kind == workflow.KindAsk || len(run.PendingAsks) != 0:
		return string(workflow.KindAsk)
	case len(run.ReviewVerifications) != 0 || run.Adjudication != nil || len(run.Review.UntoldRulings) != 0:
		return BoundaryBlocked
	}
	return ""
}

func (result AdvanceResult) includesCurrent(owner, id string) bool {
	return result.includesRun(owner, id) && !slices.Contains(result.Run.ReplacedChildRunIDs, id)
}

// ready decides when a drive can return. A run that goes on by itself keeps
// a request open after known failures, and so does an open interaction.
func (c *consumption) ready(request *servedRequest) bool {
	owner := request.Owner.runID
	run := c.view(owner)
	if run.driveSettled() || len(request.operations) != 0 {
		return true
	}
	unreported, waits := false, run.underway
	for id, scheduled := range c.runs {
		if !c.result.includesCurrent(owner, id) {
			continue
		}
		run := c.view(id)
		if run.decisionBoundary() != "" || c.result.InteractionErrors[id] != nil {
			return true
		}
		unreported = unreported || untold(run.Blocked, scheduled.reported)
		waits = waits || scheduled.interaction != nil
	}
	for key := range c.active {
		// A runner read collects an existing receipt. A parent observation
		// can wait on another session and must not hold a new failure.
		if key.kind == workflow.ExecutionObserve && key.parent == "" && c.result.includesCurrent(owner, key.ref.RunID) {
			return false
		}
	}
	return unreported || !waits
}

// untold reports whether told lacks one of the current notices.
func untold(notices, told map[string]string) bool {
	for source, notice := range notices {
		if told[source] != notice {
			return true
		}
	}
	return false
}

// UndisplayedDecisions is the outcome of an interaction whose host has yet to
// show the run's pending decisions.
type UndisplayedDecisions struct{ Cause error }

func (undisplayed UndisplayedDecisions) Error() string { return undisplayed.Cause.Error() }

func (undisplayed UndisplayedDecisions) Unwrap() error { return undisplayed.Cause }

// notices names what a run needs from its parent: what holds its work, what
// it lacks once it stops, and each pending decision.
func (c *consumption) notices(id string) map[string]string {
	run := c.view(id)
	notices := map[string]string{}
	maps.Copy(notices, run.Blocked)
	var undisplayed UndisplayedDecisions
	if errors.As(c.result.InteractionErrors[id], &undisplayed) && c.result.Failures[id] == nil {
		delete(notices, id)
	}
	for _, fact := range run.Stops() {
		notices[fact.Key] = fact.Value
	}
	for _, work := range run.WorkItems() {
		notices[work.Item] = work.Kind
	}
	return notices
}

// alreadyTold reports whether the parent has heard every notice of the runs
// of owner.
func (c *consumption) alreadyTold(owner string) bool {
	needed := false
	for id, scheduled := range c.runs {
		if !c.result.includesCurrent(owner, id) {
			continue
		}
		notices := c.notices(id)
		if untold(notices, scheduled.announced) {
			return false
		}
		needed = needed || len(notices) != 0
	}
	return needed
}

// Boundary names the returned snapshot for the caller, including the
// outstanding decisions of its current children.
func (result AdvanceResult) Boundary() string {
	run := result.Run
	if run.driveSettled() {
		return run.Status
	}
	decision := run.decisionBoundary()
	if decision == string(workflow.KindAsk) {
		return decision
	}
	if len(result.Blocked) != 0 || len(run.Blocked) != 0 {
		return BoundaryBlocked
	}
	for id, child := range result.Children {
		if slices.Contains(run.ReplacedChildRunIDs, id) {
			continue
		}
		if childDecision := child.decisionBoundary(); childDecision != "" {
			if childDecision == string(workflow.KindAsk) {
				return childDecision
			}
			decision = childDecision
		}
	}
	if decision != "" {
		return decision
	}
	if len(result.Operations) != 0 {
		return string(workflow.KindHostAction)
	}
	stopped := run.Next.Kind == workflow.KindOperator
	for _, intent := range run.AdapterIntents {
		stopped = stopped || intent.Terminate != nil
	}
	switch {
	case !stopped:
		return string(run.Next.Kind)
	case run.underway:
		return string(workflow.KindWait)
	}
	return BoundaryBlocked
}

// NeedsDrive reports whether the workflow goes on with the caller's next drive,
// without the user speaking first: the drive takes work back, opens a form, or
// waits for execution. work is what a drive hands out now, and opensForm says
// that one of the pending decisions has a window to open.
func (result AdvanceResult) NeedsDrive(work []string, opensForm bool) bool {
	switch {
	case result.Run.driveSettled():
		return false
	case opensForm:
		return true
	case len(work) != 0:
		return slices.ContainsFunc(work, func(kind string) bool { return kind != WorkDecision })
	}
	switch result.Boundary() {
	case string(workflow.KindAsk):
		return false
	case BoundaryBlocked:
		// What is blocked was reported. A drive still waits for the rest.
		return hasExecution(result.Run.unblockedExecutions) || slices.ContainsFunc(slices.Collect(maps.Values(result.Children)), func(child Run) bool {
			return hasExecution(child.unblockedExecutions)
		})
	}
	return true
}

// continues reports whether the workflow goes on without its caller.
func (result AdvanceResult) continues() bool {
	boundary := result.Boundary()
	return boundary == string(workflow.KindHostAction) || boundary == string(workflow.KindWait)
}

// An issued start, stop or message cannot wait for input. Observations can
// travel with the result of the caller's own interaction.
func (request *servedRequest) claimResponse(c *consumption) bool {
	urgent := slices.ContainsFunc(request.operations, func(operation workflow.ExecutionOperation) bool {
		return operation.Kind != workflow.ExecutionObserve
	})
	if request.driving() && !urgent {
		if request.checked == nil {
			return false
		}
		for id, run := range c.runs {
			if run.interaction == nil || !c.result.includesCurrent(request.Owner.runID, id) {
				continue
			}
			if !request.checked[id] || run.interaction.held.Load() || c.view(id).decisionBoundary() != "" {
				return false
			}
		}
		if !c.ready(request) {
			return false
		}
	}
	request.responded = true
	return true
}

// Only the original input must wait for its own run. Other interactions
// have captured their sessions and keep them until they settle.
func (c *consumption) activateRequests() map[string]*servedRequest {
	serving := map[string]*servedRequest{}
	for _, request := range c.requests {
		target := cmp.Or(request.Session.InteractionRun, request.Owner.runID)
		if request.checked != nil || request.Session.ObserveOnly || serving[target] != nil || c.run(target).interaction != nil {
			continue
		}
		request.checked = make(map[string]bool)
		session := request.Session
		session.ReceiveOperations, session.Respond = nil, nil
		for id, run := range c.runs {
			if serving[id] == nil && c.result.includesCurrent(request.Owner.runID, id) {
				run.session = &session
				serving[id] = request
			}
		}
		if request.responded {
			c.queue = append(c.queue, request.Owner)
		}
	}
	return serving
}

// receive admits a caller's original input. Rejected input and an observer's
// replay are answered at once; other requests join the consumption.
func (c *consumption) receive(input AdvanceRequest) {
	if owner := c.run(input.Owner.runID).owner; owner != nil {
		input.Owner = owner
	}
	owner := input.Owner
	if !input.Session.ObserveOnly && len(input.Events) == 0 {
		c.renewObservations(input)
	}
	accepted, run, changed, inputErr := c.admit(owner, input.Events)
	if run.RunID != "" {
		c.setView(owner.runID, run)
	}
	request := &servedRequest{AdvanceRequest: input, acceptance: accepted, admitted: changed}
	if inputErr != nil || input.Session.ObserveOnly && len(input.Events) != 0 && !changed {
		c.projectBlocked()
		published, copyErr := c.publish(request)
		input.Session.Respond(published, errors.Join(inputErr, copyErr))
		return
	}
	c.serve(request)
	scope := input.ConsumerRunID()
	for id, target := range c.runs {
		if c.result.includesRun(scope, id) {
			c.enqueue(target.owner)
		}
	}
	c.enqueue(c.primary)
}

// renewObservations forgets the settled reads and stops that the caller's
// session can issue again.
func (c *consumption) renewObservations(input AdvanceRequest) {
	for key, receipt := range c.observed {
		refresh := key.kind == workflow.ExecutionStop || key.kind == workflow.ExecutionObserve &&
			(input.Session.RefreshObservations || slices.Contains(input.Session.WakeExecutions, key.ref)) &&
			(receipt.performed || input.Session.nativeReceiver(key.kind, key.provider, key.parent))
		if refresh && !c.active[key] && c.result.includesRun(input.ConsumerRunID(), key.ref.RunID) {
			delete(c.observed, key)
		}
	}
}

// respond answers the requests that reached a boundary. What stops a run is
// in the answer's result and never the error of the call it answers. An
// answered request stays only until its session has served its run; an
// observer's ends with its answer.
func (c *consumption) respond() {
	drives := c.waitingDrives()
	c.requests = slices.DeleteFunc(c.requests, func(request *servedRequest) bool {
		if request.responded {
			return request.checked != nil
		}
		id := request.Owner.runID
		if !request.claimResponse(c) {
			return false
		}
		published, err := c.publish(request)
		driving := request.driving() && request.pending()
		published.Silent = request.Session.ClaimOnly && (published.continues() || !driving && c.alreadyTold(id) ||
			slices.ContainsFunc(drives, func(drive *servedRequest) bool { return drive != request }))
		for runID, run := range c.runs {
			if !c.result.includesCurrent(id, runID) {
				continue
			}
			if driving {
				run.reported = c.view(runID).Blocked
			}
			if !published.continues() && (driving || request.Session.ClaimOnly && !request.Session.ObserveOnly && !published.Silent) {
				if run.announced == nil {
					run.announced = map[string]string{}
				}
				maps.Copy(run.announced, c.notices(runID))
			}
		}
		request.Session.Respond(published, err)
		request.operations = nil
		request.Session.ReceiveOperations = nil
		return request.checked != nil || request.Session.ObserveOnly
	})
}

// A reopened terminal parent has no child advancement to populate its
// snapshot. Include established children that the consumer has not read.
func (c *consumption) readArchivedChildren(owner *Application) error {
	run := c.view(owner.runID)
	if !run.terminal() {
		return nil
	}
	run.SliceChildren = maps.Clone(run.SliceChildren)
	maps.DeleteFunc(run.SliceChildren, func(_ string, id string) bool {
		return c.view(id).RunID != ""
	})
	if len(run.SliceChildren) == 0 {
		return nil
	}
	current, err := owner.controlRunsFrom(run, true)
	if err != nil {
		return err
	}
	for _, child := range current[1:] {
		c.setView(child.run.RunID, child.run)
	}
	return nil
}

// publish projects the current result for one caller's run and input.
func (c *consumption) publish(request *servedRequest) (AdvanceResult, error) {
	childrenErr := c.readArchivedChildren(request.Owner)
	published, err := c.result.snapshotFor(request.Owner.runID)
	published.Acceptance, published.Admitted = request.acceptance, request.admitted
	published.Operations = request.operations
	if err != nil || childrenErr != nil {
		return published, errors.Join(childrenErr, err)
	}
	return published, nil
}

// finishRepair installs a completed primary run's repair once nothing is
// pending, then offers its continuation to the waiting callers in order.
func (c *consumption) finishRepair() {
	if c.pending != 0 || !c.result.Run.terminal() {
		return
	}
	var receivers []func(context.Context, *RepairBinding, AdvanceResult) (bool, error)
	for _, request := range c.requests {
		if !request.responded && request.Owner == c.primary && request.Session.ResumeRepair != nil {
			receivers = append(receivers, request.Session.ResumeRepair)
		}
	}
	if c.session.ResumeRepair != nil {
		receivers = append(receivers, c.session.ResumeRepair)
	}
	var resume func(*RepairBinding) error
	if len(receivers) != 0 {
		resume = func(binding *RepairBinding) error {
			var failures []error
			for _, receive := range receivers {
				received, err := receive(c.ctx, binding, c.result)
				if received {
					return err
				}
				failures = append(failures, err)
			}
			return errors.Join(failures...)
		}
	}
	if err := c.primary.finishRepair(c.ctx, c.result.Run, c.checkShell, resume); err != nil {
		c.failures[failureKey{c.primary.runID, c.primary.runID}] = err
		c.projectBlocked()
	}
}
