package registry

type RegistryRecord struct {
	ControlConfigCreated bool `json:"controlConfigCreated,omitempty"`
	// ControlConfigs associates each registered native file with whether the installer created it.
	ControlConfigs map[string]bool `json:"controlConfigs,omitempty"`
	ID             string          `json:"id"`
	Target         string          `json:"target"`
	// LauncherPath is the stable executable allowed to drive workflow writes
	// for this target.  It is intentionally separate from Target: the host
	// skill tree is a candidate/runtime payload, while hooks must invoke this
	// fixed launcher path.
	LauncherPath string `json:"launcherPath"`
	Scope        string `json:"scope"`
	Host         string `json:"host"`
	HookConfig   string `json:"hookConfig,omitempty"`
	// HookLauncherPath is present when the native hook retains a different registered launcher.
	HookLauncherPath string `json:"hookLauncherPath,omitempty"`
	SkipHooks        bool   `json:"skipHooks,omitempty"`
	ProjectRoot      string `json:"projectRoot"`
	StateRoot        string `json:"stateRoot"`
	ResourceRoot     string `json:"resourceRoot"`
	RuntimeSibling   string `json:"runtimeSibling"`
	ReleaseRoot      string `json:"releaseRoot,omitempty"`
	VCSIdentity      string `json:"vcsIdentity,omitempty"`
	PackageDigest    string `json:"packageDigest,omitempty"`
	InstalledDigest  string `json:"installedDigest,omitempty"`
	// RuntimeDigest binds package and installer-owned bytes except editable prompt MDs.
	RuntimeDigest  string            `json:"runtimeDigest,omitempty"`
	CanonicalPaths map[string]string `json:"canonicalPaths"`
	Status         string            `json:"status"`
	Generation     uint64            `json:"generation,omitempty"`
	Lease          string            `json:"lease,omitempty"`
	Token          string            `json:"token,omitempty"`
}
