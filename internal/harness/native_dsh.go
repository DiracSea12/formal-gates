package harness

// The DSH adapter binds its native profile and committed session events to
// the shared ACP lifecycle. Its profile mounts the issued workspace tools.

import (
	"fmt"
	"formal-gates/internal/settings"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"time"
)

// startupTimeout bounds ACP startup only; a prompt waits for the host to
// finish its own turn.
const dshStartupTimeout = 40 * time.Second

func dshHooks() nativeHooks {
	hooks := acpHooks("DSH", dshStartupTimeout)
	hooks.classify = dshClassifySessionUnavailable
	return hooks
}

// dshClassifySessionUnavailable is the narrow DSH error classification: never
// treat a timeout or a model error as proof that a session was destroyed.
func dshClassifySessionUnavailable(method string, errValue any, params map[string]any) error {
	message := "unknown error"
	if value, present := entryOf(errValue, "message"); present {
		if text, isString := value.(string); isString {
			message = text
		}
	}
	missing := strings.HasPrefix(message, "Invalid params: session is not resumable:") ||
		strings.HasPrefix(message, "Session not found:")
	code := getOf(errValue, "code")
	if method == "session/resume" &&
		(valuesEqual(code, -32602) || valuesEqual(code, -32004)) && missing {
		return &sessionUnavailableError{
			blockedError: blockedError{message: "DSH_SESSION_UNAVAILABLE: " + message},
			identity:     getOrOf(params, "sessionId", ""),
			method:       "session/resume",
			code:         code,
		}
	}
	return nil
}

// dshPluginPath resolves the package-owned DSH native plugin.
func dshPluginPath() (string, error) {
	root, err := nativePackageRoot()
	if err != nil {
		return "", err
	}
	return filepath.Join(root, "internal", "harness", "native_dsh.mjs"), nil
}

