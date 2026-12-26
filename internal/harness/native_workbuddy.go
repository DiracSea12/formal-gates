package harness

import (
	"bufio"
	"errors"
	"fmt"
	"io"
	"maps"
	"os"
	"path/filepath"
	"runtime"
	"strings"

	"formal-gates/internal/host"
	"formal-gates/internal/jsondoc"
)

var workbuddyNative = nativeImplementation{
	nativePaths: workbuddyPaths,
	configRoot:  workbuddyConfigRoot,
	options: []nativeOptionRule{
		{name: "permission_mode", words: workbuddyPermissionModes},
		{name: "context_window", numbers: &workbuddyTokenCount},
		{name: "autoCompactWindow", numbers: &workbuddyTokenCount},
	},
	execute:         workbuddyExecute,
	observe:         workbuddyObserve,
	verifySource:    workbuddyVerifySource,
	cleanup:         workbuddyInvocationCleanup,
	continuation:    workbuddyContinuationEvidence,
	verifyStart:     workbuddyVerifyStart,
	readTurn:        workbuddyReadTurn,
	toolTurn:        workbuddyToolTurn,
	controllerInput: &nativeControllerToolInput{hookField: workbuddyHookRequestField, bind: workbuddyCommandToolCall},
	interactionSpec: workbuddyInteractionSpec,
	readCalls:       streamNativeCalls,
	usageSource:     workbuddyUsageSource,
}

var workbuddyStream = streamAdapter{provider: "workbuddy", prefix: "WORKBUDDY", capture: workbuddyPaths.capture, probe: workbuddyProbe, selectionOptions: workbuddySelectionOptions, arguments: workbuddyCheckedArguments, selection: workbuddySelection, checkSelection: workbuddyCheckSelection, prepareInput: workbuddyPrepareInput, hooks: workbuddyStreamHooks, interaction: workbuddyHoldInteraction, readFrames: workbuddyReadFrames, checkResult: workbuddyCheckResult, checkMessage: workbuddyCheckMessage, afterTerminal: func(initial, _, event map[string]any) bool { return workbuddyRepeatedInit(initial, event) }, usageTranscript: workbuddyUsageTranscript}

func workbuddySelectionOptions(launch map[string]any, workspace, directory string, environment map[string]string) (host.SelectionCatalogue, error) {
	catalogue := host.SelectionCatalogue{Source: "WorkBuddy initialize and get_available_models"}
	help, err := workbuddyHelp(launch, workspace, environment)
	if err != nil {
		return catalogue, err
	}
	runtimeLaunch, err := workbuddyRuntimeLaunch(launch, directory)
	if err != nil {
		return catalogue, err
	}
	client, err := nativeSelectionControl(runtimeLaunch, workspace, directory, environment, "--mcp-config", `{"mcpServers":{}}`, "--settings", `{"disableAllHooks":true}`)
	if err != nil {
		return catalogue, err
	}
	defer client.close()
	initialized, err := nativeControlRequest(client, "initialize")
	if err != nil {
		return catalogue, err
	}
	models, err := nativeControlRequest(client, "get_available_models")
	if err != nil {
		return catalogue, err
	}
	catalogue.Current.Model = nativeSelectionString(jsondoc.Get(initialized, "currentModelId"))
	catalogue.Default.Model = catalogue.Current.Model
	for _, entry := range jsondoc.List(jsondoc.Get(models, "rawModels")) {
		option := host.ModelOption{Value: nativeSelectionString(jsondoc.Get(entry, "id")), Label: nativeSelectionString(jsondoc.Get(entry, "name"))}
		reasoning := jsondoc.Get(entry, "reasoning")
		effort := nativeSelectionString(jsondoc.Get(reasoning, "defaultEffort"))
		if effort == "" {
			effort = nativeSelectionString(jsondoc.Get(reasoning, "effort"))
		}
		if option.Value == catalogue.Current.Model {
			catalogue.Default.Effort = effort
		}

		option.Efforts = jsondoc.Strings(jsondoc.Get(reasoning, "supportedEfforts"), "")
		if option.Efforts == nil && jsondoc.Get(entry, "supportsReasoning") == true {
			option.Efforts = workbuddyCLIEfforts(help)
		}
		if jsondoc.Get(entry, "supportsReasoning") == false {
			option.Efforts = []string{}
		}
		option.DefaultEffort = effort

		catalogue.Models = append(catalogue.Models, option)
	}
	workbuddyContextOptions(&catalogue, models)
	permission := host.SelectionOption{ID: "permission_mode", Label: "原生审批模式", Kind: "select"}
	for _, mode := range workbuddyPermissionModes {
		permission.Choices = append(permission.Choices, host.SelectionOptionValue{Value: mode, Label: mode})
	}
	catalogue.Options = append(catalogue.Options, permission)
	current, err := workbuddyCompressionCurrent(runtimeLaunch, workspace, environment)
	if err != nil {
		return catalogue, err
	}
	for i := range catalogue.Options {
		if catalogue.Options[i].ID == "autoCompactWindow" {
			catalogue.Options[i].Current = current
			break
		}
	}
	if current != "" {
		if catalogue.Current.Options == nil {
			catalogue.Current.Options = map[string]string{}
		}
		catalogue.Current.Options["autoCompactWindow"] = current
	}
	return catalogue, nil
}

