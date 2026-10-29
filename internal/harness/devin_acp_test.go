package harness

// Devin's ACP execute sequence over the scripted fake peer: the new-session
// turn through RunNative (the narrow command itself), the probe path, the
// held host-permission answer, the catalogue subprocess, the resume
// unavailability classification and supervised cancellation. The peer
// machinery is platform-neutral; the peerExecutable launcher differs per
// platform only.

import (
	"bytes"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"formal-gates/internal/engine/testkit"
	"formal-gates/internal/host"
)

const devinTestPrompt = "Review the requirement."

var devinTestSchema = `{"properties": {"findings": {"type": "array"}, "status": {"type": "string"}}, "required": ["status", "summary"], "type": "object"}`

var devinTestAnswer = map[string]any{"status": "PASS", "summary": "observed", "findings": []any{}, "check_reviews": map[string]any{}}

const devinTestAnswerJSON = `{"check_reviews":{},"findings":[],"status":"PASS","summary":"observed"}`

// devinScenario wires one execute run: a scripted peer bound as the devin
// executable (the peer itself asserts the argv is exactly ["acp"]), a
// workspace, an evidence directory, and the canonical native-request.json
// bytes on disk.
type devinScenario struct {
	request   map[string]any
	directory string
	workspace string
	echoPath  string
}

// stepsFor builds the script once the scenario's resolved workspace and
// evidence directory are known. The customize hook mutates the request map
// before it is serialised.
func newDevinScenario(t *testing.T, stepsFor func(workspace, directory string) []peerStep, customize func(request map[string]any)) *devinScenario {
	t.Helper()
	// Account fixtures use isolated configuration roots and never inherit
	// the developer's credential environment or files.
	t.Setenv("DEVIN_API_KEY", "")
	configRoot := t.TempDir()
	t.Setenv("AppData", configRoot)
	t.Setenv("XDG_CONFIG_HOME", configRoot)
	t.Setenv("HOME", configRoot)
	workspace := resolveNativePath(t.TempDir())
	directory := resolveNativePath(t.TempDir())
	steps := stepsFor(workspace, directory)
	for i := range steps {
		steps[i].SemanticJob = directory
		for j := range steps[i].Files {
			steps[i].Files[j].Path = filepath.Join(directory, steps[i].Files[j].Path)
		}
	}
	script := peerScript{Args: []string{"acp"}, Workspace: workspace, Steps: steps}
	executable, echoPath := startPeer(t, script)
	proof, err := fileProofOf(executable)
	if err != nil {
		t.Fatal(err)
	}
	request := map[string]any{
		"provider": "devin",
		"binding": map[string]any{"provider": "devin",
			"launch": map[string]any{"executable": executable},
			"files":  map[string]any{executable: proof}},
		"workspace":        workspace,
		"read_only":        true,
		"identity":         "",
		"model":            "",
		"reasoning_effort": "",
		"prompt":           devinTestPrompt,
		"schema":           decodeTestJSON(t, devinTestSchema),
	}
	if customize != nil {
		customize(request)
	}
	if request["probe"] != true {
		script.MCPJob = directory
		var err error
		script.MCPCommand, err = os.Executable()
		if err != nil {
			t.Fatal(err)
		}
		devinPeerServers(t, &script, directory, script.MCPCommand)
	}
	script.Workspace = textOf(request["workspace"])
	script.Echo = echoPath
	if err := writeAtomicJSON(filepath.Join(filepath.Dir(echoPath), "peer.json"), script); err != nil {
		t.Fatal(err)
	}
	if err := writeAtomicJSON(filepath.Join(directory, "native-request.json"), request); err != nil {
		t.Fatal(err)
	}
	return &devinScenario{request: request, directory: directory, workspace: workspace, echoPath: echoPath}
}

func devinPeerServers(t *testing.T, script *peerScript, directory, command string) {
	t.Helper()
	digest, err := CanonicalDigest(resolveNativePath(directory))
	if err != nil {
		t.Fatal(err)
	}
	server := map[string]any{"name": "formal-gates-" + digest, "command": command,
		"args": []any{"harness", "native-tools", directory}, "env": []any{}, "isolation": "session"}
	for i := range script.Steps {
		step := &script.Steps[i]
		if step.On == `"method":"session/new"` || step.On == `"method":"session/load"` {
			if params, ok := step.Params.(map[string]any); ok {
				params["mcpServers"] = []any{server}
			}
		}
	}
}

// devinSuccessSteps is the happy ACP sequence: capability handshake,
// session/new with the issued business cwd and the inherited host mode, and
// one session/update notification before the completed prompt result. The
// prompt's frame id is the client's deterministic counter: initialize=1,
// session/new=2, session/prompt=3.
func devinSuccessSteps(t *testing.T) func(workspace, directory string) []peerStep {
	return func(workspace, directory string) []peerStep {
		return []peerStep{
			{On: `"method":"initialize"`,
				Params: map[string]any{"protocolVersion": 1, "clientCapabilities": map[string]any{}},
				Send:   `{"id":"@ID@","result":{"protocolVersion":1,"authMethods":[{"id":"devin-browser","name":"Log in with browser","description":"Sign in via your browser"}],"agentCapabilities":{"loadSession":true,"promptCapabilities":{"image":true}}}}`},
			{On: `"method":"session/new"`,
				Params: map[string]any{"cwd": workspace, "mcpServers": []any{}},
				Send: `{"id":"@ID@","result":{"sessionId":"d-1","modes":{"currentModeId":"accept-edits","availableModes":[{"id":"accept-edits"},{"id":"ask"},{"id":"plan"}]},` +
					`"configOptions":[{"id":"model","currentValue":"test-model"},{"id":"reasoning_effort","currentValue":"high"}]}}`},
			{On: `"method":"session/prompt"`,
				Semantics: devinTestAnswer,
				Params:    map[string]any{"sessionId": "d-1", "prompt": []any{map[string]any{"type": "text", "text": devinTestPrompt}}},
				Send: `{"method":"session/update","params":{"sessionId":"d-1","update":{"sessionUpdate":"agent_message_chunk","content":{"type":"text","text":"working"}}}}` + "\n" +
					`{"id":"@ID@","result":{"stopReason":"end_turn","usage":{"totalTokens":15,"inputTokens":12,"outputTokens":3}}}`},
		}
	}
}

