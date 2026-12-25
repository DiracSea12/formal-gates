package harness

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"formal-gates/internal/atomicfile"
	"formal-gates/internal/engine/definition"
	"formal-gates/internal/engine/vcs"
	"formal-gates/internal/engine/workflow"
	"formal-gates/internal/host"
)

// VerifyExecutionObservation shares the native source decoder with callbacks
// and exact-handle rereads. Caller scope never replaces creation evidence.
func VerifyExecutionObservation(operation workflow.ExecutionOperation, fact workflow.ExecutionObservation, caller host.Call, services ExecutionServices) (workflow.ExecutionObservation, error) {
	fact = fact.WithCurrentRead(false).WithUsageSource("", "")
	fact.InheritedReviewContext = false
	if fact.Kind == workflow.ExecutionTurnFailed || fact.Kind == workflow.ExecutionTurnStarted {
		return verifyRunnerTurn(operation, fact, caller, services)
	}
	if operation.Parent == "" {
		operation.Kind = workflow.ExecutionObserve
		observed, err := PerformExecution(context.Background(), operation, services)
		return observed.WithCurrentRead(err == nil), err
	}
	descriptor, err := host.Lookup(operation.Provider)
	if err != nil {
		return fact, err
	}
	var child hostWorkerRead
	if caller == (host.Call{}) && unreported(fact) {
		switch operation.Kind {
		case workflow.ExecutionSend:
			return child.verifyChildObservation(operation, fact, descriptor, nil, services)
		case workflow.ExecutionObserve:
			return child.observeHostEnd(operation, descriptor, services)
		}
	}
	callerMatches := caller.Session == operation.Parent
	if !callerMatches && operation.Reference.Provider == operation.Provider {
		child.reference, err = descriptor.ReadChildInvocation(operation.Reference.Payload)
		callerMatches = err == nil && child.reference.Provider == descriptor.ID && child.reference.Session == caller.Session
	}
	if caller.Provider != descriptor.ID || caller.Session == "" || !callerMatches {
		return fact, fmt.Errorf("native observation caller differs from the issued parent or child")
	}
	if (fact.Kind != "" || fact.Operation != "" || fact.Ref.ExecutionID != "") && !answersOperation(fact, operation) {
		return fact, fmt.Errorf("native observation differs from its issued execution")
	}
	return child.verifyChildObservation(operation, fact, descriptor, &caller, services)
}

// answersOperation binds a fact to its execution where it enters from a native
// reply or a saved file.
func answersOperation(fact workflow.ExecutionObservation, operation workflow.ExecutionOperation) bool {
	return fact.Ref == operation.Ref && fact.RequestDigest == operation.RequestDigest
}

// unreported asks for durable evidence instead of supplying a fact.
func unreported(fact workflow.ExecutionObservation) bool {
	return fact.Kind == "" && fact.Source == "" && fact.Operation == ""
}

func registeredChild(ref host.Invocation, provider, parent string) bool {
	return ref.Provider == provider && ref.Parent == parent && ref.Session != ""
}

