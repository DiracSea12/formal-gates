package plan

import (
	"fmt"
	"reflect"
	"slices"
	"strings"
)

// ValidatePlanProposal checks the proposal's references and accounts for each
// original unit by its stable identity or an explicit draft association.
func ValidatePlanProposal(previous, draft, proposal *GranularityReview, incremental bool, previousReferences, unresolved *ProposalReferences) error {
	if proposal == nil {
		return nil
	}
	if incremental {
		if err := ValidateReferenceCorrections(previous, proposal, previousReferences, unresolved); err != nil {
			return err
		}
		if err := ValidateIncrementalPlan(previous, proposal); err != nil {
			return err
		}
		previous = nil
	}
	if err := validatePlanUnits(previous, draft, proposal, unresolved); err != nil {
		return err
	}
	return ValidatePlanGraph(proposal)
}

func validatePlanUnits(previous, draft, proposal *GranularityReview, references *ProposalReferences) error {
	for _, source := range []struct {
		plan  *GranularityReview
		draft bool
	}{{previous, false}, {draft, true}} {
		if source.plan == nil {
			continue
		}
		for i, unit := range source.plan.Batches {
			if slices.ContainsFunc(proposal.Batches, func(batch DevelopmentBatch) bool { return batch.ID == unit.ID }) && !(source.draft && references != nil && slices.Contains(references.Drafts, unit.ID)) {
				continue
			}
			accounted := slices.ContainsFunc(proposal.Notes, func(note PlanNote) bool {
				id := note.Batch
				if source.draft {
					id = note.Draft
				}
				if id != unit.ID {
					return false
				}
				if note.Removed {
					return strings.TrimSpace(note.Reason) != ""
				}
				return source.draft && slices.ContainsFunc(proposal.Batches, func(batch DevelopmentBatch) bool { return batch.ID == note.Batch })
			})
			if !accounted {
				if source.draft {
					return fmt.Errorf("draft unit %d (%s) is neither carried nor removed with a reason", i+1, unit.ID)
				}
				return fmt.Errorf("plan batch %d is neither reused in batches nor removed with a reason (%s)", i+1, unit.ID)
			}
		}
	}
	return nil
}

// ValidateIncrementalPlan locks each original unit without an explicit revision
// or removal note. Plan-level changes require their own updated rationale.
func ValidateIncrementalPlan(previous, proposal *GranularityReview) error {
	if previous == nil || proposal == nil {
		return nil
	}
	if err := validatePlanUnits(previous, nil, proposal, nil); err != nil {
		return err
	}
	for position, note := range previous.Notes {
		if !note.Removed || note.Batch == "" || slices.ContainsFunc(proposal.Batches, func(batch DevelopmentBatch) bool { return batch.ID == note.Batch }) {
			continue
		}
		if !slices.ContainsFunc(proposal.Notes, func(current PlanNote) bool {
			return current.Batch == note.Batch && current.Removed && strings.TrimSpace(current.Reason) != ""
		}) {
			return fmt.Errorf("plan note %d batch (%s) removal reason must be retained", position+1, note.Batch)
		}
	}
	affected := map[string]PlanNote{}
	for _, note := range proposal.Notes {
		if note.Batch != "" && strings.TrimSpace(note.Reason) != "" {
			affected[note.Batch] = note
		}
	}
	var unchangedBefore, unchangedAfter []string
	for i, original := range previous.Batches {
		index := slices.IndexFunc(proposal.Batches, func(batch DevelopmentBatch) bool { return batch.ID == original.ID })
		note, declared := affected[original.ID]
		if index < 0 {
			continue
		}
		if !reflect.DeepEqual(original, proposal.Batches[index]) && (!declared || note.Removed) {
			return fmt.Errorf("proposal batch %d revises previous batch %d without a reason (%s -> %s); carry unaffected previous batches unchanged", index+1, i+1, original.ID, proposal.Batches[index].ID)
		}
		if !declared {
			unchangedBefore = append(unchangedBefore, original.ID)
		}
	}
	for _, batch := range proposal.Batches {
		if slices.Contains(unchangedBefore, batch.ID) {
			unchangedAfter = append(unchangedAfter, batch.ID)
		}
	}
	if !slices.Equal(unchangedBefore, unchangedAfter) {
		return fmt.Errorf("incremental proposal reorders unaffected previous batches")
	}
	if !verificationOf(previous).sameArrangement(verificationOf(proposal)) {
		if strings.TrimSpace(proposal.Reason) == "" || proposal.Reason == previous.Reason {
			return fmt.Errorf("incremental proposal changes verification or checkpoint arrangement without an updated plan reason")
		}
	}
	return nil
}

// ProposalReferences names semantic references that the worker could not resolve.
type ProposalReferences struct {
	Drafts           []string `json:"drafts,omitempty"`
	Batches          []string `json:"batches,omitempty"`
	CheckpointGroups bool     `json:"checkpointGroups,omitempty"`
}

// ValidateReferenceCorrections checks the worker's structured correction facts.
func ValidateReferenceCorrections(previous, proposal *GranularityReview, unresolved, candidate *ProposalReferences) error {
	if previous == nil || proposal == nil || unresolved == nil {
		return nil
	}
	for _, id := range unresolved.Batches {
		position := slices.IndexFunc(previous.Batches, func(batch DevelopmentBatch) bool { return batch.ID == id }) + 1
		if candidate != nil && slices.Contains(candidate.Batches, id) {
			return fmt.Errorf("previous batch %d (%s) unresolved dependsOn requires an explicit corrected field", position, id)
		}
		if !slices.ContainsFunc(proposal.Notes, func(note PlanNote) bool { return note.Batch == id && strings.TrimSpace(note.Reason) != "" }) {
			return fmt.Errorf("previous batch %d (%s) unresolved dependsOn requires an explicit correction or removal reason", position, id)
		}
	}
	if unresolved.CheckpointGroups && candidate != nil && candidate.CheckpointGroups {
		return fmt.Errorf("unresolved checkpointGroups require an explicit corrected field")
	}
	if unresolved.CheckpointGroups && (strings.TrimSpace(proposal.Reason) == "" || proposal.Reason == previous.Reason) {
		return fmt.Errorf("unresolved checkpointGroups require an updated plan reason")
	}
	return nil
}

// ValidateRepairPlan checks the shared unit contract and whether the proposal
// may also complete its original repair obligation.
func ValidateRepairPlan(p *GranularityReview, completion bool) error {
	if err := ValidateGranularity(p); err != nil {
		return err
	}

	for _, batch := range p.Batches {
		if batch.Spike {
			return ValidationError("repair batches must deliver the original obligation")
		}
		if batch.Route != nil {
			return ValidationError("repair units cannot select gates; use the bound configuration")
		}
	}
	if len(p.Batches) > 1 && completion {
		return ValidationError("a multi-batch plan must precede its isolated member completions")
	}
	return nil
}
