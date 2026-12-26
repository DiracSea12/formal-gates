package harness

// The DSH adapter binds its native profile and committed session events to
// the shared ACP lifecycle. Its profile mounts the issued workspace tools.

import (
	"fmt"
	"net"
	"os"
	"path/filepath"
	"runtime"
	"time"

	"formal-gates/internal/host"
	"formal-gates/internal/jsondoc"
)

var dshNative = nativeImplementation{
	nativePaths:       dshPaths,
	execute:           dshExecute,
	observe:           dshObserve,
	continuation:      dshContinuationEvidence,
	verifyStart:       dshVerifyStart,
	readTurn:          dshReadTurn,
	toolTurn:          semanticToolTurn(dshToolTurn),
	interactionSpec:   dshInteractions.lookup,
	readCalls:         dshNativeCalls,
	observeChild:      dshChildObservation,
	recordedMessage:   recordedMessageFact,
	verifyFrozenWrite: dshVerifiedFrozenWrite,
	usageSource:       dshUsageSource,
}

// startupTimeout bounds ACP startup only; a prompt waits for the host to
// finish its own turn.
const dshStartupTimeout = 40 * time.Second

func dshHooks() nativeHooks {
	hooks := acpHooks("DSH", dshStartupTimeout)
	hooks.recordRequest = func(frame map[string]any) bool {
		return frame["method"] == "session/prompt" || frame["method"] == acpResumeMethod
	}
	return hooks
}

// dshPluginPath resolves the package-owned DSH native plugin.
func dshPluginPath(directory string) (string, error) {
	root, err := nativePackageRoot(directory)
	if err != nil {
		return "", err
	}
	return filepath.Join(root, "internal", "harness", "native_dsh.mjs"), nil
}

// makeDSHPatch writes profile.json: the harness-native plugin (read_only adds
// sandboxPolicy to its inject list), the ACP overlay, and the official
// question tool when the invocation has an answerer. A probe disables
// session-title-llm. Implementation duties retain host-native tools.
func makeDSHPatch(directory string, readOnly bool, probe bool, questionEndpoint string, permissions *dshRunnerPermissions, services ExecutionServices) (string, error) {
	var schemas []any
	commands := false
	if !probe {
		tools, input, err := loadNativeWorkspaceTools(directory, services, true)
		if err != nil {
			return "", err
		}
		schemas, err = tools.projectedSchemas(input)
		if err != nil {
			return "", err
		}
		commands = tools.allowsNativeCommands() && !tools.controllerCommands
	}
	plugin, err := dshPluginPath(directory)
	if err != nil {
		return "", err
	}
	executable, err := os.Executable()
	if err != nil {
		return "", err
	}
	inject := []any{"tools", "agentDefaultModel"}
	if readOnly || permissions != nil {
		inject = append(inject, "sandboxPolicy")
	}
	config := map[string]any{"directory": directory, "read_only": readOnly, "executable": executable, "tools": schemas, "managed_tools": !probe, "native_commands": commands}
	if permissions != nil {
		inject = append(inject, "permissionPresets", "approval")
		config["permissions"] = permissions
	}
	plugins := []any{map[string]any{"id": "harness-native", "name": plugin, "inject": inject, "config": config}}
	if questionEndpoint != "" {
		config["question_endpoint"] = questionEndpoint
		plugins = append(plugins, map[string]any{"id": "tool-ask-user", "name": "@deepseek-ai/dsh-tool-ask-user"})
	}
	patch := []any{
		map[string]any{"insert": plugins},
		map[string]any{"id": "acp", "inject": []any{"acpAppStartup", "harnessNativeReady", "agentDefaultModel"}, "config": map[string]any{
			"provider": map[string]any{"__jsExpr": "ctx.agentDefaultModel.currentSelection().provider"},
			"model":    map[string]any{"__jsExpr": "ctx.agentDefaultModel.currentSelection().model"},
		}},
	}
	if probe {
		patch = append(patch, map[string]any{"id": "session-title-llm", "disabled": true})
	}
	path := filepath.Join(directory, "profile.json")
	if err := writeAtomicJSON(path, patch); err != nil {
		return "", err
	}
	return path, nil
}

