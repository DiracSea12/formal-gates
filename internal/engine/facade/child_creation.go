package facade

import (
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"

	"formal-gates/internal/engine/protocol"
	"formal-gates/internal/engine/runtime"
	"formal-gates/internal/lifecycle"
)

func (f *Facade) request() (StartRequest, error) {
	var req StartRequest
	data, err := os.ReadFile(f.metadata)
	if err != nil {
		return req, err
	}
	err = json.Unmarshal(data, &req)
	return req, err
}

// prepareChild opens an established child, or starts one that is not.
// Public Start cannot create children; its bootstrap writer is reused with
// exact bindings. An unestablished child is started by startRun, which
// re-reads and commits the configuration binding under LockConfigurations.
// A held parent write window must be released across that start; that is
// prepareChildReleased.
func (f *Facade) prepareChild(parent *protocol.State, plan protocol.ChildPreparation, owner OwnerBinding) (*Facade, error) {
	dir := filepath.Join(f.root, EngineNamespace, plan.RunID)
	established, err := runDirectoryEstablished(dir)
	if err != nil {
		return nil, err
	}
	var child *Facade
	if !established {
		req, err := f.request()
		if err != nil {
			return nil, err
		}
		req.NativeHandle = parent.NativeResources[plan.ResourceID].Handle
		req.PackageDigest = ""
		req.VCS = parent.NativeVCS()
		req.RunID, req.MasterRunID, req.SliceID = plan.RunID, parent.RunID, plan.SliceID
		start := parent.ChildStart(plan)
		req.FlowSelection = start.FlowSelection
		// The child inherits the master's binding name; startRun reads its
		// current library value when committing the child.
		inherited := stateSettings(parent)
		inherited.Configuration = parent.AppliedConfiguration()
		options := StartOptions{Root: f.root, Request: req, Admission: &f.admission, Settings: inherited, Definition: f.definition, VCSRunner: f.vcsRunner, Owner: owner, RuntimeFiles: f.runtimeFiles}
		child, _, err = startRun(options, start, parent.NativeResources[plan.ResourceID].Path)
		// Once the child's run directory exists it is opened whatever startRun
		// reported: another consumer of the parent may have established it while
		// this one waited for the run lock, and a child left half-initialized
		// reports its own state when opened, as on the next retry.
		if err != nil {
			if established, statErr := runDirectoryEstablished(dir); statErr != nil || !established {
				return nil, err
			}
		}
	}
	if child == nil {
		if child, err = Open(f.root, plan.RunID, f.runtimeFiles); err != nil {
			return nil, err
		}
	}
	if child.envelope != f.envelope || child.admission != f.admission {
		return nil, fmt.Errorf("child installation and version identity differ from the parent")
	}
	child.vcsRunner = f.vcsRunner
	child.vcs = f.vcs.At(parent.NativeResources[plan.ResourceID].Path, parent.NativeResources[plan.ResourceID].Handle)
	return child, nil
}

// prepareChildReleased prepares one child without holding the parent write
// window across startRun. A nil or unheld window prepares in place. When the
// directory is not established, the window is released, startRun returns, and
// the window is acquired again. The parent state is reloaded; a changed
// creation plan or abort fact returns no child so the caller does not write
// that plan. An established directory is opened while the window stays held.
func (f *Facade) prepareChildReleased(window *heldWindow, parent *protocol.State, plan protocol.ChildPreparation, owner OwnerBinding) (*Facade, *protocol.State, error) {
	if !window.held() {
		child, err := f.prepareChild(parent, plan, owner)
		return child, parent, err
	}
	established, err := runDirectoryEstablished(filepath.Join(f.root, EngineNamespace, plan.RunID))
	if err != nil {
		return nil, nil, err
	}
	if established {
		child, err := f.prepareChild(parent, plan, owner)
		return child, parent, err
	}
	bound := parent.ChildCreation
	abort, aborted := parent.AbortDecision()
	abortEvent, haveEvent := parent.AbortEvent()
	window.release()
	child, err := f.prepareChild(parent, plan, owner)
	if err != nil {
		if aerr := window.acquire(f); aerr != nil {
			return nil, nil, errors.Join(err, aerr)
		}
		return nil, nil, err
	}
	if err := window.acquire(f); err != nil {
		return nil, nil, err
	}
	snap, err := f.engine.Load()
	if err != nil {
		return nil, nil, err
	}
	if snap.State == nil {
		return nil, nil, nil
	}
	nextAbort, nextAborted := snap.State.AbortDecision()
	nextEvent, nextHaveEvent := snap.State.AbortEvent()
	if !reflect.DeepEqual(bound, snap.State.ChildCreation) || aborted != nextAborted || haveEvent != nextHaveEvent || !reflect.DeepEqual(abort, nextAbort) || !reflect.DeepEqual(abortEvent, nextEvent) {
		return nil, snap.State, nil
	}
	return child, snap.State, nil
}

