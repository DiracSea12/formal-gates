package app

import (
	"errors"
	"fmt"
	"maps"
	"os"
	"path/filepath"

	"formal-gates/internal/app/runstate"
	"formal-gates/internal/engine/workflow"
	"formal-gates/internal/lifecycle"
	"formal-gates/internal/prompts"
	"formal-gates/internal/settings"
)

// heldWindow is one acquired write window. Drive releases it before startRun
// so the configuration lock is taken first, then acquires it again before
// the parent records the child.
type heldWindow struct {
	unlock func()
}

func (w *heldWindow) held() bool {
	return w != nil && w.unlock != nil
}

func (w *heldWindow) release() {
	if !w.held() {
		return
	}
	unlock := w.unlock
	w.unlock = nil
	unlock()
}

func (w *heldWindow) acquire(f *Application) error {
	if w == nil || w.unlock != nil {
		return nil
	}
	unlock, err := f.acquireWriteWindow()
	if err != nil {
		return err
	}
	w.unlock = unlock
	return nil
}

// acquireWriteWindow holds gate sources stable before taking run write windows.
func (f *Application) acquireWriteWindow() (unlock func(), err error) {
	home, err := os.UserHomeDir()
	if err != nil {
		return nil, err
	}
	unlockGates, err := prompts.ReadLockGateFiles(f.admission.Target, f.root, home)
	if err != nil {
		return nil, err
	}
	if err := verifyAdmissionSnapshot(f.admission); err != nil {
		unlockGates()
		return nil, err
	}
	userGates, _ := settings.GateDirs(f.root, home)
	if err := lifecycle.RegisterProjectLocation(lifecycle.ProjectLocations(userGates), f.root); err != nil {
		unlockGates()
		return nil, err
	}
	unlockNative, err := f.acquireRunWriteWindow()
	if err != nil {
		unlockGates()
		return nil, err
	}
	return func() { unlockNative(); unlockGates() }, nil
}

func (f *Application) acquireRunWriteWindow() (unlock func(), err error) {
	snap, err := f.engine.Load()
	if err != nil {
		if isMissingEngineState(err) {
			return f.acquireNativeWindow()
		}
		return nil, err
	}
	if snap.State.SliceChild == nil {
		u, err := f.acquireNativeWindow()
		if err != nil {
			return nil, err
		}
		defer func() {
			if unlock == nil {
				u()
			}
		}()
		current, err := f.engine.Load()
		if isMissingEngineState(err) {
			return u, nil
		} else if err != nil {
			return nil, err
		}
		if err = f.syncReleasedChildren(current.State, nil); err != nil {
			return nil, err
		}
		return u, nil
	}
	parent, _, err := f.openRelated(snap.State.SliceChild.MasterRunID)
	if err != nil {
		return nil, err
	}
	up, err := parent.acquireNativeWindow()
	if err != nil {
		return nil, err
	}
	defer func() {
		if unlock == nil {
			up()
		}
	}()
	uc, err := f.acquireNativeWindow()
	if err != nil {
		return nil, err
	}
	defer func() {
		if unlock == nil {
			uc()
		}
	}()
	release := func() { uc(); up() }
	actual, err := f.engine.Load()
	if isMissingEngineState(err) {
		return release, nil
	}
	if err != nil {
		return nil, err
	}
	current, err := parent.engine.Load()
	if err == nil {
		err = f.recordIntakeReceipt(actual.State)
	}
	if err == nil {
		err = f.engine.SyncParentReset(current.State, runstate.Observation{})
	}
	if err == nil {
		err = f.engine.SyncParentRequirement(current.State, runstate.Observation{})
	}
	if err == nil {
		err = f.engine.ActivateChild(current.State, runstate.Observation{})
	}
	if err != nil {
		return nil, err
	}
	return release, nil
}

