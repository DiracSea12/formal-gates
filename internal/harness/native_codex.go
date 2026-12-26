package harness

// Codex app-server owns persistent threads, turn identity and permissions.
// This adapter speaks its native stdio protocol and observes the same raw
// evidence on live completion and recovery. Recovery never starts a turn.

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"os"
	"os/signal"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"sync/atomic"
	"syscall"
	"time"

	"formal-gates/internal/atomicfile"
	"formal-gates/internal/commandline"
	"formal-gates/internal/engine/plan"
	"formal-gates/internal/engine/worker"
	"formal-gates/internal/engine/workflow"
	"formal-gates/internal/host"
	"formal-gates/internal/jsondoc"
	"formal-gates/internal/mcp"
)

var codexNative = nativeImplementation{
	nativePaths: codexPaths,
	configRoot:  codexConfigRoot,
	options: []nativeOptionRule{
		{name: "service_tier", anyText: true},
		{name: "model_context_window", numbers: &nativeOptionRange{math.MinInt64, math.MaxInt64}},
	},
	commands: []platformCommand{
		{name: "codex-hook-client", arguments: 1, usage: codexHookMaintenanceUsage, run: codexHookClient},
		{name: "codex-hook-target", arguments: 1, usage: codexHookMaintenanceUsage, run: codexHookTarget},
		{name: "codex-tool-permission", arguments: 1, usage: "harness codex-tool-permission requires the original job directory", run: codexPermission(codexToolPermission)},
		{name: "codex-parent-permission", usage: unknownNativeCommand, run: codexPermission(codexParentPermission)},
	},
	execute:          codexExecute,
	observe:          codexObserve,
	verifySource:     codexVerifySource,
	continuation:     codexContinuationEvidence,
	verifyStart:      codexCheckConfiguration,
	readTurn:         codexReadTurn,
	interactionSpec:  codexInteractions.lookup,
	readCalls:        codexNativeCalls,
	observeChild:     codexChildObservation,
	recordedMessage:  codexRecordedMessage,
	startDeferral:    codexVerifyStartDeferral,
	readInterruption: codexResultInterruption,
	messageReceipts:  codexMessageReceipts,
	usageSource:      codexUsageSource,
	executionUsage:   codexExecutionUsage,
}

func codexVerifyStartDeferral(operation workflow.ExecutionOperation, reason string, caller *host.Call, descriptor host.Descriptor) (bool, error) {
	if reason != "collab spawn failed: agent thread limit reached" {
		return false, nil
	}
	// The managed connection has already qualified the issuing Code Mode
	// cell when receiving the dispatch receipt. Callbacks supply their own.
	if caller == nil {
		return true, nil
	}
	home, err := host.CodexCreationHome(operation.Request)
	if err != nil {
		return false, err
	}
	_, _, err = descriptor.CommandCell(home, *caller)
	return err == nil, nil
}

// Codex reads session hooks from its original config overrides. The thread's
// bypass_hook_trust enables these program-owned hooks without a trust store.
func codexPreToolUse(command string) string {
	return `hooks.PreToolUse=[{matcher=".*",hooks=[{type="command",command=` + strconv.Quote(command) + `}]}]`
}

func codexToolArguments(directory string) ([]string, error) {
	server, err := nativeToolServer(directory)
	if err != nil {
		return nil, err
	}
	command := commandline.QuoteArg(jsondoc.Text(server["command"])) + " harness codex-tool-permission " + commandline.QuoteArg(directory)
	return []string{"-c", codexPreToolUse(command)}, nil
}

func codexRequiresUserInput(material *worker.Material) bool {
	if material == nil || material.Input.Validation == nil || material.Input.Validation.Development == nil {
		return false
	}
	return slices.Contains(material.Input.Validation.Development.Batch.ExecutionRequirements, plan.CapabilityUserInteraction)
}

type codexToolHook struct {
	Event   string `json:"hook_event_name"`
	Tool    string `json:"tool_name"`
	Input   any    `json:"tool_input"`
	Cwd     string `json:"cwd"`
	Agent   string `json:"agent_id"`
	Session string `json:"session_id"`
	Turn    string `json:"turn_id"`
	Call    string `json:"tool_use_id"`
	Path    string `json:"transcript_path"`
}

// codexPermission answers one PreToolUse hook. Codex goes on unless the reply
// carries the reason for a denial.
func codexPermission(decide func(args []string, input codexToolHook, reply func(denial string) error, services ExecutionServices) error) func([]string, io.Reader, io.Writer, io.Writer, ExecutionServices) int {
	return func(args []string, in io.Reader, out, errout io.Writer, services ExecutionServices) int {
		reply := func(denial string) error {
			output := map[string]any{}
			if denial != "" {
				output["hookSpecificOutput"] = map[string]any{"hookEventName": "PreToolUse", "permissionDecision": "deny", "permissionDecisionReason": denial}
			}
			return json.NewEncoder(out).Encode(output)
		}
		var input codexToolHook
		err := json.NewDecoder(in).Decode(&input)
		if err == nil {
			err = decide(args, input, reply, services)
		}
		if err != nil {
			fmt.Fprintln(errout, err)
			return 2
		}
		return 0
	}
}

func codexParentPermission(_ []string, input codexToolHook, reply func(string) error, _ ExecutionServices) error {
	if input.Event == "PreToolUse" && input.parentAllowed() {
		return reply("")
	}
	return reply("Use the issued parent Code Mode cell or the registered child's worker tool.")
}

