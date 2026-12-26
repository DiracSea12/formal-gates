package harness

import (
	"bytes"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"

	"formal-gates/internal/engine/definition"
	"formal-gates/internal/engine/vcs"
	"formal-gates/internal/engine/worker"
	"formal-gates/internal/engine/workflow"
	"formal-gates/internal/host"
	"formal-gates/internal/jsondoc"
)

const zcodeCommandSession = "sess_3b54c41a-e927-4939-954f-aa3fb8d18e83"
const zcodeCommandTurn = "turn_d0db71f6-572f-4d77-a0bd-1ef9317bce12"

func zcodeControllerFixture(t *testing.T, directory string, editChecks bool) {
	t.Helper()
	path := filepath.Join(directory, "native-request.json")
	original, err := readJSONFile(path)
	if err != nil {
		t.Fatal(err)
	}
	request := jsondoc.Object(original)
	request["provider"] = host.ZCode
	signTestHandoff(request, map[string]any{"provider": host.DeepSeek, "parent": "original-controller", "editChecks": editChecks})
	input := "formal-gates-" + filepath.Base(directory)
	if err := writeAtomicJSON(path, request); err != nil {
		t.Fatal(err)
	}
	if err := writeAtomicJSON(filepath.Join(directory, "native-source.json"), map[string]any{"sessionId": zcodeCommandSession, "inputId": input}); err != nil {
		t.Fatal(err)
	}
	var journal bytes.Buffer
	encoder := json.NewEncoder(&journal)
	for _, frame := range []any{
		map[string]any{"request": map[string]any{"id": 3, "method": "session/send", "params": map[string]any{"sessionId": zcodeCommandSession, "inputId": input, "content": "Original task"}}},
		map[string]any{"id": 3, "result": map[string]any{"sessionId": zcodeCommandSession, "accepted": true, "stateRevision": 1}},
		map[string]any{"method": "session/event", "params": map[string]any{"sessionId": zcodeCommandSession, "turnId": zcodeCommandTurn, "seq": 2, "type": "turn.started", "payload": map[string]any{"inputId": input}}},
	} {
		if err := encoder.Encode(frame); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(filepath.Join(directory, "native-events.jsonl"), journal.Bytes(), 0600); err != nil {
		t.Fatal(err)
	}
}

func zcodeControllerMetadata(workspace string, span any) map[string]any {
	return map[string]any{"session_id": zcodeCommandSession, "turn_id": zcodeCommandTurn, "span_id": span,
		"runtime_scope": "main", "workspace_path": workspace, "workspace_key": workspace}
}

func TestZcodeDelegatedCommandsPreserveOriginalCallsAndControllerOutcomes(t *testing.T) {
	directory, workspace := nativeToolFixtureFor(t, definition.HandlerDevelopmentBatch)
	zcodeControllerFixture(t, directory, false)
	const command = "echo original"
	const first, second, refused = "d14f05ba-b2d8-4b", "25cbabc9-a312-44", "2cc9dbd1-3410-4b"
	var issued []string
	services := ExecutionServices{AdmitWorkspace: func(job string, request map[string]any) (worker.WorkspaceAccess, error) {
		access, err := nativeToolAdmission(job, request)
		access.NativeCommand = func(call, shell string) (func() (json.RawMessage, error), error) {
			if job != directory || request["workspace"] != workspace || shell != command {
				t.Errorf("delegation changed the issued operation: %q %v %q", job, request, shell)
			}
			issued = append(issued, call)
			if call == refused {
				return nil, errors.New("original controlling host refused this command")
			}
			return func() (json.RawMessage, error) {
				return mustJSON(t, map[string]any{"exit_code": 7, "stdout": call, "stderr": "original diagnostic"}), nil
			}, nil
		}
		return access, err
	}}
	for i, span := range []string{first, second, refused} {
		metadata := zcodeControllerMetadata(workspace, span)
		if i == 0 {
			metadata = map[string]any{"com.zcode/request-context": metadata}
		}
		raw := callManagedNativeMCP(t, directory, nativeCommandTool, map[string]any{"command": command}, metadata, services)
		result := jsondoc.Get(decodeTestJSON(t, raw), "result")
		if span == refused {
			if jsondoc.Get(result, "isError") != true || !strings.Contains(raw, "original controlling host refused this command") {
				t.Fatalf("original refusal did not reach the requesting tool: %s", raw)
			}
			continue
		}
		content := jsondoc.List(jsondoc.Get(result, "content"))
		if jsondoc.Get(result, "isError") != false || len(content) != 1 {
			t.Fatalf("original command %s returned %s", span, raw)
		}
		body := decodeTestJSON(t, jsondoc.Text(jsondoc.Get(content[0], "text")))
		if !jsondoc.ValuesEqual(body, map[string]any{"exit_code": 7, "stdout": span, "stderr": "original diagnostic"}) {
			t.Fatalf("original result streams or status changed: %s", raw)
		}
	}
	if !reflect.DeepEqual(issued, []string{first, second, refused}) {
		t.Fatal("same input did not retain distinct original native calls", issued)
	}
}

func TestZcodeDelegatedCommandRejectsMissingSpanAndUnissuedScope(t *testing.T) {
	directory, workspace := nativeToolFixtureFor(t, definition.HandlerDevelopmentBatch)
	zcodeControllerFixture(t, directory, false)
	services := ExecutionServices{AdmitWorkspace: func(string, map[string]any) (worker.WorkspaceAccess, error) {
		t.Error("unbound command reached controlling host admission")
		return worker.WorkspaceAccess{}, errors.New("unexpected admission")
	}}
	for _, entry := range []struct {
		name, field string
		wrong       any
		message     string
	}{
		{"missing-span", "span_id", nil, "requires its original native call"},
		{"invalid-span", "span_id", 27, "requires its original native call"},
		{"blank-span", "span_id", " ", "requires its original native call"},
		{"child", "runtime_scope", "subagent", "differs from its original workspace and turn"},
		{"other-workspace", "workspace_key", t.TempDir(), "differs from its original workspace and turn"},
		{"other-session", "session_id", "unrelated-session", "did not come from the original native turn"},
		{"other-turn", "turn_id", "unrelated-turn", "did not come from the original native turn"},
	} {
		t.Run(entry.name, func(t *testing.T) {
			metadata := zcodeControllerMetadata(workspace, "d14f05ba-b2d8-4b")
			metadata[entry.field] = entry.wrong
			raw := callManagedNativeMCP(t, directory, nativeCommandTool, map[string]any{"command": "echo original"},
				map[string]any{"com.zcode/request-context": metadata}, services)
			if !strings.Contains(raw, entry.message) {
				t.Fatalf("unbound operation did not fail on its original boundary: %s", raw)
			}
		})
	}
}

func TestZcodeDelegatedEditRecoversTheOriginalCheckedMutation(t *testing.T) {
	tools, workspace := nativeEditCheckFixture(t)
	directory := tools.directory
	zcodeControllerFixture(t, directory, true)
	const editSpan, readSpan = "d14f05ba-b2d8-4b", "25cbabc9-a312-44"
	const waiting = "original controller has not returned a check receipt"
	var calls []string
	var checks []workflow.NativeEditCheck
	services := ExecutionServices{AdmitWorkspace: func(job string, request map[string]any) (worker.WorkspaceAccess, error) {
		access, err := nativeToolAdmission(job, request)
		access.NativeEditCheck = func(call string, check workflow.NativeEditCheck) (func() (json.RawMessage, error), error) {
			calls, checks = append(calls, call), append(checks, check)
			if len(calls) == 1 {
				return nil, errors.New(waiting)
			}
			return func() (json.RawMessage, error) {
				checkDir := workflow.NativeEditCheckDirectory(job, check.Edit, check.Check)
				streams := map[string]any{}
				for name, body := range map[string]string{"stdout.log": "source output", "stderr.log": "source diagnostic"} {
					path := filepath.Join(checkDir, name)
					if err := os.WriteFile(path, []byte(body), 0600); err != nil {
						return nil, err
					}
					proof, err := fileProofOf(path)
					if err != nil {
						return nil, err
					}
					streams[name] = proof
				}
				physical := mustJSON(t, map[string]any{"environment_digest": "source-environment", "streams": streams})
				if err := os.WriteFile(filepath.Join(checkDir, "process.json"), physical, 0600); err != nil {
					return nil, err
				}
				return mustJSON(t, map[string]any{"exit_code": 0, "dispatched": true, "environment_digest": "source-environment",
					"request_digest": check.RequestDigest, "source_digest": check.SourceDigest, "native_process_digest": fmt.Sprintf("%x", sha256.Sum256(physical))}), nil
			}, nil
		}
		return access, err
	}}
	edit := map[string]any{"action": "create", "name": "created.txt", "content": "Original edit"}
	reply := callManagedNativeMCP(t, directory, nativeWorkspaceTool, edit, zcodeControllerMetadata(workspace, editSpan), services)
	if !strings.Contains(reply, waiting) {
		t.Fatal("the original unresolved check was not reported on the original connection", reply)
	}
	reply = callManagedNativeMCP(t, directory, nativeWorkspaceTool, map[string]any{"action": "list"}, zcodeControllerMetadata(workspace, readSpan), services)
	if jsondoc.Get(jsondoc.Get(decodeTestJSON(t, reply), "result"), "isError") != false {
		t.Fatal("reading after the original check returned did not resume the same job", reply)
	}
	checkCall := editSpan + ":edit:1:1"
	if !reflect.DeepEqual(calls, []string{checkCall, checkCall}) || len(checks) != 2 || !reflect.DeepEqual(checks[0], checks[1]) {
		t.Fatal("observation reopened the edit under a different original call or check", calls, checks)
	}
	check := checks[0]
	if check.SourceDigest == "" || check.RequestDigest == "" || len(check.Argv) < 2 || check.Stdin != "" || !vcs.SamePath(check.Environment["FORMAL_GATES_WORKSPACE"], workspace) {
		t.Fatal("the original typed request lost its workspace inputs", check)
	}
	if body, err := os.ReadFile(filepath.Join(workspace, "created.txt")); err != nil || string(body) != "Original edit" {
		t.Fatal("recovery altered the original write", string(body), err)
	}
	var fact nativeToolFact
	evidence := json.NewDecoder(bytes.NewReader(readTestFileBytes(t, tools.evidence)))
	if err := evidence.Decode(&fact); err != nil || fact.Kind != "edit" || fact.CallID != editSpan || !jsondoc.ValuesEqual(decodeTestJSON(t, string(fact.Content)), edit) {
		t.Fatal("persisted source does not show the original span and mutation bytes", fact, err)
	}
	if err := evidence.Decode(&fact); err != nil || fact.Kind != "listing" {
		t.Fatal("resuming with a read repeated the original edit", fact, err)
	}
	if _, err := os.Stat(filepath.Join(workspace, ".gates", "tmp", "check-count")); !os.IsNotExist(err) {
		t.Fatal("the target started the original source's approved check", err)
	}
}

func TestZcodeDelegatedSessionRetainsTheManagedToolsAndNativeMode(t *testing.T) {
	for _, writable := range []bool{true, false} {
		t.Run(fmt.Sprint(writable), func(t *testing.T) {
			handler := definition.HandlerGate
			if writable {
				handler = definition.HandlerDevelopmentBatch
			}
			directory, workspace := nativeToolFixtureFor(t, handler)
			zcodeControllerFixture(t, directory, false)
			request, err := readJSONFile(filepath.Join(directory, "native-request.json"))
			if err != nil {
				t.Fatal(err)
			}
			fields := jsondoc.Object(request)
			fields["options"] = map[string]any{"permission_mode": "guarded"}
			server, err := nativeToolServer(directory)
			if err != nil {
				t.Fatal(err)
			}
			allowed := slices.Clone(zcodeManagedTools)
			if writable {
				allowed = append(allowed, "mcp__gatetasks__run_command")
			}
			executable, trace := startPeer(t, peerScript{Workspace: workspace, Args: []string{"--cwd", workspace, "app-server"}, Steps: []peerStep{
				zcodeLegacyPermissionCapabilities,
				{On: `"method":"session/create"`, Params: map[string]any{"workspace": map[string]any{"workspacePath": workspace, "workspaceKey": workspace},
					"persistence": "immediate", "mcpServers": []any{server}, "toolAllowlist": allowed}, Send: `{"id":"@ID@","result":` + mustCanonical(t, decodeTestJSON(t, zcodeTestSnapshot)) + `}`},
				{On: `"method":"session/subscribe"`, Params: map[string]any{"sessionId": "s-1", "deliveryKind": "desktop-continuous", "includeSnapshot": false}, Send: `{"id":"@ID@","result":{"sessionId":"s-1"}}`},
				{On: `"method":"session/setMode"`, Params: map[string]any{"sessionId": "s-1", "mode": "guarded"}, Send: `{"id":"@ID@","result":{"settings":{"mode":{"current":"guarded"}}}}`},
				{On: `"method":"session/close"`, Params: map[string]any{"sessionId": "s-1"}, Send: `{"id":"@ID@","result":{}}`},
			}})
			jsondoc.Object(fields["binding"])["launch"] = map[string]any{"executable": executable}
			req, err := zcodeParseRequest(fields, directory)
			if err != nil {
				t.Fatal(err)
			}
			session, err := zcodeOpenSession(req, directory, false)
			if err != nil {
				t.Fatalf("cannot open the original scoped session: %v\n%s", err, readTestFile(t, filepath.Join(directory, "host.stderr")))
			}
			if err := session.prepareTurn(req); err != nil {
				session.close()
				t.Fatal(err)
			}
			session.close()
			if wire := readTestFile(t, trace); strings.Contains(wire, `"method":"session/send"`) {
				t.Fatal("negotiating authority sent a user turn", wire)
			}
		})
	}
}
