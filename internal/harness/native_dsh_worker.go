package harness

import (
	"encoding/json"
	"fmt"
	"path/filepath"

	"formal-gates/internal/atomicfile"
	"formal-gates/internal/engine/workflow"
	"formal-gates/internal/host"
)

func dshChildObservation(operation workflow.ExecutionOperation, fact workflow.ExecutionObservation, _ host.Invocation, sampled *hostWorkerRead, raw []byte) (workflow.ExecutionObservation, error) {
	if fact.Kind == workflow.ExecutionStartDeferred {
		if fact.StartDelivery == 0 || fact.StartDelivery > operation.StartDelivery ||
			fact.Source != filepath.Join(operation.Directory, fmt.Sprintf("native-observation-start-%d.json", fact.StartDelivery)) {
			return fact, fmt.Errorf("DSH creation refusal differs from its original start delivery")
		}
		return nativeEventObservation(operation, fact, verifyDSHStartDeferred, false, nil, sampled, raw)
	}
	return nativeEventObservation(operation, fact, verifyDSHEvent, false, nil, sampled, raw)
}

func verifyDSHStartDeferred(operation workflow.ExecutionOperation, ref host.Invocation, fact workflow.ExecutionObservation, raw json.RawMessage) (host.Invocation, error) {
	var event struct{ Code, Message, Locator, Parent string }
	if err := json.Unmarshal(raw, &event); err != nil {
		return ref, err
	}
	if (event.Code != "ACTIVATION_LIMIT_REACHED" && event.Code != "HOST_CHILD_PERMISSION_UNAVAILABLE") ||
		event.Message != fact.Reason || event.Locator != operation.Locator || event.Parent != operation.Parent {
		return ref, fmt.Errorf("DSH creation refusal changes its original SDK response")
	}
	return ref, nil
}

func verifyDSHEvent(operation workflow.ExecutionOperation, ref host.Invocation, fact workflow.ExecutionObservation, raw json.RawMessage) (host.Invocation, error) {
	if ref.Session != operation.Locator || ref.RunID == "" {
		return ref, fmt.Errorf("DSH activation differs from its issued child")
	}
	var event struct {
		ID, ChildID, RunID, StopReason string
		Source                         struct{ Kind, MessageID string }
		Result                         *struct{ StopReason string }
		Disposed                       bool
		Writer                         *struct {
			ID, Access string
			Header     struct{ ID, ParentSession string }
			Closed     bool
		}
	}
	if err := json.Unmarshal(raw, &event); err != nil {
		return ref, err
	}
	switch fact.Kind {
	case workflow.ExecutionStarted, workflow.ExecutionRunning, workflow.ExecutionEnded:
		if event.RunID != ref.RunID || event.ID != ref.Session && event.ChildID != ref.Session {
			return ref, fmt.Errorf("DSH native event differs from its original activation epoch")
		}
		if fact.Kind == workflow.ExecutionEnded {
			if event.Writer != nil {
				body, err := atomicfile.ReadFile(filepath.Join(operation.Directory, "native-activation.json"))
				if err != nil {
					return ref, err
				}
				var activation struct {
					Start struct {
						ID, RunID, Provider string
						Local               bool
					}
				}
				if err := json.Unmarshal(body, &activation); err != nil {
					return ref, err
				}
				writer := event.Writer
				if activation.Start.ID != ref.Session || activation.Start.RunID != ref.RunID || !activation.Start.Local || activation.Start.Provider == "" ||
					writer.ID != ref.Session || writer.Access != "write" || writer.Header.ID != ref.Session || writer.Header.ParentSession != operation.Parent || !writer.Closed ||
					event.StopReason != "" || event.Result != nil || fact.Cause != workflow.ExecutionInterrupted {
					return ref, fmt.Errorf("DSH writer release does not prove the original local execution was interrupted")
				}
				return ref, nil
			}
			if event.Result != nil {
				if !event.Disposed {
					return ref, fmt.Errorf("DSH activation result does not prove successful disposal")
				}
				event.StopReason = event.Result.StopReason
			}
			cause := workflow.ExecutionFailed
			if event.StopReason == "completed" {
				cause = workflow.ExecutionCompleted
			} else if event.StopReason == "aborted" {
				cause = workflow.ExecutionInterrupted
			}
			if fact.Cause != cause {
				return ref, fmt.Errorf("DSH native termination cause differs")
			}
		}
	case workflow.ExecutionMessageAccepted:
		if event.ID != fact.DeliveryID || event.Source.Kind != "formal-gates" || event.Source.MessageID != fact.MessageID || fact.MessageID != operation.MessageID {
			return ref, fmt.Errorf("DSH original injected message differs")
		}
	case workflow.ExecutionUnobservable:
		if event.ChildID != ref.Session {
			return ref, fmt.Errorf("DSH observation names another child")
		}
	default:
		return ref, fmt.Errorf("unsupported DSH native event %s", fact.Kind)
	}
	return ref, nil
}
