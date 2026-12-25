package registry

import (
	"encoding/json"
	"path/filepath"

	"formal-gates/internal/engine/vcs"
)

// RegistryRecord is one installed target. It holds only facts that cannot be
// derived from each other; MarshalJSON adds the derived ones.
type RegistryRecord struct {
	// ControlConfigs associates each registered native file with whether the installer created it.
	ControlConfigs map[string]bool `json:"controlConfigs,omitempty"`
	ID             string          `json:"id"`
	Target         string          `json:"target"`
	// LauncherPath is the stable executable allowed to drive workflow writes
	// for this target.  It is intentionally separate from Target: the host
	// skill tree is a candidate/runtime payload, while hooks must invoke this
	// fixed launcher path.
	LauncherPath    string `json:"launcherPath"`
	Scope           string `json:"scope"`
	Host            string `json:"host"`
	HookConfig      string `json:"hookConfig,omitempty"`
	SkipHooks       bool   `json:"skipHooks,omitempty"`
	ProjectRoot     string `json:"projectRoot"`
	ReleaseRoot     string `json:"releaseRoot,omitempty"`
	VCSIdentity     string `json:"vcsIdentity,omitempty"`
	PackageDigest   string `json:"packageDigest,omitempty"`
	InstalledDigest string `json:"installedDigest,omitempty"`
	// RuntimeDigest binds package and installer-owned bytes except editable prompt MDs.
	RuntimeDigest string `json:"runtimeDigest,omitempty"`
	Status        string `json:"status"`
	Generation    uint64 `json:"generation,omitempty"`
	Lease         string `json:"lease,omitempty"`
	Token         string `json:"token,omitempty"`
}

// CanonicalPaths derives the canonical locations this installation occupies.
func (record RegistryRecord) CanonicalPaths() map[string]string {
	paths := map[string]string{
		"target":         vcs.CanonicalPath(record.Target),
		"launcher":       vcs.CanonicalPath(record.LauncherPath),
		"projectRoot":    vcs.CanonicalPath(record.ProjectRoot),
		"stateRoot":      vcs.CanonicalPath(filepath.Join(record.ProjectRoot, ".gates")),
		"runtimeSibling": vcs.CanonicalPath(filepath.Dir(record.Target)),
	}
	if record.HookConfig != "" {
		paths["hookConfig"] = vcs.CanonicalPath(record.HookConfig)
	}
	if record.ReleaseRoot != "" {
		paths["releaseRoot"] = vcs.CanonicalPath(record.ReleaseRoot)
	}
	return paths
}

// ResourceRoot is the resource directory an earlier release creates in a
// project and requires in its record. While MarshalJSON writes this field, that
// release can leave the directory behind at any time: empty it is no project
// change, and an install or uninstall removes it.
func (record RegistryRecord) ResourceRoot() string {
	return filepath.Join(record.ProjectRoot, ".formal-gates-resources")
}

// MarshalJSON writes the record with the derived fields an earlier release
// requires, so that it can keep using the same registry and installation
// journal. This release never reads them back.
func (record RegistryRecord) MarshalJSON() ([]byte, error) {
	type stored RegistryRecord
	canonical := record.CanonicalPaths()
	canonical["resourceRoot"] = vcs.CanonicalPath(record.ResourceRoot())
	return json.Marshal(struct {
		stored
		StateRoot      string            `json:"stateRoot"`
		ResourceRoot   string            `json:"resourceRoot"`
		RuntimeSibling string            `json:"runtimeSibling"`
		CanonicalPaths map[string]string `json:"canonicalPaths"`
	}{
		stored:         stored(record),
		StateRoot:      filepath.Join(record.ProjectRoot, ".gates"),
		ResourceRoot:   record.ResourceRoot(),
		RuntimeSibling: filepath.Dir(record.Target),
		CanonicalPaths: canonical,
	})
}
