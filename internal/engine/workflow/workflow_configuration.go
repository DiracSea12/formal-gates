package workflow

import (
	"errors"
	"fmt"
	"reflect"
	"slices"
	"strings"

	"formal-gates/internal/engine/definition"
	"formal-gates/internal/engine/plan"
	"formal-gates/internal/engine/review"
	"formal-gates/internal/settings"
)

// ConfigurationUnavailable reports a bound configuration the library cannot
// resolve. New dispatch stops until a later evaluation resolves it again.
type ConfigurationUnavailable struct {
	Reason string
}

func (e *ConfigurationUnavailable) Error() string { return e.Reason }

// AppliedConfiguration is one entry of the run's applied-value history: the
// complete library value in effect from Revision and the fields it changed.
// The first entry is the initial snapshot and lists no changed fields.
type AppliedConfiguration struct {
	Revision      uint64                    `json:"revision"`
	Configuration settings.Configuration    `json:"configuration"`
	Changed       []string                  `json:"changed,omitempty"`
	SelectedGates []string                  `json:"selectedGates,omitempty"`
	Preview       *NodeContinuationPreview  `json:"preview,omitempty"`
	Effect        *NodeContinuationDecision `json:"effect,omitempty"`
	PendingNodes  []string                  `json:"pendingNodes,omitempty"`
	Bypassed      bool                      `json:"bypassed,omitempty"`
	RouteChanged  bool                      `json:"routeChanged,omitempty"`
}

// ConfigurationName is the run's binding into the configuration library.
func (s *State) ConfigurationName() string {
	if s.Settings == nil {
		return settings.DefaultConfigurationName
	}
	return s.Settings.ConfigurationName
}

// AppliedConfiguration is the latest value of the applied-value history.
func (s *State) AppliedConfiguration() settings.Configuration {
	if len(s.AppliedConfigurations) == 0 {
		return settings.Configuration{}
	}
	for i := len(s.AppliedConfigurations) - 1; i >= 0; i-- {
		if !s.AppliedConfigurations[i].Bypassed {
			return s.AppliedConfigurations[i].Configuration
		}
	}
	return settings.Configuration{}
}

func (e *Engine) configurationReconciliationEnabled(s *State) bool {
	return e.controlFacts().Sources.Configuration && s.Phase != PhaseTerminal && s.Phase != PhasePreparing && !s.abortRequested() && !s.resetPending() && !s.requirementChangePending()
}

// reconcileConfiguration reads the bound configuration and records a changed
// value, rebinding unclaimed dispatches whose execution choice changed. A
// library that cannot be read or resolved keeps the latest applied value. A
// terminal run has no further dispatch evaluation.
func (e *Engine) reconcileConfiguration(s *State, nextRevision uint64) (applied bool, err error) {
	if !e.configurationReconciliationEnabled(s) {
		return false, nil
	}
	sample, err := e.configurationRead(s.ConfigurationName())
	if err != nil {
		return false, err
	}
	// All missing inputs are requested before changing the configuration or
	// its failure history. Callers entering with an unchanged snapshot may reuse it.
	readErr := sample.Err
	var gates []string
	var parents []Snapshot
	if readErr == nil {
		gates, parents, err = e.configurationContext(s, nil)
		if err != nil {
			if e.routeGatesReadFailure() == nil {
				return false, err
			}
			readErr = err
		}
	}
	e.requiredFact.SnapshotUnchanged = false
	if e.configuration != nil {
		e.assessConfigurationRead(s)
		readChanged := e.recordConfigurationRead(s, readErr, nextRevision)
		defer func() { applied = applied || readChanged }()
	}
	if readErr != nil {
		return false, nil
	}
	current := sample.Value
	previous := s.AppliedConfigurations[len(s.AppliedConfigurations)-1].Configuration
	changed := configurationChanges(previous, current)
	projected := s.projectConfiguration(current, gates)
	if len(changed) == 0 && sameGateSet(s.AppliedConfigurations[len(s.AppliedConfigurations)-1].SelectedGates, projected.SelectedGates) {
		return e.advanceConfiguration(s, nextRevision, gates, parents)
	}
	if len(changed) == 0 {
		changed = []string{"gates"}
	}
	preview, err := e.configurationPreview(s, ConfigurationSelection{Configuration: current}, gates, nextRevision, parents...)
	if err != nil {
		return false, err
	}
	routeChanged := projected.validationRouteDigest(projected.RouteConfirmed) != s.validationRouteDigest(s.RouteConfirmed)
	if routeChanged && len(preview.ParentClaims) != 0 {
		return false, nil
	}
	nodes := ExecutionNodeIDs()
	entry := AppliedConfiguration{Revision: nextRevision, Configuration: settings.CloneConfiguration(current), Changed: changed, SelectedGates: slices.Clone(projected.SelectedGates), Preview: &preview, Bypassed: preview.EnteredMainline, RouteChanged: routeChanged}
	entry.Effect = &NodeContinuationDecision{PreviewDigest: preview.Digest, Reason: "Apply the bound configuration", Work: slices.Clone(preview.Work)}
	s.AppliedConfigurations = append(s.AppliedConfigurations, entry)
	for id, ask := range s.PendingAsks {
		if !ask.Resolved && ask.Control == ControlSelectRoute && !sameGateSet(ask.RouteGates, gates) {
			ask.Resolved = true
			s.PendingAsks[id] = ask
		}
	}
	if entry.Bypassed {
		return true, nil
	}
	s.applyRoundLimits(current, nextRevision)
	for _, node := range nodes {
		choice := s.EffectiveExecutionChoice(node)
		if err := e.rebindUnclaimedExecution(s, node, choice); err != nil {
			return false, err
		}
	}
	_, err = e.advanceConfiguration(s, nextRevision, gates, parents)
	return true, err
}

