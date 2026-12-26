package harness

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"iter"
	"maps"
	"os"
	"path"
	"path/filepath"
	"strings"

	"formal-gates/internal/atomicfile"
	"formal-gates/internal/engine/definition"
	"formal-gates/internal/engine/vcs"
	"formal-gates/internal/engine/workflow"
	"formal-gates/internal/host"
	"formal-gates/internal/jsondoc"
	"formal-gates/internal/mcp"
	"formal-gates/internal/validate"
)

// The only model-provided payload in the parent is this fixed loader. The
// dynamic tool returns the embedded worker program with one issued operation.
const codexDispatchCell = `await new (Object.getPrototypeOf(async()=>{}).constructor)(await tools.gates__dispatch({}))()`

func codexDispatchDeclaration() map[string]any {
	tool := map[string]any{
		"type": "function", "name": "dispatch",
		"description": "Returns the operation the program issued for this turn. Call it only from the Code Mode cell given in this turn's instructions.",
		"inputSchema": map[string]any{
			"type": "object", "additionalProperties": false,
			"properties": map[string]any{"receipt": map[string]any{"type": "string"}},
		},
	}
	return map[string]any{"type": "namespace", "name": "gates", "description": "Parent operation channel", "tools": []any{tool}}
}

type codexDispatch struct {
	operation    workflow.ExecutionOperation
	descriptor   host.Descriptor
	services     ExecutionServices
	child        hostWorkerRead
	accept       func(workflow.ExecutionObservation) error
	prompt, turn string
	loaded       bool
	early        []map[string]any
	answered     bool
	fact         workflow.ExecutionObservation
	done         chan error
}

type codexParentReceipt struct {
	ThreadID, RequestDigest, Transcript string
	// Interrupted names the earlier turn of the same delivery this one replaces.
	Interrupted   string
	Blocked       []string
	Operation     workflow.ExecutionOperationKind
	StartDelivery uint64
	Turn          struct{ ID string }
	replaced      bool
	// declined marks a completed turn that called no tool.
	declined bool
}

func readCodexParentReceipts(directory, parent, requestDigest string, read func(string) ([]byte, error)) (string, map[string]*codexParentReceipt, error) {
	entries, err := os.ReadDir(directory)
	if err != nil {
		return "", nil, err
	}
	var path string
	turns := make(map[string]*codexParentReceipt)
	for _, entry := range entries {
		name := entry.Name()
		if !strings.HasPrefix(name, "native-parent-") || !strings.HasSuffix(name, ".json") {
			continue
		}
		raw, err := read(filepath.Join(directory, name))
		if err != nil {
			return "", nil, err
		}
		var record codexParentReceipt
		if json.Unmarshal(raw, &record) != nil || record.ThreadID != parent || record.RequestDigest != requestDigest ||
			record.Turn.ID == "" || name != "native-parent-"+record.Turn.ID+".json" || record.Transcript == "" ||
			path != "" && !vcs.SamePath(record.Transcript, path) {
			return "", nil, fmt.Errorf("Codex parent turn differs from its original dispatch")
		}
		path = cmp.Or(path, record.Transcript)
		turns[record.Turn.ID] = &record
	}
	for _, record := range turns {
		if prior := turns[record.Interrupted]; prior != nil {
			prior.replaced = true
		}
	}
	return path, turns, nil
}

// CodexParentUsage shares each original rollout within the app's cost sample.
// Dispatch receipts and interruption links belong to individual executions.
func CodexParentUsage(read, readShared func(string) ([]byte, error)) func(directory, parent, requestDigest string) (host.Usage, error) {
	var sampledParent, path string
	var stopped map[string]bool
	var usage func(iter.Seq[string]) (host.Usage, error)
	var sampleErr error
	return func(directory, parent, requestDigest string) (host.Usage, error) {
		transcript, turns, err := readCodexParentReceipts(directory, parent, requestDigest, read)
		if err != nil {
			return host.Usage{}, err
		}
		if len(turns) == 0 {
			return host.Usage{}, fmt.Errorf("Codex parent has no recorded dispatch turn")
		}
		if sampledParent != parent || !vcs.SamePath(path, transcript) {
			sampledParent, path = parent, transcript
			var thread host.CodexThread
			thread, usage, sampleErr = host.ReadCodexParentUsage(path, parent, readShared)
			stopped = make(map[string]bool, len(thread.Turns))
			for _, turn := range thread.Turns {
				stopped[turn.ID] = hostStoppedTurn(turn)
			}
		}
		if sampleErr != nil {
			return host.Usage{}, sampleErr
		}
		for id, record := range turns {
			if ended, found := stopped[id]; !found || !ended && !record.replaced {
				return host.Usage{}, fmt.Errorf("Codex parent dispatch has no final usage yet")
			}
		}
		return usage(maps.Keys(turns))
	}
}

