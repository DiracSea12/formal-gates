package app

import (
	"cmp"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"maps"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"syscall"

	"formal-gates/internal/app/runstate"
	"formal-gates/internal/engine/definition"

	"formal-gates/internal/engine/qa"
	"formal-gates/internal/engine/vcs"
	"formal-gates/internal/engine/workflow"
	proofcodec "formal-gates/internal/harness/proof"
)

// driveNative observes and completes this run's finite native intents inside
// the native window shared by Drive, promotion and revoking decisions. Submit
// uses the same typed admission after ordinary execution
// and observation of an operation whose process response was lost.
// window is the caller's write window, or nil when the caller has none.
// Child workspace preparation releases it before an unestablished start.
func (f *Application) driveNative(window *heldWindow) (bool, error) {
	snap, err := f.engine.Load()
	if err != nil {
		return false, err
	}
	if f.vcs == nil || snap.State.NativeRoot == "" {
		return false, nil
	}
	ids := slices.Sorted(maps.Keys(snap.State.PendingHostActions))
	slices.SortStableFunc(ids, func(a, b string) int {
		return cmp.Compare(snap.State.PendingHostActions[a].Revision, snap.State.PendingHostActions[b].Revision)
	})
	// Ended checks share one commit.
	if receipts := f.endedCheckReceipts(snap.State, ids); len(receipts) != 0 {
		return true, f.engine.RecordReceipts(receipts)
	}
	// Observe every retained call before a writer can change its native prefix.
	for _, execute := range []bool{false, true} {
		for _, id := range ids {
			intent := snap.State.PendingHostActions[id]
			if intent.Adapter == nil {
				continue
			}
			operation := intent.Adapter.Operation
			if operation != "op.workspace" && operation != "op.candidate" && operation != "op.cleanup" && operation != "op.check" {
				continue
			}
			var progressed bool
			var err error
			if intent.Step == "children.workspace" {
				progressed, err = f.driveChildWorkspace(window, intent, execute)
			} else {
				progressed, err = f.completeNativeIntent(snap.State, intent, execute)
			}
			if err != nil || progressed {
				return progressed, err
			}
			if intent.Step == "children.workspace" && window.held() {
				reloaded, loadErr := f.engine.Load()
				if loadErr != nil {
					return false, loadErr
				}
				snap = reloaded
			}

		}
	}
	return false, nil
}

// completeNativeIntent uses the caller's existing native window and original
// typed receipt admission for both execution and lost-response observation.
func (f *Application) completeNativeIntent(state *workflow.State, intent workflow.HostActionIntent, execute bool) (bool, error) {
	operation, id := intent.Adapter.Operation, intent.ActionID
	if receipt, known := state.HostActionReceipts[id]; known && receipt.Status == workflow.HostActionStatusExecuted {
		return false, nil
	}
	if execute {
		if !state.NativeActionWritable(intent, f.definition) {
			return false, nil
		}
	}
	evidence, complete, err := f.nativeEvidence(state, intent, execute)
	if err == nil && evidence.committed {
		// The project history holds the commit even if the run no longer wants
		// the operation, so its workspace and receipt still follow.
		evidence, complete, err = f.nativeEvidence(state, intent, true)
	}
	if err != nil {
		if operation == "op.check" {
			directory := f.checkDirectory(id)
			if claimed, claimErr := proofcodec.JobClaimed(directory); claimErr != nil {
				return false, errors.Join(err, claimErr)
			} else if claimed {
				event, eventErr := workflow.NewAdapterHostActionReceiptEvent(workflow.EventID("native:UNKNOWN:"+id), id, operation, state.RunProvider, intent.Correlation, intent.PayloadDigest, workflow.HostActionStatusUnknown, "", "", map[string]any{})
				if eventErr == nil {
					_, eventErr = f.engine.Submit(event, runstate.Observation{})
				}
				return false, errors.Join(err, eventErr)
			}
		}
		return false, err
	}
	if !complete {
		if operation == "op.check" && evidence.observedEffect {
			return false, nil
		}
		withdrawal, err := state.NativeWithdrawal(intent, f.definition)
		if err != nil || withdrawal == nil {
			return false, err
		}
		if withdrawal.Promotion != nil {
			prefix, err := f.promotionPrefix(state, *withdrawal.Promotion)
			if err != nil {
				return false, err
			}
			return f.engine.WithdrawNativeEffect(id, workflow.HostActionObservation{Promotion: &prefix}, f.promotionObservation(prefix, f.observePromotion))
		}
		// A check without a receipt may be launching; a recorded failure proves
		// that it never ran.
		if withdrawal.RequiresUnclaimedCheck && len(state.HostActionFailures[id]) == 0 {
			directory := f.checkDirectory(id)
			if claimed, err := proofcodec.JobClaimed(directory); err != nil || claimed {
				return false, err
			}
			for _, name := range []string{"request.json", "exit.json"} {
				if _, err := os.Stat(filepath.Join(directory, name)); err == nil {
					return false, nil
				} else if !os.IsNotExist(err) {
					return false, err
				}
			}
		}
		resource, err := f.observeResource(state, intent)
		if err != nil {
			return false, err
		}
		resource.CheckUnclaimed = withdrawal.RequiresUnclaimedCheck
		return f.engine.WithdrawNativeEffect(id, workflow.HostActionObservation{Resource: &resource}, runstate.Observation{})
	}
	event, err := evidence.receipt(state, intent)
	if err != nil {
		return false, err
	}
	_, err = f.engine.Submit(event, evidence.observation)
	return err == nil, err
}

// receipt is the event of a completed intent.
func (r nativeResult) receipt(state *workflow.State, intent workflow.HostActionIntent) (workflow.Event, error) {
	values, err := r.fields()
	if err != nil {
		return workflow.Event{}, err
	}
	return workflow.NewAdapterHostActionReceiptEvent(workflow.EventID("native:"+intent.ActionID), intent.ActionID, intent.Adapter.Operation, state.RunProvider, intent.Correlation, intent.PayloadDigest, workflow.HostActionStatusExecuted, "", "", values)
}

