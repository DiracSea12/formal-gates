package acceptance_test

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"formal-gates/internal/app"
	"formal-gates/internal/engine/definition"
	"formal-gates/internal/engine/workflow"
	"formal-gates/internal/harness"
	"formal-gates/internal/host"
)

// Installed fixtures sign requests through the public application and supply
// explicit synthetic native facts without starting a model.
func (d *candidateDriver) execution(action string) workflow.ExecutionOperation {
	d.t.Helper()
	opened, err := applicationDependencies().Open(d.p.project, d.runID)
	if err != nil {
		d.t.Fatal(err)
	}
	var request app.StartRequest
	if err := json.Unmarshal(readInstalledFile(d.t, filepath.Join(d.p.project, app.EngineNamespace, d.runID, "request.json")), &request); err != nil {
		d.t.Fatal(err)
	}
	_, state := d.p.bindings(d.t, d.runID, request.Provider)
	if attempt, exists := state.AttemptForAction(action); exists {
		if execution, exists := attempt.CurrentExecution(); exists && execution.ClaimRevision != 0 {
			ref := workflow.ExecutionRef{RunID: state.RunID, Task: attempt.Task, Generation: attempt.Generation, AttemptID: attempt.ID, ExecutionID: execution.ID}
			operation, err := opened.ExecutionOperation(ref)
			if err != nil {
				d.t.Fatal(err)
			}
			return operation
		}
	}
	recordControllerFullAccess(d.t, state)
	caller := host.Call{Provider: request.Provider, Session: state.OwnerSession}
	result, err := opened.AdmitAndAdvance(context.Background(), app.Session{Provider: request.Provider, Parent: state.OwnerSession, Caller: caller, ReceiveOperations: func() bool { return true }})
	if err != nil {
		d.t.Fatal(err)
	}
	d.run = result.Run
	for _, operation := range result.Operations {
		if operation.Material.ActionID == action {
			return operation
		}
	}
	d.t.Fatal("public execution claim omitted the issued action", action, result.Blocked)
	return workflow.ExecutionOperation{}
}

// installedControllerThread is the original controller thread that starts and
// claims the work of each installed run; a Codex controller needs a native
// thread identity.
const installedControllerThread = "11111111-2222-4333-8444-555555555555"

// recordControllerFullAccess records a Codex controller's running turn with
// full access in the run's Codex configuration root, the permission a runner
// of the controller's own platform inherits. The other installed platform
// declares no controller grant.
func recordControllerFullAccess(t *testing.T, state workflow.State) {
	t.Helper()
	if state.RunProvider != host.Codex {
		return
	}
	root, err := harness.NativeConfigRoot(state.RunProvider, state.Settings.Values)
	if err != nil {
		t.Fatal(err)
	}
	directory := filepath.Join(root, "sessions", "2026", "01", "01")
	if err := os.MkdirAll(directory, 0700); err != nil {
		t.Fatal(err)
	}
	var rollout strings.Builder
	for _, row := range []map[string]any{
		{"type": "session_meta", "payload": map[string]any{"id": state.OwnerSession, "source": "vscode"}},
		{"type": "event_msg", "payload": map[string]any{"type": "task_started", "turn_id": "controller-turn"}},
		{"type": "turn_context", "payload": map[string]any{"turn_id": "controller-turn", "model": "controller-model", "approval_policy": "never", "permission_profile": map[string]string{"type": "disabled"}}},
	} {
		rollout.Write(installedJSON(t, row))
		rollout.WriteString("\n")
	}
	path := filepath.Join(directory, "rollout-2026-01-01T00-00-00-"+state.OwnerSession+".jsonl")
	if err := os.WriteFile(path, []byte(rollout.String()), 0600); err != nil {
		t.Fatal(err)
	}
}

