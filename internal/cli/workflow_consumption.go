package cli

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"

	"formal-gates/internal/coordination"
	"formal-gates/internal/engine/authoring"
	"formal-gates/internal/engine/decision"
	"formal-gates/internal/engine/facade"
	"formal-gates/internal/engine/protocol"
	"formal-gates/internal/engine/worker"
	"formal-gates/internal/harness"
	"formal-gates/internal/host"
	"formal-gates/internal/settings"
)

// Consumption reports the original engine projection and foreground boundary.
// Active calls below are local waits; original jobs own all execution facts.
type workflowConsumption struct {
	Run               facade.Run                     `json:"run"`
	Boundary          string                         `json:"boundary"`
	Blocked           map[string]string              `json:"blocked,omitempty"`
	Acceptance        *protocol.Acceptance           `json:"acceptance,omitempty"`
	Children          map[string]workflowConsumption `json:"children,omitempty"`
	HostWorkers       map[string]workflowHostWorker  `json:"hostWorkers,omitempty"`
	HostActions       []workflowHostAction           `json:"hostActions,omitempty"`
	HostConfirmations []*workflowHostConfirmation    `json:"hostConfirmations,omitempty"`
	FeedbackSources   []map[string]string            `json:"feedbackSources,omitempty"`
	Feedback          string                         `json:"feedback,omitempty"`
	UserReply         *workflowUserReply             `json:"userReply,omitempty"`
	Progress          struct {
		Issued    int `json:"issued"`
		Running   int `json:"running"`
		Decisions int `json:"decisions"`
	} `json:"progress"`
}

// Every returned reply carries its source; presenting it acknowledges the reply.
func attachWorkflowReplySources(value *workflowConsumption) {
	if value.UserReply != nil {
		source := workflowReplySource(*value.UserReply)
		if !slices.ContainsFunc(value.FeedbackSources, func(existing map[string]string) bool { return maps.Equal(existing, source) }) {
			value.FeedbackSources = append(value.FeedbackSources, source)
		}
	}
	for id, child := range value.Children {
		attachWorkflowReplySources(&child)
		value.Children[id] = child
	}
}

type workflowHostAction struct {
	protocol.HostActionIntent
	Native map[string]any `json:"native,omitempty"`
}

// workflowHostWorker projects original issued work for the controlling host.
// Missing native child creation is a capability boundary, never a model handoff.
type workflowHostWorker struct {
	directory       string
	operation       string
	Material        facade.WorkerMaterial `json:"material"`
	Provider        string                `json:"provider"`
	Workspace       string                `json:"workspace"`
	Model           string                `json:"model,omitempty"`
	ReasoningEffort string                `json:"reasoningEffort,omitempty"`
	Options         map[string]string     `json:"options,omitempty"`
	ResumeActionID  string                `json:"resumeActionId,omitempty"`
	Identity        string                `json:"identity,omitempty"`
	State           string                `json:"state,omitempty"`
	Worker          int                   `json:"worker"`
	Native          map[string]any        `json:"native,omitempty"`
}

// Only foreground controls consume subsequent work. Native worker evidence
// uses the same Submit owner while this consumer holds its original lease.
func workflowControlEvent(event protocol.Event) bool {
	return event.Kind == protocol.KindRequestControl || event.Kind == protocol.KindDecide || event.Kind == protocol.KindOperatorObservation
}

func consumeWorkflow(streams IO, f *facade.Facade, root, runID string) (result workflowConsumption, err error) {
	parent := streams.Context
	if parent == nil {
		parent = context.Background()
	}
	executionContext, stop := signal.NotifyContext(parent, os.Interrupt)
	defer stop()
	streams.Context = executionContext
	return consumeWorkflowContext(streams, f, root, runID, executionContext)
}

