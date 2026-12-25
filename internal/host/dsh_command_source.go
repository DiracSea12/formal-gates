package host

import (
	"encoding/json"
	"fmt"
	"path/filepath"

	"formal-gates/internal/atomicfile"
	"formal-gates/internal/coordination"
)

// DSH sandbox modes (deepseek-harness 38a6a5c9 packages/sandbox/sandbox-local).
// Each confinement limits file writes only: workspace-write allows the
// workspace and a private temp directory under the Windows restricted-token
// ACL, and the workspace and temporary directories under macOS Seatbelt and
// Linux bwrap or Landlock; none limits reads or network. Approval never
// rejects every escalation (packages/interaction/user-approval).
var (
	dshReadOnly       = ExecutorLevel{Sandbox: "read-only", Approval: "never", Grant: Grant{Write: WriteNone, Read: ReadAll, Network: NetworkOn, Escalation: EscalationDeny}}
	dshWorkspaceWrite = ExecutorLevel{Sandbox: "workspace-write", Approval: "never", Grant: Grant{Write: WriteWorkspace, Read: ReadAll, Network: NetworkOn, Escalation: EscalationDeny}}
	dshFullAccess     = ExecutorLevel{Sandbox: "danger-full-access", Approval: "never", Grant: Grant{Write: WriteAll, Read: ReadAll, Network: NetworkOn, Escalation: EscalationDeny}}
	dshSandboxModes   = []ExecutorLevel{dshReadOnly, dshWorkspaceWrite, dshFullAccess}
)

// dshExecutorLevels are the modes DSH applies as an independent runner. On
// Windows workspace-write labels the workspace Low integrity as a standing
// grant that dispose never revokes, so every later program started in the
// workspace runs at Low integrity; read-only grants no workspace
// (@deepseek-ai/dsh-sandbox-windows-acl README, Known Limitations).
var dshExecutorLevels = map[string][]ExecutorLevel{
	"windows": {dshReadOnly, dshFullAccess},
	"darwin":  dshSandboxModes,
	"linux":   dshSandboxModes,
}

// readDSHControllerGrant reads the live DSH parent's sandbox record, which
// also verifies its direct command turn. The record keeps the shell the
// parent lent under its current mode, so a call whose lent shell differs was
// made under another mode and supplies no grant. The record names no approval
// policy, so escalation keeps the narrowest value of the matching level.
func readDSHControllerGrant(call Call, _, workspace string) (Grant, error) {
	if call.Session == "" || call.Parent != "" || !filepath.IsAbs(call.Owner.Transcript) || !filepath.IsAbs(call.NativeCommandPolicy) {
		return Grant{}, fmt.Errorf("original DSH workspace authority is unavailable")
	}
	body, err := atomicfile.ReadFile(call.NativeCommandPolicy)
	if err != nil {
		return Grant{}, err
	}
	var source struct {
		Session, Transcript, Mode, WorkspaceRoot string
		Sandbox                                  *Confinement
		PID                                      int
	}
	if json.Unmarshal(body, &source) != nil || source.Session != call.Session || source.Transcript != call.Owner.Transcript || !coordination.ProcessAlive(source.PID) {
		return Grant{}, fmt.Errorf("the live DSH parent workspace authority is unavailable")
	}
	if !source.Sandbox.Equal(call.Sandbox) {
		return Grant{}, fmt.Errorf("the DSH parent's sandbox changed after this call lent it")
	}
	for _, level := range dshSandboxModes {
		if level.Sandbox == source.Mode {
			grant := level.Grant
			if grant.Write == WriteWorkspace && !pathWithin(workspace, source.WorkspaceRoot) {
				grant.Write = WriteNone
			}
			return grant, nil
		}
	}
	return Grant{}, unmappableGrant("DSH %q sandbox mode", source.Mode)
}

// dshParentEntry names the DSH call that carries the parent's live tool
// authority: a foreground tool call made by the original parent itself.
func dshParentEntry(string, string) string {
	return "In the original DSH parent session, call drive directly as a foreground tool call."
}

func readDSHDirectCommandTurn(call Call) (string, error) {
	if !call.DirectCommands || call.Session == "" || call.Parent != "" || call.Turn == "" || call.CallID == "" {
		return "", fmt.Errorf("HOST_COMMAND_UNAVAILABLE: the original live DSH parent call is unavailable")
	}
	return call.Turn, nil
}
