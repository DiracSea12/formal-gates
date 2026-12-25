package app

import (
	"formal-gates/internal/app/runstate"
	"formal-gates/internal/coordination"
	"formal-gates/internal/engine/workflow"
)

// handoffSliceReceipt runs after the child checkpoint/publisher has released
// its store, owner and promotion locks. The master acceptance owns its run lock.
func (f *Application) handoffSliceReceipt(receipt workflow.SliceReceipt) error {
	master, _, err := f.openRelated(receipt.Receipt.MasterRunID)
	if err != nil {
		return err
	}
	unlock, err := master.acquireWriteWindow()
	if err != nil {
		return err
	}
	defer unlock()
	snapshot, summary, err := master.loadStateOrSummary()
	if err != nil {
		return err
	}
	if summary != nil && snapshot.State.ChildCreation != nil {
		return nil
	}
	return master.acceptSliceReceipt(receipt)
}

func (f *Application) acceptSliceReceipt(receipt workflow.SliceReceipt) error {
	unlock, err := coordination.AcquireRunWaiting(f.root, f.runID)
	if err != nil {
		return err
	}
	defer unlock()
	if _, err := f.store.Recover(); err != nil {
		return err
	}
	return f.engine.AcceptSliceReceipt(receipt, runstate.Observation{})
}

// discoverSliceReceipts reads only exact claims, never scans for new members.
// It does not hold the master run lock or acquire a child run lock while loading
// and publishing child evidence. All mutations use the same acceptance entry.
func (f *Application) discoverSliceReceipts(state *workflow.State) error {
	if state.SliceChild != nil || state.Topology == nil {
		return nil
	}
	for _, sliceID := range state.Topology.Slices {
		childID := state.SliceChildren[sliceID]
		if childID == "" {
			continue
		}
		child, _, err := f.openRelated(childID)
		if err != nil {
			return err
		}
		snapshot, err := child.engine.Load()
		if isMissingEngineState(err) {
			if accepted, ok := state.SliceReceipts[childID]; ok && accepted.Receipt.Status == "SLICE_READY" && state.ResourcesCleaned() {
				continue
			}
			snapshot, err = child.currentOrTerminalState()
		}
		if err != nil {
			return err
		}

		if err := f.engine.RecordChildControl(snapshot.State, runstate.Observation{}); err != nil {
			return err
		}
		receipt := snapshot.State.SliceReceipt
		if receipt != nil {
			if node := snapshot.State.NodeContinuation(f.definition); node != nil {
				copy := *receipt
				copy.Continuation = &workflow.NodeContinuationAuthority{Decision: node.Receipt, Preview: node.Preview, Event: snapshot.State.Events[node.Receipt.EventID]}
				receipt = &copy
			}
		}
		if receipt == nil || !state.SliceReceiptCurrent(*receipt) {
			continue
		}
		if err := child.publishSliceReceipt(receipt); err != nil {
			return err
		}
		if err := f.acceptSliceReceipt(*receipt); err != nil {
			return err
		}
	}
	return nil
}