func codexToolPermission(args []string, input codexToolHook, reply func(string) error, services ExecutionServices) error {
	directory := args[0]
	tools, request, err := openNativeWorkspaceTools(directory, services)
	if err != nil {
		return err
	}
	if _, err := tools.loadIssuedMaterial(request, false); err != nil {
		return err
	}
	original := jsondoc.Object(request)
	release, err := admitExecution(directory, original, services)
	if err != nil {
		return err
	}
	if release != nil {
		defer release()
	}
	denial := "Use the managed workspace interface instead of " + input.Tool
	switch {
	case original["provider"] != host.Codex || input.Event != "PreToolUse":
		return reply(denial)
	case input.Tool == "request_user_input_async" && codexRequiresUserInput(tools.material):
		return reply("Use request_user_input to present the original choices and optional note. Wait for the user's response.")
	case !tools.controllerCommands && tools.allowsNativeCommands():
		payload := map[string]any{"tool_name": input.Tool, "tool_input": input.Input, "cwd": input.Cwd}
		if err := recordNativeToolWrite(directory, original, payload, services); err != nil {
			var rejection *workflow.RejectedError
			if errors.As(err, &rejection) && rejection.Code == workflow.CodeChangeBarrierActive {
				return reply(err.Error())
			}
			return err
		}
		return reply("")
	case resolveNativePath(input.Cwd) == tools.workspace && (input.Tool == nativeWorkspaceTool || input.Tool == nativeSemanticTool ||
		input.Tool == "exec" || input.Tool == "wait" || tools.controllerCommands && input.Tool == nativeCommandTool):
		return reply("")
	}
	return reply(denial)
}

func codexWorkspaceReply(ctx context.Context, tools *nativeWorkspaceTools, params any, thread, turn string) (*nativeReply, error) {
	callID, _ := jsondoc.Get(params, "callId").(string)
	namespace := jsondoc.Get(params, "namespace")
	name := jsondoc.Text(jsondoc.Get(params, "tool"))
	if jsondoc.Get(params, "threadId") != thread || jsondoc.Get(params, "turnId") != turn || callID == "" || (name != nativeWorkspaceTool && name != nativeSemanticTool && !(tools.controllerCommands && name == nativeCommandTool)) || (namespace != nil && namespace != "") {
		return nil, &blockedError{message: "CODEX_BINDING: dynamic tool differs from original thread/turn/registration"}
	}
	raw, err := json.Marshal(jsondoc.Get(params, "arguments"))
	if err != nil {
		return nil, err
	}
	defer tools.leaveExecutionWindow()
	tools.callID = callID
	var value any
	var callErr error
	if name == nativeCommandTool {
		value, callErr = tools.invokeNativeCommand(ctx, turn != "", raw)
	} else {
		value, callErr = tools.invokeCall(ctx, name, raw, turn)
	}
	content := ""
	if callErr != nil {
		content = callErr.Error()
		if rejection, ok := value.(mcp.SemanticContractRejection); ok {
			body, err := json.Marshal(map[string]any{"error": content, "requirementRejected": rejection.RequirementRejected})
			if err != nil {
				return nil, err
			}
			content = string(body)
		}
	} else {
		body, err := json.Marshal(value)
		if err != nil {
			return nil, err
		}
		content = string(body)
	}
	reply := codexToolResult(callErr == nil, content)
	request, err := json.Marshal(map[string]any{"method": "item/tool/call", "params": params})
	if err != nil {
		return nil, err
	}
	if err := tools.recordCall(request, reply.payload["result"]); err != nil {
		return nil, err
	}
	return reply, nil
}

var codexConfigRoot = nativeSetting{name: "codexConfigRoot", variable: "CODEX_HOME", directory: ".codex"}

var codexPaths = nativePaths{provider: "codex", program: codexProgram, settings: []nativeSetting{codexConfigRoot}, bind: codexBind}

// codexExtensionBinDirs is the chatgpt extension's platform binary directory
// naming: GOOS/GOARCH mapped onto the bundle's own triples.
var codexExtensionBinDirs = map[string]string{
	"windows/amd64": "windows-x86_64",
	"windows/arm64": "windows-aarch64",
	"darwin/amd64":  "darwin-x86_64",
	"darwin/arm64":  "darwin-aarch64",
	"linux/amd64":   "linux-x86_64",
	"linux/arm64":   "linux-aarch64",
}

func codexDesktopCandidates() []string {
	switch runtime.GOOS {
	case "windows":
		if local := os.Getenv("LOCALAPPDATA"); local != "" {
			// The desktop launcher retains its runtime under a 16-digit hash.
			release := strings.Repeat("[0-9a-f]", 16)
			pattern := filepath.Join(local, "OpenAI", "Codex", "bin", release, "codex.exe")
			active := os.Getenv("CODEX_APP_RUNTIME_CLI_PATH")
			if matches, _ := filepath.Match(pattern, active); matches {
				return []string{active, pattern}
			}
			return []string{pattern}
		}
	case "darwin":
		roots := []string{"/Applications"}
		if home, err := os.UserHomeDir(); err == nil {
			roots = append(roots, filepath.Join(home, "Applications"))
		}
		var candidates []string
		for _, root := range roots {
			for _, name := range []string{"ChatGPT.app", "Codex.app"} {
				resources := filepath.Join(root, name, "Contents", "Resources")
				candidates = append(candidates, filepath.Join(resources, "codex-cli", "CodexCLI.app", "Contents", "MacOS", "codex"), filepath.Join(resources, "codex"))
			}
		}
		return candidates
	}
	return nil
}

func codexExtensionCandidates() []string {
	binary := "codex"
	if runtime.GOOS == "windows" {
		binary += ".exe"
	}
	candidates := []string{}
	if platform := codexExtensionBinDirs[runtime.GOOS+"/"+runtime.GOARCH]; platform != "" {
		for _, root := range nativeEditorExtensionRoots() {
			candidates = append(candidates, filepath.Join(root, "openai.chatgpt-*", "bin", platform, binary))
		}
	}
	return candidates
}

func codexLaunchPath(executable string) (string, string, error) {
	if executable != "" {
		return nativeExecutablePath(executable)
	}
	bundles := append(codexDesktopCandidates(), codexExtensionCandidates()...)
	path, source, err := nativeStandaloneCLI("codex", nativeBundleMatch(bundles))
	if err != nil {
		if candidate, origin, ok := nativeFixedLaunch(bundles...); ok {
			return candidate, origin, nil
		}
	}
	return path, source, err
}

