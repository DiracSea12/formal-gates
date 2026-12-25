package plan

import (
	"bytes"
	"encoding/json"
	"reflect"
	"slices"
	"strings"
)

// PlanDifference is one change from the current development plan to a proposed
// one. The user decides the proposal as a whole; the differences show what it
// changes.
type PlanDifference struct {
	// Unit names the development unit; a plan-wide difference has none.
	Unit string `json:"unit,omitempty"`
	// Field is a unit field by its JSON name, PlanUnitField for an added or
	// removed unit, or a plan-wide reason, verification or order difference.
	Field    string          `json:"field"`
	Current  json.RawMessage `json:"current,omitempty"`
	Proposal json.RawMessage `json:"proposal,omitempty"`
	// Position is an added unit's position in the proposal.
	Position int `json:"position,omitempty"`
	// Reason is the proposal's own note on a unit whose work changes.
	Reason string `json:"reason,omitempty"`
}

// Plan difference fields besides the unit fields named by their JSON keys.
const (
	PlanUnitField         = "unit"
	PlanReasonField       = "reason"
	PlanVerificationField = "verification"
	PlanOrderField        = "order"
)

// planVerification is the plan-wide verification arrangement.
type planVerification struct {
	VerificationTier string     `json:"verificationTier"`
	CheckpointGroups [][]string `json:"checkpointGroups,omitempty"`
	CheckpointReason string     `json:"checkpointReason,omitempty"`
}

func verificationOf(plan *GranularityReview) planVerification {
	value := planVerification{VerificationTier: plan.VerificationTier, CheckpointGroups: plan.CheckpointGroups, CheckpointReason: plan.CheckpointReason}
	if value.VerificationTier == "" {
		value.VerificationTier = "FINAL"
	}
	return value
}

func (value planVerification) sameArrangement(other planVerification) bool {
	return value.VerificationTier == other.VerificationTier &&
		slices.EqualFunc(value.CheckpointGroups, other.CheckpointGroups, slices.Equal[[]string])
}

// descriptiveUnitFields only explain a unit: the program neither executes nor
// verifies them. Every other unit field states work.
var descriptiveUnitFields = []string{"interfaces", "stateBoundary", "risk", "contextCost"}

// SameWork reports two plans that arrange the same work.
func SameWork(current, proposal *GranularityReview) bool {
	work, _ := PlanDifferences(current, proposal)
	return len(work) == 0
}

// PlanDifferences separates the proposal's changes to the work from its changed
// descriptions. Without a current plan every proposed unit is an addition.
func PlanDifferences(current, proposal *GranularityReview) (work, descriptions []PlanDifference) {
	if current == nil {
		current = &GranularityReview{}
	}
	add := func(changes *[]PlanDifference, unit, field string, before, after any) {
		previous, proposed := planValue(before), planValue(after)
		if bytes.Equal(previous, proposed) {
			return
		}
		difference := PlanDifference{Unit: unit, Field: field, Current: previous, Proposal: proposed}
		if field == PlanUnitField && previous == nil {
			difference.Position = slices.IndexFunc(proposal.Batches, func(batch DevelopmentBatch) bool { return batch.ID == unit }) + 1
		}
		for _, note := range proposal.Notes {
			if changes == &work && unit != "" && (note.Batch == unit || note.Draft == unit) {
				difference.Reason = note.Reason
				break
			}
		}
		*changes = append(*changes, difference)
	}
	add(&descriptions, "", PlanReasonField, current.Reason, proposal.Reason)
	currentVerification, proposedVerification := verificationOf(current), verificationOf(proposal)
	verification := &work
	if currentVerification.sameArrangement(proposedVerification) {
		verification = &descriptions
	}
	add(verification, "", PlanVerificationField, currentVerification, proposedVerification)
	before, after := commonPlanOrder(current, proposal)
	add(&work, "", PlanOrderField, before, after)
	for _, unit := range current.Batches {
		index := slices.IndexFunc(proposal.Batches, func(batch DevelopmentBatch) bool { return batch.ID == unit.ID })
		if index < 0 {
			add(&work, unit.ID, PlanUnitField, unit, nil)
			continue
		}
		before, after := planFields(unit), planFields(proposal.Batches[index])
		workBefore, workAfter := planComparisonFields(current, unit), planComparisonFields(proposal, proposal.Batches[index])
		for _, field := range planFieldNames() {
			if slices.Contains(descriptiveUnitFields, field) {
				add(&descriptions, unit.ID, field, before[field], after[field])
			} else if !bytes.Equal(workBefore[field], workAfter[field]) {
				add(&work, unit.ID, field, before[field], after[field])
			}
		}
	}
	for _, unit := range proposal.Batches {
		if !slices.ContainsFunc(current.Batches, func(batch DevelopmentBatch) bool { return batch.ID == unit.ID }) {
			add(&work, unit.ID, PlanUnitField, nil, unit)
		}
	}
	return work, descriptions
}

