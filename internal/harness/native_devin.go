package harness

// The Devin adapter serves `formal-gates harness native <dir>` for the devin
// provider. The native host is the standalone agent binary's `acp`
// subcommand: one child process speaks newline-delimited JSON-RPC 2.0 over
// stdio and this adapter is the ACP client. Account authentication belongs
// to the native CLI and its inherited environment. A dispatch is initialize,
// session/new, session/set_mode when
// an explicit permission mode applies, session/set_config_option
// for a requested model or effort, and session/prompt with the issued prompt
// text; the turn ends when the host answers stopReason "end_turn".
//
// Turn evidence is the original protocol traffic: every inbound frame lands
// in native-events.jsonl through the shared transport. Client-directed
// session/request_permission calls stay pending until the controlling host
// answers the original permission request through the shared interaction relay.
//
// Desktop discovery requires the original desktop session and permission
// binding. The standalone ACP route owns only the CLI's own session.

import (
	"bytes"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"time"

	"formal-gates/internal/host"
	"formal-gates/internal/jsondoc"
)

var devinNative = nativeImplementation{
	nativePaths: devinPaths,
	options:     []nativeOptionRule{{name: "permission_mode", words: devinPermissionModes}},
	commands: []platformCommand{
		{name: "devin-tool-permission", arguments: 2, usage: "harness devin-tool-permission requires the original job directory and invocation endpoint", run: devinToolPermission},
	},
	execute:         devinExecute,
	observe:         devinObserve,
	verifyStart:     acpVerifyStart,
	controllerInput: &nativeControllerToolInput{hookField: devinNativeCallField, bind: devinControllerToolCall},
	inputFailures:   devinInputFailures,
	interactionSpec: devinInteractions.lookup,
	readCalls:       devinNativeCalls,
}

// devinStartupTimeout bounds ACP startup only; a prompt waits for the host to
// finish its own turn. A variable only so tests can shorten it.
const devinStartupTimeout = 40 * time.Second

var devinRPCInteractions = slices.Concat(acpInteractions, nativeInteractionSpecs{devinFormInteraction})
var devinInteractions = slices.Concat(devinRPCInteractions, nativeInteractionSpecs{devinQuestionInteraction})

func devinHooks() nativeHooks {
	hooks := acpHooks("DEVIN", devinStartupTimeout)
	hooks.interactions = devinRPCInteractions
	return hooks
}

// Devin's ACP elicitation/create preserves the wire id independently of the
// requestId, sessionId and toolCallId carried inside the original parameters.
var devinFormInteraction = nativeInteractionSpec{
	method: "elicitation/create",
	project: func(record map[string]any) nativeInteractionProjection {
		projection := nativeElicitationProjection(record)
		projection.inputIdentity = nativeInputIdentity{Session: nativeSelectionString(record["sessionId"]), Call: nativeSelectionString(record["toolCallId"])}
		return projection
	},
	requestID: func(_ map[string]any, frameID any) (string, error) {
		if frameID == nil {
			return "", &bindingError{message: "DEVIN_INTERACTION: original frame identity is required"}
		}
		return nativeSerializeID(frameID), nil
	},
	summary: func(params map[string]any) string { return jsondoc.Text(params["message"]) },
	options: func(map[string]any) any { return nativeDecisionOptions([]any{"accept", "decline", "cancel"}) },
	body:    func(params map[string]any) map[string]any { return params },
	reply:   nativeElicitationReply,
}

// devinCapable is Devin's handshake gate over the host's initialize answer:
// ACP protocol version 1.
func devinCapable(initialize any) error {
	if !jsondoc.ValuesEqual(jsondoc.Get(initialize, "protocolVersion"), 1) {
		return &blockedError{message: "DEVIN_CAPABILITY: ACP protocol version 1 required"}
	}
	return nil
}