func (p *codexParent) dispatchReply(caller host.Call, params map[string]any) (*nativeReply, error) {
	task := p.current
	if task == nil || params["namespace"] != "gates" || params["tool"] != "dispatch" ||
		caller.Turn != task.turn || !strings.HasPrefix(caller.CallID, "exec-") {
		return codexToolResult(false, "No active parent dispatch for this call"), nil
	}
	args, ok := params["arguments"].(map[string]any)
	if !ok {
		return codexToolResult(false, "Parent operation requires an arguments object"), nil
	}
	if err := checkCodexDispatchCell(p.transcript, p.id, task.turn); err != nil {
		return codexToolResult(false, err.Error()), nil
	}
	if len(args) == 0 && !task.loaded {
		op := task.operation
		if err := p.check(p.root, op); err != nil {
			return codexToolResult(false, err.Error()), nil
		}
		input := map[string]any{"execution": op.Ref, "requestDigest": op.RequestDigest, "operation": op.Kind}
		if op.Kind == workflow.ExecutionStart {
			input["locator"], input["startDelivery"] = op.Locator, op.StartDelivery
			input["choice"] = map[string]string{"model": op.Choice.Model, "reasoningEffort": op.Choice.ReasoningEffort}
		} else {
			input["reference"] = map[string]any{"payload": map[string]string{"agentPath": task.child.reference.AgentPath}}
		}
		switch op.Kind {
		case workflow.ExecutionSend:
			input["message"], input["messageId"] = op.Message, op.MessageID
		case workflow.ExecutionStop:
			input["controlRequestId"], input["stopDelivery"] = op.ControlRequestID, op.StopDelivery
		default:
			input["request"] = map[string]string{"prompt": task.prompt}
		}
		body, err := json.Marshal(map[string]any{"sourceTool": "gates__dispatch", "operation": input})
		if err != nil {
			return nil, err
		}
		task.loaded = true
		return codexToolResult(true, "const input = "+string(body)+"\n"+validate.CodexWorkerProgram()), nil
	}
	raw := nativeSelectionString(args["receipt"])
	var receipt workflow.ExecutionObservation
	if !task.loaded || task.answered || len(args) != 1 || json.Unmarshal([]byte(raw), &receipt) != nil {
		return codexToolResult(false, "Invalid parent operation receipt"), nil
	}
	op := task.operation
	if (receipt.Kind != "" || receipt.Operation != "") && !answersOperation(receipt, op) {
		return codexToolResult(false, "Receipt differs from its original execution"), nil
	}
	if receipt.Operation != "" && receipt.Operation != op.Kind ||
		op.Kind == workflow.ExecutionSend && receipt.Operation == "" && receipt.Kind != workflow.ExecutionMessageAccepted ||
		op.Kind == workflow.ExecutionStop && receipt.Operation == "" && receipt.Kind != workflow.ExecutionStopAccepted {
		return codexToolResult(false, "Expected original operation receipt"), nil
	}
	err := task.finish(p, receipt, nil)
	if err != nil && !(task.accept == nil && errors.Is(err, host.ErrInvocationPending)) {
		return codexToolResult(false, err.Error()), nil
	}
	return codexToolResult(true, "OK"), nil
}

