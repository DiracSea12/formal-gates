package cli

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"formal-gates/internal/app"
	"formal-gates/internal/engine/workflow"
	"formal-gates/internal/harness"
	"formal-gates/internal/host"
	"formal-gates/internal/mcp"
	"maps"
	"path/filepath"
	"slices"
	"strings"
	"sync"
)

const (
	workflowAsk                      = "ASK"
	workflowBlocked                  = app.BoundaryBlocked
	workflowHostActionBoundary       = "HOST_ACTION"
	workflowHostConfirmationBoundary = "HOST_CONFIRMATION"
	workflowHostFeedback             = "HOST_FEEDBACK"
	workflowUserReplyBoundary        = "USER_REPLY"
	workflowInterrupted              = "INTERRUPTED"
	workflowMCPEntryBoundary         = "MCP_ENTRY"
)

// Consumption reports the original engine projection and foreground boundary.
// Active calls below are local waits; original jobs own all execution facts.
type workflowConsumption struct {
	Work              []workflowWorkItem             `json:"work,omitempty"`
	Operations        []workflow.ExecutionOperation  `json:"operations,omitempty"`
	Run               app.Run                        `json:"run"`
	Boundary          string                         `json:"boundary"`
	Silent            bool                           `json:"silent,omitempty"`
	MCPEntry          string                         `json:"mcpEntry,omitempty"`
	Blocked           map[string]string              `json:"blocked,omitempty"`
	Acceptance        *workflow.Acceptance           `json:"acceptance,omitempty"`
	Children          map[string]workflowConsumption `json:"children,omitempty"`
	HostConfirmations []*workflowHostConfirmation    `json:"hostConfirmations,omitempty"`
	FeedbackSources   []map[string]string            `json:"feedbackSources,omitempty"`
	Feedback          string                         `json:"feedback,omitempty"`
	FeedbackProblem   string                         `json:"feedbackProblem,omitempty"`
	UserReply         *workflowUserReply             `json:"userReply,omitempty"`
	UserReplies       []workflowUserReply            `json:"userReplies,omitempty"`
	// WorkerAnswers lists, once the run completes, what the user answered its workers.
	WorkerAnswers []string `json:"workerAnswers,omitempty"`

	NativeContinuation *workflowNativeContinuation           `json:"nativeContinuation,omitempty"`
	Binding            *workflow.ExecutionObservationBinding `json:"binding,omitempty"`
	inlineDisplay      *workflowInlineDisplay
	// interactionFailure is why the question of this run was left unanswered.
	interactionFailure error
	// programShows leaves confirmation bodies to the host's program.
	programShows bool
}

type workflowNativeContinuation struct {
	ReturnToCaller bool                        `json:"returnToCaller,omitempty"`
	Wait           *workflowNativeWait         `json:"wait,omitempty"`
	Confirmation   *workflowInlineContinuation `json:"confirmation,omitempty"`
}

type workflowNativeWait struct {
	Root             string                  `json:"root"`
	Parent           string                  `json:"parent"`
	Executions       []workflow.ExecutionRef `json:"executions"`
	StartDelayMillis int64                   `json:"startDelayMillis,omitempty"`
}

// workflowNativeCommandProblems carries the failures of the controller's
// direct native commands beside the interaction's own outcome.
type workflowNativeCommandProblems struct {
	problems    app.NativeCommandProblems
	interaction error
}

func (pending *workflowNativeCommandProblems) Error() string {
	if pending.interaction != nil {
		return pending.interaction.Error()
	}
	return pending.problems.Error()
}

func (pending *workflowNativeCommandProblems) Unwrap() error {
	return pending.problems
}

