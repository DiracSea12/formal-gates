package harness

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"sync"
	"testing"

	"formal-gates/internal/engine/definition"
	"formal-gates/internal/engine/plan"
	"formal-gates/internal/engine/worker"
	"formal-gates/internal/engine/workflow"
	"formal-gates/internal/host"
	"formal-gates/internal/jsondoc"
	"formal-gates/internal/mcp"
)

func semanticAdmissionInput(handler string) workflow.WorkerInput {
	return workflow.WorkerInput{InputCodec: workflow.WorkerInputCodec, OutputCodec: worker.OutputCodec, Handler: handler, RunID: "run", Provider: "codex", Pending: workflow.PendingAction{ActionID: "original-action", AttemptID: "original-attempt"},
		Validation: &workflow.ValidationInput{Development: &workflow.DevelopmentInput{Batch: plan.DevelopmentBatch{ID: "command", DoD: []plan.DevelopmentCriterion{{ID: "behavior", Description: "The command implements the confirmed behavior"}}}}, Repair: &workflow.RepairInput{}}}
}
func semanticAdmissionCall(t *testing.T, directory, raw string) any {
	t.Helper()
	var args any
	if err := json.Unmarshal([]byte(raw), &args); err != nil {
		t.Fatal(err)
	}
	reply := nativeSchemaSemanticRequest(t, directory, args)
	data, _ := json.Marshal(reply)
	t.Logf("PUBLIC_SUBMIT body=%s reply=%s", raw, data)
	return reply
}
func semanticAdmissionFacts(t *testing.T, directory string) []nativeToolFact {
	t.Helper()
	tools, err := newNativeWorkspaceTools(directory, ExecutionServices{})
	if err != nil {
		t.Fatal(err)
	}
	return tools.facts
}
func TestNativeSemanticSubmissionRejectsIncompleteEvidence(t *testing.T) {
	for _, provider := range []string{"codex", "claude", "dsh", "cursor", "devin", "workbuddy", "zcode"} {
		t.Run(provider, func(t *testing.T) {
			input := semanticAdmissionInput("engine.development.batch.v6")
			directory := nativeSchemaToolFixture(t, "", provider, input)
			incomplete := `{"summary":"Prepared implementation; not submitting a completion candidate"}`
			corrected := `{"summary":"Implemented the command","completion":{"dod":["The public command returned its required output"],"handoff":"Ready for the program's approved checks"}}`
			for range 2 {
				reply := semanticAdmissionCall(t, directory, incomplete)
				if jsondoc.Get(reply, "isError") != true || jsondoc.Get(jsondoc.Get(reply, "structuredContent"), "requirementRejected") != true {
					t.Errorf("original role must reject incomplete evidence: %v", reply)
				}
			}
			facts := semanticAdmissionFacts(t, directory)
			for _, fact := range facts {
				if fact.Kind == "semantics" {
					t.Errorf("rejected incomplete body published as immutable fact: %s", fact.Content)
				}
			}
			if _, err := worker.DecodeResultWithFacts(input, "incomplete", []byte(incomplete), "original-incomplete-source", []string{}, nil); err == nil {
				t.Fatal("result decoder accepted evidence rejected by the submission contract")
			}
			for range 2 {
				reply := semanticAdmissionCall(t, directory, corrected)
				if jsondoc.Get(reply, "isError") != false {
					t.Error("same original invocation must allow correcting rejected semantics")
				}
			}
			final := semanticAdmissionFacts(t, directory)
			count := 0
			for _, fact := range final {
				if fact.Kind == "semantics" {
					count++
					if provider == "zcode" && fact.TurnID != zcodeSchemaTurnID(directory) {
						t.Errorf("corrected evidence lost its original ZCode turn: %s", fact.TurnID)
					}
					if !bytes.Contains(fact.Content, []byte(`"completion"`)) {
						t.Errorf("immutable evidence retained incomplete body: %s", fact.Content)
					}
				}
			}
			if count != 1 {
				t.Errorf("want one accepted complete fact, got %d", count)
			}
		})
	}
}
func semanticAdmissionHost(t *testing.T, turn string) ExecutionServices {
	t.Helper()
	body := creationIdentity(creationChild, creationRoot, "/root/worker") +
		creationRecord("event_msg", map[string]string{"type": "task_started", "turn_id": turn}) +
		creationRecord("turn_context", map[string]string{"turn_id": turn, "model": "worker-model", "effort": "high"})
	transcript := creationRollout(t, t.TempDir(), creationChild, body)
	services := referenceServices(host.Invocation{Provider: host.Codex, Session: creationChild, Parent: creationRoot, Transcript: transcript, Turn: turn, AgentPath: "/root/worker"})
	services.AdmitWorkspace = nativeToolAdmission
	return services
}

