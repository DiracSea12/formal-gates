package workflow

import (
	"bytes"
	"encoding/json"
	"fmt"
	"path/filepath"

	"formal-gates/internal/engine/definition"
)

// ExecutionRef identifies one physical execution of a business attempt. Native
// identities are evidence for this reference and never grant workflow authority.
type ExecutionRef struct {
	RunID       string  `json:"runId"`
	Task        TaskKey `json:"task"`
	Generation  uint64  `json:"generation"`
	AttemptID   string  `json:"attemptId"`
	ExecutionID string  `json:"executionId"`
}

func (r ExecutionRef) Validate() error {
	if r.RunID == "" || !r.Task.Valid() || r.Generation == 0 || r.AttemptID == "" || r.ExecutionID == "" {
		return fmt.Errorf("execution requires its complete issued reference")
	}
	return nil
}

// WorkerMaterial points to immutable input. Reading it grants no execution or
// workspace authority; those belong to the current ExecutionRef in State.
type WorkerMaterial struct {
	ActionID  string `json:"actionId"`
	AttemptID string `json:"attemptId"`
	Path      string `json:"path"`
	Digest    string `json:"digest"`
	ReadOnly  bool   `json:"readOnly"`
}

type ExecutionOperationKind string

// NativeHandle preserves the platform's exact handle without interpreting its
// payload. Only that platform's adapter reads the native fields.
type NativeHandle struct {
	Provider string          `json:"provider"`
	Payload  json.RawMessage `json:"payload"`
}

// Empty recognizes an unregistered handle in memory and after JSON recovery.
func (handle NativeHandle) Empty() bool {
	return handle.Provider == "" && (len(handle.Payload) == 0 || bytes.Equal(bytes.TrimSpace(handle.Payload), []byte("null")))
}

const (
	ExecutionStart   ExecutionOperationKind = "start"
	ExecutionObserve ExecutionOperationKind = "observe"
	ExecutionSend    ExecutionOperationKind = "send"
	ExecutionStop    ExecutionOperationKind = "stop"
)

// ExecutionOperation is a complete signed native operation. Request contains
// the original native request bytes; adapters translate it without interpreting
// tasks, retries, recovery, budgets, or the workflow frontier.
type ExecutionOperation struct {
	Ref           ExecutionRef           `json:"execution"`
	Kind          ExecutionOperationKind `json:"operation"`
	RequestDigest string                 `json:"requestDigest"`
	// SourceResult is the accepted semantic predecessor's digest.
	SourceResult string `json:"sourceResult,omitempty"`
	Provider     string `json:"provider"`
	// Parent identifies the native session that owns the child. It may be
	// managed by the execution platform. Independent runners leave it empty.
	Parent            string          `json:"parent"`
	Locator           string          `json:"locator"`
	Directory         string          `json:"directory"`
	Material          WorkerMaterial  `json:"material"`
	Choice            ExecutionChoice `json:"choice"`
	Workspace         string          `json:"workspace"`
	ReadOnly          bool            `json:"readOnly"`
	IndependentReview bool            `json:"independentReview,omitempty"`
	Reference         NativeHandle    `json:"reference"`
	Request           json.RawMessage `json:"request,omitempty"`
	MessageID         string          `json:"messageId,omitempty"`
	Message           string          `json:"message,omitempty"`
	ControlRequestID  string          `json:"controlRequestId,omitempty"`
	StartDelivery     uint64          `json:"startDelivery,omitempty"`
	StopDelivery      uint64          `json:"stopDelivery,omitempty"`
	Reason            string          `json:"reason,omitempty"`
}

type ExecutionObservationKind string

const (
	ExecutionStarted         ExecutionObservationKind = "started"
	ExecutionStartDeferred   ExecutionObservationKind = "start-deferred"
	ExecutionStartFailed     ExecutionObservationKind = "start-failed"
	ExecutionStartUncertain  ExecutionObservationKind = "start-uncertain"
	ExecutionNotStarted      ExecutionObservationKind = "not-started"
	ExecutionRunning         ExecutionObservationKind = "running"
	ExecutionEnded           ExecutionObservationKind = "ended"
	ExecutionUnobservable    ExecutionObservationKind = "unobservable"
	ExecutionMessageAccepted ExecutionObservationKind = "message-accepted"
	ExecutionStopAccepted    ExecutionObservationKind = "stop-accepted"
	ExecutionOperationError  ExecutionObservationKind = "operation-error"
	ExecutionTurnFailed      ExecutionObservationKind = "turn-failed"
	ExecutionTurnStarted     ExecutionObservationKind = "turn-started"
)

func (kind ExecutionObservationKind) Unavailable() bool {
	return kind == ExecutionUnobservable || kind == ExecutionStartUncertain
}

