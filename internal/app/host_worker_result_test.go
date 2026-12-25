package app

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"formal-gates/internal/host"
	"os"
	"path/filepath"
	"reflect"
	"sync"
	"testing"
	"time"

	developmentplan "formal-gates/internal/engine/plan"
	"formal-gates/internal/engine/testkit"
	"formal-gates/internal/engine/vcs"
	"formal-gates/internal/engine/worker"
	"formal-gates/internal/engine/workflow"
	"formal-gates/internal/harness"
	"formal-gates/internal/harness/workertest"
)

func messageControllerSession(t *testing.T, d *validationDriver) Session {
	t.Helper()
	caller, _ := codexControllerCaller(t, d)
	return Session{Provider: caller.Provider, Parent: caller.Session, Caller: caller, ReceiveOperations: func() bool { return true }}
}

func messageDevelopmentWorker(t *testing.T) (*Application, workflow.WorkerMaterial, string, string) {
	t.Helper()
	f, root, product := hostWorkerFacade(t, messageParent)
	material, err := readWorkerMaterial(product)
	if err != nil {
		t.Fatal(err)
	}
	run, err := f.Show()
	if err != nil {
		t.Fatal(err)
	}
	d := &validationDriver{t: t, f: f, run: run, revision: material.Input.RequirementDocument.ContentDigest, provider: "codex", git: vcs.New(root, nil)}
	plan := commandPlan()
	plan.Batches[0].Artifacts = []string{"app.go", "helper.go"}
	plan.Batches[0].Checks = []developmentplan.DevelopmentCheck{{ID: "project-build", Purpose: developmentplan.CheckFullBuild, Command: `go build -o "` + filepath.ToSlash(filepath.Join(t.TempDir(), "command.exe")) + `" app.go helper.go`}}
	passPreDevelopmentReviews(t, d, plan)

	d.confirmRoute(routeDecisionForGates(nil))
	d.drive()
	action, _ := planBatchAction(d, "command")
	ref := d.run.WorkerMaterials[action]
	issued, err := readWorkerMaterial(ref)
	if err != nil || issued.ReadOnly {
		t.Fatal("expected the issued writable development action", err)
	}
	operation, err := fixtureExecution(t, f, ref.ActionID, messageControllerSession(t, d))
	if err != nil {
		t.Fatal(err)
	}
	reference := codexWorkerSource(t, operation, messageChild, messageTurn)
	recordedHostWorker(t, f, operation, reference)
	return f, ref, operation.Directory, reference.Transcript
}

