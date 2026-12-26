package harness

// Cursor owns its chat store and model selection. The adapter preserves its
// native stream and exit and observes those same originals after execution.
import (
	"bytes"
	"crypto/md5"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"strings"

	"formal-gates/internal/commandline"
	"formal-gates/internal/coordination"
	"formal-gates/internal/engine/workflow"
	"formal-gates/internal/host"
	"formal-gates/internal/jsondoc"
)

var cursorNative = nativeImplementation{
	nativePaths: cursorPaths,
	options: []nativeOptionRule{
		{name: "trust", words: []string{"true", "false"}},
		{name: "force", words: []string{"true", "false"}},
	},
	commands: []platformCommand{
		{name: "cursor-tool-permission", arguments: 1, usage: "harness cursor-tool-permission requires the original job directory", run: cursorToolPermission},
	},
	execute:         cursorExecute,
	observe:         cursorObserve,
	verifySource:    cursorVerifySource,
	cleanup:         cursorInvocationCleanup,
	continuation:    cursorContinuationEvidence,
	verifyStart:     cursorVerifyStart,
	controllerInput: &nativeControllerToolInput{hookField: cursorHookCallField, bind: cursorCommandToolCall},
	readCalls:       cursorNativeCalls,
}

var cursorPaths = nativePaths{
	provider: "cursor", program: cursorProgram, locate: cursorLocate, bind: cursorBind,
	settings: []nativeSetting{
		{name: "cursorConfigRoot", variable: "CURSOR_CONFIG_DIR"},
		{name: "cursorDataRoot", variable: "CURSOR_DATA_DIR", directory: ".cursor"},
		{name: "cursorCompileCache", variable: "NODE_COMPILE_CACHE"},
		{name: "cursorCredentialStore", variable: "AGENT_CLI_CREDENTIAL_STORE"},
	},
}

func cursorLaunchPath(executable, configDir string) (string, string, error) {
	if executable != "cursor-agent" {
		return nativeExecutablePath(executable)
	}
	// The installed Agent Worker keeps its CLI inside editor global storage.
	var worker string
	if configDir != "" {
		worker = resolveNativePath(filepath.Join(configDir, "Cursor", "User", "globalStorage", "anysphere.cursor-agent-worker", "agent-cli", ".local"))
	}
	path, source, err := nativeStandaloneCLI(executable, func(path string) bool {
		relative, err := filepath.Rel(worker, path)
		return err == nil && filepath.IsLocal(relative)
	})
	if err == nil {
		return path, source, nil
	}
	if runtime.GOOS == "windows" {
		if local := os.Getenv("LOCALAPPDATA"); local != "" {
			root := filepath.Join(local, "cursor-agent")
			if cli, origin, ok := nativeFixedLaunch(filepath.Join(root, "cursor-agent.exe"), filepath.Join(root, "cursor-agent.cmd")); ok {
				return cli, origin, nil
			}
		}
	}
	if worker != "" {
		launcher := filepath.Join(worker, "bin", "cursor-agent")
		if runtime.GOOS == "windows" {
			installed, lookupErr := cursorWindowsRuntimeRoot(filepath.Join(worker, "share", "cursor-agent"), false)
			if lookupErr != nil {
				return "", "", err
			}
			launcher = filepath.Join(installed, "cursor-agent.cmd")
		}
		if cli, origin, ok := nativeFixedLaunch(launcher); ok {
			return cli, origin, nil
		}
	}
	return "", "", err
}

// cursorProgram also finds the account directory the CLI reads on Windows,
// since the editor keeps a CLI of its own there.
func cursorProgram(native map[string]string) (nativeFound, error) {
	found := nativeFound{}
	configDir, _ := os.UserConfigDir()
	if runtime.GOOS == "windows" {
		appData := nativeOrigin{native["cursorAppData"], "APPDATA"}
		if appData.value == "" {
			appData.value = configDir
		}
		if profile, err := os.UserHomeDir(); appData.value == "" && err == nil {
			appData = nativeOrigin{filepath.Join(profile, "AppData", "Roaming"), "USERPROFILE"}
		}
		configDir = appData.value
		if appData.value != "" {
			found["cursorAppData"] = nativeOrigin{resolveNativePath(appData.value), appData.source}
		}
	}
	path, source, err := cursorLaunchPath(native["cursorExecutable"], configDir)
	if err != nil {
		return nil, &blockedError{message: "CURSOR_UNAVAILABLE: cursor-agent is not on PATH"}
	}
	found["cursorExecutable"] = nativeOrigin{resolveNativePath(path), source}
	return found, nil
}

