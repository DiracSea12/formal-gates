package cli

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strconv"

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
	controller, err := newPanelController()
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
		var context struct {
			Owner *facade.OwnerBinding `json:"formal-gates/owner"`
		}
		if len(metadata) != 0 {
			if err := json.Unmarshal(metadata, &context); err != nil {
				return nil, err
			}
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
		current.owner = context.Owner
		current.Context = callCtx
		current.panelCtl = controller
		value, err := callConfirmationTool(name, raw, current, confirm, *root, *packageRoot)
		return workflowToolPresentation(value), err
	}, nil, pinger), nil
}

func confirmationTools() []any {
	root := map[string]any{"type": "string", "description": "Project directory; defaults to the service's current directory. The program resolves its absolute path."}
	position := func(description string) any {
		return map[string]any{"type": "integer", "minimum": 1, "description": description}
	}
	tool := func(name, description string, properties map[string]any, required ...string) any {
		return map[string]any{"name": name, "description": description, "inputSchema": map[string]any{"type": "object", "properties": properties, "required": append([]string{}, required...), "additionalProperties": false}}
	}
	return []any{
		tool("drive", "Continue the original selected workflow through its existing consumer. The program executes issued work and presents pending review choices through this current host's native form, then continues to the next actual boundary. It does not create a run, select a route, bypass a user decision, or authorize full tests.", map[string]any{
			"root": root, "run": position("Original top-level run position; may be omitted when only one run exists"),
		}),
		tool("worker", "Execute only an original issued host worker: claim binds the real calling subagent and returns its complete prompt and managed tools. Read that prompt completely; workspace action=context reads the issued role's original business sections on demand. Workspace and submit use those original managed tools, observe admits completed native facts. The consumer owns dispatch and recovery; a missing program-callable native child API is HOST_SUBAGENT_UNAVAILABLE, not permission for the controlling model to create or continue workers. Never start an independent same-platform session.", map[string]any{
			"material": map[string]any{"type": "string", "description": "Exact original published material path. Required for parallel dispatch; derives scope without root/run/child/worker positions."}, "root": root, "run": position("Original run position"), "child": position("Original child position"), "worker": position("Original issued worker position for claim or observe"), "operation": map[string]any{"type": "string", "enum": []string{"claim", "workspace", "submit", "observe"}}, "arguments": map[string]any{"type": "object", "description": "Original workspace operation or direct semantic body using the prompt and tool schemas returned by claim; program validates its exact schema"},
		}, "operation"),
		tool("select_intake", "Record the user's explicit configuration choice for this original intake, independently of startup confirmation. Saving or activating a configuration does not select an intake. Closes its open panel after selection; works without a panel.", map[string]any{
			"root": root, "intake": position("Original published intake position"), "configuration": map[string]any{"type": "string", "description": "Explicit saved configuration choice"},
		}, "intake", "configuration"),
		tool("confirm_start", "Start the workflow after the user explicitly confirms the complete displayed requirements, solution, exact revisions, and saved configuration in conversation. Call only after that reply; selecting a configuration alone is not startup authorization. A prior independent select_intake or panel selection for this exact published intake is required; configuration parameters, saved defaults and startup confirmation never create that choice. Complete requirement clarification, check the requirements and solution, and draft the route before intake configuration selection. Explicit precheck --clarification-complete records clarificationDigest for all current materials. This tool never creates or refreshes that marker; public Start rejects missing, invalid or outdated completion with a specific reason. The program revalidates the saved intake, selection, configuration and installation admission, then starts the run without a native confirmation form; existing CLI workflow start uses the same path when MCP is unavailable. Control decisions and native answers keep their separate native confirmations.", map[string]any{
			"root": root, "intake": position("Original intake position published by workflow start --precheck"),
			"summary":       map[string]any{"type": "string", "description": "Optional human-readable startup summary; it does not supply startup authorization."},
			"baseSnapshot":  map[string]any{"type": "string", "description": "User-specified native base revision or immutable identity for the run; the program validates and binds it. Omitted uses the current native snapshot."},
			"vcs":           map[string]any{"type": "string", "description": "Native VCS name, using the existing workflow start selection when omitted."},
			"configuration": map[string]any{"type": "string", "description": "Saved configuration name or displayed position"},
		}, "intake"),
		tool("confirm_control", "Request native confirmation of an original saved control candidate. The host directly submits that exact candidate; no approval is returned for the agent to submit.", map[string]any{
			"root": root, "run": position("Original top-level run position; may be omitted when only one run exists"),
			"summary":   map[string]any{"type": "string", "description": "One-sentence human-readable description of the operation being confirmed; hosts may show it in their permission prompt."},
			"candidate": position("Original confirmationCandidate position published by workflow next or replan"),
		}, "candidate"),
		tool("confirm_native", "Request native confirmation and delivery of an original saved answer to the displayed pending host interaction.", map[string]any{
			"root": root, "run": position("Original top-level run position; may be omitted when only one run exists"),
			"summary":  map[string]any{"type": "string", "description": "One-sentence human-readable description of the operation being confirmed; hosts may show it in their permission prompt."},
			"child":    position("Original child position published by workflow show; omitted selects the master"),
			"question": position("Original pending question position published by native show"),
			"decision": position("Original saved decision position published by native respond"),
		}, "question", "decision"),
		tool("configure", "Open flow configuration panel and wait for its result without occupying the ordinary control-call slot; native confirmations remain exclusive. Library settings panels may open at any time. For intake, first complete requirement clarification from context and facts, ask only substantive gaps, state when no questions remain, and check the requirements and solution. Before the first intake panel, prepare this project's draft route in the formal requirement document solution using the formal-gates-plan block and explicitly precheck the same material with --clarification-complete after clarification is complete. The draft is for review and display, not development authorization. Before intake selection, use settings show, settings show --gates and settings execution-options to enumerate current nodes and each choice/configuration option and its consequences; never hardcode node or value lists. Tell the user panel and conversation are not exclusive: while panel is open they may reply with choices, ask the agent to call configure, or run formal-gates config in a terminal; the panel remains available later. The program automatically opens the initial intake panel when workflow start --precheck --clarification-complete publishes a ready new candidate and panelSelection is enabled; the agent must not make a separate first configure call. Use configure later only when the user explicitly requests the panel. Conversation choices remain available without disabling panelSelection or closing the panel first. Save conversation choices through existing settings, then call select_intake with the original intake and saved configuration as a separate selection step. That step closes the corresponding intake window and resolves the original panel waiter; an explicit configure call returns selected. Only after complete display and explicit conversation startup confirmation call confirm_start, which cannot create selection evidence. The panel remains open while its browser connection is alive; do not ask the user to click it again after a conversation selection. With no open window, conversation selection does not start a panel service or open a window. When the user says 打开面板 or asks to open the panel, actually call configure and use force if needed; do not only repeat instructions. With intake, selected records its explicit choice; neither panel save nor conversation selection approves startup or starts a formal workflow. Require an explicit conversation startup decision after displaying the complete intake, and keep confirm_control native confirmation. Cancelled or superseded panel results alone do not start anything; a later explicit conversation choice must revalidate the current candidate, refresh/display it if stale, and obtain explicit conversation startup confirmation. If disabled/unavailable, explain the reason and use equivalent settings/conversation choices. During a run, edit its bound configuration; no rebinding. Read the route projection from precheck/window/show flow or drive run.flow; machine output retains the full Run field flowProgress. The projection includes routeChanges and planRevision; follow SKILL.md for route-change notification, summarize actual structural changes and tell the user they can say 打开面板 or run formal-gates config in the project terminal. Do not reopen the panel automatically. Added instances inherit the same saved role configuration, including disabled roles. Preserve existing topology/development-plan confirmation and host permissions. Mention the panel alongside existing approval/blockage/progress/completion messages, not in a separate unsolicited reminder.", map[string]any{
			"root":   map[string]any{"type": "string", "description": "Project directory; defaults to the service's current directory."},
			"intake": position("Original intake position published by workflow start --precheck"),
			"force":  map[string]any{"type": "boolean", "description": "Open the panel even when panelSelection is disabled"},
		}),
	}
}