// WorkBuddy's native selector uses the CLI effort choices when the selected
// reasoning model does not publish a narrower supportedEfforts list.
func workbuddyCLIEfforts(help string) []string {
	for _, line := range strings.Split(help, "\n") {
		if !strings.Contains(line, "--effort ") {
			continue
		}
		_, choices, ok := strings.Cut(line, "(")
		if !ok {
			continue
		}
		choices, _, ok = strings.Cut(choices, ")")
		if !ok {
			continue
		}
		out := []string{}
		for _, effort := range strings.Split(choices, ",") {
			out = append(out, strings.TrimSpace(effort))
		}
		return out
	}
	return nil
}

// workbuddyConfigRoot is the desktop's configuration, where its conversations
// are stored. The standalone CLI keeps its own.
var workbuddyConfigRoot = nativeSetting{name: "workbuddyConfigRoot", variable: "WORKBUDDY_CONFIG_DIR", directory: ".workbuddy"}

var workbuddyPaths = nativePaths{
	provider: "workbuddy", program: workbuddyProgram, locate: workbuddyLocate, bind: workbuddyBind,
	settings: []nativeSetting{
		{name: "workbuddyCLIConfigRoot", variable: "CODEBUDDY_CONFIG_DIR"},
		{name: "workbuddyProductConfig", variable: "ACC_PRODUCT_CONFIG_PATH", optional: true},
	},
}

const workbuddyDesktopUnavailable = "WORKBUDDY_DESKTOP_EXECUTION_UNAVAILABLE: WorkBuddy Desktop is installed, but its public interface does not expose the session and permission binding required by this plugin"

func workbuddyDesktopInstalled() bool {
	if nativeInstalledExecutable("WorkBuddy", "WorkBuddy.exe") != "" {
		return true
	}
	if runtime.GOOS == "darwin" {
		bundle := filepath.Join("Applications", "WorkBuddy.app", "Contents", "MacOS", "WorkBuddy")
		if nativeRegularFile(filepath.Join("/", bundle)) {
			return true
		}
		if home, err := os.UserHomeDir(); err == nil && nativeRegularFile(filepath.Join(home, bundle)) {
			return true
		}
	}
	path, _, err := nativeExecutablePath("WorkBuddy")
	return err == nil && workbuddyDesktopFromPath(filepath.Dir(resolveNativePath(path)))
}

func workbuddyDesktopFromPath(directory string) bool {
	resources := filepath.Join(directory, "resources")
	if runtime.GOOS == "darwin" {
		resources = filepath.Join(directory, "..", "Resources")
	}
	return nativeRegularFile(filepath.Join(resources, "app.asar")) ||
		nativeRegularFile(filepath.Join(resources, "app.asar.unpacked", "cli", "bin", "codebuddy"))
}

