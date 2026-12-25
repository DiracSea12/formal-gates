package workflow

import (
	"iter"
	"maps"
	"slices"
	"strings"

	"formal-gates/internal/engine/definition"
	"formal-gates/internal/engine/plan"
)

// ChildCreation is the master's immutable preparation plan. SliceChildren
// alone authorizes released children; this intent owns the preceding work.
type ChildCreation struct {
	PlanID              string                     `json:"planId,omitempty"`
	RequestID           string                     `json:"requestId,omitempty"`
	Previous            *ChildCreation             `json:"previous,omitempty"`
	RequirementRevision string                     `json:"requirementRevision"`
	Intake              *IntakeConfirmationReceipt `json:"intake,omitempty"`
	Coverage            *CoverageInventory         `json:"coverage,omitempty"`
	Topology            TopologyBinding            `json:"topology"`
	Source              string                     `json:"source"`
	Digest              string                     `json:"digest"`
	Children            []ChildPreparation         `json:"children"`
}

type ChildPreparation struct {
	SliceID    string `json:"sliceId"`
	RunID      string `json:"runId"`
	ResourceID string `json:"resourceId"`
	Carried    bool   `json:"carried,omitempty"`
}

func (s *State) ChildCreationCurrent() bool {
	return s.childCreationAllowed() && s.childCreationMatchesTopology()
}

func (s *State) childCreationAllowed() bool {
	return s.SliceChild == nil && s.Phase != PhaseTerminal && !s.abortRequested() && !s.requirementChangePending()
}

func (s *State) childCreationMatchesTopology() bool {
	return s.ChildCreation != nil && digestOfCanonical(s.ChildCreation.Topology) == digestOfCanonical(s.Topology)
}

func (s *State) ChildStartup(runID string) (*SliceRunStart, error) {
	child, current := s.CreationChildByRun(runID)
	if !current || !s.resourceUsable(child.ResourceID) {
		return nil, validationError("child startup no longer belongs to the parent's creation plan")
	}
	return s.ChildStart(child)
}

func (s *State) ChildStart(child ChildPreparation) (*SliceRunStart, error) {
	if child.Carried && s.ChildCreation.Previous != nil {
		parent := *s
		parent.ChildCreation = s.ChildCreation.Previous
		for _, previous := range parent.ChildCreation.Children {
			if previous.RunID == child.RunID {
				return parent.ChildStart(previous)
			}
		}
	}
	start := &SliceRunStart{Binding: SliceChildBinding{MasterRunID: s.RunID, SliceID: child.SliceID, RequirementRevision: s.ChildCreation.RequirementRevision, InheritedIntake: s.ChildCreation.Intake, Coverage: s.ChildCreation.Coverage}, Topology: copyTopology(s.ChildCreation.Topology)}
	if id := s.ChildCreation.PlanID; id != "" {
		proposal := s.acceptedPlanProposal(id)
		parent := *s
		parent.Topology = &s.ChildCreation.Topology
		projection, err := parent.sliceDevelopmentPlan(proposal, child.SliceID)
		if err != nil {
			return nil, err
		}
		start.Binding.PlanID, start.Binding.ProjectionID, start.Plan = id, plan.ContractDigest(projection), projection
	}
	if s.FlowSelection != nil {
		start.FlowSelection = &FlowSelection{Disabled: slices.Clone(s.FlowSelection.Disabled)}
	}
	return start, nil
}

func (s *State) CreationChild(resourceID string) (ChildPreparation, bool) {
	return s.creationChild(func(child ChildPreparation) bool { return child.ResourceID == resourceID })
}

// ChildPreparationSource identifies the tree and original authorization needed
// to prepare or replace a split. An empty source means no tree read is due.
func (s *State) ChildPreparationSource() (string, string, error) {
	if !s.childCreationAllowed() || s.Topology == nil || s.NativeRoot == "" || s.childCreationMatchesTopology() || s.ChildCreation == nil && s.Topology.Decision != plan.TopologySplit {
		return "", "", nil
	}
	request := ""
	if s.ChildCreation != nil {
		for _, entry := range s.RequirementRevisions {
			if slices.Contains(entry.DecidedScope, "topology") {
				request = entry.RequestID
			}
		}
		if request == "" {
			return "", "", validationError("topology rebuild requires a confirmed requirement authorization")
		}
	}
	return s.AcceptedNativeSnapshot(), request, nil
}

