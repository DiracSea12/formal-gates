package harness

// Claude's print command owns the session, permissions and persistent history.
// This adapter records its native stream and process exit, then uses the same
// observer for live completion and recovery; it never replays a prompt.

import (
	"bufio"
	"bytes"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"

	"formal-gates/internal/atomicfile"
	"formal-gates/internal/engine/vcs"
	"formal-gates/internal/engine/workflow"
	"formal-gates/internal/host"
	"formal-gates/internal/jsondoc"
)

var claudeNative = nativeImplementation{
	nativePaths: claudePaths,
	configRoot:  claudeConfigRoot,
	options: []nativeOptionRule{
		{name: "fast_mode", words: []string{"on", "off"}},
		{name: "autoCompactWindow", words: []string{"auto"}, numbers: &nativeOptionRange{claudeAutoCompactMin, claudeAutoCompactMax}},
	},
	execute:         claudeExecute,
	observe:         claudeObserve,
	continuation:    claudeContinuationEvidence,
	verifyStart:     claudeVerifyStart,
	readTurn:        claudeReadTurn,
	toolTurn:        claudeToolTurn,
	interactionSpec: claudeInteractionSpec,
	readCalls:       streamNativeCalls,
	observeChild:    claudeChildObservation,
	recordedMessage: recordedMessageFact,
	recordEvidence:  claudeEvidenceRecord,
	executionUsage:  claudeExecutionUsage,
}

var claudeConfigRoot = nativeSetting{name: "claudeConfigRoot", variable: "CLAUDE_CONFIG_DIR", directory: ".claude"}

var claudePaths = nativePaths{provider: "claude", program: claudeProgram, settings: []nativeSetting{claudeConfigRoot}, bind: claudeBind}

// claudeBundleCandidates names the editor-extension install forms in probe
// order: the current layout's native binary under every editor root, then
// the earlier layout's cli.js (a node script, not a direct executable).
func claudeBundleCandidates() []string {
	binary := "claude"
	if runtime.GOOS == "windows" {
		binary += ".exe"
	}
	candidates := []string{}
	for _, leaf := range []string{filepath.Join("native-binary", binary), filepath.Join("claude-code", "cli.js")} {
		for _, root := range nativeEditorExtensionRoots() {
			candidates = append(candidates, filepath.Join(root, "anthropic.claude-code-*", "resources", leaf))
		}
	}
	return candidates
}

func claudeProgram(native map[string]string) (nativeFound, error) {
	executable := native["claudeExecutable"]
	var extensions, bundles []string
	if executable == "claude" {
		extensions = claudeBundleCandidates()
		bundles = extensions
		// The Windows app and its private CLI cache cannot attach a print
		// invocation to the desktop session.
		if runtime.GOOS == "windows" {
			if root := os.Getenv("ProgramFiles"); root != "" {
				bundles = append(bundles, filepath.Join(root, "WindowsApps", "Claude_*", "app", "Claude.exe"))
			}
			if root := os.Getenv("APPDATA"); root != "" {
				bundles = append(bundles, filepath.Join(root, "Claude", "claude-code", "*", "*", "claude.exe"))
			}
		}
	}
	path, executableSource, err := nativeStandaloneCLI(executable, nativeBundleMatch(bundles))
	script := ""
	if err != nil {
		// The extension bundle is another install form: the native binary
		// launches directly; a cli.js hit runs under node as the script
		// operand.
		for _, pattern := range extensions {
			candidate, source, ok := nativeFixedLaunch(pattern)
			if !ok {
				continue
			}
			if strings.HasSuffix(candidate, ".js") {
				node, _, nodeErr := nativeExecutablePath("node")
				if nodeErr != nil {
					continue
				}
				path, script, executableSource, err = node, candidate, "PATH", nil
			} else {
				path, executableSource, err = candidate, source, nil
			}
			break
		}
	}
	if err == host.ErrNativeProgramRecognized {
		return nil, &blockedError{message: "CLAUDE_DESKTOP_EXECUTION_UNAVAILABLE: Claude Desktop does not expose its session and permissions to non-interactive print mode", programRecognized: true}
	}
	if err != nil {
		return nil, &blockedError{message: "CLAUDE_UNAVAILABLE: claude is not on PATH"}
	}
	found := nativeFound{"claudeExecutable": {resolveNativePath(path), executableSource}}
	if script != "" {
		found["claudeScript"] = nativeOrigin{script, "bundle"}
	}
	return found, nil
}

