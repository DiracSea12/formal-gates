package facade

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"reflect"
	"testing"
	"time"

	"formal-gates/internal/engine/protocol"
	"formal-gates/internal/engine/runtime"
	"formal-gates/internal/engine/vcs"
	"formal-gates/internal/engine/worker"
	"formal-gates/internal/harness"
)

func messageDevelopmentWorker(t *testing.T) (*Facade, WorkerMaterial, string, string) {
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
	plan.Batches[0].Checks = []protocol.DevelopmentCheck{{ID: "project-build", Purpose: protocol.CheckFullBuild, Command: `go build -o "` + filepath.ToSlash(filepath.Join(t.TempDir(), "command.exe")) + `" app.go helper.go`}}
	passPreDevelopmentReviews(t, d, plan)
	d.control(protocol.ControlConfirmTopology, "no-split", protocol.ReviewDecisionPayload{Topology: &protocol.TopologyDecision{Decision: "no-split", Note: "One command source contract"}})
	d.confirmRoute(routeDecisionForGates(nil))
	d.drive()
	action, _ := planBatchAction(d, "command")
	ref := d.run.WorkerMaterials[action]
	issued, err := readWorkerMaterial(ref)
	if err != nil || issued.ReadOnly {
		t.Fatal("expected the issued writable development action", err)
	}
	home := t.TempDir()
	model, effort := issued.Input.Execution.Model, issued.Input.Execution.ReasoningEffort
	if model == "" {
		model = "worker-model"
	}
	if effort == "" {
		effort = "high"
	}
	path := writeHostWorkerRollout(t, home, messageChild, messageParent, messageTurn, model, effort)
	recordedHostWorker(t, f, ref, "", messageChild, home)
	directory, err := f.ClaimHostWorker(ref, "", messageChild, home, "")
	if err != nil {
		t.Fatal(err)
	}
	return f, ref, directory, path
}