func installedExecutionEvent(t *testing.T, operation workflow.ExecutionOperation, id workflow.EventID, kind workflow.ExecutionObservationKind, cause workflow.ExecutionEndCause) workflow.Event {
	t.Helper()
	handle := operation.Reference
	if handle.Provider == "" && kind == workflow.ExecutionStarted {
		payload, err := json.Marshal(map[string]string{"fixtureSession": operation.Ref.ExecutionID})
		if err != nil {
			t.Fatal(err)
		}
		handle = workflow.NativeHandle{Provider: operation.Provider, Payload: payload}
	}
	fact := workflow.ExecutionObservation{Ref: operation.Ref, RequestDigest: operation.RequestDigest, EventID: string(id), Kind: kind, Cause: cause, Reference: handle}
	body, err := json.Marshal(fact)
	if err != nil {
		t.Fatal(err)
	}
	fact.Source = filepath.Join(operation.Directory, "fixture-"+strings.TrimPrefix(definition.Digest(body), "sha256:")+".json")
	if err := os.WriteFile(fact.Source, body, 0600); err != nil {
		t.Fatal(err)
	}
	event, err := workflow.NewExecutionObservationEvent(fact)
	if err != nil {
		t.Fatal(err)
	}
	return event
}

func (d *candidateDriver) registerExecution(action string) {
	d.t.Helper()
	operation := d.execution(action)
	d.submit(installedExecutionEvent(d.t, operation, d.id(), workflow.ExecutionStarted, ""))
}

type observationResponse struct {
	Acceptance workflow.Acceptance `json:"acceptance"`
	Run        app.Run             `json:"run"`
	Error      string              `json:"error,omitempty"`
}

// The fixture process invokes the same application entry with the installed
// environment. Native interception can stop that process at its actual write.
func TestInstalledObservationProcess(t *testing.T) {
	root := os.Getenv("FORMAL_GATES_OBSERVATION_PROJECT")
	if root == "" {
		return
	}
	for _, key := range []string{"HOME", "USERPROFILE", "LOCALAPPDATA", "APPDATA", "XDG_CACHE_HOME", "XDG_CONFIG_HOME"} {
		t.Setenv(key, os.Getenv("FORMAL_GATES_OBSERVATION_HOME"))
	}
	body, err := io.ReadAll(os.Stdin)
	if err != nil {
		t.Fatal(err)
	}
	var event workflow.Event
	if err := json.Unmarshal(body, &event); err != nil {
		t.Fatal(err)
	}
	opened, err := applicationDependencies().Open(root, os.Getenv("FORMAL_GATES_OBSERVATION_RUN"))
	if err != nil {
		t.Fatal(err)
	}
	response := observationResponse{}
	response.Acceptance, response.Run, err = opened.Submit(event)
	if err != nil {
		response.Error = err.Error()
	}
	if err := os.WriteFile(os.Getenv("FORMAL_GATES_OBSERVATION_OUTPUT"), installedJSON(t, response), 0600); err != nil {
		t.Fatal(err)
	}
}

func (d *candidateDriver) submitObservation(event workflow.Event) (workflow.Acceptance, app.Run, error) {
	d.t.Helper()
	binary, err := os.Executable()
	if err != nil {
		return workflow.Acceptance{}, app.Run{}, err
	}
	outputPath := filepath.Join(d.t.TempDir(), "observation.json")
	command := exec.Command(binary, "-test.run=^TestInstalledObservationProcess$")
	command.Dir = d.p.project
	command.Stdin = strings.NewReader(string(installedJSON(d.t, event)))
	command.Env = append(d.p.command(nil).Env, d.env...)
	command.Env = append(command.Env, "FORMAL_GATES_OBSERVATION_PROJECT="+d.p.project, "FORMAL_GATES_OBSERVATION_RUN="+d.runID, "FORMAL_GATES_OBSERVATION_HOME="+d.p.home, "FORMAL_GATES_OBSERVATION_OUTPUT="+outputPath)
	output, callErr := command.CombinedOutput()
	if callErr != nil {
		if d.observeNativeInterruption(callErr, output, nil) {
			_, state := d.p.bindings(d.t, d.runID, "codex")
			return state.Events[string(event.ID)].Acceptance, d.run, nil
		}
		return d.submitObservation(event)
	}
	var response observationResponse
	if err := json.Unmarshal(readInstalledFile(d.t, outputPath), &response); err != nil {
		return workflow.Acceptance{}, app.Run{}, err
	}
	if response.Error != "" {
		return response.Acceptance, response.Run, fmt.Errorf("%s", response.Error)
	}
	return response.Acceptance, response.Run, nil
}