func (f *Facade) finishChildBootstrap(child *Facade) error {
	snap, err := child.engine.Load()
	if err != nil {
		return err
	}
	if snap.Revision == 1 {
		parent, err := f.engine.Load()
		if err != nil {
			return err
		}
		tokenCap := parent.State.TokenCapMaxTokens
		if err := child.engine.BindCostSources(protocol.OwnerCostBinding{}, tokenCap, protocol.Observation{}); err != nil {
			return err
		}
	}
	return child.admission.write(func() error { return lifecycle.BeginRun(f.root, child.runID) })
}

// driveChildren owns preparation, native receipt join, release and cancellation.
// The caller holds the parent window except while an unestablished child is
// started. That start takes the configuration lock; the window is acquired
// again before the reloaded plan is recorded.
func (f *Facade) driveChildren(window *heldWindow) error {
	snap, err := f.engine.Load()
	if err != nil {
		return err
	}
	s := snap.State
	if s.SliceChild != nil {
		return nil
	}
	_, aborted := s.AbortDecision()
	if s.ChildCreation != nil && aborted {
		if s.ChildCreation.Previous != nil {
			settled, err := f.cancelReplacedChildren(s)
			if err != nil || !settled {
				return err
			}
		}
		return f.cancelChildren(window, s)
	}
	if s.ChildCreation != nil && s.Topology != nil && !reflect.DeepEqual(s.ChildCreation.Topology, *s.Topology) && !s.RequirementBarrierActive() {
		digest, err := f.vcs.TreeDigest(s.AcceptedNativeSnapshot())
		if err != nil {
			return err
		}
		if err = f.engine.PrepareChildren(digest, protocol.Observation{}); err != nil {
			return err
		}
		snap, err = f.engine.Load()
		if err != nil {
			return err
		}
		s = snap.State
	}
	if s.RebuildingChildren() {
		ready, err := f.retireReplacedChildren(s)
		if err != nil {
			return err
		}
		if !ready {
			return nil
		}
	}
	if s.ChildCreation != nil && s.DeliveryComplete(f.definition) && !s.ResourcesCleaned() {
		if err := f.freezeCleanupSummary(s); err != nil {
			return err
		}
		return f.cleanupChildren(window, s)
	}
	if s.ChildCreation == nil {
		if aborted || s.Topology == nil || s.Topology.Decision != "split" || s.RequirementBarrierActive() || s.Phase == runtime.PhaseTerminal {
			return nil
		}
		digest, err := f.vcs.TreeDigest(s.AcceptedNativeSnapshot())
		if err != nil {
			return err
		}
		if err := f.engine.PrepareChildren(digest, protocol.Observation{}); err != nil {
			return err
		}
		snap, err = f.engine.Load()
		if err != nil {
			return err
		}
		s = snap.State
	}
	if len(s.SliceChildren) != 0 && !s.RebuildingChildren() {
		return f.activateReleasedChildren(window, s)
	}
	if !s.ChildCreationCurrent() {
		return nil
	}
	// Configuration binding stays inside startRun. prepareChildReleased drops
	// the parent window for an unestablished child and records only a plan
	// that is still current.
	children := make([]*Facade, len(s.ChildCreation.Children))
	states := make([]*protocol.State, len(children))
	for i, plan := range s.ChildCreation.Children {
		child, next, err := f.prepareChildReleased(window, s, plan, OwnerBinding{})
		if err != nil {
			return err
		}
		if child == nil || next == nil || !next.ChildCreationCurrent() {
			return nil
		}
		s = next
		unlock, err := child.acquireNativeWindow()
		if err != nil {
			return err
		}
		var actual *protocol.State
		err = func() error {
			defer unlock()
			if err := f.finishChildBootstrap(child); err != nil {
				return err
			}
			snapshot, err := child.engine.Load()
			actual = snapshot.State
			return err
		}()
		if err != nil {
			return err
		}
		if _, cancelled := actual.AbortDecision(); cancelled || actual.Phase == runtime.PhaseTerminal && !plan.Carried {
			return nil
		}
		children[i], states[i] = child, actual
	}
	if err := f.engine.RecordPreparedChildren(states, protocol.Observation{}); err != nil {
		return err
	}
	for {
		made, err := f.engine.SignChildWorkspace(protocol.Observation{})
		if err != nil {
			return err
		}
		if !made {
			break
		}
	}
	snap, err = f.engine.Load()
	if err != nil {
		return err
	}
	for _, plan := range snap.State.ChildCreation.Children {
		if _, proven := snap.State.ChildWorkspaceProof(plan); !plan.Carried && !proven {
			return nil
		}
	}
	// A deterministic order is shared by normal join and interrupted release.
	order := make([]int, len(children))
	for i := range order {
		order[i] = i
	}
	slices.SortFunc(order, func(a, b int) int { return strings.Compare(children[a].runID, children[b].runID) })
	var releases []func()
	defer func() {
		for i := len(releases) - 1; i >= 0; i-- {
			releases[i]()
		}
	}()
	for _, i := range order {
		unlock, err := children[i].acquireNativeWindow()
		if err != nil {
			return err
		}
		releases = append(releases, unlock)
	}
	snap, err = f.engine.Load()
	if err != nil {
		return err
	}
	if !snap.State.ChildCreationCurrent() {
		return nil
	}
	for i, child := range children {
		actual, err := child.engine.Load()
		if err != nil {
			return err
		}
		plan := snap.State.ChildCreation.Children[i]
		if plan.Carried {
			states[i] = actual.State
			continue
		}
		if _, cancelled := actual.State.AbortDecision(); cancelled || actual.State.Phase != runtime.PhasePreparing {
			return nil
		}
		proof, found := snap.State.ChildWorkspaceProof(plan)
		if !found {
			return fmt.Errorf("child join has no exact workspace proof")
		}
		r := proof.Resource
		if child.envelope != f.envelope || child.admission != f.admission || !reflect.DeepEqual(actual.State.Topology, &snap.State.ChildCreation.Topology) {
			return fmt.Errorf("child join identity differs from its parent")
		}
		exists, err := f.observeWorktree(r.Path, r.Identity, r.Handle)
		if err != nil {
			return err
		}
		if !exists {
			return fmt.Errorf("child join has no registered native worktree")
		}
		if r.Ref != "" {
			ref, err := f.vcs.Ref(r.Ref)
			if err != nil {
				return err
			}
			if ref != r.Identity {
				return fmt.Errorf("child join native ref differs from its receipt")
			}
		}
		digest, err := child.vcs.TreeDigest(r.Identity)
		if err != nil {
			return err
		}
		if digest != proof.Digest {
			return fmt.Errorf("child join native identity/content differs from its receipt")
		}
		if err := child.engine.AcceptPreparedSnapshot(snap.State, protocol.Observation{}); err != nil {
			return err
		}
		actual, err = child.engine.Load()
		if err != nil {
			return err
		}
		states[i] = actual.State
	}
	if err := f.engine.ReleaseChildren(states, protocol.Observation{}); err != nil {
		return err
	}
	released, err := f.engine.Load()
	if err != nil {
		return err
	}
	for _, child := range children {
		if err := child.engine.ActivateChild(released.State, protocol.Observation{}); err != nil {
			return err
		}
	}
	return nil
}

