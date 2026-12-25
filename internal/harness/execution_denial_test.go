package harness

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"testing"

	"formal-gates/internal/engine/definition"
	"formal-gates/internal/engine/workflow"
	"formal-gates/internal/host"
)

func TestNativeCallbackWaitsForItsOriginalObservation(t *testing.T) {
	for _, provider := range []string{host.Claude, host.DeepSeek} {
		t.Run(provider, func(t *testing.T) {
			op := fixtureOperation(t.TempDir())
			op.Provider, op.Parent = provider, "original-parent"
			caller := host.Call{Provider: provider, Session: op.Parent}
			if _, err := VerifyExecutionObservation(op, workflow.ExecutionObservation{}, caller, ExecutionServices{}); !errors.Is(err, host.ErrInvocationPending) {
				t.Fatal("an unformed observation must remain normally pending", err)
			}
			if _, err := VerifyExecutionObservation(op, workflow.ExecutionObservation{}, host.Call{Provider: provider, Session: "another-parent"}, ExecutionServices{}); err == nil || errors.Is(err, host.ErrInvocationPending) {
				t.Fatal("pending bypassed the original caller", err)
			}
			claimed := workflow.ExecutionObservation{Kind: workflow.ExecutionRunning}
			if _, err := VerifyExecutionObservation(op, claimed, caller, ExecutionServices{}); err == nil || errors.Is(err, host.ErrInvocationPending) {
				t.Fatal("a claimed observation without its source became pending", err)
			}
			files, err := os.ReadDir(op.Directory)
			if err != nil || len(files) != 0 {
				t.Fatal("pending wrote native evidence", files, err)
			}
		})
	}
}

func TestClaudeCreationAndControlDoNotRequireAModelRequest(t *testing.T) {
	op := fixtureOperation(t.TempDir())
	op.Provider, op.Parent, op.Locator = host.Claude, "original-parent", "original-child"
	op.Choice.Model, op.Choice.ReasoningEffort = "opus", "max"
	ref := host.Invocation{Provider: host.Claude, Parent: op.Parent, Session: op.Locator, AgentType: "formal-gates:" + op.Locator,
		Transcript: filepath.Join(op.Directory, "original-child.jsonl"), UsageTranscript: filepath.Join(op.Directory, "native-events.jsonl")}
	for _, kind := range []workflow.ExecutionObservationKind{workflow.ExecutionStarted, workflow.ExecutionMessageAccepted, workflow.ExecutionStopAccepted} {
		t.Run(string(kind), func(t *testing.T) {
			fact := workflow.ExecutionObservation{Ref: op.Ref, RequestDigest: op.RequestDigest, Kind: kind,
				Reference: workflow.NativeHandle{Provider: host.Claude, Payload: mustJSON(t, ref)}, Source: op.Directory + "/native-observation-" + string(kind) + ".json"}
			native := map[string]any{"session": op.Parent, "agent": map[string]any{"id": ref.Session, "type": ref.AgentType, "status": "running", "spawnedBy": "formal-gates"}}
			switch kind {
			case workflow.ExecutionMessageAccepted:
				op.Kind, op.MessageID, op.Message = workflow.ExecutionSend, "original-message", "original text"
				fact.MessageID = op.MessageID
				native["request"] = map[string]any{"to": map[string]string{"agentId": ref.Session}, "text": op.Message}
				native["result"] = map[string]bool{"isDelivered": true}
			case workflow.ExecutionStopAccepted:
				op.Kind, op.ControlRequestID, op.StopDelivery = workflow.ExecutionStop, "original-stop", 7
				fact.ControlRequestID, fact.StopDelivery = op.ControlRequestID, op.StopDelivery
				fact.Source = op.Directory + "/native-observation-stop-7.json"
				native["request"] = map[string]any{"tool": "TaskStop", "task_id": ref.Session}
				native["result"] = map[string]any{"result": map[string]string{"task_id": ref.Session, "task_type": "local_agent"}}
			}
			body := mustJSON(t, struct {
				workflow.ExecutionObservation
				Native any `json:"native"`
			}{fact, native})
			if err := os.WriteFile(fact.Source, body, 0600); err != nil {
				t.Fatal(err)
			}
			got, err := VerifyExecutionObservation(op, fact, host.Call{Provider: host.Claude, Session: op.Parent}, ExecutionServices{})
			if err != nil || got.Kind != kind || !hostEvidenceEqual(got.Reference, fact.Reference) {
				t.Fatal("native creation or call acceptance waited for an unformed model", got, err)
			}
			if _, err := os.Stat(ref.Transcript); !os.IsNotExist(err) {
				t.Fatal("native call acceptance fabricated a model transcript", err)
			}
			switch kind {
			case workflow.ExecutionMessageAccepted:
				requireRecordedMessage(t, op, got)
			case workflow.ExecutionStopAccepted:
				observe := op
				observe.Kind = workflow.ExecutionObserve
				parent := host.Call{Provider: host.Claude, Session: op.Parent}
				if recovered, err := VerifyExecutionObservation(observe, workflow.ExecutionObservation{}, parent, ExecutionServices{}); err != nil || recovered.EventID != got.EventID {
					t.Fatal("the saved stop acceptance was not recovered", recovered.Kind, err)
				}
				observe.Ref.ExecutionID = "another-execution"
				if _, err := VerifyExecutionObservation(observe, workflow.ExecutionObservation{}, parent, ExecutionServices{}); err == nil {
					t.Fatal("another execution consumed the saved stop acceptance")
				}
			}
		})
	}
}

