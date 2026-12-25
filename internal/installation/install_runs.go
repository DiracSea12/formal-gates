package installation

import (
	"errors"
	"formal-gates/internal/engine/vcs"
	"os"
	"strings"

	"formal-gates/internal/app"
	"formal-gates/internal/lifecycle"
	"formal-gates/internal/settings"
)

// The registry window prevents a run from acquiring installation authority
// between this check and publication of replacement credentials.
func collectInstallRuns(options InstallOptions, target installTarget, replaceLauncher bool, registryPath string) ([]app.InstallationRun, error) {
	document, err := LoadRegistry(registryPath)
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var affected []app.Admission
	roots := []string{}
	for _, record := range document.Records {
		if !strings.EqualFold(record.Status, "active") {
			continue
		}
		if record.ProjectRoot != "" {
			roots = append(roots, record.ProjectRoot)
		}
		if affectsInstallRecord(record, target, replaceLauncher) {
			affected = append(affected, app.Admission{RegistryPath: registryPath, Target: record.Target, InstalledTargetIdentity: record.ID, PackageDigest: record.PackageDigest, Generation: record.Generation, Lease: record.Lease, Token: record.Token})
		}
	}
	if len(affected) == 0 {
		return nil, nil
	}
	if options.Project != "" {
		roots = append(roots, options.Project)
	}
	home, err := installHomeDir()
	if err != nil {
		return nil, err
	}
	userGates, _ := settings.GateDirs(home, home)
	known, err := lifecycle.ReadProjectRoots(lifecycle.ProjectLocations(userGates))
	if err != nil {
		return nil, err
	}
	roots = append(roots, known...)
	seen := map[string]bool{}
	var blocked []app.InstallationRun
	for _, root := range roots {
		root = vcs.CanonicalPath(root)
		if seen[root] {
			continue
		}
		seen[root] = true
		runs, err := app.InstallationRuns(root, affected)
		if err != nil {
			return nil, err
		}
		blocked = append(blocked, runs...)
	}

	return blocked, nil
}

func affectsInstallRecord(record RegistryRecord, target installTarget, replaceLauncher bool) bool {
	return vcs.SamePath(record.Target, target.targetPath) || replaceLauncher && vcs.SamePath(record.LauncherPath, target.launcherPath)
}
