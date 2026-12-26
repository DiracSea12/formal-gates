package harness

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"time"

	"formal-gates/internal/atomicfile"
	"formal-gates/internal/coordination"
	"formal-gates/internal/engine/definition"
	"formal-gates/internal/engine/workflow"
	proofcodec "formal-gates/internal/harness/proof"
	"formal-gates/internal/host"
	"formal-gates/internal/jsondoc"
	"formal-gates/internal/mcp"
)

// PerformExecution executes one issued runner operation. App owns issuance,
// transport selection and admission; this boundary returns original facts only.
func PerformExecution(ctx context.Context, operation workflow.ExecutionOperation, services ExecutionServices) (observed workflow.ExecutionObservation, err error) {
	if err := operation.Ref.Validate(); err != nil {
		return workflow.ExecutionObservation{}, err
	}
	if operation.RequestDigest == "" || operation.Directory == "" || operation.Provider == "" {
		return workflow.ExecutionObservation{}, fmt.Errorf("native operation requires its original request and directory")
	}
	if operation.Parent != "" {
		return workflow.ExecutionObservation{}, fmt.Errorf("HOST_SUBAGENT_UNAVAILABLE: native children require their original parent operation channel")
	}
	defer func() {
		if err != nil {
			return
		}
		body, encodeErr := json.Marshal(observed)
		if encodeErr != nil {
			err = encodeErr
			return
		}
		observed.EventID = operation.Ref.ExecutionID + ":" + definition.Digest(body)
		err = observed.Validate()
	}()
	switch operation.Kind {
	case workflow.ExecutionStart:
		return startExecution(ctx, operation, services)
	case workflow.ExecutionObserve:
		return observeExecution(operation, services)
	case workflow.ExecutionStop:
		if operation.StopDelivery != 0 {
			if _, err := verifyRunnerRequest(operation); err != nil {
				return workflow.ExecutionObservation{}, err
			}
		}
		observed, err := observeExecution(operation, services)
		if errors.Is(err, os.ErrNotExist) && operation.Reference.Provider == "" && operation.ControlRequestID != "" && operation.StopDelivery != 0 {
			if err := stopUnstartedExecution(operation); err != nil && !errors.Is(err, os.ErrExist) {
				return workflow.ExecutionObservation{}, err
			}
			observed, err = observeExecution(operation, services)
		}
		if err == nil && (observed.Kind == workflow.ExecutionEnded || observed.Kind == workflow.ExecutionStartFailed || observed.Kind == workflow.ExecutionNotStarted) {
			if observed.Kind == workflow.ExecutionNotStarted && (observed.ControlRequestID != operation.ControlRequestID || observed.StopDelivery != operation.StopDelivery) {
				return workflow.ExecutionObservation{}, fmt.Errorf("unstarted runner stop differs from its original delivery")
			}
			return observed, nil
		}
		if err := StopNativeJob(operation.Directory); err != nil {
			fact := ExecutionOperationErrorFact(operation, err)
			raw := []byte(fact.Source)
			fact.Source = filepath.Join(operation.Directory, "native-observation-"+definition.Digest(raw)[len("sha256:"):]+".json")
			if err := atomicfile.Publish(fact.Source, raw, 0600, false); err != nil {
				return workflow.ExecutionObservation{}, err
			}
			return fact, nil
		}
		body, err := json.Marshal(struct {
			Ref              workflow.ExecutionRef `json:"execution"`
			RequestDigest    string                `json:"requestDigest"`
			ControlRequestID string                `json:"controlRequestId"`
			Method           string                `json:"method"`
			Returned         bool                  `json:"returned"`
		}{operation.Ref, operation.RequestDigest, operation.ControlRequestID, "StopNativeJob", true})
		if err != nil {
			return workflow.ExecutionObservation{}, err
		}
		path := filepath.Join(operation.Directory, "native-observation-"+definition.Digest(body)[len("sha256:"):]+".json")
		if err := atomicfile.Publish(path, body, 0600, false); err != nil {
			return workflow.ExecutionObservation{}, err
		}
		fact := executionFact(operation, workflow.ExecutionStopAccepted, path, body)
		fact.ControlRequestID = operation.ControlRequestID
		return fact, nil
	case workflow.ExecutionSend:
		return workflow.ExecutionObservation{}, fmt.Errorf("NATIVE_SEND_UNAVAILABLE: this runner receives pending messages through its original managed message tool")
	default:
		return workflow.ExecutionObservation{}, fmt.Errorf("unsupported native operation %q", operation.Kind)
	}
}

