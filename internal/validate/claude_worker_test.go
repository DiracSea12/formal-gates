package validate_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"formal-gates/internal/app/runstate"
	"formal-gates/internal/engine/definition"
	"formal-gates/internal/engine/testkit"
	"formal-gates/internal/engine/workflow"
	"formal-gates/internal/harness"
	"formal-gates/internal/host"
	"formal-gates/internal/settings"
)

func TestClaudeWorkerKeepsOriginalNativeEventOwnership(t *testing.T) {
	node, err := exec.LookPath("node")
	if err != nil {
		t.Skip("node not installed")
	}
	if output, err := exec.Command(node, filepath.Join("testdata", "claude_worker.test.mjs")).CombinedOutput(); err != nil {
		t.Fatalf("Claude Mod ownership: %v\n%s", err, output)
	} else {
		t.Log(string(output))
	}
}

func TestClaudeWorkerRecordsCompletedDisplayOnlyForAnAttachedConversation(t *testing.T) {
	node, err := exec.LookPath("node")
	if err != nil {
		t.Skip("node is not installed")
	}
	if output, err := exec.Command(node, filepath.Join("testdata", "claude_presentation.test.mjs")).CombinedOutput(); err != nil {
		t.Fatalf("Claude display evidence: %v\n%s", err, output)
	}
}

func TestClaudeWorkerSubmitsOriginalParentFeedback(t *testing.T) {
	node, err := exec.LookPath("node")
	if err != nil {
		t.Skip("node not installed")
	}
	if output, err := exec.Command(node, filepath.Join("testdata", "claude_worker_feedback.test.mjs")).CombinedOutput(); err != nil {
		t.Fatalf("Claude parent feedback: %v\n%s", err, output)
	} else {
		t.Log(string(output))
	}
}

func TestClaudeWorkerPublishesOriginalEvidence(t *testing.T) {
	node, err := exec.LookPath("node")
	if err != nil {
		t.Skip("node not installed")
	}
	if output, err := exec.Command(node, filepath.Join("testdata", "claude_worker_evidence.test.mjs")).CombinedOutput(); err != nil {
		t.Fatalf("Claude evidence transport: %v\n%s", err, output)
	} else {
		t.Log(string(output))
	}
}