// checkCodexDispatchCell admits a parent operation only from the running
// newest turn of the parent's rollout while its dispatch cell awaits output.
func checkCodexDispatchCell(transcript, session, turnID string) error {
	thread, err := host.ReadCodexNewestTurn(transcript, session)
	if err != nil {
		return err
	}
	if err := thread.ValidateIdentity(session, ""); err != nil {
		return err
	}
	if len(thread.Turns) > 0 {
		turn := thread.Turns[len(thread.Turns)-1]
		if turn.ID == turnID && turn.State == "running" && len(turn.Tools) > 0 {
			call := turn.Tools[len(turn.Tools)-1]
			if isCodexDispatchCell(call) && call.OutputLen() == 0 {
				return nil
			}
		}
	}
	return fmt.Errorf("Codex operation requires the original parent Code Mode cell")
}

func isCodexDispatchCell(call host.CodexToolCall) bool {
	return call.Type == "custom_tool_call" && (call.Namespace == "" || call.Namespace == "functions") &&
		call.Name == "exec" && strings.TrimSpace(call.Input) == codexDispatchCell
}

// codexParentStartEvidence recovers a start from its dispatch turns. Missing
// evidence keeps the start pending; damaged or foreign evidence is an error.
// Neither permits another launch. A returned receipt names the turn to
// replace: an interrupted one still needs the parent's confirmation, while a
// declined one proves that its delivery never ran.
func codexParentStartEvidence(op workflow.ExecutionOperation, home, prompt string) (workflow.ExecutionObservation, *codexParentReceipt, error) {
	var none workflow.ExecutionObservation
	pending := func(reason string) (workflow.ExecutionObservation, *codexParentReceipt, error) {
		return none, nil, fmt.Errorf("Codex start delivery %d %s: %w", op.StartDelivery, reason, host.ErrInvocationPending)
	}
	if op.StartDelivery == 0 || !op.Reference.Empty() || op.StopDelivery != 0 ||
		op.ControlRequestID != "" && !op.ObservesStop() ||
		op.Kind != workflow.ExecutionStart && op.Kind != workflow.ExecutionObserve {
		return pending("has no observed child")
	}
	transcript, records, err := readCodexParentReceipts(op.Directory, op.Parent, op.RequestDigest, atomicfile.ReadFile)
	if err != nil {
		return none, nil, err
	}
	fresh := op.Kind == workflow.ExecutionStart
	replaced := make(map[string]bool)
	for id, record := range records {
		if record.StartDelivery == 0 || record.StartDelivery == op.StartDelivery {
			fresh = false
		}
		if record.Operation != workflow.ExecutionStart || record.StartDelivery > op.StartDelivery {
			return pending("is followed by another parent operation in turn " + id)
		}
		if record.replaced {
			replaced[id] = record.StartDelivery == op.StartDelivery
			delete(records, id)
		}
	}
	if fresh {
		return none, nil, nil
	}
	if len(records) == 0 {
		return pending("has no recorded dispatch turn")
	}
	parents, err := host.ReadCodexParentRollouts(home, op.Parent)
	if err != nil {
		return none, nil, fmt.Errorf("read the Codex parent rollout: %w", err)
	}
	if len(parents) != 1 {
		return pending("has several parent rollouts")
	}
	parent := parents[0]
	if !vcs.SamePath(parent.Path, transcript) {
		return none, nil, fmt.Errorf("Codex parent rollout %s differs from its dispatch receipt %s", parent.Path, transcript)
	}
	// A lone start may lack a delivery ID. Otherwise the issued turn must
	// follow every completed predecessor in the original rollout.
	loneStart := len(records) == 1
	declined := 1
	var turn host.CodexTurn
	for _, current := range parent.Turns {
		record := records[current.ID]
		if record == nil {
			if replaced[current.ID] && current.State == "completed" {
				declined++
			}
			continue
		}
		if current.Model == "" {
			return pending("has no recorded configuration for turn " + current.ID)
		}
		if !vcs.SamePath(current.Workspace, op.Workspace) {
			return none, nil, fmt.Errorf("Codex turn %s workspace differs from its issued start", current.ID)
		}
		if err := current.CheckSelection(op.Provider, op.Choice.Model, op.Choice.ReasoningEffort); err != nil {
			return none, nil, fmt.Errorf("Codex turn %s: %w", current.ID, err)
		}
		if record.StartDelivery == op.StartDelivery || record.StartDelivery == 0 && loneStart {
			turn = current
			break
		}
		if current.State != "completed" {
			return pending("follows unfinished turn " + current.ID)
		}
		delete(records, current.ID)
	}
	if turn.ID == "" || len(records) != 1 {
		return pending("has no dispatch turn in the parent rollout")
	}
	if len(parent.DynamicCalls[turn.ID]) != 0 || len(parent.NativeCalls[turn.ID]) != 0 || len(parent.OpenMCPCalls[turn.ID]) != 0 ||
		!codexNoChildLaunch(op.Locator, prompt, parents, turn.ID) {
		return pending("may have reached its child in turn " + turn.ID)
	}
	record := records[turn.ID]
	if op.Kind == workflow.ExecutionObserve && op.ControlRequestID == "" && len(turn.Tools) == 0 && turn.ID == parent.Turns[len(parent.Turns)-1].ID &&
		(turn.State == "running" || turn.State == "interrupted") {
		return none, record, nil
	}
	record.declined = turn.State == "completed" && len(turn.Tools) == 0 && len(record.Blocked) == 0
	if record.declined && op.ControlRequestID == "" && declined < nativeStartAttempts {
		return none, record, codexChildAbsent(home, op)
	}
	if record.declined {
		return refusedCodexStart(op, home, parent, fmt.Sprintf("Codex parent turn ended without running the issued operation in %d attempts", declined))
	}
	if turn.State != "completed" || len(turn.Tools) != 1 || !isCodexDispatchCell(turn.Tools[0]) || turn.Tools[0].OutputLen() == 0 {
		return pending("has no finished dispatch cell in turn " + turn.ID)
	}
	if len(record.Blocked) == 0 {
		return pending("ended without a child or a recorded refusal in turn " + turn.ID)
	}
	return refusedCodexStart(op, home, parent, codexBlockedReason(record.Blocked))
}