func devinFrameByID(t *testing.T, echo string, id any) map[string]any {
	t.Helper()
	for _, line := range strings.Split(strings.TrimSpace(echo), "\n") {
		frame, err := decodeNativeJSON([]byte(line))
		if err != nil {
			continue
		}
		if valuesEqual(getOf(frame, "id"), id) {
			return objectOrEmpty(frame)
		}
	}
	t.Fatalf("no frame for id %v in echo:\n%s", id, echo)
	return nil
}

// TestDevinRunNativeSuccessTurn runs the whole narrow command: the canonical
// stdout receipt, identity/source/answer files, the events transcript the
// received hook accumulated, and the outbound frame sequence - including what
// is absent (session/close, session/resume are never sent to this host).
func TestDevinRunNativeSuccessTurn(t *testing.T) {
	scenario := newDevinScenario(t, devinSuccessSteps(t), nil)
	var errout bytes.Buffer
	code := 0
	stdout := captureNativeStdout(t, func() { code = RunNative(scenario.directory, &errout) })
	if code != 0 {
		t.Fatalf("code = %d, stderr = %q", code, errout.String())
	}
	if errout.Len() != 0 {
		t.Fatalf("stderr = %q", errout.String())
	}
	if cwd := readTestFile(t, scenario.echoPath+".cwd"); resolveNativePath(cwd) != scenario.workspace {
		t.Fatalf("native startup changed business workspace: %s", cwd)
	}
	if !strings.HasSuffix(stdout, "\n") || strings.Count(stdout, "\n") != 1 {
		t.Fatalf("stdout = %q", stdout)
	}
	value := decodeTestJSON(t, stdout)
	if textOf(getOf(value, "provider")) != "devin" || textOf(getOf(value, "identity")) != "d-1" {
		t.Fatalf("receipt = %v", value)
	}
	if !valuesEqual(getOf(value, "selection"), map[string]any{"model": "test-model", "reasoning_effort": "high"}) {
		t.Fatalf("selection = %v", getOf(value, "selection"))
	}
	result := objectOrEmpty(getOf(value, "native_result"))
	if textOf(result["stopReason"]) != "end_turn" {
		t.Fatalf("native_result = %v", result)
	}
	usage := listOf(getOf(value, "usage_evidence"))
	if len(usage) != 1 || !valuesEqual(getOf(usage[0], "usage"), map[string]any{"totalTokens": 15, "inputTokens": 12, "outputTokens": 3}) {
		t.Fatalf("usage_evidence = %v", usage)
	}
	if !valuesEqual(getOf(value, "files"), proofsOf(t, scenario.directory,
		append(append([]string{}, nativeSourceFiles...), nativeToolCallsFile, nativeToolContextFile))) {
		t.Fatalf("files = %v", getOf(value, "files"))
	}

	// identity.json binds the observed session to its own acknowledgement.
	identityRecord, err := readJSONFile(filepath.Join(scenario.directory, "identity.json"))
	if err != nil {
		t.Fatal(err)
	}
	if !valuesEqual(identityRecord, map[string]any{
		"identity":  "d-1",
		"workspace": scenario.workspace,
		"selection": map[string]any{"model": "test-model", "reasoning_effort": "high"},
		"acknowledgement": map[string]any{
			"sessionId": "d-1",
			"modes":     map[string]any{"currentModeId": "accept-edits", "availableModes": []any{map[string]any{"id": "accept-edits"}, map[string]any{"id": "ask"}, map[string]any{"id": "plan"}}},
			"configOptions": []any{
				map[string]any{"id": "model", "currentValue": "test-model"},
				map[string]any{"id": "reasoning_effort", "currentValue": "high"},
			},
		},
	}) {
		t.Fatalf("identity.json = %v", identityRecord)
	}
	// native-source.json binds the issued workspace and final selection.
	sourceRecord, err := readJSONFile(filepath.Join(scenario.directory, "native-source.json"))
	if err != nil {
		t.Fatal(err)
	}
	if !valuesEqual(sourceRecord, map[string]any{
		"sessionId": "d-1", "workspace": scenario.workspace,
		"selection": map[string]any{"model": "test-model", "reasoning_effort": "high"},
	}) {
		t.Fatalf("native-source.json = %v", sourceRecord)
	}
	// source.json is the stdout receipt verbatim.
	receiptRecord, err := readJSONFile(filepath.Join(scenario.directory, "source.json"))
	if err != nil {
		t.Fatal(err)
	}
	if !valuesEqual(receiptRecord, value) {
		t.Fatalf("source.json = %v, stdout = %v", receiptRecord, value)
	}
	if body := readTestFileBytes(t, filepath.Join(scenario.directory, "answer.json")); string(body) != devinTestAnswerJSON {
		t.Fatalf("answer.json = %s", body)
	}
	// The transcript is the raw inbound traffic: the session/update
	// notification and the terminal result frame both landed verbatim.
	events := readTestFile(t, filepath.Join(scenario.directory, "native-events.jsonl"))
	if !strings.Contains(events, `"sessionUpdate":"agent_message_chunk"`) {
		t.Fatalf("events missing the update notification:\n%s", events)
	}
	if !strings.Contains(events, `"stopReason":"end_turn"`) {
		t.Fatalf("events missing the terminal frame:\n%s", events)
	}
	// The outbound sequence: initialize, session/new,
	// session/prompt. session/close and
	// session/resume never leave this client.
	echo := readTestFile(t, scenario.echoPath)
	for _, want := range []string{
		`"method":"initialize"`,
		`"method":"session/new"`,
		`"method":"session/prompt"`,
	} {
		if !strings.Contains(echo, want) {
			t.Fatalf("echo missing %s:\n%s", want, echo)
		}
	}
	for _, absent := range []string{`"method":"session/set_mode"`, `"method":"session/close"`, `"method":"session/resume"`, `"method":"session/set_config_option"`} {
		if strings.Contains(echo, absent) {
			t.Fatalf("echo must not contain %s:\n%s", absent, echo)
		}
	}
	newFrame := devinFrameByID(t, echo, 2)
	if !strings.Contains(textOf(getOf(newFrame, "method")), "session/new") {
		t.Fatalf("frame 2 = %v", newFrame)
	}
	// No interaction ran: the status log is either absent or an empty list.
	if _, statErr := os.Stat(filepath.Join(scenario.directory, "interaction-status.json")); statErr == nil {
		if records, err := readJSONFile(filepath.Join(scenario.directory, "interaction-status.json")); err != nil || len(listOf(records)) != 0 {
			t.Fatalf("interaction-status must be empty: %v", records)
		}
	}
}

