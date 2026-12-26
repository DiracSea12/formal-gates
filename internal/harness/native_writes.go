package harness

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"path/filepath"
	"slices"

	"formal-gates/internal/commandline"
	"formal-gates/internal/engine/definition"
	"formal-gates/internal/engine/vcs"
	"formal-gates/internal/engine/worker"
	"formal-gates/internal/engine/workflow"
	"formal-gates/internal/host"
	"formal-gates/internal/jsondoc"
)

// NativeWrite records a tool's targets inside its original admission window.
func NativeWrite(directory string, in io.Reader, out, errout io.Writer, services ExecutionServices) int {
	var payload map[string]any
	if err := json.NewDecoder(in).Decode(&payload); err != nil {
		fmt.Fprintln(errout, err)
		return 2
	}
	request, err := readJSONFile(filepath.Join(directory, "native-request.json"))
	if err != nil {
		fmt.Fprintln(errout, err)
		return 2
	}
	release, err := admitExecution(directory, jsondoc.Object(request), services)
	if err != nil {
		fmt.Fprintln(errout, err)
		return 2
	}
	if release != nil {
		defer release()
	}
	if err := recordNativeToolWrite(directory, jsondoc.Object(request), payload, services); err != nil {
		fmt.Fprintln(errout, err)
		return 2
	}
	fmt.Fprintln(out, "{}")
	return 0
}

func recordNativeToolWrite(directory string, request, payload map[string]any, services ExecutionServices) error {
	if jsondoc.Get(request, "engine") == nil {
		return nil
	}
	if services.RecordToolWrite == nil {
		return fmt.Errorf("engine workspace write observer is unavailable")
	}
	err := services.RecordToolWrite(directory, request, payload)
	var blocked *workflow.FrozenWrite
	if !errors.As(err, &blocked) {
		return err
	}
	tools, _, openErr := openNativeWorkspaceTools(directory, services)
	if openErr != nil {
		return errors.Join(err, openErr)
	}
	tools.callID, _ = payload["tool_use_id"].(string)
	return recordFrozenWrite(tools, err)
}

func recordFrozenWrite(tools *nativeWorkspaceTools, err error) error {
	var blocked *workflow.FrozenWrite
	if tools.callID == "" || !errors.As(err, &blocked) {
		return err
	}
	if refreshErr := tools.refreshFacts(); refreshErr != nil {
		return errors.Join(err, refreshErr)
	}
	_, saveErr := tools.publish(nativeToolFact{Kind: "frozen-write", FrozenWrite: blocked, CallID: tools.callID})
	return errors.Join(err, saveErr)
}

// observeFrozenWrite joins a guard's pre-write refusal to its stopped writer
// and original delivery scope before it can affect business settlement.
func observeFrozenWrite(observed *workflow.ExecutionObservation, operation workflow.ExecutionOperation, source map[string]any, services ExecutionServices) {
	if observed.Kind != workflow.ExecutionEnded || operation.Kind == workflow.ExecutionStop || operation.ControlRequestID != "" ||
		observed.Cause != workflow.ExecutionCompleted && observed.Cause != workflow.ExecutionFailed ||
		observed.FailureClass != "" && observed.FailureClass != definition.FailureUserActionRequired || operation.Material.ReadOnly || operation.Material.ActionID == "" {
		return
	}
	descriptor, err := host.Lookup(operation.Provider)
	if err != nil {
		return
	}
	implementation, err := nativeImplementationFor(descriptor.InstallName)
	if err != nil || implementation.verifyFrozenWrite == nil {
		return
	}
	tools, request, err := openNativeWorkspaceTools(operation.Directory, services)
	if err != nil || tools.refreshFacts() != nil || tools.execution != operation.Ref {
		return
	}
	var refusal nativeToolFact
	for _, fact := range slices.Backward(tools.facts) {
		if fact.FrozenWrite != nil && vcs.SamePath(fact.Job, operation.Directory) {
			refusal = fact
			break
		}
	}
	blocked := refusal.FrozenWrite
	if blocked == nil || refusal.CallID == "" {
		return
	}
	if _, err := verifyRunnerRequest(operation); err != nil {
		return
	}
	material, _, err := worker.ReadMaterialFile(operation.Material.Path, operation.Material.Digest)
	if err != nil || material.Input.Pending.ActionID != operation.Material.ActionID || material.Input.Pending.AttemptID != operation.Ref.AttemptID ||
		!frozenDeliveryTarget(material.Input, operation.Workspace, blocked.Target) {
		return
	}
	if !implementation.verifyFrozenWrite(operation.Directory, operation.Workspace, refusal) {
		return
	}
	var paths []string
	if source == nil {
		if services.WorkspacePaths == nil {
			return
		}
		paths, err = services.WorkspacePaths(jsondoc.Object(request))
		if err != nil {
			return
		}
	} else {
		body, err := submittedSemantics(operation.Directory, services)
		if err != nil {
			return
		}
		answer, err := jsondoc.Decode(body)
		if err != nil || !interruptionOnlyAnswer(answer) {
			return
		}
		changed, ok := jsondoc.Get(jsondoc.Get(source, "effects"), "paths").([]any)
		if !ok {
			return
		}
		for _, path := range changed {
			paths = append(paths, jsondoc.Text(path))
		}
	}
	if !slices.ContainsFunc(paths, func(path string) bool { return vcs.SamePath(filepath.Join(operation.Workspace, path), blocked.Target) }) {
		observed.FrozenWrite = blocked
	}
}

func frozenDeliveryTarget(input workflow.WorkerInput, workspace, target string) bool {
	if input.Validation == nil || input.Handler != definition.HandlerDevelopmentBatch && input.Handler != definition.HandlerRepair {
		return false
	}
	matches := func(path string) bool {
		return filepath.IsLocal(path) && vcs.SamePath(filepath.Join(workspace, path), target)
	}
	if development := input.Validation.Development; development != nil {
		return slices.ContainsFunc(development.Batch.Artifacts, matches)
	}
	return false
}

func nativeWriteSettings(directory string) (string, error) {
	server, err := nativeToolServer(directory)
	if err != nil {
		return "", err
	}
	command := commandline.QuoteArg(jsondoc.Text(server["command"])) + " harness native-write " + commandline.QuoteArg(directory)
	body, err := json.Marshal(map[string]any{"hooks": map[string]any{"PreToolUse": []any{map[string]any{"matcher": "*", "hooks": []any{map[string]any{"type": "command", "command": command}}}}}})
	return string(body), err
}
