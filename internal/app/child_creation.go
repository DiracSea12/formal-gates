package app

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

	"formal-gates/internal/app/runstate"
	"formal-gates/internal/engine/workflow"
)

func (f *Application) request() (StartRequest, error) {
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
func (f *Application) prepareChild(parent *workflow.State, plan workflow.ChildPreparation, owner OwnerBinding) (*Application, error) {
	dir := filepath.Join(f.root, EngineNamespace, plan.RunID)
	established, err := runDirectoryEstablished(dir)
	if err != nil {
		return nil, err
	}
	var child *Application
	if !established {
		req, err := f.request()
		if err != nil {
			return nil, err
		}
		req.NativeHandle = parent.NativeResources[plan.ResourceID].Handle
		req.AdmissionPackageDigest = f.admission.PackageDigest
		req.VCS = parent.NativeVCS()
		req.RunID, req.MasterRunID, req.SliceID = plan.RunID, parent.RunID, plan.SliceID
		start, err := parent.ChildStart(plan)
		if err != nil {
			return nil, err
		}
		req.FlowSelection = parent.FlowSelection
		// The child inherits the master's binding name; startRun reads its
		// current library value when committing the child.
		inherited := stateSettings(parent)
		inherited.Configuration = parent.AppliedConfiguration()
		options := StartOptions{Root: f.root, Request: req, Admission: &f.admission, Settings: inherited, Definition: f.definition, Owner: owner}
		child, _, err = f.dependencies.startRun(options, start, parent.NativeResources[plan.ResourceID].Path)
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
		if child, _, err = f.openRelated(plan.RunID); err != nil {
			return nil, err
		}
	}
	if err := f.checkChildInstallation(child); err != nil {
		return nil, err
	}
	child.vcs = f.vcs.At(parent.NativeResources[plan.ResourceID].Path, parent.NativeResources[plan.ResourceID].Handle)
	return child, nil
}

func (f *Application) checkChildInstallation(child *Application) error {
	if child.envelope != f.envelope || child.admission != f.admission {
		return fmt.Errorf("child installation and version identity differ from the parent")
	}
	return nil
}

// prepareChildReleased prepares one child without holding the parent write
// window across startRun. A nil or unheld window prepares in place. When the
// directory is not established, the window is released, startRun returns, and
// the window is acquired again. The parent state is reloaded; a changed
// creation plan or abort fact returns no child so the caller does not write
// that plan. An established directory is opened while the window stays held.
func (f *Application) prepareChildReleased(window *heldWindow, parent *workflow.State, plan workflow.ChildPreparation, owner OwnerBinding) (*Application, *workflow.State, error) {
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
	child, prepareErr := f.prepareChild(parent, plan, owner)
	if err := window.acquire(f); err != nil {
		return nil, nil, errors.Join(prepareErr, err)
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
	return child, snap.State, prepareErr
}

func (f *Application) finishChildBootstrap(child *Application) error {
	snap, err := child.engine.Load()
	if err != nil || snap.Revision != 1 {
		return err
	}
	parent, err := f.engine.Load()
	if err != nil {
		return err
	}
	return child.engine.BindCostSources(workflow.OwnerCostBinding{}, parent.State.TokenCapMaxTokens, runstate.Observation{})
}

func (f *Application) prepareChildCreation(snapshot workflow.Snapshot) (workflow.Snapshot, error) {
	source, _, err := snapshot.State.ChildPreparationSource()
	if err != nil || source == "" {
		return snapshot, err
	}
	digest, err := f.vcs.TreeDigest(source)
	if err != nil {
		return workflow.Snapshot{}, err
	}
	if err := f.engine.PrepareChildren(digest, runstate.Observation{}); err != nil {
		return workflow.Snapshot{}, err
	}
	return f.engine.Load()
}

// driveChildren owns preparation, native receipt join, release and cancellation.
// The caller holds the parent window except while an unestablished child is
// started. That start takes the configuration lock; the window is acquired
// again before the reloaded plan is recorded.
func (f *Application) driveChildren(window *heldWindow, enqueueChild func(*Application, uint64)) error {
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
		settled, previousErr := f.cancelReplacedChildren(s, enqueueChild)
		return errors.Join(previousErr, f.cancelChildren(window, s, settled, enqueueChild))
	}
	snap, err = f.prepareChildCreation(snap)
	if err != nil {
		return err
	}
	s = snap.State
	if s.RebuildingChildren() {
		ready, err := f.retireReplacedChildren(s, enqueueChild)
		if err != nil {
			return err
		}
		if !ready {
			return nil
		}
	}
	if s.ChildCreation != nil && s.DeliveryComplete(f.definition) && s.CleanupEligible(f.definition) && !s.ResourcesCleaned() {
		if err := f.freezeCleanupSummary(s); err != nil {
			return err
		}
		return f.cleanupChildren(window, s, enqueueChild)
	}
	if s.ChildCreationPublished() {
		return f.activateReleasedChildren(s)
	}
	if !s.ChildCreationCurrent() {
		return nil
	}
	// Configuration binding stays inside startRun. prepareChildReleased drops
	// the parent window for an unestablished child and records only a plan
	// that is still current.
	children := make([]*Application, len(s.ChildCreation.Children))
	states := make([]*workflow.State, len(children))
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
		var actual *workflow.State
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
		if _, cancelled := actual.AbortDecision(); cancelled || actual.Phase == workflow.PhaseTerminal && !plan.Carried {
			return nil
		}
		children[i], states[i] = child, actual
	}
	if !slices.Contains(s.Completed, "children.prepare") {
		plan, _, err := f.engine.Plan(runstate.Observation{})
		if err != nil {
			return err
		}
		if !slices.ContainsFunc(plan.Frontier, func(entry workflow.FrontierEntry) bool { return entry.Step == "children.prepare" }) {
			return nil
		}
	}
	if err := f.engine.RecordPreparedChildren(states, runstate.Observation{}); err != nil {
		return err
	}
	for {
		made, err := f.engine.SignChildWorkspace(runstate.Observation{})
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
	if !snap.State.SegmentedWorkspaces() {
		for _, plan := range snap.State.ChildCreation.Children {
			if _, proven := snap.State.ChildWorkspaceProof(plan); !plan.Carried && !proven {
				return nil
			}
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
		proof, canRelease, err := snap.State.PreparedChildWorkspace(snap.State.ChildCreation.Children[i], actual.State)
		if err != nil || !canRelease {
			return err
		}
		if proof == nil {
			states[i] = actual.State
			continue
		}
		r := proof.Resource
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
		if err := child.engine.AcceptPreparedSnapshot(snap.State, runstate.Observation{}); err != nil {
			return err
		}
		actual, err = child.engine.Load()
		if err != nil {
			return err
		}
		states[i] = actual.State
	}
	if err := f.engine.ReleaseChildren(states, runstate.Observation{}); err != nil {
		return err
	}
	released, err := f.engine.Load()
	if err != nil {
		return err
	}
	for _, child := range children {
		if err := child.engine.ActivateChild(released.State, runstate.Observation{}); err != nil {
			return err
		}
	}
	return nil
}

// The parent window stays held while its published children are opened.
func (f *Application) activateReleasedChildren(parent *workflow.State) error {
	return f.visitEstablishedChildren(parent.ChildActivationRuns(), func(id, _ string) error {
		child, actual, err := f.openRelated(id)
		if err != nil {
			return err
		}
		if err := f.checkChildInstallation(child); err != nil {
			return err
		}
		if !actual.State.ChildActivationPending(parent) {
			return nil
		}
		unlock, err := child.acquireNativeWindow()
		if err != nil {
			return err
		}
		defer unlock()
		return child.engine.ActivateChild(parent, runstate.Observation{})
	})
}

func (f *Application) cancelChildren(window *heldWindow, parent *workflow.State, settled bool, enqueueChild func(*Application, uint64)) error {
	states := make([]*workflow.State, len(parent.ChildCreation.Children))
	var failures error
	for i, plan := range parent.ChildCreation.Children {
		if _, err := os.Stat(filepath.Join(f.root, EngineNamespace, plan.RunID)); errors.Is(err, fs.ErrNotExist) {
			continue
		} else if err != nil {
			failures = errors.Join(failures, err)
			continue
		}
		child, current, err := f.prepareChildReleased(window, parent, plan, OwnerBinding{})
		if err != nil {
			failures = errors.Join(failures, err)
			if !window.held() {
				return failures
			}
			continue
		}
		if child == nil {
			return failures
		}
		parent = current
		states[i], err = f.cancelChild(child, parent, child.engine.CancelChild, enqueueChild)
		if err != nil {
			failures = errors.Join(failures, err)
		}
		settled = settled && states[i] != nil
	}
	if failures != nil || !settled {
		return failures
	}
	current, err := f.engine.Load()
	if err != nil {
		return err
	}
	if current.State.CleanupEligible(f.definition) && !current.State.ResourcesCleaned() {
		return f.engine.BeginCleanup(runstate.Observation{}, states...)
	}
	return nil
}

// cancelChild admits the original parent control and observes settled evidence.
// The application's queue advances a child still holding its own state.
func (f *Application) cancelChild(child *Application, parent *workflow.State, cancel func(*workflow.State, runstate.Observation) error, enqueueChild func(*Application, uint64)) (*workflow.State, error) {
	unlock, err := child.acquireNativeWindow()
	if err != nil {
		return nil, err
	}
	defer unlock()
	actual, summary, err := child.loadStateOrSummary()
	if err != nil {
		return nil, err
	}
	if summary != nil {
		if receipt := actual.State.SliceReceipt; receipt != nil {
			err = f.acceptSliceReceipt(*receipt)
		}
		return actual.State, err
	}
	if err := cancel(parent, runstate.Observation{}); err != nil {
		return nil, err
	}
	if enqueueChild != nil {
		current, err := child.engine.Load()
		if err != nil {
			return nil, err
		}
		enqueueChild(child, current.Revision)
	}
	return nil, nil
}

// cleanupChildren keeps checkpoints and their states until the master publisher
// has durable terminal authority. Native effects use each child's own registry.
func (f *Application) cleanupChildren(window *heldWindow, parent *workflow.State, enqueueChild func(*Application, uint64)) error {
	states := make([]*workflow.State, len(parent.ChildCreation.Children))
	settled := true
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
			if err := child.engine.BeginCleanup(runstate.Observation{}, parent); err != nil {
				return err
			}
			actual, err := child.engine.Load()
			if err == nil {
				states[i] = actual.State
				if !actual.State.ResourcesCleaned() && enqueueChild != nil {
					enqueueChild(child, actual.Revision)
				}
			}
			return err
		}()
		if err != nil {
			return err
		}
		settled = settled && states[i].ResourcesCleaned()
	}
	if !settled {
		return nil
	}
	return f.engine.BeginCleanup(runstate.Observation{}, states...)
}