// dshObserve reads the result under the session, workspace and selection the
// host acknowledged.
func dshObserve(directory string, services ExecutionServices) (map[string]any, error) {
	acknowledged, request, err := readACPRecoveryInputs(directory, "DSH")
	if err != nil {
		return nil, err
	}
	if err := checkACPSelection(request, jsondoc.Get(acknowledged, "selection"), "DSH_RECONCILE: original model selection differs"); err != nil {
		return nil, err
	}
	source, err := observeNative(directory, jsondoc.Get(acknowledged, "identity"), services)
	if err != nil {
		return nil, err
	}
	source["selection"] = jsondoc.GetOr(acknowledged, "selection", map[string]any{})
	return source, nil
}

// observeNative joins the original result's native turn and submission.
func observeNative(directory string, identity any, services ExecutionServices) (map[string]any, error) {
	source, err := readJSONFile(filepath.Join(directory, "native-source.json"))
	if err != nil {
		return nil, err
	}
	turn := jsondoc.Get(source, "turn")
	// The source must belong to this session, and the turn must be the host's
	// integer turn counter.
	if !jsondoc.ValuesEqual(jsondoc.Get(source, "sessionId"), identity) || !isIntegerLiteral(turn) {
		return nil, &blockedError{message: "DSH_BINDING: native source does not match the session"}
	}
	turns, _, _, err := dshAcknowledgedTurns(directory, jsondoc.Text(identity), source)
	if err != nil {
		return nil, err
	}
	current := turns[len(turns)-1]
	if current.end == nil {
		return nil, &blockedError{message: "DSH_RESULT: committed turn/end evidence is missing"}
	}
	if jsondoc.Get(current.end, "kind") != "completed" {
		return nil, &blockedError{message: "DSH_RESULT: turn was not completed: " + jsondoc.Text(current.end)}
	}
	// Keep original bytes; reconciliation never rewrites the native evidence.
	submission, err := writeSubmittedAnswer(directory, current.id(), services)
	if err != nil {
		return nil, err
	}
	var usageEvidence any
	if len(current.usage) > 0 {
		usageEvidence = current.usage
	}
	return submission.evidenceSource(directory, "dsh", identity, map[string]any{
		"native_turn":    turn,
		"transcript":     filepath.Join(directory, "native-events.jsonl"),
		"usage_evidence": usageEvidence,
	}, services)
}

func dshUsageSource(directory, identity string, _ any) (string, error) {
	if err := forEachSessionEvent(directory, identity, func(map[string]any) error { return nil }); err != nil {
		return "", err
	}
	return filepath.Join(directory, nativeSessionEventsFile), nil
}

// dshCapable is DSH's handshake gate over the host's initialize answer: this
// adapter requires native close under ACP protocol version 1.
func dshCapable(initialize any) error {
	if !jsondoc.ValuesEqual(jsondoc.Get(initialize, "protocolVersion"), 1) || !acpSupportsSessionClose(initialize) {
		return &blockedError{message: "DSH_CAPABILITY: ACP v1 close required"}
	}
	return nil
}

