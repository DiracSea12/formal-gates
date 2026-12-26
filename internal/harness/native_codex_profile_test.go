package harness

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"formal-gates/internal/engine/definition"
	"formal-gates/internal/engine/plan"
	"formal-gates/internal/engine/worker"
	"formal-gates/internal/engine/workflow"
	"formal-gates/internal/jsondoc"
	"formal-gates/internal/settings"
)

// codexProfilePeer reports configuration from the actual thread parameters
// and rejects turn/start before model execution.
func codexProfilePeer(path string) {
	log, err := os.Create(path)
	if err != nil {
		panic(err)
	}
	defer log.Close()
	decoder, encoder := json.NewDecoder(os.Stdin), json.NewEncoder(os.Stdout)
	for {
		var message map[string]any
		if err := decoder.Decode(&message); err == io.EOF {
			return
		} else if err != nil {
			panic(err)
		}
		if err := json.NewEncoder(log).Encode(message); err != nil {
			panic(err)
		}
		if message["id"] == nil {
			continue
		}
		response := map[string]any{"id": message["id"], "result": map[string]any{}}
		switch message["method"] {
		case "initialize":
		case "thread/start", "thread/resume":
			if gate := os.Getenv("FORMAL_GATES_CODEX_PROFILE_GATE"); gate != "" && !codexThreadGatePassed(gate) {
				return
			}
			params := message["params"]
			parent := jsondoc.Get(params, "approvalPolicy") == "never"
			threadID := "profile-thread"
			if parent {
				threadID = filepath.Base(filepath.Dir(path))
			}
			if message["method"] == "thread/resume" && (jsondoc.Get(params, "threadId") != threadID || jsondoc.Get(params, "excludeTurns") != true || jsondoc.Get(params, "dynamicTools") != nil) {
				panic("resume must select the original thread and declarations")
			}
			profile, sandbox := "native-default", "readOnly"
			if permissions, ok := jsondoc.Get(params, "permissions").(string); ok {
				if jsondoc.Get(params, "sandbox") != nil {
					panic("permissions and sandbox must be exclusive")
				}
				profile, sandbox = permissions, "workspaceWrite"
			}
			if jsondoc.Get(params, "sandbox") == "read-only" {
				profile = "native-readonly"
			}
			configuration := map[string]any{"thread": map[string]any{"id": threadID, "ephemeral": false}, "cwd": jsondoc.Get(params, "cwd"), "model": jsondoc.Get(params, "model"), "sandbox": map[string]any{"type": sandbox}, "approvalPolicy": "on-request", "approvalsReviewer": "user"}
			configuration["serviceTier"] = jsondoc.Get(params, "serviceTier")
			if parent {
				thread := jsondoc.Object(configuration["thread"])
				thread["source"], thread["path"] = "vscode", path
				configuration["approvalPolicy"] = "never"
				configuration["reasoningEffort"] = jsondoc.Get(jsondoc.Get(params, "config"), "model_reasoning_effort")
			}
			if os.Getenv("FORMAL_GATES_CODEX_PROFILE_ACK") != "missing" {
				if os.Getenv("FORMAL_GATES_CODEX_PROFILE_ACK") == "different" {
					profile = "another-profile"
				}
				configuration["activePermissionProfile"] = map[string]any{"id": profile, "extends": nil}
			}
			response["result"] = configuration
		case "turn/start":
			delete(response, "result")
			response["error"] = map[string]any{"code": -32000, "message": "profile peer stops before model execution"}
		default:
			panic(fmt.Sprintf("unexpected method: %v", message["method"]))
		}
		if err := encoder.Encode(response); err != nil {
			panic(err)
		}
	}
}

