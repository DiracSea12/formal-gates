package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"formal-gates/internal/installation"
	"io"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"

	"formal-gates/internal/app"
	"formal-gates/internal/atomicfile"
	"formal-gates/internal/harness"
	"formal-gates/internal/host"
	"formal-gates/internal/panel"
	"formal-gates/internal/validate"
)

func confirmSavedFile(path string, confirm func(any) error) (func(any) error, error) {
	if confirm == nil || path == "" || path == "-" {
		return confirm, nil
	}
	original, err := atomicfile.ReadFile(path)
	if err != nil {
		return nil, err
	}
	return func(value any) error {
		if err := confirm(value); err != nil {
			return err
		}
		current, err := atomicfile.ReadFile(path)
		if err != nil {
			return err
		}
		if !bytes.Equal(original, current) {
			return fmt.Errorf("confirmation candidate changed while awaiting the host")
		}
		return nil
	}, nil
}

func runWorkflowServe(args []string, streams IO) (int, error) {
	flags := newFlagSet("workflow serve", streams)
	root := flags.String("root", "", "repository root")
	packageRoot := flags.String("package-root", "", "installed formal-gates package root")
	if code, err, done := parseFlagSet(flags, args, streams.Stdout); done {
		return code, err
	}
	streams.Services.HostProcess = os.Getppid()
	originalHost, connectedProgram := os.LookupEnv(connectedWorkflowProgram)
	if connectedProgram {
		_ = os.Unsetenv(connectedWorkflowProgram)
		var err error
		if streams.Services.HostProcess, err = strconv.Atoi(originalHost); err != nil {
			return 1, err
		}
	}
	launcherAtStart, executable := workflowExecutable()
	streams.servingExecutable = executable
	if err := installation.ActivateInstallation(""); err != nil {
		return 1, err
	}
	report, err := installation.CurrentInstallUpgrade("", launcherAtStart)
	if err != nil {
		return 1, err
	}
	var scope string
	if report != nil {
		scope, err = (&toolCall{serveRoot: *root}).root("")
		if err != nil {
			return 1, err
		}
	}
	controller, err := newPanelController(*packageRoot)
	if err != nil {
		return 1, err
	}
	defer controller.Close()
	ctx := streams.Context
	if ctx == nil {
		ctx = context.Background()
	}
	ctx, cancel := context.WithCancel(ctx)
	var consumers sync.WaitGroup
	var consumerRuns sync.Map
	var responses workflowNativeResponses
	defer func() {
		if err := responses.close(); err != nil {
			fmt.Fprintln(streams.Stderr, err)
		}
	}()
	defer cancel()
	// The liveness guard cancels the serve when the host is gone: a dead
	// parent process or consecutive unanswered pings.
	channel := &harness.HostChannel{WorkflowScope: (&toolCall{serveRoot: *root, IO: streams}).scope, Closed: cancel, App: workflowConfirmationApp()}
	var reportOwner func(string, uint64, bool)
	if connectedProgram {
		reportOwner = func(scope string, generation uint64, release bool) {
			_, err := channel.Forward(ctx, workflowProgramOwnerMethod, workflowProgramOwner{workflowProgramScope(scope), generation, release})
			if err != nil && ctx.Err() == nil {
				fmt.Fprintln(streams.Stderr, err)
			}
		}
		controller.owned = func(instance panel.Instance, done <-chan struct{}) {
			scope := fmt.Sprintf("panel:%d:%s", instance.PID, instance.Addr)
			reportOwner(scope, 0, false)
			consumers.Add(1)
			go func() {
				defer consumers.Done()
				select {
				case <-done:
					reportOwner(scope, 0, true)
				case <-ctx.Done():
				}
			}()
		}
	}
	inlineReceipts := workflowInlineReceipts{owner: reportOwner}
	programs := workflowPrograms{ctx: ctx, channel: channel, hostProcess: streams.Services.HostProcess, diagnostics: streams.Stderr, root: *root, target: *packageRoot,
		current: make(map[string]*workflowProgram), live: make(map[*workflowProgram]bool)}
	callProgram := func(callCtx context.Context, request workflowProgramCall) (harness.MCPToolResult, error) {
		if connectedProgram {
			return workflowProgramReply(channel.Forward(callCtx, workflowProgramCallMethod, request))
		}
		return workflowProgramReply(programs.call(callCtx, nil, request))
	}
	defer func() {
		cancel()
		consumers.Wait()
		programs.close()
	}()
	if report != nil {
		startup := streams
		startup.Context = ctx
		startup.consumerObserveOnly = true
		consumers.Add(1)
		go func() {
			defer consumers.Done()
			// Use the owned installed subprocess for deterministic advancement.
			// The connection can cancel its native lock wait and reap it on EOF.
			if _, err := continueInstallUpgrade(startup, *report, nil, scope); err != nil && ctx.Err() == nil {
				fmt.Fprintln(streams.Stderr, err)
			}
		}()
	}
	if !connectedProgram {
		livenessDone := make(chan struct{})
		go func() {
			defer close(livenessDone)
			superviseServe(ctx, channel.Ping, cancel)
		}()
		defer func() {
			cancel()
			<-livenessDone
		}()
	}
	return harness.ServeToolsWithContext(ctx, streams.Stdin, streams.Stdout, streams.Stderr, confirmationTools(), func(callCtx context.Context, name string, raw json.RawMessage, confirm func(any) error, metadata json.RawMessage) (value any, callErr error) {
		caller, _ := harness.NativeCall(callCtx)
		request := workflowProgramCall{Launcher: launcherAtStart, Tool: name, Arguments: raw, Metadata: metadata}
		var inline *workflowInlineConfirmation
		var originalArguments json.RawMessage
		requester := caller
		defer func() {
			reply, err := workflowTypedReply(value, callErr)
			if err == nil && inline != nil && inline.display != nil {
				reply = inlineReceipts.publish(inline.display, name, originalArguments, metadata, caller, reply, channel.SupportsMCPApp())
			}
			value, callErr = reply, err
			// The program that holds the host connection gives each reader its part.
			if !connectedProgram {
				value, callErr = responses.present(reply, err, request, requester)
			}
		}()
		if call := workflowAnsweredCall(name, raw); call != "" {
			return harness.MCPToolResult{Program: responses.meet(call, nil)}, nil
		}
		if token := workflowInlineWaitToken(name, raw); token != "" {
			if !workflowInlineController(caller) {
				return nil, fmt.Errorf("confirmation delivery requires the original Code Mode controller")
			}
			if !connectedProgram {
				if program := programs.owner(workflowDisplayScope(token), 0, ""); program != nil {
					return workflowProgramReply(program.callPinned(callCtx, request))
				}
				if executable != nil && !sameWorkflowExecutable(executable, launcherAtStart) {
					return callProgram(callCtx, request)
				}
			}
			return inlineReceipts.wait(callCtx, token, caller), nil
		}
		displayRelay := !connectedProgram || workflowProgramRelaysDisplay(channel)
		nativeVersion := channel.NativeConfirmationDisplayVersion(caller.Provider)
		// MCP App callbacks can omit a provider but still carry their host session.
		displayReceipt := displayRelay && (channel.SupportsMCPApp() || nativeVersion != 0)
		mainConversation := caller.Session != "" && caller.Parent == "" && caller.Agent == ""
		if name == workflowConfirmationReceiptTool {
			if !displayReceipt || !mainConversation || caller.Turn != "" || caller.CallID != "" || caller.CodeModeCorrelation {
				return nil, fmt.Errorf("当前连接没有本次桌面显示回执")
			}
			var input struct{ Receipt string }
			if err := harness.StrictDecode(raw, &input); err != nil {
				return nil, err
			}
			if !connectedProgram && input.Receipt != "" {
				if program := programs.owner(workflowDisplayScope(input.Receipt), 0, ""); program != nil {
					return workflowProgramReply(program.callPinned(callCtx, request))
				}
			}
			replaced := !connectedProgram && executable != nil && !sameWorkflowExecutable(executable, launcherAtStart)
			receipt, err := inlineReceipts.claim(input.Receipt, caller.Session, replaced, streams.Application)
			if err != nil {
				return nil, err
			}
			if receipt == nil {
				return harness.MCPToolResult{Metadata: map[string]any{workflowConfirmationMetadata: map[string]string{"status": "inactive"}}}, nil
			}
			name, raw, metadata, caller = receipt.name, receipt.arguments, receipt.metadata, receipt.caller
			inline = &workflowInlineConfirmation{receipt: receipt, callback: receipt}
			// The card shows its user nothing but a failure. The controller
			// already has the whole reply when this reads the reason.
			defer func() {
				if callErr == nil && inline.failure != nil {
					value, callErr = nil, inline.failure
				}
			}()
			if receipt.completed != nil {
				defer func() {
					reply, err := workflowTypedReply(value, callErr)
					receipt.complete(callCtx, reply, err)
					inlineReceipts.reportOwner(receipt, true)
				}()
			} else {
				defer inlineReceipts.release(receipt)
			}
		} else if displayReceipt && mainConversation &&
			(nativeVersion == 2 || (caller.Provider == host.Codex || nativeVersion == 1) && host.WorkflowPresentationTool(name)) {
			inline = &workflowInlineConfirmation{}
		}
		originalArguments = raw
		if inline != nil && nativeVersion == 2 {
			inline.forward = func(ctx context.Context, view *workflowInlineDisplay) error {
				return inlineReceipts.forward(ctx, channel, view, name, originalArguments, metadata, caller)
			}
		}
		if !connectedProgram && (inline == nil || inline.receipt == nil) {
			if relation := workflowControlIdentity(metadata); relation != "" {
				if program := programs.owner("", 0, relation); program != nil {
					return workflowProgramReply(program.callPinned(callCtx, request))
				}
			} else if replaced := executable != nil && !sameWorkflowExecutable(executable, launcherAtStart); replaced || programs.hasPrograms() {
				scope, generation := currentWorkflowScope(callCtx, channel, name, raw, caller)
				if !workflowConsumerOwnsScope(&consumerRuns, scope, generation) {
					if scope != "" {
						if program := programs.owner(scope, generation, ""); program != nil {
							return workflowProgramReply(program.callPinned(callCtx, request))
						}
					}
					if replaced {
						return callProgram(callCtx, request)
					}
				}
			}
		}
		var source *workflowNativeSource
		var owner *app.OwnerBinding
		var err error
		if inline != nil && inline.receipt != nil {
			raw, source, owner, err = workflowRequestSourceForCaller(name, raw, metadata, caller)
		} else {
			raw, source, owner, err = workflowRequestSource(callCtx, name, raw, metadata)
		}
		if err != nil {
			return nil, err
		}
		if owner == nil {
			if caller.Owner != (host.CallOwner{}) {
				binding := app.OwnerBinding(caller.Owner)
				owner = &binding
			} else if caller.Session != "" {
				owner = &app.OwnerBinding{Session: caller.Session}
			}
		}
		current := streams
		current.nativeCall = &caller
		current.owner = owner
		current.nativeMetadata = metadata
		current.nativeTool, current.nativeArguments = name, originalArguments
		current.nativeSource = source
		current.inlineConfirmation = inline
		current.Context = callCtx
		current.consumerContext, current.consumerWaits, current.consumerRuns = ctx, &consumers, &consumerRuns
		current.consumerOwner = reportOwner
		current.nativeChild = func(ctx context.Context, request any) (json.RawMessage, error) {
			return channel.NativeChild(harness.WithNativeChildStartCaller(ctx, callCtx), request)
		}
		current.nativeChildAvailable = channel.SupportsNativeChild
		current.nativeChildStart = func() bool { return harness.NativeChildStartReady(callCtx) }
		if caller.Agent == "" && !caller.ManagedChild && channel.SupportsNativeWake(caller.Provider) {
			current.nativeWake = func(ctx context.Context, wake app.NativeStartRequirement) error {
				delivery, cancel := context.WithTimeout(ctx, serveLivenessPingTimeout)
				defer cancel()
				_, err := channel.Forward(delivery, harness.NativeWakeMethod, wake)
				if err != nil && ctx.Err() == nil {
					fmt.Fprintf(streams.Stderr, "%s for run %s: %v\n", harness.NativeWakeMethod, wake.RunID, err)
				}
				return err
			}
		}
		current.nativeControl = channel.NativeControl
		if channel.NativeCommandReady(callCtx) {
			current.nativeCommand = func(ctx context.Context, request any) error {
				delivery, cancel := context.WithCancel(callCtx)
				defer cancel()
				stop := context.AfterFunc(ctx, cancel)
				defer stop()
				_, err := channel.Forward(delivery, harness.NativeCommandMethod, request)
				return err
			}
		} else {
			caller.DirectCommands = false
			caller.DirectEditChecks = false
		}
		if channel.SupportsForms() {
			current.nativeConfirmation = channel.Confirm
		} else {
			confirm = nil
		}
		current.panelCtl = controller
		current.installedResume = func(resumeCtx context.Context, run installedWorkflow) (workflowConsumption, error) {
			arguments := map[string]any{"root": run.root, "runId": run.runID, "observeOnly": run.observeOnly}
			if run.generation != 0 {
				arguments["generation"] = run.generation
			}
			var reply harness.MCPToolResult
			var resumeErr error
			if sameWorkflowExecutable(executable, run.binary) {
				arguments, _ := json.Marshal(arguments)
				resumption := current
				resumption.Context = resumeCtx
				value, err := callConfirmationTool("resume_installed_run", arguments, resumption, confirm, *root, *packageRoot)
				reply, resumeErr = workflowTypedReply(value, err)
			} else {
				if source != nil && source.Session != "" && !run.observeOnly {
					arguments["source"] = source
				}
				arguments, _ := json.Marshal(arguments)
				reply, resumeErr = callProgram(resumeCtx, workflowProgramCall{run.binary, "resume_installed_run", arguments, metadata})
			}
			var resumed workflowConsumption
			if body, reported := reply.Program.(json.RawMessage); reported {
				resumeErr = errors.Join(resumeErr, json.Unmarshal(body, &resumed))
			}
			return resumed, resumeErr
		}
		value, callErr = callConfirmationTool(name, raw, current, confirm, *root, *packageRoot)
		var unanswered *harness.FormUnanswered
		if errors.As(callErr, &unanswered) {
			callErr = errors.New(workflowUnansweredText(unanswered, workflowCallAgain))
		}
		var handoff *workflowProgramHandoff
		if !errors.As(callErr, &handoff) {
			return value, callErr
		}
		if inline != nil && inline.awaitingReceipt() {
			return nil, fmt.Errorf("确认来源已换用新版程序，原决定仍待处理")
		}
		return callProgram(callCtx, workflowProgramCall{handoff.launcher, name, originalArguments, metadata})
	}, nil, channel), nil
}