func devinExecute(request any, directory string, probe bool, services ExecutionServices) (map[string]any, error) {
	dispatch, err := newNativeDispatch(request, directory, devinPaths.capture)
	if err != nil {
		return nil, err
	}
	if jsondoc.Get(request, "selection_options") == true {
		return devinSelectionOptions(dispatch.executable, dispatch.workspace, dispatch.environment)
	}

	hooks := devinHooks()
	if signedGrant(request).Method == host.GrantHandoff {
		hooks.recordRequest = func(frame map[string]any) bool { return frame["method"] == "session/prompt" }
	}
	hooks.received = func(message any) error {
		if jsondoc.Get(message, "method") == "session/update" && jsondoc.Get(jsondoc.Get(jsondoc.Get(message, "params"), "update"), "status") == "failed" {
			return verifyNativeInput(directory)
		}
		return nil
	}
	var servers []any
	var interaction net.Listener
	argv := []string{dispatch.executable, "acp"}
	if !probe {
		interaction, err = net.Listen("tcp", "127.0.0.1:0")
		if err != nil {
			return nil, err
		}
		defer interaction.Close()
		server, err := nativeToolServer(directory)
		if err != nil {
			return nil, err
		}
		servers = []any{server}
		config, err := devinToolConfiguration(directory, server, interaction.Addr().String())
		if err != nil {
			return nil, err
		}
		argv = []string{dispatch.executable, "--config", config, "acp"}
	}
	session, err := dispatch.connect(acpSessionSpec{
		clientCapabilities: map[string]any{"elicitation": map[string]any{"form": map[string]any{}}},
		prefix:             "DEVIN",
		argv:               argv,
		servers:            servers,
		hooks:              hooks,
		capable:            devinCapable,
	})
	if err != nil {
		return nil, err
	}
	defer session.close()
	if err := session.open(); err != nil {
		return nil, err
	}
	if err := session.configure(); err != nil {
		return nil, err
	}
	if err := devinConfigurePermission(session); err != nil {
		return nil, err
	}
	if probe {
		return map[string]any{
			"provider":     "devin",
			"executable":   resolveNativePath(dispatch.executable),
			"capabilities": jsondoc.Get(session.initialize, "agentCapabilities"),
			"selection":    session.configured,
			"model_calls":  0,
		}, nil
	}
	serveNativeInteractions(interaction, session.client, &devinQuestionInteraction, func(input map[string]any) error {
		if _, err := devinHookRequest(directory, input); err != nil {
			return err
		}
		if input["session_id"] != session.identity || input["tool_name"] != "ask_user_question" {
			return fmt.Errorf("DEVIN_INTERACTION: original session question is required")
		}
		return nil
	})
	if err := writeAtomicJSON(filepath.Join(directory, "native-source.json"), map[string]any{
		"sessionId": session.identity, "workspace": dispatch.workspace, "selection": session.configured}); err != nil {
		return nil, err
	}
	response, err := session.turn()
	if err != nil {
		return nil, err
	}
	return nil, session.endTurn(response)
}