func cursorLocate(native map[string]string, homeChosen bool) (nativeFound, error) {
	return nativeFound{
		"cursorConfigRoot":      cursorFindConfig(native, homeChosen),
		"cursorCompileCache":    cursorFindCache(native, homeChosen),
		"cursorCredentialStore": cursorFindCredentialStore(native["cursorCredentialStore"]),
	}, nil
}

func cursorFindConfig(native map[string]string, homeChosen bool) nativeOrigin {
	if root := native["cursorConfigRoot"]; root != "" {
		return nativeOrigin{resolveNativePath(root), "cursorHome"}
	}
	if !homeChosen {
		if root := os.Getenv("CURSOR_CONFIG_DIR"); root != "" {
			return nativeOrigin{resolveNativePath(root), "CURSOR_CONFIG_DIR"}
		}
		if root := os.Getenv("XDG_CONFIG_HOME"); root != "" {
			return nativeOrigin{resolveNativePath(filepath.Join(root, "cursor")), "XDG_CONFIG_HOME"}
		}
	}
	return nativeOrigin{resolveNativePath(filepath.Join(native["cursorHome"], ".cursor")), "cursorHome"}
}

func cursorFindCache(native map[string]string, homeChosen bool) nativeOrigin {
	if cache := native["cursorCompileCache"]; cache != "" {
		return nativeOrigin{resolveNativePath(cache), "cursorHome"}
	}
	if !homeChosen {
		if cache := os.Getenv("NODE_COMPILE_CACHE"); cache != "" {
			return nativeOrigin{resolveNativePath(cache), "NODE_COMPILE_CACHE"}
		}
		if local := os.Getenv("LOCALAPPDATA"); runtime.GOOS == "windows" && cursorWindowsScript(native["cursorExecutable"]) && local != "" {
			return nativeOrigin{resolveNativePath(filepath.Join(local, "cursor-compile-cache")), "LOCALAPPDATA"}
		}
	}
	caches := ".cache"
	if runtime.GOOS == "darwin" {
		caches = filepath.Join("Library", "Caches")
	}
	return nativeOrigin{resolveNativePath(filepath.Join(native["cursorHome"], caches, "cursor-compile-cache")), "cursorHome"}
}

func cursorFindCredentialStore(store string) nativeOrigin {
	if store == "" {
		store = os.Getenv("AGENT_CLI_CREDENTIAL_STORE")
	}
	if store == "file" || store == "memory" {
		return nativeOrigin{store, "AGENT_CLI_CREDENTIAL_STORE"}
	}
	return nativeOrigin{"default", "platform default"}
}

func cursorBind(native map[string]string, binding map[string]any) error {
	executable := native["cursorExecutable"]
	environment := jsondoc.Object(binding["environment"])
	if appData := native["cursorAppData"]; runtime.GOOS == "windows" && appData != "" {
		environment["APPDATA"] = appData
	}
	if runtime.GOOS == "windows" && cursorWindowsScript(executable) {
		launch, wrapperEnvironment, err := cursorWindowsLaunch(executable)
		if err != nil {
			return err
		}
		binding["launch"] = launch
		maps.Copy(environment, wrapperEnvironment)
		return nil
	}
	// The native wrapper executes these siblings and loads chunks relative
	// to index.js. Proof their bytes in the host's runtime layout.
	for operand, name := range map[string]string{"node": "node", "script": "index.js"} {
		if path := filepath.Join(filepath.Dir(executable), name); nativeRegularFile(path) {
			jsondoc.Object(binding["launch"])[operand] = resolveNativePath(path)
		}
	}
	return nil
}

func cursorVerifySource(directory string, source any, services ExecutionServices) (*nativeSubmission, error) {
	submission, err := verifyNativeSource(directory, source, "cursor", services)
	if err != nil {
		return nil, err
	}
	observed, err := cursorSource(directory)
	if err != nil {
		return nil, err
	}
	for key, value := range observed {
		if !jsondoc.ValuesEqual(value, jsondoc.Get(source, key)) {
			return nil, &blockedError{message: "CURSOR_BINDING: receipt differs from original native source: " + key}
		}
	}
	return submission, nil
}

func cursorContinuationEvidence(directory, identity string) (workflow.NativeHandle, error) {
	original, err := cursorSource(directory)
	if err != nil {
		return workflow.NativeHandle{}, err
	}
	if original["identity"] != identity {
		return workflow.NativeHandle{}, &bindingError{message: "CURSOR_BINDING: continuation differs from the verified original session"}
	}
	body, err := json.Marshal(map[string]any{"sessionId": identity, "requestId": original["native_request"], "store": original["native_store"]})
	return workflow.NativeHandle{Provider: host.Cursor, Payload: body}, err
}