func (e *Evaluation) PrepareChildren(sourceDigest string) error {
	revision, s := e.before.Revision, e.before.State
	if err := s.errWriteBarrier("child preparation"); err != nil {
		return err
	}
	source, request, err := s.ChildPreparationSource()
	if err != nil {
		return err
	}
	if source == "" && s.childCreationMatchesTopology() {
		return nil
	}
	if source == "" || sourceDigest == "" {
		return validationError("child preparation requires an active native split master")
	}
	previous := s.ChildCreation
	planID, _, _ := s.confirmedDevelopmentPlan()
	c := &ChildCreation{PlanID: planID, Previous: previous, RequestID: request, RequirementRevision: s.RequirementRevision(), Intake: s.CurrentIntakeConfirmation(), Coverage: s.confirmedCoverage(), Topology: copyTopology(*s.Topology), Source: source, Digest: sourceDigest}
	if s.NativeResources == nil {
		s.NativeResources = map[string]NativeResource{}
	}
sliceLoop:
	for _, sliceID := range c.Topology.Slices {
		if previous != nil {
			_, choice := s.childRequirementDecision(s.SliceChildren[sliceID])
			if choice != nil && choice.ReceiptDisposition == RequirementWorkCarry && choice.RouteDisposition == RequirementWorkCarry && !slices.ContainsFunc(choice.WorkDecisions, func(w RequirementWorkDecision) bool { return w.Disposition != RequirementWorkCarry }) {
				for _, child := range previous.Children {
					if child.SliceID == sliceID {
						child.Carried = true
						c.Children = append(c.Children, child)
						continue sliceLoop
					}
				}
			}
		}
		digest := digestOfCanonical(struct{ Master, Slice string }{s.RunID, sliceID})
		if request != "" {
			digest = digestOfCanonical(struct{ Master, Slice, Request string }{s.RunID, sliceID, request})
		}
		id := "child-" + strings.TrimPrefix(digest, "sha256:")
		r := s.resource("child-target", c.Source, id)
		s.NativeResources[r.ID] = r
		c.Children = append(c.Children, ChildPreparation{SliceID: sliceID, RunID: id, ResourceID: r.ID})
	}
	s.Completed = slices.DeleteFunc(s.Completed, func(step definition.StepID) bool {
		return step == "children.prepare" || step == "children.workspace" || step == "children.publish"
	})
	s.ChildCreation = c
	_, err = e.commit(s, revision)
	return err
}

// preparedChild verifies creation origin and the configuration binding.
// Applied library values do not identify a child.
func (s *State) preparedChild(child ChildPreparation, actual *State) bool {
	if actual == nil || actual.SliceChild == nil {
		return false
	}
	expected, err := s.ChildStart(child)
	if err != nil {
		return false
	}
	return actual.NativeVCS() == s.NativeVCS() &&
		actual.NativeHandle == s.NativeResources[child.ResourceID].Handle &&
		actual.RunID == child.RunID &&
		actual.BaseSnapshot == s.BaseSnapshot &&
		actual.NativeRoot == s.NativeResources[child.ResourceID].Path &&
		actual.SliceChild.PlanID == expected.Binding.PlanID &&
		actual.SliceChild.ProjectionID == expected.Binding.ProjectionID &&
		actual.SliceChild.MasterRunID == expected.Binding.MasterRunID &&
		actual.SliceChild.SliceID == expected.Binding.SliceID &&
		actual.SliceChild.RequirementRevision == expected.Binding.RequirementRevision &&
		digestOfCanonical(actual.SliceChild.InheritedIntake) == digestOfCanonical(expected.Binding.InheritedIntake) &&
		digestOfCanonical(actual.SliceChild.Coverage) == digestOfCanonical(expected.Binding.Coverage) &&
		digestOfCanonical(actual.Topology) == digestOfCanonical(expected.Topology) &&
		actual.ConfigurationName() == s.ConfigurationName() &&
		actual.IntakeConfirmationReceipt != nil && s.IntakeConfirmationReceipt != nil &&
		sameIntakeConfirmation(*actual.IntakeConfirmationReceipt, *s.IntakeConfirmationReceipt)
}