func (f *Application) observeResource(s *workflow.State, intent workflow.HostActionIntent) (workflow.ResourceObservation, error) {
	var resource workflow.NativeResource
	var integration *workflow.IntegrationParameters
	var integrationBase string
	var paths []string
	if intent.Adapter.Operation == "op.check" {
		var p workflow.CheckParameters
		if err := decodeNativeParams(intent, &p); err != nil {
			return workflow.ResourceObservation{}, err
		}
		resource = s.NativeResources[p.WorkspaceID]
	} else if intent.Adapter.Operation == "op.workspace" {
		var p workflow.WorkspaceParameters
		if err := decodeNativeParams(intent, &p); err != nil {
			return workflow.ResourceObservation{}, err
		}
		resource = p.Resource
	} else {
		var p workflow.CandidateParameters
		if err := decodeNativeParams(intent, &p); err != nil {
			return workflow.ResourceObservation{}, err
		}
		resource = s.NativeResources[p.WorkspaceID]
		integration, integrationBase = p.Integration, p.Base
		paths = p.Paths
	}
	registered := s.NativeResources[resource.ID]
	resourceMatches := registered == resource
	if intent.Adapter.Operation == "op.workspace" {
		resourceMatches = workflow.SameWorkspaceInput(registered, resource)
	}
	if resource.ID == "" || !resourceMatches {
		return workflow.ResourceObservation{}, fmt.Errorf("native observation has no original registered resource")
	}
	o := workflow.ResourceObservation{ParametersDigest: intent.PayloadDigest, Resource: resource}

	var err error
	// A borrowed root is the project itself and has no registered handle.
	o.WorktreeExists = resource.Borrowed
	if !resource.Borrowed {
		o.WorktreeExists, err = f.vcs.WorkspaceExists(resource.Path, resource.Handle)
		if err != nil {
			return o, err
		}
	}
	if resource.Ref != "" {
		o.RefIdentity, err = f.vcs.Ref(resource.Ref)
		if err != nil {
			return o, err
		}
	}

	if o.WorktreeExists {
		native := f.resourceWorkspace(s, resource).WithDeliveryPaths(paths)
		var prefix workflow.PromotionObservation
		var err error
		if integration != nil {
			prefix.Head, err = native.Resolve()
			if err != nil {
				return o, err
			}
			prefix.Tree, err = native.TreeDigest(prefix.Head)
			if err != nil {
				return o, err
			}
			observation, err := native.ObserveIntegration(integrationBase, integration.Incoming)
			if err != nil {
				return o, err
			}
			o.Merge = integrationProof(workflow.CandidateParameters{Base: integrationBase, Integration: integration}, observation)

		} else {
			prefix, err = observeNativePrefix(native)
		}
		if err != nil {
			return o, err
		}
		if err := native.IsAncestorOrEqual(resource.Source, prefix.Head); err != nil {
			return o, err
		}
		o.Prefix = &prefix
	}
	return o, nil
}

type nativeResult struct {
	// A precise native effect can precede its local ref or workspace finish.
	// This observation never admits a receipt or authorizes another writer.
	observedEffect bool
	// The commit of the operation is in the history, while its local ref or
	// workspace still has to follow.
	committed   bool
	observation runstate.Observation
	Workspace   *workflow.WorkspaceEvidence
	Candidate   *workflow.CandidateEvidence
	Cleanup     *workflow.WorkspaceCleanupReceipt
	Check       *workflow.CheckEvidence
}

func (r nativeResult) fields() (map[string]any, error) {
	switch {
	case r.Check != nil:
		return evidenceFields(r.Check)
	case r.Workspace != nil:
		return evidenceFields(r.Workspace)
	case r.Candidate != nil:
		return evidenceFields(r.Candidate)
	case r.Cleanup != nil:
		return evidenceFields(r.Cleanup)
	default:
		return nil, fmt.Errorf("completed native operation has no evidence")
	}
}

