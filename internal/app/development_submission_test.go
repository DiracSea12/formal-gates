package app

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"formal-gates/internal/engine/worker"
	"formal-gates/internal/engine/workflow"
	"formal-gates/internal/harness"
)

func TestNativeDevelopmentSubmissionRejectsUnavailableCallsInSameAttempt(t *testing.T) {
	requireEndToEnd(t)
	t.Parallel()
	for _, role := range []string{"repair-plan", "completed-repair-plan", "development-commands"} {
		t.Run(role, func(t *testing.T) {
			var d *validationDriver
			var action string
			var body func(string) any
			if role != "development-commands" {
				var input workflow.ValidationInput
				d, input, action = nativeRepairReady(t, "P2")
				var points []int
				for i := range input.Repair.RequiredPoints {
					points = append(points, i+1)
				}
				body = func(command string) any {
					batch := worker.Batch{ExecutionRequirements: []string{"WORKSPACE"}, Deliverable: "Repaired command", PublicEntry: "Command arguments", NewArtifacts: []string{"repair.go"}, Interfaces: "Existing command", StateBoundary: "Command source", Risk: "Preserve valid arguments", Subtasks: []worker.Subtask{{Description: "Repair command behavior"}}, DoD: []worker.Criterion{{Description: "Original failure is corrected"}}, Requirements: points, Checks: []worker.Check{{Command: command}}, Rollback: "Restore source", Recovery: "Continue original repair", Handoff: "Repair is ready", ContextCost: "One command"}
					result := worker.Repair{GranularityReview: &worker.Granularity{Reason: "One repair capability", VerificationTier: "FINAL"}}
					if role == "completed-repair-plan" {
						batch.NewArtifacts = nil
						if err := os.WriteFile(filepath.Join(input.Workspace.Path, "repair.go"), []byte("package app\n"), 0600); err != nil {
							t.Fatal(err)
						}
						result.Summary = "Repaired command behavior"
						result.AffectedCases = []int{1}
						result.Completion = &worker.Completion{DoD: []string{"Original failure is corrected"}, Handoff: "The corrected behavior is ready"}
						for range points {
							result.Completion.Requirements = append(result.Completion.Requirements, "Original required behavior is restored")
						}
					}
					result.GranularityReview.Batches = []worker.Batch{batch}
					return result
				}
			} else {
				d = nativeMasterDriver(t)
				plan := commandPlan()
				plan.Batches[0].Checks[1].Command = ""
				plan.Batches[0].Checks[1].Goal = "Verify changed behavior"
				passPreDevelopmentReviews(t, d, plan)

				d.confirmRoute(routeDecisionForGates([]string{"quality"}))
				d.drive()
				action, _ = planBatchAction(d, "command")
				body = func(command string) any {
					return worker.DevelopmentContinuation{Summary: "Prepared the local check", RemainingWork: "Implement the command", Commands: []string{command}}
				}
			}
			ref := d.run.WorkerMaterials[action]
			operation, err := fixtureExecution(t, d.f, ref.ActionID)
			if err != nil {
				t.Fatal(err)
			}
			directory := operation.Directory
			if err := os.MkdirAll(directory, 0700); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(directory, "native-request.json"), operation.Request, 0600); err != nil {
				t.Fatal(err)
			}
			call := func(command string) (bool, string) {
				t.Helper()
				wire, err := json.Marshal(map[string]any{"jsonrpc": "2.0", "id": 1, "method": "tools/call", "params": map[string]any{"name": "submit_semantics", "arguments": body(command)}})
				if err != nil {
					t.Fatal(err)
				}
				var out, errout bytes.Buffer
				if code := harness.NativeTools(directory, bytes.NewReader(wire), &out, &errout, harness.ExecutionServices{AdmitWorkspace: testDependencies().AdmitWorkspaceExecution, EvidenceWindow: testDependencies().WorkerEvidenceWindow}); code != 0 {
					t.Fatalf("native submission: %d %s", code, &errout)
				}
				var reply struct {
					Result struct {
						IsError bool `json:"isError"`
					} `json:"result"`
				}
				if err := json.Unmarshal(out.Bytes(), &reply); err != nil {
					t.Fatal(err)
				}
				return reply.Result.IsError, out.String()
			}
			d.receipt(action)
			before := driverState(t, d)
			missing := "formal-gates-unavailable-submission-call"
			for i := 0; i < 2; i++ {
				if failed, reply := call(missing); !failed || !strings.Contains(reply, "PATH") || !strings.Contains(reply, missing) {
					t.Fatalf("unavailable command was not rejected immediately with its cause: %s", reply)
				}
			}
			evidencePath := filepath.Join(filepath.Dir(directory), "tool-facts.jsonl")
			rejected, err := os.ReadFile(evidencePath)
			if err != nil && !os.IsNotExist(err) {
				t.Fatal(err)
			}
			if bytes.Contains(rejected, []byte(`"kind":"semantics"`)) {
				t.Fatal("rejected command was published as original semantic evidence")
			}
			after := driverState(t, d)
			if !reflect.DeepEqual(before.Attempts, after.Attempts) || !reflect.DeepEqual(before.EndedAttempts(), after.EndedAttempts()) || !reflect.DeepEqual(before.PendingActions(), after.PendingActions()) {
				t.Fatal("rejected submission consumed or replaced the original attempt")
			}
			if failed, reply := call("go version"); failed {
				t.Fatalf("same invocation could not correct its command: %s", reply)
			}
			if failed, reply := call("go version"); failed {
				t.Fatalf("reopened tool did not retain the corrected original submission: %s", reply)
			}
			evidence, err := os.ReadFile(evidencePath)
			if err != nil {
				t.Fatal(err)
			}
			count := 0
			for _, line := range bytes.Split(bytes.TrimSpace(evidence), []byte("\n")) {
				var fact struct {
					Kind    string `json:"kind"`
					Content []byte `json:"content"`
				}
				if err := json.Unmarshal(line, &fact); err != nil {
					t.Fatal(err)
				}
				if fact.Kind == "semantics" {
					count++
					if !bytes.Contains(fact.Content, []byte("go version")) || bytes.Contains(fact.Content, []byte(missing)) {
						t.Fatalf("published semantics did not retain the corrected command: %s", fact.Content)
					}
				}
			}
			if count != 1 {
				t.Fatalf("corrected invocation published %d original submissions", count)
			}
		})
	}
}