func workflowConsumerGeneration(consumers *sync.Map, scope string) (uint64, bool) {
	if consumers == nil {
		return 0, false
	}
	if current, ok := consumers.Load(scope); ok {
		return current.(*workflowConsumer).generation, true
	}
	return 0, false
}

func workflowProgramScope(scope string) string {
	if root, run, found := strings.Cut(scope, "\x00"); found {
		if canonical, err := panel.CanonicalRoot(root); err == nil {
			return canonical + "\x00" + run
		}
	}
	return scope
}

func workflowConsumerOwnsScope(consumers *sync.Map, scope string, generation uint64) bool {
	if scope == "" {
		return false
	}
	owned := false
	consumers.Range(func(key, token any) bool {
		owned = token.(*workflowConsumer).generation == generation && workflowProgramScope(key.(string)) == scope
		return !owned
	})
	return owned
}

func currentWorkflowScope(ctx context.Context, channel *harness.HostChannel, name string, raw json.RawMessage, caller host.Call) (string, uint64) {
	switch name {
	case "drive", "workflow_next", "confirm_control", "confirm_conversation", "confirm_native", host.WorkerTool:
	default:
		return "", 0
	}
	scope, resolved := harness.ResolvedWorkflowScope(ctx)
	if !resolved {
		scope = channel.WorkflowScope(name, raw, caller)
	}
	root, run, found := strings.Cut(scope, "\x00")
	if found {
		if admission, err := app.UnfinishedRunAdmission(root, run); err == nil && admission != nil {
			return scope, admission.Generation
		}
	}
	return "", 0
}

