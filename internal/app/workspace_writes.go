package app

import (
	"fmt"
	"path/filepath"
	"strings"

	"formal-gates/internal/engine/worker"
	"formal-gates/internal/engine/workflow"
)

// RecordWorkspaceWrites joins hook observations to the run's normal writer.
func (f *Application) RecordWorkspaceWrites(writer workflow.WorkspaceWriter, paths []string) error {
	release, err := f.acquireWriteWindow()
	if err != nil {
		return err
	}
	defer release()
	return f.engine.RecordWorkspaceWrites(writer, paths)
}

// RecordWorkerWrites runs inside the workspace tool's admitted write window.
// Its issued material carries the workspace and execution identity on reentry.
func (dependencies Dependencies) RecordWorkerWrites(directory string, request map[string]any, paths []string) error {
	workspace, _ := request["workspace"].(string)
	return dependencies.recordWorkerWrites(directory, request, hookWrite{cwd: workspace, files: paths})
}

func (dependencies Dependencies) recordWorkerWrites(directory string, request map[string]any, write hookWrite) error {
	binding, err := decodeNativeWorkerBinding(request["engine"], false)
	if err != nil {
		return err
	}
	if binding.WorkerMaterial == nil {
		return fmt.Errorf("workspace write requires its issued worker")
	}
	workspace, _ := request["workspace"].(string)
	if err := checkWorkerFrozenWrite(binding.Root, workspace, binding.RunID, write); err != nil || !write.affects(workspace) {
		return err
	}
	f, snapshot, err := dependencies.openNativeRun(binding)
	if err != nil {
		return err
	}
	original, issued, err := readBoundNativeRequest(directory, true)
	if err != nil {
		return err
	}
	invocation, err := f.verifyNativeWorkerInvocation(directory, original, issued, snapshot.State)
	if err != nil {
		return err
	}
	input, err := invocation.state.WorkerExecutionIdentity(invocation.binding.Execution, f.definition)
	if err != nil {
		return err
	}
	return f.recordVerifiedWorkerWrites(directory, invocation, input, write)
}

func (f *Application) recordVerifiedWorkerWrites(directory string, invocation nativeWorkerInvocation, input workflow.WorkerInput, write hookWrite) error {
	readOnly, err := worker.ReadOnly(input)
	if err != nil {
		return err
	}
	if readOnly {
		return fmt.Errorf("read-only worker cannot record workspace writes")
	}
	writer := workflow.WorkspaceWriter{ActionID: invocation.binding.WorkerMaterial.ActionID, Developer: true}
	if f.dependencies.NativeStartVerifier == nil {
		return fmt.Errorf("workspace write native session verifier is unavailable")
	}
	writer.Session, err = f.dependencies.NativeStartVerifier(invocation.provider, directory, invocation.handle, invocation.request)
	if err != nil {
		return err
	}
	if writer.Session == "" {
		return fmt.Errorf("workspace write has no native session identity")
	}
	workspace := materialWorkspace(f.root, input)
	var targets []string
	for _, path := range write.files {
		rel, err := filepath.Rel(workspace, path)
		if err != nil || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
			continue
		}
		targets = append(targets, path)
	}
	return f.engine.RecordWorkspaceWrites(writer, targets)
}

func (f *Application) recheckFrozenWrite(input workflow.WorkerInput, block workflow.FrozenWrite) error {
	workspace := materialWorkspace(f.root, input)
	paths := []string{block.Target}
	if err := checkWorkerFrozenWrite(f.root, workspace, f.runID, hookWrite{cwd: workspace, files: paths}); err != nil {
		return err
	}
	return f.engine.CheckWorkspaceWrites(true, paths)
}
