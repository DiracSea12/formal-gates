package app

import (
	"context"
	"errors"
	"maps"
	"slices"
	"sync"
	"time"

	"formal-gates/internal/engine/workflow"
)

// consumption is the state of one AdmitAndAdvance call. Only the consuming
// goroutine touches it; issued work reports back through complete.
type consumption struct {
	ctx     context.Context
	primary *Application
	session Session
	result  AdvanceResult
	// checkShell judges the single grant of the initiating shell, which covers
	// this consumer, its children and any repair installation. Reading retired
	// evidence needs none.
	checkShell func() error

	runs     map[string]*consumedRun
	queue    []*Application
	requests []*servedRequest

	observed       map[operationKey]observedOperation
	active         map[operationKey]bool
	nativeFailures map[operationKey]string
	failures       map[failureKey]error

	// completed carries the settlement of each issued step, and pending counts
	// the settlements still to run.
	completed chan func()
	pending   int
	// steps are the goroutines that perform the issued steps.
	steps sync.WaitGroup

	files                            subscriptionFiles
	settingsFiles, installationFiles []string
	changes                          <-chan time.Time
}

// consumedRun is the scheduling state of one run within a consumption.
type consumedRun struct {
	// owner is nil while another consumer owns the run.
	owner *Application
	// session belongs to the latest request serving this run. Nil uses the consumer's own.
	session *Session
	// controlled marks a child that its parent asked this consumer to advance.
	controlled bool
	files      []string
	retryAt    time.Time
	// blocked holds the reasons left by the latest dispatch.
	blocked map[string]error
	// reported holds the reasons carried by the last returned drive, and
	// announced the current notices that any reply has told the parent. A
	// script may pass its reply on as a mere request to drive, so an announced
	// notice is still news to a drive.
	reported, announced map[string]string

	woken map[string]parentWake
	// asked is the revision that the latest interaction presented, and asks
	// are the request IDs pending at that revision.
	asked       uint64
	asks        []string
	interaction *nativeInteraction
	// exited holds the ended checks that have woken the run.
	exited map[string]bool
}

type failureKey struct{ run, source string }

// AdmitAndAdvance is the common input and advancement path for foreground
// commands, original native callbacks, and detached job completion. Its error
// belongs to the call: input that was not admitted, or a caller that cannot
// advance the run. What stops the run itself is in the result's Failures.
func (f *Application) AdmitAndAdvance(ctx context.Context, session Session, events ...workflow.Event) (AdvanceResult, error) {
	input := AdvanceRequest{Owner: f, Session: session, Events: events}
	if id := input.ConsumerRunID(); id != f.runID {
		parent, _, err := f.openRelated(id)
		if err != nil {
			return AdvanceResult{}, err
		}
		f = parent
	}
	ctx, cancel := context.WithCancel(ctx)
	c := &consumption{
		ctx:            ctx,
		primary:        f,
		session:        session,
		result:         AdvanceResult{InteractionErrors: map[string]error{}, Children: map[string]Run{}, Blocked: map[string]string{}},
		checkShell:     sync.OnceValue(func() error { return f.ConfinedShell(session.Caller) }),
		runs:           map[string]*consumedRun{f.runID: {owner: f}},
		queue:          []*Application{f},
		observed:       map[operationKey]observedOperation{},
		active:         map[operationKey]bool{},
		nativeFailures: map[operationKey]string{},
		failures:       map[failureKey]error{},
		completed:      make(chan func()),
		files:          subscriptionFiles{},
	}
	err := c.consume(input)
	// An unfinished step can still write to the run. Its owner may stop serving
	// or delete the run next, so no step outlives this call.
	cancel()
	c.steps.Wait()
	c.projectBlocked()
	var causes []error
	for _, id := range slices.Sorted(maps.Keys(c.result.Failures)) {
		if c.run(id).controlled {
			causes = append(causes, c.result.Failures[id])
		}
	}
	c.result.childControlError = errors.Join(causes...)
	return c.result, err
}

func (c *consumption) consume(input AdvanceRequest) (err error) {
	accepted, view, changed, err := c.admit(input.Owner, input.Events)
	c.result.Acceptance, c.result.Admitted = accepted, changed
	if err != nil || input.Session.ObserveOnly && len(input.Events) != 0 && !changed {
		c.result.Run = view
		return err
	}
	c.setView(input.Owner.runID, view)
	c.session.Subscribe = input.Session.Subscribe || input.Session.Respond != nil
	if c.session.Subscribe {
		ticker := time.NewTicker(250 * time.Millisecond)
		defer ticker.Stop()
		c.watchInputs(ticker.C)
	}
	if c.session.Respond != nil {
		c.serve(&servedRequest{AdvanceRequest: input, acceptance: accepted, admitted: changed, checked: make(map[string]bool)})
		c.session.ReceiveOperations, c.session.Respond, c.session.ResumeRepair, c.session.ReportDuties = nil, nil, nil, nil
	}
	defer func() { c.close(err) }()
	var polled bool
	for {
		serving := c.activateRequests()
		if err := c.advanceQueue(); err != nil {
			return err
		}
		if report := c.lastExecutionReport(); report != nil {
			report.receivesMaster = true
			if report.Owner != c.primary {
				c.transferToMaster(report)
				continue
			}
		}
		interactions := c.prepareInteractions(serving, polled)
		c.projectBlocked()
		c.finishRepair()
		if err := c.ctx.Err(); err != nil {
			return err
		}
		// Register checks before responding, but let an interaction see only
		// callers that can still receive its result after immediate replies.
		c.respond()
		for _, interact := range interactions {
			c.start(interact)
		}
		if c.finished(input.Session) {
			return c.finishStarts()
		}
		if polled, err = c.wait(); err != nil {
			return err
		}
	}
}