// bindConfiguredWorkflow applies the route already chosen in the configuration
// when no new development plan needs adoption.
func (e *Engine) bindConfiguredWorkflow(s *State) (bool, error) {
	if s.RouteConfirmed || s.IntakeReceipt == nil || s.Phase == PhasePreparing || !s.PreDevelopmentReviewsSatisfied() ||
		!s.readinessPreparationReady() || s.workflowChoiceBlocked(e.cfg.Definition) {
		return false, nil
	}
	if s.FlowNodeEnabled("development") {
		return false, nil
	}
	if s.Topology == nil {
		s.Topology = &TopologyBinding{Decision: plan.TopologyNoSplit}
	}
	if err := e.confirmConfiguredRoute(s); err != nil {
		return false, err
	}
	return true, nil
}

func (s *State) configurationAuthority() *AppliedConfiguration {
	for i := len(s.AppliedConfigurations) - 1; i >= 0; i-- {
		entry := s.AppliedConfigurations[i]
		if !entry.Bypassed && entry.RouteChanged && entry.Effect != nil && entry.Effect.AppliedRevision != 0 {
			return &entry
		}
	}
	return nil
}

// A projection can retain the applied configuration when the sampled directory
// is unreadable. New route and configuration decisions require current gates.
func (e *Engine) configurationContext(s *State, applied *settings.Configuration) ([]string, []Snapshot, error) {
	gates, err := e.configurationGates(s)
	if err != nil {
		if applied == nil || e.routeGatesReadFailure() == nil {
			return nil, nil, err
		}
		*applied = s.AppliedConfiguration()
		gates = s.SelectedGates
	}
	parent, err := e.readBoundParent(s)
	if err != nil {
		return nil, nil, err
	}
	var parents []Snapshot
	if parent != nil {
		parents = append(parents, *parent)
	}
	return gates, parents, nil
}

func (e *Engine) routeGatesReadFailure() error {
	facts := e.controlFacts()
	if facts.Sources.RouteGates && facts.RouteGates != nil {
		return facts.RouteGates.Err
	}
	return nil
}

func (e *Engine) configurationGates(s *State) ([]string, error) {
	gates := slices.Clone(s.SelectedGates)
	facts := e.controlFacts()
	if facts.Sources.RouteGates {
		if facts.RouteGates == nil {
			return nil, e.requireFact(RouteGatesFact, "")
		}
		if facts.RouteGates.Err != nil {
			return nil, facts.RouteGates.Err
		}
		gates = slices.Clone(facts.RouteGates.Gates)
	}
	if s.SliceChild != nil {
		gates = slices.DeleteFunc(gates, func(g string) bool { return g == settings.BlackboxQAID || g == settings.WhiteboxQAID })
	}
	return gates, nil
}

func (s *State) selectConfiguration(configuration settings.Configuration, gates []string) {
	s.FlowSelection = configuration.FlowSelection
	s.SelectedGates = (ConfigurationSelection{Configuration: configuration}).SelectedGates(gates)
	if s.mergeMaster() {
		s.SelectedGates = append(slices.DeleteFunc(s.SelectedGates, func(gate string) bool {
			return !settings.IsOrdinaryGateID(gate)
		}), mergeRouteGates()...)
		if !configuration.FlowNodeRuns("qa-blackbox") && !configuration.FlowNodeRuns("qa-whitebox") {
			s.SelectedGates = slices.DeleteFunc(s.SelectedGates, func(gate string) bool { return gate == settings.MergeQAID })
		}
	}
	if !slices.Contains(s.SelectedGates, settings.BlackboxQAID) {
		s.QAWorktree = ""
	}
}