const workflowPresentationInstructions = "What a repeated call adds about the text an earlier call of this tool returned. Leave it out of the first call. " +
	"When a result asks for it, first send the user the text it delimits, verbatim and as its own message, then repeat the call with the same arguments. The decision stays open until then."

func confirmationTools() []any {
	text := func(description string) any {
		return map[string]any{"type": "string", "description": description}
	}
	position := func(description string) any {
		return map[string]any{"type": "integer", "minimum": 1, "description": description}
	}
	flag := func(description string) any {
		return map[string]any{"type": "boolean", "description": description}
	}
	root := text("Project directory. Defaults to the service's current directory; a relative path is resolved by the program.")
	run := position("Number of the top-level run, taken from the list the program returns when several exist. Leave it out when there is only one.")
	summary := text("One sentence describing the operation. Hosts may show it in their permission prompt.")
	installation := "installationCandidate position returned by install --upgrade-runs. Use it alone, instead of run and candidate."
	presentation := map[string]any{"type": "object", "description": workflowPresentationInstructions, "additionalProperties": false, "properties": map[string]any{
		"shown": text("The mark the result gives for its text. It says that the user has seen that text."),
		"fixes": map[string]any{"type": "array", "description": "One entry for each item the result says has no concrete change, in the same order: what will be changed and which work is redone, in everyday language.", "items": map[string]any{"type": "string"}},
	}}
	source := map[string]any{"type": "object", "description": "Identity of the calling session, filled in by the host integration or by code the program supplies. Leave it out.", "additionalProperties": false, "properties": map[string]any{
		"session":                    map[string]any{"type": "string"},
		"agent":                      map[string]any{"type": "string"},
		"transport":                  map[string]any{"type": "string", "enum": host.CallSourceTransports()},
		"permissionMode":             map[string]any{"type": "string"},
		"childOperationsUnavailable": map[string]any{"type": "boolean"},
		"resumes":                    map[string]any{"type": "string"},
	}}
	tool := func(name, description string, properties map[string]any, required ...string) map[string]any {
		properties["source"] = source
		return map[string]any{"name": name, "description": description, "inputSchema": map[string]any{"type": "object", "properties": properties, "required": append([]string{}, required...), "additionalProperties": false}}
	}
	readOnly := func(entry map[string]any, openWorld bool) map[string]any {
		entry["annotations"] = map[string]any{"readOnlyHint": true, "destructiveHint": false, "openWorldHint": openWorld}
		return entry
	}
	return []any{
		tool("repair", "Turn recorded problems in formal-gates itself into the intake of a repair run. Use it when a run is blocked by a defect in the program. "+
			"The chosen entries are archived word for word, including instances and owner decisions, and become the frozen requirement. "+
			"Returns the intake position and creates no run. Then call select_intake: once the user has selected a configuration it starts the repair, which also installs the result and resumes the blocked run.", map[string]any{
			"root": root, "runId": text("Identity of the blocked run to resume."), "previous": text("Path of the archived repair requirement being revised. Leave it out for a new repair."),
			"sources": map[string]any{"type": "array", "minItems": 1, "description": "The documents that record the problems, and any requirement or owner decision they rely on.", "items": map[string]any{"type": "object", "properties": map[string]any{
				"path": text("Path of the document; a relative path starts at root."), "entry": map[string]any{"type": "integer", "minimum": 0, "description": "Number of the entry to archive; 0 archives the whole document."},
			}, "required": []string{"path", "entry"}, "additionalProperties": false}},
		}, "runId", "sources"),
		readOnly(tool("program_source", "Return the Code Mode driver for Codex: its source, a code cell, and how to fill the cell in. Use it to submit a saved candidate from a Code Mode cell. "+
			"For normal work call drive, which already returns a complete cell when one is needed.", map[string]any{}), false),
		readOnly(tool("settings", "Read the saved configurations and the choices they offer. Changes nothing; use configure or configure_conversation to change a configuration.", map[string]any{
			"root": root, "operation": map[string]any{"type": "string", "enum": []string{"show", "execution-options"}, "description": "show (default) returns the configurations with their workflow nodes, QA modes, execution groups and round limits. execution-options returns the platforms, models and reasoning levels available to the execution groups."},
			"configuration": text("Configuration name or displayed position. Defaults to the active configuration."), "gates": flag("With show, also list the gates."),
			"executionNode": text("With execution-options, the execution group to query, by name or displayed position. Leave it out for all groups."),
			"platform":      text("With executionNode, query this platform instead of the saved one."), "model": text("With executionNode, query the reasoning levels of this model instead of the saved one."),
		}), true),
		tool("workflow_next", "Read a run, or prepare a change to it that the user has asked for. Without fields it returns the run's current state with its numbered nodes and work, and changes nothing. "+
			"With fields it saves a numbered candidate and returns what it leads to; nothing is submitted. Submit the candidate with confirm_conversation if the user has already decided in chat, or with confirm_control if the decision needs a confirmation window. "+
			"To advance a run or answer its work items, use drive.", map[string]any{
			"root": root, "run": run,
			"fields": map[string]any{"type": "array", "description": "Options of the command workflow next, in order: an option that selects an item, such as work or child, applies to the options after it. Repeat an option to give several values.", "items": map[string]any{
				"type": "object", "additionalProperties": false, "required": []string{"name", "value"},
				"properties": map[string]any{"name": map[string]any{"type": "string", "enum": controlFieldNames, "description": "Option name without the leading dashes."}, "value": text("Option value, always as text.")},
			}},
		}),
		tool("drive", "Advance a started run and wait until something is needed. Use it after the run starts, after each finished work item and after any interruption. "+
			"The program dispatches, waits, accepts results and recovers on its own; interrupting the call ends only the wait. "+
			"Returns text: whether the run has ended, the open work items with the material each one needs, what is blocked and why, and what the user chose or wrote in a form. "+
			"If the result contains a complete code cell, run that cell once unchanged. Changes the user asks for are prepared with workflow_next.", map[string]any{
			"root": root, "run": run,
			"reply":        workflowReplySchema(),
			"continuation": text("Run identity the program puts into the code it returns. Leave it out."),
		}),
		tool(host.WorkerTool, "For executors the program has issued and for host integrations; the main agent does not call it. "+
			"workspace reads what was issued, input asks the user, submit returns the result, and operations receives, and can claim, pending native work for the calling parent session. observe, record and hook report native events. "+
			"An executor is known by its native caller: input, workspace and submit take only operation and its arguments.", map[string]any{
			"root": root, "runId": text("Run identity."), "parent": text("With operations, the calling parent session. It must be the native caller."),
			"operation":       map[string]any{"type": "string", "enum": []string{"operations", "observe", "record", "input", "workspace", "submit", "hook"}, "description": "The operation to perform, as listed in the tool description."},
			"execution":       map[string]any{"type": "object", "description": "Reference of the issued execution."},
			"observation":     map[string]any{"type": "object", "description": "With observe, the native observation of that execution."},
			"arguments":       map[string]any{"type": "object", "description": "Arguments of the selected operation."},
			"observeOnly":     flag("Record the observation without receiving other work or native interactions."),
			"wake":            map[string]any{"type": "object", "description": "With operations, the native wake result of the calling parent and the executions it names."},
			"hook_event_name": text("With hook, the name of the native event."), "cwd": text("With hook, the event's working directory."),
			"session_id": text("With hook, the event's session."), "agent_id": text("With hook, the event's child agent."),
			"transcript_path": text("With hook, the path of the event's transcript."), "turn_id": text("With hook, the event's turn."),
		}, "operation"),
		tool("precheck_intake", "Check the requirement material before a run and publish it as a numbered intake, as workflow start --precheck does. Creates no run. "+
			"The program first commits the selected documents, then rejects any other uncommitted change. "+
			"Returns the intake position and how the program read the material: its requirements, acceptance conditions and plan draft. With clarificationComplete it also opens the first selection panel when panelSelection is enabled; the panel stays open after the call returns. Pass the returned notice on to the user.", map[string]any{
			"root": root, "document": position("Position of the requirement document, needed only when there are several; requirement show lists them."),
			"solutionDocument":      position("Position of a separate solution document, from workflow start --precheck --materials, which lists every project file. Defaults to the requirement document."),
			"artifactDocuments":     map[string]any{"type": "array", "description": "Further documents to confirm and freeze with the requirement.", "items": position("Position in the same list as solutionDocument.")},
			"vcs":                   text("Version control: git, svn or p4. Leave it out; the program recognizes the working copy, and asks for this when it cannot tell."),
			"baseSnapshot":          text("Revision the run starts from, when the user names one. Defaults to the current revision."),
			"clarificationComplete": flag("Set it once the requirement is clarified and the solution agreed with the user. It is recorded for exactly these materials."),
		}),
		tool("select_intake", "Let the user choose the configuration for an intake and create its run in the same call; call drive next. The choice is also the decision to start. A repair is continued by the program itself. "+
			"While that intake has an open panel, the call waits for the panel, so first tell the user to choose there, or to close it and choose here. A choice already made is used without asking again; otherwise the call shows the intake and opens a short form. "+
			"Only the user's own answer starts a run. After an interruption, or once the cause of a failed start is fixed, call it again: it continues from the recorded choice and never creates a second run for the intake.", map[string]any{
			"root": root, "intake": position("Intake position returned by the precheck."),
			"configuration": text("Saved configuration to propose, by name or displayed position. Leave it out while a panel is open or once the user has chosen; naming another one asks the user whether to change."), "presentation": presentation,
		}, "intake"),
		tool("confirm_control", "Submit a prepared candidate that the user has to decide in a confirmation window. The program opens the window through the host and acts only on the answer given there. "+
			"Once accepted, the run continues and the result is the same as that of drive. To answer a work item, use drive.", map[string]any{
			"root": root, "run": run, "summary": summary,
			"candidate":    position("Candidate number returned by workflow_next or workflow replan."),
			"installation": position(installation),
			"presentation": presentation,
		}),
		tool("confirm_conversation", "Submit a prepared candidate that the user has already decided in chat, for example a requirement change or cancelling the run. "+
			"The program checks that the candidate still matches the run, its configuration and its revisions; it does not read the chat. "+
			"A candidate that needs the user's own window, such as skipping selected nodes, returning to completed nodes or changing a review finding, opens that window instead and is refused where the host has none. "+
			"Once accepted, the run continues and the result is the same as that of drive.", map[string]any{
			"root": root, "run": run,
			"candidate":    position("Candidate number returned by workflow_next or workflow replan."),
			"installation": position(installation),
			"presentation": presentation,
		}),
		tool("configure_conversation", "Change a saved configuration as the user chose in chat. One call changes one workflow node, one QA mode or the gate set. "+
			"A change that takes pending work away is not saved at first: the result explains its effects. Show them to the user as presentation describes, then repeat the same call to open the confirmation window.", map[string]any{
			"root": root, "scope": map[string]any{"type": "string", "enum": []string{"project", "user"}, "description": "project (default) saves in this project's library, user in the library shared by all projects."},
			"configuration": text("Configuration name or displayed position. Defaults to the active configuration."),
			"flowNode":      text("Workflow node to switch, by name or displayed position. Set enabled as well."), "qaMode": text("QA mode to switch, by name or displayed position. Set enabled as well."),
			"enabled":  flag("Whether that node or QA mode is on."),
			"gates":    map[string]any{"type": "array", "description": "The complete set of gates to run, by name or displayed position.", "items": map[string]any{"type": "string"}},
			"allGates": flag("Run every gate, instead of listing gates."), "noGates": flag("Run no gate, instead of listing gates."),
			"presentation": presentation,
		}),
		tool("confirm_native", "Submit the user's answer to an executor's permission request, after native respond has saved it.", map[string]any{
			"root": root, "run": run, "summary": summary,
			"material": text("material path returned by native respond."),
		}, "material"),
		tool("configure", "Open the configuration panel, or reuse the open one, and wait until the user has finished there. Use it when the user asks for the panel; the first selection panel opens during the precheck. "+
			"Returns how the window ended and what to do next.", map[string]any{
			"root":   root,
			"intake": position("Open the selection panel of this intake."),
			"runId":  text("Open the panel of this run; edits are saved to the configuration the run is bound to."),
			"force":  flag("Open the panel even when panelSelection is disabled."),
		}),
	}
}