func workbuddyDesktopCommand(path string) bool {
	path = strings.TrimSuffix(strings.ToLower(filepath.ToSlash(path)), ".exe")
	return filepath.Base(path) == "workbuddy" || strings.HasSuffix(path, "/app.asar.unpacked/cli/bin/codebuddy")
}

func workbuddyExecutablePath(executable string, desktopInstalled func() bool) (string, string, error) {
	path, source, err := nativeCLIOnly(executable, workbuddyDesktopCommand, desktopInstalled, "codebuddy", "cbc")
	if err == host.ErrNativeProgramRecognized {
		return "", "", &blockedError{message: workbuddyDesktopUnavailable, programRecognized: true}
	}
	if err != nil {
		return "", "", &blockedError{message: "WORKBUDDY_UNAVAILABLE: configured native CLI is unavailable"}
	}
	return path, source, nil
}

func workbuddyProgram(native map[string]string) (nativeFound, error) {
	path, source, err := workbuddyExecutablePath(native["workbuddyExecutable"], workbuddyDesktopInstalled)
	if err != nil {
		return nil, err
	}
	return nativeFound{"workbuddyExecutable": {resolveNativePath(path), source}}, nil
}

// workbuddyLocate follows CODEBUDDY_CONFIG_DIR even under a chosen home, as
// the CLI does, and takes the product configuration cached in that directory.
func workbuddyLocate(native map[string]string, _ bool) (nativeFound, error) {
	root := nativeOrigin{native["workbuddyCLIConfigRoot"], "workbuddyCLIConfigRoot"}
	if root.value == "" {
		root = nativeOrigin{os.Getenv("CODEBUDDY_CONFIG_DIR"), "CODEBUDDY_CONFIG_DIR"}
	}
	if strings.TrimSpace(root.value) == "" {
		root = nativeOrigin{filepath.Join(native["workbuddyHome"], ".codebuddy"), "workbuddyHome"}
	}
	root.value = resolveNativePath(root.value)
	found := nativeFound{"workbuddyCLIConfigRoot": root}
	product := nativeOrigin{native["workbuddyProductConfig"], "configured"}
	if product.value == "" {
		product = nativeOrigin{os.Getenv("ACC_PRODUCT_CONFIG_PATH"), "ACC_PRODUCT_CONFIG_PATH"}
	}
	if cached := filepath.Join(root.value, "cache", "acc-product-config-v3.json"); product.value == "" && nativeRegularFile(cached) {
		product = nativeOrigin{cached, "workbuddyCLIConfigRoot"}
	}
	if product.value != "" {
		found["workbuddyProductConfig"] = nativeOrigin{resolveNativePath(product.value), product.source}
	}
	return found, nil
}

func workbuddyBind(native map[string]string, binding map[string]any) error {
	if workbuddyDesktopCommand(resolveNativePath(native["workbuddyExecutable"])) {
		return &blockedError{message: workbuddyDesktopUnavailable}
	}
	if info, err := os.Stat(native["workbuddyHome"]); err != nil || !info.IsDir() {
		return &blockedError{message: "WORKBUDDY_CONFIG: native home unavailable"}
	}
	if product := native["workbuddyProductConfig"]; product != "" && !nativeRegularFile(product) {
		return &blockedError{message: "WORKBUDDY_CONFIG: configured native product configuration unavailable"}
	}
	// The desktop's configuration directory must not reach the standalone CLI.
	jsondoc.Object(binding["environment"])[workbuddyConfigRoot.variable] = ""
	return nil
}

// Package-owned scripts are resolved by the admitted runtime executing the
// request; captured launch facts retain the host's original CLI and archive.
func workbuddyRuntimeLaunch(launch map[string]any, directory string) (map[string]any, error) {
	if archive, _ := launch["archive"].(string); archive == "" {
		return launch, nil
	}
	root, err := nativePackageRoot(directory)
	if err != nil {
		return nil, err
	}
	runtimeLaunch := maps.Clone(launch)
	runtimeLaunch["script"] = filepath.Join(root, "internal", "harness", "native_workbuddy.mjs")
	return runtimeLaunch, nil
}

