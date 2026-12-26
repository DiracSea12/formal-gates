package harness

// Devin's ACP execute sequence over the scripted fake peer: the new-session
// turn through RunNative (the narrow command itself), the probe path, the
// held host-permission answer, the catalogue subprocess and supervised
// cancellation. The peer
// machinery is platform-neutral; the peerExecutable launcher differs per
// platform only.

import (
	"bytes"
	"encoding/json"
	proofcodec "formal-gates/internal/harness/proof"
	"formal-gates/internal/jsondoc"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"formal-gates/internal/engine/testkit"
	"formal-gates/internal/engine/worker"
	"formal-gates/internal/host"
	"formal-gates/internal/processowner"
)

const devinTestPrompt = "Review the requirement."

var devinTestSchema = `{"properties": {"findings": {"type": "array"}, "status": {"type": "string"}}, "required": ["status", "summary"], "type": "object"}`

var devinTestAnswer = map[string]any{"status": "PASS", "summary": "observed", "findings": []any{}, "check_reviews": map[string]any{}}

const devinTestAnswerJSON = `{"check_reviews":{},"findings":[],"status":"PASS","summary":"observed"}`

// devinScenario wires one execute run: a scripted peer bound as the devin
// executable (the peer asserts the original config and acp argv), a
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
	script.Workspace = jsondoc.Text(request["workspace"])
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
	script.Args = []string{"--config", filepath.Join(directory, "devin-config.json"), "acp"}
	server := map[string]any{"name": "gatetasks", "command": command,
		"args": []any{"harness", "native-tools", directory}, "env": []any{}, "isolation": "session"}
	for i := range script.Steps {
		step := &script.Steps[i]
		if step.On == `"method":"session/new"` {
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
				Params: map[string]any{"protocolVersion": 1, "clientCapabilities": map[string]any{"elicitation": map[string]any{"form": map[string]any{}}}},
				Send:   `{"id":"@ID@","result":{"protocolVersion":1,"authMethods":[{"id":"devin-browser","name":"Log in with browser","description":"Sign in via your browser"}],"agentCapabilities":{"loadSession":true,"promptCapabilities":{"image":true}}}}`},
			{On: `"method":"session/new"`,
				Params: map[string]any{"cwd": workspace, "mcpServers": []any{}},
				Send: `{"id":"@ID@","result":{"sessionId":"d-1","modes":{"currentModeId":"accept-edits","availableModes":[{"id":"accept-edits"},{"id":"ask"},{"id":"plan"}]},` +
					`"configOptions":[{"id":"model","currentValue":"test-model", "options": [{"value":"test-model"},{"value":"other-model"},{"value":"probe-model"}]},{"id":"reasoning_effort","currentValue":"high", "options": [{"value":"high"}]}]}}`},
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
		frame, err := jsondoc.Decode([]byte(line))
		if err != nil {
			continue
		}
		if jsondoc.ValuesEqual(jsondoc.Get(frame, "id"), id) {
			return jsondoc.Object(frame)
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
	stdout := captureNativeStdout(t, func() { code = RunNative(scenario.directory, &errout, ExecutionServices{}) })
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
	if jsondoc.Text(jsondoc.Get(value, "provider")) != "devin" || jsondoc.Text(jsondoc.Get(value, "identity")) != "d-1" {
		t.Fatalf("receipt = %v", value)
	}
	if !jsondoc.ValuesEqual(jsondoc.Get(value, "selection"), map[string]any{"model": "test-model", "reasoning_effort": "high"}) {
		t.Fatalf("selection = %v", jsondoc.Get(value, "selection"))
	}
	result := jsondoc.Object(jsondoc.Get(value, "native_result"))
	if jsondoc.Text(result["stopReason"]) != "end_turn" {
		t.Fatalf("native_result = %v", result)
	}
	usage := jsondoc.List(jsondoc.Get(value, "usage_evidence"))
	if len(usage) != 1 || !jsondoc.ValuesEqual(jsondoc.Get(usage[0], "usage"), map[string]any{"totalTokens": 15, "inputTokens": 12, "outputTokens": 3}) {
		t.Fatalf("usage_evidence = %v", usage)
	}
	if !jsondoc.ValuesEqual(jsondoc.Get(value, "files"), proofsOf(t, scenario.directory,
		append(append([]string{}, nativeSourceFiles...), worker.ToolCallsFile, nativeToolContextFile))) {
		t.Fatalf("files = %v", jsondoc.Get(value, "files"))
	}

	// identity.json binds the observed session to its own acknowledgement.
	identityRecord, err := readJSONFile(filepath.Join(scenario.directory, "identity.json"))
	if err != nil {
		t.Fatal(err)
	}
	if !jsondoc.ValuesEqual(identityRecord, map[string]any{
		"identity":  "d-1",
		"workspace": scenario.workspace,
		"selection": map[string]any{"model": "test-model", "reasoning_effort": "high"},
		"acknowledgement": map[string]any{
			"sessionId": "d-1",
			"modes":     map[string]any{"currentModeId": "accept-edits", "availableModes": []any{map[string]any{"id": "accept-edits"}, map[string]any{"id": "ask"}, map[string]any{"id": "plan"}}},
			"configOptions": []any{
				map[string]any{"id": "model", "currentValue": "test-model", "options": []any{map[string]any{"value": "test-model"}, map[string]any{"value": "other-model"}, map[string]any{"value": "probe-model"}}},
				map[string]any{"id": "reasoning_effort", "currentValue": "high", "options": []any{map[string]any{"value": "high"}}},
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
	if !jsondoc.ValuesEqual(sourceRecord, map[string]any{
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
	if !jsondoc.ValuesEqual(receiptRecord, value) {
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
	if !strings.Contains(jsondoc.Text(jsondoc.Get(newFrame, "method")), "session/new") {
		t.Fatalf("frame 2 = %v", newFrame)
	}
	// No interaction ran: the status log is either absent or an empty list.
	if _, statErr := os.Stat(filepath.Join(scenario.directory, "interaction-status.json")); statErr == nil {
		if records, err := readJSONFile(filepath.Join(scenario.directory, "interaction-status.json")); err != nil || len(jsondoc.List(records)) != 0 {
			t.Fatalf("interaction-status must be empty: %v", records)
		}
	}
}

func TestDevinSessionModeIsIndependentOfWorkspacePolicy(t *testing.T) {
	for _, readOnly := range []bool{true, false} {
		for _, carriedIdentity := range []bool{false, true} {
			for _, mode := range []string{"", "plan"} {
				policy, entry, selection := "writable", "new", "inherited"
				if readOnly {
					policy = "read-only"
				}
				if carriedIdentity {
					entry = "carried-identity"
				}
				if mode != "" {
					selection = mode
				}
				name := policy + "/" + entry + "/" + selection
				t.Run(name, func(t *testing.T) {
					stepsFor := func(workspace, directory string) []peerStep {
						steps := devinSuccessSteps(t)(workspace, directory)
						if mode != "" {
							steps = append(steps[:2], peerStep{On: `"method":"session/set_mode"`,
								Params: map[string]any{"sessionId": "d-1", "modeId": mode},
								Send:   `{"id":"@ID@","result":{}}`}, peerStep{On: `"method":"session/set_config_option"`,
								Params: map[string]any{"sessionId": "d-1", "configId": "mode", "value": mode},
								Send:   `{"id":"@ID@","result":{"configOptions":[{"id":"model","currentValue":"test-model"},{"id":"reasoning_effort","currentValue":"high"},{"id":"mode","currentValue":"` + mode + `"}]}}`}, steps[2])
						}
						return steps
					}
					scenario := newDevinScenario(t, stepsFor, func(request map[string]any) {
						request["read_only"] = readOnly
						if carriedIdentity {
							request["identity"] = "d-1"
						}
						if mode != "" {
							request["options"] = map[string]any{"permission_mode": mode}
						}
					})
					if _, err := devinNative.run(scenario.request, scenario.directory, ExecutionServices{}); err != nil {
						t.Fatalf("%v\n%s", err, readTestFile(t, filepath.Join(scenario.directory, "host.stderr")))
					}
					echo := readTestFile(t, scenario.echoPath)
					if mode == "" && strings.Contains(echo, `"method":"session/set_mode"`) {
						t.Fatalf("workspace policy changed the inherited session mode:\n%s", echo)
					}
					if mode != "" {
						frame := devinFrameByID(t, echo, 3)
						if jsondoc.Get(frame, "method") != "session/set_mode" || jsondoc.Get(jsondoc.Get(frame, "params"), "modeId") != mode {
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
				Params: map[string]any{"protocolVersion": 1, "clientCapabilities": map[string]any{"elicitation": map[string]any{"form": map[string]any{}}}},
				Send:   `{"id":"@ID@","result":{"protocolVersion":1,"agentCapabilities":{"loadSession":true}}}`},
			{On: `"method":"session/new"`,
				Params: map[string]any{"cwd": workspace, "mcpServers": []any{}},
				Send:   `{"id":"@ID@","result":{"sessionId":"d-9","configOptions":[{"id":"model","currentValue":"probe-model", "options": [{"value":"test-model"},{"value":"other-model"},{"value":"probe-model"}]}]}}`},
		}
	}
	scenario := newDevinScenario(t, stepsFor, func(request map[string]any) {
		request["probe"] = true
	})
	var errout bytes.Buffer
	code := 0
	stdout := captureNativeStdout(t, func() { code = RunNative(scenario.directory, &errout, ExecutionServices{}) })
	if code != 0 {
		t.Fatalf("code = %d, stderr = %q", code, errout.String())
	}
	value := decodeTestJSON(t, stdout)
	if jsondoc.Text(jsondoc.Get(value, "model_calls")) != "0" || jsondoc.Text(jsondoc.Get(value, "provider")) != "devin" {
		t.Fatalf("report = %v", value)
	}
	if !jsondoc.ValuesEqual(jsondoc.Get(value, "selection"), map[string]any{"model": "probe-model"}) {
		t.Fatalf("selection = %v", jsondoc.Get(value, "selection"))
	}
	if !jsondoc.ValuesEqual(jsondoc.Get(value, "capabilities"), map[string]any{"loadSession": true}) {
		t.Fatalf("capabilities = %v", jsondoc.Get(value, "capabilities"))
	}
	executable := jsondoc.Text(jsondoc.Get(jsondoc.Get(jsondoc.Get(scenario.request, "binding"), "launch"), "executable"))
	if jsondoc.Text(jsondoc.Get(value, "executable")) != resolveNativePath(executable) {
		t.Fatalf("executable = %v", jsondoc.Get(value, "executable"))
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

func TestDevinProbeClosesAdvertisedSession(t *testing.T) {
	for _, test := range []struct {
		name         string
		model        string
		closeFailure bool
	}{
		{name: "completed probe"},
		{name: "rejected close", closeFailure: true},
		{name: "rejected configuration", model: "unadvertised-model"},
	} {
		t.Run(test.name, func(t *testing.T) {
			identity := "issued-" + strings.ReplaceAll(test.name, " ", "-")
			closeReply := `{"id":"@ID@","result":{}}`
			if test.closeFailure {
				closeReply = `{"id":"@ID@","error":{"code":-32603,"message":"session close refused"}}`
			}
			scenario := newDevinScenario(t, func(workspace, _ string) []peerStep {
				return []peerStep{
					{On: `"method":"initialize"`, Params: map[string]any{"protocolVersion": 1, "clientCapabilities": map[string]any{"elicitation": map[string]any{"form": map[string]any{}}}}, Send: `{"id":"@ID@","result":{"protocolVersion":1,"agentCapabilities":{"sessionCapabilities":{"close":{}}}}}`},
					{On: `"method":"session/new"`, Params: map[string]any{"cwd": workspace, "mcpServers": []any{}}, Send: `{"method":"session/update","params":{"sessionId":"another-session","update":{"sessionUpdate":"config_option_update","configOptions":[]}}}` + "\n" +
						`{"id":"@ID@","result":{"sessionId":"` + identity + `","configOptions":[{"id":"model","currentValue":"probe-model","options":[{"value":"probe-model"}]}]}}`},
					{On: `"method":"session/close"`, Params: map[string]any{"sessionId": identity}, Send: closeReply},
				}
			}, func(request map[string]any) {
				request["probe"] = true
				request["model"] = test.model
			})
			var stderr bytes.Buffer
			var code int
			stdout := captureNativeStdout(t, func() { code = RunNative(scenario.directory, &stderr, ExecutionServices{}) })
			if test.model != "" {
				if code != 1 || !strings.Contains(stderr.String(), "requested model is not advertised") {
					t.Fatalf("original configure result = exit %d, stderr %q", code, stderr.String())
				}
			} else if code != 0 || !jsondoc.ValuesEqual(jsondoc.Get(decodeTestJSON(t, stdout), "model_calls"), 0) {
				t.Fatalf("probe result = exit %d, stderr %q", code, stderr.String())
			}
			echo := readTestFile(t, scenario.echoPath)
			if strings.Count(echo, `"method":"session/close"`) != 1 || strings.Contains(echo, `"method":"session/prompt"`) {
				t.Fatalf("expected one close and no prompt:\n%s", echo)
			}
			if close := devinFrameByID(t, echo, 3); jsondoc.Get(close, "method") != "session/close" || !jsondoc.ValuesEqual(close["params"], map[string]any{"sessionId": identity}) {
				t.Fatalf("close did not carry the original session: %v", close)
			}
			frames := readTestFile(t, filepath.Join(scenario.directory, "native-events.jsonl"))
			reply := devinFrameByID(t, frames, 3)
			if test.closeFailure {
				if !jsondoc.ValuesEqual(jsondoc.Get(reply["error"], "code"), -32603) {
					t.Fatalf("native close error not retained: %v", reply)
				}
			} else if !jsondoc.ValuesEqual(reply["result"], map[string]any{}) {
				t.Fatalf("native close acknowledgement not retained: %v", reply)
			}
		})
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
		answer := jsondoc.Object(decodeTestJSON(t, devinTestAnswerJSON))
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
			source, err := devinNative.run(scenario.request, scenario.directory, ExecutionServices{})
			results <- result{i, source, err}
		}()
	}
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
		if err != nil || jsondoc.Get(answer, "summary") != strconv.Itoa(got.index) {
			t.Fatalf("callback returned another invocation's answer: %v, %v", answer, err)
		}
		original, err := readJSONFile(filepath.Join(scenario.directory, "native-request.json"))
		if err != nil || !jsondoc.ValuesEqual(original, scenario.request) {
			t.Fatalf("issued request changed: %v, %v", original, err)
		}
		if cwd := readTestFile(t, scenario.echoPath+".cwd"); resolveNativePath(cwd) != first.workspace {
			t.Fatalf("startup changed business workspace: %s", cwd)
		}
		frame := devinFrameByID(t, readTestFile(t, scenario.echoPath), 2)
		server := jsondoc.List(jsondoc.Get(jsondoc.Get(frame, "params"), "mcpServers"))[0]
		if !jsondoc.ValuesEqual(jsondoc.Get(server, "args"), []any{"harness", "native-tools", scenario.directory}) {
			t.Fatalf("session tools belong to another invocation: %v", server)
		}
		source, err := readJSONFile(filepath.Join(scenario.directory, "native-source.json"))
		if err != nil || jsondoc.Get(source, "workspace") != first.workspace || jsondoc.Get(got.source, "identity") != "d-1" {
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
	if _, err := devinNative.run(scenario.request, scenario.directory, ExecutionServices{}); err == nil {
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
	if _, err := devinNative.run(scenario.request, directory, ExecutionServices{}); err != nil {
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
		for _, entry := range []string{"new", "carried-identity", "probe"} {
			t.Run(source+"/"+entry, func(t *testing.T) {
				stepsFor := func(workspace, directory string) []peerStep {
					steps := devinSuccessSteps(t)(workspace, directory)
					if entry == "probe" {
						steps = steps[:2]
						steps[1].Params.(map[string]any)["mcpServers"] = []any{}
					}
					return append(steps, peerStep{On: `"method":"authenticate"`,
						Send: `{"id":"@ID@","error":{"code":-32602,"message":"Invalid params"}}`})
				}
				scenario := newDevinScenario(t, stepsFor, func(request map[string]any) {
					if entry == "carried-identity" {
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
				stdout := captureNativeStdout(t, func() { code = RunNative(scenario.directory, &errout, ExecutionServices{}) })
				if code != 0 || errout.Len() != 0 {
					t.Fatalf("code = %d, stderr = %q", code, errout.String())
				}
				value := decodeTestJSON(t, stdout)
				if jsondoc.Get(value, "provider") != "devin" || !jsondoc.ValuesEqual(jsondoc.Get(value, "selection"), map[string]any{"model": "test-model", "reasoning_effort": "high"}) {
					t.Fatalf("receipt = %v", value)
				}
				if entry == "probe" {
					if !jsondoc.ValuesEqual(jsondoc.Get(value, "model_calls"), 0) {
						t.Fatalf("probe report = %v", value)
					}
					for _, name := range []string{"source.json", "native-source.json", "answer.json"} {
						if _, err := os.Stat(filepath.Join(scenario.directory, name)); !os.IsNotExist(err) {
							t.Fatalf("a probe must not land %s", name)
						}
					}
				} else {
					if jsondoc.Get(value, "identity") != "d-1" || jsondoc.Get(jsondoc.Get(value, "native_result"), "stopReason") != "end_turn" {
						t.Fatalf("turn receipt = %v", value)
					}
					if source, err := NativeJobSource("devin", scenario.directory, ExecutionServices{}); err != nil || !jsondoc.ValuesEqual(source, value) {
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
				if frame := devinFrameByID(t, echo, 2); jsondoc.Get(frame, "method") != "session/new" {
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
	stdout := captureNativeStdout(t, func() { code = RunNative(scenario.directory, &errout, ExecutionServices{}) })
	const want = `RuntimeBlocked: NATIVE_START: the platform session did not start in 3 attempts; last failure: DEVIN_NATIVE session/new: {"code":-32000,"message":"Authentication required"}`
	if code != 1 || stdout != "" || errout.String() != want+"\n" || nativeRecordError(t, scenario.directory) != want {
		t.Fatalf("code = %d, stdout = %q, stderr = %q", code, stdout, errout.String())
	}
	for _, name := range []string{"identity.json", "source.json", "native-source.json", "answer.json"} {
		if _, err := os.Stat(filepath.Join(scenario.directory, name)); !os.IsNotExist(err) {
			t.Fatalf("a refused session must not land %s", name)
		}
	}
	// Each of the three starts stops after initialize and session/new.
	if echo := readTestFile(t, scenario.echoPath); strings.Count(echo, "\n") != 6 || strings.Count(echo, `"method":"session/new"`) != 3 || strings.Contains(echo, `"method":"authenticate"`) {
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
						Send: `{"id":"@ID@","result":{"sessionId":"d-1","modes":{"currentModeId":"accept-edits","availableModes":[{"id":"accept-edits"},{"id":"ask"}]},"configOptions":[{"id":"model","currentValue":"test-model", "options": [{"value":"test-model"},{"value":"other-model"},{"value":"probe-model"}]}]}}`},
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
			go func() {
				_, err := devinNative.run(scenario.request, scenario.directory, ExecutionServices{})
				done <- err
			}()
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
						if jsondoc.Get(record, "request_id") == "41" && jsondoc.Get(record, "status") == "pending" {
							pending = jsondoc.Object(record)
						}
					}
				}
			}
			if !jsondoc.ValuesEqual(pending["options"], decodeTestJSON(t, options)) || jsondoc.Get(pending["toolCall"], "toolCallId") != "call-9" {
				t.Fatalf("original permission identity or options changed: %v", pending)
			}
			if _, err := os.Stat(filepath.Join(scenario.directory, "guarded-effect")); !os.IsNotExist(err) {
				t.Fatal("guarded effect ran before the host answered", err)
			}
			candidate, err := prepareNativeAnswerTest(t, nativeHeldQuestion{Directory: scenario.directory, Record: pending}, selection)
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
			outcome := jsondoc.Object(jsondoc.Get(jsondoc.Get(reply, "result"), "outcome"))
			if !jsondoc.ValuesEqual(outcome["outcome"], wantOutcome) {
				t.Fatalf("reply outcome = %v, want %s", outcome, wantOutcome)
			}
			if wantOutcome == "selected" && !jsondoc.ValuesEqual(outcome["optionId"], wantOption) {
				t.Fatalf("reply optionId = %v", outcome)
			}
			status, err := readJSONFile(filepath.Join(scenario.directory, "interaction-pending.json"))
			if err != nil {
				t.Fatal(err)
			}
			records := jsondoc.List(status)
			if len(records) != 1 || jsondoc.Get(records[0], "request_id") != "41" || jsondoc.Get(records[0], "method") != "session/request_permission" || jsondoc.Get(records[0], "status") != "delivered" {
				t.Fatalf("interaction-pending = %v", status)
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

// An incomplete session/new reaches the shared startup timeout and records the
// native failure without issuing a prompt.
func TestDevinExecuteStartupTimeout(t *testing.T) {
	stepsFor := func(workspace, directory string) []peerStep {
		return []peerStep{
			{On: `"method":"initialize"`, Send: `{"id":"@ID@","result":{"protocolVersion":1,"agentCapabilities":{"loadSession":true}}}`},
		}
	}
	scenario := newDevinScenario(t, stepsFor, nil)
	var errout bytes.Buffer
	code := 0
	captureNativeStdout(t, func() { code = RunNative(scenario.directory, &errout, ExecutionServices{}) })
	if code != 1 {
		t.Fatalf("code = %d", code)
	}
	if got := nativeRecordError(t, scenario.directory); got != "RuntimeBlocked: NATIVE_START: the platform session did not start in 3 attempts; last failure: DEVIN_NATIVE_TIMEOUT: session/new" {
		t.Fatalf("error = %q", got)
	}
}

// The catalogue is the CLI's own models list output; failed commands and
// malformed output preserve the platform's reason as a startup failure.
func TestDevinSelectionCatalogue(t *testing.T) {
	run := func(t *testing.T, script peerScript) (map[string]any, error) {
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
		return devinExecute(request, directory, true, ExecutionServices{})
	}
	t.Run("models reported", func(t *testing.T) {
		catalogue := `{"families":[` +
			`{"family_uid":"swe","family_label":"SWE","variants":[{"model_uid":"swe-2-high","label":"SWE 2 High","max_context_tokens":262000,"max_output_tokens":128000},{"model_uid":"swe-2-medium","label":"SWE 2 Medium"}]},` +
			`{"family_label":"Adaptive","models":[{"model_uid":"adaptive","label":"Adaptive","variants":[{"model_uid":"adaptive","label":"Adaptive"}]}]}` +
			`]}`
		result, err := run(t, peerScript{
			Args:  []string{"models", "list", "--format", "json"},
			Steps: []peerStep{{Send: catalogue, Close: true}},
		})
		if err != nil {
			t.Fatal(err)
		}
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
		result, err := run(t, peerScript{
			Args:  []string{"models", "list", "--format", "json"},
			Steps: []peerStep{{Stderr: "authentication required\n", ExitCode: 1}},
		})
		if result != nil || err == nil || !strings.Contains(err.Error(), "authentication required") {
			t.Fatalf("failed list lost the observed reason: %v %v", result, err)
		}
	})
	t.Run("command failure log is bounded", func(t *testing.T) {
		const reason = "authentication required"
		result, err := run(t, peerScript{
			Args:  []string{"models", "list", "--format", "json"},
			Steps: []peerStep{{Stderr: strings.Repeat("startup noise\n", 1000) + reason + "\n", ExitCode: 1}},
		})
		if result != nil || err == nil || !strings.HasSuffix(err.Error(), reason) || len(err.Error()) > nativeLogExcerptBytes+100 {
			t.Fatalf("failed list lost its bounded native diagnosis: %v %v", result, err)
		}
	})
	t.Run("empty catalogue preserves native reason", func(t *testing.T) {
		stdout := `{"families":[],"reason":"account unavailable"}`
		stderr := "remote configuration request timed out\n"
		result, err := run(t, peerScript{
			Args:  []string{"models", "list", "--format", "json"},
			Steps: []peerStep{{Send: stdout, Stderr: stderr, Close: true}},
		})
		if err != nil {
			t.Fatal(err)
		}
		catalogue := result["selection_options"].(host.SelectionCatalogue)
		if len(catalogue.Models) != 0 || !strings.Contains(catalogue.Source, stdout) || !strings.Contains(catalogue.Source, stderr) {
			t.Fatalf("empty catalogue lost original output: %+v", catalogue)
		}
	})
	t.Run("unparseable output", func(t *testing.T) {
		result, err := run(t, peerScript{
			Args:  []string{"models", "list", "--format", "json"},
			Steps: []peerStep{{Send: "not json", Close: true}},
		})
		if result != nil || err == nil || !strings.Contains(err.Error(), "DEVIN_MODELS:") || !strings.Contains(err.Error(), "not json") {
			t.Fatalf("unparseable list lost the original output: %v %v", result, err)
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
			{On: `"method":"session/new"`, Send: `{"id":"@ID@","result":{"sessionId":"d-1","configOptions":[{"id":"model","currentValue":"other-model", "options": [{"value":"test-model"},{"value":"other-model"},{"value":"probe-model"}]}]}}`},
			// The host does not apply the requested value.
			{On: `"method":"session/set_config_option"`, Send: `{"id":"@ID@","result":{"configOptions":[{"id":"model","currentValue":"other-model", "options": [{"value":"test-model"},{"value":"other-model"},{"value":"probe-model"}]}]}}`},
		}
	}
	modeSteps := func(workspace, directory string) []peerStep {
		steps := devinSuccessSteps(t)(workspace, directory)
		// The host advertises no "ask" mode at all.
		steps[1].Send = `{"id":"@ID@","result":{"sessionId":"d-1","modes":{"currentModeId":"accept-edits","availableModes":[{"id":"accept-edits"}]},"configOptions":[{"id":"model","currentValue":"test-model", "options": [{"value":"test-model"},{"value":"other-model"},{"value":"probe-model"}]},{"id":"reasoning_effort","currentValue":"high", "options": [{"value":"high"}]}]}}`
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
		{"mode not offered", modeSteps, func(request map[string]any) { request["options"] = map[string]any{"permission_mode": "ask"} }, "RuntimeBlocked: DEVIN_CONFIG: host does not offer session mode ask"},
		{"stop reason", stopSteps, nil, "RuntimeBlocked: DEVIN_STOP: max_tokens"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			scenario := newDevinScenario(t, tc.stepsFor, tc.customize)
			var errout bytes.Buffer
			code := 0
			stdout := captureNativeStdout(t, func() { code = RunNative(scenario.directory, &errout, ExecutionServices{}) })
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
	bin, _ := devinInstallFixture(t)
	t.Setenv("PATH", bin)
	requestPath := filepath.Join(scenario.directory, "native-request.json")
	issued := readTestFile(t, requestPath)
	var errout bytes.Buffer
	code := 0
	stdout := captureNativeStdout(t, func() { code = RunNative(scenario.directory, &errout, ExecutionServices{}) })
	if code != 0 {
		t.Fatalf("code = %d, stderr = %q", code, errout.String())
	}
	original := decodeTestJSON(t, stdout)
	protocol := readTestFile(t, scenario.echoPath)
	if err := os.Remove(filepath.Join(scenario.directory, "source.json")); err != nil {
		t.Fatal(err)
	}
	if err := writeAtomicJSON(filepath.Join(scenario.directory, "exit.json"), map[string]any{"exit_code": 0}); err != nil {
		t.Fatal(err)
	}
	recovered, err := NativeJobSource("devin", scenario.directory, ExecutionServices{})
	if err != nil {
		t.Fatal(err)
	}
	if !jsondoc.ValuesEqual(recovered, original) {
		t.Fatalf("recovered = %v\noriginal = %v", recovered, original)
	}
	if readTestFile(t, requestPath) != issued || readTestFile(t, scenario.echoPath) != protocol {
		t.Fatal("recovery changed the issued request or started a new native turn")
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
	command.SysProcAttr = processowner.Attributes()
	if err := command.Start(); err != nil {
		t.Fatal(err)
	}
	waitForFile(t, filepath.Join(scenario.directory, "identity.json"))
	if err := proofcodec.TerminateJob(command, command.Process.Pid); err != nil {
		t.Fatal(err)
	}
	if err := command.Wait(); err != nil {
		t.Fatal(err)
	}
	receipt := readReceipt(t, scenario.directory)
	if !jsondoc.ValuesEqual(receipt["exit_code"], 130) || receipt["error"] != "owned job was cancelled" {
		t.Fatalf("cancel receipt: %v", receipt)
	}
	if _, err := settleNativeReceipt(scenario.directory, receipt); err == nil {
		t.Fatal("cancelled native output admitted")
	}
	process, err := readJSONFile(filepath.Join(scenario.directory, "native-process.json"))
	if err != nil {
		t.Fatal(err)
	}
	pid, err := strconv.Atoi(jsondoc.Text(jsondoc.Get(process, "pid")))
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
	if got, err := readJSONFile(filepath.Join(scenario.directory, "native-request.json")); err != nil || !jsondoc.ValuesEqual(got, scenario.request) {
		t.Fatalf("cancel rewrote request: %v %v", got, err)
	}
}