func consumeWorkflowContext(streams IO, f *facade.Facade, root, runID string, executionContext context.Context) (result workflowConsumption, err error) {
	streams = workflowReviewOutput(streams)
	streams.replyRoot = root
	if streams.userReply == nil {
		streams.userReply = &workflowUserReply{}
	}
	unlease, err := coordination.AcquirePath(filepath.Join(root, facade.EngineNamespace, runID, "executor.lock"), "workflow consumer")
	if err != nil {
		return result, err
	}
	defer unlease()
	ctx, stop := context.WithCancel(streams.Context)
	if streams.nativeConfirmation != nil {
		streams.nativeForm = streams.nativeConfirmation(ctx)
		if streams.confirmationChannel != host.ConfirmationHostPermission {
			streams.confirmation = streams.nativeForm
			streams.nativePermission = streams.nativeForm
		}
	} else if streams.terminal == nil {
		if input, err := terminalControlInput(streams); err == nil {
			streams.terminal = newWorkflowTerminal(ctx, stop, input)
			defer func() { _ = streams.terminal.Close() }()
		}
	}
	result.Blocked = map[string]string{}
	c := &workflowConsumer{streams: streams, f: f, root: root, runID: runID, executionContext: executionContext, ctx: ctx, stop: stop, result: &result, done: make(chan workflowCompletion, 16), active: map[string]bool{}, advance: true}
	ticker := time.NewTicker(100 * time.Millisecond)
	defer ticker.Stop()
	defer func() { err = c.settle(err) }()
	pendingReply, err := resumeWorkflowUserReply(streams, f, root, runID)
	if err != nil {
		return result, err
	}
	for {
		if reply, err := c.replyBoundary(pendingReply); reply {
			return result, err
		}
		run, err := c.observe()
		if err != nil {
			return result, err
		}
		pending, inProgress, err := c.terminations(run)
		if err != nil {
			return result, err
		}
		if c.advance {
			continue
		}
		if pending {
			if !c.terminationBoundary(inProgress) {
				return result, nil
			}
			if err := c.awaitCompletion(); err != nil {
				return result, err
			}
			continue
		}
		if err := requireWorkflowReviewFeedback(streams, run); err != nil {
			return result, err
		}
		if changed, err := c.interact(run); err != nil {
			return result, err
		} else if changed {
			c.advance = true
			continue
		}
		if workflowFinished(run.Status) {
			if len(c.active) == 0 {
				result.Boundary = run.Status
				return result, nil
			}
		} else {
			childIDs, err := c.refreshChildren(run)
			if err != nil {
				return result, err
			}
			c.startChildren(childIDs)
			hostUnavailable, hostRunning, checksPending := c.dispatchWorkers(run)
			if hostUnavailable {
				result.Boundary = "BLOCKED"
				return result, nil
			}
			if c.advance {
				continue
			}
			if c.waitingBoundary(run) {
				return result, nil
			}
			if hostRunning {
				c.advance = true
			}
			if len(c.active) == 0 && !hostRunning {
				settled, requested, err := c.idleBoundary(run, checksPending)
				if settled || err != nil {
					return result, err
				}
				if requested {
					continue
				}
			}
		}
		if err := c.wait(ticker, run); err != nil {
			return result, err
		}
	}
}

// workflowConsumer drives one run: it advances the engine, starts workers and
// child runs concurrently and reports the boundary where it has to stop.
type workflowConsumer struct {
	streams          IO
	f                *facade.Facade
	root, runID      string
	executionContext context.Context
	ctx              context.Context
	stop             context.CancelFunc
	result           *workflowConsumption
	done             chan workflowCompletion
	waits            sync.WaitGroup
	active           map[string]bool
	advance          bool
}

// workflowCompletion is the end of one worker or child run started by the consumer.
type workflowCompletion struct {
	key, action string
	err         error
	child       *workflowConsumption
}

// workflowFinished reports a run status no consumer advances further.
func workflowFinished(status string) bool {
	return status == "COMPLETE" || status == "ABORTED" || status == "SLICE_READY"
}

func (c *workflowConsumer) record(finished workflowCompletion) {
	delete(c.active, finished.key)
	c.advance = true
	if finished.child != nil {
		c.result.Children[finished.action] = *finished.child
	}
	if finished.err != nil && !errors.Is(finished.err, context.Canceled) {
		c.result.Blocked[finished.action] = finished.err.Error()
	}
}

// start runs work concurrently; its completion arrives on done.
func (c *workflowConsumer) start(key, action string, work func() (*workflowConsumption, error)) {
	c.active[key] = true
	c.waits.Add(1)
	go func() {
		defer c.waits.Done()
		child, err := work()
		c.done <- workflowCompletion{key: key, action: action, err: err, child: child}
	}()
}

// settle stops the started work, waits for it and turns err into the
// boundary the caller acts on.
func (c *workflowConsumer) settle(err error) error {
	result := c.result
	c.stop()
	for len(c.active) != 0 {
		c.record(<-c.done)
	}
	c.waits.Wait()
	if c.streams.userReply.RunID != "" {
		result.UserReply = c.streams.userReply
	}
	var confirmation *workflowHostConfirmation
	if errors.As(err, &confirmation) {
		result.HostConfirmations = append(result.HostConfirmations, confirmation)
		result.Boundary, err = "HOST_CONFIRMATION", nil
	}
	var feedback *workflowReviewFeedbackRequired
	if errors.As(err, &feedback) {
		result.Blocked["reviewFeedback"] = feedback.reason()
		result.Feedback, result.FeedbackSources = feedback.feedback, feedback.sources
		result.Boundary, err = "REVIEW_FEEDBACK", nil
	}
	var controlFeedback *workflowControlFeedbackRequired
	if errors.As(err, &controlFeedback) {
		result.Feedback, result.FeedbackSources = controlFeedback.feedback, controlFeedback.sources
		result.Boundary, err = "HOST_FEEDBACK", nil
	}
	var replyRequired *harness.FormReplyRequired
	if errors.As(err, &replyRequired) && result.UserReply != nil {
		result.Boundary, result.Feedback, err = "USER_REPLY", replyRequired.Error(), nil
	}
	if latest, showErr := c.f.Show(); showErr == nil {
		result.Run = latest
	}
	if refreshErr := refreshWorkflowChildren(c.root, result); err == nil {
		err = refreshErr
	}
	if result.Boundary == "HOST_WORKER" || result.Boundary == "HOST_ACTION" {
		if len(result.Run.PendingAsks) != 0 {
			result.Boundary = string(decision.KindAsk)
		}
		for _, child := range result.Children {
			if len(child.Run.PendingAsks) != 0 {
				result.Boundary = string(decision.KindAsk)
			}
		}
	}
	result.Progress.Issued = len(result.Run.PendingActions)
	result.Progress.Running = len(c.active)
	result.Progress.Decisions = len(result.Run.PendingAsks)
	if err != nil && result.Boundary == "" {
		result.Boundary = "BLOCKED"
	}
	attachWorkflowReplySources(result)
	return err
}