// refusedCodexStart settles a delivery that created no child and needs the
// user's recovery decision.
func refusedCodexStart(op workflow.ExecutionOperation, home string, parent host.CodexThread, reason string) (workflow.ExecutionObservation, *codexParentReceipt, error) {
	if err := codexChildAbsent(home, op); err != nil {
		return workflow.ExecutionObservation{}, nil, err
	}
	fact := executionFact(op, workflow.ExecutionStartFailed, parent.Path, nil)
	fact.Operation, fact.StartDelivery = workflow.ExecutionStart, op.StartDelivery
	fact.FailureClass, fact.Reason = definition.FailureUserActionRequired, reason
	size, digest := parent.TranscriptPrefix()
	fact, err := validatedChildFact(fact.WithSourcePrefix(parent.Path, size, fmt.Sprintf("sha256:%x", digest)))
	return fact, nil, err
}

func codexBlockedReason(feedback []string) string {
	return "PreToolUse blocked a tool on this turn: " + strings.Join(feedback, "\n")
}

func codexNoChildLaunch(locator, prompt string, threads []host.CodexThread, turnID string) bool {
	wantedPath := path.Join("/root", locator)
	for _, thread := range threads {
		if thread.Children[wantedPath] != "" {
			return false
		}
		for _, spawn := range thread.SpawnAttempts {
			if spawn.AgentPath == wantedPath || spawn.TaskName == locator || prompt != "" && spawn.Prompt == prompt || spawn.Turn == turnID {
				return false
			}
		}
	}
	return true
}

// codexChildAbsent looks for the child independently of its parent's activity.
func codexChildAbsent(home string, op workflow.ExecutionOperation) error {
	id, err := host.FindCodexChildID(home, op.Parent, path.Join("/root", op.Locator))
	if errors.Is(err, host.ErrInvocationPending) {
		return nil
	}
	if err != nil {
		return err
	}
	return fmt.Errorf("Codex child %s exists without its parent record: %w", id, host.ErrInvocationPending)
}

// PreToolUse also covers nested Code Mode calls. Child dynamic requests
// additionally require their own registration and execution admission.
func (input codexToolHook) parentAllowed() bool {
	if input.Agent != "" {
		return input.Tool == host.WorkerTool
	}
	if !strings.HasPrefix(input.Call, "exec-") {
		return false
	}
	switch input.Tool {
	case "gatesdispatch":
		return true
	case "collaborationspawn_agent", "collaborationfollowup_task", "collaborationsend_message", "collaborationinterrupt_agent":
		return checkCodexDispatchCell(input.Path, input.Session, input.Turn) == nil
	}
	return false
}