// A managed parent reads the original child directly on its own connection.
// A host callback additionally carries the invoking session's native authority.
// Both supply a fact already bound to this operation.
func (sampled *hostWorkerRead) verifyChildObservation(operation workflow.ExecutionOperation, fact workflow.ExecutionObservation, descriptor host.Descriptor, caller *host.Call, services ExecutionServices) (workflow.ExecutionObservation, error) {
	implementation, _ := nativeImplementationFor(descriptor.InstallName)
	fromParent := caller == nil || caller.Session == operation.Parent
	operation, fact, original, err := readChildEvidence(operation, fact, fromParent, implementation.recordedMessage)
	if err != nil || operation.Kind == workflow.ExecutionSend && unreported(fact) {
		return fact, err
	}
	if fact.Kind == workflow.ExecutionStopAccepted && (operation.Kind != workflow.ExecutionStop || !fromParent ||
		fact.StopDelivery != operation.StopDelivery || fact.ControlRequestID != operation.ControlRequestID) {
		return fact, fmt.Errorf("native stop acceptance differs from its original parent and delivery")
	}
	if fact.Kind == "" && fact.Operation != "" || fact.Kind == workflow.ExecutionStartUncertain || fact.Kind == workflow.ExecutionUnobservable || fact.Kind == workflow.ExecutionOperationError {
		raw := original
		if raw == nil {
			raw = []byte(fact.Source)
		}
		var failure executionOperationFailure
		if json.Unmarshal(raw, &failure) == nil && failure.Error != "" {
			if !fromParent {
				return fact, fmt.Errorf("native operation error differs from its original parent operation")
			}
			source := fact.Source
			fact, err = verifyOperationFailure(operation, fact, failure, caller, descriptor, implementation.startDeferral)
			if err != nil {
				return fact, err
			}
			fact.Source = filepath.Join(operation.Directory, "native-observation-"+strings.TrimPrefix(definition.Digest(raw), "sha256:")+".json")
			if fact.StopNotSent {
				fact.Source = stopEvidencePath(operation.Directory, operation.StopDelivery)
			}
			if err := retainNativeEvidence(source, fact.Source, raw, original == nil); err != nil {
				return fact, err
			}
			return validatedChildFact(fact)
		}
		if fact.Operation != "" {
			return fact, fmt.Errorf("native operation error requires its original error source")
		}
	}
	if implementation.observeChild == nil {
		return fact, fmt.Errorf("native child source codec unavailable for %s", operation.Provider)
	}
	fact, ref, err := sampled.observeRegisteredChild(operation, fact, descriptor, caller, implementation, original)
	if err != nil {
		return fact, err
	}
	if fact.Kind == "" {
		return fact, host.ErrInvocationPending
	}
	if fact.Kind == workflow.ExecutionEnded {
		fact = sampled.collectTermination(operation, fact, ref, descriptor, services)
	}
	sampled.reference = ref
	return validatedChildFact(fact)
}

// observeHostEnd reports the end of a child whose host process is gone. A child
// cannot outlive its host, whatever it had reported by then. A running or
// unrecorded host proves nothing.
func (sampled *hostWorkerRead) observeHostEnd(operation workflow.ExecutionOperation, descriptor host.Descriptor, services ExecutionServices) (workflow.ExecutionObservation, error) {
	unknown := workflow.ExecutionObservation{}
	source := hostProcessPath(operation.Directory)
	body, err := atomicfile.ReadFile(source)
	if errors.Is(err, os.ErrNotExist) {
		return unknown, nil
	}
	if err != nil {
		return unknown, err
	}
	var process processIdentity
	if err := json.Unmarshal(body, &process); err != nil {
		return unknown, err
	}
	if process.running() {
		return unknown, nil
	}
	implementation, _ := nativeImplementationFor(descriptor.InstallName)
	fact, ref, err := sampled.observeRegisteredChild(operation, executionFact(operation, "", "", nil), descriptor, nil, implementation, nil)
	if err != nil && !errors.Is(err, host.ErrInvocationPending) {
		return fact, err
	}
	if fact.Kind != workflow.ExecutionEnded {
		fact.Kind, fact.Cause, fact.Source = workflow.ExecutionEnded, workflow.ExecutionInterrupted, source
		fact.Reason = fmt.Sprintf("the host process %d of this native child has ended.", process.PID)
	}
	return validatedChildFact(sampled.collectTermination(operation, fact, ref, descriptor, services))
}

// readChildEvidence reads the durable receipt named by the fact, or the one
// already saved for an unreported message or stop.
func readChildEvidence(operation workflow.ExecutionOperation, fact workflow.ExecutionObservation, fromParent bool, recordedMessage func(workflow.ExecutionOperation) (workflow.ExecutionObservation, []byte, error)) (workflow.ExecutionOperation, workflow.ExecutionObservation, []byte, error) {
	if unreported(fact) {
		var recorded func(workflow.ExecutionOperation) (workflow.ExecutionObservation, []byte, error)
		if operation.Kind == workflow.ExecutionSend {
			recorded = recordedMessage
		} else if operation.Kind == workflow.ExecutionObserve && operation.StopDelivery != 0 && fromParent {
			recorded = recordedStop
		}
		if recorded == nil {
			return operation, fact, nil, nil
		}
		saved, body, err := recorded(operation)
		if errors.Is(err, os.ErrNotExist) {
			return operation, fact, nil, nil
		}
		if operation.Kind == workflow.ExecutionObserve {
			operation.Kind = workflow.ExecutionStop
		}
		return operation, saved, body, err
	}
	name := filepath.Base(fact.Source)
	if filepath.Dir(fact.Source) != filepath.Clean(operation.Directory) || !strings.HasPrefix(name, "native-observation-") &&
		(operation.Kind != workflow.ExecutionSend || fact.Operation != "" || !strings.HasPrefix(name, "native-message-")) {
		return operation, fact, nil, nil
	}
	body, err := atomicfile.ReadFile(fact.Source)
	return operation, fact, body, err
}