func configurationRequest(revision uint64) string {
	return fmt.Sprintf("configuration:%d", revision)
}

// advanceConfiguration keeps claimed work on its original business path. Only
// unclaimed work may be retired by a configuration application.
func (e *Engine) advanceConfiguration(s *State, revision uint64, gates []string, parents []Snapshot) (bool, error) {
	if len(s.AppliedConfigurations) == 0 {
		return false, nil
	}
	index := len(s.AppliedConfigurations) - 1
	entry := s.AppliedConfigurations[index]
	if entry.Bypassed || entry.Effect == nil || entry.Effect.AppliedRevision != 0 {
		return false, nil
	}
	preview, err := e.configurationPreview(s, ConfigurationSelection{Configuration: entry.Configuration}, gates, revision, parents...)
	if err != nil {
		return false, err
	}
	if preview.EnteredMainline {
		entry.Bypassed = true
		s.AppliedConfigurations[index] = entry
		return true, nil
	}
	projected := s.projectConfiguration(entry.Configuration, gates)
	routeChanged := projected.validationRouteDigest(projected.RouteConfirmed) != s.validationRouteDigest(s.RouteConfirmed)
	if routeChanged && len(preview.ParentClaims) != 0 {
		return false, nil
	}
	running, err := e.runningWorkerTasks(s)
	if err != nil {
		return false, err
	}
	nodes := e.executionNodeStatesForRunning(s, entry.Configuration, running, gates, parents)
	unfinished, enabledOwed := executionNodeObligations(nodes)
	if unfinished && !enabledOwed {
		return false, nil
	}
	var pendingNodes []string
	var unclaimed []string
	for id, pending := range s.liveWorkerActions() {
		affected := !projected.taskFlowEnabled(pending.Task, e.cfg.Definition) || routeChanged && s.validationWaveForTask(pending.Task) != nil
		if !affected {
			continue
		}
		claimed, err := e.dispatchClaimed(s, id)
		if err != nil {
			return false, err
		}
		if claimed {
			pendingNodes = append(pendingNodes, s.ExecutionNode(pending.Task, e.cfg.Definition))
		} else {
			unclaimed = append(unclaimed, id)
		}
	}
	slices.Sort(pendingNodes)
	pendingNodes = slices.Compact(pendingNodes)
	changed := !slices.Equal(entry.PendingNodes, pendingNodes)
	entry.PendingNodes = pendingNodes
	// Unclaimed dispatches may be retired even while another call finishes.
	for _, id := range unclaimed {
		pending, retired := s.retireAction(id, "", "Bound configuration changed the responsibility")
		if retired {
			if err := s.terminalizeTask(pending.Task); err != nil {
				return false, err
			}
			changed = true
		}
	}
	if len(pendingNodes) != 0 {
		s.AppliedConfigurations[index] = entry
		return changed, nil
	}
	// Refresh the effect from current work: results returned while closing are
	// carried, not retrospectively invalidated.
	preview.StateRevision = entry.Revision
	preview.Digest = preview.CanonicalDigest()
	entry.Preview = &preview
	entry.Effect.PreviewDigest = preview.Digest
	entry.Effect.Work = preview.Work
	entry.Effect.AppliedRevision = revision
	s.AppliedConfigurations[index] = entry
	s.selectConfiguration(entry.Configuration, gates)
	if err := e.applyContinuationWork(s, *entry.Preview, *entry.Effect, configurationRequest(entry.Revision), revision, revision); err != nil {
		return false, err
	}
	return true, nil
}

func (e *Engine) dispatchClaimed(s *State, id string) (bool, error) {
	attempt, known := s.AttemptForAction(id)
	if !known {
		return false, nil
	}
	for _, execution := range attempt.Executions {
		if execution.ClaimRevision != 0 {
			return true, nil
		}
	}
	return false, nil
}

func (s *State) liveWorkerActions() map[string]PendingAction {
	actions := make(map[string]PendingAction, len(s.PendingActions()))
	for id, pending := range s.PendingActions() {
		actions[id] = pending
	}
	for task, attempt := range s.EndedAttempts() {
		if attempt.AwaitingResult {
			actions[attempt.ActionID] = PendingAction{ActionID: attempt.ActionID, Task: task, AttemptID: attempt.ID}
		}
	}
	return actions
}

