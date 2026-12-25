package app

import (
	"fmt"
	"formal-gates/internal/engine/persistence"
	"path/filepath"
	"testing"
)

func TestHookResolvesDshRoleFromRegisteredExecution(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	writeCurrentHookFixture(t, root, "run-1", true, true, "", "")
	statePath := filepath.Join(root, ".gates", "engine", "run-1", "state.json")
	state, err := readNativeRunState(root, "run-1")
	if err != nil {
		t.Fatal(err)
	}
	hookExecutionFixture(t, state.State, "dispatch-dev", "dsh-agent-dev", "engine.development.batch.v6", "dsh")
	hookExecutionFixture(t, state.State, "dispatch-reviewer", "dsh-agent-reviewer", "engine.gate.v3", "dsh")
	store, err := persistence.NewStore(filepath.Dir(statePath), persistence.Config{PackageDigest: "sha256:hook-fixture", DefinitionSource: "definitions/workflow.json", InstalledTargetIdentity: "hook-fixture"})
	if err != nil {
		t.Fatal(err)
	}
	snap, err := store.Load()
	if err != nil {
		t.Fatal(err)
	}
	if _, err := store.Save(persistence.Transaction{ExpectedRevision: snap.Revision, ExpectedFingerprint: "fixture", CollectFingerprint: func() (string, error) { return "fixture", nil }, Content: state.State}); err != nil {
		t.Fatal(err)
	}
	dev := dshWritePayload(root, "dsh-agent-dev")
	if decision, err := Hook(testDependencies(), dev); err != nil || decision.PermissionDecision != "allow" {
		t.Fatalf("development-worker via DSH binding should be allowed: %#v %v", decision, err)
	}
	reviewer := dshWritePayload(root, "dsh-agent-reviewer")
	if decision, err := Hook(testDependencies(), reviewer); err != nil || decision.PermissionDecision != "deny" {
		t.Fatalf("gate reviewer via DSH binding should be blocked: %#v %v", decision, err)
	}
	// 没有绑定的 DSH 子代理不是审查类，维持"其余代理放行"的既有规则。
	other := dshWritePayload(root, "dsh-agent-other")
	if decision, err := Hook(testDependencies(), other); err != nil || decision.PermissionDecision != "allow" {
		t.Fatalf("unbound DSH subagent should be allowed: %#v %v", decision, err)
	}
}

func dshWritePayload(root, identity string) []byte {
	payload := fmt.Sprintf(`{"cwd":%q,"tool_name":"Write","tool_input":{"file_path":%q},"agent_id":%q}`, root, filepath.ToSlash(filepath.Join(root, "internal", "code.go")), identity)
	return []byte(payload)
}
