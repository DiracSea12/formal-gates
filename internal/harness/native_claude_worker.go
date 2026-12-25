package harness

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"

	"formal-gates/internal/atomicfile"
	"formal-gates/internal/engine/workflow"
	"formal-gates/internal/host"
)

func claudeChildObservation(operation workflow.ExecutionOperation, fact workflow.ExecutionObservation, _ host.Invocation, sampled *hostWorkerRead, raw []byte) (workflow.ExecutionObservation, error) {
	if fact.Kind == "" && fact.Source == "" {
		records, err := recordedObservations(operation)
		if err != nil {
			return fact, err
		}
		var recovered workflow.ExecutionObservation
		var unavailable error
		for _, candidate := range records {
			switch candidate.fact.Kind {
			case workflow.ExecutionStarted:
				if operation.Reference.Provider != "" {
					continue
				}
			case workflow.ExecutionRunning, workflow.ExecutionEnded:
			default:
				continue
			}
			var candidateRead hostWorkerRead
			observed, err := claudeEventObservation(operation, candidate.fact, false, &candidateRead, candidate.body)
			if err != nil {
				unavailable = err
				continue
			}
			if recovered.Kind != "" && (!hostEvidenceEqual(recovered.Reference, observed.Reference) || recovered.Kind == workflow.ExecutionEnded && observed.Kind == workflow.ExecutionEnded && recovered.Cause != observed.Cause) {
				return fact, fmt.Errorf("Claude original execution sources disagree on its child or termination")
			}
			if recovered.Kind == "" || observed.Kind == workflow.ExecutionEnded || recovered.Kind == workflow.ExecutionStarted && observed.Kind == workflow.ExecutionRunning {
				recovered = observed
				*sampled = candidateRead
			}
		}
		if recovered.Kind != "" {
			return recovered, nil
		}
		if unavailable != nil {
			return fact, unavailable
		}
		fact.Reference, err = claudeRecordedChild(operation)
		return fact, err
	}
	if fact.Kind == workflow.ExecutionStartFailed {
		return nativeEventObservation(operation, fact, verifyClaudeSpawnDenial, false, nil, sampled, raw)
	}
	return claudeEventObservation(operation, fact, true, sampled, raw)
}

// claudeRecordedChild names the child of an operation. Before its creation is
// admitted, the first event the child recorded identifies it.
func claudeRecordedChild(operation workflow.ExecutionOperation) (workflow.NativeHandle, error) {
	if !operation.Reference.Empty() {
		return operation.Reference, nil
	}
	events, err := atomicfile.ReadFile(filepath.Join(operation.Directory, "native-events.jsonl"))
	if errors.Is(err, os.ErrNotExist) {
		return workflow.NativeHandle{}, host.ErrInvocationPending
	}
	if err != nil {
		return workflow.NativeHandle{}, err
	}
	first, _, _ := bytes.Cut(events, []byte{'\n'})
	entry, err := host.DecodeClaudeEvent(first, "")
	if err != nil {
		return workflow.NativeHandle{}, err
	}
	child, err := claudeRegistration(operation, entry.Event.AgentID)
	if err != nil {
		return workflow.NativeHandle{}, err
	}
	payload, err := json.Marshal(child)
	return workflow.NativeHandle{Provider: operation.Provider, Payload: payload}, err
}

// claudeRegistration reads the host's own record of a child created for this
// operation from the frozen configuration directory.
func claudeRegistration(operation workflow.ExecutionOperation, child string) (host.Invocation, error) {
	var request struct {
		Binding struct{ Environment map[string]string }
	}
	if err := json.Unmarshal(operation.Request, &request); err != nil {
		return host.Invocation{}, err
	}
	home := request.Binding.Environment["CLAUDE_CONFIG_DIR"]
	if home == "" && request.Binding.Environment["HOME"] != "" {
		home = filepath.Join(request.Binding.Environment["HOME"], ".claude")
	}
	if home == "" {
		return host.Invocation{}, fmt.Errorf("Claude original creation requires its frozen configuration directory")
	}
	registered, err := host.ValidateClaudeRegistration(home, operation.Parent, child, "formal-gates:"+operation.Locator)
	registered.UsageTranscript = filepath.Join(operation.Directory, "native-events.jsonl")
	return registered, err
}

func claudeEventObservation(operation workflow.ExecutionOperation, fact workflow.ExecutionObservation, currentRead bool, sampled *hostWorkerRead, raw []byte) (workflow.ExecutionObservation, error) {
	return nativeEventObservation(operation, fact, verifyClaudeEvent, currentRead, func(ref host.Invocation) ([]byte, error) {
		return json.Marshal(ref)
	}, sampled, raw)
}