func workbuddyProbe(launch map[string]any, workspace string, environment map[string]string) (map[string]any, error) {
	if _, err := workbuddyHelp(launch, workspace, environment); err != nil {
		return nil, err
	}
	return map[string]any{"provider": "workbuddy", "executable": nativeArgv(launch)[0], "capabilities": map[string]any{"source": "native-cli-help", "selection_observed": false}, "selection": map[string]any{}, "model_calls": 0}, nil
}

func workbuddyVerifySource(directory string, source any, services ExecutionServices) (*nativeSubmission, error) {
	if err := workbuddyVerifyOptionEvidence(directory); err != nil {
		return nil, err
	}
	observed, submission, err := streamSubmission(workbuddyStream, directory, services)
	if err != nil {
		return nil, err
	}
	if !jsondoc.ValuesEqual(source, observed) {
		return nil, &blockedError{message: "WORKBUDDY_BINDING: receipt differs from original native evidence"}
	}
	return submission, nil
}
func workbuddyExecute(request any, directory string, probe bool, services ExecutionServices) (source map[string]any, resultErr error) {
	adapter := workbuddyStream
	continuation, err := workbuddyContinuationBinding(request)
	if err != nil {
		return nil, err
	}
	if !probe && workbuddyExecutionID(request) != "" && services.TurnBoundary != nil {
		live := workbuddyLiveTurns{services: services}
		adapter.prepareInput = live.prepare
		adapter.interaction = live.receive
		adapter.continueTurn = live.continueTurn
		adapter.checkMessage = nil
	} else if continuation.Session != "" {
		check := workbuddyResumeFrames(request, continuation)
		adapter.interaction = func(client *nativeClient, frame any) error {
			if err := check(frame); err != nil {
				return err
			}
			return workbuddyHoldInteraction(client, frame)
		}
	}
	if !probe {
		defer func() {
			if err := workbuddyInvocationCleanup(directory); err != nil {
				source, resultErr = nil, errors.Join(resultErr, err)
			}
		}()
	}
	return streamExecute(adapter, request, directory, probe, services)
}

func workbuddyObserve(directory string, services ExecutionServices) (map[string]any, error) {
	if err := workbuddyVerifyOptionEvidence(directory); err != nil {
		return nil, err
	}
	return streamObserve(workbuddyStream, directory, services)
}

// workbuddyCheckedArguments requires the print interface before a turn starts.
func workbuddyCheckedArguments(request any, directory string, launch map[string]any, workspace string, environment map[string]string, prompt string) ([]string, string, error) {
	argv, cwd, err := workbuddyArguments(request, directory, launch, workspace, environment, prompt)
	if err == nil {
		_, err = workbuddyHelp(launch, workspace, environment)
	}
	return argv, cwd, err
}

