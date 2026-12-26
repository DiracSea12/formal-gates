package harness

import (
	"bytes"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"

	"formal-gates/internal/engine/definition"
	"formal-gates/internal/engine/plan"
	"formal-gates/internal/engine/worker"
	"formal-gates/internal/engine/workflow"
	"formal-gates/internal/jsondoc"
)

func TestDeveloperNativeToolsFollowIssuedRole(t *testing.T) {
	for _, handler := range []string{definition.HandlerDevelopmentBatch, definition.HandlerRepair, definition.HandlerMergeResolve, definition.HandlerGate} {
		t.Run(handler, func(t *testing.T) {
			directory, workspace := nativeToolFixture(t)
			request, err := readJSONFile(filepath.Join(directory, "native-request.json"))
			if err != nil {
				t.Fatal(err)
			}
			materialPath := jsondoc.Text(jsondoc.Get(jsondoc.Get(jsondoc.Get(request, "engine"), "workerMaterial"), "path"))
			body, err := os.ReadFile(materialPath)
			if err != nil {
				t.Fatal(err)
			}
			var material worker.Material
			if err := json.Unmarshal(body, &material); err != nil {
				t.Fatal(err)
			}
			material.Input.Handler = handler
			if err := writeAtomicJSON(materialPath, material); err != nil {
				t.Fatal(err)
			}
			want := handler != definition.HandlerGate
			var writeRefusal error
			services := ExecutionServices{AdmitWorkspace: nativeToolAdmission, RecordToolWrite: func(job string, original, payload map[string]any) error {
				if job != directory {
					t.Fatal("native hook changed its original job")
				}
				if writeRefusal == nil && payload["tool_input"] != nil || writeRefusal != nil && jsondoc.Get(payload["tool_input"], "command") != "git add app.go" {
					t.Fatal("native hook changed its original tool input")
				}
				return writeRefusal
			}}
			for _, provider := range []string{"codex", "cursor"} {
				request.(map[string]any)["provider"] = provider
				if err := writeAtomicJSON(filepath.Join(directory, "native-request.json"), request); err != nil {
					t.Fatal(err)
				}
				for _, cwd := range []string{workspace, t.TempDir()} {
					var out, errout bytes.Buffer
					hook, _ := json.Marshal(map[string]any{"hook_event_name": "PreToolUse", "tool_name": "exec_command", "cwd": cwd})
					if provider == "cursor" {
						hook, _ = json.Marshal(map[string]any{"hook_event_name": "preToolUse", "tool_name": "Shell", "cwd": cwd})
					}
					if code := RunCommand([]string{provider + "-tool-permission", directory}, bytes.NewReader(hook), &out, &errout, services); code != 0 {
						t.Fatalf("%s: %s", provider, errout.String())
					}
					denied := strings.Contains(out.String(), `"deny"`)
					if denied == want {
						t.Fatalf("%s native command policy: %s", provider, out.String())
					}
				}
				if !want {
					continue
				}
				writeRefusal = &workflow.RejectedError{Code: workflow.CodeChangeBarrierActive, Detail: "original requirement change holds workspace writes"}
				hook := map[string]any{"hook_event_name": "PreToolUse", "tool_name": "exec_command", "cwd": workspace, "tool_input": map[string]string{"command": "git add app.go"}}
				if provider == "cursor" {
					hook["hook_event_name"], hook["tool_name"] = "preToolUse", "Shell"
				}
				body, err := json.Marshal(hook)
				if err != nil {
					t.Fatal(err)
				}
				var output, stderr bytes.Buffer
				if status := RunCommand([]string{provider + "-tool-permission", directory}, bytes.NewReader(body), &output, &stderr, services); status != 0 || stderr.Len() != 0 {
					t.Fatalf("%s did not return its permission decision: %d %s %s", provider, status, &output, &stderr)
				}
				var blocked map[string]any
				if err := json.Unmarshal(output.Bytes(), &blocked); err != nil {
					t.Fatal(err)
				}
				nested := jsondoc.Get(blocked, "hookSpecificOutput")
				if provider == "codex" && (jsondoc.Get(nested, "hookEventName") != "PreToolUse" ||
					jsondoc.Get(nested, "permissionDecision") != "deny" || jsondoc.Get(nested, "permissionDecisionReason") != writeRefusal.Error()) ||
					provider == "cursor" && (blocked["permission"] != "deny" || blocked["user_message"] != writeRefusal.Error() || blocked["agent_message"] != writeRefusal.Error()) {
					t.Fatalf("%s lost the original write refusal: %s", provider, &output)
				}
				writeRefusal = nil
			}
			argv, cwd, err := claudeArguments(request, directory, map[string]any{"executable": "claude"}, workspace, map[string]string{"CLAUDE_CONFIG_DIR": ""}, "")
			if err != nil || cwd != workspace {
				t.Fatalf("Claude arguments: %v %s %v", argv, cwd, err)
			}
			if slices.Contains(argv, "--tools") == want {
				t.Fatalf("Claude native tool policy: %v", argv)
			}
			temporary := t.TempDir()
			t.Setenv("TMP", temporary)
			t.Setenv("TEMP", temporary)
			argv, _, err = workbuddyArguments(request, directory, map[string]any{"executable": "workbuddy"}, workspace, map[string]string{}, "")
			if err != nil {
				t.Fatal(err)
			}
			if slices.Contains(argv, "--tools") == want {
				t.Fatalf("WorkBuddy native tool policy: %v", argv)
			}
			for i, arg := range argv {
				if arg == "--permission-mode" && argv[i+1] != "default" {
					t.Fatalf("native capability changed host permissions: %v", argv)
				}
			}
		})
	}
}

