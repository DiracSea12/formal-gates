package workflow

import (
	"fmt"
	"reflect"
	"slices"
	"strings"

	"formal-gates/internal/engine/definition"
	"formal-gates/internal/engine/qa"
	"formal-gates/internal/engine/review"
	"formal-gates/internal/settings"
)

// ExecutionNodeState describes current obligations, independently of admission
// capacity or a pending user authorization. Native ownership owns Running.
type ExecutionNodeState struct {
	Node         string `json:"node"`
	Enabled      bool   `json:"enabled"`
	Owed         bool   `json:"owed"`
	Dispatchable bool   `json:"dispatchable"`
	Completed    bool   `json:"completed"`
	Running      bool   `json:"running"`
	Editable     bool   `json:"editable"`
	Closing      bool   `json:"closing"`
	Bypassed     bool   `json:"bypassed"`
	// Waiting marks an execution node with nothing it can start yet: each of
	// its tasks, if any, waits on an unfinished dependency, or the nodes that
	// feed it can still hand it work.
	Waiting       bool   `json:"waiting"`
	WaitingReason string `json:"waitingReason,omitempty"`
}

func (s *State) executionObligations(cd *definition.CompiledDefinition, configuration settings.Configuration) map[string]bool {
	owed := map[string]bool{}
	if s.Phase == PhaseTerminal {
		return owed
	}
	projected := *s
	projected.FlowSelection = nil
	oweTask := func(task TaskKey) {
		owed[s.executionNode(task, cd, configuration.QAModes)] = true
	}
	view := projected.decisionView(cd)
	for _, tasks := range view.RequiredTasks {
		for _, task := range tasks {
			if projected.TaskStatusOf(task.Task) != TaskTerminal {
				oweTask(task.Task)
			}
		}
	}
	for _, mark := range []review.Action{review.ProductReview, review.StartReadiness} {
		series, exists := s.ReviewSeries.Series(mark)
		if s.SliceChild == nil && exists && !s.effectivePass(series) {
			owed[string(mark)] = true
		}
	}
	if pipelineEnabled(cd) {
		_, plan, _ := s.confirmedDevelopmentPlan()
		if s.mergeMaster() && s.ChildCreation != nil && (s.Validation == nil || s.DevelopmentSnapshot() == "" && s.Validation.Candidate == nil) {
			owed["development"] = true
		}
		if !s.mergeMaster() && (plan == nil || !s.developmentPlanCurrent(plan)) {
			owed["development"] = true
		}
		for _, task := range projected.planTasks(cd) {
			if s.developmentResult(task) == nil {
				owed["development"] = true
			}
		}
		wave := s.currentValidationWave()
		futureSources := owed["development"] || s.nextRepairWork() != nil
		frozenModes := map[qa.ReviewKind]bool{}
		frozenGates := map[string]bool{}
		if wave != nil && !futureSources {
			for _, target := range wave.Targets {
				frozenModes[target.Mode] = true
				frozenGates[target.Gate] = true
			}
		}
		// Selected duties absent from the frozen wave still require preparation
		// and execution. Existing targets retain their actual completion status.
		for _, mode := range s.validationKinds() {
			if frozenModes[mode] {
				continue
			}
			switch mode {
			case qa.ReviewBlackbox:
				owed["qa-blackbox"] = true
			case qa.ReviewWhitebox:
				owed["qa-whitebox"] = true
			case qa.ReviewMerge:
				owed[mergeQANode(configuration.QAModes)] = true
			}
		}
		for _, gate := range s.SelectedGates {
			if gate != settings.BlackboxQAID && gate != settings.WhiteboxQAID && gate != settings.MergeQAID && !frozenGates[gate] {
				owed["gate"] = true
			}
		}
		if wave != nil {
			for _, target := range wave.Targets {
				if target.Kind == "QA" && !slices.Contains(projected.validationKinds(), target.Mode) || target.Kind == "GATE" && !slices.Contains(s.SelectedGates, target.Gate) {
					continue
				}
				if executionPending(target.Status) {
					oweTask(target.Task)
				}
			}
		}
		if s.nextRepairWork() != nil {
			owed["repair"] = true
		}
	}
	return owed
}

func (e *Engine) projectionConfiguration(s *State) (settings.Configuration, error) {
	configuration := s.AppliedConfiguration()
	if e.controlFacts().Sources.Configuration && s.Phase != PhaseTerminal {
		if current, err := e.readConfiguration(s.ConfigurationName()); err == nil {
			configuration = current
		} else if err == errFactRequired {
			return configuration, err
		}
	}
	return configuration, nil
}