func evidenceFields(value any) (map[string]any, error) {
	data, err := json.Marshal(value)
	if err != nil {
		return nil, err
	}
	var result map[string]any
	err = json.Unmarshal(data, &result)
	return result, err
}
func decodeNativeParams(intent workflow.HostActionIntent, out any) error {
	data, err := json.Marshal(intent.Adapter.Params)
	if err != nil {
		return err
	}
	return json.Unmarshal(data, out)
}
func (f *Application) nativeEvidence(s *workflow.State, intent workflow.HostActionIntent, mayWrite bool) (result nativeResult, complete bool, err error) {
	invoked := false
	defer func() {
		if err == nil || !invoked {
			return
		}
		executionErr := err
		observed, done, observationErr := f.nativeEvidence(s, intent, false)
		if observationErr == nil && done {
			result, complete, err = observed, true, nil
			return
		}
		if observationErr == nil && (observed.observedEffect || observed.committed) {
			// Keep the original error and responsibility until its authorized
			// local continuation produces the complete typed evidence.
			return
		}
		status, class, reason := workflow.HostActionStatusFailed, definition.FailureUserActionRequired, executionErr.Error()
		if observationErr != nil {
			status, class, reason = workflow.HostActionStatusUnknown, "", ""
		} else {
			var errno syscall.Errno
			if errors.As(executionErr, &errno) && errno.Temporary() {
				class = definition.FailureTransientEngine
			}
		}
		event, receiptErr := workflow.NewAdapterHostActionReceiptEvent(workflow.EventID("native:"+status+":"+intent.ActionID), intent.ActionID, intent.Adapter.Operation, s.RunProvider, intent.Correlation, intent.PayloadDigest, status, class, reason, map[string]any{})
		if receiptErr == nil {
			_, receiptErr = f.engine.Submit(event, runstate.Observation{})
		}
		err = errors.Join(executionErr, observationErr, receiptErr)
	}()
	switch intent.Adapter.Operation {
	case "op.check":
		return f.checkEvidence(s, intent, mayWrite, &invoked)
	case "op.workspace":
		var p workflow.WorkspaceParameters
		if err := decodeNativeParams(intent, &p); err != nil {
			return nativeResult{}, false, err
		}
		r := p.Resource
		registered, ok := s.NativeResources[r.ID]
		if !ok || !workflow.SameWorkspaceInput(registered, r) {
			return nativeResult{}, false, fmt.Errorf("workspace intent is not the registered resource")
		}
		if p.Start != "" {
			return f.startWorkspace(s, intent, p, mayWrite, &invoked)
		}
		if r.Borrowed {
			native := f.resourceWorkspace(s, r)
			ready, err := native.PrepareEditing(false)
			if err != nil {
				return nativeResult{}, false, err
			}
			if !ready {
				if !mayWrite {
					return nativeResult{}, false, nil
				}
				if err := f.admission.write(func() error { invoked = true; _, err := native.PrepareEditing(true); return err }); err != nil {
					return nativeResult{}, false, err
				}
			}
			head, err := native.Resolve()
			if err != nil {
				return nativeResult{}, false, err
			}
			if head != r.Source {
				return nativeResult{}, false, fmt.Errorf("borrowed workspace differs from its admitted source")
			}
			if complete, err := f.injectRequirements(s, p, mayWrite, &invoked); err != nil || !complete {
				return nativeResult{}, false, err
			}
			digest, err := native.TreeDigest(head)
			if err != nil {
				return nativeResult{}, false, err
			}
			ownership, err := workspaceInputOwnership(native.Root())
			r.Identity, r.Status = head, "READY"
			return nativeResult{Workspace: &workflow.WorkspaceEvidence{ParametersDigest: intent.PayloadDigest, Resource: r, Digest: digest, SourceDigest: digest, InputOwnership: ownership}}, err == nil, err
		}
		exists, err := f.observeWorktree(r.Path, r.Source, r.Handle)
		if err != nil {
			return nativeResult{}, false, err
		}
		if !exists {
			if !mayWrite {
				return f.incompleteWorkspaceEvidence(s, intent, r)
			}
			if err := f.admission.write(func() error {
				invoked = true
				return f.vcs.CreateWorkspace(r.Path, r.Source, nativeOperation("workspace", s, intent), r.Handle)
			}); err != nil {
				return nativeResult{}, false, err
			}
		}
		if complete, err := f.injectRequirements(s, p, mayWrite, &invoked); err != nil || !complete {
			if err != nil {
				return nativeResult{}, false, err
			}
			return f.incompleteWorkspaceEvidence(s, intent, r)
		}
		if complete, err := f.ensureRef(r.Ref, r.Source, mayWrite, &invoked); err != nil || !complete {
			if err != nil {
				return nativeResult{}, false, err
			}
			return f.incompleteWorkspaceEvidence(s, intent, r)
		}
		r.Identity, err = f.vcs.At(r.Path, r.Handle).Resolve()
		if err != nil {
			return nativeResult{}, false, err
		}
		r.Status = "READY"
		digest, err := f.vcs.TreeDigest(r.Identity)
		if err != nil {
			return nativeResult{}, false, err
		}
		sourceDigest, err := f.vcs.TreeDigest(r.Source)
		if err != nil {
			return nativeResult{}, false, err
		}
		if sourceDigest != digest {
			return nativeResult{}, false, fmt.Errorf("native workspace does not preserve complete source values")
		}
		return nativeResult{Workspace: &workflow.WorkspaceEvidence{ParametersDigest: intent.PayloadDigest, Resource: r, Digest: digest, SourceDigest: sourceDigest}}, true, nil
	case "op.candidate":
		return f.candidateEvidence(s, intent, mayWrite, &invoked)
	case "op.cleanup":
		var p workflow.CleanupParameters
		if err := decodeNativeParams(intent, &p); err != nil {
			return nativeResult{}, false, err
		}
		if mayWrite && p.Checkpoint == nil && !s.ResetPending() && !s.RebuildingChildren() {
			if err := f.freezeCleanupSummary(s); err != nil {
				return nativeResult{}, false, err
			}
		}
		// Rebuilding children can leave work running on retained resources.
		if release := f.dependencies.ReleaseExecutionParent; mayWrite && release != nil && len(s.ActiveAttempts()) == 0 {
			release(f.stateDir)
		}
		observedEffect := false
		for i, r := range p.Resources {
			registered, ok := s.NativeResources[r.ID]
			if !ok || registered != r {
				return nativeResult{}, false, fmt.Errorf("cleanup intent does not match its registered resource")
			}

			if r.Borrowed {
				r.Status = "CLEANED"
				p.Resources[i] = r
				observedEffect = true
				continue
			}
			if vcs.SamePath(r.Path, f.root) {
				return nativeResult{}, false, fmt.Errorf("refusing to delete the project workspace")
			}
			absent, err := f.vcs.WorkspaceAbsent(r.Path, r.Handle)
			if err != nil {
				return nativeResult{}, false, err
			}
			observedEffect = observedEffect || absent
			if !absent {
				if !mayWrite {
					removed, err := f.vcs.ObservedWorkspaceCleanup(r.Source, nativeOperation("cleanup", s, intent), r.Handle)
					if err != nil {
						return nativeResult{}, false, err
					}
					observedEffect = observedEffect || removed
					return nativeResult{observedEffect: observedEffect}, false, nil
				}
				if err := f.admission.write(func() error {
					invoked = true
					return f.vcs.CleanupWorkspace(r.Path, nativeOperation("cleanup", s, intent), r.Handle)
				}); err != nil {
					return nativeResult{}, false, err
				}
			}
			if r.Ref != "" {
				ref, err := f.vcs.Ref(r.Ref)
				if err != nil {
					return nativeResult{}, false, err
				}
				if ref != "" {
					if !mayWrite {
						return nativeResult{observedEffect: observedEffect}, false, nil
					}
					if err = f.admission.write(func() error { invoked = true; return f.vcs.RemoveRef(r.Ref) }); err != nil {
						return nativeResult{}, false, err
					}
				}
			}
			if _, err := os.Stat(r.Path); err == nil {
				if !mayWrite {
					return nativeResult{observedEffect: observedEffect}, false, nil
				}
				if err = f.admission.write(func() error { invoked = true; return os.RemoveAll(r.Path) }); err != nil {
					return nativeResult{}, false, err
				}
			} else if !os.IsNotExist(err) {
				return nativeResult{}, false, err
			}
			absent, err = f.vcs.WorkspaceAbsent(r.Path, r.Handle)
			if err != nil {
				return nativeResult{}, false, err
			}
			if !absent {
				return nativeResult{}, false, fmt.Errorf("native resource remains after cleanup")
			}

			observedEffect = true
			r.Status = "CLEANED"
			p.Resources[i] = r
		}
		for _, kept := range p.Superseded {
			if _, _, found, err := f.vcs.KeptEdits(kept.Location, kept.Base); err != nil || !found {
				if err != nil {
					return nativeResult{}, false, err
				}
				continue
			}
			if !mayWrite {
				return nativeResult{observedEffect: observedEffect}, false, nil
			}
			if err := f.admission.write(func() error { invoked = true; return f.vcs.ReleaseEdits(kept.Location) }); err != nil {
				return nativeResult{}, false, err
			}
		}
		return nativeResult{Cleanup: &workflow.WorkspaceCleanupReceipt{ParametersDigest: intent.PayloadDigest, Resources: p.Resources}}, true, nil
	}
	return nativeResult{}, false, nil
}

