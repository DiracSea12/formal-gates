package cli

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"time"

	"formal-gates/internal/engine/facade"
	"formal-gates/internal/harness"
	"formal-gates/internal/host"
	"formal-gates/internal/validate"
)

func confirmSavedFile(path string, confirm func(any) error) (func(any) error, error) {
	if confirm == nil || path == "" || path == "-" {
		return confirm, nil
	}
	original, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	return func(value any) error {
		if err := confirm(value); err != nil {
			return err
		}
		current, err := os.ReadFile(path)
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
	defer cancel()
	// The liveness guard cancels the serve when the host is gone: a dead
	// parent process or consecutive unanswered pings.
	pinger := &harness.ServePinger{}
	guard := newServeLivenessGuard(serveLivenessDeps{ping: pinger.Ping, onDead: cancel})
	guard.Start()
	defer guard.Stop()
	return harness.ServeToolsWithContext(ctx, streams.Stdin, streams.Stdout, streams.Stderr, confirmationTools(), func(callCtx context.Context, name string, raw json.RawMessage, confirm func(any) error, metadata json.RawMessage) (any, error) {
		raw, source, owner, err := awaitWorkflowClaudeSource(callCtx, name, raw, metadata)
		if err != nil {
			return nil, err
		}
		var context struct {
			Owner    *facade.OwnerBinding `json:"formal-gates/owner"`
			Provider string               `json:"formal-gates/provider"`
		}
		if len(metadata) != 0 {
			if err := json.Unmarshal(metadata, &context); err != nil {
				return nil, err
			}
		}
		if owner != nil {
			context.Owner = owner
		}
		if context.Owner == nil {
			session, err := host.ConversationSession(metadata)
			if err != nil {
				return nil, err
			}
			if session != "" {
				context.Owner = &facade.OwnerBinding{Session: session}
			}
		}
		current := streams
		current.nativeTurn, err = host.ConversationTurn(metadata)
		if err != nil {
			return nil, err
		}
		current.owner = context.Owner
		current.nativeMetadata = metadata
		current.nativeSource = source
		current.Context = callCtx
		current.nativeChild = pinger.NativeChild
		current.nativeChildAvailable = pinger.SupportsNativeChild
		current.nativeControl = pinger.NativeControl
		current.panelCtl = controller
		value, err := callConfirmationTool(name, raw, current, confirm, *root, *packageRoot)
		return workflowToolPresentation(value), err
	}, nil, pinger), nil
}

func awaitWorkflowClaudeSource(ctx context.Context, name string, raw, metadata json.RawMessage) (json.RawMessage, *workflowNativeSource, *facade.OwnerBinding, error) {
	ticker := time.NewTicker(100 * time.Millisecond)
	defer ticker.Stop()
	for {
		if err := ctx.Err(); err != nil {
			return nil, nil, nil, err
		}
		body, source, owner, err := workflowCallSource(name, raw, metadata)
		if !errors.Is(err, host.ErrInvocationPending) {
			return body, source, owner, err
		}
		select {
		case <-ctx.Done():
			return nil, nil, nil, ctx.Err()
		case <-ticker.C:
		}
	}
}

func confirmationTools() []any {
	root := map[string]any{"type": "string", "description": "Project directory; defaults to the service's current directory. The program resolves its absolute path."}
	position := func(description string) any {
		return map[string]any{"type": "integer", "minimum": 1, "description": description}
	}
	presentation := map[string]any{"type": "array", "description": "After explaining feedback in chat, pass its original feedbackSources to select the next interaction. After a USER_REPLY, pass its returned feedbackSources to acknowledge the reply. These sources route the interaction only; they do not prove a user decision, permission, or host identity.", "items": map[string]any{"type": "object", "properties": map[string]any{"source": map[string]any{"type": "object", "additionalProperties": map[string]any{"type": "string"}}, "problem": map[string]any{"type": "string"}, "fix": map[string]any{"type": "string"}}, "additionalProperties": false}}
	// source is the native host envelope; only the controlling drive call can
	// ask to keep observing interruptions.
	source := func(observeInterruptions bool) any {
		envelope := map[string]any{"type": "object", "description": "Native host integration envelope. Codex Code Mode selects transport and may request exact interruption observation on drive; conversation and turn come from original host metadata.", "properties": map[string]any{"session": map[string]any{"type": "string"}, "agent": map[string]any{"type": "string"}, "transport": map[string]any{"type": "string", "enum": []string{codexCodeModeTransport}}}, "additionalProperties": false}
		if observeInterruptions {
			envelope["properties"].(map[string]any)["observeInterruptions"] = map[string]any{"type": "array", "description": "Continue the existing observer for exact signed interruptions. This selects a cancellable wait; it does not prove a call was made, authorize an interruption, or establish that a child stopped.", "items": map[string]any{"type": "object", "properties": map[string]any{"actionId": map[string]any{"type": "string"}, "payloadDigest": map[string]any{"type": "string"}, "reference": map[string]any{"type": "object"}}, "required": []string{"actionId", "payloadDigest", "reference"}, "additionalProperties": false}}
		}
		return envelope
	}
	tool := func(name, description string, properties map[string]any, required ...string) map[string]any {
		if _, set := properties["source"]; !set {
			properties["source"] = source(false)
		}
		return map[string]any{"name": name, "description": description, "inputSchema": map[string]any{"type": "object", "properties": properties, "required": append([]string{}, required...), "additionalProperties": false}}
	}
	readOnly := func(entry map[string]any) map[string]any {
		entry["annotations"] = map[string]any{"readOnlyHint": true, "destructiveHint": false, "openWorldHint": false}
		return entry
	}
	return []any{
		readOnly(tool("program_source", "Read the installed Codex Code Mode driver. Run it with the original root/run selection and sourceTool. At HOST_FEEDBACK or REVIEW_FEEDBACK, explain the current problem and concrete remedy in chat, then call it again with the original feedback response and presentation: [{source: 1}]. At USER_REPLY, read the user's original input, then pass its feedbackSources when continuing; an unpresented reply is returned again. Source positions only select the interaction and never establish identity, permission, or a user decision. Preserve the returned MCP response and do not invent child identities.", map[string]any{})),
		tool("drive", "Continue the original selected workflow through its existing consumer. At HOST_FEEDBACK or REVIEW_FEEDBACK, explain the current problem and concrete remedy in chat, then call drive again with the returned feedbackSources as presentation source values. At USER_REPLY, read the user's original input, then pass its feedbackSources as presentation when continuing; an unpresented reply is returned again. These sources select the interaction only and never establish permission or a user decision. Issued work, native forms, and full-test authorization retain their original owners.", map[string]any{
			"root": root, "run": position("Original top-level run position; may be omitted when only one run exists"),
			"presentation": presentation, "source": source(true),
			"dispatchErrors": map[string]any{"type": "array", "description": "Fixed native driver reports actual failed calls as effect-unknown evidence; this never grants retry or completes a worker.", "items": map[string]any{"type": "object"}},
		}),
		tool("worker", "Execute only an original issued host worker: claim binds the real calling subagent and returns its complete prompt and managed tools. Read that prompt completely; workspace action=context reads the issued role's original business sections on demand. Workspace and submit use those original managed tools, observe admits completed native facts. The consumer owns dispatch and recovery; a missing program-callable native child API is HOST_SUBAGENT_UNAVAILABLE, not permission for the controlling model to create or continue workers. Never start an independent same-platform session.", map[string]any{
			"material": map[string]any{"type": "string", "description": "Exact original published material path. Required for parallel dispatch; derives scope without root/run/child/worker positions."}, "root": root, "run": position("Original run position"), "child": position("Original child position"), "worker": position("Original issued worker position for claim or observe"), "operation": map[string]any{"type": "string", "enum": []string{"claim", "workspace", "submit", "observe"}}, "arguments": map[string]any{"type": "object", "description": "Original workspace operation or direct semantic body using the prompt and tool schemas returned by claim; program validates its exact schema"},
		}, "operation"),
		tool("select_intake", "Propose a saved configuration for this original intake and request the current host's native selection form. Only the actual user response records completion; a configuration name, ordinary permission approval or a model statement cannot do so. Missing native support, rejection or cancellation leaves the intake unselected and its panel open. Revalidate the exact candidate and complete saved configuration after interaction; current valid selection may be read and reused without repeating this call. Selection closes the corresponding panel but never authorizes or starts a workflow.", map[string]any{
			"root": root, "intake": position("Original published intake position"), "configuration": map[string]any{"type": "string", "description": "Explicit saved configuration choice"},
		}, "intake", "configuration"),
		tool("confirm_start", "Start the workflow after the user explicitly confirms the displayed requirements, solution and saved configuration, with the complete material and exact revisions retained in the original intake in conversation. Call only after that reply; selecting a configuration alone is not startup authorization. A prior independent select_intake or panel selection for this exact published intake is required; configuration parameters, saved defaults and startup confirmation never create that choice. Complete requirement clarification, check the requirements and solution, and draft the route before intake configuration selection. Explicit precheck --clarification-complete records clarificationDigest for all current materials. This tool never creates or refreshes that marker; public Start rejects missing, invalid or outdated completion with a specific reason. The program revalidates the saved intake, selection, configuration and installation admission, then starts the run without a native confirmation form; existing CLI workflow start uses the same path when MCP is unavailable. Control decisions and native answers keep their separate native confirmations.", map[string]any{
			"root": root, "intake": position("Original intake position published by workflow start --precheck"),
			"summary":       map[string]any{"type": "string", "description": "Optional human-readable startup summary; it does not supply startup authorization."},
			"baseSnapshot":  map[string]any{"type": "string", "description": "User-specified native base revision or immutable identity for the run; the program validates and binds it. Omitted uses the current native snapshot."},
			"vcs":           map[string]any{"type": "string", "description": "Native VCS name, using the existing workflow start selection when omitted."},
			"configuration": map[string]any{"type": "string", "description": "Saved configuration name or displayed position"},
		}, "intake"),
		tool("confirm_control", "Request native confirmation of an original saved control candidate. The host directly submits that exact candidate; no approval is returned for the agent to submit.", map[string]any{
			"root": root, "run": position("Original top-level run position; may be omitted when only one run exists"),
			"summary":      map[string]any{"type": "string", "description": "One-sentence human-readable description of the operation being confirmed; hosts may show it in their permission prompt."},
			"candidate":    position("Original confirmationCandidate position published by workflow next or replan"),
			"presentation": presentation,
		}, "candidate"),
		tool("confirm_conversation", "Submit an original saved control candidate only after the user makes the corresponding decision in chat. For a requirement change, first freeze affected work, then edit and bind the complete revised material to the same Ask. For full tests, explain the exact original command, arguments, directory, environment and source and obtain separate authorization for that specific call; a plan approval or other decision is not authorization. A user's explicit cancellation can stop the run. The program validates the original candidate, current run, configuration, revisions and invocation but does not read or authenticate chat messages. Skipping selected nodes, returning to completed nodes and review-finding dispositions remain on the real user confirmation window. No native-form response is fabricated.", map[string]any{
			"root": root, "run": position("Original top-level run position; may be omitted when only one run exists"),
			"candidate":    position("Original confirmationCandidate position published by workflow next"),
			"presentation": presentation,
		}, "candidate"),
		tool("configure_conversation", "Apply the user's explicit chat choice to the existing saved configuration. Select one workflow node, QA mode or gate set. If the result requires confirmation, explain its returned feedback in chat and call again with the same choice and original digest; the user then decides in the native window. The exact scope, candidate and current effects are rechecked before writing. A direct choice saved in the actual configuration panel follows the panel's own path.", map[string]any{
			"root": root, "scope": map[string]any{"type": "string", "enum": []string{"project", "user"}},
			"configuration": map[string]any{"type": "string"}, "flowNode": map[string]any{"type": "string"},
			"qaMode": map[string]any{"type": "string"}, "enabled": map[string]any{"type": "boolean"},
			"gates":    map[string]any{"type": "array", "items": map[string]any{"type": "string"}},
			"allGates": map[string]any{"type": "boolean"}, "noGates": map[string]any{"type": "boolean"},
			"digest": map[string]any{"type": "string", "description": "Original returned change digest after explaining its feedback in chat"},
		}),
		tool("confirm_native", "Request native confirmation and delivery of an original saved answer to the displayed pending host interaction.", map[string]any{
			"root": root, "run": position("Original top-level run position; may be omitted when only one run exists"),
			"material": map[string]any{"type": "string", "description": "Exact original saved native decision payload; selects stable request identity instead of question/decision positions."},
			"summary":  map[string]any{"type": "string", "description": "One-sentence human-readable description of the operation being confirmed; hosts may show it in their permission prompt."},
			"child":    position("Original child position published by workflow show; omitted selects the master"),
			"question": position("Original pending question position published by native show"),
			"decision": position("Original saved decision position published by native respond"),
		}),
		tool("configure", "Open flow configuration panel and wait for its result without occupying the ordinary control-call slot; native confirmations remain exclusive. Library settings panels may open at any time. For intake, first complete requirement clarification from context and facts, ask only substantive gaps, state when no questions remain, and check the requirements and solution. Before the first intake panel, prepare this project's draft route in the formal requirement document solution using the formal-gates-plan block and explicitly precheck the same material with --clarification-complete after clarification is complete. The draft is for review and display, not development authorization. Before intake selection, use settings show, settings show --gates and one settings execution-options call without --execution-node (it lists every execution node with one native catalogue read per platform; do not query node by node) to enumerate current nodes and each choice/configuration option and its consequences; never hardcode node or value lists. Tell the user panel and conversation are not exclusive: while panel is open they may reply with choices, ask the agent to call configure, or run formal-gates config in a terminal; the panel remains available later. The program automatically opens the initial intake panel when workflow start --precheck --clarification-complete publishes a ready new candidate and panelSelection is enabled; the agent must not make a separate first configure call. Use configure later only when the user explicitly requests the panel. Conversation choices remain available without disabling panelSelection or closing the panel first. Save conversation choices through existing settings, then call select_intake with the original intake and saved configuration as a proposal. The program requires the current native selection form response, or a real interactive terminal for CLI workflow select; missing support, rejection or cancellation records no choice and leaves the panel open. Accepted selection binds the complete saved configuration value and current intake; changing that value requires a fresh selection. That step closes the corresponding intake window and resolves the original panel waiter; an explicit configure call returns selected. Only after explaining the current requirements and solution and receiving explicit conversation startup confirmation call confirm_start, which cannot create selection evidence. The panel remains open while its browser connection is alive; do not ask the user to click it again after a conversation selection. With no open panel, conversation selection does not start a panel service or open a browser window; the native selection form is still required. When the user says 打开面板 or asks to open the panel, actually call configure and use force if needed; do not only repeat instructions. With intake, selected records its explicit choice; neither panel save nor conversation selection approves startup or starts a formal workflow. Require an explicit conversation startup decision after explaining the current intake, and keep confirm_control native confirmation. Cancelled or superseded panel results alone do not start anything; a later explicit conversation choice must revalidate the current candidate, refresh/display it if stale, and obtain explicit conversation startup confirmation. If disabled/unavailable, explain the reason and use equivalent settings/conversation choices. During a run, edit its bound configuration; no rebinding. Read the route projection from precheck/window/show flow or drive run.flow; machine output retains the full Run field flowProgress. The projection includes routeChanges and planRevision; follow SKILL.md for route-change notification, summarize actual structural changes and tell the user they can say 打开面板 or run formal-gates config in the project terminal. Do not reopen the panel automatically. Added instances inherit the same saved role configuration, including disabled roles. Preserve existing topology/development-plan confirmation and host permissions. Mention the panel alongside existing approval/blockage/progress/completion messages, not in a separate unsolicited reminder.", map[string]any{
			"root":   map[string]any{"type": "string", "description": "Project directory; defaults to the service's current directory."},
			"intake": position("Original intake position published by workflow start --precheck"),
			"runId":  map[string]any{"type": "string", "description": "Open or reuse the panel window bound to this run instead of an intake or library window."},
			"force":  map[string]any{"type": "boolean", "description": "Open the panel even when panelSelection is disabled"},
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

func callConfirmationTool(name string, raw json.RawMessage, streams IO, confirm func(any) error, serveRoot, packageRoot string) (any, error) {
	call, raw, err := newToolCall(name, raw, streams, confirm, serveRoot, packageRoot)
	if err != nil {
		return nil, err
	}
	var command confirmationCommand
	switch name {
	case "program_source":
		return programSourceResult(raw)
	case "worker":
		return call.worker(raw)
	case "configure":
		return call.configure(raw, streams.panelCtl)
	case "configure_conversation":
		return call.configureConversation(raw)
	case "drive":
		command, err = call.driveCommand(raw, streams)
	case "select_intake":
		command, err = call.selectIntakeCommand(raw)
	case "confirm_start":
		command, err = call.startCommand(raw, packageRoot)
	case "confirm_control":
		command, err = call.controlCommand(raw, false)
	case "confirm_conversation":
		command, err = call.controlCommand(raw, true)
	case "confirm_native":
		command, err = call.nativeAnswerCommand(raw)
	default:
		return nil, fmt.Errorf("unknown confirmation tool %q", name)
	}
	if err != nil {
		return nil, err
	}
	return call.run(command)
}

// newToolCall binds a tool call to the serving host connection and
// takes the caller's presentation out of its arguments.
func newToolCall(name string, raw json.RawMessage, streams IO, confirm func(any) error, serveRoot, packageRoot string) (*toolCall, json.RawMessage, error) {
	call := &toolCall{serveRoot: serveRoot}
	call.IO = IO{Stdin: bytes.NewReader(nil), Stdout: &call.output, Stderr: &call.diagnostics, Context: streams.Context, confirmation: confirm, nativeForm: confirm, nativePermission: confirm, owner: streams.owner, panelCtl: streams.panelCtl}
	call.userReply = &workflowUserReply{}
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(raw, &fields); err != nil {
		return nil, nil, err
	}
	if declaration, exists := fields["presentation"]; exists {
		if name != "drive" && name != "confirm_control" && name != "confirm_conversation" {
			return nil, nil, fmt.Errorf("presentation belongs to the controlling drive or original control confirmation")
		}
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
	call.nativeControl = streams.nativeControl
	call.nativeSource = streams.nativeSource
	call.nativeTurn = streams.nativeTurn
	call.nativeMetadata = streams.nativeMetadata
	call.nativeConfirmation = func(ctx context.Context) func(any) error {
		return harness.ConfirmationWithContext(ctx, confirm)
	}
	// Native controls and answers use the serving host's channel. Startup and
	// requirement changes carry the user's explicit conversational decision.
	if name != "confirm_start" && name != "confirm_conversation" {
		if admission, err := validate.ResolveEngineAdmission(serveRoot, packageRoot); err == nil {
			if descriptor, derr := host.Lookup(admission.Provider); derr == nil {
				call.confirmationChannel = descriptor.Confirmation
			}
		}
		if call.confirmationChannel == host.ConfirmationHostPermission {
			call.confirmation = nil
			if name == "confirm_control" || name == "confirm_native" {
				call.confirmation = workflowInteractionConfirmation(call.IO, func(any) error { return nil })
			}
			call.nativePermission = nil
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

func programSourceResult(raw json.RawMessage) (any, error) {
	var input struct{}
	if err := harness.StrictDecode(raw, &input); err != nil {
		return nil, err
	}
	return map[string]any{"source": validate.CodexWorkerProgram(), "instruction": "Load this source in one allowed Code Mode cell using AsyncFunction(tools, ALL_TOOLS, input), passing the actual tools and original root/run selection plus sourceTool. At HOST_FEEDBACK or REVIEW_FEEDBACK, explain the current problem and concrete remedy in chat, then call the program again with the original feedback response and presentation: [{source: 1}]. At USER_REPLY, read the user's original input, then carry its feedbackSources when continuing; an unpresented reply is returned again. Sources select the interaction only and never establish identity, permission, or a user decision. Return the original MCP response unchanged; do not invent child identities."}, nil
}

func (call *toolCall) worker(raw json.RawMessage) (any, error) {
	var input workflowWorkerInput
	if err := harness.StrictDecode(raw, &input); err != nil {
		return nil, err
	}
	if input.Material == "" || input.Root != "" {
		root, err := call.root(input.Root)
		if err != nil {
			return nil, err
		}
		input.Root = root
	}
	return callWorkflowWorker(input, call.IO)
}

func (call *toolCall) configure(raw json.RawMessage, panelCtl *panelController) (any, error) {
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
	if panelCtl == nil {
		return nil, fmt.Errorf("panel controller unavailable")
	}
	ctx := call.Context
	if ctx == nil {
		ctx = context.Background()
	}
	return panelCtl.configure(ctx, root, intake, input.RunID, input.Force)
}

func (call *toolCall) configureConversation(raw json.RawMessage) (any, error) {
	var input workflowConfigurationChoice
	if err := harness.StrictDecode(raw, &input); err != nil {
		return nil, err
	}
	root, err := call.root(input.Root)
	if err != nil {
		return nil, err
	}
	input.Root = root
	return workflowConfigurationConversation(call.IO, input)
}

func (call *toolCall) driveCommand(raw json.RawMessage, streams IO) (confirmationCommand, error) {
	var input struct {
		Root           string                           `json:"root"`
		Run            int                              `json:"run"`
		DispatchErrors []facade.HostWorkerDispatchError `json:"dispatchErrors"`
	}
	if err := harness.StrictDecode(raw, &input); err != nil {
		return confirmationCommand{}, err
	}
	if input.Run < 0 {
		return confirmationCommand{}, fmt.Errorf("select an original top-level run position")
	}
	root, err := call.root(input.Root)
	if err != nil {
		return confirmationCommand{}, err
	}
	for _, report := range input.DispatchErrors {
		if !workflowCodeModeConfirmation(streams) {
			return confirmationCommand{}, fmt.Errorf("native dispatch errors require the original controlling Code Mode transport")
		}
		f, original, err := facade.OpenWorkerMaterial(report.Material.Path)
		if err != nil {
			return confirmationCommand{}, err
		}
		if original != report.Material {
			return confirmationCommand{}, fmt.Errorf("native dispatch error differs from its original material")
		}
		if err := f.RecordHostWorkerDispatchError(root, report, streams.nativeMetadata); err != nil {
			return confirmationCommand{}, err
		}
	}
	return confirmationCommand{[]string{"--root", root, "--run", strconv.Itoa(input.Run)}, runWorkflowDrive}, nil
}

func (call *toolCall) selectIntakeCommand(raw json.RawMessage) (confirmationCommand, error) {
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
	return confirmationCommand{[]string{"--root", root, "--intake", strconv.Itoa(input.Intake), "--configuration", input.Configuration}, runWorkflowSelect}, nil
}

func (call *toolCall) startCommand(raw json.RawMessage, packageRoot string) (confirmationCommand, error) {
	var input struct {
		Root          string `json:"root"`
		Intake        int    `json:"intake"`
		Summary       string `json:"summary"`
		BaseSnapshot  string `json:"baseSnapshot"`
		VCS           string `json:"vcs"`
		Configuration string `json:"configuration"`
	}
	if err := harness.StrictDecode(raw, &input); err != nil {
		return confirmationCommand{}, err
	}
	if input.Intake < 1 {
		return confirmationCommand{}, fmt.Errorf("select an original intake position")
	}
	root, err := call.root(input.Root)
	if err != nil {
		return confirmationCommand{}, err
	}
	var identity [16]byte
	if _, err := rand.Read(identity[:]); err != nil {
		return confirmationCommand{}, err
	}
	args := []string{"--root", root, "--run-id", fmt.Sprintf("run-%x", identity), "--intake", strconv.Itoa(input.Intake)}
	if input.BaseSnapshot != "" {
		args = append(args, "--base-snapshot", input.BaseSnapshot)
	}
	if input.VCS != "" {
		args = append(args, "--vcs", input.VCS)
	}
	configuration, err := facade.StartConfiguration(root, input.Configuration)
	if err != nil {
		return confirmationCommand{}, err
	}
	args = append(args, "--configuration", configuration.ConfigurationName)
	if packageRoot != "" {
		args = append(args, "--package-root", packageRoot)
	}
	return confirmationCommand{args, runWorkflowStart}, nil
}

// controlCommand submits a saved control candidate, either through the
// serving host's confirmation or as the user's decision in conversation, which
// carries no host summary.
func (call *toolCall) controlCommand(raw json.RawMessage, conversation bool) (confirmationCommand, error) {
	var input struct {
		Root      string  `json:"root"`
		Run       int     `json:"run"`
		Summary   *string `json:"summary"`
		Candidate int     `json:"candidate"`
	}
	if err := harness.StrictDecode(raw, &input); err != nil {
		return confirmationCommand{}, err
	}
	if conversation && input.Summary != nil {
		return confirmationCommand{}, fmt.Errorf("a conversation decision carries no host summary")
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
	return confirmationCommand{append(args, "--single-step"), runWorkflowSubmit}, nil
}

func (call *toolCall) nativeAnswerCommand(raw json.RawMessage) (confirmationCommand, error) {
	var input struct {
		Root     string `json:"root"`
		Run      int    `json:"run"`
		Summary  string `json:"summary"`
		Child    int    `json:"child"`
		Question int    `json:"question"`
		Decision int    `json:"decision"`
		Material string `json:"material"`
	}
	if err := harness.StrictDecode(raw, &input); err != nil {
		return confirmationCommand{}, err
	}
	if input.Material == "" && (input.Question < 1 || input.Decision < 1 || input.Child < 0) {
		return confirmationCommand{}, fmt.Errorf("select original native question, decision and child positions")
	}
	root, err := call.root(input.Root)
	if err != nil {
		return confirmationCommand{}, err
	}
	if input.Material != "" {
		if input.Question != 0 || input.Decision != 0 || input.Child != 0 {
			return confirmationCommand{}, fmt.Errorf("select an exact native decision material or displayed positions")
		}
		return call.nativeMaterialCommand(root, input.Run, input.Material)
	}
	args := []string{"respond", "--root", root, "--question", strconv.Itoa(input.Question), "--decision", strconv.Itoa(input.Decision)}
	if input.Child == 0 {
		args = append(args, "--run", strconv.Itoa(input.Run))
	} else {
		runs, err := call.controlRuns(root, input.Run, "select a current top-level run")
		if err != nil {
			return confirmationCommand{}, err
		}
		if input.Child >= len(runs) {
			return confirmationCommand{}, fmt.Errorf("select a current child position")
		}
		args = append(args, "--run-id", runs[input.Child].RunID)
	}
	return confirmationCommand{args, runNativeInteraction}, nil
}

// nativeMaterialCommand answers with an exact saved decision, which must
// belong to a pending request of the selected run.
func (call *toolCall) nativeMaterialCommand(root string, run int, material string) (confirmationCommand, error) {
	candidate, err := harness.ReadNativeAnswerCandidate(material)
	if err != nil {
		return confirmationCommand{}, err
	}
	runs, err := call.controlRuns(root, run, "select the original native decision's top-level run")
	if err != nil {
		return confirmationCommand{}, err
	}
	bound := false
	for _, run := range runs {
		matched, err := harness.NativeAnswerBelongsToRun(filepath.Join(root, facade.EngineNamespace, run.RunID), candidate)
		if err != nil {
			return confirmationCommand{}, err
		}
		bound = bound || matched
	}
	if !bound {
		return confirmationCommand{}, fmt.Errorf("native decision does not belong to the selected run's original pending request")
	}
	return confirmationCommand{[]string{"--decision-file", material}, func(args []string, streams IO) (int, error) {
		return harness.NativeRespondWithConfirmation(args, streams.Stderr, string(streams.confirmationChannel), streams.confirmation), nil
	}}, nil
}

// controlRuns lists the selected top-level run and its children; the run
// choices print to the call's output when the selection is ambiguous.
func (call *toolCall) controlRuns(root string, run int, unselected string) ([]facade.Run, error) {
	id := ""
	owner, selected, err := selectWorkflowRun(root, &id, run, &call.output)
	if err != nil {
		return nil, err
	}
	if !selected || owner == nil {
		return nil, errors.New(unselected)
	}
	return owner.ControlRuns()
}

// run executes the command and turns its result, a user reply it collected
// or the feedback it requires into the tool response.
func (call *toolCall) run(command confirmationCommand) (any, error) {
	code, err := command.execute(command.args, call.IO)
	if err != nil || code != 0 {
		view := map[string]any{}
		_ = json.Unmarshal(call.output.Bytes(), &view)
		if view == nil {
			view = map[string]any{}
		}
		if _, reported := view["userReply"]; !reported && call.userReply.RunID != "" {
			sources, _ := view["feedbackSources"].([]any)
			view["userReply"], view["feedbackSources"] = call.userReply, append(sources, workflowReplySource(*call.userReply))
		}
		var replyRequired *harness.FormReplyRequired
		if errors.As(err, &replyRequired) && call.userReply.RunID != "" {
			view["boundary"], view["feedback"] = "USER_REPLY", replyRequired.Error()
			return view, nil
		}
		if workflowResultUserReply(view) {
			failure := err
			if failure == nil {
				failure = fmt.Errorf("confirmation was not executed: %s", call.diagnostics.String())
			}
			view["boundary"], view["error"] = "BLOCKED", failure.Error()
			return view, failure
		}
	}
	if err != nil {
		var feedback *workflowControlFeedbackRequired
		if errors.As(err, &feedback) {
			return map[string]any{"boundary": "HOST_FEEDBACK", "feedback": feedback.feedback, "feedbackSources": feedback.sources}, nil
		}
		var reviewFeedback *workflowReviewFeedbackRequired
		if errors.As(err, &reviewFeedback) {
			return map[string]any{"boundary": "HOST_FEEDBACK", "feedback": reviewFeedback.feedback, "feedbackSources": reviewFeedback.sources}, nil
		}
		return nil, err
	}
	if code != 0 {
		return nil, fmt.Errorf("confirmation was not executed: %s", call.diagnostics.String())
	}
	if json.Valid(call.output.Bytes()) {
		return json.RawMessage(call.output.Bytes()), nil
	}
	return map[string]any{"output": call.output.String()}, nil
}
