package host

import (
	"encoding/json"
	"fmt"
	"path/filepath"
	"slices"
)

// readCodexControllerGrant reads the live controller turn's permissions.
func readCodexControllerGrant(call Call, home, workspace string) (Grant, error) {
	turn, err := currentCodexControllerTurn(call, home)
	if err != nil {
		return Grant{}, err
	}
	profile := turn.PermissionProfile
	if len(profile) == 0 {
		// Codex reads a history without a profile from its legacy sandbox
		// policy; danger-full-access becomes the disabled profile.
		var sandbox struct{ Type string }
		if json.Unmarshal(turn.SandboxPolicy, &sandbox) != nil || sandbox.Type != "danger-full-access" {
			return Grant{}, unmappableGrant("the Codex turn has no permission profile")
		}
		profile = json.RawMessage(`{"type":"disabled"}`)
	}
	grant, err := codexProfileGrant(profile, workspace)
	if err != nil {
		return Grant{}, err
	}
	grant.Escalation, err = codexApprovalEscalation(turn.ApprovalPolicy)
	return grant, err
}

// currentCodexControllerTurn reads the running turn of the original Codex
// controller session the call belongs to.
func currentCodexControllerTurn(call Call, home string) (InvocationTurn, error) {
	if home == "" || !codexThreadID.MatchString(call.Session) || call.Parent != "" || call.Agent != "" {
		return InvocationTurn{}, fmt.Errorf("an original Codex controller turn is required")
	}
	paths, err := codexActiveRolloutPaths(home, "rollout-*-"+call.Session+"*.jsonl")
	if err != nil {
		return InvocationTurn{}, err
	}
	slices.Reverse(paths)
	for _, path := range paths {
		ids := codexRolloutName.FindStringSubmatch(filepath.Base(path))
		if ids == nil || ids[1] != call.Session {
			continue
		}
		turn, err := currentCodexRolloutTurn(path, call.Session)
		if err != nil {
			return turn, err
		}
		if turn.ID == "" {
			continue
		}
		if turn.State == "running" && turn.Model != "" && (call.Turn == "" || turn.ID == call.Turn) {
			return turn, nil
		}
		break
	}
	return InvocationTurn{}, fmt.Errorf("the original controller has no current workspace permission")
}

// currentCodexRolloutTurn reads the newest turn of a top-level rollout of
// session; it is running once its task_started follows its turn_context.
func currentCodexRolloutTurn(path, session string) (InvocationTurn, error) {
	var turn InvocationTurn
	_, _, err := scanCodexRolloutTurn(path, session, "", func(row codexTurnRecord) bool {
		value := row.Payload
		switch {
		case row.Type == "turn_context" && turn.ID == "":
			turn = InvocationTurn{ID: value.TurnID, Model: value.Model, ApprovalPolicy: value.Approval, SandboxPolicy: value.Sandbox, PermissionProfile: value.Profile}
		case row.Type == "event_msg" && (value.Type == "task_complete" || value.Type == "turn_aborted"):
			turn = InvocationTurn{ID: value.TurnID}
			return false
		case row.Type == "event_msg" && value.Type == "task_started":
			if turn.ID == value.TurnID {
				turn.State = "running"
			} else {
				turn = InvocationTurn{ID: value.TurnID}
			}
			return false
		}
		return true
	})
	return turn, err
}

type codexFileEntry struct {
	Path struct {
		Type  string
		Path  string
		Value struct{ Kind string }
	}
	Access string
}