func cursorContinuationBinding(request any) (map[string]any, error) {
	handle := jsondoc.Get(request, "continuation")
	if handle == nil {
		return nil, nil
	}
	value := jsondoc.Object(jsondoc.Get(handle, "payload"))
	if jsondoc.Get(jsondoc.Get(request, "engine"), "execution") == nil || nativeSelectionString(jsondoc.Get(request, "sourceResult")) == "" ||
		jsondoc.Get(handle, "provider") != host.Cursor || !cursorUUID.MatchString(nativeSelectionString(value["sessionId"])) ||
		nativeSelectionString(value["requestId"]) == "" || nativeSelectionString(value["store"]) == "" {
		return nil, &bindingError{message: "CURSOR_BINDING: continuation requires its issued original session, request and store"}
	}
	return value, nil
}

func cursorVerifyStart(request, acknowledgement any, identity string) error {
	continuation, err := cursorContinuationBinding(request)
	if err != nil {
		return err
	}
	if continuation != nil && continuation["sessionId"] != identity {
		return &bindingError{message: "CURSOR_BINDING: native init differs from the issued original session"}
	}
	return nativeInitAcknowledgement(request, acknowledgement, identity)
}

// Bracket parameters are Cursor's public model syntax, including effort.
// Keep all supplied parameters and refuse an ambiguous effort declaration.
func cursorModelArgument(request any) (string, map[string]string, error) {
	model, _ := jsondoc.Get(request, "model").(string)
	effort, _ := jsondoc.Get(request, "reasoning_effort").(string)
	parameters := map[string]string{}
	base := model
	if start := strings.IndexByte(model, '['); start >= 0 {
		if !strings.HasSuffix(model, "]") {
			return "", nil, &blockedError{message: "CURSOR_CONFIG: malformed model parameters"}
		}
		base = model[:start]
		for _, part := range strings.Split(model[start+1:len(model)-1], ",") {
			key, value, ok := strings.Cut(part, "=")
			key = strings.TrimSpace(key)
			value = strings.TrimSpace(value)
			if !ok || key == "" || value == "" {
				return "", nil, &blockedError{message: "CURSOR_CONFIG: malformed model parameters"}
			}
			if _, exists := parameters[key]; exists {
				return "", nil, &blockedError{message: "CURSOR_CONFIG: duplicate model parameter"}
			}
			parameters[key] = value
		}
	}
	if effort != "" {
		if base == "" {
			return "", nil, &blockedError{message: "CURSOR_CONFIG: effort requires an explicit model"}
		}
		if value := parameters["effort"]; value != "" && value != effort {
			return "", nil, &blockedError{message: "CURSOR_CONFIG: conflicting effort parameters"}
		}
		if parameters["effort"] == "" {
			if len(parameters) == 0 {
				model = base + "[effort=" + effort + "]"
			} else {
				model = model[:len(model)-1] + ",effort=" + effort + "]"
			}
			parameters["effort"] = effort
		}
	}
	return model, parameters, nil
}

func cursorStore(config, workspace, identity string) string {
	sum := md5.Sum([]byte(workspace))
	return resolveNativePath(filepath.Join(config, "chats", hex.EncodeToString(sum[:]), identity, "store.db"))
}

func cursorRequireStore(store, missing string) error {
	info, err := os.Stat(store)
	if err != nil && !os.IsNotExist(err) {
		return err
	}
	if err != nil || !info.Mode().IsRegular() {
		return &bindingError{message: "CURSOR_BINDING: " + missing + ": " + store}
	}
	return nil
}

var cursorUUID = regexp.MustCompile(`^[0-9a-fA-F]{8}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{12}$`)