// Only the serialized parent reader can establish that the original turn
// is no longer live. A rollout may have no terminal event on exit.
func (p *codexParent) confirmInterruptedStart(op workflow.ExecutionOperation, original *codexParentReceipt) error {
	result, err := p.client.request("thread/read", map[string]any{"threadId": p.id, "includeTurns": true})
	if err != nil {
		return err
	}
	thread := jsondoc.Get(result, "thread")
	turns := jsondoc.List(jsondoc.Get(thread, "turns"))
	if jsondoc.Get(thread, "id") != p.id || !vcs.SamePath(original.Transcript, p.transcript) ||
		!vcs.SamePath(jsondoc.Text(jsondoc.Get(thread, "path")), p.transcript) ||
		jsondoc.Get(jsondoc.Get(thread, "status"), "type") != "idle" || len(turns) == 0 {
		return fmt.Errorf("Codex parent %s did not confirm an idle original thread: %w", p.id, host.ErrInvocationPending)
	}
	last := turns[len(turns)-1]
	items := jsondoc.List(jsondoc.Get(last, "items"))
	if jsondoc.Get(last, "id") != original.Turn.ID || jsondoc.Get(last, "status") != "interrupted" ||
		len(items) != 1 || jsondoc.Get(items[0], "type") != "userMessage" {
		return fmt.Errorf("Codex turn %s did not confirm interruption before tool delivery: %w", original.Turn.ID, host.ErrInvocationPending)
	}
	return codexChildAbsent(codexBindingHome(p.runtime), op)
}

func (p *codexParent) drive(task *codexDispatch, replaced *codexParentReceipt) (err error) {
	op := task.operation
	p.current, task.turn = task, ""
	defer func() {
		p.current = nil
		err = answerCodexTurnRequests(p.client, &task.early, err)
	}()
	prompt := "Apply the authorized native subagent operation for this turn. Run the following JavaScript verbatim in one functions.exec Code Mode cell. Use functions.wait only if the cell yields. No other tools, file changes or work on the child task are authorized. If blocked, report the refusal without retrying. Then end your turn.\n\n" + codexDispatchCell
	params := codexTextTurn(p.id, prompt, op.Choice.Model, op.Choice.ReasoningEffort)
	params["cwd"] = op.Workspace
	opened, err := p.client.request("turn/start", params)
	if err != nil {
		return err
	}
	turn := jsondoc.Get(opened, "turn")
	task.turn = nativeSelectionString(jsondoc.Get(turn, "id"))
	if task.turn == "" {
		return fmt.Errorf("Codex did not acknowledge the parent operation turn")
	}
	record := map[string]any{"threadId": p.id, "turn": turn, "operation": op.Kind, "requestDigest": op.RequestDigest, "transcript": p.transcript}
	if op.Kind == workflow.ExecutionStart {
		record["startDelivery"] = op.StartDelivery
	}
	if replaced != nil {
		record["interrupted"] = replaced.Turn.ID
	}
	receipt := filepath.Join(op.Directory, "native-parent-"+task.turn+".json")
	if err := writeAtomicJSON(receipt, record); err != nil {
		return err
	}
	if err := answerCodexTurnRequests(p.client, &task.early, nil); err != nil {
		return err
	}
	var blocked []string
	for {
		message, err := p.client.receive(nil)
		if err != nil {
			return err
		}
		if codexEventTurn(message, p.id, task.turn) != task.turn {
			continue
		}
		body := jsondoc.Get(message, "params")
		switch jsondoc.Get(message, "method") {
		case "hook/completed":
			run := jsondoc.Get(body, "run")
			if nativeSelectionString(jsondoc.Get(run, "id")) == "" ||
				jsondoc.Get(run, "eventName") != "preToolUse" || jsondoc.Get(run, "status") != "blocked" {
				continue
			}
			for _, entry := range jsondoc.List(jsondoc.Get(run, "entries")) {
				if text := nativeSelectionString(jsondoc.Get(entry, "text")); jsondoc.Get(entry, "kind") == "feedback" && text != "" {
					blocked = append(blocked, text)
				}
			}
			// A refusal before the program was loaded proves no launch.
			if len(blocked) != 0 && !task.loaded {
				record["blocked"] = blocked
				if err := writeAtomicJSON(receipt, record); err != nil {
					return err
				}
			}
		case "turn/completed":
			// A native receipt takes precedence over a later parent failure.
			if task.answered {
				return nil
			}
			if _, err := codexTurnFailure(jsondoc.Get(body, "turn")); err != nil {
				return err
			}
			err := errors.New("Codex parent turn ended without a native operation receipt")
			if len(blocked) != 0 {
				return fmt.Errorf("%w. %s", err, codexBlockedReason(blocked))
			}
			return err
		}
	}
}