func TestDeveloperCommandsSurvivePreparationAndContinuation(t *testing.T) {
	directory, _ := nativeToolFixture(t)
	request, err := readJSONFile(filepath.Join(directory, "native-request.json"))
	if err != nil {
		t.Fatal(err)
	}
	path := jsondoc.Text(jsondoc.Get(jsondoc.Get(jsondoc.Get(request, "engine"), "workerMaterial"), "path"))
	for _, readOnly := range []bool{true, false} {
		material := worker.Material{ReadOnly: readOnly}
		material.Input.Handler = definition.HandlerDevelopmentBatch
		if err := writeAtomicJSON(path, material); err != nil {
			t.Fatal(err)
		}
		request.(map[string]any)["read_only"] = readOnly
		request.(map[string]any)["identity"] = "original-native-session"
		if !nativeCommands(request) {
			t.Fatal("implementation command capability was confused with workspace edit qualification")
		}
	}
}

func TestCodexNativeQuestionHookUsesIssuedCapability(t *testing.T) {
	for _, test := range []struct {
		name, capability string
	}{
		{name: "signed-interaction", capability: "USER_INTERACTION"},
		{name: "signed-command", capability: "NATIVE_COMMAND"},
		{name: "standalone"},
	} {
		t.Run(test.name, func(t *testing.T) {
			requiresUserInput := test.capability == "USER_INTERACTION"
			directory, workspace := nativeToolFixture(t)
			requestPath := filepath.Join(directory, "native-request.json")
			value, err := readJSONFile(requestPath)
			if err != nil {
				t.Fatal(err)
			}
			request := jsondoc.Object(value)
			request["provider"] = "codex"
			if test.capability == "" {
				delete(request, "engine")
			} else {
				path := jsondoc.Text(jsondoc.Get(jsondoc.Get(request["engine"], "workerMaterial"), "path"))
				batch := plan.DevelopmentBatch{ID: "issued-batch", ExecutionRequirements: []string{test.capability}}
				material := worker.Material{Input: workflow.WorkerInput{
					Handler:    definition.HandlerDevelopmentBatch,
					Pending:    workflow.PendingAction{ActionID: "issued-action"},
					Validation: &workflow.ValidationInput{Development: &workflow.DevelopmentInput{Batch: batch}},
				}}
				if err := writeAtomicJSON(path, material); err != nil {
					t.Fatal(err)
				}
			}
			if err := writeAtomicJSON(requestPath, request); err != nil {
				t.Fatal(err)
			}
			var observed []string
			services := ExecutionServices{AdmitWorkspace: nativeToolAdmission, RecordToolWrite: func(job string, original, payload map[string]any) error {
				if job != directory || jsondoc.Get(jsondoc.Get(original["engine"], "workerMaterial"), "actionId") != "issued-action" || payload["cwd"] != workspace {
					t.Fatal("native hook changed the original tool identity")
				}
				observed = append(observed, jsondoc.Text(payload["tool_name"]))
				return nil
			}}
			if test.capability == "" {
				services = ExecutionServices{}
			}
			tools := []string{"request_user_input_async", "request_user_input", "send_user_message_async", "exec_command"}
			for _, tool := range tools {
				body, err := json.Marshal(map[string]any{"hook_event_name": "PreToolUse", "tool_name": tool, "cwd": workspace})
				if err != nil {
					t.Fatal(err)
				}
				var out, stderr bytes.Buffer
				if code := RunCommand([]string{"codex-tool-permission", directory}, bytes.NewReader(body), &out, &stderr, services); code != 0 || stderr.Len() != 0 {
					t.Fatalf("native tool %s: exit %d, %s", tool, code, &stderr)
				}
				if requiresUserInput && tool == "request_user_input_async" {
					var envelope map[string]any
					if err := json.Unmarshal(out.Bytes(), &envelope); err != nil {
						t.Fatal(err)
					}
					decision := jsondoc.Object(envelope["hookSpecificOutput"])
					if decision["hookEventName"] != "PreToolUse" || decision["permissionDecision"] != "deny" || !strings.Contains(jsondoc.Text(decision["permissionDecisionReason"]), "request_user_input ") {
						t.Errorf("asynchronous question was not redirected to the original question tool: %s", &out)
					}
				} else if out.String() != "{}\n" {
					t.Errorf("native tool %s was unexpectedly restricted: %s", tool, &out)
				}
			}
			want := tools
			if requiresUserInput {
				want = tools[1:]
			} else if test.capability == "" {
				want = nil
			}
			if !slices.Equal(observed, want) {
				t.Errorf("ordinary tool observations = %v, want %v", observed, want)
			}
		})
	}
}