// makeDSHPatch writes profile.json: the harness-native plugin (read_only adds
// sandboxPolicy to its inject list) and the ACP overlay; a probe additionally
// disables session-title-llm. The native hook registers the original-request
// workspace tool and restricts builtins; engine admission owns every operation.
func makeDSHPatch(directory string, readOnly bool, probe bool, services ...ExecutionServices) (string, error) {
	var schemas []any
	if !probe {
		tools, err := newNativeWorkspaceTools(directory, services...)
		if err != nil {
			return "", err
		}
		schemas = tools.schemas()
	}
	plugin, err := dshPluginPath()
	if err != nil {
		return "", err
	}
	executable, err := os.Executable()
	if err != nil {
		return "", err
	}
	inject := []any{"tools", "agentDefaultModel"}
	if readOnly {
		inject = append(inject, "sandboxPolicy")
	}
	patch := []any{
		map[string]any{"insert": []any{map[string]any{
			"id":     "harness-native",
			"name":   plugin,
			"inject": inject,
			"config": map[string]any{"directory": directory, "read_only": readOnly, "executable": executable, "tools": schemas, "managed_tools": !probe},
		}}},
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

// observeNative turns committed native turn evidence into the bound source
// receipt. The events file is streamed line by line: only
// one decoded event is alive at a time.
func observeNative(directory string, identity any) (map[string]any, error) {
	source, err := readJSONFile(filepath.Join(directory, "native-source.json"))
	if err != nil {
		return nil, err
	}
	turn := getOf(source, "turn")
	// The source must belong to this session, and the turn must be the host's
	// integer turn counter.
	if !valuesEqual(getOf(source, "sessionId"), identity) || !isIntegerLiteral(turn) {
		return nil, &blockedError{message: "DSH_BINDING: native source does not match the session"}
	}
	ended := false
	var usage []any
	err = forEachSessionEvent(directory, identity, func(record map[string]any) error {
		event, err := mustEntry(record, "event")
		if err != nil {
			return err
		}
		eventType, err := mustEntry(event, "type")
		if err != nil {
			return err
		}
		data := objectOrEmpty(getOrOf(event, "data", map[string]any{}))
		if valuesEqual(eventType, "compaction/summary") {
			return nil
		}
		if !valuesEqual(data["turn"], turn) {
			return nil
		}
		switch {
		case valuesEqual(eventType, "assistant/message"):
			if ended {
				return &blockedError{message: "DSH_RESULT: message after turn ended"}
			}
			// A message's usage counts by presence: an object, empty or not.
			if eventUsage, isObject := getOf(data, "usage").(map[string]any); isObject {
				usage = append(usage, map[string]any{
					"turn":  turn,
					"step":  getOf(data, "step"),
					"event": "assistant/message",
					"usage": eventUsage,
				})
			}

		case valuesEqual(eventType, "assistant/attempt"):
			// Preserve native usage, never infer or fill a missing counter with
			// zero: an attempt counts only when its usage object has entries.
			if attemptUsage, isObject := getOf(data, "usage").(map[string]any); isObject && len(attemptUsage) > 0 {
				usage = append(usage, map[string]any{
					"turn":  turn,
					"step":  getOf(data, "step"),
					"event": "assistant/attempt",
					"usage": attemptUsage,
				})
			}
		case valuesEqual(eventType, "turn/end"):
			reason := getOf(data, "reason")
			kind := getOf(objectOrEmpty(getOrOf(data, "reason", map[string]any{})), "kind")
			if ended || !valuesEqual(kind, "completed") {
				return &blockedError{message: "DSH_RESULT: turn was not completed: " + textOf(reason)}
			}
			ended = true
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	if !ended {
		return nil, &blockedError{message: "DSH_RESULT: committed turn/end evidence is missing"}
	}
	// Keep original bytes; reconciliation never rewrites the native evidence.
	if err := writeSubmittedAnswer(directory); err != nil {
		return nil, err
	}
	var usageEvidence any
	if len(usage) > 0 {
		usageEvidence = usage
	}
	return evidenceSource(directory, "dsh", identity, map[string]any{
		"native_turn":    turn,
		"transcript":     filepath.Join(directory, "native-events.jsonl"),
		"usage_evidence": usageEvidence,
	})
}

// Recovery retains the original session, workspace and host selection.
func dshReconcile(directory string, process any, services ...ExecutionServices) (map[string]any, error) {
	recover := func() (map[string]any, error) {
		identity, request, err := readACPRecoveryInputs(directory, "DSH")
		if err != nil {
			return nil, err
		}
		selection := objectOrEmpty(getOrOf(identity, "selection", map[string]any{}))
		for _, option := range []string{"model", "reasoning_effort"} {
			requested, _ := getOrOf(request, option, "").(string)
			if requested == "" {
				continue
			}
			selected, _ := selection[option].(string)
			if selected != requested {
				return nil, &blockedError{message: "DSH_RECONCILE: original model selection differs"}
			}
		}
		source, err := observeNative(directory, getOf(identity, "identity"))
		if err != nil {
			return nil, err
		}
		source["selection"] = getOrOf(identity, "selection", map[string]any{})
		return source, nil
	}
	return recoverNativeSource(directory, process, "DSH", recover)
}

// dshSessionCapabilities is the host's advertised session-capability object.
func dshSessionCapabilities(initialize any) map[string]any {
	return objectOrEmpty(getOf(objectOrEmpty(getOf(initialize, "agentCapabilities")), "sessionCapabilities"))
}

// dshCapable is DSH's handshake gate over the host's initialize answer: this
// adapter's session lifecycle relies on the host's resume and close
// capabilities under ACP protocol version 1.
func dshCapable(initialize any) error {
	capabilities := dshSessionCapabilities(initialize)
	_, hasResume := capabilities["resume"]
	_, hasClose := capabilities["close"]
	if !valuesEqual(getOf(initialize, "protocolVersion"), 1) || !hasResume || !hasClose {
		return &blockedError{message: "DSH_CAPABILITY: ACP v1 resume/close required"}
	}
	return nil
}

// dshExecute runs DSH’s ACP sequence for one request.
func dshExecute(request any, directory string, probe bool, services ...ExecutionServices) (map[string]any, error) {
	dispatch, err := newACPDispatch(request, directory, dshCaptureBinding)
	if err != nil {
		return nil, err
	}
	profilePatch := nativeSelectionString(getOf(dispatch.binding, "profilePatch"))
	patch, err := makeDSHPatch(directory, dispatch.readOnly, probe, services...)
	if err != nil {
		return nil, err
	}
	session, err := dispatch.connect(acpSessionSpec{
		prefix: "DSH",
		argv:   dshArgv(objectOrEmpty(getOf(dispatch.binding, "launch")), patch, profilePatch),
		hooks:  dshHooks(),
		resume: "session/resume",
		// The tool surface mounts in the agent scope through the profile
		// patch; the empty list removes nothing from the native profile.
		servers:      []any{},
		sessionClose: true,
		capable:      dshCapable,
	})
	if err != nil {
		return nil, err
	}
	defer session.close()
	if err := session.open(); err != nil {
		return nil, err
	}
	options := session.created
	if dispatch.identity == "" {
		options, err = dshApplyDefault(session, directory)
		if err != nil {
			return nil, err
		}
	}
	if getOf(request, "selection_options") == true {
		catalogue := acpSelectionCatalogue(options)
		target := nativeSelectionString(getOf(request, "selection_model"))
		for _, option := range catalogue.Models {
			if option.Value != target || target == catalogue.Current.Model {
				continue
			}
			changed, err := session.client.request("session/set_config_option", map[string]any{"sessionId": session.identity, "configId": "model", "value": target}, nativeUnbounded)
			if err != nil {
				return nil, err
			}
			updated := acpSelectionCatalogue(changed)
			if updated.Current.Model != target {
				return nil, fmt.Errorf("DSH_CONFIG: queried model selection was not applied")
			}
			session.configured, err = acpSelection(changed)
			if err != nil {
				return nil, err
			}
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
			"capabilities": dshSessionCapabilities(session.initialize),
			"selection":    session.configured,
			"model_calls":  0,
		}, nil
	}
	response, err := session.turn(services)
	if err != nil {
		return nil, err
	}
	if err := session.endTurn(response); err != nil {
		return nil, err
	}
	// close flushes the native source. It does not delete persisted session
	// history.
	if err := session.detach(); err != nil {
		return nil, err
	}
	source, err := observeNative(directory, session.identity)
	if err != nil {
		return nil, err
	}
	source["selection"] = session.configured
	if err := writeAtomicJSON(filepath.Join(directory, "source.json"), source); err != nil {
		return nil, err
	}
	return source, nil
}

// The ACP deployment accepts provider/model only. The native profile service
// supplies its optional saved effort for a fresh session of that same model.
func dshApplyDefault(session *acpSession, directory string) (map[string]any, error) {
	selection, err := readJSONFile(filepath.Join(directory, "native-default-selection.json"))
	if err != nil {
		return nil, err
	}
	current := session.configured
	effort := nativeSelectionString(getOf(selection, "reasoningEffort"))
	requestedModel := nativeSelectionString(getOf(session.dispatch.request, "model"))
	if effort == "" || current["reasoning_effort"] == effort ||
		nativeSelectionString(getOf(session.dispatch.request, "reasoning_effort")) != "" ||
		requestedModel != "" && requestedModel != current["model"] {
		return session.created, nil
	}
	changed, err := session.client.request("session/set_config_option", map[string]any{"sessionId": session.identity, "configId": "reasoning_effort", "value": effort})
	if err != nil {
		return nil, err
	}
	updated, err := acpSelection(changed)
	if err != nil {
		return nil, err
	}
	if updated["reasoning_effort"] != effort || updated["model"] != current["model"] {
		return nil, fmt.Errorf("DSH_CONFIG: native default effort was not applied")
	}
	session.configured = updated
	if err := session.persistIdentity(); err != nil {
		return nil, err
	}
	return objectOrEmpty(changed), nil
}

var dshCaptureBinding = nativeCapture(dshResolvePaths, dshConfiguredBinding)

// dshDesktopInstall names the installed desktop shell and its resources.
// Linux has no desktop install.
var dshDesktopInstall = func() (exe, resources string) {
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
// Harness-entry script bindings retain their original script operand.
func dshArgv(launch map[string]any, patch string, profilePatches ...string) []string {
	argv := nativeArgv(launch)
	if archive := nativeSelectionString(launch["archive"]); archive != "" {
		argv = append(argv, filepath.Join(archive, "node_modules", "@deepseek-ai", "dsh", "lib", "bin.js"))
	} else if script, _ := getOf(launch, "script").(string); script != "" {
		argv = append(argv, filepath.Join(filepath.Dir(script), "app.asar", "node_modules", "@deepseek-ai", "dsh", "lib", "bin.js"))
	}
	argv = append(argv, "--profile", "acp")
	for _, path := range profilePatches {
		if path != "" {
			argv = append(argv, "--patch", path)
		}
	}
	return append(argv, "--patch", patch)
}

func dshResolvePaths(native, sources map[string]string) error {
	executable := settings.Values{Native: native}.NativeString("dshExecutable")
	path, executableSource, err := nativeExecutablePath(executable)
	archive := ""
	nativeHome := native["dshConfigRoot"]
	rootSource := "DSH_HOME"
	if nativeHome == "" {
		nativeHome = strings.TrimSpace(os.Getenv("DSH_HOME"))
	}
	// A dsh desktop profile, when present, is the user's actual harness: its
	// bundled runtime is preferred over a dsh CLI found on PATH.
	desktopHome := ""
	if nativeHome == "" && executable == "dsh" {
		if config, configErr := os.UserConfigDir(); configErr == nil && runtime.GOOS != "linux" {
			candidate := filepath.Join(config, "dsh-desktop", "harness")
			if nativeRegularFile(filepath.Join(candidate, "profiles", "web", "package.json")) {
				desktopHome = candidate
			}
		}
	}
	if executable == "dsh" && (err != nil || desktopHome != "") {
		if exe, resources := dshDesktopInstall(); exe != "" {
			bundle := filepath.Join(resources, "app.asar")
			if resolved, source, ok := nativeFixedLaunch(exe); ok && nativeRegularFile(bundle) {
				path, archive, executableSource, err = resolved, resolveNativePath(bundle), source, nil
				if nativeHome == "" && desktopHome != "" {
					nativeHome, rootSource = desktopHome, "desktop profile"
				}
			}
		}
	}
	if err != nil {
		return &blockedError{message: "DSH_UNAVAILABLE: dsh is not on PATH"}
	}
	home, homeSource, err := nativeUserHome("")
	if err != nil {
		return err
	}
	home = resolveNativePath(home)
	if nativeHome == "" {
		nativeHome = filepath.Join(home, ".dsh")
		rootSource = "dshHome"
	}
	if nativeHome == "~" {
		nativeHome = home
	} else if strings.HasPrefix(nativeHome, "~/") || strings.HasPrefix(nativeHome, `~\`) {
		nativeHome = filepath.Join(home, nativeHome[2:])
	}
	paths := map[string]string{"dshExecutable": resolveNativePath(path), "dshHome": home, "dshConfigRoot": resolveNativePath(nativeHome)}
	origins := map[string]string{"dshExecutable": executableSource, "dshHome": homeSource, "dshConfigRoot": rootSource}
	if archive != "" {
		paths["dshArchive"], origins["dshArchive"] = archive, "bundle"
	}
	if patch := filepath.Join(nativeHome, "profiles", "web", "cordis.patch.yml"); nativeRegularFile(patch) {
		paths["dshProfilePatch"], origins["dshProfilePatch"] = resolveNativePath(patch), rootSource
	}
	recordNativePaths(native, sources, paths, origins)
	return nil
}

func dshConfiguredBinding(config settings.Values) (map[string]any, error) {
	executable, home, nativeHome := config.Native["dshExecutable"], config.Native["dshHome"], config.Native["dshConfigRoot"]
	if executable == "" || home == "" || nativeHome == "" {
		return nil, &blockedError{message: "DSH_CONFIG: frozen native paths required"}
	}
	launch := map[string]any{"executable": executable}
	environment := map[string]any{"HOME": home, "DSH_HOME": nativeHome}
	if archive := config.Native["dshArchive"]; archive != "" {
		launch["archive"] = archive
		environment["ELECTRON_RUN_AS_NODE"] = "1"
	} else if script := config.Native["dshScript"]; script != "" {
		launch["script"] = script
		environment["ELECTRON_RUN_AS_NODE"] = "1"
	}
	binding, err := buildCaptureBinding("dsh", launch)
	if err != nil {
		return nil, err
	}
	binding["environment"] = environment
	if patch := config.Native["dshProfilePatch"]; patch != "" {
		binding["profilePatch"] = patch
	}
	if runtime.GOOS == "windows" {
		binding["environment"].(map[string]any)["USERPROFILE"] = home
	}
	return binding, nil
}