func claudeBind(native map[string]string, binding map[string]any) error {
	// Claude resolves its default configuration from the bound user home.
	if vcs.SamePath(filepath.Join(native["claudeHome"], claudeConfigRoot.directory), native[claudeConfigRoot.name]) {
		jsondoc.Object(binding["environment"])[claudeConfigRoot.variable] = ""
	}
	return nil
}

func claudeCheckSelection(request any, selection map[string]any) error {
	model, _ := selection["model"].(string)
	if model == "" {
		return &blockedError{message: "CLAUDE_CONFIG: native selected model is missing"}
	}
	if !host.ClaudeModelMatches(claudeRequestedModel(request), model) {
		return &blockedError{message: "CLAUDE_CONFIG: model selection was not applied"}
	}
	if err := claudeCheckEffort(request, selection["reasoning_effort"]); err != nil {
		return err
	}
	if requestOption(request, "autoCompactWindow") != "" {
		state := jsondoc.Get(selection, "auto_compact_state")
		window, err := strconv.ParseFloat(jsondoc.Text(jsondoc.Get(state, "effective_window")), 64)
		if err != nil || window <= 0 || nativeSelectionString(jsondoc.Get(state, "source")) == "" {
			return &blockedError{message: "CLAUDE_CONFIG: native auto-compaction state is missing"}
		}
	}
	return nil
}

func claudeCheckEffort(request, applied any) error {
	if effort := claudeRequestedEffort(request); effort != "" && !jsondoc.ValuesEqual(applied, effort) {
		return &blockedError{message: "CLAUDE_CONFIG: effort selection was not applied"}
	}
	return nil
}

func claudeAppliedEffort(settings any) string {
	return nativeSelectionString(jsondoc.Get(jsondoc.Get(settings, "applied"), "effort"))
}

var claudeStream = streamAdapter{provider: "claude", prefix: "CLAUDE", capture: claudePaths.capture, probe: claudeProbe, selectionOptions: claudeSelectionOptions, arguments: claudeArguments, selection: claudeSelection, checkSelection: claudeCheckSelection, checkResult: claudeCheckResult, prepareInput: claudePrepareInput, hooks: claudeStreamHooks, interaction: claudeHoldPermission, afterTerminal: claudeCompletedLifecycle, readFrames: claudeReadFrames}

func claudeSelection(request, event any) map[string]any {
	if requestOption(request, "autoCompactWindow") != "" && jsondoc.Get(event, "type") == "autocompact_state" {
		return map[string]any{"auto_compact_state": jsondoc.Get(event, "value")}
	}
	selection := streamSelection(request, event)
	if claudeRequestedEffort(request) != "" {
		response := jsondoc.Get(event, "response")
		if jsondoc.Get(event, "type") == "control_response" && jsondoc.Get(response, "subtype") == "success" && jsondoc.Get(response, "request_id") == nativeSettingsControl {
			return map[string]any{"reasoning_effort": claudeAppliedEffort(jsondoc.Get(response, "response"))}
		}
		if selection["reasoning_effort"] == nil {
			delete(selection, "reasoning_effort")
		}
	}
	return selection
}

// Claude accepts an auto-compact window of "auto" or tokens in this range.
const claudeAutoCompactMin, claudeAutoCompactMax = 100000, 1000000

func claudeCheckFastMode(request, response any) error {
	mode := requestOption(request, "fast_mode")
	if mode == "" {
		return nil
	}
	state := nativeSelectionString(jsondoc.Get(response, "fast_mode_state"))
	if mode == "off" && state == "off" || mode == "on" && (state == "on" || state == "cooldown") {
		return nil
	}
	return &blockedError{message: fmt.Sprintf("CLAUDE_CONFIG: fast mode %s was not applied (state=%s, reason=%s)", mode, state, nativeSelectionString(jsondoc.Get(response, "fast_mode_disabled_reason")))}
}