func TestCaseReviewCorrectsIncompleteDecisionsBeforePublication(t *testing.T) {
	const corrected = `{
		"sourceDecisions":[{"entry":1,"status":"FAIL","reason":"Missing invalid-input evidence","basis":"Report the missing field","evidence":"An input without the field can exit silently","deferralImpact":"Users cannot tell what to correct","suggestedChange":"Add a check of the reported field"}],
		"pointDecisions":[{"entry":1,"status":"FAIL","reason":"The rejection message is untested","basis":"Report the missing field","evidence":"A message naming another field still passes","deferralImpact":"A wrong diagnostic could ship","suggestedChange":"Compare the message with the missing field"}],
		"caseDecisions":[{"entry":1,"status":"FAIL","reason":"Only exit code is checked","basis":"Report the missing field","evidence":"Case 1 accepts exit 1 with empty stderr","deferralImpact":"A crash could pass","suggestedChange":"Check stderr for the documented diagnostic"}],
		"sharedStepDecisions":[{"entry":1,"status":"PASS","reason":"The setup omits the required field","evidence":"A failed fixture write stops the preparation"}]
	}`
	type defect struct {
		list, field string
		value       any // nil omits the field.
	}
	defects := []defect{
		{"sourceDecisions", "status", nil},
		{"caseDecisions", "status", "PENDING"},
		{"sourceDecisions", "reason", " "},
		{"caseDecisions", "suggestedChange", ""},
	}
	for _, list := range []string{"sourceDecisions", "pointDecisions", "caseDecisions"} {
		for _, field := range []string{"basis", "evidence", "deferralImpact", "suggestedChange"} {
			defects = append(defects, defect{list, field, nil})
		}
	}
	for _, provider := range []string{"codex", "claude", "dsh", "cursor", "devin", "workbuddy", "zcode", "host"} {
		t.Run(provider, func(t *testing.T) {
			input := nativeSchemaRoleInputs()[definition.HandlerQAReview]
			input.Validation.Manifest.Cases[0].Oracle = "Exit code is 1"
			input.Validation.Manifest.Points[0].ObservableBehavior = "Report the missing field"
			var services ExecutionServices
			if provider == "host" {
				services = semanticAdmissionHost(t, "review-turn")
				input.Provider = host.Codex
			} else {
				input.Provider = provider
			}
			directory := nativeSchemaToolFixture(t, "", input.Provider, input)
			submit := func(raw string, rejected bool) string {
				t.Helper()
				if provider == "host" {
					reply, err := InvokeHostWorkerTool(directory, "submit", creationChild, json.RawMessage(raw), services)
					fault, _ := reply.(mcp.SemanticContractRejection)
					if (err != nil) != rejected || fault.RequirementRejected != rejected {
						t.Fatalf("unexpected host submission: %v %v", reply, err)
					}
					return fmt.Sprint(err)
				}
				reply := semanticAdmissionCall(t, directory, raw)
				if jsondoc.Get(reply, "isError") != rejected || (jsondoc.Get(jsondoc.Get(reply, "structuredContent"), "requirementRejected") == true) != rejected {
					t.Fatalf("unexpected semantic submission: %v", reply)
				}
				return jsondoc.Text(jsondoc.Get(jsondoc.List(jsondoc.Get(reply, "content"))[0], "text"))
			}
			for _, item := range defects {
				var review map[string][]map[string]any
				if err := json.Unmarshal([]byte(corrected), &review); err != nil {
					t.Fatal(err)
				}
				if item.value == nil {
					delete(review[item.list][0], item.field)
				} else {
					review[item.list][0][item.field] = item.value
				}
				// The rejection lists its defects one per line, before the filling requirements.
				only := regexp.MustCompile(`^[^\n]*\n` + item.list + ` 第 1 项(（原编号 1）)?(\.|：)` + item.field + `\b[^\n]*(\n填写要求：|\n` + worker.KeptReviewNotice + `$)`)
				if text := submit(string(mustJSON(t, review)), true); !only.MatchString(text) {
					t.Errorf("%s.%s=%v must be the only reported defect: %s", item.list, item.field, item.value, text)
				}
			}
			results := func() []nativeToolFact {
				return slices.DeleteFunc(semanticAdmissionFacts(t, directory), func(fact nativeToolFact) bool { return fact.Kind == "review" })
			}
			if len(results()) != 0 {
				t.Fatal("a rejected review wrote an immutable result")
			}
			submit(corrected, false)
			submit(corrected, false)
			facts := results()
			if len(facts) != 1 || facts[0].Kind != "semantics" || !bytes.Equal(facts[0].Content, mustJSON(t, decodeTestJSON(t, corrected))) {
				t.Fatalf("correction did not preserve the single original failed review: %+v", facts)
			}
		})
	}
}