// A connection owns its runs until settlement. A standalone caller owns
// only its reply. Internal synchronous calls drain the steps they issued.
func (c *consumption) finished(session Session) bool {
	switch {
	case session.Subscribe:
		return c.result.Run.driveSettled() && c.pending == 0
	case session.Respond != nil:
		return len(c.requests) == 0
	default:
		return c.pending == 0
	}
}

// finishStarts waits for the executions this call is starting. A caller that was
// answered with a pending decision may not advance the run again for long.
func (c *consumption) finishStarts() error {
	starting := func(key operationKey) bool { return key.kind == workflow.ExecutionStart }
	for slices.ContainsFunc(slices.Collect(maps.Keys(c.active)), starting) {
		if _, err := c.wait(); err != nil {
			return err
		}
	}
	return nil
}

// close ends outstanding interactions and answers every remaining request.
func (c *consumption) close(err error) {
	for _, run := range c.runs {
		if run.interaction != nil {
			run.interaction.cancel()
		}
	}
	for _, request := range c.requests {
		if request.responded {
			continue
		}
		published, copyErr := c.publish(request)
		request.Session.Respond(published, errors.Join(err, copyErr))
	}
}

// wait consumes one settlement, caller request, or external change and
// reports whether this cycle should also check for external interaction input.
func (c *consumption) wait() (bool, error) {
	if c.session.Subscribe {
		c.result.Operations = nil
	}
	select {
	case settle := <-c.completed:
		c.pending--
		settle()
	case input := <-c.session.Requests:
		c.receive(input)
	case now := <-c.changes:
		c.pollChanges(now)
		return true, nil
	case <-c.ctx.Done():
		return false, c.ctx.Err()
	}
	return false, nil
}

// start performs one issued step beside the consuming goroutine.
func (c *consumption) start(step func()) {
	c.steps.Add(1)
	go func() {
		defer c.steps.Done()
		step()
	}()
}

// complete returns an issued step's settlement to the consuming goroutine.
func (c *consumption) complete(settle func()) {
	select {
	case c.completed <- settle:
	case <-c.ctx.Done():
	}
}

// run returns the scheduling state of id, starting it without an owner.
func (c *consumption) run(id string) *consumedRun {
	if c.runs[id] == nil {
		c.runs[id] = &consumedRun{}
	}
	return c.runs[id]
}

func (c *consumption) sessionOf(run *consumedRun) Session {
	if run.session != nil {
		return *run.session
	}
	return c.session
}

func (c *consumption) view(id string) Run {
	if id == c.primary.runID {
		return c.result.Run
	}
	return c.result.Children[id]
}

func (c *consumption) setView(id string, run Run) {
	if id == c.primary.runID {
		c.result.Run = run
	} else {
		c.result.Children[id] = run
	}
}

func (c *consumption) enqueue(owner *Application) {
	if owner != nil && !slices.Contains(c.queue, owner) {
		c.queue = append(c.queue, owner)
	}
}

// requeue advances a changed run again, followed by the primary run.
func (c *consumption) requeue(owner *Application) {
	c.queue = append(c.queue, owner)
	if owner != c.primary {
		c.queue = append(c.queue, c.primary)
	}
}

func (c *consumption) admit(owner *Application, events []workflow.Event) (*workflow.Acceptance, Run, bool, error) {
	var acceptance *workflow.Acceptance
	var view Run
	changed := false
	for _, event := range events {
		accepted, run, admitted, err := c.admitEvent(owner, event, nil)
		if accepted != nil {
			acceptance, view = accepted, run
		}
		if err != nil {
			return acceptance, view, changed, err
		}
		changed = changed || admitted
	}
	return acceptance, view, changed, nil
}