func TestDevinSessionModeIsIndependentOfWorkspacePolicy(t *testing.T) {
	for _, readOnly := range []bool{true, false} {
		for _, resumed := range []bool{false, true} {
			for _, mode := range []string{"", "plan"} {
				policy, entry, selection := "writable", "new", "inherited"
				if readOnly {
					policy = "read-only"
				}
				if resumed {
					entry = "load"
				}
				if mode != "" {
					selection = mode
				}
				name := policy + "/" + entry + "/" + selection
				t.Run(name, func(t *testing.T) {
					stepsFor := func(workspace, directory string) []peerStep {
						steps := devinSuccessSteps(t)(workspace, directory)
						if resumed {
							steps[1].On = `"method":"session/load"`
							steps[1].Params.(map[string]any)["sessionId"] = "d-1"
						}
						if mode != "" {
							steps = append(steps[:2], peerStep{On: `"method":"session/set_mode"`,
								Params: map[string]any{"sessionId": "d-1", "modeId": mode},
								Send:   `{"id":"@ID@","result":{}}`}, steps[2])
						}
						return steps
					}
					scenario := newDevinScenario(t, stepsFor, func(request map[string]any) {
						request["read_only"] = readOnly
						if resumed {
							request["identity"] = "d-1"
						}
						if mode != "" {
							request["permission_mode"] = mode
						}
					})
					if _, err := devinExecute(scenario.request, scenario.directory, false); err != nil {
						t.Fatalf("%v\n%s", err, readTestFile(t, filepath.Join(scenario.directory, "host.stderr")))
					}
					echo := readTestFile(t, scenario.echoPath)
					if mode == "" && strings.Contains(echo, `"method":"session/set_mode"`) {
						t.Fatalf("workspace policy changed the inherited session mode:\n%s", echo)
					}
					if mode != "" {
						frame := devinFrameByID(t, echo, 3)
						if getOf(frame, "method") != "session/set_mode" || getOf(getOf(frame, "params"), "modeId") != mode {
							t.Fatalf("explicit host mode changed: %v", frame)
						}
					}
					if answer := readTestFile(t, filepath.Join(scenario.directory, "answer.json")); answer != devinTestAnswerJSON {
						t.Fatalf("semantic tool submission changed: %s", answer)
					}
				})
			}
		}
	}
}

// The probe answers with the handshake's own report: executable, host
// capabilities and the session's advertised selection; no prompt, no mode
// change, no turn evidence.
func TestDevinRunNativeProbePath(t *testing.T) {
	stepsFor := func(workspace, directory string) []peerStep {
		return []peerStep{
			{On: `"method":"initialize"`,
				Params: map[string]any{"protocolVersion": 1, "clientCapabilities": map[string]any{}},
				Send:   `{"id":"@ID@","result":{"protocolVersion":1,"agentCapabilities":{"loadSession":true}}}`},
			{On: `"method":"session/new"`,
				Params: map[string]any{"cwd": workspace, "mcpServers": []any{}},
				Send:   `{"id":"@ID@","result":{"sessionId":"d-9","configOptions":[{"id":"model","currentValue":"probe-model"}]}}`},
		}
	}
	scenario := newDevinScenario(t, stepsFor, func(request map[string]any) {
		request["probe"] = true
	})
	var errout bytes.Buffer
	code := 0
	stdout := captureNativeStdout(t, func() { code = RunNative(scenario.directory, &errout) })
	if code != 0 {
		t.Fatalf("code = %d, stderr = %q", code, errout.String())
	}
	value := decodeTestJSON(t, stdout)
	if textOf(getOf(value, "model_calls")) != "0" || textOf(getOf(value, "provider")) != "devin" {
		t.Fatalf("report = %v", value)
	}
	if !valuesEqual(getOf(value, "selection"), map[string]any{"model": "probe-model"}) {
		t.Fatalf("selection = %v", getOf(value, "selection"))
	}
	if !valuesEqual(getOf(value, "capabilities"), map[string]any{"loadSession": true}) {
		t.Fatalf("capabilities = %v", getOf(value, "capabilities"))
	}
	executable := textOf(getOf(getOf(getOf(scenario.request, "binding"), "launch"), "executable"))
	if textOf(getOf(value, "executable")) != resolveNativePath(executable) {
		t.Fatalf("executable = %v", getOf(value, "executable"))
	}
	echo := readTestFile(t, scenario.echoPath)
	for _, absent := range []string{`"method":"session/prompt"`, `"method":"session/set_mode"`, `"method":"session/close"`} {
		if strings.Contains(echo, absent) {
			t.Fatalf("a probe must not send %s:\n%s", absent, echo)
		}
	}
	for _, name := range []string{"source.json", "native-source.json", "answer.json"} {
		if _, err := os.Stat(filepath.Join(scenario.directory, name)); !os.IsNotExist(err) {
			t.Fatalf("a probe must not land %s", name)
		}
	}
	if cwd := readTestFile(t, scenario.echoPath+".cwd"); resolveNativePath(cwd) != scenario.workspace {
		t.Fatalf("probe startup cwd = %s", cwd)
	}
}