// replyBoundary stops at a user reply this run or one of its children holds.
func (c *workflowConsumer) replyBoundary(pendingReply bool) (bool, error) {
	if pendingReply || acceptedWorkflowUserReply(c.streams) != nil {
		c.result.Boundary = "USER_REPLY"
		return true, nil
	}
	for id, child := range c.result.Children {
		if workflowConsumptionUserReply(child) {
			c.result.Boundary = "USER_REPLY"
			if failure := c.result.Blocked[id]; failure != "" {
				c.result.Boundary = "BLOCKED"
				return true, errors.New(failure)
			}
			return true, nil
		}
	}
	return false, nil
}

// observe advances the engine when something changed, otherwise reads it.
func (c *workflowConsumer) observe() (facade.Run, error) {
	var run facade.Run
	var err error
	if c.advance {
		run, err = c.f.Drive()
		c.advance = false
	} else {
		run, err = c.f.Show()
	}
	if err != nil {
		return run, err
	}
	c.result.Run = run
	c.result.HostWorkers = nil
	c.result.HostActions = nil
	return run, nil
}

// terminations settles signed terminations of this run and of child runs no
// consumer is driving; inProgress reports a child this consumer still drives.
func (c *workflowConsumer) terminations(run facade.Run) (pending, inProgress bool, err error) {
	pending, c.advance = consumeWorkflowTerminations(c.ctx, c.streams, c.f, c.result)
	if len(run.SliceChildren) == 0 {
		return pending, false, nil
	}
	controlled, err := c.f.ControlRuns()
	if err != nil {
		return pending, false, err
	}
	for _, current := range controlled {
		terminating := false
		for _, intent := range current.AdapterIntents {
			terminating = terminating || intent.Terminate != nil
		}
		if current.RunID == run.RunID || !terminating {
			continue
		}
		pending = true
		if c.active["child:"+current.RunID] {
			inProgress = true
			continue
		}
		child, err := facade.Open(c.root, current.RunID)
		if err != nil {
			return pending, inProgress, err
		}
		unlock, err := coordination.AcquirePath(filepath.Join(c.root, facade.EngineNamespace, current.RunID, "executor.lock"), "workflow consumer")
		if err != nil {
			return pending, inProgress, err
		}
		current, err = child.Show()
		observed := workflowConsumption{Run: current, Blocked: map[string]string{}}
		if err == nil {
			_, changed := consumeWorkflowTerminations(c.ctx, c.streams, child, &observed)
			c.advance = c.advance || changed
		}
		unlock()
		if err != nil {
			return pending, inProgress, err
		}
		if c.result.Children == nil {
			c.result.Children = map[string]workflowConsumption{}
		}
		c.result.Children[current.RunID] = observed
	}
	return pending, inProgress, nil
}

// terminationBoundary reports where pending terminations stop the consumer;
// it reports true when a child this consumer drives should be awaited instead.
func (c *workflowConsumer) terminationBoundary(inProgress bool) bool {
	c.result.Boundary = "BLOCKED"
	if len(c.result.HostActions) != 0 {
		c.result.Boundary = "HOST_ACTION"
	}
	for _, child := range c.result.Children {
		if len(child.HostActions) != 0 {
			c.result.Boundary = "HOST_ACTION"
		}
	}
	return inProgress && c.result.Boundary != "HOST_ACTION"
}

func (c *workflowConsumer) awaitCompletion() error {
	select {
	case finished := <-c.done:
		c.record(finished)
		return nil
	case <-c.ctx.Done():
		return c.ctx.Err()
	}
}

// interact relays native questions and settles review findings and pending
// Asks with the user; it reports whether any of them changed the run.
func (c *workflowConsumer) interact(run facade.Run) (bool, error) {
	if !workflowFinished(run.Status) {
		if changed, err := relayWorkflowNativeInteractions(c.streams, c.root, run); err != nil || changed {
			return changed, err
		}
	}
	if changed, err := confirmWorkflowReviewFindings(c.streams, c.f, run); err != nil || changed {
		return changed, err
	}
	return confirmWorkflowPendingAsk(c.streams, c.f, c.root, run)
}

// refreshChildren reads every slice child, dropping a waiting boundary the
// child has since moved past.
func (c *workflowConsumer) refreshChildren(run facade.Run) ([]string, error) {
	childIDs := slices.Sorted(maps.Values(run.SliceChildren))
	for _, id := range childIDs {
		child, err := facade.Open(c.root, id)
		if err != nil {
			return nil, err
		}
		current, err := child.Show()
		if err != nil {
			return nil, err
		}
		if c.result.Children == nil {
			c.result.Children = map[string]workflowConsumption{}
		}
		observed := c.result.Children[id]
		if observed.Run.Revision != current.Revision && workflowWaiting(observed.Boundary) {
			observed.Boundary = ""
			observed.HostWorkers = nil
			observed.HostActions = nil
			observed.HostConfirmations = nil
		}
		observed.Run = current
		c.result.Children[id] = observed
	}
	return childIDs, nil
}