func (f *Application) requirementChildren(state *workflow.State, change *workflow.RequirementDecisionPackage, choices []ChildChoice, names map[workflow.TaskKey]string) ([]workflow.ChildRequirementDecision, error) {
	if state == nil {
		snap, err := f.engine.Load()
		if err != nil {
			return nil, err
		}
		state = snap.State
	}
	var changedPoints []string
	if change != nil {
		changedPoints = change.Impact.Points()
	}
	var out []workflow.ChildRequirementDecision
	if state.SliceChild != nil || state.ChildCreation == nil {
		return out, nil
	}
	ids := childRunIDs(state)
	children, err := f.childStates(ids)
	if err != nil {
		return nil, err
	}
	if len(choices) > len(children) {
		return nil, fmt.Errorf("there are only %d current children", len(children))
	}
	for i, child := range children {
		var choice ChildChoice
		if i < len(choices) {
			choice = choices[i]
		}
		actual := child.snapshot.State
		work, err := bindWork(actual.DerivedRequirementWork(child.requirementWork(), changedPoints, child.app.definition), choice.Work)
		if err != nil {
			return nil, fmt.Errorf("child %d: %w", i+1, err)
		}
		material := actual.ChildRequirementMaterial(work)
		if err := choice.bind(&material); err != nil {
			return nil, fmt.Errorf("child %d: %w", i+1, err)
		}
		material.EnteredMainline = state.SliceEnteredMainline(child.app.runID)
		out = append(out, material)
		if names != nil {
			maps.Copy(names, actual.DutyNames(child.app.definition))
		}
	}
	return out, nil
}

// validateChildDispositions refuses redoing what a slice already delivered into
// the mainline: the master's own obligations cover it from then on.
func validateChildDispositions(pkg workflow.RequirementDecisionPackage) error {
	if len(pkg.Children) > 0 && pkg.Impact == nil {
		return fmt.Errorf("split requirement confirmation requires the complete changed/transitive impact inventory")
	}
	for _, child := range pkg.Children {
		if child.EnteredMainline && !pkg.RedoTopology && child.Redoes() {
			return fmt.Errorf("entered slice %s is retained as source evidence; decide affected master obligations", child.ChildRunID)
		}
	}
	return nil
}

func (f *Application) syncReleasedChildren(state *workflow.State, enqueueChild func(*Application, uint64)) error {
	if state == nil {
		snap, err := f.engine.Load()
		if err != nil {
			return err
		}
		state = snap.State
	}
	if state.SliceChild != nil || state.ChildCreation == nil {
		return nil
	}
	return f.visitEstablishedChildren(childRunIDs(state), func(id, path string) error {
		if filepath.Base(path) != "state.json" {
			return nil
		}
		window := Application{admission: f.admission, stateDir: filepath.Dir(path)}
		unlock, err := window.acquireNativeWindow()
		if err != nil {
			return err
		}
		defer unlock()
		child, actual, err := f.openRelated(id)
		if errors.Is(err, errStaleFencingToken) {
			return nil
		}
		if err != nil || actual.State == nil {
			return err
		}
		if err := child.recordIntakeReceipt(actual.State); err != nil {
			return err
		}
		if err := child.engine.SyncParentReset(state, runstate.Observation{}); err != nil {
			return err
		}
		if actual.State.Phase != workflow.PhasePreparing {
			if err := child.engine.SyncParentRequirement(state, runstate.Observation{}); err != nil {
				return err
			}
		}
		actual, err = child.engine.Load()
		if err != nil {
			return err
		}
		if actual.State.SliceChild != nil && state.SliceChildren[actual.State.SliceChild.SliceID] == id {
			if err := f.engine.RecordChildControl(actual.State, runstate.Observation{}); err != nil {
				return err
			}
		}
		if actual.State.ResetPending() && enqueueChild != nil {
			enqueueChild(child, actual.Revision)
		}
		return nil
	})
}

func (f *Application) recordChildControl(state *workflow.State) error {
	if state.SliceChild == nil {
		return nil
	}
	parent, _, err := f.openRelated(state.SliceChild.MasterRunID)
	if err != nil {
		return err
	}
	return parent.engine.RecordChildControl(state, runstate.Observation{})
}