func TestCodexOptionsReachNativeThreadAndPersistForRecovery(t *testing.T) {
	root := resolveNativePath(t.TempDir())
	executable, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	binding, err := NativeBinding("codex", settings.Values{Native: map[string]string{"codexExecutable": executable, "codexHome": root, "codexConfigRoot": root}})
	if err != nil {
		t.Fatal(err)
	}
	log := filepath.Join(root, "peer.jsonl")
	jsondoc.Object(binding["environment"])["FORMAL_GATES_CODEX_PROFILE_PEER"] = log
	request := map[string]any{"provider": "codex", "binding": binding, "workspace": root, "prompt": "metadata peer", "read_only": false, "model": "profile-model", "options": map[string]any{"service_tier": "native-fast", "model_context_window": "262000"}}
	if err := writeAtomicJSON(filepath.Join(root, "native-request.json"), request); err != nil {
		t.Fatal(err)
	}
	_, err = codexNative.run(request, root, ExecutionServices{})
	if err == nil || !strings.Contains(err.Error(), "profile peer stops before model execution") {
		t.Fatalf("native execution: %v", err)
	}
	source, err := readJSONFile(filepath.Join(root, "native-source.json"))
	if err != nil {
		t.Fatal(err)
	}
	var nativeThreadRequest any
	decoder := json.NewDecoder(bytes.NewReader(readTestFileBytes(t, log)))
	for decoder.More() {
		var frame map[string]any
		if err := decoder.Decode(&frame); err != nil {
			t.Fatal(err)
		}
		if frame["method"] == "thread/start" {
			if nativeThreadRequest != nil {
				t.Fatal("duplicate native thread start")
			}
			nativeThreadRequest = frame["params"]
		}
	}
	sent := jsondoc.Get(source, "thread_request")
	if !jsondoc.ValuesEqual(sent, nativeThreadRequest) || jsondoc.Get(sent, "serviceTier") != "native-fast" || jsondoc.Text(jsondoc.Get(jsondoc.Get(sent, "config"), "model_context_window")) != "262000" {
		t.Fatalf("persisted options differ from native input: %v / %v", sent, nativeThreadRequest)
	}
	if err := codexVerifyOptions(request, sent); err != nil {
		t.Fatal(err)
	}
	jsondoc.Object(jsondoc.Get(sent, "config"))["model_context_window"] = 1
	if err := codexVerifyOptions(request, sent); err == nil {
		t.Fatal("changed recovery context accepted")
	}
	request["options"] = map[string]any{"unknown": "x"}
	if err := codexVerifyOptions(request, sent); err == nil {
		t.Fatal("unknown option accepted")
	}
}