// startWorkspace brings the shared development workspace from its registered
// identity to the exact values of an accepted candidate frozen elsewhere, as
// one commit. The workspace keeps its native path, ref and history.
func (f *Application) startWorkspace(s *workflow.State, intent workflow.HostActionIntent, p workflow.WorkspaceParameters, mayWrite bool, invoked *bool) (nativeResult, bool, error) {
	r := p.Resource
	native := f.resourceWorkspace(s, r)
	operation := nativeOperation("workspace", s, intent)
	head, err := native.Resolve()
	if err != nil {
		return nativeResult{}, false, err
	}
	observed, found, err := native.ObservedCommit(r.Identity, operation)
	if err != nil {
		return nativeResult{}, false, err
	}
	if found && observed != head {
		if r.Borrowed && head != r.Identity {
			return nativeResult{}, false, fmt.Errorf("borrowed workspace HEAD moved after its original operation; refusing to reset user edits")
		}
		if !mayWrite {
			return nativeResult{committed: true}, false, nil
		}
		if err := f.admission.write(func() error { *invoked = true; return native.Synchronize(observed) }); err != nil {
			return nativeResult{}, false, err
		}
		if head, err = native.Resolve(); err != nil {
			return nativeResult{}, false, err
		}
	}

	// A start never replaces the user's own requirement in a borrowed root, so
	// that file is no part of the values it brings.
	requirement := s.RequirementArtifactPath()
	workspace := native
	missing := func() ([]vcs.Change, error) {
		changes, err := workspace.Changes(head, p.Start)
		return slices.DeleteFunc(changes, func(change vcs.Change) bool { return r.Borrowed && change.Path == requirement }), err
	}
	if head != r.Identity {
		if observed, err := native.Message(head); err != nil || !vcs.NamesOperation(observed, operation) {
			if err == nil && !mayWrite && head == s.NativeResources[r.ID].Identity {
				// A later accepted freeze is not completion of this original start.
				return nativeResult{}, false, nil
			}
			return nativeResult{}, false, errors.Join(err, fmt.Errorf("development workspace HEAD %s is not its registered identity %s", head, r.Identity))
		}
	} else {
		changes, err := missing()
		if err != nil {
			return nativeResult{}, false, err
		}
		// The confirmed requirement material is injected after the start. A
		// superseded writer's other uncommitted edits are kept before the start
		// replaces them; otherwise they can only be this start's applied prefix.
		var pending []string
		if p.Superseded != nil {
			if pending, err = native.ChangedPaths(); err != nil {
				return nativeResult{}, false, err
			}
			pending = slices.DeleteFunc(pending, func(path string) bool { return path == requirement })
		}
		if len(changes) != 0 || len(pending) != 0 {
			if !mayWrite {
				return nativeResult{}, false, nil
			}
			paths := slices.Clone(pending)
			for _, change := range changes {
				paths = append(paths, change.Path)
			}
			slices.Sort(paths)
			paths = slices.Compact(paths)
			validationPaths := slices.Clone(paths)
			if requirement != "" {
				validationPaths = append(validationPaths, requirement)
			}
			native = native.WithDeliveryPaths(validationPaths)
			if _, _, err := native.ValidateDeclaredChanges(head, validationPaths); err != nil {
				return nativeResult{}, false, err
			}
			native = native.WithDeliveryPaths(paths)
			if p.Superseded != nil {
				if err := f.admission.write(func() error {
					*invoked = true
					return native.KeepEdits(p.Superseded.Location, p.Start, paths, "formal-gates superseded "+s.RunID+" "+p.Superseded.ActionID)
				}); err != nil {
					return nativeResult{}, false, err
				}
			}
			if err := f.admission.write(func() error {
				*invoked = true
				if err := native.ApplyArtifact(p.Start, paths); err != nil {
					return err
				}
				if len(changes) == 0 {
					return nil
				}
				if err := native.Track(paths); err != nil {
					return err
				}
				return native.CommitPaths(commitMessage([]string{"准备本次开发的起始内容"}, operation), "HEAD", paths)
			}); err != nil {
				return nativeResult{}, false, err
			}
			if head, err = native.Resolve(); err != nil {
				return nativeResult{}, false, err
			}
		}
	}
	if r.Ref != "" {
		ref, err := f.vcs.Ref(r.Ref)
		if err != nil {
			return nativeResult{}, false, err
		}
		if ref != head {
			if ref != r.Identity {
				return nativeResult{}, false, fmt.Errorf("development ref %s points to %s, expected %s or %s", r.Ref, ref, r.Identity, head)
			}
			if !mayWrite {
				return nativeResult{committed: true}, false, nil
			}
			if err := f.admission.write(func() error { *invoked = true; return f.vcs.Pin(r.Ref, head) }); err != nil {
				return nativeResult{}, false, err
			}
		}
	}
	changed, err := native.ChangedPaths()
	if err != nil {
		return nativeResult{}, false, err
	}
	if slices.ContainsFunc(changed, func(path string) bool { return path != requirement }) {
		return nativeResult{}, false, fmt.Errorf("development workspace has uncommitted changes outside its requirement material: %v", changed)
	}
	if changes, err := missing(); err != nil {
		return nativeResult{}, false, err
	} else if len(changes) != 0 {
		return nativeResult{}, false, fmt.Errorf("development workspace does not hold its accepted start values")
	}
	digest, err := native.TreeDigest(head)
	if err != nil {
		return nativeResult{}, false, err
	}
	if complete, err := f.injectRequirements(s, p, mayWrite, invoked); err != nil || !complete {
		return nativeResult{}, false, err
	}
	r.Identity, r.Status = head, "READY"
	evidence := &workflow.WorkspaceEvidence{ParametersDigest: intent.PayloadDigest, Resource: r, Digest: digest, SourceDigest: digest}
	if p.Superseded != nil {
		identity, changes, kept, err := native.KeptEdits(p.Superseded.Location, p.Start)
		if err != nil {
			return nativeResult{}, false, err
		}
		if kept {
			edits := *p.Superseded
			edits.Identity, edits.Base, edits.Changes = identity, p.Start, changes
			evidence.Superseded = &edits
		}
	}
	return nativeResult{Workspace: evidence}, true, nil
}

func (f *Application) incompleteWorkspaceEvidence(s *workflow.State, intent workflow.HostActionIntent, r workflow.NativeResource) (nativeResult, bool, error) {
	if r.Status == "READY" {
		return nativeResult{}, false, nil
	}
	operation := nativeOperation("workspace", s, intent)
	identity, found, err := f.vcs.ObservedWorkspace(r.Path, r.Source, operation, r.Handle)
	if err != nil || !found {
		return nativeResult{}, false, err
	}
	actual, err := f.vcs.TreeDigest(identity)
	if err != nil {
		return nativeResult{}, false, err
	}
	expected, err := f.vcs.TreeDigest(r.Source)
	if err != nil {
		return nativeResult{}, false, err
	}
	if actual != expected {
		return nativeResult{}, false, fmt.Errorf("observed native workspace does not preserve complete source values")
	}
	return nativeResult{observedEffect: true}, false, nil
}

