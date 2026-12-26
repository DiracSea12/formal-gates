package runstate

import (
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"formal-gates/internal/engine/persistence"
	developmentplan "formal-gates/internal/engine/plan"
	"formal-gates/internal/engine/workflow"
	"formal-gates/internal/settings"
)

// Observation carries the sampled inputs and the app's exact source reader.
type Observation struct {
	Facts        workflow.Facts
	Executions   []workflow.ExecutionObservation
	Receipts     []workflow.Event
	Costs        map[workflow.CostSourceRef]workflow.ResolvedCostSource
	Confirmation string
	Read         func() (workflow.Facts, error)
	// UserConfirmed reports that the user confirmed the submitted event at the host.
	UserConfirmed bool
}

func (o Observation) values() workflow.Observation {
	return workflow.Observation{
		Facts: o.Facts, Executions: o.Executions, Receipts: o.Receipts, Costs: o.Costs,
		Confirmation: o.Confirmation, At: time.Now().UTC(),
	}
}

func (o Observation) Fingerprint() (string, error) {
	var facts workflow.Facts
	if o.Read != nil {
		var err error
		facts, err = o.Read()
		if err != nil {
			return "", err
		}
	}
	return facts.Digest()
}

// Control connects workflow candidates to the one Store for a run.
type Control struct {
	store   *persistence.Store
	rules   *workflow.Engine
	sources Sources
}

func New(store *persistence.Store, config workflow.Config, sources Sources) (*Control, error) {
	if store == nil {
		return nil, fmt.Errorf("protocol: nil store")
	}
	config.Envelope = store.Envelope()
	rules, err := workflow.New(config)
	if err != nil {
		return nil, err
	}
	return &Control{store: store, rules: rules, sources: sources}, nil
}

func (r *Control) read() (workflow.Snapshot, error) {
	stored, err := r.original()
	if err != nil {
		return workflow.Snapshot{}, err
	}
	return r.decode(stored)
}

func (r *Control) Load() (workflow.Snapshot, error) {
	snapshot, err := r.read()
	if err != nil {
		return workflow.Snapshot{}, err
	}
	if snapshot.State == nil {
		return workflow.Snapshot{}, missingState()
	}
	return snapshot, nil
}

func (r *Control) ValidateSnapshot(revision uint64, state *workflow.State) (workflow.Snapshot, error) {
	if err := r.rules.ValidateState(state); err != nil {
		return workflow.Snapshot{}, err
	}
	return r.rules.Snapshot(revision, state), nil
}

func (r *Control) begin(input Observation) (*workflow.Evaluation, error) {
	before, err := r.read()
	if err != nil {
		return nil, err
	}
	return r.rules.Begin(before, input.values()), nil
}

func (r *Control) save(work *workflow.Evaluation, input Observation) error {
	proposal := work.Candidate()
	if proposal == nil {
		return nil
	}
	fingerprint, err := input.Facts.Digest()
	if err != nil {
		return err
	}
	content, err := workflow.EncodeState(proposal.State)
	if err != nil {
		return err
	}
	_, err = r.store.Save(persistence.Transaction{
		ExpectedRevision:    proposal.ExpectedRevision,
		ExpectedFingerprint: fingerprint,
		CollectFingerprint:  input.Fingerprint,
		Content:             json.RawMessage(content),
	})
	return err
}

func (r *Control) mutate(input Observation, change func(*workflow.Evaluation) error) error {
	work, replyErr := r.prepare(input, change)
	if work != nil {
		if err := r.save(work, input); err != nil {
			return err
		}
	}
	return replyErr
}

func (r *Control) InitWithMetadata(view *workflow.PlanningState, provider string, input Observation, id string, receipt *workflow.IntakeConfirmationReceipt, base, initial string, slice *workflow.SliceRunStart) error {
	if err := workflow.ValidateRunInitialization(view, provider); err != nil {
		return err
	}
	before, err := r.read()
	if err != nil {
		return err
	}
	values := r.values(input)
	work, err := r.evaluate(r.rules, before, nil, &values, func(work *workflow.Evaluation) error {
		return work.InitWithMetadata(view, provider, id, receipt, base, initial, slice)
	})
	if err != nil {
		return err
	}
	return r.save(work, input)
}

