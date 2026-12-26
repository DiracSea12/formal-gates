package harness

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"formal-gates/internal/host"
	"formal-gates/internal/jsondoc"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"formal-gates/internal/engine/worker"
	"formal-gates/internal/engine/workflow"
)

func meteredNativeJob(t *testing.T, root, provider, turn, events, transcript string, configured ...map[string]any) (workflow.WorkerMaterial, string) {
	t.Helper()
	stateDir := filepath.Join(root, ".gates", "engine", "run")
	input := workflow.WorkerInput{InputCodec: workflow.WorkerInputCodec, OutputCodec: worker.OutputCodec, Handler: "engine.gate.v3", RunID: "run", Provider: provider, Pending: workflow.PendingAction{ActionID: "action", AttemptID: "attempt"}, Validation: &workflow.ValidationInput{}}
	value := worker.Material{ReadOnly: true, Prompt: "Exact issued context " + turn, Input: input}
	body, err := json.Marshal(value)
	if err != nil {
		t.Fatal(err)
	}
	sum := sha256.Sum256(body)
	ref := workflow.WorkerMaterial{ActionID: "action", AttemptID: "attempt", ReadOnly: true, Digest: "sha256:" + hex.EncodeToString(sum[:]), Path: filepath.Join(stateDir, "materials", hex.EncodeToString(sum[:])+".json")}
	if err := os.MkdirAll(filepath.Dir(ref.Path), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(ref.Path, body, 0600); err != nil {
		t.Fatal(err)
	}
	directory := filepath.Join(stateDir, "native", turn)
	if err := os.MkdirAll(directory, 0700); err != nil {
		t.Fatal(err)
	}
	write := func(path string, value any) {
		t.Helper()
		body, err := json.Marshal(value)
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, body, 0600); err != nil {
			t.Fatal(err)
		}
	}
	request := map[string]any{"provider": provider, "workspace": root, "read_only": true, "binding": map[string]any{"provider": provider, "files": map[string]any{}}, "engine": map[string]any{"root": root, "runId": "run", "workerMaterial": ref, "execution": workflow.ExecutionRef{RunID: "run", AttemptID: "attempt", ExecutionID: turn}}}
	if len(configured) > 0 {
		for key, value := range configured[0] {
			request[key] = value
		}
	}
	bound := jsondoc.Object(request["binding"])
	bound["provider"] = provider
	request["binding"] = bound
	write(filepath.Join(directory, "native-request.json"), request)
	acknowledgement := map[string]any{"type": "system", "subtype": "init", "session_id": "session"}
	if provider == "zcode" {
		acknowledgement = map[string]any{"session": map[string]any{"sessionId": "session"}, "protocol": map[string]any{"name": zcodeProtocolName, "version": zcodeProtocolVersion}}
	}
	write(filepath.Join(directory, "identity.json"), map[string]any{"identity": "session", "workspace": root, "acknowledgement": acknowledgement})
	if err := os.WriteFile(filepath.Join(directory, "owner"), nil, 0600); err != nil {
		t.Fatal(err)
	}
	if transcript == "" {
		transcript = filepath.Join(directory, "native-events.jsonl")
	}
	if err := os.WriteFile(filepath.Join(directory, "native-events.jsonl"), []byte(events+"\n"), 0600); err != nil {
		t.Fatal(err)
	}
	write(filepath.Join(directory, "native-source.json"), map[string]any{"sessionId": "session", "turnId": turn})
	if result := nativeSchemaSemanticRequest(t, directory, map[string]any{"findings": []any{}}); jsondoc.Get(result, "isError") != false {
		t.Fatalf("issued cost fixture submission failed: %v", result)
	}
	if _, err := writeSubmittedAnswer(directory, "", ExecutionServices{}); err != nil {
		t.Fatal(err)
	}
	source, err := evidenceSource(directory, provider, "session", map[string]any{"native_turn": turn, "transcript": transcript})
	if err != nil {
		t.Fatal(err)
	}
	if provider != "workbuddy" {
		write(filepath.Join(directory, "source.json"), source)
	}
	return ref, directory
}

