package host

import (
	"encoding/json"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
)

func TestCodexTurnPreservesNativeApprovalValues(t *testing.T) {
	for _, policy := range []string{`"on-request"`, `{"granular":{"sandbox_approval":false,"rules":true,"skill_approval":false,"request_permissions":true,"mcp_elicitations":true}}`} {
		raw := codexIdentity(codexChildID, codexParentID) + codexStarted("original") +
			codexRecord("turn_context", map[string]any{"turn_id": "original", "model": "original-model", "effort": "high", "approval_policy": json.RawMessage(policy)})
		thread, err := parseCodexThread(strings.NewReader(raw))
		if err != nil || len(thread.Turns) != 1 {
			t.Fatal("valid native approval value refused", err)
		}
		var original, observed any
		if err := json.Unmarshal([]byte(policy), &original); err != nil {
			t.Fatal(err)
		}
		encoded, err := json.Marshal(thread.Turns[0].ApprovalPolicy)
		if err != nil {
			t.Fatal(err)
		}
		if err := json.Unmarshal(encoded, &observed); err != nil || !reflect.DeepEqual(original, observed) {
			t.Fatal("native approval JSON value changed", observed, err)
		}
		if thread.Turns[0].Model != "original-model" || thread.Turns[0].Effort != "high" || thread.Turns[0].UsageAvailable {
			t.Fatal("policy changed original selection or invented usage", thread.Turns[0])
		}
	}
}

func TestCodexObservationPreservesSelectedTurnPermissions(t *testing.T) {
	root := t.TempDir()
	first, second := filepath.Join(root, "original"), filepath.Join(root, "following")
	const profile = `{"type":"disabled"}`
	const active = `{"id":":danger-full-access"}`
	const granular = `{"granular":{"sandbox_approval":false,"rules":true,"skill_approval":false,"request_permissions":true,"mcp_elicitations":true}}`
	const sandbox = `{"type":"read-only","network_access":false}`
	const filesystem = `{"kind":"restricted","entries":[]}`
	canonical := codexRecord("turn_context", map[string]any{
		"turn_id": "original", "cwd": first, "model": "original-model", "effort": "high",
		"approval_policy": "never", "approvals_reviewer": "user",
		"permission_profile": json.RawMessage(profile), "active_permission_profile": json.RawMessage(active),
	})
	legacy := codexRecord("turn_context", map[string]any{
		"turn_id": "following", "cwd": second, "model": "following-model", "effort": "low",
		"approval_policy": json.RawMessage(granular), "approvals_reviewer": "auto_review",
		"sandbox_policy": json.RawMessage(sandbox), "file_system_sandbox_policy": json.RawMessage(filesystem),
	})
	path := filepath.Join(root, "rollout.jsonl")
	raw := codexIdentity(codexChildID, codexParentID) + codexStarted("original") + canonical + canonical +
		codexRecord("event_msg", map[string]string{"type": "task_complete", "turn_id": "original"}) + codexStarted("following") + legacy
	if err := os.WriteFile(path, []byte(raw), 0600); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		turn, id, workspace, approval, reviewer, sandbox, filesystem, profile, active string
	}{
		{turn: "original", id: "original", workspace: first, approval: `"never"`, reviewer: "user", profile: profile, active: active},
		{turn: "following", id: "following", workspace: second, approval: granular, reviewer: "auto_review", sandbox: sandbox, filesystem: filesystem},
		{id: "following", workspace: second, approval: granular, reviewer: "auto_review", sandbox: sandbox, filesystem: filesystem},
	} {
		ref := Invocation{Provider: Codex, Transcript: path, Session: codexChildID, Parent: codexParentID, Turn: tc.turn}
		thread, turn, err := ref.Observe()
		if err != nil || turn.ID != tc.id || thread.Workspace != tc.workspace || turn.Workspace != tc.workspace {
			t.Fatalf("turn %q: selected %q at %q / %q: %v", tc.turn, turn.ID, thread.Workspace, turn.Workspace, err)
		}
		if string(turn.ApprovalPolicy) != tc.approval || turn.ApprovalsReviewer != tc.reviewer ||
			string(turn.SandboxPolicy) != tc.sandbox || string(turn.FileSystemSandboxPolicy) != tc.filesystem ||
			string(turn.PermissionProfile) != tc.profile || string(turn.ActivePermissionProfile) != tc.active {
			t.Fatalf("turn %q differs from its original permissions: %+v", tc.turn, turn)
		}
	}
}
