package validate

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"formal-gates/internal/engine/compiler"
	"formal-gates/internal/engine/definition"
	"formal-gates/internal/engine/persistence"
	"formal-gates/internal/engine/protocol"
	engineRuntime "formal-gates/internal/engine/runtime"
)

func TestHookScopeUsesOriginalRulePayloadAndDispatchContract(t *testing.T) {
	t.Run("current definition and dispatch target", func(t *testing.T) {
		root := t.TempDir()
		runID := "hook-scope"
		writeCurrentHookFixture(t, root, runID, true, true, "", "owner")
		statePath := filepath.Join(root, ".gates", "engine", runID, "state.json")
		state, err := readHookEngineState(statePath)
		if err != nil {
			t.Fatal(err)
		}
		cd, err := compiler.Compile(definition.Workflow(), definition.Registry())
		if err != nil {
			t.Fatal(err)
		}
		dispatchID := "scope-development"
		var devStep *compiler.CompiledStep
		for i := range cd.Steps {
			step := &cd.Steps[i]
			agent, ok := step.Payload.(compiler.CompiledAgentStep)
			if ok && string(agent.Handler) == "engine.development.batch.v6" {
				devStep = step
				break
			}
		}
		if devStep == nil {
			t.Fatal("current workflow has no development batch dispatch step")
		}
		state.SpawnReceipts[dispatchID] = protocol.SpawnReceipt{
			ActionID:    dispatchID,
			Provider:    "codex",
			Correlation: dispatchID,
			Status:      protocol.SpawnStatusSpawned,
			Task:        engineRuntime.TaskKey{Node: "development", Step: devStep.Header.ID},
		}
		store, err := persistence.NewStore(filepath.Dir(statePath), persistence.Config{PackageDigest: "sha256:hook-fixture", DefinitionSource: "definitions/workflow.json", InstalledTargetIdentity: "hook-fixture"})
		if err != nil {
			t.Fatal(err)
		}
		snap, err := store.Load()
		if err != nil {
			t.Fatal(err)
		}
		if _, err := store.Save(persistence.Transaction{ExpectedRevision: snap.Revision, ExpectedFingerprint: "fixture", CollectFingerprint: func() (string, error) { return "fixture", nil }, Content: state}); err != nil {
			t.Fatal(err)
		}
		if _, err := readHookEngineState(statePath); err != nil {
			t.Fatalf("current envelope should load: %v", err)
		}
		if target := hookDispatchTarget(statePath, dispatchID); target != "development-worker" {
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
		if _, err := readHookEngineState(statePath); err == nil || !strings.Contains(err.Error(), "UNSUPPORTED_RUN_VERSION") {
			t.Fatalf("stale version must be rejected: %v", err)
		}
		if target := hookDispatchTarget(statePath, "scope-development"); target != "" {
			t.Fatalf("unsupported state must not resolve dispatch target, got %q", target)
		}
	})
}