func requireRecordedMessage(t *testing.T, op workflow.ExecutionOperation, accepted workflow.ExecutionObservation) {
	t.Helper()
	found, err := VerifyExecutionObservation(op, workflow.ExecutionObservation{}, host.Call{}, ExecutionServices{})
	if err != nil || found.Kind != workflow.ExecutionMessageAccepted || found.EventID != accepted.EventID {
		t.Fatal("the saved message acceptance was not recovered", found.Kind, err)
	}
	op.MessageID = "another-message"
	if found, err := VerifyExecutionObservation(op, workflow.ExecutionObservation{}, host.Call{}, ExecutionServices{}); err != nil || found.Kind != "" {
		t.Fatal("another message consumed the saved acceptance", found.Kind, err)
	}
}

func TestDSHMessageAcceptanceUsesItsOriginalDeliveryBeforeAModel(t *testing.T) {
	op := fixtureOperation(t.TempDir())
	op.Provider, op.Parent, op.Locator = host.DeepSeek, "original-parent", "original-child"
	op.Kind, op.MessageID = workflow.ExecutionSend, "original-message"
	ref := host.Invocation{Provider: host.DeepSeek, Parent: op.Parent, Session: op.Locator, RunID: "native-activation"}
	fact := workflow.ExecutionObservation{Ref: op.Ref, RequestDigest: op.RequestDigest, Kind: workflow.ExecutionMessageAccepted,
		Reference: workflow.NativeHandle{Provider: host.DeepSeek, Payload: mustJSON(t, ref)}, MessageID: op.MessageID, DeliveryID: "original-delivery",
		Source: filepath.Join(op.Directory, "native-observation-message.json")}
	for _, id := range []string{fact.DeliveryID, "different-delivery"} {
		body := mustJSON(t, struct {
			workflow.ExecutionObservation
			Native any `json:"native"`
		}{fact, map[string]any{"id": id, "source": map[string]string{"kind": "formal-gates", "messageId": op.MessageID}}})
		if err := os.WriteFile(fact.Source, body, 0600); err != nil {
			t.Fatal(err)
		}
		got, err := VerifyExecutionObservation(op, fact, host.Call{Provider: host.DeepSeek, Session: op.Parent}, ExecutionServices{})
		if (err == nil) != (id == fact.DeliveryID) || err == nil && got.DeliveryID != fact.DeliveryID {
			t.Fatal("native message acknowledgement changed original delivery", got, err)
		}
		if err == nil {
			requireRecordedMessage(t, op, got)
		}
	}
}