func TestClaudeWorkerAdmitsOriginalIdentityBeforeModelContinuation(t *testing.T) {
	node, err := exec.LookPath("node")
	if err != nil {
		t.Skip("node not installed")
	}
	root := t.TempDir()
	nativeHome := filepath.Join(root, "native-home")
	var operations []workflow.ExecutionOperation
	fixtures := map[string]*testkit.ProtocolFixture{}
	for _, parent := range []string{"original-parent-alpha", "original-parent-beta", "original-parent-gamma", "original-parent-delta", "original-parent-epsilon", "original-parent-zeta", "original-parent-eta"} {
		fixture, err := testkit.NewProtocolFixture(filepath.Join(root, parent))
		if err != nil {
			t.Fatal(err)
		}
		fixture.Engine, err = runstate.New(fixture.Store, workflow.Config{Definition: fixture.Definition, Registry: fixture.Registry, Capacity: 4,
			InternalSteps: testkit.InternalSteps(), Settings: &settings.Effective{Values: settings.Values{Model: "original-model", ReasoningEffort: "high"}}}, runstate.Sources{})
		if err != nil {
			t.Fatal(err)
		}
		view, err := workflow.NewPlanningState(fixture.Definition.Version, workflow.PhaseIntakeRegistered)
		if err == nil {
			err = view.CompleteStep("entry.parse", fixture.Definition)
		}
		if err == nil {
			err = fixture.Initialize(view, host.Claude)
		}
		if err != nil {
			t.Fatal(err)
		}
		observed, err := fixture.VCS.Observe()
		if err != nil {
			t.Fatal(err)
		}
		plan, _, err := fixture.Engine.Plan(observed)
		if err != nil {
			t.Fatal(err)
		}
		issued, _, err := fixture.Engine.IssueFromPlan(plan, workflow.Admission{Capacity: 4}, observed)
		if err != nil || len(issued) != 1 {
			t.Fatal("original review obligation was not issued", issued, err)
		}
		ref, _, err := fixture.Engine.ReserveExecution(issued[0].ActionID, parent, observed)
		if err != nil {
			t.Fatal(err)
		}
		snapshot, err := fixture.Engine.Load()
		if err != nil {
			t.Fatal(err)
		}
		attempt, execution, err := snapshot.State.Execution(ref)
		if err != nil {
			t.Fatal(err)
		}
		choice, _ := snapshot.State.ActionExecutionChoice(attempt.ActionID)
		request, _ := json.Marshal(map[string]any{"prompt": "Perform the original issued action", "workspace": root, "engine": map[string]any{"root": root}, "binding": map[string]any{"environment": map[string]string{"CLAUDE_CONFIG_DIR": nativeHome}}})
		op := workflow.ExecutionOperation{Ref: ref, Kind: workflow.ExecutionStart, Provider: host.Claude, Parent: parent, Locator: execution.Locator,
			Directory: filepath.ToSlash(filepath.Join(root, parent, "execution")), Workspace: root, Choice: choice, Request: request, RequestDigest: definition.Digest(request),
			Material: workflow.WorkerMaterial{ActionID: attempt.ActionID, AttemptID: attempt.ID, Path: filepath.Join(root, parent, "material.json"), Digest: definition.Digest([]byte(parent))}}
		if claimed, _, err := fixture.Engine.ClaimExecution(op, observed); err != nil || !claimed {
			t.Fatal("original execution was not claimed", claimed, err)
		}
		if snapshot, err = fixture.Engine.Load(); err != nil {
			t.Fatal(err)
		}
		if _, err := snapshot.State.WorkerExecutionIdentity(ref, fixture.Definition); err == nil {
			t.Fatal("an unregistered original execution was qualified")
		}
		operations = append(operations, op)
		fixtures[parent] = fixture
	}
	stored := operations[5]
	storedChild := "stored-native-child"
	parentPath := filepath.Join(nativeHome, "projects", "workspace", stored.Parent+".jsonl")
	childPath := filepath.Join(strings.TrimSuffix(parentPath, ".jsonl"), "subagents", "agent-"+storedChild+".jsonl")
	storedFact := workflow.ExecutionObservation{Ref: stored.Ref, RequestDigest: stored.RequestDigest, EventID: "original-stored-registry", Kind: workflow.ExecutionEnded, Cause: workflow.ExecutionCompleted,
		Reference: workflow.NativeHandle{Provider: host.Claude, Payload: json.RawMessage(`{}`)}, Source: filepath.Join(stored.Directory, "native-observation-stored.json")}
	storedBody := mustClaudeJSON(t, struct {
		workflow.ExecutionObservation
		Native any `json:"native"`
	}{storedFact, map[string]any{"session": stored.Parent, "agent": map[string]any{"id": storedChild, "type": "formal-gates:" + stored.Locator, "status": "completed", "spawnedBy": "formal-gates"}, "event": map[string]any{}}})
	for path, body := range map[string][]byte{
		parentPath: mustClaudeJSON(t, map[string]any{"type": "user", "sessionId": stored.Parent, "cwd": stored.Workspace}),
		childPath:  mustClaudeJSON(t, map[string]any{"type": "user", "sessionId": stored.Parent, "agentId": storedChild, "isSidechain": true, "cwd": stored.Workspace}),
		strings.TrimSuffix(childPath, ".jsonl") + ".meta.json": mustClaudeJSON(t, map[string]any{"agentType": "formal-gates:" + stored.Locator, "pluginSteered": true, "finished": true}),
		storedFact.Source: storedBody,
	} {
		if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, append(body, '\n'), 0600); err != nil {
			t.Fatal(err)
		}
	}
	accepted, qualified, rejected, pending, terminal, probes := 0, 0, 0, 0, 0, 0
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var input struct {
			Parent      string
			Execution   workflow.ExecutionRef
			Observation workflow.ExecutionObservation
			ObserveOnly bool
			Files       [][2]string
			Child       string
			Probe       bool
			Terminal    bool
		}
		respond := func(value any) { _ = json.NewEncoder(w).Encode(value) }
		fail := func(err error) {
			rejected++
			respond(map[string]any{"error": err.Error(), "result": map[string]any{"operations": []any{}}})
		}
		if err := json.NewDecoder(r.Body).Decode(&input); err != nil {
			fail(err)
			return
		}
		var op workflow.ExecutionOperation
		for _, candidate := range operations {
			if candidate.Ref == input.Execution && candidate.Parent == input.Parent {
				op = candidate
			}
		}
		fixture := fixtures[op.Parent]
		if fixture == nil {
			fail(fmt.Errorf("observation changed its original execution"))
			return
		}
		snapshot, err := fixture.Engine.Load()
		if err != nil {
			fail(err)
			return
		}
		_, execution, err := snapshot.State.Execution(op.Ref)
		if err != nil {
			fail(err)
			return
		}
		op.Reference = execution.Reference
		if input.Child != "" {
			var native host.Invocation
			err := json.Unmarshal(execution.Reference.Payload, &native)
			if err == nil && (native.Session != input.Child || native.Parent != op.Parent || native.Provider != host.Claude) {
				err = fmt.Errorf("worker changed its original native identity")
			}
			if err == nil && input.Probe {
				expired, cancel := context.WithTimeout(t.Context(), time.Millisecond)
				err = host.VerifyTool(expired, host.Call{Provider: host.Claude, Session: input.Child, CallID: "unformed-model-call"}, execution.Reference.Payload, "worker", json.RawMessage(`{"operation":"workspace","arguments":{"action":"context"}}`))
				cancel()
				if errors.Is(err, host.ErrInvocationPending) {
					probes++
					respond(map[string]bool{"pending": true})
					return
				}
				if err == nil {
					err = fmt.Errorf("a creation handle granted a tool without an original model input")
				}
			}
			if err == nil && input.Terminal {
				ended := execution.Termination()
				if ended == nil {
					err = fmt.Errorf("the original native terminal was not admitted")
				} else {
					terminal++
					respond(map[string]any{"terminated": true, "cause": ended.Cause})
					return
				}
			}
			if err == nil {
				_, err = snapshot.State.WorkerExecutionIdentity(op.Ref, fixture.Definition)
			}
			if err != nil {
				fail(err)
				return
			}
			qualified++
			respond(map[string]bool{"qualified": true})
			return
		}
		for _, file := range input.Files {
			relative, err := filepath.Rel(root, filepath.FromSlash(file[0]))
			if err != nil || relative == ".." || strings.HasPrefix(relative, ".."+string(filepath.Separator)) || filepath.IsAbs(relative) {
				continue
			}
			if err := os.MkdirAll(filepath.Dir(file[0]), 0700); err != nil {
				fail(err)
				return
			}
			if err := os.WriteFile(file[0], []byte(file[1]), 0600); err != nil {
				fail(err)
				return
			}
		}
		fact, err := harness.VerifyExecutionObservation(op, input.Observation, host.Call{Provider: host.Claude, Session: op.Parent}, harness.ExecutionServices{})
		if errors.Is(err, host.ErrInvocationPending) {
			pending++
			respond(map[string]any{"result": map[string]any{"operations": []any{}}})
			return
		}
		if err != nil {
			fail(err)
			return
		}
		event, err := workflow.NewExecutionObservationEvent(fact)
		var acceptance workflow.Acceptance
		if err == nil {
			observed, observeErr := fixture.VCS.Observe()
			err = observeErr
			if err == nil {
				acceptance, err = fixture.Engine.Submit(event, observed)
			}
		}
		if err != nil {
			fail(err)
			return
		}
		accepted++
		t.Logf("public admission: %s", mustClaudeJSON(t, fact))
		current, err := fixture.Engine.Load()
		if err != nil {
			fail(err)
			return
		}
		binding, err := current.State.ExecutionBinding(op.Ref, fact.Kind, fixture.Definition)
		if err != nil {
			fail(err)
			return
		}
		respond(map[string]any{"result": map[string]any{"operations": []workflow.ExecutionOperation{}, "acceptance": acceptance, "binding": binding}})
	}))
	defer server.Close()
	inputPath := filepath.Join(root, "native-input.json")
	if err := os.WriteFile(inputPath, mustClaudeJSON(t, map[string]any{"url": server.URL, "operations": operations}), 0600); err != nil {
		t.Fatal(err)
	}
	if output, err := exec.Command(node, filepath.Join("testdata", "claude_worker.test.mjs"), inputPath).CombinedOutput(); err != nil {
		t.Fatalf("public Claude lifecycle: %v\n%s", err, output)
	} else {
		t.Log(string(output))
	}
	if accepted != 18 || qualified != 7 || rejected != 3 || pending != 2 || terminal != 3 || probes != 2 {
		t.Fatal("public lifecycle coverage", accepted, qualified, rejected, pending, terminal, probes)
	}
	if body, err := os.ReadFile(storedFact.Source); err != nil || string(body) != string(append(storedBody, '\n')) {
		t.Fatal("empty registry reread changed the original stored source", err)
	}
	if _, err := os.Stat(filepath.Join(stored.Directory, "native-events.jsonl")); !os.IsNotExist(err) {
		t.Fatal("stored terminal recovery manufactured native model events", err)
	}
}

func mustClaudeJSON(t *testing.T, value any) []byte {
	t.Helper()
	body, err := json.Marshal(value)
	if err != nil {
		t.Fatal(err)
	}
	return body
}