// ValidateConfigurationWrite checks the locked responsibilities and remaining
// obligations against one run snapshot. Both values use the same native facts.
// Claimed actions retain the execution choices recorded on their attempts.
func (e *Evaluation) ValidateConfigurationWrite(name string, before *settings.Configuration, after settings.Configuration) (nodes, removedGates []string, err error) {
	state := e.before.State
	if state == nil {
		return nil, nil, &RejectedError{Code: CodeNotInitialized, Detail: "engine state does not exist"}
	}
	if state.Phase == PhaseTerminal {
		return nil, nil, nil
	}
	current := state.AppliedConfiguration()
	if before != nil {
		current = *before
	}
	running, err := e.runningWorkerTasks(state)
	if err != nil {
		return nil, nil, err
	}
	gates, parents, err := e.configurationContext(state, nil)
	if err != nil {
		return nil, nil, err
	}
	for _, node := range e.executionNodeStatesForRunning(state, current, running, gates, parents) {
		if node.Editable {
			continue
		}
		enabled := after.FlowNodeRuns(node.Node)
		closing := node.Enabled && !enabled && node.Running && !node.Bypassed
		if nodeGatesOrRoundLimitChanged(current, after, node.Node) || node.Enabled != enabled && !closing {
			return nil, nil, fmt.Errorf("configuration %q changes %s, which is already completed, claimed, or bypassed in the selected run", name, node.Node)
		}
	}
	next := e.executionNodeStatesForRunning(state, after, running, gates, parents)
	owed, dispatchable := executionNodeObligations(next)
	if !dispatchable && (owed || state.Phase != PhaseSliceReady) {
		return nil, nil, fmt.Errorf("the candidate leaves no enabled node with outstanding dispatchable work; the selected run could not continue under it")
	}
	if !after.FlowNodeRuns("development") && slices.ContainsFunc(next, func(node ExecutionNodeState) bool {
		return node.Owed && (node.Node == "gate" || node.Node == "repair" || settings.QAModeForNode(node.Node) != "")
	}) {
		return nil, nil, fmt.Errorf("outstanding QA, gate, or repair work cannot be saved with the development node disabled")
	}
	nodes, removedGates = ConfigurationReductions(current, after, gates)
	return nodes, removedGates, nil
}

func nodeGatesOrRoundLimitChanged(current, candidate settings.Configuration, node string) bool {
	if node == "gate" && (current.Gates == nil) != (candidate.Gates == nil) {
		return true
	}
	if node == "gate" && current.Gates != nil && !slices.Equal(*current.Gates, *candidate.Gates) {
		return true
	}
	return current.RoundLimit(node) != candidate.RoundLimit(node)
}

func (e *Engine) executionNodeStatesFor(s *State, configuration settings.Configuration) ([]ExecutionNodeState, error) {
	running, err := e.runningWorkerTasks(s)
	if err != nil {
		return nil, err
	}
	gates, parents, err := e.configurationContext(s, &configuration)
	if err != nil {
		return nil, err
	}
	return e.executionNodeStatesForRunning(s, configuration, running, gates, parents), nil
}

func (e *Engine) runningWorkerTasks(s *State) (map[TaskKey]bool, error) {
	running := map[TaskKey]bool{}
	for id, pending := range s.liveWorkerActions() {
		if _, returned := s.Results[id]; returned && !s.developmentContinuation(id, e.cfg.Definition) {
			continue
		}
		claimed, err := e.dispatchClaimed(s, id)
		if err != nil {
			return nil, err
		}
		if !claimed {
			continue
		}
		attempt, _ := s.AttemptForAction(id)
		if attempt.ExecutionStopped() {
			continue
		}

		running[pending.Task] = true
	}
	return running, nil
}