// toolCall is one serve tool call: the command's own streams, which
// collect its output and diagnostics, bound to the serving host connection.
type toolCall struct {
	IO
	output, diagnostics bytes.Buffer
	serveRoot           string
}

// confirmationCommand is a CLI command a tool call runs on the user's behalf.
type confirmationCommand struct {
	args    []string
	execute func([]string, IO) (int, error)
}

func workflowResumeCommand(root, id string, generation uint64) confirmationCommand {
	args := []string{"--root", root, "--run-id", id}
	if generation != 0 {
		args = append(args, installedGenerationFlag, strconv.FormatUint(generation, 10))
	}
	return confirmationCommand{args, runWorkflowDrive}
}

func callConfirmationTool(name string, raw json.RawMessage, streams IO, confirm func(any) error, serveRoot, packageRoot string) (any, error) {
	call, raw, err := newToolCall(name, raw, streams, confirm, serveRoot, packageRoot)
	if err != nil {
		return nil, err
	}
	// A display receipt, or a call repeated after its display, resumes the run
	// that produced the card. The original reply has already been handled; only
	// its requested group may reopen.
	inline, source := call.inlineConfirmation, call.nativeSource
	received := inline != nil && inline.callback != nil && inline.callback.resumesRun && inline.awaitingReceipt()
	if received || source != nil && source.Resumes != "" && name != "resume_installed_run" {
		var original struct {
			Root        string
			Reply       workflowReplyInput
			Generation  uint64
			ObserveOnly bool
		}
		if err := json.Unmarshal(raw, &original); err != nil {
			return nil, err
		}
		if original.Reply.Choice == "reopen" {
			call.reopen = original.Reply.Item
		}
		call.consumerObserveOnly = original.ObserveOnly
		if received {
			run := inline.callback.run
			return call.run(workflowResumeCommand(run.root, run.id, original.Generation))
		}
		root, err := call.root(original.Root)
		if err != nil {
			return nil, err
		}
		return call.run(workflowResumeCommand(root, source.Resumes, 0))
	}
	var command confirmationCommand
	switch name {
	case "resume_installed_run":
		var input struct {
			Root        string `json:"root"`
			RunID       string `json:"runId"`
			Generation  uint64 `json:"generation"`
			ObserveOnly bool   `json:"observeOnly"`
		}
		if err := harness.StrictDecode(raw, &input); err != nil {
			return nil, err
		}
		root, err := call.root(input.Root)
		if err != nil {
			return nil, err
		}
		if input.RunID == "" {
			return nil, fmt.Errorf("original run is required")
		}
		call.consumerObserveOnly = input.ObserveOnly
		command = workflowResumeCommand(root, input.RunID, input.Generation)
		command.args = append(command.args, "--machine")
		reply := harness.MCPToolResult{}
		err = call.execute(command)
		if call.output.Len() != 0 {
			reply.Program = json.RawMessage(call.output.Bytes())
		}
		return reply, err
	case "program_source":
		return programSourceResult(raw)
	case host.WorkerTool:
		return call.worker(raw)
	case "configure":
		return call.configure(raw)
	case "configure_conversation":
		command, err = call.configurationChoiceCommand(raw)
	case "settings":
		command, err = call.settingsCommand(raw, packageRoot)
	case "workflow_next":
		command, err = call.nextCommand(raw)
	case "drive":
		command, err = call.driveCommand(raw)
	case "precheck_intake":
		command, err = call.precheckIntakeCommand(raw, packageRoot)
	case "select_intake":
		command, err = call.selectIntakeCommand(raw, packageRoot)
	case "repair":
		command, err = call.repairCommand(raw, packageRoot)
	case "confirm_control":
		command, err = call.controlCommand(raw, false)
	case "confirm_conversation":
		command, err = call.controlCommand(raw, true)
	case "confirm_native":
		command, err = call.nativeMaterialCommand(raw)
	default:
		return nil, fmt.Errorf("unknown confirmation tool %q", name)
	}
	if err != nil {
		return nil, err
	}
	return call.run(command)
}