func workbuddyArguments(request any, directory string, launch map[string]any, workspace string, environment map[string]string, prompt string) ([]string, string, error) {
	runtimeLaunch, err := workbuddyRuntimeLaunch(launch, directory)
	if err != nil {
		return nil, "", err
	}
	effort, _ := jsondoc.Get(request, "reasoning_effort").(string)
	continuation, err := workbuddyContinuationBinding(request)
	if err != nil {
		return nil, "", err
	}
	model := nativeSelectionString(jsondoc.Get(request, "model"))
	identity, sessionFlag := continuation.Session, "--resume"
	if identity == "" {
		identity, err = host.NewSessionID()
		if err != nil {
			return nil, "", err
		}
		sessionFlag = "--session-id"
	} else {
		if err := continuation.verifyRecord(request); err != nil {
			return nil, "", err
		}
		model = continuation.Model
	}
	// The native store includes cwd in its filename; a short session-owned cwd
	// keeps isolated workspaces usable. The issued material names the business workspace.
	cwd := filepath.Join(os.TempDir(), "formal-gates-workbuddy", identity)
	if continuation.Session != "" {
		if !workbuddyResumeWorkspace(continuation.NativeWorkspace) {
			return nil, "", &blockedError{message: "WORKBUDDY_BINDING: original native work directory is outside the runtime's temporary root"}
		}
		cwd = continuation.NativeWorkspace
	}
	servers, err := nativeToolConfiguration(directory, map[string]any{"alwaysLoad": true})
	if err != nil {
		return nil, "", err
	}
	config, err := jsondoc.CanonicalBody(servers)
	if err != nil {
		return nil, "", err
	}
	configPath := filepath.Join(directory, "mcp.json")
	if err := os.WriteFile(configPath, config, 0600); err != nil {
		return nil, "", err
	}
	argv := nativeArgv(runtimeLaunch, "--print", "--verbose", "--output-format", "stream-json", "--input-format", "stream-json")
	argv = append(argv, nativeToolArguments(request, "AskUserForStructuredInput")...)
	hookSettings := `{"disableAllHooks":true}`
	if nativeCommands(request) && jsondoc.Get(request, "engine") != nil {
		hookSettings, err = nativeWriteSettings(directory)
		if err != nil {
			return nil, "", err
		}
	}
	argv = append(argv, "--strict-mcp-config", "--mcp-config", configPath, "--setting-sources", "", "--settings", hookSettings, "--permission-mode", workbuddyPermissionMode(request))
	if model != "" {
		argv = append(argv, "--model", model)
	}
	if effort != "" {
		argv = append(argv, "--effort", effort)
	}
	argv = append(argv, sessionFlag, identity)
	if err := os.MkdirAll(filepath.Dir(cwd), 0700); err != nil {
		return nil, "", err
	}
	if err := os.Mkdir(cwd, 0700); err != nil {
		return nil, "", fmt.Errorf("WORKBUDDY_BINDING: open original native work directory: %w", err)
	}
	if err := writeAtomicJSON(filepath.Join(directory, "native-source.json"), map[string]any{"sessionId": "", "workspace": workspace, "nativeWorkspace": cwd, "selection": map[string]any{}}); err != nil {
		if cleanupErr := workbuddyCleanup(cwd); cleanupErr != nil {
			return nil, "", errors.Join(err, cleanupErr)
		}
		return nil, "", err
	}
	return argv, cwd, nil
}
func workbuddyResumeWorkspace(path string) bool {
	return filepath.IsAbs(path) && resolveNativePath(filepath.Dir(path)) == resolveNativePath(filepath.Join(os.TempDir(), "formal-gates-workbuddy"))
}
func workbuddyCleanup(path string) error {
	if workbuddyResumeWorkspace(path) {
		return os.RemoveAll(path)
	}
	return nil
}
func workbuddyCheckSelection(request any, selection map[string]any) error {
	for _, key := range []string{"model", "reasoning_effort"} {
		requested, _ := jsondoc.Get(request, key).(string)
		observed, _ := selection[key].(string)
		if requested != "" && observed != "" && requested != observed {
			return &blockedError{message: "WORKBUDDY_CONFIG: native " + key + " differs from requested selection"}
		}
	}
	if requested := requestOption(request, "permission_mode"); requested != "" && selection["permission_mode"] != requested {
		return &blockedError{message: "WORKBUDDY_CONFIG: native permission mode differs from requested selection"}
	}
	return nil
}

func workbuddySelection(request, event any) map[string]any {
	selection := streamSelection(request, event)
	if selection != nil && requestOption(request, "permission_mode") != "" {
		selection["permission_mode"] = jsondoc.Get(event, "permissionMode")
	}
	return selection
}
func workbuddyCheckResult(request, result any) error {
	if jsondoc.Get(result, "subtype") != "success" || jsondoc.Text(jsondoc.Get(result, "uuid")) == "" {
		return &blockedError{message: "WORKBUDDY_RESULT: successful native result UUID required"}
	}
	continuation, err := workbuddyContinuationBinding(request)
	if err != nil {
		return err
	}
	if continuation.Session != "" && (!continuation.matchesRequest(request, result) || jsondoc.Get(result, "uuid") == continuation.PreviousResult) {
		return &blockedError{message: "WORKBUDDY_RESULT: terminal result does not identify the new continuation input"}
	}
	return nil
}