// currentResetPreview observes what a reset would do now: the run's own scope,
// its registered materials and its children.
func (f *Application) currentResetPreview(snapshot workflow.Snapshot) (workflow.ResetPreview, IntakePreview, error) {
	preview := snapshot.State.ResetPreview()
	preview.Work = snapshot.State.RequirementWork(f.definition)
	intake, err := f.currentIntake(snapshot.State)
	if err != nil {
		return preview, intake, err
	}
	preview.Intake = &intake.IntakeCandidate
	preview.RequirementRevision = revisionLike(snapshot.State.RequirementRevision(), intake.Revision)
	if preview.RequirementRevision != snapshot.State.RequirementRevision() && !snapshot.State.PlanSettled() {
		if err := intake.validateRouteDraft(); err != nil {
			return preview, intake, err
		}
	}
	if err := f.resetChildrenPreview(&preview); err != nil {
		return preview, intake, err
	}
	preview.Digest = preview.CanonicalDigest()
	return preview, intake, nil
}

func (f *Application) resetChildrenPreview(preview *workflow.ResetPreview) error {
	children, err := f.childStates(preview.Children)
	if err != nil {
		return err
	}
	for _, child := range children {
		p := child.snapshot.State.ResetPreview()
		p.Work = child.requirementWork()
		p.RequirementRevision = preview.RequirementRevision
		p.Intake = preview.Intake
		p.Digest = p.CanonicalDigest()
		preview.ChildPreviews = append(preview.ChildPreviews, p)
	}
	return nil
}

// Reset re-registration observes the complete confirmed document through the
// same requirement handler. Drive resumes this observation after response loss.
func (f *Application) syncResetRequirement() error {
	snap, err := f.engine.Load()
	if isMissingEngineState(err) {
		return nil
	}
	if err != nil {
		return err
	}
	s := snap.State
	if s.ResetPending() || len(s.RequirementRevisions) < 2 {
		return nil
	}
	entry := s.RequirementRevisions[len(s.RequirementRevisions)-1]
	if entry.Source != workflow.RequirementSourceReset || s.Validation == nil || s.Validation.Generation == entry.StateRevision {
		return nil
	}
	req, err := f.request()
	if err != nil {
		return err
	}
	return f.submitRequirementObservation(workflow.EventID("reset-requirement:"+entry.RequestID), entry.Revision, req.IntakeConfirmationReceipt.RequirementSource)
}

type childState struct {
	app      *Application
	snapshot workflow.Snapshot
	live     bool
}

func (child childState) requirementWork() []workflow.RequirementWork {
	if !child.live {
		return nil
	}
	return child.snapshot.State.RequirementWork(child.app.definition)
}

func childRunIDs(state *workflow.State) []string {
	ids := make([]string, len(state.ChildCreation.Children))
	for i, plan := range state.ChildCreation.Children {
		ids[i] = plan.RunID
	}
	return ids
}

func (f *Application) childStates(ids []string) ([]childState, error) {
	var children []childState
	err := f.visitEstablishedChildren(ids, func(id, _ string) error {
		child, snapshot, err := f.openRelated(id)
		if errors.Is(err, errStaleFencingToken) {
			return nil
		}
		if err != nil {
			return err
		}
		live := snapshot.State != nil
		if !live {
			snapshot, err = child.currentOrTerminalState()
			if err != nil {
				return err
			}
		}
		children = append(children, childState{app: child, snapshot: snapshot, live: live})
		return nil
	})
	return children, err
}

func (f *Application) visitEstablishedChildren(ids []string, visit func(id, path string) error) error {
	for _, id := range ids {
		dir := filepath.Join(f.root, EngineNamespace, id)
		path, err := inspectRunEvidence(dir, true, func(path string) error {
			_, err := os.Stat(path)
			return err
		})
		if os.IsNotExist(err) {
			continue
		}
		if err != nil {
			return err
		}
		if err := visit(id, path); err != nil {
			return err
		}
	}
	return nil
}