func (f *Application) observeWorktree(path, identity string, h vcs.WorkspaceHandle) (bool, error) {
	exists, err := f.vcs.WorkspaceExists(path, h)
	if err != nil {
		return false, err
	}
	if !exists {
		return false, nil
	}
	native := f.vcs.At(path, h)
	if err := native.WorkspaceMatches(identity); err != nil {
		return false, err
	}
	return native.WorkspaceCheckoutReady()
}
func (f *Application) ensureRef(ref, identity string, mayWrite bool, invoked *bool) (bool, error) {
	if ref == "" {
		return true, nil
	}
	actual, err := f.vcs.Ref(ref)
	if err != nil {
		return false, err
	}
	if actual == identity {
		return true, nil
	}
	if actual != "" {
		return false, fmt.Errorf("resource ref %s points to %s, expected %s", ref, actual, identity)
	}
	if !mayWrite {
		return false, nil
	}
	err = f.admission.write(func() error {
		*invoked = true
		return f.vcs.Pin(ref, identity)
	})
	return err == nil, err
}
func (f *Application) injectRequirements(s *workflow.State, p workflow.WorkspaceParameters, mayWrite bool, invoked *bool) (bool, error) {
	switch p.Resource.Role {
	case "development", "whitebox-authoring", "blackbox-design", "merge-design", "candidate":
	default:
		return true, nil
	}
	receipt := s.CurrentIntakeConfirmation()
	if receipt == nil {
		return false, fmt.Errorf("workspace requires intake artifacts")
	}
	requirementPath := filepath.Clean(receipt.RequirementSource)
	if filepath.IsAbs(requirementPath) {
		var err error
		requirementPath, err = filepath.Rel(f.root, requirementPath)
		if err != nil {
			return false, err
		}
	}
	development := s.DevelopmentMaterialPaths(receipt)
	for _, artifact := range receipt.Artifacts {
		isRequirement := filepath.Clean(filepath.FromSlash(artifact.Path)) == requirementPath
		if development[artifact.Path] || p.Resource.Role == "candidate" && !isRequirement {
			continue
		}
		revision := artifact.Revision
		// A borrowed root retains the current confirmed source; carried work
		// reads its issued revision from its archived material.
		if isRequirement && !p.Resource.Borrowed {
			revision = strings.TrimPrefix(p.RequirementRevision, "sha256:")
		}
		target := filepath.Join(p.Resource.Path, filepath.FromSlash(artifact.Path))
		existing, err := os.ReadFile(target)
		if err != nil && !os.IsNotExist(err) {
			return false, err
		}
		if err == nil && RequirementContentRevision(existing) == revision {
			continue
		}
		userFile := p.Resource.Borrowed && vcs.SamePath(p.Resource.Path, f.root)
		if err == nil && !isRequirement && !userFile {
			// Committed content remains authoritative for development-owned intake
			// artifacts. The formal requirement is bound to its issued revision.
			entry, entryErr := f.vcs.At(p.Resource.Path, p.Resource.Handle).Entry("HEAD", artifact.Path)
			if entryErr != nil {
				return false, entryErr
			}
			if entry != "" {
				continue
			}
		}
		if !mayWrite {
			return false, nil
		}
		if userFile {
			return false, changedMaterialError(s.RunID, artifact, RequirementContentRevision(existing))
		}
		var data []byte
		if isRequirement {
			if s.Validation == nil || s.Validation.RequirementRevision != p.RequirementRevision {
				return false, fmt.Errorf("workspace requires its issued confirmed requirement material")
			}
			data = []byte(s.Validation.Document.Content)
		} else {
			data, err = os.ReadFile(filepath.Join(f.root, filepath.FromSlash(artifact.Path)))
			if err != nil {
				return false, err
			}
		}
		if current := RequirementContentRevision(data); current != revision {
			return false, changedMaterialError(s.RunID, workflow.IntakeArtifact{Path: artifact.Path, Revision: revision}, current)
		}
		if err := f.admission.write(func() error {
			*invoked = true

			return writeFileAtomic(target, data, 0644)
		}); err != nil {
			return false, err
		}
	}
	return true, nil
}
func (f *Application) candidateEvidence(s *workflow.State, intent workflow.HostActionIntent, mayWrite bool, invoked *bool) (nativeResult, bool, error) {
	var baseOwned, owned map[string]bool
	var p workflow.CandidateParameters
	if err := decodeNativeParams(intent, &p); err != nil {
		return nativeResult{}, false, err
	}
	if p.Integration != nil {
		return f.integrationEvidence(s, intent, p, mayWrite, invoked)
	}
	if p.Stage == "PROMOTION" {
		return f.promotionEvidence(s, intent, mayWrite, invoked)
	}
	r, ok := s.NativeResources[p.WorkspaceID]
	if !ok || r.Status != "READY" {
		return nativeResult{}, false, fmt.Errorf("candidate has no admitted native workspace")
	}
	native := f.resourceWorkspace(s, r)
	native = native.WithDeliveryPaths(p.Paths)
	entryAt := treeEntryReader(native)
	if mayWrite && slices.Contains(p.Paths, s.RequirementArtifactPath()) {
		// The freeze delivers the confirmed requirement, whatever ran in the workspace.
		held := workflow.WorkspaceParameters{RequirementRevision: p.RequirementRevision, Resource: r}
		if _, err := f.injectRequirements(s, held, mayWrite, invoked); err != nil {
			return nativeResult{}, false, err
		}
	}
	head, err := native.Resolve()
	if err != nil {
		return nativeResult{}, false, err
	}
	workspaceBase := p.Base
	if p.Stage == "QA_ARTIFACT" {
		workspaceBase = r.Identity
	}
	// A copied source maps to its workspace baseline. An issued editing
	// prefix already belongs to the native workspace and remains authoritative.
	if p.Stage != "QA_ARTIFACT" {
		workspaceBase = native.WorkspaceBase(p.Base, r.Source, s.ResourceStartIdentity(r))
	}
	operation := nativeOperation("candidate", s, intent)
	observed, found, err := native.ObservedCommit(workspaceBase, operation)
	if err != nil {
		return nativeResult{}, false, err
	}
	if found {
		synchronized, err := native.WorkspaceSynchronized(observed)
		if err != nil {
			return nativeResult{}, false, err
		}
		status, err := native.Status()
		if err != nil {
			return nativeResult{}, false, err
		}
		if !synchronized || status != "" {
			if r.Borrowed && head != observed && head != workspaceBase {
				return nativeResult{}, false, fmt.Errorf("borrowed candidate workspace moved; refusing to reset user edits")
			}
			if !mayWrite {
				return nativeResult{committed: true}, false, nil
			}
			pending, err := native.Pending(workspaceBase, "")
			if err != nil {
				return nativeResult{}, false, err
			}
			if !pending.Clean {
				return nativeResult{}, false, native.VerifyReady()
			}
			if err = f.admission.write(func() error { *invoked = true; return native.Synchronize(observed) }); err != nil {
				return nativeResult{}, false, err
			}
			head, err = native.Resolve()
			if err != nil {
				return nativeResult{}, false, err
			}
		}
	}

	completed := p.Stage == "AUTHORING" && head == workspaceBase && len(p.QAArtifacts) == 0
	if head != workspaceBase {
		observed, err := native.Message(head)
		if err != nil {
			return nativeResult{}, false, err
		}
		if !vcs.NamesOperation(observed, operation) {
			for _, later := range s.PendingHostActions {
				if later.Revision > intent.Revision && later.Correlation == intent.Correlation && later.PayloadDigest == intent.PayloadDigest && vcs.NamesOperation(observed, nativeOperation("candidate", s, later)) {
					return nativeResult{}, false, nil
				}
			}
			return nativeResult{}, false, fmt.Errorf("candidate workspace HEAD %s is not the issued freeze at %s", head, workspaceBase)
		}
		if err := native.IsAncestorOrEqual(workspaceBase, head); err != nil {
			return nativeResult{}, false, err
		}
		count, err := native.CommitCount(workspaceBase, head)
		if err != nil {
			return nativeResult{}, false, err
		}
		if count != 1 {
			return nativeResult{}, false, fmt.Errorf("candidate freeze has an unexpected commit range")
		}
		completed = true
	}
	if !completed && !mayWrite {
		// A freeze with no tree change has no commit message to identify it.
		// Its clean tree must already contain every assembled input; staged or
		// missing inputs are an incomplete prefix, never a completion receipt.
		changes, err := native.ChangedPaths()
		if err != nil || len(changes) != 0 {
			return nativeResult{}, false, err
		}
		for _, artifact := range p.QAArtifacts {
			for _, path := range artifact.Paths {
				want, err := entryAt(artifact.Identity, path)
				if err != nil {
					return nativeResult{}, false, err
				}
				actual, err := entryAt(head, path)
				if err != nil || actual != want {
					return nativeResult{}, false, err
				}
			}
		}
		completed = true
	}
	paths := slices.Clone(p.Paths)
	if p.Stage == "REVIEW_READY" {
		if err := reviewedArtifact(s, p); err != nil {
			return nativeResult{}, false, err
		}
	}
	if !completed {
		var changes, artifactPaths []string
		var pending vcs.Pending
		if p.Stage == "QA_ARTIFACT" {
			artifactPaths, err = native.ChangedPathsFrom(p.Base)
			if err == nil {
				changes, err = native.ChangedPaths()
			}
			if err == nil {
				pending, err = native.Pending(p.Base, "")
			}
			if err == nil {
				for _, path := range artifactPaths {
					if !slices.Contains(paths, path) && !slices.ContainsFunc(pending.Changes, func(c vcs.Change) bool { return c.Path == path && c.IsDirectoryContainer(paths) }) {
						return nativeResult{}, false, fmt.Errorf("candidate contains undeclared change: %s", path)
					}
				}
			}
		} else {
			changes, pending, err = native.ValidateDeclaredChanges(p.Base, paths)
		}
		if err != nil {
			return nativeResult{}, false, err
		}
		if p.Stage == "REVIEW_READY" || p.Stage == "AUTHORING" {

			kinds := make([]qa.ReviewKind, 0, len(p.QAArtifacts))
			for kind := range p.QAArtifacts {
				kinds = append(kinds, qa.ReviewKind(kind))
			}
			slices.Sort(kinds)
			for _, kind := range kinds {
				artifact := p.QAArtifacts[kind]
				if err := f.admission.write(func() error {
					*invoked = true
					return native.ApplyArtifact(artifact.Identity, artifact.Paths)
				}); err != nil {
					return nativeResult{}, false, err
				}
			}
		}
		if p.Stage == "QA_ARTIFACT" {
			baseOwned, owned, err = f.testOwnership(s, native, entryAt, p.Base, p.ReviewCases, p.TestFiles)
			if err != nil {
				return nativeResult{}, false, err
			}
			for _, path := range changes {
				if !slices.Contains(artifactPaths, path) {
					continue
				}
				if slices.ContainsFunc(pending.Changes, func(c vcs.Change) bool { return c.Path == path && c.IsDirectoryContainer(paths) }) {
					continue
				}
				entry, err := entryAt(p.Base, path)
				if err != nil {
					return nativeResult{}, false, err
				}
				_, statErr := os.Lstat(filepath.Join(r.Path, filepath.FromSlash(path)))
				if statErr != nil && !errors.Is(statErr, fs.ErrNotExist) {
					return nativeResult{}, false, statErr
				}
				if !testOwnedTransition(path, entry != "", statErr == nil, baseOwned, owned) && !reviewableArtifactPath(path, p.ReviewCases, p.TestFiles, baseOwned, owned) {
					return nativeResult{}, false, fmt.Errorf("whitebox change is not test-owned: %s", path)
				}
			}
		}
		trackPaths := changes
		if p.Stage != "QA_ARTIFACT" {
			trackPaths = native.DeclaredDeliveryPaths(paths, changes)
		}
		if err := f.admission.write(func() error {
			*invoked = true
			return native.Track(trackPaths)
		}); err != nil {
			return nativeResult{}, false, err
		}

		pending, err = native.Pending(p.Base, "")
		if err != nil {
			return nativeResult{}, false, err
		}
		if !pending.Clean {
			if err := f.admission.write(func() error {
				*invoked = true
				return native.CommitPaths(candidateMessage(s, p, operation), "HEAD", trackPaths)
			}); err != nil {
				return nativeResult{}, false, err
			}
			head, err = native.Resolve()
			if err != nil {
				return nativeResult{}, false, err
			}
		}

	}
	if p.Stage != "AUTHORING" {
		if err := native.VerifyReady(); err != nil {
			return nativeResult{}, false, err
		}
	}
	digest, err := native.TreeDigest(head)
	if err != nil {
		return nativeResult{}, false, err
	}

	if r.Ref != "" {
		ref, err := f.vcs.Ref(r.Ref)
		if err != nil {
			return nativeResult{}, false, err
		}
		if ref != head {
			if ref != "" && ref != workspaceBase {
				return nativeResult{}, false, fmt.Errorf("candidate ref %s points to %s, expected its base %s or freeze %s", r.Ref, ref, workspaceBase, head)
			}
			if !mayWrite {
				return nativeResult{committed: true}, false, nil
			}
			if err := f.admission.write(func() error {
				*invoked = true
				return f.vcs.Pin(r.Ref, head)
			}); err != nil {
				return nativeResult{}, false, err
			}
		}
	}
	changes, err := native.Changes(p.Base, head)
	if err != nil {
		return nativeResult{}, false, err
	}
	for _, change := range changes {
		if !slices.Contains(p.Paths, change.Path) && !change.IsDirectoryContainer(p.Paths) {
			return nativeResult{}, false, fmt.Errorf("candidate has an undeclared native change: %s", change.Path)
		}
	}
	evidence := workflow.CandidateEvidence{Changes: changes, ParametersDigest: intent.PayloadDigest, WorkspaceID: p.WorkspaceID, Identity: head, Digest: digest, Paths: p.Paths}
	if p.Stage == "QA_ARTIFACT" || p.Stage == "AUTHORING" && len(p.QAArtifacts) > 0 {
		if baseOwned == nil {
			baseOwned, owned, err = f.testOwnership(s, native, entryAt, p.Base, p.ReviewCases, p.TestFiles)
			if err != nil {
				return nativeResult{}, false, err
			}
		}
		for _, change := range changes {
			if !testOwnedChange(change, changes, baseOwned, owned) && !reviewableArtifactPath(change.Path, p.ReviewCases, p.TestFiles, baseOwned, owned) {
				return nativeResult{}, false, fmt.Errorf("whitebox change is not declared test material: %s", change.Path)
			}
		}
		// This isolated snapshot is review input; semantic test-only approval
		// belongs to the accepted independent case-set review.
	}
	if p.Stage == "CHECK_SOURCE" || p.Stage == "REVIEW_READY" || p.RepairTask != nil {
		reviewBase := p.ReviewBase
		if reviewBase == "" {
			reviewBase = p.Base
		}
		reviewChanges := changes
		if reviewBase != p.Base {
			reviewChanges, err = native.Changes(reviewBase, head)
			if err != nil {
				return nativeResult{}, false, err
			}
		}
		// A case may name files that the developer delivered, so only the files
		// that the accepted artifacts changed join the native graph here.
		baseOwned, owned, err = f.testOwnership(s, native, entryAt, reviewBase, nil, nil)
		if err != nil {
			return nativeResult{}, false, err
		}
		if p.Stage == "REVIEW_READY" {
			if err := reviewedArtifactOwnership(s, p, head, changes, entryAt, baseOwned, owned); err != nil {
				return nativeResult{}, false, err
			}
			evidence.TestOnly = true
			evidence.ProductionViewEqual = true
		}
		view := &workflow.GateReviewView{TestOwnedPaths: []string{}}
		for _, change := range reviewChanges {
			if testOwnedChange(change, reviewChanges, baseOwned, owned) {
				view.TestOwnedPaths = append(view.TestOwnedPaths, change.Path)
			}
		}
		evidence.GateView = view
		if p.Base != s.RequirementAssemblySource() {
			evidence.Changes = reviewChanges
		}
		if p.Stage == "REVIEW_READY" && s.SliceChild == nil && s.Topology != nil && s.Topology.Decision == "split" {
			evidence.ChildViews, err = f.childValidationViews(s, head, owned)
			if err != nil {
				return nativeResult{}, false, err
			}
		}
	}
	if owned == nil && p.Stage != "AUTHORING" {
		owned, err = workspaceInputOwnership(native.Root())
		if err != nil {
			return nativeResult{}, false, err
		}
	}
	evidence.InputOwnership = owned
	return nativeResult{Candidate: &evidence}, true, nil
}