func (r *Control) Plan(input Observation) (*workflow.Plan, uint64, error) {
	var plan *workflow.Plan
	var revision uint64
	_, err := r.prepare(input, func(work *workflow.Evaluation) error {
		var err error
		plan, revision, err = work.Plan()
		return err
	})
	return plan, revision, err
}

func (r *Control) Project(input Observation) (workflow.Projection, error) {
	var projection workflow.Projection
	_, err := r.prepare(input, func(work *workflow.Evaluation) error {
		var err error
		projection, err = work.Project()
		return err
	})
	return projection, err
}

func (r *Control) ProjectSnapshot(snapshot workflow.Snapshot, input Observation) (workflow.Projection, error) {
	return r.projectSnapshot(snapshot, r.values(input))
}

// ProjectArchived projects a retained State without the configuration library
// or gate directories: its applied configuration is the one it ended with.
func (r *Control) ProjectArchived(snapshot workflow.Snapshot) (workflow.Projection, error) {
	values := r.values(Observation{})
	values.Control.Sources.Configuration, values.Control.Sources.RouteGates = false, false
	return r.projectSnapshot(snapshot, values)
}

func (r *Control) projectSnapshot(snapshot workflow.Snapshot, values workflow.Observation) (workflow.Projection, error) {
	var projection workflow.Projection
	_, err := r.evaluate(r.rules, snapshot, nil, &values, func(work *workflow.Evaluation) error {
		var err error
		projection, err = work.Project()
		return err
	})
	return projection, err
}

func (r *Control) Freshness(request workflow.RequestID) (string, error) {
	snapshot, err := r.read()
	if err != nil {
		return "", err
	}
	return snapshot.Freshness(request)
}

// ValidateConfigurationWrite returns the original snapshot used for the check.
// The caller holds the run window and, for a child, supplies its locked parent.
func (r *Control) ValidateConfigurationWrite(name string, before *settings.Configuration, after settings.Configuration, parent *workflow.Snapshot) (workflow.Snapshot, []string, []string, error) {
	snapshot, err := r.Load()
	if err != nil {
		return workflow.Snapshot{}, nil, nil, err
	}
	values := r.values(Observation{})
	if parent != nil {
		values.Control.Parent = &workflow.ParentRead{RunID: parent.State.RunID, Snapshot: *parent}
	}
	var nodes, gates []string
	_, err = r.evaluate(r.rules, snapshot, nil, &values, func(work *workflow.Evaluation) error {
		var err error
		nodes, gates, err = work.ValidateConfigurationWrite(name, before, after)
		return err
	})
	return snapshot, nodes, gates, err
}

func (r *Control) ChildPlanPreview(gates []string) (*developmentplan.RouteDecision, error) {
	var preview *developmentplan.RouteDecision
	_, err := r.prepare(Observation{}, func(work *workflow.Evaluation) error {
		var err error
		preview, err = work.ChildPlanPreview(gates)
		return err
	})
	return preview, err
}

func (r *Control) ChildPlanRequest(explicit bool) (*workflow.Event, error) {
	var event *workflow.Event
	_, err := r.prepare(Observation{}, func(work *workflow.Evaluation) error {
		var err error
		event, err = work.ChildPlanRequest(explicit)
		return err
	})
	return event, err
}

func (r *Control) CheckResult(result *workflow.WorkerResultPayload) error {
	_, err := r.prepare(Observation{}, func(work *workflow.Evaluation) error {
		return work.CheckResult(result)
	})
	return err
}

func (r *Control) PreviewValidationRequest(request *workflow.ValidationRequest, revision uint64) (*workflow.ValidationRequest, error) {
	work, err := r.begin(Observation{})
	if err != nil {
		return nil, err
	}
	return work.PreviewValidationRequest(request, revision)
}