func TestDevinConcurrentCallsShareBusinessWorkspace(t *testing.T) {
	first := newDevinScenario(t, devinSuccessSteps(t), nil)
	second := newDevinScenario(t, func(_, directory string) []peerStep {
		return devinSuccessSteps(t)(first.workspace, directory)
	}, func(request map[string]any) { request["workspace"] = first.workspace })
	scenarios := []*devinScenario{first, second}
	for i, scenario := range scenarios {
		path := filepath.Join(filepath.Dir(scenario.echoPath), "peer.json")
		var script peerScript
		if err := json.Unmarshal(readTestFileBytes(t, path), &script); err != nil {
			t.Fatal(err)
		}
		answer := objectOrEmpty(decodeTestJSON(t, devinTestAnswerJSON))
		answer["summary"] = strconv.Itoa(i)
		script.Steps[2].Semantics = answer
		if err := writeAtomicJSON(path, script); err != nil {
			t.Fatal(err)
		}
	}
	type result struct {
		index  int
		source map[string]any
		err    error
	}
	results := make(chan result, len(scenarios))
	for i, scenario := range scenarios {
		go func() {
			source, err := devinExecute(scenario.request, scenario.directory, false)
			results <- result{i, source, err}
		}()
	}
	serverNames := map[string]bool{}
	completed := make([]result, 0, len(scenarios))
	for range scenarios {
		completed = append(completed, <-results)
	}
	for _, got := range completed {
		if got.err != nil {
			t.Fatal(got.err)
		}
		scenario := scenarios[got.index]
		answer, err := readJSONFile(filepath.Join(scenario.directory, "answer.json"))
		if err != nil || getOf(answer, "summary") != strconv.Itoa(got.index) {
			t.Fatalf("callback returned another invocation's answer: %v, %v", answer, err)
		}
		original, err := readJSONFile(filepath.Join(scenario.directory, "native-request.json"))
		if err != nil || !valuesEqual(original, scenario.request) {
			t.Fatalf("issued request changed: %v, %v", original, err)
		}
		if cwd := readTestFile(t, scenario.echoPath+".cwd"); resolveNativePath(cwd) != first.workspace {
			t.Fatalf("startup changed business workspace: %s", cwd)
		}
		frame := devinFrameByID(t, readTestFile(t, scenario.echoPath), 2)
		server := listOf(getOf(getOf(frame, "params"), "mcpServers"))[0]
		name := textOf(getOf(server, "name"))
		if serverNames[name] || name == "formal-gates" {
			t.Fatalf("invocation server name is shared: %s", name)
		}
		serverNames[name] = true
		source, err := readJSONFile(filepath.Join(scenario.directory, "native-source.json"))
		if err != nil || getOf(source, "workspace") != first.workspace || getOf(got.source, "identity") != "d-1" {
			t.Fatalf("source identity/workspace changed: %v, %v", source, err)
		}
	}
	if _, err := os.Stat(filepath.Join(first.workspace, ".devin")); !os.IsNotExist(err) {
		t.Fatalf("business workspace has native configuration: %v", err)
	}
}

func TestDevinPeerRejectsDifferentCallback(t *testing.T) {
	scenario := newDevinScenario(t, devinSuccessSteps(t), nil)
	path := filepath.Join(filepath.Dir(scenario.echoPath), "peer.json")
	var script peerScript
	if err := json.Unmarshal(readTestFileBytes(t, path), &script); err != nil {
		t.Fatal(err)
	}
	script.MCPJob = t.TempDir()
	if err := writeAtomicJSON(path, script); err != nil {
		t.Fatal(err)
	}
	if _, err := devinExecute(scenario.request, scenario.directory, false); err == nil {
		t.Fatal("peer accepted another invocation's callback")
	}
	if body := readTestFile(t, filepath.Join(scenario.directory, "host.stderr")); !strings.Contains(body, "ACP MCP server differs from issued job") {
		t.Fatalf("callback mismatch was not observed: %s", body)
	}
}

func TestDevinLongInvocationDirectory(t *testing.T) {
	scenario := newDevinScenario(t, devinSuccessSteps(t), nil)
	directory := filepath.Join(scenario.directory, strings.Repeat("a", 90), strings.Repeat("b", 90), strings.Repeat("c", 90))
	if err := os.MkdirAll(directory, 0700); err != nil {
		t.Fatal(err)
	}
	if err := writeAtomicJSON(filepath.Join(directory, "native-request.json"), scenario.request); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(filepath.Dir(scenario.echoPath), "peer.json")
	var script peerScript
	if err := json.Unmarshal(readTestFileBytes(t, path), &script); err != nil {
		t.Fatal(err)
	}
	script.MCPJob = directory
	script.Steps = devinSuccessSteps(t)(scenario.workspace, directory)
	devinPeerServers(t, &script, directory, script.MCPCommand)
	if err := writeAtomicJSON(path, script); err != nil {
		t.Fatal(err)
	}
	if _, err := devinExecute(scenario.request, directory, false); err != nil {
		t.Fatal(err)
	}
	if answer := readTestFile(t, filepath.Join(directory, "answer.json")); answer != devinTestAnswerJSON {
		t.Fatalf("long-path callback answer = %s", answer)
	}
	if cwd := readTestFile(t, scenario.echoPath+".cwd"); resolveNativePath(cwd) != scenario.workspace {
		t.Fatalf("long callback changed business cwd: %s", cwd)
	}
}

