package cli

import (
	"cmp"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"slices"
	"sync"

	"formal-gates/internal/app"
	"formal-gates/internal/engine/workflow"
	"formal-gates/internal/harness"
	"formal-gates/internal/host"
	"formal-gates/internal/jsondoc"
	"formal-gates/internal/mcp"
)

type workflowWorkerInput struct {
	workflowNativeHook
	Parent      string                        `json:"parent,omitempty"`
	Root        string                        `json:"root"`
	RunID       string                        `json:"runId"`
	Operation   string                        `json:"operation"`
	ObserveOnly bool                          `json:"observeOnly,omitempty"`
	Wake        *workflowWorkerWake           `json:"wake,omitempty"`
	Execution   workflow.ExecutionRef         `json:"execution"`
	Observation workflow.ExecutionObservation `json:"observation,omitempty"`
	Arguments   json.RawMessage               `json:"arguments,omitempty"`
	// connectionRoot is the project the call arrived through. A child's own
	// calls start their search there, whatever root the child states.
	connectionRoot string
}

type workflowWorkerWake struct {
	Executions  []workflow.ExecutionRef `json:"executions"`
	Unavailable []workflow.ExecutionRef `json:"unavailable,omitempty"`
	Result      json.RawMessage         `json:"result"`
}

func (input workflowWorkerInput) runID() string {
	if input.Execution.RunID != "" {
		return input.Execution.RunID
	}
	return input.RunID
}

func runWorkflowWorker(args []string, streams IO) (int, error) {
	fs := newFlagSet("workflow worker", streams)
	input := workflowWorkerInput{}
	fs.StringVar(&input.Root, "root", "", "project directory; a child's own calls resolve its registered native caller")
	fs.StringVar(&input.Parent, "parent", "", "original caller identity for receiving pending operations")
	fs.StringVar(&input.RunID, "run-id", "", "original run identity")
	fs.StringVar(&input.Operation, "operation", "", "operations, input, workspace, submit, record or observe")
	fs.BoolVar(&input.ObserveOnly, "observe-only", false, "register the original observation without receiving execution work or interactions")
	execution := fs.String("execution-json", "", "exact execution reference")
	observation := fs.String("observation-json", "", "original native observation")
	arguments := fs.String("arguments", "", "original tool arguments")
	if code, err, done := parseFlagSet(fs, args, streams.Stdout); done {
		return code, err
	}
	if *execution != "" {
		if err := json.Unmarshal([]byte(*execution), &input.Execution); err != nil {
			return 1, err
		}
	}
	if *observation != "" {
		if err := json.Unmarshal([]byte(*observation), &input.Observation); err != nil {
			return 1, err
		}
	}
	input.Arguments = json.RawMessage(*arguments)
	value, err := callWorkflowWorker(input, streams)
	if reply, prepared := value.(mcp.ToolResult); prepared {
		value = reply.Program
	}
	return printValue(streams.Stdout, value, err)
}