func (f *Facade) activateReleasedChildren(window *heldWindow, parent *protocol.State) error {
	if !parent.ChildCreationCurrent() {
		return nil
	}
	for _, plan := range parent.ChildCreation.Children {
		child, current, err := f.prepareChildReleased(window, parent, plan, OwnerBinding{})
		if err != nil {
			return err
		}
		if child == nil || current == nil || !current.ChildCreationCurrent() {
			return nil
		}
		parent = current
		actual, err := child.engine.Load()
		if isMissingEngineState(err) {
			continue
		}
		if err != nil {
			return err
		}
		if actual.State.Phase != runtime.PhasePreparing {
			continue
		}
		unlock, err := child.acquireNativeWindow()
		if err != nil {
			return err
		}
		err = func() error {
			defer unlock()
			current, err := f.engine.Load()
			if err != nil {
				return err
			}
			return child.engine.ActivateChild(current.State, protocol.Observation{})
		}()
		if err != nil {
			return err
		}
	}
	return nil
}

func (f *Facade) cancelChildren(window *heldWindow, parent *protocol.State) error {
	states := make([]*protocol.State, len(parent.ChildCreation.Children))
	settled := true
	for i, plan := range parent.ChildCreation.Children {
		if _, err := os.Stat(filepath.Join(f.root, EngineNamespace, plan.RunID)); errors.Is(err, fs.ErrNotExist) {
			continue
		} else if err != nil {
			return err
		}
		child, current, err := f.prepareChildReleased(window, parent, plan, OwnerBinding{})
		if err != nil {
			return err
		}
		if child == nil {
			return nil
		}
		parent = current
		unlock, err := child.acquireNativeWindow()
		if err != nil {
			return err
		}
		var run Run
		err = func() error {
			defer unlock()
			_, err := child.engine.Load()
			if isMissingEngineState(err) {
				summary, err := child.readSummary()
				if err == nil {
					states[i] = summary.Termination
				}
				return err
			}
			if err != nil {
				return err
			}
			current, err := f.engine.Load()
			if err != nil {
				return err
			}
			if err := child.engine.CancelChild(current.State, protocol.Observation{}); err != nil {
				return err
			}
			run, err = child.driveInWindow(nil)
			return err
		}()
		if err != nil {
			return err
		}
		if states[i] != nil {
			continue
		}
		if run.Status != "ABORTED" && run.Status != "COMPLETE" {
			settled = false
			continue
		}
		states[i] = run.Termination
		if states[i].SliceReceipt != nil {
			if err := f.acceptSliceReceipt(*states[i].SliceReceipt); err != nil {
				return err
			}
		}
	}
	if !settled {
		return nil
	}
	current, err := f.engine.Load()
	if err != nil {
		return err
	}
	if current.State.CleanupEligible(f.definition) && !current.State.ResourcesCleaned() {
		return f.engine.BeginCleanup(protocol.Observation{}, states...)
	}
	return nil
}