// The native host owns account authentication. The child inherits the user's
// account environment and configuration path, and only advertises browser
// login; account credentials must never trigger an authenticate request.
func TestDevinRunNativeInheritsAccount(t *testing.T) {
	for _, source := range []string{"environment", "credentials file"} {
		for _, entry := range []string{"new", "load", "probe"} {
			t.Run(source+"/"+entry, func(t *testing.T) {
				stepsFor := func(workspace, directory string) []peerStep {
					steps := devinSuccessSteps(t)(workspace, directory)
					if entry == "load" {
						steps[1].On = `"method":"session/load"`
						steps[1].Params.(map[string]any)["sessionId"] = "d-1"
					}
					if entry == "probe" {
						steps = steps[:2]
						steps[1].Params.(map[string]any)["mcpServers"] = []any{}
					}
					return append(steps, peerStep{On: `"method":"authenticate"`,
						Send: `{"id":"@ID@","error":{"code":-32602,"message":"Invalid params"}}`})
				}
				scenario := newDevinScenario(t, stepsFor, func(request map[string]any) {
					if entry == "load" {
						request["identity"] = "d-1"
					}
					if entry == "probe" {
						request["probe"] = true
					}
				})
				credentials := ""
				const credentialBody = "windsurf_api_key = \"fixture-account-key\"\n"
				if source == "environment" {
					t.Setenv("DEVIN_API_KEY", "fixture-account-key")
				} else {
					configDir, err := os.UserConfigDir()
					if err != nil {
						t.Fatal(err)
					}
					credentials = filepath.Join(configDir, "devin", "credentials.toml")
					if err := os.MkdirAll(filepath.Dir(credentials), 0o755); err != nil {
						t.Fatal(err)
					}
					if err := os.WriteFile(credentials, []byte(credentialBody), 0o600); err != nil {
						t.Fatal(err)
					}
				}
				scriptPath := filepath.Join(filepath.Dir(scenario.echoPath), "peer.json")
				var script peerScript
				if err := json.Unmarshal(readTestFileBytes(t, scriptPath), &script); err != nil {
					t.Fatal(err)
				}
				script.Environment = map[string]string{}
				for _, key := range []string{"HOME", "AppData", "XDG_CONFIG_HOME", "DEVIN_API_KEY"} {
					script.Environment[key] = os.Getenv(key)
				}
				if err := writeAtomicJSON(scriptPath, script); err != nil {
					t.Fatal(err)
				}

				var errout bytes.Buffer
				code := 0
				stdout := captureNativeStdout(t, func() { code = RunNative(scenario.directory, &errout) })
				if code != 0 || errout.Len() != 0 {
					t.Fatalf("code = %d, stderr = %q", code, errout.String())
				}
				value := decodeTestJSON(t, stdout)
				if getOf(value, "provider") != "devin" || !valuesEqual(getOf(value, "selection"), map[string]any{"model": "test-model", "reasoning_effort": "high"}) {
					t.Fatalf("receipt = %v", value)
				}
				if entry == "probe" {
					if !valuesEqual(getOf(value, "model_calls"), 0) {
						t.Fatalf("probe report = %v", value)
					}
					for _, name := range []string{"source.json", "native-source.json", "answer.json"} {
						if _, err := os.Stat(filepath.Join(scenario.directory, name)); !os.IsNotExist(err) {
							t.Fatalf("a probe must not land %s", name)
						}
					}
				} else {
					if getOf(value, "identity") != "d-1" || getOf(getOf(value, "native_result"), "stopReason") != "end_turn" {
						t.Fatalf("turn receipt = %v", value)
					}
					if source, err := NativeJobSource("devin", scenario.directory); err != nil || !valuesEqual(source, value) {
						t.Fatalf("source differs from receipt: %v, %v", source, err)
					}
					if body := readTestFile(t, filepath.Join(scenario.directory, "answer.json")); body != devinTestAnswerJSON {
						t.Fatalf("answer.json = %s", body)
					}
				}
				echo := readTestFile(t, scenario.echoPath)
				if strings.Contains(echo, `"method":"authenticate"`) {
					t.Fatalf("account inheritance must not send authenticate:\n%s", echo)
				}
				method := "session/new"
				if entry == "load" {
					method = "session/load"
				}
				if frame := devinFrameByID(t, echo, 2); getOf(frame, "method") != method {
					t.Fatalf("frame 2 = %v", frame)
				}
				if credentials != "" && readTestFile(t, credentials) != credentialBody {
					t.Fatal("account credentials changed")
				}
			})
		}
	}
}

// An unavailable inherited account remains the host's own refusal. The
// adapter must neither start a login flow nor fabricate session evidence.
func TestDevinRunNativePreservesAuthenticationError(t *testing.T) {
	stepsFor := func(workspace, directory string) []peerStep {
		steps := devinSuccessSteps(t)(workspace, directory)[:2]
		steps[1].Send = `{"id":"@ID@","error":{"code":-32000,"message":"Authentication required"}}`
		return append(steps, peerStep{On: `"method":"authenticate"`,
			Send: `{"id":"@ID@","error":{"code":-32602,"message":"Invalid params"}}`})
	}
	scenario := newDevinScenario(t, stepsFor, nil)
	t.Setenv("DEVIN_API_KEY", "fixture-account-key")
	var errout bytes.Buffer
	code := 0
	stdout := captureNativeStdout(t, func() { code = RunNative(scenario.directory, &errout) })
	const want = `RuntimeBlocked: DEVIN_NATIVE session/new: {"code":-32000,"message":"Authentication required"}`
	if code != 1 || stdout != "" || errout.String() != want+"\n" || nativeRecordError(t, scenario.directory) != want {
		t.Fatalf("code = %d, stdout = %q, stderr = %q", code, stdout, errout.String())
	}
	for _, name := range []string{"identity.json", "source.json", "native-source.json", "answer.json"} {
		if _, err := os.Stat(filepath.Join(scenario.directory, name)); !os.IsNotExist(err) {
			t.Fatalf("a refused session must not land %s", name)
		}
	}
	if echo := readTestFile(t, scenario.echoPath); strings.Count(echo, "\n") != 2 || strings.Contains(echo, `"method":"authenticate"`) {
		t.Fatalf("a refused session must stop after initialize and session/new:\n%s", echo)
	}
}