func executionFact(operation workflow.ExecutionOperation, kind workflow.ExecutionObservationKind, source string, evidence []byte) workflow.ExecutionObservation {
	return workflow.ExecutionObservation{Ref: operation.Ref, RequestDigest: operation.RequestDigest,
		Kind: kind, Source: source, EventID: definition.Digest(evidence), Reference: operation.Reference}
}

func startExecution(ctx context.Context, operation workflow.ExecutionOperation, services ExecutionServices) (workflow.ExecutionObservation, error) {
	if err := ctx.Err(); err != nil {
		return workflow.ExecutionObservation{}, err
	}
	path, err := verifyRunnerRequest(operation)
	if err != nil {
		return workflow.ExecutionObservation{}, err
	}
	if operation.Reference.Provider != "" {
		return observeExecution(operation, services)
	}
	release, err := acquireSupervisorLaunch(ctx, operation.Directory)
	if err != nil {
		return workflow.ExecutionObservation{}, err
	}
	if release == nil {
		return observeExecution(operation, services)
	}
	defer func() {
		if release != nil {
			release()
		}
	}()
	supervised, err := readJSONFile(filepath.Join(operation.Directory, "request.json"))
	if err != nil {
		return workflow.ExecutionObservation{}, err
	}
	argv := extractArgs(jsondoc.Get(supervised, "argv"))
	if !nativeSupervisorCommand(argv, operation.Directory) {
		return workflow.ExecutionObservation{}, fmt.Errorf("native start has no original supervisor command")
	}
	journal, err := os.OpenFile(filepath.Join(operation.Directory, "supervisor.log"), os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0600)
	if err != nil {
		return workflow.ExecutionObservation{}, err
	}
	cmd := exec.Command(argv[0], "harness", "supervise", operation.Directory)
	DetachSupervisor(cmd)
	cmd.Stderr = journal
	if err := ctx.Err(); err != nil {
		journal.Close()
		return workflow.ExecutionObservation{}, err
	}
	err = cmd.Start()
	journal.Close()
	if err != nil {
		digest, digestErr := jsondoc.CanonicalDigest(supervised)
		if digestErr != nil {
			return workflow.ExecutionObservation{}, digestErr
		}
		if claimErr := claimProcess(operation.Directory, map[string]any{"request_digest": digest, "start_error": err.Error()}); claimErr != nil && !os.IsExist(claimErr) {
			return workflow.ExecutionObservation{}, claimErr
		}
		return observeExecution(operation, services)
	}
	claim := proofcodec.AwaitSupervisorClaim(operation.Directory, cmd, release)
	release = nil
	select {
	case result := <-claim:
		if result.Unconfirmed != "" {
			fact := executionFact(operation, workflow.ExecutionStartUncertain, path, operation.Request)
			fact.Reason = result.Unconfirmed
			return fact, nil
		}
		if result.Err != nil {
			return workflow.ExecutionObservation{}, result.Err
		}
		return observeExecution(operation, services)
	case <-ctx.Done():
		fact := executionFact(operation, workflow.ExecutionStartUncertain, path, operation.Request)
		fact.Reason = ctx.Err().Error()
		return fact, nil
	}
}

// acquireSupervisorLaunch waits while the job's launched supervisor starts.
func acquireSupervisorLaunch(ctx context.Context, directory string) (func(), error) {
	ticker := time.NewTicker(10 * time.Millisecond)
	defer ticker.Stop()
	for {
		release, err := proofcodec.AcquireSupervisorLaunch(directory)
		var held *coordination.LockHeldError
		if !errors.As(err, &held) {
			return release, err
		}
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-ticker.C:
		}
	}
}

func verifyRunnerRequest(operation workflow.ExecutionOperation) (string, error) {
	path := filepath.Join(operation.Directory, "native-request.json")
	original, err := atomicfile.ReadFile(path)
	if err != nil {
		return "", err
	}
	if !bytes.Equal(original, operation.Request) || definition.Digest(original) != operation.RequestDigest {
		return "", fmt.Errorf("native runner request differs from its published original")
	}
	return path, nil
}

type unstartedRunnerStop struct {
	RequestDigest       string `json:"request_digest"`
	NativeRequestDigest string `json:"native_request_digest"`
	ControlRequestID    string `json:"stop_request_id"`
	StopDelivery        uint64 `json:"stop_delivery"`
}