func (e *Engine) executionNodeStatesForRunning(s *State, configuration settings.Configuration, runningTasks map[TaskKey]bool, gates []string, parents []Snapshot) []ExecutionNodeState {
	projected := *s
	projected.selectConfiguration(configuration, gates)
	// Closing a route cannot erase its outstanding work. The saved route can
	// also introduce real duties not represented by that route's frozen wave.
	// An unchanged selection introduces none.
	applied := s.AppliedConfiguration()
	owed := s.executionObligations(e.cfg.Definition, applied)
	if !reflect.DeepEqual(projected, *s) || !reflect.DeepEqual(configuration, applied) {
		for node := range projected.executionObligations(e.cfg.Definition, configuration) {
			owed[node] = true
		}
	}
	running := map[string]bool{}
	for task := range runningTasks {
		node := s.ExecutionNode(task, e.cfg.Definition)
		running[node] = true
	}
	startable := map[string]bool{}
	for _, tasks := range projected.decisionView(e.cfg.Definition).RequiredTasks {
		for _, task := range tasks {
			if task.BlockedBy != WaitDependencies && s.TaskStatusOf(task.Task) != TaskTerminal {
				startable[projected.executionNode(task.Task, e.cfg.Definition, configuration.QAModes)] = true
			}
		}
	}
	var closing []string
	bypassed := false
	if len(s.AppliedConfigurations) != 0 {
		entry := s.AppliedConfigurations[len(s.AppliedConfigurations)-1]
		closing, bypassed = entry.PendingNodes, entry.Bypassed
	}
	if len(parents) != 0 {
		bypassed = parents[0].State.SliceEnteredMainline(s.RunID)
	}
	open := func(node string) bool { return running[node] || owed[node] && !bypassed }
	// An unfinished wave can still turn its failures into repair work.
	wave := s.currentValidationWave()
	verifying := s.Phase != PhaseTerminal && !bypassed && wave != nil && wave.Status != validationComplete
	var nodes []ExecutionNodeState
	for _, node := range definition.ExecutionNodes() {
		id := node.ID
		enabled := configuration.FlowNodeRuns(id)
		remaining := owed[id] && !bypassed
		fed := len(node.FedBy) != 0 && (verifying || slices.ContainsFunc(node.FedBy, open))
		// Completion is a verdict on an enabled path: a disabled node is a
		// configuration state and keeps its enable switch, never "completed".
		completed := enabled && !open(id) && !fed
		// Reviews also wait on user decisions, so only execution nodes report
		// a dependency wait.
		waiting := remaining && !running[id] && !startable[id] && id != string(review.ProductReview) && id != string(review.StartReadiness)
		waitingReason := ""
		if waiting {
			waitingReason = projected.executionNodeWaitingReason(id, e.cfg.Definition)
		} else if enabled && !completed && !open(id) {
			waiting, waitingReason = true, "等待验证结果"
		}
		nodes = append(nodes, ExecutionNodeState{Node: id, Enabled: enabled, Owed: remaining, Dispatchable: remaining && projected.nodeDispatchEnabled(configuration, id), Completed: completed, Running: running[id], Editable: !completed && !running[id] && !bypassed, Closing: !enabled && running[id] || slices.Contains(closing, id), Bypassed: bypassed, Waiting: waiting, WaitingReason: waitingReason})
	}
	return nodes
}

func (s *State) executionNodeWaitingReason(node string, cd *definition.CompiledDefinition) string {
	if reason := s.childIntegrationWaitingReason(); reason != "" {
		return reason
	}
	if node == "development" {
		_, plan, _ := s.confirmedDevelopmentPlan()
		if plan == nil || !s.developmentPlanCurrent(plan) {
			return "等待开发计划生成"
		}
		var reasons []string
		for _, batch := range plan.Batches {
			task := s.currentPlanTask(cd, plan, batch.ID)
			if !s.developmentBatchRequired(batch) || s.developmentEditResult(task) != nil {
				continue
			}
			if reason := s.developmentBatchWaitingReason(plan, batch, cd); reason != "" {
				reasons = append(reasons, reason)
			}
		}
		if len(reasons) != 0 {
			return strings.Join(reasons, "；")
		}
		return "等待开发检查完成"
	}
	if s.Topology == nil || !s.RouteConfirmed {
		return "等待开发拓扑与路线确认"
	}
	if !s.validationRequirementCurrent() {
		return "等待当前确认需求材料"
	}
	qaMode := settings.QAModeForNode(node)
	if qaMode == settings.WhiteboxQAID && !s.whiteboxAuthoringEstablished(cd) {
		return "等待开发候选"
	}
	if qaMode != "" {
		for _, mode := range s.validationKinds() {
			if mode != qa.ReviewMerge && !strings.EqualFold(string(mode), qaMode) {
				continue
			}
			set := s.Validation.Sets[mode]
			if set == nil || set.Status == "DRAFT" || set.Status == "THAWED" {
				return "等待用例设计"
			}
			if set.Status == "REVIEW" {
				return "等待用例审查"
			}
		}
	}
	if node == "gate" {
		return "等待待验证候选"
	}
	if node == "repair" {
		return "等待验证问题处置与返修工作区"
	}
	return "等待用例与验证候选就绪"
}

// ConfigurationReductions lists the duties a saved value removes.
func ConfigurationReductions(before, after settings.Configuration, gates []string) ([]string, []string) {
	var nodes, removed []string
	for _, node := range definition.MainFlowNodes() {
		if node.ID != "qa" && !node.Switchless && before.FlowNodeRuns(node.ID) && !after.FlowNodeRuns(node.ID) {
			nodes = append(nodes, node.ID)
		}
	}
	for _, mode := range settings.QAModes {
		if before.QAModeEnabled(mode) && !after.QAModeEnabled(mode) {
			nodes = append(nodes, "qa-"+mode)
		}
	}
	if after.Gates != nil && before.FlowNodeRuns("gate") && after.FlowNodeRuns("gate") {
		for _, gate := range gates {
			if settings.IsOrdinaryGateID(gate) && !slices.Contains(*after.Gates, gate) &&
				(before.Gates == nil || slices.Contains(*before.Gates, gate)) {
				removed = append(removed, gate)
			}
		}
	}
	return nodes, removed
}