func TestNativeSemanticSubmissionPreservesExplicitContinuation(t *testing.T) {
	for _, handler := range []string{"engine.development.batch.v6", "engine.repair.v7"} {
		t.Run(handler, func(t *testing.T) {
			input := semanticAdmissionInput(handler)
			directory := nativeSchemaToolFixture(t, "", "codex", input)
			partial := `{"summary":"Mapped the existing command behavior","remainingWork":"Implement the confirmed output"}`
			for range 2 {
				if jsondoc.Get(semanticAdmissionCall(t, directory, partial), "isError") != false {
					t.Fatal("valid continuation rejected")
				}
			}
			facts := semanticAdmissionFacts(t, directory)
			if len(facts) != 1 {
				t.Fatalf("identical replay must retain one fact: %d", len(facts))
			}
			event, err := worker.DecodeResultWithFacts(input, "progress", []byte(partial), "original-progress-source", []string{}, nil)
			if err != nil {
				t.Fatal(err)
			}
			if event.Result.Validation.Status != "CONTINUE" || event.Result.Validation.Development.Completion != nil || event.Result.Validation.Development.RemainingWork == "" {
				t.Fatalf("invalid continue event: %+v", event)
			}
			prior := &workflow.WorkerResult{WorkerResultPayload: workflow.WorkerResultPayload{Validation: event.Result.Validation}, Digest: "original-progress-source"}
			if handler == "engine.development.batch.v6" {
				input.Validation.Development.Result = prior
			} else {
				input.Validation.Repair.Result = prior
			}
			continued := nativeSchemaToolFixture(t, filepath.Join(filepath.Dir(directory), "successor"), "codex", input)
			final := `{"summary":"Implemented the confirmed command","completion":{"dod":["Public command produced the confirmed output"],"handoff":"Ready for the program's approved checks"}}`
			for range 2 {
				if jsondoc.Get(semanticAdmissionCall(t, continued, final), "isError") != false {
					t.Fatal("successor completion rejected")
				}
			}
			complete, err := worker.DecodeResultWithFacts(input, "complete", []byte(final), "original-complete-source", []string{}, nil)
			if err != nil {
				t.Fatal(err)
			}
			if complete.Result.Validation.Status != "PASS" || complete.Result.SourceResult != prior.Digest || complete.Result.Validation.Development.Completion == nil || complete.Result.Validation.Development.RemainingWork != "" {
				t.Fatalf("completed successor lost original source: %+v", complete)
			}
			recovered := semanticAdmissionFacts(t, continued)
			if len(recovered) != 2 || recovered[0].SourceResult != "" || recovered[1].SourceResult != prior.Digest {
				t.Fatalf("recovery lost immutable progress/completion chain: %+v", recovered)
			}
			before, _ := os.ReadFile(filepath.Join(filepath.Dir(directory), "tool-facts.jsonl"))
			stored, err := submittedSemantics(continued, ExecutionServices{})
			if err != nil {
				t.Fatal(err)
			}
			after, _ := os.ReadFile(filepath.Join(filepath.Dir(directory), "tool-facts.jsonl"))
			if !bytes.Equal(before, after) || !bytes.Contains(stored, []byte(`"completion"`)) {
				t.Fatal("terminal reread changed the evidence")
			}
			t.Logf("VALID_CHAIN progress=CONTINUE successor=PASS source=%s facts=%d", complete.Result.SourceResult, len(recovered))
		})
	}
}
func TestNativeSemanticSubmissionRejectsMalformedEvidence(t *testing.T) {
	for _, raw := range []string{
		`{}`,
		`{"summary":"done","completion":null}`,
		`{"summary":"done","completion":{"dod":[],"handoff":"ready"}}`,
		`{"summary":"done","completion":{"dod":[""],"handoff":"ready"}}`,
		`{"summary":"done","completion":{"dod":["actual behavior"],"handoff":""}}`,
		`{"summary":"  ","completion":{"dod":["actual behavior"],"handoff":"ready"}}`,
	} {
		t.Run(raw, func(t *testing.T) {
			input := semanticAdmissionInput("engine.development.batch.v6")
			directory := nativeSchemaToolFixture(t, "", "codex", input)
			reply := semanticAdmissionCall(t, directory, raw)
			if jsondoc.Get(reply, "isError") != true {
				t.Error("malformed completion must reject before immutable publication")
			}
			for _, fact := range semanticAdmissionFacts(t, directory) {
				if fact.Kind == "semantics" {
					t.Errorf("invalid completion published: %s", fact.Content)
				}
			}
		})
	}
}