func testOwnedChange(change vcs.Change, changes []vcs.Change, base, candidate map[string]bool) bool {
	owned := func(c vcs.Change) bool {
		return testOwnedTransition(c.Path, c.BaseMode != "000000", c.Mode != "000000", base, candidate)
	}
	if owned(change) {
		return true
	}
	var paths []string
	for path, test := range candidate {
		if test {
			paths = append(paths, path)
		}
	}
	if !change.IsDirectoryContainer(paths) {
		return false
	}
	return !slices.ContainsFunc(changes, func(c vcs.Change) bool {
		return strings.HasPrefix(c.Path, change.Path+"/") && !owned(c) && !c.IsDirectoryContainer(paths)
	})
}

func testOwnedTransition(path string, baseExists, candidateExists bool, base, candidate map[string]bool) bool {
	b, bok := base[path]
	c, cok := candidate[path]
	return (baseExists || candidateExists) && (!baseExists || bok && b) && (!candidateExists || cok && c)
}

func (f *Application) ownershipAt(s *workflow.State, identity string, testReferences ...string) (map[string]bool, error) {
	entryAt := treeEntryReader(f.vcs)
	// A graph represents an immutable commit only when HEAD and all delivery
	// bytes match it. Mutable authoring workspaces cannot prove base ownership.
	var owned map[string]bool
	providers := []*vcs.Provider{f.vcs}
	ids := make([]string, 0, len(s.NativeResources))
	for id := range s.NativeResources {
		ids = append(ids, id)
	}
	slices.Sort(ids)
	for _, id := range ids {
		r := s.NativeResources[id]
		if r.Status == "READY" && !s.ResourceCleanupPending(r.ID) {
			providers = append(providers, f.vcs.At(r.Path, r.Handle))
		}
	}
	for _, native := range providers {
		head, err := native.Resolve()
		if err != nil {
			return nil, err
		}
		if head != identity {
			continue
		}
		status, err := native.Status()
		if err != nil {
			return nil, err
		}
		if status != "" {
			continue
		}
		graph, err := workspaceInputOwnership(native.Root(), testReferences...)
		if err != nil {
			return nil, err
		}
		if graph != nil {
			owned = graph
		}
		break
	}
	for _, receipt := range s.HostActionReceipts {
		if receipt.AdapterOperation != "op.candidate" && receipt.AdapterOperation != "op.workspace" || receipt.Status != workflow.HostActionStatusExecuted {
			continue
		}
		var evidence workflow.CandidateEvidence
		if receipt.AdapterOperation == "op.candidate" {
			intent, issued := s.HostIntent(receipt.ActionID)
			if !issued {
				continue
			}
			_, candidate, err := workflow.ReadCandidateReceipt(intent, receipt)
			if err != nil {
				continue
			}
			evidence = candidate
		} else {
			var workspace struct {
				workflow.CandidateEvidence
				Resource workflow.NativeResource `json:"resource"`
			}
			if decodeReceiptEvidence(receipt, &workspace) != nil || workspace.ParametersDigest != receipt.PayloadDigest {
				continue
			}
			evidence = workspace.CandidateEvidence
			evidence.Identity = workspace.Resource.Identity
		}
		if evidence.Identity == identity {
			if owned == nil && evidence.InputOwnership != nil {
				owned = map[string]bool{}
			}
			for path, test := range evidence.InputOwnership {
				if _, known := owned[path]; !known {
					owned[path] = test
				}
			}
		}
		paths := []string{}
		if evidence.GateView != nil {
			paths = append(paths, evidence.GateView.TestOwnedPaths...)
		}
		for _, path := range paths {
			if _, known := owned[path]; known {
				continue
			}
			original, err := entryAt(evidence.Identity, path)
			if err != nil {
				return nil, err
			}
			current, err := entryAt(identity, path)
			if err != nil {
				return nil, err
			}
			if original != "" && original == current {
				if owned == nil {
					owned = map[string]bool{}
				}
				owned[path] = true
			}
		}
	}
	return owned, nil
}