// newToolCall binds a tool call to the serving host connection, holds its
// arguments to the tool's declaration and takes the caller's presentation out.
func newToolCall(name string, raw json.RawMessage, streams IO, confirm func(any) error, serveRoot, packageRoot string) (*toolCall, json.RawMessage, error) {
	call := &toolCall{serveRoot: serveRoot}
	call.IO = IO{Application: streams.Application, Services: streams.Services, Stdin: bytes.NewReader(nil), Stdout: &call.output, Stderr: &call.diagnostics, Context: streams.Context, consumerContext: streams.consumerContext, consumerWaits: streams.consumerWaits, consumerRuns: streams.consumerRuns, confirmation: confirm, nativeForm: confirm, owner: streams.owner, panelCtl: streams.panelCtl}
	call.installedResume = streams.installedResume
	call.consumerOwner = streams.consumerOwner
	call.servingExecutable = streams.servingExecutable
	call.userReply = &workflowUserReply{}
	call.hostFacts = &workflowHostFacts{}
	for _, entry := range confirmationTools() {
		if tool := entry.(map[string]any); tool["name"] == name {
			var err error
			if raw, err = harness.DeclaredArguments(raw, tool["inputSchema"].(map[string]any)); err != nil {
				return nil, nil, err
			}
		}
	}
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(raw, &fields); err != nil {
		return nil, nil, err
	}
	if declaration, exists := fields["presentation"]; exists {
		if err := harness.StrictDecode(declaration, &call.presentation); err != nil {
			return nil, nil, err
		}
		delete(fields, "presentation")
		var err error
		if raw, err = json.Marshal(fields); err != nil {
			return nil, nil, err
		}
	}
	call.nativeChild, call.nativeChildAvailable = streams.nativeChild, streams.nativeChildAvailable
	call.nativeChildStart = streams.nativeChildStart
	call.nativeWake = streams.nativeWake
	call.nativeControl = streams.nativeControl
	call.nativeCommand = streams.nativeCommand
	call.nativeSource = streams.nativeSource
	call.nativeCall = streams.nativeCall
	call.nativeMetadata = streams.nativeMetadata
	call.nativeTool, call.nativeArguments = streams.nativeTool, streams.nativeArguments
	call.nativeConfirmation = streams.nativeConfirmation
	call.inlineConfirmation = streams.inlineConfirmation
	if call.nativeConfirmation == nil && confirm != nil {
		call.nativeConfirmation = func(ctx context.Context, _ string, value any) error {
			return harness.ConfirmationWithContext(ctx, confirm)(value)
		}
	}

	// Native controls and answers use the serving host's channel. Requirement
	// changes consume their existing user decision.
	if name != "confirm_conversation" && name != "configure" {
		descriptor, err := host.Lookup(call.connectionProvider())
		if err != nil {
			if admission, err := installation.ResolveEngineAdmission(serveRoot, packageRoot); err == nil {
				descriptor, _ = host.Lookup(admission.Provider)
			}
		}
		call.confirmationChannel = descriptor.Confirmation
		if call.confirmationChannel == host.ConfirmationHostPermission {
			call.confirmation = nil
			if name == "confirm_control" || name == "confirm_native" {
				call.confirmation = workflowInteractionConfirmation(call.IO, func(any) error {
					return nil
				})
			}
		}
	}
	return call, raw, nil
}

