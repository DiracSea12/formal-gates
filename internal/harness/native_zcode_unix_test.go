//go:build !windows

package harness

// The app-server execute sequence over a scripted fake peer: the full
// new-session turn through RunNative (the narrow command itself), the probe
// report, the setMode boundary (declare-once for NEW sessions, never for a
// resume), read-only tool policy, the account provider delivery, the
// interaction boundaries, terminal-event waiting and the refusal ladder.
// POSIX-only because the peer runs behind a #!/bin/sh wrapper.

import (
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"formal-gates/internal/engine/testkit"
	proofcodec "formal-gates/internal/harness/proof"

	"formal-gates/internal/engine/worker"
)

const zcodeTestPrompt = "Review the requirement."

// The scenario schema carries additionalProperties at the top level and
// nested inside an array item, so the prompt rendering's reorder is exercised
// recursively (the fixture's own key order is irrelevant; the renderer sorts).
var zcodeTestSchema = `{"additionalProperties": false, "properties": {"findings": {"items": {"additionalProperties": true, "type": "object"}, "type": "array"}, "status": {"type": "string"}}, "required": ["status", "summary"], "type": "object"}`

// zcodeTestSchemaPrompt is the scenario schema as the prompt embeds it:
// canonical, with each object's additionalProperties presented last.
const zcodeTestSchemaPrompt = `{"properties":{"findings":{"items":{"type":"object","additionalProperties":true},"type":"array"},` +
	`"status":{"type":"string"}},"required":["status","summary"],"type":"object","additionalProperties":false}`

// zcodeScenario wires one execute run: a scripted peer bound as the
// app-server launch (executable plus a proofed dummy script), a workspace and
// an evidence directory (resolved the way RunNative resolves them), and the
// canonical native-request.json bytes on disk. The steps factory receives the
// input id the run will bind, because the turn evidence has to name it.
type zcodeScenario struct {
	request   map[string]any
	directory string
	workspace string
	echoPath  string
	inputID   string
}

// zcodeTestNodePeer executes credential JavaScript with Node and keeps the
// scripted app-server for native protocol requests.
func zcodeTestNodePeer(t *testing.T, scenario *zcodeScenario, data, helper string) map[string]any {
	t.Helper()
	scenario.request["package_root"] = filepath.Dir(filepath.Dir(filepath.Dir(helper)))
	client := zcodeTestAccountClient(t, data)
	launch := objectOrEmpty(scenario.request["binding"].(map[string]any)["launch"])
	peer, script := textOf(launch["executable"]), textOf(launch["script"])
	quote := func(value string) string { return "'" + strings.ReplaceAll(value, "'", "'\\''") + "'" }
	wrapper := filepath.Join(filepath.Dir(peer), "node")
	format, err := json.Marshal([]string{zcodeAccountKeyPrefix, zcodeAccountKeyInfix, zcodeAccountKeySuffix, zcodeAccountIdentityPrefix, zcodeAccountIdentitySuffix, filepath.Join(data, ".zcode", "v2", zcodeSettingFile)})
	if err != nil {
		t.Fatal(err)
	}
	body := "#!/bin/sh\ncase \"$1\" in\n" + quote(helper) + ")\n" +
		"[ \"$#\" -eq 7 ] && [ \"$2\" != '' ] && [ \"$3\" = " + quote(client.environment[zcodeCredentialHelperEnv]) + " ] && [ \"$5\" = " + quote(script) + " ] && [ \"$7\" = " + quote(string(format)) + " ] || exit 91\nexec " + quote(client.executable) + " \"$@\"\n;;\n" +
		quote(script) + ")\nexec " + quote(peer) + " \"$@\"\n;;\n*) exit 91 ;;\nesac\n"
	if err := os.WriteFile(wrapper, []byte(body), 0700); err != nil {
		t.Fatal(err)
	}
	binding, err := buildCaptureBinding("zcode", map[string]any{"executable": wrapper, "script": script})
	if err != nil {
		t.Fatal(err)
	}
	binding["environment"] = map[string]any{}
	for key, value := range client.environment {
		binding["environment"].(map[string]any)[key] = value
	}
	return binding
}