// startChildren drives every child that is neither finished nor waiting.
func (c *workflowConsumer) startChildren(childIDs []string) {
	for _, id := range childIDs {
		key := "child:" + id
		observed := c.result.Children[id]
		if c.active[key] || workflowFinished(observed.Run.Status) || workflowWaiting(observed.Boundary) {
			continue
		}
		c.start(key, id, func() (*workflowConsumption, error) {
			childStreams := c.streams
			childStreams.userReply = nil
			childStreams.Context = c.ctx
			child, err := facade.Open(c.root, id)
			var consumed workflowConsumption
			if err == nil {
				consumed, err = consumeWorkflowContext(childStreams, child, c.root, id, c.executionContext)
			}
			return &consumed, err
		})
	}
}

// dispatchWorkers starts or observes every issued worker. hostUnavailable
// reports a host worker the host cannot run, hostRunning one still running in
// the host, and checksPending a check that runs without further approval.
func (c *workflowConsumer) dispatchWorkers(run facade.Run) (hostUnavailable, hostRunning, checksPending bool) {
	resumes := map[string]protocol.HostActionIntent{}
	for _, intent := range run.AdapterIntents {
		checksPending = checksPending || intent.Adapter != nil && intent.Adapter.Operation == "op.check" && !slices.Contains(run.FullTestApprovalRequired, intent.ActionID)
		if intent.Resume != nil {
			resumes[intent.Resume.WorkerActionID] = intent
		}
	}
	for index, id := range slices.Sorted(maps.Keys(run.WorkerMaterials)) {
		ref, resume := run.WorkerMaterials[id], resumes[id]
		if workflowRecoveryPending(run, id, ref.AttemptID) {
			continue
		}
		key := ref.ActionID + ":" + ref.AttemptID
		if c.active[key] || c.result.Blocked[id] != "" {
			continue
		}
		hostWorker, err := workflowWorkerForHost(c.f, ref, resume, c.streams)
		if err != nil {
			c.result.Blocked[id] = err.Error()
			hostUnavailable = true
			continue
		}
		if hostWorker == nil {
			c.start(key, id, func() (*workflowConsumption, error) {
				return nil, executeWorkflowWorker(c.ctx, c.executionContext, c.f, ref, resume)
			})
			continue
		}
		hostWorker.Worker = index + 1
		hostRunning = c.dispatchHostWorker(id, key, *hostWorker) || hostRunning
	}
	return hostUnavailable, hostRunning, checksPending
}

// workflowRecoveryPending reports a worker attempt whose recovery Ask awaits the user.
func workflowRecoveryPending(run facade.Run, action, attempt string) bool {
	for _, record := range run.RecoveryRecords {
		if record.ActionID == action && record.AttemptID == attempt && slices.ContainsFunc(run.PendingAsks, func(ask facade.PendingAskFace) bool { return ask.RequestID == record.RequestID }) {
			return true
		}
	}
	return false
}

// dispatchHostWorker starts, accepts or reports one worker that runs in the
// host; it reports whether the worker is still running there.
func (c *workflowConsumer) dispatchHostWorker(id, key string, hostWorker workflowHostWorker) bool {
	if c.streams.supportsNativeChild(hostWorker.Provider) && hostWorker.operation == "start" {
		c.start(key, id, func() (*workflowConsumption, error) {
			return nil, executeWorkflowHostWorker(c.ctx, c.executionContext, c.streams, c.f, hostWorker)
		})
		return false
	}
	if hostWorker.State == "completed" || hostWorker.State == "failed" {
		if err := acceptWorkflowHostWorker(c.f, hostWorker.Material, hostWorker.directory); err != nil {
			c.result.Blocked[id] = err.Error()
		} else {
			c.advance = true
		}
		return false
	}
	observing := hostWorker.Native != nil && hostWorker.Native["operation"] == "observe"
	if hostWorker.State == "running" && hostWorker.Native == nil || observing && (hostWorker.State == "pending" || hostWorker.State == "running") || c.streams.supportsNativeChild(hostWorker.Provider) && hostWorker.operation == "" && hostWorker.State == "pending" {
		return true
	}
	if c.result.HostWorkers == nil {
		c.result.HostWorkers = map[string]workflowHostWorker{}
	}
	c.result.HostWorkers[id] = hostWorker
	if hostWorker.Native == nil {
		c.result.Blocked[id] = "HOST_SUBAGENT_UNAVAILABLE: the controlling host exposes no program-callable native child creation or continuation API; original execution remains recoverable"
	}
	return false
}

// waitingBoundary stops at a decision, host action, host worker or a waiting
// child once dispatch changed nothing.
func (c *workflowConsumer) waitingBoundary(run facade.Run) bool {
	result := c.result
	if len(run.PendingAsks) != 0 || run.Next.Kind == decision.KindAsk {
		result.Boundary = string(decision.KindAsk)
		return true
	}
	for id, child := range result.Children {
		if len(child.Run.PendingAsks) != 0 && !c.active["child:"+id] {
			result.Boundary = string(decision.KindAsk)
			return true
		}
	}
	if len(result.HostActions) != 0 {
		result.Boundary = "HOST_ACTION"
		return true
	}
	if len(result.HostWorkers) != 0 {
		result.Boundary = "BLOCKED"
		if len(result.Blocked) == 0 {
			result.Boundary = "HOST_WORKER"
		}
		c.stop()
		return true
	}
	for _, child := range result.Children {
		if child.Boundary == "REVIEW_FEEDBACK" || child.Boundary == "HOST_FEEDBACK" {
			result.Boundary = "HOST_FEEDBACK"
			return true
		}
		if child.Boundary == "HOST_WORKER" || child.Boundary == "HOST_ACTION" || child.Boundary == "HOST_CONFIRMATION" || child.Boundary == "BLOCKED" {
			result.Boundary = child.Boundary
			return true
		}
	}
	return false
}