func workbuddyRepeatedInit(initial, message map[string]any) bool {
	if message["type"] != "system" || message["subtype"] != "init" {
		return false
	}
	first, repeated := maps.Clone(initial), maps.Clone(message)
	delete(first, "__timestamp")
	delete(repeated, "__timestamp")
	return jsondoc.ValuesEqual(first, repeated)
}

func workbuddyCheckMessage(message any) error {
	if jsondoc.Get(message, "type") != "assistant" {
		return nil
	}
	content := jsondoc.List(jsondoc.Get(jsondoc.Get(message, "message"), "content"))
	if len(content) != 1 || jsondoc.Get(content[0], "type") != "text" {
		return nil
	}
	text, _ := jsondoc.Get(content[0], "text").(string)
	if text == "Authentication required. Please use /login command to sign in to your account" || text == "Authentication failed. Please use /login command to sign in to your account" {
		return &blockedError{message: "WORKBUDDY_AUTH: " + text}
	}
	return nil
}

func workbuddyInvocationCleanup(directory string) error {
	source, err := readJSONFile(filepath.Join(directory, "native-source.json"))
	if os.IsNotExist(err) {
		return nil
	}
	if err != nil {
		return err
	}
	request, err := readJSONFile(filepath.Join(directory, "native-request.json"))
	if err != nil && !os.IsNotExist(err) {
		return err
	}
	// The runner releases cwd before its supervisor records a successful exit.
	// Rereading that job can never remove the same session's later workspace.
	if jsondoc.Get(request, "engine") != nil {
		exit, err := readJSONFile(filepath.Join(directory, "exit.json"))
		if err == nil && jsondoc.ValuesEqual(jsondoc.Get(exit, "exit_code"), 0) {
			return nil
		}
	}
	return workbuddyCleanup(jsondoc.Text(jsondoc.Get(source, "nativeWorkspace")))
}

// The print UUID is the SDK item ID. The original session's usage keeps the
// cache classification that the print AssistantMessage does not carry.
func workbuddyUsageTranscript(directory string, request map[string]any, identity string, assistantIDs []string) (string, error) {
	path := filepath.Join(directory, "native-usage.json")
	if source, err := readJSONFile(filepath.Join(directory, "source.json")); err == nil {
		if jsondoc.Get(source, "identity") != identity {
			return "", fmt.Errorf("WorkBuddy published usage differs from its original session")
		}
		if _, err := verifyNativeSourceFiles(directory, source, "workbuddy"); err != nil {
			return "", err
		}
		if reason, _ := jsondoc.Get(jsondoc.Get(source, "usage_evidence"), "unavailableReason").(string); jsondoc.Get(source, "transcript") == nil && reason != "" {
			return "", fmt.Errorf("%s", reason)
		}
		if jsondoc.Get(source, "transcript") != path {
			return "", fmt.Errorf("WorkBuddy published usage differs from its original session")
		}
		return path, nil
	} else if !os.IsNotExist(err) {
		return "", err
	}
	journal, err := readWorkbuddyTurnJournal(directory, request, false)
	if err != nil && !os.IsNotExist(err) {
		return "", err
	}
	if err == nil && journal.current() != nil {
		if journal.session != identity {
			return "", fmt.Errorf("WorkBuddy usage differs from its original session")
		}
		projected, err := journal.usage()
		if err != nil {
			return "", err
		}
		return path, writeAtomicJSON(path, projected)
	}
	continuation, err := workbuddyContinuationBinding(request)
	if err != nil {
		return "", err
	}
	if continuation.Session != "" {
		assistantIDs, err = workbuddyAssistantIDs(directory, request, identity, continuation)
		if err != nil {
			return "", err
		}
	}
	record, err := workbuddySessionRecord(request, identity)
	if err != nil {
		return "", err
	}
	if record == "" {
		return "", fmt.Errorf("workbuddy native usage record unavailable")
	}
	file, err := os.Open(record)
	if err != nil {
		return "", err
	}
	defer file.Close()
	wanted := map[string]bool{}
	for _, id := range assistantIDs {
		if id == "" {
			return "", fmt.Errorf("workbuddy assistant UUID unavailable")
		}
		wanted[id] = false
	}
	projected := []any{}
	reader := bufio.NewReaderSize(file, 64*1024)
	for {
		line, readErr := readNativeLine(reader)
		if line != "" {
			raw, err := jsondoc.Decode([]byte(line))
			if err != nil {
				return "", err
			}
			item := jsondoc.Object(raw)
			id := jsondoc.Text(item["id"])
			if _, selected := wanted[id]; selected {
				data := jsondoc.Object(item["providerData"])
				if usage, ok := data["usage"].(map[string]any); ok {
					wanted[id] = true
					values := map[string]any{"usage": workbuddyUsageFields(usage)}
					if raw, ok := data["rawUsage"].(map[string]any); ok {
						values["rawUsage"] = workbuddyUsageFields(raw)
					}
					projected = append(projected, map[string]any{"id": id, "session_id": identity, "providerData": values})
				}
			}
		}
		if readErr != nil {
			if readErr != io.EOF {
				return "", readErr
			}
			break
		}
	}
	for _, found := range wanted {
		if !found {
			return "", fmt.Errorf("workbuddy assistant UUID absent from native usage record")
		}
	}
	if err := writeAtomicJSON(path, projected); err != nil {
		return "", err
	}
	return path, nil
}

