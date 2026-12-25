package app

import (
	"fmt"

	"formal-gates/internal/engine/vcs"
)

// ResolveInstallation is assembled with the installer's registry resolver. It
// resolves one Open snapshot, never a write-window lease.

func (dependencies Dependencies) currentInstallation(original Admission) (Admission, vcs.RuntimeFiles, error) {
	return resolveCurrentInstallation(original, dependencies.ResolveInstallation)
}

func resolveCurrentInstallation(original Admission, resolve func(Admission) (Admission, vcs.RuntimeFiles, error)) (Admission, vcs.RuntimeFiles, error) {
	if err := original.validate(); err != nil {
		return Admission{}, vcs.RuntimeFiles{}, err
	}
	current, files, err := resolve(original)
	if err != nil {
		return Admission{}, vcs.RuntimeFiles{}, err
	}
	if !sameInstallationBinding(original, current) {
		return Admission{}, vcs.RuntimeFiles{}, fmt.Errorf("UNREGISTERED_INSTALL: current installation differs from the run's original binding")
	}
	if original.PackageDigest != current.PackageDigest {
		return Admission{}, vcs.RuntimeFiles{}, unsupported("packageDigest", current.PackageDigest, original.PackageDigest)
	}
	if !sameInstallationCredentials(original, current) {
		return Admission{}, vcs.RuntimeFiles{}, fmt.Errorf("UNREGISTERED_INSTALL: %w: installation differs from the run's original authority", errStaleFencingToken)
	}
	if err := verifyAdmissionSnapshot(current); err != nil {
		return Admission{}, vcs.RuntimeFiles{}, err
	}
	return current, files, nil
}

func sameInstallationAuthority(a, b Admission) bool {
	return sameInstallationBinding(a, b) && sameInstallationCredentials(a, b)
}

func sameInstallationBinding(a, b Admission) bool {
	return a.InstalledTargetIdentity == b.InstalledTargetIdentity &&
		vcs.SamePath(a.RegistryPath, b.RegistryPath) && vcs.SamePath(a.Target, b.Target) &&
		vcs.SamePath(a.Root, b.Root) && admissionProviderMatches(a.Provider, b.Provider)
}