func callWorkflowWorker(input workflowWorkerInput, streams IO) (any, error) {
	root := cmp.Or(input.Root, ".")
	if input.Operation == "hook" {
		return callWorkflowNativeHook(root, input.workflowNativeHook, streams)
	}
	caller, err := workflowCaller(streams)
	if err != nil {
		return nil, err
	}
	if input.Operation == "operations" {
		input.Root = root
		return receiveWorkflowOperations(input, streams, caller)
	}
	if input.Operation == "record" || input.Operation == "observe" {
		runID := input.runID()
		if runID == "" {
			return nil, fmt.Errorf("worker requires its original run identity")
		}
		f, err := streams.Application.Open(root, runID)
		if err != nil {
			return nil, err
		}
		if input.Operation == "record" {
			if input.RunID != "" && input.RunID != input.Execution.RunID {
				return nil, fmt.Errorf("native evidence run differs from its original execution")
			}
			var record harness.NativeEvidenceRecord
			if err := jsondoc.StrictDecode(input.Arguments, &record); err != nil {
				return nil, err
			}
			operation, err := f.ExecutionOperation(input.Execution)
			if err != nil {
				return nil, err
			}
			value, err := harness.RecordNativeEvidence(operation, caller, record, streams.Services)
			if err != nil {
				return nil, err
			}
			return value, nil
		}
		if input.Observation.Kind == "" {
			input.Observation.Kind = input.Observation.Operation.FailureObservationKind()
		}
		event, err := f.ExecutionObservation(input.Execution, input.Observation, caller)
		var events []workflow.Event
		if err == nil {
			events = append(events, event)
		} else if !errors.Is(err, host.ErrInvocationPending) {
			return nil, err
		}
		streams.consumerObserveOnly, streams.consumerClaimOnly = input.ObserveOnly, true
		value, err := consumeWorkflow(streams, f, root, runID, events...)
		var facts workflowHostFacts
		if value.Acceptance != nil {
			facts.Acceptance = value.Acceptance.Status
		}
		if err == nil && event.Execution != nil && value.Acceptance != nil &&
			value.Acceptance.Kind == string(workflow.KindExecutionObservation) && value.Acceptance.Status == "ACCEPTED" {
			binding, bindingErr := f.ExecutionBinding(input.Execution, event.Execution.Kind)
			if bindingErr != nil {
				return mcp.ToolResult{Program: facts}, bindingErr
			}
			facts.Binding = &binding
		}
		reply := workflowConversation{}
		if !input.ObserveOnly {
			if value.adds() {
				facts.Runs = map[string][]string{runID: value.childRuns()}
			}
			var requestErr error
			facts.Operations, requestErr = workflowHostOperations(value.Operations)
			err = errors.Join(err, requestErr)
			facts.NativeContinuation = workflowNativeContinuationFor(streams, f.Root(), value.Operations, value)
		}
		if input.ObserveOnly && len(value.Run.ExecutionOutages) != 0 || !input.ObserveOnly && !value.Silent {
			reply = value.conversation(nil, runID)
			facts.FeedbackDeliveries, facts.Answers = reply.deliveries, reply.answers
		}
		return mcp.ToolResult{Text: reply.text(), Program: facts}, err
	}
	if !harness.IsHostWorkerOperation(input.Operation) {
		return nil, fmt.Errorf("unknown worker operation %s", input.Operation)
	}
	f, operation, err := streams.Application.ResolveCallingWorker(streams.Context, input.connectionRoot, caller, true)
	if err != nil {
		return nil, err
	}
	if err := host.VerifyTool(streams.Context, caller, operation.Reference.Payload, streams.nativeTool, streams.nativeArguments); err != nil {
		return nil, err
	}
	read, err := harness.OpenHostWorker(operation, caller)
	if err != nil {
		return nil, err
	}
	if input.Operation == "input" {
		verify := func() (workflow.ExecutionOperation, error) {
			current, err := f.WorkerExecution(operation.Ref, caller)
			if err != nil {
				return current, err
			}
			return current, host.VerifyTool(streams.Context, caller, current.Reference.Payload, streams.nativeTool, streams.nativeArguments)
		}
		return read.InvokeInput(streams.Context, input.Arguments, verify, streams.Services)
	}
	if len(input.Arguments) == 0 {
		return nil, fmt.Errorf("worker operation requires original arguments")
	}
	return read.InvokeTool(streams.Context, input.Operation, input.Arguments, streams.Services)
}