func TestClaudeTerminalRegistryRetainsUnavailableModelEvidence(t *testing.T) {
	for _, scenario := range []struct {
		name, reason string
		cause        workflow.ExecutionEndCause
		valid        bool
	}{
		{"aborted", "aborted", workflow.ExecutionInterrupted, true},
		{"failed", "error", workflow.ExecutionFailed, true},
		{"answer", "answer", workflow.ExecutionCompleted, true},
		{"missing-start", "aborted", workflow.ExecutionInterrupted, true},
		{"missing-complete", "aborted", workflow.ExecutionInterrupted, true},
		{"missing-transcript", "aborted", workflow.ExecutionInterrupted, true},
		{"request-without-step", "aborted", workflow.ExecutionInterrupted, true},
		{"different-cause", "aborted", workflow.ExecutionFailed, false},
	} {
		t.Run(scenario.name, func(t *testing.T) {
			op := fixtureOperation(t.TempDir())
			op.Provider, op.Parent, op.Locator = host.Claude, "original-parent", "original-child"
			op.Choice.Model, op.Choice.ReasoningEffort = "opus", "max"
			ref := host.Invocation{Provider: host.Claude, Parent: op.Parent, Session: op.Locator, AgentType: "formal-gates:" + op.Locator,
				Transcript: filepath.Join(op.Directory, "original-child.jsonl"), UsageTranscript: filepath.Join(op.Directory, "native-events.jsonl")}
			var rows []byte
			for _, row := range []any{map[string]any{"type": "user", "sessionId": op.Parent, "agentId": ref.Session, "isSidechain": true, "cwd": op.Workspace}} {
				rows = append(append(rows, mustJSON(t, row)...), '\n')
			}
			if scenario.name == "request-without-step" {
				rows = append(append(rows, mustJSON(t, map[string]any{"type": "api-request", "id": "original-request", "sessionId": op.Parent, "agentId": ref.Session, "params": map[string]any{"model": "claude-opus-model"}})...), '\n')
			}
			if scenario.name != "missing-transcript" {
				if err := os.WriteFile(ref.Transcript, rows, 0600); err != nil {
					t.Fatal(err)
				}
			}
			var events []byte
			for _, kind := range []string{"turn.start", "turn.complete"} {
				if scenario.name == "missing-start" && kind == "turn.start" || scenario.name == "missing-complete" && kind == "turn.complete" {
					continue
				}
				event := map[string]any{"type": kind, "event": map[string]any{"agentId": ref.Session, "turnId": "original-turn", "reason": scenario.reason}}
				events = append(append(events, mustJSON(t, event)...), '\n')
			}
			if err := os.WriteFile(ref.UsageTranscript, events, 0600); err != nil {
				t.Fatal(err)
			}
			fact := workflow.ExecutionObservation{Ref: op.Ref, RequestDigest: op.RequestDigest, Kind: workflow.ExecutionEnded, Cause: scenario.cause,
				Reference: workflow.NativeHandle{Provider: host.Claude, Payload: mustJSON(t, ref)}, Source: filepath.Join(op.Directory, "native-observation-ended.json")}
			status := map[string]string{"aborted": "killed", "error": "failed", "answer": "completed"}[scenario.reason]
			body := mustJSON(t, struct {
				workflow.ExecutionObservation
				Native any `json:"native"`
			}{fact, map[string]any{"session": op.Parent, "agent": map[string]any{"id": ref.Session, "type": ref.AgentType, "status": status, "spawnedBy": "formal-gates"}}})
			if err := os.WriteFile(fact.Source, body, 0600); err != nil {
				t.Fatal(err)
			}
			got, err := VerifyExecutionObservation(op, fact, host.Call{Provider: host.Claude, Session: op.Parent}, ExecutionServices{})
			if (err == nil) != scenario.valid {
				t.Fatal("native terminal acceptance differs from its original registry", got, err)
			}
			if scenario.valid && (got.SourceResult != "" || got.Reason == "") {
				t.Fatal("native lifetime fabricated a result or lost its unavailable source", got)
			}
			if string(readBytes(t, fact.Source)) != string(body) || string(readBytes(t, ref.UsageTranscript)) != string(events) {
				t.Fatal("native termination rewrote its original event evidence")
			}
		})
	}
}

func TestClaudeCreationDenialRequiresOriginalRequestAndResponse(t *testing.T) {
	for _, changed := range []string{"", "parent", "execution", "digest", "type", "prompt", "description", "cwd", "response", "existing child", "started response", "codex provider", "dsh provider", "caller", "reason", "operation"} {
		t.Run(changed, func(t *testing.T) {
			operation := fixtureOperation(t.TempDir())
			operation.Provider, operation.Parent, operation.Locator = host.Claude, "original-parent", "original_worker"
			operation.Material.ActionID, operation.Workspace = "original-action", "original-workspace"
			operation.Request = json.RawMessage(`{"prompt":"original prompt"}`)
			operation.RequestDigest = definition.Digest(operation.Request)
			fact := workflow.ExecutionObservation{Ref: operation.Ref, RequestDigest: operation.RequestDigest,
				Kind: workflow.ExecutionStartFailed, Operation: workflow.ExecutionStart, Reason: "native creation denied",
				Source: filepath.Join(operation.Directory, "native-observation-start.json"), EventID: "original-native-event"}
			request := map[string]any{"subagentType": "formal-gates:" + operation.Locator, "prompt": "original prompt", "description": operation.Material.ActionID, "cwd": operation.Workspace}
			result := map[string]any{"deny": fact.Reason}
			native := map[string]any{"session": operation.Parent, "request": request, "result": result}
			caller := host.Call{Provider: operation.Provider, Session: operation.Parent}
			switch changed {
			case "parent":
				native["session"] = "other-parent"
			case "execution":
				fact.Ref.ExecutionID = "other-execution"
			case "digest":
				fact.RequestDigest = "other-request"
			case "type":
				request["subagentType"] = "formal-gates:other_worker"
			case "prompt", "description", "cwd":
				request[changed] = "other input"
			case "response":
				delete(result, "deny")
				result["isError"] = true
			case "existing child":
				operation.Reference = workflow.NativeHandle{Provider: host.Claude, Payload: json.RawMessage(`{"session":"original-child"}`)}
			case "started response":
				result["agentId"] = "original-child"
			case "codex provider":
				operation.Provider, caller.Provider = host.Codex, host.Codex
			case "dsh provider":
				operation.Provider, caller.Provider = host.DeepSeek, host.DeepSeek
			case "caller":
				caller.Session = "other-parent"
			case "reason":
				fact.Reason = "different denial"
			case "operation":
				fact.Operation = workflow.ExecutionStop
			}
			body, err := json.Marshal(struct {
				workflow.ExecutionObservation
				Native any `json:"native"`
			}{fact, native})
			if err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(fact.Source, body, 0600); err != nil {
				t.Fatal(err)
			}
			verified, err := VerifyExecutionObservation(operation, fact, caller, ExecutionServices{})
			if changed != "" {
				if err == nil {
					t.Fatalf("different original native evidence was accepted: %+v", verified)
				}
				return
			}
			if err != nil || verified.Kind != workflow.ExecutionStartFailed || verified.Reason != fact.Reason || verified.Reference.Provider != "" || verified.Cause != "" {
				t.Fatal("explicit refusal lost its unstarted meaning", verified, err)
			}
			replayed, err := VerifyExecutionObservation(operation, verified, caller, ExecutionServices{})
			if err != nil || !hostEvidenceEqual(verified, replayed) || string(readBytes(t, fact.Source)) != string(body) {
				t.Fatal("source reread changed its original refusal", replayed, err)
			}
		})
	}
}