func TestNativeSemanticSubmissionParallelInstancesRetainOnlyValidEvidence(t *testing.T) {
	input := semanticAdmissionInput("engine.development.batch.v6")
	directory := nativeSchemaToolFixture(t, "", "codex", input)
	var window sync.Mutex
	admit := func(directory string, request map[string]any) (worker.WorkspaceAccess, error) {
		if _, err := nativeToolAdmission(directory, request); err != nil {
			return worker.WorkspaceAccess{}, err
		}
		window.Lock()
		return worker.WorkspaceAccess{Release: window.Unlock, CheckSubmission: checkFixtureSubmission}, nil
	}
	first, err := newNativeWorkspaceTools(directory, ExecutionServices{AdmitWorkspace: admit})
	if err != nil {
		t.Fatal(err)
	}
	second, err := newNativeWorkspaceTools(directory, ExecutionServices{AdmitWorkspace: admit})
	if err != nil {
		t.Fatal(err)
	}
	invalid := json.RawMessage(`{"summary":"Prepared the public command"}`)
	valid := json.RawMessage(`{"summary":"Implemented the public command","completion":{"dod":["The command produced its required output"],"handoff":"Ready for approved checks"}}`)
	results := make(chan error, 2)
	go func() {
		_, err := first.invoke(nativeSemanticTool, invalid)
		if err == nil {
			results <- errors.New("invalid parallel submission was accepted")
			return
		}
		_, err = first.invoke(nativeSemanticTool, valid)
		results <- err
	}()
	go func() {
		_, err := second.invoke(nativeSemanticTool, valid)
		results <- err
	}()
	for range 2 {
		if err := <-results; err != nil {
			t.Fatal("invalid parallel submission locked a correct original submission", err)
		}
	}
	facts := semanticAdmissionFacts(t, directory)
	if len(facts) != 1 || facts[0].Kind != "semantics" || bytes.Contains(facts[0].Content, []byte("Prepared")) {
		t.Fatalf("parallel instances retained invalid or duplicate evidence: %+v", facts)
	}
}

