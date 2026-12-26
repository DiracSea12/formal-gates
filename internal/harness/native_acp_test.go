package harness

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"formal-gates/internal/host"
	"formal-gates/internal/jsondoc"
)

func TestACPSelectionProbeWaitsForOptions(t *testing.T) {
	directory, workspace := resolveNativePath(t.TempDir()), resolveNativePath(t.TempDir())
	executable, echo := startPeer(t, peerScript{Workspace: workspace, DSHDefault: map[string]any{"provider": "provider", "model": "native-model"}, Steps: []peerStep{
		{On: `"method":"initialize"`, Send: `{"id":"@ID@","result":{"protocolVersion":1,"agentCapabilities":{"sessionCapabilities":{"resume":{},"close":{}}}}}`},
		{On: `"method":"session/new"`, Params: map[string]any{"cwd": workspace, "mcpServers": []any{}}, Send: `{"id":"@ID@","result":{"sessionId":"probe-session","configOptions":[]}}`},
		{On: `"method":"session/new"`, SleepSecs: 0.01, Send: `{"method":"session/update","params":{"sessionId":"probe-session","update":{"sessionUpdate":"config_option_update","configOptions":[{"id":"model","currentValue":"native-model","options":[{"group":"provider","options":[{"value":"native-model","name":"Native model"}]}]}]}}}`},
		{On: `"method":"session/close"`, Params: map[string]any{"sessionId": "probe-session"}, Send: `{"id":"@ID@","result":{}}`},
	}})
	request := map[string]any{"package_root": nativeTestPackage(t), "provider": "dsh", "binding": map[string]any{"provider": "dsh", "launch": map[string]any{"executable": executable}}, "workspace": workspace, "read_only": true, "probe": true, "selection_options": true}
	if err := writeAtomicJSON(filepath.Join(directory, "native-request.json"), request); err != nil {
		t.Fatal(err)
	}
	result, err := dshExecute(request, directory, true, ExecutionServices{})
	if err != nil {
		t.Fatal(err)
	}
	catalogue := result["selection_options"].(host.SelectionCatalogue)
	if catalogue.Current.Model != "native-model" || len(catalogue.Models) != 1 || catalogue.Models[0].Value != "native-model" || catalogue.Models[0].Label != "Native model" {
		t.Fatalf("probe returned unready selection: %+v", catalogue)
	}
	if frames := readTestFile(t, echo); strings.Contains(frames, `"method":"session/prompt"`) || strings.Contains(frames, `"method":"session/set_config_option"`) || strings.Count(frames, `"method":"session/close"`) != 1 {
		t.Fatalf("read-only catalogue probe must close the opened session once:\n%s", frames)
	}
}