func claudeSelectionOptions(launch map[string]any, workspace, directory string, environment map[string]string) (host.SelectionCatalogue, error) {
	catalogue := host.SelectionCatalogue{Source: "Claude SDK initialize and get_settings"}
	client, err := nativeSelectionControl(launch, workspace, directory, environment, "--safe-mode")
	if err != nil {
		return catalogue, err
	}
	defer client.close()
	initialized, err := nativeControlRequest(client, "initialize")
	if err != nil {
		return catalogue, err
	}
	settings, err := nativeControlRequest(client, nativeSettingsControl)
	if err != nil {
		return catalogue, err
	}
	effective := jsondoc.Get(settings, "effective")
	applied := jsondoc.Get(settings, "applied")
	catalogue.Current = host.ModelSelection{Model: nativeSelectionString(jsondoc.Get(applied, "model")), Effort: claudeAppliedEffort(settings)}
	if catalogue.Current.Model == "" {
		catalogue.Current.Model = nativeSelectionString(jsondoc.Get(effective, "model"))
	}
	if catalogue.Current.Effort == "" {
		catalogue.Current.Effort = nativeSelectionString(jsondoc.Get(effective, "effortLevel"))
	}
	modelValue := func(entry any) string {
		value := nativeSelectionString(jsondoc.Get(entry, "resolvedModel"))
		if value == "" {
			value = nativeSelectionString(jsondoc.Get(entry, "value"))
		}
		return value
	}
	entries := jsondoc.List(jsondoc.Get(initialized, "models"))
	for _, entry := range entries {
		value := modelValue(entry)
		if catalogue.Current.Model == "" && jsondoc.Get(entry, "value") == "default" {
			catalogue.Current.Model = value
		}
		if jsondoc.Get(entry, "value") == catalogue.Current.Model {
			catalogue.Current.Model = value
		}
	}
	seen := map[string]bool{}
	for _, entry := range entries {
		value := modelValue(entry)
		if seen[value] {
			continue
		}
		seen[value] = true
		option := host.ModelOption{Value: value, Label: nativeSelectionString(jsondoc.Get(entry, "displayName"))}
		if jsondoc.Get(entry, "supportsFastMode") == true {
			mode := "off"
			if jsondoc.Get(effective, "fastMode") == true {
				mode = "on"
			}
			option.Options = []host.SelectionOption{{ID: "fast_mode", Label: "速度", Kind: "select", Current: mode, Choices: []host.SelectionOptionValue{{Value: "off", Label: "标准"}, {Value: "on", Label: "快速"}}}}
			if value == catalogue.Current.Model {
				catalogue.Current.Options = map[string]string{"fast_mode": mode}
				catalogue.Default.Options = map[string]string{"fast_mode": mode}
			}
		}

		option.Efforts = jsondoc.Strings(jsondoc.Get(entry, "supportedEffortLevels"), "")
		if jsondoc.Get(entry, "supportsEffort") == false {
			option.Efforts = []string{}
		}
		if value == catalogue.Current.Model {
			option.DefaultEffort = catalogue.Current.Effort
		}

		catalogue.Models = append(catalogue.Models, option)
	}
	catalogue.Default.Model = catalogue.Current.Model
	catalogue.Default.Effort = catalogue.Current.Effort
	catalogue.Options = []host.SelectionOption{{ID: "autoCompactWindow", Label: fmt.Sprintf("自动压缩阈值（auto 或 %d–%d）", claudeAutoCompactMin, claudeAutoCompactMax), Kind: "text"}}
	if window := jsondoc.Get(effective, "autoCompactWindow"); window != nil {
		value := jsondoc.Text(window)
		catalogue.Options[0].Current = value
		if catalogue.Current.Options == nil {
			catalogue.Current.Options = map[string]string{}
		}
		if catalogue.Default.Options == nil {
			catalogue.Default.Options = map[string]string{}
		}
		catalogue.Current.Options["autoCompactWindow"] = value
		catalogue.Default.Options["autoCompactWindow"] = value
	}
	return catalogue, nil
}

