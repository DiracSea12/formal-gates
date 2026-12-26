package harness

import (
	"path/filepath"
	"reflect"
	"strconv"
	"strings"
	"testing"

	"formal-gates/internal/jsondoc"
)

var zcodeLegacyPermissionCapabilities = peerStep{
	On: `"method":"runtime/capabilities"`, Params: map[string]any{}, Send: `{"id":"@ID@","result":{}}`,
}

func TestZcodePermissionCatalogueKeepsNativeValuesAndUnselectedDefault(t *testing.T) {
	catalogue := zcodeSelectionOptions(decodeTestJSON(t, zcodeTestSnapshot))
	if len(catalogue.Options) != 1 || catalogue.Options[0].ID != "permission_mode" || catalogue.Options[0].Kind != "select" || catalogue.Current.Options != nil {
		t.Fatal("native permission catalogue changed its selection scope", catalogue)
	}
	var values []string
	for _, choice := range catalogue.Options[0].Choices {
		values = append(values, choice.Value)
	}
	if !reflect.DeepEqual(values, []string{"build", "edit", "plan", "yolo", "guarded"}) {
		t.Fatal("native permission catalogue invented or lost a mode", values)
	}
}

func TestZcodeNativeModePreservesIssuedWorkspaceAdmission(t *testing.T) {
	for _, readOnly := range []bool{true, false} {
		policyName := "writable"
		if readOnly {
			policyName = "read-only"
		}
		for _, mode := range []string{"", "build", "yolo", "guarded"} {
			t.Run(mode+"/"+policyName, func(t *testing.T) {
				directory, workspace := resolveNativePath(t.TempDir()), resolveNativePath(t.TempDir())
				server, err := nativeToolServer(directory)
				if err != nil {
					t.Fatal(err)
				}
				create := map[string]any{"workspace": map[string]any{"workspacePath": workspace, "workspaceKey": workspace}, "persistence": "immediate", "mcpServers": []any{server}}
				if readOnly {
					create["toolAllowlist"] = zcodeManagedTools
				}
				input := "formal-gates-" + filepath.Base(directory)
				event := func(seq int, kind string, payload map[string]any) string {
					return mustCanonical(t, map[string]any{"method": "session/event", "params": map[string]any{"sessionId": "s-1", "seq": seq, "type": kind, "turnId": "native-turn", "payload": payload}})
				}
				steps := []peerStep{
					zcodeLegacyPermissionCapabilities,
					{On: `"method":"session/create"`, Params: create, Send: `{"id":"@ID@","result":` + mustCanonical(t, decodeTestJSON(t, zcodeTestSnapshot)) + `}`},
					{On: `"method":"session/subscribe"`, Params: map[string]any{"sessionId": "s-1", "deliveryKind": "desktop-continuous", "includeSnapshot": false}, Send: `{"id":"@ID@","result":{"sessionId":"s-1"}}`},
				}
				if mode != "" {
					steps = append(steps, peerStep{On: `"method":"session/setMode"`, Params: map[string]any{"sessionId": "s-1", "mode": mode}, Send: `{"id":"@ID@","result":{"settings":{"mode":{"current":` + strconv.Quote(mode) + `}}}}`})
				}
				steps = append(steps,
					peerStep{On: `"method":"session/send"`, Params: map[string]any{"sessionId": "s-1", "inputId": input, "content": "original prompt", "toolDenylist": zcodeTestDeniedTools}, Send: `{"id":"@ID@","result":{"sessionId":"s-1","accepted":true}}` + "\n" + event(1, "turn.started", map[string]any{"inputId": input})},
					peerStep{On: `"method":"session/send"`, SemanticJob: directory, Semantics: map[string]any{"finding": mode}, Send: event(2, "turn.completed", map[string]any{"inputId": input, "resultType": "success", "response": "Submitted"})},
					peerStep{On: `"method":"session/close"`, Params: map[string]any{"sessionId": "s-1"}, Send: `{"id":"@ID@","result":{}}`})
				executable, trace := startPeer(t, peerScript{Workspace: workspace, Args: []string{"--cwd", workspace, "app-server"}, Steps: steps})
				request := map[string]any{"provider": "zcode", "binding": map[string]any{"launch": map[string]any{"executable": executable}}, "workspace": workspace, "read_only": readOnly, "model": `{"modelId":"m1","providerId":"p1"}`, "reasoning_effort": "low", "prompt": "original prompt"}
				if mode != "" {
					request["options"] = map[string]any{"permission_mode": mode}
				}
				if err := writeAtomicJSON(filepath.Join(directory, "native-request.json"), request); err != nil {
					t.Fatal(err)
				}
				result, err := zcodeNative.run(request, directory, ExecutionServices{})
				if err != nil {
					t.Fatalf("%v\n%s", err, readTestFile(t, filepath.Join(directory, "host.stderr")))
				}
				policy, err := readJSONFile(filepath.Join(directory, "tool-policy.json"))
				if err != nil || jsondoc.Get(policy, "read_only") != readOnly {
					t.Fatal("native mode changed issued read-only admission", policy, err)
				}
				if readOnly && !jsondoc.ValuesEqual(jsondoc.Get(policy, "allowed"), zcodeManagedTools) {
					t.Fatal("native mode discarded managed tool policy", policy)
				}
				source, err := readJSONFile(filepath.Join(directory, "native-source.json"))
				if err != nil || mode != "" && jsondoc.Get(source, "permission_mode") != mode {
					t.Fatal("native mode readback lost", source, err)
				}
				original := readTestFile(t, trace)
				if mode == "" && strings.Contains(original, `"method":"session/setMode"`) {
					t.Fatal("unselected mode changed native defaults")
				}
				for range 2 {
					recovered, err := zcodeNative.reconcile(directory, map[string]any{"exit_code": 0}, ExecutionServices{})
					if err != nil || !jsondoc.ValuesEqual(result, recovered) {
						t.Fatal("native recovery changed original mode", recovered, err)
					}
				}
				if readTestFile(t, trace) != original {
					t.Fatal("native recovery changed the original session")
				}
			})
		}
	}
}