// idleBoundary decides where a consumer with nothing running stops; requested
// reports a workflow choice it just asked for.
func (c *workflowConsumer) idleBoundary(run facade.Run, checksPending bool) (settled, requested bool, err error) {
	result := c.result
	stopAt := func(boundary string) (bool, bool, error) {
		result.Boundary = boundary
		return true, false, nil
	}
	if len(result.Blocked) > 0 {
		return stopAt("BLOCKED")
	}
	for _, child := range result.Children {
		if child.Boundary == "BLOCKED" {
			return stopAt("BLOCKED")
		}
	}
	if !checksPending && len(run.FullTestApprovalRequired) > 0 {
		return stopAt("USER_CONTROL_REQUIRED")
	}
	for _, child := range result.Children {
		if child.Boundary == "USER_CONTROL_REQUIRED" {
			return stopAt("USER_CONTROL_REQUIRED")
		}
	}
	if requested, err := c.f.RequestWorkflowChoice(); err != nil || requested {
		c.advance = c.advance || requested
		return false, requested, err
	}
	if run.Next.Kind == decision.KindOperator && !checksPending {
		return stopAt("BLOCKED")
	}
	if len(run.AdapterIntents) == 0 {
		return stopAt(string(run.Next.Kind))
	}
	return false, false, nil
}

// wait sleeps until a started unit completes, the run changes, a check exits
// or the consumer is interrupted.
func (c *workflowConsumer) wait(ticker *time.Ticker, run facade.Run) error {
	select {
	case <-c.ctx.Done():
		c.result.Boundary = "INTERRUPTED"
		return c.ctx.Err()
	case <-ticker.C:
		latest, err := c.f.Show()
		if err != nil {
			return err
		}
		c.advance = latest.Revision != run.Revision
		for _, intent := range run.AdapterIntents {
			if intent.Adapter != nil && intent.Adapter.Operation == "op.check" {
				directory := filepath.Join(c.root, facade.EngineNamespace, c.runID, "checks", strings.ReplaceAll(intent.ActionID, ":", "-"))
				if _, err := os.Stat(filepath.Join(directory, "exit.json")); err == nil || !harness.NativeJobAlive(directory) {
					c.advance = true
				}
			}
		}
	case finished := <-c.done:
		c.record(finished)
	}
	return nil
}

// refreshWorkflowChildren refreshes active child projections while retaining
// the observed children of a master whose terminal publication retired them.
func refreshWorkflowChildren(root string, result *workflowConsumption) error {
	if result.Run.Status == "COMPLETE" || result.Run.Status == "ABORTED" {
		return nil
	}
	var err error
	for id, child := range result.Children {
		owner, showErr := facade.Open(root, id)
		if showErr == nil {
			child.Run, showErr = owner.Show()
		}
		if showErr != nil {
			if err == nil {
				err = showErr
			}
			continue
		}
		if len(child.Run.PendingAsks) != 0 && child.Boundary != "REVIEW_FEEDBACK" && child.Boundary != "HOST_FEEDBACK" {
			child.Boundary = string(decision.KindAsk)
		}
		result.Children[id] = child
	}
	return err
}

func executeWorkflowWorker(ctx, executionContext context.Context, f *facade.Facade, ref facade.WorkerMaterial, resume protocol.HostActionIntent) error {
	request, directory, ref, finished, err := startWorkflowWorker(executionContext, ctx, f, ref, resume)
	if err != nil {
		return err
	}
	provider := request["provider"].(string)
	resume.ActionID = request["engine"].(map[string]any)["resumeActionId"].(string)
	ticker := time.NewTicker(100 * time.Millisecond)
	defer ticker.Stop()
	started := false
	services := harness.ExecutionServices{ReceiptMessage: facade.RecordNativeMessage}
	for {
		if !started {
			if _, err := os.Stat(filepath.Join(directory, "identity.json")); err == nil {
				if err := f.ObserveWorkerStart(ref, directory, harness.NativeStartEvidence); err != nil {
					return err
				}
				started = true
			} else if !os.IsNotExist(err) {
				return err
			}
		}
		var receipt map[string]any
		receiptErr := readJSONFileInto(filepath.Join(directory, "exit.json"), &receipt)
		if receiptErr == nil {
			source, sourceErr := harness.NativeJobSource(provider, directory, services)
			if sourceErr == nil {
				return acceptWorkflowWorker(f, ref, resume, directory, source)
			}
			return acceptWorkflowFailure(f, ref, resume, directory, request)
		}
		if _, err := os.Stat(filepath.Join(directory, "owner")); err == nil && finished == nil && !harness.NativeJobAlive(directory) {
			// Completion can land between the receipt read and process observation.
			if err := readJSONFileInto(filepath.Join(directory, "exit.json"), &receipt); err == nil {
				continue
			}
			return fmt.Errorf("native invocation is UNKNOWN; original job %s needs observation: %w", directory, receiptErr)
		}
		if err := ctx.Err(); err != nil {
			return err
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case executionErr := <-finished:
			finished = nil
			if _, err := os.Stat(filepath.Join(directory, "exit.json")); os.IsNotExist(err) {
				journal, _ := os.ReadFile(filepath.Join(directory, "supervisor.log"))
				return fmt.Errorf("native supervisor ended without an exit receipt: %v %s", executionErr, journal)
			}
		case <-ticker.C:
		}
	}
}

