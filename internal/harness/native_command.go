package harness

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"time"

	"formal-gates/internal/jsondoc"
)

// confinedCommandKind is the job kind of a run_command call that runs in the
// controller's sandbox.
const confinedCommandKind = "confined-command"

func (t *nativeWorkspaceTools) invokeNativeCommand(ctx context.Context, originalSource bool, raw json.RawMessage) (any, error) {
	if !t.controllerCommands || t.handsOffCommands() && (!originalSource || t.callID == "") {
		return nil, fmt.Errorf("command requires the original native worker call")
	}
	var args struct {
		Command string `json:"command"`
	}
	if err := jsondoc.StrictDecode(raw, &args); err != nil {
		return nil, err
	}
	if err := t.enterExecutionWindow(); err != nil {
		return nil, err
	}
	if t.readOnly || !t.allowsNativeCommands() {
		t.leaveExecutionWindow()
		return nil, fmt.Errorf("command requires the current writable implementation duty")
	}
	if !t.handsOffCommands() {
		return t.runConfinedCommand(ctx, args.Command)
	}
	if t.access.NativeCommand == nil {
		t.leaveExecutionWindow()
		return nil, fmt.Errorf("command requires the original issued implementation duty")
	}
	result, err := t.access.NativeCommand(t.callID, args.Command)
	t.leaveExecutionWindow()
	return waitNativeCommand(ctx, result, err)
}

// confinedShell is the shell a run_command call runs in under the controller's
// sandbox: Windows PowerShell, or sh elsewhere.
func confinedShell() (name string, argv []string) {
	if runtime.GOOS == "windows" {
		return "PowerShell", []string{"powershell.exe", "-NoLogo", "-NoProfile", "-NonInteractive", "-Command"}
	}
	return "sh", []string{"/bin/sh", "-c"}
}

// runConfinedCommand runs one run_command call, entered in the execution
// window, in the issued workspace under the controller's sandbox. The write
// guard sees it as the runner's own shell command, and its job directory keeps
// the request, claim, streams and receipt. Cancelling the call, which the
// service's own termination also does, terminates the command tree, records
// the cancellation in the receipt and returns the cancellation error.
func (t *nativeWorkspaceTools) runConfinedCommand(ctx context.Context, command string) (any, error) {
	directory, job, err := t.prepareConfinedCommand(command)
	t.leaveExecutionWindow()
	if err != nil {
		return nil, err
	}
	return runOwnedJob(ctx, directory, job, readEditCheckOutput)
}

func (t *nativeWorkspaceTools) prepareConfinedCommand(command string) (string, map[string]any, error) {
	request, err := readJSONFile(filepath.Join(t.directory, "native-request.json"))
	if err != nil {
		return "", nil, err
	}
	payload := map[string]any{"tool_name": nativeCommandTool, "tool_input": map[string]any{"command": command}, "cwd": t.workspace}
	if t.callID != "" {
		payload["tool_use_id"] = t.callID
	}
	if err := recordNativeToolWrite(t.directory, jsondoc.Object(request), payload, t.services); err != nil {
		return "", nil, err
	}
	parent := filepath.Join(t.directory, "commands")
	if err := os.MkdirAll(parent, 0700); err != nil {
		return "", nil, err
	}
	directory, err := os.MkdirTemp(parent, "command-")
	if err != nil {
		return "", nil, err
	}
	_, shell := confinedShell()
	job := map[string]any{"kind": confinedCommandKind, "argv": append(shell, command), "cwd": t.workspace, "stdin": "",
		"environment": map[string]any{"FORMAL_GATES_WORKSPACE": t.workspace}, "confinement": t.confinement}
	return directory, job, nil
}

func waitNativeCommand(ctx context.Context, result func() (json.RawMessage, error), err error) (json.RawMessage, error) {
	if err != nil {
		return nil, err
	}
	ticker := time.NewTicker(250 * time.Millisecond)
	defer ticker.Stop()
	for {
		receipt, err := result()
		if err != nil {
			return nil, err
		}
		if receipt != nil {
			return receipt, nil
		}
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-ticker.C:
		}
	}
}
