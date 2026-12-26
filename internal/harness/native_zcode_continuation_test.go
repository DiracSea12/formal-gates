package harness

import (
	"maps"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"formal-gates/internal/host"
	"formal-gates/internal/jsondoc"
)

func TestZcodeDevelopmentContinuationUsesOriginalSessionAndCurrentEvidence(t *testing.T) {
	const identity = "s-1"
	workspace := resolveNativePath(t.TempDir())
	location := map[string]any{"workspacePath": workspace, "workspaceKey": workspace}
	selection := map[string]any{"model": `{"modelId":"m1","providerId":"p1"}`, "reasoning_effort": "low"}
	snapshot := jsondoc.Object(decodeTestJSON(t, zcodeTestSnapshot))
	jsondoc.Object(snapshot["session"])["workspace"] = location
	first, next := filepath.Join(workspace, "original-job"), filepath.Join(workspace, "continuing-job")
	firstInput, currentInput := "formal-gates-original-job", "formal-gates-continuing-job"
	usage := func(output int) map[string]any {
		return map[string]any{"source": "provider", "modelRequestCount": 1, "inputTokens": 31, "outputTokens": output, "cacheReadTokens": 13}
	}
	event := func(input, turn, kind string, seq, output int) string {
		payload := map[string]any{"inputId": input}
		if kind == "turn.completed" {
			payload["resultType"], payload["usage"] = "success", usage(output)
		}
		return mustCanonical(t, map[string]any{"method": "session/event", "params": map[string]any{
			"sessionId": identity, "turnId": turn, "seq": seq, "type": kind, "payload": payload,
		}})
	}
	var continuation any
	for index, job := range []string{first, next} {
		created := index == 0
		input, turn, method, output := currentInput, "current-turn", "session/resume", 17
		if created {
			input, turn, method, output = firstInput, "original-turn", "session/create", 7
		}
		server, err := nativeToolServer(job)
		if err != nil {
			t.Fatal(err)
		}
		params := map[string]any{"workspace": location, "mcpServers": []any{server}}
		if created {
			params["persistence"] = "immediate"
		} else {
			params["sessionId"], params["toolAllowlist"] = identity, zcodeManagedTools
		}
		before := ""
		if !created {
			before = event(firstInput, "original-turn", "turn.completed", 2, 7) + "\n"
		}
		executable, trace := startPeer(t, peerScript{Workspace: workspace, Steps: []peerStep{
			zcodeLegacyPermissionCapabilities,
			{On: `"method":"` + method + `"`, Params: params, Send: `{"id":"@ID@","result":` + mustCanonical(t, snapshot) + `}`},
			{On: `"method":"session/subscribe"`, Params: map[string]any{"sessionId": identity, "deliveryKind": "desktop-continuous", "includeSnapshot": false}, Send: `{"id":"@ID@","result":{"sessionId":"s-1"}}`},
			{On: `"method":"session/setMode"`, Params: map[string]any{"sessionId": identity, "mode": "build"}, Send: `{"id":"@ID@","result":{"settings":{"mode":{"current":"build"}}}}`},
			{On: `"method":"session/send"`, Params: map[string]any{"sessionId": identity, "inputId": input, "content": input, "toolDenylist": zcodeTestDeniedTools}, Send: `{"id":"@ID@","result":{"sessionId":"s-1","accepted":true,"stateRevision":1}}` + "\n" + before + event(input, turn, "turn.started", 3, output)},
			{On: `"method":"session/send"`, SemanticJob: job, Semantics: map[string]any{"summary": turn, "remainingWork": "Finish the original task"}, Send: event(input, turn, "turn.completed", 4, output)},
			{On: `"method":"session/close"`, Params: map[string]any{"sessionId": identity}, Send: `{"id":"@ID@","result":{}}`},
		}})
		request := map[string]any{"provider": host.ZCode, "binding": map[string]any{"launch": map[string]any{"executable": executable}}, "workspace": workspace, "read_only": false,
			"model": selection["model"], "reasoning_effort": selection["reasoning_effort"], "prompt": input}
		if created {
			request["options"] = map[string]any{"permission_mode": "build"}
		}
		if err := writeAtomicJSON(filepath.Join(job, "native-request.json"), request); err != nil {
			t.Fatal(err)
		}
		issued := maps.Clone(request)
		if !created {
			issued["engine"] = map[string]any{"execution": map[string]any{"executionId": "current"}}
			issued["sourceResult"], issued["continuation"] = "earlier-result", continuation
		}
		receipt, err := zcodeNative.run(issued, job, ExecutionServices{})
		if err != nil || receipt["identity"] != identity || receipt["native_turn"] != turn || receipt["input_id"] != input {
			t.Fatalf("job %s: %v %v", job, receipt, err)
		}
		answer, err := readJSONFile(filepath.Join(job, "answer.json"))
		if err != nil || jsondoc.Get(answer, "summary") != turn {
			t.Fatalf("job %s used another invocation's semantic tool result: %v %v", job, answer, err)
		}
		start, err := readJSONFile(filepath.Join(job, "identity.json"))
		if err != nil || jsondoc.Get(start, "workspace") != workspace || !jsondoc.ValuesEqual(jsondoc.Get(start, "selection"), selection) ||
			zcodeVerifyStart(issued, jsondoc.Get(start, "acknowledgement"), identity) != nil {
			t.Fatalf("job %s did not preserve the acknowledged workspace and selection: %v %v", job, start, err)
		}
		original := readTestFile(t, trace)
		for range 2 {
			recovered, err := zcodeNative.reconcile(job, map[string]any{"exit_code": 0}, ExecutionServices{})
			if err != nil || !jsondoc.ValuesEqual(receipt, recovered) {
				t.Fatalf("job %s changed on reread: %v %v", job, recovered, err)
			}
			path, err := zcodeUsageSource(job, identity, issued)
			if err != nil || receipt["transcript"] != path {
				t.Fatal("the usage reader differs from the terminal's transcript", path, err)
			}
			descriptor, err := host.Lookup(host.ZCode)
			if err != nil {
				t.Fatal(err)
			}
			usage, err := descriptor.ReadUsage(strings.NewReader(readTestFile(t, path)))
			if err != nil || usage != (host.Usage{InputCacheMissTokens: 18, InputCacheHitTokens: 13, OutputTokens: int64(output)}) {
				t.Fatalf("job %s usage = %+v, error = %v", job, usage, err)
			}
		}
		if original != readTestFile(t, trace) || !created && strings.Contains(original, `"method":"session/create"`) {
			t.Fatal("observation sent another native request or continuation created a new session")
		}
		if created {
			handle, err := zcodeContinuationEvidence(job, identity)
			if err != nil {
				t.Fatal(err)
			}
			continuation = decodeTestJSON(t, string(mustJSON(t, handle)))
		}
	}
	// The saved current journal cannot replace the new turn with the old one.
	journal := filepath.Join(next, "native-events.jsonl")
	body := strings.ReplaceAll(readTestFile(t, journal), `"turnId":"current-turn"`, `"turnId":"original-turn"`)
	if err := os.WriteFile(journal, []byte(body), 0600); err != nil {
		t.Fatal(err)
	}
	if _, err := zcodeUsageSource(next, identity, nil); err == nil || !strings.Contains(err.Error(), "previous turn") {
		t.Fatal("the previous turn contributed usage to a continuing execution", err)
	}
}