func TestCodexPermissionProfileUsesIssuedBinding(t *testing.T) {
	for _, test := range []struct {
		name, profile, ack, capability string
		readOnly, resume, managedQA    bool
	}{
		{name: "workspace", profile: ":workspace"},
		{name: "named-profile", profile: "project-permissions"},
		{name: "native-default"},
		{name: "readonly", profile: ":workspace", readOnly: true},
		{name: "missing-profile", profile: ":workspace", ack: "missing"},
		{name: "different-profile", profile: ":workspace", ack: "different"},
		{name: "issued-user-interaction", profile: ":workspace", capability: "USER_INTERACTION"},
		{name: "resumed-user-interaction", profile: ":workspace", capability: "USER_INTERACTION", resume: true},
		{name: "issued-native-command", profile: ":workspace", capability: "NATIVE_COMMAND"},
		{name: "issued-managed-qa", profile: ":workspace", readOnly: true, managedQA: true},
		{name: "resumed-managed-qa", profile: ":workspace", readOnly: true, managedQA: true, resume: true},
	} {
		t.Run(test.name, func(t *testing.T) {
			root := resolveNativePath(t.TempDir())
			directory := filepath.Join(root, "job")
			if err := os.MkdirAll(directory, 0700); err != nil {
				t.Fatal(err)
			}
			executable, err := os.Executable()
			if err != nil {
				t.Fatal(err)
			}
			t.Setenv("CODEX_PERMISSION_PROFILE", test.profile)
			binding, err := NativeBinding("codex", settings.Values{Native: map[string]string{"codexExecutable": executable, "codexHome": root, "codexConfigRoot": root}})
			if err != nil {
				t.Fatal(err)
			}
			environment := jsondoc.Object(binding["environment"])
			if got, present := environment["CODEX_PERMISSION_PROFILE"]; (test.profile != "" && got != test.profile) || (test.profile == "" && present) {
				t.Fatalf("captured profile = %v (present %v), want %q", got, present, test.profile)
			}
			log := filepath.Join(directory, "peer.jsonl")
			environment["FORMAL_GATES_CODEX_PROFILE_PEER"] = log
			environment["FORMAL_GATES_CODEX_PROFILE_ACK"] = test.ack
			request := map[string]any{"provider": "codex", "binding": binding, "workspace": root, "prompt": "Do not execute a model", "read_only": test.readOnly, "model": "profile-model"}
			if test.capability != "" || test.managedQA {
				batch := plan.DevelopmentBatch{ID: "issued-batch", ExecutionRequirements: []string{test.capability}}
				material := worker.Material{Input: workflow.WorkerInput{
					Handler:     definition.HandlerDevelopmentBatch,
					InputCodec:  workflow.WorkerInputCodec,
					OutputCodec: worker.OutputCodec,
					Pending:     workflow.PendingAction{ActionID: "issued-action"},
					Validation:  &workflow.ValidationInput{Development: &workflow.DevelopmentInput{Batch: batch}},
				}}
				if test.managedQA {
					material.Input.Handler = definition.HandlerQADesign
					material.Input.Validation = &workflow.ValidationInput{Handler: definition.HandlerQADesign}
				}
				path := filepath.Join(root, "material.json")
				if err := writeAtomicJSON(path, material); err != nil {
					t.Fatal(err)
				}
				request["engine"] = map[string]any{
					"execution":      map[string]any{"actionId": "issued-action"},
					"workerMaterial": map[string]any{"path": path, "actionId": "issued-action"},
				}
				if test.resume {
					tools := &nativeWorkspaceTools{provider: "codex", readOnly: test.readOnly, material: &material}
					declarations, err := tools.projectedSchemas(nil)
					if err != nil {
						t.Fatal(err)
					}
					digest, err := codexToolDeclarationDigest(declarations)
					if err != nil {
						t.Fatal(err)
					}
					request["sourceResult"] = "original-result"
					request["continuation"] = map[string]any{
						"provider": "codex",
						"payload": map[string]any{
							"threadId": "profile-thread", "toolsDigest": digest, "readOnly": test.readOnly,
							"policy": map[string]any{"approvalPolicy": "on-request", "approvalsReviewer": "user"},
						},
					}
				}
			}
			if err := writeAtomicJSON(filepath.Join(directory, "native-request.json"), request); err != nil {
				t.Fatal(err)
			}
			original := readTestFileBytes(t, filepath.Join(directory, "native-request.json"))
			t.Setenv("CODEX_PERMISSION_PROFILE", "ambient-profile-after-capture")
			_, executeErr := codexNative.run(request, directory, ExecutionServices{})
			badProfile := test.ack != ""
			wantError := "profile peer stops before model execution"
			if badProfile {
				wantError = "native permission profile differs or is missing"
			}
			if executeErr == nil || !strings.Contains(executeErr.Error(), wantError) {
				t.Fatalf("execute error = %v, want %s", executeErr, wantError)
			}
			var threadRequest map[string]any
			turns := 0
			decoder := json.NewDecoder(bytes.NewReader(readTestFileBytes(t, log)))
			for decoder.More() {
				var message map[string]any
				if err := decoder.Decode(&message); err != nil {
					t.Fatal(err)
				}
				method := jsondoc.Text(message["method"])
				if strings.HasPrefix(method, "thread/") {
					want := "thread/start"
					if test.resume {
						want = "thread/resume"
					}
					if method != want {
						t.Fatalf("thread method = %s, want %s", method, want)
					}
					if threadRequest != nil {
						t.Fatal("duplicate native thread request")
					}
					threadRequest = jsondoc.Object(message["params"])
				}
				if method == "turn/start" {
					turns++
				}
			}
			wantPermissions := any(nil)
			if !test.readOnly && test.profile != "" {
				wantPermissions = test.profile
			}
			if threadRequest == nil || !jsondoc.ValuesEqual(threadRequest["permissions"], wantPermissions) || (test.readOnly && threadRequest["sandbox"] != "read-only") || (!test.readOnly && threadRequest["sandbox"] != nil) {
				t.Fatalf("issued thread permissions = %v, profile %q readonly %v", threadRequest, test.profile, test.readOnly)
			}
			if threadRequest["approvalPolicy"] != nil || threadRequest["approvalsReviewer"] != nil {
				t.Fatal("thread overrode the original approval policy", threadRequest)
			}
			var wantInput any
			if test.capability == "USER_INTERACTION" {
				wantInput = true
			}
			if got := jsondoc.Get(threadRequest["config"], "features.default_mode_request_user_input"); got != wantInput {
				t.Fatalf("native request_user_input setting = %v, want %v", got, wantInput)
			}
			var directNamespaces any
			if test.managedQA {
				directNamespaces = []any{"functions"}
			}
			config := threadRequest["config"]
			if got := jsondoc.Get(config, "features.code_mode.direct_only_tool_namespaces"); !jsondoc.ValuesEqual(got, directNamespaces) {
				t.Fatalf("thread direct tool namespaces = %v, want %v", got, directNamespaces)
			}
			if jsondoc.Get(config, "features.shell_tool") != !test.readOnly || jsondoc.Get(config, "features.unified_exec") != !test.readOnly {
				t.Fatal("thread changed its native command permission", config)
			}
			if test.managedQA && !test.resume {
				declarations := jsondoc.List(threadRequest["dynamicTools"])
				if len(declarations) != 2 || jsondoc.Get(declarations[0], "name") != nativeWorkspaceTool || jsondoc.Get(declarations[1], "name") != nativeSemanticTool ||
					jsondoc.Get(declarations[0], "namespace") != nil || jsondoc.Get(declarations[1], "namespace") != nil {
					t.Fatal("thread changed its original managed declarations", declarations)
				}
			}
			if (badProfile && turns != 0) || (!badProfile && turns != 1) {
				t.Fatalf("turn requests = %d, invalid profile %v", turns, badProfile)
			}
			for i := 0; i < 2; i++ {
				t.Setenv("CODEX_PERMISSION_PROFILE", fmt.Sprintf("ambient-recovery-%d", i))
				identity, err := NativeStartEvidence("codex", directory, ExecutionServices{})
				if (badProfile && (err == nil || !strings.Contains(err.Error(), wantError))) || (!badProfile && (err != nil || identity == "")) {
					t.Fatalf("recovered start = %q, %v", identity, err)
				}
			}
			if !bytes.Equal(original, readTestFileBytes(t, filepath.Join(directory, "native-request.json"))) {
				t.Fatal("execution or start recovery changed the original issued binding")
			}
		})
	}
}
