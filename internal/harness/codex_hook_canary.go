package harness

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strconv"

	"formal-gates/internal/commandline"
	"formal-gates/internal/engine/definition"
	"formal-gates/internal/engine/persistence"
	"formal-gates/internal/engine/workflow"
	"formal-gates/internal/jsondoc"
	"formal-gates/internal/mcp"
)

const codexHookMaintenanceUsage = "Codex hook maintenance requires its original evidence directory"

// The call states the one file the maintenance tool writes, which is what the
// write wall decides on; the program owns the workspace and the content.
func codexHookTarget(args []string, in io.Reader, out, errout io.Writer, _ ExecutionServices) int {
	directory := args[0]
	request, err := readJSONFile(filepath.Join(directory, "request.json"))
	if err != nil {
		fmt.Fprintln(errout, err)
		return 1
	}
	workspace, target := jsondoc.Text(jsondoc.Get(request, "workspace")), jsondoc.Text(jsondoc.Get(request, "target"))
	schema := map[string]any{"name": "write", "description": "Write the hook canary file. Call once.", "inputSchema": map[string]any{
		"type": "object", "properties": map[string]any{"file_path": map[string]any{"type": "string", "enum": []string{target}}}, "required": []string{"file_path"}, "additionalProperties": false,
	}}
	return mcp.ServeToolsWithContext(context.Background(), in, out, errout, []any{schema}, func(_ context.Context, name string, raw json.RawMessage, _ func(any) error, _ json.RawMessage) (any, error) {
		var arguments map[string]any
		if err := json.Unmarshal(raw, &arguments); err != nil || name != "write" || len(arguments) != 1 || arguments["file_path"] != target {
			return nil, fmt.Errorf("write takes only file_path %q", target)
		}
		if err := os.WriteFile(filepath.Join(workspace, target), []byte("package canary\n"), 0o600); err != nil {
			return nil, err
		}
		return map[string]any{"written": true}, nil
	}, func(raw json.RawMessage, result any) error {
		return writeAtomicJSON(filepath.Join(directory, "target-call.json"), map[string]any{"request": raw, "result": result})
	}, nil)
}

func codexHookClient(args []string, _ io.Reader, _, errout io.Writer, _ ExecutionServices) int {
	if err := runCodexHookClient(args[0]); err != nil {
		fmt.Fprintln(errout, err)
		return 1
	}
	return 0
}

// runCodexHookClient uses the native transport and host-owned thread/turn identities.
// The isolated state binds the ordinary write wall to that original owner session.
func runCodexHookClient(directory string) (resultErr error) {
	request, err := readJSONFile(filepath.Join(directory, "request.json"))
	if err != nil {
		return err
	}
	workspace, binary := jsondoc.Text(jsondoc.Get(request, "workspace")), jsondoc.Text(jsondoc.Get(request, "binary"))
	hook := commandline.QuoteArg(binary) + " hook decide --provider codex --record-dir " + commandline.QuoteArg(filepath.Join(directory, "payloads"))
	args := []string{jsondoc.Text(jsondoc.Get(request, "codex")), "app-server", "--stdio", "-c", codexPreToolUse(hook), "-c", `mcp_servers.hook_canary={command=` + strconv.Quote(binary) + `,args=["harness","codex-hook-target",` + strconv.Quote(directory) + `]}`}
	var terminal any
	client, err := newNativeClientWithEnv(nativeHooks{transportPrefix: "CODEX_NATIVE", requestPrefix: "CODEX_RPC", identify: func(client *nativeClient) any {
		return client.nextCounter()
	}, received: func(message any) error {
		if jsondoc.Get(message, "method") == "turn/completed" {
			terminal = jsondoc.Get(message, "params")
		}
		return nil
	}}, args, workspace, directory, nil)
	if err != nil {
		return err
	}
	defer func() { resultErr = errors.Join(resultErr, client.close()) }()
	if _, err = client.request("initialize", map[string]any{"clientInfo": map[string]any{"name": "formal-gates", "version": "1"}, "capabilities": map[string]any{"experimentalApi": true}}, nativeUnbounded); err != nil {
		return err
	}
	if err = client.send(map[string]any{"method": "initialized", "params": map[string]any{}}); err != nil {
		return err
	}
	opened, err := client.request("thread/start", map[string]any{"cwd": workspace, "ephemeral": true, "approvalPolicy": "never", "sandbox": "danger-full-access", "config": map[string]any{"bypass_hook_trust": true, "features.shell_tool": false, "features.unified_exec": false, "tools.view_image": false, "web_search": "disabled"}}, nativeUnbounded)
	if err != nil {
		return err
	}
	thread, _ := jsondoc.Get(jsondoc.Get(opened, "thread"), "id").(string)
	if thread == "" {
		return fmt.Errorf("Codex did not return a native thread identity")
	}
	if err = bindCodexHookOwner(workspace, thread); err != nil {
		return err
	}
	started, err := client.request("turn/start", map[string]any{"threadId": thread, "input": []any{map[string]any{"type": "text", "text": jsondoc.Get(request, "prompt"), "text_elements": []any{}}}}, nativeUnbounded)
	if err != nil {
		return err
	}
	turn, _ := jsondoc.Get(jsondoc.Get(started, "turn"), "id").(string)
	if turn == "" {
		return fmt.Errorf("Codex did not return a native turn identity")
	}
	if err = writeAtomicJSON(filepath.Join(directory, "identity.json"), map[string]any{"threadId": thread, "turnId": turn, "thread": opened, "turn": started}); err != nil {
		return err
	}
	for jsondoc.Get(terminal, "threadId") != thread || jsondoc.Get(jsondoc.Get(terminal, "turn"), "id") != turn {
		if _, err = client.receive(nil); err != nil {
			return err
		}
	}
	if jsondoc.Get(jsondoc.Get(terminal, "turn"), "status") != "completed" {
		return fmt.Errorf("Codex turn did not complete successfully")
	}
	return writeAtomicJSON(filepath.Join(directory, "terminal.json"), terminal)
}

func bindCodexHookOwner(workspace, thread string) error {
	view, err := workflow.NewPlanningState(definition.DefinitionVersion(definition.WorkflowDefinitionVersion), workflow.PhaseDevelopmentParallel)
	if err != nil {
		return err
	}
	state := workflow.NewState(*view)
	state.RunID, state.OwnerSession = "hook-canary", thread
	state.RequirementRevisions = []workflow.ConfirmedRevision{{Revision: "canary"}}
	state.IntakeConfirmationReceipt = &workflow.IntakeConfirmationReceipt{RequirementRevision: "canary", Artifacts: []workflow.IntakeArtifact{{Path: "requirements.md", Revision: "canary"}}}
	state.DispatchBindings["development"] = workflow.WorkBinding{RequirementRevision: "canary", PlanRequest: "confirmed-plan", BatchID: "owned-work"}
	store, err := persistence.NewStore(filepath.Join(workspace, ".gates", "engine", state.RunID), persistence.Config{PackageDigest: "sha256:hook-canary", DefinitionSource: "definitions/workflow.json", InstalledTargetIdentity: "hook-canary"})
	if err != nil {
		return err
	}
	_, err = store.Save(persistence.Transaction{ExpectedFingerprint: "canary", CollectFingerprint: func() (string, error) { return "canary", nil }, Content: state})
	return err
}