func codexBindingHome(binding map[string]any) string {
	return nativeSelectionString(jsondoc.Get(binding["environment"], "CODEX_HOME"))
}

func (task *codexDispatch) finish(p *codexParent, receipt workflow.ExecutionObservation, cause error) error {
	op := task.operation
	if cause != nil {
		if !task.loaded {
			cause = mcp.NativeChildBeforeWrite(op, cause)
		}
		receipt = ExecutionOperationErrorFact(op, cause)
	}
	fact, err := task.child.verifyChildObservation(op, receipt, task.descriptor, nil, task.services)
	if err == nil && task.accept != nil {
		err = task.accept(fact)
	} else if err == nil && p != nil {
		switch fact.Kind {
		case workflow.ExecutionStarted, workflow.ExecutionRunning:
			p.registerWorker(task.child.reference.Session)
		case workflow.ExecutionEnded:
			p.releaseWorker(task.child.reference.Session)
		case workflow.ExecutionStartUncertain:
			if denied, _, denialErr := codexParentStartEvidence(op, codexBindingHome(p.runtime), task.prompt); denied.Kind != "" {
				fact, err = denied, denialErr
			}
		}
	}
	if task.accept == nil {
		task.fact = fact
	}
	if p != nil {
		task.answered = true
		task.done <- err
	}
	return err
}

func (parents *CodexParents) Deliver(ctx context.Context, op workflow.ExecutionOperation, accept func(workflow.ExecutionObservation) error) error {
	if accept == nil || op.Kind != workflow.ExecutionSend && op.Kind != workflow.ExecutionStop {
		return fmt.Errorf("Codex delivery requires an issued message or stop and its receiver")
	}
	_, err := parents.dispatch(ctx, op, accept)
	return err
}

func (parents *CodexParents) Perform(ctx context.Context, op workflow.ExecutionOperation) (workflow.ExecutionObservation, error) {
	if op.Kind != workflow.ExecutionStart && op.Kind != workflow.ExecutionObserve {
		return workflow.ExecutionObservation{}, fmt.Errorf("Codex delivery requires its original receiver")
	}
	return parents.dispatch(ctx, op, nil)
}

