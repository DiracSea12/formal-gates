package app

import (
	"cmp"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"formal-gates/internal/atomicfile"
	"formal-gates/internal/engine/workflow"
)

// Progress is a read-only view of authoritative state and original job evidence.
// Durations include waits and remain individual intervals, never parallel sums.
type Progress struct {
	Root                 string               `json:"root"`
	Failed               int                  `json:"failed"`
	Retired              int                  `json:"retired"`
	CountScope           string               `json:"countScope"`
	RunID                string               `json:"runId"`
	Revision             uint64               `json:"revision"`
	AfterRevision        uint64               `json:"afterRevision"`
	ElapsedMillis        *int64               `json:"elapsedMillis"`
	TimeSource           string               `json:"timeSource"`
	Completed            int                  `json:"completed"`
	Running              int                  `json:"running"`
	NotStarted           int                  `json:"notStarted"`
	Blocked              map[string]string    `json:"blocked"`
	Current              []OperationProgress  `json:"current"`
	NewResults           []ResultProgress     `json:"newResults"`
	PreparationReused    int                  `json:"preparationReused"`
	PreparationExecuted  int                  `json:"preparationExecuted"`
	NativeCalls          int                  `json:"observedNativeCalls"`
	NativeCallSource     string               `json:"nativeCallSource"`
	RepeatedExecutions   []RepeatProgress     `json:"repeatedExecutions"`
	Materials            []MaterialProgress   `json:"materials"`
	Invocations          []InvocationProgress `json:"invocations"`
	TimingAvailability   string               `json:"timingAvailability"`
	RecordedNativeMillis *int64               `json:"recordedNativeMillis"`
	RecordedCheckMillis  *int64               `json:"recordedCheckMillis"`
}
type OperationProgress struct {
	ActionID       string `json:"actionId"`
	Stage          string `json:"stage"`
	Status         string `json:"status"`
	DurationMillis *int64 `json:"durationMillis"`
	TimeSource     string `json:"timeSource"`
	Evidence       string `json:"evidence"`
}
type ResultProgress struct {
	ActionID string `json:"actionId"`
	Revision uint64 `json:"revision"`
	Status   string `json:"status"`
}
type RepeatProgress struct {
	ActionID string `json:"actionId"`
	Calls    int    `json:"calls"`
	Reason   string `json:"reason"`
}

// RunningWorkerCount counts active attempts with a currently running native execution.
func RunningWorkerCount(activeAttempts map[workflow.TaskKey]workflow.Attempt) int {
	running := 0
	for _, attempt := range activeAttempts {
		if execution, current := currentWorkerExecution(attempt); current && workerExecutionRunning(execution) {
			running++
		}
	}
	return running
}

func currentWorkerExecution(attempt workflow.Attempt) (workflow.Execution, bool) {
	execution, present := attempt.CurrentExecution()
	return execution, present && execution.RetiredReason == ""
}

func workerExecutionRunning(execution workflow.Execution) bool {
	return execution.Observed != nil && (execution.Observed.Kind == workflow.ExecutionRunning || execution.Observed.Kind == workflow.ExecutionStarted)
}

// elapsedMillis is the wall time from a recorded start to end. It is nil when
// either is unknown.
func elapsedMillis(started string, end time.Time) *int64 {
	start, err := time.Parse(time.RFC3339Nano, started)
	if err != nil || end.IsZero() || end.Before(start) {
		return nil
	}
	elapsed := end.Sub(start).Milliseconds()
	return &elapsed
}

