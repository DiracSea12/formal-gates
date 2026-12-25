package app

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"formal-gates/internal/engine/definition"
	"formal-gates/internal/engine/review"
	"formal-gates/internal/engine/testkit"
	"formal-gates/internal/engine/workflow"
	"formal-gates/internal/harness"
	"formal-gates/internal/harness/workertest"
	"formal-gates/internal/host"
)

// submittingWorker is one issued execution whose worker submits while it runs.
type submittingWorker struct {
	f         *Application
	directory string
	submit    func(body string) (reason string)
}

// toolServerWorker submits through the tool server that a managed worker starts.
func toolServerWorker(t *testing.T, f *Application, operation workflow.ExecutionOperation) submittingWorker {
	t.Helper()
	services := harness.ExecutionServices{AdmitWorkspace: f.dependencies.AdmitWorkspaceExecution, EvidenceWindow: f.dependencies.WorkerEvidenceWindow}
	return submittingWorker{f, operation.Directory, func(body string) string {
		t.Helper()
		call := `{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"submit_semantics","arguments":` + body + `}}` + "\n"
		var out, diagnostics bytes.Buffer
		if code := harness.NativeTools(operation.Directory, strings.NewReader(call), &out, &diagnostics, services); code != 0 {
			t.Fatal("tool server failed", diagnostics.String())
		}
		var reply struct {
			Result struct {
				IsError bool `json:"isError"`
				Content []struct {
					Text string `json:"text"`
				} `json:"content"`
			} `json:"result"`
		}
		if err := json.Unmarshal(out.Bytes(), &reply); err != nil || len(reply.Result.Content) != 1 {
			t.Fatal("unreadable submission reply", out.String(), err)
		}
		if !reply.Result.IsError {
			return ""
		}
		return reply.Result.Content[0].Text
	}}
}

// subagentWorker submits through the connection a subagent shares with its controller.
func subagentWorker(t *testing.T, f *Application, operation workflow.ExecutionOperation, session string) submittingWorker {
	return submittingWorker{f, operation.Directory, func(body string) string {
		if _, err := workertest.Tool(operation.Directory, "submit", session, json.RawMessage(body), hostWorkerServices(f)); err != nil {
			return err.Error()
		}
		return ""
	}}
}

// submissions reads what the worker's executions of this duty have published.
func (w submittingWorker) submissions(t *testing.T) (bodies [][]byte) {
	t.Helper()
	journal, err := os.ReadFile(filepath.Join(filepath.Dir(w.directory), "tool-facts.jsonl"))
	if err != nil && !os.IsNotExist(err) {
		t.Fatal(err)
	}
	for line := range bytes.Lines(journal) {
		var fact struct {
			Kind    string `json:"kind"`
			Content []byte `json:"content"`
		}
		if err := json.Unmarshal(line, &fact); err != nil {
			t.Fatal(err)
		}
		if fact.Kind == "semantics" {
			bodies = append(bodies, fact.Content)
		}
	}
	return bodies
}

// rejected submits a defect and requires its reasons to return to the running
// worker, with nothing published and no byte of the run state changed.
func (w submittingWorker) rejected(t *testing.T, body string, reasons ...string) {
	t.Helper()
	path := filepath.Join(w.f.root, EngineNamespace, w.f.runID, "state.json")
	state, published := readWorkerFile(t, path), len(w.submissions(t))
	reply := w.submit(body)
	for _, reason := range reasons {
		if !strings.Contains(reply, reason) {
			t.Fatalf("submission reply %q does not state %q", reply, reason)
		}
	}
	if count := len(w.submissions(t)); count != published {
		t.Fatalf("a rejected submission was published: %d, then %d", published, count)
	}
	if !bytes.Equal(state, readWorkerFile(t, path)) {
		t.Fatal("checking a submission changed the run state")
	}
}

func (w submittingWorker) accepted(t *testing.T, body string) {
	t.Helper()
	published := len(w.submissions(t))
	if reason := w.submit(body); reason != "" {
		t.Fatal("corrected submission was rejected", reason)
	}
	if count := len(w.submissions(t)); count != published+1 {
		t.Fatalf("an accepted submission was not published once: %d, then %d", published, count)
	}
}

const (
	successCase = `"scenario":"SUCCESS","publicEntry":"app run","preconditions":"clean project","steps":"run with valid input","oracle":"exits zero","operations":[{"kind":"ARGV","argv":["git","--version"]}]`
	failureCase = `"scenario":"FAILURE","publicEntry":"app run","preconditions":"clean project","steps":"run with invalid input","oracle":"exits two","operations":[{"kind":"ARGV","argv":["git","--version"]}]`
)