// Capture only native model fields. cli-config also contains authentication
// data, which has no place in invocation evidence. The caller holds the bound
// config's initialization lock from native launch through this snapshot, so
// its model fields belong to the process that emitted this root init.
func cursorSelectionSnapshot(config string, event any) (map[string]any, error) {
	value, err := readJSONFile(filepath.Join(config, "cli-config.json"))
	if err != nil {
		return nil, &blockedError{message: "CURSOR_CONFIG: actual native selection is unavailable"}
	}
	model := jsondoc.Object(jsondoc.Get(value, "model"))
	selected := jsondoc.Object(jsondoc.Get(value, "selectedModel"))
	if !jsondoc.ValuesEqual(jsondoc.Get(model, "displayName"), jsondoc.Get(event, "model")) {
		return nil, &blockedError{message: "CURSOR_CONFIG: native selection does not match init"}
	}
	parameters := []any{}
	for _, parameter := range jsondoc.List(jsondoc.Get(selected, "parameters")) {
		parameters = append(parameters, nativePickParams(jsondoc.Object(parameter), "id", "value"))
	}
	return map[string]any{"model": nativePickParams(model, "modelId", "displayModelId", "displayName", "aliases"), "selectedModel": map[string]any{"modelId": jsondoc.Get(selected, "modelId"), "parameters": parameters}}, nil
}
func cursorCheckSelection(request, snapshot any) (map[string]any, error) {
	model := jsondoc.Object(jsondoc.Get(snapshot, "model"))
	selected := jsondoc.Object(jsondoc.Get(snapshot, "selectedModel"))
	actual, _ := jsondoc.Get(model, "modelId").(string)
	if selectedID, _ := jsondoc.Get(selected, "modelId").(string); selectedID != "" && selectedID != actual {
		return nil, &blockedError{message: "CURSOR_CONFIG: native model and parameters differ"}
	}
	if actual == "" {
		return nil, &blockedError{message: "CURSOR_CONFIG: native selected model is missing"}
	}
	argument, wanted, err := cursorModelArgument(request)
	if err != nil {
		return nil, err
	}
	base := strings.SplitN(argument, "[", 2)[0]
	matches := base == "" || base == actual || jsondoc.ValuesEqual(base, jsondoc.Get(model, "displayModelId")) || jsondoc.ValuesEqual(base, jsondoc.Get(selected, "modelId"))
	for _, alias := range jsondoc.List(jsondoc.Get(model, "aliases")) {
		matches = matches || jsondoc.ValuesEqual(alias, base)
	}
	if !matches {
		return nil, &blockedError{message: "CURSOR_CONFIG: model selection was not applied"}
	}
	parameters := map[string]string{}
	for _, value := range jsondoc.List(jsondoc.Get(selected, "parameters")) {
		key, _ := jsondoc.Get(value, "id").(string)
		v, _ := jsondoc.Get(value, "value").(string)
		parameters[key] = v
	}
	for key, value := range wanted {
		if parameters[key] != value {
			return nil, &blockedError{message: "CURSOR_CONFIG: model parameter was not applied: " + key}
		}
	}
	return map[string]any{"model": actual, "reasoning_effort": parameters["effort"], "parameters": jsondoc.Get(selected, "parameters"), "display_name": jsondoc.Get(model, "displayName")}, nil
}

// cursorToolPlugin uses Cursor's native plugin and generic permission hooks.
// BeforeMCPExecution supplies the plugin-qualified server identity.
func cursorToolPlugin(directory, root string) error {
	server, err := nativeToolServer(directory)
	if err != nil {
		return err
	}
	servers, err := nativeToolConfiguration(directory, nil)
	if err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Join(root, ".cursor-plugin"), 0700); err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Join(root, "hooks"), 0700); err != nil {
		return err
	}
	command := commandline.QuoteArg(jsondoc.Text(server["command"])) + " harness cursor-tool-permission " + commandline.QuoteArg(directory)
	hook := map[string]any{"command": command, "matcher": "*", "failClosed": true}
	for _, file := range []struct {
		name string
		body any
	}{
		{".cursor-plugin/plugin.json", map[string]any{"name": "formal-gates-runtime", "hooks": "hooks/hooks.json"}},
		{"hooks/hooks.json", map[string]any{"version": 1, "hooks": map[string]any{"preToolUse": []any{hook}, "beforeMCPExecution": []any{hook}}}},
		{".mcp.json", servers},
	} {
		if err := writeAtomicJSON(filepath.Join(root, file.name), file.body); err != nil {
			return err
		}
	}
	return nil
}

func cursorPluginCleanup(root string) error {
	if root == "" {
		return nil
	}
	if !cursorTemporaryPluginRoot(root) {
		return fmt.Errorf("CURSOR_CLEANUP: plugin root is not an invocation temporary directory")
	}
	return os.RemoveAll(filepath.Clean(root))
}

func cursorTemporaryPluginRoot(root string) bool {
	root = filepath.Clean(root)
	name := filepath.Base(root)
	return filepath.IsAbs(root) && resolveNativePath(filepath.Dir(root)) == resolveNativePath(os.TempDir()) &&
		strings.HasPrefix(name, "formal-gates-cursor-") && name != "formal-gates-cursor-"
}

func cursorInvocationCleanup(directory string) error {
	source, err := readJSONFile(filepath.Join(directory, "native-source.json"))
	if os.IsNotExist(err) {
		return nil
	}
	if err != nil {
		return err
	}
	root, _ := jsondoc.Get(source, "pluginRoot").(string)
	return cursorPluginCleanup(root)
}