func (f *Application) driveChildWorkspace(window *heldWindow, intent workflow.HostActionIntent, execute bool) (bool, error) {
	parent, err := f.engine.Load()
	if err != nil {
		return false, err
	}
	var p workflow.WorkspaceParameters
	if err := decodeNativeParams(intent, &p); err != nil {
		return false, err
	}
	plan, found := parent.State.CreationChild(p.Resource.ID)
	if !found {
		if parent.State.ReplacedChildTarget(p.Resource.ID) {
			if execute {
				return false, nil
			}
			return f.completeNativeIntent(parent.State, intent, false)
		}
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
	mayWrite := execute && parent.State.ChildCreationCurrent() && actual.State.Phase == workflow.PhasePreparing && !cancelled
	if execute && !mayWrite {
		return false, nil
	}
	return f.completeNativeIntent(parent.State, intent, mayWrite)
}

func (f *Application) cancelReplacedChildren(parent *workflow.State, enqueueChild func(*Application, uint64)) (bool, error) {
	settled := true
	var failures error
	for _, old := range parent.ReplacedChildren() {
		established, err := runDirectoryEstablished(filepath.Join(f.root, EngineNamespace, old.RunID))
		if err != nil {
			failures = errors.Join(failures, err)
			continue
		}
		if !established {
			continue
		}
		child, _, err := f.openRelated(old.RunID)
		if err != nil {
			failures = errors.Join(failures, err)
			continue
		}
		actual, err := f.cancelChild(child, parent, child.engine.CancelReplacedChild, enqueueChild)
		if err != nil {
			failures = errors.Join(failures, err)
		}
		settled = settled && actual != nil && actual.ResourcesCleaned()
	}
	return settled && failures == nil, failures
}

// Target retirement waits for cancellation through the frozen predecessor's
// original topology authorization before removing its native resources.
func (f *Application) retireReplacedChildren(parent *workflow.State, enqueueChild func(*Application, uint64)) (bool, error) {
	settled, err := f.cancelReplacedChildren(parent, enqueueChild)
	if err != nil || !settled {
		return false, err
	}
	if err := f.engine.CleanupReplacedTargets(runstate.Observation{}); err != nil {
		return false, err
	}
	current, err := f.engine.Load()
	if err != nil {
		return false, err
	}
	return current.State.ReplacedTargetsCleaned(), nil
}