// The customize hook mutates the request map before it is serialised.
func newZcodeScenario(t *testing.T, steps func(inputID string) []peerStep, customize func(request map[string]any)) *zcodeScenario {
	t.Helper()
	workspace := resolveNativePath(t.TempDir())
	directory := resolveNativePath(t.TempDir())
	inputID := "formal-gates-" + filepath.Base(directory)
	var script []peerStep
	if steps != nil {
		script = steps(inputID)
		if !slices.ContainsFunc(script, func(step peerStep) bool { return step.On == zcodeLegacyPermissionCapabilities.On }) {
			script = append([]peerStep{zcodeLegacyPermissionCapabilities}, script...)
		}
		for i := range script {
			script[i].SemanticJob = directory
		}
	}
	executable, echoPath := startPeer(t, peerScript{Steps: script})
	appServer := filepath.Join(filepath.Dir(executable), "zcode.cjs")
	if err := os.WriteFile(appServer, []byte("// fake app-server bundle\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	executableProof, err := fileProofOf(executable)
	if err != nil {
		t.Fatal(err)
	}
	scriptProof, err := fileProofOf(appServer)
	if err != nil {
		t.Fatal(err)
	}
	request := map[string]any{
		"package_root": nativeTestPackage(t),
		"provider":     "zcode",
		"binding": map[string]any{
			"provider": "zcode",
			"launch":   map[string]any{"executable": executable, "script": appServer},
			"files":    map[string]any{executable: executableProof, appServer: scriptProof},
		},
		"workspace":        workspace,
		"read_only":        true,
		"identity":         "",
		"model":            "",
		"reasoning_effort": "",
		"prompt":           zcodeTestPrompt,
	}
	if customize != nil {
		customize(request)
	}
	if err := writeAtomicJSON(filepath.Join(directory, "native-request.json"), request); err != nil {
		t.Fatal(err)
	}
	return &zcodeScenario{
		request:   request,
		directory: directory,
		workspace: workspace,
		echoPath:  echoPath,
		inputID:   inputID,
	}
}

// zcodeSettings is a configured host: a current selection m1 with advertised
// reasoning levels, a thought level and a mode.
const zcodeSettings = `{"model": {"current": {"providerId": "p1", "modelId": "m1"}, "available": [` +
	`{"ref": {"providerId": "p1", "modelId": "m1"}, "reasoning": {"levels": [{"value": "high"}, {"value": "low"}], "defaultLevel": "low"}}]}, ` +
	`"thoughtLevel": {"current": "low"}, "mode": {"current": "default"}}`

// zcodeSnapshotFrame is one create/resume response carrying the handshake, the
// session id and the settings block.
func zcodeSnapshotFrame(sessionID, settings string) string {
	return `{"id": "@ID@", "result": {"protocol": {"name": "ZCode Protocol", "version": 1}, ` +
		`"session": {"sessionId": "` + sessionID + `"}, "settings": ` + settings + `}}`
}

// zcodeEventLine renders one session/event notification for the fake host.
func zcodeEventLine(sessionID string, seq int, eventType, turnID, payload string) string {
	return `{"method": "session/event", "params": {"sessionId": "` + sessionID +
		`", "seq": ` + strconv.Itoa(seq) + `, "type": "` + eventType + `", "turnId": "` + turnID +
		`", "payload": ` + payload + `}}`
}

// zcodeTurnPayload builds one payload with the given input id.
func zcodeTurnPayload(inputID, extra string) string {
	return `{"inputId": "` + inputID + `"` + extra + `}`
}

// zcodeSuccessSteps is the happy new-session sequence after the snapshot: the
// subscribe acknowledgement, the accepted input and this input's turn events.
// It models a request naming no permission_mode, so no mode is declared.
func zcodeSuccessSteps(inputID string) []peerStep {
	return []peerStep{
		{On: `"method":"session/create"`, Send: zcodeSnapshotFrame("s-1", zcodeSettings)},
		{On: `"method":"session/subscribe"`, Send: `{"id": "@ID@", "result": {"sessionId": "s-1"}}`},
		{On: `"method":"session/send"`, Send: `{"id": "@ID@", "result": {"sessionId": "s-1", "accepted": true}}`},
		{On: `"method":"session/send"`, Send: zcodeEventLine("s-1", 1, "turn.started", "t-1",
			zcodeTurnPayload(inputID, ""))},
		{On: `"method":"session/send"`, Send: zcodeEventLine("s-1", 2, "assistant/message", "",
			`{"inputId": "other-input"}`)},
		{On: `"method":"session/send"`, Semantics: map[string]any{"status": "PASS", "summary": "observed"}, Send: zcodeEventLine("s-1", 3, "turn.completed", "t-1",
			zcodeTurnPayload(inputID, `, "resultType": "success", "response": `+zcodeTestResponseJSON+
				`, "usage": {"inputTokens": 9, "outputTokens": 2}`))},
		{On: `"method":"session/close"`, Send: `{"id": "@ID@", "result": {}}`},
	}
}

// zcodeWithStep replaces one step of a factory's script.
func zcodeWithStep(factory func(string) []peerStep, index int, step peerStep) func(string) []peerStep {
	return func(inputID string) []peerStep {
		steps := factory(inputID)
		steps[index] = step
		return steps
	}
}

// TestZcodeExecuteNewSessionSuccessTurn runs the whole narrow command: the
// canonical stdout receipt, the identity/tool-policy/native-source evidence,
// no mode declaration at all (the request names none), the prompt with the
// schema embedded canonically (additionalProperties last, value equal), and
// the turn's committed answer.
func TestZcodeExecuteNewSessionSuccessTurn(t *testing.T) {
	scenario := newZcodeScenario(t, zcodeSuccessSteps, func(request map[string]any) {
		request["read_only"] = false
	})
	var errout strings.Builder
	code := 0
	stdout := captureNativeStdout(t, func() { code = RunNative(scenario.directory, &errout, ExecutionServices{}) })
	if code != 0 {
		t.Fatalf("code = %d, stderr = %q", code, errout.String())
	}
	if errout.Len() != 0 {
		t.Fatalf("stderr = %q", errout.String())
	}
	if !strings.HasSuffix(stdout, "\n") || strings.Count(stdout, "\n") != 1 {
		t.Fatalf("stdout = %q", stdout)
	}
	value := objectOrEmpty(decodeTestJSON(t, stdout))
	if textOf(value["provider"]) != "zcode" || textOf(value["identity"]) != "s-1" ||
		textOf(value["native_turn"]) != "t-1" || textOf(value["input_id"]) != scenario.inputID {
		t.Fatalf("receipt = %v", value)
	}
	if !proofcodec.ValuesEqual(value["selection"], map[string]any{
		"model":            `{"modelId":"m1","providerId":"p1"}`,
		"reasoning_effort": "low",
	}) {
		t.Fatalf("selection = %v", value["selection"])
	}
	if !proofcodec.ValuesEqual(value["usage_evidence"], map[string]any{
		"inputTokens": jsonNumber("9"), "outputTokens": jsonNumber("2")}) {
		t.Fatalf("usage = %v", value["usage_evidence"])
	}
	if !proofcodec.ValuesEqual(value["files"], proofsOf(t, scenario.directory, append(append([]string{}, nativeSourceFiles...), worker.ToolCallsFile, nativeToolContextFile))) {
		t.Fatalf("files = %v", value["files"])
	}

	// identity.json carries the applied selection and the provider.
	identityRecord, err := readJSONFile(filepath.Join(scenario.directory, "identity.json"))
	if err != nil {
		t.Fatal(err)
	}
	if !proofcodec.ValuesEqual(identityRecord, map[string]any{
		"identity": "s-1", "provider": "zcode", "workspace": scenario.workspace,
		"acknowledgement": map[string]any{"protocol": map[string]any{"name": "ZCode Protocol", "version": 1}, "session": map[string]any{"sessionId": "s-1"}},
		"selection": map[string]any{
			"model":            `{"modelId":"m1","providerId":"p1"}`,
			"reasoning_effort": "low"},
	}) {
		t.Fatalf("identity.json = %v", identityRecord)
	}
	// tool-policy.json states the mode in force; native-source.json binds the
	// turn and carries the same mode. The request names no permission_mode, so
	// the recorded mode is the snapshot's own readback, not a declared value.
	if policy := readTestFileBytes(t, filepath.Join(scenario.directory, "tool-policy.json")); string(policy) !=
		`{"permission_mode":"default","read_only":false}` {
		t.Fatalf("tool-policy.json = %s", policy)
	}
	sourceValue, err := readJSONFile(filepath.Join(scenario.directory, "native-source.json"))
	if err != nil {
		t.Fatal(err)
	}
	source := objectOrEmpty(sourceValue)
	if !proofcodec.ValuesEqual(source, map[string]any{
		"sessionId": "s-1", "inputId": scenario.inputID,
		"selection": map[string]any{
			"model":            `{"modelId":"m1","providerId":"p1"}`,
			"reasoning_effort": "low"},
		"permission_mode": "default",
	}) {
		t.Fatalf("native-source.json = %v", source)
	}
	if record := readTestFileBytes(t, filepath.Join(scenario.directory, "source.json")); !proofcodec.ValuesEqual(
		decodeTestJSON(t, string(record)), value) {
		t.Fatalf("source.json = %s", record)
	}
	if _, err := os.Stat(filepath.Join(scenario.directory, "answer.raw.txt")); !os.IsNotExist(err) {
		t.Fatal("prose result payload remains")
	}
	if body := readTestFileBytes(t, filepath.Join(scenario.directory, "answer.json")); string(body) != `{"status":"PASS","summary":"observed"}` {
		t.Fatalf("answer.json = %s", body)
	}

	echo := readTestFile(t, scenario.echoPath)
	if !strings.Contains(echo, `"persistence":"immediate"`) {
		t.Fatalf("create must persist immediately:\n%s", echo)
	}
	if !strings.Contains(echo, `"toolAllowlist":["mcp__gatetasks__workspace","mcp__gatetasks__submit_semantics","AskUserQuestion"]`) || !strings.Contains(echo, `"mcpServers":[`) || strings.Contains(echo, "titleGenerationEnabled") {
		t.Fatalf("a writable action must register managed tools without a probe flag:\n%s", echo)
	}
	if !strings.Contains(echo, `"deliveryKind":"desktop-continuous"`) {
		t.Fatalf("subscribe frame:\n%s", echo)
	}
	// A request naming no permission_mode declares none: the session keeps the
	// host's own default mode.
	if strings.Contains(echo, `"method":"session/setMode"`) {
		t.Fatalf("an unrequested mode must not be declared:\n%s", echo)
	}
	send := frameByMethod(t, echo, "session/send")
	if getOf(getOf(send, "params"), "content") != zcodeTestPrompt {
		t.Fatal("native prompt changed issued material")
	}

}

// TestZcodeExecuteReadOnly pins the read-only role: the native tool allowlist
// on the session, the tool policy evidence, and no mode declaration at all.
func TestZcodeExecuteReadOnly(t *testing.T) {
	steps := func(inputID string) []peerStep {
		return []peerStep{
			{On: `"method":"session/create"`, Send: zcodeSnapshotFrame("s-1", zcodeSettings)},
			{On: `"method":"session/subscribe"`, Send: `{"id": "@ID@", "result": {"sessionId": "s-1"}}`},
			{On: `"method":"session/send"`, Send: `{"id": "@ID@", "result": {"sessionId": "s-1", "accepted": true}}`},
			{On: `"method":"session/send"`, Send: zcodeEventLine("s-1", 1, "turn.started", "t-1",
				zcodeTurnPayload(inputID, ""))},
			{On: `"method":"session/send"`, Semantics: map[string]any{"status": "PASS", "summary": "observed"}, Send: zcodeEventLine("s-1", 2, "turn.completed", "t-1",
				zcodeTurnPayload(inputID, `, "resultType": "success", "response": `+zcodeTestResponseJSON))},
			{On: `"method":"session/close"`, Send: `{"id": "@ID@", "result": {}}`},
		}
	}
	scenario := newZcodeScenario(t, steps, nil)
	var errout strings.Builder
	code := 0
	captureNativeStdout(t, func() { code = RunNative(scenario.directory, &errout, ExecutionServices{}) })
	if code != 0 {
		t.Fatalf("code = %d, stderr = %q", code, errout.String())
	}
	if policy := readTestFileBytes(t, filepath.Join(scenario.directory, "tool-policy.json")); string(policy) !=
		`{"allowed":["mcp__gatetasks__workspace","mcp__gatetasks__submit_semantics","AskUserQuestion"],"read_only":true}` {
		t.Fatalf("tool-policy.json = %s", policy)
	}
	sourceValue, err := readJSONFile(filepath.Join(scenario.directory, "native-source.json"))
	if err != nil {
		t.Fatal(err)
	}
	source := objectOrEmpty(sourceValue)
	if _, present := source["permission_mode"]; present {
		t.Fatalf("read-only source must not carry a mode: %v", source)
	}
	echo := readTestFile(t, scenario.echoPath)
	if !strings.Contains(echo, `"toolAllowlist":["mcp__gatetasks__workspace","mcp__gatetasks__submit_semantics","AskUserQuestion"]`) {
		t.Fatalf("create must carry the allowlist:\n%s", echo)
	}
	frames := strings.Split(strings.TrimSpace(echo), "\n")
	registered := false
	for _, frame := range frames {
		value := decodeTestJSON(t, frame)
		if getOf(value, "method") != "session/create" {
			continue
		}
		servers := listOf(getOf(getOf(value, "params"), "mcpServers"))
		executable, err := os.Executable()
		if err != nil {
			t.Fatal(err)
		}
		registered = len(servers) == 1 && getOf(servers[0], "command") == executable && proofcodec.ValuesEqual(getOf(servers[0], "args"), []any{"harness", "native-tools", scenario.directory})
	}
	if !registered {
		t.Fatalf("create did not register original job tool endpoint: %s", echo)
	}
	if strings.Contains(echo, `"method":"session/setMode"`) {
		t.Fatalf("a read-only session must not declare a mode:\n%s", echo)
	}
}

// TestZcodeExecuteProbe pins the probe path: no prompt, the close before the
// report, model_calls 0, and mcp_auth taken from the recorded interactions.
func TestZcodeExecuteProbe(t *testing.T) {
	steps := func(string) []peerStep {
		return []peerStep{
			// The host asks for the desktop authentication port before anything
			// else; the probe report names that answer.
			{Send: `{"id": "auth-1", "method": "interaction/requestOfficialMcpAuthHeaders", "params": {}}`},
			{On: `"method":"session/create"`, Send: zcodeSnapshotFrame("s-1", zcodeSettings)},
			{On: `"method":"session/close"`, Send: `{"id": "@ID@", "result": {}}`},
		}
	}
	scenario := newZcodeScenario(t, steps, func(request map[string]any) {
		request["probe"] = true
	})
	var errout strings.Builder
	code := 0
	stdout := captureNativeStdout(t, func() { code = RunNative(scenario.directory, &errout, ExecutionServices{}) })
	if code != 0 {
		t.Fatalf("code = %d, stderr = %q", code, errout.String())
	}
	value := objectOrEmpty(decodeTestJSON(t, stdout))
	if textOf(value["model_calls"]) != "0" || textOf(value["native_tools"]) != "not_verified" ||
		textOf(value["mcp_auth"]) != "unavailable" || textOf(value["provider"]) != "zcode" {
		t.Fatalf("probe report = %v", value)
	}
	if !proofcodec.ValuesEqual(value["protocol"], map[string]any{"name": "ZCode Protocol", "version": jsonNumber("1")}) {
		t.Fatalf("protocol = %v", value["protocol"])
	}
	if !proofcodec.ValuesEqual(value["interactions"], []any{map[string]any{
		"method": "interaction/requestOfficialMcpAuthHeaders", "status": "official_auth_unavailable"}}) {
		t.Fatalf("interactions = %v", value["interactions"])
	}
	echo := readTestFile(t, scenario.echoPath)
	if strings.Contains(echo, `"method":"session/send"`) {
		t.Fatalf("a probe must not send a prompt:\n%s", echo)
	}
	if strings.Index(echo, `"method":"session/close"`) < strings.Index(echo, `"method":"session/create"`) {
		t.Fatalf("close must follow create:\n%s", echo)
	}
	if !strings.Contains(echo, `"titleGenerationEnabled":false`) {
		t.Fatalf("create must disable title generation:\n%s", echo)
	}
	if _, statErr := os.Stat(filepath.Join(scenario.directory, "source.json")); !os.IsNotExist(statErr) {
		t.Fatal("a probe must not land source.json")
	}
}

// TestZcodeExecuteSetModeBoundary pins the mode discipline: a NEW session
// declares no mode at all unless the request's permission_mode names one; a
// named mode is declared once with a readback that must confirm it (a
// mismatch is refused, with no tool policy landed); a resumed session is
// never switched.
func TestZcodeExecuteSetModeBoundary(t *testing.T) {
	t.Run("no requested mode", func(t *testing.T) {
		scenario := newZcodeScenario(t, zcodeSuccessSteps, func(request map[string]any) {
			request["read_only"] = false
		})
		var errout strings.Builder
		code := 0
		captureNativeStdout(t, func() { code = RunNative(scenario.directory, &errout, ExecutionServices{}) })
		if code != 0 {
			t.Fatalf("code = %d, stderr = %q", code, errout.String())
		}
		echo := readTestFile(t, scenario.echoPath)
		if strings.Contains(echo, `"method":"session/setMode"`) {
			t.Fatalf("an unrequested mode must not be declared:\n%s", echo)
		}
		// The evidence mode is the snapshot's own readback, not a declared
		// value.
		if policy := readTestFileBytes(t, filepath.Join(scenario.directory, "tool-policy.json")); string(policy) !=
			`{"permission_mode":"default","read_only":false}` {
			t.Fatalf("tool-policy.json = %s", policy)
		}
	})

	t.Run("readback refused", func(t *testing.T) {
		steps := func(string) []peerStep {
			return []peerStep{
				{On: `"method":"session/create"`, Send: zcodeSnapshotFrame("s-1", zcodeSettings)},
				{On: `"method":"session/subscribe"`, Send: `{"id": "@ID@", "result": {"sessionId": "s-1"}}`},
				{On: `"method":"session/setMode"`, Send: `{"id": "@ID@", "result": {"settings": {"mode": {"current": "build"}}}}`},
				{On: `"method":"session/close"`, Send: `{"id": "@ID@", "result": {}}`},
			}
		}
		scenario := newZcodeScenario(t, steps, func(request map[string]any) {
			request["read_only"] = false
			request["options"] = map[string]any{"permission_mode": "yolo"}
		})
		var errout strings.Builder
		code := 0
		captureNativeStdout(t, func() { code = RunNative(scenario.directory, &errout, ExecutionServices{}) })
		if code != 1 {
			t.Fatalf("code = %d", code)
		}
		if got := nativeRecordError(t, scenario.directory); got !=
			"RuntimeBlocked: ZCODE_CONFIG: permission mode was not applied" {
			t.Fatalf("error = %q", got)
		}
		if _, statErr := os.Stat(filepath.Join(scenario.directory, "tool-policy.json")); !os.IsNotExist(statErr) {
			t.Fatal("a refused mode must not land tool-policy.json")
		}
	})

	t.Run("requested mode is declared", func(t *testing.T) {
		// The request names a mode; the peer's setMode readback answers the
		// same value.
		steps := func(inputID string) []peerStep {
			return []peerStep{
				{On: `"method":"session/create"`, Send: zcodeSnapshotFrame("s-1", zcodeSettings)},
				{On: `"method":"session/subscribe"`, Send: `{"id": "@ID@", "result": {"sessionId": "s-1"}}`},
				{On: `"method":"session/setMode"`, Send: `{"id": "@ID@", "result": {"settings": {"mode": {"current": "yolo"}}}}`},
				{On: `"method":"session/send"`, Send: `{"id": "@ID@", "result": {"sessionId": "s-1", "accepted": true}}`},
				{On: `"method":"session/send"`, Send: zcodeEventLine("s-1", 1, "turn.started", "t-1",
					zcodeTurnPayload(inputID, ""))},
				{On: `"method":"session/send"`, Semantics: map[string]any{"status": "PASS", "summary": "observed"}, Send: zcodeEventLine("s-1", 2, "turn.completed", "t-1",
					zcodeTurnPayload(inputID, `, "resultType": "success", "response": `+zcodeTestResponseJSON))},
				{On: `"method":"session/close"`, Send: `{"id": "@ID@", "result": {}}`},
			}
		}
		scenario := newZcodeScenario(t, steps, func(request map[string]any) {
			request["read_only"] = false
			request["options"] = map[string]any{"permission_mode": "yolo"}
		})
		var errout strings.Builder
		code := 0
		captureNativeStdout(t, func() { code = RunNative(scenario.directory, &errout, ExecutionServices{}) })
		if code != 0 {
			t.Fatalf("code = %d, stderr = %q", code, errout.String())
		}
		echo := readTestFile(t, scenario.echoPath)
		setMode := frameByMethod(t, echo, "session/setMode")
		if mode := textOf(objectOrEmpty(setMode["params"])["mode"]); mode != "yolo" {
			t.Fatalf("setMode mode = %q:\n%s", mode, echo)
		}
		// Evidence keeps recording the host's readback, which here equals the
		// requested value.
		if policy := readTestFileBytes(t, filepath.Join(scenario.directory, "tool-policy.json")); string(policy) !=
			`{"permission_mode":"yolo","read_only":false}` {
			t.Fatalf("tool-policy.json = %s", policy)
		}
		sourceValue, err := readJSONFile(filepath.Join(scenario.directory, "native-source.json"))
		if err != nil {
			t.Fatal(err)
		}
		if mode := objectOrEmpty(sourceValue)["permission_mode"]; !proofcodec.ValuesEqual(mode, "yolo") {
			t.Fatalf("native-source mode = %v", mode)
		}
	})

	t.Run("resume keeps the snapshot mode", func(t *testing.T) {
		steps := func(inputID string) []peerStep {
			return []peerStep{
				{On: `"method":"session/resume"`, Send: zcodeSnapshotFrame("s-1",
					`{"model": {"current": {"providerId": "p1", "modelId": "m1"}}, "mode": {"current": "paused"}}`)},
				{On: `"method":"session/subscribe"`, Send: `{"id": "@ID@", "result": {"sessionId": "s-1"}}`},
				{On: `"method":"session/send"`, Send: `{"id": "@ID@", "result": {"sessionId": "s-1", "accepted": true}}`},
				{On: `"method":"session/send"`, Send: zcodeEventLine("s-1", 1, "turn.started", "t-9",
					zcodeTurnPayload(inputID, ""))},
				{On: `"method":"session/send"`, Semantics: map[string]any{"status": "PASS", "summary": "observed"}, Send: zcodeEventLine("s-1", 2, "turn.completed", "t-9",
					zcodeTurnPayload(inputID, `, "resultType": "success", "response": `+zcodeTestResponseJSON))},
				{On: `"method":"session/close"`, Send: `{"id": "@ID@", "result": {}}`},
			}
		}
		scenario := newZcodeScenario(t, steps, func(request map[string]any) {
			request["read_only"] = false
			request["identity"] = "s-1"
		})
		var errout strings.Builder
		code := 0
		captureNativeStdout(t, func() { code = RunNative(scenario.directory, &errout, ExecutionServices{}) })
		if code != 0 {
			t.Fatalf("code = %d, stderr = %q", code, errout.String())
		}
		echo := readTestFile(t, scenario.echoPath)
		if strings.Contains(echo, `"method":"session/setMode"`) {
			t.Fatalf("a resumed session must never switch modes:\n%s", echo)
		}
		if policy := readTestFileBytes(t, filepath.Join(scenario.directory, "tool-policy.json")); string(policy) !=
			`{"permission_mode":"paused","read_only":false}` {
			t.Fatalf("tool-policy.json = %s", policy)
		}
		sourceValue, err := readJSONFile(filepath.Join(scenario.directory, "native-source.json"))
		if err != nil {
			t.Fatal(err)
		}
		source := objectOrEmpty(sourceValue)
		if !proofcodec.ValuesEqual(source["permission_mode"], "paused") {
			t.Fatalf("native-source mode = %v", source["permission_mode"])
		}
		if textOf(source["inputId"]) != scenario.inputID {
			t.Fatalf("inputId = %v", source["inputId"])
		}
	})
}

// TestZcodeExecuteSelection pins the selection mechanism through the peer:
// the requested exact reference is applied with its advertised reasoning
// level, and every unapplied or unavailable value is refused without
// fallback (合同选型机制各拒绝分支).
func TestZcodeExecuteSelection(t *testing.T) {
	appliedSettings := `{"model": {"current": {"providerId": "p1", "modelId": "m0"}, "available": [` +
		`{"ref": {"providerId": "p1", "modelId": "m0"}}, ` +
		`{"ref": {"providerId": "p1", "modelId": "m1"}, "reasoning": {"levels": [{"value": "high"}, {"value": "low"}], "defaultLevel": "low"}}]}, ` +
		`"thoughtLevel": {"current": "low"}, "mode": {"current": "default"}}`
	appliedSteps := func(setModelReply, setThoughtReply string) func(string) []peerStep {
		return func(inputID string) []peerStep {
			return []peerStep{
				{On: `"method":"session/create"`, Send: zcodeSnapshotFrame("s-1", appliedSettings)},
				{On: `"method":"session/setModel"`, Send: setModelReply},
				{On: `"method":"session/setThoughtLevel"`, Send: setThoughtReply},
				{On: `"method":"session/close"`, Send: `{"id": "@ID@", "result": {}}`},
				{On: `"method":"session/subscribe"`, Send: `{"id": "@ID@", "result": {"sessionId": "s-1"}}`},
				{On: `"method":"session/send"`, Send: `{"id": "@ID@", "result": {"sessionId": "s-1", "accepted": true}}`},
				{On: `"method":"session/send"`, Send: zcodeEventLine("s-1", 1, "turn.started", "t-1",
					zcodeTurnPayload(inputID, ""))},
				{On: `"method":"session/send"`, Semantics: map[string]any{"status": "PASS", "summary": "observed"}, Send: zcodeEventLine("s-1", 2, "turn.completed", "t-1",
					zcodeTurnPayload(inputID, `, "resultType": "success", "response": `+zcodeTestResponseJSON))},
				{On: `"method":"session/close"`, Send: `{"id": "@ID@", "result": {}}`},
			}
		}
	}
	// The real host answers every readback with the full settings block.
	setModelApplied := `{"id": "@ID@", "result": {"settings": {"model": {"current": {"providerId": "p1", "modelId": "m1"}}, "thoughtLevel": {"current": "low"}}}}`
	setThoughtApplied := `{"id": "@ID@", "result": {"settings": {"model": {"current": {"providerId": "p1", "modelId": "m1"}}, "thoughtLevel": {"current": "high"}}}}`
	setModelIgnored := `{"id": "@ID@", "result": {"settings": {"model": {"current": {"providerId": "p1", "modelId": "m0"}}, "thoughtLevel": {"current": "low"}}}}`
	setThoughtIgnored := `{"id": "@ID@", "result": {"settings": {"model": {"current": {"providerId": "p1", "modelId": "m1"}}, "thoughtLevel": {"current": "low"}}}}`
	// A settings block with no entries is not a readback: the snapshot's
	// selection stays the recorded one.
	setModelEmptySettings := `{"id": "@ID@", "result": {"settings": {}}}`
	noCurrentSettings := `{"model": {"current": null, "available": [{"ref": {"providerId": "p1", "modelId": "m1"}}]}, "mode": {"current": "default"}}`
	noCurrentSteps := func(string) []peerStep {
		return []peerStep{
			{On: `"method":"session/create"`, Send: zcodeSnapshotFrame("s-1", noCurrentSettings)},
			{On: `"method":"session/close"`, Send: `{"id": "@ID@", "result": {}}`},
		}
	}
	// An empty catalogue waits for a populated report or the original connection failure.
	nothingAdvertisedSettings := `{"model": {"current": {"providerId": "p1", "modelId": "m0"}, "available": []}, ` +
		`"thoughtLevel": {"current": "low"}, "mode": {"current": "default"}}`
	nothingAdvertisedSteps := func(string) []peerStep {
		return []peerStep{
			{On: `"method":"session/create"`, Send: zcodeSnapshotFrame("s-1", nothingAdvertisedSettings)},
			{On: `"method":"session/read"`, Send: zcodeSnapshotFrame("s-1", nothingAdvertisedSettings)},
			{On: `"method":"session/read"`, SleepSecs: 0.01, Close: true},
			{On: `"method":"session/close"`, Send: `{"id": "@ID@", "result": {}}`},
		}
	}

	t.Run("applied with the advertised level", func(t *testing.T) {
		scenario := newZcodeScenario(t, appliedSteps(setModelApplied, setThoughtApplied),
			func(request map[string]any) {
				request["read_only"] = false
				request["model"] = `{"providerId": "p1", "modelId": "m1"}`
				request["reasoning_effort"] = "high"
			})
		var errout strings.Builder
		code := 0
		stdout := captureNativeStdout(t, func() { code = RunNative(scenario.directory, &errout, ExecutionServices{}) })
		if code != 0 {
			t.Fatalf("code = %d, stderr = %q", code, errout.String())
		}
		if !proofcodec.ValuesEqual(objectOrEmpty(decodeTestJSON(t, stdout))["selection"], map[string]any{
			"model":            `{"modelId":"m1","providerId":"p1"}`,
			"reasoning_effort": "high",
		}) {
			t.Fatalf("selection = %s", stdout)
		}
		echo := readTestFile(t, scenario.echoPath)
		setModel := frameByMethod(t, echo, "session/setModel")
		model := objectOrEmpty(setModel["params"])["model"]
		// The requested effort rides with the exact reference; the advertised
		// default applies only when none was asked for (unit-pinned above).
		// This object with an advertised options.reasoningLevel is the only
		// model shape the 2026-09-19 host accepts (probed: a string model is
		// rejected by the method's params schema and an object without
		// options by the registry itself).
		if !proofcodec.ValuesEqual(model, decodeTestJSON(t, `{"modelId": "m1", "options": {"reasoningLevel": "high"}, "providerId": "p1"}`)) {
			t.Fatalf("setModel model = %v", model)
		}
		if !strings.Contains(echo, `"persistAsWorkspaceLastUsed":false`) {
			t.Fatalf("setModel must not persist:\n%s", echo)
		}
		setThought := frameByMethod(t, echo, "session/setThoughtLevel")
		if textOf(objectOrEmpty(setThought["params"])["thoughtLevel"]) != "high" {
			t.Fatalf("setThoughtLevel params = %v", setThought["params"])
		}
	})

	cases := []struct {
		name      string
		steps     func(string) []peerStep
		customize func(request map[string]any)
		want      string
		noFrame   string
	}{
		{"not advertised", appliedSteps(setModelApplied, setThoughtApplied),
			func(request map[string]any) {
				request["read_only"] = false
				request["model"] = `{"providerId": "p9", "modelId": "m9"}`
			},
			"RuntimeBlocked: ZCODE_CONFIG: requested exact provider/model is not advertised; no fallback",
			"session/setModel"},
		{"empty catalogue preserves connection failure", nothingAdvertisedSteps,
			func(request map[string]any) {
				request["read_only"] = false
				request["model"] = `{"providerId": "p1", "modelId": "m1"}`
			},
			"RuntimeBlocked: ZCODE_TRANSPORT: Native output closed",
			"session/setModel"},
		{"model not applied", appliedSteps(setModelIgnored, setThoughtApplied),
			func(request map[string]any) {
				request["read_only"] = false
				request["model"] = `{"providerId": "p1", "modelId": "m1"}`
			},
			"RuntimeBlocked: ZCODE_CONFIG: requested selection was not applied", ""},
		{"empty settings readback is no readback", appliedSteps(setModelEmptySettings, setThoughtApplied),
			func(request map[string]any) {
				request["read_only"] = false
				request["model"] = `{"providerId": "p1", "modelId": "m1"}`
			},
			"RuntimeBlocked: ZCODE_CONFIG: requested selection was not applied", ""},
		{"thought level not applied", appliedSteps(setModelApplied, setThoughtIgnored),
			func(request map[string]any) {
				request["read_only"] = false
				request["model"] = `{"providerId": "p1", "modelId": "m1"}`
				request["reasoning_effort"] = "high"
			},
			"RuntimeBlocked: ZCODE_CONFIG: reasoning setting was not applied", ""},
		{"native selected model missing", noCurrentSteps,
			func(request map[string]any) { request["read_only"] = false },
			"RuntimeBlocked: ZCODE_CONFIG: native selected model missing", ""},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			scenario := newZcodeScenario(t, tc.steps, tc.customize)
			var errout strings.Builder
			code := 0
			stdout := captureNativeStdout(t, func() { code = RunNative(scenario.directory, &errout, ExecutionServices{}) })
			if code != 1 || stdout != "" {
				t.Fatalf("code = %d stdout = %q", code, stdout)
			}
			if got := nativeRecordError(t, scenario.directory); got != tc.want {
				t.Fatalf("error = %q, want %q", got, tc.want)
			}
			if tc.noFrame != "" {
				if echo := readTestFile(t, scenario.echoPath); strings.Contains(
					echo, `"method":"`+tc.noFrame+`"`) {
					t.Fatalf("a refused selection must not fire %s:\n%s", tc.noFrame, echo)
				}
			}
		})
	}
}