func (f *Application) ProgressSince(after uint64) (Progress, error) {
	snap, err := f.engine.Load()
	var summary *TerminalSummary
	if isMissingEngineState(err) {
		var terminal TerminalSummary
		terminal, _, err = f.readTerminalProjection()
		snap, summary = workflow.Snapshot{State: terminal.Termination, Revision: terminal.Revision}, &terminal
	}
	if err != nil {
		return Progress{}, err
	}
	state, revision := snap.State, snap.Revision
	end := time.Now().UTC()
	if summary != nil {
		end, _ = time.Parse(time.RFC3339Nano, summary.CompletedAt)
	}
	if after > revision {
		return Progress{}, fmt.Errorf("progress cursor exceeds current revision")
	}
	p := Progress{Root: f.root, RunID: f.runID, Revision: revision, AfterRevision: after, TimeSource: "unavailable: run start not recorded", NativeCallSource: "state execution registered handles: native invocations, not billable model requests", CountScope: "issued worker actions; accepted completion, failed result, retired/replaced action and native calls are distinct", Blocked: map[string]string{}, Current: []OperationProgress{}, NewResults: []ResultProgress{}, RepeatedExecutions: []RepeatProgress{}}
	if state == nil {
		return p, nil
	}
	p.Materials, p.Invocations, err = f.progressMaterials(state)
	if err != nil {
		return Progress{}, err
	}
	p.TimingAvailability = "recordedNativeMillis and recordedCheckMillis are separate unions of available process intervals, not additive user waiting time; issue and acceptance revisions are recorded but their wall times, confirmation waits and host handoff waits are unavailable; process intervals include waits and do not isolate model response time"
	if p.ElapsedMillis = elapsedMillis(state.StartedAt, end); p.ElapsedMillis != nil {
		p.TimeSource = "state.startedAt to observation/terminal-summary.completedAt; includes waits"
	}
	ids := []string{}
	nativeIntervals := []progressInterval{}
	for id := range state.DispatchIssueRevisions {
		ids = append(ids, id)
	}
	sort.Strings(ids)
	pendingActions := state.PendingActions()
	p.Running = RunningWorkerCount(state.ActiveAttempts())
	for _, id := range ids {
		pending, active := pendingActions[id]
		currentExecution, hasCurrent := currentWorkerExecution(state.Attempts[pending.AttemptID])

		calls := 0
		var current *OperationProgress
		for _, attempt := range state.Attempts {
			if attempt.ActionID != id {
				continue
			}
			for _, execution := range attempt.Executions {
				if execution.Reference.Provider != "" {
					calls++
					p.NativeCalls++
				}
				process, _, err := progressProcess(execution.Directory, "process.json")
				if err != nil {
					return Progress{}, err
				}
				stopped, _, err := progressProcess(execution.Directory, "exit.json")
				if err != nil {
					return Progress{}, err
				}
				if interval, ok := progressRecordedInterval(process, stopped, end); ok {
					nativeIntervals = append(nativeIntervals, interval)
				}
				if !hasCurrent || execution.ID != currentExecution.ID {
					continue
				}
				view := OperationProgress{ActionID: id, Stage: "native waiting", Status: "BLOCKED", Evidence: execution.Directory, TimeSource: "unavailable: native timing source missing"}
				if execution.Termination() != nil {
					view.Stage = "result processing"
				} else if workerExecutionRunning(execution) {
					view.Status = "RUNNING"
				}
				view.DurationMillis, view.TimeSource = progressDuration(process, stopped, end)
				current = &view
				if execution.Observed != nil && execution.Observed.Reason != "" {
					p.Blocked[id] = execution.Observed.Reason
				}
			}
		}
		if calls > 1 {
			p.RepeatedExecutions = append(p.RepeatedExecutions, RepeatProgress{id, calls, "original execution history retains replacement and termination facts"})
		}

		if !active {
			result, accepted := state.Results[id]
			switch {
			case accepted && result.Outcome == workflow.OutcomePass && (result.Validation == nil || result.Validation.Status != "CONTINUE"):
				p.Completed++
			case accepted && (result.Outcome == workflow.OutcomeFail || result.Outcome == workflow.OutcomeRuntimeError):
				p.Failed++
			default:
				p.Retired++
			}
			continue
		}
		switch {
		case current != nil:
			if current.Status != "RUNNING" && p.Blocked[id] == "" {
				if current.Stage == "result processing" {
					p.Blocked[id] = "native invocation ended; original result admission pending"
				} else {
					p.Blocked[id] = "original execution observation is unavailable"
				}
			}
			p.Current = append(p.Current, *current)
		default:
			p.NotStarted++

		}
		for _, record := range state.RecoveryRecords {
			if record.ActionID == pending.ActionID && record.RequestID != "" {
				if ask, known := state.PendingAsks[record.RequestID]; known && !ask.Resolved {
					p.Blocked[id] = cmp.Or(record.InterruptionReason, record.Detail)
				}
			}
		}
	}
	for _, event := range state.Events {
		a := event.Acceptance
		if a.Kind == string(workflow.KindWorkerResult) && a.Revision > after {
			p.NewResults = append(p.NewResults, ResultProgress{a.ActionID, a.Revision, a.Status})
		}
	}
	sort.Slice(p.NewResults, func(i, j int) bool { return p.NewResults[i].Revision < p.NewResults[j].Revision })
	for id, receipt := range state.HostActionReceipts {
		if receipt.Status != workflow.HostActionStatusExecuted || receipt.AdapterOperation != "op.check" || receipt.AdapterEvidence == nil {
			continue
		}
		intent, pending := state.PendingHostActions[id]
		if !pending {
			effect := state.ReconciledEffects[id]
			if effect.Intent == nil {
				continue
			}
			intent = *effect.Intent
		}
		var params workflow.CheckParameters
		if err := decodeNativeParams(intent, &params); err != nil {
			return Progress{}, err
		}
		if params.QA == nil || params.QA.Preparation == nil {
			continue
		}
		if source, _ := receipt.AdapterEvidence.Values["preparationSourceAction"].(string); source != "" {
			p.PreparationReused++
		} else {
			p.PreparationExecuted++
		}
	}
	for id, intent := range state.ExecutableHostActions(f.definition) {
		if intent.Adapter == nil || intent.Adapter.Operation != "op.check" {
			continue
		}
		directory := f.checkDirectory(id)
		view := OperationProgress{ActionID: id, Stage: "command", Status: "NOT_STARTED", Evidence: directory, TimeSource: "unavailable: command timing source missing"}
		process, exists, e := progressProcess(directory, "process.json")
		if e != nil {
			return Progress{}, e
		}
		exit, finished, e := progressProcess(directory, "exit.json")
		if e != nil {
			return Progress{}, e
		}
		if exists {
			view.Status = "BLOCKED"
			if !finished && f.dependencies.NativeJobAlive(directory) {
				view.Status = "RUNNING"
			}
			view.DurationMillis, view.TimeSource = progressDuration(process, exit, end)
		}
		if params, ok := intent.Adapter.Params["qa"].(map[string]any); ok {
			if source, _ := params["source"].(string); strings.HasPrefix(source, "shared:") {
				view.Stage = "preparation"
			}
		}
		p.Current = append(p.Current, view)
	}
	sort.Slice(p.Current, func(i, j int) bool { return p.Current[i].ActionID < p.Current[j].ActionID })
	p.RecordedNativeMillis = progressIntervalUnion(nativeIntervals)
	checkIntervals, err := f.progressCheckIntervals(state, end)
	if err != nil {
		return Progress{}, err
	}
	p.RecordedCheckMillis = progressIntervalUnion(checkIntervals)
	return p, nil
}
func progressEpoch(value any) float64 {
	switch v := value.(type) {
	case float64:
		return v
	case json.Number:
		n, _ := v.Float64()
		return n
	}
	return 0
}
func progressProcess(directory, name string) (map[string]any, bool, error) {
	raw, err := atomicfile.ReadFile(filepath.Join(directory, name))
	if os.IsNotExist(err) {
		return nil, false, nil
	}
	if err != nil {
		return nil, false, err
	}
	var values map[string]any
	if err := json.Unmarshal(raw, &values); err != nil {
		return nil, false, err
	}
	return values, true, nil
}
func progressDuration(process, exit map[string]any, now time.Time) (*int64, string) {
	interval, ok := progressRecordedInterval(process, exit, now)
	if !ok {
		return nil, "unavailable: timestamps missing"
	}
	duration := int64((interval.end - interval.start) * 1000)
	return &duration, "original process.started_at to exit.finished_at or observation; includes waits"
}
