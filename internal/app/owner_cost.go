package app

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"formal-gates/internal/app/runstate"
	"formal-gates/internal/atomicfile"
	"formal-gates/internal/coordination"
	"formal-gates/internal/engine/persistence"
	"formal-gates/internal/engine/workflow"
	"formal-gates/internal/host"
	"formal-gates/internal/lifecycle"
)

// OwnerBinding carries bootstrap conversation scope and metering source.
// Session alone identifies scope; metering still requires transcript and provider.
type OwnerBinding struct {
	Transcript string
	Session    string
	Provider   string
}

const unmeteredControllerReason = "additional controlling conversation has no bound usage interval"

// recordControllerCost preserves a verified extra controlling source in the
// existing cumulative owner cost. Native child calls do not extend that scope.
func (f *Application) recordControllerCost(call host.Call) error {
	if call.Session == "" {
		return nil
	}
	pending := func(state *workflow.State) bool {
		return state.Phase != workflow.PhaseTerminal && state.Phase != workflow.PhaseSliceReady && call.Session != state.OwnerSession && (state.Cost == nil || state.Cost.Owner == nil || state.Cost.Owner.UnmeteredSession == "")
	}
	snapshot, err := f.currentOrTerminalState()
	if err != nil || !pending(snapshot.State) {
		return err
	}
	if f.dependencies.VerifyController == nil {
		return fmt.Errorf("native controller source verifier is unavailable")
	}
	values := stateSettings(snapshot.State).Values
	read := func() (workflow.Facts, error) {
		controller, err := f.dependencies.VerifyController(call, values)
		if err != nil {
			return workflow.Facts{}, err
		}
		value := "NOT_CONTROLLER"
		if controller {
			value = controlDigest(call)
		}
		return workflow.Facts{Facts: []workflow.Fact{{Source: workflow.SourceHost, Key: "native-controller:" + call.Session, Value: value}}}, nil
	}
	facts, err := read()
	if err != nil || facts.Facts[0].Value == "NOT_CONTROLLER" {
		return err
	}
	unlock, err := f.acquireNativeWindow()
	if err != nil {
		return err
	}
	defer unlock()
	snapshot, err = f.currentOrTerminalState()
	if err != nil || !pending(snapshot.State) {
		return err
	}
	entry := workflow.OwnerCost{Source: workflow.CostUnavailable, Reason: unmeteredControllerReason, UnmeteredSession: call.Session}
	return f.engine.RecordOwnerCost(entry, runstate.Observation{Facts: facts, Read: read})
}

// lockOwnerCost coordinates transcript intervals for engine runs at this root.
// Lock order is interval coordination before the run store transaction.
func lockOwnerCost(root string) (func(), error) {
	return coordination.AcquirePathWaiting(filepath.Join(lifecycle.CleanRoot(root), ".gates", "tmp", "owner-cost.lock"), "owner cost")
}

// ownerPeer is one retained run's owner interval. State receipts take priority
// over summary sidecars, so a child checkpoint closes its interval immediately.
type ownerPeer struct {
	id         string
	transcript string
	start, end time.Time
	closed     bool
	state      bool
}