// recordedStop reads the receipt saved for one stop delivery. A native return
// carries no fact of its own; a host worker saves its complete observation.
func recordedStop(operation workflow.ExecutionOperation) (workflow.ExecutionObservation, []byte, error) {
	path := stopEvidencePath(operation.Directory, operation.StopDelivery)
	body, err := atomicfile.ReadFile(path)
	if err != nil {
		return workflow.ExecutionObservation{}, nil, err
	}
	var stored struct {
		workflow.ExecutionObservation
		Error string
	}
	if err := json.Unmarshal(body, &stored); err != nil {
		return stored.ExecutionObservation, nil, err
	}
	fact := stored.ExecutionObservation
	if fact.Kind == "" {
		fact.Ref, fact.RequestDigest, fact.Source = operation.Ref, operation.RequestDigest, path
		if fact.StopNotSent {
			fact.Kind, fact.Reason = workflow.ExecutionOperationError, stored.Error
		}
	} else if !vcs.SamePath(fact.Source, path) || fact.Kind != workflow.ExecutionStopAccepted || !answersOperation(fact, operation) {
		return fact, nil, fmt.Errorf("native stop receipt differs from its original delivery")
	}
	return fact, body, nil
}

func verifyOperationFailure(operation workflow.ExecutionOperation, fact workflow.ExecutionObservation, failure executionOperationFailure, caller *host.Call, descriptor host.Descriptor,
	startDeferral func(workflow.ExecutionOperation, string, *host.Call, host.Descriptor) (bool, error),
) (workflow.ExecutionObservation, error) {
	kind := failure.Operation.FailureObservationKind()
	if kind == "" {
		return fact, fmt.Errorf("unsupported original native operation error")
	}
	if fact.Reason != failure.Error || fact.Operation != failure.Operation || fact.Kind != "" && fact.Kind != kind {
		return fact, fmt.Errorf("native operation error differs from its original parent operation")
	}
	if kind == workflow.ExecutionOperationError && (failure.Operation != operation.Kind || fact.MessageID != operation.MessageID || fact.ControlRequestID != operation.ControlRequestID) {
		return fact, fmt.Errorf("native operation error differs from its original message or control request")
	}
	if fact.StopNotSent != failure.StopNotSent || fact.StopDelivery != failure.StopDelivery ||
		fact.StopDelivery != 0 && fact.StopDelivery != operation.StopDelivery ||
		fact.StopNotSent && failure.ControlRequestID != operation.ControlRequestID {
		return fact, fmt.Errorf("native stop error differs from its original delivery")
	}
	if fact.Reference.Provider != "" && !hostEvidenceEqual(fact.Reference, operation.Reference) {
		return fact, fmt.Errorf("native operation error differs from its original creation handle")
	}
	fact.Kind, fact.Reference = kind, operation.Reference
	fact.Cause, fact.DeliveryID, fact.SourceResult = "", "", ""
	if kind != workflow.ExecutionStartUncertain || failure.StartDelivery == 0 || startDeferral == nil {
		return fact, nil
	}
	deferred, err := startDeferral(operation, failure.Error, caller, descriptor)
	if err != nil || !deferred {
		return fact, err
	}
	if failure.StartDelivery > operation.StartDelivery || failure.StartDelivery == operation.StartDelivery && operation.Reference.Provider != "" {
		return fact, fmt.Errorf("native start refusal differs from its original uncreated launch")
	}
	fact.Kind, fact.StartDelivery, fact.Reference = workflow.ExecutionStartDeferred, failure.StartDelivery, workflow.NativeHandle{}
	return fact, nil
}

