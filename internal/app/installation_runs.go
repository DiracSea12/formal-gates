package app

import (
	"encoding/json"
	"errors"
	"fmt"
	"formal-gates/internal/app/runstate"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"formal-gates/internal/engine/vcs"
	"formal-gates/internal/engine/workflow"
)

// InstallationRun locates unfinished work bound to an installation.
type InstallationRun struct {
	Root  string
	RunID string
	Path  string
}

func InstallationRuns(root string, installations []Admission) ([]InstallationRun, error) {
	directory := filepath.Join(root, filepath.FromSlash(EngineNamespace))
	entries, err := engineRunEntries(root)
	if err != nil {
		return nil, err
	}
	var bound []InstallationRun
	matches := func(admission Admission) bool {
		return slices.ContainsFunc(installations, func(current Admission) bool { return sameInstallationCredentials(admission, current) })
	}
	for _, entry := range entries {
		if !entry.IsDir() {
			id, ok := strings.CutSuffix(entry.Name(), startIntentSuffix)
			if !ok {
				continue
			}
			established, err := runDirectoryEstablished(filepath.Join(directory, id))
			if err != nil {
				return nil, err
			}
			if established {
				continue
			}
			path := filepath.Join(directory, entry.Name())
			data, err := os.ReadFile(path)
			if err != nil {
				return nil, err
			}
			var intent startIntent
			if err := json.Unmarshal(data, &intent); err != nil {
				return nil, err
			}
			if intent.RunID != id {
				return nil, fmt.Errorf("engine start intent run id mismatch: %s", path)
			}
			if matches(intent.Admission) {
				bound = append(bound, InstallationRun{Root: root, RunID: id, Path: path})
			}
			continue
		}
		id := entry.Name()
		stateDir := filepath.Join(directory, id)
		path, err := unfinishedRunPath(stateDir)
		if err != nil {
			return nil, err
		}
		if path == "" {
			continue
		}
		data, err := os.ReadFile(filepath.Join(stateDir, "request.json"))
		if errors.Is(err, os.ErrNotExist) {
			continue
		}
		if err != nil {
			return nil, err
		}
		var request StartRequest
		if err := json.Unmarshal(data, &request); err != nil {
			return nil, err
		}
		if matches(admissionFromRequest(request)) {
			bound = append(bound, InstallationRun{Root: root, RunID: id, Path: path})
		}
	}
	return bound, nil
}

// Installation credentials exclude the run's root and provider; one global
// installation can admit several projects and canonical provider aliases.
func sameInstallationCredentials(a, b Admission) bool {
	return a.InstalledTargetIdentity == b.InstalledTargetIdentity &&
		vcs.SamePath(a.RegistryPath, b.RegistryPath) && vcs.SamePath(a.Target, b.Target) &&
		a.PackageDigest == b.PackageDigest && a.Generation == b.Generation && a.Lease == b.Lease && a.Token == b.Token
}

// InstallationPendingWorkers reads issued work without advancing or rebinding the run.
func InstallationPendingWorkers(run InstallationRun) ([]workflow.PendingAction, error) {
	original, err := loadOriginalRun(run.Root, run.RunID)
	if err != nil {
		return nil, err
	}
	loaded, err := original.loadState(workflow.Config{}, nil, runstate.Sources{})
	if err != nil {
		return nil, err
	}
	var workers []workflow.PendingAction
	if state := loaded.snapshot.State; state != nil {
		for _, pending := range state.PendingActions() {
			workers = append(workers, pending)
		}
	}
	slices.SortFunc(workers, func(a, b workflow.PendingAction) int { return strings.Compare(a.ActionID, b.ActionID) })
	return workers, nil
}