func TestDSHDeveloperProfilePreservesNativeTools(t *testing.T) {
	node, err := exec.LookPath("node")
	if err != nil {
		t.Skip("Node.js is unavailable")
	}
	for _, developer := range []bool{false, true} {
		role := "product-review"
		if developer {
			role = definition.HandlerDevelopmentBatch + "/issued"
		}
		directory := nativeSchemaToolFixture(t, "", "dsh", nativeSchemaRoleInputs()[role])
		nativeTestPackageRequest(t, directory)
		profile, err := makeDSHPatch(directory, false, false, "", nil, ExecutionServices{})
		if err != nil {
			t.Fatal(err)
		}
		script := `
import assert from 'node:assert/strict';
import {readFileSync} from 'node:fs';
import {pathToFileURL} from 'node:url';
const [{insert: [{name, config}]}] = JSON.parse(readFileSync(process.argv[1], 'utf8'));
const expected = process.argv[2] === 'true';
assert.equal(config.native_commands, expected);
assert.ok(name.endsWith('native_dsh.mjs'));
const {apply} = await import(pathToFileURL(process.argv[3]));
const hooks = new Map(); let guards = 0, restrictions = 0;
const ctx = {
  agentDefaultModel: {currentSelection: () => ({provider: 'local', model: 'fixture'})},
  tools: {register: () => () => {}, schemas: () => [{name: 'Bash'}, {name: 'workspace'}], guard: () => {guards++; return () => {}}},
  on: (name, fn) => hooks.set(name, fn), effect() {}, provide() {}
};
apply(ctx, config);
hooks.get('agent/created')({agent: {ctx: {tools: {restrict() {restrictions++}}}}});
assert.equal(guards, expected ? 0 : 1);
assert.equal(restrictions, expected ? 0 : 1);
`
		want := "false"
		if developer {
			want = "true"
		}
		_, source, _, _ := runtime.Caller(0)
		command := exec.Command(node, "--input-type=module", "-e", script, profile, want, filepath.Join(filepath.Dir(source), "native_dsh.mjs"))
		if out, err := command.CombinedOutput(); err != nil {
			t.Fatalf("DSH profile policy: %s %v", out, err)
		}
	}
}