// receiveWorkflowOperations claims the pending native work of the calling parent
// for every run it owns.
func receiveWorkflowOperations(input workflowWorkerInput, streams IO, caller host.Call) (any, error) {
	streams.consumerClaimOnly = true
	if caller.Session == "" || input.Parent != "" && input.Parent != caller.Session {
		return nil, fmt.Errorf("operations require the original calling parent")
	}
	owners, err := streams.Application.ParentRuns(input.Root, caller.Session, input.runID())
	if err != nil {
		return nil, err
	}
	if streams.consumerRuns == nil {
		streams.consumerRuns = &sync.Map{}
	}
	views := map[string]app.Run{}
	runs := map[string]workflowConsumption{}
	var operations []workflow.ExecutionOperation
	var failures []error
	record := func(id string, value workflowConsumption, err error) {
		if err != nil {
			if value.Run.RunID == "" {
				value.Run = views[id]
				value.Run.RunID = id
			}
			if value.Blocked == nil {
				value.Blocked = map[string]string{}
			}
			value.Blocked[id] = err.Error()
			value.Boundary, value.Silent = workflowBlocked, false
			failures = append(failures, err)
		}
		runs[id] = value
		operations = append(operations, value.Operations...)
	}
	for _, owner := range owners {
		if owner.Err != nil {
			record(owner.RunID, workflowConsumption{}, owner.Err)
			continue
		}
		current, err := owner.Owner.Show()
		if err != nil {
			record(owner.RunID, workflowConsumption{}, err)
			continue
		}
		views[owner.RunID] = current
	}
	// A host records a new conversation only after its first input, so a pending
	// record is an empty discovery. Receiving a run's work requires the record.
	if caller.Source.Session != "" {
		if _, err := harness.CallSourceTranscript(caller); err != nil && (len(views) != 0 || !errors.Is(err, host.ErrInvocationPending)) {
			return nil, err
		}
	}
	if input.Wake != nil {
		var result struct {
			TimedOut *bool `json:"timed_out"`
		}
		if !workflowCodeModeConfirmation(streams) || caller.Agent != "" ||
			json.Unmarshal(input.Wake.Result, &result) != nil || result.TimedOut == nil {
			return nil, fmt.Errorf("observations require the original parent's native wake")
		}
		runs := make([]workflowConsumption, 0, len(views))
		for _, view := range views {
			runs = append(runs, workflowConsumptionFrom(app.AdvanceResult{Run: view}))
		}
		if continuation := workflowNativeContinuationFor(streams, input.Root, nil, runs...); continuation != nil && continuation.Wait != nil {
			for _, ref := range continuation.Wait.Executions {
				if slices.Contains(input.Wake.Executions, ref) && !slices.Contains(input.Wake.Unavailable, ref) {
					streams.consumerWake = append(streams.consumerWake, ref)
				}
			}
		}
	}
	type completedRun struct {
		id    string
		value workflowConsumption
		err   error
	}
	completed := make(chan completedRun, len(owners))
	receivers := 0
	for _, owner := range owners {
		current, ok := views[owner.RunID]
		if !ok {
			continue
		}
		if input.runID() == "" {
			parent := views[current.MasterRunID]
			covered := false
			for _, child := range parent.SliceChildren {
				if child != current.RunID {
					continue
				}
				childConsumer, _ := streams.consumerRuns.Load(owner.Owner.Root() + "\x00" + current.RunID)
				parentConsumer, _ := streams.consumerRuns.Load(owner.Owner.Root() + "\x00" + parent.RunID)
				covered = childConsumer == nil || childConsumer == parentConsumer
				break
			}
			if covered {
				continue
			}
		}
		receivers++
		go func(owner *app.Application, id string) {
			value, err := consumeWorkflow(streams, owner, owner.Root(), id)
			completed <- completedRun{id, value, err}
		}(owner.Owner, current.RunID)
	}
	for range receivers {
		done := <-completed
		record(done.id, done.value, done.err)
	}
	// Every accepted batch and each original receiver's diagnosis travel together.
	// An MCP error alone would discard the operations already claimed for this call.
	facts := workflowHostFacts{Runs: map[string][]string{}}
	facts.NativeContinuation = workflowNativeContinuationFor(streams, input.Root, operations, slices.Collect(maps.Values(runs))...)
	if facts.Operations, err = workflowHostOperations(operations); err != nil {
		return nil, err
	}
	for id, value := range runs {
		if value.adds() {
			facts.Runs[id] = value.childRuns()
		}
	}
	reply := workflowRunsConversation(runs)
	facts.FeedbackDeliveries, facts.Answers = reply.deliveries, reply.answers
	value := mcp.ToolResult{Text: reply.text(), Program: facts}
	if len(operations) != 0 {
		return value, nil
	}
	if input.runID() == "" {
		if streams.Context != nil {
			return value, streams.Context.Err()
		}
		return value, nil
	}
	return value, errors.Join(failures...)
}