func (c *consumption) admitEvent(owner *Application, event workflow.Event, operation *workflow.ExecutionOperation) (*workflow.Acceptance, Run, bool, error) {
	fact := event.Execution
	if fact != nil && fact.SourceResult != "" {
		if operation == nil {
			issued, err := owner.ExecutionOperation(fact.Ref)
			if err != nil {
				return nil, Run{}, false, err
			}
			operation = &issued
		}
		key := failureKey{fact.Ref.RunID, fact.SourceResult}
		if err := owner.admitExecutionResult(*operation, fact.SourceResult, *fact); err != nil {
			c.failures[key] = err
		} else {
			delete(c.failures, key)
		}
	}
	accepted, run, changed, err := owner.submit(event, "", false)
	if err == nil && changed && fact != nil {
		switch fact.Kind {
		case workflow.ExecutionStartDeferred:
			c.scheduleDeferredStart(run, *fact)
		case workflow.ExecutionEnded:
			c.releaseDeferredStarts(owner, *fact, operation)
		}
	}
	return &accepted, run, changed, err
}

// scheduleDeferredStart holds the current execution's refused start until its recheck.
func (c *consumption) scheduleDeferredStart(run Run, fact workflow.ExecutionObservation) {
	attempt := run.Attempts[fact.Ref.Task]
	execution, ok := attempt.CurrentExecution()
	if !ok || execution.ID != fact.Ref.ExecutionID || execution.StartDelivery != fact.StartDelivery || attempt.Choice == nil {
		return
	}
	key := operationKey{ref: fact.Ref, kind: workflow.ExecutionStart, provider: attempt.Choice.Provider, parent: execution.Parent}
	c.observed[key] = observedOperation{performed: true, recheck: time.Now().Add(DeferredStartRecheck)}
}

// releaseDeferredStarts retries the starts waiting for the capacity that an
// ended execution returned to its parent.
func (c *consumption) releaseDeferredStarts(owner *Application, fact workflow.ExecutionObservation, operation *workflow.ExecutionOperation) {
	for key, receipt := range c.observed {
		if receipt.recheck.IsZero() || c.active[key] || key.parent == "" || key.provider != fact.Reference.Provider {
			continue
		}
		if operation == nil {
			original, err := owner.ExecutionOperation(fact.Ref)
			if err != nil {
				return
			}
			operation = &original
		}
		if key.parent == operation.Parent {
			delete(c.observed, key)
			if c.session.Subscribe {
				c.enqueue(c.run(key.ref.RunID).owner)
			}
		}
	}
}

// projectBlocked derives each visible run's blocked reasons and its own
// failure from their sources.
func (c *consumption) projectBlocked() {
	byRun := map[string]map[string]string{}
	put := func(run, source, reason string) {
		if byRun[run] == nil {
			byRun[run] = map[string]string{}
		}
		byRun[run][source] = reason
	}
	for id, run := range c.runs {
		for source, reason := range run.blocked {
			put(id, source, reason.Error())
		}
	}
	for key, reason := range c.nativeFailures {
		put(key.ref.RunID, key.source(), reason)
	}
	for owner, err := range c.result.InteractionErrors {
		var problems NativeCommandProblems
		if errors.As(err, &problems) {
			for execution, reason := range problems {
				put(owner, execution, reason.Error())
			}
		}
		put(owner, owner, err.Error())
	}
	c.result.Failures = map[string]error{}
	for key, cause := range c.failures {
		put(key.run, key.source, cause.Error())
		if key.source == key.run {
			c.result.Failures[key.run] = cause
		}
	}
	for id := range c.runs {
		for _, outage := range c.view(id).ExecutionOutages {
			put(id, outage.Execution.ExecutionID, outage.Reason)
		}
	}
	c.result.Blocked = map[string]string{}
	for run, current := range byRun {
		for source, reason := range current {
			key := source
			if run != c.primary.runID && source != run {
				key = run + ":" + source
			}
			c.result.Blocked[key] = reason
		}
	}
	c.result.Run.Blocked = maps.Clone(byRun[c.primary.runID])
	for id, run := range c.result.Children {
		run.Blocked = maps.Clone(byRun[id])
		c.result.Children[id] = run
	}
	c.projectUnderway()
	for id, run := range c.runs {
		notices := c.notices(id)
		maps.DeleteFunc(run.announced, func(source, reason string) bool {
			// An open interaction has yet to give its next outcome.
			return notices[source] != reason && (run.interaction == nil || source != id)
		})
	}
}

// projectUnderway marks the runs that go on by themselves. Work running outside
// this process counts like local activity, and so does the work of a child.
func (c *consumption) projectUnderway() {
	working := map[string]bool{}
	for id := range c.runs {
		run := c.view(id)
		// The checks of a run that cannot advance make no progress either.
		checking := run.awaitingNativeCheck && c.failures[failureKey{id, id}] == nil
		working[id] = !run.driveSettled() && (checking || hasExecution(run.unblockedExecutions))
	}
	for key, receipt := range c.observed {
		if c.active[key] || receipt.needsRecheck(key) {
			working[key.ref.RunID] = true
		}
	}
	underway := func(owner string) bool {
		for id, works := range working {
			if works && c.result.includesCurrent(owner, id) {
				return true
			}
		}
		return false
	}
	c.result.Run.underway = underway(c.primary.runID)
	for id, run := range c.result.Children {
		run.underway = underway(id)
		c.result.Children[id] = run
	}
}