// cleanupChildren keeps checkpoints and their states until the master publisher
// has durable terminal authority. Native effects use each child's own registry.
func (f *Facade) cleanupChildren(window *heldWindow, parent *protocol.State) error {
	states := make([]*protocol.State, len(parent.ChildCreation.Children))
	for i, plan := range parent.ChildCreation.Children {
		child, current, err := f.prepareChildReleased(window, parent, plan, OwnerBinding{})
		if err != nil {
			return err
		}
		if child == nil {
			return nil
		}
		parent = current
		unlock, err := child.acquireNativeWindow()
		if err != nil {
			return err
		}
		err = func() error {
			defer unlock()
			if err := child.engine.BeginCleanup(protocol.Observation{}, parent); err != nil {
				return err
			}
			for {
				progress, err := child.driveNative(nil)
				if err != nil {
					return err
				}
				if !progress {
					break
				}
			}
			actual, err := child.engine.Load()
			if err == nil {
				states[i] = actual.State
			}
			return err
		}()
		if err != nil {
			return err
		}
		if !states[i].ResourcesCleaned() {
			return nil
		}
	}
	return f.engine.BeginCleanup(protocol.Observation{}, states...)
}

func (f *Facade) driveChildWorkspace(window *heldWindow, intent protocol.HostActionIntent, execute bool) (bool, error) {
	parent, err := f.engine.Load()
	if err != nil {
		return false, err
	}
	var p protocol.WorkspaceParameters
	if err := decodeNativeParams(intent, &p); err != nil {
		return false, err
	}
	plan, found := parent.State.CreationChild(p.Resource.ID)
	if !found {
		return false, fmt.Errorf("child workspace intent has no planned child")
	}
	child, _, err := f.prepareChildReleased(window, parent.State, plan, OwnerBinding{})
	if err != nil {
		return false, err
	}
	if child == nil {
		return false, nil
	}
	unlock, err := child.acquireNativeWindow()
	if err != nil {
		return false, err
	}
	defer unlock()
	parent, err = f.engine.Load()
	if err != nil {
		return false, err
	}
	actual, err := child.engine.Load()
	if isMissingEngineState(err) {
		return f.completeNativeIntent(parent.State, intent, false)
	}
	if err != nil {
		return false, err
	}
	_, cancelled := actual.State.AbortDecision()
	mayWrite := execute && parent.State.ChildCreationCurrent() && actual.State.Phase == runtime.PhasePreparing && !cancelled
	if execute && !mayWrite {
		return false, nil
	}
	return f.completeNativeIntent(parent.State, intent, mayWrite)
}