// devinObserve turns the recorded ACP traffic into the bound source receipt.
// The terminal fact is the host's own prompt answer: one result frame carrying
// stopReason, the session-bearing frames all bound to this session, and no
// second terminal result after it.
func devinObserve(directory string, services ExecutionServices) (map[string]any, error) {
	acknowledged, request, err := readACPRecoveryInputs(directory, "DEVIN")
	if err != nil {
		return nil, err
	}
	identity := jsondoc.Get(acknowledged, "identity")
	source, err := readJSONFile(filepath.Join(directory, "native-source.json"))
	if err != nil {
		return nil, err
	}
	if !jsondoc.ValuesEqual(jsondoc.Get(source, "sessionId"), identity) {
		return nil, &blockedError{message: "DEVIN_BINDING: native source does not match the session"}
	}
	if !jsondoc.ValuesEqual(jsondoc.Get(source, "workspace"), jsondoc.Get(request, "workspace")) {
		return nil, &blockedError{message: "DEVIN_BINDING: workspace changed"}
	}
	var terminal map[string]any
	err = forEachNativeEvent(directory, func(value any) error {
		frame, ok := value.(map[string]any)
		if !ok {
			return &blockedError{message: "DEVIN_NATIVE: native message is not an object"}
		}
		if session, _ := jsondoc.Get(jsondoc.Get(frame, "params"), "sessionId").(string); session != "" && !jsondoc.ValuesEqual(session, identity) {
			return &blockedError{message: "DEVIN_BINDING: mixed native session identities"}
		}
		if isLiveMethod(frame["method"]) {
			return nil
		}
		result := jsondoc.Object(jsondoc.Get(frame, "result"))
		if _, hasStop := jsondoc.Entry(result, "stopReason"); !hasStop {
			return nil
		}
		if terminal != nil {
			return &blockedError{message: "DEVIN_RESULT: result after terminal prompt answer"}
		}
		terminal = result
		return nil
	})
	if err != nil {
		return nil, err
	}
	if terminal == nil {
		return nil, &blockedError{message: "DEVIN_RESULT: terminal prompt result is missing"}
	}
	if !jsondoc.ValuesEqual(terminal["stopReason"], "end_turn") {
		reason, _ := terminal["stopReason"].(string)
		return nil, &blockedError{message: "DEVIN_RESULT: native turn was not completed: " + jsondoc.Text(terminal["stopReason"]), model: reason != "" && reason != "cancelled"}
	}
	selection := jsondoc.Get(source, "selection")
	if err := checkACPSelection(request, selection, "DEVIN_BINDING: native model selection differs"); err != nil {
		return nil, err
	}
	mode := requestOption(request, "permission_mode")
	if mode != "" && jsondoc.Get(selection, "mode") != mode {
		return nil, &blockedError{message: "DEVIN_BINDING: native permission mode differs"}
	}
	submission, err := writeSubmittedAnswer(directory, "", services)
	if err != nil {
		return nil, err
	}
	var usage any
	if terminal["usage"] != nil {
		usage = []any{map[string]any{"event": "session/prompt", "usage": terminal["usage"]}}
	}
	return submission.evidenceSource(directory, "devin", identity, map[string]any{
		"selection":      jsondoc.GetOr(acknowledged, "selection", map[string]any{}),
		"native_result":  terminal,
		"usage_evidence": usage,
		"transcript":     filepath.Join(directory, "native-events.jsonl"),
	}, services)
}

// devinSelectionOptions is the honest model catalogue: the CLI's own
// `models list --format json` output, never ACP config options and never an
// invented list. An unauthenticated account, a missing executable or a
// malformed answer reports the platform's original failure text.
func devinSelectionOptions(executable, workspace string, environment map[string]string) (map[string]any, error) {
	catalogue := host.SelectionCatalogue{Source: "devin models list --format json"}
	cmd := nativeCommand([]string{executable, "models", "list", "--format", "json"}, workspace, environment)
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	out, err := cmd.Output()
	if err != nil {
		return nil, &blockedError{message: "DEVIN_MODELS: " + err.Error() + "\n" + nativeLogExcerpt(bytes.NewReader(stderr.Bytes()), int64(stderr.Len())), host: true}
	}
	value, err := jsondoc.Decode(out)
	if err != nil {
		return nil, &blockedError{message: "DEVIN_MODELS: " + err.Error() + "\n" + nativeLogExcerpt(bytes.NewReader(out), int64(len(out))), host: true}
	}
	catalogue.Models = devinListedModels(value)
	option := host.SelectionOption{ID: "permission_mode", Label: "原生权限模式", Kind: "select"}
	for _, mode := range devinPermissionModes {
		option.Choices = append(option.Choices, host.SelectionOptionValue{Value: mode, Label: mode})
	}
	catalogue.Options = append(catalogue.Options, option)
	catalogue.Source = nativeSelectionSource(catalogue, out, stderr.Bytes())
	return map[string]any{"selection_options": catalogue, "model_calls": 0}, nil
}

// devinListedModels preserves native family membership and exact variant identities.
func devinListedModels(value any) []host.ModelOption {
	out := []host.ModelOption{}
	seen := map[string]bool{}
	var walk func(any, string, string)
	walk = func(v any, family, familyLabel string) {
		switch typed := v.(type) {
		case map[string]any:
			if id := nativeSelectionString(typed["family_uid"]); id != "" {
				family, familyLabel = id, nativeSelectionString(typed["family_label"])
			}
			if uid := nativeSelectionString(typed["model_uid"]); uid != "" {
				if seen[uid] {
					return
				}
				seen[uid] = true
				label := nativeSelectionString(typed["label"])
				if label == "" {
					label = uid
				}
				number := func(key string) int {
					value, _ := strconv.Atoi(jsondoc.Text(typed[key]))
					return value
				}
				out = append(out, host.ModelOption{Value: uid, Label: label, Family: family, FamilyLabel: familyLabel, ContextTokens: number("max_context_tokens"), OutputTokens: number("max_output_tokens")})
				return
			}
			for _, item := range typed {
				walk(item, family, familyLabel)
			}
		case []any:
			for _, item := range typed {
				walk(item, family, familyLabel)
			}
		}
	}
	walk(value, "", "")
	return out
}

