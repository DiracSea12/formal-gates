package app

import (
	"fmt"

	"formal-gates/internal/engine/definition"
	"formal-gates/internal/engine/worker"
	"formal-gates/internal/engine/workflow"
)

func (f *Application) workerSourceContext(input workflow.WorkerInput, state *workflow.State) (workflow.WorkerInput, error) {
	localRefs, localChecks := input.SourceRefs, input.CheckResults
	input.SourceRefs, input.CheckResults = nil, nil
	for _, slice := range state.WorkerSourceSlices(input) {
		receipt, exists := state.WorkerSourceReceipt(input, slice)
		run := receipt.Receipt.ChildRunID
		plan, prepared := state.CreationChildByRun(run)
		if !exists || !prepared || plan.SliceID != slice {
			return workflow.WorkerInput{}, fmt.Errorf("source slice %s lacks its qualified original child binding", slice)
		}
		child, _, err := f.openRelated(run)
		if err != nil {
			return workflow.WorkerInput{}, err
		}
		snapshot, err := child.currentOrTerminalState()
		if err != nil {
			return workflow.WorkerInput{}, err
		}
		calls := worker.NativeCommands(input.Handler) || input.Handler == definition.HandlerGate
		refs, checks, err := snapshot.State.SliceWorkerSources(receipt, calls, child.definition)
		if err != nil {
			return workflow.WorkerInput{}, err
		}
		input.SourceRefs = append(input.SourceRefs, refs...)
		input.CheckResults = append(input.CheckResults, checks...)
	}
	input.SourceRefs = append(input.SourceRefs, localRefs...)
	input.CheckResults = append(input.CheckResults, localChecks...)
	return input, nil
}