// claudeExecute runs after the common execution checked the request's options.
func claudeExecute(request any, directory string, probe bool, services ExecutionServices) (map[string]any, error) {
	adapter := claudeStream
	continuation, err := claudeContinuationBinding(request)
	if err != nil {
		return nil, err
	}
	if continuation != nil {
		adapter.interaction = claudeResumeInteraction(request, continuation)
	}
	if !probe && claudeExecutionID(request) != "" && services.TurnBoundary != nil {
		live := &claudeLiveTurns{journal: claudeTurnJournal{request: request}, services: services, untracked: adapter.interaction}
		adapter.prepareInput, adapter.interaction, adapter.continueTurn = live.prepare, live.receive, live.continueTurn
	}
	if !probe && requestOption(request, "fast_mode") != "" {
		if err := claudePrecheckFastMode(request, directory); err != nil {
			return nil, err
		}
	}
	return streamExecute(adapter, request, directory, probe, services)
}

// claudePrecheckFastMode asks Claude whether the requested speed is available
// before the run spends a model call on it.
func claudePrecheckFastMode(request any, directory string) error {
	binding, err := nativeExecutionBinding(request, claudePaths.capture)
	if err != nil {
		return err
	}
	args := []string{"--safe-mode", "--fast-mode", requestOption(request, "fast_mode")}
	if model := claudeRequestedModel(request); model != "" {
		args = append(args, "--model", model)
	}
	client, err := nativeSelectionControl(jsondoc.Object(jsondoc.Get(binding, "launch")), nativeSelectionString(jsondoc.Get(request, "workspace")), directory, nativeBindingEnvironment(binding), args...)
	if err != nil {
		return err
	}
	defer client.close()
	initialized, err := nativeControlRequest(client, "initialize")
	if err != nil {
		return err
	}
	return claudeCheckFastMode(request, initialized)
}

func claudeObserve(directory string, services ExecutionServices) (map[string]any, error) {
	return streamObserve(claudeStream, directory, services)
}

func claudeProbe(launch map[string]any, workspace string, environment map[string]string) (map[string]any, error) {
	executable, _ := jsondoc.Get(launch, "executable").(string)
	command := nativeCommand(nativeArgv(launch, "--version"), workspace, environment)
	version, err := command.Output()
	if err != nil {
		return nil, err
	}
	return map[string]any{"provider": "claude", "executable": executable, "version": strings.TrimSpace(string(version)), "capabilities": map[string]any{"source": "cli-version", "selection_observed": false}, "selection": map[string]any{}, "model_calls": 0}, nil
}

// claudeWriteCheckPlugin writes the session plugin that carries the write check.
// --settings stays free for the user's own launcher.
func claudeWriteCheckPlugin(directory string) (string, error) {
	hooks, err := nativeWriteSettings(directory)
	if err != nil {
		return "", err
	}
	plugin := filepath.Join(directory, "write-check")
	manifest := map[string]any{"name": "formal-gates-write-check", "version": "1.0.0", "description": "Checks this execution's writes"}
	if err := writeAtomicJSON(filepath.Join(plugin, ".claude-plugin", "plugin.json"), manifest); err != nil {
		return "", err
	}
	return plugin, writeAtomicJSON(filepath.Join(plugin, "hooks", "hooks.json"), json.RawMessage(hooks))
}