func TestHostWorkerCompletedOperationRetainsResultWhenMessageIndexFails(t *testing.T) {
	requireEndToEnd(t)
	if testkit.RunNativePackageTest(t) {
		return
	}
	for _, operation := range []string{"acknowledge", "create", "submit"} {
		for _, boundary := range []string{"interrupted", "completed", "abort", "terminal"} {
			t.Run(operation+"/"+boundary, func(t *testing.T) {
				var f *Application
				var material workflow.WorkerMaterial
				var directory, path string
				if operation == "acknowledge" {
					f, material, directory, path, _ = messageHostWorker(t)
				} else {
					f, material, directory, path = messageDevelopmentWorker(t)
				}
				run, err := f.Show()
				if err != nil {
					t.Fatal(err)
				}
				message, err := f.QueueWorkerMessage(workerNumberForAction(run, material.ActionID), "Original supplementary message")
				if err != nil {
					t.Fatal(err)
				}
				page := callHostMessage(t, f, directory, map[string]any{"action": "message", "entry": 1})
				arguments := any(map[string]any{"action": "message", "read": page["read"]})
				method, completed := "workspace", "delivered"
				if operation == "create" {
					arguments = map[string]any{"action": "create", "name": "helper.go", "content": "package main\r\n"}
					completed = "written"
				} else if operation == "submit" {
					issued, err := readWorkerMaterial(material)
					if err != nil {
						t.Fatal(err)
					}
					if err := os.WriteFile(filepath.Join(issued.Input.Validation.Workspace.Path, "helper.go"), []byte("package main\r\n"), 0600); err != nil {
						t.Fatal(err)
					}
					arguments = worker.Development{Summary: "The original operation completed", Completion: &worker.Completion{DoD: []string{"Original work is ready"}, Handoff: "Keep the original completed operation", Requirements: []string{"Original command"}}}
					method, completed = "submit", "submitted"
				}
				raw, err := json.Marshal(arguments)
				if err != nil {
					t.Fatal(err)
				}
				services := messageServices(f)
				indexReady, continueIndex := make(chan struct{}), make(chan struct{})
				releaseIndex := sync.OnceFunc(func() { close(continueIndex) })
				defer releaseIndex()
				indexError := errors.New("original supplementary index became unavailable")
				failIndex := func(session string) ([]workflow.TaskMessage, error) {
					if session != messageChild {
						return nil, fmt.Errorf("supplementary index requested for the wrong child: %s", session)
					}
					close(indexReady)
					<-continueIndex
					return nil, indexError
				}
				if operation == "acknowledge" {
					read := services.Messages
					calls := 0
					services.Messages = func(directory, identity string, entry int) ([]workflow.TaskMessage, error) {
						calls++
						if calls == 2 {
							return failIndex(identity)
						}
						return read(directory, identity, entry)
					}
				} else {
					admit := services.AdmitWorkspace
					services.AdmitWorkspace = func(directory string, request map[string]any) (worker.WorkspaceAccess, error) {
						access, err := admit(directory, request)
						if err == nil && access.Messages != nil {
							access.Messages = failIndex
						}
						return access, err
					}
				}
				var value any
				var callErr error
				done := make(chan struct{})
				go func() {
					value, callErr = workertest.Tool(directory, method, messageChild, raw, services)
					close(done)
				}()
				select {
				case <-indexReady:
				case <-done:
					t.Fatal("original operation returned before reading the supplementary index", value, callErr)
				case <-time.After(10 * time.Second):
					t.Fatal("the original operation did not reach its subsequent index read")
				}
				finishExecution := func() {
					if boundary == "abort" {
						request, err := f.PrepareControl(ControlInput{Request: workflow.ControlAbort})
						if err != nil {
							t.Fatal(err)
						}
						request.Event.Request.Adoption = nil
						_, current, err := f.SubmitUserControl(host.Call{}, request, func(any) error {
							return nil
						})
						if err != nil {
							t.Fatal(err)
						}
						decision, err := f.PrepareControl(ControlInput{Ask: askPosition(t, current, workflow.ControlAbort), Choice: "abort", Reason: "Cancel the original fixture execution"})
						if err != nil {
							t.Fatal(err)
						}
						if _, _, err := f.SubmitUserControl(host.Call{}, decision, func(any) error {
							return nil
						}); err != nil {
							t.Fatal(err)
						}
					} else if boundary == "terminal" {
						operation, err := fixtureExecution(t, f, material.ActionID)
						if err != nil {
							t.Fatal(err)
						}
						ended := fixtureExecutionFact(t, f, operation, workflow.ExecutionEnded, workflow.ExecutionCompleted, "original-execution-ended")
						if _, _, err := f.Submit(ended); err != nil {
							t.Fatal(err)
						}
					}
					event := "turn_aborted"
					if boundary == "completed" || boundary == "terminal" {
						event = "task_complete"
					}
					appendHostWorkerRecord(t, path, "event_msg", map[string]any{"type": event, "turn_id": messageTurn, "reason": "interrupted"})
				}
				// Managed writes hold their access window through receipt publication.
				// Native transcript updates can arrive while that window is held.
				closeAfterReceipt := operation != "acknowledge" && (boundary == "abort" || boundary == "terminal")
				if !closeAfterReceipt {
					finishExecution()
				}
				releaseIndex()
				select {
				case <-done:
				case <-time.After(10 * time.Second):
					t.Fatal("recording the completed operation deadlocked after closure")
				}
				if closeAfterReceipt {
					finishExecution()
				}
				if callErr != nil {
					t.Fatal("an unavailable supplementary index replaced the completed operation", value, callErr)
				}
				result := value.(map[string]any)
				supplementary, _ := result["supplementary"].(map[string]any)
				if result[completed] != true || supplementary["error"] != indexError.Error() {
					t.Fatal("the original completion or actual index failure was hidden", result)
				}
				if operation == "acknowledge" {
					snapshot, err := f.engine.Load()
					if err != nil || !snapshot.State.TaskMessages[message.ID].Read {
						t.Fatal("the original delivery receipt was lost", err)
					}
				} else if operation == "create" {
					issued, err := readWorkerMaterial(material)
					if err != nil {
						t.Fatal(err)
					}
					content, err := os.ReadFile(filepath.Join(issued.Input.Validation.Workspace.Path, "helper.go"))
					if err != nil || string(content) != "package main\r\n" {
						t.Fatal("the actual managed edit was lost", string(content), err)
					}
				}
				body, err := os.ReadFile(filepath.Join(directory, "native-tool-calls.jsonl"))
				if err != nil {
					t.Fatal(err)
				}
				var recorded struct {
					Request struct {
						Params struct {
							Operation, Session string
							Arguments          json.RawMessage
						}
					}
					Result struct {
						IsError bool
						Error   string
						Value   map[string]any
					}
				}
				lines := bytes.Split(bytes.TrimSpace(body), []byte{'\n'})
				if err := json.Unmarshal(lines[len(lines)-1], &recorded); err != nil {
					t.Fatal(err)
				}
				encoded, err := json.Marshal(result)
				if err != nil {
					t.Fatal(err)
				}
				var returned map[string]any
				if err := json.Unmarshal(encoded, &returned); err != nil {
					t.Fatal(err)
				}
				if recorded.Result.IsError || recorded.Result.Error != "" || !reflect.DeepEqual(recorded.Result.Value, returned) {
					t.Fatal("the original call receipt differs from its actual result", string(body))
				}
				var actualArguments, requestedArguments any
				if err := json.Unmarshal(recorded.Request.Params.Arguments, &actualArguments); err != nil {
					t.Fatal(err)
				}
				if err := json.Unmarshal(raw, &requestedArguments); err != nil {
					t.Fatal(err)
				}
				if recorded.Request.Params.Operation != method || recorded.Request.Params.Session != messageChild || !reflect.DeepEqual(actualArguments, requestedArguments) {
					t.Fatal("the receipt lost the original operation or native caller", string(body))
				}
				if operation == "submit" {
					facts, err := os.ReadFile(filepath.Join(filepath.Dir(directory), "tool-facts.jsonl"))
					if err != nil {
						t.Fatal(err)
					}
					found := false
					for _, line := range bytes.Split(bytes.TrimSpace(facts), []byte{'\n'}) {
						var fact struct {
							Kind, Job string
							Content   []byte
						}
						if err := json.Unmarshal(line, &fact); err != nil {
							t.Fatal(err)
						}
						if fact.Kind == "semantics" && fact.Job == directory {
							var submitted any
							if err := json.Unmarshal(fact.Content, &submitted); err != nil {
								t.Fatal(err)
							}
							found = reflect.DeepEqual(submitted, requestedArguments)
						}
					}
					if !found {
						t.Fatal("the original submitted bytes were not preserved")
					}
					if boundary == "completed" {
						if _, err := harness.HostWorkerResultSource(directory, messageServices(f)); err != nil {
							t.Fatal("actual completed semantics lost its original source", err)
						}
					}
				}

			})
		}
	}
}

func TestHostWorkerOperationFailureDoesNotReadSupplementaryIndex(t *testing.T) {
	requireEndToEnd(t)
	f, _, directory, _, _ := messageHostWorker(t)
	services := messageServices(f)
	services.Messages = func(string, string, int) ([]workflow.TaskMessage, error) {
		t.Fatal("a failed operation fetched unrelated supplementary metadata")
		return nil, nil
	}
	value, err := workertest.Tool(directory, "workspace", messageChild, json.RawMessage(`{"action":"read","listing":999,"entry":1}`), services)
	if err == nil || value != nil {
		t.Fatal("the original operation failure was hidden", value, err)
	}
	reason, encodeErr := json.Marshal(err.Error())
	body, readErr := os.ReadFile(filepath.Join(directory, "native-tool-calls.jsonl"))
	if encodeErr != nil || readErr != nil || !bytes.Contains(body, []byte(`"isError":true`)) || !bytes.Contains(body, reason) {
		t.Fatal("the actual operation error was lost from its original receipt", string(body), err, readErr)
	}
}