func (e *Evaluation) RecordPreparedChildren(children []*State) error {
	revision, s := e.before.Revision, e.before.State
	if !s.ChildCreationCurrent() || len(children) != len(s.ChildCreation.Children) {
		return validationError("child preparation no longer matches the master")
	}
	if slices.Contains(s.Completed, definition.StepID("children.prepare")) {
		return nil
	}
	for i, child := range s.ChildCreation.Children {
		if !s.preparedChild(child, children[i]) || !child.Carried && (children[i].Phase != PhasePreparing || children[i].abortRequested()) {
			return validationError("child preparation does not prove the planned child")
		}
	}
	if err := s.CompleteStep("children.prepare", e.cfg.Definition); err != nil {
		return err
	}
	_, err := e.commit(s, revision)
	return err
}

func (e *Evaluation) SignChildWorkspace() (bool, error) {
	revision, s := e.before.Revision, e.before.State
	if !s.ChildCreationCurrent() || !slices.Contains(s.Completed, definition.StepID("children.prepare")) {
		return false, nil
	}
	for _, child := range s.ChildCreation.Children {
		start, ready := s.workspaceStartCandidate(child.SliceID)
		if s.SliceChildren[child.SliceID] == child.RunID || !ready {
			continue
		}
		r := s.NativeResources[child.ResourceID]
		if r.Status == "READY" {
			continue
		}
		pending := false
		for _, intent := range s.PendingHostActions {
			if intent.Adapter == nil || intent.Adapter.Operation != "op.workspace" {
				continue
			}
			p, err := adapterParams[WorkspaceParameters](intent, "op.workspace")
			if err != nil {
				return false, err
			}
			pending = pending || p.Resource.ID == r.ID
		}
		if pending {
			continue
		}
		r.Source, r.SourceDigest = start.Identity, start.Digest
		s.NativeResources[r.ID] = r
		intent, err := e.prepareAdapterIntent(s, revision+1, "op.workspace", WorkspaceParameters{Resource: r, RequirementRevision: s.ChildCreation.RequirementRevision}, "")
		if err != nil {
			return false, err
		}
		s.PendingHostActions[intent.ActionID] = intent
		_, err = e.commit(s, revision)
		return err == nil, err
	}
	return false, nil
}

func (s *State) ChildWorkspaceProof(child ChildPreparation) (WorkspaceEvidence, bool) {
	for _, receipt := range s.HostActionReceipts {
		if receipt.AdapterOperation != "op.workspace" || receipt.Status != HostActionStatusExecuted {
			continue
		}
		var evidence WorkspaceEvidence
		if decodeAdapterValues(receipt, &evidence) != nil || evidence.Resource.ID != child.ResourceID {
			continue
		}
		intent, found := s.HostIntent(receipt.ActionID)
		if !found || intent.Step != "children.workspace" || validateResourceReceipt(intent, receipt) != nil || evidence.Digest != s.NativeResources[child.ResourceID].SourceDigest || s.NativeVCS() == "git" && evidence.Resource.Identity != s.NativeResources[child.ResourceID].Source {
			continue
		}
		return evidence, true
	}
	return WorkspaceEvidence{}, false
}