func cursorToolSource(directory string) (root, session string, err error) {
	source, err := readJSONFile(filepath.Join(directory, "native-source.json"))
	if err != nil {
		return "", "", err
	}
	root, _ = jsondoc.Get(source, "pluginRoot").(string)
	if root == "" {
		return "", "", fmt.Errorf("Cursor original plugin assets are unavailable")
	}
	return root, nativeSelectionString(jsondoc.Get(source, "sessionId")), nil
}

// cursorPluginQualifier is what Cursor puts before a plugin MCP server's
// .mcp.json key to name that server.
func cursorPluginQualifier(root string) string {
	return "plugin-" + filepath.Base(root) + "-"
}

// cursorToolPermission checks original hook facts against the issued native
// request. Actual workspace operations remain with NativeTools and its admission.
func cursorToolPermission(args []string, in io.Reader, out, errout io.Writer, services ExecutionServices) int {
	directory := args[0]
	var input cursorToolHook
	if err := json.NewDecoder(in).Decode(&input); err != nil {
		fmt.Fprintln(errout, err)
		return 1
	}
	tools, err := newNativeWorkspaceTools(directory, services)
	if err != nil {
		fmt.Fprintln(errout, err)
		return 1
	}
	request, err := readJSONFile(filepath.Join(directory, "native-request.json"))
	if err != nil {
		fmt.Fprintln(errout, err)
		return 1
	}
	if jsondoc.Text(jsondoc.Get(request, "provider")) != "cursor" {
		fmt.Fprintln(errout, "Cursor hook requires its original provider request")
		return 1
	}
	release, err := admitExecution(directory, jsondoc.Object(request), services)
	if err != nil {
		fmt.Fprintln(errout, err)
		return 1
	}
	if release != nil {
		defer release()
	}
	commands := nativeCommands(request)
	tool := input.Tool
	if input.Event == "preToolUse" {
		tool = strings.TrimPrefix(tool, "MCP:")
	}
	controlled := tools.offersControllerCommand()
	bind := controlled && tools.handsOffCommands() && (tool == nativeCommandTool || tool == nativeWorkspaceTool && tools.controllerEditChecks)
	managed := tool == nativeWorkspaceTool || tool == nativeSemanticTool || controlled && tool == nativeCommandTool
	sameWorkspace := input.Cwd == "" || resolveNativePath(input.Cwd) == tools.workspace
	allowed := false
	var root, session string
	switch input.Event {
	case "preToolUse":
		allowed = commands || strings.HasPrefix(input.Tool, "MCP:") && managed && sameWorkspace
		if allowed && bind {
			root, session, err = cursorToolSource(directory)
		}
	case "beforeMCPExecution":
		root, session, err = cursorToolSource(directory)
		allowed = input.Server == cursorPluginQualifier(root)+taskToolServer && managed && sameWorkspace
	}
	if err != nil {
		fmt.Fprintln(errout, err)
		return 1
	}
	response := map[string]any{"permission": "deny"}
	if allowed {
		response["permission"] = "allow"
	}
	if allowed && bind {
		if err := input.bindCommand(root, session, tool, tools.workspace, response); err != nil {
			fmt.Fprintln(errout, err)
			return 1
		}
	}
	if allowed && commands {
		if err := recordNativeToolWrite(directory, jsondoc.Object(request), map[string]any{"tool_name": input.Tool, "tool_input": input.Input, "cwd": input.Cwd}, services); err != nil {
			var rejection *workflow.RejectedError
			if !errors.As(err, &rejection) || rejection.Code != workflow.CodeChangeBarrierActive {
				fmt.Fprintln(errout, err)
				return 1
			}
			response = map[string]any{"permission": "deny", "user_message": err.Error(), "agent_message": err.Error()}
		}
	}
	if err := json.NewEncoder(out).Encode(response); err != nil {
		fmt.Fprintln(errout, err)
		return 1
	}
	return 0
}