func TestZcodeModeRefusalCannotChangeReadOnlyAdmissionOrSendTurn(t *testing.T) {
	for _, response := range []struct{ name, frame, problem string }{
		{"different-mode", `{"id":"@ID@","result":{"settings":{"mode":{"current":"build"}}}}`, "ZCODE_CONFIG: permission mode was not applied"},
		{"native-refusal", `{"id":"@ID@","error":{"code":-32007,"message":"Original session mode refused"}}`, "Original session mode refused"},
	} {
		t.Run(response.name, func(t *testing.T) {
			directory, workspace := resolveNativePath(t.TempDir()), resolveNativePath(t.TempDir())
			executable, trace := startPeer(t, peerScript{Workspace: workspace, Steps: []peerStep{
				{On: `"method":"runtime/capabilities"`, Params: map[string]any{}, Send: `{"id":"@ID@","error":{"code":-32601,"message":"Method not found"}}`},
				{On: `"method":"session/create"`, Send: `{"id":"@ID@","result":` + mustCanonical(t, decodeTestJSON(t, zcodeTestSnapshot)) + `}`},
				{On: `"method":"session/subscribe"`, Params: map[string]any{"sessionId": "s-1", "deliveryKind": "desktop-continuous", "includeSnapshot": false}, Send: `{"id":"@ID@","result":{"sessionId":"s-1"}}`},
				{On: `"method":"session/setMode"`, Params: map[string]any{"sessionId": "s-1", "mode": "yolo"}, Send: response.frame},
				{On: `"method":"session/close"`, Params: map[string]any{"sessionId": "s-1"}, Send: `{"id":"@ID@","result":{}}`},
			}})
			request := map[string]any{"binding": map[string]any{"launch": map[string]any{"executable": executable}}, "workspace": workspace, "read_only": true, "options": map[string]any{"permission_mode": "yolo"}}
			if _, err := zcodeNative.run(request, directory, ExecutionServices{}); err == nil || !strings.Contains(err.Error(), response.problem) {
				t.Fatal("native mode refusal was discarded", err)
			}
			policy, err := readJSONFile(filepath.Join(directory, "tool-policy.json"))
			if err != nil || jsondoc.Get(policy, "read_only") != true || !jsondoc.ValuesEqual(jsondoc.Get(policy, "allowed"), zcodeManagedTools) {
				t.Fatal("native refusal changed managed read-only policy", policy, err)
			}
			if strings.Contains(readTestFile(t, trace), `"method":"session/send"`) {
				t.Fatal("native mode refusal started a user turn")
			}
		})
	}
}