func workbuddyMeteredNativeJob(t *testing.T, root, invocation, id string, usage, rawUsage map[string]any) string {
	t.Helper()
	initialization := map[string]any{"type": "system", "subtype": "init", "session_id": "session", "uuid": "init", "cwd": root, "model": "selected-model"}
	printUsage := map[string]any{"input_tokens": usage["inputTokens"], "output_tokens": usage["outputTokens"]}
	if rawUsage != nil {
		printUsage["cache_read_input_tokens"] = rawUsage["cache_read_input_tokens"]
		printUsage["cache_creation_input_tokens"] = rawUsage["cache_creation_input_tokens"]
	} else {
		var cached int
		for _, detail := range jsondoc.List(usage["inputTokensDetails"]) {
			cached += intOf(jsondoc.Get(detail, "cached_tokens"))
		}
		printUsage["cache_read_input_tokens"] = cached
	}
	events := []any{initialization, map[string]any{"type": "assistant", "uuid": id, "session_id": "session", "message": map[string]any{"usage": printUsage}}, map[string]any{"type": "result", "subtype": "success", "uuid": "result-" + id, "session_id": "session", "is_error": false}}
	var stream []byte
	for _, event := range events {
		body, err := json.Marshal(event)
		if err != nil {
			t.Fatal(err)
		}
		stream = append(stream, append(body, '\n')...)
	}
	configRoot := filepath.Join(root, "native-config")
	_, directory := meteredNativeJob(t, root, "workbuddy", invocation, string(bytes.TrimSuffix(stream, []byte{10})), "", map[string]any{"binding": map[string]any{"environment": map[string]any{"CODEBUDDY_CONFIG_DIR": configRoot}}})
	store := filepath.Join(configRoot, "projects", "original-project")
	if err := os.MkdirAll(store, 0700); err != nil {
		t.Fatal(err)
	}
	data := map[string]any{"usage": usage}
	if rawUsage != nil {
		data["rawUsage"] = rawUsage
	}
	file, err := os.OpenFile(filepath.Join(store, "session.jsonl"), os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0600)
	if err != nil {
		t.Fatal(err)
	}
	if err := json.NewEncoder(file).Encode(map[string]any{"id": id, "type": "message", "role": "assistant", "providerData": data, "content": []any{map[string]any{"type": "text", "text": "unrelated SDK context"}}}); err != nil {
		t.Fatal(err)
	}
	if err := file.Close(); err != nil {
		t.Fatal(err)
	}
	if err := writeAtomicJSON(filepath.Join(directory, "native-source.json"), map[string]any{"sessionId": "session", "workspace": root, "nativeWorkspace": root, "selection": streamSelection(nil, initialization), "process": map[string]any{"exit_code": 0, "error": ""}}); err != nil {
		t.Fatal(err)
	}
	source, err := streamObserve(workbuddyStream, directory, ExecutionServices{})
	if err != nil {
		t.Fatal(err)
	}
	if err := writeAtomicJSON(filepath.Join(directory, "source.json"), source); err != nil {
		t.Fatal(err)
	}
	return directory
}

func runnerUsageSource(t *testing.T, provider, directory string) (string, error) {
	t.Helper()
	request, err := os.ReadFile(filepath.Join(directory, "native-request.json"))
	if err != nil {
		t.Fatal(err)
	}
	return NativeUsageSource(provider, directory, workflow.NativeHandle{}, request)
}