func workbuddyUsageSource(directory, identity string, request any) (string, error) {
	continuation, err := workbuddyContinuationBinding(request)
	if err != nil {
		return "", err
	}
	if continuation.Session != "" {
		return workbuddyUsageTranscript(directory, jsondoc.Object(request), identity, nil)
	}
	ids, err := workbuddyAssistantIDs(directory, request, identity, continuation)
	if err != nil {
		return "", err
	}
	return workbuddyUsageTranscript(directory, jsondoc.Object(request), identity, ids)
}

func workbuddyAssistantIDs(directory string, request any, identity string, continuation workbuddyContinuation) ([]string, error) {
	var ids []string
	err := forEachNativeEvent(directory, func(event any) error {
		if streamSubagent(event) {
			return nil
		}
		if session := nativeSelectionString(jsondoc.Get(event, "session_id")); session != "" && session != identity {
			return fmt.Errorf("WorkBuddy usage stream contains another session")
		}
		if jsondoc.Get(event, "type") == "assistant" && (continuation.Session == "" || continuation.matchesRequest(request, event)) {
			ids = append(ids, nativeSelectionString(jsondoc.Get(event, "uuid")))
		}
		return nil
	})
	return ids, err
}

func workbuddyUsageFields(value map[string]any) map[string]any {
	result := nativePickParams(value, "inputTokens", "outputTokens", "prompt_tokens", "cache_read_input_tokens", "cacheReadInputTokens", "cache_creation_input_tokens", "cacheCreationInputTokens", "prompt_cache_hit_tokens", "prompt_cache_miss_tokens", "prompt_cache_write_tokens")
	for _, key := range []string{"inputTokensDetails", "prompt_tokens_details"} {
		if details, present := value[key]; present {
			if items, ok := details.([]any); ok {
				filtered := []any{}
				for _, item := range items {
					filtered = append(filtered, nativePickParams(jsondoc.Object(item), "cached_tokens"))
				}
				result[key] = filtered
			} else if item, ok := details.(map[string]any); ok {
				result[key] = nativePickParams(item, "cached_tokens")
			} else {
				result[key] = details
			}
		}
	}
	return result
}

// workbuddyHelp returns the CLI's own help after checking that it offers the
// print interface every turn and model query uses.
func workbuddyHelp(launch map[string]any, workspace string, environment map[string]string) (string, error) {
	output, err := nativeCommand(nativeArgv(launch, "--help"), workspace, environment).Output()
	if err != nil {
		return "", fmt.Errorf("WORKBUDDY_CAPABILITY: native CLI cannot start: %w", err)
	}
	help := string(output)
	for _, capability := range []string{"--session-id", "stream-json", "--mcp-config", "--tools", "--permission-mode"} {
		if !strings.Contains(help, capability) {
			return "", &blockedError{message: "WORKBUDDY_CAPABILITY: native CLI lacks " + capability}
		}
	}
	return help, nil
}