func scanOwnerPeers(root, runID, transcript string) ([]ownerPeer, error) {
	entries, err := os.ReadDir(filepath.Join(root, EngineNamespace))
	if os.IsNotExist(err) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var peers []ownerPeer
	for _, entry := range entries {
		if !entry.IsDir() || entry.Name() == runID {
			continue
		}
		directory := filepath.Join(root, EngineNamespace, entry.Name())
		peer := ownerPeer{id: entry.Name()}
		data, err := persistence.ReadState(directory)
		var envelope struct {
			Content struct {
				Phase           workflow.RunPhase      `json:"phase"`
				OwnerTranscript string                 `json:"ownerTranscript"`
				SliceReceipt    *workflow.SliceReceipt `json:"sliceReceipt"`
			} `json:"content"`
		}
		if err == nil {
			if err := json.Unmarshal(data, &envelope); err != nil {
				return nil, err
			}
			peer.state, peer.transcript = true, envelope.Content.OwnerTranscript
		} else if !os.IsNotExist(err) {
			return nil, err
		}
		start, end := "", ""
		if receipt := envelope.Content.SliceReceipt; receipt != nil {
			start, end = receipt.Receipt.OwnerStartedAt, receipt.Receipt.OwnerEndedAt
		} else {
			data, err := atomicfile.ReadFile(filepath.Join(directory, "terminal-summary.json"))
			if err == nil {
				var summary struct{ OwnerTranscript, OwnerStartedAt, OwnerEndedAt string }
				if err := json.Unmarshal(data, &summary); err != nil {
					return nil, err
				}
				if !peer.state {
					peer.transcript = summary.OwnerTranscript
				}
				start, end = summary.OwnerStartedAt, summary.OwnerEndedAt
			} else if !os.IsNotExist(err) {
				return nil, err
			}
		}
		if strings.TrimSpace(peer.transcript) == "" || filepath.Clean(peer.transcript) != filepath.Clean(transcript) {
			continue
		}
		var startErr, endErr error
		peer.start, startErr = time.Parse(time.RFC3339Nano, start)
		peer.end, endErr = time.Parse(time.RFC3339Nano, end)
		peer.closed = startErr == nil && endErr == nil && (!peer.state || envelope.Content.Phase == workflow.PhaseTerminal || envelope.Content.Phase == workflow.PhaseSliceReady)
		peers = append(peers, peer)
	}
	return peers, nil
}

func overlappingOwnerPeers(peers []ownerPeer, startedAt string) bool {
	start, err := time.Parse(time.RFC3339Nano, startedAt)
	now := time.Now().UTC()
	for _, peer := range peers {
		if !peer.closed {
			return true
		}
		if startedAt != "" && (err != nil || !peer.start.After(now) && !peer.end.Before(start)) {
			return true
		}
	}
	return false
}

func ownerOverlap(root, runID, transcript, startedAt string) bool {
	peers, err := scanOwnerPeers(root, runID, transcript)
	return err != nil || overlappingOwnerPeers(peers, startedAt)
}

// markOwnerPeers persists overlap in open peers through their normal engine
// acceptance path. Installation-fenced peers remain read-only.
func (dependencies Dependencies) markOwnerPeers(root string, peers []ownerPeer) error {
	for _, peer := range peers {
		if peer.closed || !peer.state {
			continue
		}
		peerFacade, err := dependencies.Open(root, peer.id)
		if err != nil {
			if errors.Is(err, errStaleFencingToken) {
				continue
			}
			return fmt.Errorf("engine start: open overlapping peer run %q: %w", peer.id, err)
		}
		if err := peerFacade.engine.MarkOwnerOverlapped(runstate.Observation{}); err != nil {
			if errors.Is(err, errStaleFencingToken) {
				continue
			}
			return fmt.Errorf("engine start: mark overlapping peer run %q: %w", peer.id, err)
		}
	}
	return nil
}

func (dependencies Dependencies) markOverlappingEnginePeers(root, runID, transcript string) error {
	peers, err := scanOwnerPeers(root, runID, transcript)
	if err != nil {
		return err
	}
	return dependencies.markOwnerPeers(root, peers)
}

// captureOwnerBinding 在来源稳定时取 owner 启动基线与区间端点（无法建立精确
// 基线时不承诺计量：baseline 为 nil，终态差值记 UNAVAILABLE）。StartedAt 与
// 扫描同处调用方的 lockOwnerCost 段内：锁内盖下的端点使对端的终态重扫可依
// 时序闭合「对端先消失」的交错。
func captureOwnerBinding(root, runID string, owner OwnerBinding) workflow.OwnerCostBinding {
	binding := workflow.OwnerCostBinding{Transcript: strings.TrimSpace(owner.Transcript), Session: strings.TrimSpace(owner.Session), Provider: strings.TrimSpace(owner.Provider)}
	if binding.Transcript == "" || binding.Provider == "" {
		return workflow.OwnerCostBinding{Session: binding.Session}
	}
	binding.StartedAt = time.Now().UTC().Format(time.RFC3339Nano)
	binding.Overlapped = ownerOverlap(root, runID, binding.Transcript, binding.StartedAt)
	if !binding.Overlapped {
		binding.Baseline, _ = captureOwnerBaseline(binding.Provider, binding.Transcript)
	}
	return binding
}