// FailureObservationKind classifies an original operation error without
// treating a send or stop error as evidence about the writer's lifetime.
func (kind ExecutionOperationKind) FailureObservationKind() ExecutionObservationKind {
	switch kind {
	case ExecutionStart:
		return ExecutionStartUncertain
	case ExecutionObserve:
		return ExecutionUnobservable
	case ExecutionSend, ExecutionStop:
		return ExecutionOperationError
	default:
		return ""
	}
}

type ExecutionEndCause string

const (
	ExecutionCompleted   ExecutionEndCause = "completed"
	ExecutionFailed      ExecutionEndCause = "failed"
	ExecutionInterrupted ExecutionEndCause = "interrupted"
	ExecutionCancelled   ExecutionEndCause = "cancelled"
)

// ExecutionObservation is an original native fact, shared by live callbacks and
// exact-source rereads. Ended means the native writer has actually stopped;
// acceptance of an interrupt or a semantic final answer is insufficient.
type ExecutionObservation struct {
	currentRead            bool
	sourcePrefix           executionSourcePrefix
	usageSourcePath        string
	usageSourceError       string
	Ref                    ExecutionRef             `json:"execution"`
	RequestDigest          string                   `json:"requestDigest"`
	EventID                string                   `json:"eventId"`
	Source                 string                   `json:"source"`
	Kind                   ExecutionObservationKind `json:"kind"`
	Operation              ExecutionOperationKind   `json:"operation,omitempty"`
	Reference              NativeHandle             `json:"reference"`
	Cause                  ExecutionEndCause        `json:"cause,omitempty"`
	Reason                 string                   `json:"reason,omitempty"`
	FailureClass           definition.FailureClass  `json:"failureClass,omitempty"`
	InheritedReviewContext bool                     `json:"inheritedReviewContext,omitempty"`
	FrozenWrite            *FrozenWrite             `json:"frozenWrite,omitempty"`
	TurnID                 string                   `json:"turnId,omitempty"`
	RetryOf                string                   `json:"retryOf,omitempty"`
	MessageID              string                   `json:"messageId,omitempty"`
	ControlRequestID       string                   `json:"controlRequestId,omitempty"`
	StartDelivery          uint64                   `json:"startDelivery,omitempty"`
	StopDelivery           uint64                   `json:"stopDelivery,omitempty"`
	StopNotSent            bool                     `json:"stopNotSent,omitempty"`
	// DeliveryID is present only when the native API exposes it. Source must
	// retain the original successful call; acceptance never implies a read.
	DeliveryID string `json:"deliveryId,omitempty"`
	// SourceResult is the original native semantic-result source path.
	SourceResult string `json:"sourceResult,omitempty"`
}

type executionSourcePrefix struct {
	path   string
	size   int
	digest string
}

// WithSourcePrefix attaches the complete records read for a live observation.
// The proof remains local to the read, outside the event and state encoding.
func (o ExecutionObservation) WithSourcePrefix(path string, size int, digest string) ExecutionObservation {
	o.sourcePrefix = executionSourcePrefix{path: path, size: size, digest: digest}
	return o
}

func (o ExecutionObservation) SourcePrefix() (int, string) {
	if o.Source != o.sourcePrefix.path || o.Kind != ExecutionStarted && o.Kind != ExecutionRunning && !o.StartBlocked() {
		return 0, ""
	}
	return o.sourcePrefix.size, o.sourcePrefix.digest
}

// StartBlocked identifies a refused parent delivery requiring a user decision
// before any replacement. The parent turn is its only usage source.
func (o ExecutionObservation) StartBlocked() bool {
	return o.Kind == ExecutionStartFailed && o.FailureClass == definition.FailureUserActionRequired
}

// DispatchComplete closes observation and settles usage for this dispatch.
// A verified pre-launch refusal has no child termination to wait for.
func (o *ExecutionObservation) DispatchComplete() bool {
	return o != nil && (o.Kind == ExecutionEnded || o.StartBlocked())
}

// WithUsageSource carries the native verifier's current read for the same admission.
func (o ExecutionObservation) WithUsageSource(path, reason string) ExecutionObservation {
	o.usageSourcePath, o.usageSourceError = path, reason
	return o
}

func (o ExecutionObservation) UsageSource() (path, reason string) {
	return o.usageSourcePath, o.usageSourceError
}

// WithCurrentRead marks a fact obtained by reading the current native source.
// The marker is local to that read and is never serialized as native evidence.
func (o ExecutionObservation) WithCurrentRead(current bool) ExecutionObservation {
	o.currentRead = current
	return o
}

func (o ExecutionObservation) IsCurrentRead() bool { return o.currentRead }

