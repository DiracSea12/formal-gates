package definition

// RunEnvelope binds a persisted run and its receipts to the original run format and installation.
type RunEnvelope struct {
	Writer                    string `json:"writer"`
	StateSchemaVersion        string `json:"stateSchemaVersion"`
	WorkflowDefinitionVersion string `json:"workflowDefinitionVersion"`
	DefinitionSource          string `json:"definitionSource,omitempty"`
	DefinitionDigest          string `json:"definitionDigest"`
	PackageDigest             string `json:"packageDigest"`
	InstalledTargetIdentity   string `json:"installedTargetIdentity,omitempty"`
}
