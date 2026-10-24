package facade

import (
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
	source, turn, err := f.verifyHostWorker(invocation.request, invocation.material)
	if err != nil {
		return projection, err
	}
	if err := f.observeWorkerExecution(original, directory, f.HostWorkerStartEvidence); err != nil {
		return projection, err
	}
	projection.Identity, projection.State = source.Session, turn.State
	return projection, nil
}