func (r *Control) NodeContinuationPreview(target string) (workflow.NodeContinuationPreview, error) {
	var preview workflow.NodeContinuationPreview
	_, err := r.prepare(Observation{}, func(work *workflow.Evaluation) error {
		var err error
		preview, err = work.NodeContinuationPreview(target)
		return err
	})
	return preview, err
}

func (r *Control) OwnerCostFacts() (string, string, string, *workflow.OwnerUsageBaseline, bool, bool) {
	work, err := r.begin(Observation{})
	if err != nil {
		return "", "", "", nil, false, false
	}
	return work.OwnerCostFacts()
}

func (r *Control) RecordedEvent(event workflow.Event) (workflow.Acceptance, bool, error) {
	if err := event.Validate(); err != nil {
		return workflow.Acceptance{}, false, err
	}
	work, err := r.begin(Observation{})
	if err != nil {
		return workflow.Acceptance{}, false, err
	}
	return work.RecordedEvent(event)
}

func (r *Control) Submit(event workflow.Event, input Observation) (workflow.Acceptance, error) {
	accepted, _, err := r.Admit(event, input)
	return accepted, err
}

// RecordReceipts admits the native receipts of effects that ended together in
// one commit.
func (r *Control) RecordReceipts(receipts []workflow.Event) error {
	last := len(receipts) - 1
	_, err := r.Submit(receipts[last], Observation{Receipts: receipts[:last]})
	return err
}

// Admit identifies new persistence separately from recorded event replay.
func (r *Control) Admit(event workflow.Event, input Observation) (workflow.Acceptance, bool, error) {
	if err := event.Validate(); err != nil {
		return workflow.Acceptance{}, false, err
	}
	var accepted workflow.Acceptance
	var admitted bool
	work, err := r.prepare(input, func(work *workflow.Evaluation) error {
		prepared, replayed, err := work.PrepareSubmission(event)
		admitted = prepared.RequiresAdmission()
		if err != nil || !admitted {
			accepted = replayed
			return err
		}
		accepted, err = work.AdmitSubmission(prepared, input.UserConfirmed)
		return err
	})
	if err != nil || !admitted {
		return accepted, false, err
	}
	if err := r.save(work, input); err != nil {
		return workflow.Acceptance{}, false, err
	}
	return accepted, true, nil
}

func (r *Control) Drive(input Observation) (*workflow.Plan, uint64, error) {
	rules := r.rules.ForDrive()
	values := r.values(input)
	for {
		stored, err := r.original()
		if err != nil {
			return nil, 0, err
		}
		nextStep(&values)
		var plan *workflow.Plan
		var admission workflow.Admission
		var budgetWaiting bool
		work, err := r.evaluateStored(rules, stored, &values, func(work *workflow.Evaluation) error {
			var err error
			plan, admission, budgetWaiting, err = work.DriveStep()
			return err
		})
		if err != nil {
			return nil, stored.Revision, err
		}
		if work.Candidate() != nil {
			if err := r.save(work, input); err != nil {
				return nil, stored.Revision, err
			}
			continue
		}
		if plan.Next.Kind != workflow.KindReady {
			return plan, stored.Revision, nil
		}
		nextStep(&values)
		issued, _, err := r.issue(rules, plan, admission, input, &values)
		if err != nil {
			var rejected *workflow.RejectedError
			if errors.As(err, &rejected) && rejected.Code == workflow.CodeGuardAllowanceBlocked && budgetWaiting {
				return plan, stored.Revision, nil
			}
			return nil, stored.Revision, err
		}
		if len(issued) == 0 {
			return plan, stored.Revision, nil
		}
	}
}

func nextStep(values *workflow.Observation) {
	values.At = time.Now().UTC()
	values.Control.Parent = nil
	values.Executables = nil
}

func (r *Control) IssueFromPlan(plan *workflow.Plan, admission workflow.Admission, input Observation) (workflow.IssuedSet, uint64, error) {
	values := r.values(input)
	return r.issue(r.rules, plan, admission, input, &values)
}