// observeRegisteredChild reads the original child and proves that it is the
// one created for this operation.
func (sampled *hostWorkerRead) observeRegisteredChild(operation workflow.ExecutionOperation, fact workflow.ExecutionObservation, descriptor host.Descriptor, caller *host.Call, implementation nativeImplementation, original []byte) (workflow.ExecutionObservation, host.Invocation, error) {
	fromParent := caller == nil || caller.Session == operation.Parent
	supplied := fact.Reference
	handle := supplied
	if handle.Empty() {
		handle = operation.Reference
	}
	uncreated := fact.Kind == workflow.ExecutionStartFailed || fact.Kind == workflow.ExecutionStartDeferred
	historicalDeferral := fact.Kind == workflow.ExecutionStartDeferred && fact.StartDelivery < operation.StartDelivery
	ref := sampled.reference
	var err error
	if uncreated {
		if !fromParent || !historicalDeferral && operation.Reference.Provider != "" || !supplied.Empty() {
			return fact, ref, fmt.Errorf("native creation refusal differs from its original parent or has an existing child")
		}
	} else if !handle.Empty() && (ref.Session == "" || !bytes.Equal(handle.Payload, operation.Reference.Payload)) {
		ref, err = descriptor.ReadChildInvocation(handle.Payload)
		if err != nil {
			return fact, ref, err
		}
	}
	fact, err = implementation.observeChild(operation, fact, ref, sampled, original)
	if err != nil {
		return fact, ref, err
	}
	if !uncreated {
		if !bytes.Equal(handle.Payload, fact.Reference.Payload) {
			provided := ref
			ref, err = descriptor.ReadChildInvocation(fact.Reference.Payload)
			if err != nil {
				return fact, ref, err
			}
			if provided.Provider != "" && provided.Provider != descriptor.ID || provided.Parent != "" && provided.Parent != operation.Parent || provided.Session != "" && provided.Session != ref.Session {
				return fact, ref, fmt.Errorf("native creation handle differs from its original provider and parent")
			}
		}
		if !supplied.Empty() && supplied.Provider != operation.Provider || fact.Reference.Provider != operation.Provider ||
			!registeredChild(ref, descriptor.ID, operation.Parent) {
			return fact, ref, fmt.Errorf("native creation handle differs from its original provider and parent")
		}
		if size, _ := fact.SourcePrefix(); size != 0 && fact.Source != ref.Transcript {
			return fact, ref, fmt.Errorf("native observation source differs from its registered child transcript")
		}
	}
	if !historicalDeferral && operation.Reference.Provider != "" && !hostEvidenceEqual(operation.Reference, fact.Reference) {
		return fact, ref, fmt.Errorf("native observation changes its original creation handle")
	}
	return fact, ref, nil
}

// collectTermination attaches the ended child's usage and semantic result. Its
// terminal fact stands when that material is unavailable.
func (sampled *hostWorkerRead) collectTermination(operation workflow.ExecutionOperation, fact workflow.ExecutionObservation, ref host.Invocation, descriptor host.Descriptor, services ExecutionServices) workflow.ExecutionObservation {
	fact.SourceResult = ""
	fact.FrozenWrite = nil
	sourceErr := sampled.load(operation.Directory, fact.Reference, ref)
	if sampled.requestDigest != "" && sampled.requestDigest == operation.RequestDigest {
		if sourceErr != nil {
			fact = fact.WithUsageSource("", sourceErr.Error())
		} else if path, err := hostWorkerUsageSource(descriptor, sampled.reference); err != nil {
			fact = fact.WithUsageSource("", err.Error())
		} else {
			fact = fact.WithUsageSource(path, "")
		}
	}
	var source map[string]any
	resultServices := withHostWorkerRead(*sampled, services)
	if sourceErr == nil {
		source, sourceErr = HostWorkerResultSource(operation.Directory, resultServices)
	}
	if sourceErr == nil {
		fact.SourceResult = filepath.Join(operation.Directory, "source.json")
		observeFrozenWrite(&fact, operation, source, resultServices)
		return fact
	}
	fact.Reason = strings.TrimSpace(fact.Reason + " native source: " + sourceErr.Error())
	if errors.Is(sourceErr, ErrSemanticSubmissionMissing) {
		observeFrozenWrite(&fact, operation, nil, resultServices)
	}
	return fact
}

