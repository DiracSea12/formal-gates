package host

import "runtime"

// readClaudeControllerGrant reads the permission mode in force that the
// controlling conversation's program integration supplies with the call.
// Claude Code exposes no sandbox state, so only that mode is known.
func readClaudeControllerGrant(call Call, _, _ string) (Grant, error) {
	return claudeModeGrant(call.Source.PermissionMode, runtime.GOOS)
}

// claudeModeGrant maps a permission mode on goos. bypassPermissions skips
// permission prompts (code.claude.com/docs/en/permission-modes), so it grants
// everything where no sandbox confines commands: native Windows, while macOS
// and Linux confine them (code.claude.com/docs/en/sandboxing).
func claudeModeGrant(mode, goos string) (Grant, error) {
	if mode != "bypassPermissions" || goos != "windows" {
		return Grant{}, unmappableGrant("Claude Code %q permission mode on %s", mode, goos)
	}
	return Grant{Write: WriteAll, Read: ReadAll, Network: NetworkOn, Escalation: EscalationAllow}, nil
}