// PreparedChildWorkspace supplies the original proof to verify before joining
// an unpublished child. A child that cannot join yet holds the release. An
// absent proof leaves workspace readiness to the existing release rules.
func (s *State) PreparedChildWorkspace(child ChildPreparation, actual *State) (proof *WorkspaceEvidence, canRelease bool, err error) {
	if child.Carried || s.SliceChildren[child.SliceID] == child.RunID {
		return nil, true, nil
	}
	if actual.Phase != PhasePreparing || actual.abortRequested() {
		return nil, false, nil
	}
	workspace, found := s.ChildWorkspaceProof(child)
	if !found {
		return nil, true, nil
	}
	if !s.preparedChild(child, actual) {
		return nil, false, validationError("prepared child differs from its creation binding")
	}
	if actual.InitialSnapshot != "" && actual.InitialSnapshot != workspace.Resource.Identity {
		return nil, false, validationError("child initial snapshot is immutable")
	}
	return &workspace, true, nil
}

// AcceptPreparedSnapshot binds the first native identity only from the
// master's original typed workspace proof while both run windows are held.
func (e *Evaluation) AcceptPreparedSnapshot(parent *State) error {
	revision, s := e.before.Revision, e.before.State
	if !parent.ChildCreationCurrent() {
		return validationError("prepared child cannot accept a native snapshot")
	}
	child, found := parent.CreationChildByRun(s.RunID)
	if !found {
		return validationError("prepared child differs from its creation binding")
	}
	proof, canRelease, err := parent.PreparedChildWorkspace(child, s)
	if err != nil {
		return err
	}
	if !canRelease {
		return validationError("prepared child cannot accept a native snapshot")
	}
	if proof == nil {
		return validationError("prepared child has no exact workspace proof")
	}
	if s.InitialSnapshot != "" {
		return nil
	}
	s.InitialSnapshot = proof.Resource.Identity
	_, err = e.commit(s, revision)
	return err
}

func (s *State) CreationChildByRun(runID string) (ChildPreparation, bool) {
	return s.creationChild(func(child ChildPreparation) bool { return child.RunID == runID })
}

func (e *Evaluation) ReleaseChildren(children []*State) error {
	revision, s := e.before.Revision, e.before.State
	if !s.ChildCreationCurrent() || len(children) != len(s.ChildCreation.Children) {
		return validationError("child release no longer matches the master")
	}
	released := make(map[string]string, len(s.ChildCreation.Children))
	for i, child := range s.ChildCreation.Children {
		if s.SliceChildren[child.SliceID] == child.RunID {
			released[child.SliceID] = child.RunID
			continue
		}
		if _, proven := s.ChildWorkspaceProof(child); !child.Carried && !proven {
			if !s.SegmentedWorkspaces() {
				return validationError("child release lacks an exact workspace receipt")
			}
			continue
		}
		actual := children[i]
		if !s.preparedChild(child, actual) || !child.Carried && (actual.Phase != PhasePreparing || actual.abortRequested() || actual.InitialSnapshot != s.childInitialSnapshot(child)) {
			return validationError("child release lacks a live prepared child")
		}
		released[child.SliceID] = child.RunID
	}
	completed := len(released) == len(s.ChildCreation.Children) && !s.ChildCreationPublished()
	if completed {
		for _, step := range []definition.StepID{"children.workspace", "children.publish"} {
			if err := s.CompleteStep(step, e.cfg.Definition); err != nil {
				return err
			}
		}
	}
	if !completed && maps.Equal(released, s.SliceChildren) {
		return nil
	}
	s.SliceChildren = released
	_, err := e.commit(s, revision)
	return err
}

func (s *State) ChildActivationRuns() []string {
	if !s.ChildCreationCurrent() {
		return nil
	}
	return slices.Sorted(maps.Values(s.SliceChildren))
}

// ChildActivationPending reports whether release has been recorded for this
// preparing run. ActivateChild verifies the original binding and workspace.
func (s *State) ChildActivationPending(parent *State) bool {
	if s == nil || s.Phase != PhasePreparing || !parent.ChildCreationCurrent() {
		return false
	}
	for _, run := range parent.SliceChildren {
		if run == s.RunID {
			return true
		}
	}
	return false
}