// designInOneTurnEach follows a designer that numbers a new case, saves progress
// with an uncovered point, and then completes the design.
func designInOneTurnEach(t *testing.T, d *validationDriver, issued func() (worker submittingWorker, finish func())) {
	t.Helper()
	worker, finish := issued()
	worker.rejected(t, `{"checkpoint":true,"cases":[{"case":1,`+successCase+`}],"coverage":[[1],[]]}`, "cases 第 1 项（原编号 1）", "新增时省略 case")
	worker.accepted(t, `{"checkpoint":true,"cases":[{`+successCase+`}],"coverage":[[1],[]]}`)
	finish()
	worker, finish = issued()
	worker.rejected(t, `{"cases":[{"case":2,`+failureCase+`}],"coverage":[[1,2],[1,2]]}`, "cases 第 1 项（原编号 2）", "超出可选范围 1–1", "新增时省略 case")
	worker.rejected(t, `{"cases":[{`+failureCase+`}],"coverage":[[1,2],[1]]}`, "第 2 个验收点", "FAILURE、MISUSE 或 BOUNDARY")
	worker.accepted(t, `{"cases":[{`+failureCase+`}],"coverage":[[1,2],[1,2]]}`)
	finish()
	if _, review := d.action(definition.HandlerQAReview); len(review.Manifest.Cases) != 2 {
		t.Fatal("the completed design did not reach its review", review.Manifest.Cases)
	}
}

func TestToolServerReturnsDesignDefectsToTheRunningWorker(t *testing.T) {
	t.Parallel()
	d := configuredValidationDriver(t, relationInventory(), "blackbox")
	action, _ := d.action(definition.HandlerQADesign)
	designInOneTurnEach(t, d, func() (submittingWorker, func()) {
		d.receipt(action)
		operation, err := fixtureExecution(t, d.f, action)
		if err != nil {
			t.Fatal(err)
		}
		worker := toolServerWorker(t, d.f, operation)
		return worker, func() {
			bodies := worker.submissions(t)
			submitQAAnswer(t, d, action, bodies[len(bodies)-1])
			d.reopen()
		}
	})
}

func TestClaudeSubagentReturnsDesignDefectsToTheRunningWorker(t *testing.T) {
	requireEndToEnd(t)
	root, home := t.TempDir(), t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	testkit.ConfigureNativePaths(t, root, host.Claude)
	d := plannedValidationDriverAtVCS(t, root, host.Claude, nil, snapshotRepoCommits(t, root)[0], relationInventory(), commandPlan(), "blackbox")
	action, _ := d.action(definition.HandlerQADesign)
	bindHostWorkerDependencies(d.f)
	turns := []string{"first-turn", "second-turn"}
	designInOneTurnEach(t, d, func() (submittingWorker, func()) {
		turn := turns[0]
		turns = turns[1:]
		operation, err := fixtureExecution(t, d.f, action, controlledBy(t, d.f, Session{Provider: host.Claude, Parent: driverState(t, d).OwnerSession, ReceiveOperations: func() bool { return true }, NativeStart: func() bool { return true }}))
		if err != nil {
			t.Fatal(err)
		}
		reference := claudeWorkerSource(t, operation, "design-child", turn)
		admitNativeChild(t, d.f, operation, claudeNativeFact(t, operation, reference, workflow.ExecutionRunning, "", "running"))
		return subagentWorker(t, d.f, operation, reference.Session), func() {
			claudeNativeCompletion(t, reference)
			admitNativeChild(t, d.f, operation, claudeNativeFact(t, operation, reference, workflow.ExecutionEnded, workflow.ExecutionCompleted, "completed"))
			d.reopen()
		}
	})
}

// correction is a defect one role submits and the change that makes it valid.
type correction struct {
	d                          *validationDriver
	action                     string
	defective, reason, revised string
	// prepare does the work in the issued directory that the defect left out.
	prepare func(directory string)
}