func (parents *CodexParents) dispatch(ctx context.Context, op workflow.ExecutionOperation, accept func(workflow.ExecutionObservation) error) (workflow.ExecutionObservation, error) {
	var none workflow.ExecutionObservation
	if op.Provider != host.Codex || op.Parent == "" || op.Locator == "" || op.Material.Path == "" {
		return none, fmt.Errorf("Codex operation requires its original native parent and worker material")
	}
	decoded, err := jsondoc.Decode(op.Request)
	if err != nil {
		return none, err
	}
	request := jsondoc.Object(decoded)
	prompt, ok := request["prompt"].(string)
	if !ok && request["prompt"] != nil {
		return none, fmt.Errorf("Codex operation requires a text prompt")
	}
	if request["nativeCommands"] == true && !signedGrant(request).ControllerCommands() {
		return none, fmt.Errorf("HOST_PERMISSION_UNAVAILABLE: the native child requires an issued command handoff or confinement")
	}
	descriptor, err := host.Lookup(op.Provider)
	if err != nil {
		return none, err
	}
	stateDir := filepath.Dir(filepath.Dir(op.Material.Path))
	root := nativeSelectionString(jsondoc.Get(request["engine"], "root"))
	binding := jsondoc.Object(request["binding"])
	delete(binding, host.ExecutionGrantField)
	task := &codexDispatch{operation: op, descriptor: descriptor, services: parents.Services, prompt: prompt, accept: accept}
	if !op.Reference.Empty() || accept != nil {
		target, err := descriptor.ReadChildInvocation(op.Reference.Payload)
		if err != nil || op.Reference.Provider != op.Provider || !registeredChild(target, op.Provider, op.Parent) || target.AgentPath != "/root/"+op.Locator {
			return none, fmt.Errorf("Codex operation does not target its registered child")
		}
		task.child.reference = target
	}
	if accept == nil {
		live := parents.live(stateDir, op.Parent)
		if live == nil || op.Kind == workflow.ExecutionObserve {
			fact, _, err := task.observe(live, codexBindingHome(binding))
			if err != nil || fact.Kind != "" {
				return fact, err
			}
		}
	}
	p, err := parents.connect(ctx, root, stateDir, op.Parent, binding, op.Choice.Model, op.Choice.ReasoningEffort)
	if err == nil {
		task.done = make(chan error, 1)
		select {
		case <-ctx.Done():
			err = ctx.Err()
		case <-p.ctx.Done():
			err = context.Cause(p.ctx)
		case p.tasks <- task:
			select {
			case <-ctx.Done():
				return none, ctx.Err()
			case err := <-task.done:
				return task.fact, err
			}
		}
	}
	if op.Kind == workflow.ExecutionObserve && task.operation.Reference.Empty() {
		return none, err
	}
	err = task.finish(nil, none, err)
	return task.fact, err
}

// Only a missing launch or a disconnected live child needs a native call.
// The reader repeats this lookup at the send position, never carrying a retry
// decision across the queue.
func (task *codexDispatch) observe(p *codexParent, home string) (workflow.ExecutionObservation, *codexParentReceipt, error) {
	op := task.operation
	var none workflow.ExecutionObservation
	fact, err := task.child.verifyChildObservation(op, none, task.descriptor, nil, task.services)
	if errors.Is(err, host.ErrInvocationPending) && op.Reference.Empty() {
		return codexParentStartEvidence(op, home, task.prompt)
	}
	if err != nil {
		return fact, nil, err
	}
	session := task.child.reference.Session
	if fact.Kind == workflow.ExecutionEnded && p != nil {
		p.releaseWorker(session)
	}
	if op.Kind == workflow.ExecutionObserve && op.ControlRequestID == "" &&
		(fact.Kind == workflow.ExecutionStarted || fact.Kind == workflow.ExecutionRunning) &&
		(p == nil || !p.connected(session)) {
		task.operation.Reference = fact.Reference
		return none, nil, nil
	}
	return fact, nil, nil
}

func (p *codexParent) connected(session string) bool {
	_, ok := p.workers.Load(session)
	return ok
}

func (p *codexParent) run(task *codexDispatch) {
	var err error
	defer func() {
		if errors.Is(err, errNativeOutputClosed) {
			p.cancel(err)
		}
	}()
	var replaced *codexParentReceipt
	if task.accept == nil {
		task.fact, replaced, err = task.observe(p, codexBindingHome(p.runtime))
		if err == nil && replaced != nil {
			if !replaced.declined {
				err = p.confirmInterruptedStart(task.operation, replaced)
			}
			if err == nil {
				task.operation.Kind = workflow.ExecutionStart
			}
		}
	}
	if err != nil || task.fact.Kind != "" {
		task.done <- err
		return
	}
	for {
		if err = p.check(p.root, task.operation); err != nil {
			break
		}
		err = p.drive(task, replaced)
		if task.answered {
			return
		}
		if replaced = task.declinedTurn(codexBindingHome(p.runtime)); replaced == nil {
			break
		}
	}
	task.finish(p, workflow.ExecutionObservation{}, err)
}

// declinedTurn returns the receipt of the turn that just ended when it never
// ran the issued start and the same delivery may use another turn.
func (task *codexDispatch) declinedTurn(home string) *codexParentReceipt {
	_, receipt, err := codexParentStartEvidence(task.operation, home, task.prompt)
	if err != nil || receipt == nil || !receipt.declined || receipt.Turn.ID != task.turn {
		return nil
	}
	return receipt
}
