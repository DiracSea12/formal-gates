package harness

// DSH adapter tests that need no host process: selection parsing, the patch
// shape, observe's evidence contract, recovery eligibility, the lifecycle
// operations (capture/validate/verify-source) and the narrow entry command's
// failure shapes. The ACP execute sequence over a scripted peer lives in
// native_dsh_unix_test.go.

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"maps"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"

	"formal-gates/internal/jsondoc"
	"formal-gates/internal/settings"

	"formal-gates/internal/engine/worker"
)

func writeDSHLookupTarget(t *testing.T, directory string) string {
	t.Helper()
	name := "dsh"
	if runtime.GOOS == "windows" {
		name += ".exe"
	}
	path := filepath.Join(directory, name)
	if err := os.WriteFile(path, []byte("#!/bin/sh\nexit 0\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	return path
}

func jsonNumber(literal string) any { return json.Number(literal) }

// TestDSHDispatch pins the registered providers and the unsupported-host text.
func TestDSHDispatch(t *testing.T) {
	for _, provider := range []string{"dsh", "zcode", "claude", "codex", "cursor"} {
		if _, err := nativeImplementationFor(provider); err != nil {
			t.Fatalf("%s must dispatch: %v", provider, err)
		}
	}
	_, err := nativeImplementationFor("ghost")
	if err == nil || err.Error() != "UNSUPPORTED_NATIVE_HOST: ghost; execution adapters: dsh, zcode, claude, codex, workbuddy, cursor, devin" {
		t.Fatalf("unsupported text = %v", err)
	}
}

// TestDSHSelectionParsing pins selection: configOptions map to {id:
// currentValue}, a missing currentValue becoming null (合同 Go 单测：
// selection 解析含 currentValue 缺失).
func TestDSHSelectionParsing(t *testing.T) {
	raw := decodeTestJSON(t, `{"configOptions": [
		{"id": "model", "currentValue": "m-1"},
		{"id": "reasoning_effort"},
		{"id": "model", "currentValue": null}
	]}`)
	selection, err := acpSelection(raw)
	if err != nil {
		t.Fatal(err)
	}
	if got := mustCanonical(t, selection); got != `{"model":null,"reasoning_effort":null}` {
		t.Fatalf("selection = %s", got)
	}

	if _, err := acpSelection(decodeTestJSON(t, `{"configOptions": [{"currentValue": "x"}]}`)); err == nil ||
		err.Error() != `missing JSON field "id"` {
		t.Fatalf("missing id: %v", err)
	}
	// A non-object configOptions list is simply empty.
	selection, err = acpSelection(decodeTestJSON(t, `{"configOptions": null}`))
	if err != nil {
		t.Fatal(err)
	}
	if len(selection) != 0 {
		t.Fatalf("selection = %v", selection)
	}
}

// TestMakeDSHPatch pins the native workspace and question registrations, the
// ACP overlay and probe-only title setting without replacing host permissions.
func TestMakeDSHPatch(t *testing.T) {
	directory := nativeSemanticToolFixture(t)
	root := nativeTestPackageRequest(t, directory)

	endpoint := "127.0.0.1:12345"
	path, err := makeDSHPatch(directory, true, false, endpoint, nil, ExecutionServices{})
	if err != nil {
		t.Fatal(err)
	}
	if path != filepath.Join(directory, "profile.json") {
		t.Fatalf("patch path = %q", path)
	}
	plugin := filepath.Join(root, "internal", "harness", "native_dsh.mjs")
	executable, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	declaration, err := runnerToolDeclaration(directory)
	if err != nil {
		t.Fatal(err)
	}
	tools, err := declaration.projectedSchemas(nil)
	if err != nil {
		t.Fatal(err)
	}
	expected, err := json.Marshal([]any{map[string]any{"insert": []any{map[string]any{"config": map[string]any{"directory": directory, "read_only": true, "executable": executable, "tools": tools, "managed_tools": true, "native_commands": false, "question_endpoint": endpoint}, "id": "harness-native", "inject": []any{"tools", "agentDefaultModel", "sandboxPolicy"}, "name": plugin}, map[string]any{"id": "tool-ask-user", "name": "@deepseek-ai/dsh-tool-ask-user"}}}, map[string]any{"id": "acp", "inject": []any{"acpAppStartup", "harnessNativeReady", "agentDefaultModel"}, "config": map[string]any{"provider": map[string]any{"__jsExpr": "ctx.agentDefaultModel.currentSelection().provider"}, "model": map[string]any{"__jsExpr": "ctx.agentDefaultModel.currentSelection().model"}}}})
	if err != nil {
		t.Fatal(err)
	}
	want := mustCanonical(t, decodeTestJSON(t, string(expected)))
	if got := readTestFileBytes(t, path); string(got) != want {
		t.Fatalf("patch:\n got %s\nwant %s", got, want)
	}

	// read_only false drops sandboxPolicy; the probe adds the disable overlay.
	_, err = makeDSHPatch(directory, false, true, "", nil, ExecutionServices{})
	if err != nil {
		t.Fatal(err)
	}
	body := readTestFileBytes(t, path)
	if !strings.Contains(string(body), `"inject":["tools","agentDefaultModel"]`) {
		t.Fatalf("read_only=false must drop sandboxPolicy: %s", body)
	}
	if !strings.HasSuffix(string(body), `,{"disabled":true,"id":"session-title-llm"}]`) {
		t.Fatalf("probe must append the session-title-llm disable: %s", body)
	}
	for _, forbidden := range []string{"agent-loop", "sandbox-policy", "permission", "approval"} {
		if strings.Contains(string(body), forbidden) {
			t.Fatalf("patch must not override %s: %s", forbidden, body)
		}
	}
}

func readTestFileBytes(t *testing.T, path string) []byte {
	t.Helper()
	body, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return body
}

// TestObserveNative pins the evidence contract of observe: session/turn
// binding, compaction and other-turn skipping, semantic submission, usage
// evidence from message and attempt events, turn/end completion and the
// receipt shape (合同 observe 全表).
func TestObserveNative(t *testing.T) {
	messageContent := []any{
		map[string]any{"type": "text", "text": "Review completed. "},
		map[string]any{"type": "tool_use", "id": "t-1"},
		map[string]any{"type": "text", "text": "Semantic result submitted."},
		map[string]any{"type": "text", "text": " Finished."},
	}
	events := []string{
		peerEvent("s-1", "compaction/summary", map[string]any{"turn": 1}),
		peerEvent("s-1", "assistant/message", map[string]any{"turn": 2,
			"message": map[string]any{"content": []any{map[string]any{"type": "text", "text": "other turn"}}}}),
		peerEvent("s-1", "assistant/message", map[string]any{"turn": 1, "step": 0,
			"usage":   map[string]any{"inputTokens": 12},
			"message": map[string]any{"content": messageContent}}),
		peerEvent("s-1", "assistant/attempt", map[string]any{"turn": 1, "step": 1, "usage": map[string]any{"inputTokens": 4}}),
		peerEvent("s-1", "assistant/attempt", map[string]any{"turn": 1, "step": 2}),
		peerEvent("s-1", "turn/end", map[string]any{"turn": 1, "reason": map[string]any{"kind": "completed"}}),
	}

	directory := nativeSemanticToolFixture(t)
	value := map[string]any{"status": "PASS"}
	peerSubmitSemantics(directory, value, openDSHTurn(t, directory, "s-1"))
	endDSHTurn(t, directory, events...)
	receipt, err := observeNative(directory, "s-1", ExecutionServices{})
	if err != nil {
		t.Fatal(err)
	}
	if answer := readTestFileBytes(t, filepath.Join(directory, "answer.json")); string(answer) != `{"status":"PASS"}` {
		t.Fatalf("answer.json = %s", answer)
	}
	if _, err := os.Stat(filepath.Join(directory, "answer.raw.txt")); !os.IsNotExist(err) {
		t.Fatal("terminal prose became semantic evidence")
	}
	// usage evidence: the message usage (an object, empty or not) and the
	// attempt whose usage object has entries; the usage-less attempt records
	// nothing.
	usage := receipt["usage_evidence"]
	want := `[{"event":"assistant/message","step":0,"turn":1,"usage":{"inputTokens":12}},` +
		`{"event":"assistant/attempt","step":1,"turn":1,"usage":{"inputTokens":4}}]`
	if got := mustCanonical(t, usage); got != want {
		t.Fatalf("usage_evidence:\n got %s\nwant %s", got, want)
	}
	if transcript := jsondoc.Text(receipt["transcript"]); transcript != filepath.Join(directory, "native-events.jsonl") {
		t.Fatalf("transcript = %v", transcript)
	}
	if turn := jsondoc.Text(receipt["native_turn"]); turn != "1" {
		t.Fatalf("native_turn = %v", turn)
	}
	if !jsondoc.ValuesEqual(receipt["files"], proofsOf(t, directory, append(append([]string{}, nativeSourceFiles...), "session-events.jsonl", worker.ToolCallsFile, nativeToolContextFile))) {
		t.Fatalf("files = %v", receipt["files"])
	}
}

// peerEvent renders one native-events.jsonl line.
func peerEvent(sessionID, eventType string, data map[string]any) string {
	encoded, err := jsondoc.CanonicalJSON(map[string]any{
		"sessionId": sessionID,
		"event":     map[string]any{"type": eventType, "data": data},
	})
	if err != nil {
		panic(err)
	}
	return string(encoded)
}

// openDSHTurn records the session, unless the test already did, its first prompt
// and the host's claim of it, and returns the metadata the host attaches to that turn's tool calls.
func openDSHTurn(t *testing.T, directory, session string) map[string]any {
	t.Helper()
	request, err := readJSONFile(filepath.Join(directory, "native-request.json"))
	if err != nil {
		t.Fatal(err)
	}
	jsondoc.Object(request)["provider"] = "dsh"
	if err := writeAtomicJSON(filepath.Join(directory, "native-request.json"), request); err != nil {
		t.Fatal(err)
	}
	ack := map[string]any{"sessionId": session}
	params := acpPromptParams(session, nativeSelectionString(jsondoc.Get(request, "prompt")))
	identity := filepath.Join(directory, "identity.json")
	if _, err := os.Stat(identity); os.IsNotExist(err) {
		if err := writeAtomicJSON(identity, map[string]any{"identity": session, "workspace": jsondoc.Get(request, "workspace"), "acknowledgement": ack}); err != nil {
			t.Fatal(err)
		}
	}
	appendTestLines(t, filepath.Join(directory, "native-events.jsonl"),
		string(mustJSON(t, map[string]any{"id": "new", "result": ack})),
		string(mustJSON(t, map[string]any{"request": map[string]any{"id": "prompt", "method": "session/prompt", "params": params}})))
	metadata, err := recordDSHClaim(directory, session, "original-input", params["prompt"])
	if err != nil {
		t.Fatal(err)
	}
	return metadata
}

// recordDSHClaim writes what the host plugin records when the session's first
// turn claims a prompt, and returns the metadata of that turn's tool calls.
func recordDSHClaim(directory, session, inputID string, content any) (map[string]any, error) {
	claim := map[string]any{"sessionId": session, "inputId": inputID, "turn": 1}
	source := map[string]any{"content": content, "transcriptPath": ""}
	maps.Copy(source, claim)
	if err := writeAtomicJSON(filepath.Join(directory, "native-source.json"), source); err != nil {
		return nil, err
	}
	event := peerEvent(session, dshClaimEvent, map[string]any{"inputId": inputID, "turn": 1, "content": content})
	return map[string]any{nativeToolTurnMetadata: claim}, appendLines(filepath.Join(directory, nativeSessionEventsFile), event)
}

// endDSHTurn records the turn's remaining session events and the prompt's reply.
func endDSHTurn(t *testing.T, directory string, events ...string) {
	t.Helper()
	appendTestLines(t, filepath.Join(directory, nativeSessionEventsFile), events...)
	appendTestLines(t, filepath.Join(directory, "native-events.jsonl"), `{"id":"prompt","result":{"stopReason":"end_turn"}}`)
}

func completeDSHTurn(t *testing.T, directory, session string) {
	t.Helper()
	endDSHTurn(t, directory,
		peerEvent(session, "assistant/message", map[string]any{"turn": 1, "message": map[string]any{"content": []any{map[string]any{"type": "text", "text": "Done; no JSON result."}}}, "usage": map[string]any{"inputTokens": 23, "outputTokens": 7}}),
		peerEvent(session, "turn/end", map[string]any{"turn": 1, "reason": map[string]any{"kind": "completed"}}))
}

func appendTestLines(t *testing.T, path string, lines ...string) {
	t.Helper()
	if err := appendLines(path, lines...); err != nil {
		t.Fatal(err)
	}
}

func appendLines(path string, lines ...string) error {
	file, err := os.OpenFile(path, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0600)
	if err != nil {
		return err
	}
	defer file.Close()
	for _, line := range lines {
		if _, err := fmt.Fprintln(file, line); err != nil {
			return err
		}
	}
	return nil
}

// TestObserveNativeRefusals pins the refusal texts of the evidence scan. A
// turn-end reason renders as canonical JSON.
func TestObserveNativeRefusals(t *testing.T) {
	event := func(sessionID, eventType string, data string) string {
		return `{"sessionId": "` + sessionID + `", "event": {"type": "` + eventType + `", "data": ` + data + `}}`
	}
	end := event("s-1", "turn/end", `{"turn": 1, "reason": {"kind": "completed"}}`)
	message := event("s-1", "assistant/message", `{"turn": 1, "message": {"content": [{"type": "text", "text": "x"}]}}`)

	cases := []struct {
		name   string
		claim  map[string]any
		events []string
		want   string
	}{
		{"session mismatch", map[string]any{"sessionId": "s-2"}, nil,
			"DSH_BINDING: native source does not match the session"},
		{"turn not an int", map[string]any{"turn": "1"}, nil,
			"DSH_BINDING: native source does not match the session"},
		{"message after end", nil, []string{end, message},
			"DSH_RESULT: message after turn ended"},
		{"turn not completed", nil,
			[]string{event("s-1", "turn/end", `{"turn": 1, "reason": {"kind": "errored"}}`)},
			`DSH_RESULT: turn was not completed: {"kind":"errored"}`},
		{"duplicate end", nil, []string{end, end},
			`DSH_RESULT: turn was not completed: {"kind":"completed"}`},
		{"no end", nil, []string{message},
			"DSH_RESULT: committed turn/end evidence is missing"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			directory := nativeSemanticToolFixture(t)
			openDSHTurn(t, directory, "s-1")
			endDSHTurn(t, directory, tc.events...)
			path := filepath.Join(directory, "native-source.json")
			source, err := readJSONFile(path)
			if err != nil {
				t.Fatal(err)
			}
			maps.Copy(jsondoc.Object(source), tc.claim)
			if err := writeAtomicJSON(path, source); err != nil {
				t.Fatal(err)
			}
			_, err = observeNative(directory, "s-1", ExecutionServices{})
			if err == nil || err.Error() != tc.want {
				t.Fatalf("err = %v, want %q", err, tc.want)
			}
		})
	}
}

// TestObserveNativeRejectsChangedSavedSemantics checks the saved semantic payload
// against the original successful submission.
func TestObserveNativeRejectsChangedSavedSemantics(t *testing.T) {
	directory := nativeSemanticToolFixture(t)
	peerSubmitSemantics(directory, map[string]any{"status": "PASS"}, openDSHTurn(t, directory, "s-1"))
	completeDSHTurn(t, directory, "s-1")
	if err := os.WriteFile(filepath.Join(directory, "answer.json"), []byte("stale"), 0o644); err != nil {
		t.Fatal(err)
	}
	_, err := observeNative(directory, "s-1", ExecutionServices{})
	if err == nil || err.Error() != "NATIVE_RESULT: saved semantics differ from original tool submission" {
		t.Fatalf("err = %v", err)
	}
}

// TestDSHReconcile retains original successful process, session, workspace,
// selection and semantic tool evidence without replaying a model call.
func TestDSHReconcile(t *testing.T) {
	fixture := func(t *testing.T, workspaceOverride, configuredModel string) string {
		t.Helper()
		directory := t.TempDir()
		workspace := filepath.Join(directory, "ws")
		identityWorkspace := workspace
		if workspaceOverride != "" {
			identityWorkspace = workspaceOverride
		}
		if err := os.MkdirAll(workspace, 0o755); err != nil {
			t.Fatal(err)
		}
		if err := writeAtomicJSON(filepath.Join(directory, "identity.json"), map[string]any{
			"identity": "s-1", "workspace": identityWorkspace, "acknowledgement": map[string]any{"sessionId": "s-1"},
			"selection": map[string]any{"model": configuredModel, "reasoning_effort": "high"}}); err != nil {
			t.Fatal(err)
		}
		if err := writeAtomicJSON(filepath.Join(directory, "native-request.json"), map[string]any{
			"provider": "dsh", "workspace": workspace, "read_only": true,
			"model": "test-model", "reasoning_effort": "high"}); err != nil {
			t.Fatal(err)
		}
		peerSubmitSemantics(directory, map[string]any{"status": "PASS", "summary": "ok"}, openDSHTurn(t, directory, "s-1"))
		completeDSHTurn(t, directory, "s-1")
		return directory
	}
	directory := fixture(t, "", "test-model")
	names := []string{"native-source.json", "native-events.jsonl", worker.ToolCallsFile, nativeToolContextFile}
	originalProofs := proofsOf(t, directory, names)
	source, err := dshNative.reconcile(directory, map[string]any{"exit_code": 0, "error": ""}, ExecutionServices{})
	if err != nil || source["identity"] != "s-1" || !jsondoc.ValuesEqual(source["selection"], map[string]any{"model": "test-model", "reasoning_effort": "high"}) {
		t.Fatalf("successful original process: %v %v", source, err)
	}
	if source["transcript"] != filepath.Join(directory, "native-events.jsonl") {
		t.Fatalf("recovered metering source = %v", source["transcript"])
	}
	if !jsondoc.ValuesEqual(originalProofs, proofsOf(t, directory, names)) || string(readTestFileBytes(t, filepath.Join(directory, "answer.json"))) != `{"status":"PASS","summary":"ok"}` {
		t.Fatal("recovery changed original native or semantic evidence")
	}
	stored, err := readJSONFile(filepath.Join(directory, "source.json"))
	if err != nil || !jsondoc.ValuesEqual(stored, source) {
		t.Fatal("recovered receipt differs from original source", err)
	}
	for _, process := range []map[string]any{{"exit_code": 1, "error": ""}, {"exit_code": 0, "error": "interrupted"}} {
		other := fixture(t, "", "test-model")
		_, err := dshNative.reconcile(other, process, ExecutionServices{})
		if err == nil || err.Error() != "DSH_RECONCILE: original native process did not complete successfully" {
			t.Fatalf("failed original process: %v", err)
		}
		if _, err := os.Stat(filepath.Join(other, "source.json")); !os.IsNotExist(err) {
			t.Fatal("failed original process became a recovered success")
		}
	}
	for _, item := range []struct{ workspace, model, want string }{
		{filepath.Join(t.TempDir(), "elsewhere"), "test-model", "DSH_RECONCILE: workspace changed"},
		{"", "other-model", "DSH_RECONCILE: original model selection differs"},
	} {
		other := fixture(t, item.workspace, item.model)
		_, err := dshNative.reconcile(other, map[string]any{"exit_code": 0, "error": ""}, ExecutionServices{})
		if err == nil || err.Error() != item.want {
			t.Fatalf("changed original binding: %v", err)
		}
		if _, err := os.Stat(filepath.Join(other, "source.json")); !os.IsNotExist(err) {
			t.Fatal("changed original binding became a recovered success")
		}
	}
}

// jsonString is shared with artifact_test.go (same package): json.Marshal of
// one string, for embedding paths into hand-built JSON fixtures.

// Configured bindings retain the selected executable proof and reject missing files.
func TestDSHConfiguredExecutableBinding(t *testing.T) {
	root := t.TempDir()
	t.Setenv("DSH_HOME", filepath.Join(root, ".dsh"))
	t.Setenv("LOCALAPPDATA", t.TempDir())
	bindir := filepath.Join(root, "bin")
	if err := os.Mkdir(bindir, 0o755); err != nil {
		t.Fatal(err)
	}
	fake := writeDSHLookupTarget(t, bindir)
	t.Setenv("PATH", bindir)
	config := settings.Values{Native: map[string]string{"dshExecutable": fake, "dshHome": root, "dshConfigRoot": filepath.Join(root, ".dsh")}}
	binding, err := dshPaths.binding(config)
	if err != nil {
		t.Fatal(err)
	}
	resolved := resolveNativePath(fake)
	if got := jsondoc.Text(jsondoc.Object(binding["launch"])["executable"]); got != resolved {
		t.Fatalf("executable = %v, want %v", got, resolved)
	}
	files := jsondoc.Object(binding["files"])
	proof, present := files[resolved]
	if !present {
		t.Fatalf("files must proof the resolved executable: %v", files)
	}
	bound, err := fileProofOf(fake)
	if err != nil {
		t.Fatal(err)
	}
	if !jsondoc.ValuesEqual(proof, bound) {
		t.Fatalf("proof = %v", proof)
	}

	empty := t.TempDir()
	t.Setenv("PATH", empty)
	config.Native["dshExecutable"] = filepath.Join(empty, "dsh-missing")
	_, err = dshPaths.binding(config)
	if err == nil || !strings.HasPrefix(err.Error(), "EVIDENCE_MISSING:") {
		t.Fatalf("absent dsh: %v", err)
	}
}

// TestDSHValidateBinding pins validate_binding: HOST_BINDING for a foreign
// provider (the HarnessError family), HOST_CHANGED per differing file proof,
// and acceptance for a matching binding.
func TestDSHValidateBinding(t *testing.T) {
	root := t.TempDir()
	bound := filepath.Join(root, "dsh")
	if err := os.WriteFile(bound, []byte("#!/bin/sh\nexit 0\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	proof, err := fileProofOf(bound)
	if err != nil {
		t.Fatal(err)
	}

	err = registeredNativeImplementation(t, "dsh").validateBinding(decodeTestJSON(t, `{"provider": "zcode", "files": {}}`))
	if _, ok := err.(*bindingError); !ok || err.Error() != "HOST_BINDING: provider differs" {
		t.Fatalf("provider differs: %v (%T)", err, err)
	}

	changed := map[string]any{"provider": "dsh", "files": map[string]any{
		bound: map[string]any{"sha256": strings.Repeat("0", 64), "size": 1}}}
	err = registeredNativeImplementation(t, "dsh").validateBinding(changed)
	if err == nil || err.Error() != "HOST_CHANGED: bound native executable/script changed: "+bound {
		t.Fatalf("changed proof: %v", err)
	}

	valid := map[string]any{"provider": "dsh", "files": map[string]any{bound: proof}}
	if err := registeredNativeImplementation(t, "dsh").validateBinding(valid); err != nil {
		t.Fatalf("valid binding: %v", err)
	}
	// An extra key in the proof is a difference (value comparison).
	extraProof := map[string]any{}
	for key, value := range proof {
		extraProof[key] = value
	}
	extraProof["mtime"] = jsonNumber("1")
	extra := map[string]any{"provider": "dsh", "files": map[string]any{bound: extraProof}}
	if err := registeredNativeImplementation(t, "dsh").validateBinding(extra); err == nil || err.Error() != "HOST_CHANGED: bound native executable/script changed: "+bound {
		t.Fatalf("extra key: %v", err)
	}
}

// TestDSHVerifySource pins verify_source's refusal ladder: NATIVE_BINDING,
// EVIDENCE_MISSING for the complete original native and tool proof set,
// EVIDENCE_CHANGED per file, and acceptance.
func TestDSHVerifySource(t *testing.T) {
	directory := nativeSemanticToolFixture(t)
	peerSubmitSemantics(directory, map[string]any{"status": "PASS"}, openDSHTurn(t, directory, "s-1"))
	completeDSHTurn(t, directory, "s-1")
	receipt, err := observeNative(directory, "s-1", ExecutionServices{})
	if err != nil {
		t.Fatal(err)
	}
	proofs := jsondoc.Object(receipt["files"])

	source := map[string]any{"provider": "zcode", "identity": "s-1", "files": proofs}
	_, err = verifyNativeSource(directory, source, "dsh", ExecutionServices{})
	if err == nil || err.Error() != "NATIVE_BINDING: missing or different provider/identity" {
		t.Fatalf("foreign provider: %v", err)
	}
	source = map[string]any{"provider": "dsh", "identity": "", "files": proofs}
	if _, err = verifyNativeSource(directory, source, "dsh", ExecutionServices{}); err == nil || err.Error() != "NATIVE_BINDING: missing or different provider/identity" {
		t.Fatalf("empty identity: %v", err)
	}

	short := map[string]any{}
	for _, name := range nativeSourceFiles[:3] {
		short[name] = proofs[name]
	}
	source = map[string]any{"provider": "dsh", "identity": "s-1", "files": short}
	if _, err = verifyNativeSource(directory, source, "dsh", ExecutionServices{}); err == nil || err.Error() != "EVIDENCE_MISSING: native source proofs absent" {
		t.Fatalf("missing proof: %v", err)
	}

	changed := map[string]any{}
	for name, proof := range proofs {
		changed[name] = proof
	}
	changed[worker.ToolCallsFile] = map[string]any{"sha256": strings.Repeat("0", 64), "size": 1}
	source = map[string]any{"provider": "dsh", "identity": "s-1", "files": changed}
	if _, err = verifyNativeSource(directory, source, "dsh", ExecutionServices{}); err == nil || err.Error() != "EVIDENCE_CHANGED: "+worker.ToolCallsFile {
		t.Fatalf("changed proof: %v", err)
	}

	source = map[string]any{"provider": "dsh", "identity": "s-1", "files": proofs}
	if _, err = verifyNativeSource(directory, source, "dsh", ExecutionServices{}); err != nil {
		t.Fatalf("valid source: %v", err)
	}
}

// TestRunNativeEntryFailureShapes pins the entry's Go-style error texts and
// exit code 1 for every pre-spawn failure of native-request.json (合同接口：
// 缺失/畸形/provider 未知).
func TestRunNativeEntryFailureShapes(t *testing.T) {
	cases := []struct {
		name    string
		request string
		want    string
	}{
		{"malformed", "not json",
			"invalid JSON in "},
		{"array request", "[1]",
			"native-request.json must contain a JSON object"},
		{"missing provider", "{}",
			`missing JSON field "provider"`},
		{"numeric provider", `{"provider": 5}`,
			"provider must be a string"},
		{"unsupported provider", `{"provider": "ghost"}`,
			"RuntimeBlocked: UNSUPPORTED_NATIVE_HOST: ghost; execution adapters: dsh, zcode, claude, codex, workbuddy, cursor, devin"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			directory := t.TempDir()
			if err := os.WriteFile(filepath.Join(directory, "native-request.json"), []byte(tc.request), 0o644); err != nil {
				t.Fatal(err)
			}
			var errout bytes.Buffer
			code := 0
			stdout := captureNativeStdout(t, func() { code = RunNative(directory, &errout, ExecutionServices{}) })
			if code != 1 {
				t.Fatalf("code = %d, want 1", code)
			}
			if stdout != "" {
				t.Fatalf("stdout = %q, want empty", stdout)
			}
			got := nativeRecordError(t, directory)
			if !strings.HasPrefix(got, tc.want) {
				t.Fatalf("error = %q, want prefix %q", got, tc.want)
			}
			if errout.String() != got+"\n" {
				t.Fatalf("stderr = %q, want %q", errout.String(), got+"\n")
			}
		})
	}

	t.Run("missing request file", func(t *testing.T) {
		directory := t.TempDir()
		requestPath := filepath.Join(resolveNativePath(directory), "native-request.json")
		_, wantErr := os.ReadFile(requestPath)
		if wantErr == nil {
			t.Fatal("missing request unexpectedly exists")
		}
		var errout bytes.Buffer
		code := 0
		stdout := captureNativeStdout(t, func() { code = RunNative(directory, &errout, ExecutionServices{}) })
		if code != 1 || stdout != "" {
			t.Fatalf("code = %d stdout = %q", code, stdout)
		}
		want := wantErr.Error()
		if got := nativeRecordError(t, directory); got != want {
			t.Fatalf("error = %q, want %q", got, want)
		}
	})

	t.Run("nothing spawned for an unknown provider", func(t *testing.T) {
		directory := t.TempDir()
		if err := os.WriteFile(filepath.Join(directory, "native-request.json"), []byte(`{"provider": "ghost"}`), 0o644); err != nil {
			t.Fatal(err)
		}
		var errout bytes.Buffer
		captureNativeStdout(t, func() { RunNative(directory, &errout, ExecutionServices{}) })
		if _, err := os.Stat(filepath.Join(directory, "native-process.json")); !os.IsNotExist(err) {
			t.Fatal("no process record may exist")
		}
	})
}

func nativeRecordError(t *testing.T, directory string) string {
	t.Helper()
	record, err := readJSONFile(filepath.Join(directory, "native-error.json"))
	if err != nil {
		t.Fatal(err)
	}
	return jsondoc.Text(jsondoc.Object(record)["error"])
}

func captureNativeStdout(t *testing.T, fn func()) string {
	t.Helper()
	saved := os.Stdout
	read, write, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	os.Stdout = write
	done := make(chan string, 1)
	go func() {
		body, _ := io.ReadAll(read)
		done <- string(body)
	}()
	fn()
	write.Close()
	os.Stdout = saved
	return <-done
}

func TestDSHArgvWithoutScript(t *testing.T) {
	exe := filepath.Join(t.TempDir(), "dsh")
	patch := filepath.Join(t.TempDir(), "profile.json")
	argv := dshArgv(map[string]any{"executable": exe}, patch)
	if want := []string{exe, "--profile", "acp", "--patch", patch}; !slices.Equal(argv, want) {
		t.Fatalf("cli argv = %v, want %v", argv, want)
	}
}