func (o ExecutionObservation) Validate() error {
	if err := o.Ref.Validate(); err != nil {
		return err
	}
	if o.RequestDigest == "" || o.EventID == "" || o.Source == "" {
		return fmt.Errorf("execution observation requires its original request and native source")
	}
	classifiedEnd := o.Kind == ExecutionEnded && (o.Cause == ExecutionFailed || o.Cause == ExecutionCompleted && o.FailureClass == definition.FailureTransientEngine)
	if w := o.FrozenWrite; w != nil && (o.Kind != ExecutionEnded ||
		o.Cause != ExecutionCompleted && o.Cause != ExecutionFailed || !filepath.IsAbs(w.Target) || w.RunID == "" || w.Material == "" || w.Revision == "") {
		return fmt.Errorf("frozen write requires an original terminal execution and confirmed target")
	}
	if o.FailureClass != "" && (!o.FailureClass.Valid() || o.Kind != ExecutionTurnFailed && !classifiedEnd && !o.StartBlocked()) {
		return fmt.Errorf("execution failure classification requires a blocked start, original turn failure or eligible termination")
	}
	if o.InheritedReviewContext && (o.Reference.Provider == "" ||
		o.Kind != ExecutionStarted && o.Kind != ExecutionRunning && o.Kind != ExecutionEnded) {
		return fmt.Errorf("inherited review context requires a verified native child observation")
	}
	if o.RetryOf != "" && o.Kind != ExecutionTurnStarted ||
		o.TurnID != "" && o.Kind != ExecutionEnded && o.Kind != ExecutionTurnFailed && o.Kind != ExecutionTurnStarted {
		return fmt.Errorf("native turn identity does not describe this observation")
	}
	if o.StopNotSent && (o.Kind != ExecutionOperationError || o.Operation != ExecutionStop || o.StopDelivery == 0) {
		return fmt.Errorf("undelivered stop requires its original delivery")
	}
	if o.Kind == ExecutionStartDeferred || o.StartBlocked() {
		if o.Operation != ExecutionStart || o.Reason == "" || o.StartDelivery == 0 || !o.Reference.Empty() {
			return fmt.Errorf("a refused start requires its original undelivered launch")
		}
		return nil
	}
	if o.StartDelivery != 0 {
		return fmt.Errorf("start delivery requires a verified undelivered start")
	}
	switch o.Kind {
	case ExecutionTurnFailed, ExecutionTurnStarted:
		if o.TurnID == "" || o.Cause != "" || o.EventID != o.turnEventID() ||
			o.Reference.Provider == "" || !json.Valid(o.Reference.Payload) {
			return fmt.Errorf("native turn requires its original identity and live execution handle")
		}
		if o.Kind == ExecutionTurnFailed && (o.Reason == "" || o.FailureClass != definition.FailureAgentRecoverable && o.FailureClass != definition.FailureTransientEngine) {
			return fmt.Errorf("failed native turn requires its original error and confirmed failure class")
		}
		if o.Kind == ExecutionTurnStarted && (o.RetryOf == "" || o.RetryOf == o.TurnID) {
			return fmt.Errorf("native continuation requires its failed and newly started turns")
		}
	case ExecutionStarted, ExecutionRunning:
		if o.Reference.Provider == "" || len(o.Reference.Payload) == 0 || !json.Valid(o.Reference.Payload) {
			return fmt.Errorf("started execution requires its original native handle")
		}
	case ExecutionEnded:
		switch o.Cause {
		case ExecutionCompleted, ExecutionFailed, ExecutionInterrupted, ExecutionCancelled:
		default:
			return fmt.Errorf("ended execution requires its native termination cause")
		}
	case ExecutionStartFailed, ExecutionStartUncertain, ExecutionUnobservable:
		if o.Reason == "" {
			return fmt.Errorf("execution observation requires its original error")
		}
	case ExecutionMessageAccepted:
		if o.MessageID == "" {
			return fmt.Errorf("message acceptance requires the original message identity")
		}
	case ExecutionStopAccepted:
		if o.ControlRequestID == "" {
			return fmt.Errorf("stop acceptance requires the original control request")
		}
	case ExecutionOperationError:
		if o.Reason == "" {
			return fmt.Errorf("operation error requires its original error")
		}
		if o.Operation != ExecutionSend && o.Operation != ExecutionStop || o.Operation == ExecutionSend && o.MessageID == "" || o.Operation == ExecutionStop && o.ControlRequestID == "" {
			return fmt.Errorf("operation error requires its original send or stop identity")
		}
	case ExecutionNotStarted:
	default:
		return fmt.Errorf("unknown execution observation %q", o.Kind)
	}
	return nil
}

func (o ExecutionObservation) turnEventID() string {
	return "native-turn:" + digestOfCanonical([]string{o.Ref.ExecutionID, string(o.Kind), o.TurnID})
}