func cursorExecute(request any, directory string, probe bool, services ExecutionServices) (result map[string]any, resultErr error) {
	dispatch, err := newNativeDispatch(request, directory, cursorPaths.capture)
	if err != nil {
		return nil, err
	}
	launch := jsondoc.Object(jsondoc.Get(dispatch.binding, "launch"))
	prefix := nativeArgv(launch)
	if jsondoc.Get(launch, "node") != nil {
		prefix = prefix[:1]
	}
	environment, workspace := dispatch.environment, dispatch.workspace
	command := func(args ...string) *exec.Cmd {
		return nativeCommand(append(append([]string{}, prefix...), args...), workspace, environment)
	}
	if probe {
		if jsondoc.Get(request, "selection_options") == true {
			catalogue, err := cursorSelectionOptions(command)
			return map[string]any{"selection_options": catalogue, "model_calls": 0}, err
		}
		version, err := command("--version").Output()
		if err != nil {
			return nil, err
		}
		help, err := command("--help").Output()
		if err != nil {
			return nil, err
		}
		for _, capability := range []string{"--mode", "--model", "--resume", "stream-json", "create-chat", "--plugin-dir"} {
			if !strings.Contains(string(help), capability) {
				return nil, &blockedError{message: "CURSOR_CAPABILITY: missing " + capability}
			}
		}
		return map[string]any{"provider": "cursor", "version": strings.TrimSpace(string(version)), "help": string(help), "selection": map[string]any{}, "model_calls": 0, "capabilities": map[string]any{"source": "cli-help-version", "selection_observed": false}}, nil
	}
	prompt, ok := jsondoc.Get(request, "prompt").(string)
	if !ok {
		return nil, fmt.Errorf("prompt must be a string")
	}
	continuation, err := cursorContinuationBinding(request)
	if err != nil {
		return nil, err
	}
	readOnly := dispatch.readOnly
	model, _, err := cursorModelArgument(request)
	if err != nil {
		return nil, err
	}
	config := environment["CURSOR_CONFIG_DIR"]
	if config == "" {
		return nil, &bindingError{message: "CURSOR_BINDING: native config directory is missing"}
	}
	// Native init exposes only displayName; selected parameters live in the
	// shared config. Protect their write-to-snapshot interval across launches,
	// then let initialized workers run concurrently. The kernel releases this
	// descriptor on cancellation or process death; the file carries no state.
	releaseSelection, err := coordination.AcquirePathWaiting(filepath.Join(config, ".formal-gates-selection.lock"), "Cursor model initialization")
	if err != nil {
		return nil, err
	}
	defer releaseSelection()
	nativeSource := map[string]any{"workspace": workspace, "selection": map[string]any{}, "native_config": config}
	identity := nativeSelectionString(continuation["sessionId"])
	if continuation == nil {
		identity, err = cursorCreateChat(command("create-chat"), directory, nativeSource)
		if err != nil {
			return nil, err
		}
	}
	store := cursorStore(config, workspace, identity)
	if continuation != nil {
		if continuation["store"] != store {
			return nil, &bindingError{message: "CURSOR_BINDING: original session store differs from the issued workspace or native config"}
		}
		if err := cursorRequireStore(store, "original session has no persisted store"); err != nil {
			return nil, err
		}
	}
	nativeSource["sessionId"] = identity
	nativeSource["native_store"] = store
	plugin, err := os.MkdirTemp("", "formal-gates-cursor-")
	if err != nil {
		return nil, err
	}
	defer func() {
		if err := cursorPluginCleanup(plugin); err != nil {
			resultErr = errors.Join(resultErr, err)
		}
	}()
	nativeSource["pluginRoot"] = plugin
	if err := writeAtomicJSON(filepath.Join(directory, "native-source.json"), nativeSource); err != nil {
		return nil, err
	}
	if err := cursorToolPlugin(directory, plugin); err != nil {
		return nil, err
	}
	argv := append(append([]string{}, prefix...), "-p", "--output-format", "stream-json", "--workspace", workspace, "--resume", identity, "--plugin-dir", plugin)
	for _, option := range []string{"trust", "force"} {
		if requestOption(request, option) == "true" {
			argv = append(argv, "--"+option)
		}
	}
	if readOnly {
		argv = append(argv, "--mode", "ask")
	}
	if model != "" {
		argv = append(argv, "--model", model)
	}
	argv = append(argv, prompt)
	client, err := newNativeClientWithEnv(nativeHooks{transportPrefix: "CURSOR_NATIVE", closedMessage: "Cursor output closed"}, argv, workspace, directory, environment)
	if err != nil {
		return nil, err
	}
	defer client.close()
	client.stdin.Close()
	var streamErr error
	for {
		event, err := client.receive(nil)
		if err != nil {
			if !errors.Is(err, errNativeOutputClosed) {
				streamErr = err
			}
			break
		}
		if nativeSource["native_selection"] == nil && jsondoc.ValuesEqual(jsondoc.Get(event, "type"), "system") && jsondoc.ValuesEqual(jsondoc.Get(event, "subtype"), "init") {
			if !jsondoc.ValuesEqual(jsondoc.Get(event, "session_id"), identity) || resolveNativePath(jsondoc.Text(jsondoc.Get(event, "cwd"))) != workspace {
				streamErr = &blockedError{message: "CURSOR_BINDING: native init does not match the created or resumed session"}
				break
			}
			if err := cursorRequireStore(store, "native init has no persisted store"); err != nil {
				streamErr = err
				break
			}
			snapshot, err := cursorSelectionSnapshot(config, event)
			if err != nil {
				streamErr = err
				break
			}
			selection, err := cursorCheckSelection(request, snapshot)
			if err != nil {
				streamErr = err
				break
			}
			nativeSource["native_selection"] = snapshot
			nativeSource["selection"] = selection
			if err := writeAtomicJSON(filepath.Join(directory, "native-source.json"), nativeSource); err != nil {
				return nil, err
			}
			if err := writeAtomicJSON(filepath.Join(directory, "identity.json"), map[string]any{"provider": "cursor", "identity": identity, "native_store": store, "workspace": workspace, "selection": selection, "acknowledgement": event}); err != nil {
				return nil, err
			}
			releaseSelection()
		}
	}
	waitErr := client.close()
	process := map[string]any{"exit_code": client.cmd.ProcessState.ExitCode(), "error": ""}
	if waitErr != nil {
		process["error"] = waitErr.Error()
	}
	nativeSource["process"] = process
	if err := writeAtomicJSON(filepath.Join(directory, "native-source.json"), nativeSource); err != nil {
		return nil, err
	}
	if streamErr != nil {
		return nil, streamErr
	}
	return nil, nil
}