func (s *State) nodeDispatchEnabled(configuration settings.Configuration, node string) bool {
	if !configuration.FlowNodeRuns(node) {
		return false
	}
	if node == "gate" {
		for _, gate := range s.SelectedGates {
			if gate != settings.BlackboxQAID && gate != settings.WhiteboxQAID && gate != settings.MergeQAID {
				return true
			}
		}
		return false
	}
	return true
}

// configurationChanges preserves nil Gates as distinct from an explicit list.
func configurationChanges(previous, current settings.Configuration) []string {
	var changed []string
	if !reflect.DeepEqual(previous.FlowSelection, current.FlowSelection) {
		changed = append(changed, "flowSelection")
	}
	if !reflect.DeepEqual(previous.QAModes, current.QAModes) {
		changed = append(changed, "qaModes")
	}
	if !reflect.DeepEqual(previous.Gates, current.Gates) {
		changed = append(changed, "gates")
	}
	for _, key := range changedMapKeys(previous.Execution, current.Execution, func(a, b settings.ExecutionChoice) bool { return a.Equal(b) }) {
		changed = append(changed, "execution."+key)
	}
	for _, key := range changedMapKeys(previous.RoundLimits, current.RoundLimits, func(a, b int) bool { return a == b }) {
		changed = append(changed, "roundLimits."+key)
	}
	slices.Sort(changed)
	return changed
}

// holdUnavailableConfiguration replaces new dispatch with a reported wait while
// the bound configuration is unavailable. Issued work still advances.
func (e *Engine) holdUnavailableConfiguration(s *State, plan *Plan, nodes []ExecutionNodeState) error {
	if !e.controlFacts().Sources.Configuration || s.Phase == PhaseTerminal || plan.Next.Kind == KindComplete || plan.Next.Kind == KindHostAction {
		return nil
	}
	var unavailable *ConfigurationUnavailable
	configuration, readErr := e.readConfiguration(s.ConfigurationName())
	if errors.Is(readErr, errFactRequired) {
		return readErr
	}
	if !errors.As(readErr, &unavailable) {
		if readErr != nil {
			configuration = s.AppliedConfiguration()
		}
		if nodes == nil {
			var err error
			nodes, err = e.executionNodeStatesFor(s, configuration)
			if err != nil {
				return err
			}
		}
		unfinished, dispatchable := executionNodeObligations(nodes)
		if !unfinished || dispatchable {
			return nil
		}
		unavailable = &ConfigurationUnavailable{Reason: "No enabled node has an outstanding dispatch obligation"}
	}
	plan.Next = NextResult{Kind: KindWait, Wait: &WaitPayload{Reason: WaitConfigurationUnavailable, Detail: unavailable.Reason}}
	if next, ok := s.executableHostActionNext(e.cfg.Definition); ok {
		plan.Next = next
	}
	return nil
}

// ConfigurationSelection projects the bound name and its application value.
type ConfigurationSelection struct {
	Name          string                 `json:"name,omitempty"`
	Source        string                 `json:"source,omitempty"`
	Configuration settings.Configuration `json:"configuration"`
}

func (c ConfigurationSelection) SelectedGates(candidates []string) []string {
	var selected []string
	for _, gate := range candidates {
		if gate == settings.BlackboxQAID || gate == settings.WhiteboxQAID {
			if slices.Contains(c.Configuration.QAModes, gate) {
				selected = append(selected, gate)
			}
		} else if c.Configuration.Gates == nil || slices.Contains(*c.Configuration.Gates, gate) {
			selected = append(selected, gate)
		}
	}
	return selected
}

func (s *State) EffectiveConfiguration() ConfigurationSelection {
	selected := ConfigurationSelection{Name: s.ConfigurationName(), Configuration: s.AppliedConfiguration()}
	return selected
}

