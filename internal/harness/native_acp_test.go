package harness

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestACPConfigurationPersistsAcknowledgedSelection(t *testing.T) {
	for _, resume := range []bool{false, true} {
		for _, outcome := range []string{"accepted", "different readback", "partial interruption"} {
			entry := "new"
			if resume {
				entry = "resume"
			}
			t.Run(entry+"/"+outcome, func(t *testing.T) {
				directory, workspace := resolveNativePath(t.TempDir()), resolveNativePath(t.TempDir())
				created := map[string]any{"sessionId": "native-session", "configOptions": []any{map[string]any{"id": "model", "currentValue": "original-model"}, map[string]any{"id": "reasoning_effort", "currentValue": "high"}}}
				method := "session/new"
				params := map[string]any{"cwd": workspace, "mcpServers": []any{}}
				identity := ""
				if resume {
					method = "session/resume"
					identity = "native-session"
					params["sessionId"] = identity
				}
				steps := []peerStep{
					{On: `"method":"initialize"`, Params: map[string]any{"protocolVersion": 1, "clientCapabilities": map[string]any{}}, Send: `{"id":"@ID@","result":{"protocolVersion":1,"agentCapabilities":{"sessionCapabilities":{"resume":{},"close":{}}}}}`},
					{On: `"method":"` + method + `"`, Params: params, Send: `{"id":"@ID@","result":` + mustCanonical(t, created) + `}`},
				}
				modelReply := "chosen-model"
				if outcome == "different readback" {
					modelReply = "unexpected-model"
				}
				steps = append(steps, peerStep{On: `"configId":"model"`, Params: map[string]any{"sessionId": "native-session", "configId": "model", "value": "chosen-model"}, Send: `{"id":"@ID@","result":{"configOptions":[{"id":"model","currentValue":"` + modelReply + `"},{"id":"reasoning_effort","currentValue":"high"}]}}`})
				if outcome != "different readback" {
					step := peerStep{On: `"configId":"reasoning_effort"`, Params: map[string]any{"sessionId": "native-session", "configId": "reasoning_effort", "value": "max"}, Send: `{"id":"@ID@","result":{"configOptions":[{"id":"model","currentValue":"chosen-model"},{"id":"reasoning_effort","currentValue":"max"}]}}`}
					if outcome == "partial interruption" {
						step.Send = ""
						step.Close = true
					}
					steps = append(steps, step)
				}
				executable, echo := startPeer(t, peerScript{Workspace: workspace, Steps: steps})
				dispatch := &acpDispatch{identity: identity, nativeDispatch: &nativeDispatch{directory: directory, workspace: workspace, request: map[string]any{"model": "chosen-model", "reasoning_effort": "max"}}}
				session, err := dispatch.connect(acpSessionSpec{prefix: "NATIVE", argv: []string{executable}, hooks: dshHooks(), resume: "session/resume", capable: dshCapable})
				if err != nil {
					t.Fatal(err)
				}
				defer session.close()
				if err := session.open(); err != nil {
					t.Fatal(err)
				}
				initial, err := readJSONFile(filepath.Join(directory, "identity.json"))
				if err != nil || getOf(initial, "identity") != "native-session" || !valuesEqual(getOf(initial, "acknowledgement"), created) || getOf(getOf(initial, "selection"), "model") != "original-model" || getOf(getOf(initial, "selection"), "reasoning_effort") != "high" {
					t.Fatalf("opened native identity: %v %v", initial, err)
				}
				err = session.configure()
				if outcome == "accepted" && err != nil || outcome == "different readback" && (err == nil || !strings.Contains(err.Error(), "model selection was not applied")) || outcome == "partial interruption" && (err == nil || !strings.Contains(err.Error(), "native ACP process closed")) {
					t.Fatalf("native configuration: %v", err)
				}
				persisted, err := readJSONFile(filepath.Join(directory, "identity.json"))
				if err != nil {
					t.Fatal(err)
				}
				wantModel, wantEffort := "chosen-model", "max"
				if outcome == "different readback" {
					wantModel, wantEffort = "original-model", "high"
				}
				if outcome == "partial interruption" {
					wantEffort = "high"
				}
				if getOf(persisted, "identity") != "native-session" || getOf(persisted, "workspace") != workspace || !valuesEqual(getOf(persisted, "acknowledgement"), created) || getOf(getOf(persisted, "selection"), "model") != wantModel || getOf(getOf(persisted, "selection"), "reasoning_effort") != wantEffort {
					t.Fatalf("persisted native configuration: %v", persisted)
				}
				body, err := os.ReadFile(echo)
				if err != nil || strings.Contains(string(body), `"method":"session/prompt"`) {
					t.Fatalf("configuration invoked a model: %v", err)
				}
			})
		}
	}
}