func TestNativeCallbackReplayNormalizesOnlyEventIdentity(t *testing.T) {
	for _, provider := range []string{host.Claude, host.DeepSeek} {
		t.Run(provider, func(t *testing.T) {
			operation := fixtureOperation(t.TempDir())
			operation.Provider, operation.Parent, operation.Locator = provider, "original-parent", "original-child"
			reference := host.Invocation{Provider: provider, Parent: operation.Parent, Session: operation.Locator, RunID: "native-activation", AgentType: "formal-gates:" + operation.Locator}
			native := map[string]any{"id": reference.Session, "runId": reference.RunID}
			if provider == host.Claude {
				native = map[string]any{"session": operation.Parent, "agent": map[string]any{"id": reference.Session, "type": reference.AgentType, "status": "running", "spawnedBy": "formal-gates"}}
			}
			fact := workflow.ExecutionObservation{Ref: operation.Ref, RequestDigest: operation.RequestDigest,
				Kind: workflow.ExecutionStarted, EventID: "native-callback-identity", Reference: workflow.NativeHandle{Provider: provider, Payload: mustJSON(t, reference)},
				Source: filepath.Join(operation.Directory, "native-observation-started.json")}
			body := mustJSON(t, struct {
				workflow.ExecutionObservation
				Native any `json:"native"`
			}{fact, native})
			if err := os.WriteFile(fact.Source, body, 0600); err != nil {
				t.Fatal(err)
			}
			caller := host.Call{Provider: provider, Session: operation.Parent}
			verified, err := VerifyExecutionObservation(operation, fact, caller, ExecutionServices{})
			if err != nil {
				t.Fatal(err)
			}
			for _, id := range []string{verified.EventID, "caller-chosen-identity"} {
				replay := verified
				replay.EventID = id
				got, err := VerifyExecutionObservation(operation, replay, caller, ExecutionServices{})
				if err != nil || !hostEvidenceEqual(got, verified) {
					t.Fatal("caller event identity changed verified evidence", got, err)
				}
			}
			for _, changed := range []string{"reason", "cause", "kind", "operation", "request", "execution", "child"} {
				different := verified
				switch changed {
				case "reason":
					different.Reason = "different observation"
				case "cause":
					different.Cause = workflow.ExecutionCompleted
				case "kind":
					different.Kind = workflow.ExecutionEnded
				case "operation":
					different.Operation = workflow.ExecutionStop
				case "request":
					different.RequestDigest = "other request"
				case "execution":
					different.Ref.ExecutionID = "other execution"
				case "child":
					foreign := reference
					foreign.Session = "other-child"
					different.Reference.Payload = mustJSON(t, foreign)
				}
				if _, err := VerifyExecutionObservation(operation, different, caller, ExecutionServices{}); err == nil {
					t.Fatal("normalizing event identity accepted changed native fact", changed)
				}
			}
			if string(readBytes(t, fact.Source)) != string(body) {
				t.Fatal("callback replay rewrote original evidence")
			}
		})
	}
}