func validatedChildFact(fact workflow.ExecutionObservation) (workflow.ExecutionObservation, error) {
	fact.EventID = ""
	body, err := json.Marshal(fact)
	if err != nil {
		return fact, err
	}
	fact.EventID = fact.Ref.ExecutionID + ":" + definition.Digest(body)
	return fact, fact.Validate()
}

func verifyRunnerTurn(operation workflow.ExecutionOperation, fact workflow.ExecutionObservation, caller host.Call, services ExecutionServices) (workflow.ExecutionObservation, error) {
	if operation.Parent != "" || caller != (host.Call{}) || fact.Ref != operation.Ref || fact.RequestDigest != operation.RequestDigest {
		return fact, fmt.Errorf("native turn observation requires its original independent runner")
	}
	if _, err := verifyRunnerRequest(operation); err != nil {
		return fact, err
	}
	live, err := observeRunner(operation)
	if err != nil {
		return fact, err
	}
	if live.Kind != workflow.ExecutionRunning || !hostEvidenceEqual(live.Reference, operation.Reference) {
		return fact, fmt.Errorf("original runner is not running")
	}
	descriptor, err := host.Lookup(operation.Provider)
	if err != nil {
		return fact, err
	}
	implementation, err := nativeImplementationFor(descriptor.InstallName)
	if err != nil || implementation.readTurn == nil {
		return fact, fmt.Errorf("native turn source codec unavailable for %s", operation.Provider)
	}
	verified, err := implementation.readTurn(operation, fact, services)
	if err != nil {
		return fact, err
	}
	if verified.Kind != fact.Kind || verified.TurnID != fact.TurnID || verified.RetryOf != fact.RetryOf {
		return fact, fmt.Errorf("native turn source differs from the original requested turn")
	}
	verified.Ref, verified.RequestDigest, verified.Reference = operation.Ref, operation.RequestDigest, operation.Reference
	return verified, nil
}

// A source read from disk must already be the issued receipt. Only inline
// native returns need publication.
func retainNativeEvidence(source, path string, raw []byte, inline bool) error {
	if inline {
		return atomicfile.Publish(path, raw, 0600, false)
	}
	if source != path {
		return fmt.Errorf("native operation source differs from its delivery")
	}
	return nil
}

func stopEvidencePath(directory string, delivery uint64) string {
	return filepath.Join(directory, fmt.Sprintf("native-observation-stop-%d.json", delivery))
}

type recordedObservation struct {
	fact workflow.ExecutionObservation
	body []byte
}

// recordedObservations reads the facts a host worker saved for this execution
// before reporting them.
func recordedObservations(operation workflow.ExecutionOperation) ([]recordedObservation, error) {
	paths, err := filepath.Glob(filepath.Join(operation.Directory, "native-observation-*.json"))
	if err != nil {
		return nil, err
	}
	var records []recordedObservation
	for _, path := range paths {
		body, err := atomicfile.ReadFile(path)
		if err != nil {
			return nil, err
		}
		record := recordedObservation{body: body}
		if json.Unmarshal(body, &record.fact) == nil && answersOperation(record.fact, operation) && vcs.SamePath(record.fact.Source, path) {
			records = append(records, record)
		}
	}
	return records, nil
}

// recordedMessageFact finds the acceptance a host worker saved for this message.
func recordedMessageFact(operation workflow.ExecutionOperation) (workflow.ExecutionObservation, []byte, error) {
	records, err := recordedObservations(operation)
	if err != nil {
		return workflow.ExecutionObservation{}, nil, err
	}
	for _, record := range records {
		if record.fact.Kind == workflow.ExecutionMessageAccepted && record.fact.MessageID == operation.MessageID {
			return record.fact, record.body, nil
		}
	}
	return workflow.ExecutionObservation{}, nil, os.ErrNotExist
}

