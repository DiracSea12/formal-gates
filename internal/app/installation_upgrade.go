package app

import (
	"encoding/json"
	"errors"
	"fmt"
	"formal-gates/internal/app/runstate"
	"formal-gates/internal/engine/definition"
	"formal-gates/internal/engine/persistence"
	"formal-gates/internal/engine/workflow"
	"os"
	"path/filepath"
)

// CheckInstallationUpgrade checks compatibility without acquiring installation authority.
// The candidate binary runs this before the installer replaces any runtime bytes.
func CheckInstallationUpgrade(root, runID string) error {
	path := startIntentPath(root, runID)
	if data, err := os.ReadFile(path); err == nil {
		var intent startIntent
		if err := json.Unmarshal(data, &intent); err != nil {
			return err
		}
		if established, err := runDirectoryEstablished(filepath.Join(root, EngineNamespace, runID)); err != nil {
			return err
		} else if !established {
			if intent.DefinitionSource != DefaultDefinitionSource {
				return unsupported("definitionSource", DefaultDefinitionSource, intent.DefinitionSource)
			}
			if intent.DefinitionDigest != definition.WorkflowDefinitionDigest {
				return unsupported("definitionDigest", definition.WorkflowDefinitionDigest, intent.DefinitionDigest)
			}
			if intent.DefinitionVersion != definition.WorkflowDefinitionVersion {
				return unsupported("workflowDefinitionVersion", definition.WorkflowDefinitionVersion, intent.DefinitionVersion)
			}
			return nil
		}
	} else if !os.IsNotExist(err) {
		return err
	}
	original, err := loadOriginalRun(root, runID)
	if err == nil {
		_, err = original.loadState(workflow.Config{}, nil, runstate.Sources{})
	}
	var mismatch *persistence.UnsupportedRunVersionError
	if errors.As(err, &mismatch) {
		switch mismatch.Field {
		case "installedTargetIdentity", "packageDigest":
			return fmt.Errorf("original run's installation binding is invalid: %s expected %q, got %q", mismatch.Field, mismatch.Expected, mismatch.Observed)
		case "definition payload":
			return fmt.Errorf("original run's frozen definition is damaged: expected %q, got %q", mismatch.Expected, mismatch.Observed)
		}
	}
	return err
}

// InstallationRebinding prepares only installation authority. Frozen run envelopes
// and issued execution evidence retain their original package identity.
func InstallationRebinding(run InstallationRun, replacements []Admission) (map[string][]byte, Admission, error) {
	result := map[string][]byte{}
	var rebound Admission
	rebind := func(old Admission) (Admission, error) {
		for _, next := range replacements {
			next.Root, next.Provider = old.Root, old.Provider
			if !sameInstallationBinding(old, next) {
				continue
			}
			if rebound.Generation != 0 && !sameInstallationAuthority(rebound, next) {
				return Admission{}, fmt.Errorf("run %s has conflicting installation bindings", run.RunID)
			}
			rebound = next
			return next, nil
		}
		return Admission{}, fmt.Errorf("run %s has no replacement installation binding for %s", run.RunID, old.InstalledTargetIdentity)
	}
	dir := filepath.Join(run.Root, EngineNamespace, run.RunID)
	requestPath := filepath.Join(dir, "request.json")
	if data, err := os.ReadFile(requestPath); err == nil {
		var req StartRequest
		if err := json.Unmarshal(data, &req); err != nil {
			return nil, Admission{}, err
		}
		next, err := rebind(admissionFromRequest(req))
		if err != nil {
			return nil, Admission{}, err
		}
		req.AdmissionPackageDigest = next.PackageDigest
		req.AdmissionGeneration, req.AdmissionLease, req.AdmissionToken = next.Generation, next.Lease, next.Token
		result[requestPath], err = json.MarshalIndent(req, "", "  ")
		if err != nil {
			return nil, Admission{}, err
		}
	} else if !os.IsNotExist(err) {
		return nil, Admission{}, err
	}
	path := startIntentPath(run.Root, run.RunID)
	if data, err := os.ReadFile(path); err == nil {
		var intent startIntent
		if err := json.Unmarshal(data, &intent); err != nil {
			return nil, Admission{}, err
		}
		intent.Admission, err = rebind(intent.Admission)
		if err != nil {
			return nil, Admission{}, err
		}
		result[path], err = json.MarshalIndent(intent, "", "  ")
		if err != nil {
			return nil, Admission{}, err
		}
	} else if !os.IsNotExist(err) {
		return nil, Admission{}, err
	}
	if rebound.Generation == 0 {
		return nil, Admission{}, fmt.Errorf("run %s has no installation binding", run.RunID)
	}
	return result, rebound, nil
}