// The ordinary ACP turn cannot answer a permission until the original host
// decision arrives. Rejection and cancellation never run the guarded effect.
func TestDevinPermissionWaitsForOriginalHostDecision(t *testing.T) {
	build := func(selection nativeSelection, wantOutcome, wantOption string) func(*testing.T) {
		return func(t *testing.T) {
			options := `[{"optionId":"reject-1","name":"Reject","kind":"reject_once"},{"optionId":"allow-1","name":"Allow once","kind":"allow_once"}]`
			stepsFor := func(workspace, directory string) []peerStep {
				steps := []peerStep{
					{On: `"method":"initialize"`,
						Send: `{"id":"@ID@","result":{"protocolVersion":1,"agentCapabilities":{"loadSession":true}}}`},
					{On: `"method":"session/new"`,
						Send: `{"id":"@ID@","result":{"sessionId":"d-1","modes":{"currentModeId":"accept-edits","availableModes":[{"id":"accept-edits"},{"id":"ask"}]},"configOptions":[{"id":"model","currentValue":"test-model"}]}}`},
					// The reverse request arrives inside the turn; the
					// terminal result only follows a valid outcome reply.
					{On: `"method":"session/prompt"`,
						Send: `{"jsonrpc":"2.0","id":41,"method":"session/request_permission","params":{"sessionId":"d-1","toolCall":{"toolCallId":"call-9"},"options":` + options + `}}`},
					{On: `"outcome":"` + wantOutcome + `"`,
						Semantics: devinTestAnswer,
						Send:      `{"id":3,"result":{"stopReason":"end_turn","usage":{"totalTokens":5}}}`},
				}
				if wantOption == "allow-1" {
					steps[3].Files = []peerFile{{Path: "guarded-effect", Body: "original operation"}}
				}
				return steps
			}
			scenario := newDevinScenario(t, stepsFor, nil)
			done := make(chan error, 1)
			go func() { _, err := devinExecute(scenario.request, scenario.directory, false); done <- err }()
			finished := false
			cleanupNativePermissionPeer(t, scenario.directory, done, &finished)
			var pending map[string]any
			deadline := time.After(10 * time.Second)
			for pending == nil {
				select {
				case err := <-done:
					finished = true
					t.Fatalf("permission turn completed before its host decision: %v; wire=%s", err, readTestFile(t, scenario.echoPath))
				case <-deadline:
					t.Fatal("original permission never became pending")
				case <-time.After(10 * time.Millisecond):
					records, _ := readNativePendings(scenario.directory)
					for _, record := range records {
						if getOf(record, "request_id") == "41" && getOf(record, "status") == "pending" {
							pending = objectOrEmpty(record)
						}
					}
				}
			}
			if !valuesEqual(pending["options"], decodeTestJSON(t, options)) || getOf(pending["toolCall"], "toolCallId") != "call-9" {
				t.Fatalf("original permission identity or options changed: %v", pending)
			}
			if _, err := os.Stat(filepath.Join(scenario.directory, "guarded-effect")); !os.IsNotExist(err) {
				t.Fatal("guarded effect ran before the host answered", err)
			}
			candidate, err := prepareNativeAnswer(nativeHeldQuestion{Directory: scenario.directory, Record: pending}, selection)
			if err != nil {
				t.Fatal(err)
			}
			if err := submitNativeAnswer(candidate, "original-host-test-response"); err != nil {
				t.Fatal(err)
			}
			select {
			case err := <-done:
				finished = true
				if err != nil {
					t.Fatal(err)
				}
			case <-time.After(10 * time.Second):
				t.Fatal("original turn did not consume its host response")
			}
			reply := devinFrameByID(t, readTestFile(t, scenario.echoPath), 41)
			outcome := objectOrEmpty(getOf(getOf(reply, "result"), "outcome"))
			if !valuesEqual(outcome["outcome"], wantOutcome) {
				t.Fatalf("reply outcome = %v, want %s", outcome, wantOutcome)
			}
			if wantOutcome == "selected" && !valuesEqual(outcome["optionId"], wantOption) {
				t.Fatalf("reply optionId = %v", outcome)
			}
			status, err := readJSONFile(filepath.Join(scenario.directory, "interaction-status.json"))
			if err != nil {
				t.Fatal(err)
			}
			if !valuesEqual(status, []any{map[string]any{"request_id": "41", "method": "session/request_permission", "status": "observed"}}) {
				t.Fatalf("interaction-status = %v", status)
			}
			_, effectErr := os.Stat(filepath.Join(scenario.directory, "guarded-effect"))
			if wantOption == "allow-1" && effectErr != nil || wantOption != "allow-1" && !os.IsNotExist(effectErr) {
				t.Fatalf("guarded effect differs from the original host decision: %v", effectErr)
			}
		}
	}
	t.Run("accepted", build(nativeSelection{Choice: 2}, "selected", "allow-1"))
	t.Run("rejected", build(nativeSelection{Choice: 1}, "selected", "reject-1"))
	t.Run("cancelled", build(nativeSelection{Cancel: true}, "cancelled", ""))
}

// A carried identity is attempted through session/load; the host's own
// session_not_found (or an unimplemented load) becomes the typed unavailable
// record, never a fabricated resume.
func TestDevinExecuteResumeUnavailable(t *testing.T) {
	cases := []struct {
		name    string
		errBody string
		code    any
	}{
		{"session not found", `{"code":-32016,"message":"Session not found: d-old"}`, -32016},
		{"load unimplemented", `{"code":-32601,"message":"Method not found"}`, -32601},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			stepsFor := func(workspace, directory string) []peerStep {
				return []peerStep{
					{On: `"method":"initialize"`,
						Send: `{"id":"@ID@","result":{"protocolVersion":1,"agentCapabilities":{"loadSession":true}}}`},
					{On: `"method":"session/load"`,
						Params: map[string]any{"cwd": workspace, "mcpServers": []any{}, "sessionId": "d-old"},
						Send:   `{"id":"@ID@","error":` + tc.errBody + `}`},
				}
			}
			scenario := newDevinScenario(t, stepsFor, func(request map[string]any) {
				request["identity"] = "d-old"
			})
			var errout bytes.Buffer
			code := 0
			stdout := captureNativeStdout(t, func() { code = RunNative(scenario.directory, &errout) })
			if code != 1 || stdout != "" {
				t.Fatalf("code = %d stdout = %q", code, stdout)
			}
			record, rerr := readJSONFile(filepath.Join(scenario.directory, "native-error.json"))
			if rerr != nil {
				t.Fatal(rerr)
			}
			if textOf(getOf(record, "error_kind")) != "SESSION_UNAVAILABLE" ||
				textOf(getOf(record, "identity")) != "d-old" ||
				textOf(getOf(record, "method")) != "session/load" ||
				!valuesEqual(getOf(record, "native_code"), tc.code) {
				t.Fatalf("record = %v", record)
			}
			if !strings.HasPrefix(textOf(getOf(record, "error")), "SessionUnavailable: DEVIN_SESSION_UNAVAILABLE: ") {
				t.Fatalf("error = %v", getOf(record, "error"))
			}
			if _, statErr := os.Stat(filepath.Join(scenario.directory, "identity.json")); !os.IsNotExist(statErr) {
				t.Fatal("a refused load must not land identity.json")
			}
		})
	}
}