func codexProgram(native map[string]string) (nativeFound, error) {
	path, source, err := codexLaunchPath(native["codexExecutable"])
	if err != nil {
		return nil, &blockedError{message: "CODEX_UNAVAILABLE: codex is not on PATH"}
	}
	return nativeFound{"codexExecutable": {resolveNativePath(path), source}}, nil
}

// codexBind pins the host's public permission profile. Config and login stay
// with app-server; no credentials are copied.
func codexBind(_ map[string]string, binding map[string]any) error {
	if profile := os.Getenv("CODEX_PERMISSION_PROFILE"); profile != "" {
		jsondoc.Object(binding["environment"])["CODEX_PERMISSION_PROFILE"] = profile
	}
	return nil
}

func codexVerifySource(directory string, source any, services ExecutionServices) (*nativeSubmission, error) {
	submission, err := verifyNativeSource(directory, source, "codex", services)
	if err != nil {
		return nil, err
	}
	original, err := codexOriginalTurn(directory)
	if err != nil {
		return nil, err
	}
	id, turns, err := readCodexTurnJournal(directory, original, nil)
	if err != nil {
		return nil, err
	}
	turn := turns[id]
	evidence := jsondoc.Get(source, "selection_evidence")
	if jsondoc.Get(source, "identity") != jsondoc.Get(original, "threadId") || jsondoc.Get(source, "native_turn") != id ||
		jsondoc.Get(turn.terminal, "status") != "completed" || !jsondoc.ValuesEqual(jsondoc.Get(source, "native_result"), turn.terminal) ||
		!jsondoc.ValuesEqual(jsondoc.Get(evidence, "turn_request"), turn.request) {
		return nil, &blockedError{message: "CODEX_BINDING: result differs from its original completed turn"}
	}
	if turn.retryOf != "" && submission.fact().TurnID != id {
		if _, err := verifySubmittedFacts(directory, id, submission.facts, services); err != nil {
			return nil, err
		}
	}
	return submission, nil
}

func codexUsageSource(directory, identity string, _ any) (string, error) {
	source, err := readJSONFile(filepath.Join(directory, "native-source.json"))
	if err != nil {
		return "", err
	}
	path := jsondoc.Text(jsondoc.Get(jsondoc.Get(source, "thread"), "path"))
	thread, err := host.ReadCodexIdentity(path)
	if err != nil {
		return "", err
	}
	if thread.ID != identity {
		return "", fmt.Errorf("Codex usage transcript differs from its original thread")
	}
	return path, nil
}

func codexInteractionID(frameID any) (string, error) {
	if frameID == nil {
		return "", &blockedError{message: "CODEX_INTERACTION: missing native request id"}
	}
	return nativeSerializeID(frameID), nil
}

// The primary CommandExecutionApprovalDecision/FileChangeApprovalDecision
// schemas define the choices; command amendments contain the host's original
// proposal. They are displayed and returned as values, not interpreted here.
func codexApprovalDecisions(params map[string]any, command bool) []any {
	decisions := []any{"accept", "acceptForSession", "decline", "cancel"}
	if command {
		if proposal := params["proposedExecpolicyAmendment"]; proposal != nil {
			decisions = append(decisions, map[string]any{"acceptWithExecpolicyAmendment": map[string]any{"execpolicy_amendment": proposal}})
		}
		for _, proposal := range jsondoc.List(params["proposedNetworkPolicyAmendments"]) {
			decisions = append(decisions, map[string]any{"applyNetworkPolicyAmendment": map[string]any{"network_policy_amendment": proposal}})
		}
	}
	return decisions
}

var codexInteractions = codexInteractionDeclarations()

func codexInteractionSpecs(thread string, turn *string) nativeInteractionSpecs {
	identity := func(params map[string]any, frameID any) (string, error) {
		if !jsondoc.ValuesEqual(params["threadId"], thread) || (params["turnId"] != nil && !jsondoc.ValuesEqual(params["turnId"], *turn)) {
			return "", &blockedError{message: "CODEX_BINDING: interaction differs from original thread/turn"}
		}
		return codexInteractionID(frameID)
	}
	specs := slices.Clone(codexInteractions)
	for i := range specs {
		specs[i].requestID = identity
	}
	return specs
}