func (e *Evaluation) ActivateChild(parent *State) error {
	revision, s := e.before.Revision, e.before.State
	if !s.ChildActivationPending(parent) {
		return nil
	}
	child, found := parent.CreationChildByRun(s.RunID)
	proof, proven := parent.ChildWorkspaceProof(child)
	if !found || !s.ReleasedBy(parent) || !parent.preparedChild(child, s) || !proven || s.InitialSnapshot != proof.Resource.Identity || s.abortRequested() {
		return validationError("child activation lacks current parent release authority")
	}
	if err := s.TransitionPhase(PhaseTopologyAndRoute); err != nil {
		return err
	}
	_, err := e.commit(s, revision)
	return err
}

func (e *Evaluation) CancelChild(parent *State) error {
	revision, s := e.before.Revision, e.before.State
	if s.Phase == PhaseTerminal || s.abortRequested() {
		return nil
	}
	child, found := parent.CreationChildByRun(s.RunID)
	d, cancelled := parent.AbortDecision()
	record, recorded := parent.AbortEvent()
	if !found || !cancelled || !recorded || !parent.preparedChild(child, s) {
		return validationError("child cancellation lacks parent authority")
	}
	s.SliceChild.ParentAbort = &AbortAuthority{Decision: d, Event: record, RequestDigest: parent.requestDigest(d.RequestID)}
	_, err := e.commit(s, revision)
	return err
}

// Creation targets outlive their children until abort or delivered-master
// release has cleaned every child's own native resources.
func (s *State) childTargetsCleanable(children []*State) bool {
	if s.ChildCreation == nil {
		return true
	}
	if len(children) != len(s.ChildCreation.Children) {
		return false
	}
	for i, child := range s.ChildCreation.Children {
		actual := children[i]
		if actual == nil {
			if len(s.SliceChildren) != 0 && s.ChildCreation.Previous == nil {
				return false
			}
			continue
		}
		released := actual.Phase == PhaseTerminal
		if !s.abortRequested() {
			receipt, accepted := s.SliceReceipts[child.RunID]
			released = actual.Phase == PhaseSliceReady && actual.SliceReceipt != nil && accepted && receipt.Digest == actual.SliceReceipt.Digest
		}
		if !s.preparedChild(child, actual) || !released || !actual.ResourcesCleaned() {
			return false
		}
	}
	return true
}

func (s *State) creationStepSettled(step definition.StepID) bool {
	return s.SliceChild != nil || s.ChildCreation == nil && s.Topology != nil && s.Topology.Decision != plan.TopologySplit || slices.Contains(s.Completed, step)
}

func (s *State) creationWorkspaceCurrent(p WorkspaceParameters) bool {
	child, found := s.CreationChild(p.Resource.ID)
	return found && s.ChildCreationCurrent() && s.SliceChildren[child.SliceID] != child.RunID && p.Generation == 0 && p.RouteScope == "" && p.RequirementRevision == s.ChildCreation.RequirementRevision && s.NativeResources[child.ResourceID] == p.Resource && s.resourceUsable(p.Resource.ID)
}

func (s *State) RebuildingChildren() bool {
	return !s.abortRequested() && s.ChildCreation != nil && s.ChildCreation.Previous != nil && !s.ChildCreationPublished()
}

func (s *State) ChildCreationPublished() bool {
	return slices.Contains(s.Completed, definition.StepID("children.publish"))
}

// ReplacedChildren returns former members whose native targets still need cleanup.
func (s *State) ReplacedChildren() []ChildPreparation {
	var children []ChildPreparation
	for child := range s.replacedChildren() {
		if s.NativeResources[child.ResourceID].Status != resourceCleaned {
			children = append(children, child)
		}
	}
	return children
}

// ReplacedChildRunIDs identifies original children whose recorded evidence remains readable.
func (s *State) ReplacedChildRunIDs() []string {
	var ids []string
	for child := range s.replacedChildren() {
		if s.SliceChildren[child.SliceID] != child.RunID {
			ids = append(ids, child.RunID)
		}
	}
	return ids
}