// A silent host is a per-message timeout on the request in flight, not a
// guessed session state.
func TestDevinExecuteStartupTimeout(t *testing.T) {
	original := devinStartupTimeout
	// The budget must outlast the peer's scripted initialize round-trip: a
	// shorter one is lost to CI scheduling and times out on initialize
	// instead of the silent session/new request.
	devinStartupTimeout = 2 * time.Second
	t.Cleanup(func() { devinStartupTimeout = original })
	stepsFor := func(workspace, directory string) []peerStep {
		return []peerStep{
			{On: `"method":"initialize"`, Send: `{"id":"@ID@","result":{"protocolVersion":1,"agentCapabilities":{"loadSession":true}}}`},
		}
	}
	scenario := newDevinScenario(t, stepsFor, nil)
	var errout bytes.Buffer
	code := 0
	captureNativeStdout(t, func() { code = RunNative(scenario.directory, &errout) })
	if code != 1 {
		t.Fatalf("code = %d", code)
	}
	if got := nativeRecordError(t, scenario.directory); got != "RuntimeBlocked: DEVIN_NATIVE_TIMEOUT: session/new" {
		t.Fatalf("error = %q", got)
	}
}

// The catalogue is the CLI's own models list output; a failing command is an
// honest empty catalogue whose source names the observed reason.
func TestDevinSelectionCatalogue(t *testing.T) {
	run := func(t *testing.T, script peerScript) map[string]any {
		t.Helper()
		workspace := resolveNativePath(t.TempDir())
		directory := resolveNativePath(t.TempDir())
		script.Workspace = workspace
		executable, _ := startPeer(t, script)
		proof, err := fileProofOf(executable)
		if err != nil {
			t.Fatal(err)
		}
		request := map[string]any{
			"provider":          "devin",
			"binding":           map[string]any{"provider": "devin", "launch": map[string]any{"executable": executable}, "files": map[string]any{executable: proof}},
			"workspace":         workspace,
			"read_only":         true,
			"probe":             true,
			"selection_options": true,
		}
		result, err := devinExecute(request, directory, true)
		if err != nil {
			t.Fatal(err)
		}
		return result
	}
	t.Run("models reported", func(t *testing.T) {
		catalogue := `{"families":[` +
			`{"family_uid":"swe","family_label":"SWE","variants":[{"model_uid":"swe-2-high","label":"SWE 2 High","max_context_tokens":262000,"max_output_tokens":128000},{"model_uid":"swe-2-medium","label":"SWE 2 Medium"}]},` +
			`{"family_label":"Adaptive","models":[{"model_uid":"adaptive","label":"Adaptive","variants":[{"model_uid":"adaptive","label":"Adaptive"}]}]}` +
			`]}`
		result := run(t, peerScript{
			Args:  []string{"models", "list", "--format", "json"},
			Steps: []peerStep{{Send: catalogue, Close: true}},
		})
		options, ok := result["selection_options"].(host.SelectionCatalogue)
		if !ok {
			t.Fatalf("selection_options = %T", result["selection_options"])
		}
		if len(options.Models) != 3 {
			t.Fatalf("catalogue models = %v", options.Models)
		}
		if options.Models[0].Value != "swe-2-high" || options.Models[0].Label != "SWE 2 High" {
			t.Fatalf("model[0] = %+v", options.Models[0])
		}
		if got := options.Models[0]; got.Family != "swe" || got.FamilyLabel != "SWE" || got.ContextTokens != 262000 || got.OutputTokens != 128000 {
			t.Fatalf("native family and limits lost: %+v", got)
		}
		if options.Source != "devin models list --format json" {
			t.Fatalf("source = %v", options.Source)
		}
	})
	t.Run("command fails", func(t *testing.T) {
		result := run(t, peerScript{
			Args:  []string{"models", "list", "--format", "json"},
			Steps: []peerStep{{Stderr: "authentication required\n", ExitCode: 1}},
		})
		options, _ := result["selection_options"].(host.SelectionCatalogue)
		if len(options.Models) != 0 {
			t.Fatalf("a failed list must report no models: %+v", options)
		}
		if !strings.Contains(options.Source, "authentication required") {
			t.Fatalf("source must name the observed reason: %v", options.Source)
		}
	})
	t.Run("unparseable output", func(t *testing.T) {
		result := run(t, peerScript{
			Args:  []string{"models", "list", "--format", "json"},
			Steps: []peerStep{{Send: "not json", Close: true}},
		})
		options, _ := result["selection_options"].(host.SelectionCatalogue)
		if len(options.Models) != 0 || !strings.Contains(options.Source, "unparseable output") {
			t.Fatalf("catalogue = %+v", options)
		}
	})
}