// ownerInterval 是终态摘要携带的 owner 区间端点的内存形态：
// endedAt 在终态协调锁段内与量取同时点盖下。
type ownerInterval struct {
	transcript string
	startedAt  string
	endedAt    string
}

// finishOwnerCost rescans engine owner intervals under the coordination lock,
// records overlap through the core, then measures the bound terminal interval.
// Missing or overlapping metering sources retain UNAVAILABLE without numbers.
func (f *Application) finishOwnerCost() (ownerInterval, error) {
	release, err := lockOwnerCost(f.root)
	if err != nil {
		return ownerInterval{}, err
	}
	defer release()
	intent, err := f.readTerminalIntent()
	if err == nil {
		return ownerInterval{transcript: intent.OwnerTranscript, startedAt: intent.OwnerStartedAt, endedAt: intent.OwnerEndedAt}, nil
	}
	if !errors.Is(err, os.ErrNotExist) {
		return ownerInterval{}, err
	}
	interval, entry, err := f.observeOwnerCost()
	if err != nil {
		return ownerInterval{}, err
	}
	if entry != nil {
		if err := f.engine.RecordOwnerCost(*entry, runstate.Observation{}); err != nil {
			return ownerInterval{}, err
		}
	}
	return interval, nil
}

// observeOwnerCost uses the bound owner interval under lockOwnerCost. It leaves
// cost and the endpoint uncommitted so its caller can freeze them with either
// the child checkpoint or the ordinary terminal report.
func (f *Application) observeOwnerCost() (ownerInterval, *workflow.OwnerCost, error) {
	transcript, provider, startedAt, baseline, overlapped, bound := f.engine.OwnerCostFacts()
	additional, err := f.unmeteredController()
	if err != nil {
		return ownerInterval{}, nil, err
	}
	if !bound {
		if additional {
			return ownerInterval{}, &workflow.OwnerCost{Source: workflow.CostUnavailable, Reason: unmeteredControllerReason}, nil
		}
		return ownerInterval{}, nil, nil
	}
	peers, err := scanOwnerPeers(f.root, f.runID, transcript)
	if err != nil {
		return ownerInterval{}, nil, err
	}
	if !overlapped && overlappingOwnerPeers(peers, startedAt) {
		if err := f.engine.MarkOwnerOverlapped(runstate.Observation{}); err != nil {
			return ownerInterval{}, nil, err
		}
		overlapped = true
	}
	if err := f.dependencies.markOwnerPeers(f.root, peers); err != nil {
		return ownerInterval{}, nil, err
	}
	interval := ownerInterval{transcript: transcript, startedAt: startedAt, endedAt: time.Now().UTC().Format(time.RFC3339Nano)}
	entry := workflow.OwnerCost{Source: workflow.CostUnavailable}
	if additional {
		entry.Reason = unmeteredControllerReason
	} else if overlapped {
		entry.Reason = "owner usage interval overlaps another run"
	} else {
		if usage, err := measureOwner(provider, transcript, baseline); err != nil {
			entry.Reason = err.Error()
			entry.RecheckTranscript = ownerTranscriptReadFailed(err)
		} else {
			entry = workflow.OwnerCost{
				InputCacheHitTokens:  usage.InputCacheHitTokens,
				InputCacheMissTokens: usage.InputCacheMissTokens,
				OutputTokens:         usage.OutputTokens,
				TotalInputTokens:     usage.InputCacheHitTokens + usage.InputCacheMissTokens,
				Source:               workflow.CostTranscript,
			}
		}
	}
	return interval, &entry, nil
}

// unmeteredController uses original native caller and user-input evidence; it
// never substitutes another conversation's cumulative usage for the owner.
func (f *Application) unmeteredController() (bool, error) {
	snapshot, err := f.engine.Load()
	if err != nil {
		return false, err
	}
	owner := snapshot.State.OwnerSession
	if snapshot.State.Cost != nil && snapshot.State.Cost.Owner != nil && snapshot.State.Cost.Owner.UnmeteredSession != "" {
		return true, nil
	}
	for _, recorded := range snapshot.State.Decisions {
		if recorded.UserInput != nil && recorded.UserInput.Session != "" && recorded.UserInput.Session != owner {
			return true, nil
		}
	}
	return slices.ContainsFunc(controllers(snapshot.State), func(controller ownerIdentity) bool { return controller.session != owner }), nil
}