func workflowWorkerForHost(f *facade.Facade, ref facade.WorkerMaterial, resume protocol.HostActionIntent, streams IO) (*workflowHostWorker, error) {
	// Claimed independent invocations retain their original executor on reentry.
	claimed, err := f.HasNativeWorkerExecution(ref)
	if err != nil {
		return nil, err
	}
	if claimed {
		return nil, nil
	}
	request, _, _, original, err := f.WorkerExecutionRequest(ref, resume.ActionID)
	if err != nil {
		return nil, err
	}
	var start facade.StartRequest
	if err := readJSONFileInto(filepath.Join(filepath.Dir(filepath.Dir(ref.Path)), "request.json"), &start); err != nil {
		return nil, err
	}
	controller, err := host.Lookup(start.Provider)
	if err != nil {
		return nil, err
	}
	provider, err := host.Lookup(request["provider"].(string))
	if err != nil {
		return nil, err
	}
	if provider.ID != controller.ID {
		return nil, nil
	}
	var prepared facade.HostWorkerProjection
	program := streams.nativeSource != nil && streams.nativeSource.Agent == "" && (provider.ID == host.Claude && streams.nativeSource.Transport == "" || provider.ID == host.Codex && streams.nativeSource.Transport == codexCodeModeTransport)
	if streams.supportsNativeChild(provider.ID) || program {
		parent := ""
		if streams.owner != nil {
			parent = streams.owner.Session
		}
		prepared, err = f.PrepareHostWorker(original, resume.ActionID, parent, streams.nativeMetadata)
		if err != nil {
			return nil, err
		}
	} else if provider.ID != host.Codex && request["host"] == nil {
		return nil, fmt.Errorf("HOST_SUBAGENT_UNAVAILABLE: verified native host worker integration is unavailable for %s", provider.InstallName)
	}

	projection, err := f.ProjectHostWorker(original, resume.ActionID)
	if err != nil {
		return nil, err
	}
	if projection.Independent {
		return nil, nil
	}
	request = projection.Request
	if provider.ID == host.Codex && prepared.Operation == "" && projection.State == "pending" && request["controller"] == nil {
		return nil, fmt.Errorf("HOST_DISPATCH_OUTCOME_UNKNOWN: 无法核验原控制调用，原生派发可能仍在进行，不能安全重发；请保留原预留并观察原调用")
	}
	model, _ := request["model"].(string)
	effort, _ := request["reasoning_effort"].(string)
	projected := &workflowHostWorker{directory: projection.Directory, operation: prepared.Operation, Material: projection.Material, Provider: provider.InstallName, Workspace: request["workspace"].(string), Model: model, ReasoningEffort: effort, ResumeActionID: resume.ActionID, Identity: projection.Identity, State: projection.State}
	if program {
		operation := prepared.Operation
		if operation == "" {
			operation = "observe"
		}
		projected.Native, err = workflowHostRequest(projection.Directory, operation)
		if err != nil {
			return nil, err
		}
	}

	return projected, nil
}