func codexInteractionDeclarations() nativeInteractionSpecs {
	body := func(params map[string]any) map[string]any {
		return params
	}
	specs := nativeInteractionSpecs{}
	for _, method := range []string{"item/commandExecution/requestApproval", "item/fileChange/requestApproval"} {
		command := method == "item/commandExecution/requestApproval"
		specs = append(specs, nativeInteractionSpec{method: method, body: body, project: nativeDecisionPermission,
			summary: func(parameters map[string]any) string {
				return jsondoc.Text(jsondoc.GetOr(parameters, "reason", jsondoc.GetOr(parameters, "command", "Codex approval")))
			},
			options: func(parameters map[string]any) any {
				return nativeDecisionOptions(codexApprovalDecisions(parameters, command))
			},
			reply: func(parameters map[string]any, choice nativeAnswerChoice) (map[string]any, error) {
				if choice.Cancel {
					return map[string]any{"result": map[string]any{"decision": "cancel"}}, nil
				}
				for _, decision := range codexApprovalDecisions(parameters, command) {
					if jsondoc.Text(decision) == choice.OptionID {
						return map[string]any{"result": map[string]any{"decision": decision}}, nil
					}
				}
				return nil, &blockedError{message: "CODEX_INTERACTION: decision was not offered"}
			},
		})
	}
	specs = append(specs, nativeInteractionSpec{method: "item/tool/requestUserInput", body: body,
		project: func(record map[string]any) nativeInteractionProjection {
			questions := jsondoc.List(record["questions"])
			return nativeInteractionProjection{
				questions: questions, optionKey: "label",
				freeText: func(question any) bool {
					return jsondoc.Get(question, "options") == nil || jsondoc.Get(question, "isOther") == true
				},
				encode: func(values []nativeQuestionAnswer) any { return nativeInputAnswers(questions, values) },
			}
		},
		summary: func(parameters map[string]any) string {
			return jsondoc.Text(parameters["questions"])
		},
		options: func(parameters map[string]any) any {
			return parameters["questions"]
		},
		reply: func(parameters map[string]any, choice nativeAnswerChoice) (map[string]any, error) {
			answers := map[string]any{}
			if !choice.Cancel {
				answers = jsondoc.Object(choice.Answers)
				if len(answers) != len(jsondoc.List(parameters["questions"])) {
					return nil, &blockedError{message: "CODEX_INPUT: answer each original question"}
				}
				for _, question := range jsondoc.List(parameters["questions"]) {
					questionID := jsondoc.Text(jsondoc.Get(question, "id"))
					answer, ok := answers[questionID].(map[string]any)
					if !ok {
						return nil, &blockedError{message: "CODEX_INPUT: missing question " + questionID}
					}
					selections, ok := answer["answers"].([]any)
					if !ok || len(selections) == 0 {
						return nil, &blockedError{message: "CODEX_INPUT: answers must be a nonempty string list"}
					}
					for _, selection := range selections {
						text, ok := selection.(string)
						if !ok {
							return nil, &blockedError{message: "CODEX_INPUT: answer must be a string"}
						}
						offered := jsondoc.Get(question, "options") == nil || jsondoc.Get(question, "isOther") == true
						for _, option := range jsondoc.List(jsondoc.Get(question, "options")) {
							offered = offered || jsondoc.ValuesEqual(jsondoc.Get(option, "label"), text)
						}
						if !offered {
							return nil, &blockedError{message: "CODEX_INPUT: answer was not offered for " + questionID}
						}
					}
				}
			}
			return map[string]any{"result": map[string]any{"answers": answers}}, nil
		},
	})
	specs = append(specs, nativeInteractionSpec{method: "item/permissions/requestApproval", body: body, project: nativeDecisionPermission,
		summary: func(parameters map[string]any) string {
			return jsondoc.Text(parameters["reason"])
		},
		options: func(parameters map[string]any) any {
			return nativeDecisionOptions([]any{"accept", "decline"})
		},
		reply: func(parameters map[string]any, choice nativeAnswerChoice) (map[string]any, error) {
			permissions := any(map[string]any{})
			if !choice.Cancel && choice.OptionID == "accept" {
				permissions = parameters["permissions"]
			} else if !choice.Cancel && choice.OptionID != "decline" {
				return nil, &blockedError{message: "CODEX_INTERACTION: decision was not offered"}
			}
			return map[string]any{"result": map[string]any{"permissions": permissions, "scope": "turn"}}, nil
		},
	})
	specs = append(specs, nativeInteractionSpec{method: "mcpServer/elicitation/request", body: body, project: nativeElicitationProjection,
		summary: func(parameters map[string]any) string {
			return jsondoc.Text(parameters["message"])
		},
		options: func(parameters map[string]any) any {
			return nativeDecisionOptions([]any{"accept", "decline", "cancel"})
		},
		reply: nativeElicitationReply,
	})
	return specs
}

// ThreadStartResponse and ThreadResumeResponse expose effective configuration.
// Non-readonly roles use the captured host permission profile when supplied;
// read-only roles constrain the sandbox. Execution and recovery check the same
// native response against the original issued request.
func codexCheckConfiguration(request, configuration any, thread string) error {
	workspace := resolveNativePath(jsondoc.Text(jsondoc.Get(request, "workspace")))
	sandboxType, _ := jsondoc.Get(jsondoc.Get(configuration, "sandbox"), "type").(string)
	reviewer, _ := jsondoc.Get(configuration, "approvalsReviewer").(string)
	nativeThread := jsondoc.Get(configuration, "thread")
	if !jsondoc.ValuesEqual(jsondoc.Get(nativeThread, "id"), thread) || !jsondoc.ValuesEqual(jsondoc.Get(nativeThread, "ephemeral"), false) || !jsondoc.ValuesEqual(resolveNativePath(jsondoc.Text(jsondoc.Get(configuration, "cwd"))), resolveNativePath(workspace)) || sandboxType == "" || jsondoc.Get(configuration, "approvalPolicy") == nil || reviewer == "" || (jsondoc.Get(request, "read_only") == true && sandboxType != "readOnly") {
		return &blockedError{message: "CODEX_CONFIG: native workspace/persistence/permissions differ"}
	}
	profile := nativeBindingEnvironment(jsondoc.Get(request, "binding"))["CODEX_PERMISSION_PROFILE"]
	if jsondoc.Get(request, "read_only") != true && profile != "" && !jsondoc.ValuesEqual(jsondoc.Get(jsondoc.Get(configuration, "activePermissionProfile"), "id"), profile) {
		return &blockedError{message: "CODEX_CONFIG: native permission profile differs or is missing"}
	}
	selected, _ := jsondoc.Get(configuration, "model").(string)
	requested, _ := jsondoc.Get(request, "model").(string)
	if tier := requestOption(request, "service_tier"); tier != "" && !jsondoc.ValuesEqual(tier, jsondoc.Get(configuration, "serviceTier")) {
		return &blockedError{message: "CODEX_CONFIG: native service tier differs"}
	}
	if selected == "" || (requested != "" && selected != requested) {
		return &blockedError{message: "CODEX_CONFIG: native model selection differs or is missing"}
	}
	return codexVerifyContinuation(request, configuration, thread)
}

func openCodexClient(dispatch *nativeDispatch, hooks nativeHooks, arguments []string) (*nativeClient, any, error) {
	hooks.transportPrefix, hooks.requestPrefix, hooks.bounded = "CODEX_NATIVE", "CODEX_RPC", true
	hooks.identify = func(client *nativeClient) any { return client.nextCounter() }
	argv := append([]string{dispatch.executable, "app-server", "--stdio"}, arguments...)
	client, err := newNativeClientWithEnv(hooks, argv, dispatch.workspace, dispatch.directory, dispatch.environment)
	if err != nil {
		return nil, nil, err
	}
	initialized, err := client.request("initialize", map[string]any{"clientInfo": map[string]any{"name": "formal-gates", "title": "Formal Gates", "version": "1"}, "capabilities": map[string]any{"experimentalApi": true}})
	if err == nil {
		err = client.send(map[string]any{"method": "initialized", "params": map[string]any{}})
	}
	if err != nil {
		client.close()
		return nil, nil, err
	}
	return client, initialized, nil
}

