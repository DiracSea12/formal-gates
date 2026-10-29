package facade

import (
	"fmt"

	"formal-gates/internal/engine/persistence"
	"formal-gates/internal/engine/vcs"
)

// ResolveInstallation is assembled with the installer's complete package and
// inventory verifier. It resolves one Open snapshot, never a write-window lease.
var ResolveInstallation func(Admission) (Admission, vcs.RuntimeFiles, error)

func currentInstallation(original Admission) (Admission, vcs.RuntimeFiles, error) {
	return resolveCurrentInstallation(original, ResolveInstallation)
}

func resolveCurrentInstallation(original Admission, resolve func(Admission) (Admission, vcs.RuntimeFiles, error)) (Admission, vcs.RuntimeFiles, error) {
	if err := original.validate(); err != nil {
		return Admission{}, vcs.RuntimeFiles{}, err
	}
	if resolve == nil {
		if err := verifyAdmissionSnapshot(original); err != nil {
			return Admission{}, vcs.RuntimeFiles{}, err
		}
		return original, vcs.RuntimeFiles{}, nil
	}
	current, files, err := resolve(original)
	if err != nil {
		return Admission{}, vcs.RuntimeFiles{}, err
	}
	if err := current.validate(); err != nil {
		return Admission{}, vcs.RuntimeFiles{}, err
	}
	if !sameInstallationBinding(original, current) {
		return Admission{}, vcs.RuntimeFiles{}, fmt.Errorf("UNREGISTERED_INSTALL: current installation differs from the run's original binding")
	}
	if original.PackageDigest != current.PackageDigest {
		return Admission{}, vcs.RuntimeFiles{}, unsupported("packageDigest", current.PackageDigest, original.PackageDigest)
	}
	if !sameInstallationAuthority(original, current) {
		return Admission{}, vcs.RuntimeFiles{}, fmt.Errorf("UNREGISTERED_INSTALL: %w: installation differs from the run's original authority", errStaleFencingToken)
	}
	if err := verifyAdmissionSnapshot(current); err != nil {
		return Admission{}, vcs.RuntimeFiles{}, err
	}
	return current, files, nil
}

func sameInstallationAuthority(a, b Admission) bool {
	return sameInstallationBinding(a, b) && a.PackageDigest == b.PackageDigest &&
		a.Generation == b.Generation && a.Lease == b.Lease && a.Token == b.Token
}

func sameInstallationBinding(a, b Admission) bool {
	return a.InstalledTargetIdentity == b.InstalledTargetIdentity &&
		vcs.SamePath(a.RegistryPath, b.RegistryPath) && vcs.SamePath(a.Target, b.Target) &&
		vcs.SamePath(a.Root, b.Root) && admissionProviderMatches(a.Provider, b.Provider)
}

func compatibleEnvelopes(a, b persistence.Envelope) bool {
	return a.Writer == b.Writer && a.StateSchemaVersion == b.StateSchemaVersion &&
		a.WorkflowDefinitionVersion == b.WorkflowDefinitionVersion && a.DefinitionSource == b.DefinitionSource &&
		a.DefinitionDigest == b.DefinitionDigest && a.PackageDigest == b.PackageDigest && a.InstalledTargetIdentity == b.InstalledTargetIdentity
}