// TestZcodeExecuteDeliverAccountProviders pins the overlay handover: native
// readiness precedes the delivery, the host's answer is read back and
// recorded, and an answer that does not confirm the overlay is refused.
func TestZcodeExecuteDeliverAccountProviders(t *testing.T) {
	packageRoot := nativeTestPackage(t)
	helper := filepath.Join(packageRoot, "internal", "harness", zcodeCredentialHelper)
	data := t.TempDir()
	if err := os.MkdirAll(filepath.Join(data, ".zcode", "v2"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(data, ".zcode", "v2", "credentials.json"),
		[]byte(`{"account-provider:p1:identity":"u1","account-provider:coding-plan:p1:account:u1:api-key": "cipher"}`), 0o644); err != nil {
		t.Fatal(err)
	}
	catalogue := filepath.Join(t.TempDir(), "zcode-builtin.json")
	if err := os.WriteFile(catalogue, []byte(`{"revision": 7, "config": {"providerConfigRules": {"providerRules": [
		{"providerId": "p1", "config": {"access": {"type": "zhipu-account", "accountType": "zhipu", "mode": "coding-plan"}}}]}}}`),
		0o644); err != nil {
		t.Fatal(err)
	}
	t.Setenv("ZCODE_DATA_BASE_DIR", data)

	baseSteps := func(reply string) func(string) []peerStep {
		return func(inputID string) []peerStep {
			return []peerStep{
				{On: `"method":"runtime/capabilities"`, Send: `{"id": "@ID@", "result": {"independentPlanState": true}}`},
				{On: `"method":"provider/updateAccountConfig"`, Send: reply},
				{On: `"method":"session/create"`, Send: zcodeSnapshotFrame("s-1", zcodeSettings)},
				{On: `"method":"session/subscribe"`, Send: `{"id": "@ID@", "result": {"sessionId": "s-1"}}`},
				{On: `"method":"session/close"`, Send: `{"id": "@ID@", "result": {}}`},
				{On: `"method":"session/send"`, Send: `{"id": "@ID@", "result": {"sessionId": "s-1", "accepted": true}}`},
				{On: `"method":"session/send"`, Send: zcodeEventLine("s-1", 1, "turn.started", "t-1",
					zcodeTurnPayload(inputID, ""))},
				{On: `"method":"session/send"`, Semantics: map[string]any{"status": "PASS", "summary": "observed"}, Send: zcodeEventLine("s-1", 2, "turn.completed", "t-1",
					zcodeTurnPayload(inputID, `, "resultType": "success", "response": `+zcodeTestResponseJSON))},
				{On: `"method":"session/close"`, Send: `{"id": "@ID@", "result": {}}`},
			}
		}
	}
	pin := func(request map[string]any) {
		request["read_only"] = false
		binding := objectOrEmpty(request["binding"])
		binding["cataloguePinned"] = true
		binding["environment"] = map[string]any{zcodeBuiltinCatalogueEnv: catalogue, "ZCODE_DATA_BASE_DIR": data, zcodeCredentialHelperEnv: filepath.Join(data, ".zcode", "v2", zcodeCredentialsFile)}
	}
	accountScenario := func(steps func(string) []peerStep) *zcodeScenario {
		scenario := newZcodeScenario(t, steps, pin)
		binding := zcodeTestNodePeer(t, scenario, data, helper)
		binding["cataloguePinned"] = true
		binding["environment"].(map[string]any)[zcodeBuiltinCatalogueEnv] = catalogue
		scenario.request["binding"] = binding
		if err := writeAtomicJSON(filepath.Join(scenario.directory, "native-request.json"), scenario.request); err != nil {
			t.Fatal(err)
		}
		return scenario
	}

	scenario := accountScenario(baseSteps(`{"id": "@ID@", "result": {"status": "received", "providerCount": 1}}`))
	var errout strings.Builder
	code := 0
	captureNativeStdout(t, func() { code = RunNative(scenario.directory, &errout, ExecutionServices{}) })
	if code != 0 {
		t.Fatalf("code = %d, stderr = %q", code, errout.String())
	}
	record, err := readJSONFile(filepath.Join(scenario.directory, "account-provider.json"))
	if err != nil {
		t.Fatal(err)
	}
	resolved, err := filepath.Abs(catalogue)
	if err != nil {
		t.Fatal(err)
	}
	if !proofcodec.ValuesEqual(record, map[string]any{
		"catalogue": catalogue, "based_on": "zcode-builtin:7:" + zcodePathHash(t, resolved),
		"providers": []any{"p1"}, "current": "p1", "current_source": "provisioning-order",
		"status": "received", "provider_count": jsonNumber("1"), "source": "host credential index",
	}) {
		t.Fatalf("account-provider.json = %v", record)
	}
	echo := readTestFile(t, scenario.echoPath)
	ready := strings.Index(echo, `"method":"runtime/capabilities"`)
	overlay := strings.Index(echo, `"method":"provider/updateAccountConfig"`)
	created := strings.Index(echo, `"method":"session/create"`)
	if ready < 0 || overlay < ready || created < overlay {
		t.Fatalf("native readiness and overlay must precede the session:\n%s", echo)
	}
	if !strings.Contains(echo, `"basedOnZCodeBuiltinRevision":"zcode-builtin:7:`+
		zcodePathHash(t, resolved)+`"`) {
		t.Fatalf("the delivery must carry the revision:\n%s", echo)
	}

	scenario = accountScenario(baseSteps(`{"id": "@ID@", "result": {"status": "received", "providerCount": 2}}`))
	errout.Reset()
	captureNativeStdout(t, func() { code = RunNative(scenario.directory, &errout, ExecutionServices{}) })
	if code != 1 {
		t.Fatalf("code = %d", code)
	}
	if got := nativeRecordError(t, scenario.directory); got != "RuntimeBlocked: ZCODE_ACCOUNT_CONFIG: the host did not "+
		`accept the account provider configuration: {"providerCount":2,"status":"received"}` {
		t.Fatalf("error = %q", got)
	}

	scenario = accountScenario(func(string) []peerStep {
		return []peerStep{{On: `"method":"runtime/capabilities"`, Send: `{"id":"@ID@","error":{"code":-32603,"message":"native bootstrap unavailable"}}`}}
	})
	errout.Reset()
	captureNativeStdout(t, func() { code = RunNative(scenario.directory, &errout, ExecutionServices{}) })
	if code != 1 || !strings.Contains(nativeRecordError(t, scenario.directory), "native bootstrap unavailable") {
		t.Fatalf("native readiness failure: code=%d stderr=%s", code, errout.String())
	}
	echo = readTestFile(t, scenario.echoPath)
	if strings.Contains(echo, `"method":"provider/updateAccountConfig"`) || strings.Contains(echo, `"method":"session/create"`) {
		t.Fatalf("failed readiness reached overlay or session:\n%s", echo)
	}
}

// TestZcodeExecuteInteractionHeldAndInvalidated pins the held-interaction
// boundary: the
// reverse permission request is held pending (no reply frame ever), survives
// the whole sequence, and is invalidated when the transport closes - the
// probe report and the run still complete, because a user decision waiting is
// not a failure.
func TestZcodeExecuteInteractionHeldAndInvalidated(t *testing.T) {
	steps := func(string) []peerStep {
		return []peerStep{
			{Send: `{"id": "server-7", "method": "interaction/requestPermission", "params": {"requestId": "req-1", "sessionId": "s-1", "toolCallId": "tc-1", "toolName": "Bash", "reason": "run a tool", "riskLevel": "medium", "input": {"command": "ls"}, "options": [{"optionId": "allow_once", "kind": "allow_once", "name": "Allow once", "response": {"decision": "allow", "reason": "Approved once"}}, {"optionId": "deny", "kind": "deny", "name": "Deny", "response": {"decision": "deny"}}]}}`},
			{On: `"method":"session/create"`, Send: zcodeSnapshotFrame("s-1", zcodeSettings)},
			{On: `"method":"session/close"`, Send: `{"id": "@ID@", "result": {}}`},
		}
	}
	scenario := newZcodeScenario(t, steps, func(request map[string]any) { request["probe"] = true })
	var errout strings.Builder
	code := 0
	stdout := captureNativeStdout(t, func() { code = RunNative(scenario.directory, &errout, ExecutionServices{}) })
	if code != 0 {
		t.Fatalf("code = %d stderr = %q", code, errout.String())
	}
	echo := readTestFile(t, scenario.echoPath)
	if strings.Contains(echo, `"id":"server-7"`) {
		t.Fatalf("a user decision was answered:\n%s", echo)
	}
	pendings, err := readJSONFile(filepath.Join(scenario.directory, "interaction-pending.json"))
	if err != nil {
		t.Fatal(err)
	}
	records := listOf(pendings)
	if len(records) != 1 {
		t.Fatalf("pending records = %s", mustCanonical(t, pendings))
	}
	record := objectOrEmpty(records[0])
	if textOf(record["request_id"]) != "req-1" || textOf(record["status"]) != "invalidated" ||
		textOf(record["summary"]) != "Bash: run a tool" {
		t.Fatalf("pending record = %s", mustCanonical(t, record))
	}
	// The approved operation persists verbatim: the host's tool name and its
	// own input record.
	if textOf(record["toolName"]) != "Bash" || !proofcodec.ValuesEqual(record["input"], map[string]any{"command": "ls"}) {
		t.Fatalf("the operation must persist verbatim: %s", mustCanonical(t, record))
	}
	// The probe report itself records the held request's lifecycle.
	if !strings.Contains(stdout, `"request_id":"req-1"`) {
		t.Fatalf("probe report = %s", stdout)
	}
}

// TestZcodeExecuteRuntimeHeadersCredential pins the one machine-answered
// interaction through a real peer: the credential reaches the protocol reply
// and no evidence file. Skipped when node is absent.
func TestZcodeExecuteRuntimeHeadersCredential(t *testing.T) {
	node, err := exec.LookPath("node")
	if err != nil {
		t.Skip("node is not available")
	}
	steps := func(string) []peerStep {
		return []peerStep{
			{Send: `{"id": "hdr-1", "method": "interaction/requestProviderRuntimeHeaders", "params": {"providerId": "p1"}}`},
			{On: `"method":"session/create"`, Send: zcodeSnapshotFrame("s-1", zcodeSettings)},
			{On: `"method":"session/close"`, Send: `{"id": "@ID@", "result": {}}`},
		}
	}
	if testkit.RunNativePackageTest(t) {
		return
	}
	scenario := newZcodeScenario(t, steps, func(request map[string]any) { request["probe"] = true })
	root, err := nativePackageRoot(scenario.directory)
	if err != nil {
		t.Fatal(err)
	}
	packageDir := filepath.Join(root, "internal", "harness")
	if err := os.MkdirAll(packageDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(packageDir, zcodeCredentialHelper),
		[]byte("process.stdout.write(JSON.stringify({secret: 'key-for-' + process.argv[2], expiresAt: 0}));\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	store := filepath.Join(t.TempDir(), "credentials.json")
	if err := os.WriteFile(store, []byte(`{"account-provider:coding-plan:p1:account:u1:api-key": "cipher"}`), 0o644); err != nil {
		t.Fatal(err)
	}
	t.Setenv(zcodeCredentialHelperEnv, store)
	launch := objectOrEmpty(getOf(scenario.request["binding"], "launch"))
	peer, script := textOf(launch["executable"]), textOf(launch["script"])
	wrapper := filepath.Join(filepath.Dir(peer), "node")
	quote := func(value string) string { return "'" + strings.ReplaceAll(value, "'", "'\\''") + "'" }
	helper := filepath.Join(packageDir, zcodeCredentialHelper)
	data := t.TempDir()
	format, err := json.Marshal([]string{zcodeAccountKeyPrefix, zcodeAccountKeyInfix, zcodeAccountKeySuffix, zcodeAccountIdentityPrefix, zcodeAccountIdentitySuffix, filepath.Join(data, ".zcode", "v2", zcodeSettingFile)})
	if err != nil {
		t.Fatal(err)
	}
	wrapperBody := "#!/bin/sh\ncase \"$1\" in\n" + quote(helper) + ")\n" +
		"[ \"$#\" -eq 7 ] && [ \"$2\" = p1 ] && [ \"$3\" = " + quote(store) + " ] && [ -z \"$4\" ] && [ \"$5\" = " + quote(script) + " ] && [ -z \"$6\" ] && [ \"$7\" = " + quote(string(format)) + " ] || exit 91\n" +
		"exec " + quote(resolveNativePath(node)) + " \"$@\"\n;;\n" + quote(script) + ")\n" +
		"[ \"$#\" -eq 4 ] && [ \"$2\" = --cwd ] && [ \"$3\" = " + quote(scenario.workspace) + " ] && [ \"$4\" = app-server ] || exit 91\n" +
		"exec " + quote(peer) + " \"$@\"\n;;\n*) exit 91 ;;\nesac\n"
	if err := os.WriteFile(wrapper, []byte(wrapperBody), 0700); err != nil {
		t.Fatal(err)
	}
	binding, err := buildCaptureBinding("zcode", map[string]any{"executable": wrapper, "script": script})
	if err != nil {
		t.Fatal(err)
	}
	binding["cataloguePinned"] = false
	binding["environment"] = map[string]any{zcodeCredentialHelperEnv: store, "ZCODE_DATA_BASE_DIR": data}
	scenario.request["binding"] = binding
	if err := writeAtomicJSON(filepath.Join(scenario.directory, "native-request.json"), scenario.request); err != nil {
		t.Fatal(err)
	}
	var errout strings.Builder
	code := 0
	stdout := captureNativeStdout(t, func() { code = RunNative(scenario.directory, &errout, ExecutionServices{}) })
	if code != 0 {
		t.Fatalf("code = %d, stderr = %q", code, errout.String())
	}
	value := objectOrEmpty(decodeTestJSON(t, stdout))
	if len(listOf(value["interactions"])) != 0 {
		t.Fatalf("successful credential reply was mirrored into failure interactions: %v", value["interactions"])
	}
	echo := readTestFile(t, scenario.echoPath)
	if !strings.Contains(echo, `{"id":"hdr-1","result":{"headersApplied":true,"requestAuth":{"apiKey":"key-for-p1"}}}`) {
		t.Fatalf("the credential reply is missing from the echo:\n%s", echo)
	}
	for _, name := range []string{"protocol.jsonl", "host.stderr", "interaction-status.json", "native-events.jsonl"} {
		body, err := os.ReadFile(filepath.Join(scenario.directory, name))
		if name == "interaction-status.json" && os.IsNotExist(err) {
			continue
		}
		if err != nil {
			t.Fatal(err)
		}
		if strings.Contains(string(body), "key-for-p1") {
			t.Fatalf("the credential leaked into %s", name)
		}
	}

}

// Turn completion remains bound to the original input while the native host
// alternates progress messages and quiet intervals longer than its RPC budget.
func TestZcodeTurnWaitsForItsTerminalEvent(t *testing.T) {
	steps := func(inputID string) []peerStep {
		script := zcodeSuccessSteps(inputID)
		script[3].SleepSecs = 0.1
		script[4].SleepSecs = 0.1
		script[5].SleepSecs = 0.1
		return script
	}
	scenario := newZcodeScenario(t, steps, nil)
	req, err := zcodeParseRequest(scenario.request, scenario.directory)
	if err != nil {
		t.Fatal(err)
	}
	session, err := zcodeOpenSession(req, scenario.directory, false)
	if err != nil {
		t.Fatal(err)
	}
	defer session.close()
	if err := session.prepareTurn(req); err != nil {
		t.Fatal(err)
	}
	if err := session.sendTurn(scenario.request); err != nil {
		t.Fatal(err)
	}
	// This is the operation ACK budget, not an execution deadline.
	session.client.client.hooks.defaultTimeout = 10 * time.Millisecond
	if err := session.awaitTurn(nil); err != nil {
		t.Fatal(err)
	}
	session.client.client.hooks.defaultTimeout = 60 * time.Second
	if _, err := session.client.request("session/close", map[string]any{"sessionId": session.identity}); err != nil {
		t.Fatal(err)
	}
	session.attached = false
	source, err := zcodeNative.publish(scenario.directory, ExecutionServices{})
	if err != nil {
		t.Fatal(err)
	}
	if source["identity"] != "s-1" || source["native_turn"] != "t-1" || source["input_id"] != scenario.inputID {
		t.Fatalf("wrong native responsibility: %v", source)
	}
	if !proofcodec.ValuesEqual(source["files"], proofsOf(t, scenario.directory, append(append([]string{}, nativeSourceFiles...), worker.ToolCallsFile, nativeToolContextFile))) || readTestFile(t, filepath.Join(scenario.directory, "answer.json")) != `{"status":"PASS","summary":"observed"}` {
		t.Fatal("terminal receipt lost its original semantic submission evidence")
	}
	observed, err := zcodeObserve(scenario.directory, ExecutionServices{})
	if err != nil || !proofcodec.ValuesEqual(observed, source) {
		t.Fatalf("original observation differs: %v %v", observed, err)
	}
}

func TestZcodeIncompleteTurnPreservesTransportFailure(t *testing.T) {
	if testkit.RunNativePackageTest(t) {
		return
	}
	scenario := newZcodeScenario(t, func(inputID string) []peerStep {
		steps := zcodeSuccessSteps(inputID)
		steps[5] = peerStep{On: `"method":"session/send"`, SleepSecs: 0.1, Close: true}
		return steps
	}, nil)
	var errout strings.Builder
	code := 0
	captureNativeStdout(t, func() { code = RunNative(scenario.directory, &errout, ExecutionServices{}) })
	if code != 1 || nativeRecordError(t, scenario.directory) != "RuntimeBlocked: ZCODE_TRANSPORT: Native output closed" {
		t.Fatalf("incomplete native execution: code=%d stderr=%s", code, errout.String())
	}
	for _, name := range []string{"source.json", "answer.json"} {
		if _, err := os.Stat(filepath.Join(scenario.directory, name)); !os.IsNotExist(err) {
			t.Fatalf("transport closure fabricated %s", name)
		}
	}
}

// TestZcodeExecuteRefusals pins the remaining refusal ladder of the sequence
// (合同错误文本表).
func TestZcodeExecuteRefusals(t *testing.T) {
	wrongProtocol := func(string) []peerStep {
		return []peerStep{
			{On: `"method":"session/create"`, Send: `{"id": "@ID@", "result": {"protocol": {"name": "Other Protocol", "version": 1}, "session": {"sessionId": "s-1"}}}`},
		}
	}
	missingIdentity := func(string) []peerStep {
		return []peerStep{
			{On: `"method":"session/create"`, Send: `{"id": "@ID@", "result": {"protocol": {"name": "ZCode Protocol", "version": 1}, "session": {}}}`},
		}
	}
	changedIdentity := func(string) []peerStep {
		return []peerStep{
			{On: `"method":"session/resume"`, Send: zcodeSnapshotFrame("s-9", zcodeSettings)},
			{On: `"method":"session/close"`, Send: `{"id": "@ID@", "result": {}}`},
		}
	}
	subscribeDiffers := zcodeWithStep(zcodeSuccessSteps, 1,
		peerStep{On: `"method":"session/subscribe"`, Send: `{"id": "@ID@", "result": {"sessionId": "s-9"}}`})
	inputRefused := zcodeWithStep(zcodeSuccessSteps, 2,
		peerStep{On: `"method":"session/send"`, Send: `{"id": "@ID@", "result": {"sessionId": "s-1", "accepted": false}}`})

	cases := []struct {
		name      string
		steps     func(string) []peerStep
		customize func(request map[string]any)
		want      string
	}{
		{"protocol mismatch", wrongProtocol, nil,
			`RuntimeBlocked: ZCODE_PROTOCOL: the app-server does not speak ZCode Protocol v1: {"name":"Other Protocol","version":1}`},
		{"identity missing", missingIdentity, nil,
			"RuntimeBlocked: ZCODE_BINDING: missing or changed identity"},
		{"identity changed on resume", changedIdentity, func(request map[string]any) {
			request["identity"] = "s-1"
		}, "RuntimeBlocked: ZCODE_BINDING: missing or changed identity"},
		{"subscription identity differs", subscribeDiffers, func(request map[string]any) {
			request["read_only"] = false
		}, "RuntimeBlocked: ZCODE_BINDING: subscription identity differs"},
		{"input not accepted", inputRefused, func(request map[string]any) {
			request["read_only"] = false
		}, "RuntimeBlocked: ZCODE_BINDING: input not accepted"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			scenario := newZcodeScenario(t, tc.steps, tc.customize)
			var errout strings.Builder
			code := 0
			stdout := captureNativeStdout(t, func() { code = RunNative(scenario.directory, &errout, ExecutionServices{}) })
			if code != 1 || stdout != "" {
				t.Fatalf("code = %d stdout = %q", code, stdout)
			}
			if got := nativeRecordError(t, scenario.directory); got != tc.want {
				t.Fatalf("error = %q, want %q", got, tc.want)
			}
		})
	}
}

// TestZcodeExecuteLongStreamTurn pins the event-release fix end to end: a
// turn that streams 1500 events before its terminal pair still completes
// normally, and the committed evidence carries every streamed event plus the
// terminal pair -- the receipt is materialized from native-events.jsonl, never
// from the receive buffer the loop releases as it consumes.
func TestZcodeExecuteLongStreamTurn(t *testing.T) {
	const streamEvents = 1500
	steps := func(inputID string) []peerStep {
		script := []peerStep{
			{On: `"method":"session/create"`, Send: zcodeSnapshotFrame("s-1", zcodeSettings)},
			{On: `"method":"session/subscribe"`, Send: `{"id": "@ID@", "result": {"sessionId": "s-1"}}`},
			{On: `"method":"session/send"`, Send: `{"id": "@ID@", "result": {"sessionId": "s-1", "accepted": true}}`},
		}
		for seq := 1; seq <= streamEvents; seq++ {
			script = append(script, peerStep{On: `"method":"session/send"`,
				Send: zcodeEventLine("s-1", seq, "assistant/message", "", `{"inputId": "other-input"}`)})
		}
		script = append(script,
			peerStep{On: `"method":"session/send"`, Send: zcodeEventLine("s-1", streamEvents+1,
				"turn.started", "t-1", zcodeTurnPayload(inputID, ""))},
			peerStep{On: `"method":"session/send"`, Semantics: map[string]any{"status": "PASS", "summary": "observed"}, Send: zcodeEventLine("s-1", streamEvents+2,
				"turn.completed", "t-1", zcodeTurnPayload(inputID,
					`, "resultType": "success", "response": `+zcodeTestResponseJSON))},
			peerStep{On: `"method":"session/close"`, Send: `{"id": "@ID@", "result": {}}`},
		)
		return script
	}
	scenario := newZcodeScenario(t, steps, func(request map[string]any) {
		request["read_only"] = false
	})
	var errout strings.Builder
	code := 0
	stdout := captureNativeStdout(t, func() { code = RunNative(scenario.directory, &errout, ExecutionServices{}) })
	if code != 0 {
		t.Fatalf("code = %d, stderr = %q", code, errout.String())
	}
	value := objectOrEmpty(decodeTestJSON(t, stdout))
	if textOf(value["provider"]) != "zcode" || textOf(value["identity"]) != "s-1" ||
		textOf(value["native_turn"]) != "t-1" || textOf(value["input_id"]) != scenario.inputID {
		t.Fatalf("receipt = %v", value)
	}
	if body := readTestFileBytes(t, filepath.Join(scenario.directory, "answer.json")); string(body) != `{"status":"PASS","summary":"observed"}` {
		t.Fatalf("answer.json = %s", body)
	}
	events := readTestFile(t, filepath.Join(scenario.directory, "native-events.jsonl"))
	if lines := strings.Count(events, "\n"); lines != streamEvents+2 {
		t.Fatalf("native-events.jsonl lines = %d, want %d", lines, streamEvents+2)
	}
	for _, line := range strings.Split(strings.TrimSpace(events), "\n") {
		if decoded := decodeTestJSON(t, line); !proofcodec.ValuesEqual(objectOrEmpty(decoded)["sessionId"], "s-1") {
			t.Fatalf("foreign event recorded: %s", line)
		}
	}
}

func TestZcodeExecuteInheritedCatalogueSkipsAccountOverlay(t *testing.T) {
	scenario := newZcodeScenario(t, func(string) []peerStep {
		return []peerStep{
			{On: `"method":"session/create"`, Send: zcodeSnapshotFrame("s-1", zcodeSettings)},
			{On: `"method":"session/close"`, Send: `{"id":"@ID@","result":{}}`},
		}
	}, func(request map[string]any) {
		request["probe"] = true
		binding := objectOrEmpty(request["binding"])
		binding["cataloguePinned"] = false
		binding["environment"] = map[string]any{zcodeBuiltinCatalogueEnv: "host-catalogue.json", zcodePersonalConfigEnv: "host-personal.json", "ZCODE_DATA_BASE_DIR": t.TempDir()}
	})
	var errout strings.Builder
	code := 0
	captureNativeStdout(t, func() { code = RunNative(scenario.directory, &errout, ExecutionServices{}) })
	if code != 0 {
		t.Fatalf("host-owned catalogue changed original probe sequence: %d %s", code, errout.String())
	}
	echo := readTestFile(t, scenario.echoPath)
	if strings.Contains(echo, `"method":"runtime/capabilities"`) || strings.Contains(echo, `"method":"provider/updateAccountConfig"`) {
		t.Fatal("inherited host catalogue triggered launcher account initialization", echo)
	}
	if _, err := os.Stat(filepath.Join(scenario.directory, "account-provider.json")); !os.IsNotExist(err) {
		t.Fatal("inherited host catalogue produced launcher account evidence", err)
	}
}

func TestZcodeProbeAccountOverlayMatchesNativeLoginState(t *testing.T) {
	packageRoot := nativeTestPackage(t)
	helper := filepath.Join(packageRoot, "internal", "harness", zcodeCredentialHelper)
	data := t.TempDir()
	store := filepath.Join(data, ".zcode", "v2", zcodeCredentialsFile)
	if err := os.MkdirAll(filepath.Dir(store), 0700); err != nil {
		t.Fatal(err)
	}
	catalogue := zcodeTestCatalogue(t, "7")
	for _, tc := range []struct {
		name, document, previous string
		entitled                 bool
	}{
		{"login", `{"account-provider:p1:identity":"old","account-provider:coding-plan:p1:account:old:api-key":"old-credential"}`, "", true},
		{"account-switch", `{"account-provider:p1:identity":"current","account-provider:coding-plan:p1:account:old:api-key":"old-credential","account-provider:coding-plan:p1:account:current:api-key":"current-credential"}`, "s-1", true},
		{"logout", `{"account-provider:coding-plan:p1:account:old:api-key":"old-credential"}`, "s-1", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if err := os.WriteFile(store, []byte(tc.document), 0600); err != nil {
				t.Fatal(err)
			}
			scenario := newZcodeScenario(t, func(string) []peerStep {
				method := "session/create"
				if tc.previous != "" {
					method = "session/resume"
				}
				return []peerStep{
					{On: `"method":"runtime/capabilities"`, Send: `{"id":"@ID@","result":{}}`},
					{On: `"method":"provider/updateAccountConfig"`, Send: `{"id":"@ID@","result":{"status":"received","providerCount":1}}`},
					{On: `"method":"` + method + `"`, Send: zcodeSnapshotFrame("s-1", zcodeSettings)},
					{On: `"method":"session/close"`, Send: `{"id":"@ID@","result":{}}`},
				}
			}, func(request map[string]any) {
				request["probe"], request["identity"] = true, tc.previous
			})
			binding := zcodeTestNodePeer(t, scenario, data, helper)
			binding["cataloguePinned"] = true
			binding["environment"].(map[string]any)[zcodeBuiltinCatalogueEnv] = catalogue
			scenario.request["binding"] = binding
			if err := writeAtomicJSON(filepath.Join(scenario.directory, "native-request.json"), scenario.request); err != nil {
				t.Fatal(err)
			}
			var errout strings.Builder
			code := 0
			stdout := captureNativeStdout(t, func() { code = RunNative(scenario.directory, &errout, ExecutionServices{}) })
			if code != 0 {
				t.Fatalf("native probe exit=%d stderr=%s", code, errout.String())
			}
			if getOf(decodeTestJSON(t, stdout), "model_calls") != jsonNumber("0") {
				t.Fatal("protocol probe claimed model execution", stdout)
			}
			wire := readTestFile(t, scenario.echoPath)
			if got := strings.Contains(wire, `"method":"provider/updateAccountConfig"`); got != tc.entitled {
				t.Fatalf("native login entitlement=%t, overlay delivery=%t: %s", tc.entitled, got, wire)
			}
			if tc.entitled {
				record, err := readJSONFile(filepath.Join(scenario.directory, "account-provider.json"))
				if err != nil || !proofcodec.ValuesEqual(getOf(record, "providers"), []any{"p1"}) || !strings.Contains(wire, `"providers":{"p1":{"access":{"entitled":true,"type":"zhipu-account"}}}`) {
					t.Fatalf("actual overlay provider/entitlement differs: %v %v wire=%s", record, err, wire)
				}
			} else if _, err := os.Stat(filepath.Join(scenario.directory, "account-provider.json")); !os.IsNotExist(err) {
				t.Fatal("logged-out account produced availability evidence", err)
			}
		})
	}
}

func TestZcodeCatalogueDoesNotRequireCurrentModel(t *testing.T) {
	settings := `{"model":{"current":null,"available":[{"ref":{"providerId":"p1","modelId":"selected"},"name":"Selected","reasoning":{"levels":[{"value":"native-large"}],"defaultLevel":"native-large"}}]}}`
	s := newZcodeScenario(t, func(string) []peerStep {
		return []peerStep{
			{On: `"method":"session/create"`, Send: zcodeSnapshotFrame("catalogue-session", settings)},
			{On: `"method":"session/close"`, Params: map[string]any{"sessionId": "catalogue-session"}, Send: `{"id":"@ID@","result":{}}`},
		}
	}, func(request map[string]any) {
		request["selection_options"], request["selection_model"] = true, `{"modelId":"selected","providerId":"p1"}`
	})
	result, err := zcodeExecute(s.request, s.directory, true, ExecutionServices{})
	if err != nil {
		t.Fatal(err)
	}
	encoded, err := json.Marshal(result["selection_options"])
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(encoded), "native-large") || strings.Contains(string(encoded), "setModel") {
		t.Fatal("target-specific native reasoning metadata was lost", string(encoded))
	}
	assertSelectionMethods(t, s.echoPath, []string{"session/create", "session/close"})
}