// Generated item identities and workspace labels do not change a unit's
// responsibilities. Compare prose without surrounding space while preserving
// literal content in work, verification, commands and paths.
func planComparisonFields(plan *GranularityReview, unit DevelopmentBatch) map[string]json.RawMessage {
	unit.Subtasks = slices.Clone(unit.Subtasks)
	for i := range unit.Subtasks {
		unit.Subtasks[i].ID = ""
		unit.Subtasks[i].Description = strings.TrimSpace(unit.Subtasks[i].Description)
	}
	unit.DoD = slices.Clone(unit.DoD)
	for i := range unit.DoD {
		unit.DoD[i].ID = ""
		unit.DoD[i].Description = strings.TrimSpace(unit.DoD[i].Description)
	}
	unit.Checks = slices.Clone(unit.Checks)
	for i := range unit.Checks {
		unit.Checks[i].ID = ""
	}
	unit.ExecutionRequirements = slices.DeleteFunc(slices.Clone(unit.ExecutionRequirements), func(need string) bool {
		return need == "WORKSPACE" || need == "NATIVE_COMMAND"
	})
	slices.Sort(unit.ExecutionRequirements)
	fields := planFields(unit)
	if unit.Owner == "" || unit.Owner == MasterMergeOwner {
		fields["owner"] = planValue(MasterMergeOwner)
	} else {
		var members []string
		for _, other := range plan.Batches {
			if other.Owner == unit.Owner {
				members = append(members, other.ID)
			}
		}
		slices.Sort(members)
		fields["owner"] = planValue(members)
	}
	for name, value := range fields {
		if bytes.Equal(value, []byte("[]")) || bytes.Equal(value, []byte("null")) {
			delete(fields, name)
		}
	}
	return fields
}

// planValue keeps a value's JSON form; absent, null and empty values are one.
func planValue(value any) json.RawMessage {
	data, err := json.Marshal(value)
	if err != nil {
		return nil
	}
	switch string(data) {
	case "null", `""`, "[]", "{}", "false":
		return nil
	}
	return data
}

func planFieldNames() []string {
	var names []string
	kind := reflect.TypeFor[DevelopmentBatch]()
	for index := range kind.NumField() {
		name, _, _ := strings.Cut(kind.Field(index).Tag.Get("json"), ",")
		names = append(names, name)
	}
	return names
}

func planFields(unit DevelopmentBatch) map[string]json.RawMessage {
	data, _ := json.Marshal(unit)
	fields := map[string]json.RawMessage{}
	_ = json.Unmarshal(data, &fields)
	return fields
}

// commonPlanOrder compares the relative order of retained units. Adding or
// removing a unit is already represented by that unit's own difference.
func commonPlanOrder(current, proposal *GranularityReview) ([]string, []string) {
	var before, after []string
	for _, unit := range current.Batches {
		if slices.ContainsFunc(proposal.Batches, func(other DevelopmentBatch) bool { return other.ID == unit.ID }) {
			before = append(before, unit.ID)
		}
	}
	for _, unit := range proposal.Batches {
		if slices.Contains(before, unit.ID) {
			after = append(after, unit.ID)
		}
	}
	return before, after
}