// root resolves a call root against the serve's project directory: an omitted
// root means that directory, and a relative root lies within it.
func (call *toolCall) root(root string) (string, error) {
	base := call.serveRoot
	if base == "" {
		base = "."
	}
	if root == "" {
		root = base
	} else if !filepath.IsAbs(root) {
		root = filepath.Join(base, root)
	}
	return filepath.Abs(root)
}

// scope uses the original public selection without replacing its validation or
// its choice response when no actual run is selected.
func (call *toolCall) scope(name string, raw json.RawMessage, caller host.Call) string {
	var input struct {
		Root           string
		Run, Candidate int
		Installation   int
		Material       string
		Continuation   string
		Reply          workflowReplyInput
	}
	if json.Unmarshal(raw, &input) != nil {
		return ""
	}
	if input.Installation != 0 {
		return ""
	}
	root, err := call.root(input.Root)
	if err != nil {
		return ""
	}
	var runID string
	switch name {
	case host.WorkerTool:
		var worker workflowWorkerInput
		if json.Unmarshal(raw, &worker) != nil {
			return ""
		}
		if harness.IsHostWorkerOperation(worker.Operation) {
			connection, err := call.root("")
			if err != nil {
				return ""
			}
			owner, operation, err := call.Application.ResolveCallingWorker(call.Context, connection, caller, false)
			if err != nil {
				return ""
			}
			root, err := panel.CanonicalRoot(owner.Root())
			if err != nil {
				return ""
			}
			return root + "\x00" + operation.Ref.RunID
		}
		runID = worker.runID()
		if runID == "" {
			return ""
		}
	case "drive":
		runID = input.Continuation
		if input.Reply.Item != "" {
			runID, _, err = app.WorkIdentity(input.Reply.Item)
			if err != nil {
				return ""
			}
		}
	}
	if runID != "" {
		owner, err := call.Application.Open(root, runID)
		if err != nil {
			return ""
		}
		root, err := panel.CanonicalRoot(owner.Root())
		if err != nil {
			return ""
		}
		return root + "\x00" + runID
	}
	id := ""
	owner, selected, err := call.selectWorkflowRun(root, &id, input.Run, io.Discard)
	if err != nil || !selected || owner == nil {
		return ""
	}
	root, err = panel.CanonicalRoot(root)
	if err != nil {
		return ""
	}
	switch name {
	case "confirm_control", "confirm_conversation":
		path, selected, err := selectOriginalPayload(workflowPayloadDirectory(root, id, "control"), input.Candidate, io.Discard)
		if err != nil || !selected {
			return ""
		}
		candidate, err := readSubmitCandidate(nil, path, nil, owner, root, id)
		if err != nil {
			return ""
		}
		id = candidate.Run.RunID
	case "confirm_native":
		id, _, err = nativeMaterialRun(owner, input.Material)
		if err != nil {
			return ""
		}
	}
	return root + "\x00" + id
}

