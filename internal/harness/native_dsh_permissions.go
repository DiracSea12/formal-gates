package harness

import (
	"crypto/rand"
	"fmt"
	"path/filepath"

	"formal-gates/internal/host"
	"formal-gates/internal/jsondoc"
)

type dshRunnerPermissions struct {
	Sandbox    string `json:"sandbox"`
	Approval   string `json:"approval"`
	Launch     string `json:"launch"`
	Resume     bool   `json:"resume,omitempty"`
	UnlockRole bool   `json:"unlockRole,omitempty"`
}

// dshRequestedPermissions applies the signed runner level's native sandbox
// and approval.
func dshRequestedPermissions(request any, continuation map[string]any) (*dshRunnerPermissions, error) {
	grant := signedGrant(request)
	if grant.Method != host.GrantExecutor {
		return nil, nil
	}
	if grant.Executor == nil || jsondoc.Get(request, "engine") == nil || grant.Executor.Sandbox == "" || grant.Executor.Approval == "" {
		return nil, fmt.Errorf("DSH_PERMISSION_UNAVAILABLE: the signed runner level has no DSH sandbox and approval")
	}
	readOnly := jsondoc.Get(request, "read_only") == true
	return &dshRunnerPermissions{Sandbox: grant.Executor.Sandbox, Approval: grant.Executor.Approval, Launch: rand.Text(), Resume: continuation != nil, UnlockRole: !readOnly && continuation["preparedReadOnly"] == true}, nil
}

func verifyDSHPermissions(directory, session string, want *dshRunnerPermissions) error {
	if want == nil {
		return nil
	}
	toolPolicy, err := readJSONFile(filepath.Join(directory, "tool-policy.json"))
	if err != nil {
		return fmt.Errorf("DSH_PERMISSION_UNAVAILABLE: reading the original session's applied policy: %w", err)
	}
	applied := jsondoc.Get(toolPolicy, "permissions")
	if jsondoc.Get(applied, "launch") != want.Launch ||
		jsondoc.Get(applied, "session") != session || jsondoc.Get(applied, "sandbox") != want.Sandbox || jsondoc.Get(applied, "approval") != want.Approval {
		return fmt.Errorf("DSH_PERMISSION_UNAVAILABLE: the original session did not apply the signed sandbox and approval policy")
	}
	return nil
}