func workflowControlEvent(event workflow.Event) bool {
	return event.Kind == workflow.KindRequestControl || event.Kind == workflow.KindDecide || event.Kind == workflow.KindOperatorObservation
}
func workflowFinished(status string) bool {
	return status == "COMPLETE" || status == "ABORTED" || status == "SLICE_READY"
}
func consumeWorkflow(streams IO, f *app.Application, root, runID string, events ...workflow.Event) (workflowConsumption, error) {
	if streams.consumerContext != nil {
		return consumeHostedWorkflow(streams, f, root, runID, events...)
	}
	ctx := streams.Context
	if ctx == nil {
		ctx = context.Background()
	}
	return consumeWorkflowContext(streams, f, root, runID, ctx, events...)
}
func consumeWorkflowContext(streams IO, f *app.Application, root, runID string, ctx context.Context, events ...workflow.Event) (_ workflowConsumption, err error) {
	direct := streams.consumerResponse == nil
	if direct {
		var cancel context.CancelFunc
		ctx, cancel = context.WithCancel(ctx)
		defer cancel()
		streams.consumerResponse = &workflowResponse{ctx: ctx, replies: make(chan workflowOutcome, 1)}
		if streams.terminal == nil && !streams.consumerObserveOnly && !streams.feedbackInChat() {
			if input, inputErr := terminalControlInput(streams); inputErr == nil {
				keyboard, stop := context.WithCancel(ctx)
				streams.terminal = newWorkflowTerminal(keyboard, stop, input)
				defer func() {
					if closeErr := streams.terminal.Close(); closeErr != nil {
						err = errors.Join(err, closeErr)
					}
				}()
			}
		}
	}
	session := workflowSession(streams, f)
	session.Subscribe = streams.consumerDetached
	session.OwnRun = streams.consumerOwnRun
	session.Requests = streams.consumerRequests
	result, err := f.AdmitAndAdvance(ctx, session, events...)
	if direct {
		select {
		case completed := <-streams.consumerResponse.replies:
			return completed.result, completed.err
		default:
		}
	} else if !streams.consumerResponse.pending() {
		return workflowConsumption{}, err
	}
	return workflowReply(streams, f, result, err)
}

func workflowReply(streams IO, f *app.Application, result app.AdvanceResult, err error) (workflowConsumption, error) {
	value, viewErr := workflowConsumptionWithReplies(streams, f, result)
	if viewErr == nil && workflowConfinedBoundary(&value, err) {
		return value, nil
	}
	err = workflowOperationError(&value, errors.Join(err, viewErr))
	return value, err
}

// workflowConfinedBoundary presents a confined shell call, whose input is
// already admitted, at the host's MCP entry.
func workflowConfinedBoundary(value *workflowConsumption, err error) bool {
	var confined app.ShellConfinement
	if !errors.As(err, &confined) {
		return false
	}
	value.Boundary, value.MCPEntry = workflowMCPEntryBoundary, confined.Error()
	return true
}