func startWorkflowWorker(executionContext, waitContext context.Context, f *facade.Facade, ref facade.WorkerMaterial, resume protocol.HostActionIntent) (map[string]any, string, facade.WorkerMaterial, <-chan error, error) {
	request, supervised, directory, original, err := f.WorkerExecutionRequest(ref, resume.ActionID)
	if err != nil {
		return nil, "", facade.WorkerMaterial{}, nil, err
	}
	ref = original
	provider := request["provider"].(string)
	var finished <-chan error
	if _, err := os.Stat(filepath.Join(directory, "owner")); os.IsNotExist(err) {
		if err := executionContext.Err(); err != nil {
			return nil, "", facade.WorkerMaterial{}, nil, err
		}
		if _, bound := request["binding"]; !bound {
			run, err := f.Show()
			if err != nil {
				return nil, "", facade.WorkerMaterial{}, nil, err
			}
			var configured settings.Effective
			if run.Settings != nil {
				configured = *run.Settings
			}
			configured.Values.Model, _ = request["model"].(string)
			configured.Values.ReasoningEffort, _ = request["reasoning_effort"].(string)
			var start facade.StartRequest
			if err := readJSONFileInto(filepath.Join(filepath.Dir(filepath.Dir(ref.Path)), "request.json"), &start); err != nil {
				return nil, "", facade.WorkerMaterial{}, nil, err
			}
			controller, err := host.Lookup(start.Provider)
			if err != nil {
				return nil, "", facade.WorkerMaterial{}, nil, err
			}
			if provider != controller.InstallName {
				configured, err = settings.Freeze(provider, configured)
				if err != nil {
					return nil, "", facade.WorkerMaterial{}, nil, err
				}
			}
			binding, err := harness.NativeBinding(provider, configured.Values)
			if err != nil {
				return nil, "", facade.WorkerMaterial{}, nil, err
			}
			request["binding"] = binding
		}
		if err := os.MkdirAll(directory, 0700); err != nil {
			return nil, "", facade.WorkerMaterial{}, nil, err
		}
		if err := writeInvocationFile(filepath.Join(directory, "native-request.json"), request); err != nil {
			return nil, "", facade.WorkerMaterial{}, nil, err
		}
		if err := writeInvocationFile(filepath.Join(directory, "request.json"), supervised); err != nil {
			return nil, "", facade.WorkerMaterial{}, nil, err
		}
		argv := supervised["argv"].([]string)
		cmd := exec.Command(argv[0], "harness", "supervise", directory)
		harness.DetachSupervisor(cmd)
		journal, err := os.OpenFile(filepath.Join(directory, "supervisor.log"), os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0600)
		if err != nil {
			return nil, "", facade.WorkerMaterial{}, nil, err
		}
		cmd.Stderr = journal
		if err := executionContext.Err(); err != nil {
			journal.Close()
			return nil, "", facade.WorkerMaterial{}, nil, err
		}
		if err := cmd.Start(); err != nil {
			journal.Close()
			return nil, "", facade.WorkerMaterial{}, nil, err
		}
		completed := make(chan error, 1)
		finished = completed
		go func() { err := cmd.Wait(); journal.Close(); completed <- err }()
	} else if err != nil {
		return nil, "", facade.WorkerMaterial{}, nil, err
	}
	// A host handoff ends this receipt wait while the original supervisor starts.
	if finished != nil {
		ticker := time.NewTicker(100 * time.Millisecond)
		defer ticker.Stop()
		for {
			_, ownerErr := os.Stat(filepath.Join(directory, "owner"))
			_, processErr := os.Stat(filepath.Join(directory, "process.json"))
			if ownerErr == nil && processErr == nil {
				break
			}
			if ownerErr != nil && !os.IsNotExist(ownerErr) {
				return nil, "", facade.WorkerMaterial{}, nil, ownerErr
			}
			if processErr != nil && !os.IsNotExist(processErr) {
				return nil, "", facade.WorkerMaterial{}, nil, processErr
			}
			select {
			case <-waitContext.Done():
				return nil, "", facade.WorkerMaterial{}, nil, waitContext.Err()
			case executionErr := <-finished:
				if _, err := os.Stat(filepath.Join(directory, "process.json")); err != nil {
					journal, _ := os.ReadFile(filepath.Join(directory, "supervisor.log"))
					return nil, "", facade.WorkerMaterial{}, nil, fmt.Errorf("native supervisor ended without an exit receipt: %v %s", executionErr, journal)
				}
				return request, directory, ref, nil, nil
			case <-ticker.C:
			}
		}
	}
	return request, directory, ref, finished, nil
}

func acceptWorkflowWorker(f *facade.Facade, ref facade.WorkerMaterial, resume protocol.HostActionIntent, directory string, source map[string]any) error {
	var original worker.Material
	if err := readJSONFileInto(ref.Path, &original); err != nil {
		return err
	}
	provider := original.Input.Provider
	nativeProvider := provider
	if descriptor, lookupErr := host.Lookup(provider); lookupErr == nil {
		nativeProvider = descriptor.InstallName
	}
	_, _, _, err := harness.NativeResultEvidence(nativeProvider, directory, source)
	if err != nil {
		return err
	}
	if err := f.ObserveWorkerStart(ref, directory, harness.NativeStartEvidence); err != nil {
		return err
	}

	_, _, err = f.SubmitWorkerResult(facade.WorkerResultEventID(ref, resume.ActionID), ref, directory, source, harness.NativeWorkerResultEvidence)
	return err
}

func acceptWorkflowFailure(f *facade.Facade, ref facade.WorkerMaterial, resume protocol.HostActionIntent, directory string, request map[string]any) error {
	body, digest, nativeIdentity, err := harness.NativeFailureEvidence(request["provider"].(string), directory)
	if err != nil {
		return fmt.Errorf("native invocation cannot prove a completed failure: %w", err)
	}
	var failure struct {
		Class authoring.FailureClass `json:"failure_class"`
		Error string                 `json:"error"`
	}
	if err := json.Unmarshal(body, &failure); err != nil {
		return err
	}
	var original worker.Material
	if err := readJSONFileInto(ref.Path, &original); err != nil {
		return err
	}
	provider := original.Input.Provider
	if nativeIdentity == "" {
		event, err := protocol.NewSpawnReceiptWithFailureClass(facade.WorkerSpawnFailureEventID(ref), ref.ActionID, provider, directory, protocol.SpawnStatusFailed, failure.Class)
		if err != nil {
			return err
		}
		_, _, err = f.Submit(event)
		return err
	}
	if err := f.ObserveWorkerStart(ref, directory, harness.NativeStartEvidence); err != nil {
		return err
	}
	event, err := worker.FailureResult(original.Input, facade.WorkerFailureEventID(ref, resume.ActionID), digest, failure.Class, failure.Error)
	if err != nil {
		return err
	}
	_, _, err = f.Submit(event)
	return err
}

