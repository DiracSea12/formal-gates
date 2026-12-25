package app

import (
	"encoding/json"
	"path/filepath"
	"sort"
	"time"

	"formal-gates/internal/engine/worker"
	"formal-gates/internal/engine/workflow"
)

// MaterialProgress measures immutable issued payloads once per original path.
// The prompt overlaps the file size; neither is a billable input total.
type MaterialProgress struct {
	Material                workflow.WorkerMaterial `json:"material"`
	ActionIssueRevision     uint64                  `json:"actionIssueRevision"`
	FileBytes               int64                   `json:"fileBytes"`
	PromptBytes             int64                   `json:"promptBytes"`
	ActionAcceptedRevisions []uint64                `json:"actionAcceptedRevisions"`
	Source                  string                  `json:"source"`
}

type InvocationProgress struct {
	ActionID           string `json:"actionId"`
	Evidence           string `json:"evidence"`
	RequestBytes       int64  `json:"requestBytes"`
	ToolSchemaBytes    *int64 `json:"toolSchemaBytes"`
	ToolSchemaSource   string `json:"toolSchemaSource"`
	HostGuidanceBytes  *int64 `json:"hostGuidanceBytes"`
	HostGuidanceSource string `json:"hostGuidanceSource"`
	NativeTurnBytes    *int64 `json:"nativeTurnBytes"`
	NativeTurnSource   string `json:"nativeTurnSource"`
	StartedAt          any    `json:"startedAt"`
	FinishedAt         any    `json:"finishedAt"`
	TimeSource         string `json:"timeSource"`
}

func (f *Application) progressMaterials(state *workflow.State) ([]MaterialProgress, []InvocationProgress, error) {
	materials := []MaterialProgress{}
	invocations := []InvocationProgress{}
	if err := f.visitOriginalWorkerMaterials(func(ref workflow.WorkerMaterial, value worker.Material, body []byte) error {
		issue, issued := state.DispatchIssueRevisions[ref.ActionID]
		if !issued {
			return nil
		}
		view := MaterialProgress{Material: ref, ActionIssueRevision: issue, FileBytes: int64(len(body)), PromptBytes: int64(len(value.Prompt)), ActionAcceptedRevisions: []uint64{}, Source: ref.Path + ": exact file bytes; decoded UTF-8 prompt, which overlaps the file bytes; not total model input"}
		for _, event := range state.Events {
			a := event.Acceptance
			if a.ActionID == ref.ActionID && a.Kind == string(workflow.KindWorkerResult) && a.Status == "ACCEPTED" {
				view.ActionAcceptedRevisions = append(view.ActionAcceptedRevisions, a.Revision)
			}
		}
		sort.Slice(view.ActionAcceptedRevisions, func(i, j int) bool { return view.ActionAcceptedRevisions[i] < view.ActionAcceptedRevisions[j] })
		materials = append(materials, view)
		return nil
	}); err != nil {
		return nil, nil, err
	}
	for _, attempt := range state.Attempts {
		for _, execution := range attempt.Executions {
			if execution.ClaimRevision == 0 {
				continue
			}
			operation, err := f.executionOperation(state, attempt, execution)
			if err != nil {
				return nil, nil, err
			}
			job := operation.Directory
			view := InvocationProgress{ActionID: attempt.ActionID, Evidence: job, RequestBytes: int64(len(operation.Request)), ToolSchemaSource: "unavailable: original native tool declarations not recorded", HostGuidanceSource: "unavailable: complete host instructions are not recorded", NativeTurnSource: "unavailable: original native turn request not recorded", TimeSource: "unavailable: process timestamps not recorded"}
			source, exists, err := progressProcess(job, "native-source.json")
			if err != nil {
				return nil, nil, err
			}
			if exists {
				if thread, ok := source["thread_request"].(map[string]any); ok {
					n := int64(0)
					if declarations := thread["dynamicTools"]; declarations != nil {
						b, err := json.Marshal(declarations)
						if err != nil {
							return nil, nil, err
						}
						n = int64(len(b))
					}
					view.ToolSchemaBytes = &n
					view.ToolSchemaSource = filepath.Join(job, "native-source.json") + ": thread_request.dynamicTools compact JSON (includes semantic tool schema); zero means no declaration in this request"
				}
				if turn := source["turn_request"]; turn != nil {
					b, err := json.Marshal(turn)
					if err != nil {
						return nil, nil, err
					}
					n := int64(len(b))
					view.NativeTurnBytes = &n
					view.NativeTurnSource = filepath.Join(job, "native-source.json") + ": turn_request compact JSON, excludes RPC envelope and host instructions"
				}
			}
			process, _, err := progressProcess(job, "process.json")
			if err != nil {
				return nil, nil, err
			}
			exit, _, err := progressProcess(job, "exit.json")
			if err != nil {
				return nil, nil, err
			}
			if progressEpoch(process["started_at"]) > 0 {
				view.StartedAt = process["started_at"]
				view.TimeSource = filepath.Join(job, "process.json") + ": started_at; completion unavailable until exit.finished_at is recorded"
			}
			if progressEpoch(exit["finished_at"]) > 0 {
				view.FinishedAt = exit["finished_at"]
				view.TimeSource = job + ": process.started_at / exit.finished_at; includes waits"
			}
			invocations = append(invocations, view)
		}
	}
	sort.Slice(materials, func(i, j int) bool { return materials[i].Material.Path < materials[j].Material.Path })
	sort.Slice(invocations, func(i, j int) bool { return invocations[i].Evidence < invocations[j].Evidence })
	return materials, invocations, nil
}

type progressInterval struct{ start, end float64 }

func progressRecordedInterval(process, exit map[string]any, now time.Time) (progressInterval, bool) {
	start, end := progressEpoch(process["started_at"]), progressEpoch(exit["finished_at"])
	if end == 0 {
		end = float64(now.UnixNano()) / 1e9
	}
	return progressInterval{start, end}, start > 0 && end >= start
}

// Unions cover recorded intervals only. Native and check intervals may overlap;
// adding their totals cannot establish user waiting time or pure model time.
func progressIntervalUnion(intervals []progressInterval) *int64 {
	if len(intervals) == 0 {
		return nil
	}
	sort.Slice(intervals, func(i, j int) bool { return intervals[i].start < intervals[j].start })
	current, seconds := intervals[0], float64(0)
	for _, interval := range intervals[1:] {
		if interval.start > current.end {
			seconds += current.end - current.start
			current = interval
		} else if interval.end > current.end {
			current.end = interval.end
		}
	}
	millis := int64((seconds + current.end - current.start) * 1000)
	return &millis
}

func (f *Application) progressCheckIntervals(state *workflow.State, now time.Time) ([]progressInterval, error) {
	ids := map[string]bool{}
	for id, receipt := range state.HostActionReceipts {
		if receipt.AdapterOperation == "op.check" {
			ids[id] = true
		}
	}
	for id, intent := range state.PendingHostActions {
		if intent.Adapter != nil && intent.Adapter.Operation == "op.check" {
			ids[id] = true
		}
	}
	intervals := []progressInterval{}
	for id := range ids {
		directory := f.checkDirectory(id)
		process, _, err := progressProcess(directory, "process.json")
		if err != nil {
			return nil, err
		}
		exit, _, err := progressProcess(directory, "exit.json")
		if err != nil {
			return nil, err
		}
		if interval, ok := progressRecordedInterval(process, exit, now); ok {
			intervals = append(intervals, interval)
		}
	}
	return intervals, nil
}