func workflowSession(streams IO, f *app.Application) app.Session {
	inline := streams.inlineConfirmation
	callback := inline != nil && inline.callback != nil
	session := app.Session{
		ObserveOnly:         streams.consumerObserveOnly,
		ClaimOnly:           streams.consumerClaimOnly,
		RefreshObservations: !callback && streams.nativeTool == "drive",
		WakeExecutions:      streams.consumerWake,
	}
	requestCtx := streams.Context
	if streams.consumerResponse != nil {
		requestCtx = streams.consumerResponse.ctx
	}
	if streams.nativeTool != "" && requestCtx != nil {
		session.ReportDuties = func(status string, duties []string) {
			if len(duties) == 0 {
				mcp.NoteDuty(requestCtx, status)
				return
			}
			slices.Sort(duties)
			mcp.NoteDuty(requestCtx, strings.Join(slices.Compact(duties), "、"))
		}
	}
	if !session.ObserveOnly && !callback && streams.nativeSource != nil && streams.nativeSource.Agent == "" {
		response := streams.consumerResponse
		if response == nil {
			ctx := streams.Context
			if ctx == nil {
				ctx = context.Background()
			}
			response = &workflowResponse{ctx: ctx}
		}
		session.ReceiveOperations = response.receive
	}
	if streams.consumerResponse != nil {
		session.ResponsePending = streams.consumerResponse.pending
		if !session.ObserveOnly {
			session.ResumeRepair = func(ctx context.Context, binding *app.RepairBinding, result app.AdvanceResult) (bool, error) {
				return receiveRepairedWorkflow(ctx, streams, f, binding, result)
			}
		}
		session.Respond = func(result app.AdvanceResult, err error) {
			if !streams.consumerResponse.pending() {
				return
			}
			streams.consumerResponse.deliver(workflowReply(streams, f, result, err))
		}
	}
	if caller, err := workflowCaller(streams); err == nil {
		session.Provider, session.Parent = caller.Provider, caller.Session
		session.Caller = caller
		if source, err := host.Lookup(caller.Provider); err == nil && source.CommandCell != nil && session.ReceiveOperations != nil {
			session.NativeStart = sync.OnceValue(func() bool {
				return f.HasControllerProgram(source, caller)
			})
		}
	}
	if session.ObserveOnly {
		return session
	}
	if callback {
		session.InteractionRun = inline.callback.run.id
	} else if streams.reopen != "" {
		session.InteractionRun, _, _ = app.WorkIdentity(streams.reopen)
	} else if streams.show.Item != "" || inline != nil && inline.forward == nil {
		session.InteractionRun = f.RunID()
	}
	session.WakeParent = streams.nativeWake
	// A native display can arrive after its tool returned. The connection
	// still owns its children, but starting another requires a fresh parent call.
	canWake := session.WakeParent != nil && inline != nil && inline.forward != nil
	if (!callback || canWake) && streams.nativeChild != nil && streams.supportsNativeChild(session.Provider) {
		if !callback {
			session.NativeStart = streams.nativeChildStart
		}
		session.Perform = func(ctx context.Context, operation workflow.ExecutionOperation) (workflow.ExecutionObservation, error) {
			if !streams.supportsNativeChild(operation.Provider) {
				return workflow.ExecutionObservation{}, fmt.Errorf("HOST_SUBAGENT_UNAVAILABLE: original native operation channel is unavailable")
			}
			body, err := streams.nativeChild(ctx, operation)
			var fact workflow.ExecutionObservation
			if err != nil {
				// Only the connection's own cancellation carries no execution
				// evidence. A wrapped error can prove a stop was never sent.
				if err == ctx.Err() {
					return fact, err
				}
				fact = harness.ExecutionOperationErrorFact(operation, err)
			} else if err := json.Unmarshal(body, &fact); err != nil {
				return fact, err
			} else if fact.StopNotSent {
				return fact, fmt.Errorf("undelivered stop requires verified transport evidence")
			}
			caller, _ := workflowCaller(streams)
			return f.Dependencies().VerifyExecutionObservation(operation, fact, caller)
		}
	}
	session.InteractionInput = func(root, runID string) string {
		return workflowNativeReplyDirectory(root, runID, workflowRepliesPayload)
	}
	var shown sync.Map
	reopen := streams.reopen
	streams.reopen = ""
	session.Interact = func(ctx context.Context, owner *app.Application, run app.Run, hold func()) (_ bool, interactionErr error) {
		if callback {
			receipt := inline.callback
			if receipt.run.id != run.RunID || receipt.run.root != owner.Root() {
				return false, nil
			}
			if receipt.completed != nil {
				if !inline.awaitingReceipt() || !receipt.beginInteraction() {
					return false, nil
				}
				defer func() { receipt.endInteraction(interactionErr) }()
			}
		}
		defer func() {
			wakeForQuestion(ctx, streams, session, &shown, run.RunID, owner.Root(), interactionErr)
		}()
		current := streams
		current.holdInteraction = hold
		current.Context = ctx
		current.replyRoot = owner.Root()
		if streams.nativeConfirmation != nil {
			current.nativeForm = func(value any) error { return streams.nativeConfirmation(ctx, owner.Root()+"\x00"+run.RunID, value) }
		}
		ready, changed, err := owner.RelayNativeCommands(session.Caller)
		boundary := &workflowNativeCommandProblems{}
		if err != nil && !errors.As(err, &boundary.problems) {
			return changed, err
		}
		defer func() {
			if len(boundary.problems) != 0 {
				boundary.interaction = interactionErr
				interactionErr = boundary
			}
		}()
		if changed {
			return true, nil
		}
		if pending, changed, err := resumeWorkflowSubmission(current, owner); pending || err != nil {
			return changed, err
		}
		current.userReply = &workflowUserReply{}
		if !callback && current.nativeCommand != nil && len(ready) != 0 {
			hold()
			for _, intent := range ready {
				admitted, err := executeDirectNativeCommand(current, owner, session.Caller, intent)
				if err != nil {
					if boundary.problems == nil {
						boundary.problems = app.NativeCommandProblems{}
					}
					boundary.problems.Add(intent, err)
				}
				changed = changed || admitted
				if admitted || ctx.Err() != nil {
					break
				}
			}
		}
		if changed {
			return true, nil
		}
		if changed, err := relayWorkflowNativeInteractions(current, owner.Root(), run); err != nil || changed {
			return changed, err
		}
		// Interactions are serialized per run. Only this run's first
		// decision check may use the caller's request to reopen.
		if run.RunID == session.InteractionRun {
			current.reopen, reopen = reopen, ""
		}
		if changed, err := confirmPendingWorkflowDecisions(current, owner, run); err != nil || changed {
			if current.userReply.closedGroup() && ctx.Err() == nil {
				return false, harness.ErrNativeFormDismissed
			}
			var required *workflowControlFeedbackRequired
			if errors.As(err, &required) && required.show == nil && workflowConfirmationMarker(workflowHostFeedback, required.sources) != "" {
				err = app.UndisplayedDecisions{Cause: err}
			}
			return changed, err
		}
		dismissed, err := harness.DismissedNativeForms(filepath.Join(owner.Root(), app.EngineNamespace, run.RunID))
		if len(dismissed) != 0 {
			return false, harness.ErrNativeFormDismissed
		}
		return false, err
	}
	return session
}