// The refusal ladder: protocol version, identity binding, config readback, an
// unadvertised mode and a non-terminal stop reason each fail with the host's
// own evidence, never a fabricated result.
func TestDevinExecuteRefusals(t *testing.T) {
	if testkit.RunNativePackageTest(t) {
		return
	}
	capabilitySteps := func(workspace, directory string) []peerStep {
		return []peerStep{
			{On: `"method":"initialize"`, Send: `{"id":"@ID@","result":{"protocolVersion":2,"agentCapabilities":{}}}`},
		}
	}
	identitySteps := func(workspace, directory string) []peerStep {
		return []peerStep{
			{On: `"method":"initialize"`, Send: `{"id":"@ID@","result":{"protocolVersion":1,"agentCapabilities":{"loadSession":true}}}`},
			{On: `"method":"session/new"`, Send: `{"id":"@ID@","result":{"sessionId":""}}`},
		}
	}
	configSteps := func(workspace, directory string) []peerStep {
		return []peerStep{
			{On: `"method":"initialize"`, Send: `{"id":"@ID@","result":{"protocolVersion":1,"agentCapabilities":{"loadSession":true}}}`},
			{On: `"method":"session/new"`, Send: `{"id":"@ID@","result":{"sessionId":"d-1","configOptions":[{"id":"model","currentValue":"other-model"}]}}`},
			// The host does not apply the requested value.
			{On: `"method":"session/set_config_option"`, Send: `{"id":"@ID@","result":{"configOptions":[{"id":"model","currentValue":"other-model"}]}}`},
		}
	}
	modeSteps := func(workspace, directory string) []peerStep {
		steps := devinSuccessSteps(t)(workspace, directory)
		// The host advertises no "ask" mode at all.
		steps[1].Send = `{"id":"@ID@","result":{"sessionId":"d-1","modes":{"currentModeId":"accept-edits","availableModes":[{"id":"accept-edits"}]},"configOptions":[{"id":"model","currentValue":"test-model"},{"id":"reasoning_effort","currentValue":"high"}]}}`
		return steps[:3]
	}
	stopSteps := func(workspace, directory string) []peerStep {
		steps := devinSuccessSteps(t)(workspace, directory)
		for i := range steps {
			if steps[i].On == `"method":"session/prompt"` {
				steps[i].Send = `{"id":"@ID@","result":{"stopReason":"max_tokens"}}`
			}
		}
		return steps
	}
	cases := []struct {
		name      string
		stepsFor  func(workspace, directory string) []peerStep
		customize func(request map[string]any)
		want      string
	}{
		{"capability", capabilitySteps, nil, "RuntimeBlocked: DEVIN_CAPABILITY: ACP protocol version 1 required"},
		{"identity missing", identitySteps, nil, "RuntimeBlocked: DEVIN_BINDING: missing or changed identity"},
		{"config readback", configSteps, func(request map[string]any) { request["model"] = "test-model" },
			"RuntimeBlocked: DEVIN_CONFIG: model selection was not applied"},
		{"mode not offered", modeSteps, func(request map[string]any) { request["permission_mode"] = "ask" }, "RuntimeBlocked: DEVIN_CONFIG: host does not offer session mode ask"},
		{"stop reason", stopSteps, nil, "RuntimeBlocked: DEVIN_STOP: max_tokens"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			scenario := newDevinScenario(t, tc.stepsFor, tc.customize)
			var errout bytes.Buffer
			code := 0
			stdout := captureNativeStdout(t, func() { code = RunNative(scenario.directory, &errout) })
			if code != 1 || stdout != "" {
				t.Fatalf("code = %d stdout = %q", code, stdout)
			}
			if got := nativeRecordError(t, scenario.directory); got != tc.want {
				t.Fatalf("error = %q, want %q", got, tc.want)
			}
			if errout.String() != tc.want+"\n" {
				t.Fatalf("stderr = %q", errout.String())
			}
		})
	}
}

// A completed run's evidence reconciles without replay: source.json is
// rebuilt from the original session files alone.
func TestDevinReconcileObservesTheOriginalTurn(t *testing.T) {
	scenario := newDevinScenario(t, devinSuccessSteps(t), nil)
	var errout bytes.Buffer
	code := 0
	stdout := captureNativeStdout(t, func() { code = RunNative(scenario.directory, &errout) })
	if code != 0 {
		t.Fatalf("code = %d, stderr = %q", code, errout.String())
	}
	original := decodeTestJSON(t, stdout)
	if err := os.Remove(filepath.Join(scenario.directory, "source.json")); err != nil {
		t.Fatal(err)
	}
	if err := writeAtomicJSON(filepath.Join(scenario.directory, "exit.json"), map[string]any{"exit_code": 0}); err != nil {
		t.Fatal(err)
	}
	recovered, err := NativeJobSource("devin", scenario.directory)
	if err != nil {
		t.Fatal(err)
	}
	if !valuesEqual(recovered, original) {
		t.Fatalf("recovered = %v\noriginal = %v", recovered, original)
	}
}

// A hung turn dies with the supervisor's cancellation: the receipt is the
// cancelled one, the peer process is gone, and the request file was never
// rewritten.
func TestDevinSupervisedCancellation(t *testing.T) {
	binary := supervisorBinary(t)
	pidFile := ""
	stepsFor := func(workspace, directory string) []peerStep {
		steps := devinSuccessSteps(t)(workspace, directory)
		pidFile = filepath.Join(directory, "peer.pid")
		for i := range steps {
			switch steps[i].On {
			case `"method":"session/prompt"`:
				steps[i] = peerStep{On: `"method":"session/prompt"`, IgnoreEOF: true}
			}
		}
		return steps
	}
	scenario := newDevinScenario(t, stepsFor, nil)
	// The peer writes its own pid so the leaf can be asserted dead, not just
	// the .cmd wrapper the transport started.
	scriptPath := filepath.Join(filepath.Dir(scenario.echoPath), "peer.json")
	var script peerScript
	if err := json.Unmarshal(readTestFileBytes(t, scriptPath), &script); err != nil {
		t.Fatal(err)
	}
	script.MCPCommand = binary
	devinPeerServers(t, &script, scenario.directory, binary)
	script.PeerPID = pidFile
	if err := writeAtomicJSON(scriptPath, script); err != nil {
		t.Fatal(err)
	}
	writeRequest(t, scenario.directory, map[string]any{
		"kind": "native", "argv": []string{binary, "harness", "native", scenario.directory},
		"cwd": scenario.workspace, "stdin": "",
	})
	command := exec.Command(binary, "harness", "supervise", scenario.directory)
	command.SysProcAttr = supervisorSysProcAttr()
	if err := command.Start(); err != nil {
		t.Fatal(err)
	}
	waitForFile(t, filepath.Join(scenario.directory, "identity.json"))
	if err := terminateJob(command, command.Process.Pid); err != nil {
		t.Fatal(err)
	}
	if err := command.Wait(); err != nil {
		t.Fatal(err)
	}
	receipt := readReceipt(t, scenario.directory)
	if !valuesEqual(receipt["exit_code"], 130) || receipt["error"] != "owned job was cancelled" {
		t.Fatalf("cancel receipt: %v", receipt)
	}
	if _, err := settleNativeReceipt(scenario.directory, receipt); err == nil {
		t.Fatal("cancelled native output admitted")
	}
	process, err := readJSONFile(filepath.Join(scenario.directory, "native-process.json"))
	if err != nil {
		t.Fatal(err)
	}
	pid, err := strconv.Atoi(textOf(getOf(process, "pid")))
	if err != nil {
		t.Fatal(err)
	}
	assertPeerDead(t, pid)
	waitForFile(t, pidFile)
	peerPID, err := strconv.Atoi(strings.TrimSpace(readTestFile(t, pidFile)))
	if err != nil {
		t.Fatal(err)
	}
	assertPeerDead(t, peerPID)
	if got, err := readJSONFile(filepath.Join(scenario.directory, "native-request.json")); err != nil || !valuesEqual(got, scenario.request) {
		t.Fatalf("cancel rewrote request: %v %v", got, err)
	}
}
