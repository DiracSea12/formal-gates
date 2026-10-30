package facade

import (
	"encoding/json"
	"errors"
	"fmt"
	"formal-gates/internal/host"
	"os"
	"path/filepath"
)

// HostWorkerProjection keeps the issued request and its original execution facts
// in the same native write window as claim and observation.
type HostWorkerProjection struct {
	Request     map[string]any
	Directory   string
	Material    WorkerMaterial
	Identity    string
	State       string
	Independent bool
	Operation   string
}

// ProjectHostWorker observes the currently issued original host invocation.
func (f *Facade) ProjectHostWorker(material WorkerMaterial, resumeActionID string) (HostWorkerProjection, error) {
	release, err := f.acquireWriteWindow()
	if err != nil {
		return HostWorkerProjection{}, err
	}
	defer release()
	request, _, directory, original, err := f.workerExecutionRequest(material, resumeActionID)
	if err != nil {
		return HostWorkerProjection{}, err
	}
	projection := HostWorkerProjection{Request: request, Material: original, Directory: directory}
	if _, err := os.Stat(filepath.Join(directory, "owner")); err == nil && request["host"] == nil {
		projection.Independent = true
		return projection, nil
	} else if err != nil && !os.IsNotExist(err) {
		return projection, err
	}
	if err := requireHostWorkerExecution(request); err != nil {
		return projection, err
	}
	invocation, err := readNativeWorkerInvocation(f.root, f.runID, directory)
	if err != nil {
		return projection, err
	}
	if err := f.bindHostWorker(invocation.request, directory, "", "", ""); err != nil && !errors.Is(err, host.ErrInvocationPending) {
		return projection, err
	}
	source, turn, err := f.verifyHostWorker(invocation.request, invocation.material)
	if errors.Is(err, host.ErrInvocationPending) {
		projection.Identity, projection.State = source.Session, "pending"
		if err := hostWorkerDispatchError(directory, source); err != nil {
			return projection, err
		}
		if err := hostWorkerInterruptedController(invocation.request); err != nil {
			return projection, err
		}
		return projection, nil
	}
	if err != nil {
		return projection, err
	}
	if err := f.observeWorkerExecution(original, directory, f.HostWorkerStartEvidence); err != nil {
		if errors.Is(err, host.ErrInvocationPending) {
			projection.Identity, projection.State = source.Session, "pending"
			return projection, nil
		}
		return projection, err
	}
	projection.Identity, projection.State = source.Session, turn.State
	return projection, nil
}

// An interrupted original controller cannot establish whether its native call
// crossed the host boundary. The reservation remains observable on reentry.
func hostWorkerInterruptedController(request map[string]any) error {
	if request["controller"] == nil {
		return nil
	}
	body, err := json.Marshal(request["controller"])
	if err != nil {
		return err
	}
	var controller host.Invocation
	if err := json.Unmarshal(body, &controller); err != nil {
		return err
	}
	// Only a Codex Code Mode controller turn can be interrupted mid-dispatch.
	if controller.Platform() != host.Codex {
		return nil
	}
	_, turn, err := controller.Observe()
	if err != nil {
		return err
	}
	if turn.State == "interrupted" || turn.State == "aborted" {
		return fmt.Errorf("HOST_DISPATCH_OUTCOME_UNKNOWN: 原控制轮次已中断，原生派发是否生效尚不可知，不能安全重发；请保留原预留并继续观察原调用")
	}
	return nil
}