func TestACPConfigurationPersistsAcknowledgedSelection(t *testing.T) {
	for _, outcome := range []string{"accepted", "different readback", "partial interruption"} {
		t.Run(outcome, func(t *testing.T) {
			directory, workspace := resolveNativePath(t.TempDir()), resolveNativePath(t.TempDir())
			created := map[string]any{"sessionId": "native-session", "configOptions": []any{map[string]any{"id": "model", "currentValue": "original-model", "options": []any{map[string]any{"value": "original-model"}, map[string]any{"value": "chosen-model"}}}, map[string]any{"id": "reasoning_effort", "currentValue": "high", "options": []any{map[string]any{"value": "high"}, map[string]any{"value": "max"}}}}}
			method := "session/new"
			params := map[string]any{"cwd": workspace, "mcpServers": []any{}}
			steps := []peerStep{
				{On: `"method":"initialize"`, Params: map[string]any{"protocolVersion": 1, "clientCapabilities": map[string]any{}}, Send: `{"id":"@ID@","result":{"protocolVersion":1,"agentCapabilities":{"sessionCapabilities":{"resume":{},"close":{}}}}}`},
				{On: `"method":"` + method + `"`, Params: params, Send: `{"id":"@ID@","result":` + mustCanonical(t, created) + `}`},
			}
			modelReply := "chosen-model"
			if outcome == "different readback" {
				modelReply = "unexpected-model"
			}
			steps = append(steps, peerStep{On: `"configId":"model"`, Params: map[string]any{"sessionId": "native-session", "configId": "model", "value": "chosen-model"}, Send: `{"id":"@ID@","result":{"configOptions":[{"id":"model","currentValue":"` + modelReply + `"},{"id":"reasoning_effort","currentValue":"high","options":[{"value":"high"},{"value":"max"}]}]}}`})
			if outcome != "different readback" {
				step := peerStep{On: `"configId":"reasoning_effort"`, Params: map[string]any{"sessionId": "native-session", "configId": "reasoning_effort", "value": "max"}, Send: `{"id":"@ID@","result":{"configOptions":[{"id":"model","currentValue":"chosen-model"},{"id":"reasoning_effort","currentValue":"max"}]}}`}
				if outcome == "partial interruption" {
					step.Send = ""
					step.Close = true
				}
				steps = append(steps, step)
			}
			if outcome != "partial interruption" {
				steps = append(steps, peerStep{On: `"method":"session/close"`, Params: map[string]any{"sessionId": "native-session"}, Send: `{"id":"@ID@","result":{}}`})
			}
			executable, echo := startPeer(t, peerScript{Workspace: workspace, Steps: steps})
			dispatch := &nativeDispatch{directory: directory, workspace: workspace, request: map[string]any{"model": "chosen-model", "reasoning_effort": "max"}}
			session, err := dispatch.connect(acpSessionSpec{prefix: "NATIVE", argv: []string{executable}, hooks: dshHooks(), capable: dshCapable})
			if err != nil {
				t.Fatal(err)
			}
			defer session.close()
			if err := session.open(); err != nil {
				t.Fatal(err)
			}
			// Until configuration is acknowledged the platform is still
			// starting: no session identity is recorded.
			if _, err := os.Stat(filepath.Join(directory, "identity.json")); !os.IsNotExist(err) {
				t.Fatalf("opened session recorded its identity before configuration: %v", err)
			}
			err = session.configure()
			if outcome == "accepted" && err != nil || outcome == "different readback" && (err == nil || !strings.Contains(err.Error(), "model selection was not applied")) || outcome == "partial interruption" && (err == nil || !strings.Contains(err.Error(), "native ACP process closed")) {
				t.Fatalf("native configuration: %v", err)
			}
			persisted, err := readJSONFile(filepath.Join(directory, "identity.json"))
			if outcome != "accepted" {
				if !os.IsNotExist(err) {
					t.Fatalf("failed configuration recorded a started session: %v %v", persisted, err)
				}
				return
			}
			if err != nil || jsondoc.Get(persisted, "identity") != "native-session" || jsondoc.Get(persisted, "workspace") != workspace || !jsondoc.ValuesEqual(jsondoc.Get(persisted, "acknowledgement"), created) || jsondoc.Get(jsondoc.Get(persisted, "selection"), "model") != "chosen-model" || jsondoc.Get(jsondoc.Get(persisted, "selection"), "reasoning_effort") != "max" {
				t.Fatalf("persisted native configuration: %v %v", persisted, err)
			}
			body, err := os.ReadFile(echo)
			if err != nil || strings.Contains(string(body), `"method":"session/prompt"`) {
				t.Fatalf("configuration invoked a model: %v", err)
			}
		})
	}
}