func (r *Control) issue(rules *workflow.Engine, plan *workflow.Plan, admission workflow.Admission, input Observation, values *workflow.Observation) (workflow.IssuedSet, uint64, error) {
	stored, err := r.original()
	if err != nil {
		return nil, 0, err
	}
	var issued workflow.IssuedSet
	var revision uint64
	work, err := r.evaluateStored(rules, stored, values, func(work *workflow.Evaluation) error {
		var err error
		issued, revision, err = work.IssueFromPlan(plan, admission)
		return err
	})
	if err != nil {
		return nil, revision, err
	}
	if err := r.save(work, input); err != nil {
		return nil, 0, err
	}
	return issued, revision, nil
}

func (r *Control) RecordIntakeReceipt(receipt workflow.IntakeReceipt, input Observation) (uint64, error) {
	var revision uint64
	work, err := r.prepare(input, func(work *workflow.Evaluation) error {
		var err error
		revision, err = work.RecordIntakeReceipt(receipt)
		return err
	})
	if err != nil {
		return 0, err
	}
	if err := r.save(work, input); err != nil {
		return 0, err
	}
	return revision, nil
}

func (r *Control) ReserveExecution(actionID, parent string, input Observation) (workflow.ExecutionRef, uint64, error) {
	var ref workflow.ExecutionRef
	var revision uint64
	work, replyErr := r.prepare(input, func(work *workflow.Evaluation) error {
		var err error
		ref, revision, err = work.ReserveExecution(actionID, parent)
		return err
	})
	if work == nil {
		return workflow.ExecutionRef{}, 0, replyErr
	}
	if err := r.save(work, input); err != nil {
		if ref == (workflow.ExecutionRef{}) {
			return ref, work.Candidate().ExpectedRevision, err
		}
		return ref, 0, err
	}
	return ref, revision, replyErr
}

func (r *Control) ClaimExecution(operation workflow.ExecutionOperation, input Observation) (bool, uint64, error) {
	var claimed bool
	var revision uint64
	work, replyErr := r.prepare(input, func(work *workflow.Evaluation) error {
		var err error
		claimed, revision, err = work.ClaimExecution(operation)
		return err
	})
	if work == nil {
		return false, 0, replyErr
	}
	if err := r.save(work, input); err != nil {
		return false, 0, err
	}
	return claimed, revision, replyErr
}

func (r *Control) WithdrawRunnerStart(ref workflow.ExecutionRef, reason string) error {
	return r.mutate(Observation{}, func(work *workflow.Evaluation) error { return work.WithdrawRunnerStart(ref, reason) })
}

func (r *Control) IssueNativeCommand(command workflow.NativeCommand) error {
	input := Observation{}
	work, err := r.prepare(input, func(work *workflow.Evaluation) error { return work.IssueNativeCommand(command) })
	if err != nil {
		return err
	}
	return r.save(work, input)
}

func (r *Control) ClaimNativeCommand(actionID, provider, parent string, delivery workflow.NativeCommandDelivery) (*workflow.NativeCommand, error) {
	input := Observation{}
	var command *workflow.NativeCommand
	work, err := r.prepare(input, func(work *workflow.Evaluation) error {
		var err error
		command, err = work.ClaimNativeCommand(actionID, provider, parent, delivery)
		return err
	})
	if err != nil {
		return nil, err
	}
	if err := r.save(work, input); err != nil {
		return nil, err
	}
	return command, nil
}

func (r *Control) CompleteNativeCommand(original workflow.HostActionIntent, source string, result json.RawMessage) (bool, error) {
	input := Observation{}
	var completed bool
	work, err := r.prepare(input, func(work *workflow.Evaluation) error {
		var err error
		completed, err = work.CompleteNativeCommand(original, source, result)
		return err
	})
	if err != nil {
		return false, err
	}
	return completed, r.save(work, input)
}

func (r *Control) ClaimExecutionStop(operation workflow.ExecutionOperation) (uint64, error) {
	input := Observation{}
	var revision uint64
	work, err := r.prepare(input, func(work *workflow.Evaluation) error {
		var err error
		revision, err = work.ClaimExecutionStop(operation)
		return err
	})
	if err != nil {
		return 0, err
	}
	if err := r.save(work, input); err != nil {
		return 0, err
	}
	return revision, nil
}