// Signed file references supplement native graph proof only for new files or
// existing endpoints already proved test-owned at the original base.
func (f *Application) testOwnership(s *workflow.State, native *vcs.Provider, entryAt func(string, string) (string, error), base string, references map[string]string, files []string) (map[string]bool, map[string]bool, error) {
	refs := []string{}
	for _, ref := range references {
		refs = append(refs, ref)
	}
	before, err := f.ownershipAt(s, base, refs...)
	if err != nil {
		return nil, nil, err
	}
	if before == nil {
		before = map[string]bool{}
	}
	after, err := workspaceInputOwnership(native.Root(), refs...)
	if err != nil {
		return nil, nil, err
	}
	if after == nil {
		after = map[string]bool{}
	}
	paths := artifactReferences(references, files)
	for _, file := range paths {
		if _, known := after[file]; known {
			continue
		}
		entry, err := entryAt(base, file)
		if err != nil {
			return nil, nil, err
		}
		if entry != "" && !before[file] {
			continue
		}
		info, err := os.Lstat(filepath.Join(native.Root(), filepath.FromSlash(file)))
		if errors.Is(err, fs.ErrNotExist) {
			continue
		}
		if err != nil {
			return nil, nil, err
		}
		if info.Mode().IsRegular() {
			after[file] = true
		}
	}
	return before, after, nil
}

