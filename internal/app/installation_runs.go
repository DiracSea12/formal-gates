package app

import (
	"encoding/json"
	"errors"
	"fmt"
	"formal-gates/internal/app/runstate"
	"io/fs"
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
	ids, err := RunDirectories(root, EngineNamespace)
	if err != nil {
		return nil, err
	}
	var bound []InstallationRun
	add := func(admission Admission, id, path string) {
		if slices.ContainsFunc(installations, func(current Admission) bool { return sameInstallationCredentials(admission, current) }) {
			bound = append(bound, InstallationRun{Root: root, RunID: id, Path: path})
		}
	}
	for _, id := range ids {
		path, err := unfinishedRunPath(filepath.Join(directory, id))
		if err != nil {
			return nil, err
		}
		if path == "" {
			continue
		}
		request, err := ReadRunRequest(root, id)
		if errors.Is(err, os.ErrNotExist) {
			continue
		}
		if err != nil {
			return nil, err
		}
		add(admissionFromRequest(request), id, path)
	}
	intents, err := fs.Glob(os.DirFS(directory), "*"+startIntentSuffix)
	if err != nil {
		return nil, err
	}
	for _, name := range intents {
		path, id := filepath.Join(directory, name), strings.TrimSuffix(name, startIntentSuffix)
		established, err := RunEstablished(root, id)
		if err != nil {
			return nil, err
		}
		if established {
			continue
		}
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
		add(intent.Admission, id, path)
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
