package app

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"formal-gates/internal/engine/persistence"
)

func TestHookScopeUsesOriginalRulePayloadAndDispatchContract(t *testing.T) {
	t.Run("current definition and dispatch target", func(t *testing.T) {
		root := t.TempDir()
		runID := "hook-scope"
		writeCurrentHookFixture(t, root, runID, true, true, "", "owner")
		statePath := filepath.Join(root, ".gates", "engine", runID, "state.json")
		state, err := readNativeRunState(root, runID)
		if err != nil {
			t.Fatal(err)
		}
		dispatchID := "scope-development"
		hookExecutionFixture(t, state.State, dispatchID, "native-child", "engine.development.batch.v6", "codex")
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
		scope := readRunScope(root)
		if len(scope.runs) != 1 {
			t.Fatalf("current envelope should load: %+v", scope)
		}
		if target := scope.runs[0].dispatchTarget(dispatchID); target != "development-worker" {
			t.Fatalf("dispatch contract target=%q, want development-worker", target)
		}
	})

	t.Run("unsupported version is not dispatchable", func(t *testing.T) {
		root := t.TempDir()
		runID := "hook-scope-stale"
		writeCurrentHookFixture(t, root, runID, true, true, "", "owner")
		statePath := filepath.Join(root, ".gates", "engine", runID, "state.json")
		body, err := os.ReadFile(statePath)
		if err != nil {
			t.Fatal(err)
		}
		var doc map[string]any
		if err := json.Unmarshal(body, &doc); err != nil {
			t.Fatal(err)
		}
		doc["workflowDefinitionVersion"] = "original-rule-label"
		encoded, err := json.Marshal(doc)
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(statePath, encoded, 0600); err != nil {
			t.Fatal(err)
		}
		snapshot, err := readNativeRunState(root, runID)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := snapshot.hookDefinition(filepath.Dir(statePath)); err == nil || !strings.Contains(err.Error(), "UNSUPPORTED_RUN_VERSION") {
			t.Fatalf("stale version must be rejected: %v", err)
		}
		if scope := readRunScope(root); len(scope.runs) != 0 {
			t.Fatal("invalid definition accepted")
		}
	})
}