func artifactReferences(references map[string]string, files []string) []string {
	paths := slices.Clone(files)
	for _, ref := range references {
		file, symbol, qualified := strings.Cut(ref, "::")
		if qualified && strings.TrimSpace(symbol) != "" && filepath.IsLocal(filepath.FromSlash(file)) {
			paths = append(paths, filepath.ToSlash(filepath.Clean(filepath.FromSlash(file))))
		}
	}
	slices.Sort(paths)
	return slices.Compact(paths)
}

func reviewableArtifactPath(path string, references map[string]string, files []string, before, after map[string]bool) bool {
	if value, known := before[path]; known && !value {
		return false
	}
	if value, known := after[path]; known && !value {
		return false
	}
	return slices.Contains(artifactReferences(references, files), path)
}

// The original QA review owns semantic file classification. Native identities
// and exact artifact transitions are still verified by the candidate adapter.
func reviewedArtifact(s *workflow.State, p workflow.CandidateParameters) error {
	artifact, issued := p.QAArtifacts[qa.ReviewWhitebox]
	if !issued {
		return nil
	}
	set := s.Validation.Sets[qa.ReviewWhitebox]
	if set == nil || artifact.Identity != set.Candidate || !slices.Equal(artifact.Paths, set.Paths) || set.Status != "FROZEN" || set.Review == nil || set.Review.Verdict() != qa.StatusPass {
		return fmt.Errorf("test artifact has no accepted independent review for its exact candidate")
	}
	if !reflect.DeepEqual(s.ApprovedCaseReview(qa.ReviewWhitebox), set.Review) {
		return fmt.Errorf("test artifact review does not bind its actual source and material relations")
	}
	return nil
}

func reviewedArtifactOwnership(s *workflow.State, p workflow.CandidateParameters, identity string, changes []vcs.Change, entryAt func(string, string) (string, error), before, after map[string]bool) error {
	paths := []string{}
	if slices.Contains(p.Paths, s.RequirementArtifactPath()) {
		paths = append(paths, s.RequirementArtifactPath())
	}
	for _, artifact := range p.QAArtifacts {
		paths = append(paths, artifact.Paths...)
	}
	for _, change := range changes {
		if !slices.Contains(paths, change.Path) && !change.IsDirectoryContainer(paths) {
			return fmt.Errorf("final candidate changed production outside its reviewed artifacts: %s", change.Path)
		}
	}
	artifact, issued := p.QAArtifacts[qa.ReviewWhitebox]
	if !issued {
		return nil
	}
	for _, path := range artifact.Paths {
		reviewed, err := entryAt(artifact.Identity, path)
		if err != nil {
			return err
		}
		current, err := entryAt(identity, path)
		if err != nil {
			return err
		}
		if reviewed != current {
			return fmt.Errorf("reviewed test artifact entry changed: %s", path)
		}
		base, err := entryAt(p.ReviewBase, path)
		if err != nil {
			return err
		}
		if !reviewableArtifactPath(path, p.ReviewCases, p.TestFiles, before, after) && !testOwnedTransition(path, base != "", current != "", before, after) {
			return fmt.Errorf("reviewed artifact is not test material or is a known production input: %s", path)
		}
		if base != "" {
			before[path] = true
		}
		if current != "" {
			after[path] = true
		}
	}
	return nil
}

// nativeOperation identifies one issued operation in the version control
// history, where recovery finds what the operation already completed.
func nativeOperation(kind string, s *workflow.State, intent workflow.HostActionIntent) string {
	return "formal-gates " + kind + " " + s.RunID + " " + intent.ActionID + " " + intent.PayloadDigest
}

func treeEntryReader(native *vcs.Provider) func(string, string) (string, error) {
	trees := map[string]map[string]string{}
	return func(identity, path string) (string, error) {
		entries, loaded := trees[identity]
		if !loaded {
			var err error
			entries, err = native.TreeEntries(identity)
			if err != nil {
				return "", err
			}
			trees[identity] = entries
		}
		return entries[path], nil
	}
}