func programSourceResult(raw json.RawMessage) (harness.MCPToolResult, error) {
	var input struct{}
	if err := harness.StrictDecode(raw, &input); err != nil {
		return harness.MCPToolResult{}, err
	}
	const inputPlaceholder = "<JSON string containing the input object>"
	instruction := "For normal work call drive and run the complete cell it returns once, unchanged. " +
		"To submit a saved candidate, run the code below as one Code Mode cell. Only replace " + inputPlaceholder + " with JSON.stringify(JSON.stringify(input)), where input holds the original root, run and candidate. The cell loads the source itself; do not paste or eval the source yourself. " +
		"confirmationTool in input defaults to confirm_control; set it to confirm_conversation when the user has already decided in chat."
	return harness.MCPToolResult{Text: instruction + "\n```js\n" + host.CodexWorkerCell(inputPlaceholder) + "\n```",
		Program: map[string]string{"source": validate.CodexWorkerProgram()}}, nil
}

func (call *toolCall) worker(raw json.RawMessage) (any, error) {
	var input workflowWorkerInput
	if err := harness.StrictDecode(raw, &input); err != nil {
		return nil, err
	}
	if input.ObserveOnly || input.Operation != "operations" && input.Operation != "observe" {
		call.inlineConfirmation = nil
	}
	var err error
	if input.connectionRoot, err = call.root(""); err != nil {
		return nil, err
	}
	if input.Root, err = call.root(input.Root); err != nil {
		return nil, err
	}
	return callWorkflowWorker(input, call.IO)
}

func (call *toolCall) configure(raw json.RawMessage) (any, error) {
	var input struct {
		Root   string `json:"root"`
		Intake *int   `json:"intake"`
		RunID  string `json:"runId"`
		Force  bool   `json:"force"`
	}
	if err := harness.StrictDecode(raw, &input); err != nil {
		return nil, err
	}
	intake := 0
	if input.Intake != nil {
		// Positions are 1-based; an explicit zero is an invalid selection,
		// not an omitted library open.
		if *input.Intake < 1 {
			return nil, fmt.Errorf("select an original intake position")
		}
		intake = *input.Intake
	}
	root, err := call.root(input.Root)
	if err != nil {
		return nil, err
	}
	if call.panelCtl == nil {
		return nil, fmt.Errorf("panel controller unavailable")
	}
	ctx := call.Context
	if ctx == nil {
		ctx = context.Background()
	}
	result, err := call.panelCtl.configure(ctx, root, intake, input.RunID, input.Force, call.connectionProvider())
	if err != nil {
		return nil, err
	}
	switch {
	case intake != 0:
		return harness.MCPToolResult{Text: intakePanelText(call.IO, result, intake)}, nil
	case result.Status == "disabled", result.Status == "unavailable":
		return harness.MCPToolResult{Text: "配置面板没有打开：" + result.Reason}, nil
	}
	return harness.MCPToolResult{Text: "配置面板已结束：" + result.Reason + "。用户在面板里保存过的修改已经生效，用 settings 查看。"}, nil
}

func (call *toolCall) configurationChoiceCommand(raw json.RawMessage) (confirmationCommand, error) {
	var input workflowConfigurationChoice
	if err := harness.StrictDecode(raw, &input); err != nil {
		return confirmationCommand{}, err
	}
	var err error
	if input.Root, err = call.root(input.Root); err != nil {
		return confirmationCommand{}, err
	}
	return confirmationCommand{execute: func(_ []string, streams IO) (int, error) {
		return runConfigurationChoice(streams, input)
	}}, nil
}

func (call *toolCall) driveCommand(raw json.RawMessage) (confirmationCommand, error) {
	var input struct {
		Reply        json.RawMessage `json:"reply"`
		Root         string          `json:"root"`
		Run          int             `json:"run"`
		Continuation string          `json:"continuation"`
	}
	if err := harness.StrictDecode(raw, &input); err != nil {
		return confirmationCommand{}, err
	}
	root, err := call.root(input.Root)
	if err != nil {
		return confirmationCommand{}, err
	}
	if len(input.Reply) != 0 {
		if input.Run != 0 || input.Continuation != "" {
			return confirmationCommand{}, fmt.Errorf("use reply.item without a run position or continuation")
		}
		return confirmationCommand{[]string{"--root", root, "--reply", string(input.Reply)}, runWorkflowDrive}, nil
	}
	if input.Run < 0 || input.Run != 0 && input.Continuation != "" {
		return confirmationCommand{}, fmt.Errorf("select a top-level run position or use the program continuation")
	}
	if input.Continuation != "" {
		return confirmationCommand{[]string{"--root", root, "--run-id", input.Continuation}, runWorkflowDrive}, nil
	}
	return confirmationCommand{[]string{"--root", root, "--run", strconv.Itoa(input.Run)}, runWorkflowDrive}, nil
}

func (call *toolCall) precheckIntakeCommand(raw json.RawMessage, packageRoot string) (confirmationCommand, error) {
	var input struct {
		Root                  string `json:"root"`
		Document              int    `json:"document"`
		SolutionDocument      int    `json:"solutionDocument"`
		ArtifactDocuments     []int  `json:"artifactDocuments"`
		VCS                   string `json:"vcs"`
		BaseSnapshot          string `json:"baseSnapshot"`
		ClarificationComplete bool   `json:"clarificationComplete"`
	}
	if err := harness.StrictDecode(raw, &input); err != nil {
		return confirmationCommand{}, err
	}
	root, err := call.root(input.Root)
	if err != nil {
		return confirmationCommand{}, err
	}
	args := []string{"--root", root, "--precheck"}
	if input.ClarificationComplete {
		args = append(args, "--clarification-complete")
	}
	if input.Document != 0 {
		args = append(args, "--document", strconv.Itoa(input.Document))
	}
	if input.SolutionDocument != 0 {
		args = append(args, "--solution-document", strconv.Itoa(input.SolutionDocument))
	}
	for _, position := range input.ArtifactDocuments {
		args = append(args, "--artifact-document", strconv.Itoa(position))
	}
	if input.VCS != "" {
		args = append(args, "--vcs", input.VCS)
	}
	if input.BaseSnapshot != "" {
		args = append(args, "--base-snapshot", input.BaseSnapshot)
	}
	if packageRoot != "" {
		args = append(args, "--package-root", packageRoot)
	}
	return confirmationCommand{args, runWorkflowStart}, nil
}