func TestHostWorkerGateCorrectsManagedToolRefusalBeforePublication(t *testing.T) {
	const denied = `{"interruptionReason":"exec_command: PreToolUse hook blocked a native tool","blockingFact":"HOST_PERMISSION_DENIED"}`
	submit := func(directory string, body string, services ExecutionServices) (any, error) {
		return InvokeHostWorkerTool(directory, "submit", creationChild, json.RawMessage(body), services)
	}
	fixture := func(t *testing.T) (string, ExecutionServices) {
		input := semanticAdmissionInput(definition.HandlerGate)
		input.Validation = &workflow.ValidationInput{Gate: &workflow.GateInput{Gate: "implementation-quality-gate"}}
		return nativeSchemaToolFixture(t, "", host.Codex, input), semanticAdmissionHost(t, "gate-turn")
	}
	t.Run("report right after the refusal is corrected in the original duty", func(t *testing.T) {
		directory, services := fixture(t)
		if err := worker.RecordManagedToolRefusal(directory); err != nil {
			t.Fatal(err)
		}
		value, err := submit(directory, denied, services)
		rejection, ok := value.(mcp.SemanticContractRejection)
		if err == nil || !ok || !rejection.RequirementRejected || !strings.Contains(err.Error(), "action=context") {
			t.Fatalf("managed tool refusal was not correctable: %v %v", value, err)
		}
		if facts := semanticAdmissionFacts(t, directory); len(facts) != 0 {
			t.Fatalf("misreported host interruption published immutable evidence: %+v", facts)
		}
		corrected := json.RawMessage(`{"findings":[]}`)
		if _, err := submit(directory, string(corrected), services); err != nil {
			t.Fatal(err)
		}
		facts := semanticAdmissionFacts(t, directory)
		if len(facts) != 1 || facts[0].Kind != "semantics" || !bytes.Equal(facts[0].Content, corrected) {
			t.Fatalf("the original duty must retain only its corrected result: %+v", facts)
		}
	})
	t.Run("repeated reports without a worker call are each corrected in the original duty", func(t *testing.T) {
		directory, services := fixture(t)
		if err := worker.RecordManagedToolRefusal(directory); err != nil {
			t.Fatal(err)
		}
		for range 2 {
			if _, err := submit(directory, denied, services); err == nil {
				t.Fatal("a report repeated before any worker call was published as a host refusal")
			}
		}
		if facts := semanticAdmissionFacts(t, directory); len(facts) != 0 {
			t.Fatalf("a misreported refusal published immutable evidence: %+v", facts)
		}
	})
	t.Run("report after a later worker call is a host refusal", func(t *testing.T) {
		directory, services := fixture(t)
		if err := worker.RecordManagedToolRefusal(directory); err != nil {
			t.Fatal(err)
		}
		if _, err := InvokeHostWorkerTool(directory, "workspace", creationChild, json.RawMessage(`{"action":"context"}`), services); err != nil {
			t.Fatal(err)
		}
		if _, err := submit(directory, denied, services); err != nil {
			t.Fatal(err)
		}
	})
	t.Run("report without a refusal is a host refusal", func(t *testing.T) {
		directory, services := fixture(t)
		if _, err := submit(directory, denied, services); err != nil {
			t.Fatal(err)
		}
	})
}