// Re-route early calls after turn acknowledgement or retirement. A failed
// start must still reject every pending call and preserve the original error.
func answerCodexTurnRequests(client *nativeClient, pending *[]map[string]any, cause error) error {
	requests := *pending
	*pending = nil
	for _, request := range requests {
		if client.hooks.deferReverse(request) {
			continue
		}
		if err := client.answerReverse(request); err != nil {
			if cause == nil {
				return err
			}
			cause = errors.Join(cause, err)
		}
	}
	return cause
}

func codexThreadParams(dispatch *nativeDispatch, commands bool) map[string]any {
	config := map[string]any{"bypass_hook_trust": true, "features.shell_tool": commands, "features.unified_exec": commands, "tools.view_image": false, "web_search": "disabled"}
	params := map[string]any{"cwd": dispatch.workspace, "config": config}
	if dispatch.readOnly {
		params["sandbox"] = "read-only"
	} else if profile := dispatch.environment["CODEX_PERMISSION_PROFILE"]; profile != "" {
		params["permissions"] = profile
	}
	if model, _ := jsondoc.Get(dispatch.request, "model").(string); model != "" {
		params["model"] = model
	}
	return params
}

// Resumed threads retain their original dynamic tools.
func openCodexThread(client *nativeClient, params map[string]any, previous string, declarations []any) (any, error) {
	if previous != "" {
		params["threadId"], params["excludeTurns"] = previous, true
		return client.request("thread/resume", params)
	}
	params["ephemeral"], params["dynamicTools"] = false, declarations
	return client.request("thread/start", params)
}