func claudeArguments(request any, directory string, launch map[string]any, workspace string, environment map[string]string, _ string) ([]string, string, error) {
	argv := nativeArgv(launch, "-p", "--input-format", "stream-json", "--output-format", "stream-json", "--verbose", "--include-hook-events", "--permission-prompt-tool", "stdio")
	continuation, err := claudeContinuationBinding(request)
	if err != nil {
		return nil, "", err
	}
	if continuation != nil {
		argv = append(argv, "--resume="+continuation.Session)
	}
	servers, err := nativeToolConfiguration(directory, map[string]any{"alwaysLoad": true})
	if err != nil {
		return nil, "", err
	}
	config := filepath.Join(directory, "mcp-config.json")
	if err := writeAtomicJSON(config, servers); err != nil {
		return nil, "", err
	}
	argv = append(argv, nativeToolArguments(request)...)
	argv = append(argv, "--strict-mcp-config", "--mcp-config", config)
	if nativeCommands(request) && jsondoc.Get(request, "engine") != nil {
		plugin, err := claudeWriteCheckPlugin(directory)
		if err != nil {
			return nil, "", err
		}
		argv = append(argv, "--plugin-dir", plugin)
	}
	if model := claudeRequestedModel(request); model != "" {
		argv = append(argv, "--model", model)
	}
	if effort := claudeRequestedEffort(request); effort != "" {
		argv = append(argv, "--effort", effort)
	}
	if mode := requestOption(request, "fast_mode"); mode != "" {
		argv = append(argv, "--fast-mode", mode)
	}
	if window := requestOption(request, "autoCompactWindow"); window != "" {
		argv = append(argv, "--autocompact", window)
	}
	if _, frozen := environment["CLAUDE_CONFIG_DIR"]; !frozen {
		return nil, "", &blockedError{message: "CLAUDE_CONFIG: frozen native paths required"}
	}
	environment["FORMAL_GATES_CLAUDE_RUNNER"] = "1"
	return argv, workspace, nil
}

func claudeEvidenceRecord(operation workflow.ExecutionOperation, record NativeEvidenceRecord, hostProcess int) (map[string]any, error) {
	ref := operation.Ref
	path := filepath.Join(operation.Directory, "native-events.jsonl")
	source := operation.Directory + "/native-events.jsonl"
	if record.Read != "" {
		switch record.Read {
		case "events":
		case "start-failed":
			path = filepath.Join(operation.Directory, "native-observation-start.json")
			source = operation.Directory + "/native-observation-start.json"
		default:
			return nil, fmt.Errorf("select original events or start-failed evidence")
		}
		body, err := atomicfile.ReadFile(path)
		if errors.Is(err, os.ErrNotExist) {
			return map[string]any{"source": source}, nil
		}
		if err != nil {
			return nil, err
		}
		if record.Read == "events" {
			body = host.CompleteTranscriptPrefix(body)
			return map[string]any{"source": source, "text": string(body), "offset": len(body)}, nil
		}
		return map[string]any{"source": source, "text": string(body)}, nil
	}
	if len(record.Event) != 0 {
		offset, err := appendClaudeEvent(path, operation.Reference, record.Event, *record.Offset, hostProcess)
		return map[string]any{"source": source, "offset": offset}, err
	}
	var body bytes.Buffer
	if record.Events != nil {
		if len(record.Events) == 0 {
			return nil, fmt.Errorf("native event snapshot has no original events")
		}
		var known host.Invocation
		if len(operation.Reference.Payload) != 0 {
			var err error
			known, err = host.ReadChildInvocation(host.Claude, operation.Reference.Payload)
			if err != nil {
				return nil, err
			}
		}
		child := known.Session
		for _, raw := range record.Events {
			entry, err := host.DecodeClaudeEvent(raw, child)
			if err != nil {
				return nil, err
			}
			child = entry.Event.AgentID
			if err := json.Compact(&body, raw); err != nil {
				return nil, err
			}
			body.WriteByte('\n')
		}
	} else {
		var original nativeEventRecord
		if err := json.Unmarshal(record.Observation, &original); err != nil {
			return nil, err
		}
		hash := strings.TrimPrefix(original.EventID, ref.ExecutionID+":sha256:")
		digest, err := hex.DecodeString(hash)
		if err != nil || len(digest) != 32 || !strings.HasPrefix(original.EventID, ref.ExecutionID+":sha256:") || original.Ref != ref || original.RequestDigest != operation.RequestDigest {
			return nil, fmt.Errorf("native observation differs from its original execution event")
		}
		if _, err := decodeClaudeNativeEvent(operation, original.Native); err != nil {
			return nil, err
		}

		if original.Kind == workflow.ExecutionStartFailed {
			hash = "start"
		}
		path = filepath.Join(operation.Directory, "native-observation-"+hash+".json")
		if original.Kind == workflow.ExecutionStopAccepted && original.StopDelivery != 0 {
			if original.ControlRequestID != operation.ControlRequestID || original.StopDelivery != operation.StopDelivery {
				return nil, fmt.Errorf("native stop source differs from its original delivery")
			}
			path = stopEvidencePath(operation.Directory, original.StopDelivery)
		}
		if !vcs.SamePath(original.Source, path) {
			return nil, fmt.Errorf("native observation source differs from its original execution event")
		}
		source = original.Source
		if err := json.Compact(&body, record.Observation); err != nil {
			return nil, err
		}
		body.WriteByte('\n')
	}
	previous, err := atomicfile.ReadFile(path)
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return nil, err
	}
	if err == nil {
		if record.Events == nil {
			if !hostEvidenceEqual(json.RawMessage(previous), record.Observation) {
				return nil, fmt.Errorf("native observation changes its original event")
			}
			return map[string]any{"source": source}, nil
		}
		var rows [][]byte
		if len(bytes.TrimSpace(previous)) != 0 {
			rows = bytes.Split(bytes.TrimSpace(previous), []byte{'\n'})
		}
		if len(rows) > len(record.Events) {
			return nil, fmt.Errorf("native event snapshot omits original events")
		}
		for i, row := range rows {
			if !hostEvidenceEqual(json.RawMessage(row), record.Events[i]) {
				return nil, fmt.Errorf("native event snapshot changes original events")
			}
		}
		if len(rows) == len(record.Events) {
			return map[string]any{"source": source}, nil
		}
	}
	return map[string]any{"source": source}, atomicfile.Publish(path, body.Bytes(), 0600, false)
}