func TestACPConfigurationWaitsForSelection(t *testing.T) {
	for _, scenario := range []string{"missing catalogue", "empty catalogue", "current matches without catalogue", "update before create response", "empty rejection then update", "update before empty rejection", "unsupported", "ordinary setting error", "closed while waiting", "default current"} {
		t.Run(scenario, func(t *testing.T) {
			directory, workspace := resolveNativePath(t.TempDir()), resolveNativePath(t.TempDir())
			option := func(current string, choices []any) map[string]any {
				return map[string]any{"id": "model", "currentValue": current, "options": choices}
			}
			choices := []any{map[string]any{"group": "provider", "options": []any{map[string]any{"value": "original"}, map[string]any{"value": "wanted"}}}}
			created := map[string]any{"sessionId": "session-1"}
			requested, sets, failure := "wanted", 1, ""
			if scenario == "current matches without catalogue" {
				created["configOptions"] = []any{map[string]any{"id": "model", "currentValue": "wanted"}}
				sets = 0
			} else if scenario != "missing catalogue" && scenario != "update before create response" && scenario != "closed while waiting" {
				created["configOptions"] = []any{option("original", choices)}
			}
			if scenario == "empty catalogue" {
				created["configOptions"] = []any{option("original", []any{})}
				sets, failure = 0, "NATIVE_MODEL_UNAVAILABLE: native platform reported an empty model catalogue"
			}
			if scenario == "unsupported" {
				created["configOptions"] = []any{option("original", []any{map[string]any{"value": "original"}})}
				sets, failure = 0, "NATIVE_CONFIG: requested model is not advertised; no fallback"
			}
			if scenario == "default current" {
				requested, sets = "", 0
			}
			if scenario == "closed while waiting" {
				sets, failure = 0, "native ACP process closed its output"
			}
			if scenario == "ordinary setting error" {
				failure = `"uri":"Model not found: wanted. Available models: original"`
			}
			if scenario == "empty rejection then update" || scenario == "update before empty rejection" {
				sets, failure = 1, "NATIVE_MODEL_UNAVAILABLE: Model not found: wanted. Available models: "
			}
			update := func(session string, config any) string {
				return `{"method":"session/update","params":{"sessionId":"` + session + `","update":{"sessionUpdate":"config_option_update","configOptions":` + mustCanonical(t, config) + `}}}`
			}
			full := []any{option("original", choices)}
			method := "session/new"
			params := map[string]any{"cwd": workspace, "mcpServers": []any{}}
			steps := []peerStep{{On: `"method":"initialize"`, Send: `{"id":"@ID@","result":{"protocolVersion":1}}`}}
			if scenario == "update before create response" {
				steps = append(steps, peerStep{On: `"method":"` + method + `"`, Send: update("session-1", full)})
			}
			steps = append(steps, peerStep{On: `"method":"` + method + `"`, Params: params, Send: `{"id":"@ID@","result":` + mustCanonical(t, created) + `}`})
			if scenario == "missing catalogue" || scenario == "empty catalogue" || scenario == "current matches without catalogue" {
				steps = append(steps,
					peerStep{On: `"method":"` + method + `"`, Send: update("child", []any{option("child", []any{map[string]any{"value": "child"}})})},
					peerStep{On: `"method":"` + method + `"`, Send: `{"method":"session/update","params":{"sessionId":"session-1","update":{"sessionUpdate":"available_commands_update","availableCommands":[]}}}`})
				if sets == 0 {
					full = []any{option("wanted", choices)}
				}
				steps = append(steps, peerStep{On: `"method":"` + method + `"`, SleepSecs: 0.01, Send: update("session-1", full)})
			}
			if scenario == "closed while waiting" {
				steps = append(steps, peerStep{On: `"method":"` + method + `"`, SleepSecs: 0.01, Close: true})
			}
			setParams := map[string]any{"sessionId": "session-1", "configId": "model", "value": "wanted"}
			if scenario == "empty rejection then update" || scenario == "update before empty rejection" {
				if scenario == "update before empty rejection" {
					steps = append(steps, peerStep{On: `"id":3,`, Send: update("session-1", full)})
				}
				steps = append(steps, peerStep{On: `"id":3,`, Params: setParams, Send: `{"id":"@ID@","error":{"code":-32002,"message":"Resource not found","data":{"uri":"Model not found: wanted. Available models: "}}}`})
				if scenario == "empty rejection then update" {
					steps = append(steps,
						peerStep{On: `"id":3,`, Send: `{"id":"configuration-barrier","method":"test/configuration","params":{}}`},
						peerStep{On: `"id":"configuration-barrier"`, Send: update("session-1", full)})
				}
			}
			if sets > 0 && !strings.Contains(failure, "NATIVE_MODEL_UNAVAILABLE") {
				id := `"id":3,`
				reply := `{"id":"@ID@","result":{"configOptions":[{"id":"model","currentValue":"wanted","options":[{"value":"wanted"}]}]}}`
				if scenario == "ordinary setting error" {
					reply = `{"id":"@ID@","error":{"code":-32002,"message":"Resource not found","data":{"uri":"Model not found: wanted. Available models: original"}}}`
				}
				steps = append(steps, peerStep{On: id, Params: setParams, Send: reply})
			}
			executable, echo := startPeer(t, peerScript{Workspace: workspace, Steps: steps})
			dispatch := &nativeDispatch{directory: directory, workspace: workspace, request: map[string]any{"model": requested}}
			session, err := dispatch.connect(acpSessionSpec{prefix: "NATIVE", argv: []string{executable}, hooks: devinHooks(), capable: devinCapable})
			if err != nil {
				t.Fatal(err)
			}
			defer session.close()
			err = session.open()
			if err == nil {
				err = session.configure()
			}
			if failure == "" && err != nil || failure != "" && (err == nil || !strings.Contains(err.Error(), failure)) {
				t.Fatalf("configure=%v, expected %q", err, failure)
			}
			body := readTestFile(t, echo)
			if count := strings.Count(body, `"method":"session/set_config_option"`); count != sets || strings.Contains(body, `"method":"session/prompt"`) {
				t.Fatalf("setting count=%d want=%d; frames=%s", count, sets, body)
			}
			persisted, err := readJSONFile(filepath.Join(directory, "identity.json"))
			if failure != "" {
				if !os.IsNotExist(err) {
					t.Fatalf("failed configuration persisted %v, %v", persisted, err)
				}
				return
			}
			wantModel := "wanted"
			if requested == "" {
				wantModel = "original"
			}
			if err != nil || !jsondoc.ValuesEqual(jsondoc.Get(persisted, "acknowledgement"), created) || jsondoc.Get(jsondoc.Get(persisted, "selection"), "model") != wantModel {
				t.Fatalf("persisted=%v error=%v", persisted, err)
			}
		})
	}
}