type hostWorkerInterrupt struct {
	intent protocol.HostActionIntent
	native []map[string]any
}

func (e *hostWorkerInterrupt) Error() string {
	return "HOST_SUBAGENT_UNAVAILABLE: no program-callable interruption API is available for original child " + e.intent.Terminate.Identity + "; retain its original execution and observe its actual terminal turn"
}

func consumeWorkflowTerminations(ctx context.Context, streams IO, f *facade.Facade, result *workflowConsumption) (pending, changed bool) {
	for _, intent := range result.Run.AdapterIntents {
		if intent.Terminate == nil {
			continue
		}
		pending = true
		if result.Blocked[intent.ActionID] != "" {
			continue
		}
		if err := terminateWorkflowWorker(ctx, f, intent, streams); err != nil {
			var interruption *hostWorkerInterrupt
			if errors.As(err, &interruption) && len(interruption.native) != 0 {
				for _, request := range interruption.native {
					result.HostActions = append(result.HostActions, workflowHostAction{HostActionIntent: intent, Native: request})
				}
			} else {
				result.Blocked[intent.ActionID] = err.Error()
			}
		} else {
			changed = true
		}
	}
	if pending {
		result.Boundary = "BLOCKED"
		if len(result.HostActions) != 0 {
			result.Boundary = "HOST_ACTION"
		}
	}
	return pending, changed
}

func terminateWorkflowWorker(ctx context.Context, f *facade.Facade, intent protocol.HostActionIntent, streams IO) error {
	if handled, stopped, err := f.HostWorkerTermination(intent); err != nil {
		return err
	} else if handled {
		if !stopped {
			if streams.nativeChild != nil || streams.nativeSource != nil {
				return interruptWorkflowHostWorker(ctx, streams, f, intent)
			}
			return &hostWorkerInterrupt{intent: intent}
		}
		return nil
	}
	provider, directories, release, err := f.AgentExecution(intent)
	if err != nil {
		return err
	}
	if len(directories) == 0 {
		release()
		return fmt.Errorf("native termination has no original invocation evidence")
	}
	for _, directory := range directories {
		var identity map[string]any
		if err := readJSONFileInto(filepath.Join(directory, "identity.json"), &identity); err != nil {
			release()
			return err
		}
		if identity["identity"] != intent.Terminate.Identity {
			release()
			return fmt.Errorf("native termination identity differs from its original invocation")
		}
		if harness.NativeJobAlive(directory) {
			if err := harness.StopNativeJob(directory); err != nil {
				release()
				return err
			}
		}
	}
	release()
	ticker := time.NewTicker(100 * time.Millisecond)
	defer ticker.Stop()
	for _, directory := range directories {
		for !harness.NativeJobStopped(directory) {
			select {
			case <-ctx.Done():
				return ctx.Err()
			case <-ticker.C:
			}
		}
		var request struct {
			Engine struct {
				WorkerMaterial facade.WorkerMaterial `json:"workerMaterial"`
			} `json:"engine"`
		}
		body, err := os.ReadFile(filepath.Join(directory, "native-request.json"))
		if err != nil {
			return err
		}
		if err := json.Unmarshal(body, &request); err != nil {
			return err
		}
		if err := f.ObserveWorkerStart(request.Engine.WorkerMaterial, directory, harness.NativeStartEvidence); err != nil {
			return err
		}
	}
	event, err := protocol.NewAgentHostActionReceiptEvent(protocol.EventID("native-termination:"+intent.ActionID), intent.ActionID, protocol.HostActionTerminateAgent, provider, nativeIntentCorrelation(intent), intent.PayloadDigest, protocol.HostActionStatusExecuted, "", protocol.LifecycleEvidence{Identity: intent.Terminate.Identity, Event: protocol.LifecycleStop})
	if err != nil {
		return err
	}
	_, _, err = f.Submit(event)
	return err
}

func nativeIntentCorrelation(intent protocol.HostActionIntent) string {
	if intent.Correlation != "" {
		return intent.Correlation
	}
	return intent.ActionID
}

func writeInvocationFile(path string, value any) error {
	if _, err := os.Stat(path); err == nil {
		return nil
	} else if !os.IsNotExist(err) {
		return err
	}
	body, err := json.Marshal(value)
	if err != nil {
		return err
	}
	return os.WriteFile(path, append(body, '\n'), 0600)
}

func printWorkflowConsumption(streams IO, value any, executionErr error) (int, error) {
	if code, err := printJSON(streams.Stdout, value); err != nil {
		return code, err
	}
	if executionErr != nil {
		fmt.Fprintln(streams.Stderr, executionErr)
		if errors.Is(executionErr, context.Canceled) {
			return 130, nil
		}
		return 1, nil
	}
	return 0, nil
}

// workflowWaiting reports whether a consumption stopped at a boundary that
// waits for the caller, the host or the user.
func workflowWaiting(boundary string) bool {
	switch boundary {
	case "ASK", "BLOCKED", "HOST_WORKER", "HOST_ACTION", "HOST_CONFIRMATION", "REVIEW_FEEDBACK", "HOST_FEEDBACK", "USER_CONTROL_REQUIRED":
		return true
	}
	return false
}
