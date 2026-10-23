package facade

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"

	"formal-gates/internal/host"
)

// HostWorkerProjection keeps the issued request and its original execution facts
// in the same native write window as preparation and claim.
type HostWorkerProjection struct {
	Request     map[string]any
	Directory   string
	Material    WorkerMaterial
	Identity    string
	State       string
	Independent bool
}

// ProjectHostWorker prepares or observes the currently issued host invocation.
func (f *Facade) ProjectHostWorker(material WorkerMaterial, resumeActionID, session, nativeHome string, callerErr error) (HostWorkerProjection, error) {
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
	if request["host"] == nil && callerErr != nil {
		return projection, callerErr
	}
	if err := f.prepareHostWorker(request, original, resumeActionID, directory, session, nativeHome); err != nil {
		return projection, err
	}
	if request["host"] != nil {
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
	} else if resumeActionID == "" {
		snap, err := f.engine.Load()
		if err != nil {
			return projection, err
		}
		previous, err := f.hostWorkerContinuation(snap.State, original)
		if err != nil {
			return projection, err
		}
		if previous != nil {
			source, err := hostInvocation(previous.request)
			if err != nil {
				return projection, err
			}
			projection.Identity = source.Session
		}
	}
	return projection, nil
}

// PrepareHostWorker freezes only this drive caller's observed native context.
// The original request remains unclaimed until a real child receives it.
func (f *Facade) PrepareHostWorker(material WorkerMaterial, resumeActionID, session, nativeHome string) error {
	release, err := f.acquireWriteWindow()
	if err != nil {
		return err
	}
	defer release()
	request, _, directory, original, err := f.workerExecutionRequest(material, resumeActionID)
	if err != nil {
		return err
	}
	if original != material {
		return fmt.Errorf("host worker material changed before preparation")
	}
	return f.prepareHostWorker(request, material, resumeActionID, directory, session, nativeHome)
}

func (f *Facade) prepareHostWorker(request map[string]any, material WorkerMaterial, resumeActionID, directory, session, nativeHome string) error {
	if len(nativeRequestOptions(request)) != 0 {
		return fmt.Errorf("HOST_OPTIONS_UNAVAILABLE: current Codex host child API cannot transmit native model options; select native defaults")
	}
	if request["provider"] != "codex" {
		return fmt.Errorf("HOST_SUBAGENT_UNAVAILABLE: native controller facts are unavailable for %v", request["provider"])
	}
	if request["host"] != nil {
		return nil
	}
	thread, err := host.FindCodexThread(nativeHome, session)
	if err != nil {
		return err
	}
	if len(thread.Turns) == 0 {
		return fmt.Errorf("native controller has no observed local turn")
	}
	controller := host.CodexInvocation{Transcript: thread.Path, Session: thread.ID, Parent: thread.ParentThreadID, Turn: thread.Turns[len(thread.Turns)-1].ID}
	if body, readErr := os.ReadFile(filepath.Join(directory, "native-request.json")); readErr == nil {
		var prepared map[string]any
		if err := json.Unmarshal(body, &prepared); err != nil {
			return err
		}
		if prepared["host"] != nil {
			return nil
		}
		if prepared["controller"] != nil {
			body, err := json.Marshal(prepared["controller"])
			if err != nil {
				return err
			}
			var bound host.CodexInvocation
			if err := json.Unmarshal(body, &bound); err != nil {
				return err
			}
			if _, _, err := bound.Observe(); err != nil {
				return err
			}
			if bound.Session != controller.Session {
				return fmt.Errorf("host worker already has another actual prepared controller")
			}
			return nil
		}
	} else if !os.IsNotExist(readErr) {
		return readErr
	}
	snap, err := f.engine.Load()
	if err != nil {
		return err
	}
	if _, _, err := snap.State.WorkerExecutionIdentity(material.ActionID, material.AttemptID, resumeActionID, f.definition); err != nil {
		return err
	}
	request["controller"] = controller
	return f.admission.write(func() error {
		if err := os.MkdirAll(directory, 0700); err != nil {
			return err
		}
		body, err := json.Marshal(request)
		if err != nil {
			return err
		}
		return writeFileAtomic(filepath.Join(directory, "native-request.json"), body, 0600)
	})
}