// codexProfileGrant reads a Codex PermissionProfile, the shape of both the
// rollout turn's permission_profile and MCP codex/sandbox-state
// permissionProfile (openai/codex codex-rs/protocol/src/models.rs).
func codexProfileGrant(raw json.RawMessage, workspace string) (Grant, error) {
	var profile struct {
		Type       string
		Network    string
		FileSystem struct {
			Type    string
			Entries []codexFileEntry
		} `json:"file_system"`
	}
	if err := json.Unmarshal(raw, &profile); err != nil {
		return Grant{}, unmappableGrant("invalid Codex permission profile: %v", err)
	}
	switch profile.Type {
	case "disabled":
		return Grant{Write: WriteAll, Read: ReadAll, Network: NetworkOn}, nil
	case "managed":
	default:
		return Grant{}, unmappableGrant("Codex %q permission profile", profile.Type)
	}
	var grant Grant
	switch profile.Network {
	case "enabled":
		grant.Network = NetworkOn
	case "restricted":
		grant.Network = NetworkOff
	default:
		return Grant{}, unmappableGrant("Codex %q network policy", profile.Network)
	}
	switch profile.FileSystem.Type {
	case "unrestricted":
		grant.Write, grant.Read = WriteAll, ReadAll
		return grant, nil
	case "restricted":
		var err error
		grant.Write, grant.Read, err = codexFileGrant(profile.FileSystem.Entries, workspace)
		return grant, err
	default:
		return Grant{}, unmappableGrant("Codex %q file system policy", profile.FileSystem.Type)
	}
}

// codexFileGrant applies Codex entry precedence to the execution workspace:
// the most specific entry covering it decides, and on a tie deny beats write
// and write beats read (codex-rs/protocol/src/permissions.rs).
func codexFileGrant(entries []codexFileEntry, workspace string) (write, read string, err error) {
	precedence := map[string]int{"read": 1, "write": 2, "deny": 3}
	var root, covering string
	coveringDepth := -1
	onlyWrites, denies := true, false
	for _, entry := range entries {
		access := entry.Access
		if access == "none" {
			access = "deny"
		}
		if precedence[access] == 0 {
			return "", "", unmappableGrant("Codex %q file access", entry.Access)
		}
		onlyWrites = onlyWrites && access == "write"
		denies = denies || access == "deny"
		depth := -1
		switch kind := entry.Path.Value.Kind; {
		case entry.Path.Type == "special" && kind == "root":
			if precedence[access] > precedence[root] {
				root = access
			}
			depth = 0
		case entry.Path.Type == "special" && (kind == "minimal" || kind == "tmpdir" || kind == "slash_tmp"):
		case entry.Path.Type == "path" && filepath.IsAbs(entry.Path.Path):
			if pathWithin(workspace, entry.Path.Path) {
				depth = len(filepath.Clean(entry.Path.Path))
			}
		case entry.Path.Type == "glob_pattern" && access == "deny":
		default:
			return "", "", unmappableGrant("Codex %s %q file entry", entry.Path.Type, kind)
		}
		if depth >= 0 && (depth > coveringDepth || depth == coveringDepth && precedence[access] > precedence[covering]) {
			covering, coveringDepth = access, depth
		}
	}
	switch {
	case root == "write" && onlyWrites:
		write = WriteAll
	case covering == "write":
		write = WriteWorkspace
	default:
		write = WriteNone
	}
	switch {
	case (root == "read" || root == "write") && !denies:
		read = ReadAll
	case root == "read" || root == "write":
		read = ReadRestricted
	case covering == "read" || covering == "write":
		read = ReadWorkspace
	default:
		return "", "", unmappableGrant("the Codex profile does not let the controller read the workspace")
	}
	return write, read, nil
}

// codexApprovalEscalation follows AskForApproval in openai/codex
// codex-rs/protocol/src/protocol.rs: never returns failures to the model
// without asking; untrusted, on-request and its on-failure alias consult the
// user; granular consults the user only for the escalation categories it
// enables and rejects the rest.
func codexApprovalEscalation(raw json.RawMessage) (string, error) {
	var name string
	if json.Unmarshal(raw, &name) == nil {
		switch name {
		case "never":
			return EscalationDeny, nil
		case "untrusted", "on-request", "on-failure":
			return EscalationAsk, nil
		}
		return "", unmappableGrant("Codex %q approval policy", name)
	}
	var policy struct {
		Granular *struct {
			SandboxApproval    bool `json:"sandbox_approval"`
			RequestPermissions bool `json:"request_permissions"`
		}
	}
	if json.Unmarshal(raw, &policy) != nil || policy.Granular == nil {
		return "", unmappableGrant("Codex approval policy %s", raw)
	}
	if policy.Granular.SandboxApproval || policy.Granular.RequestPermissions {
		return EscalationAsk, nil
	}
	return EscalationDeny, nil
}