// appendClaudeEvent extends the existing original log under its evidence
// window. A retry of the same position can recover its original receipt.
// The child's first event also records the host process that runs it.
func appendClaudeEvent(path string, reference workflow.NativeHandle, raw json.RawMessage, offset int64, hostProcess int) (int64, error) {
	var child host.Invocation
	if len(reference.Payload) != 0 {
		var err error
		child, err = host.ReadChildInvocation(host.Claude, reference.Payload)
		if err != nil {
			return 0, err
		}
	}
	var line bytes.Buffer
	if err := json.Compact(&line, raw); err != nil {
		return 0, err
	}
	line.WriteByte('\n')
	end := offset + int64(line.Len())
	file, err := os.OpenFile(path, os.O_RDWR, 0600)
	if errors.Is(err, os.ErrNotExist) && offset == 0 {
		if _, err := host.DecodeClaudeEvent(raw, child.Session); err != nil {
			return 0, err
		}
		if err := recordHostProcess(filepath.Dir(path), hostProcess); err != nil {
			return 0, err
		}
		return end, atomicfile.Publish(path, line.Bytes(), 0600, true)
	}
	if err != nil {
		return 0, err
	}
	defer file.Close()
	info, err := file.Stat()
	if err != nil {
		return 0, err
	}
	size := info.Size()
	if offset > size {
		return 0, fmt.Errorf("native event skips its original evidence prefix")
	}
	if offset != 0 {
		var delimiter [1]byte
		if _, err := file.ReadAt(delimiter[:], offset-1); err != nil || delimiter[0] != '\n' {
			return 0, fmt.Errorf("native event offset is not an original line boundary")
		}
		if child.Session == "" {
			first, err := bufio.NewReader(file).ReadBytes('\n')
			if err != nil {
				return 0, err
			}
			entry, err := host.DecodeClaudeEvent(first, "")
			if err != nil {
				return 0, err
			}
			child.Session = entry.Event.AgentID
		}
	}
	if _, err := host.DecodeClaudeEvent(raw, child.Session); err != nil {
		return 0, err
	}
	if offset < size {
		previous, err := bufio.NewReader(io.NewSectionReader(file, offset, size-offset)).ReadBytes('\n')
		switch {
		case err == nil && hostEvidenceEqual(json.RawMessage(previous), raw):
			return offset + int64(len(previous)), nil
		case errors.Is(err, io.EOF) && bytes.HasPrefix(line.Bytes(), previous):
			// Complete a matching partial final record at its original offset.
		case err == nil || errors.Is(err, io.EOF):
			return 0, fmt.Errorf("native event changes its original evidence")
		default:
			return 0, err
		}
	}
	if _, err := file.WriteAt(line.Bytes(), offset); err != nil {
		return 0, err
	}
	return end, atomicfile.Sync(file)
}