// wakeForQuestion asks the idle original parent for a step that shows a
// question its answered call can no longer return. shown keeps the last
// question of each run, so one question wakes the parent once. Without a wake
// channel the question waits for the parent's next drive.
func wakeForQuestion(ctx context.Context, streams IO, session app.Session, shown *sync.Map, runID, root string, err error) {
	var feedback *workflowControlFeedbackRequired
	if !errors.As(err, &feedback) || session.WakeParent == nil || streams.inlineConfirmation != nil && streams.inlineConfirmation.forward != nil {
		return
	}
	if previous, _ := shown.Swap(runID, err.Error()); previous == err.Error() {
		return
	}
	if response := streams.consumerResponse; response != nil && !response.pending() {
		_ = session.WakeParent(ctx, app.NativeStartRequirement{Root: root, RunID: runID, Provider: session.Provider, Parent: session.Parent})
	}
}

func executeDirectNativeCommand(streams IO, owner *app.Application, caller host.Call, next workflow.HostActionIntent) (bool, error) {
	intent, err := owner.ClaimNativeCommand(next.ActionID, caller)
	if err != nil || intent == nil {
		return false, err
	}
	delivery := intent.Delivery
	command := intent.NativeCommand
	app.BindNativeCommandCancellation(streams.Context)
	callErr := streams.nativeCommand(streams.Context, map[string]any{
		"root": owner.Root(), "session": command.Parent, "command": command.Command, "workspace": command.Workspace,
		"turn": delivery.Turn, "callId": delivery.NativeCall, "resultPath": delivery.ResultPath, "marker": app.NativeCommandMarker(*intent),
		"editCheck": command.EditCheck,
	})
	found, changed, err := owner.AdmitNativeCommandReceipt(*intent)
	if found {
		return changed, nil
	}
	if streams.Context.Err() != nil && err == nil {
		// An interrupted delivery can still publish its actual native terminal
		// result. The existing consumer keeps observing the signed action.
		return false, nil
	}
	return false, errors.Join(callErr, err, fmt.Errorf("HOST_COMMAND_UNRESOLVED: the original native command has no terminal receipt"))
}

// An issued batch carries its original diagnosis alongside its operations.
// Transport-level failure would discard that batch before the native bridge sees it.
func workflowOperationError(value *workflowConsumption, err error) error {
	if err == nil || len(value.Operations) == 0 {
		return err
	}
	if value.Blocked == nil {
		value.Blocked = map[string]string{}
	}
	value.Blocked[value.Run.RunID] = err.Error()
	value.Boundary = workflowBlocked
	return nil
}

func workflowConsumptionFrom(result app.AdvanceResult) workflowConsumption {
	value := workflowConsumption{
		Acceptance: result.Acceptance,
		Blocked:    maps.Clone(result.Blocked),
		Operations: result.Operations,
		Silent:     result.Silent,
		Children:   map[string]workflowConsumption{},
		Run:        result.Run,
	}
	if value.Blocked == nil {
		value.Blocked = maps.Clone(result.Run.Blocked)
	}
	value.Boundary = result.Boundary()
	for _, id := range slices.Sorted(maps.Keys(result.Children)) {
		if slices.Contains(result.Run.ReplacedChildRunIDs, id) {
			continue
		}
		run := result.Children[id]
		child := workflowConsumption{
			Run:      run,
			Blocked:  maps.Clone(run.Blocked),
			Boundary: (app.AdvanceResult{Run: run}).Boundary(),
		}
		child.projectInteraction(result.InteractionErrors[id], result.Failures[id])
		if child.Blocked[id] == "" {
			delete(value.Blocked, id)
		}
		value.Children[id] = child
		// The host presentation belongs to the receiving parent. The original
		// question and its text stay together on the child.
		if value.Boundary == workflowBlocked && (child.Boundary == workflowHostFeedback || child.Boundary == workflowHostConfirmationBoundary) {
			value.Boundary = child.Boundary
		}
	}
	value.projectInteraction(result.InteractionErrors[result.Run.RunID], result.Failures[result.Run.RunID])
	return value
}