func TestManagedWorkBuddyCostSourcesUseInvocationSDKUsageAndSharedRecovery(t *testing.T) {
	root := t.TempDir()
	normalized := map[string]any{"inputTokens": 100, "outputTokens": 7, "inputTokensDetails": []any{map[string]any{"cached_tokens": 40}}}
	first := workbuddyMeteredNativeJob(t, root, "one", "native-first", normalized, nil)
	second := workbuddyMeteredNativeJob(t, root, "two", "native-next", map[string]any{"inputTokens": 4, "outputTokens": 5, "inputTokensDetails": []any{}}, map[string]any{"input_tokens": 4, "cache_read_input_tokens": 1, "cache_creation_input_tokens": 3})
	workbuddyMeteredNativeJob(t, root, "replay", "native-first", normalized, nil)
	for range 2 {
		var paths []string
		for _, directory := range []string{first, second} {
			path, err := runnerUsageSource(t, "workbuddy", directory)
			if err != nil {
				t.Fatal(err)
			}
			paths = append(paths, path)
		}
		got, err := parseUsageFiles("workbuddy", paths...)
		want := host.Usage{InputCacheMissTokens: 67, InputCacheHitTokens: 41, OutputTokens: 12}
		if err != nil || got != want {
			t.Fatalf("invocation SDK source=%+v want=%+v: %v", got, want, err)
		}
	}
	projection, err := os.ReadFile(filepath.Join(first, "native-usage.json"))
	if err != nil {
		t.Fatal(err)
	}
	if bytes.Contains(projection, []byte("native-next")) || bytes.Contains(projection, []byte("unrelated SDK context")) {
		t.Fatalf("usage projection copied other invocation/body: %s", projection)
	}
	receipt, err := os.ReadFile(filepath.Join(second, "source.json"))
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(filepath.Join(second, "source.json")); err != nil {
		t.Fatal(err)
	}
	recovered, err := workbuddyNative.reconcile(second, map[string]any{"exit_code": 0, "error": ""}, ExecutionServices{})
	if err != nil {
		t.Fatal(err)
	}
	encoded, err := jsondoc.CanonicalBody(recovered)
	if err != nil || !bytes.Equal(encoded, receipt) {
		t.Fatalf("recovery changed source bytes: %s != %s (%v)", encoded, receipt, err)
	}
	// The selected original evidence remains valid after the mutable session is gone.
	if err := os.RemoveAll(filepath.Join(root, "native-config")); err != nil {
		t.Fatal(err)
	}
	var paths []string
	for _, directory := range []string{first, second} {
		path, err := runnerUsageSource(t, "workbuddy", directory)
		if err != nil {
			t.Fatal(err)
		}
		paths = append(paths, path)
	}
	got, err := parseUsageFiles("workbuddy", paths...)
	if err != nil || got != (host.Usage{InputCacheMissTokens: 67, InputCacheHitTokens: 41, OutputTokens: 12}) {
		t.Fatalf("original usage evidence lost source qualification: %+v %v", got, err)
	}

}

func TestWorkBuddyMissingSDKUsageRetainsSourceReason(t *testing.T) {
	root := t.TempDir()
	directory := workbuddyMeteredNativeJob(t, root, "one", "native-first", map[string]any{"inputTokens": 100, "outputTokens": 7, "inputTokensDetails": []any{}}, nil)
	if err := os.Remove(filepath.Join(directory, "native-usage.json")); err != nil {
		t.Fatal(err)
	}
	if err := os.RemoveAll(filepath.Join(root, "native-config")); err != nil {
		t.Fatal(err)
	}
	source, err := streamObserve(workbuddyStream, directory, ExecutionServices{})
	if err != nil {
		t.Fatal(err)
	}
	reason := jsondoc.Get(jsondoc.Get(source, "usage_evidence"), "unavailableReason")
	if source["transcript"] != nil || jsondoc.Text(reason) == "" {
		t.Fatalf("missing SDK source fabricated usage or lost reason: %#v", source)
	}
	if err := writeAtomicJSON(filepath.Join(directory, "source.json"), source); err != nil {
		t.Fatal(err)
	}
	if path, err := runnerUsageSource(t, "workbuddy", directory); err == nil || path != "" || err.Error() != reason {
		t.Fatalf("missing SDK source fabricated metering: %s %v", path, err)
	}
	observed, err := streamObserve(workbuddyStream, directory, ExecutionServices{})
	if err != nil || !jsondoc.ValuesEqual(source, observed) {
		t.Fatalf("missing SDK source changed its original evidence: %#v %v", observed, err)
	}
	if _, err := workbuddyVerifySource(directory, source, ExecutionServices{}); err != nil {
		t.Fatal("missing SDK source could not verify its original evidence", err)
	}
}