// replacedChildren yields each former member and the first plan that displaced it.
func (s *State) replacedChildren() iter.Seq2[ChildPreparation, *ChildCreation] {
	return func(yield func(ChildPreparation, *ChildCreation) bool) {
		if s.ChildCreation == nil {
			return
		}
		seen := map[string]bool{}
		for _, child := range s.ChildCreation.Children {
			seen[child.RunID] = true
		}
		for replacement := s.ChildCreation; replacement.Previous != nil; replacement = replacement.Previous {
			for _, child := range replacement.Previous.Children {
				if seen[child.RunID] {
					continue
				}
				seen[child.RunID] = true
				if !yield(child, replacement) {
					return
				}
			}
		}
	}
}

func (s *State) ReplacedChildTarget(id string) bool {
	for child := range s.replacedChildren() {
		if child.ResourceID == id {
			return true
		}
	}
	return false
}

func (e *Evaluation) CancelReplacedChild(parent *State) error {
	revision, s := e.before.Revision, e.before.State
	authority, err := parent.replacedChildAuthority(s)
	if err != nil {
		return err
	}
	if authority == nil {
		return validationError("replaced child lacks authorized topology")
	}
	if s.Phase == PhaseTerminal || s.abortRequested() {
		return nil
	}
	s.SliceChild.ParentAbort = authority
	_, err = e.commit(s, revision)
	return err
}

func (s *State) replacedChildAuthority(child *State) (*AbortAuthority, error) {
	for plan, replacement := range s.replacedChildren() {
		if plan.RunID != child.RunID {
			continue
		}
		original := *s
		original.ChildCreation = replacement.Previous
		if !original.preparedChild(plan, child) {
			return nil, validationError("replaced child origin is not exact")
		}
		d := s.Decisions[replacement.RequestID]
		event, recorded := s.Events[d.EventID]
		if !recorded {
			return nil, validationError("topology replacement lacks original user decision")
		}
		for i := range s.RequirementRevisions {
			authorization := &s.RequirementRevisions[i]
			if authorization.RequestID == replacement.RequestID && slices.Contains(authorization.DecidedScope, "topology") {
				return &AbortAuthority{Decision: d, Event: event, RequestDigest: s.requestDigest(d.RequestID), Requirement: authorization}, nil
			}
		}
		return nil, validationError("child replacement lacks confirmed topology scope")
	}
	return nil, nil
}

// replacedTargetResources derives the outstanding cleanup debt from the frozen
// predecessor and current child membership. Carried and new targets remain live.
func (s *State) replacedTargetResources() []NativeResource {
	var resources []NativeResource
	for _, old := range s.ReplacedChildren() {
		resources = append(resources, s.NativeResources[old.ResourceID])
	}
	slices.SortFunc(resources, func(a, b NativeResource) int { return strings.Compare(a.ID, b.ID) })
	return resources
}

func (s *State) ReplacedTargetsCleaned() bool {
	return len(s.ReplacedChildren()) == 0
}

func (e *Evaluation) CleanupReplacedTargets() error {
	revision, s := e.before.Revision, e.before.State
	if !s.RebuildingChildren() {
		return nil
	}
	for _, intent := range s.PendingHostActions {
		if intent.Adapter != nil && intent.Adapter.Operation == "op.cleanup" {
			return nil
		}
	}
	resources := s.replacedTargetResources()
	if len(resources) == 0 || !s.cleanupResourcesQuiescent(resources) {
		return nil
	}
	intent, err := e.prepareAdapterIntent(s, revision+1, "op.cleanup", CleanupParameters{Resources: resources}, "")
	if err != nil {
		return err
	}
	s.PendingHostActions[intent.ActionID] = intent
	_, err = e.commit(s, revision)
	return err
}

func (s *State) childInitialSnapshot(child ChildPreparation) string {
	proof, ok := s.ChildWorkspaceProof(child)
	if !ok {
		return ""
	}
	return proof.Resource.Identity
}

func (s *State) creationChild(matches func(ChildPreparation) bool) (ChildPreparation, bool) {
	if s.ChildCreation != nil {
		for _, child := range s.ChildCreation.Children {
			if matches(child) {
				return child, true
			}
		}
	}
	return ChildPreparation{}, false
}