func cursorCreateChat(cmd *exec.Cmd, directory string, source map[string]any) (string, error) {
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	output, startErr := cmd.Output()
	proof := map[string]any{"stdout": string(output), "stderr": stderr.String(), "exit_code": nil}
	if cmd.ProcessState != nil {
		proof["exit_code"] = cmd.ProcessState.ExitCode()
	}
	source["create_chat"] = proof
	if err := writeAtomicJSON(filepath.Join(directory, "native-source.json"), source); err != nil {
		return "", err
	}
	if startErr != nil {
		return "", &blockedError{message: "CURSOR_CREATE: " + startErr.Error() + ": " + stderr.String()}
	}
	identity := strings.TrimSpace(string(output))
	if !cursorUUID.MatchString(identity) {
		return "", &blockedError{message: "CURSOR_BINDING: create-chat did not return a native UUID"}
	}
	return identity, nil
}

// The public models command reports selection IDs and labels, but omits the
// parameter definitions its native model service uses for effort selection.
func cursorSelectionOptions(command func(...string) *exec.Cmd) (host.SelectionCatalogue, error) {
	catalogue := host.SelectionCatalogue{Source: "Cursor models; effort options not reported by CLI"}
	for _, option := range []struct{ id, label string }{{"trust", "工作区信任（--trust）"}, {"force", "免审批执行（--force）"}} {
		catalogue.Options = append(catalogue.Options, host.SelectionOption{ID: option.id, Label: option.label, Kind: "select", Choices: []host.SelectionOptionValue{{Value: "false", Label: "原生默认（不传参数）"}, {Value: "true", Label: "启用原生参数"}}})
	}
	cmd := command("models")
	cmd.Env = append(cmd.Env, "NO_COLOR=1", "CLICOLOR=0")
	output, err := cmd.CombinedOutput()
	if err != nil {
		return catalogue, fmt.Errorf("CURSOR_MODELS: %w: %s", err, strings.TrimSpace(string(output)))
	}
	ansi := regexp.MustCompile(`\x1b\[[0-9;]*m`)
	for _, line := range strings.Split(ansi.ReplaceAllString(string(output), ""), "\n") {
		value, label, ok := strings.Cut(strings.TrimSpace(line), " - ")
		if !ok {
			continue
		}
		markers := ""
		if index := strings.LastIndex(label, " ("); index >= 0 && strings.HasSuffix(label, ")") {
			markers, label = label[index+2:len(label)-1], label[:index]
		}
		catalogue.Models = append(catalogue.Models, host.ModelOption{Value: value, Label: label})
		for _, marker := range strings.Split(markers, ", ") {
			switch marker {
			case "current":
				catalogue.Current.Model = value
			case "default":
				catalogue.Default.Model = value
			}
		}
	}
	if len(catalogue.Models) == 0 {
		return catalogue, fmt.Errorf("CURSOR_MODELS: native CLI returned no model options: %s", strings.TrimSpace(string(output)))
	}
	return catalogue, nil
}

func cursorObserve(directory string, services ExecutionServices) (map[string]any, error) {
	result, err := cursorSource(directory)
	if err != nil {
		return nil, err
	}
	submission, err := writeSubmittedAnswer(directory, "", services)
	if err != nil {
		return nil, err
	}
	return submission.evidenceSource(directory, "cursor", result["identity"], result, services)
}