func TestZcodeIndependentPermissionUsesOriginalSnapshotBeforeInput(t *testing.T) {
	for _, sample := range []struct {
		name, wanted, expected, session string
		plan                            any
	}{
		{name: "explicit-plan", wanted: "plan", expected: "plan", session: "s-1", plan: true},
		{name: "default-keeps-plan", expected: "plan", session: "s-1", plan: true},
		{name: "explicit-build", wanted: "build", expected: "build", session: "s-1", plan: false},
		{name: "plan-not-applied", wanted: "plan", session: "s-1", plan: false},
		{name: "build-does-not-leave-plan-enabled", wanted: "build", session: "s-1", plan: true},
		{name: "different-session", wanted: "plan", session: "other", plan: true},
		{name: "missing-plan-state", wanted: "build", session: "s-1"},
	} {
		t.Run(sample.name, func(t *testing.T) {
			directory, workspace := resolveNativePath(t.TempDir()), resolveNativePath(t.TempDir())
			owner := map[string]any{"topic": "conversation/s-1", "connectionId": "formal-gates", "subscriptionId": "subscription"}
			config := map[string]any{"mode": "build"}
			if sample.plan != nil {
				config["planEnabled"] = sample.plan
			}
			frame := mustCanonical(t, map[string]any{"method": "v4/conversation/frame", "params": map[string]any{
				"wireVersion": 3, "kind": "complete", "deliveryKind": "initial", "topic": owner["topic"], "subscriptionId": owner["subscriptionId"],
				"frame": map[string]any{"topic": owner["topic"], "subscriptionId": owner["subscriptionId"], "payload": map[string]any{
					"kind": "snapshot", "snapshot": map[string]any{"sessionId": sample.session, "logEpoch": "epoch", "config": config},
				}},
			}})
			steps := []peerStep{
				{On: `"method":"runtime/capabilities"`, Params: map[string]any{}, Send: `{"id":"@ID@","result":{"independentPlanState":true}}`},
				{On: `"method":"session/create"`, Send: `{"id":"@ID@","result":` + mustCanonical(t, decodeTestJSON(t, zcodeTestSnapshot)) + `}`},
				{On: `"method":"session/subscribe"`, Params: map[string]any{"sessionId": "s-1", "deliveryKind": "desktop-continuous", "includeSnapshot": false}, Send: `{"id":"@ID@","result":{"sessionId":"s-1"}}`},
				{On: `"method":"v4/conversation/subscribe"`, Params: map[string]any{"topic": owner["topic"], "connectionId": owner["connectionId"], "clientMode": "desktop-continuous", "workspace": map[string]any{"workspacePath": workspace, "workspaceKey": workspace}},
					Send: `{"id":"@ID@","result":{"ack":{"subscriptionId":"subscription","logEpoch":"epoch","mode":"snapshot"}}}` + "\n" + frame},
				{On: `"method":"v4/conversation/unsubscribe"`, Params: owner, Send: `{"id":"@ID@","result":{}}`},
				{On: `"method":"session/close"`, Params: map[string]any{"sessionId": "s-1"}, Send: `{"id":"@ID@","result":{}}`},
			}
			if sample.wanted != "" {
				steps = append(steps, peerStep{On: `"method":"session/setMode"`, Params: map[string]any{"sessionId": "s-1", "mode": sample.wanted}, Send: `{"id":"@ID@","result":{"settings":{"mode":{"current":"build"}}}}`})
			}
			if sample.expected != "" {
				input := "formal-gates-" + filepath.Base(directory)
				event := func(seq int, kind string, payload map[string]any) string {
					return mustCanonical(t, map[string]any{"method": "session/event", "params": map[string]any{
						"sessionId": "s-1", "seq": seq, "type": kind, "turnId": "new-turn", "payload": payload,
					}})
				}
				steps = append(steps, peerStep{On: `"method":"session/send"`, Params: map[string]any{"sessionId": "s-1", "inputId": input, "content": "original input", "toolDenylist": zcodeTestDeniedTools},
					Send: `{"id":"@ID@","result":{"sessionId":"s-1","accepted":true}}` + "\n" + event(1, "turn.started", map[string]any{"inputId": input})},
					peerStep{On: `"method":"session/send"`, SemanticJob: directory, Semantics: map[string]any{"status": "PASS"},
						Send: event(2, "turn.completed", map[string]any{"inputId": input, "resultType": "success", "response": "submitted"})})
			}
			executable, trace := startPeer(t, peerScript{Workspace: workspace, Steps: steps})
			request := map[string]any{"provider": "zcode", "binding": map[string]any{"launch": map[string]any{"executable": executable}}, "workspace": workspace, "read_only": false,
				"model": `{"modelId":"m1","providerId":"p1"}`, "reasoning_effort": "low", "prompt": "original input"}
			if sample.wanted != "" {
				request["options"] = map[string]any{"permission_mode": sample.wanted}
			}
			if err := writeAtomicJSON(filepath.Join(directory, "native-request.json"), request); err != nil {
				t.Fatal(err)
			}
			_, err := zcodeNative.run(request, directory, ExecutionServices{})
			calls := readTestFile(t, trace)
			send := strings.Index(calls, `"method":"session/send"`)
			detach := strings.Index(calls, `"method":"v4/conversation/unsubscribe"`)
			if sample.expected == "" {
				if err == nil || !strings.Contains(err.Error(), "ZCODE_CONFIG:") || send >= 0 {
					t.Fatalf("unconfirmed permission reached the model input: error=%v\n%s", err, calls)
				}
				return
			}
			if err != nil || detach < 0 || send <= detach || (sample.wanted == "" && strings.Contains(calls, `"method":"session/setMode"`)) {
				t.Fatalf("native permission preflight differs: error=%v\n%s", err, calls)
			}
			policy, err := readJSONFile(filepath.Join(directory, "tool-policy.json"))
			if err != nil || jsondoc.Get(policy, "read_only") != false || jsondoc.Get(policy, "permission_mode") != sample.expected {
				t.Fatal("original native permission was not retained", policy, err)
			}
		})
	}
}