var devinPaths = nativePaths{provider: "devin", program: devinProgram}

const devinDesktopUnavailable = "DEVIN_DESKTOP_EXECUTION_UNAVAILABLE: Devin Desktop's public interface does not expose the session and permission binding required by this plugin"
const devinBundledCLIDirectory = "resources/app/extensions/windsurf/devin/bin"
const devinMacDesktopLauncher = "Resources/app/bin/devin-desktop"

func devinDesktopFromPath() bool {
	var relative []string
	switch runtime.GOOS {
	case "windows":
		relative = []string{"..", "Devin.exe"}
	case "darwin":
		relative = []string{"..", "..", "..", "Info.plist"}
	case "linux":
		relative = []string{"..", "devin-desktop"}
	default:
		return false
	}
	_, _, found := nativeAnchorLaunch([]string{"devin-desktop"}, relative...)
	return found
}

func devinDesktopInstalled() bool {
	if devinDesktopFromPath() {
		return true
	}
	switch runtime.GOOS {
	case "windows":
		if nativeInstalledExecutable("Devin", "Devin.exe") != "" {
			return true
		}
		for _, root := range []string{filepath.Join(os.Getenv("LOCALAPPDATA"), "Programs"), os.Getenv("ProgramFiles")} {
			if filepath.IsAbs(root) && nativeRegularFile(filepath.Join(root, "Devin", "Devin.exe")) {
				return true
			}
		}
	case "darwin":
		launcher := filepath.Join("Applications", "Devin.app", "Contents", filepath.FromSlash(devinMacDesktopLauncher))
		if nativeRegularFile(filepath.Join("/", launcher)) {
			return true
		}
		home, err := os.UserHomeDir()
		return err == nil && nativeRegularFile(filepath.Join(home, launcher))
	case "linux":
		return nativeRegularFile("/usr/share/devin-desktop/devin-desktop")
	}
	return false
}

func devinDesktopCommand(path string) bool {
	directory := filepath.Dir(path)
	switch strings.ToLower(filepath.Base(path)) {
	case "devin-desktop", "devin-desktop.cmd", "devin-desktop.exe":
		return true
	case "devin", "devin.exe":
		if strings.HasSuffix(strings.ToLower(filepath.ToSlash(directory)), "/"+devinBundledCLIDirectory) {
			return true
		}
		if runtime.GOOS == "windows" {
			return nativeRegularFile(filepath.Join(directory, "bin", "devin-desktop.cmd"))
		}
	}
	return runtime.GOOS == "darwin" && filepath.Base(directory) == "MacOS" &&
		nativeRegularFile(filepath.Join(directory, "..", filepath.FromSlash(devinMacDesktopLauncher)))
}

func devinExecutablePath(executable string, desktopInstalled func() bool) (string, string, error) {
	path, source, err := nativeCLIOnly(executable, devinDesktopCommand, desktopInstalled, "devin")
	if err == host.ErrNativeProgramRecognized {
		return "", "", &blockedError{message: devinDesktopUnavailable, programRecognized: true}
	}
	if err != nil {
		return "", "", &blockedError{message: "DEVIN_UNAVAILABLE: devin is not on PATH"}
	}
	return resolveNativePath(path), source, nil
}

func devinProgram(native map[string]string) (nativeFound, error) {
	path, source, err := devinExecutablePath(native["devinExecutable"], devinDesktopInstalled)
	return nativeFound{"devinExecutable": {path, source}}, err
}

func devinNativeCalls(directory, identity string) ([]host.InvocationToolCall, error) {
	return acpNativeCalls(directory, identity, func(update any) (string, string) {
		name, _ := jsondoc.Get(update, "name").(string)
		meta := jsondoc.Get(update, "_meta")
		if original, ok := jsondoc.Get(meta, "cognition.ai/inferenceToolName").(string); ok {
			name = original
		} else if original, ok := jsondoc.Get(meta, "cognition.ai/toolName").(string); ok {
			name = original
		}
		return "", name
	})
}