func (f *Facade) cancelReplacedChildren(parent *protocol.State) (bool, error) {
	settled := true
	for _, old := range parent.ChildCreation.Previous.Children {
		if slices.ContainsFunc(parent.ChildCreation.Children, func(c protocol.ChildPreparation) bool { return c.RunID == old.RunID }) {
			continue
		}
		child, err := Open(f.root, old.RunID, f.runtimeFiles)
		if err != nil {
			return false, err
		}
		unlock, err := child.acquireNativeWindow()
		if err != nil {
			return false, err
		}
		err = func() error {
			defer unlock()
			actual, err := child.engine.Load()
			if isMissingEngineState(err) {
				summary, e := child.readSummary()
				err = e
				actual.State = summary.Termination
			}
			if err == nil && actual.State.Phase != runtime.PhaseTerminal {
				err = child.engine.CancelReplacedChild(parent, protocol.Observation{})
				if err == nil {
					run, e := child.driveInWindow(nil)
					err = e
					settled = settled && (run.Status == "ABORTED" || run.Status == "COMPLETE")
					if err == nil && run.Termination != nil && run.Termination.SliceReceipt != nil {
						err = f.acceptSliceReceipt(*run.Termination.SliceReceipt)
					}
				}
			}
			return err
		}()
		if err != nil {
			return false, err
		}
	}
	return settled, nil
}

// Target retirement waits for cancellation through the frozen predecessor's
// original topology authorization before removing its native resources.
func (f *Facade) retireReplacedChildren(parent *protocol.State) (bool, error) {
	settled, err := f.cancelReplacedChildren(parent)
	if err != nil || !settled {
		return false, err
	}
	if err := f.engine.CleanupReplacedTargets(protocol.Observation{}); err != nil {
		return false, err
	}
	current, err := f.engine.Load()
	if err != nil {
		return false, err
	}
	for _, old := range parent.ChildCreation.Previous.Children {
		if !slices.ContainsFunc(parent.ChildCreation.Children, func(c protocol.ChildPreparation) bool { return c.RunID == old.RunID }) && current.State.NativeResources[old.ResourceID].Status != "CLEANED" {
			return false, nil
		}
	}
	return true, nil
}