func TestZcodeContinuationRequiresIssuedIdentityAndWorkspace(t *testing.T) {
	workspace := resolveNativePath(t.TempDir())
	request := map[string]any{"identity": "s-1"}
	if got, err := zcodeContinuationBinding(request); err != nil || got != nil {
		t.Fatal("a bare identity became a continuation", got, err)
	}
	request["continuation"] = map[string]any{"provider": host.ZCode, "payload": map[string]any{
		"sessionId": "s-1", "inputId": "old-input", "turnId": "old-turn", "workspace": workspace,
		"selection": map[string]any{"model": `{"modelId":"m1","providerId":"p1"}`, "reasoning_effort": "low"},
	}}
	if _, err := zcodeContinuationBinding(request); err == nil {
		t.Fatal("a continuation without issued progress was accepted")
	}
	request["engine"], request["sourceResult"] = map[string]any{"execution": map[string]any{"executionId": "current"}}, "earlier-result"
	for _, session := range []map[string]any{
		{"sessionId": "different-session", "workspace": map[string]any{"workspacePath": workspace}},
		{"sessionId": "s-1", "workspace": map[string]any{"workspacePath": t.TempDir()}},
		{"sessionId": "s-1"},
	} {
		acknowledgement := jsondoc.Object(decodeTestJSON(t, zcodeTestSnapshot))
		acknowledgement["session"] = session
		if err := zcodeVerifyStart(request, acknowledgement, jsondoc.Text(session["sessionId"])); err == nil {
			t.Fatal("unconfirmed resume was accepted", session)
		}
	}
}

func TestZcodeResumeRefusalRetainsNativeErrorWithoutCreatingAnotherSession(t *testing.T) {
	directory, workspace := resolveNativePath(t.TempDir()), resolveNativePath(t.TempDir())
	const identity = "missing-original-session"
	server, err := nativeToolServer(directory)
	if err != nil {
		t.Fatal(err)
	}
	executable, trace := startPeer(t, peerScript{Workspace: workspace, Steps: []peerStep{
		zcodeLegacyPermissionCapabilities,
		{On: `"method":"session/resume"`, Params: map[string]any{"sessionId": identity,
			"workspace": map[string]any{"workspacePath": workspace, "workspaceKey": workspace}, "mcpServers": []any{server}, "toolAllowlist": zcodeManagedTools},
			Send: `{"id":"@ID@","error":{"code":-32603,"message":"Original session record unavailable"}}`},
	}})
	request := map[string]any{
		"binding": map[string]any{"launch": map[string]any{"executable": executable}}, "workspace": workspace, "read_only": false,
		"engine": map[string]any{"execution": map[string]any{"executionId": "current"}}, "sourceResult": "earlier-result",
		"continuation": map[string]any{"provider": host.ZCode, "payload": map[string]any{
			"sessionId": identity, "inputId": "old-input", "turnId": "old-turn", "workspace": workspace,
			"selection": map[string]any{"model": `{"modelId":"m1","providerId":"p1"}`, "reasoning_effort": "low"},
		}},
	}
	if _, err := zcodeNative.run(request, directory, ExecutionServices{}); err == nil || !strings.Contains(err.Error(), `"code":-32603`) || !strings.Contains(err.Error(), "Original session record unavailable") {
		t.Fatal("the original resume refusal was concealed", err)
	}
	calls := readTestFile(t, trace)
	if strings.Count(calls, `"method":"session/resume"`) != 1 || strings.Contains(calls, `"method":"session/create"`) || strings.Contains(calls, `"method":"session/send"`) {
		t.Fatal("a refused session was replaced or fed input", calls)
	}
	if _, err := os.Stat(filepath.Join(directory, "identity.json")); !os.IsNotExist(err) {
		t.Fatal("a refused resume left a start receipt", err)
	}
}