// dshExecute runs DSH’s ACP sequence for one request.
func dshExecute(request any, directory string, probe bool, services ExecutionServices) (map[string]any, error) {
	continuation, err := dshContinuationBinding(request)
	if err != nil {
		return nil, err
	}
	permissions, err := dshRequestedPermissions(request, continuation)
	if err != nil {
		return nil, err
	}
	dispatch, err := newNativeDispatch(request, directory, dshPaths.capture)
	if err != nil {
		return nil, err
	}
	profilePatch := nativeSelectionString(jsondoc.Get(dispatch.binding, "profilePatch"))
	var listener net.Listener
	var endpoint string
	if !probe && jsondoc.Get(request, "selection_options") != true {
		listener, err = net.Listen("tcp", "127.0.0.1:0")
		if err != nil {
			return nil, err
		}
		defer listener.Close()
		endpoint = listener.Addr().String()
	}
	patch, err := makeDSHPatch(directory, dispatch.readOnly, probe, endpoint, permissions, services)
	if err != nil {
		return nil, err
	}
	session, err := dispatch.connect(acpSessionSpec{
		prefix: "DSH",
		argv:   dshArgv(jsondoc.Object(jsondoc.Get(dispatch.binding, "launch")), patch, profilePatch),
		hooks:  dshHooks(),
		// The tool surface mounts in the agent scope through the profile
		// patch; the empty list removes nothing from the native profile.
		servers:       []any{},
		resumeSession: nativeSelectionString(continuation["sessionId"]),
		capable:       dshCapable,
		outputError:   dshMalformedOutput,
	})
	if err != nil {
		return nil, err
	}
	defer session.close()
	if err := session.open(); err != nil {
		return nil, err
	}
	if err := verifyDSHPermissions(directory, session.identity, permissions); err != nil {
		return nil, err
	}
	options := jsondoc.Object(session.options)
	if continuation == nil {
		options, err = dshApplyDefault(session, directory)
		if err != nil {
			return nil, err
		}
	} else {
		if err := dshVerifyStart(request, session.created, session.identity); err != nil {
			return nil, err
		}
		if !jsondoc.ValuesEqual(continuation["selection"], dshContinuationSelection(session.configured)) {
			return nil, &blockedError{message: "DSH_CONFIG: resumed model and reasoning changed after acknowledgement"}
		}
		if err := checkACPSelection(request, session.configured, "DSH_CONFIG: resumed selection differs from its issued continuation"); err != nil {
			return nil, err
		}
	}
	if jsondoc.Get(request, "selection_options") == true {
		catalogue := acpSelectionCatalogue(options)
		target := nativeSelectionString(jsondoc.Get(request, "selection_model"))
		for _, option := range catalogue.Models {
			if option.Value != target || target == catalogue.Current.Model {
				continue
			}
			if err := session.configureOption("model", target, fmt.Errorf("DSH_CONFIG: queried model selection was not applied")); err != nil {
				return nil, err
			}
			updated := acpSelectionCatalogue(session.options)
			if err := session.persistIdentity(); err != nil {
				return nil, err
			}
			catalogue.Models = updated.Models
			break
		}
		if err := session.detach(nativeUnbounded); err != nil {
			return nil, err
		}
		return map[string]any{"selection_options": catalogue, "model_calls": 0}, nil
	}
	if err := session.configure(); err != nil {
		return nil, err
	}
	if probe {
		if err := session.detach(); err != nil {
			return nil, err
		}
		return map[string]any{
			"provider":     "dsh",
			"executable":   resolveNativePath(dispatch.executable),
			"capabilities": acpSessionCapabilities(session.initialize),
			"selection":    session.configured,
			"model_calls":  0,
		}, nil
	}
	serveNativeInteractions(listener, session.client, &dshQuestionInteraction, func(input map[string]any) error {
		return dshQuestionOwner(directory, session.identity, input)
	})
	if err := session.dshTurn(services); err != nil {
		return nil, err
	}
	// close flushes the native source. It does not delete persisted session
	// history.
	return nil, session.detach()
}

// The ACP deployment accepts provider/model only. The native profile service
// supplies its optional saved effort for a fresh session of that same model.
func dshApplyDefault(session *acpSession, directory string) (map[string]any, error) {
	selection, err := readJSONFile(filepath.Join(directory, "native-default-selection.json"))
	if err != nil {
		return nil, err
	}
	effort := nativeSelectionString(jsondoc.Get(selection, "reasoningEffort"))
	if effort == "" || nativeSelectionString(jsondoc.Get(session.dispatch.request, "reasoning_effort")) != "" {
		return jsondoc.Object(session.options), nil
	}
	if err := session.configureOption("model", "", fmt.Errorf("DSH_CONFIG: native default model was not applied")); err != nil {
		return nil, err
	}
	current := session.configured
	requestedModel := nativeSelectionString(jsondoc.Get(session.dispatch.request, "model"))
	if current["reasoning_effort"] == effort || requestedModel != "" && requestedModel != current["model"] {
		return jsondoc.Object(session.options), nil
	}
	if err := session.configureOption("reasoning_effort", effort, fmt.Errorf("DSH_CONFIG: native default effort was not applied")); err != nil {
		return nil, err
	}
	if session.configured["model"] != current["model"] {
		return nil, fmt.Errorf("DSH_CONFIG: native default effort was not applied")
	}
	return jsondoc.Object(session.options), nil
}

