package harness

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"formal-gates/internal/engine/definition"
	"formal-gates/internal/engine/worker"
	"formal-gates/internal/host"
	"formal-gates/internal/jsondoc"
)

func TestNativeChildRejectsRunnerPermissionChoices(t *testing.T) {
	for _, provider := range []string{"codex", "claude", "dsh"} {
		adapter, err := host.Lookup(provider)
		if err != nil || adapter.Children == nil {
			t.Fatal("native child descriptor unavailable", provider, err)
		}
		for _, options := range []map[string]string{{"trust": "true"}, {"force": "true"}, {"permission_mode": "bypassPermissions"}} {
			if err := adapter.Children.CheckOptions(options); err == nil || !strings.Contains(err.Error(), "HOST_OPTIONS_UNAVAILABLE") {
				t.Fatal("runner options reached an unsupported native child", provider, options, err)
			}
		}
	}
}

func TestCursorPermissionAlwaysRestrictsActualMCPServerAndTool(t *testing.T) {
	for _, role := range []struct {
		name, handler string
		readOnly      bool
	}{
		{"readiness", definition.HandlerReadinessPlan, true},
		{"gate", definition.HandlerGate, true},
		{"development-preparation", definition.HandlerDevelopmentBatch, true},
		{"development", definition.HandlerDevelopmentBatch, false},
	} {
		t.Run(role.name, func(t *testing.T) {
			t.Parallel()
			directory, workspace := nativeToolFixture(t)
			request, err := readJSONFile(filepath.Join(directory, "native-request.json"))
			if err != nil {
				t.Fatal(err)
			}
			jsondoc.Object(request)["provider"] = "cursor"
			jsondoc.Object(request)["read_only"] = role.readOnly
			jsondoc.Object(request)["options"] = map[string]any{"force": "true", "trust": "true"}
			if err := writeAtomicJSON(filepath.Join(directory, "native-request.json"), request); err != nil {
				t.Fatal(err)
			}
			path := jsondoc.Text(jsondoc.Get(jsondoc.Get(jsondoc.Get(request, "engine"), "workerMaterial"), "path"))
			body, err := os.ReadFile(path)
			if err != nil {
				t.Fatal(err)
			}
			var material worker.Material
			if err := json.Unmarshal(body, &material); err != nil {
				t.Fatal(err)
			}
			material.Input.Handler = role.handler
			material.ReadOnly = role.readOnly
			if err := writeAtomicJSON(path, material); err != nil {
				t.Fatal(err)
			}
			root := t.TempDir()
			if err := writeAtomicJSON(filepath.Join(directory, "native-source.json"), map[string]any{"pluginRoot": root}); err != nil {
				t.Fatal(err)
			}
			server := "plugin-" + filepath.Base(root) + "-gatetasks"
			admitted, recorded := 0, 0
			services := ExecutionServices{AdmitWorkspace: func(job string, original map[string]any) (worker.WorkspaceAccess, error) {
				if job != directory || original["workspace"] != workspace || original["provider"] != "cursor" {
					t.Fatal("permission admission changed its issued job", job, original)
				}
				admitted++
				return nativeToolAdmission(job, original)
			}, RecordToolWrite: func(job string, original, input map[string]any) error {
				if job != directory || original["workspace"] != workspace {
					t.Fatal("native write observation changed its issued job")
				}
				recorded++
				return nil
			}}
			permission := func(input map[string]any) bool {
				t.Helper()
				payload, err := json.Marshal(input)
				if err != nil {
					t.Fatal(err)
				}
				var out, errout bytes.Buffer
				if code := cursorToolPermission([]string{directory}, bytes.NewReader(payload), &out, &errout, services); code != 0 || errout.Len() != 0 {
					t.Fatalf("native permission: code=%d stdout=%s stderr=%s", code, &out, &errout)
				}
				var result map[string]any
				if err := json.Unmarshal(out.Bytes(), &result); err != nil || len(result) != 1 || (result["permission"] != "allow" && result["permission"] != "deny") {
					t.Fatalf("invalid permission response: %s %v", &out, err)
				}
				return result["permission"] == "allow"
			}
			for _, tool := range []string{nativeWorkspaceTool, nativeSemanticTool} {
				arguments := map[string]any{"action": "context"}
				if tool == nativeSemanticTool {
					arguments = map[string]any{"interruptionReason": "unable to complete"}
				}
				beforeInput, err := json.Marshal(arguments)
				if err != nil {
					t.Fatal(err)
				}
				// Cursor's MCP hooks omit cwd and expose the server only in the second hook.
				pre := map[string]any{"hook_event_name": "preToolUse", "tool_name": "MCP:" + tool, "tool_input": arguments}
				before := map[string]any{"hook_event_name": "beforeMCPExecution", "tool_name": tool, "mcp_server_name": server, "tool_input": string(beforeInput)}
				for range 2 {
					if !permission(pre) {
						t.Errorf("MCP %s was rejected before its server hook", tool)
						continue
					}
					if !permission(before) {
						t.Errorf("MCP %s was rejected by its server hook", tool)
					}
				}
			}
			if admitted != 8 {
				t.Errorf("MCP composition admission count = %d; want 8", admitted)
			}
			wantRecorded := 0
			if role.handler == definition.HandlerDevelopmentBatch {
				wantRecorded = 8
			}
			if recorded != wantRecorded {
				t.Errorf("MCP write observation count = %d; want %d", recorded, wantRecorded)
			}
			for _, input := range []struct {
				server, tool, cwd string
				allowed           bool
			}{
				{server, "workspace", workspace, true},
				{server, "submit_semantics", "", true},
				{"unrelated", "workspace", workspace, false},
				{"formal-gates", "workspace", workspace, false},
				{server, "unrelated", workspace, false},
				{"workspace", server, "", false},
				{server, "workspace", t.TempDir(), false},
			} {
				if allowed := permission(map[string]any{"hook_event_name": "beforeMCPExecution", "mcp_server_name": input.server, "tool_name": input.tool, "cwd": input.cwd}); allowed != input.allowed {
					t.Errorf("actual MCP %s/%s at %s: allowed=%t; want %t", input.server, input.tool, input.cwd, allowed, input.allowed)
				}
			}
			for _, cwd := range []string{workspace, t.TempDir()} {
				want := role.handler == definition.HandlerDevelopmentBatch || cwd == workspace
				if permission(map[string]any{"hook_event_name": "preToolUse", "tool_name": "MCP:workspace", "cwd": cwd}) != want {
					t.Errorf("MCP workspace qualification at %s; want %t", cwd, want)
				}
			}
			for _, tool := range []string{"Read", "Grep", "Shell", "MCP:unrelated"} {
				if permission(map[string]any{"hook_event_name": "preToolUse", "tool_name": tool}) != (role.handler == definition.HandlerDevelopmentBatch) {
					t.Errorf("native %s escaped its issued role", tool)
				}
			}
			if err := os.WriteFile(filepath.Join(directory, "withdrawn"), nil, 0600); err != nil {
				t.Fatal(err)
			}
			for _, input := range []map[string]any{
				{"hook_event_name": "preToolUse", "tool_name": "MCP:workspace"},
				{"hook_event_name": "beforeMCPExecution", "tool_name": "workspace", "mcp_server_name": server},
			} {
				payload, err := json.Marshal(input)
				if err != nil {
					t.Fatal(err)
				}
				beforeRecorded := recorded
				var out, errout bytes.Buffer
				if code := cursorToolPermission([]string{directory}, bytes.NewReader(payload), &out, &errout, services); code != 1 || out.Len() != 0 || !strings.Contains(errout.String(), "original action was withdrawn") || recorded != beforeRecorded {
					t.Fatalf("withdrawn permission: code=%d stdout=%s stderr=%s recorded=%d", code, &out, &errout, recorded)
				}
			}
		})
	}
}