func callConfirmationTool(name string, raw json.RawMessage, streams IO, confirm func(any) error, serveRoot, packageRoot string) (any, error) {
	var output, errors bytes.Buffer
	invocation := IO{Stdin: bytes.NewReader(nil), Stdout: &output, Stderr: &errors, Context: streams.Context, confirmation: confirm, nativeForm: confirm, owner: streams.owner, panelCtl: streams.panelCtl}
	// Control decisions and native answers use the serving host's channel.
	// Startup instead carries the user's conversational decision.
	if name != "confirm_start" {
		if admission, err := validate.ResolveEngineAdmission(serveRoot, packageRoot); err == nil {
			if descriptor, derr := host.Lookup(admission.Provider); derr == nil {
				invocation.confirmationChannel = descriptor.Confirmation
			}
		}
		if invocation.confirmationChannel == host.ConfirmationHostPermission {
			invocation.confirmation = func(any) error { return nil }
		}
	}
	// The serve's -root is the service's project directory: an omitted call
	// root means it, and relative call roots resolve against it.
	rootPath := func(root string) (string, error) {
		base := serveRoot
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
	var args []string
	var execute func([]string, IO) (int, error)
	switch name {
	case "drive":
		var input struct {
			Root string `json:"root"`
			Run  int    `json:"run"`
		}
		if err := harness.StrictDecode(raw, &input); err != nil {
			return nil, err
		}
		if input.Run < 0 {
			return nil, fmt.Errorf("select an original top-level run position")
		}
		root, err := rootPath(input.Root)
		if err != nil {
			return nil, err
		}
		args = []string{"--root", root, "--run", strconv.Itoa(input.Run)}
		execute = runWorkflowDrive
	case "worker":
		var input workflowWorkerInput
		if err := harness.StrictDecode(raw, &input); err != nil {
			return nil, err
		}
		if input.Material == "" || input.Root != "" {
			root, err := rootPath(input.Root)
			if err != nil {
				return nil, err
			}
			input.Root = root
		}
		return callWorkflowWorker(input, invocation)
	case "configure":
		var input struct {
			Root   string `json:"root"`
			Intake *int   `json:"intake"`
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
		root, err := rootPath(input.Root)
		if err != nil {
			return nil, err
		}
		if streams.panelCtl == nil {
			return nil, fmt.Errorf("panel controller unavailable")
		}
		callCtx := invocation.Context
		if callCtx == nil {
			callCtx = context.Background()
		}
		result, err := streams.panelCtl.configure(callCtx, root, intake, input.Force)
		if err != nil {
			return nil, err
		}
		return result, nil
	case "select_intake":
		var input struct {
			Root          string `json:"root"`
			Intake        int    `json:"intake"`
			Configuration string `json:"configuration"`
		}
		if err := harness.StrictDecode(raw, &input); err != nil {
			return nil, err
		}
		root, err := rootPath(input.Root)
		if err != nil {
			return nil, err
		}
		invocation.panelCtl = streams.panelCtl
		args = []string{"--root", root, "--intake", strconv.Itoa(input.Intake), "--configuration", input.Configuration}
		execute = runWorkflowSelect
	case "confirm_start":
		var input struct {
			Root          string `json:"root"`
			Intake        int    `json:"intake"`
			Summary       string `json:"summary"`
			BaseSnapshot  string `json:"baseSnapshot"`
			VCS           string `json:"vcs"`
			Configuration string `json:"configuration"`
		}
		if err := harness.StrictDecode(raw, &input); err != nil {
			return nil, err
		}
		if input.Intake < 1 {
			return nil, fmt.Errorf("select an original intake position")
		}
		root, err := rootPath(input.Root)
		if err != nil {
			return nil, err
		}
		var identity [16]byte
		if _, err := rand.Read(identity[:]); err != nil {
			return nil, err
		}
		args = []string{"--root", root, "--run-id", fmt.Sprintf("run-%x", identity), "--intake", strconv.Itoa(input.Intake)}
		if input.BaseSnapshot != "" {
			args = append(args, "--base-snapshot", input.BaseSnapshot)
		}
		if input.VCS != "" {
			args = append(args, "--vcs", input.VCS)
		}
		configuration, err := facade.StartConfiguration(root, input.Configuration)
		if err != nil {
			return nil, err
		}

		args = append(args, "--configuration", configuration.ConfigurationName)
		if packageRoot != "" {
			args = append(args, "--package-root", packageRoot)
		}
		execute = runWorkflowStart
	case "confirm_control":
		var input struct {
			Root      string `json:"root"`
			Run       int    `json:"run"`
			Summary   string `json:"summary"`
			Candidate int    `json:"candidate"`
		}
		if err := harness.StrictDecode(raw, &input); err != nil {
			return nil, err
		}
		if input.Candidate < 1 {
			return nil, fmt.Errorf("select an original control candidate position")
		}
		root, err := rootPath(input.Root)
		if err != nil {
			return nil, err
		}
		args = []string{"--root", root, "--run", strconv.Itoa(input.Run), "--confirmation-candidate", strconv.Itoa(input.Candidate), "--single-step"}
		execute = runWorkflowSubmit
	case "confirm_native":
		var input struct {
			Root     string `json:"root"`
			Run      int    `json:"run"`
			Summary  string `json:"summary"`
			Child    int    `json:"child"`
			Question int    `json:"question"`
			Decision int    `json:"decision"`
		}
		if err := harness.StrictDecode(raw, &input); err != nil {
			return nil, err
		}
		if input.Question < 1 || input.Decision < 1 || input.Child < 0 {
			return nil, fmt.Errorf("select original native question, decision and child positions")
		}
		root, err := rootPath(input.Root)
		if err != nil {
			return nil, err
		}
		args = []string{"respond", "--root", root, "--question", strconv.Itoa(input.Question), "--decision", strconv.Itoa(input.Decision)}
		if input.Child == 0 {
			args = append(args, "--run", strconv.Itoa(input.Run))
		} else {
			id := ""
			owner, selected, err := selectWorkflowRun(root, &id, input.Run, &output)
			if err != nil {
				return nil, err
			}
			if !selected || owner == nil {
				return nil, fmt.Errorf("select a current top-level run")
			}
			runs, err := owner.ControlRuns()
			if err != nil {
				return nil, err
			}
			if input.Child >= len(runs) {
				return nil, fmt.Errorf("select a current child position")
			}
			args = append(args, "--run-id", runs[input.Child].RunID)
		}
		execute = runNativeInteraction
	default:
		return nil, fmt.Errorf("unknown confirmation tool %q", name)
	}
	code, err := execute(args, invocation)
	if err != nil {
		return nil, err
	}
	if code != 0 {
		return nil, fmt.Errorf("confirmation was not executed: %s", errors.String())
	}
	if json.Valid(output.Bytes()) {
		return json.RawMessage(output.Bytes()), nil
	}
	return map[string]any{"output": output.String()}, nil
}