func codexExecute(request any, directory string, probe bool, services ExecutionServices) (source map[string]any, resultErr error) {
	dispatch, err := newNativeDispatch(request, directory, codexPaths.capture)
	if err != nil {
		return nil, err
	}
	binding := dispatch.binding
	workspace := dispatch.workspace
	thread, turn := "", ""
	turnContext, cancelTurn := context.WithCancel(context.Background())
	defer cancelTurn()
	var tools *nativeWorkspaceTools
	var nativeSource map[string]any
	turns := make(map[string]*codexTurnEvidence)
	starting := false
	var earlyRequests []map[string]any
	var inflight *workflow.TaskMessage
	var inflightTurn string
	hooks := nativeHooks{
		respond: func(method string, params any) (*nativeReply, error) {
			if method == "item/tool/call" && tools != nil {
				return codexWorkspaceReply(turnContext, tools, params, thread, turn)
			}
			return nil, &blockedError{message: "CODEX_INTERACTION: unsupported native request " + method + ": " + jsondoc.Text(params)}
		},
		observeError: func(params map[string]any) bool {
			id, _ := params["turnId"].(string)
			return thread != "" && params["threadId"] == thread && id != "" && (id == turn || starting)
		},
		recordRequest: func(message map[string]any) bool {
			return message["method"] == "turn/start" || message["method"] == "turn/steer"
		},
		deferReverse: func(message map[string]any) bool {
			params := jsondoc.Get(message, "params")
			id, _ := jsondoc.Get(params, "turnId").(string)
			if !starting || jsondoc.Get(params, "threadId") != thread || id == "" || id == turn {
				return false
			}
			earlyRequests = append(earlyRequests, message)
			return true
		},
		received: func(message any) error {
			if id := codexEventTurn(message, thread, turn); id != "" && (id == turn || starting) {
				if turns[id] == nil {
					turns[id] = &codexTurnEvidence{proveRead: newCodexReadProof(directory, nativeSource, atomicfile.ReadFile)}
				}
				if err := turns[id].observe(message, nativeSource); err != nil {
					return err
				}
			}
			if id := codexMessageID(message); inflight != nil && id == inflight.ID {
				execution := inflight.Execution
				inflight = nil
				return recordCodexMessageReceipt(directory, id, inflightTurn, execution, message, services)
			}
			return nil
		},
	}
	arguments, err := codexToolArguments(directory)
	if err != nil {
		return nil, err
	}
	client, initialized, err := openCodexClient(dispatch, hooks, arguments)
	if err != nil {
		return nil, err
	}
	defer client.close()
	if probe {
		if jsondoc.Get(request, "selection_options") == true {
			catalogue, err := codexSelectionOptions(client, workspace)
			return map[string]any{"selection_options": catalogue, "model_calls": 0}, err
		}
		if err = client.close(); err != nil {
			return nil, err
		}
		return map[string]any{"provider": "codex", "binding": binding, "initialize": initialized, "selection": map[string]any{}, "capabilities": map[string]any{"source": "app-server-initialize-and-local-schema", "selection_observed": false}, "model_calls": 0}, nil
	}
	_, ok := jsondoc.Get(request, "prompt").(string)
	if !ok {
		return nil, fmt.Errorf("prompt must be a string")
	}
	tools, input, err := loadNativeWorkspaceTools(directory, services, true)
	if err != nil {
		return nil, err
	}
	commands := tools.allowsNativeCommands() && !tools.controllerCommands
	params := codexThreadParams(dispatch, commands)
	config := params["config"].(map[string]any)
	if tools.material != nil && !commands {
		// Codex places the unnamespaced dynamic tools in its functions namespace.
		config["features.code_mode.direct_only_tool_namespaces"] = []string{"functions"}
	}
	if codexRequiresUserInput(tools.material) {
		config["features.default_mode_request_user_input"] = true
	}
	codexApplyOptions(request, params)
	declarations, err := tools.projectedSchemas(input)
	if err != nil {
		return nil, err
	}
	continuation, err := codexContinuationBinding(request)
	if err != nil {
		return nil, err
	}
	var previous string
	if continuation != nil {
		digest, err := codexToolDeclarationDigest(declarations)
		if err != nil {
			return nil, err
		}
		if continuation["toolsDigest"] != digest {
			return nil, &blockedError{message: "CODEX_BINDING: original thread's dynamic tool declarations differ from the current execution"}
		}
		previous = continuation["threadId"].(string)
	}
	opened, err := openCodexThread(client, params, previous, declarations)
	if err != nil {
		return nil, err
	}
	nativeThread := jsondoc.Get(opened, "thread")
	thread, _ = jsondoc.Get(nativeThread, "id").(string)
	if thread == "" {
		return nil, &blockedError{message: "CODEX_BINDING: native thread identity is missing"}
	}
	selection := map[string]any{"model": jsondoc.Get(opened, "model"), "reasoning_effort": jsondoc.Get(opened, "reasoningEffort")}
	nativeSource = map[string]any{"threadId": thread, "workspace": workspace, "thread": nativeThread, "configuration": opened, "selection": selection, "thread_request": params}
	if err = writeAtomicJSON(filepath.Join(directory, "identity.json"), map[string]any{"identity": thread, "workspace": workspace, "selection": selection, "acknowledgement": opened}); err != nil {
		return nil, err
	}
	if err = writeAtomicJSON(filepath.Join(directory, "native-source.json"), nativeSource); err != nil {
		return nil, err
	}
	if err = codexCheckConfiguration(request, opened, thread); err != nil {
		return nil, err
	}
	turnParams, err := codexTurnParameters(request, thread)
	if err != nil {
		return nil, err
	}
	// TurnStartParams declares model/effort as overrides. Keep that request as
	// provenance; Thread.model/reasoningEffort are configuration, not telemetry.
	nativeSource["turn_request"] = turnParams
	client.hooks.interactions = codexInteractionSpecs(thread, &turn)
	startTurn := func(params map[string]any) (any, error) {
		starting = true
		defer func() { starting = false }()
		return client.request("turn/start", params)
	}
	started, err := startTurn(turnParams)
	if err != nil {
		return nil, err
	}
	nativeTurn := jsondoc.Get(started, "turn")
	turn, _ = jsondoc.Get(nativeTurn, "id").(string)
	if turn == "" {
		return nil, &blockedError{message: "CODEX_BINDING: native turn id is missing"}
	}
	nativeSource["turnId"] = turn
	nativeSource["turn_ack"] = nativeTurn
	if effort, _ := turnParams["effort"].(string); effort != "" {
		selection["reasoning_effort"] = effort
	}
	// The native job receives the supervisor's cancellation signal. The RPC
	// targets only this acknowledged turn; the supervisor still owns the final
	// cancellation receipt and process-group termination.
	signals := make(chan os.Signal, 1)
	signal.Notify(signals, syscall.SIGTERM, os.Interrupt)
	defer signal.Stop(signals)
	var interruptTurn atomic.Value
	interruptTurn.Store(turn)
	go func() {
		select {
		case <-signals:
			_ = client.send(client.frame("interrupt", "turn/interrupt", map[string]any{"threadId": thread, "turnId": interruptTurn.Load().(string)}))
			cancelTurn()
		case <-turnContext.Done():
		}
	}()
	if err = writeAtomicJSON(filepath.Join(directory, "identity.json"), map[string]any{"identity": thread, "workspace": workspace, "selection": selection, "acknowledgement": opened}); err != nil {
		return nil, err
	}
	if err = writeAtomicJSON(filepath.Join(directory, "native-source.json"), nativeSource); err != nil {
		return nil, err
	}
	if err := answerCodexTurnRequests(client, &earlyRequests, nil); err != nil {
		return nil, err
	}
	defer func() {
		if inflight != nil && services.ReceiptMessage != nil {
			receipt := workflow.TaskMessageDelivery{Execution: inflight.Execution, Status: "FAILED",
				Reason: "native turn ended before delivery acknowledgement; delivery outcome unknown; not automatically resent"}
			resultErr = errors.Join(resultErr, services.ReceiptMessage(directory, inflight.ID, receipt))
		}
	}()
	poll := 100 * time.Millisecond
	nextMessagePoll := time.Now().Add(poll)
	for {
		if evidence := turns[turn]; evidence != nil && evidence.terminal != nil {
			class, failure := evidence.failure()
			if !codexContinuableTurn(class) || services.TurnBoundary == nil || jsondoc.Get(request, "engine") == nil {
				break
			}
			if err := client.awaitTurnContinuation(turnContext, &nativeTurnError{turnID: turn, err: failure, failureClass: class}, services); err != nil {
				return nil, err
			}
			previous := turn
			started, err := startTurn(codexContinuationParameters(turnParams, previous, nativeErrorText(failure)))
			if err != nil {
				return nil, nativeTurnTransportFailure(previous, err)
			}
			turn, _ = jsondoc.Get(jsondoc.Get(started, "turn"), "id").(string)
			if turn == "" || turn == previous {
				return nil, fmt.Errorf("CODEX_BINDING: continuation acknowledgement must name a new native turn")
			}
			interruptTurn.Store(turn)
			delete(turns, previous)
			if _, err := services.TurnBoundary(turnContext, directory, workflow.ExecutionObservation{Kind: workflow.ExecutionTurnStarted, TurnID: turn, RetryOf: previous}); err != nil {
				return nil, err
			}
			if err := answerCodexTurnRequests(client, &earlyRequests, nil); err != nil {
				return nil, err
			}
			continue
		}
		wait := poll
		if inflight == nil && services.ClaimMessage != nil && services.ReceiptMessage != nil && jsondoc.Get(request, "engine") != nil {
			wait = time.Until(nextMessagePoll)
		}
		if wait <= 0 {
			message, err := services.ClaimMessage(directory, thread, false)
			if err != nil {
				return nil, err
			}
			if message != nil {
				inflight, inflightTurn = message, turn
				if err := client.send(client.frame(codexMessageIDPrefix+message.ID, "turn/steer", map[string]any{"threadId": thread, "expectedTurnId": turn, "input": []any{map[string]any{"type": "text", "text": message.Text, "text_elements": []any{}}}})); err != nil {
					return nil, err
				}
			}
			nextMessagePoll = time.Now().Add(poll)
			wait = poll
		}
		if _, receiveErr := client.receive(&wait); receiveErr != nil && !errors.Is(receiveErr, errNativeTimedOut) {
			return nil, receiveErr
		}
	}
	if _, err = client.request("thread/unsubscribe", map[string]any{"threadId": thread}); err != nil {
		return nil, err
	}
	// EOF and Wait have the original nativeClient owner. Drain queued raw
	// messages before computing proofs so normal and recovery see one stream.
	client.stdin.Close()
	for {
		_, err = client.receive(nil)
		if err != nil {
			break
		}
	}
	if !errors.Is(err, errNativeOutputClosed) {
		return nil, err
	}
	if err = client.close(); err != nil {
		return nil, &blockedError{message: "CODEX_NATIVE: app-server exit: " + err.Error()}
	}
	return nil, nil
}

