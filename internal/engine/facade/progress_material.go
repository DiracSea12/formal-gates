package facade

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"formal-gates/internal/engine/protocol"
)

// MaterialProgress measures immutable issued payloads once per original path.
// Component sizes overlap the file size; they are not a billable input total.
type MaterialProgress struct {
	Material                WorkerMaterial `json:"material"`
	ActionIssueRevision     uint64         `json:"actionIssueRevision"`
	FileBytes               int64          `json:"fileBytes"`
	PromptBytes             int64          `json:"promptBytes"`
	ResultSchemaBytes       int64          `json:"resultSchemaBytes"`
	ActionAcceptedRevisions []uint64       `json:"actionAcceptedRevisions"`
	Source                  string         `json:"source"`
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

func compactProgressBytes(raw json.RawMessage) (*int64, error) {
	if len(raw) == 0 || bytes.Equal(bytes.TrimSpace(raw), []byte("null")) {
		return nil, nil
	}
	var compact bytes.Buffer
	if err := json.Compact(&compact, raw); err != nil {
		return nil, err
	}
	n := int64(compact.Len())
	return &n, nil
}

func (f *Facade) progressMaterials(state *protocol.State) ([]MaterialProgress, []InvocationProgress, error) {
	materials := []MaterialProgress{}
	invocations := []InvocationProgress{}
	originals, err := f.originalWorkerMaterials()
	if err != nil {
		return nil, nil, err
	}
	for ref, value := range originals {
		issue, issued := state.DispatchIssueRevisions[ref.ActionID]
		if !issued {
			continue
		}
		body, err := os.ReadFile(ref.Path)
		if err != nil {
			return nil, nil, err
		}
		var raw struct {
			Schema json.RawMessage `json:"resultSchema"`
		}
		if err := json.Unmarshal(body, &raw); err != nil {
			return nil, nil, err
		}
		schema, err := compactProgressBytes(raw.Schema)
		if err != nil {
			return nil, nil, err
		}
		view := MaterialProgress{Material: ref, ActionIssueRevision: issue, FileBytes: int64(len(body)), PromptBytes: int64(len(value.Prompt)), ActionAcceptedRevisions: []uint64{}, Source: ref.Path + ": exact file bytes; decoded UTF-8 prompt; compact JSON resultSchema; components overlap file bytes, not total model input"}
		if schema != nil {
			view.ResultSchemaBytes = *schema
		}
		for _, event := range state.Events {
			a := event.Acceptance
			if a.ActionID == ref.ActionID && a.Kind == string(protocol.KindWorkerResult) && a.Status == "ACCEPTED" {
				view.ActionAcceptedRevisions = append(view.ActionAcceptedRevisions, a.Revision)
			}
		}
		sort.Slice(view.ActionAcceptedRevisions, func(i, j int) bool { return view.ActionAcceptedRevisions[i] < view.ActionAcceptedRevisions[j] })
		materials = append(materials, view)
	}
	ids := make([]string, 0, len(state.DispatchIssueRevisions))
	for id := range state.DispatchIssueRevisions {
		ids = append(ids, id)
	}
	sort.Strings(ids)
	for _, id := range ids {
		directory := workerActionDirectory(f.stateDir, id)
		entries, err := os.ReadDir(directory)
		if os.IsNotExist(err) {
			continue
		}
		if err != nil {
			return nil, nil, err
		}
		for _, entry := range entries {
			if !entry.IsDir() {
				continue
			}
			job := filepath.Join(directory, entry.Name())
			body, err := os.ReadFile(filepath.Join(job, "native-request.json"))
			if os.IsNotExist(err) {
				continue
			}
			if err != nil {
				return nil, nil, err
			}
			if _, err := readNativeWorkerInvocation(f.root, f.runID, job); err != nil {
				return nil, nil, err
			}
			view := InvocationProgress{ActionID: id, Evidence: job, RequestBytes: int64(len(body)), ToolSchemaSource: "unavailable: original native tool declarations not recorded", HostGuidanceSource: "unavailable: complete host instructions are not recorded", NativeTurnSource: "unavailable: original native turn request not recorded", TimeSource: "unavailable: process timestamps not recorded"}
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

func (f *Facade) progressCheckIntervals(state *protocol.State, now time.Time) ([]progressInterval, error) {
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
		directory := filepath.Join(f.stateDir, "checks", strings.ReplaceAll(id, ":", "-"))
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