func TestEveryRoleCorrectsItsSubmissionBeforeFinishing(t *testing.T) {
	plan := func(checks string) string {
		return `{"findings":[],"granularityReview":{"reason":"One command contract","verificationTier":"FINAL","batches":[{"subtasks":[{"description":"Implement the command"}],"deliverable":"Command input contract","publicEntry":"app run","newArtifacts":["app.go"],"interfaces":"Command arguments","stateBoundary":"No persistent state","risk":"Invalid input must be rejected","dod":[{"description":"Inputs satisfy their outcomes"}],"requirements":[1],"checks":[` + checks + `],"executionRequirements":["NATIVE_COMMAND"],"rollback":"Restore the source","recovery":"Run the command again","handoff":"The command is ready","contextCost":"One command"}]}}`
	}
	for name, issue := range map[string]func(*testing.T) correction{
		"readiness": func(t *testing.T) correction {
			d := nativeMasterDriver(t)
			passPreDevelopmentReviews(t, d, nil, review.ProductReview)
			c := correction{d: d, reason: "verification contract is missing FULL_BUILD",
				defective: plan(`{"purpose":"FULL_TESTS","goal":"Run the project tests"}`),
				revised:   plan(`{"purpose":"FULL_BUILD","goal":"Build the project"},{"purpose":"FULL_TESTS","goal":"Run the project tests"}`)}
			for id, pending := range d.run.PendingActions {
				if pending.ReviewSeries == review.StartReadiness {
					c.action = id
				}
			}
			return c
		},
		"development": func(t *testing.T) correction {
			d := nativeMasterDriver(t)
			passPreDevelopmentReviews(t, d, commandPlan())
			d.confirmRoute(routeDecisionForGates([]string{"quality"}))
			d.drive()
			action, input := d.action(definition.HandlerDevelopmentBatch)
			completed := `{"summary":"Implemented the command","completion":{"dod":["Inputs follow the contract"],"handoff":"The command is ready","requirements":["Inputs are checked"]}}`
			return correction{d, action, completed, "requires file changes", completed, func(string) { writeIssuedSource(t, input) }}
		},
		"repair": func(t *testing.T) correction {
			d, input, action := nativeRepairReady(t, "P2")
			repaired := `{"summary":"Repaired the command","affectedCases":[1],"requirements":["Inputs are checked"]}`
			return correction{d, action, repaired, "requires declared paths", repaired, func(string) { writeIssuedSource(t, input) }}
		},
		"design": func(t *testing.T) correction {
			d := newValidationDriver(t, "blackbox")
			action, _ := d.action(definition.HandlerQADesign)
			design := `{"cases":[{` + successCase + `},{` + failureCase + `}],"coverage":`
			return correction{d, action, design + `[]}`, "coverage 须按签发顺序逐项给出，应有 1 项，现有 0 项", design + `[[1,2]]}`, nil}
		},
		"execution": func(t *testing.T) correction {
			d := newValidationDriver(t, "blackbox")
			_, design := d.action(definition.HandlerQADesign)
			manifest := simpleManifest(design)
			for i := range manifest.Cases {
				manifest.Cases[i].Operations = nil
			}
			d.reviewReadyWithManifest(manifest)
			action, _ := d.action(definition.HandlerQAExecution)
			return correction{d, action, `{"commands":[{"case":1,"operations":[{"kind":"ARGV","argv":["git","--version"]},{"kind":"SHELL","command":"formal-gates-unavailable-qa-command argument"}]}]}`,
				`verification executable "formal-gates-unavailable-qa-command" is unavailable on PATH`, `{"commands":[{"case":1,"operations":[{"kind":"ARGV","argv":["git","--version"]},{"kind":"SHELL","command":"git --version"}]}]}`, nil}
		},
		"gate": func(t *testing.T) correction {
			d := newValidationDriver(t, "blackbox", "quality")
			d.reviewReady()
			action, _ := d.gateAction("quality")
			report := func(locations string) string {
				return `{"findings":[{"title":"Bad input accepted","severity":"P1","severityRationale":"The documented rejection never happens","requirement":"AC-001","normalPath":"app run malformed-input","actualError":"The command exits zero","deferralImpact":"Users keep malformed results","suggestedChange":"Reject malformed input","message":"The command accepts malformed input"` + locations + `}],"requirements":[{"status":"FAIL","evidence":"The command exits zero","findings":[1]}]}`
			}
			return correction{d, action, report(""), "还缺 locations", report(`,"locations":[{"read":1,"line":1}]`), func(directory string) {
				callNativeWorkspace(t, d.f, directory, map[string]any{"action": "requirement", "from": 1, "to": 1})
			}}
		},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			c := issue(t)
			c.d.receipt(c.action)
			operation, err := fixtureExecution(t, c.d.f, c.action)
			if err != nil {
				t.Fatal(err)
			}
			worker := toolServerWorker(t, c.d.f, operation)
			worker.rejected(t, c.defective, c.reason)
			if c.prepare != nil {
				c.prepare(operation.Directory)
			}
			worker.accepted(t, c.revised)
		})
	}
}

func writeIssuedSource(t *testing.T, input workflow.ValidationInput) {
	t.Helper()
	if err := os.WriteFile(filepath.Join(input.Workspace.Path, "input.go"), []byte("package main\n"), 0600); err != nil {
		t.Fatal(err)
	}
}