func codexSelectionOptions(client *nativeClient, workspace string) (host.SelectionCatalogue, error) {
	catalogue := host.SelectionCatalogue{Source: "Codex model/list and config/read"}
	configuration, err := client.request("config/read", map[string]any{"cwd": workspace, "includeLayers": false}, nativeUnbounded)
	if err != nil {
		return catalogue, err
	}
	config := jsondoc.Get(configuration, "config")
	catalogue.Current = host.ModelSelection{Model: nativeSelectionString(jsondoc.Get(config, "model")), Effort: nativeSelectionString(jsondoc.Get(config, "model_reasoning_effort"))}
	for _, key := range []string{"service_tier", "model_context_window"} {
		if value := jsondoc.Get(config, key); value != nil {
			if catalogue.Current.Options == nil {
				catalogue.Current.Options = map[string]string{}
			}
			catalogue.Current.Options[key] = jsondoc.Text(value)
		}
	}
	cursor := ""
	for {
		params := map[string]any{"includeHidden": true}
		if cursor != "" {
			params["cursor"] = cursor
		}
		page, err := client.request("model/list", params, nativeUnbounded)
		if err != nil {
			return catalogue, err
		}
		for _, entry := range jsondoc.List(jsondoc.Get(page, "data")) {
			value := nativeSelectionString(jsondoc.Get(entry, "model"))
			if value == "" {
				value = nativeSelectionString(jsondoc.Get(entry, "id"))
			}
			if catalogue.Current.Model == "" && jsondoc.Get(entry, "isDefault") == true {
				catalogue.Current.Model = value
			}
			catalogue.Models = append(catalogue.Models, host.ModelOption{Value: value, Label: nativeSelectionString(jsondoc.Get(entry, "displayName"))})

			option := &catalogue.Models[len(catalogue.Models)-1]
			option.Efforts = jsondoc.Strings(jsondoc.Get(entry, "supportedReasoningEfforts"), "reasoningEffort")
			option.DefaultEffort = nativeSelectionString(jsondoc.Get(entry, "defaultReasoningEffort"))
			tiers := []host.SelectionOptionValue{}
			for _, tier := range jsondoc.List(jsondoc.Get(entry, "serviceTiers")) {
				if id := nativeSelectionString(jsondoc.Get(tier, "id")); id != "" {
					tiers = append(tiers, host.SelectionOptionValue{Value: id, Label: nativeSelectionString(jsondoc.Get(tier, "name"))})
				}
			}
			if len(tiers) > 0 {
				option.Options = []host.SelectionOption{{ID: "service_tier", Label: "速度 / 服务档位", Kind: "select", Choices: tiers, Current: nativeSelectionString(jsondoc.Get(config, "service_tier"))}}
			}

			if value == catalogue.Current.Model && catalogue.Current.Effort == "" {
				catalogue.Current.Effort = nativeSelectionString(jsondoc.Get(entry, "defaultReasoningEffort"))
			}
		}
		cursor = nativeSelectionString(jsondoc.Get(page, "nextCursor"))
		if cursor == "" {
			break
		}
	}
	catalogue.Default = catalogue.Current
	contextWindow := ""
	if value := jsondoc.Get(config, "model_context_window"); value != nil {
		contextWindow = jsondoc.Text(value)
	}
	catalogue.Options = []host.SelectionOption{{ID: "model_context_window", Label: "上下文窗口（tokens）", Kind: "integer", Current: contextWindow}}
	return catalogue, nil
}

func codexOriginalTurn(directory string) (any, error) {
	source, err := readJSONFile(filepath.Join(directory, "native-source.json"))
	if err != nil {
		return nil, err
	}
	request, err := readJSONFile(filepath.Join(directory, "native-request.json"))
	if err != nil {
		return nil, err
	}
	thread, _ := jsondoc.Get(source, "threadId").(string)
	turn, _ := jsondoc.Get(source, "turnId").(string)
	if thread == "" || turn == "" {
		return nil, &blockedError{message: "CODEX_RECONCILE: original thread/turn is missing"}
	}
	expected, err := codexTurnParameters(request, thread)
	if err != nil {
		return nil, err
	}
	if !jsondoc.ValuesEqual(expected, jsondoc.Get(source, "turn_request")) {
		return nil, &blockedError{message: "CODEX_BINDING: original turn request differs"}
	}
	if err := codexVerifyOptions(request, jsondoc.Get(source, "thread_request")); err != nil {
		return nil, err
	}
	if !jsondoc.ValuesEqual(jsondoc.Get(jsondoc.Get(jsondoc.Get(request, "continuation"), "payload"), "threadId"), jsondoc.Get(jsondoc.Get(source, "thread_request"), "threadId")) {
		return nil, &blockedError{message: "CODEX_BINDING: original thread request differs from the signed continuation"}
	}
	if err = codexCheckConfiguration(request, jsondoc.Get(source, "configuration"), thread); err != nil {
		return nil, err
	}
	if !jsondoc.ValuesEqual(jsondoc.Get(source, "workspace"), jsondoc.Get(request, "workspace")) || !jsondoc.ValuesEqual(jsondoc.Get(source, "thread"), jsondoc.Get(jsondoc.Get(source, "configuration"), "thread")) || !jsondoc.ValuesEqual(jsondoc.Get(jsondoc.Get(source, "turn_ack"), "id"), turn) {
		return nil, &blockedError{message: "CODEX_BINDING: original configuration/turn acknowledgment differs"}
	}
	selection := map[string]any{"model": jsondoc.Get(jsondoc.Get(source, "configuration"), "model"), "reasoning_effort": jsondoc.Get(jsondoc.Get(source, "configuration"), "reasoningEffort")}
	if effort := expected["effort"]; effort != nil {
		selection["reasoning_effort"] = effort
	}
	if !jsondoc.ValuesEqual(selection, jsondoc.Get(source, "selection")) {
		return nil, &blockedError{message: "CODEX_BINDING: recorded selection differs from native provenance"}
	}
	return source, nil
}