type nativeEventRecord struct {
	workflow.ExecutionObservation
	Native json.RawMessage `json:"native"`
}

func nativeEventObservation(operation workflow.ExecutionOperation, fact workflow.ExecutionObservation,
	verify func(workflow.ExecutionOperation, host.Invocation, workflow.ExecutionObservation, json.RawMessage) (host.Invocation, error),
	currentRead bool, encodeDerivedReference func(host.Invocation) ([]byte, error), sampled *hostWorkerRead, body []byte,
) (workflow.ExecutionObservation, error) {
	if fact.Kind == "" && fact.Source == "" {
		return fact, host.ErrInvocationPending
	}
	if filepath.Dir(fact.Source) != filepath.Clean(operation.Directory) || !strings.HasPrefix(filepath.Base(fact.Source), "native-observation-") {
		return fact, fmt.Errorf("native callback requires its original execution evidence file")
	}
	var err error
	var original nativeEventRecord
	if err := json.Unmarshal(body, &original); err != nil {
		return fact, err
	}
	// Event identity is derived from verified content; the callback does not own it.
	original.EventID = fact.EventID
	provided := fact.Reference
	comparison := fact
	comparison.Reference = original.Reference
	if !hostEvidenceEqual(original.ExecutionObservation, comparison) {
		return fact, fmt.Errorf("native callback differs from its original event")
	}
	if len(original.Native) == 0 || bytes.Equal(original.Native, []byte("null")) {
		return fact, fmt.Errorf("native callback has no original event")
	}
	var ref host.Invocation
	if !original.Reference.Empty() {
		ref, err = host.ReadChildInvocation(operation.Provider, original.Reference.Payload)
		if err != nil {
			return fact, err
		}
	}
	derived := encodeDerivedReference != nil && ref.Session == ""
	ref, err = verify(operation, ref, original.ExecutionObservation, original.Native)
	if err != nil {
		return fact, err
	}
	fact.Reference = original.Reference
	if derived {
		if bound, err := host.ReadChildInvocation(operation.Reference.Provider, operation.Reference.Payload); err == nil && operation.Reference.Provider == operation.Provider && bound == ref {
			fact.Reference = operation.Reference
		} else {
			payload, err := encodeDerivedReference(ref)
			if err != nil {
				return fact, err
			}
			fact.Reference = workflow.NativeHandle{Provider: operation.Provider, Payload: payload}
		}
	}
	if original.Reference.Provider != "" && original.Reference.Provider != fact.Reference.Provider {
		return fact, fmt.Errorf("native callback changes its original creation provider")
	}
	if !hostEvidenceEqual(provided, original.Reference) && !hostEvidenceEqual(provided, fact.Reference) {
		return fact, fmt.Errorf("native callback changes its original creation handle")
	}
	if fact.Kind == workflow.ExecutionRunning || fact.Kind == workflow.ExecutionEnded {
		thread, turn, err := ref.Observe()
		if fact.Kind == workflow.ExecutionRunning {
			if err != nil {
				return fact, err
			}
			if err := checkNativeChildConfiguration(thread, turn, operation.Provider, operation.Workspace, operation.Choice.Model, operation.Choice.ReasoningEffort); err != nil {
				return fact, err
			}
			if currentRead && turn.State == "running" && len(thread.Turns) != 0 && thread.Turns[len(thread.Turns)-1].ID == turn.ID {
				fact = fact.WithCurrentRead(true)
			}
		}
		// The verified native terminal owns lifetime. Result-source admission reports
		// unavailable model evidence without discarding that terminal.
		if fact.Kind == workflow.ExecutionEnded {
			*sampled = hostWorkerRead{reference: ref, thread: thread, turn: turn, nativeError: err}
			if fact.Cause == workflow.ExecutionFailed && turn.State == "failed" {
				fact.Reason = nativeTurnFailure(turn)
			}
		}
	}
	return fact, nil
}

func nativeTurnFailure(turn host.InvocationTurn) string {
	reason := turn.Reason
	if len(turn.Failure) != 0 && string(turn.Failure) != "null" {
		reason += ": " + string(turn.Failure)
	}
	return reason
}