func cursorSource(directory string) (map[string]any, error) {
	source, err := readJSONFile(filepath.Join(directory, "native-source.json"))
	if err != nil {
		return nil, err
	}
	request, err := readJSONFile(filepath.Join(directory, "native-request.json"))
	if err != nil {
		return nil, err
	}
	continuation, err := cursorContinuationBinding(request)
	if err != nil {
		return nil, err
	}
	identity, _ := jsondoc.Get(source, "sessionId").(string)
	workspace := jsondoc.Text(jsondoc.Get(source, "workspace"))
	store := jsondoc.Text(jsondoc.Get(source, "native_store"))
	config := jsondoc.Text(jsondoc.Get(source, "native_config"))
	if bound := jsondoc.Get(jsondoc.Get(jsondoc.Get(request, "binding"), "environment"), "CURSOR_CONFIG_DIR"); bound != nil && !jsondoc.ValuesEqual(bound, config) {
		return nil, &blockedError{message: "CURSOR_BINDING: native config differs"}
	}
	if !cursorUUID.MatchString(identity) || store != cursorStore(config, workspace, identity) || workspace != resolveNativePath(jsondoc.Text(jsondoc.Get(request, "workspace"))) {
		return nil, &blockedError{message: "CURSOR_BINDING: source session workspace or native store differs"}
	}
	if continuation != nil && (continuation["sessionId"] != identity || continuation["store"] != store) {
		return nil, &bindingError{message: "CURSOR_BINDING: source differs from the issued original session or store"}
	}
	processFailed := !jsondoc.ValuesEqual(jsondoc.Get(jsondoc.Get(source, "process"), "exit_code"), 0) || !jsondoc.ValuesEqual(jsondoc.Get(jsondoc.Get(source, "process"), "error"), "")
	initialized := false
	var terminal map[string]any
	err = forEachNativeEvent(directory, func(value any) error {
		event, ok := value.(map[string]any)
		if !ok {
			return &blockedError{message: "CURSOR_NATIVE: native message is not an object"}
		}
		// Hook notifications carry their own conversation/subagent IDs. Only the
		// stream's native session_id can identify a root init or terminal result.
		if session, _ := event["session_id"].(string); session != "" && session != identity {
			return &blockedError{message: "CURSOR_BINDING: mixed native session identities"}
		}
		if terminal != nil {
			return &blockedError{message: "CURSOR_RESULT: native message after terminal result"}
		}
		if jsondoc.ValuesEqual(event["type"], "system") && jsondoc.ValuesEqual(event["subtype"], "init") {
			if initialized || !jsondoc.ValuesEqual(event["session_id"], identity) || resolveNativePath(jsondoc.Text(event["cwd"])) != workspace || !jsondoc.ValuesEqual(event["model"], jsondoc.Get(jsondoc.Get(jsondoc.Get(source, "native_selection"), "model"), "displayName")) {
				return &blockedError{message: "CURSOR_BINDING: native init does not match source"}
			}
			initialized = true
		}
		if jsondoc.ValuesEqual(event["type"], "result") {
			requestID, _ := event["request_id"].(string)
			if !initialized || !jsondoc.ValuesEqual(event["session_id"], identity) || requestID == "" {
				return &blockedError{message: "CURSOR_BINDING: native result lacks its original session/request identity"}
			}
			if continuation != nil && continuation["requestId"] == requestID {
				return &bindingError{message: "CURSOR_BINDING: resumed result repeats the original request"}
			}
			if !jsondoc.ValuesEqual(event["subtype"], "success") || !jsondoc.ValuesEqual(event["is_error"], false) {
				if malformed := nativeModelOutputFailure("CURSOR", event); malformed != nil {
					return malformed
				}
				return &blockedError{message: "CURSOR_RESULT: native result failed: " + jsondoc.Text(event)}
			}
			terminal = event
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	if processFailed {
		return nil, &blockedError{message: "CURSOR_PROCESS: native process did not exit successfully: " + jsondoc.Text(jsondoc.Get(source, "process"))}
	}
	if terminal == nil {
		return nil, &blockedError{message: "CURSOR_RESULT: native terminal result is missing"}
	}
	selection, err := cursorCheckSelection(request, jsondoc.Get(source, "native_selection"))
	if err != nil {
		return nil, err
	}
	if !jsondoc.ValuesEqual(selection, jsondoc.Get(source, "selection")) {
		return nil, &blockedError{message: "CURSOR_BINDING: native selection differs from source"}
	}
	return map[string]any{"identity": identity, "native_store": store, "selection": selection, "native_request": terminal["request_id"], "native_result": terminal, "usage_evidence": terminal["usage"]}, nil
}
