package harness

import (
	"bytes"
	"strings"
	"testing"

	"formal-gates/internal/commandline"
	"formal-gates/internal/engine/definition"
	"formal-gates/internal/engine/worker"
	"formal-gates/internal/host"
	"formal-gates/internal/jsondoc"
	"github.com/BurntSushi/toml"
)

func TestCodexHookRequiresItsOwnCommandAndDirectory(t *testing.T) {
	const input = `{"hook_event_name":"PreToolUse","tool_name":"gatesdispatch","tool_use_id":"exec-original"}`
	for _, args := range [][]string{
		{"codex-tool-permission"}, {"codex-tool-permission", ""}, {"codex-tool-permission", "job", "extra"},
		{"codex-parent-permission", "job"},
	} {
		var out, diagnostic bytes.Buffer
		if code := RunCommand(args, strings.NewReader(input), &out, &diagnostic, ExecutionServices{}); code != 2 || diagnostic.Len() == 0 || out.Len() != 0 {
			t.Fatal("invalid command reached a permission decision", args, code, out.String(), diagnostic.String())
		}
	}
}

func TestCodexHookKeepsControllerCommandsInTheAdmittedWorkspace(t *testing.T) {
	grant := &host.ExecutionGrant{Method: host.GrantHandoff, Handoff: &host.CommandHandoff{Provider: host.DeepSeek, Parent: "controller"}}
	op, _, services := codexWorkerFixture(t, definition.HandlerDevelopmentBatch, grant)
	active := false
	services.AdmitWorkspace = func(directory string, request map[string]any) (worker.WorkspaceAccess, error) {
		if directory != op.Directory || request["workspace"] != op.Workspace || !signedGrant(request).ControllerCommands() {
			t.Fatal("workspace admission lost its issued command handoff")
		}
		active = true
		return worker.WorkspaceAccess{Release: func() { active = false }}, nil
	}
	for _, tc := range []struct {
		tool, cwd string
		allow     bool
	}{
		{nativeCommandTool, op.Workspace, true},
		{nativeCommandTool, t.TempDir(), false},
		{"exec_command", op.Workspace, false},
		{"gatesdispatch", op.Workspace, false},
	} {
		raw := mustJSON(t, map[string]string{"hook_event_name": "PreToolUse", "tool_name": tc.tool, "cwd": tc.cwd})
		var out, diagnostic bytes.Buffer
		writer := immediateReplyWriter{write: func(body []byte) (int, error) {
			if !active {
				t.Fatal("permission reply escaped the admission window")
			}
			return out.Write(body)
		}}
		code := RunCommand([]string{"codex-tool-permission", op.Directory}, bytes.NewReader(raw), writer, &diagnostic, services)
		if code != 0 || active || diagnostic.Len() != 0 || (out.String() == "{}\n") != tc.allow {
			t.Fatal(tc, code, out.String(), diagnostic.String())
		}
		if !tc.allow {
			decision := jsondoc.Get(decodeTestJSON(t, out.String()), "hookSpecificOutput")
			if jsondoc.Get(decision, "permissionDecision") != "deny" || jsondoc.Get(decision, "permissionDecisionReason") != "Use the managed workspace interface instead of "+tc.tool {
				t.Fatal("lost runner denial", out.String())
			}
		}
	}
}

func TestCodexHookCommandPreservesNativeArguments(t *testing.T) {
	for _, binary := range []string{"C:/tools/formal-gates.exe", "C:/Program Files/formal-gates.exe", "C:/O'Reilly/formal-gates.exe"} {
		command := commandline.QuoteArg(binary) + " harness codex-tool-permission " + commandline.QuoteArg("C:/job's files")
		var config struct {
			Hooks struct {
				PreToolUse []struct{ Hooks []struct{ Command string } }
			}
		}
		if _, err := toml.Decode(codexPreToolUse(command), &config); err != nil {
			t.Fatal(err)
		}
		if got := config.Hooks.PreToolUse[0].Hooks[0].Command; got != command {
			t.Fatalf("hook command = %q, want %q", got, command)
		}
	}
}