// projectInteraction translates a response for the host and removes its
// duplicate diagnostic. Independent execution failures stay on the run, and so
// does failure, the reason why the run itself cannot go on.
func (value *workflowConsumption) projectInteraction(err, failure error) {
	if err == nil {
		return
	}
	var commands *workflowNativeCommandProblems
	if errors.As(err, &commands) {
		err = commands.interaction
	}
	var confirmation *workflowHostConfirmation
	var replyRequired *mcp.FormReplyRequired
	var unanswered *mcp.FormUnanswered
	var control *workflowControlFeedbackRequired
	switch {
	case errors.Is(err, harness.ErrNativeFormDismissed):
		// A dismissed form remains available as a decision.
	case errors.As(err, &confirmation):
		value.HostConfirmations = append(value.HostConfirmations, confirmation)
		value.Boundary = workflowHostConfirmationBoundary
	case errors.As(err, &replyRequired):
		value.Boundary, value.Feedback = workflowUserReplyBoundary, replyRequired.Error()
	case errors.As(err, &unanswered):
		value.Boundary, value.FeedbackProblem = workflowHostFeedback, workflowUnansweredText(unanswered, workflowDriveAgain)
		value.interactionFailure = errors.New(value.FeedbackProblem)
	case errors.As(err, &control):
		value.Boundary = workflowHostFeedback
		value.Feedback, value.FeedbackProblem, value.FeedbackSources = control.feedback, control.problem, control.sources
		value.inlineDisplay = control.display
		if control.show != nil {
			value.Work = append(value.Work, *control.show)
		}
	case err != nil:
		value.interactionFailure = err
		return
	}
	if failure == nil {
		delete(value.Blocked, value.Run.RunID)
		value.Run.Blocked = maps.Clone(value.Run.Blocked)
		delete(value.Run.Blocked, value.Run.RunID)
	}
}

// workflowNativeContinuationFor projects the current original parent's next
// transport boundary from the same snapshots returned with its issued work.
func workflowNativeContinuationFor(streams IO, root string, operations []workflow.ExecutionOperation, runs ...workflowConsumption) *workflowNativeContinuation {
	if !workflowCodeModeConfirmation(streams) {
		return nil
	}
	caller, err := workflowCaller(streams)
	if err != nil || caller.Agent != "" || caller.Session == "" {
		return nil
	}
	owners := map[string]workflowConsumption{}
	for _, run := range runs {
		owners[run.Run.RunID] = run
	}
	var collect func(workflowConsumption)
	collect = func(value workflowConsumption) {
		if _, exists := owners[value.Run.RunID]; !exists {
			owners[value.Run.RunID] = value
		}
		for _, child := range value.Children {
			collect(child)
		}
	}
	for _, run := range runs {
		collect(run)
	}
	continuation := &workflowNativeContinuation{}
	wait := &workflowNativeWait{Root: root, Parent: caller.Session}
	skipWait := map[workflow.ExecutionRef]bool{}
	var deferred []workflow.ExecutionRef
	for id, owner := range owners {
		switch owner.Boundary {
		case workflowAsk, workflowHostConfirmationBoundary, workflowUserReplyBoundary, workflowHostFeedback:
			continuation.ReturnToCaller = true
		}
		// A pending abort remains the foreground boundary for native observations of that run.
		if slices.ContainsFunc(owner.Run.PendingAsks, func(ask app.PendingAskFace) bool { return ask.Control == workflow.ControlAbort }) {
			delete(owners, id)
			continue
		}
		for id, intent := range owner.Run.AdapterIntents {
			if intent.Terminate != nil && (owner.Blocked[id] != "" || owner.Run.Blocked[id] != "") {
				skipWait[intent.Terminate.Execution] = true
			}
		}
	}
	add := func(ref workflow.ExecutionRef) {
		owner, exists := owners[ref.RunID]
		if exists && !workflowFinished(owner.Run.Status) && owner.Blocked[ref.RunID] == "" &&
			owner.Blocked[ref.ExecutionID] == "" && owner.Run.Blocked[ref.ExecutionID] == "" && !skipWait[ref] {
			wait.Executions = append(wait.Executions, ref)
			skipWait[ref] = true
		}
	}
	for _, operation := range operations {
		if operation.Kind == workflow.ExecutionObserve && operation.Provider == caller.Provider && operation.Parent == caller.Session {
			add(operation.Ref)
		}
	}
	for _, operation := range operations {
		if operation.Kind == workflow.ExecutionStart {
			skipWait[operation.Ref] = true
		}
	}
	for _, owner := range owners {
		for _, attempt := range owner.Run.Attempts {
			execution, ok := attempt.CurrentExecution()
			if !ok || execution.Parent != caller.Session || attempt.Choice == nil || attempt.Choice.Provider != caller.Provider ||
				execution.ClaimRevision == 0 || execution.RetiredReason != "" {
				continue
			}
			ref := workflow.ExecutionRef{RunID: owner.Run.RunID, Task: attempt.Task, Generation: attempt.Generation, AttemptID: attempt.ID, ExecutionID: execution.ID}
			if !execution.Stopped() {
				add(ref)
			} else if !caller.Source.ChildOperationsUnavailable && !workflowFinished(owner.Run.Status) && !skipWait[ref] && owner.Blocked[ref.RunID] == "" &&
				execution.StopRequestID == "" && execution.Observed != nil && execution.Observed.Kind == workflow.ExecutionStartDeferred {
				deferred = append(deferred, ref)
			}
		}
	}
	if len(wait.Executions) == 0 {
		if len(deferred) == 0 {
			if continuation.ReturnToCaller {
				return continuation
			}
			return nil
		}
		wait.Executions = deferred
		wait.StartDelayMillis = app.DeferredStartRecheck.Milliseconds()
	}
	continuation.Wait = wait
	return continuation
}