// Start and Stop contend for the same claim before any child can run.
func stopUnstartedExecution(operation workflow.ExecutionOperation) error {
	request, err := readJSONFile(filepath.Join(operation.Directory, "request.json"))
	if err != nil {
		return err
	}
	digest, err := jsondoc.CanonicalDigest(request)
	if err != nil {
		return err
	}
	return claimProcess(operation.Directory, unstartedRunnerStop{
		RequestDigest: digest, NativeRequestDigest: operation.RequestDigest,
		ControlRequestID: operation.ControlRequestID, StopDelivery: operation.StopDelivery,
	})
}

func observeExecution(operation workflow.ExecutionOperation, services ExecutionServices) (workflow.ExecutionObservation, error) {
	observed, err := observeRunner(operation)
	if err != nil || observed.Kind != workflow.ExecutionEnded {
		return observed, err
	}
	provider := operation.Provider
	if descriptor, err := host.Lookup(provider); err == nil {
		provider = descriptor.InstallName
	}
	if services.ReceiptMessage != nil {
		if implementation, err := nativeImplementationFor(provider); err == nil && implementation.messageReceipts != nil {
			if _, err := verifyRunnerRequest(operation); err != nil {
				return workflow.ExecutionObservation{}, err
			}
			if err := implementation.messageReceipts(operation, services); err != nil {
				return workflow.ExecutionObservation{}, err
			}
		}
	}
	observeNativeResult(&observed, provider, operation, services)
	return observed, nil
}

// observeRunner reads the original supervisor's process state and exit receipt.
func observeRunner(operation workflow.ExecutionOperation) (workflow.ExecutionObservation, error) {
	path := filepath.Join(operation.Directory, "process.json")
	body, err := atomicfile.ReadFile(path)
	if err != nil {
		return workflow.ExecutionObservation{}, err
	}
	request, err := readJSONFile(filepath.Join(operation.Directory, "request.json"))
	if err != nil {
		return workflow.ExecutionObservation{}, err
	}
	digest, err := jsondoc.CanonicalDigest(request)
	if err != nil {
		return workflow.ExecutionObservation{}, err
	}
	alive, err := proofcodec.ObserveSupervisor(operation.Directory, digest, false)
	if err != nil {
		return workflow.ExecutionObservation{}, err
	}
	value, err := jsondoc.Decode(body)
	if err != nil {
		return workflow.ExecutionObservation{}, err
	}
	process := jsondoc.Object(value)
	if process["stop_request_id"] != nil {
		var stop unstartedRunnerStop
		if err := json.Unmarshal(body, &stop); err != nil {
			return workflow.ExecutionObservation{}, err
		}
		if stop.ControlRequestID == "" || stop.StopDelivery == 0 || stop.NativeRequestDigest != operation.RequestDigest ||
			operation.Reference.Provider != "" || process["pid"] != nil || process["started_at"] != nil {
			return workflow.ExecutionObservation{}, fmt.Errorf("unstarted runner stop differs from its original request or delivery")
		}
		if _, err := verifyRunnerRequest(operation); err != nil {
			return workflow.ExecutionObservation{}, err
		}
		observed := executionFact(operation, workflow.ExecutionNotStarted, path, body)
		observed.ControlRequestID, observed.StopDelivery = stop.ControlRequestID, stop.StopDelivery
		return observed, nil
	}
	if reason, _ := process["start_error"].(string); reason != "" {
		if process["pid"] != nil || process["started_at"] != nil {
			return workflow.ExecutionObservation{}, fmt.Errorf("unstarted supervisor evidence contains a process identity")
		}
		observed := executionFact(operation, workflow.ExecutionStartFailed, path, body)
		observed.Reason = reason
		return observed, nil
	}
	observed := executionFact(operation, workflow.ExecutionRunning, path, body)
	delete(process, "child_start_attempted")
	identity, err := jsondoc.CanonicalBody(process)
	if err != nil {
		return workflow.ExecutionObservation{}, err
	}
	observed.Reference = workflow.NativeHandle{Provider: operation.Provider, Payload: identity}
	path = filepath.Join(operation.Directory, "exit.json")
	body, err = atomicfile.ReadFile(path)
	if os.IsNotExist(err) {
		if alive {
			return observed, nil
		}
		if !NativeJobStopped(operation.Directory) {
			observed.Kind, observed.Reason = workflow.ExecutionUnobservable, "the original native process tree has no proved stop"
			return observed, nil
		}
		observed.Kind, observed.Cause = workflow.ExecutionEnded, workflow.ExecutionInterrupted
		observed.Reason = "the original supervisor and owned native process tree stopped without an exit receipt"
	} else if err != nil {
		return workflow.ExecutionObservation{}, err
	} else {
		exit, err := jsondoc.Decode(body)
		if err != nil {
			return workflow.ExecutionObservation{}, err
		}
		if refusal := proofcodec.VerifyProcess(operation.Directory, jsondoc.Object(exit), jsondoc.Object(request)); refusal != "" {
			return workflow.ExecutionObservation{}, fmt.Errorf("%s", refusal)
		}
		observed.Kind, observed.Source, observed.EventID = workflow.ExecutionEnded, path, definition.Digest(body)
		observed.Cause = workflow.ExecutionCompleted
		if intOf(jsondoc.Get(exit, "exit_code")) != 0 {
			observed.Cause = workflow.ExecutionFailed
			observed.Reason = jsondoc.Text(jsondoc.Get(exit, "error"))
			failure, readErr := readJSONFile(filepath.Join(operation.Directory, "native-error.json"))
			if readErr == nil {
				observed.Reason = jsondoc.Text(jsondoc.Get(failure, "error"))
				if jsondoc.Get(failure, "invoked") == true {
					observed.FailureClass = definition.FailureClass(jsondoc.Text(jsondoc.Get(failure, "failure_class")))
					observed.TurnID, _ = jsondoc.Get(failure, "turn_id").(string)
				}
			} else if !os.IsNotExist(readErr) {
				return workflow.ExecutionObservation{}, readErr
			}
		}
	}
	return observed, nil
}