func TestNativeUsageSourcePreservesFailedExecutionWithoutSemanticResult(t *testing.T) {
	input := nativeSchemaRoleInputs()["engine.gate.v3"]
	directory := nativeSchemaToolFixture(t, "", "zcode", input)
	requestPath := filepath.Join(directory, "native-request.json")
	request, err := readJSONFile(requestPath)
	if err != nil {
		t.Fatal(err)
	}
	jsondoc.Object(request)["binding"] = map[string]any{"provider": "zcode", "files": map[string]any{}}
	if err := writeAtomicJSON(requestPath, request); err != nil {
		t.Fatal(err)
	}
	ack := map[string]any{"session": map[string]any{"sessionId": zcodeSchemaSession},
		"protocol": map[string]any{"name": zcodeProtocolName, "version": zcodeProtocolVersion}}
	if err := writeAtomicJSON(filepath.Join(directory, "identity.json"), map[string]any{
		"identity": zcodeSchemaSession, "workspace": jsondoc.Get(request, "workspace"), "acknowledgement": ack,
	}); err != nil {
		t.Fatal(err)
	}
	binding, err := readJSONFile(filepath.Join(directory, "native-source.json"))
	if err != nil {
		t.Fatal(err)
	}
	frame := mustJSON(t, map[string]any{"method": "session/event", "params": map[string]any{
		"sessionId": zcodeSchemaSession, "turnId": zcodeSchemaTurnID(directory), "seq": 2, "type": "turn.failed",
		"payload": map[string]any{"inputId": jsondoc.Get(binding, "inputId"), "error": map[string]any{"code": "upstream_error"},
			"usage": map[string]any{"source": "provider", "modelRequestCount": 1, "inputTokens": 80, "cacheReadTokens": 20, "outputTokens": 5}},
	}})
	journal := filepath.Join(directory, "native-events.jsonl")
	events := readTestFileBytes(t, journal)
	if err := os.WriteFile(journal, append(append(events, frame...), '\n'), 0600); err != nil {
		t.Fatal(err)
	}
	path, err := runnerUsageSource(t, "zcode", directory)
	if err != nil {
		t.Fatal(err)
	}
	usage, err := parseUsageFiles("zcode", path)
	if err != nil || usage != (host.Usage{InputCacheHitTokens: 20, InputCacheMissTokens: 60, OutputTokens: 5}) {
		t.Fatalf("failed writer usage lost: %+v %v", usage, err)
	}
	if _, err := runnerUsageSource(t, "claude", directory); err == nil {
		t.Fatal("another provider acquired the original usage source")
	}
	for _, name := range []string{"source.json", worker.ToolCallsFile} {
		if _, err := os.Stat(filepath.Join(directory, name)); !os.IsNotExist(err) {
			t.Fatalf("failed usage observation created completion evidence %s: %v", name, err)
		}
	}
}

func TestDSHUsageSourcePreservesOriginalSessionWithoutSuccessfulResult(t *testing.T) {
	const message = `{"sessionId":"issued-session","event":{"seq":1,"type":"assistant/message","data":{"turn":1,"usage":{"inputTokens":12,"cacheReadTokens":4,"outputTokens":3}}}}` + "\n"
	const failed = `{"sessionId":"issued-session","event":{"seq":2,"type":"turn/end","data":{"turn":1,"reason":{"kind":"error"}}}}` + "\n"
	for _, tc := range []struct {
		name, events string
		refused      bool
	}{
		{"failed turn", message + failed, false},
		{"interrupted turn", message, false},
		{"other session", strings.ReplaceAll(message, "issued-session", "other-session"), true},
		{"missing events", "", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			workspace, directory := resolveNativePath(t.TempDir()), t.TempDir()
			request := map[string]any{"provider": "dsh", "workspace": workspace,
				"binding": map[string]any{"provider": "dsh", "files": map[string]any{}}}
			if err := writeAtomicJSON(filepath.Join(directory, "native-request.json"), request); err != nil {
				t.Fatal(err)
			}
			if err := writeAtomicJSON(filepath.Join(directory, "identity.json"), map[string]any{
				"identity": "issued-session", "workspace": workspace, "acknowledgement": map[string]any{"sessionId": "issued-session"},
			}); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(directory, "native-events.jsonl"), []byte(`{"jsonrpc":"2.0","id":1,"result":{"sessionId":"issued-session"}}`+"\n"), 0600); err != nil {
				t.Fatal(err)
			}
			original := filepath.Join(directory, "session-events.jsonl")
			if tc.events != "" {
				if err := os.WriteFile(original, []byte(tc.events), 0600); err != nil {
					t.Fatal(err)
				}
			}
			path, err := runnerUsageSource(t, "dsh", directory)
			if tc.refused {
				if err == nil || path != "" {
					t.Fatalf("unbound metering source was accepted: %q, %v", path, err)
				}
				return
			}
			if err != nil || path != original {
				t.Fatalf("original metering source = %q, %v", path, err)
			}
			usage, err := parseUsageFiles("dsh", path)
			if err != nil || usage != (host.Usage{InputCacheHitTokens: 4, InputCacheMissTokens: 12, OutputTokens: 3}) {
				t.Fatalf("original usage = %+v, %v", usage, err)
			}
			if _, err := os.Stat(filepath.Join(directory, "source.json")); !os.IsNotExist(err) {
				t.Fatalf("usage observation published a successful source: %v", err)
			}
		})
	}
}