func workflowConsumptionWithReplies(streams IO, f *app.Application, result app.AdvanceResult) (workflowConsumption, error) {
	value := workflowConsumptionFrom(result)
	value.programShows = programShowsConfirmation(streams)
	attachNativeQuestionFeedback(&value, f.Root())
	if err := collectWorkflowUserReplies(&value, streams, f, f.Root(), result.Run.RunID); err != nil {
		return value, err
	}
	if value.Run.Status == "COMPLETE" {
		var err error
		if value.WorkerAnswers, err = workflowWorkerAnswers(f.Root(), value.Run); err != nil {
			return value, err
		}
	}
	if value.UserReply != nil && !value.UserReply.Accepted && result.InteractionErrors[result.Run.RunID] == nil {
		value.Boundary = workflowUserReplyBoundary
	}
	for id, child := range value.Children {
		child.programShows = value.programShows
		attachNativeQuestionFeedback(&child, f.Root())
		if err := collectWorkflowUserReplies(&child, streams, nil, f.Root(), id); err != nil {
			return value, err
		}
		if child.UserReply != nil && !child.UserReply.Accepted && result.InteractionErrors[id] == nil {
			child.Boundary = workflowUserReplyBoundary
		}
		value.Children[id] = child
	}
	work, err := workflowWork(streams, f, value.controlRuns())
	if err != nil {
		return value, err
	}
	if err := collectReplacedChildReplies(&value, streams, f.Root()); err != nil {
		return value, err
	}
	value.Work = append(work, value.displayWork()...)
	value.Run = f.ReadOutcome(value.Run)
	return value, nil
}

func attachNativeQuestionFeedback(value *workflowConsumption, root string) {
	run := filepath.Join(root, app.EngineNamespace, value.Run.RunID)
	text := value.diagnosticText()
	if err := harness.NativeAnswerFailures(run); err != nil {
		*text = strings.TrimSpace(*text + "\n" + err.Error())
	}
}

// A display receipt covers the exact prepared body. Diagnostics keep their
// original sources and accompany that body in the problem description.
func (value *workflowConsumption) diagnosticText() *string {
	if workflowConfirmationMarker(value.Boundary, value.FeedbackSources) != "" {
		return &value.FeedbackProblem
	}
	return &value.Feedback
}

func workflowConfirmationMarker(boundary string, sources []map[string]string) string {
	if boundary != workflowHostFeedback {
		return ""
	}
	for _, source := range sources {
		if marker := source[workflowPreparedConfirmation]; marker != "" {
			return marker
		}
	}
	return ""
}