// ControlConfiguration combines the settings needed by the original Asks and
// their selected effects. Review findings bind their series and the
// development plan also binds the route it releases.
func (e Event) ControlConfiguration(selection ConfigurationSelection, controlFor func(RequestID) ControlKind) ConfigurationSelection {
	if e.Decide == nil {
		return selection
	}
	current := selection.Configuration
	var scoped settings.Configuration
	usesRoute := false
	for _, decision := range e.ControlDecisions() {
		switch controlFor(decision.Request) {
		case ControlReviewFindingDecision:
			if decision.Review == nil || decision.Review.Correction == nil {
				return selection
			}
			usesRoute = usesRoute || strings.HasPrefix(string(decision.Request), planAdoptionPrefix)
			if scoped.Execution == nil {
				scoped.Execution = make(map[string]settings.ExecutionChoice)
				scoped.RoundLimits = make(map[string]int)
			}
			node := string(decision.Review.Correction.Action)
			if current.FlowNodeRuns(node) {
				scoped.Execution[node] = current.EffectiveExecutionChoice(node, settings.ExecutionChoice{})
				scoped.RoundLimits[settings.RoundLimitKey(node)] = current.RoundLimit(node)
			}
		case ControlAbort, ControlReset, ControlContinueNode:
			if decision.Choice != "decline" {
				return selection
			}
		default:
			return selection
		}
	}
	if !usesRoute {
		return ConfigurationSelection{Name: selection.Name, Configuration: scoped}
	}
	for _, node := range definition.MainFlowNodes() {
		if node.ID != "qa" && !node.Switchless && !current.FlowNodeRuns(node.ID) {
			scoped.SetFlowNodeEnabled(node.ID, false)
		}
	}
	for _, mode := range settings.QAModes {
		if current.QAModeEnabled(mode) {
			scoped.QAModes = append(scoped.QAModes, mode)
		}
	}
	if current.FlowNodeRuns("gate") && current.Gates != nil {
		gates := slices.Clone(*current.Gates)
		slices.Sort(gates)
		scoped.Gates = &gates
	}
	return ConfigurationSelection{Name: selection.Name, Configuration: scoped}
}

func (e *Engine) configurationPreview(s *State, selected ConfigurationSelection, gates []string, revision uint64, parents ...Snapshot) (NodeContinuationPreview, error) {
	projected := s.projectConfiguration(selected.Configuration, gates)
	p := NodeContinuationPreview{From: s.businessFrom(), FromPhase: s.Phase, To: BusinessNode{ID: "configuration", Kind: "configuration"}, RequirementRevision: s.RequirementRevision(), StateRevision: revision}
	if err := s.bindContinuationParent(&p, parents); err != nil {
		return p, err
	}
	routeChanged := projected.validationRouteDigest(projected.RouteConfirmed) != s.validationRouteDigest(s.RouteConfirmed)
	for _, work := range s.RequirementWork(e.cfg.Definition) {
		disposition := RequirementWorkCarry
		reason := "Apply the confirmed workflow configuration"
		unfinished := s.liveDispatch(work.ActionID) || s.TaskStatusOf(work.Task) != TaskTerminal
		if unfinished && !projected.taskFlowEnabled(work.Task, e.cfg.Definition) {
			disposition = RequirementWorkRedo
		} else if unfinished && routeChanged && s.validationWaveForTask(work.Task) != nil {
			reason = "Carry the unchanged duty; retire its prior wave execution and rebind the confirmed route"
		}
		p.Work = append(p.Work, RequirementWorkDecision{Work: work, Disposition: disposition, Reason: reason})
	}
	s.eachSeriesLiveDispatch(func(action string, mark review.Action) {
		if !projected.FlowNodeEnabled(string(mark)) {
			p.ReviewActions = append(p.ReviewActions, action)
		}
	})
	for _, attempt := range s.EndedAttempts() {
		mark := e.reviewSeriesOf(attempt.Task.Step)
		if attempt.AwaitingResult && validReviewAction(mark) && !projected.FlowNodeEnabled(string(mark)) && !slices.Contains(p.ReviewActions, attempt.ActionID) {
			p.ReviewActions = append(p.ReviewActions, attempt.ActionID)
		}
	}
	slices.Sort(p.ReviewActions)
	for id, intent := range s.PendingHostActions {
		if s.nodeAffectsIntent(p, intent) {
			p.Effects = append(p.Effects, id)
		}
	}
	slices.Sort(p.Effects)
	p.Digest = p.CanonicalDigest()
	return p, nil
}

func (s *State) projectConfiguration(configuration settings.Configuration, gates []string) State {
	projected := *s
	projected.selectConfiguration(configuration, gates)
	return projected
}

func executionNodeObligations(nodes []ExecutionNodeState) (owed, dispatchable bool) {
	for _, node := range nodes {
		owed = owed || node.Owed
		dispatchable = dispatchable || node.Dispatchable
	}
	return
}

func changedMapKeys[T any](previous, current map[string]T, equal func(T, T) bool) []string {
	keys := map[string]bool{}
	for key := range previous {
		keys[key] = true
	}
	for key := range current {
		keys[key] = true
	}
	var changed []string
	for key := range keys {
		before, hadBefore := previous[key]
		after, hasAfter := current[key]
		if hadBefore != hasAfter || !equal(before, after) {
			changed = append(changed, key)
		}
	}
	return changed
}