// dshMalformedOutput is DSH's model-output verdict for the recorded turn: the
// turn ended with the provider-neutral MALFORMED_RESPONSE code the DSH model
// layer raises when the model's stream or tool input is not well formed. It
// returns the platform's own message, or "" for any other ending.
func dshMalformedOutput(directory string) string {
	source, err := readJSONFile(filepath.Join(directory, "native-source.json"))
	if err != nil {
		return ""
	}
	turns, err := dshCommittedTurns(directory, jsondoc.Text(jsondoc.Get(source, "sessionId")))
	if err != nil {
		return ""
	}
	ending := turns[len(turns)-1].end
	failure := jsondoc.Get(ending, "error")
	if jsondoc.Get(ending, "kind") == "error" && jsondoc.Get(failure, "code") == "MALFORMED_RESPONSE" {
		message, _ := jsondoc.Get(failure, "message").(string)
		return message
	}
	return ""
}

var dshPaths = nativePaths{
	provider: "dsh", program: dshProgram, locate: dshLocate, bind: dshBind,
	settings: []nativeSetting{{name: "dshConfigRoot", variable: "DSH_HOME"}},
}

// dshDesktopInstall names the installed desktop shell and its resources.
// Linux has no desktop install.
func dshDesktopInstall() (exe, resources string) {
	switch runtime.GOOS {
	case "windows":
		if exe := nativeInstalledExecutable("DSH Desktop", "DSH Desktop.exe"); exe != "" {
			return exe, filepath.Join(filepath.Dir(exe), "resources")
		}
		if local := os.Getenv("LOCALAPPDATA"); local != "" {
			exe = filepath.Join(local, "Programs", "DSH Desktop", "DSH Desktop.exe")
			return exe, filepath.Join(filepath.Dir(exe), "resources")
		}
	case "darwin":
		exe = filepath.Join("/Applications", "DSH Desktop.app", "Contents", "MacOS", "DSH Desktop")
		return exe, filepath.Join(filepath.Dir(filepath.Dir(exe)), "Resources")
	}
	return "", ""
}

// DSH's Electron shell runs the bound archive's native CLI in Node mode.
func dshArgv(launch map[string]any, patch string, profilePatches ...string) []string {
	argv := nativeArgv(launch)
	if archive := nativeSelectionString(launch["archive"]); archive != "" {
		argv = append(argv, filepath.Join(archive, "node_modules", "@deepseek-ai", "dsh", "lib", "bin.js"))
	}
	argv = append(argv, "--profile", "acp")
	for _, path := range profilePatches {
		if path != "" {
			argv = append(argv, "--patch", path)
		}
	}
	return append(argv, "--patch", patch)
}

func dshProgram(native map[string]string) (nativeFound, error) {
	executable := native["dshExecutable"]
	path, source, err := nativeExecutablePath(executable)
	if err == nil {
		return nativeFound{"dshExecutable": {resolveNativePath(path), source}}, nil
	}
	if executable == "dsh" {
		if exe, resources := dshDesktopInstall(); exe != "" {
			archive := filepath.Join(resources, "app.asar")
			if resolved, source, ok := nativeFixedLaunch(exe); ok && nativeRegularFile(archive) {
				return nativeFound{"dshExecutable": {resolveNativePath(resolved), source}, "dshArchive": {resolveNativePath(archive), "bundle"}}, nil
			}
		}
	}
	return nil, &blockedError{message: "DSH_UNAVAILABLE: dsh is not on PATH"}
}

func dshLocate(native map[string]string, _ bool) (nativeFound, error) {
	root, source, err := host.DSHConfigRoot(native["dshHome"], native["dshConfigRoot"], native["dshArchive"] != "")
	if err != nil {
		return nil, &blockedError{message: "DSH_CONFIG: desktop profile directory: " + err.Error()}
	}
	found := nativeFound{"dshConfigRoot": {resolveNativePath(root), source}}
	if patch := filepath.Join(root, "profiles", "web", "cordis.patch.yml"); nativeRegularFile(patch) {
		found["dshProfilePatch"] = nativeOrigin{resolveNativePath(patch), source}
	}
	return found, nil
}

func dshBind(native map[string]string, binding map[string]any) error {
	if native["dshArchive"] != "" {
		jsondoc.Object(binding["environment"])["ELECTRON_RUN_AS_NODE"] = "1"
	}
	if patch := native["dshProfilePatch"]; patch != "" {
		binding["profilePatch"] = patch
	}
	return nil
}