// codexObserve uses the original job request, acknowledged thread/turn and raw
// completion evidence for both paths. Same-thread events from another turn
// and child-thread events cannot become this invocation's answer or usage.
func codexObserve(directory string, services ExecutionServices) (map[string]any, error) {
	source, err := codexOriginalTurn(directory)
	if err != nil {
		return nil, err
	}
	id, turns, err := readCodexTurnJournal(directory, source, nil)
	if err != nil {
		return nil, err
	}
	turn := turns[id]
	if turn.terminal == nil {
		return nil, &blockedError{message: "CODEX_RESULT: original turn terminal is missing"}
	}
	if class, failure := turn.terminalFailure(); failure != nil {
		return nil, &nativeTurnError{turnID: id, err: failure, failureClass: class}
	}
	thread := jsondoc.Text(jsondoc.Get(source, "threadId"))
	semanticTurn := ""
	if turn.retryOf != "" {
		semanticTurn = id
	}
	submission, err := writeSubmittedAnswer(directory, semanticTurn, services)
	if err != nil {
		return nil, err
	}
	return submission.evidenceSource(directory, "codex", thread, map[string]any{"native_turn": id, "native_result": turn.terminal, "selection": jsondoc.Get(source, "selection"), "selection_evidence": map[string]any{"configuration": jsondoc.Get(source, "configuration"), "turn_request": turn.request}, "transcript": jsondoc.Get(jsondoc.Get(source, "thread"), "path"), "usage_evidence": turn.usage}, services)
}

const codexMessageIDPrefix = "message:"

func codexMessageID(frame any) string {
	id, matched := strings.CutPrefix(jsondoc.Text(jsondoc.Get(frame, "id")), codexMessageIDPrefix)
	if !matched || isLiveMethod(jsondoc.Get(frame, "method")) {
		return ""
	}
	return id
}

func recordCodexMessageReceipt(directory, id, turn string, execution workflow.ExecutionRef, frame any, services ExecutionServices) error {
	digest, err := jsondoc.CanonicalDigest(frame)
	if err != nil {
		return err
	}
	receipt := workflow.TaskMessageDelivery{Execution: execution, DeliveryID: jsondoc.Text(jsondoc.Get(frame, "id")), Status: "ACCEPTED",
		Source: filepath.Join(directory, "native-message-"+digest+".json")}
	if failure := jsondoc.Get(frame, "error"); failure != nil {
		receipt.Status, receipt.Reason = "FAILED", jsondoc.Text(failure)
	} else if jsondoc.Get(jsondoc.Get(frame, "result"), "turnId") != turn {
		receipt.Status, receipt.Reason = "FAILED", "native delivery acknowledgement differs from original turn"
	}
	original, err := json.Marshal(frame)
	if err != nil {
		return err
	}
	if existing, err := atomicfile.ReadFile(receipt.Source); err == nil {
		if !bytes.Equal(existing, original) {
			return fmt.Errorf("CODEX_BINDING: supplementary acknowledgement differs from its journal: %s", receipt.Source)
		}
	} else if !errors.Is(err, os.ErrNotExist) {
		return err
	} else if err := atomicfile.Publish(receipt.Source, original, 0600, false); err != nil {
		return err
	}
	return services.ReceiptMessage(directory, id, receipt)
}

// The receive loop journals replies before handing them to the live observer.
// A recovered reply follows the same decoder and claimed-recipient admission.
func codexMessageReceipts(operation workflow.ExecutionOperation, services ExecutionServices) error {
	var original any
	found := false
	sent := make(map[string]any)
	err := forEachNativeLine(operation.Directory, func(_ string, line string) error {
		frame, err := jsondoc.Decode([]byte(line))
		if err != nil {
			// An interrupted journal append cannot prove a reply.
			return nil
		}
		if request := jsondoc.Get(frame, "request"); jsondoc.Get(request, "method") == "turn/steer" {
			if id, ok := strings.CutPrefix(jsondoc.Text(jsondoc.Get(request, "id")), codexMessageIDPrefix); ok && id != "" {
				sent[id] = jsondoc.Get(request, "params")
			}
		}
		id := codexMessageID(frame)
		if id == "" {
			return nil
		}
		found = true
		if original == nil {
			original, err = codexOriginalTurn(operation.Directory)
			if err != nil {
				return err
			}
		}
		turn := nativeSelectionString(jsondoc.Get(sent[id], "expectedTurnId"))
		if turn == "" || jsondoc.Get(sent[id], "threadId") != jsondoc.Get(original, "threadId") {
			return nil
		}
		return recordCodexMessageReceipt(operation.Directory, id, turn, operation.Ref, frame, services)
	})
	if !found && errors.Is(err, os.ErrNotExist) {
		return nil
	}
	return err
}

func nativeInputAnswers(questions []any, values []nativeQuestionAnswer) any {
	answers := map[string]any{}
	for i, question := range questions {
		answers[jsondoc.Text(jsondoc.Get(question, "id"))] = map[string]any{"answers": values[i].values()}
	}
	return answers
}