func (r *Control) ClaimExecutionTurn(fact workflow.ExecutionObservation) (workflow.ExecutionTurnDirective, error) {
	var directive workflow.ExecutionTurnDirective
	err := r.mutate(Observation{}, func(work *workflow.Evaluation) error {
		var err error
		directive, err = work.ClaimExecutionTurn(fact)
		return err
	})
	if err != nil {
		return workflow.ExecutionTurnDirective{}, err
	}
	return directive, nil
}

func (r *Control) SignChildWorkspace(input Observation) (bool, error) {
	var signed bool
	work, err := r.prepare(input, func(work *workflow.Evaluation) error {
		var err error
		signed, err = work.SignChildWorkspace()
		return err
	})
	if err != nil {
		return false, err
	}
	if err := r.save(work, input); err != nil {
		return false, err
	}
	return signed, nil
}

func (r *Control) WithdrawNativeEffect(actionID string, observation workflow.HostActionObservation, input Observation) (bool, error) {
	var changed bool
	err := r.mutate(input, func(work *workflow.Evaluation) error {
		err := work.WithdrawNativeEffect(actionID, observation)
		changed = work.Candidate() != nil
		return err
	})
	return err == nil && changed, err
}

func (r *Control) RecordCandidatePromotion(actionID string, proof workflow.CandidatePromotionReceipt, input Observation) error {
	work, err := r.begin(input)
	if err != nil {
		return err
	}
	event, err := work.CandidatePromotionEvent(actionID, proof)
	if err != nil {
		return err
	}
	_, err = r.Submit(event, input)
	return err
}

func (r *Control) QueueTaskMessage(action, text string, revision uint64, input Observation) (workflow.TaskMessage, error) {
	var message workflow.TaskMessage
	work, err := r.prepare(input, func(work *workflow.Evaluation) error {
		var err error
		message, err = work.QueueTaskMessage(action, text, revision)
		return err
	})
	if err != nil {
		return message, err
	}
	return message, r.save(work, input)
}

func (r *Control) ClaimTaskMessage(ref workflow.ExecutionRef, input Observation, begin bool, selected string, receive func() bool) (*workflow.TaskMessage, error) {
	var message *workflow.TaskMessage
	var claimed string
	work, err := r.prepare(input, func(work *workflow.Evaluation) error {
		var err error
		message, err = work.PrepareTaskMessageClaim(ref, begin, selected)
		if err != nil || message == nil {
			return err
		}
		if claimed == "" {
			if receive != nil && !receive() {
				message = nil
				return nil
			}
			claimed = message.ID
		}
		message, err = work.AdmitTaskMessageClaim(claimed)
		return err
	})
	if err != nil {
		return nil, err
	}
	if err := r.save(work, input); err != nil {
		return nil, err
	}
	return message, nil
}

func (r *Control) AcceptPreparedSnapshot(parent *workflow.State, input Observation) error {
	return r.mutate(input, func(work *workflow.Evaluation) error {
		return work.AcceptPreparedSnapshot(parent)
	})
}

func (r *Control) AcceptSliceReceipt(receipt workflow.SliceReceipt, input Observation) error {
	return r.mutate(input, func(work *workflow.Evaluation) error {
		return work.AcceptSliceReceipt(receipt)
	})
}

func (r *Control) ActivateChild(parent *workflow.State, input Observation) error {
	return r.mutate(input, func(work *workflow.Evaluation) error {
		return work.ActivateChild(parent)
	})
}

func (r *Control) BeginCleanup(input Observation, related ...*workflow.State) error {
	return r.mutate(input, func(work *workflow.Evaluation) error {
		return work.BeginCleanup(related...)
	})
}

func (r *Control) BindCostSources(owner workflow.OwnerCostBinding, tokenCap *int64, input Observation) error {
	return r.mutate(input, func(work *workflow.Evaluation) error {
		return work.BindCostSources(owner, tokenCap)
	})
}