func verifyClaudeSpawnDenial(operation workflow.ExecutionOperation, ref host.Invocation, fact workflow.ExecutionObservation, raw json.RawMessage) (host.Invocation, error) {
	var request struct{ Prompt string }
	event, err := decodeClaudeNativeEvent(operation, raw)
	if err != nil {
		return ref, err
	}
	if err := json.Unmarshal(operation.Request, &request); err != nil {
		return ref, err
	}
	if event.Request.SubagentType != "formal-gates:"+operation.Locator || event.Request.Prompt != request.Prompt || event.Request.Description != operation.Material.ActionID || event.Request.Cwd != operation.Workspace || fact.Operation != workflow.ExecutionStart {
		return ref, fmt.Errorf("Claude creation refusal differs from its original spawn request")
	}
	if event.Result.Deny == nil || event.Result.AgentID != nil || event.Result.Model != nil || event.Result.TeammateID != nil {
		return ref, fmt.Errorf("Claude creation response does not prove that no child started")
	}
	reason := *event.Result.Deny
	if reason == "" {
		reason = "Native Claude creation was denied"
	}
	if fact.Reason != reason || fact.Cause != "" || fact.SourceResult != "" || fact.MessageID != "" || fact.ControlRequestID != "" {
		return ref, fmt.Errorf("Claude creation refusal changes its original denial")
	}
	return ref, nil
}

type claudeNativeEvent struct {
	Session string
	Agent   struct{ ID, Type, Status, ParentID, SpawnedBy string }
	host.ClaudeEvent
	DeliveryID string
	Request    struct {
		SubagentType, Prompt, Description, Cwd string
		To                                     struct{ AgentID string }
		Text                                   string
		Tool                                   string
		TaskID                                 string `json:"task_id"`
	}
	Result struct {
		IsDelivered                bool
		IsError                    bool
		Deny                       *string
		AgentID, Model, TeammateID *string
		Result                     struct {
			TaskID   string `json:"task_id"`
			TaskType string `json:"task_type"`
		}
	}
}

// decodeClaudeNativeEvent checks the original parent without requiring registry
// or lifetime facts that may only be available to a later observation.
func decodeClaudeNativeEvent(operation workflow.ExecutionOperation, raw json.RawMessage) (claudeNativeEvent, error) {
	var event claudeNativeEvent
	if err := json.Unmarshal(raw, &event); err != nil {
		return event, err
	}
	if event.Session != operation.Parent {
		return event, fmt.Errorf("Claude native event differs from its original parent")
	}
	return event, nil
}

func verifyClaudeEvent(operation workflow.ExecutionOperation, ref host.Invocation, fact workflow.ExecutionObservation, raw json.RawMessage) (host.Invocation, error) {
	event, err := decodeClaudeNativeEvent(operation, raw)
	if err != nil {
		return ref, err
	}
	if event.Agent.ID == "" || event.Agent.Type != "formal-gates:"+operation.Locator || event.Agent.SpawnedBy != "formal-gates" || event.Agent.ParentID != "" {
		return ref, fmt.Errorf("Claude native registry differs from its original registered child")
	}
	if ref.Session == "" {
		registered, err := claudeRegistration(operation, event.Agent.ID)
		if err != nil {
			return ref, err
		}
		if ref != (host.Invocation{}) {
			return ref, fmt.Errorf("Claude incomplete creation handle differs from its original registration")
		}
		ref = registered
	}
	if ref.Session != event.Agent.ID || ref.AgentType != event.Agent.Type {
		return ref, fmt.Errorf("Claude native registry differs from its original registered child")
	}
	if event.Event.AgentID != "" && event.Event.AgentID != ref.Session {
		return ref, fmt.Errorf("Claude native hook names another child")
	}
	switch fact.Kind {
	case workflow.ExecutionEnded:
		causes := map[string]workflow.ExecutionEndCause{"completed": workflow.ExecutionCompleted, "failed": workflow.ExecutionFailed, "killed": workflow.ExecutionInterrupted}
		if causes[event.Agent.Status] != fact.Cause || fact.Cause == "" {
			return ref, fmt.Errorf("Claude original native registry does not prove termination")
		}
	case workflow.ExecutionStarted, workflow.ExecutionRunning:
		if event.Agent.Status != "running" && event.Agent.Status != "waiting" {
			return ref, fmt.Errorf("Claude original native registry is not live")
		}
	case workflow.ExecutionMessageAccepted:
		if event.Request.To.AgentID != ref.Session || event.Request.Text != operation.Message || !event.Result.IsDelivered || fact.DeliveryID != "" || fact.MessageID != operation.MessageID {
			return ref, fmt.Errorf("Claude original message delivery differs")
		}
	case workflow.ExecutionStopAccepted:
		if event.Request.Tool != "TaskStop" || event.Request.TaskID != ref.Session || event.Result.IsError || event.Result.Deny != nil && *event.Result.Deny != "" || event.Result.Result.TaskID != ref.Session || event.Result.Result.TaskType != "local_agent" {
			return ref, fmt.Errorf("Claude original stop acceptance differs")
		}
	default:
		return ref, fmt.Errorf("unsupported Claude native event %s", fact.Kind)
	}
	return ref, nil
}