func observeNativeResult(observed *workflow.ExecutionObservation, provider string, operation workflow.ExecutionOperation, services ExecutionServices) {
	if source, err := NativeJobSource(provider, operation.Directory, services); err == nil {
		observed.SourceResult = filepath.Join(operation.Directory, "source.json")
		if observed.Cause == workflow.ExecutionCompleted && operation.Kind != workflow.ExecutionStop && operation.ControlRequestID == "" {
			if implementation, err := nativeImplementationFor(provider); err == nil && implementation.readInterruption != nil {
				if turn, reason := implementation.readInterruption(operation.Directory, source); reason != "" {
					observed.FailureClass, observed.TurnID, observed.Reason = definition.FailureTransientEngine, turn, reason
				}
			}
		}
		observeFrozenWrite(observed, operation, source, services)
	} else {
		observed.Reason += "\nnative source: " + err.Error()
		var blocked *blockedError
		if errors.As(err, &blocked) && blocked.host {
			observed.Cause = workflow.ExecutionFailed
			observed.FailureClass = (&nativeInvocationError{err: blocked}).failureClass()
		}
		if errors.Is(err, ErrSemanticSubmissionMissing) {
			observeFrozenWrite(observed, operation, nil, services)
		}
	}
}

type executionOperationFailure struct {
	Operation        workflow.ExecutionOperationKind `json:"operation"`
	Error            string                          `json:"error"`
	StartDelivery    uint64                          `json:"startDelivery,omitempty"`
	StopDelivery     uint64                          `json:"stopDelivery,omitempty"`
	StopNotSent      bool                            `json:"stopNotSent,omitempty"`
	ControlRequestID string                          `json:"controlRequestId,omitempty"`
}

// ExecutionOperationErrorFact carries a transport failure's original text and
// issued operation identity to native evidence verification.
func ExecutionOperationErrorFact(operation workflow.ExecutionOperation, err error) workflow.ExecutionObservation {
	var unsent mcp.NativeStopNotSentError
	fact := workflow.ExecutionObservation{Ref: operation.Ref, RequestDigest: operation.RequestDigest, Reference: operation.Reference,
		Kind: operation.Kind.FailureObservationKind(), Operation: operation.Kind, MessageID: operation.MessageID, Reason: err.Error()}
	if operation.Kind == workflow.ExecutionStop {
		fact.ControlRequestID, fact.StopDelivery = operation.ControlRequestID, operation.StopDelivery
		fact.StopNotSent = operation.StopDelivery != 0 && errors.As(err, &unsent)
	}
	failure := executionOperationFailure{Operation: operation.Kind, Error: fact.Reason, StopDelivery: fact.StopDelivery, StopNotSent: fact.StopNotSent}
	if fact.StopNotSent {
		failure.ControlRequestID = operation.ControlRequestID
	}
	body, _ := json.Marshal(failure)
	fact.Source = string(body)
	return fact
}