func (r *Control) CancelChild(parent *workflow.State, input Observation) error {
	return r.mutate(input, func(work *workflow.Evaluation) error {
		return work.CancelChild(parent)
	})
}

func (r *Control) CancelReplacedChild(parent *workflow.State, input Observation) error {
	return r.mutate(input, func(work *workflow.Evaluation) error {
		return work.CancelReplacedChild(parent)
	})
}

func (r *Control) CheckpointSlice(snapshot, tree string, owner *workflow.OwnerCost, endedAt string, input Observation) error {
	return r.mutate(input, func(work *workflow.Evaluation) error {
		return work.CheckpointSlice(snapshot, tree, owner, endedAt)
	})
}

func (r *Control) CleanupReplacedTargets(input Observation) error {
	return r.mutate(input, func(work *workflow.Evaluation) error {
		return work.CleanupReplacedTargets()
	})
}

func (r *Control) ConfirmTaskMessageRead(ref workflow.ExecutionRef, id string, input Observation) error {
	return r.mutate(input, func(work *workflow.Evaluation) error {
		return work.ConfirmTaskMessageRead(ref, id)
	})
}

func (r *Control) FreezeAbortedSlice(endedAt string, input Observation) error {
	return r.mutate(input, func(work *workflow.Evaluation) error {
		return work.FreezeAbortedSlice(endedAt)
	})
}

func (r *Control) MarkOwnerOverlapped(input Observation) error {
	return r.mutate(input, func(work *workflow.Evaluation) error {
		return work.MarkOwnerOverlapped()
	})
}

func (r *Control) OpenPromotion(p workflow.PromotionParameters, input Observation) error {
	return r.mutate(input, func(work *workflow.Evaluation) error {
		return work.OpenPromotion(p)
	})
}

func (r *Control) PrepareChildren(sourceDigest string, input Observation) error {
	return r.mutate(input, func(work *workflow.Evaluation) error {
		return work.PrepareChildren(sourceDigest)
	})
}

func (r *Control) RecordChildControl(child *workflow.State, input Observation) error {
	return r.mutate(input, func(work *workflow.Evaluation) error {
		return work.RecordChildControl(child)
	})
}

func (r *Control) RecordOwnerCost(entry workflow.OwnerCost, input Observation) error {
	return r.mutate(input, func(work *workflow.Evaluation) error {
		return work.RecordOwnerCost(entry)
	})
}

func (r *Control) RecordPreparedChildren(children []*workflow.State, input Observation) error {
	return r.mutate(input, func(work *workflow.Evaluation) error {
		return work.RecordPreparedChildren(children)
	})
}

func (r *Control) RecordTaskMessage(message workflow.TaskMessage, fingerprint Observation) error {
	return r.mutate(fingerprint, func(work *workflow.Evaluation) error {
		return work.RecordTaskMessage(message)
	})
}

func (r *Control) ReleaseChildren(children []*workflow.State, input Observation) error {
	return r.mutate(input, func(work *workflow.Evaluation) error {
		return work.ReleaseChildren(children)
	})
}

func (r *Control) SealTerminal(delivered string, input Observation) error {
	return r.mutate(input, func(work *workflow.Evaluation) error {
		return work.SealTerminal(delivered)
	})
}

func (r *Control) SyncParentRequirement(parent *workflow.State, input Observation) error {
	return r.mutate(input, func(work *workflow.Evaluation) error {
		return work.SyncParentRequirement(parent)
	})
}

func (r *Control) SyncParentReset(parent *workflow.State, input Observation) error {
	return r.mutate(input, func(work *workflow.Evaluation) error {
		return work.SyncParentReset(parent)
	})
}

func (r *Control) WithdrawTaskMessages(action, attempt string, ids []string, reason string, revision uint64, fingerprint Observation) error {
	return r.mutate(fingerprint, func(work *workflow.Evaluation) error {
		return work.WithdrawTaskMessages(action, attempt, ids, reason, revision)
	})
}