func TestHostWorkerCompletedOperationRetainsResultWhenMessageIndexFails(t *testing.T) {
	requireEndToEnd(t)
	for _, operation := range []string{"acknowledge", "create", "submit"} {
		for _, boundary := range []string{"interrupted", "completed", "abort", "terminal"} {
			t.Run(operation+"/"+boundary, func(t *testing.T) {
				var f *Facade
				var material WorkerMaterial
				var directory, path, home string
				if operation == "acknowledge" {
					f, material, directory, path, home = messageHostWorker(t)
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
				page := callHostMessage(t, directory, map[string]any{"action": "message", "entry": 1})
				arguments := any(map[string]any{"action": "message", "read": page["read"]})
				method, completed, indexCall := "workspace", "delivered", 2
				if operation == "create" {
					arguments = map[string]any{"action": "create", "name": "helper.go", "content": "package main\r\n"}
					completed, indexCall = "written", 1
				} else if operation == "submit" {
					arguments = worker.Development{Summary: "The original operation completed", Completion: &worker.Completion{DoD: []string{"Original work is ready"}, Handoff: "Keep the original completed operation", Requirements: []string{"Original command"}}}
					method, completed, indexCall = "submit", "submitted", 1
				}
				raw, err := json.Marshal(arguments)
				if err != nil {
					t.Fatal(err)
				}
				services := messageServices()
				indexReady, continueIndex := make(chan struct{}), make(chan struct{})
				calls := 0
				services.Messages = func(directory, identity string, entry int) ([]protocol.TaskMessage, error) {
					calls++
					if calls == indexCall {
						close(indexReady)
						<-continueIndex
					}
					return NativeTaskMessages(directory, identity, entry)
				}
				var value any
				var callErr error
				done := make(chan struct{})
				go func() {
					value, callErr = harness.InvokeHostWorkerTool(directory, method, messageChild, raw, services)
					close(done)
				}()
				select {
				case <-indexReady:
				case <-time.After(10 * time.Second):
					t.Fatal("the original operation did not reach its subsequent index read")
				}
				func() {
					defer close(continueIndex)
					if boundary == "abort" {
						request, err := f.PrepareControl(ControlInput{Request: protocol.ControlAbort})
						if err != nil {
							t.Fatal(err)
						}
						_, current, err := f.SubmitUserControl(request, func(any) error { return nil })
						if err != nil {
							t.Fatal(err)
						}
						decision, err := f.PrepareControl(ControlInput{Ask: askPosition(t, current, protocol.ControlAbort), Choice: "abort", Reason: "Cancel the original fixture execution"})
						if err != nil {
							t.Fatal(err)
						}
						if _, _, err := f.SubmitUserControl(decision, func(any) error { return nil }); err != nil {
							t.Fatal(err)
						}
					} else if boundary == "terminal" {
						issued, err := readWorkerMaterial(material)
						if err != nil {
							t.Fatal(err)
						}
						ended, err := protocol.NewTaskEvent("original-task-ended", issued.Input.Pending.Task, issued.Input.Pending.AttemptID, runtime.TaskTerminal)
						if err != nil {
							t.Fatal(err)
						}
						if _, _, err := f.Submit(ended); err != nil {
							t.Fatal(err)
						}
					}
					event := "turn_aborted"
					if boundary == "completed" || boundary == "terminal" {
						event = "task_complete"
					}
					appendHostWorkerRecord(t, path, "event_msg", map[string]any{"type": event, "turn_id": messageTurn, "reason": "interrupted"})
				}()
				select {
				case <-done:
				case <-time.After(10 * time.Second):
					t.Fatal("recording the completed operation deadlocked after closure")
				}
				if callErr != nil {
					t.Fatal("an unavailable supplementary index replaced the completed operation", value, callErr)
				}
				result := value.(map[string]any)
				if result[completed] != true || result["supplementary"].(map[string]any)["error"] == nil {
					t.Fatal("the original completion or actual index failure was hidden", result)
				}
				if operation == "acknowledge" {
					snapshot, err := f.engine.Load()
					if err != nil || snapshot.State.TaskMessages[message.ID].Status != "ACCEPTED" {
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
						if _, err := harness.HostWorkerResultSource(directory); err != nil {
							t.Fatal("actual completed semantics lost its original source", err)
						}
					}
				}
				if operation == "acknowledge" && boundary == "interrupted" {
					run, err := f.Drive()
					if err != nil {
						t.Fatal(err)
					}
					candidate, err := f.PrepareControl(ControlInput{Ask: askPosition(t, run, protocol.ControlRecovery), Choice: "resume", Reason: "Continue the original interrupted child"})
					if err != nil {
						t.Fatal(err)
					}
					_, run, err = submitControlWithHost(t, f, candidate)
					if err != nil {
						t.Fatal(err)
					}
					resume := ""
					for _, intent := range run.AdapterIntents {
						if intent.Resume != nil && intent.Resume.Identity == messageChild {
							resume = intent.ActionID
						}
					}
					if resume == "" {
						t.Fatal("the original child did not receive signed continuation")
					}
					const continued = "44444444-dddd-4444-8444-444444444444"
					appendHostWorkerRecord(t, path, "event_msg", map[string]any{"type": "task_started", "turn_id": continued})
					appendHostWorkerRecord(t, path, "turn_context", map[string]any{"turn_id": continued, "model": "worker-model", "effort": "high"})
					_, _, nextDirectory, current, err := f.WorkerExecutionRequest(material, resume)
					if err != nil {
						t.Fatal(err)
					}
					recordedHostWorker(t, f, current, resume, messageChild, home)
					if _, err := f.ClaimHostWorker(current, resume, messageChild, home, ""); err != nil {
						t.Fatal(err)
					}
					before, err := f.engine.Load()
					if err != nil {
						t.Fatal(err)
					}
					repeated := callHostMessage(t, nextDirectory, map[string]any{"action": "message", "read": page["read"]})
					after, err := f.engine.Load()
					if err != nil || after.Revision != before.Revision || after.State.TaskMessages[message.ID].Status != "ACCEPTED" || repeated["delivered"] != true {
						t.Fatal("signed continuation resent or changed the original accepted delivery", repeated, err)
					}
					if supplementary := repeated["supplementary"].(map[string]any); supplementary["error"] != nil {
						t.Fatal("the original running continuation did not recover its index", supplementary)
					}
				}
			})
		}
	}
}

func TestHostWorkerOperationFailureDoesNotReadSupplementaryIndex(t *testing.T) {
	requireEndToEnd(t)
	_, _, directory, _, _ := messageHostWorker(t)
	services := messageServices()
	services.Messages = func(string, string, int) ([]protocol.TaskMessage, error) {
		t.Fatal("a failed operation fetched unrelated supplementary metadata")
		return nil, nil
	}
	value, err := harness.InvokeHostWorkerTool(directory, "workspace", messageChild, json.RawMessage(`{"action":"read","read":999}`), services)
	if err == nil || value != nil {
		t.Fatal("the original operation failure was hidden", value, err)
	}
	body, readErr := os.ReadFile(filepath.Join(directory, "native-tool-calls.jsonl"))
	if readErr != nil || !bytes.Contains(body, []byte(`"isError":true`)) || !bytes.Contains(body, []byte(err.Error())) {
		t.Fatal("the actual operation error was lost from its original receipt", string(body), err, readErr)
	}
}