func (call *toolCall) selectIntakeCommand(raw json.RawMessage, packageRoot string) (confirmationCommand, error) {
	var input struct {
		Root          string `json:"root"`
		Intake        int    `json:"intake"`
		Configuration string `json:"configuration"`
	}
	if err := harness.StrictDecode(raw, &input); err != nil {
		return confirmationCommand{}, err
	}
	root, err := call.root(input.Root)
	if err != nil {
		return confirmationCommand{}, err
	}
	call.startSourceRoot, err = call.root("")
	if err != nil {
		return confirmationCommand{}, err
	}
	args := []string{"--root", root, "--intake", strconv.Itoa(input.Intake)}
	if input.Configuration != "" {
		args = append(args, "--configuration", input.Configuration)
	}
	if packageRoot != "" {
		args = append(args, "--package-root", packageRoot)
	}
	return confirmationCommand{args, runIntakeSelection}, nil
}

// controlCommand submits a saved control candidate, either through the
// serving host's confirmation or as the user's decision in conversation. An
// accepted decision continues through the same consumer and host dispatch loop
// as drive to the next real boundary.
func (call *toolCall) controlCommand(raw json.RawMessage, conversation bool) (confirmationCommand, error) {
	var input struct {
		Root         string  `json:"root"`
		Run          int     `json:"run"`
		Summary      *string `json:"summary"`
		Candidate    int     `json:"candidate"`
		Installation int     `json:"installation"`
	}
	if err := harness.StrictDecode(raw, &input); err != nil {
		return confirmationCommand{}, err
	}
	if input.Installation != 0 {
		if input.Installation < 1 || input.Candidate != 0 || input.Run != 0 || input.Summary != nil {
			return confirmationCommand{}, fmt.Errorf("select one original installation candidate without workflow control fields")
		}
		root, err := call.root(input.Root)
		if err != nil {
			return confirmationCommand{}, err
		}
		return confirmationCommand{execute: func(_ []string, streams IO) (int, error) {
			return confirmInstallUpgrade(streams, root, input.Installation, conversation)
		}}, nil
	}
	if input.Candidate < 1 {
		return confirmationCommand{}, fmt.Errorf("select an original control candidate position")
	}
	root, err := call.root(input.Root)
	if err != nil {
		return confirmationCommand{}, err
	}
	args := []string{"--root", root, "--run", strconv.Itoa(input.Run), "--confirmation-candidate", strconv.Itoa(input.Candidate)}
	if conversation {
		args = append(args, "--conversation")
	}
	return confirmationCommand{args, runWorkflowSubmit}, nil
}

func (call *toolCall) nativeMaterialCommand(raw json.RawMessage) (confirmationCommand, error) {
	var input struct {
		Root     string `json:"root"`
		Run      int    `json:"run"`
		Summary  string `json:"summary"`
		Material string `json:"material"`
	}
	if err := harness.StrictDecode(raw, &input); err != nil {
		return confirmationCommand{}, err
	}
	root, err := call.root(input.Root)
	if err != nil {
		return confirmationCommand{}, err
	}
	owner, selected, err := call.selectWorkflowRun(root, new(string), input.Run, &call.output)
	if err != nil {
		return confirmationCommand{}, err
	}
	if !selected || owner == nil {
		return confirmationCommand{}, errors.New("select the original native request's top-level run")
	}
	material := input.Material
	_, decision, err := nativeMaterialRun(owner, material)
	if err != nil {
		return confirmationCommand{}, err
	}
	return confirmationCommand{execute: func(_ []string, streams IO) (int, error) {
		if err := decision.Submit(string(streams.confirmationChannel), streams.confirmation); err != nil {
			return 1, err
		}
		return printText(streams.Stdout, "用户的答复已交给提问的执行者。")
	}}, nil
}

func nativeMaterialRun(owner *app.Application, material string) (string, *harness.NativeDecisionFile, error) {
	if material == "" {
		return "", nil, errors.New("select the exact material from native respond")
	}
	decision, err := harness.ReadNativeDecisionMaterial(material)
	if err != nil {
		return "", nil, err
	}
	runs, err := owner.ControlRunStates()
	if err != nil {
		return "", nil, err
	}
	for _, run := range runs {
		matched, err := harness.NativeAnswerBelongsToRun(filepath.Join(owner.Root(), app.EngineNamespace, run.RunID), decision.NativeAnswerCandidate)
		if err != nil {
			return "", nil, err
		}
		if matched {
			return run.RunID, decision, nil
		}
	}
	return "", nil, fmt.Errorf("native material does not belong to the selected run's original pending request")
}

// execute runs the command. A refusal explains itself in the diagnostics.
func (call *toolCall) execute(command confirmationCommand) error {
	code, err := command.execute(command.args, call.IO)
	if err == nil && code != 0 {
		err = fmt.Errorf("confirmation was not executed: %s", call.diagnostics.String())
	}
	return err
}

// run executes the command and answers with what it told the conversation and
// the facts its host acts on. A question that needs its text shown first is an
// answer too; a failure keeps the reply the user already gave.
func (call *toolCall) run(command confirmationCommand) (harness.MCPToolResult, error) {
	err := call.execute(command)
	reply := harness.MCPToolResult{Text: strings.TrimSpace(call.output.String()), Program: *call.hostFacts}
	if err == nil {
		return reply, nil
	}
	answered := call.userReply.RunID != ""
	var pending workflowConsumption
	var replyRequired *harness.FormReplyRequired
	var control *workflowControlFeedbackRequired
	switch {
	case answered && errors.As(err, &replyRequired):
		pending = workflowConsumption{Boundary: workflowUserReplyBoundary, Feedback: replyRequired.Error(),
			FeedbackSources: []map[string]string{workflowReplySource(*call.userReply)}, UserReply: call.userReply}
	case answered:
		if text := call.userReply.text(); !strings.Contains(reply.Text, text) {
			reply.Text = strings.TrimPrefix(reply.Text+"\n\n"+text, "\n\n")
		}
		return reply, err
	case errors.As(err, &control):
		pending = workflowConsumption{Boundary: workflowHostFeedback, Feedback: control.feedback, FeedbackProblem: control.problem, FeedbackSources: control.sources, programShows: programShowsConfirmation(call.IO)}
		if call.inlineConfirmation != nil {
			call.inlineConfirmation.display = control.display
		}
	default:
		return reply, err
	}
	told := pending.conversation(nil, "")
	return harness.MCPToolResult{Text: told.text(), Program: workflowHostFacts{FeedbackDeliveries: told.deliveries, Answers: told.answers}}, nil
}
